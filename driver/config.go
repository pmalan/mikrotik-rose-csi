package driver

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
)

// DriverName is the CSI driver name reported to the cluster and used as the
// plugin name in GetPluginInfo. It must match the directory name used by the
// node DaemonSet hostPath mounts (manifests/node/node-daemonset.yaml).
const DriverName = "mikrotik-rose-csi"

const (
	defaultSSHPort       = 22
	defaultISCSIPort     = 3260
	defaultNVMeTCPPort   = 4420
	defaultAPIPort       = 8728 // RouterOS API service port (plaintext)
	defaultFSType        = "ext4"
	defaultEndpoint      = "/csi/csi.sock"
	defaultRequiredBytes = 1 << 30 // 1 GiB when the CO sends no capacity range

	// maxSlotLen is RouterOS's hard limit for disk slot / export names.
	maxSlotLen = 32
)

// Supported RouterOS management transports, selected via the MIKROTIK_TRANSPORT
// env var / CR spec.transport field. Unlike the per-StorageClass "protocol"
// parameter (iscsi, nvme-tcp, or nfs, which picks how the volume is
// EXPORTED/mounted), this picks the protocol used to talk to the router itself.
const (
	// TransportSSH executes RouterOS CLI commands over SSH. This is the
	// default and the E2E-proven path.
	TransportSSH = "ssh"
	// TransportAPI uses the RouterOS native API service on plaintext
	// :8728 (no TLS, no certificates). The driver sends the same CLI
	// sentences the SSH transport would; driver/apitransport.go adapts
	// them to API words and renders API replies back to CLI-style text
	// so the rest of the driver is transport-agnostic.
	TransportAPI = "api"
)

// Supported transport protocols, selected per StorageClass via the
// "protocol" parameter (SC parameters flow into CreateVolumeRequest.
// Parameters and are echoed by the driver into VolumeContext, which the
// CO feeds back on NodeStage/NodePublish requests).
const (
	// ProtocolISCSI exports the volume as a RouterOS iSCSI LUN
	// (iscsi-export=yes); this is the default when no protocol is given.
	ProtocolISCSI = "iscsi"
	// ProtocolNVMeTCP exports the volume as a RouterOS NVMe-oF/TCP
	// subsystem (nvme-tcp-export=yes), connected node-side by writing
	// connect options to /dev/nvme-fabrics.
	ProtocolNVMeTCP = "nvme-tcp"
	// ProtocolNFS creates the volume as a btrfs subvolume on a
	// pre-existing RouterOS filesystem that already carries
	// nfs-sharing=yes (CR spec.nfsStorage); the node mounts it over
	// NFS instead of attaching a block device. No disk-table entries
	// are created for NFS volumes.
	ProtocolNFS = "nfs"
)

// Config holds all driver settings. The MikrotikRoseStorage CR
// (storage.mikrotik.com/v1) is the configuration source of truth: the driver
// watches it in both controller and node modes and hot-reloads on change (see
// crconfig.go). The MIKROTIK_* environment variables remain as bootstrap /
// fallback (see run-driver.sh) and are the only source when running outside a
// cluster.
type Config struct {
	// RouterOS management transport: "ssh" (default) or "api".
	// MIKROTIK_TRANSPORT / CR spec.transport.
	Transport string

	// RouterOS management access (used by BOTH modes; the api transport
	// uses Host/User/Password only — SSHKeyFile/KnownHosts are ssh-only).
	Host       string // MIKROTIK_HOST
	Port       int    // MIKROTIK_PORT
	User       string // MIKROTIK_USER
	Password   string // MIKROTIK_PASSWORD
	SSHKeyFile string // MIKROTIK_SSH_KEY (optional, preferred over password)
	KnownHosts string // MIKROTIK_SSH_KNOWN_HOSTS (optional; insecure by default)

	// ROSE storage layout.
	Storage string // MIKROTIK_STORAGE  (Btrfs filesystem label)
	Subvol  string // MIKROTIK_SUBVOL   (subvolume path inside the fs)
	Prefix  string // MIKROTIK_PREFIX   (name prefix for slots/snapshots)

	// Target settings (node mode). The target names themselves (iSCSI IQN,
	// NVMe-oF/TCP NQN) are NOT configured: they are discovered from the
	// router per disk slot (driver/targets.go), which is the single source
	// of truth.
	TargetPortal string // MIKROTIK_TARGET_PORTAL (host[:port])

	// NVMe-oF/TCP target settings (node mode, protocol=nvme-tcp volumes).
	NVMeTCPPort int // MIKROTIK_NVME_PORT (export port, RouterOS default 4420)

	// NFS protocol (protocol=nfs volumes). The pool is a pre-existing
	// RouterOS filesystem that already carries nfs-sharing=yes; the pool
	// choice is a deployment decision made via the CR (code stays
	// pool-agnostic). NFSStorage is the pool fs's btrfs LABEL — the
	// fs= key of its subvolume-table entries; NFSExportRoot is the pool
	// disk's mount-point — the node-side export root of the NFS server.
	// They are different strings when pool = sata2 (fs-label "sata1" ≠
	// mount-point "sata2"); do not collapse them into one field.
	NFSStorage      string // MIKROTIK_NFS_STORAGE / CR spec.nfsStorage
	NFSExportRoot   string // MIKROTIK_NFS_EXPORT_ROOT / CR spec.nfsExportRoot
	NFSSubvol       string // MIKROTIK_NFS_SUBVOL / CR spec.nfsSubvol
	NFSMountOptions string // MIKROTIK_NFS_MOUNT_OPTIONS / CR spec.nfsMountOptions

	// Node-side filesystem handling.
	FSType       string // MIKROTIK_FS_TYPE / CR fsType (ext4|ext3|ext2|xfs)
	MountOptions string // MIKROTIK_MOUNT_OPTIONS

	NodeID   string // NODE_ID (falls back to hostname)
	Endpoint string // CSI_ENDPOINT (unix socket path)
}

