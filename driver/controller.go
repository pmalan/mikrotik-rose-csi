package driver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type controllerServer struct {
	csi.UnimplementedControllerServer
	cfgs    *ConfigHolder
	mt      *MikrotikClient
	targets *targetResolver

	// registry is the driver-side soft capacity accounting for NFS volumes
	// (they are subvolume-only: no disk-table entry carries their size).
	// Controller mode only; it degrades to no-ops outside a cluster.
	registry *capacityRegistry

	// snapSources remembers which source volume each snapshot name was
	// created from, and on which btrfs fs the snapshot subvolume lives, so
	// CreateSnapshot can enforce the CSI spec rule: same name + different
	// source volume ID => AlreadyExists (the fs is needed by DeleteSnapshot,
	// whose remove is fs-scoped). RouterOS read-only subvolumes carry no
	// source metadata (the snapshot subvolume is a sibling under
	// <subvol>/snapshots, not a CoW child of the source), so the mapping
	// lives here. It is per-process: after a controller restart the map is
	// empty and a name collision with a different source is silently
	// accepted — the same behavior as before this check existed, so it is a
	// best-effort strengthening, never a regression. It also means an NFS
	// snapshot deleted after a controller restart falls back to the Storage
	// fs and leaks its subvolume — same accepted caveat class.
	snapSources sync.Map // snapshotID -> snapSourceEntry
}

// snapSourceEntry is the process-local record behind snapSources: the
// snapshot's source volume ID (for the AlreadyExists rule) and the btrfs fs
// its subvolume was created on (for DeleteSnapshot's fs-scoped remove).
type snapSourceEntry struct {
	sourceVolumeID string
	fs             string
}

func newControllerServer(cfgs *ConfigHolder) *controllerServer {
	mt := NewMikrotikClient(cfgs)
	return &controllerServer{
		cfgs:     cfgs,
		mt:       mt,
		targets:  newTargetResolver(mt),
		registry: newCapacityRegistry(),
	}
}

// deterministicID derives a stable plugin-generated ID from a CO-supplied
// name. The CSI spec requires COs to retry CreateVolume/CreateSnapshot with
// the same name for idempotency; deriving the ID from the name makes those
// retries land on the same RouterOS slot instead of creating duplicates.
func deterministicID(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:])[:32]
}

