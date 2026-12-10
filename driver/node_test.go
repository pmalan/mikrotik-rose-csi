package driver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// This file tests the node server end to end without root or a real target:
//
//   - the host commands the node server runs (iscsiadm, blkid, mount, umount,
//     mkfs.*) are replaced by PATH shims that log every invocation, so the
//     exact command sequences are asserted as goldens (same style as the
//     RouterOS command goldens in controller_test.go);
//   - the fake iscsiadm keeps the initiator session table in a file, so
//     ensureIscsiSession's "login then verify session" flow runs for real;
//   - sysfs / by-path / mount-table paths are swapped via the package-level
//     seam variables (sysBlockDir, byPathDir, procMountsFile, sysNVMeDir,
//     blockDevDir, nvmeFabricsPath) and deviceWaitTimeout.

// iscsiadmShim is the fake iscsiadm. It logs every invocation to $SHIM_LOG
// and simulates the initiator session table in $SHIM_DIR/sessions (one target
// IQN per line), mirroring the exit-code behaviour the driver relies on:
//
//	--mode session        → list sessions; exit 21 (ERR2_NO_MATCH) when empty
//	--mode node --login   → record the target as an active session
//	--mode node --logout  → drop it
//	discovery modes       → succeed silently
const iscsiadmShim = `printf 'iscsiadm %s\n' "$*" >> "$SHIM_LOG"
sess="$SHIM_DIR/sessions"
touch "$sess"
prev=""
mode=""
target=""
action=""
for arg in "$@"; do
	case "$prev" in
	--mode) mode="$arg" ;;
	--targetname) target="$arg" ;;
	esac
	case "$arg" in
	--login) action="login" ;;
	--logout) action="logout" ;;
	esac
	prev="$arg"
done
if [ "$mode" = "session" ]; then
	if [ -s "$sess" ]; then
		cat "$sess"
		exit 0
	fi
	exit 21
fi
if [ -n "$target" ]; then
	case "$action" in
	login)
		printf '%s\n' "$target" >> "$sess"
		;;
	logout)
		grep -vxF "$target" "$sess" > "$sess.tmp"
		mv "$sess.tmp" "$sess"
		;;
	esac
fi
exit 0
`

// genericShim returns a /bin/sh script body that logs its invocation as
// "<name> <args>" to $SHIM_LOG, prints $<NAME>_OUT when set, and exits with
// $<NAME>_EXIT (default 0). Tests control per-command behaviour through
// those env vars via t.Setenv.
func genericShim(name string) string {
	env := strings.ToUpper(strings.ReplaceAll(name, ".", "_"))
	return fmt.Sprintf(`printf '%%s %%s\n' '%s' "$*" >> "$SHIM_LOG"
if [ -n "$%s_OUT" ]; then printf '%%s\n' "$%s_OUT"; fi
exit ${%s_EXIT:-0}
`, name, env, env, env)
}

// fakeHost installs fake stand-ins for every host command the node server
// runs, prepends their directory to PATH, and records the invocations.
type fakeHost struct {
	t   *testing.T
	log string
}

func newFakeHost(t *testing.T) *fakeHost {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "commands.log")

	t.Setenv("SHIM_DIR", dir)
	t.Setenv("SHIM_LOG", log)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("iscsiadm", iscsiadmShim)
	for _, name := range []string{"blkid", "mount", "umount", "mkfs.ext4", "mkfs.xfs"} {
		write(name, genericShim(name))
	}
	return &fakeHost{t: t, log: log}
}

// commands returns the logged invocations in order; nil when nothing ran.
func (h *fakeHost) commands() []string {
	h.t.Helper()
	data, err := os.ReadFile(h.log)
	if err != nil {
		return nil
	}
	s := strings.TrimSpace(string(data))
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// nodeTestConfig returns a Config with the node-mode fields populated. The
// SSH fields stay zero: node paths only dial the router for target-name
// discovery, which attach-path tests wire up via startDiscoveryRouter.
func nodeTestConfig() *Config {
	return &Config{
		TargetPortal: "10.0.1.1:3260",
		NVMeTCPPort:  4420,
		Prefix:       "ocp",
		FSType:       "ext4",
		NodeID:       "node-test",
	}
}

// nfsNodeTestConfig returns nodeTestConfig with the NFS protocol fields
// populated, mirroring the controller-side testNFSConfig: pool fs-label
// "sata1" (the btrfs label of physical disk sata2), node-side export root
// "sata2" (the mount-point), subvolume tree "k8s-nfs-vols".
func nfsNodeTestConfig() *Config {
	cfg := nodeTestConfig()
	cfg.NFSStorage = "sata1"
	cfg.NFSExportRoot = "sata2"
	cfg.NFSSubvol = "k8s-nfs-vols"
	return cfg
}

// startDiscoveryRouter boots a fake RouterOS that answers target-name
// discovery queries ("/disk/print detail where slot=...") from the given
// slot → names table and points cfg's SSH settings at it. Node attach
// discovers the IQN/NQN from the router, so every attach-path test needs
// one. The returned fake router records the discovery queries too.
func startDiscoveryRouter(t *testing.T, cfg *Config, discovery map[string]targetNames) *fakeRouter {
	t.Helper()
	r := newFakeRouter(t)
	r.setDiskDiscovery(discovery)
	cfg.Host = "127.0.0.1"
	cfg.Port = r.addrPort()
	cfg.User = "csi"
	cfg.Password = "secret"
	return r
}

// charDevices returns up to n existing character device nodes.
// findIscsiDevice requires the resolved by-path target to be a real device
// node (its ModeDevice check), and mknod(2) needs CAP_MKNOD — so tests
// reuse nodes that already exist instead of creating their own.
func charDevices(t *testing.T, n int) []string {
	t.Helper()
	var out []string
	for _, p := range []string{"/dev/null", "/dev/zero", "/dev/full"} {
		if fi, err := os.Stat(p); err == nil && fi.Mode()&os.ModeDevice != 0 {
			out = append(out, p)
		}
	}
	if len(out) < n {
		t.Skipf("need %d character device nodes for the fake by-path tree, found %d", n, len(out))
	}
	return out[:n]
}

// fakeIscsiDiscovery builds the trees findIscsiDevice reads and swaps the
// path seam variables for the duration of the test:
//
//	<root>/by-path/<name>             → symlink pointing at target
//	<root>/sysblock/<base>/partition → "partition" attribute content
//	                                    ("" or absent = whole disk)
//
// links maps each udev-style by-path symlink name to the device node it
// resolves to; partitions maps device base names (filepath.Base of the
// resolved path) to their "partition" sysfs attribute value.
func fakeIscsiDiscovery(t *testing.T, links map[string]string, partitions map[string]string) {
	t.Helper()
	root := t.TempDir()
	byPath := filepath.Join(root, "by-path")
	sysBlock := filepath.Join(root, "sysblock")
	for _, d := range []string{byPath, sysBlock} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(byPath, name)); err != nil {
			t.Fatal(err)
		}
	}
	for base, content := range partitions {
		dir := filepath.Join(sysBlock, base)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if content != "" {
			if err := os.WriteFile(filepath.Join(dir, "partition"), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	oldBP, oldSB := byPathDir, sysBlockDir
	byPathDir, sysBlockDir = byPath, sysBlock
	t.Cleanup(func() { byPathDir, sysBlockDir = oldBP, oldSB })
}

// fakeMountTable points procMountsFile at a fake mount table file and
// returns its path so a test can rewrite it between calls.
func fakeMountTable(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "mounts")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	old := procMountsFile
	procMountsFile = p
	t.Cleanup(func() { procMountsFile = old })
	return p
}

// mountCap / blockCap are the two access modes the node server branches on.
func mountCap() *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
	}
}

