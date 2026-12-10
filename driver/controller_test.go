package driver

import (
	"context"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func testConfig(t *testing.T, router *fakeRouter) *Config {
	t.Helper()
	return &Config{
		Host:         "127.0.0.1",
		Port:         router.addrPort(),
		User:         "admin",
		Password:     "secret",
		Storage:      "storage",
		Subvol:       "k8s-vols",
		Prefix:       "ocp",
		TargetPortal: "10.0.1.1:3260",
		FSType:       "ext4",
	}
}

// assertCommands checks that the recorded RouterOS commands equal want, in
// order. Extra commands beyond want cause failure.
func assertCommands(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("command count = %d, want %d\ngot:\n%s\nwant:\n%s",
			len(got), len(want), strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("command %d:\n got: %s\nwant: %s", i, got[i], want[i])
		}
	}
}

// TestCreateVolumeCommands verifies the exact RouterOS CLI commands issued
// for a fresh volume match mikrotik-csi-implementation.adoc.
func TestCreateVolumeCommands(t *testing.T) {
	router := newFakeRouter(t)
	router.setRespond(func(cmd string) string { return "" }) // nothing exists yet

	cs := newControllerServer(NewConfigHolder(testConfig(t, router)))

	const name = "pvc-test"
	volumeID := deterministicID(name)
	// RouterOS caps slot names at 32 chars. Slot() truncates: prefix "ocp"
	// + "-" + ID[:19] + "-" + sha256(fullID)[:8]. For "pvc-test" the
	// deterministic ID is 68eba7889c1fd5362e4745883b764041 and its
	// fingerprint is 9161c5da, giving exactly 32 chars:
	const slot = "ocp-68eba7889c1fd5362e4-9161c5da"

	// The router reports the slot's iSCSI export name; the driver echoes it
	// in VolumeContext (discovered, never derived locally).
	const iqn = "iqn.2000-02.com.mikrotik:" + slot
	router.setDiskDiscovery(map[string]targetNames{slot: {iqn: iqn}})

	resp, err := cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name:               name,
		CapacityRange:      &csi.CapacityRange{RequiredBytes: 1 << 30},
		VolumeCapabilities: []*csi.VolumeCapability{mountCap()},
	})
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	if got := resp.GetVolume().GetVolumeId(); got != volumeID {
		t.Fatalf("volume id = %q, want %q", got, volumeID)
	}
	if got := resp.GetVolume().GetCapacityBytes(); got != 1<<30 {
		t.Fatalf("capacity = %d, want %d", got, 1<<30)
	}
	if got := resp.GetVolume().GetVolumeContext()["iqn"]; got != iqn {
		t.Errorf("VolumeContext[iqn] = %q, want %q", got, iqn)
	}

	assertCommands(t, router.executed(), []string{
		// Same-name capacity check (idempotency semantics): the disk table
		// is the source of truth for the provisioned size.
		`/disk/print detail where slot="` + slot + `"`,
		`/disk/btrfs/subvolume/print where name="k8s-vols"`,
		`/disk/btrfs/subvolume/add fs=storage name="k8s-vols"`,
		// RouterOS name= matching uses the BARE name attribute, so the
		// existence check uses the slot, not the full path.
		`/disk/btrfs/subvolume/print where name="` + slot + `"`,
		`/disk/btrfs/subvolume/add fs=storage name="k8s-vols/` + slot + `"`,
		`/disk/print detail where slot="` + slot + `"`,
		// ensureVolume's disk-existence check: setDiskDiscovery renders the
		// disk as present, so no /disk/add is needed.
		// Target-name discovery: the router is the source of truth for the
		// IQN echoed into VolumeContext.
		`/disk/print detail where slot="` + slot + `"`,
	})
}

// TestCreateVolumeIdempotent verifies that no create commands are issued
// when the subvolume and disk export already exist (CO retry after a lost
// response).
func TestCreateVolumeIdempotent(t *testing.T) {
	router := newFakeRouter(t)
	router.setRespond(func(cmd string) string {
		if strings.Contains(cmd, " where ") {
			return "0 ;;exists"
		}
		return ""
	})

	cs := newControllerServer(NewConfigHolder(testConfig(t, router)))
	if _, err := cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name:               "pvc-test",
		CapacityRange:      &csi.CapacityRange{RequiredBytes: 1 << 30},
		VolumeCapabilities: []*csi.VolumeCapability{mountCap()},
	}); err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}

	for _, cmd := range router.executed() {
		if strings.Contains(cmd, "/add ") {
			t.Errorf("unexpected create command issued: %s", cmd)
		}
	}
}

