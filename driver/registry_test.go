package driver

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// registryGVR is the resource the capacity registry talks to; kept in sync
// with registry.go's registryResource constant.
func registryGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: crGroup, Version: crVersion, Resource: registryResource}
}

// registryObject builds a seed registry CR. Pass nil status entries to start
// from an empty registry.
func registryObject(t *testing.T, volumes []interface{}) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": crGroup + "/" + crVersion,
		"kind":       "MikrotikRoseCapacityRegistry",
		"metadata": map[string]interface{}{
			"name":      defaultRegistryCRName,
			"namespace": "default",
		},
	}}
	if volumes != nil {
		if err := unstructured.SetNestedSlice(obj.Object, volumes, "status", "volumes"); err != nil {
			t.Fatalf("seeding status.volumes: %v", err)
		}
	}
	return obj
}

// newTestRegistry builds a capacityRegistry backed by the fake dynamic client.
func newTestRegistry(t *testing.T, seed ...*unstructured.Unstructured) (*capacityRegistry, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	gvr := registryGVR()
	objs := make([]runtime.Object, 0, len(seed))
	for _, o := range seed {
		objs = append(objs, o)
	}
	fake := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{gvr: "MikrotikRoseCapacityRegistryList"},
		objs...)
	r := &capacityRegistry{dyn: fake, gvr: gvr, ns: "default", name: defaultRegistryCRName}
	return r, fake
}

// fetchVolumes reads back status.volumes from the fake tracker.
func fetchVolumes(t *testing.T, fake *dynamicfake.FakeDynamicClient) []interface{} {
	t.Helper()
	obj, err := fake.Resource(registryGVR()).Namespace("default").
		Get(context.Background(), defaultRegistryCRName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting registry CR: %v", err)
	}
	vols, _, _ := unstructured.NestedSlice(obj.Object, "status", "volumes")
	return vols
}

func fetchTotal(t *testing.T, fake *dynamicfake.FakeDynamicClient) int64 {
	t.Helper()
	obj, err := fake.Resource(registryGVR()).Namespace("default").
		Get(context.Background(), defaultRegistryCRName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting registry CR: %v", err)
	}
	n, _ := int64Field(obj.Object["status"].(map[string]interface{})["totalBytes"])
	return n
}

func TestCapacityRegistryRecordSizeForget(t *testing.T) {
	ctx := context.Background()
	r, fake := newTestRegistry(t, registryObject(t, nil))

	if err := r.record(ctx, "vol-1", "slot-a", 10<<30); err != nil {
		t.Fatalf("record vol-1: %v", err)
	}
	if err := r.record(ctx, "vol-2", "slot-b", 20<<30); err != nil {
		t.Fatalf("record vol-2: %v", err)
	}

	vols := fetchVolumes(t, fake)
	if len(vols) != 2 {
		t.Fatalf("status.volumes has %d entries, want 2", len(vols))
	}
	if got := fetchTotal(t, fake); got != 30<<30 {
		t.Fatalf("totalBytes = %d, want %d", got, 30<<30)
	}
	if got := r.size(ctx, "vol-1"); got != 10<<30 {
		t.Fatalf("size(vol-1) = %d, want %d", got, 10<<30)
	}
	// Unknown volumes report 0 = "cannot enforce".
	if got := r.size(ctx, "vol-3"); got != 0 {
		t.Fatalf("size(vol-3) = %d, want 0", got)
	}

	// Re-recording the same volume ID replaces in place (no duplicates).
	if err := r.record(ctx, "vol-1", "slot-a", 40<<30); err != nil {
		t.Fatalf("re-record vol-1: %v", err)
	}
	if got := fetchTotal(t, fake); got != 60<<30 {
		t.Fatalf("totalBytes after replace = %d, want %d", got, 60<<30)
	}
	if n := len(fetchVolumes(t, fake)); n != 2 {
		t.Fatalf("status.volumes has %d entries after replace, want 2", n)
	}

	if err := r.forget(ctx, "vol-1"); err != nil {
		t.Fatalf("forget vol-1: %v", err)
	}
	if got := r.size(ctx, "vol-1"); got != 0 {
		t.Fatalf("size after forget = %d, want 0", got)
	}
	if got := fetchTotal(t, fake); got != 20<<30 {
		t.Fatalf("totalBytes after forget = %d, want %d", got, 20<<30)
	}

	// Forgetting an unknown volume is a no-op, not an error.
	if err := r.forget(ctx, "vol-9"); err != nil {
		t.Fatalf("forget unknown: %v", err)
	}
	if n := len(fetchVolumes(t, fake)); n != 1 {
		t.Fatalf("status.volumes has %d entries, want 1", n)
	}
}

