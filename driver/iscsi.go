package driver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// This file implements the node-side host operations: iSCSI session
// management via iscsiadm, block device discovery, filesystem creation and
// mounting. All of these require a privileged container (the node DaemonSet
// runs privileged on purpose — see manifests/node/node-daemonset.yaml).

// runCommand executes a host command and returns its trimmed stdout. On
// failure the error includes the command and combined output.
func runCommand(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var out strings.Builder
	cmd.Stdout = &out
	var errOut strings.Builder
	cmd.Stderr = &errOut

	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("%s %s: %w (output: %s%s)",
			name, strings.Join(args, " "), err,
			strings.TrimSpace(out.String()), tail(errOut.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return " | stderr: " + s
}

// iscsiDiscovery returns the target IQNs the portal exposes, using
// sendtargets discovery.
func iscsiDiscovery(ctx context.Context, portal string) ([]string, error) {
	out, err := runCommand(ctx, "iscsiadm", "--mode", "discovery", "--type", "sendtargets", "--portal", portal)
	if err != nil {
		return nil, fmt.Errorf("iSCSI discovery against %s: %w", portal, err)
	}
	var iqns []string
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		// Line format: "<portal>,<lun> <iqn>"
		iqn := fields[len(fields)-1]
		if strings.HasPrefix(iqn, "iqn.") {
			iqns = append(iqns, iqn)
		}
	}
	return iqns, nil
}

// isNoMatch reports whether err from an iscsiadm query just means "no
// matching record or session exists". iscsiadm signals this with exit code
// 21 (ERR2_NO_MATCH); some builds instead exit non-zero with "No active
// sessions." on stderr.
func isNoMatch(err error) bool {
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 21 {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no match") ||
		strings.Contains(msg, "no such") ||
		strings.Contains(msg, "no active sessions")
}

// iscsiSessionActive reports whether iscsiadm has an active session to the
// target.
func iscsiSessionActive(ctx context.Context, iqn string) (bool, error) {
	out, err := runCommand(ctx, "iscsiadm", "--mode", "session")
	if err != nil {
		// No-session conditions simply mean we must log in.
		if isNoMatch(err) {
			return false, nil
		}
		return false, err
	}
	return strings.Contains(out, iqn), nil
}

// iscsiDiscoverTargets populates the initiator's node database with the
// targets available at the portal. `--mode node --login` requires an existing
// node record; without one iscsiadm fails with ERR2_NO_MATCH ("No records
// found"), so sendtargets discovery runs before the first login.
func iscsiDiscoverTargets(ctx context.Context, portal string) error {
	_, err := runCommand(ctx, "iscsiadm", "--mode", "discoverydb", "--type", "sendtargets", "--portal", portal, "--discover")
	if err != nil && !isNoMatch(err) {
		return fmt.Errorf("sendtargets discovery against %s: %w", portal, err)
	}
	return nil
}

// ensureIscsiSession logs the initiator into the target if needed and
// verifies a session exists afterwards.
func ensureIscsiSession(ctx context.Context, iqn, portal string) error {
	active, err := iscsiSessionActive(ctx, iqn)
	if err != nil {
		return err
	}
	if active {
		return nil
	}

	if err := iscsiDiscoverTargets(ctx, portal); err != nil {
		return err
	}

	_, err = runCommand(ctx, "iscsiadm", "--mode", "node", "--targetname", iqn, "--portal", portal, "--login")
	if err != nil {
		// Concurrent login or an already-established session can race.
		if strings.Contains(strings.ToLower(err.Error()), "already") {
			return nil
		}
		return fmt.Errorf("iSCSI login to %s via %s: %w", iqn, portal, err)
	}

	active, err = iscsiSessionActive(ctx, iqn)
	if err != nil {
		return err
	}
	if !active {
		return fmt.Errorf("iSCSI login to %s via %s reported success but no session is active", iqn, portal)
	}
	return nil
}

// iscsiLogout terminates the session to the target, if any.
func iscsiLogout(ctx context.Context, iqn, portal string) error {
	active, err := iscsiSessionActive(ctx, iqn)
	if err != nil {
		return err
	}
	if !active {
		return nil
	}
	if _, err := runCommand(ctx, "iscsiadm", "--mode", "node", "--targetname", iqn, "--portal", portal, "--logout"); err != nil {
		if isNoMatch(err) || strings.Contains(strings.ToLower(err.Error()), "not connected") {
			return nil
		}
		return fmt.Errorf("iSCSI logout from %s: %w", iqn, err)
	}
	return nil
}

// normalizeID lowercases and strips everything except [a-z0-9] so that
// symlink names, IQNs and device paths can be compared regardless of the
// escaping udev applies (colons, dots, dashes).
func normalizeID(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// sysBlockDir is the sysfs directory holding one entry per kernel block
// device. It is a package variable so tests can point it at a fake tree.
var sysBlockDir = "/sys/class/block"

// byPathDir is where udev places the by-path symlinks that identify iSCSI
// LUNs. Package variable so tests can point it at a fake tree.
var byPathDir = "/dev/disk/by-path"

// procMountsFile is the kernel mount table lookupMount reads. Package
// variable so tests can point it at a fake file.
var procMountsFile = "/proc/self/mounts"

// isPartition reports whether resolved names a partition of a larger block
// device rather than a whole disk. The kernel exposes a "partition" sysfs
// attribute for partitions (value >= 1); whole disks either lack the file
// or report 0. RouterOS iSCSI LUNs can carry a partition table, and udev
// then creates a /dev/disk/by-path symlink for every partition too — all
// embedding the target IQN — so device discovery must skip them (E2E: a
// 30Gi LUN showed up as /dev/sdc plus /dev/sdc1..3, all matching the IQN).
func isPartition(resolved string) bool {
	data, err := os.ReadFile(filepath.Join(sysBlockDir, filepath.Base(resolved), "partition"))
	if err != nil {
		return false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	return err == nil && n > 0
}

// findIscsiDevice locates the block device backing an iSCSI target by
// matching /dev/disk/by-path entries against the IQN.
func findIscsiDevice(ctx context.Context, iqn string) (string, error) {
	normalized := normalizeID(iqn)
	entries, err := filepath.Glob(filepath.Join(byPathDir, "*"))
	if err != nil {
		return "", fmt.Errorf("scanning %s: %w", byPathDir, err)
	}

	var matches []string
	for _, entry := range entries {
		if !strings.Contains(normalizeID(filepath.Base(entry)), normalized) {
			continue
		}
		// Verify the symlink resolves to an existing block device.
		resolved, err := filepath.EvalSymlinks(entry)
		if err != nil {
			continue
		}
		if isPartition(resolved) {
			// Only whole disks identify the target; partitions of a
			// partitioned LUN would otherwise multiply the matches.
			continue
		}
		if fi, err := os.Stat(resolved); err == nil && fi.Mode()&os.ModeDevice != 0 {
			matches = append(matches, resolved)
		}
	}

	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return "", fmt.Errorf("no block device found for iSCSI target %s (checked %s)", iqn, byPathDir)
	default:
		return "", fmt.Errorf("multiple block devices match iSCSI target %s: %v", iqn, matches)
	}
}

// deviceFileSystem returns the filesystem type on the device, or "" if the
// device has no recognizable filesystem.
func deviceFileSystem(ctx context.Context, device string) (string, error) {
	out, err := runCommand(ctx, "blkid", "-o", "value", "-s", "TYPE", device)
	if err != nil {
		// blkid exits non-zero when it finds nothing on the device.
		return "", nil //nolint:nilerr // empty output means "no filesystem"
	}
	return out, nil
}

// ensureFileSystem formats the device when it carries no filesystem yet.
// Formatting is skipped for existing filesystems so re-staging never destroys
// data.
func ensureFileSystem(ctx context.Context, device, fsType string) error {
	got, err := deviceFileSystem(ctx, device)
	if err != nil {
		return err
	}
	if got != "" {
		return nil
	}

	var args []string
	var tool string
	switch fsType {
	case "ext4", "ext3", "ext2":
		tool = "mkfs.ext4"
		args = []string{"-F", device}
	case "xfs":
		tool = "mkfs.xfs"
		args = []string{"-f", device}
	default:
		return fmt.Errorf("unsupported filesystem type %q (supported: ext4, ext3, ext2, xfs)", fsType)
	}
	if _, err := runCommand(ctx, tool, args...); err != nil {
		return fmt.Errorf("formatting %s as %s: %w", device, fsType, err)
	}
	return nil
}

// mountInfo describes an existing mount at a path.
type mountInfo struct {
	mounted bool
	source  string
	fsType  string
}

// lookupMount reports whether target is a mount point in the current mount
// namespace, and if so its source and filesystem type.
func lookupMount(target string) (mountInfo, error) {
	data, err := os.ReadFile(procMountsFile)
	if err != nil {
		return mountInfo{}, fmt.Errorf("reading %s: %w", procMountsFile, err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Split(line, " ")
		if len(fields) >= 3 && fields[1] == target {
			return mountInfo{mounted: true, source: fields[0], fsType: fields[2]}, nil
		}
	}
	return mountInfo{}, nil
}

// ensureMount mounts source at target if target is not already a mount
// point.
func ensureMount(ctx context.Context, source, target, fsType, options string) error {
	info, err := lookupMount(target)
	if err != nil {
		return err
	}
	if info.mounted {
		if info.source != source {
			return fmt.Errorf("%s is already mounted from %q, expected %q", target, info.source, source)
		}
		return nil
	}
	if err := os.MkdirAll(target, 0o750); err != nil {
		return fmt.Errorf("creating mount point %s: %w", target, err)
	}
	args := []string{"-t", fsType}
	if options != "" {
		args = append(args, "-o", options)
	}
	args = append(args, source, target)
	if _, err := runCommand(ctx, "mount", args...); err != nil {
		return fmt.Errorf("mounting %s at %s: %w", source, target, err)
	}
	return nil
}

// prepareMountPoint ensures the mount point exists with the type implied by
// the source: a directory source is bind-mounted onto a directory, anything
// else (notably block devices, for block-mode volumes) onto an empty regular
// file. RHCOS 10 (kernel 6.12 el10) rejects mount(2) MS_BIND of a block
// device onto a directory with ENOTDIR ("Not a directory"), so the block-mode
// publish target must be a file.
func prepareMountPoint(source, target string) error {
	sourceIsDir := false
	if fi, err := os.Stat(source); err == nil {
		sourceIsDir = fi.Mode().IsDir()
	}
	if sourceIsDir {
		if err := os.MkdirAll(target, 0o750); err != nil {
			return fmt.Errorf("creating mount point %s: %w", target, err)
		}
		return nil
	}
	// Non-directory source (block device): the target must be a regular
	// file. A previous attempt may have left a directory behind; drop it so
	// the bind mount lands on a file.
	if fi, err := os.Lstat(target); err == nil && fi.Mode().IsDir() {
		if err := os.Remove(target); err != nil {
			return fmt.Errorf("removing stale directory mount point %s: %w", target, err)
		}
	}
	f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("creating mount point %s: %w", target, err)
	}
	return f.Close()
}

// bindMount bind-mounts source onto target, optionally read-only.
func bindMount(ctx context.Context, source, target string, readonly bool) error {
	info, err := lookupMount(target)
	if err != nil {
		return err
	}
	if info.mounted {
		return nil
	}
	if err := prepareMountPoint(source, target); err != nil {
		return err
	}
	if _, err := runCommand(ctx, "mount", "--bind", source, target); err != nil {
		return fmt.Errorf("bind mounting %s at %s: %w", source, target, err)
	}
	if readonly {
		if _, err := runCommand(ctx, "mount", "-o", "remount,ro,bind", target); err != nil {
			return fmt.Errorf("remounting %s read-only: %w", target, err)
		}
	}
	return nil
}

// unmountPath unmounts target if it is a mount point; no-op otherwise.
func unmountPath(ctx context.Context, target string) error {
	info, err := lookupMount(target)
	if err != nil {
		return err
	}
	if !info.mounted {
		return nil
	}
	if _, err := runCommand(ctx, "umount", target); err != nil {
		return fmt.Errorf("unmounting %s: %w", target, err)
	}
	return nil
}
