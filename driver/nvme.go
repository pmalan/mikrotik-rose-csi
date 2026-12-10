package driver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
)

// This file implements the node-side NVMe-oF/TCP host operations: connecting
// to a RouterOS NVMe-oF/TCP subsystem by writing connect options to
// /dev/nvme-fabrics, disconnecting via the sysfs delete_controller attribute,
// and discovering the block device by matching the subsystem NQN.
//
// Unlike the iSCSI path (which shells out to iscsiadm), everything here is
// plain sysfs/procfs file I/O — RHCOS nodes ship no nvme-cli, and the kernel
// fabrics interface needs no userspace helper. All of these operations require
// a privileged container (the node DaemonSet runs privileged on purpose and
// already mounts host /dev).
//
// Kernel quirk (E2E-verified on RHCOS 10): this kernel's fabrics interface
// accepts "transport=tcp" but REJECTS the upstream-documented "trtype=tcp"
// option name ("unknown parameter or missing value 'trtype=tcp'" in dmesg).
// connectOptions tries the canonical trtype= form first and falls back to
// transport= so the driver works on both old and new kernels.

var (
	// nvmeFabricsPath is the kernel fabrics controller-creation interface.
	// A package variable so tests can point it at a fake file.
	nvmeFabricsPath = "/dev/nvme-fabrics"

	// sysNVMeDir is the sysfs class directory holding one entry per NVMe
	// controller (nvme0, nvme1, ...). Package variable for tests.
	sysNVMeDir = "/sys/class/nvme"

	// blockDevDir is where kernel block device nodes live. Package variable
	// for tests.
	blockDevDir = "/dev"
)

// connectOptions builds the option string written to /dev/nvme-fabrics to
// create a controller. keyTrtype selects the option name for the transport:
// "trtype" (upstream kernels) or "transport" (RHCOS 6.12 kernel, verified
// live — it rejects trtype= outright).
func connectOptions(keyTrtype, nqn, traddr string, port int) string {
	return fmt.Sprintf("%s=tcp,traddr=%s,trsvcid=%d,nqn=%s", keyTrtype, traddr, port, nqn)
}

// nvmeControllerFor returns the sysfs controller name (e.g. "nvme0") whose
// subsystem NQN matches, or "" when no controller is connected for the NQN.
func nvmeControllerFor(nqn string) string {
	matches, err := filepath.Glob(filepath.Join(sysNVMeDir, "nvme[0-9]*"))
	if err != nil {
		return ""
	}
	for _, dir := range matches {
		data, err := os.ReadFile(filepath.Join(dir, "subsysnqn"))
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(data)) == nqn {
			return filepath.Base(dir)
		}
	}
	return ""
}

// ensureNVMeSession connects the kernel NVMe controller for the given NQN if
// one is not already connected, and waits for it to appear in sysfs.
func ensureNVMeSession(ctx context.Context, nqn, traddr string, port int) error {
	if ctrl := nvmeControllerFor(nqn); ctrl != "" {
		return nil
	}

	// Try the canonical upstream option name first, then the RHCOS variant.
	// A rejected write leaves no controller behind (verified), so retrying is
	// safe.
	var firstErr error
	for _, key := range []string{"trtype", "transport"} {
		err := writeFabrics(nvmeFabricsPath, connectOptions(key, nqn, traddr, port))
		if err == nil {
			firstErr = nil
			break
		}
		if firstErr == nil {
			firstErr = err
		}
		logrus.WithError(err).WithField("nqn", nqn).Debug("NVMe-oF/TCP connect attempt failed; trying alternative option name")
	}
	if firstErr != nil {
		return fmt.Errorf("NVMe-oF/TCP connect to %s via %s:%d: %w", nqn, traddr, port, firstErr)
	}

	// The controller appears in sysfs asynchronously once the connect write
	// is accepted; wait for it (same bounded pattern as the iSCSI path).
	deadline := time.Now().Add(deviceWaitTimeout)
	for {
		if ctrl := nvmeControllerFor(nqn); ctrl != "" {
			logrus.WithField("controller", ctrl).Debug("NVMe-oF/TCP controller connected")
			return nil
		}
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("waiting for NVMe controller of %s after connect", nqn)
}

// writeFabrics writes connect options to the kernel fabrics interface.
func writeFabrics(path, options string) error {
	return os.WriteFile(path, []byte(options+"\n"), 0o600)
}

// nvmeDisconnect deletes the kernel controller for the NQN, if one is
// connected. Idempotent: a missing controller is success.
func nvmeDisconnect(ctx context.Context, nqn string) error {
	_ = ctx // controller teardown is synchronous in the kernel
	ctrl := nvmeControllerFor(nqn)
	if ctrl == "" {
		return nil
	}
	path := filepath.Join(sysNVMeDir, ctrl, "delete_controller")
	if err := os.WriteFile(path, []byte("1\n"), 0o600); err != nil {
		return fmt.Errorf("deleting NVMe controller %s for %s: %w", ctrl, nqn, err)
	}
	return nil
}

// findNVMeDevice locates the block device backing an NVMe-oF/TCP subsystem by
// matching the controller's subsysnqn in sysfs, then selecting the whole-disk
// namespace block device of that controller. Partition entries (the RouterOS
// LUN can carry a partition table, same as the iSCSI path) are filtered out
// with the same isPartition helper.
func findNVMeDevice(ctx context.Context, nqn string) (string, error) {
	ctrl := nvmeControllerFor(nqn)
	if ctrl == "" {
		return "", fmt.Errorf("no NVMe controller connected for NQN %s (checked %s)", nqn, sysNVMeDir)
	}
	// Namespace block devices of controller "nvme0" are named nvme0n1,
	// nvme0n2, ...; the glob is anchored on the full controller name so
	// nvme1 does not match nvme10's namespaces.
	entries, err := filepath.Glob(filepath.Join(sysBlockDir, ctrl+"n[0-9]*"))
	if err != nil {
		return "", fmt.Errorf("scanning %s for %s namespaces: %w", sysBlockDir, ctrl, err)
	}

	var matches []string
	for _, entry := range entries {
		base := filepath.Base(entry)
		if isPartition(entry) {
			continue
		}
		// The sysfs block entry exists as soon as the kernel registers the
		// namespace; require the /dev node too so callers never get a path
		// that does not exist yet (udev lag).
		if _, err := os.Stat(filepath.Join(blockDevDir, base)); err == nil {
			matches = append(matches, filepath.Join(blockDevDir, base))
		}
	}

	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return "", fmt.Errorf("no block device found for NVMe-oF/TCP NQN %s (controller %s connected)", nqn, ctrl)
	default:
		return "", fmt.Errorf("multiple block devices match NVMe-oF/TCP NQN %s: %v", nqn, matches)
	}
}