func (s *controllerServer) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	name := req.GetName()
	if name == "" {
		return nil, status.Error(codes.InvalidArgument, "CreateVolume: name is required")
	}
	if len(req.GetVolumeCapabilities()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "CreateVolume: volume_capabilities is required")
	}

	capacity := req.GetCapacityRange().GetRequiredBytes()
	if capacity <= 0 {
		capacity = defaultRequiredBytes
		logrus.WithField("volume", name).Warn("CreateVolume: no capacity range given, using default")
	}

	// Transport protocol selection: the StorageClass "protocol" parameter
	// ("iscsi" default, "nvme-tcp", or "nfs") arrives here via the CO as a
	// CreateVolume parameter. For block protocols it decides the RouterOS
	// export flag; for nfs it selects the Btrfs-subvolume path. Either way it
	// is echoed in VolumeContext so the node plugin attaches with the
	// matching transport.
	protocol, err := NormalizeProtocol(req.GetParameters()["protocol"])
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "CreateVolume: "+err.Error())
	}

	volumeID := deterministicID(name)
	slot := s.cfgs.Get().Slot(volumeID)
	subvolPath := s.cfgs.Get().SubvolumePath(volumeID)

	logrus.WithFields(logrus.Fields{
		"volume_id": volumeID, "slot": slot, "capacity": capacity, "protocol": protocol,
	}).Info("CreateVolume")

	// CSI idempotency semantics: the same name with the same capacity must
	// succeed and return the same volume ID; the same name with a DIFFERENT
	// capacity must fail with AlreadyExists. For iSCSI/NVMe the router's disk
	// table is the source of truth for the provisioned size; NFS volumes are
	// subvolume-only (no disk-table entry, ever), so the capacity registry
	// is their source of truth. An unknown size (0 — slot missing, query
	// failed, or registry degraded) accepts the request.
	var existingSize int64
	if protocol == ProtocolNFS {
		existingSize = s.registry.size(ctx, volumeID)
	} else {
		_, existingSize, _ = s.queryDiskEntry(ctx, slot)
	}
	if existingSize != 0 && existingSize != capacity {
		return nil, status.Errorf(codes.AlreadyExists,
			"CreateVolume %q: volume already exists with capacity %d bytes, requested %d bytes",
			name, existingSize, capacity)
	}

	// Clone source handling: parent subvolume path per mikrotik-csi-implementation.adoc.
	// RouterOS parent= matches the bare name attribute, not the full path.
	//
	// CSI spec: CreateVolume with a content source that does not exist must
	// fail with NotFound. The router is the source of truth: a snapshot is a
	// read-only subvolume under <subvol>/snapshots whose bare name attribute
	// is Slot(snapshotID), and a volume is a /disk entry whose slot is
	// Slot(volumeID). Validate BEFORE creating anything so a bad source never
	// leaves a half-created volume behind.
	parent := ""
	if src := req.GetVolumeContentSource(); src != nil {
		switch {
		case src.GetSnapshot() != nil:
			snapshotID := src.GetSnapshot().GetSnapshotId()
			if snapshotID == "" {
				return nil, status.Error(codes.InvalidArgument, "CreateVolume: volume_content_source.snapshot.snapshot_id is required")
			}
			// RouterOS 7.25.2's standalone find command is a no-op over
			// SSH exec; existence checks must use "print where" (which
			// prints nothing on no match).
			snapFind := fmt.Sprintf(`/disk/btrfs/subvolume/print where name=%q`, s.cfgs.Get().Slot(snapshotID))
			exists, err := s.mt.Exists(ctx, snapFind)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "CreateVolume %q: checking snapshot source %q: %v", name, snapshotID, err)
			}
			if !exists {
				return nil, status.Errorf(codes.NotFound, "CreateVolume %q: snapshot source %q not found", name, snapshotID)
			}
			// Snapshot subvolumes live under <subvol>/snapshots/:
			// "<subvol>/snapshots/<prefix>-<snapshotId>"
			parent = s.cfgs.Get().ParentName(s.cfgs.Get().SnapshotSubvolumePath(snapshotID))
		case src.GetVolume() != nil:
			sourceVolumeID := src.GetVolume().GetVolumeId()
			if sourceVolumeID == "" {
				return nil, status.Error(codes.InvalidArgument, "CreateVolume: volume_content_source.volume.volume_id is required")
			}
			// Unified existence check: iSCSI/NVMe source volumes are disk-table
			// entries; NFS source volumes are subvolume-only (no disk entry),
			// so see volumeExists.
			exists, err := s.volumeExists(ctx, s.cfgs.Get().Slot(sourceVolumeID))
			if err != nil {
				return nil, status.Errorf(codes.Internal, "CreateVolume %q: checking source volume %q: %v", name, sourceVolumeID, err)
			}
			if !exists {
				return nil, status.Errorf(codes.NotFound, "CreateVolume %q: source volume %q not found", name, sourceVolumeID)
			}
			parent = s.cfgs.Get().ParentName(s.cfgs.Get().SubvolumePath(sourceVolumeID))
		}
	}

	if protocol == ProtocolNFS {
		// NFS pool: subvolume-only provisioning on the pool fs — NO disk-table
		// writes at all (Step 0 finding 11: even a no-op /disk/set on a live
		// disk entry triggers umount/remount attempts, so the NFS path never
		// touches the disk table).
		cfg := s.cfgs.Get()
		if err := s.ensureSubvol(ctx, cfg.NFSSubvol, cfg.NFSStorage, true); err != nil {
			return nil, status.Errorf(codes.Internal, "CreateVolume %q: %v", name, err)
		}
		if err := s.ensurePoolSubvolume(ctx, cfg.NFSSubvolumePath(volumeID), parent, cfg.NFSStorage); err != nil {
			return nil, status.Errorf(codes.Internal, "CreateVolume %q: %v", name, err)
		}
		// Soft capacity accounting: the registry is the size source of truth for
		// NFS volumes (CreateSnapshot's SizeBytes, the idempotency capacity
		// check). Warn-only on failure — the router-side subvolume is what the
		// node mounts; the registry is bookkeeping, healed by startup reconcile.
		if err := s.registry.record(ctx, volumeID, slot, capacity); err != nil {
			logrus.WithError(err).WithField("volume_id", volumeID).
				Warn("CreateVolume: recording capacity in the registry failed (best-effort)")
		}
	} else {
		if err := s.ensureSubvol(ctx, s.cfgs.Get().Subvol, s.cfgs.Get().Storage, false); err != nil {
			return nil, status.Errorf(codes.Internal, "CreateVolume %q: %v", name, err)
		}
		if err := s.ensureVolume(ctx, slot, subvolPath, parent, capacity, protocol); err != nil {
			return nil, status.Errorf(codes.Internal, "CreateVolume %q: %v", name, err)
		}
	}

	volumeContext := map[string]string{
		"slot":     slot,
		"portal":   s.cfgs.Get().TargetPortal,
		"protocol": protocol,
	}
	// Echo the router's authoritative target name for observability (the PV
	// ends up carrying the real IQN/NQN). Discovery failure is non-fatal:
	// the node plugin resolves the names itself at attach time, and the
	// names are cached per slot after the first successful query. NFS volumes
	// carry no target name (the node mounts an NFS subpath), so discovery is
	// skipped for them.
	if protocol != ProtocolNFS {
		names, err := s.targets.namesForSlot(ctx, slot)
		if err != nil {
			logrus.WithError(err).WithField("slot", slot).
				Warn("CreateVolume: target name discovery failed; VolumeContext omits the target name")
		} else if protocol == ProtocolNVMeTCP {
			if names.nqn != "" {
				volumeContext["nqn"] = names.nqn
			}
			volumeContext["trsvcid"] = strconv.Itoa(s.cfgs.Get().NVMeTCPPort)
		} else if names.iqn != "" {
			volumeContext["iqn"] = names.iqn
		}
	}

	volume := &csi.Volume{
		VolumeId:      volumeID,
		CapacityBytes: capacity,
		VolumeContext: volumeContext,
	}
	// Echo the content source back when the request carried one. The CSI
	// spec requires it, and external-provisioner enforces it: for a PVC
	// with spec.dataSource it rejects any CreateVolume response whose
	// Volume.ContentSource is nil ("volume content source missing") and
	// deletes the freshly created volume — an endless provision/delete
	// churn. This is what CDI's smart-clone tmp-pvc (dataSource =
	// VolumeSnapshot) hit.
	if src := req.GetVolumeContentSource(); src != nil {
		volume.ContentSource = src
	}
	return &csi.CreateVolumeResponse{Volume: volume}, nil
}

