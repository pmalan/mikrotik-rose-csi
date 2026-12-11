/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/pmalan/mikrotik-rose-csi/driver"
	storagev1 "github.com/pmalan/mikrotik-rose-csi/operator/api/v1"
)

// probeTimeout bounds a single RouterOS connectivity probe. The driver's SSH
// dial timeout is 15s per attempt, so this leaves room for one retry while
// still failing a reconcile in bounded time.
const probeTimeout = 30 * time.Second

// probeCommand is the read-only RouterOS CLI command executed to verify
// router connectivity and credentials. /system/resource/print is available
// to any authenticated user on every RouterOS version we support.
const probeCommand = "/system/resource/print"

// MikrotikRoseStorageReconciler validates MikrotikRoseStorage CRs and
// reports the verdict on status.phase/status.message. It is a pure
// observer/validator: it never mutates the spec and never talks to the
// router except for the connectivity probe. The CSI driver's own watch loop
// (driver/crconfig.go) remains the config consumer; this operator gives
// cluster admins an early, queryable signal when a CR edit is invalid or
// the router becomes unreachable.
type MikrotikRoseStorageReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// probe verifies router connectivity for cfg. Injected in tests;
	// defaults to routerProbe when nil.
	probe func(ctx context.Context, cfg *driver.Config) error
}

// +kubebuilder:rbac:groups=storage.mikrotik.com,resources=mikrotikrosestorages,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.mikrotik.com,resources=mikrotikrosestorages/status,verbs=get;update;patch

// Reconcile validates the CR spec and reports the result on status.
func (r *MikrotikRoseStorageReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	instance := &storagev1.MikrotikRoseStorage{}
	if err := r.Get(ctx, req.NamespacedName, instance); err != nil {
		if apierrors.IsNotFound(err) {
			// CR deleted: nothing to validate, nothing to clean up
			// (the operator owns no cluster resources of its own).
			log.V(1).Info("MikrotikRoseStorage not found; ignoring")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	phase, message := r.evaluate(ctx, instance.Spec)

	// Only write status when it actually changed: an unconditional write
	// would bump resourceVersion on every reconcile and feed the watch
	// loop forever.
	if instance.Status.Phase == phase && instance.Status.Message == message {
		return ctrl.Result{}, nil
	}

	log.V(1).Info("updating MikrotikRoseStorage status", "phase", phase)
	instance.Status.Phase = phase
	instance.Status.Message = message
	if err := r.Status().Update(ctx, instance); err != nil {
		if apierrors.IsConflict(err) {
			// Someone else touched the CR; requeue to re-read and
			// re-evaluate against the fresh version.
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// evaluate converts the CR spec to a driver.Config, validates it, and probes
// the router when validation passes. It returns the status phase and a
// human-readable message. Validation runs BOTH the controller-mode and
// node-mode checks: the operator cannot tell which mode will consume the
// CR, and the config must be usable either way.
func (r *MikrotikRoseStorageReconciler) evaluate(ctx context.Context, spec storagev1.MikrotikRoseStorageSpec) (string, string) {
	cfg := convertSpecToDriverConfig(spec)

	if err := validateConfig(cfg); err != nil {
		return storagev1.PhaseInvalid, err.Error()
	}

	probe := r.probe
	if probe == nil {
		probe = routerProbe
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	if err := probe(probeCtx, cfg); err != nil {
		return storagev1.PhaseUnreachable, fmt.Sprintf("config is valid, but the router probe failed: %v", err)
	}

	return storagev1.PhaseValid, "config is valid and the router is reachable"
}

// validateConfig runs both driver-side validations and joins their errors so
// a single status message shows every problem with the CR.
func validateConfig(cfg *driver.Config) error {
	controllerErr := cfg.ValidateController()
	nodeErr := cfg.ValidateNode()
	return errors.Join(controllerErr, nodeErr)
}

// routerProbe is the default connectivity probe: it dials the router with
// the CR's credentials (through the driver's battle-tested SSH/API client)
// and runs one read-only command. A fresh client per probe keeps the
// operator stateless; probes only happen on CR events, so the router's
// login throttle is never at risk from steady-state operation.
func routerProbe(ctx context.Context, cfg *driver.Config) error {
	mc := driver.NewMikrotikClient(driver.NewConfigHolder(cfg))
	defer mc.Close() //nolint:errcheck // best-effort cleanup of the probe connection
	_, err := mc.Run(ctx, probeCommand)
	return err
}

// SetupWithManager sets up the controller with the Manager.
func (r *MikrotikRoseStorageReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&storagev1.MikrotikRoseStorage{}).
		Named("mikrotikrosestorage").
		Complete(r)
}
