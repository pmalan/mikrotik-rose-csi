package driver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/sirupsen/logrus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// The MikrotikRoseStorage CR is the driver's configuration source of truth.
// Both controller and node modes watch it and hot-reload on change; the
// MIKROTIK_* environment variables remain as bootstrap/fallback (and as the
// only source when running outside a cluster, e.g. run-driver.sh).
const (
	crGroup    = "storage.mikrotik.com"
	crVersion  = "v1"
	crResource = "mikrotikrosestorages"
	crKind     = "MikrotikRoseStorage"

	defaultCRName = "mikrotik-rose-storage"

	// crWatchNamespaceFile is the standard in-cluster service-account
	// namespace projection, used as the default watch namespace.
	crWatchNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

	// maxCRBackoff bounds the watch-retry backoff.
	maxCRBackoff = 30 * time.Second

	// initialCRSyncTimeout bounds the startup list/watch of the CR. If the
	// API server is unreachable at startup the driver still boots with the
	// env bootstrap config and the watch loop retries in the background.
	initialCRSyncTimeout = 30 * time.Second

	// RouterOS transport selection: "ssh" (default) or "api".
	fieldTransport = "transport"
)

// ConfigHolder holds the driver's *Config behind an atomic pointer so the CR
// watcher can hot-reload configuration without restarting the driver or
// dropping in-flight RPCs. Config itself is treated as immutable: the watcher
// builds a new Config on every change and swaps the pointer.
type ConfigHolder struct {
	p atomic.Pointer[Config]
}

// NewConfigHolder returns a holder seeded with cfg.
func NewConfigHolder(cfg *Config) *ConfigHolder {
	h := &ConfigHolder{}
	h.p.Store(cfg)
	return h
}

// Get returns the current configuration snapshot.
func (h *ConfigHolder) Get() *Config { return h.p.Load() }

// Set atomically replaces the configuration.
func (h *ConfigHolder) Set(cfg *Config) { h.p.Store(cfg) }

// applyCR merges a MikrotikRoseStorage CR's spec onto a base config and
// returns a NEW config; the base is not modified. Non-empty CR values win
// over the env bootstrap; unset/empty CR values fall through to the base.
//
// CR spec fields (manifests/crds/mikrotik-rose-storage-crd.yaml):
// host, port, user, password, storage, subvol, namePrefix, targetPortal,
// nvmeTCPPort, fsType, transport, nfsStorage, nfsExportRoot, nfsSubvol,
// nfsMountOptions.
func applyCR(base *Config, obj *unstructured.Unstructured) *Config {
	next := *base // value copy; Config is immutable once built

	str := func(field string, dst *string) {
		if v, found, err := unstructured.NestedString(obj.Object, "spec", field); err == nil && found && v != "" {
			*dst = v
		}
	}
	str("host", &next.Host)
	str("user", &next.User)
	str("password", &next.Password)
	str("storage", &next.Storage)
	str("subvol", &next.Subvol)
	str("namePrefix", &next.Prefix)
	str("targetPortal", &next.TargetPortal)
	str("fsType", &next.FSType)
	str("transport", &next.Transport)
	str("nfsStorage", &next.NFSStorage)
	str("nfsExportRoot", &next.NFSExportRoot)
	str("nfsSubvol", &next.NFSSubvol)
	str("nfsMountOptions", &next.NFSMountOptions)

	if v, found, err := unstructured.NestedInt64(obj.Object, "spec", "port"); err == nil && found && v > 0 && v <= 65535 {
		next.Port = int(v)
	}
	if v, found, err := unstructured.NestedInt64(obj.Object, "spec", "nvmeTCPPort"); err == nil && found && v > 0 && v <= 65535 {
		next.NVMeTCPPort = int(v)
	}

	NormalizeConfig(&next)
	return &next
}

// NormalizeConfig applies the same invariants LoadConfig enforces for env
// sourcing: TargetPortal falls back to host:3260 when unset, NVMeTCPPort
// falls back to 4420, and Transport falls back to "ssh".
func NormalizeConfig(cfg *Config) {
	if cfg.NVMeTCPPort <= 0 || cfg.NVMeTCPPort > 65535 {
		cfg.NVMeTCPPort = defaultNVMeTCPPort
	}
	if cfg.TargetPortal == "" && cfg.Host != "" {
		cfg.TargetPortal = fmt.Sprintf("%s:%d", cfg.Host, defaultISCSIPort)
	}
	if cfg.Transport == "" {
		cfg.Transport = TransportSSH
	}
}

// crWatcher watches the single MikrotikRoseStorage CR and hot-reloads the
// driver configuration when it changes. It runs in both controller and node
// modes. A watch failure (RBAC, API unavailable) is logged and retried with
// exponential backoff; the last known-good config stays in effect meanwhile.
type crWatcher struct {
	holder   *ConfigHolder
	dyn      dynamic.Interface
	gvr      schema.GroupVersionResource
	ns       string
	name     string
	validate func(*Config) error
	onSwap   func()
}

