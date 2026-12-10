package driver

import (
	"context"
	"fmt"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// deviceWaitTimeout bounds how long node-side operations wait for a block
// device to appear after an iSCSI login. Package variable so tests can
// shorten it.
var deviceWaitTimeout = 60 * time.Second

type nodeServer struct {
	csi.UnimplementedNodeServer
	cfgs    *ConfigHolder
	mt      *MikrotikClient
	targets *targetResolver

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func newNodeServer(cfgs *ConfigHolder) *nodeServer {
	mt := NewMikrotikClient(cfgs)
	return &nodeServer{
		cfgs:    cfgs,
		mt:      mt,
		targets: newTargetResolver(mt),
		locks:   map[string]*sync.Mutex{},
	}
}

// volumeLock serializes operations per volume ID. The CO may issue
// concurrent requests for different volumes; same-volume requests are queued.
func (s *nodeServer) volumeLock(volumeID string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.locks[volumeID]
	if !ok {
		l = &sync.Mutex{}
		s.locks[volumeID] = l
	}
	return l
}

// protocolFor resolves the transport protocol for a volume from the
// VolumeContext the CO passes on NodeStage/NodePublish/NodeUnstage requests.
// The controller echoes the StorageClass "protocol" parameter there; an empty
// value means iSCSI (the historical default).
func (s *nodeServer) protocolFor(volumeContext map[string]string) (string, error) {
	return NormalizeProtocol(volumeContext["protocol"])
}

// attachVolume connects the volume's transport and returns what the caller
// needs to reach its data: the block device path for iSCSI/NVMe-oF/TCP
// volumes (login / controller connect + device wait), or the NFS mount
// source for protocol=nfs volumes (no device, no session, no wait). The
// target name (IQN/NQN) is discovered from the router — never derived
// locally — so the router stays the single source of truth. NFS volumes have
// no RouterOS disk entry at all, so that path skips target discovery.
func (s *nodeServer) attachVolume(ctx context.Context, volumeID, protocol string) (string, error) {
	cfg := s.cfgs.Get()
	if protocol == ProtocolNFS {
		// NFS volumes are subvolume mounts of a pre-existing RouterOS
		// filesystem: nothing to log into, connect, or wait for. "Attach"
		// just resolves the mount source.
		source, err := s.nfsMountSource(volumeID)
		if err != nil {
			return "", err
		}
		logrus.WithFields(logrus.Fields{"volume_id": volumeID, "source": source}).
			Debug("attaching NFS volume")
		return source, nil
	}

	slot := cfg.Slot(volumeID)
	name, err := s.targets.nameFor(ctx, slot, protocol)
	if err != nil {
		return "", err
	}

	switch protocol {
	case ProtocolNVMeTCP:
		logrus.WithFields(logrus.Fields{"slot": slot, "nqn": name, "traddr": cfg.NVMeTraddr(), "port": cfg.NVMeTCPPort}).
			Debug("attaching NVMe-oF/TCP volume")
		if err := ensureNVMeSession(ctx, name, cfg.NVMeTraddr(), cfg.NVMeTCPPort); err != nil {
			return "", err
		}
		return waitForDevice(ctx, name, findNVMeDevice)

	default: // ProtocolISCSI
		portal := cfg.TargetPortal
		logrus.WithFields(logrus.Fields{"slot": slot, "iqn": name, "portal": portal}).Debug("attaching volume")
		if err := ensureIscsiSession(ctx, name, portal); err != nil {
			return "", err
		}
		return waitForDevice(ctx, name, findIscsiDevice)
	}
}

// nfsMountSource returns the NFS mount source for a protocol=nfs volume:
// <router-host>:/<nfsExportRoot>/<subvolume-path>. Subvolumes are NOT
// top-level NFS v4 exports, so the source must carry the full path —
// subpath mounts of individual subvolumes work directly (verified live
// against RouterOS 7.25.2). The NFS server is the router itself, so the
// host comes from the node's own CR config (PortalHost strips the iSCSI
// port from TargetPortal).
func (s *nodeServer) nfsMountSource(volumeID string) (string, error) {
	cfg := s.cfgs.Get()
	if cfg.NFSExportRoot == "" {
		return "", fmt.Errorf("protocol=nfs volume %q: node config has no NFS export root (set CR spec.nfsExportRoot / MIKROTIK_NFS_EXPORT_ROOT)", volumeID)
	}
	return fmt.Sprintf("%s:/%s/%s", cfg.PortalHost(), cfg.NFSExportRoot, cfg.NFSSubvolumePath(volumeID)), nil
}

// nfsMountOptions returns the mount options for an NFS volume. Multi-node
// writer modes (the CSI mapping of a RWX PVC) force cache-bypass options so
// every writer sees fresh data without waiting for attribute-cache expiry —
// RouterOS's NFS server has no cross-client coherence callbacks to rely on.
// Single-node modes keep kernel defaults (one client's cache is coherent
// with itself). A non-empty CR nfsMountOptions replaces the derived set
// entirely: the deployment escape hatch.
func nfsMountOptions(mode csi.VolumeCapability_AccessMode_Mode, override string) string {
	if override != "" {
		return override
	}
	switch mode {
	case csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
		csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER:
		return "noac,actimeo=0,lookupcache=none"
	default:
		return "" // kernel defaults
	}
}

// waitForDevice polls find until it returns a device path or the timeout
// expires. Shared by the iSCSI and NVMe attach paths.
func waitForDevice(ctx context.Context, target string, find func(context.Context, string) (string, error)) (string, error) {
	deadline := time.Now().Add(deviceWaitTimeout)
	var lastErr error
	for {
		device, err := find(ctx, target)
		if err == nil {
			return device, nil
		}
		lastErr = err
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return "", fmt.Errorf("waiting for block device of %s: %w", target, lastErr)
}

func (s *nodeServer) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeStageVolume: volume_id is required")
	}
	if req.GetVolumeCapability() == nil {
		return nil, status.Error(codes.InvalidArgument, "NodeStageVolume: volume_capability is required")
	}
	// The CSI spec marks staging_target_path REQUIRED for NodeStageVolume
	// (the CO always populates it, mount- and block-mode alike). Validate
	// before attaching: a malformed request must fail with InvalidArgument,
	// not a transport error from attaching a volume that was never staged.
	stagingPath := req.GetStagingTargetPath()
	if stagingPath == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeStageVolume: staging_target_path is required")
	}
	protocol, err := s.protocolFor(req.GetVolumeContext())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "NodeStageVolume: "+err.Error())
	}

	lock := s.volumeLock(volumeID)
	lock.Lock()
	defer lock.Unlock()

	if protocol == ProtocolNFS {
		// NFS volumes are filesystems, not block devices: a Block-mode
		// volume would need a raw device that does not exist. Reject
		// loudly (the StorageClass must use volumeMode: Filesystem).
		if req.GetVolumeCapability().GetBlock() != nil {
			return nil, status.Error(codes.InvalidArgument, "NodeStageVolume: block mode is not supported for protocol=nfs volumes")
		}
		source, err := s.attachVolume(ctx, volumeID, protocol)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "NodeStageVolume %q: %v", volumeID, err)
		}
		// No ensureFileSystem: the subvolume already carries the pool
		// filesystem. Mount options are access-mode-aware (RWX forces
		// cache-bypass) unless the CR overrides them.
		options := nfsMountOptions(req.GetVolumeCapability().GetAccessMode().GetMode(), s.cfgs.Get().NFSMountOptions)
		if err := ensureMount(ctx, source, stagingPath, "nfs", options); err != nil {
			return nil, status.Errorf(codes.Internal, "NodeStageVolume %q: %v", volumeID, err)
		}
		return &csi.NodeStageVolumeResponse{}, nil
	}

	device, err := s.attachVolume(ctx, volumeID, protocol)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "NodeStageVolume %q: %v", volumeID, err)
	}

	// Block-mode volumes are handed to the workload raw; only format and
	// mount mount-mode volumes.
	if req.GetVolumeCapability().GetBlock() != nil {
		logrus.WithField("volume_id", volumeID).Debug("NodeStageVolume: block mode, skipping format/mount")
		return &csi.NodeStageVolumeResponse{}, nil
	}

	if err := ensureFileSystem(ctx, device, s.cfgs.Get().FSType); err != nil {
		return nil, status.Errorf(codes.Internal, "NodeStageVolume %q: %v", volumeID, err)
	}
	if err := ensureMount(ctx, device, stagingPath, s.cfgs.Get().FSType, s.cfgs.Get().MountOptions); err != nil {
		return nil, status.Errorf(codes.Internal, "NodeStageVolume %q: %v", volumeID, err)
	}
	return &csi.NodeStageVolumeResponse{}, nil
}