// mountCapMode is mountCap with an explicit access mode. The NFS stage path
// derives mount options from the mode (multi-node writer modes force
// cache-bypass), so the NFS tests need caps that carry one.
func mountCapMode(mode csi.VolumeCapability_AccessMode_Mode) *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: mode},
	}
}

func blockCap() *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}},
	}
}

// ---------- pure logic ----------

func TestNodeServerPureLogic(t *testing.T) {
	const volumeID = "pvc-node-pure"
	cfg := nodeTestConfig()
	s := newNodeServer(NewConfigHolder(cfg))
	ctx := context.Background()

	// protocolFor resolves the VolumeContext "protocol" key.
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"", ProtocolISCSI},
		{"iscsi", ProtocolISCSI},
		{"NVME-TCP", ProtocolNVMeTCP},
	} {
		got, err := s.protocolFor(map[string]string{"protocol": tc.in})
		if err != nil || got != tc.want {
			t.Errorf("protocolFor(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	if _, err := s.protocolFor(map[string]string{"protocol": "fibre-channel"}); err == nil {
		t.Error("protocolFor accepted an unsupported protocol")
	}

	// volumeLock serializes per volume ID: same ID → same lock, different
	// IDs → different locks.
	if s.volumeLock("a") != s.volumeLock("a") {
		t.Error("volumeLock returned different locks for the same volume ID")
	}
	if s.volumeLock("a") == s.volumeLock("b") {
		t.Error("volumeLock returned the same lock for different volume IDs")
	}

	// NodeGetInfo reports the configured node ID, falling back to hostname.
	resp, err := s.NodeGetInfo(ctx, &csi.NodeGetInfoRequest{})
	if err != nil {
		t.Fatalf("NodeGetInfo: %v", err)
	}
	if resp.GetNodeId() != "node-test" {
		t.Errorf("NodeGetInfo NodeId = %q, want node-test", resp.GetNodeId())
	}
	emptyCfg := nodeTestConfig()
	emptyCfg.NodeID = ""
	s2 := newNodeServer(NewConfigHolder(emptyCfg))
	resp, err = s2.NodeGetInfo(ctx, &csi.NodeGetInfoRequest{})
	if err != nil {
		t.Fatalf("NodeGetInfo (hostname fallback): %v", err)
	}
	if hostname, herr := os.Hostname(); herr == nil && resp.GetNodeId() != hostname {
		t.Errorf("NodeGetInfo NodeId = %q, want hostname %q", resp.GetNodeId(), hostname)
	}

	// NodeGetCapabilities advertises exactly the two RPCs implemented.
	capsResp, err := s.NodeGetCapabilities(ctx, &csi.NodeGetCapabilitiesRequest{})
	if err != nil {
		t.Fatalf("NodeGetCapabilities: %v", err)
	}
	var got []csi.NodeServiceCapability_RPC_Type
	for _, c := range capsResp.GetCapabilities() {
		if rpc := c.GetRpc(); rpc != nil {
			got = append(got, rpc.GetType())
		}
	}
	want := []csi.NodeServiceCapability_RPC_Type{
		csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
		csi.NodeServiceCapability_RPC_GET_VOLUME_STATS,
	}
	if len(got) != len(want) {
		t.Fatalf("capabilities = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("capability %d = %v, want %v", i, got[i], want[i])
		}
	}

	// NodeGetVolumeStats statfs's the volume path.
	stats, err := s.NodeGetVolumeStats(ctx, &csi.NodeGetVolumeStatsRequest{
		VolumeId:   volumeID,
		VolumePath: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NodeGetVolumeStats: %v", err)
	}
	if len(stats.GetUsage()) == 0 || stats.GetUsage()[0].GetUnit() != csi.VolumeUsage_BYTES {
		t.Fatalf("NodeGetVolumeStats usage = %v, want a BYTES entry first", stats.GetUsage())
	}
	if stats.GetUsage()[0].GetTotal() <= 0 {
		t.Errorf("NodeGetVolumeStats total = %d, want > 0", stats.GetUsage()[0].GetTotal())
	}

	// NodeGetVolumeStats validation.
	if _, err := s.NodeGetVolumeStats(ctx, &csi.NodeGetVolumeStatsRequest{VolumePath: t.TempDir()}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("missing volume_id: code = %v, want InvalidArgument", status.Code(err))
	}
	if _, err := s.NodeGetVolumeStats(ctx, &csi.NodeGetVolumeStatsRequest{VolumeId: volumeID}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("missing volume_path: code = %v, want InvalidArgument", status.Code(err))
	}
	if _, err := s.NodeGetVolumeStats(ctx, &csi.NodeGetVolumeStatsRequest{
		VolumeId:   volumeID,
		VolumePath: filepath.Join(t.TempDir(), "does-not-exist"),
	}); status.Code(err) != codes.NotFound {
		t.Errorf("missing path: code = %v, want NotFound", status.Code(err))
	}
}

func TestWaitForDevice(t *testing.T) {
	t.Run("retries until the device appears", func(t *testing.T) {
		var calls int
		find := func(ctx context.Context, target string) (string, error) {
			calls++
			if calls < 2 {
				return "", errors.New("not yet")
			}
			return "/dev/sdc", nil
		}
		got, err := waitForDevice(context.Background(), "iqn.test", find)
		if err != nil {
			t.Fatalf("waitForDevice: %v", err)
		}
		if got != "/dev/sdc" {
			t.Errorf("device = %q, want /dev/sdc", got)
		}
		if calls != 2 {
			t.Errorf("find called %d times, want 2", calls)
		}
	})

	t.Run("times out", func(t *testing.T) {
		old := deviceWaitTimeout
		deviceWaitTimeout = 100 * time.Millisecond
		t.Cleanup(func() { deviceWaitTimeout = old })

		var calls int
		find := func(ctx context.Context, target string) (string, error) {
			calls++
			return "", errors.New("no device")
		}
		_, err := waitForDevice(context.Background(), "iqn.test", find)
		if err == nil {
			t.Fatal("waitForDevice succeeded despite find always failing")
		}
		if !strings.Contains(err.Error(), "iqn.test") {
			t.Errorf("error %q does not mention the target", err)
		}
	})

	t.Run("context cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		find := func(ctx context.Context, target string) (string, error) {
			return "", errors.New("no device")
		}
		if _, err := waitForDevice(ctx, "iqn.test", find); !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	})
}

