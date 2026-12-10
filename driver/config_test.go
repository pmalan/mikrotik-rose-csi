package driver

import (
	"strings"
	"testing"
)

func TestLoadConfigDefaults(t *testing.T) {
	for _, key := range []string{
		"MIKROTIK_HOST", "MIKROTIK_USER", "MIKROTIK_PASSWORD", "MIKROTIK_PORT",
		"MIKROTIK_STORAGE", "MIKROTIK_SUBVOL", "MIKROTIK_PREFIX",
		"MIKROTIK_TARGET_PORTAL", "MIKROTIK_NVME_PORT", "MIKROTIK_FS_TYPE",
		"MIKROTIK_TRANSPORT", "CSI_ENDPOINT",
		"MIKROTIK_NFS_STORAGE", "MIKROTIK_NFS_EXPORT_ROOT",
		"MIKROTIK_NFS_SUBVOL", "MIKROTIK_NFS_MOUNT_OPTIONS",
	} {
		t.Setenv(key, "")
	}

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Port != 22 {
		t.Errorf("Port = %d, want 22", cfg.Port)
	}
	if cfg.Storage != "storage" || cfg.Subvol != "k8s-vols" || cfg.Prefix != "ocp" {
		t.Errorf("unexpected storage layout defaults: %+v", cfg)
	}
	if cfg.NVMeTCPPort != 4420 {
		t.Errorf("NVMeTCPPort = %d, want 4420", cfg.NVMeTCPPort)
	}
	// NFS pool defaults: only the subvolume tree has a code default; the
	// pool fs (storage label / export root) is deployment config and stays
	// empty unless env/CR supplies it.
	if cfg.NFSSubvol != "k8s-nfs-vols" {
		t.Errorf("NFSSubvol = %q, want k8s-nfs-vols", cfg.NFSSubvol)
	}
	if cfg.NFSStorage != "" || cfg.NFSExportRoot != "" || cfg.NFSMountOptions != "" {
		t.Errorf("unexpected NFS pool defaults: %+v", cfg)
	}
	if cfg.FSType != "ext4" {
		t.Errorf("FSType = %q, want ext4", cfg.FSType)
	}
	if cfg.Transport != TransportSSH {
		t.Errorf("Transport = %q, want ssh (default)", cfg.Transport)
	}
	if cfg.TargetPortal != "" {
		t.Errorf("TargetPortal = %q, want empty without host", cfg.TargetPortal)
	}
	if cfg.Endpoint != "/csi/csi.sock" {
		t.Errorf("Endpoint = %q", cfg.Endpoint)
	}
}

func TestLoadConfigFromEnv(t *testing.T) {
	t.Setenv("MIKROTIK_HOST", "10.0.1.1")
	t.Setenv("MIKROTIK_USER", "admin")
	t.Setenv("MIKROTIK_PASSWORD", "pw")
	t.Setenv("MIKROTIK_PORT", "2222")
	t.Setenv("MIKROTIK_STORAGE", "btrfs1")
	t.Setenv("MIKROTIK_SUBVOL", "vols")
	t.Setenv("MIKROTIK_PREFIX", "k8s")
	t.Setenv("MIKROTIK_NVME_PORT", "4421")
	t.Setenv("MIKROTIK_FS_TYPE", "xfs")
	t.Setenv("MIKROTIK_TRANSPORT", "api")
	t.Setenv("MIKROTIK_NFS_STORAGE", "sata1")
	t.Setenv("MIKROTIK_NFS_EXPORT_ROOT", "sata2")
	t.Setenv("MIKROTIK_NFS_SUBVOL", "nfs-vols")
	t.Setenv("MIKROTIK_NFS_MOUNT_OPTIONS", "noac,actimeo=0")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Transport != TransportAPI {
		t.Errorf("Transport = %q, want api", cfg.Transport)
	}
	if cfg.Port != 2222 {
		t.Errorf("Port = %d, want 2222", cfg.Port)
	}
	// Target portal defaults to host:3260 when unset.
	if cfg.TargetPortal != "10.0.1.1:3260" {
		t.Errorf("TargetPortal = %q, want 10.0.1.1:3260", cfg.TargetPortal)
	}
	if cfg.NVMeTCPPort != 4421 {
		t.Errorf("NVMeTCPPort = %d, want 4421", cfg.NVMeTCPPort)
	}
	if cfg.FSType != "xfs" {
		t.Errorf("FSType = %q, want xfs", cfg.FSType)
	}

	// Naming helpers must match mikrotik-csi-implementation.adoc.
	slot := cfg.Slot("abc123")
	if slot != "k8s-abc123" {
		t.Errorf("Slot = %q", slot)
	}
	if got := cfg.SubvolumePath("abc123"); got != "vols/k8s-abc123" {
		t.Errorf("SubvolumePath = %q", got)
	}
	if got := cfg.SnapshotSubvolumePath("snap1"); got != "vols/snapshots/k8s-snap1" {
		t.Errorf("SnapshotSubvolumePath = %q", got)
	}
	// NFS path helpers mirror the iscsi ones, parameterized by nfsSubvol.
	if cfg.NFSStorage != "sata1" || cfg.NFSExportRoot != "sata2" || cfg.NFSMountOptions != "noac,actimeo=0" {
		t.Errorf("NFS env bootstrap failed: %+v", cfg)
	}
	if got := cfg.NFSSubvolumePath("abc123"); got != "nfs-vols/k8s-abc123" {
		t.Errorf("NFSSubvolumePath = %q", got)
	}
	if got := cfg.NFSSnapshotDir(); got != "nfs-vols/snapshots" {
		t.Errorf("NFSSnapshotDir = %q", got)
	}
	if got := cfg.NFSSnapshotSubvolumePath("snap1"); got != "nfs-vols/snapshots/k8s-snap1" {
		t.Errorf("NFSSnapshotSubvolumePath = %q", got)
	}
}

