package driver

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc"
)

// StartController runs the driver in controller mode until SIGINT/SIGTERM.
func StartController() error { return runServer("controller") }

// StartNode runs the driver in node mode until SIGINT/SIGTERM.
func StartNode() error { return runServer("node") }

func runServer(mode string) error {
	logrus.SetFormatter(&logrus.TextFormatter{FullTimestamp: true})

	envCfg, err := LoadConfig()
	if err != nil {
		return err
	}
	// The MikrotikRoseStorage CR is the configuration source of truth; the
	// env-derived config above is the bootstrap/fallback. holder.Get() always
	// reflects the latest accepted configuration.
	holder := NewConfigHolder(envCfg)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Build the endpoint and gRPC server first so the CR watcher can hook
	// the controller's RouterOS client for connection invalidation on
	// hot-reload.
	endpoint := holder.Get().Endpoint
	if ep := os.Getenv("CSI_ENDPOINT"); ep != "" {
		endpoint = ep
	}
	if err := os.MkdirAll(filepath.Dir(endpoint), 0o750); err != nil {
		return err
	}
	// Remove a stale socket left behind by a previous run.
	if err := os.Remove(endpoint); err != nil && !os.IsNotExist(err) {
		return err
	}

	lis, err := net.Listen("unix", endpoint)
	if err != nil {
		return err
	}

	grpcServer := grpc.NewServer()
	csi.RegisterIdentityServer(grpcServer, newIdentityServer(holder))
	var onSwap func()
	var cs *controllerServer // controller mode only; nil in node mode
	switch mode {
	case "controller":
		cs = newControllerServer(holder)
		csi.RegisterControllerServer(grpcServer, cs)
		// Drop the cached RouterOS connection and any discovered target
		// names on every config swap so credential or host changes in the
		// CR take effect on the next command.
		onSwap = func() {
			cs.mt.Invalidate()
			cs.targets.clear()
		}
		logrus.WithFields(logrus.Fields{"endpoint": endpoint, "version": Version}).Info("Mikrotik Rose CSI controller starting")
	case "node":
		ns := newNodeServer(holder)
		csi.RegisterNodeServer(grpcServer, ns)
		// Node attach discovers target names from the router, so a config
		// swap must drop both the cached connection and the name cache too.
		onSwap = func() {
			ns.mt.Invalidate()
			ns.targets.clear()
		}
		logrus.WithFields(logrus.Fields{"endpoint": endpoint, "version": Version}).Info("Mikrotik Rose CSI node starting")
	default:
		return fmt.Errorf("unknown driver mode %q (expected controller or node)", mode)
	}

	// Start the CR watcher (best-effort: outside a cluster or with
	// MIKROTIK_CR_ENABLED=false the driver runs env-only). The initial list
	// is bounded and synchronous so startup validation sees CR-supplied
	// values; the watch loop then hot-reloads on every change.
	var validate func(*Config) error
	if mode == "controller" {
		validate = func(c *Config) error { return c.ValidateController() }
	} else {
		validate = func(c *Config) error { return c.ValidateNode() }
	}
	if watcher, err := newCRWatcher(holder, validate, onSwap); err != nil {
		logrus.WithError(err).Info("MikrotikRoseStorage CR watch unavailable; using environment config only")
	} else {
		syncCtx, cancel := context.WithTimeout(ctx, initialCRSyncTimeout)
		syncErr := watcher.syncInitial(syncCtx)
		cancel()
		if syncErr != nil {
			logrus.WithError(syncErr).Warn("initial MikrotikRoseStorage CR fetch failed; will keep retrying")
		}
		go watcher.run(ctx)
	}

	// Validate the (possibly CR-merged) config; fail fast as before.
	if err := validate(holder.Get()); err != nil {
		return err
	}

	// Controller-only: heal capacity-registry drift against the router's
	// subvolume table. Runs in the background after the initial CR sync so
	// the pool-fs gate sees CR-supplied values; best-effort (a failed
	// reconcile is logged, never fatal — the next startup retries).
	if cs != nil {
		go cs.startupRegistryReconcile(ctx)
	}

	errCh := make(chan error, 1)
	go func() {
		err := grpcServer.Serve(lis)
		if err != nil && err != grpc.ErrServerStopped {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			return err
		}
		return nil
	case <-ctx.Done():
		logrus.Info("shutdown signal received")
		grpcServer.GracefulStop()
		return nil
	}
}
