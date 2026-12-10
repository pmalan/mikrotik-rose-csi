package driver

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// The capacity registry is a SEPARATE CRD from the config CR: the config CR
// (MikrotikRoseStorage) stays purely configuration, while the registry
// (MikrotikRoseCapacityRegistry) holds driver-owned observed state — the
// soft capacity accounting for NFS volumes, which have NO disk-table entry
// for the driver to query (see the CRD design comments in
// manifests/crds/mikrotik-rose-capacity-registry-crd.yaml).
//
// Semantics (approved design): driver-side SOFT accounting with warn
// semantics — no hard limit. The registry is maintained by CONTROLLER mode
// only; node mode never reads or writes it (node-side stats stay
// statfs-based). Drift is tolerable: a startup reconcile heals it, and every
// consumer treats "0 / unknown" as "cannot enforce".
const (
	registryResource      = "mikrotikrosecapacityregistries"
	defaultRegistryCRName = "nfs-capacity"
)

// registryConflictRetries bounds the refetch-and-retry loop on 409 Conflict.
// The controller is a single writer (mutex-guarded), so conflicts are rare;
// the bound keeps a pathological retry storm from spinning forever.
const registryConflictRetries = 5

// capacityRegistry tracks NFS volume capacity in the status of a
// MikrotikRoseCapacityRegistry CR. It is best-effort by construction: when
// the dynamic client is unavailable (outside a cluster, or
// MIKROTIK_CR_ENABLED=false) the registry runs in "degraded" mode — every
// operation is a no-op and size() reports 0 (unknown), which callers already
// treat as "cannot enforce".
type capacityRegistry struct {
	mu   sync.Mutex
	dyn  dynamic.Interface
	gvr  schema.GroupVersionResource
	ns   string
	name string
}

// newCapacityRegistry returns a registry backed by an in-cluster dynamic
// client, or a degraded (no-op) registry when cluster access is unavailable.
// It never fails startup: NFS capacity accounting is an enhancement, and the
// driver must run outside a cluster (run-driver.sh) exactly as before.
func newCapacityRegistry() *capacityRegistry {
	r := &capacityRegistry{
		gvr: schema.GroupVersionResource{Group: crGroup, Version: crVersion, Resource: registryResource},
	}
	name := os.Getenv("MIKROTIK_REGISTRY_CR_NAME")
	if name == "" {
		name = defaultRegistryCRName
	}
	r.name = name

	ns := os.Getenv("MIKROTIK_CR_NAMESPACE")
	if ns == "" {
		ns = serviceAccountNamespace()
	}
	r.ns = ns

	if v := os.Getenv("MIKROTIK_CR_ENABLED"); v == "false" || v == "0" {
		logrus.Info("capacity registry disabled via MIKROTIK_CR_ENABLED; NFS capacity accounting degraded to soft (unknown sizes)")
		return r
	}
	restCfg, err := rest.InClusterConfig()
	if err != nil {
		logrus.WithError(err).Info("in-cluster config unavailable; capacity registry degraded (NFS sizes will be reported as unknown)")
		return r
	}
	dyn, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		logrus.WithError(err).Info("building dynamic client failed; capacity registry degraded")
		return r
	}
	r.dyn = dyn
	return r
}

// enabled reports whether the registry has a working API client.
func (r *capacityRegistry) enabled() bool { return r != nil && r.dyn != nil }

// ensureCR creates the registry object if it is absent. It is idempotent and
// self-healing: an AlreadyExists error is success, and a deleted object is
// recreated on the next startup (or next NotFound-driven retry).
func (r *capacityRegistry) ensureCR(ctx context.Context) error {
	if !r.enabled() {
		return nil
	}
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": crGroup + "/" + crVersion,
		"kind":       "MikrotikRoseCapacityRegistry",
		"metadata": map[string]interface{}{
			"name":      r.name,
			"namespace": r.ns,
		},
		// spec is reserved/empty for now; all driver-managed data lives in
		// status (k8s convention: observed state).
		"spec": map[string]interface{}{},
	}}
	_, err := r.dyn.Resource(r.gvr).Namespace(r.ns).Create(ctx, obj, metav1.CreateOptions{})
	switch {
	case err == nil:
		logrus.WithFields(logrus.Fields{"namespace": r.ns, "name": r.name}).Info("capacity registry CR created")
		return nil
	case apierrors.IsAlreadyExists(err):
		return nil
	default:
		return fmt.Errorf("ensuring capacity registry CR %s/%s: %w", r.ns, r.name, err)
	}
}