func TestSlotTruncation(t *testing.T) {
	// RouterOS caps slot names at 32 characters; Slot() must guarantee
	// len(slot) <= 32 for any prefix/ID combination while keeping distinct
	// IDs mapped to distinct slots via the sha256 fingerprint suffix.
	base := &Config{Prefix: "ocp"}

	// Boundary: prefix(3) + "-" + ID(28) = exactly 32 -> passthrough, no
	// fingerprint applied.
	id28 := "0123456789abcdef0123456789ab" // 28 chars
	if got := base.Slot(id28); got != "ocp-"+id28 {
		t.Errorf("32-char boundary: Slot = %q (len %d), want passthrough", got, len(got))
	}

	// One char over the boundary (33): ID truncated to 19 chars, "-" +
	// sha256(ID)[:8] appended. deterministicID("pvc-test") is
	// 68eba7889c1fd5362e4745883b764041 with fingerprint 9161c5da.
	id32 := deterministicID("pvc-test")
	if got := base.Slot(id32); got != "ocp-68eba7889c1fd5362e4-9161c5da" {
		t.Errorf("33-char case: Slot = %q (len %d)", got, len(got))
	}
	if got := base.Slot("0123456789abcdef0123456789abcdef0"); got != "ocp-0123456789abcdef012-000cb919" {
		t.Errorf("33-char hex ID: Slot = %q", got)
	}

	// Degenerate empty prefix: falls back to "k8s" so the slot is never
	// bare-fingerprint.
	emptyPrefix := &Config{Prefix: ""}
	if got := emptyPrefix.Slot(id32); got != "k8s-68eba7889c1fd5362e4-9161c5da" {
		t.Errorf("empty prefix: Slot = %q", got)
	}

	// Long prefix is truncated first: prefix(30) + "-" + ID(3) = 34 > 32,
	// so the prefix is cut to maxPrefix = 32-8-2 = 22 chars and the ID
	// budget collapses to 0 -> "<prefix22>-<fp>" (31 chars).
	longPrefix := &Config{Prefix: strings.Repeat("a", 30)}
	got := longPrefix.Slot("abc") // sha256("abc")[:8] = ba7816bf
	if want := strings.Repeat("a", 22) + "-ba7816bf"; got != want {
		t.Errorf("long prefix: Slot = %q, want %q", got, want)
	}
	if len(got) > 32 {
		t.Errorf("long prefix: Slot length %d exceeds 32", len(got))
	}

	// Distinctness: IDs sharing their first 19 characters still map to
	// distinct slots because the fingerprint covers the FULL ID.
	idA := strings.Repeat("a", 19) + strings.Repeat("b", 16) // 9aee317c
	idB := strings.Repeat("a", 19) + strings.Repeat("c", 16) // daacf878
	if base.Slot(idA) == base.Slot(idB) {
		t.Errorf("colliding prefixes produced the same slot: %q", base.Slot(idA))
	}
	if n := len(base.Slot(idA)); n != 32 {
		t.Errorf("slot length = %d, want 32", n)
	}

	// Invariant: every combination fits the 32-char RouterOS limit.
	for _, prefix := range []string{"", "ocp", strings.Repeat("x", 40)} {
		for _, id := range []string{"", "abc", id28, id32, strings.Repeat("z", 64)} {
			cfg := &Config{Prefix: prefix}
			if n := len(cfg.Slot(id)); n > 32 {
				t.Errorf("prefix %q id %q: slot length %d > 32", prefix, id, n)
			}
		}
	}
}

func TestLoadConfigInvalidPort(t *testing.T) {
	t.Setenv("MIKROTIK_PORT", "not-a-number")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("expected error for invalid MIKROTIK_PORT")
	}
}

func TestDeterministicID(t *testing.T) {
	id1 := deterministicID("pvc-abc")
	id2 := deterministicID("pvc-abc")
	id3 := deterministicID("pvc-xyz")
	if id1 != id2 {
		t.Fatalf("deterministicID not stable: %q vs %q", id1, id2)
	}
	if id1 == id3 {
		t.Fatal("different names produced the same ID")
	}
	if len(id1) != 32 {
		t.Fatalf("ID length = %d, want 32", len(id1))
	}
}