// TestCreateVolumeCloneFromSnapshot verifies the clone command sequence from
// mikrotik-csi-implementation.adoc.
func TestCreateVolumeCloneFromSnapshot(t *testing.T) {
	router := newFakeRouter(t)
	const snapshotID = "snap-source-id"
	// The snapshot source must appear to exist: CreateVolume validates the
	// content source against the router (CSI: NotFound when the source
	// snapshot is missing), so the source existence check answers non-empty
	// while every other query stays empty.
	router.setRespond(func(cmd string) string {
		if cmd == `/disk/btrfs/subvolume/print where name="ocp-`+snapshotID+`"` {
			return "0 ;;exists"
		}
		return ""
	})

	cs := newControllerServer(NewConfigHolder(testConfig(t, router)))

	const name = "cloned-pvc"
	// Slot() truncates: deterministicID("cloned-pvc") is
	// 3d03db68765ad93bfcea28304a4ba649, fingerprint 2d4eef22.
	const slot = "ocp-3d03db68765ad93bfce-2d4eef22"

	resp, err := cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name: name,
		VolumeContentSource: &csi.VolumeContentSource{
			Type: &csi.VolumeContentSource_Snapshot{
				Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: snapshotID},
			},
		},
		VolumeCapabilities: []*csi.VolumeCapability{mountCap()},
	})
	if err != nil {
		t.Fatalf("CreateVolume (clone): %v", err)
	}
	// The response MUST echo the request's content source: external-
	// provisioner rejects (and deletes the freshly created volume) any
	// CreateVolume response for a DataSource-backed PVC whose
	// Volume.ContentSource is nil — "volume content source missing".
	// Without the echo, CDI's smart-clone tmp-pvc churns forever.
	if got := resp.GetVolume().GetContentSource().GetSnapshot().GetSnapshotId(); got != snapshotID {
		t.Fatalf("CreateVolume response ContentSource.SnapshotId = %q, want %q", got, snapshotID)
	}

	assertCommands(t, router.executed(), []string{
		// Same-name capacity check (the disk table is the source of
		// truth for the provisioned size; unknown size accepts the request).
		`/disk/print detail where slot="` + slot + `"`,
		// Source validation: the snapshot source must exist on the router.
		`/disk/btrfs/subvolume/print where name="ocp-` + snapshotID + `"`,
		`/disk/btrfs/subvolume/print where name="k8s-vols"`,
		`/disk/btrfs/subvolume/add fs=storage name="k8s-vols"`,
		`/disk/btrfs/subvolume/print where name="` + slot + `"`,
		`/disk/btrfs/subvolume/add fs=storage parent="ocp-` + snapshotID + `" name="k8s-vols/` + slot + `" read-only=no`,
		`/disk/print detail where slot="` + slot + `"`,
		`/disk/add type=file file-path="storage/k8s-vols/` + slot + `/volume.img" slot="` + slot + `" iscsi-export=yes`,
		// Target-name discovery (best-effort; the fake router reports no
		// disk yet, so VolumeContext omits the iqn).
		`/disk/print detail where slot="` + slot + `"`,
	})
}

// TestCreateVolumeMissingSourceNotFound verifies the CSI spec rule that
// CreateVolume with a content source that does not exist fails with NotFound:
// both an unknown snapshot source and an unknown source volume.
func TestCreateVolumeMissingSourceNotFound(t *testing.T) {
	router := newFakeRouter(t)
	router.setRespond(func(cmd string) string { return "" }) // nothing exists

	cs := newControllerServer(NewConfigHolder(testConfig(t, router)))

	_, err := cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name:               "vol-from-missing-snap",
		VolumeCapabilities: []*csi.VolumeCapability{mountCap()},
		VolumeContentSource: &csi.VolumeContentSource{
			Type: &csi.VolumeContentSource_Snapshot{
				Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: "non-existing-snapshot-id"},
			},
		},
	})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("CreateVolume (missing snapshot source) err = %v, want NotFound", err)
	}

	_, err = cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name:               "vol-from-missing-vol",
		VolumeCapabilities: []*csi.VolumeCapability{mountCap()},
		VolumeContentSource: &csi.VolumeContentSource{
			Type: &csi.VolumeContentSource_Volume{
				Volume: &csi.VolumeContentSource_VolumeSource{VolumeId: "fake-vol-id"},
			},
		},
	})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("CreateVolume (missing source volume) err = %v, want NotFound", err)
	}

	// A rejected source must not leave anything behind: no /add commands.
	for _, cmd := range router.executed() {
		if strings.Contains(cmd, "/add ") {
			t.Errorf("unexpected create command issued for missing source: %s", cmd)
		}
	}
}

// TestCreateVolumeNVMeProtocol verifies that a StorageClass "protocol:
// nvme-tcp" parameter switches the RouterOS export flag to nvme-tcp-export
// and that the VolumeContext echoes the protocol-specific identifiers the
// node plugin needs (nqn, trsvcid) instead of the iSCSI ones.
func TestCreateVolumeNVMeProtocol(t *testing.T) {
	router := newFakeRouter(t)
	router.setRespond(func(cmd string) string { return "" })

	cfg := testConfig(t, router)
	cfg.NVMeTCPPort = 4420
	cs := newControllerServer(NewConfigHolder(cfg))

	const name = "pvc-nvme"
	// Slot() truncates: deterministicID("pvc-nvme") is
	// 48bd2b8e8b646263a37dd0b0f4acee50, fingerprint bd2a8506.
	const slot = "ocp-48bd2b8e8b646263a37-bd2a8506"

	// The router reports the slot's NVMe-oF/TCP export name; the driver
	// echoes it (plus the port) in VolumeContext.
	const nqn = "nqn.2000-02.com.mikrotik:" + slot
	router.setDiskDiscovery(map[string]targetNames{slot: {nqn: nqn}})

	resp, err := cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name:               name,
		CapacityRange:      &csi.CapacityRange{RequiredBytes: 1 << 30},
		VolumeCapabilities: []*csi.VolumeCapability{blockCap()},
		Parameters:         map[string]string{"protocol": "nvme-tcp"},
	})
	if err != nil {
		t.Fatalf("CreateVolume (nvme-tcp): %v", err)
	}

	assertCommands(t, router.executed(), []string{
		// Same-name capacity check: setDiskDiscovery renders the slot's
		// disk with size=1 073 741 824, matching the request.
		`/disk/print detail where slot="` + slot + `"`,
		`/disk/btrfs/subvolume/print where name="k8s-vols"`,
		`/disk/btrfs/subvolume/add fs=storage name="k8s-vols"`,
		`/disk/btrfs/subvolume/print where name="` + slot + `"`,
		`/disk/btrfs/subvolume/add fs=storage name="k8s-vols/` + slot + `"`,
		`/disk/print detail where slot="` + slot + `"`,
		// ensureVolume's disk-existence check: setDiskDiscovery answers
		// non-empty, so no /disk/add is needed.
		// Target-name discovery: the router is the source of truth for the
		// NQN echoed into VolumeContext.
		`/disk/print detail where slot="` + slot + `"`,
	})

	vc := resp.GetVolume().GetVolumeContext()
	if got := vc["protocol"]; got != "nvme-tcp" {
		t.Errorf("VolumeContext[protocol] = %q, want nvme-tcp", got)
	}
	if got := vc["nqn"]; got != nqn {
		t.Errorf("VolumeContext[nqn] = %q, want %q", got, nqn)
	}
	if got := vc["trsvcid"]; got != "4420" {
		t.Errorf("VolumeContext[trsvcid] = %q, want 4420", got)
	}
	if _, ok := vc["iqn"]; ok {
		t.Error("NVMe VolumeContext must not carry an iSCSI iqn key")
	}
}