// record upserts the capacity of an NFS volume into status.volumes and keeps
// status.totalBytes in sync. Duplicated by the mutex: callers may invoke it
// from concurrent gRPC handler goroutines.
func (r *capacityRegistry) record(ctx context.Context, volumeID, slot string, capacity int64) error {
	if !r.enabled() {
		return nil
	}
	return r.mutateStatus(ctx, func(cur *unstructured.Unstructured) {
		vols := registryEntries(cur)
		entry := map[string]interface{}{
			"volumeID":      volumeID,
			"slot":          slot,
			"capacityBytes": capacity,
		}
		replaced := false
		for i, v := range vols {
			if e, ok := v.(map[string]interface{}); ok && e["volumeID"] == volumeID {
				vols[i] = entry
				replaced = true
				break
			}
		}
		if !replaced {
			vols = append(vols, entry)
		}
		registrySetEntries(cur, vols)
	})
}

// forget drops a volume's entry from status.volumes and recomputes the total.
func (r *capacityRegistry) forget(ctx context.Context, volumeID string) error {
	if !r.enabled() {
		return nil
	}
	return r.mutateStatus(ctx, func(cur *unstructured.Unstructured) {
		vols := registryEntries(cur)
		kept := vols[:0:0]
		for _, v := range vols {
			if e, ok := v.(map[string]interface{}); ok && e["volumeID"] == volumeID {
				continue
			}
			kept = append(kept, v)
		}
		registrySetEntries(cur, kept)
	})
}

// size returns the recorded capacity for volumeID, or 0 (unknown) when the
// registry is degraded, the volume is not recorded, or the API call fails.
// Callers treat 0 as "cannot enforce" — the same lenient path the disk-table
// size query already uses.
func (r *capacityRegistry) size(ctx context.Context, volumeID string) int64 {
	if !r.enabled() {
		return 0
	}
	cur, err := r.get(ctx)
	if err != nil {
		logrus.WithError(err).WithField("volume_id", volumeID).
			Warn("reading capacity registry failed; treating size as unknown")
		return 0
	}
	for _, v := range registryEntries(cur) {
		if e, ok := v.(map[string]interface{}); ok && e["volumeID"] == volumeID {
			if n, ok := int64Field(e["capacityBytes"]); ok {
				return n
			}
			return 0
		}
	}
	return 0
}

// snapshotTotal returns the registry's status.totalBytes (0 when degraded or
// unreadable). Used for the soft-accounting warn log line.
func (r *capacityRegistry) snapshotTotal(ctx context.Context) int64 {
	if !r.enabled() {
		return 0
	}
	cur, err := r.get(ctx)
	if err != nil {
		logrus.WithError(err).Warn("reading capacity registry total failed")
		return 0
	}
	n, _ := int64Field(registryStatus(cur)["totalBytes"])
	return n
}

// reconcile heals drift between the registry and the router: registry entries
// whose subvolume is gone from the router are dropped; router
// subvolumes missing from the registry are added with capacity 0 (unknown).
// routerSlots are the BARE subvolume names (RouterOS name= matching compares
// the last path element), i.e. the driver's slot names.
//
// Runs best-effort at controller startup only — under soft accounting the
// drift this heals is tolerable, so a failed reconcile is logged, never fatal.
func (r *capacityRegistry) reconcile(ctx context.Context, routerSlots []string) error {
	if !r.enabled() {
		return nil
	}
	want := make(map[string]bool, len(routerSlots))
	for _, s := range routerSlots {
		want[s] = true
	}
	return r.mutateStatus(ctx, func(cur *unstructured.Unstructured) {
		vols := registryEntries(cur)
		kept := vols[:0:0]
		seen := make(map[string]bool, len(vols))
		for _, v := range vols {
			e, ok := v.(map[string]interface{})
			if !ok {
				continue
			}
			slot, _ := e["slot"].(string)
			if want[slot] {
				seen[slot] = true
				kept = append(kept, v)
			} else {
				logrus.WithField("slot", slot).Info("capacity registry: dropping entry whose subvolume is gone from the router")
			}
		}
		for _, s := range routerSlots {
			if !seen[s] {
				// Capacity 0 = unknown: the registry cannot infer sizes it
				// never observed; CreateSnapshot's SizeBytes stays lenient.
				logrus.WithField("slot", s).Info("capacity registry: adding router subvolume missing from the registry")
				kept = append(kept, map[string]interface{}{
					"volumeID":      "",
					"slot":          s,
					"capacityBytes": int64(0),
				})
			}
		}
		registrySetEntries(cur, kept)
		registryStatus(cur)["lastReconciled"] = time.Now().UTC().Format(time.RFC3339)
	})
}