func TestCapacityRegistryReconcile(t *testing.T) {
	ctx := context.Background()
	seed := []interface{}{
		map[string]interface{}{"volumeID": "vol-a", "slot": "slot-a", "capacityBytes": int64(7 << 30)},
		map[string]interface{}{"volumeID": "", "slot": "slot-gone", "capacityBytes": int64(0)},
	}
	r, fake := newTestRegistry(t, registryObject(t, seed))

	// The router still has slot-a plus a new slot-new; slot-gone is gone.
	if err := r.reconcile(ctx, []string{"slot-a", "slot-new"}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	vols := fetchVolumes(t, fake)
	if len(vols) != 2 {
		t.Fatalf("status.volumes has %d entries after reconcile, want 2", len(vols))
	}
	seen := map[string]bool{}
	for _, v := range vols {
		e, ok := v.(map[string]interface{})
		if !ok {
			t.Fatalf("registry entry is not a map: %#v", v)
		}
		slot, _ := e["slot"].(string)
		seen[slot] = true
		if slot == "slot-gone" {
			t.Fatal("reconcile kept the entry whose subvolume is gone from the router")
		}
	}
	if !seen["slot-a"] || !seen["slot-new"] {
		t.Fatalf("reconcile lost or failed to add entries: %v", seen)
	}
	// Only slot-a carries a known capacity; slot-new was added as 0 (unknown).
	if got := fetchTotal(t, fake); got != 7<<30 {
		t.Fatalf("totalBytes = %d, want %d", got, 7<<30)
	}
	// lastReconciled must be stamped.
	obj, err := fake.Resource(registryGVR()).Namespace("default").
		Get(ctx, defaultRegistryCRName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting registry CR: %v", err)
	}
	status, _ := obj.Object["status"].(map[string]interface{})
	if ts, _ := status["lastReconciled"].(string); ts == "" {
		t.Fatal("reconcile did not stamp status.lastReconciled")
	}
}

func TestCapacityRegistryConflictRetry(t *testing.T) {
	ctx := context.Background()
	r, fake := newTestRegistry(t, registryObject(t, nil))

	// Inject exactly one 409 Conflict on the status update; everything after
	// falls through to the default tracker reaction.
	var conflicts int
	fake.PrependReactor("update", registryResource, func(action k8stesting.Action) (bool, runtime.Object, error) {
		if conflicts == 0 {
			conflicts++
			return true, nil, apierrors.NewConflict(
				schema.GroupResource{Resource: registryResource}, defaultRegistryCRName, nil)
		}
		return false, nil, nil
	})

	if err := r.record(ctx, "vol-1", "slot-a", 5<<30); err != nil {
		t.Fatalf("record after injected conflict: %v", err)
	}
	if conflicts != 1 {
		t.Fatalf("injected %d conflicts, want 1", conflicts)
	}
	if got := r.size(ctx, "vol-1"); got != 5<<30 {
		t.Fatalf("size = %d, want %d", got, 5<<30)
	}
}

func TestCapacityRegistryDeletedSelfHeal(t *testing.T) {
	ctx := context.Background()
	r, fake := newTestRegistry(t, registryObject(t, nil))

	// Delete the registry object underneath the driver.
	if err := fake.Tracker().Delete(registryGVR(), "default", defaultRegistryCRName); err != nil {
		t.Fatalf("deleting registry object: %v", err)
	}

	// The next mutating op must self-heal: ensureCR recreates, then the
	// mutation applies to the fresh object.
	if err := r.record(ctx, "vol-1", "slot-a", 3<<30); err != nil {
		t.Fatalf("record after object deletion: %v", err)
	}
	if got := r.size(ctx, "vol-1"); got != 3<<30 {
		t.Fatalf("size after self-heal = %d, want %d", got, 3<<30)
	}
}

func TestCapacityRegistryDegraded(t *testing.T) {
	// MIKROTIK_CR_ENABLED=false forces the degraded (no-op) registry — the
	// same path taken when in-cluster config is unavailable (run-driver.sh).
	t.Setenv("MIKROTIK_CR_ENABLED", "false")
	r := newCapacityRegistry()
	if r.enabled() {
		t.Fatal("degraded registry reports enabled")
	}
	ctx := context.Background()
	if err := r.ensureCR(ctx); err != nil {
		t.Fatalf("ensureCR: %v", err)
	}
	if err := r.record(ctx, "vol-1", "slot-a", 1<<30); err != nil {
		t.Fatalf("record: %v", err)
	}
	if err := r.forget(ctx, "vol-1"); err != nil {
		t.Fatalf("forget: %v", err)
	}
	if err := r.reconcile(ctx, []string{"slot-a"}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got := r.size(ctx, "vol-1"); got != 0 {
		t.Fatalf("degraded size = %d, want 0 (unknown)", got)
	}
	if got := r.snapshotTotal(ctx); got != 0 {
		t.Fatalf("degraded snapshotTotal = %d, want 0", got)
	}
}

func TestInt64Field(t *testing.T) {
	cases := []struct {
		in   interface{}
		want int64
		ok   bool
	}{
		{int64(42), 42, true},
		{float64(42), 42, true},
		{"42", 42, true},
		{"not-a-number", 0, false},
		{nil, 0, false},
	}
	for _, c := range cases {
		got, ok := int64Field(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("int64Field(%#v) = (%d, %v), want (%d, %v)", c.in, got, ok, c.want, c.ok)
		}
	}
}