// subvolumeFind builds the subvolume existence-check command for a BARE name
// attribute. fsScoped adds the explicit fs= filter: RouterOS name= matching
// compares the bare last path element across ALL btrfs filesystems, so the
// NFS pool path must scope by fs — a same-named subvolume on the iSCSI
// storage fs would otherwise false-positive "exists" and skip creating the
// pool-fs subvolume. The iSCSI/NVMe path keeps the historical bare filter
// (its command sequences are golden-tested byte-for-byte).
func subvolumeFind(fs string, fsScoped bool, bareName string) string {
	if fsScoped {
		return fmt.Sprintf(`/disk/btrfs/subvolume/print where fs=%s name=%q`, fs, bareName)
	}
	return fmt.Sprintf(`/disk/btrfs/subvolume/print where name=%q`, bareName)
}

// ensureSubvol creates a driver subvolume idempotently, matching
// mikrotik-csi-implementation.adoc's "check that subvolume exists, if not create"
// precondition. The existence check uses the BARE name attribute (RouterOS
// name= matching compares only the last path element), while the add uses
// the full multi-element path — whose directory part must already exist.
//
// fs is the btrfs filesystem the subvolume lives on (Storage for the
// iSCSI/NVMe trees, NFSStorage for the NFS pool trees); fsScoped selects the
// fs-scoped existence-check filter (see subvolumeFind).
func (s *controllerServer) ensureSubvol(ctx context.Context, subvol string, fs string, fsScoped bool) error {
	subvolFind := subvolumeFind(fs, fsScoped, s.cfgs.Get().ParentName(subvol))
	exists, err := s.mt.Exists(ctx, subvolFind)
	if err != nil {
		return fmt.Errorf("checking subvolume %q: %w", subvol, err)
	}
	if exists {
		return nil
	}
	if _, err := s.mt.Run(ctx, fmt.Sprintf(`/disk/btrfs/subvolume/add fs=%s name=%q`, fs, subvol)); err != nil && !isAlreadyExists(err.Error()) {
		return fmt.Errorf("creating subvolume %q: %w", subvol, err)
	}
	return nil
}

// ensurePoolSubvolume idempotently creates a subvolume on the NFS pool fs —
// the pool-fs analogue of ensureVolume's subvolume step, minus the disk-table
// registration: NFS volumes are subvolume-only, so no /disk/add is ever issued
// for them (Step 0 finding 11). Clones get parent= pointing at the source
// subvolume's BARE name (RouterOS resolves parent= within the same fs);
// fresh volumes get a plain writable subvolume, mirroring the iSCSI/NVMe
// shapes exactly.
func (s *controllerServer) ensurePoolSubvolume(ctx context.Context, subvolPath, parent, fs string) error {
	subvolFind := subvolumeFind(fs, true, s.cfgs.Get().ParentName(subvolPath))
	if exists, err := s.mt.Exists(ctx, subvolFind); err != nil {
		return fmt.Errorf("checking subvolume %q: %w", subvolPath, err)
	} else if !exists {
		var subvolCmd string
		if parent != "" {
			subvolCmd = fmt.Sprintf(`/disk/btrfs/subvolume/add fs=%s parent=%q name=%q read-only=no`, fs, parent, subvolPath)
		} else {
			subvolCmd = fmt.Sprintf(`/disk/btrfs/subvolume/add fs=%s name=%q`, fs, subvolPath)
		}
		if _, err := s.mt.Run(ctx, subvolCmd); err != nil && !isAlreadyExists(err.Error()) {
			return fmt.Errorf("creating subvolume %q: %w", subvolPath, err)
		}
	}
	return nil
}