func (s *nodeServer) NodeUnstageVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeUnstageVolume: volume_id is required")
	}
	if req.GetStagingTargetPath() == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeUnstageVolume: staging_target_path is required")
	}

	lock := s.volumeLock(volumeID)
	lock.Lock()
	defer lock.Unlock()

	if err := unmountPath(ctx, req.GetStagingTargetPath()); err != nil {
		return nil, status.Errorf(codes.Internal, "NodeUnstageVolume %q: %v", volumeID, err)
	}

	// The CSI NodeUnstageVolumeRequest carries no volume_context, so the
	// protocol is not known here. Discover the slot's export names and tear
	// down every transport the router exports for it; each teardown is an
	// idempotent no-op when that transport was never connected for this
	// volume. NFS volume slots are permanently absent from the RouterOS disk
	// table, so discovery answers empty names and every teardown below is a
	// no-op — the umount above is the entire NFS teardown. If discovery fails
	// (router unreachable) any live session stays in place: the next attach
	// re-resolves the names, and a deleted volume never needs its teardown
	// again.
	slot := s.cfgs.Get().Slot(volumeID)
	names, err := s.targets.namesForSlot(ctx, slot)
	if err != nil {
		logrus.WithError(err).WithField("volume_id", volumeID).
			Warn("NodeUnstageVolume: target discovery failed; leaving any live transport session in place")
	} else {
		if names.nqn != "" {
			if err := nvmeDisconnect(ctx, names.nqn); err != nil {
				return nil, status.Errorf(codes.Internal, "NodeUnstageVolume %q: %v", volumeID, err)
			}
		}
		if names.iqn != "" {
			if err := iscsiLogout(ctx, names.iqn, s.cfgs.Get().TargetPortal); err != nil {
				return nil, status.Errorf(codes.Internal, "NodeUnstageVolume %q: %v", volumeID, err)
			}
		}
	}
	return &csi.NodeUnstageVolumeResponse{}, nil
}

