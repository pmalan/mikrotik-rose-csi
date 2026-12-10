// Package conformance_test runs the upstream CSI spec conformance suite
// (github.com/kubernetes-csi/csi-test, package pkg/sanity — the same suite
// behind the csi-sanity binary) against a live mikrotik-rose-csi driver.
//
// It validates the gRPC surface itself (Identity / Controller / Node service
// semantics: capability reporting, idempotency, error codes, ListSnapshots /
// CreateSnapshot / DeleteSnapshot, NodeStage/Unstage/Publish/Unpublish
// ordering) — complementary to the cluster-level suites in e2e/access-modes
// and e2e/live-migration, which exercise the driver through Kubernetes.
//
// The suite is skipped unless the driver sockets are provided:
//
//	CSI_CONFORMANCE_NODE_ADDRESS       unix:///path/to/node.sock
//	CSI_CONFORMANCE_CONTROLLER_ADDRESS unix:///path/to/controller.sock
//
// run-test.sh starts the driver processes and sets these; they can also be
// pointed at sockets exported by an out-of-tree driver instance.
//
// Optional knobs (all read by this file):
//
//	CSI_CONFORMANCE_PROTOCOL          SC "protocol" parameter for CreateVolume
//	                                  (default: unset → driver default iscsi;
//	                                   set to nvme-tcp to conform the NVMe path)
//	CSI_CONFORMANCE_VOLUME_SIZE       TestVolumeSize in bytes (default 1 GiB)
//	CSI_CONFORMANCE_IDEMPOTENT_COUNT  idempotency repeat count (default 10)
package conformance_test

import (
	"errors"
	"os"
	"strconv"
	"syscall"
	"testing"

	"github.com/kubernetes-csi/csi-test/v5/pkg/sanity"
)

func envInt(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return def
		}
		return n
	}
	return def
}

func TestConformance(t *testing.T) {
	nodeAddr := os.Getenv("CSI_CONFORMANCE_NODE_ADDRESS")
	ctrlAddr := os.Getenv("CSI_CONFORMANCE_CONTROLLER_ADDRESS")
	if nodeAddr == "" && ctrlAddr == "" {
		t.Skip("set CSI_CONFORMANCE_NODE_ADDRESS and/or CSI_CONFORMANCE_CONTROLLER_ADDRESS (see e2e/conformance/run-test.sh)")
	}
	if nodeAddr == "" {
		nodeAddr = ctrlAddr
	}
	if ctrlAddr == "" {
		ctrlAddr = nodeAddr
	}
	t.Logf("node address: %s, controller address: %s", nodeAddr, ctrlAddr)

	config := sanity.NewTestConfig()
	config.Address = nodeAddr
	config.ControllerAddress = ctrlAddr
	config.TestVolumeSize = int64(envInt("CSI_CONFORMANCE_VOLUME_SIZE", 1<<30))
	config.IdempotentCount = envInt("CSI_CONFORMANCE_IDEMPOTENT_COUNT", 10)

	// The driver's transport selection is a CreateVolume parameter ("protocol").
	// Leave it unset to conform the default (iscsi) path.
	if proto := os.Getenv("CSI_CONFORMANCE_PROTOCOL"); proto != "" {
		config.TestVolumeParameters = map[string]string{"protocol": proto}
	}

	// Keep the mount/staging paths out of the way of any concurrent runs.
	suffix := sanity.PseudoUUID()
	config.TargetPath = os.TempDir() + "/csi-conformance-target-" + suffix
	config.StagingPath = os.TempDir() + "/csi-conformance-staging-" + suffix

	// The default teardown only removes the (empty) target directory; a
	// mount-mode driver leaves the target subdirectory and the staging mount
	// point behind, which makes the NEXT test's Setup Mkdir fail with EEXIST
	// and cascades through the whole suite. Remove everything instead,
	// unmounting the staging path first if a failed test left it mounted.
	config.RemoveTargetPath = func(path string) error { return os.RemoveAll(path) }
	config.RemoveStagingPath = func(path string) error {
		if err := syscall.Unmount(path, syscall.MNT_DETACH); err != nil &&
			!errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOENT) {
			return err
		}
		return os.RemoveAll(path)
	}

	sanity.Test(t, config)
}