// ensureVolume creates the volume's dedicated Btrfs subvolume and its
// exported file disk idempotently: only created when missing, with
// "already exists" races tolerated.
//
// Every volume — fresh or clone — is a dedicated subvolume holding
// volume.img:
//
//	/storage/<subvol>/<slot>/volume.img
//
// This matches mikrotik-csi-implementation.adoc, whose createSnapshot/deleteVolume/
// cloneVolume templates all reference the per-volume subvolume
// "<subvol>/<prefix>-<volumeId>" as the snapshot parent. Fresh volumes
// get a new writable subvolume and allocate volume.img via /disk/add
// file-size; clones get their subvolume (and volume.img) from the parent.
//
// protocol selects the RouterOS export flag on /disk/add: "iscsi-export=yes"
// for the iSCSI transport (default) or "nvme-tcp-export=yes" for NVMe-oF/TCP.
// The Btrfs subvolume layout is identical for both; only the export differs.
func (s *controllerServer) ensureVolume(ctx context.Context, slot, subvolPath, parent string, capacity int64, protocol string) error {
	diskFind := fmt.Sprintf(`/disk/print detail where slot=%q`, slot)

	// Ensure the volume's subvolume exists: cloned from the parent (snapshot
	// or source volume) when one is given, otherwise freshly created.
	// RouterOS name= matching compares the BARE name attribute, so the
	// existence check must use the bare slot name, not the full path.
	subvolFind := fmt.Sprintf(`/disk/btrfs/subvolume/print where name=%q`, slot)
	if exists, err := s.mt.Exists(ctx, subvolFind); err != nil {
		return fmt.Errorf("checking subvolume %q: %w", subvolPath, err)
	} else if !exists {
		var subvolCmd string
		if parent != "" {
			subvolCmd = fmt.Sprintf(`/disk/btrfs/subvolume/add fs=%s parent=%q name=%q read-only=no`,
				s.cfgs.Get().Storage, parent, subvolPath)
		} else {
			subvolCmd = fmt.Sprintf(`/disk/btrfs/subvolume/add fs=%s name=%q`, s.cfgs.Get().Storage, subvolPath)
		}
		if _, err := s.mt.Run(ctx, subvolCmd); err != nil && !isAlreadyExists(err.Error()) {
			return fmt.Errorf("creating subvolume %q: %w", subvolPath, err)
		}
	}

	// Fresh volumes allocate volume.img inside their subvolume; clone volumes
	// already contain it (it came with the cloned subvolume), so no size is
	// given for them. /disk/add registers the file as an exported disk in
	// both cases; the export flag depends on the requested protocol.
	exportFlag := "iscsi-export=yes"
	if protocol == ProtocolNVMeTCP {
		exportFlag = "nvme-tcp-export=yes"
	}
	var diskCmd string
	if parent == "" {
		diskCmd = fmt.Sprintf(`/disk/add type=file file-path=%q file-size=%d slot=%q %s`,
			s.cfgs.Get().Storage+"/"+subvolPath+"/volume.img", capacity, slot, exportFlag)
	} else {
		diskCmd = fmt.Sprintf(`/disk/add type=file file-path=%q slot=%q %s`,
			s.cfgs.Get().Storage+"/"+subvolPath+"/volume.img", slot, exportFlag)
	}

	exists, err := s.mt.Exists(ctx, diskFind)
	if err != nil {
		return fmt.Errorf("checking disk export %q: %w", slot, err)
	}
	if !exists {
		if _, err := s.mt.Run(ctx, diskCmd); err != nil && !isAlreadyExists(err.Error()) {
			return fmt.Errorf("creating disk export %q: %w", slot, err)
		}
	}
	return nil
}

func (s *controllerServer) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "DeleteVolume: volume_id is required")
	}
	slot := s.cfgs.Get().Slot(volumeID)
	logrus.WithField("slot", slot).Info("DeleteVolume")

	// NFS volumes are subvolume-only: they have no disk-table entry, so the
	// block path's /disk/remove has nothing to tear down. Detection is
	// registry-first (the registry is a CR, so it survives controller
	// restarts), falling back to "pool configured + no disk entry".
	if s.isNFSVolume(ctx, volumeID, slot) {
		// RouterOS name= matching compares the BARE name attribute, not the
		// full path: the volume subvolume "<nfsSubvol>/<slot>" is matched by
		// name=<slot> (flat — never put slashes in a find filter).
		if _, err := s.mt.Run(ctx, fmt.Sprintf(`/disk/btrfs/subvolume/remove [find fs=%s name=%q]`,
			s.cfgs.Get().NFSStorage, slot)); err != nil {
			return nil, status.Errorf(codes.Internal, "DeleteVolume %q: removing subvolume: %v", volumeID, err)
		}
		// Soft accounting: forget the capacity entry. Warn-only — the
		// router-side removal above is the real delete; the registry is
		// bookkeeping, healed by startup reconcile.
		if err := s.registry.forget(ctx, volumeID); err != nil {
			logrus.WithError(err).WithField("volume_id", volumeID).
				Warn("DeleteVolume: forgetting capacity registry entry failed (best-effort)")
		}
		return &csi.DeleteVolumeResponse{}, nil
	}

	// Find-based removal is idempotent: an empty find removes nothing.
	// Protocol-agnostic: /disk/remove tears down the disk entry regardless
	// of whether it was exported over iSCSI or NVMe-oF/TCP.
	if _, err := s.mt.Run(ctx, fmt.Sprintf(`/disk/remove [find slot=%q]`, slot)); err != nil {
		return nil, status.Errorf(codes.Internal, "DeleteVolume %q: removing disk export: %v", volumeID, err)
	}
	// RouterOS name= matching compares the BARE name attribute, not the full
	// path: the volume subvolume "k8s-vols/<slot>" is matched by name=<slot>.
	if _, err := s.mt.Run(ctx, fmt.Sprintf(`/disk/btrfs/subvolume/remove [find fs=%s name=%q]`,
		s.cfgs.Get().Storage, slot)); err != nil {
		return nil, status.Errorf(codes.Internal, "DeleteVolume %q: removing subvolume: %v", volumeID, err)
	}
	return &csi.DeleteVolumeResponse{}, nil
}

