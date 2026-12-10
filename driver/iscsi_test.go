package driver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestIsPartition verifies the sysfs-based partition filter used by
// findIscsiDevice: a RouterOS iSCSI LUN can carry a partition table, and
// udev creates a /dev/disk/by-path symlink for every partition, all
// embedding the target IQN. Without the filter, device discovery sees the
// whole disk plus its partitions and fails with "multiple block devices
// match" (observed E2E: /dev/sdc, /dev/sdc1, /dev/sdc2, /dev/sdc3).
func TestIsPartition(t *testing.T) {
	sys := t.TempDir()
	old := sysBlockDir
	sysBlockDir = sys
	t.Cleanup(func() { sysBlockDir = old })

	mk := func(name, content string) {
		t.Helper()
		dir := filepath.Join(sys, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if content != "" {
			if err := os.WriteFile(filepath.Join(dir, "partition"), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	mk("sdc", "")   // whole disk: no partition attribute
	mk("sdc1", "1") // partition
	mk("nvme0n1p1", "1")

	for _, tc := range []struct {
		dev  string
		want bool
	}{
		{"/dev/sdc", false},
		{"/dev/sdc1", true},
		{"/dev/nvme0n1p1", true},
		{"/dev/does-not-exist", false}, // unknown device: treat as whole disk
	} {
		if got := isPartition(tc.dev); got != tc.want {
			t.Errorf("isPartition(%q) = %v, want %v", tc.dev, got, tc.want)
		}
	}
}

// TestFindIscsiDevice verifies the by-path matching of findIscsiDevice:
// exact-IQN lookup, the partition filter (E2E: a 30Gi LUN showed up as
// /dev/sdc plus /dev/sdc1..3, every by-path symlink embedding the IQN),
// multiple-match detection, and that another target's entries never match.
func TestFindIscsiDevice(t *testing.T) {
	const iqn = "iqn.2000-02.com.mikrotik:ocp-abc"
	devs := charDevices(t, 2)

	t.Run("single whole-disk match", func(t *testing.T) {
		fakeIscsiDiscovery(t,
			map[string]string{"ip-10.0.1.1:3260-iscsi-" + iqn + "-lun-1": devs[0]},
			nil)
		got, err := findIscsiDevice(context.Background(), iqn)
		if err != nil {
			t.Fatalf("findIscsiDevice: %v", err)
		}
		if got != devs[0] {
			t.Errorf("device = %q, want %q", got, devs[0])
		}
	})

	t.Run("partitions filtered", func(t *testing.T) {
		// udev creates a by-path symlink for every partition, all embedding
		// the IQN; only the whole disk identifies the target.
		fakeIscsiDiscovery(t,
			map[string]string{
				"ip-10.0.1.1:3260-iscsi-" + iqn + "-lun-1":       devs[0],
				"ip-10.0.1.1:3260-iscsi-" + iqn + "-lun-1-part1": devs[1],
			},
			map[string]string{filepath.Base(devs[1]): "1"})
		got, err := findIscsiDevice(context.Background(), iqn)
		if err != nil {
			t.Fatalf("findIscsiDevice: %v", err)
		}
		if got != devs[0] {
			t.Errorf("device = %q, want the whole disk %q", got, devs[0])
		}
	})

	t.Run("multiple matches refuse to guess", func(t *testing.T) {
		fakeIscsiDiscovery(t,
			map[string]string{
				"ip-10.0.1.1:3260-iscsi-" + iqn + "-lun-1": devs[0],
				"ip-10.0.1.1:3260-iscsi-" + iqn + "-lun-2": devs[0],
			},
			nil)
		_, err := findIscsiDevice(context.Background(), iqn)
		if err == nil || !strings.Contains(err.Error(), "multiple block devices") {
			t.Errorf("err = %v, want a multiple-match error", err)
		}
	})

	t.Run("another target's entries do not match", func(t *testing.T) {
		other := "iqn.2000-02.com.mikrotik:ocp-other"
		fakeIscsiDiscovery(t,
			map[string]string{"ip-10.0.1.1:3260-iscsi-" + other + "-lun-1": devs[0]},
			nil)
		if _, err := findIscsiDevice(context.Background(), iqn); err == nil {
			t.Error("findIscsiDevice matched another target's by-path entry")
		}
	})

	t.Run("empty by-path tree", func(t *testing.T) {
		fakeIscsiDiscovery(t, nil, nil)
		if _, err := findIscsiDevice(context.Background(), iqn); err == nil {
			t.Error("findIscsiDevice succeeded with no by-path entries")
		}
	})
}

// TestEnsureMount verifies the mount-point logic against a fake mount table.
func TestEnsureMount(t *testing.T) {
	const src = "/dev/sdc"

	t.Run("mounts when not mounted", func(t *testing.T) {
		host := newFakeHost(t)
		fakeMountTable(t, "")
		target := filepath.Join(t.TempDir(), "mnt")
		if err := ensureMount(context.Background(), src, target, "ext4", ""); err != nil {
			t.Fatalf("ensureMount: %v", err)
		}
		assertCommands(t, host.commands(), []string{"mount -t ext4 " + src + " " + target})
	})

	t.Run("mount options are passed through", func(t *testing.T) {
		host := newFakeHost(t)
		fakeMountTable(t, "")
		target := filepath.Join(t.TempDir(), "mnt")
		if err := ensureMount(context.Background(), src, target, "ext4", "noatime"); err != nil {
			t.Fatalf("ensureMount: %v", err)
		}
		assertCommands(t, host.commands(), []string{"mount -t ext4 -o noatime " + src + " " + target})
	})

	t.Run("already mounted from the same source is a no-op", func(t *testing.T) {
		host := newFakeHost(t)
		target := filepath.Join(t.TempDir(), "mnt")
		fakeMountTable(t, src+" "+target+" ext4 rw 0 0\n")
		if err := ensureMount(context.Background(), src, target, "ext4", ""); err != nil {
			t.Fatalf("ensureMount: %v", err)
		}
		assertCommands(t, host.commands(), nil)
	})

	t.Run("already mounted from another source fails", func(t *testing.T) {
		newFakeHost(t)
		target := filepath.Join(t.TempDir(), "mnt")
		fakeMountTable(t, "/dev/sdb "+target+" ext4 rw 0 0\n")
		err := ensureMount(context.Background(), src, target, "ext4", "")
		if err == nil || !strings.Contains(err.Error(), "already mounted") {
			t.Errorf("err = %v, want an already-mounted error", err)
		}
	})

	t.Run("mount failure propagates", func(t *testing.T) {
		newFakeHost(t)
		t.Setenv("MOUNT_EXIT", "32")
		target := filepath.Join(t.TempDir(), "mnt")
		fakeMountTable(t, "")
		if err := ensureMount(context.Background(), src, target, "ext4", ""); err == nil {
			t.Error("ensureMount succeeded despite mount failing")
		}
	})
}

// TestBindMount verifies the bind-mount logic: directory sources bind onto a
// directory, non-directory sources (block devices) onto a regular file, and
// an existing mount is a no-op.
func TestBindMount(t *testing.T) {
	t.Run("directory source binds onto a directory", func(t *testing.T) {
		host := newFakeHost(t)
		fakeMountTable(t, "")
		src := t.TempDir()
		target := filepath.Join(t.TempDir(), "pod")
		if err := bindMount(context.Background(), src, target, false); err != nil {
			t.Fatalf("bindMount: %v", err)
		}
		assertCommands(t, host.commands(), []string{"mount --bind " + src + " " + target})
		if fi, err := os.Lstat(target); err != nil || !fi.Mode().IsDir() {
			t.Errorf("target %s: err=%v, want a directory", target, err)
		}
	})

	t.Run("non-directory source binds onto a regular file", func(t *testing.T) {
		host := newFakeHost(t)
		fakeMountTable(t, "")
		src := filepath.Join(t.TempDir(), "blk")
		if err := os.WriteFile(src, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "pod")
		// A stale directory from a previous attempt must be replaced by the
		// regular file RHCOS requires for a block-device bind source.
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := bindMount(context.Background(), src, target, false); err != nil {
			t.Fatalf("bindMount: %v", err)
		}
		assertCommands(t, host.commands(), []string{"mount --bind " + src + " " + target})
		if fi, err := os.Lstat(target); err != nil || fi.Mode().IsDir() {
			t.Errorf("target %s: err=%v, want a regular file", target, err)
		}
	})

	t.Run("readonly adds the remount", func(t *testing.T) {
		host := newFakeHost(t)
		fakeMountTable(t, "")
		src := t.TempDir()
		target := filepath.Join(t.TempDir(), "pod")
		if err := bindMount(context.Background(), src, target, true); err != nil {
			t.Fatalf("bindMount: %v", err)
		}
		assertCommands(t, host.commands(), []string{
			"mount --bind " + src + " " + target,
			"mount -o remount,ro,bind " + target,
		})
	})

	t.Run("already mounted is a no-op", func(t *testing.T) {
		host := newFakeHost(t)
		target := filepath.Join(t.TempDir(), "pod")
		fakeMountTable(t, "/src "+target+" ext4 rw 0 0\n")
		if err := bindMount(context.Background(), "/src", target, false); err != nil {
			t.Fatalf("bindMount: %v", err)
		}
		assertCommands(t, host.commands(), nil)
	})
}

// TestUnmountPath verifies that unmount is a no-op for non-mount-points and
// runs umount exactly for mount points.
func TestUnmountPath(t *testing.T) {
	t.Run("not mounted", func(t *testing.T) {
		host := newFakeHost(t)
		fakeMountTable(t, "")
		if err := unmountPath(context.Background(), "/mnt/none"); err != nil {
			t.Fatalf("unmountPath: %v", err)
		}
		assertCommands(t, host.commands(), nil)
	})

	t.Run("mounted", func(t *testing.T) {
		host := newFakeHost(t)
		target := filepath.Join(t.TempDir(), "mnt")
		fakeMountTable(t, "/dev/sdc "+target+" ext4 rw 0 0\n")
		if err := unmountPath(context.Background(), target); err != nil {
			t.Fatalf("unmountPath: %v", err)
		}
		assertCommands(t, host.commands(), []string{"umount " + target})
	})

	t.Run("umount failure propagates", func(t *testing.T) {
		newFakeHost(t)
		t.Setenv("UMOUNT_EXIT", "32")
		target := filepath.Join(t.TempDir(), "mnt")
		fakeMountTable(t, "/dev/sdc "+target+" ext4 rw 0 0\n")
		if err := unmountPath(context.Background(), target); err == nil {
			t.Error("unmountPath succeeded despite umount failing")
		}
	})
}