// ---------- NodeStageVolume ----------

func TestNodeStageVolumeISCSI(t *testing.T) {
	const volumeID = "pvc-node-iscsi"
	cfg := nodeTestConfig()
	slot := cfg.Slot(volumeID)
	// The IQN comes from the router's disk table (discovery), not from a
	// locally configured prefix.
	iqn := "iqn.2000-02.com.mikrotik:" + slot
	startDiscoveryRouter(t, cfg, map[string]targetNames{slot: {iqn: iqn}})
	portal := cfg.TargetPortal

	// loginSeq is the iscsiadm sequence ensureIscsiSession runs when no
	// session exists yet: session check (ERR2_NO_MATCH) → sendtargets
	// discovery → login → session check (active).
	loginSeq := []string{
		"iscsiadm --mode session",
		"iscsiadm --mode discoverydb --type sendtargets --portal " + portal + " --discover",
		"iscsiadm --mode node --targetname " + iqn + " --portal " + portal + " --login",
		"iscsiadm --mode session",
	}

	t.Run("mount mode formats and mounts", func(t *testing.T) {
		host := newFakeHost(t)
		fakeMountTable(t, "") // nothing mounted yet
		dev := charDevices(t, 1)[0]
		fakeIscsiDiscovery(t, map[string]string{"ip-" + portal + "-iscsi-" + iqn + "-lun-1": dev}, nil)
		staging := filepath.Join(t.TempDir(), "staging")

		s := newNodeServer(NewConfigHolder(cfg))
		if _, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
			VolumeId:          volumeID,
			VolumeCapability:  mountCap(),
			StagingTargetPath: staging,
		}); err != nil {
			t.Fatalf("NodeStageVolume: %v", err)
		}

		// Golden: login sequence → blkid (no filesystem) → mkfs.ext4 →
		// mount. The device is the resolved by-path symlink target.
		want := append(append([]string{}, loginSeq...),
			"blkid -o value -s TYPE "+dev,
			"mkfs.ext4 -F "+dev,
			"mount -t ext4 "+dev+" "+staging,
		)
		assertCommands(t, host.commands(), want)
	})

	t.Run("xfs filesystem and mount options", func(t *testing.T) {
		xfsCfg := *cfg // share the fake router; vary the filesystem knobs
		xfsCfg.FSType = "xfs"
		xfsCfg.MountOptions = "noatime"
		host := newFakeHost(t)
		fakeMountTable(t, "")
		dev := charDevices(t, 1)[0]
		fakeIscsiDiscovery(t, map[string]string{"ip-" + portal + "-iscsi-" + iqn + "-lun-1": dev}, nil)
		staging := filepath.Join(t.TempDir(), "staging")

		s := newNodeServer(NewConfigHolder(&xfsCfg))
		if _, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
			VolumeId:          volumeID,
			VolumeCapability:  mountCap(),
			StagingTargetPath: staging,
		}); err != nil {
			t.Fatalf("NodeStageVolume: %v", err)
		}

		want := append(append([]string{}, loginSeq...),
			"blkid -o value -s TYPE "+dev,
			"mkfs.xfs -f "+dev,
			"mount -t xfs -o noatime "+dev+" "+staging,
		)
		assertCommands(t, host.commands(), want)
	})

	t.Run("existing filesystem is not reformatted", func(t *testing.T) {
		host := newFakeHost(t)
		t.Setenv("BLKID_OUT", "ext4") // blkid reports a filesystem already
		fakeMountTable(t, "")
		dev := charDevices(t, 1)[0]
		fakeIscsiDiscovery(t, map[string]string{"ip-" + portal + "-iscsi-" + iqn + "-lun-1": dev}, nil)
		staging := filepath.Join(t.TempDir(), "staging")

		s := newNodeServer(NewConfigHolder(cfg))
		if _, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
			VolumeId:          volumeID,
			VolumeCapability:  mountCap(),
			StagingTargetPath: staging,
		}); err != nil {
			t.Fatalf("NodeStageVolume: %v", err)
		}

		// No mkfs command: formatting is skipped for existing filesystems
		// so re-staging never destroys data.
		want := append(append([]string{}, loginSeq...),
			"blkid -o value -s TYPE "+dev,
			"mount -t ext4 "+dev+" "+staging,
		)
		assertCommands(t, host.commands(), want)
	})

	t.Run("block mode skips format and mount", func(t *testing.T) {
		host := newFakeHost(t)
		fakeMountTable(t, "")
		dev := charDevices(t, 1)[0]
		fakeIscsiDiscovery(t, map[string]string{"ip-" + portal + "-iscsi-" + iqn + "-lun-1": dev}, nil)

		s := newNodeServer(NewConfigHolder(cfg))
		// The CSI spec marks staging_target_path REQUIRED for
		// NodeStageVolume in every access mode (the CO always populates
		// it); block mode simply never mounts it.
		if _, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
			VolumeId:          volumeID,
			VolumeCapability:  blockCap(),
			StagingTargetPath: filepath.Join(t.TempDir(), "staging"),
		}); err != nil {
			t.Fatalf("NodeStageVolume: %v", err)
		}

		// Only the attach sequence runs — no blkid/mkfs/mount.
		assertCommands(t, host.commands(), loginSeq)
	})

	t.Run("mount failure surfaces as Internal", func(t *testing.T) {
		host := newFakeHost(t)
		t.Setenv("MOUNT_EXIT", "32")
		fakeMountTable(t, "")
		dev := charDevices(t, 1)[0]
		fakeIscsiDiscovery(t, map[string]string{"ip-" + portal + "-iscsi-" + iqn + "-lun-1": dev}, nil)
		staging := filepath.Join(t.TempDir(), "staging")

		s := newNodeServer(NewConfigHolder(cfg))
		_, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
			VolumeId:          volumeID,
			VolumeCapability:  mountCap(),
			StagingTargetPath: staging,
		})
		if status.Code(err) != codes.Internal {
			t.Fatalf("code = %v, want Internal", status.Code(err))
		}
		// The mount attempt was made (and failed) after formatting.
		got := host.commands()
		if len(got) != len(loginSeq)+3 || got[len(got)-1] != "mount -t ext4 "+dev+" "+staging {
			t.Errorf("commands = %v", got)
		}
	})
}