func (s *controllerServer) CreateSnapshot(ctx context.Context, req *csi.CreateSnapshotRequest) (*csi.CreateSnapshotResponse, error) {
	name := req.GetName()
	if name == "" {
		return nil, status.Error(codes.InvalidArgument, "CreateSnapshot: name is required")
	}
	sourceVolumeID := req.GetSourceVolumeId()
	if sourceVolumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "CreateSnapshot: source_volume_id is required")
	}

	// SizeBytes is mirrored by the external-snapshotter sidecar into
	// VolumeSnapshotContent.status.restoreSize, and CDI's smart-clone
	// controller refuses to proceed without it ("snapshot missing
	// restoresize"): it sizes the clone PVC from the snapshot's restoreSize.
	// The CSI CreateSnapshotRequest carries no capacity or protocol, so resolve
	// BOTH the source volume's provisioned size and its transport fs from a
	// SINGLE disk-table query (one query per CreateSnapshot, as before): a
	// disk entry means iSCSI/NVMe (the subvolume lives on the Storage fs and
	// the disk carries the size); a CONFIRMED-absent entry with a pool
	// configured means NFS (subvolume-only provisioning — the size then comes
	// from the capacity registry). A query ERROR keeps the historical Storage
	// fs (do not guess a protocol from a failed query). 0 = unknown → the
	// same lenient path as before.
	sourceSlot := s.cfgs.Get().Slot(sourceVolumeID)
	entryExists, entrySize, entryErr := s.queryDiskEntry(ctx, sourceSlot)
	sourceFS := s.cfgs.Get().Storage
	sourceScoped := false
	sizeBytes := entrySize
	if !entryExists && entryErr == nil && s.cfgs.Get().NFSStorage != "" {
		sourceFS = s.cfgs.Get().NFSStorage
		sourceScoped = true
		if sizeBytes == 0 {
			sizeBytes = s.registry.size(ctx, sourceVolumeID)
		}
	}

	snapshotID := deterministicID(name)
	// CSI spec: a snapshot name is unique per source volume — creating a
	// snapshot with an existing name but a DIFFERENT source volume ID must
	// fail with AlreadyExists. The router cannot tell us this (read-only
	// subvolumes carry no source metadata), so the mapping is tracked in
	// the controller process. The entry's fs is what DeleteSnapshot needs
	// for its fs-scoped remove.
	entry := snapSourceEntry{sourceVolumeID: sourceVolumeID, fs: sourceFS}
	if prev, loaded := s.snapSources.LoadOrStore(snapshotID, entry); loaded {
		if prevEntry, ok := prev.(snapSourceEntry); ok && prevEntry.sourceVolumeID != sourceVolumeID {
			return nil, status.Errorf(codes.AlreadyExists,
				"CreateSnapshot: snapshot %q already exists with a different source volume (have %v, want %v)",
				name, prevEntry.sourceVolumeID, sourceVolumeID)
		}
	}
	// RouterOS requires the directory part of a multi-element subvolume name
	// to exist before the subvolume can be created ("could not open"
	// otherwise), so ensure the "<tree>/snapshots" directory subvolume first.
	// The tree follows the source volume's protocol: k8s-vols/snapshots on
	// the Storage fs (iSCSI/NVMe) or k8s-nfs-vols/snapshots on the pool fs
	// (NFS).
	var snapDir, snapPath string
	if sourceScoped {
		snapDir = s.cfgs.Get().NFSSnapshotDir()
		snapPath = s.cfgs.Get().NFSSnapshotSubvolumePath(snapshotID)
	} else {
		snapDir = s.cfgs.Get().SnapshotDir()
		snapPath = s.cfgs.Get().SnapshotSubvolumePath(snapshotID)
	}
	if err := s.ensureSubvol(ctx, snapDir, sourceFS, sourceScoped); err != nil {
		return nil, status.Errorf(codes.Internal, "CreateSnapshot %q: %v", name, err)
	}
	// RouterOS parent= matches the bare name attribute, not the full path.
	// The source volume's subvolume bare name is Slot(sourceVolumeID) on
	// either fs, so this is protocol-agnostic.
	parent := s.cfgs.Get().ParentName(s.cfgs.Get().SubvolumePath(sourceVolumeID))

	logrus.WithFields(logrus.Fields{
		"snapshot_id": snapshotID, "source_volume_id": sourceVolumeID,
	}).Info("CreateSnapshot")

	cmd := fmt.Sprintf(`/disk/btrfs/subvolume/add fs=%s parent=%q name=%q read-only=yes`,
		sourceFS, parent, snapPath)
	snapBare := s.cfgs.Get().Slot(snapshotID)
	exists, err := s.mt.Exists(ctx, subvolumeFind(sourceFS, sourceScoped, snapBare))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "CreateSnapshot %q: checking snapshot: %v", name, err)
	}
	if !exists {
		if _, err := s.mt.Run(ctx, cmd); err != nil && !isAlreadyExists(err.Error()) {
			return nil, status.Errorf(codes.Internal, "CreateSnapshot %q: %v", name, err)
		}
	}

	return &csi.CreateSnapshotResponse{
		Snapshot: &csi.Snapshot{
			SnapshotId: snapshotID,
			// The external-snapshotter sidecar mirrors Snapshot.ReadyToUse
			// verbatim into the VolumeSnapshotContent status (its snapshotter
			// returns rsp.Snapshot.ReadyToUse, and the sidecar writes it as
			// status.readyToUse). Leaving it unset/false keeps the VSC stuck
			// at readyToUse=false forever, no matter how many RPCs succeed.
			// The CSI spec marks this field REQUIRED — always set it.
			ReadyToUse: true,
			// SourceVolumeId and CreationTime are REQUIRED by the spec
			// (v1.13.0+) for Snapshot; the sidecar uses CreationTime for the
			// VSC status creationTime.
			SourceVolumeId: sourceVolumeID,
			CreationTime:   timestamppb.Now(),
			// SizeBytes feeds VolumeSnapshotContent.status.restoreSize via
			// the snapshotter sidecar; CDI smart clone requires it. Resolved
			// from the router's disk table (iSCSI/NVMe source) or the
			// capacity registry (NFS source); 0 = unknown (e.g. source volume
			// not exported, query failed, or registry degraded).
			SizeBytes: sizeBytes,
		},
	}, nil
}