// TestCreateVolumeProtocolDefault verifies that an absent (or empty)
// "protocol" parameter keeps the historical iSCSI behavior.
func TestCreateVolumeProtocolDefault(t *testing.T) {
	router := newFakeRouter(t)
	router.setRespond(func(cmd string) string { return "" })

	cs := newControllerServer(NewConfigHolder(testConfig(t, router)))

	// Give the fake router a disk for the volume's slot so discovery
	// succeeds and VolumeContext carries the discovered IQN.
	slot := cs.cfgs.Get().Slot(deterministicID("pvc-default-proto"))
	router.setDiskDiscovery(map[string]targetNames{
		slot: {iqn: "iqn.2000-02.com.mikrotik:" + slot},
	})

	resp, err := cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name:               "pvc-default-proto",
		CapacityRange:      &csi.CapacityRange{RequiredBytes: 1 << 30},
		VolumeCapabilities: []*csi.VolumeCapability{mountCap()},
	})
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	vc := resp.GetVolume().GetVolumeContext()
	if got := vc["protocol"]; got != "iscsi" {
		t.Errorf("VolumeContext[protocol] = %q, want iscsi", got)
	}
	if _, ok := vc["iqn"]; !ok {
		t.Error("iSCSI VolumeContext must carry the iqn key")
	}
	if _, ok := vc["nqn"]; ok {
		t.Error("iSCSI VolumeContext must not carry an nqn key")
	}
}

// TestCreateVolumeRejectsUnknownProtocol verifies that a typo'd SC parameter
// fails loudly instead of silently picking a transport.
func TestCreateVolumeRejectsUnknownProtocol(t *testing.T) {
	router := newFakeRouter(t)
	router.setRespond(func(cmd string) string { return "" })

	cs := newControllerServer(NewConfigHolder(testConfig(t, router)))

	_, err := cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name:               "pvc-bad-proto",
		CapacityRange:      &csi.CapacityRange{RequiredBytes: 1 << 30},
		VolumeCapabilities: []*csi.VolumeCapability{mountCap()},
		Parameters:         map[string]string{"protocol": "fibre-channel"},
	})
	if err == nil {
		t.Fatal("CreateVolume with unknown protocol accepted, want rejection")
	}
	if !strings.Contains(err.Error(), "unsupported protocol") {
		t.Errorf("error = %v, want unsupported protocol", err)
	}
	// No side effects: nothing was created on the router.
	if cmds := router.executed(); len(cmds) != 0 {
		t.Errorf("commands issued despite rejected protocol: %v", cmds)
	}
}

func TestDeleteVolumeCommands(t *testing.T) {
	router := newFakeRouter(t)
	router.setRespond(func(cmd string) string { return "0 ;;exists" })

	cs := newControllerServer(NewConfigHolder(testConfig(t, router)))
	const volumeID = "vol123"
	slot := "ocp-" + volumeID

	if _, err := cs.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: volumeID}); err != nil {
		t.Fatalf("DeleteVolume: %v", err)
	}

	assertCommands(t, router.executed(), []string{
		`/disk/remove [find slot="` + slot + `"]`,
		`/disk/btrfs/subvolume/remove [find fs=storage name="` + slot + `"]`,
	})
}

func TestSnapshotLifecycle(t *testing.T) {
	router := newFakeRouter(t)
	// The size query (/disk/print detail) must return a realistic RouterOS
	// detail print so the driver can parse the source volume's provisioned
	// size into CSI Snapshot.size_bytes -> VolumeSnapshotContent
	// .status.restoreSize, which CDI's smart clone requires. Note the
	// decoy compound fields "file-size=" and "sector-size=", which must
	// NOT be mistaken for the disk's size.
	router.setRespond(func(cmd string) string {
		if strings.HasPrefix(cmd, `/disk/print detail`) {
			return "Flags: B - BLOCK-DEVICE; i - ISCSI-EXPORT\n" +
				` 3 Bi type=file slot="ocp-vol123" slot-default=""` + "\n" +
				"     parent=\"\" fs=-\n" +
				"     model=\"/storage/k8s-vols/ocp-vol123/volume.img\"\n" +
				"     size=1 073 741 824 mount-filesystem=yes mount-read-only=no compress=no\n" +
				"     sector-size=512 raid-master=none nvme-tcp-export=no iscsi-export=yes\n" +
				"     file-path=/storage/k8s-vols/ocp-vol123/volume.img file-size=1.0GiB file-offset=0\n"
		}
		return ""
	})

	cs := newControllerServer(NewConfigHolder(testConfig(t, router)))

	resp, err := cs.CreateSnapshot(context.Background(), &csi.CreateSnapshotRequest{
		Name:           "snapshot-one",
		SourceVolumeId: "vol123",
	})
	if err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	snapshotID := resp.GetSnapshot().GetSnapshotId()
	if snapshotID == "" {
		t.Fatal("empty snapshot id")
	}
	// The csi-snapshotter sidecar mirrors these response fields into the
	// VolumeSnapshotContent status. ReadyToUse=false (the zero value) would
	// leave the VSC stuck at readyToUse=false forever even though every
	// CreateSnapshot RPC succeeded — this was the live E2E blocker.
	if !resp.GetSnapshot().GetReadyToUse() {
		t.Fatal("CreateSnapshot response must set Snapshot.ReadyToUse=true")
	}
	if resp.GetSnapshot().GetSourceVolumeId() != "vol123" {
		t.Fatalf("CreateSnapshot response SourceVolumeId = %q, want vol123", resp.GetSnapshot().GetSourceVolumeId())
	}
	if resp.GetSnapshot().GetCreationTime() == nil {
		t.Fatal("CreateSnapshot response must set Snapshot.CreationTime")
	}
	// SizeBytes must carry the source volume's provisioned size parsed from
	// the router's disk table; 0 breaks CDI smart clones ("snapshot missing
	// restoresize").
	if got := resp.GetSnapshot().GetSizeBytes(); got != 1073741824 {
		t.Fatalf("CreateSnapshot response SizeBytes = %d, want 1073741824", got)
	}

	// Snapshot create + delete; each preceded by its existence check.
	// Slot() truncates the 32-hex snapshot id: "ocp-" + id[:19] + "-" +
	// sha256(id)[:8] = ocp-3a3594ab2d8398efea7-c7c782d6 (32 chars).
	const snapSlot = "ocp-3a3594ab2d8398efea7-c7c782d6"
	assertCommands(t, router.executed(), []string{
		// SizeBytes query: the source volume's disk entry, filtered by slot.
		`/disk/print detail where slot="ocp-vol123"`,
		// CreateSnapshot ensures the "<subvol>/snapshots" dir subvolume
		// first: RouterOS rejects a multi-element name whose directory
		// part does not exist ("could not open"). The existence check is
		// "print where" (standalone `find` is a no-op over SSH exec on
		// RouterOS 7.25.2) and uses the BARE name attribute ("snapshots"),
		// the add the full path.
		`/disk/btrfs/subvolume/print where name="snapshots"`,
		`/disk/btrfs/subvolume/add fs=storage name="k8s-vols/snapshots"`,
		// name= matching uses the BARE name attribute.
		`/disk/btrfs/subvolume/print where name="` + snapSlot + `"`,
		`/disk/btrfs/subvolume/add fs=storage parent="ocp-vol123" name="k8s-vols/snapshots/` + snapSlot + `" read-only=yes`,
	})

	router.setRespond(nil)
	if _, err := cs.DeleteSnapshot(context.Background(), &csi.DeleteSnapshotRequest{SnapshotId: snapshotID}); err != nil {
		t.Fatalf("DeleteSnapshot: %v", err)
	}

	got := router.executed()
	assertCommands(t, got[5:], []string{
		`/disk/btrfs/subvolume/remove [find fs=storage name="` + snapSlot + `"]`,
	})
}