func TestErrorClassification(t *testing.T) {
	if !isRouterOSFailure("no such item (0)") {
		t.Error("missing 'no such item' phrase")
	}
	if !isRouterOSFailure("add failed: input failed") {
		t.Error("missing 'input failed' phrase")
	}
	if isRouterOSFailure("") {
		t.Error("empty output classified as failure")
	}
	if !isAlreadyExists("disk with that name already exists") {
		t.Error("missing 'already exists' phrase")
	}
	if !isAlreadyExists("failure: File exists (/disk/btrfs/subvolume/add; line 1)") {
		t.Error("missing 'File exists' phrase (real RouterOS duplicate error)")
	}
	if !isAlreadyExists("failure: already have device with slot=ocp-x (/disk/add; line 1)") {
		t.Error("missing 'already have device' phrase (real /disk/add duplicate error)")
	}
	if isAlreadyExists("no such item") {
		t.Error("'no such item' misclassified as already-exists")
	}
}

func TestNormalizeID(t *testing.T) {
	iqn := "iqn.2000-02.com.mikrotik:ocp-abc123"
	n := normalizeID(iqn)
	if n != "iqn200002commikrotikocpabc123" {
		t.Fatalf("normalizeID = %q", n)
	}
	// Comparison used by findIscsiDevice must work regardless of the
	// escaping udev applies to symlink names.
	byPathName := "ip-10.0.1.1:3260-iscsi-iqn.2000-02.com.mikrotik:ocp-abc123-lun-1"
	if !strings.Contains(normalizeID(byPathName), n) {
		t.Fatalf("by-path name %q does not contain normalized IQN %q", byPathName, n)
	}
}

func TestValidateNodeRequiresPortal(t *testing.T) {
	cfg := &Config{}
	if err := cfg.ValidateNode(); err == nil {
		t.Fatal("expected error without host")
	}
	cfg.Host = "10.0.1.1"
	if err := cfg.ValidateNode(); err == nil {
		t.Fatal("expected error without portal")
	}
	cfg.TargetPortal = "10.0.1.1:3260"
	cfg.FSType = "ext4"
	if err := cfg.ValidateNode(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateNodeRejectsBadFSType(t *testing.T) {
	cfg := &Config{Host: "10.0.1.1", TargetPortal: "10.0.1.1:3260", FSType: "ext4"}
	if err := cfg.ValidateNode(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, bad := range []string{"", "btrfs", "EXT4", "ext4 "} {
		cfg.FSType = bad
		if err := cfg.ValidateNode(); err == nil {
			t.Errorf("FSType = %q: expected error", bad)
		}
	}
}

func TestValidateControllerRequiresCredentials(t *testing.T) {
	cfg := &Config{Host: "10.0.1.1", User: "admin"}
	if err := cfg.ValidateController(); err == nil {
		t.Fatal("expected error without credentials")
	}
	cfg.Password = "pw"
	if err := cfg.ValidateController(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestNormalizeTransport(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", TransportSSH},
		{TransportSSH, TransportSSH},
		{"  ssh  ", TransportSSH},
		{TransportAPI, TransportAPI},
		{" API ", TransportAPI},
	}
	for _, tt := range tests {
		got, err := NormalizeTransport(tt.in)
		if err != nil {
			t.Errorf("NormalizeTransport(%q): %v", tt.in, err)
			continue
		}
		if got != tt.want {
			t.Errorf("NormalizeTransport(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
	for _, bad := range []string{"tls", "https", "api-tls", "ssh2"} {
		if _, err := NormalizeTransport(bad); err == nil {
			t.Errorf("NormalizeTransport(%q) = nil error, want error", bad)
		}
	}
}

func TestLoadConfigRejectsBadTransport(t *testing.T) {
	t.Setenv("MIKROTIK_HOST", "10.0.1.1")
	t.Setenv("MIKROTIK_USER", "admin")
	t.Setenv("MIKROTIK_PASSWORD", "pw")
	t.Setenv("MIKROTIK_TRANSPORT", "carrier-pigeon")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("LoadConfig accepted an invalid MIKROTIK_TRANSPORT")
	}
	t.Setenv("MIKROTIK_TRANSPORT", TransportAPI)
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig with valid transport: %v", err)
	}
	if cfg.Transport != TransportAPI {
		t.Errorf("Transport = %q, want api", cfg.Transport)
	}
}

func TestValidateRejectsBadTransport(t *testing.T) {
	cfg := &Config{Host: "10.0.1.1", User: "admin", Password: "pw", TargetPortal: "10.0.1.1:3260", FSType: "ext4"}
	cfg.Transport = "telepathy"
	if err := cfg.ValidateController(); err == nil {
		t.Error("ValidateController accepted an invalid transport")
	}
	if err := cfg.ValidateNode(); err == nil {
		t.Error("ValidateNode accepted an invalid transport")
	}
	cfg.Transport = TransportAPI
	if err := cfg.ValidateController(); err != nil {
		t.Errorf("ValidateController with api transport: %v", err)
	}
	if err := cfg.ValidateNode(); err != nil {
		t.Errorf("ValidateNode with api transport: %v", err)
	}
}