func (s *nodeServer) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "NodePublishVolume: volume_id is required")
	}
	targetPath := req.GetTargetPath()
	if targetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "NodePublishVolume: target_path is required")
	}
	if req.GetVolumeCapability() == nil {
		return nil, status.Error(codes.InvalidArgument, "NodePublishVolume: volume_capability is required")
	}
	protocol, err := s.protocolFor(req.GetVolumeContext())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "NodePublishVolume: "+err.Error())
	}
	if protocol == ProtocolNFS && req.GetVolumeCapability().GetBlock() != nil {
		// Defense in depth: NodeStageVolume already rejects Block-mode
		// NFS volumes, but publish must fail the same way if it ever runs
		// without a prior stage.
		return nil, status.Error(codes.InvalidArgument, "NodePublishVolume: block mode is not supported for protocol=nfs volumes")
	}

	lock := s.volumeLock(volumeID)
	lock.Lock()
	defer lock.Unlock()

	// Ensure the session exists (it may have been logged out between
	// stage and publish, or publish may run without a prior stage).
	// attachVolume waits for the block device and returns its path.
	device, err := s.attachVolume(ctx, volumeID, protocol)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "NodePublishVolume %q: %v", volumeID, err)
	}

	if req.GetVolumeCapability().GetBlock() != nil {
		// Block mode: expose the raw device at the target path. attachVolume
		// already located the device (iSCSI by-path symlink or NVMe
		// subsystem match), so bind-mount it directly.
		if err := bindMount(ctx, device, targetPath, req.GetReadonly()); err != nil {
			return nil, status.Errorf(codes.Internal, "NodePublishVolume %q: %v", volumeID, err)
		}
		return &csi.NodePublishVolumeResponse{}, nil
	}

	// Mount mode: bind the staged filesystem into the pod path.
	stagingPath := req.GetStagingTargetPath()
	if stagingPath == "" {
		return nil, status.Error(codes.InvalidArgument, "NodePublishVolume: staging_target_path is required for mount-mode volumes")
	}
	if err := bindMount(ctx, stagingPath, targetPath, req.GetReadonly()); err != nil {
		return nil, status.Errorf(codes.Internal, "NodePublishVolume %q: %v", volumeID, err)
	}
	return &csi.NodePublishVolumeResponse{}, nil
}