// TestSnapshotNameCollision verifies the CSI spec rule enforced by
// controllerServer.snapSources: creating a snapshot with an existing name but
// a DIFFERENT source volume ID fails with AlreadyExists, while the same
// name+source stays idempotent and deleting the snapshot frees the name.
func TestSnapshotNameCollision(t *testing.T) {
	router := newFakeRouter(t)
	cs := newControllerServer(NewConfigHolder(testConfig(t, router)))

	sameName := &csi.CreateSnapshotRequest{Name: "snap-x", SourceVolumeId: "vol1"}
	if _, err := cs.CreateSnapshot(context.Background(), sameName); err != nil {
		t.Fatalf("first CreateSnapshot: %v", err)
	}
	// Idempotent retry: same name, same source.
	if _, err := cs.CreateSnapshot(context.Background(), sameName); err != nil {
		t.Fatalf("idempotent CreateSnapshot: %v", err)
	}
	// Name collision with a different source: AlreadyExists.
	_, err := cs.CreateSnapshot(context.Background(), &csi.CreateSnapshotRequest{Name: "snap-x", SourceVolumeId: "vol2"})
	if status.Code(err) != codes.AlreadyExists {
		t.Fatalf("cross-source name collision err = %v, want AlreadyExists", err)
	}

	// Deleting the snapshot frees the name again.
	snapshotID := deterministicID("snap-x")
	router.setRespond(nil)
	if _, err := cs.DeleteSnapshot(context.Background(), &csi.DeleteSnapshotRequest{SnapshotId: snapshotID}); err != nil {
		t.Fatalf("DeleteSnapshot: %v", err)
	}
	if _, err := cs.CreateSnapshot(context.Background(), &csi.CreateSnapshotRequest{Name: "snap-x", SourceVolumeId: "vol2"}); err != nil {
		t.Fatalf("CreateSnapshot after delete: %v", err)
	}
}

