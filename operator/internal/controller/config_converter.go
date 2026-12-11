package controller

import (
	"github.com/pmalan/mikrotik-rose-csi/driver"
	storagev1 "github.com/pmalan/mikrotik-rose-csi/operator/api/v1"
)

// convertSpecToDriverConfig converts the typed MikrotikRoseStorageSpec from the
// Operator's CR into the driver.Config struct used by the underlying CSI logic.
// This is the Operator-equivalent of the applyCR function from the old watcher.
func convertSpecToDriverConfig(spec storagev1.MikrotikRoseStorageSpec) *driver.Config {
	// Create a new Config with default values, similar to driver.LoadConfig
	cfg := &driver.Config{
		Port:        22,              // defaultSSHPort
		NVMeTCPPort: 4420,            // defaultNVMeTCPPort
		FSType:      "ext4",          // defaultFSType
		Endpoint:    "/csi/csi.sock", // defaultEndpoint
		Storage:     "storage",       // Default storage label
		Subvol:      "k8s-vols",      // Default subvolume
		Prefix:      "ocp",           // Default prefix
		Transport:   "ssh",           // Default transport
		NFSSubvol:   "k8s-nfs-vols",  // Default NFS subvolume
	}

	// Override with values from the CR spec.
	// This mirrors the logic in driver/crconfig.go's applyCR function.
	if spec.Host != "" {
		cfg.Host = spec.Host
	}
	if spec.Port > 0 {
		cfg.Port = spec.Port
	}
	if spec.User != "" {
		cfg.User = spec.User
	}
	if spec.Password != "" {
		cfg.Password = spec.Password
	}
	if spec.Transport != "" {
		cfg.Transport = spec.Transport
	}
	if spec.Storage != "" {
		cfg.Storage = spec.Storage
	}
	if spec.Subvol != "" {
		cfg.Subvol = spec.Subvol
	}
	if spec.NamePrefix != "" {
		cfg.Prefix = spec.NamePrefix
	}
	if spec.TargetPortal != "" {
		cfg.TargetPortal = spec.TargetPortal
	}
	if spec.NVMeTCPPort > 0 {
		cfg.NVMeTCPPort = spec.NVMeTCPPort
	}
	if spec.FSType != "" {
		cfg.FSType = spec.FSType
	}
	if spec.NFSStorage != "" {
		cfg.NFSStorage = spec.NFSStorage
	}
	if spec.NFSExportRoot != "" {
		cfg.NFSExportRoot = spec.NFSExportRoot
	}
	if spec.NFSSubvol != "" {
		cfg.NFSSubvol = spec.NFSSubvol
	}
	if spec.NFSMountOptions != "" {
		cfg.NFSMountOptions = spec.NFSMountOptions
	}

	// Apply normalization, which is crucial for defaults.
	driver.NormalizeConfig(cfg)

	return cfg
}