func (s *nodeServer) NodeUnpublishVolume(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	targetPath := req.GetTargetPath()
	if targetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeUnpublishVolume: target_path is required")
	}
	if err := unmountPath(ctx, targetPath); err != nil {
		return nil, status.Errorf(codes.Internal, "NodeUnpublishVolume: %v", err)
	}
	// The CSI spec requires the SP to delete the file or directory it created
	// at the target path as part of NodeUnpublishVolume.
	if err := os.Remove(targetPath); err != nil && !os.IsNotExist(err) {
		return nil, status.Errorf(codes.Internal, "NodeUnpublishVolume: removing %s: %v", targetPath, err)
	}
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

func (s *nodeServer) NodeGetInfo(ctx context.Context, req *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	nodeID := s.cfgs.Get().NodeID
	if nodeID == "" {
		hostname, err := os.Hostname()
		if err != nil {
			return nil, status.Errorf(codes.Internal, "NodeGetInfo: resolving hostname: %v", err)
		}
		nodeID = hostname
	}
	return &csi.NodeGetInfoResponse{NodeId: nodeID}, nil
}

func (s *nodeServer) NodeGetCapabilities(ctx context.Context, req *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	return &csi.NodeGetCapabilitiesResponse{
		Capabilities: []*csi.NodeServiceCapability{
			{Type: &csi.NodeServiceCapability_Rpc{Rpc: &csi.NodeServiceCapability_RPC{
				Type: csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
			}}},
			{Type: &csi.NodeServiceCapability_Rpc{Rpc: &csi.NodeServiceCapability_RPC{
				Type: csi.NodeServiceCapability_RPC_GET_VOLUME_STATS,
			}}},
		},
	}, nil
}

func (s *nodeServer) NodeGetVolumeStats(ctx context.Context, req *csi.NodeGetVolumeStatsRequest) (*csi.NodeGetVolumeStatsResponse, error) {
	volumeID := req.GetVolumeId()
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeGetVolumeStats: volume_id is required")
	}
	volumePath := req.GetVolumePath()
	if volumePath == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeGetVolumeStats: volume_path is required")
	}

	var st syscall.Statfs_t
	if err := syscall.Statfs(volumePath, &st); err != nil {
		return nil, status.Errorf(codes.NotFound, "NodeGetVolumeStats %q: %v", volumeID, err)
	}

	bs := uint64(st.Bsize)
	total := uint64(st.Blocks) * bs
	free := uint64(st.Bfree) * bs
	avail := uint64(st.Bavail) * bs
	used := total - free

	usage := []*csi.VolumeUsage{
		{
			Unit:      csi.VolumeUsage_BYTES,
			Total:     int64(total),
			Available: int64(avail),
			Used:      int64(used),
		},
	}
	if st.Files > 0 || st.Ffree > 0 {
		usage = append(usage, &csi.VolumeUsage{
			Unit:      csi.VolumeUsage_INODES,
			Total:     int64(st.Files),
			Available: int64(st.Ffree),
			Used:      int64(st.Files - st.Ffree),
		})
	}
	return &csi.NodeGetVolumeStatsResponse{Usage: usage}, nil
}