func TestValidateVolumeCapabilities(t *testing.T) {
	router := newFakeRouter(t)
	// The volume-existence check queries /disk/print detail where slot=...;
	// non-empty output means the disk exists. Only the queried volume's slot
	// matches, so unknown volumes answer empty (NotFound).
	router.setRespond(func(cmd string) string {
		if strings.HasPrefix(cmd, `/disk/print detail where slot="ocp-vol123"`) {
			return "Flags: B - BLOCK-DEVICE\n" +
				` 0 B type=file slot="ocp-vol123"` + "\n"
		}
		return ""
	})
	cs := newControllerServer(NewConfigHolder(testConfig(t, router)))

	singleNode := &csi.VolumeCapability{
		AccessMode: &csi.VolumeCapability_AccessMode{
			Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		},
	}
	multiNode := &csi.VolumeCapability{
		AccessMode: &csi.VolumeCapability_AccessMode{
			Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
		},
	}

	// All access modes are accepted for an existing volume: RouterOS targets
	// accept multiple initiator sessions per LUN (E2E-proven RWX multi-attach
	// on both block transports), so multi-node modes are honored at the
	// transport level.
	resp, err := cs.ValidateVolumeCapabilities(context.Background(), &csi.ValidateVolumeCapabilitiesRequest{
		VolumeId:           "vol123",
		VolumeCapabilities: []*csi.VolumeCapability{singleNode, multiNode},
	})
	if err != nil {
		t.Fatalf("capability accepted: %v", err)
	}
	if resp.GetConfirmed() == nil {
		t.Fatal("ValidateVolumeCapabilities: confirmed response expected")
	}

	// Spec-mandated rejection cases: missing volume_id, empty capability
	// list, and a volume that does not exist on the router.
	if _, err := cs.ValidateVolumeCapabilities(context.Background(), &csi.ValidateVolumeCapabilitiesRequest{
		VolumeCapabilities: []*csi.VolumeCapability{singleNode},
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("missing volume_id: got %v, want InvalidArgument", err)
	}
	if _, err := cs.ValidateVolumeCapabilities(context.Background(), &csi.ValidateVolumeCapabilitiesRequest{
		VolumeId: "vol123",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty capability list: got %v, want InvalidArgument", err)
	}
	if _, err := cs.ValidateVolumeCapabilities(context.Background(), &csi.ValidateVolumeCapabilitiesRequest{
		VolumeId:           "vol-missing",
		VolumeCapabilities: []*csi.VolumeCapability{singleNode},
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing volume: got %v, want NotFound", err)
	}
}

// ---------------------------------------------------------------------------
// NFS protocol goldens (subvolume-only provisioning: no disk-table writes)
// ---------------------------------------------------------------------------

// testNFSConfig extends testConfig with the NFS pool fields. The pool fs
// label ("sata1") deliberately differs from the pool disk's mount-point
// ("sata2"): on the live ROSE router the physical sata2 disk carries btrfs
// fs label "sata1" (Step 0 finding 5) — the two must never be conflated.
func testNFSConfig(t *testing.T, router *fakeRouter) *Config {
	t.Helper()
	cfg := testConfig(t, router)
	cfg.NFSStorage = "sata1"
	cfg.NFSExportRoot = "sata2"
	cfg.NFSSubvol = "k8s-nfs-vols"
	return cfg
}

// TestCreateVolumeNFSCommands verifies the NFS provisioning sequence: fs-scoped
// subvolume existence checks, NO disk-table commands at all, and a registry
// capacity record. The iSCSI/NVMe goldens above must stay byte-identical —
// the NFS branches are additive.
func TestCreateVolumeNFSCommands(t *testing.T) {
	router := newFakeRouter(t)
	router.setRespond(func(cmd string) string { return "" }) // nothing exists yet

	cs := newControllerServer(NewConfigHolder(testNFSConfig(t, router)))
	reg, fakeDyn := newTestRegistry(t)
	cs.registry = reg

	// deterministicID("nfs-pvc") = 465453c6a63d0ad83a44184bbe257bb0; Slot()
	// truncates: "ocp-" + ID[:19] + "-" + sha256(fullID)[:8] = 32 chars.
	const volumeID = "465453c6a63d0ad83a44184bbe257bb0"
	const slot = "ocp-465453c6a63d0ad83a4-a626a111"

	resp, err := cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name:               "nfs-pvc",
		CapacityRange:      &csi.CapacityRange{RequiredBytes: 1 << 30},
		Parameters:         map[string]string{"protocol": "nfs"},
		VolumeCapabilities: []*csi.VolumeCapability{mountCap()},
	})
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	if got := resp.GetVolume().GetVolumeId(); got != volumeID {
		t.Fatalf("volume id = %q, want %q", got, volumeID)
	}
	vc := resp.GetVolume().GetVolumeContext()
	if vc["protocol"] != "nfs" {
		t.Errorf("VolumeContext[protocol] = %q, want nfs", vc["protocol"])
	}
	if vc["slot"] != slot {
		t.Errorf("VolumeContext[slot] = %q, want %q", vc["slot"], slot)
	}
	if vc["portal"] != "10.0.1.1:3260" {
		t.Errorf("VolumeContext[portal] = %q, want the configured TargetPortal", vc["portal"])
	}
	// NFS volumes carry no target name: the node mounts an NFS subpath, and
	// target discovery (which would query the disk table) is skipped.
	if _, ok := vc["iqn"]; ok {
		t.Error("NFS VolumeContext must not carry iqn")
	}
	if _, ok := vc["nqn"]; ok {
		t.Error("NFS VolumeContext must not carry nqn")
	}

	assertCommands(t, router.executed(), []string{
		// Tree root ensure: fs-SCOPED existence check — RouterOS name=
		// matching compares the bare last component across ALL btrfs fs, so
		// the NFS path must scope by fs or a same-named subvolume on the
		// iSCSI storage fs would false-positive "exists".
		`/disk/btrfs/subvolume/print where fs=sata1 name="k8s-nfs-vols"`,
		`/disk/btrfs/subvolume/add fs=sata1 name="k8s-nfs-vols"`,
		// Volume subvolume: bare name filter (matching RouterOS semantics),
		// fs-scoped. Fresh volume: no parent=, no read-only=.
		`/disk/btrfs/subvolume/print where fs=sata1 name="` + slot + `"`,
		`/disk/btrfs/subvolume/add fs=sata1 name="k8s-nfs-vols/` + slot + `"`,
	})

	// The NFS path NEVER touches the disk table (Step 0 finding 11: even a
	// no-op /disk/set on a live entry triggers umount/remount attempts).
	for _, cmd := range router.executed() {
		if !strings.HasPrefix(cmd, "/disk/btrfs/subvolume/") {
			t.Errorf("NFS path issued a non-subvolume command: %s", cmd)
		}
	}

	// Soft capacity accounting: the registry recorded the volume.
	vols := fetchVolumes(t, fakeDyn)
	if len(vols) != 1 {
		t.Fatalf("registry volumes = %d, want 1: %v", len(vols), vols)
	}
	e, ok := vols[0].(map[string]interface{})
	if !ok {
		t.Fatalf("registry entry is %T, want map", vols[0])
	}
	if e["volumeID"] != volumeID || e["slot"] != slot {
		t.Errorf("registry entry = %v, want volumeID=%q slot=%q", e, volumeID, slot)
	}
	n, ok := e["capacityBytes"].(int64)
	if !ok || n != 1<<30 {
		t.Errorf("registry capacityBytes = %v, want %d", e["capacityBytes"], 1<<30)
	}
}

// TestCreateVolumeNFSCloneFromSnapshot verifies the parent= shape for NFS
// clones: the snapshot-source existence check keeps the historical BARE name
// filter (unchanged command shape), while provisioning happens on the pool fs.
func TestCreateVolumeNFSCloneFromSnapshot(t *testing.T) {
	router := newFakeRouter(t)
	// The source snapshot must appear to exist (CSI: NotFound when missing);
	// its bare name attribute is Slot("nfs-snap-src") = "ocp-nfs-snap-src"
	// (short ID: no truncation).
	const snapSlot = "ocp-nfs-snap-src"
	router.setRespond(func(cmd string) string {
		if cmd == `/disk/btrfs/subvolume/print where name="`+snapSlot+`"` {
			return "0 ;;exists"
		}
		return ""
	})

	cs := newControllerServer(NewConfigHolder(testNFSConfig(t, router)))
	reg, fakeDyn := newTestRegistry(t)
	cs.registry = reg

	// deterministicID("nfs-cloned-pvc") = 1e4e115765d7b1ab0ddbfd2ecb127ef4.
	const slot = "ocp-1e4e115765d7b1ab0dd-cb5c3e08"

	resp, err := cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name: "nfs-cloned-pvc",
		VolumeContentSource: &csi.VolumeContentSource{
			Type: &csi.VolumeContentSource_Snapshot{
				Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: "nfs-snap-src"},
			},
		},
		Parameters:         map[string]string{"protocol": "nfs"},
		VolumeCapabilities: []*csi.VolumeCapability{mountCap()},
	})
	if err != nil {
		t.Fatalf("CreateVolume (NFS clone): %v", err)
	}
	if resp.GetVolume().GetVolumeContext()["protocol"] != "nfs" {
		t.Errorf("VolumeContext[protocol] = %q, want nfs", resp.GetVolume().GetVolumeContext()["protocol"])
	}

	assertCommands(t, router.executed(), []string{
		// Snapshot-source existence check: BARE name filter (historical
		// shape — name= matching compares the last component across all fs).
		`/disk/btrfs/subvolume/print where name="` + snapSlot + `"`,
		// Pool-fs provisioning: tree root, then the clone with parent=
		// pointing at the source snapshot's BARE name.
		`/disk/btrfs/subvolume/print where fs=sata1 name="k8s-nfs-vols"`,
		`/disk/btrfs/subvolume/add fs=sata1 name="k8s-nfs-vols"`,
		`/disk/btrfs/subvolume/print where fs=sata1 name="` + slot + `"`,
		`/disk/btrfs/subvolume/add fs=sata1 parent="` + snapSlot + `" name="k8s-nfs-vols/` + slot + `" read-only=no`,
	})

	// Clone volumes carry no capacity request; the registry still records the
	// (zero) capacity so the entry exists for future accounting.
	vols := fetchVolumes(t, fakeDyn)
	if len(vols) != 1 {
		t.Fatalf("registry volumes = %d, want 1", len(vols))
	}
}