func TestNodeStageVolumeNVMe(t *testing.T) {
	const volumeID = "pvc-node-nvme"
	cfg := nodeTestConfig()
	slot := cfg.Slot(volumeID)
	// The NQN comes from the router's disk table (discovery).
	nqn := "nqn.2000-02.com.mikrotik:" + slot
	startDiscoveryRouter(t, cfg, map[string]targetNames{slot: {nqn: nqn}})

	t.Run("mount mode formats and mounts", func(t *testing.T) {
		host := newFakeHost(t)
		fakeMountTable(t, "")
		// Pre-create the controller so ensureNVMeSession short-circuits;
		// the fabrics-write path is covered by TestEnsureNVMeSession.
		root := fakeNVMeSysfs(t,
			map[string]string{"nvme0": nqn},
			map[string][]string{"nvme0": {"nvme0n1"}})
		dev := filepath.Join(root, "dev", "nvme0n1")
		staging := filepath.Join(t.TempDir(), "staging")

		s := newNodeServer(NewConfigHolder(cfg))
		if _, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
			VolumeId:          volumeID,
			VolumeContext:     map[string]string{"protocol": "nvme-tcp"},
			VolumeCapability:  mountCap(),
			StagingTargetPath: staging,
		}); err != nil {
			t.Fatalf("NodeStageVolume: %v", err)
		}

		// NVMe attach needs no host commands (raw sysfs I/O); only the
		// format/mount steps shell out.
		assertCommands(t, host.commands(), []string{
			"blkid -o value -s TYPE " + dev,
			"mkfs.ext4 -F " + dev,
			"mount -t ext4 " + dev + " " + staging,
		})
	})

	t.Run("block mode runs no host commands", func(t *testing.T) {
		host := newFakeHost(t)
		fakeMountTable(t, "")
		fakeNVMeSysfs(t,
			map[string]string{"nvme0": nqn},
			map[string][]string{"nvme0": {"nvme0n1"}})

		s := newNodeServer(NewConfigHolder(cfg))
		if _, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
			VolumeId:          volumeID,
			VolumeContext:     map[string]string{"protocol": "nvme-tcp"},
			VolumeCapability:  blockCap(),
			StagingTargetPath: filepath.Join(t.TempDir(), "staging"),
		}); err != nil {
			t.Fatalf("NodeStageVolume: %v", err)
		}
		assertCommands(t, host.commands(), nil)
	})

	t.Run("validation", func(t *testing.T) {
		host := newFakeHost(t)
		s := newNodeServer(NewConfigHolder(cfg))
		ctx := context.Background()

		if _, err := s.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
			VolumeCapability: blockCap(),
		}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("missing volume_id: code = %v, want InvalidArgument", status.Code(err))
		}
		if _, err := s.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
			VolumeId:         "v1",
			VolumeContext:    map[string]string{"protocol": "fibre-channel"},
			VolumeCapability: blockCap(),
		}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("bad protocol: code = %v, want InvalidArgument", status.Code(err))
		}
		// The request was rejected before any host command ran.
		assertCommands(t, host.commands(), nil)

		// Mount mode without a staging path: the attach runs (the fake
		// sysfs has this volume's controller), then the request is rejected.
		fakeNVMeSysfs(t,
			map[string]string{"nvme0": nqn},
			map[string][]string{"nvme0": {"nvme0n1"}})
		if _, err := s.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
			VolumeId:         volumeID,
			VolumeContext:    map[string]string{"protocol": "nvme-tcp"},
			VolumeCapability: mountCap(),
		}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("missing staging path: code = %v, want InvalidArgument", status.Code(err))
		}
	})
}