// LoadConfig reads configuration from the environment and applies defaults.
func LoadConfig() (*Config, error) {
	cfg := &Config{
		Port:         defaultSSHPort,
		NVMeTCPPort:  defaultNVMeTCPPort,
		FSType:       envStr("MIKROTIK_FS_TYPE", defaultFSType),
		Endpoint:     defaultEndpoint,
		Storage:      envStr("MIKROTIK_STORAGE", "storage"),
		Subvol:       envStr("MIKROTIK_SUBVOL", "k8s-vols"),
		Prefix:       envStr("MIKROTIK_PREFIX", "ocp"),
		Transport:    os.Getenv("MIKROTIK_TRANSPORT"),
		Host:         os.Getenv("MIKROTIK_HOST"),
		User:         os.Getenv("MIKROTIK_USER"),
		Password:     os.Getenv("MIKROTIK_PASSWORD"),
		SSHKeyFile:   os.Getenv("MIKROTIK_SSH_KEY"),
		KnownHosts:   os.Getenv("MIKROTIK_SSH_KNOWN_HOSTS"),
		TargetPortal: os.Getenv("MIKROTIK_TARGET_PORTAL"),
		MountOptions: os.Getenv("MIKROTIK_MOUNT_OPTIONS"),
		NodeID:       os.Getenv("NODE_ID"),

		// NFS pool (protocol=nfs). Only NFSSubvol has a code default;
		// NFSStorage/NFSExportRoot name the deployment's pool fs and are
		// expected from the CR / manifests (empty is legal: NFS volumes
		// then fail loudly at use, never at startup).
		NFSSubvol:       envStr("MIKROTIK_NFS_SUBVOL", "k8s-nfs-vols"),
		NFSStorage:      os.Getenv("MIKROTIK_NFS_STORAGE"),
		NFSExportRoot:   os.Getenv("MIKROTIK_NFS_EXPORT_ROOT"),
		NFSMountOptions: os.Getenv("MIKROTIK_NFS_MOUNT_OPTIONS"),
	}

	NormalizeConfig(cfg)

	if _, err := NormalizeTransport(cfg.Transport); err != nil {
		return nil, err
	}

	if p := os.Getenv("MIKROTIK_NVME_PORT"); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n <= 0 || n > 65535 {
			return nil, fmt.Errorf("invalid MIKROTIK_NVME_PORT %q", p)
		}
		cfg.NVMeTCPPort = n
	}

	if p := os.Getenv("MIKROTIK_PORT"); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n <= 0 || n > 65535 {
			return nil, fmt.Errorf("invalid MIKROTIK_PORT %q", p)
		}
		cfg.Port = n
	}
	return cfg, nil
}

func envStr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// ValidateController checks that controller-mode settings are usable.
func (c *Config) ValidateController() error {
	if err := c.validateTransport(); err != nil {
		return err
	}
	if c.Host == "" {
		return fmt.Errorf("MIKROTIK_HOST is required")
	}
	if c.User == "" {
		return fmt.Errorf("MIKROTIK_USER is required")
	}
	if c.SSHKeyFile == "" && c.Password == "" {
		return fmt.Errorf("MIKROTIK_PASSWORD or MIKROTIK_SSH_KEY is required")
	}
	if c.SSHKeyFile != "" {
		if _, err := os.Stat(c.SSHKeyFile); err != nil {
			return fmt.Errorf("MIKROTIK_SSH_KEY: %w", err)
		}
	}
	return nil
}