// TestCreateVolumeNFSCloneFromVolumeSource verifies the unified volumeExists
// path: the disk-table leg comes up empty (NFS source volumes have no disk
// entry), the subvolume leg (gated on the configured pool fs) confirms the
// source, and the clone lands on the pool fs.
func TestCreateVolumeNFSCloneFromVolumeSource(t *testing.T) {
	router := newFakeRouter(t)
	const srcSlot = "ocp-nfs-src-vol" // Slot("nfs-src-vol"), short: no truncation
	router.setRespond(func(cmd string) string {
		// Disk table: no entry (subvolume-only source volume).
		if strings.HasPrefix(cmd, "/disk/print detail") {
			return ""
		}
		// volumeExists' subvolume leg: the source volume's bare name matches.
		if cmd == `/disk/btrfs/subvolume/print where name="`+srcSlot+`"` {
			return "0 ;;exists"
		}
		return ""
	})

	cs := newControllerServer(NewConfigHolder(testNFSConfig(t, router)))
	reg, _ := newTestRegistry(t)
	cs.registry = reg

	// deterministicID("nfs-volsrc-pvc") = 3f4ba1a43d250d305c9ed6f9975d64d2.
	const slot = "ocp-3f4ba1a43d250d305c9-8927841b"

	if _, err := cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name: "nfs-volsrc-pvc",
		VolumeContentSource: &csi.VolumeContentSource{
			Type: &csi.VolumeContentSource_Volume{
				Volume: &csi.VolumeContentSource_VolumeSource{VolumeId: "nfs-src-vol"},
			},
		},
		Parameters:         map[string]string{"protocol": "nfs"},
		VolumeCapabilities: []*csi.VolumeCapability{mountCap()},
	}); err != nil {
		t.Fatalf("CreateVolume (NFS volume-source clone): %v", err)
	}

	assertCommands(t, router.executed(), []string{
		// volumeExists: disk-table leg (empty => not found there), then the
		// subvolume leg (gated on NFSStorage being configured).
		`/disk/print detail where slot="` + srcSlot + `"`,
		`/disk/btrfs/subvolume/print where name="` + srcSlot + `"`,
		// Clone on the pool fs, parented on the source's bare name.
		`/disk/btrfs/subvolume/print where fs=sata1 name="k8s-nfs-vols"`,
		`/disk/btrfs/subvolume/add fs=sata1 name="k8s-nfs-vols"`,
		`/disk/btrfs/subvolume/print where fs=sata1 name="` + slot + `"`,
		`/disk/btrfs/subvolume/add fs=sata1 parent="` + srcSlot + `" name="k8s-nfs-vols/` + slot + `" read-only=no`,
	})
}