func TestNodeStageVolumeNFS(t *testing.T) {
	const volumeID = "pvc-node-nfs"
	cfg := nfsNodeTestConfig()
	slot := cfg.Slot(volumeID)
	// The mount source is <portal-host>:/<export-root>/<subvolume-path>: the
	// node derives the host from its own CR config (PortalHost strips the
	// iSCSI port), and subvolumes are not top-level NFS exports, so the
	// source carries the full path.
	source := "10.0.1.1:/sata2/k8s-nfs-vols/" + slot
	// The fake router records commands but is never touched by the NFS path:
	// NFS attach has no target discovery (NFS volumes have no RouterOS disk
	// entry at all).
	r := startDiscoveryRouter(t, cfg, nil)

	t.Run("mount options are access-mode aware", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			mode csi.VolumeCapability_AccessMode_Mode
			want string // the -o value; "" means no -o flag (kernel defaults)
		}{
			{"RWX forces cache-bypass", csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER, "noac,actimeo=0,lookupcache=none"},
			{"multi-node single-writer forces cache-bypass", csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER, "noac,actimeo=0,lookupcache=none"},
			{"RWO keeps kernel defaults", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER, ""},
			{"single-node reader-only keeps kernel defaults", csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY, ""},
			{"multi-node reader-only keeps kernel defaults", csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY, ""},
			{"absent access mode keeps kernel defaults", csi.VolumeCapability_AccessMode_UNKNOWN, ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				host := newFakeHost(t)
				fakeMountTable(t, "")
				staging := filepath.Join(t.TempDir(), "staging")

				s := newNodeServer(NewConfigHolder(cfg))
				if _, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
					VolumeId:          volumeID,
					VolumeContext:     map[string]string{"protocol": "nfs"},
					VolumeCapability:  mountCapMode(tc.mode),
					StagingTargetPath: staging,
				}); err != nil {
					t.Fatalf("NodeStageVolume: %v", err)
				}

				// The only host command is the NFS mount: no blkid, no
				// mkfs (the subvolume already carries the pool filesystem).
				var want string
				if tc.want != "" {
					want = "mount -t nfs -o " + tc.want + " " + source + " " + staging
				} else {
					want = "mount -t nfs " + source + " " + staging
				}
				assertCommands(t, host.commands(), []string{want})
			})
		}
	})

	t.Run("NFS attach issues zero RouterOS commands", func(t *testing.T) {
		host := newFakeHost(t)
		fakeMountTable(t, "")
		staging := filepath.Join(t.TempDir(), "staging")

		s := newNodeServer(NewConfigHolder(cfg))
		if _, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
			VolumeId:          volumeID,
			VolumeContext:     map[string]string{"protocol": "nfs"},
			VolumeCapability:  mountCapMode(csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER),
			StagingTargetPath: staging,
		}); err != nil {
			t.Fatalf("NodeStageVolume: %v", err)
		}
		// The local mount runs, but the router is never touched: NFS
		// attach has no target discovery.
		assertCommands(t, host.commands(), []string{
			"mount -t nfs -o noac,actimeo=0,lookupcache=none " + source + " " + staging,
		})
		assertCommands(t, r.executed(), nil)
	})

	t.Run("block mode is rejected", func(t *testing.T) {
		host := newFakeHost(t)
		fakeMountTable(t, "")

		s := newNodeServer(NewConfigHolder(cfg))
		_, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
			VolumeId:          volumeID,
			VolumeContext:     map[string]string{"protocol": "nfs"},
			VolumeCapability:  blockCap(),
			StagingTargetPath: filepath.Join(t.TempDir(), "staging"),
		})
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("code = %v, want InvalidArgument", status.Code(err))
		}
		// The rejection happens before any host command ran.
		assertCommands(t, host.commands(), nil)
	})

	t.Run("CR nfsMountOptions replaces the derived set", func(t *testing.T) {
		overrideCfg := *cfg
		overrideCfg.NFSMountOptions = "rw,hard,nfsvers=4.1"
		host := newFakeHost(t)
		fakeMountTable(t, "")
		staging := filepath.Join(t.TempDir(), "staging")

		s := newNodeServer(NewConfigHolder(&overrideCfg))
		if _, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
			VolumeId:          volumeID,
			VolumeContext:     map[string]string{"protocol": "nfs"},
			VolumeCapability:  mountCapMode(csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER),
			StagingTargetPath: staging,
		}); err != nil {
			t.Fatalf("NodeStageVolume: %v", err)
		}
		// The CR override replaces the cache-bypass set even for RWX.
		assertCommands(t, host.commands(), []string{
			"mount -t nfs -o rw,hard,nfsvers=4.1 " + source + " " + staging,
		})
	})

	t.Run("missing NFS export root fails loudly", func(t *testing.T) {
		noRootCfg := *cfg
		noRootCfg.NFSExportRoot = ""
		host := newFakeHost(t)
		fakeMountTable(t, "")

		s := newNodeServer(NewConfigHolder(&noRootCfg))
		_, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
			VolumeId:          volumeID,
			VolumeContext:     map[string]string{"protocol": "nfs"},
			VolumeCapability:  mountCap(),
			StagingTargetPath: filepath.Join(t.TempDir(), "staging"),
		})
		if status.Code(err) != codes.Internal {
			t.Fatalf("code = %v, want Internal", status.Code(err))
		}
		// The rejection happens before any host command ran.
		assertCommands(t, host.commands(), nil)
	})
}