// ValidateNode checks that node-mode settings are usable. The router host is
// required: node attach discovers the target names (IQN/NQN) from the
// router (driver/targets.go) instead of deriving them locally.
func (c *Config) ValidateNode() error {
	if err := c.validateTransport(); err != nil {
		return err
	}
	if c.Host == "" {
		return fmt.Errorf("router host is required (CR spec.host / MIKROTIK_HOST): target names are discovered from the router")
	}
	if c.TargetPortal == "" {
		return fmt.Errorf("MIKROTIK_TARGET_PORTAL is required (or set MIKROTIK_HOST)")
	}
	switch c.FSType {
	case "ext4", "ext3", "ext2", "xfs":
	default:
		return fmt.Errorf("unsupported filesystem type %q (supported: ext4, ext3, ext2, xfs)", c.FSType)
	}
	return nil
}

// Slot returns the RouterOS disk slot name for a CSI volume ID, matching the
// naming scheme in mikrotik-csi-implementation.adoc: "<prefix>-<volumeId>".
//
// RouterOS caps slot names at 32 characters ("mikrotik scsi lun is too long
// (slot name) is too long - maximum 32 characters"), while CSI volume IDs
// here are 32 hex chars. When "<prefix>-<volumeId>" would exceed the limit,
// the volume ID is truncated and a deterministic 8-hex-char fingerprint of
// the FULL ID (sha256) is appended, so the name fits in 32 chars and
// distinct IDs still map to distinct slots. If the prefix alone is too long
// it is truncated too. Both the controller and node pods compute the same
// name because this function is the single chokepoint.
func (c *Config) Slot(volumeID string) string {
	full := c.Prefix + "-" + volumeID
	if len(full) <= maxSlotLen {
		return full
	}
	// fingerprint of the full ID keeps names distinct even when the
	// truncated parts collide.
	sum := sha256.Sum256([]byte(volumeID))
	fp := hex.EncodeToString(sum[:])[:8]

	prefix := c.Prefix
	// Truncate the prefix first if it alone overflows, then the ID.
	// Reserve room for "-" + truncated-ID + "-" + fp when truncating the prefix.
	maxPrefix := maxSlotLen - len(fp) - 2 // two "-" separators
	if len(prefix) > maxPrefix {
		if maxPrefix <= 0 {
			maxPrefix = 0
		}
		prefix = prefix[:maxPrefix]
	}
	if prefix == "" {
		prefix = "k8s" // degenerate config: guarantee a non-empty prefix
	}
	idBudget := maxSlotLen - len(prefix) - 2 - len(fp) // prefix + "-" + ID + "-" + fp
	if idBudget < 0 {
		idBudget = 0
	}
	id := volumeID
	if len(id) > idBudget {
		id = id[:idBudget]
	}
	if id == "" {
		return prefix + "-" + fp
	}
	return prefix + "-" + id + "-" + fp
}

// SubvolumePath returns the Btrfs subvolume name for a volume, e.g.
// "k8s-vols/ocp-<volumeId>".
func (c *Config) SubvolumePath(volumeID string) string {
	return c.Subvol + "/" + c.Slot(volumeID)
}

// SnapshotDir returns the directory subvolume holding snapshot
// subvolumes, e.g. "k8s-vols/snapshots". Snapshots live INSIDE the volume
// subvolume (under <subvol>/snapshots), not at the filesystem root.
// RouterOS requires the directory part of a multi-element subvolume name to
// exist before it can be created, so CreateSnapshot must ensure this
// subvolume first.
func (c *Config) SnapshotDir() string {
	return c.Subvol + "/snapshots"
}

// SnapshotSubvolumePath returns the Btrfs subvolume name for a snapshot, e.g.
// "k8s-vols/snapshots/ocp-<snapshotId>". Snapshots live under
// <subvol>/snapshots, alongside the volume subvolumes.
func (c *Config) SnapshotSubvolumePath(snapshotID string) string {
	return c.SnapshotDir() + "/" + c.Slot(snapshotID)
}