// sizeFieldRe matches a standalone "size=<digits…>" field in RouterOS
// `print detail` output. The leading character class excludes compound
// fields like "file-size=" and "sector-size=", which are not the disk's
// provisioned byte size.
var sizeFieldRe = regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])size=([0-9][0-9 \t\r\n]*)`)

// queryDiskEntry queries the disk table for the given slot and returns
// (exists, size, err). exists reports whether the query SUCCEEDED and the
// slot matched a disk entry; err is non-nil only on query failure — callers
// that must distinguish "confirmed absent" from "unknown" branch on err
// (CreateSnapshot's fs detection, isNFSVolume). Transport errors are logged
// once here; size parse failures are logged and reported as size 0 (the
// lenient "cannot enforce" path every caller already treats 0 as).
func (s *controllerServer) queryDiskEntry(ctx context.Context, slot string) (bool, int64, error) {
	out, err := s.mt.Run(ctx, fmt.Sprintf(`/disk/print detail where slot=%q`, slot))
	if err != nil {
		logrus.WithError(err).WithField("slot", slot).
			Warn("querying disk entry failed")
		return false, 0, err
	}
	if strings.TrimSpace(out) == "" {
		return false, 0, nil
	}
	m := sizeFieldRe.FindStringSubmatch(out)
	if m == nil {
		logrus.WithField("slot", slot).
			Warn("no size field in router output; treating size as unknown")
		return true, 0, nil
	}
	// RouterOS prints sizes as space-separated digit groups ("1 073 741 824")
	// and may wrap long lines with indented continuation lines, so strip all
	// whitespace from the captured value before parsing.
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, m[1])
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		logrus.WithError(err).WithField("slot", slot).
			Warn("parsing volume size failed; treating size as unknown")
		return true, 0, nil
	}
	return true, n, nil
}

// volumeExists is the unified existence check: the disk table first
// (iSCSI/NVMe volumes), then the NFS pool subvolume table when a pool fs
// is configured (NFS volumes are subvolume-only, no disk entry). The
// subvolume check uses the BARE name filter (RouterOS name= matching
// compares the last path element across all fs values); the pool-fs gate
// keeps the iscsi/nvme golden command sequences byte-identical (testConfig
// leaves NFSStorage empty).
func (s *controllerServer) volumeExists(ctx context.Context, slot string) (bool, error) {
	out, err := s.mt.Run(ctx, fmt.Sprintf(`/disk/print detail where slot=%q`, slot))
	if err != nil {
		return false, fmt.Errorf("checking disk table for slot %q: %w", slot, err)
	}
	if strings.TrimSpace(out) != "" {
		return true, nil
	}
	// NFS volumes are subvolume-only: check the subvolume table when a pool
	// fs is configured. The bare name filter matches the last path element
	// across all fs values; the gate keeps iscsi/nvme goldens byte-identical.
	if s.cfgs.Get().NFSStorage != "" {
		out, err := s.mt.Run(ctx, fmt.Sprintf(`/disk/btrfs/subvolume/print where name=%q`, slot))
		if err != nil {
			return false, fmt.Errorf("checking subvolume table for slot %q: %w", slot, err)
		}
		if strings.TrimSpace(out) != "" {
			return true, nil
		}
	}
	return false, nil
}

// isNFSVolume detects whether a volume is an NFS volume (subvolume-only,
// no disk-table entry). Detection is registry-first (the registry is a CR,
// so it survives controller restarts), falling back to "pool configured +
// no disk entry". A disk-query ERROR is treated as non-NFS (the historical
// iSCSI/NVMe path; the error is logged by queryDiskEntry and surfaces via
// the block path's own error handling).
func (s *controllerServer) isNFSVolume(ctx context.Context, volumeID, slot string) bool {
	// Registry-first: if the registry has an entry with a known capacity for
	// this volume, it is NFS. This survives controller restarts (the registry
	// is a CR).
	if s.registry.enabled() && s.registry.size(ctx, volumeID) > 0 {
		return true
	}
	// Fallback: pool configured + no disk entry => assume NFS. This handles
	// the case where the registry is degraded (e.g. MIKROTIK_CR_ENABLED=false)
	// or the entry was never recorded (e.g. volumes created before the
	// registry existed, or during a degraded window).
	if s.cfgs.Get().NFSStorage != "" {
		exists, _, err := s.queryDiskEntry(ctx, slot)
		if err != nil {
			return false
		}
		// Query succeeded and NO disk entry matched: subvolume-only => NFS.
		return !exists
	}
	return false
}

// subvolNameRe matches the "name=" attribute in RouterOS subvolume table
// output: quoted values ("k8s-vols") or bare unquoted ones. The stored name
// attribute is the FULL subvolume path (e.g. "k8s-nfs-vols/vol1"), while the
// name= filter matches the bare last component (live-probed); callers here
// want the bare component for reconcile matching.
// Anchor on (^|\s) so the pattern only matches the name= KEY, not the
// "name=" substring inside fullname= (whose empty "" value would otherwise
// leak in via the unquoted branch).
var subvolNameRe = regexp.MustCompile(`(?:^|\s)name=(?:"([^"]+)"|(\S+))`)