// newCRWatcher builds the in-cluster dynamic client and resolves the watch
// target. It returns an error when CR watching is unavailable (disabled via
// MIKROTIK_CR_ENABLED=false, or not running in a cluster); callers should
// then fall back to env-only configuration.
//
// validate (optional) is run against every merged config; a failed validation
// rejects the change and keeps the previous config. onSwap (optional) is
// called after a successful swap (both modes use it to drop the cached
// RouterOS connection and target-name cache so the next command dials fresh
// with new credentials).
func newCRWatcher(holder *ConfigHolder, validate func(*Config) error, onSwap func()) (*crWatcher, error) {
	if v := os.Getenv("MIKROTIK_CR_ENABLED"); v == "false" || v == "0" {
		return nil, errors.New("CR watching disabled via MIKROTIK_CR_ENABLED")
	}
	restCfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("in-cluster config unavailable: %w", err)
	}
	dyn, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("building dynamic client: %w", err)
	}

	ns := os.Getenv("MIKROTIK_CR_NAMESPACE")
	if ns == "" {
		ns = serviceAccountNamespace()
	}
	name := os.Getenv("MIKROTIK_CR_NAME")
	if name == "" {
		name = defaultCRName
	}

	return &crWatcher{
		holder:   holder,
		dyn:      dyn,
		gvr:      schema.GroupVersionResource{Group: crGroup, Version: crVersion, Resource: crResource},
		ns:       ns,
		name:     name,
		validate: validate,
		onSwap:   onSwap,
	}, nil
}

func serviceAccountNamespace() string {
	if b, err := os.ReadFile(crWatchNamespaceFile); err == nil {
		if ns := string(b); ns != "" {
			return ns
		}
	}
	return "default"
}

// syncInitial performs one bounded list to pick up the CR at startup (if it
// exists). It is best-effort: errors are returned for the caller to log, and
// run() keeps retrying afterwards.
func (w *crWatcher) syncInitial(ctx context.Context) error {
	list, err := w.dyn.Resource(w.gvr).Namespace(w.ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("listing %s.%s in namespace %q: %w", crResource, crGroup, w.ns, err)
	}
	for i := range list.Items {
		if list.Items[i].GetName() == w.name {
			w.apply(&list.Items[i])
			return nil
		}
	}
	logrus.WithFields(logrus.Fields{"namespace": w.ns, "name": w.name}).Info(
		"MikrotikRoseStorage CR not found; using environment bootstrap config")
	return nil
}

// run watches the CR forever (until ctx is cancelled), re-listing on any
// watch error or channel close, with exponential backoff between attempts.
func (w *crWatcher) run(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		hadEvent, err := w.watchOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			logrus.WithError(err).Warn("watching MikrotikRoseStorage CR failed; retrying")
		}
		if hadEvent {
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < maxCRBackoff {
			backoff *= 2
		}
	}
}

// watchOnce lists the CR (re-establishing state and picking up any change
// that happened while disconnected), then streams watch events. It returns
// whether at least one event was seen and the terminal error, if any.
func (w *crWatcher) watchOnce(ctx context.Context) (bool, error) {
	ri := w.dyn.Resource(w.gvr).Namespace(w.ns)

	list, err := ri.List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, fmt.Errorf("listing %s.%s: %w", crResource, crGroup, err)
	}
	hadEvent := false
	for i := range list.Items {
		if list.Items[i].GetName() == w.name {
			w.apply(&list.Items[i])
			hadEvent = true
			break
		}
	}

	watcher, err := ri.Watch(ctx, metav1.ListOptions{ResourceVersion: list.GetResourceVersion()})
	if err != nil {
		return hadEvent, fmt.Errorf("watching %s.%s: %w", crResource, crGroup, err)
	}
	defer watcher.Stop()

	for {
		select {
		case <-ctx.Done():
			return hadEvent, ctx.Err()
		case ev, ok := <-watcher.ResultChan():
			if !ok {
				return hadEvent, errors.New("watch channel closed")
			}
			obj, ok := ev.Object.(*unstructured.Unstructured)
			if !ok || obj.GetName() != w.name {
				continue
			}
			switch ev.Type {
			case watch.Added, watch.Modified:
				w.apply(obj)
				hadEvent = true
			case watch.Deleted:
				logrus.WithFields(logrus.Fields{"namespace": w.ns, "name": w.name}).Warn(
					"MikrotikRoseStorage CR deleted; keeping last known configuration")
			}
		}
	}
}

// apply merges a CR change into the holder, validates it, and swaps. An
// invalid change is rejected (previous config kept) so a bad CR edit cannot
// take the driver down.
func (w *crWatcher) apply(obj *unstructured.Unstructured) {
	merged := applyCR(w.holder.Get(), obj)
	if w.validate != nil {
		if err := w.validate(merged); err != nil {
			logrus.WithError(err).Error(
				"MikrotikRoseStorage CR change rejected; keeping previous configuration")
			return
		}
	}
	w.holder.Set(merged)
	if w.onSwap != nil {
		w.onSwap()
	}
	// Log the non-secret fields only.
	logrus.WithFields(logrus.Fields{
		"host":      merged.Host,
		"user":      merged.User,
		"port":      merged.Port,
		"transport": merged.Transport,
		"prefix":    merged.Prefix,
		"portal":    merged.TargetPortal,
	}).Info("MikrotikRoseStorage CR applied; configuration hot-reloaded")
}
