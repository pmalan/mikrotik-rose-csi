package driver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeNVMeSysfs builds a fake sysfs/class tree for the NVMe discovery tests:
//
//	<root>/class/nvme/nvme0/subsysnqn        (NQN file)
//	<root>/class/block/nvme0n1               (namespace block dir)
//	<root>/dev/nvme0n1                       (device node stand-in)
//
// and points the package-level path variables at it for the duration of the
// test. Returns the root.
func fakeNVMeSysfs(t *testing.T, controllers map[string]string, namespaces map[string][]string) string {
	t.Helper()
	root := t.TempDir()

	sysNVMe := filepath.Join(root, "class", "nvme")
	block := filepath.Join(root, "class", "block")
	dev := filepath.Join(root, "dev")
	for _, d := range []string{sysNVMe, block, dev} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for ctrl, nqn := range controllers {
		dir := filepath.Join(sysNVMe, ctrl)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "subsysnqn"), []byte(nqn+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, nsNames := range namespaces {
		for _, ns := range nsNames {
			// Namespace block dir; partitions carry a "partition" file.
			dir := filepath.Join(block, ns)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(ns, "p") {
				if err := os.WriteFile(filepath.Join(dir, "partition"), []byte("1\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			// Device node stand-in: findNVMeDevice only stats it.
			if err := os.WriteFile(filepath.Join(dev, ns), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	oldSysNVMe, oldBlock, oldDev := sysNVMeDir, sysBlockDir, blockDevDir
	sysNVMeDir, sysBlockDir, blockDevDir = sysNVMe, block, dev
	t.Cleanup(func() {
		sysNVMeDir, sysBlockDir, blockDevDir = oldSysNVMe, oldBlock, oldDev
	})
	return root
}

func TestNormalizeProtocol(t *testing.T) {
	for _, in := range []string{"", "iscsi", "ISCSI", " iscsi "} {
		got, err := NormalizeProtocol(in)
		if err != nil || got != ProtocolISCSI {
			t.Errorf("NormalizeProtocol(%q) = %q, %v; want iscsi", in, got, err)
		}
	}
	for _, in := range []string{"nvme-tcp", "NVME-TCP", " nvme-tcp "} {
		got, err := NormalizeProtocol(in)
		if err != nil || got != ProtocolNVMeTCP {
			t.Errorf("NormalizeProtocol(%q) = %q, %v; want nvme-tcp", in, got, err)
		}
	}
	for _, in := range []string{"nfs", "NFS", " nfs "} {
		got, err := NormalizeProtocol(in)
		if err != nil || got != ProtocolNFS {
			t.Errorf("NormalizeProtocol(%q) = %q, %v; want nfs", in, got, err)
		}
	}
	if _, err := NormalizeProtocol("fibre-channel"); err == nil {
		t.Error("unknown protocol accepted")
	}
}

func TestNVMeTraddr(t *testing.T) {
	cfg := &Config{
		TargetPortal: "10.0.1.1:3260",
	}
	if got := cfg.NVMeTraddr(); got != "10.0.1.1" {
		t.Errorf("NVMeTraddr = %q, want 10.0.1.1", got)
	}
	// Bare host (no port) is accepted as-is.
	cfg.TargetPortal = "10.0.1.1"
	if got := cfg.NVMeTraddr(); got != "10.0.1.1" {
		t.Errorf("NVMeTraddr (no port) = %q", got)
	}
}

func TestConnectOptions(t *testing.T) {
	got := connectOptions("trtype", "nqn.2000-02.com.mikrotik:ocp-x", "10.0.1.1", 4420)
	want := "trtype=tcp,traddr=10.0.1.1,trsvcid=4420,nqn=nqn.2000-02.com.mikrotik:ocp-x"
	if got != want {
		t.Errorf("connectOptions = %q, want %q", got, want)
	}
}

func TestFindNVMeDevice(t *testing.T) {
	const nqn = "nqn.2000-02.com.mikrotik:ocp-abc"

	t.Run("whole disk found", func(t *testing.T) {
		fakeNVMeSysfs(t,
			map[string]string{"nvme0": nqn},
			map[string][]string{"nvme0": {"nvme0n1"}})
		got, err := findNVMeDevice(context.Background(), nqn)
		if err != nil {
			t.Fatalf("findNVMeDevice: %v", err)
		}
		if filepath.Base(got) != "nvme0n1" {
			t.Errorf("device = %q, want .../nvme0n1", got)
		}
	})

	t.Run("partitions filtered", func(t *testing.T) {
		// RouterOS LUNs can carry a partition table; only the whole disk
		// identifies the subsystem (same rule as the iSCSI path).
		fakeNVMeSysfs(t,
			map[string]string{"nvme0": nqn},
			map[string][]string{"nvme0": {"nvme0n1", "nvme0n1p1"}})
		got, err := findNVMeDevice(context.Background(), nqn)
		if err != nil {
			t.Fatalf("findNVMeDevice: %v", err)
		}
		if filepath.Base(got) != "nvme0n1" {
			t.Errorf("device = %q, want the whole disk nvme0n1", got)
		}
	})

	t.Run("unknown NQN", func(t *testing.T) {
		fakeNVMeSysfs(t,
			map[string]string{"nvme0": "nqn.2000-02.com.mikrotik:other"},
			map[string][]string{"nvme0": {"nvme0n1"}})
		if _, err := findNVMeDevice(context.Background(), nqn); err == nil {
			t.Error("findNVMeDevice succeeded for an unconnected NQN")
		}
	})

	t.Run("controller without namespace", func(t *testing.T) {
		fakeNVMeSysfs(t,
			map[string]string{"nvme0": nqn},
			map[string][]string{"nvme0": nil})
		if _, err := findNVMeDevice(context.Background(), nqn); err == nil {
			t.Error("findNVMeDevice succeeded with no namespace block device")
		}
	})
}

func TestNVMeControllerFor(t *testing.T) {
	const nqn = "nqn.2000-02.com.mikrotik:ocp-abc"
	fakeNVMeSysfs(t,
		map[string]string{"nvme0": nqn, "nvme1": "nqn.2000-02.com.mikrotik:other"},
		nil)
	if got := nvmeControllerFor(nqn); got != "nvme0" {
		t.Errorf("nvmeControllerFor = %q, want nvme0", got)
	}
	if got := nvmeControllerFor("nqn.2000-02.com.mikrotik:missing"); got != "" {
		t.Errorf("nvmeControllerFor = %q, want empty", got)
	}
}

func TestNVMeDisconnectIdempotent(t *testing.T) {
	const nqn = "nqn.2000-02.com.mikrotik:ocp-abc"
	fakeNVMeSysfs(t,
		map[string]string{"nvme0": nqn},
		nil)
	// No controller for another NQN: no-op, no error.
	if err := nvmeDisconnect(context.Background(), "nqn.2000-02.com.mikrotik:missing"); err != nil {
		t.Errorf("nvmeDisconnect (missing): %v", err)
	}
	// Connected controller: delete_controller write must succeed. The fake
	// sysfs dir is a real directory, so writing "1" to a delete_controller
	// file inside it works like any other file write.
	if err := nvmeDisconnect(context.Background(), nqn); err != nil {
		t.Errorf("nvmeDisconnect: %v", err)
	}
}

// TestEnsureNVMeSession pins the fabrics connect write: with no controller
// connected, ensureNVMeSession writes the connect options to the kernel
// fabrics interface (canonical trtype= form first — see the RHCOS kernel
// quirk note in nvme.go) and then waits for the controller to appear in
// sysfs. The wait is bounded by deviceWaitTimeout, which the test shortens.
func TestEnsureNVMeSession(t *testing.T) {
	const nqn = "nqn.2000-02.com.mikrotik:ocp-abc"

	t.Run("writes connect options then waits for the controller", func(t *testing.T) {
		fakeNVMeSysfs(t, nil, nil) // empty tree; swaps the sysfs seam vars
		fabrics := filepath.Join(t.TempDir(), "fabrics")
		oldFabrics := nvmeFabricsPath
		nvmeFabricsPath = fabrics
		t.Cleanup(func() { nvmeFabricsPath = oldFabrics })
		oldTimeout := deviceWaitTimeout
		deviceWaitTimeout = 100 * time.Millisecond
		t.Cleanup(func() { deviceWaitTimeout = oldTimeout })

		// The fake fabrics file accepts the write, but no controller ever
		// appears in the (empty) fake sysfs, so the wait must time out.
		err := ensureNVMeSession(context.Background(), nqn, "10.0.1.1", 4420)
		if err == nil || !strings.Contains(err.Error(), "waiting for NVMe controller") {
			t.Fatalf("err = %v, want the wait-for-controller timeout", err)
		}
		data, err := os.ReadFile(fabrics)
		if err != nil {
			t.Fatalf("reading fabrics file: %v", err)
		}
		if want := connectOptions("trtype", nqn, "10.0.1.1", 4420) + "\n"; string(data) != want {
			t.Errorf("fabrics content = %q, want %q", data, want)
		}
	})

	t.Run("already connected is a no-op", func(t *testing.T) {
		fakeNVMeSysfs(t, map[string]string{"nvme0": nqn}, nil)
		fabrics := filepath.Join(t.TempDir(), "fabrics")
		oldFabrics := nvmeFabricsPath
		nvmeFabricsPath = fabrics
		t.Cleanup(func() { nvmeFabricsPath = oldFabrics })

		if err := ensureNVMeSession(context.Background(), nqn, "10.0.1.1", 4420); err != nil {
			t.Fatalf("ensureNVMeSession: %v", err)
		}
		if _, err := os.Stat(fabrics); !os.IsNotExist(err) {
			t.Error("fabrics write attempted although a controller was already connected")
		}
	})
}