// poolSubvolumeNames lists the BARE subvolume names on the NFS pool fs —
// the input the startup capacity reconcile matches against (registry entries
// are keyed by slot, which equals the bare subvolume name). It queries the
// subvolume table in detail mode for robust key=value parsing, strips
// whitespace from every captured name (RouterOS may wrap long detail lines
// mid-token with indented continuation lines — same treatment as the size
// field), defensively excludes FS_ROOT pseudo-entries and empty names, and
// de-duplicates bare names (two full paths can share a last component, e.g.
// "<tree>/snapshots/x" and "<tree>/x"; the registry only cares about slots).
// Returns nil when no pool fs is configured (NFS unused => nothing to heal).
func (s *controllerServer) poolSubvolumeNames(ctx context.Context) ([]string, error) {
	if s.cfgs.Get().NFSStorage == "" {
		return nil, nil
	}
	out, err := s.mt.Run(ctx, fmt.Sprintf(`/disk/btrfs/subvolume/print detail where fs=%s`, s.cfgs.Get().NFSStorage))
	if err != nil {
		return nil, fmt.Errorf("listing subvolume table for fs %s: %w", s.cfgs.Get().NFSStorage, err)
	}
	if strings.TrimSpace(out) == "" {
		return nil, nil
	}
	seen := make(map[string]bool)
	var names []string
	for _, m := range subvolNameRe.FindAllStringSubmatch(out, -1) {
		fullName := m[1]
		if fullName == "" {
			fullName = m[2]
		}
		// Strip whitespace: a mid-token wrap splits the value across lines
		// with indented continuation; removing all whitespace rejoins it.
		fullName = strings.Map(func(r rune) rune {
			switch r {
			case ' ', '\t', '\n', '\r':
				return -1
			}
			return r
		}, fullName)
		// Exclude FS_ROOT pseudo-entries (rendered name="<FS_ROOT>") and
		// empties; angle brackets never appear in driver-created names.
		if fullName == "" || strings.Contains(fullName, "<") {
			continue
		}
		// Take the last path element as the bare name (the slot the registry
		// keys on).
		parts := strings.Split(fullName, "/")
		bareName := parts[len(parts)-1]
		if bareName == "" || seen[bareName] {
			continue
		}
		seen[bareName] = true
		names = append(names, bareName)
	}
	return names, nil
}

// startupRegistryReconcile ensures the capacity registry CR exists and heals
// drift between it and the router's subvolume table (registry entries whose
// subvolume is gone are dropped; router subvolumes missing from the registry
// are added with unknown capacity). Controller mode only, best-effort by
// construction: every failure is logged and swallowed — the next startup
// retries, and soft accounting tolerates drift in the meantime (every consumer
// treats 0 as "cannot enforce"). Called from a background goroutine after the
// initial CR sync, so the pool-fs gate below sees CR-supplied values.
func (s *controllerServer) startupRegistryReconcile(ctx context.Context) {
	if s.cfgs.Get().NFSStorage == "" {
		return // no NFS pool configured: nothing to account for (the registry
		// still self-heals on first write via mutateStatus if NFS is enabled
		// by a later hot-reload)
	}
	if err := s.registry.ensureCR(ctx); err != nil {
		logrus.WithError(err).Warn("ensuring capacity registry CR failed (best-effort)")
		return
	}
	slots, err := s.poolSubvolumeNames(ctx)
	if err != nil {
		logrus.WithError(err).Warn("startup capacity reconcile: listing pool subvolumes failed (best-effort)")
		return
	}
	if err := s.registry.reconcile(ctx, slots); err != nil {
		logrus.WithError(err).Warn("startup capacity reconcile failed (best-effort)")
		return
	}
	logrus.WithField("subvolumes", len(slots)).Info("startup capacity reconcile complete")
}