// ---------- NodePublishVolume ----------

func TestNodePublishVolume(t *testing.T) {
	const volumeID = "pvc-node-publish"
	cfg := nodeTestConfig()
	slot := cfg.Slot(volumeID)
	// Both export names come from the router's disk table (discovery).
	iqn := "iqn.2000-02.com.mikrotik:" + slot
	nqn := "nqn.2000-02.com.mikrotik:" + slot
	startDiscoveryRouter(t, cfg, map[string]targetNames{slot: {iqn: iqn, nqn: nqn}})
	portal := cfg.TargetPortal

	t.Run("mount mode binds staging onto target", func(t *testing.T) {
		host := newFakeHost(t)
		fakeMountTable(t, "")
		dev := charDevices(t, 1)[0]
		fakeIscsiDiscovery(t, map[string]string{"ip-" + portal + "-iscsi-" + iqn + "-lun-1": dev}, nil)
		staging := t.TempDir() // a directory: bind source is a directory
		target := filepath.Join(t.TempDir(), "pod")

		s := newNodeServer(NewConfigHolder(cfg))
		if _, err := s.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
			VolumeId:          volumeID,
			VolumeCapability:  mountCap(),
			StagingTargetPath: staging,
			TargetPath:        target,
		}); err != nil {
			t.Fatalf("NodePublishVolume: %v", err)
		}

		// Attach runs the login sequence (publish may follow a stage whose
		// session was torn down), then the bind mount.
		want := []string{
			"iscsiadm --mode session",
			"iscsiadm --mode discoverydb --type sendtargets --portal " + portal + " --discover",
			"iscsiadm --mode node --targetname " + iqn + " --portal " + portal + " --login",
			"iscsiadm --mode session",
			"mount --bind " + staging + " " + target,
		}
		assertCommands(t, host.commands(), want)
	})

	t.Run("readonly mount mode adds the remount", func(t *testing.T) {
		host := newFakeHost(t)
		fakeMountTable(t, "")
		dev := charDevices(t, 1)[0]
		fakeIscsiDiscovery(t, map[string]string{"ip-" + portal + "-iscsi-" + iqn + "-lun-1": dev}, nil)
		staging := t.TempDir()
		target := filepath.Join(t.TempDir(), "pod")

		s := newNodeServer(NewConfigHolder(cfg))
		if _, err := s.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
			VolumeId:          volumeID,
			VolumeCapability:  mountCap(),
			StagingTargetPath: staging,
			TargetPath:        target,
			Readonly:          true,
		}); err != nil {
			t.Fatalf("NodePublishVolume: %v", err)
		}

		got := host.commands()
		last := got[len(got)-1]
		if last != "mount -o remount,ro,bind "+target {
			t.Errorf("last command = %q, want the read-only remount", last)
		}
		if got[len(got)-2] != "mount --bind "+staging+" "+target {
			t.Errorf("second-to-last command = %q, want the bind mount", got[len(got)-2])
		}
	})

	t.Run("block mode exposes the raw device", func(t *testing.T) {
		host := newFakeHost(t)
		fakeMountTable(t, "")
		dev := charDevices(t, 1)[0]
		fakeIscsiDiscovery(t, map[string]string{"ip-" + portal + "-iscsi-" + iqn + "-lun-1": dev}, nil)
		target := filepath.Join(t.TempDir(), "pod") // must become a regular file

		s := newNodeServer(NewConfigHolder(cfg))
		if _, err := s.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
			VolumeId:         volumeID,
			VolumeCapability: blockCap(),
			TargetPath:       target,
		}); err != nil {
			t.Fatalf("NodePublishVolume: %v", err)
		}

		// prepareMountPoint creates target as a regular file for a
		// non-directory source, then bind-mounts the device onto it.
		got := host.commands()
		if got[len(got)-1] != "mount --bind "+dev+" "+target {
			t.Errorf("last command = %q, want the block bind mount", got[len(got)-1])
		}
		if fi, err := os.Lstat(target); err != nil || fi.Mode().IsDir() {
			t.Errorf("block-mode target %s: err=%v, want a regular file", target, err)
		}
	})

	t.Run("block mode NVMe needs no host commands", func(t *testing.T) {
		host := newFakeHost(t)
		fakeMountTable(t, "")
		root := fakeNVMeSysfs(t,
			map[string]string{"nvme0": nqn},
			map[string][]string{"nvme0": {"nvme0n1"}})
		dev := filepath.Join(root, "dev", "nvme0n1")
		target := filepath.Join(t.TempDir(), "pod")

		s := newNodeServer(NewConfigHolder(cfg))
		if _, err := s.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
			VolumeId:         volumeID,
			VolumeContext:    map[string]string{"protocol": "nvme-tcp"},
			VolumeCapability: blockCap(),
			TargetPath:       target,
		}); err != nil {
			t.Fatalf("NodePublishVolume: %v", err)
		}
		// Attach and device discovery are pure sysfs I/O; only the bind
		// mount shells out.
		assertCommands(t, host.commands(), []string{"mount --bind " + dev + " " + target})
	})

	t.Run("validation", func(t *testing.T) {
		host := newFakeHost(t)
		s := newNodeServer(NewConfigHolder(cfg))
		ctx := context.Background()

		if _, err := s.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
			TargetPath: "/tmp/x",
		}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("missing volume_id: code = %v, want InvalidArgument", status.Code(err))
		}
		if _, err := s.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
			VolumeId: volumeID,
		}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("missing target_path: code = %v, want InvalidArgument", status.Code(err))
		}
		if _, err := s.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
			VolumeId:         volumeID,
			VolumeContext:    map[string]string{"protocol": "fcoe"},
			VolumeCapability: blockCap(),
			TargetPath:       "/tmp/x",
		}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("bad protocol: code = %v, want InvalidArgument", status.Code(err))
		}
		// All rejections happened before any host command ran.
		assertCommands(t, host.commands(), nil)
	})
}

