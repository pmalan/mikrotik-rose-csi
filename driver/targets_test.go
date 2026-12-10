package driver

import (
	"context"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

// TestParseTargetNames verifies the export-name parser against the output
// shapes RouterOS "/disk/print detail" actually produces: long quoted values
// wrapped across indented continuation lines, short unwrapped values, and
// disabled exports (property absent or empty).
func TestParseTargetNames(t *testing.T) {
	slot := "ocp-68eba7889c1fd5362e4-9161c5da"
	both := targetNames{
		iqn: "iqn.2000-02.com.mikrotik:" + slot,
		nqn: "nqn.2000-02.com.mikrotik:" + slot,
	}

	t.Run("wrapped and unwrapped values both parse", func(t *testing.T) {
		// renderDiskDetail wraps values longer than 40 chars across two
		// indented continuation lines — exactly the live RouterOS shape.
		got := parseTargetNames(renderDiskDetail(slot, both))
		if got != both {
			t.Errorf("parseTargetNames = %+v, want %+v", got, both)
		}
	})

	t.Run("short values stay on one line", func(t *testing.T) {
		short := targetNames{iqn: "iqn.2000-02.com.mikrotik:abc", nqn: ""}
		got := parseTargetNames(renderDiskDetail("abc", short))
		if got.iqn != short.iqn {
			t.Errorf("iqn = %q, want %q", got.iqn, short.iqn)
		}
		if got.nqn != "" {
			t.Errorf("nqn = %q, want empty (nvme-tcp-export=no)", got.nqn)
		}
	})

	t.Run("missing properties yield empty names", func(t *testing.T) {
		got := parseTargetNames(" 0  type=file slot=\"x\"\n     size=1024\n")
		if got.iqn != "" || got.nqn != "" {
			t.Errorf("parseTargetNames = %+v, want empty names", got)
		}
	})
}

// TestTargetResolverCache verifies the resolver queries the router once per
// slot and re-queries only after clear() (a CR hot-reload).
func TestTargetResolverCache(t *testing.T) {
	router := newFakeRouter(t)
	slot := "ocp-cached-slot"
	names := targetNames{iqn: "iqn.2000-02.com.mikrotik:" + slot, nqn: "nqn.2000-02.com.mikrotik:" + slot}
	router.setDiskDiscovery(map[string]targetNames{slot: names})

	cfg := nodeTestConfig()
	cfg.Host = "127.0.0.1"
	cfg.Port = router.addrPort()
	cfg.User = "csi"
	cfg.Password = "secret"
	r := newTargetResolver(NewMikrotikClient(NewConfigHolder(cfg)))
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		got, err := r.namesForSlot(ctx, slot)
		if err != nil {
			t.Fatalf("namesForSlot: %v", err)
		}
		if got != names {
			t.Fatalf("namesForSlot = %+v, want %+v", got, names)
		}
	}
	// Three lookups, one query: the cache holds.
	if n := len(router.executed()); n != 1 {
		t.Fatalf("router queries = %d, want 1:\n%s", n, strings.Join(router.executed(), "\n"))
	}

	r.clear()
	if _, err := r.namesForSlot(ctx, slot); err != nil {
		t.Fatalf("namesForSlot after clear: %v", err)
	}
	if n := len(router.executed()); n != 2 {
		t.Fatalf("router queries after clear = %d, want 2", n)
	}
}

// TestTargetResolverUnknownSlot verifies the not-exported / missing-disk
// error paths: nameFor must fail loudly with a protocol-specific message
// when the router has no disk for the slot, or the disk exists but the
// requested transport is not exported for it.
func TestTargetResolverUnknownSlot(t *testing.T) {
	router := newFakeRouter(t)
	router.setDiskDiscovery(map[string]targetNames{
		"ocp-iscsi-only": {iqn: "iqn.2000-02.com.mikrotik:ocp-iscsi-only"},
	})

	cfg := nodeTestConfig()
	cfg.Host = "127.0.0.1"
	cfg.Port = router.addrPort()
	cfg.User = "csi"
	cfg.Password = "secret"
	r := newTargetResolver(NewMikrotikClient(NewConfigHolder(cfg)))
	ctx := context.Background()

	// Missing disk.
	if _, err := r.nameFor(ctx, "ocp-nope", ProtocolISCSI); err == nil {
		t.Error("nameFor accepted a slot the router does not have")
	} else if !strings.Contains(err.Error(), "ocp-nope") {
		t.Errorf("error %q does not mention the slot", err)
	}

	// Disk exists but NVMe export is off.
	if _, err := r.nameFor(ctx, "ocp-iscsi-only", ProtocolNVMeTCP); err == nil {
		t.Error("nameFor accepted a non-exported transport")
	} else if !strings.Contains(err.Error(), "NVMe-oF/TCP") {
		t.Errorf("error %q does not name the transport", err)
	}

	// The exported transport works.
	got, err := r.nameFor(ctx, "ocp-iscsi-only", ProtocolISCSI)
	if err != nil || got != "iqn.2000-02.com.mikrotik:ocp-iscsi-only" {
		t.Errorf("nameFor = %q, %v", got, err)
	}
}

// TestNodeAttachWithoutRouter verifies the node plugin's failure posture
// when the router is unreachable: attach fails loudly (the target names are
// unknown), while NodeUnstageVolume stays best-effort (the session, if any,
// is left in place rather than failing the PVC delete forever).
func TestNodeAttachWithoutRouter(t *testing.T) {
	cfg := nodeTestConfig()
	// Port 1 on the loopback interface: nothing listens, every dial fails.
	cfg.Host = "127.0.0.1"
	cfg.Port = 1

	s := newNodeServer(NewConfigHolder(cfg))
	ctx := context.Background()

	if _, err := s.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
		VolumeId:         "pvc-no-router",
		VolumeCapability: blockCap(),
	}); err == nil {
		t.Error("NodeStageVolume succeeded without a reachable router")
	}

	// Unstage is best-effort: discovery fails, the RPC still succeeds so
	// the CO can finish the volume lifecycle.
	if _, err := s.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{
		VolumeId:          "pvc-no-router",
		StagingTargetPath: "/var/lib/kubelet/staging-targets/pvc-no-router",
	}); err != nil {
		t.Errorf("NodeUnstageVolume = %v, want best-effort success", err)
	}
}