func (s *controllerServer) DeleteSnapshot(ctx context.Context, req *csi.DeleteSnapshotRequest) (*csi.DeleteSnapshotResponse, error) {
	snapshotID := req.GetSnapshotId()
	if snapshotID == "" {
		return nil, status.Error(codes.InvalidArgument, "DeleteSnapshot: snapshot_id is required")
	}
	snapBare := s.cfgs.Get().Slot(snapshotID)
	logrus.WithField("snapshot_id", snapshotID).Info("DeleteSnapshot")

	// The remove is fs-scoped: issue it against the fs the snapshot's
	// subvolume was created on (tracked process-locally at CreateSnapshot).
	// Untracked (e.g. after a controller restart) falls back to the Storage
	// fs — which leaks NFS snapshot subvolumes; accepted caveat of the
	// process-local snapSources map, same class as the AlreadyExists rule.
	fs := s.cfgs.Get().Storage
	if v, ok := s.snapSources.Load(snapshotID); ok {
		fs = v.(snapSourceEntry).fs
	}
	// RouterOS name= matching compares the BARE name attribute, not the full
	// path: "[find name=k8s-vols/snapshots/x]" matches nothing, "[find name=x]" does.
	if _, err := s.mt.Run(ctx, fmt.Sprintf(`/disk/btrfs/subvolume/remove [find fs=%s name=%q]`,
		fs, snapBare)); err != nil {
		return nil, status.Errorf(codes.Internal, "DeleteSnapshot %q: %v", snapshotID, err)
	}
	// The name is free again: forget the source mapping so a later
	// CreateSnapshot with the same name (even from a different source)
	// is accepted.
	s.snapSources.Delete(snapshotID)
	return &csi.DeleteSnapshotResponse{}, nil
}

func (s *controllerServer) ControllerGetCapabilities(ctx context.Context, req *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	return &csi.ControllerGetCapabilitiesResponse{
		Capabilities: []*csi.ControllerServiceCapability{
			{Type: &csi.ControllerServiceCapability_Rpc{Rpc: &csi.ControllerServiceCapability_RPC{
				Type: csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
			}}},
			{Type: &csi.ControllerServiceCapability_Rpc{Rpc: &csi.ControllerServiceCapability_RPC{
				Type: csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT,
			}}},
			{Type: &csi.ControllerServiceCapability_Rpc{Rpc: &csi.ControllerServiceCapability_RPC{
				Type: csi.ControllerServiceCapability_RPC_CLONE_VOLUME,
			}}},
		},
	}, nil
}

func (s *controllerServer) ValidateVolumeCapabilities(ctx context.Context, req *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	volumeID := req.GetVolumeId()
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "ValidateVolumeCapabilities: volume_id is required")
	}
	caps := req.GetVolumeCapabilities()
	if len(caps) == 0 {
		return nil, status.Error(codes.InvalidArgument, "ValidateVolumeCapabilities: no capabilities provided")
	}
	for _, cap := range caps {
		if err := validateVolumeCapability(cap); err != nil {
			return nil, err
		}
	}
	// The CSI spec requires NotFound when the requested volume does not
	// exist. Unified existence check: the disk table first (iSCSI/NVMe),
	// then the NFS pool subvolume table when a pool is configured (NFS
	// volumes are subvolume-only).
	slot := s.cfgs.Get().Slot(volumeID)
	exists, err := s.volumeExists(ctx, slot)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "ValidateVolumeCapabilities %q: %v", volumeID, err)
	}
	if !exists {
		return nil, status.Errorf(codes.NotFound, "ValidateVolumeCapabilities: volume %q not found", volumeID)
	}
	return &csi.ValidateVolumeCapabilitiesResponse{
		Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{
			VolumeCapabilities: caps,
		},
	}, nil
}

// validateVolumeCapability rejects nil capabilities. All access modes are
// accepted: RouterOS iSCSI/NVMe-oF targets accept multiple initiator sessions
// per LUN (E2E-proven: the access-modes suite runs simultaneous writers/readers
// on two hosts for both block transports), so multi-node modes are honored at the
// transport level. Note that accessModes remain advisory — with
// attachRequired=false the AD controller does not enforce single-node RWO
// exclusivity, and concurrent guest writes to one RWX LUN are the user's
// responsibility (no clustered filesystem is provided).
func validateVolumeCapability(cap *csi.VolumeCapability) error {
	if cap == nil {
		return status.Error(codes.InvalidArgument, "ValidateVolumeCapabilities: nil capability")
	}
	return nil
}

func (s *controllerServer) ControllerPublishVolume(ctx context.Context, req *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented,
		"ControllerPublishVolume: iSCSI attachment is performed node-side; the CSIDriver must set attachRequired=false")
}

func (s *controllerServer) ControllerUnpublishVolume(ctx context.Context, req *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented,
		"ControllerUnpublishVolume: iSCSI attachment is performed node-side; the CSIDriver must set attachRequired=false")
}