// TestCreateVolumeNFSCapacityMismatch verifies the registry-backed idempotency
// check: same name + different capacity => AlreadyExists (with ZERO SSH
// commands — the capacity check is registry-only for NFS); same capacity =>
// accepted.
func TestCreateVolumeNFSCapacityMismatch(t *testing.T) {
	router := newFakeRouter(t)
	router.setRespond(func(cmd string) string { return "" })

	// deterministicID("nfs-pvc") = 465453c6a63d0ad83a44184bbe257bb0.
	const volumeID = "465453c6a63d0ad83a44184bbe257bb0"
	const slot = "ocp-465453c6a63d0ad83a4-a626a111"
	seed := func(capacity int64) []interface{} {
		return []interface{}{map[string]interface{}{
			"volumeID":      volumeID,
			"slot":          slot,
			"capacityBytes": capacity,
		}}
	}

	// Mismatch: the registry says 2 GiB, the request wants 1 GiB.
	cs := newControllerServer(NewConfigHolder(testNFSConfig(t, router)))
	reg, _ := newTestRegistry(t, registryObject(t, seed(2<<30)))
	cs.registry = reg
	_, err := cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name:               "nfs-pvc",
		CapacityRange:      &csi.CapacityRange{RequiredBytes: 1 << 30},
		Parameters:         map[string]string{"protocol": "nfs"},
		VolumeCapabilities: []*csi.VolumeCapability{mountCap()},
	})
	if status.Code(err) != codes.AlreadyExists {
		t.Fatalf("capacity mismatch err = %v, want AlreadyExists", err)
	}
	if got := router.executed(); len(got) != 0 {
		t.Errorf("capacity check issued %d SSH commands, want 0: %v", len(got), got)
	}

	// Match: the registry says 1 GiB, the request wants 1 GiB => accepted.
	cs2 := newControllerServer(NewConfigHolder(testNFSConfig(t, router)))
	reg2, fake2 := newTestRegistry(t, registryObject(t, seed(1<<30)))
	cs2.registry = reg2
	if _, err := cs2.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name:               "nfs-pvc",
		CapacityRange:      &csi.CapacityRange{RequiredBytes: 1 << 30},
		Parameters:         map[string]string{"protocol": "nfs"},
		VolumeCapabilities: []*csi.VolumeCapability{mountCap()},
	}); err != nil {
		t.Fatalf("matching-capacity CreateVolume: %v", err)
	}
	// The accepted request provisions normally (tree root + volume subvolume),
	// and the record upserts the existing entry (no duplicate).
	if vols := fetchVolumes(t, fake2); len(vols) != 1 {
		t.Fatalf("registry volumes after upsert = %d, want 1", len(vols))
	}
}

// TestDeleteVolumeNFS variants: detection drives which tear-down commands are
// issued. The NFS path removes the subvolume (fs-scoped remove) and forgets
// the registry entry; the block path is unchanged even when a pool is
// configured (an iscsi volume must still delete via /disk/remove).
func TestDeleteVolumeNFS(t *testing.T) {
	const volumeID = "nfs-src-vol"
	const slot = "ocp-nfs-src-vol" // Slot("nfs-src-vol"): short, no truncation

	t.Run("degraded registry falls back to disk probe", func(t *testing.T) {
		router := newFakeRouter(t)
		router.setRespond(func(cmd string) string { return "" }) // no disk entry
		cs := newControllerServer(NewConfigHolder(testNFSConfig(t, router)))
		cs.registry = &capacityRegistry{} // degraded: size() always 0

		if _, err := cs.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: volumeID}); err != nil {
			t.Fatalf("DeleteVolume: %v", err)
		}
		assertCommands(t, router.executed(), []string{
			// isNFSVolume fallback: pool configured + no disk entry => NFS.
			`/disk/print detail where slot="` + slot + `"`,
			// Bare name filter inside the find (never put slashes in it).
			`/disk/btrfs/subvolume/remove [find fs=sata1 name="` + slot + `"]`,
		})
	})

	t.Run("registry-first skips the disk probe", func(t *testing.T) {
		router := newFakeRouter(t)
		router.setRespond(func(cmd string) string { return "" })
		cs := newControllerServer(NewConfigHolder(testNFSConfig(t, router)))
		reg, fakeDyn := newTestRegistry(t, registryObject(t, []interface{}{
			map[string]interface{}{"volumeID": volumeID, "slot": slot, "capacityBytes": int64(1 << 30)},
		}))
		cs.registry = reg

		if _, err := cs.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: volumeID}); err != nil {
			t.Fatalf("DeleteVolume: %v", err)
		}
		// The registry entry short-circuits detection: no disk probe at all.
		assertCommands(t, router.executed(), []string{
			`/disk/btrfs/subvolume/remove [find fs=sata1 name="` + slot + `"]`,
		})
		// forget dropped the entry.
		if vols := fetchVolumes(t, fakeDyn); len(vols) != 0 {
			t.Fatalf("registry volumes after forget = %d, want 0: %v", len(vols), vols)
		}
	})

	t.Run("disk entry present keeps the block path", func(t *testing.T) {
		router := newFakeRouter(t)
		router.setRespond(func(cmd string) string {
			// The source volume IS a disk entry (iscsi): even with a pool
			// configured, DeleteVolume must use the historical block path.
			if _, ok := parseSlotQuery(cmd); ok {
				return renderDiskDetail(slot, targetNames{})
			}
			return ""
		})
		cs := newControllerServer(NewConfigHolder(testNFSConfig(t, router)))
		cs.registry = &capacityRegistry{} // degraded

		if _, err := cs.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: volumeID}); err != nil {
			t.Fatalf("DeleteVolume: %v", err)
		}
		assertCommands(t, router.executed(), []string{
			// isNFSVolume probe finds the disk entry => non-NFS.
			`/disk/print detail where slot="` + slot + `"`,
			`/disk/remove [find slot="` + slot + `"]`,
			`/disk/btrfs/subvolume/remove [find fs=storage name="` + slot + `"]`,
		})
	})
}

