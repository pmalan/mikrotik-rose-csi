/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MikrotikRoseStorageSpec defines the desired state of MikrotikRoseStorage.
//
// The field set MUST stay aligned with the production CRD
// (manifests/crds/mikrotik-rose-storage-crd.yaml) and with the merge
// semantics of driver/crconfig.go's applyCR: the operator validates the
// same CRs the CSI driver hot-reloads. Defaults here mirror the CRD's
// `default:` markers so a locally-generated CRD and the shipped one agree.
type MikrotikRoseStorageSpec struct {
	// Host is the hostname or IP address of the Mikrotik router.
	Host string `json:"host"`

	// Port is the port for the RouterOS management interface (SSH or API).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=22
	// +optional
	Port int `json:"port,omitempty"`

	// User is the username for authenticating with the router.
	User string `json:"user"`

	// Password is the password for authenticating with the router.
	// Required (like the production CRD); key-based auth is env-only in
	// the driver and has no CR field.
	Password string `json:"password"`

	// Transport specifies the protocol used to talk to the router:
	// "ssh" (default, the E2E-proven path) or "api" (RouterOS native
	// API service on plaintext :8728).
	// +kubebuilder:validation:Enum=ssh;api
	// +kubebuilder:default=ssh
	// +optional
	Transport string `json:"transport,omitempty"`

	// Storage is the Btrfs filesystem label on the router.
	// +kubebuilder:default=storage
	// +optional
	Storage string `json:"storage,omitempty"`

	// Subvol is the base subvolume path for Kubernetes volumes.
	// +kubebuilder:default="k8s-vols"
	// +optional
	Subvol string `json:"subvol,omitempty"`

	// NamePrefix is a prefix for volume/slot names.
	// +kubebuilder:default=ocp
	// +optional
	NamePrefix string `json:"namePrefix,omitempty"`

	// TargetPortal is the iSCSI target portal (host:port). The production
	// CRD ships the sample value as a schema default; driver
	// normalization derives host:3260 when it is empty.
	// +kubebuilder:default="10.0.1.1:3260"
	// +optional
	TargetPortal string `json:"targetPortal,omitempty"`

	// NVMeTCPPort is the port for NVMe-oF/TCP connections.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=4420
	// +optional
	NVMeTCPPort int `json:"nvmeTCPPort,omitempty"`

	// FSType is the filesystem type to use for volumes (ext4, ext3,
	// ext2, or xfs).
	// +kubebuilder:default=ext4
	// +optional
	FSType string `json:"fsType,omitempty"`

	// NFSStorage is the Btrfs filesystem LABEL of the pool filesystem
	// that backs NFS volumes (StorageClass protocol: nfs). NOTE the label
	// is not necessarily the disk name (on the reference router the
	// physical disk sata2 carries fs-label "sata1").
	// +optional
	NFSStorage string `json:"nfsStorage,omitempty"`

	// NFSExportRoot is the router's MOUNT-POINT of the NFS-exported pool
	// filesystem (the node-side mount source root).
	// +optional
	NFSExportRoot string `json:"nfsExportRoot,omitempty"`

	// NFSSubvol is the top-level subvolume tree for NFS volumes on the
	// pool filesystem.
	// +kubebuilder:default="k8s-nfs-vols"
	// +optional
	NFSSubvol string `json:"nfsSubvol,omitempty"`

	// NFSMountOptions replaces the access-mode-derived NFS mount options
	// entirely when non-empty.
	// +optional
	NFSMountOptions string `json:"nfsMountOptions,omitempty"`
}

// Status phase values reported by the operator.
const (
	// PhaseValid means the CR spec passed validation and the router
	// connectivity probe succeeded.
	PhaseValid = "Valid"
	// PhaseInvalid means the CR spec failed validation (the driver keeps
	// its previous config on such a change — see driver/crconfig.go).
	PhaseInvalid = "Invalid"
	// PhaseUnreachable means the spec is valid but the router could not
	// be reached with the configured credentials.
	PhaseUnreachable = "Unreachable"
)

// MikrotikRoseStorageStatus defines the observed state of MikrotikRoseStorage.
type MikrotikRoseStorageStatus struct {
	// Phase is the validation verdict: Valid, Invalid, or Unreachable.
	// +optional
	Phase string `json:"phase,omitempty"`

	// Message is a human-readable detail for the current phase (e.g. the
	// validation error or the probe failure).
	// +optional
	Message string `json:"message,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// MikrotikRoseStorage is the Schema for the mikrotikrosestorages API.
type MikrotikRoseStorage struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   MikrotikRoseStorageSpec   `json:"spec,omitempty"`
	Status MikrotikRoseStorageStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// MikrotikRoseStorageList contains a list of MikrotikRoseStorage.
type MikrotikRoseStorageList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MikrotikRoseStorage `json:"items"`
}

func init() {
	SchemeBuilder.Register(&MikrotikRoseStorage{}, &MikrotikRoseStorageList{})
}