func TestNodePublishVolumeNFS(t *testing.T) {
	const volumeID = "pvc-node-nfs-pub"
	cfg := nfsNodeTestConfig()
	r := startDiscoveryRouter(t, cfg, nil) // never touched by the NFS path

	t.Run("mount mode binds the staged NFS mount", func(t *testing.T) {
		host := newFakeHost(t)
		fakeMountTable(t, "")
		staging := t.TempDir() // a directory: bind source is a directory
		target := filepath.Join(t.TempDir(), "pod")

		s := newNodeServer(NewConfigHolder(cfg))
		if _, err := s.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
			VolumeId:          volumeID,
			VolumeContext:     map[string]string{"protocol": "nfs"},
			VolumeCapability:  mountCap(),
			StagingTargetPath: staging,
			TargetPath:        target,
		}); err != nil {
			t.Fatalf("NodePublishVolume: %v", err)
		}

		// The only host command is the bind mount: no iscsiadm, no
		// mount -t nfs (that was the stage step), and zero RouterOS
		// commands.
		assertCommands(t, host.commands(), []string{"mount --bind " + staging + " " + target})
		assertCommands(t, r.executed(), nil)
	})

	t.Run("block mode is rejected", func(t *testing.T) {
		host := newFakeHost(t)
		fakeMountTable(t, "")

		s := newNodeServer(NewConfigHolder(cfg))
		_, err := s.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
			VolumeId:         volumeID,
			VolumeContext:    map[string]string{"protocol": "nfs"},
			VolumeCapability: blockCap(),
			TargetPath:       filepath.Join(t.TempDir(), "pod"),
		})
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("code = %v, want InvalidArgument", status.Code(err))
		}
		// The rejection happens before any host command ran.
		assertCommands(t, host.commands(), nil)
	})
}

// ---------- NodeUnstageVolume / NodeUnpublishVolume ----------

func TestNodeUnstageVolume(t *testing.T) {
	const volumeID = "pvc-node-unstage"
	const nvmeVolumeID = "pvc-node-unstage-nvme"
	cfg := nodeTestConfig()
	slot := cfg.Slot(volumeID)
	nvmeSlot := cfg.Slot(nvmeVolumeID)
	// The export names come from the router's disk table (discovery). The
	// iSCSI-only disk reports an empty NQN and the NVMe-only disk an empty
	// IQN (that transport's export is disabled): unstage must skip the
	// transports the router does not export for the slot.
	iqn := "iqn.2000-02.com.mikrotik:" + slot
	nqn := "nqn.2000-02.com.mikrotik:" + nvmeSlot
	startDiscoveryRouter(t, cfg, map[string]targetNames{
		slot:     {iqn: iqn},
		nvmeSlot: {nqn: nqn},
	})
	portal := cfg.TargetPortal

	t.Run("iscsi: tears the session down, idempotently", func(t *testing.T) {
		host := newFakeHost(t)
		fakeNVMeSysfs(t, nil, nil) // empty fake sysfs: NVMe teardown no-ops
		mounts := fakeMountTable(t, "")
		dev := charDevices(t, 1)[0]
		fakeIscsiDiscovery(t, map[string]string{"ip-" + portal + "-iscsi-" + iqn + "-lun-1": dev}, nil)
		staging := filepath.Join(t.TempDir(), "staging")

		s := newNodeServer(NewConfigHolder(cfg))
		ctx := context.Background()
		if _, err := s.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
			VolumeId:          volumeID,
			VolumeCapability:  mountCap(),
			StagingTargetPath: staging,
		}); err != nil {
			t.Fatalf("NodeStageVolume: %v", err)
		}
		// Stage left a session behind; make the fake mount table report the
		// staging path as mounted so unmountPath runs.
		if err := os.WriteFile(mounts, []byte(dev+" "+staging+" ext4 rw 0 0\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		if _, err := s.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{
			VolumeId:          volumeID,
			StagingTargetPath: staging,
		}); err != nil {
			t.Fatalf("NodeUnstageVolume: %v", err)
		}

		// After the first unstage the session is gone, so the second one
		// only runs the session check (ERR2_NO_MATCH → no-op).
		want := []string{
			// stage: login sequence + format + mount
			"iscsiadm --mode session",
			"iscsiadm --mode discoverydb --type sendtargets --portal " + portal + " --discover",
			"iscsiadm --mode node --targetname " + iqn + " --portal " + portal + " --login",
			"iscsiadm --mode session",
			"blkid -o value -s TYPE " + dev,
			"mkfs.ext4 -F " + dev,
			"mount -t ext4 " + dev + " " + staging,
			// unstage: unmount + session check + logout
			"umount " + staging,
			"iscsiadm --mode session",
			"iscsiadm --mode node --targetname " + iqn + " --portal " + portal + " --logout",
		}
		assertCommands(t, host.commands(), want)

		// A successful umount drops the entry from the mount table (real
		// systems update /proc/mounts); emulate that so the second unstage
		// sees an unmounted staging path.
		if err := os.WriteFile(mounts, nil, 0o644); err != nil {
			t.Fatal(err)
		}

		if _, err := s.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{
			VolumeId:          volumeID,
			StagingTargetPath: staging,
		}); err != nil {
			t.Fatalf("second NodeUnstageVolume: %v", err)
		}
		// The staging path is no longer mounted (unmountPath no-ops) and
		// the iSCSI session is gone after the first unstage: only the
		// session check runs (exit 21 → "no session" → no logout command).
		assertCommands(t, host.commands(), append(want, "iscsiadm --mode session"))
	})

	t.Run("nvme: deletes the controller, no iscsi logout", func(t *testing.T) {
		host := newFakeHost(t)
		fakeNVMeSysfs(t,
			map[string]string{"nvme0": nqn},
			map[string][]string{"nvme0": {"nvme0n1"}})
		fakeMountTable(t, "")

		s := newNodeServer(NewConfigHolder(cfg))
		ctx := context.Background()
		if _, err := s.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{
			VolumeId:          nvmeVolumeID,
			StagingTargetPath: filepath.Join(t.TempDir(), "staging"),
		}); err != nil {
			t.Fatalf("NodeUnstageVolume: %v", err)
		}

		// The NVMe controller for the volume's NQN is deleted via the
		// sysfs delete_controller attribute. No iscsiadm command runs at
		// all: discovery reports the slot as not iSCSI-exported, so the
		// iSCSI teardown is skipped entirely.
		deleteFile := filepath.Join(sysNVMeDir, "nvme0", "delete_controller")
		data, err := os.ReadFile(deleteFile)
		if err != nil {
			t.Fatalf("delete_controller write: %v", err)
		}
		if strings.TrimSpace(string(data)) != "1" {
			t.Errorf("delete_controller content = %q, want 1", data)
		}
		assertCommands(t, host.commands(), nil)
	})
}