// TestCreateSnapshotNFS verifies the NFS snapshot path: fs detection via the
// (empty) disk table + configured pool, SizeBytes sourced from the capacity
// registry (NFS volumes have no disk-table size), the snapshot subvolume
// created on the pool fs, and DeleteSnapshot removing against the tracked fs.
func TestCreateSnapshotNFS(t *testing.T) {
	router := newFakeRouter(t)
	router.setRespond(func(cmd string) string { return "" }) // no disk entry, no subvolumes

	cs := newControllerServer(NewConfigHolder(testNFSConfig(t, router)))
	// The registry knows the source volume's capacity: NFS snapshots get
	// SizeBytes from here (CDI smart clone requires it).
	const srcVolumeID = "nfs-src-vol"
	const srcSlot = "ocp-nfs-src-vol"
	reg, _ := newTestRegistry(t, registryObject(t, []interface{}{
		map[string]interface{}{"volumeID": srcVolumeID, "slot": srcSlot, "capacityBytes": int64(1 << 30)},
	}))
	cs.registry = reg

	resp, err := cs.CreateSnapshot(context.Background(), &csi.CreateSnapshotRequest{
		Name:           "nfs-snapshot-one",
		SourceVolumeId: srcVolumeID,
	})
	if err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	if got := resp.GetSnapshot().GetSizeBytes(); got != 1<<30 {
		t.Fatalf("CreateSnapshot SizeBytes = %d, want 1073741824 (from the registry)", got)
	}
	if !resp.GetSnapshot().GetReadyToUse() {
		t.Fatal("CreateSnapshot response must set Snapshot.ReadyToUse=true")
	}

	// deterministicID("nfs-snapshot-one") = fd0c52cb9f7a08a7f1ad2d9a7bf27eb7;
	// Slot() truncates to ocp-fd0c52cb9f7a08a7f1a-8143faeb.
	const snapSlot = "ocp-fd0c52cb9f7a08a7f1a-8143faeb"
	assertCommands(t, router.executed(), []string{
		// fs detection: the disk-table probe comes up empty + a pool is
		// configured => the source is NFS (subvolume-only).
		`/disk/print detail where slot="` + srcSlot + `"`,
		// Snapshots dir ensure on the pool fs (fs-scoped check, full-path add).
		`/disk/btrfs/subvolume/print where fs=sata1 name="snapshots"`,
		`/disk/btrfs/subvolume/add fs=sata1 name="k8s-nfs-vols/snapshots"`,
		// Snapshot subvolume on the pool fs, parented on the source's bare name.
		`/disk/btrfs/subvolume/print where fs=sata1 name="` + snapSlot + `"`,
		`/disk/btrfs/subvolume/add fs=sata1 parent="` + srcSlot + `" name="k8s-nfs-vols/snapshots/` + snapSlot + `" read-only=yes`,
	})

	// DeleteSnapshot removes against the fs tracked in snapSources (sata1,
	// NOT the Storage fallback an untracked snapshot would use).
	router.setRespond(nil)
	if _, err := cs.DeleteSnapshot(context.Background(), &csi.DeleteSnapshotRequest{
		SnapshotId: deterministicID("nfs-snapshot-one"),
	}); err != nil {
		t.Fatalf("DeleteSnapshot: %v", err)
	}
	got := router.executed()
	assertCommands(t, got[5:], []string{
		`/disk/btrfs/subvolume/remove [find fs=sata1 name="` + snapSlot + `"]`,
	})
}

// TestPoolSubvolumeNamesParsing verifies the reconcile input parser: quoted and
// unquoted name= values, mid-token wrapped values, FS_ROOT exclusion, and
// de-duplication of bare names.
func TestPoolSubvolumeNamesParsing(t *testing.T) {
	router := newFakeRouter(t)
	// A realistic subvolume detail print: FS_ROOT rows (excluded), quoted
	// names, one unquoted name, one mid-token wrapped name (wrapMidToken),
	// and a duplicate bare name under a different full path.
	const wrapped = "ocp-wrapped-subvolume-name-aaaaaaaaaaaaaaaaaaaaaaa"
	router.setRespond(func(cmd string) string {
		if cmd == `/disk/btrfs/subvolume/print detail where fs=sata1` {
			return "Flags: * - DEFAULT\n" +
				" 1  * fs=sata1 top-level=*1D5B name=\"<FS_ROOT>\" fullname=\"\"\n" +
				" 2      fs=sata1 top-level=<FS_ROOT> name=\"k8s-nfs-vols\" fullname=\"k8s-nfs-vols\"\n" +
				" 3      fs=sata1 top-level=k8s-nfs-vols name=\"ocp-aaa-slot\" fullname=\"k8s-nfs-vols/ocp-aaa-slot\"\n" +
				" 4      fs=sata1 top-level=ocp-aaa-slot name=ocp-unquoted-slot fullname=\"k8s-nfs-vols/ocp-unquoted-slot\"\n" +
				" 5      fs=sata1 top-level=k8s-nfs-vols name=\"" + wrapMidToken(wrapped) + "\" fullname=\"k8s-nfs-vols/" + wrapped + "\"\n" +
				" 6      fs=sata1 top-level=k8s-nfs-vols name=\"other/ocp-aaa-slot\" fullname=\"other/ocp-aaa-slot\"\n"
		}
		return ""
	})
	cs := newControllerServer(NewConfigHolder(testNFSConfig(t, router)))

	names, err := cs.poolSubvolumeNames(context.Background())
	if err != nil {
		t.Fatalf("poolSubvolumeNames: %v", err)
	}
	want := []string{"k8s-nfs-vols", "ocp-aaa-slot", "ocp-unquoted-slot", wrapped}
	if len(names) != len(want) {
		t.Fatalf("names = %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Errorf("names[%d] = %q, want %q", i, names[i], want[i])
		}
	}

	// No pool configured => nil, and no command is issued at all.
	csNoPool := newControllerServer(NewConfigHolder(testConfig(t, router)))
	names, err = csNoPool.poolSubvolumeNames(context.Background())
	if err != nil || names != nil {
		t.Fatalf("no-pool: names=%v err=%v, want nil, nil", names, err)
	}
	if got := router.executed(); len(got) != 1 {
		t.Errorf("no-pool issued %d commands, want 1 (the fs=sata1 list only)", len(got))
	}
}
