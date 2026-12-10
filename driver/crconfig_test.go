package driver

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// crObject builds an unstructured MikrotikRoseStorage object from spec
// key/value pairs for merge tests.
func crObject(spec map[string]interface{}) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "storage.mikrotik.com/v1",
			"kind":       "MikrotikRoseStorage",
			"spec":       spec,
		},
	}
}

func TestApplyCROverridesEnvBootstrap(t *testing.T) {
	base := &Config{
		Host:          "env-host",
		Port:          2222,
		User:          "env-user",
		Password:      "env-pass",
		Storage:       "env-storage",
		Subvol:        "env-subvol",
		Prefix:        "envprefix",
		TargetPortal:  "env-host:3260",
		NFSStorage:    "env-nfs-fs",
		NFSExportRoot: "env-nfs-root",
		NFSSubvol:     "env-nfs-subvol",
	}
	cr := crObject(map[string]interface{}{
		"host":            "10.0.1.1",
		"port":            int64(22),
		"user":            "csi",
		"password":        "CHANGE_ME",
		"storage":         "storage",
		"subvol":          "k8s-vols",
		"namePrefix":      "ocp",
		"targetPortal":    "10.0.1.1:3260",
		"nvmeTCPPort":     int64(4421),
		"fsType":          "xfs",
		"transport":       "api",
		"nfsStorage":      "sata1",
		"nfsExportRoot":   "sata2",
		"nfsSubvol":       "k8s-nfs-vols",
		"nfsMountOptions": "noac,actimeo=0,lookupcache=none",
	})

	got := applyCR(base, cr)
	if got.Host != "10.0.1.1" || got.User != "csi" || got.Password != "CHANGE_ME" {
		t.Fatalf("credentials not overridden: %+v", got)
	}
	if got.Port != 22 {
		t.Fatalf("Port = %d, want 22", got.Port)
	}
	if got.Storage != "storage" || got.Subvol != "k8s-vols" || got.Prefix != "ocp" {
		t.Fatalf("storage layout not overridden: %+v", got)
	}
	if got.TargetPortal != "10.0.1.1:3260" {
		t.Fatalf("target portal not overridden: %q", got.TargetPortal)
	}
	if got.NVMeTCPPort != 4421 {
		t.Fatalf("nvmeTCPPort = %d, want 4421", got.NVMeTCPPort)
	}
	if got.FSType != "xfs" {
		t.Fatalf("fsType = %q, want xfs", got.FSType)
	}
	if got.Transport != TransportAPI {
		t.Fatalf("transport = %q, want api", got.Transport)
	}
	// NFS pool fields: the CR carries BOTH strings, and they are allowed
	// to differ (fs-label vs mount-point) — do not collapse them.
	if got.NFSStorage != "sata1" || got.NFSExportRoot != "sata2" {
		t.Fatalf("nfsStorage/nfsExportRoot not overridden: %q / %q",
			got.NFSStorage, got.NFSExportRoot)
	}
	if got.NFSSubvol != "k8s-nfs-vols" || got.NFSMountOptions != "noac,actimeo=0,lookupcache=none" {
		t.Fatalf("nfsSubvol/nfsMountOptions not overridden: %q / %q",
			got.NFSSubvol, got.NFSMountOptions)
	}
	// The base config must not be mutated (holder swaps immutable snapshots).
	if base.Host != "env-host" || base.User != "env-user" {
		t.Fatalf("applyCR mutated the base config: %+v", base)
	}
}

func TestApplyCREmptyFieldsFallBackToBase(t *testing.T) {
	base := &Config{
		Host:          "env-host",
		Port:          22,
		User:          "env-user",
		Password:      "env-pass",
		Storage:       "env-storage",
		Subvol:        "env-subvol",
		Prefix:        "envprefix",
		NFSStorage:    "env-nfs-fs",
		NFSExportRoot: "env-nfs-root",
		NFSSubvol:     "env-nfs-subvol",
	}
	// CR sets only host and user; everything else must fall through.
	cr := crObject(map[string]interface{}{
		"host": "cr-host",
		"user": "cr-user",
	})

	got := applyCR(base, cr)
	if got.Host != "cr-host" || got.User != "cr-user" {
		t.Fatalf("CR values not applied: %+v", got)
	}
	if got.Password != "env-pass" || got.Storage != "env-storage" ||
		got.Subvol != "env-subvol" || got.Prefix != "envprefix" {
		t.Fatalf("unset CR fields did not fall back to base: %+v", got)
	}
	// TargetPortal falls back to host:3260 via normalizeConfig.
	if got.TargetPortal != "cr-host:3260" {
		t.Fatalf("TargetPortal fallback failed: %q", got.TargetPortal)
	}
	// NVMe defaults are filled in even when neither env nor CR sets them.
	if got.NVMeTCPPort != 4420 {
		t.Fatalf("NVMeTCPPort default fallback failed: %d", got.NVMeTCPPort)
	}
	// An unset CR transport falls back to the base (or the "ssh" default).
	if got.Transport != TransportSSH {
		t.Fatalf("transport fallback failed: %q", got.Transport)
	}
	// Unset NFS CR fields fall through to the env bootstrap.
	if got.NFSStorage != "env-nfs-fs" || got.NFSExportRoot != "env-nfs-root" ||
		got.NFSSubvol != "env-nfs-subvol" {
		t.Fatalf("unset NFS CR fields did not fall back to base: %+v", got)
	}
}

func TestApplyCRHolderSwap(t *testing.T) {
	holder := NewConfigHolder(&Config{Host: "first"})
	obj := crObject(map[string]interface{}{"host": "second"})

	merged := applyCR(holder.Get(), obj)
	holder.Set(merged)
	if holder.Get().Host != "second" {
		t.Fatalf("holder swap failed: %q", holder.Get().Host)
	}
}