// NFSSubvolumePath returns the Btrfs subvolume name for an NFS volume, e.g.
// "k8s-nfs-vols/ocp-<volumeId>". NFS volume subvolumes live on the pool
// filesystem (CR nfsStorage) under the nfsSubvol tree. The node mounts them
// via <portal>:/<nfsExportRoot>/<NFSSubvolumePath> (subpath mounts of
// individual subvolumes work directly; subvolumes are NOT top-level NFS v4
// exports, so the mount source must carry the full path).
func (c *Config) NFSSubvolumePath(volumeID string) string {
	return c.NFSSubvol + "/" + c.Slot(volumeID)
}

// NFSSnapshotDir returns the subvolume path holding NFS snapshot
// subvolumes, e.g. "k8s-nfs-vols/snapshots" — the NFS analogue of
// SnapshotDir, parameterized by the nfsSubvol tree.
func (c *Config) NFSSnapshotDir() string {
	return c.NFSSubvol + "/snapshots"
}

// NFSSnapshotSubvolumePath returns the Btrfs subvolume name for an NFS
// snapshot, e.g. "k8s-nfs-vols/snapshots/ocp-<snapshotId>".
func (c *Config) NFSSnapshotSubvolumePath(snapshotID string) string {
	return c.NFSSnapshotDir() + "/" + c.Slot(snapshotID)
}

// ParentName returns the value to pass as RouterOS's parent= parameter for
// a subvolume with the given (possibly multi-element) name. RouterOS matches
// parent= against the subvolume's name attribute, which is the LAST path
// element, not the full path: passing "k8s-vols/ocp-x" fails with
// "input does not match any value of parent", while "ocp-x" resolves.
// Verified live against RouterOS 7 on the ROSE node.
func (c *Config) ParentName(subvolumePath string) string {
	if i := strings.LastIndex(subvolumePath, "/"); i >= 0 {
		return subvolumePath[i+1:]
	}
	return subvolumePath
}

// PortalHost returns the host part of TargetPortal — the RouterOS address
// without any port. TargetPortal is "host[:port]"; a bare host is accepted.
// Callers that need the address portless (NVMe-oF/TCP traddr, the NFS
// server host of a mount source) use this instead of parsing the portal
// themselves.
func (c *Config) PortalHost() string {
	if host, _, err := net.SplitHostPort(c.TargetPortal); err == nil {
		return host
	}
	// No port (or malformed): use the value as-is.
	if i := strings.LastIndex(c.TargetPortal, ":"); i >= 0 {
		return c.TargetPortal[:i]
	}
	return c.TargetPortal
}

// NVMeTraddr returns the host part of TargetPortal — the address the node
// connects to for NVMe-oF/TCP (the port differs: NVMeTCPPort, not the
// iSCSI 3260). Kept as a named alias of PortalHost so NVMe call sites
// read self-documentingly.
func (c *Config) NVMeTraddr() string {
	return c.PortalHost()
}

// NormalizeProtocol maps a StorageClass "protocol" parameter (or VolumeContext
// value) to a canonical protocol constant. Empty means ProtocolISCSI (the
// historical default); anything other than "iscsi" / "nvme-tcp" / "nfs" is
// rejected so a typo'd SC parameter fails loudly instead of silently picking a
// transport.
func NormalizeProtocol(p string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "", ProtocolISCSI:
		return ProtocolISCSI, nil
	case ProtocolNVMeTCP:
		return ProtocolNVMeTCP, nil
	case ProtocolNFS:
		return ProtocolNFS, nil
	default:
		return "", fmt.Errorf("unsupported protocol %q (supported: %q, %q, %q)",
			p, ProtocolISCSI, ProtocolNVMeTCP, ProtocolNFS)
	}
}

// NormalizeTransport maps a transport setting (MIKROTIK_TRANSPORT env value or
// CR spec.transport field) to a canonical transport constant. Empty means
// TransportSSH (the E2E-proven default); anything other than "ssh" / "api" is
// rejected so a typo'd setting fails loudly instead of silently picking a
// transport. Mirrors NormalizeProtocol.
func NormalizeTransport(t string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "", TransportSSH:
		return TransportSSH, nil
	case TransportAPI:
		return TransportAPI, nil
	default:
		return "", fmt.Errorf("unsupported transport %q (supported: %q, %q)",
			t, TransportSSH, TransportAPI)
	}
}

// validateTransport rejects unsupported management-transport values. It is
// shared by ValidateController and ValidateNode (the CR watcher's validate
// hook), so an unsupported CR value keeps the previous config instead of
// crashing the driver, and an unsupported env value fails startup.
func (c *Config) validateTransport() error {
	if _, err := NormalizeTransport(c.Transport); err != nil {
		return err
	}
	return nil
}