func TestNodeUnstageVolumeNFS(t *testing.T) {
	const volumeID = "pvc-node-nfs-unstage"
	cfg := nfsNodeTestConfig()
	slot := cfg.Slot(volumeID)
	source := "10.0.1.1:/sata2/k8s-nfs-vols/" + slot
	r := startDiscoveryRouter(t, cfg, nil) // empty disk table: NFS slots never exist

	host := newFakeHost(t)
	mounts := fakeMountTable(t, "")
	staging := filepath.Join(t.TempDir(), "staging")

	s := newNodeServer(NewConfigHolder(cfg))
	ctx := context.Background()
	if _, err := s.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
		VolumeId:          volumeID,
		VolumeContext:     map[string]string{"protocol": "nfs"},
		VolumeCapability:  mountCapMode(csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER),
		StagingTargetPath: staging,
	}); err != nil {
		t.Fatalf("NodeStageVolume: %v", err)
	}
	// Make the fake mount table report the staging path as mounted so
	// unmountPath runs.
	if err := os.WriteFile(mounts, []byte(source+" "+staging+" nfs4 rw 0 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := s.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{
		VolumeId:          volumeID,
		StagingTargetPath: staging,
	}); err != nil {
		t.Fatalf("NodeUnstageVolume: %v", err)
	}

	// Unstage: umount + one disk-table query (cache miss) that answers
	// empty → every transport teardown is a no-op. No iscsiadm logout, no
	// NVMe controller deletion.
	wantHost := []string{
		"mount -t nfs -o noac,actimeo=0,lookupcache=none " + source + " " + staging,
		"umount " + staging,
	}
	wantRouter := []string{fmt.Sprintf(`/disk/print detail where slot=%q`, slot)}
	assertCommands(t, host.commands(), wantHost)
	assertCommands(t, r.executed(), wantRouter)

	// A successful umount drops the entry from the mount table (real systems
	// update /proc/mounts); emulate that so the second unstage sees an
	// unmounted staging path. The names cache is warm: no further router
	// queries and no further host commands.
	if err := os.WriteFile(mounts, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{
		VolumeId:          volumeID,
		StagingTargetPath: staging,
	}); err != nil {
		t.Fatalf("second NodeUnstageVolume: %v", err)
	}
	assertCommands(t, host.commands(), wantHost)
	assertCommands(t, r.executed(), wantRouter)
}

func TestNodeUnpublishVolume(t *testing.T) {
	host := newFakeHost(t)
	s := newNodeServer(NewConfigHolder(nodeTestConfig()))
	ctx := context.Background()

	if _, err := s.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("missing target_path: code = %v, want InvalidArgument", status.Code(err))
	}

	target := filepath.Join(t.TempDir(), "pod")
	if _, err := s.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{TargetPath: target}); err != nil {
		t.Fatalf("NodeUnpublishVolume (not mounted): %v", err)
	}
	// Not a mount point → no-op, no commands.
	assertCommands(t, host.commands(), nil)

	// Now report the target as mounted and verify umount runs.
	fakeMountTable(t, "/dev/null "+target+" ext4 rw 0 0\n")
	if _, err := s.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{TargetPath: target}); err != nil {
		t.Fatalf("NodeUnpublishVolume (mounted): %v", err)
	}
	assertCommands(t, host.commands(), []string{"umount " + target})
}