// mutateStatus runs the read-modify-write-update cycle against the registry
// CR's status subresource, retrying on 409 Conflict (refetch → re-apply →
// update) and recreating the object if it was deleted mid-flight. All
// mutating operations serialize on the registry mutex.
func (r *capacityRegistry) mutateStatus(ctx context.Context, mutate func(cur *unstructured.Unstructured)) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	var lastErr error
	for attempt := 0; attempt < registryConflictRetries; attempt++ {
		cur, err := r.get(ctx)
		if err != nil {
			if apierrors.IsNotFound(err) {
				// Self-heal: the object was deleted underneath us.
				if cerr := r.ensureCR(ctx); cerr != nil {
					return cerr
				}
				continue
			}
			return err
		}
		mutate(cur)
		_, err = r.dyn.Resource(r.gvr).Namespace(r.ns).UpdateStatus(ctx, cur, metav1.UpdateOptions{})
		if err == nil {
			return nil
		}
		if apierrors.IsConflict(err) {
			lastErr = err
			continue
		}
		if apierrors.IsNotFound(err) {
			if cerr := r.ensureCR(ctx); cerr != nil {
				return cerr
			}
			lastErr = err
			continue
		}
		return fmt.Errorf("updating capacity registry status: %w", err)
	}
	return fmt.Errorf("capacity registry status update kept conflicting after %d attempts: %w", registryConflictRetries, lastErr)
}

// get fetches the registry object.
func (r *capacityRegistry) get(ctx context.Context) (*unstructured.Unstructured, error) {
	obj, err := r.dyn.Resource(r.gvr).Namespace(r.ns).Get(ctx, r.name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("getting capacity registry CR %s/%s: %w", r.ns, r.name, err)
	}
	return obj, nil
}

// registryEntries returns status.volumes as a mutable slice, creating the
// status map when absent.
func registryEntries(cur *unstructured.Unstructured) []interface{} {
	status := registryStatus(cur)
	if _, found, err := unstructured.NestedSlice(status, "volumes"); err != nil || !found {
		// NestedSlice fails on a non-slice value too; reset defensively.
		if err := unstructured.SetNestedSlice(status, []interface{}{}, "volumes"); err != nil {
			logrus.WithError(err).Error("capacity registry: cannot initialize status.volumes")
		}
	}
	vols, _, _ := unstructured.NestedSlice(status, "volumes")
	return vols
}

// registrySetEntries writes status.volumes and keeps status.totalBytes in
// sync (sum of the recorded capacities; entries with unknown capacity simply
// contribute 0).
func registrySetEntries(cur *unstructured.Unstructured, vols []interface{}) {
	if err := unstructured.SetNestedSlice(cur.Object, vols, "status", "volumes"); err != nil {
		// Can only happen if status is not a map; the CRD schema guarantees
		// it is. Log and continue: the API server will reject a truly broken
		// object, and the soft semantics absorb it.
		logrus.WithError(err).Error("capacity registry: cannot set status.volumes")
	}
	var total int64
	for _, v := range vols {
		if e, ok := v.(map[string]interface{}); ok {
			if n, ok := int64Field(e["capacityBytes"]); ok {
				total += n
			}
		}
	}
	if err := unstructured.SetNestedField(cur.Object, total, "status", "totalBytes"); err != nil {
		logrus.WithError(err).Error("capacity registry: cannot set status.totalBytes")
	}
}

// registryStatus returns the object's status map, creating it when absent.
func registryStatus(cur *unstructured.Unstructured) map[string]interface{} {
	if cur.Object["status"] == nil {
		cur.Object["status"] = map[string]interface{}{}
	}
	status, ok := cur.Object["status"].(map[string]interface{})
	if !ok {
		cur.Object["status"] = map[string]interface{}{}
		return cur.Object["status"].(map[string]interface{})
	}
	return status
}

// int64Field coerces an unstructured numeric field (int64, float64, or
// json.Number-ish string) to int64.
func int64Field(v interface{}) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case float64:
		return int64(n), true
	case string:
		var out int64
		if _, err := fmt.Sscanf(n, "%d", &out); err == nil {
			return out, true
		}
	}
	return 0, false
}
