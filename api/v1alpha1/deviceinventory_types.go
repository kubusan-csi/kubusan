// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// KubuSanDeviceInventory is the operator's self-maintained picture of
// the block devices on its nodes - it exists and fills itself BEFORE
// any KubuSanStorage CR declares anything, which is what makes
// "what storage is this cluster sitting on" answerable out of the box
// (issue #272).  One well-known instance lives in the operator
// namespace; every node writes only its own entry through server-side
// apply (status.nodes is listType=map keyed on name, the same two-
// writer layout as KubuSanStorage), the cluster controller distills
// the union into status.devices.  Nothing here mutates any host: the
// probe is the same read-only, devices-file-blind scan the storage
// wizard uses (issue #270's Report.HostPVs).
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:categories=kubusan,shortName=kdevinv
// +kubebuilder:printcolumn:name="Paused",type=boolean,JSONPath=`.spec.pause`,description='While true the nodes stop refreshing their entries'
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`,description='Time since resource was created'
type KubuSanDeviceInventory struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   KubuSanDeviceInventorySpec   `json:"spec,omitempty"`
	Status KubuSanDeviceInventoryStatus `json:"status,omitempty"`
}

// KubuSanDeviceInventorySpec carries only the operational lever.  It
// is deliberately not where devices get declared - declaring managed
// storage is the KubuSanStorage CR's job; this resource just reports
// what is there.
type KubuSanDeviceInventorySpec struct {
	// Pause stops the node probes from refreshing their entries
	// (existing entries go stale and stay, they are not deleted).
	// The operator creates and keeps the instance itself; a human
	// pausing it is a support lever, nothing else.
	// +optional
	Pause bool `json:"pause,omitempty"`
}

// KubuSanDeviceInventoryStatus is written by two field owners: each
// node owns its status.nodes entry, the cluster controller owns
// status.devices.  Every field here is optional with omitempty per
// the partial-apply discipline (KubuSanStorageStatus.ObservedGeneration
// documents the incident this rule came from).
type KubuSanDeviceInventoryStatus struct {
	// Per-node scans, one entry per node that runs the operator's
	// node workload.  Each node-controller-manager writes only its
	// own entry.
	// +optional
	// +listType=map
	// +listMapKey=name
	Nodes []DeviceInventoryNode `json:"nodes,omitempty"`

	// The fleet-wide union over the fresh node entries: one entry
	// per device id, with its owning volume group (empty while no
	// fresh report sees a PV on it) and which fresh nodes see the
	// device at all versus see its PV.  The seenOnNodes count is how
	// sharing shows up here: a LUN zoned to every node lists every
	// node, a partially zoned one reveals exactly that.  Computed by
	// the cluster-controller-manager; a fact list, so silent nodes
	// shrink it rather than invalidate it.
	// +optional
	// +listType=map
	// +listMapKey=wwid
	// +kubebuilder:validation:MaxItems=512
	Devices []DeviceInventoryEntry `json:"devices,omitempty"`
}

// DeviceInventoryNode is one node's periodic block-device scan.
type DeviceInventoryNode struct {
	// Name of the Kubernetes node this scan belongs to.
	// +required
	Name string `json:"name"`

	// When this scan was produced.  An old observedAt with a live
	// node means the probe fails (the event stream says why).
	// +required
	ObservedAt metav1.Time `json:"observedAt"`

	// Whole disks visible on this node with their canonical storage
	// device ids (the spec.devices.wwid domain), skipping devices
	// LVM would never manage on (loop, rom) - same rule as the
	// storage wizard's discovery.  A disk without any LVM device id
	// cannot be matched across nodes and is left out.
	// +optional
	// +listType=map
	// +listMapKey=wwid
	// +kubebuilder:validation:MaxItems=256
	Devices []InventoryDevice `json:"devices,omitempty"`

	// Names of the volume groups this node's devices-file-blind scan
	// resolves - KubuSAN-managed and foreign alike.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	VolumeGroups []string `json:"volumeGroups,omitempty"`

	// Last scan failure (empty means the scan succeeded), truncated
	// to 1024 characters.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Error string `json:"error,omitempty"`
}

// InventoryDevice is one whole disk as one node sees it.
type InventoryDevice struct {
	// Storage device id (the spec.devices.wwid domain).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern="^[0-9A-Za-z][0-9A-Za-z._:-]*$"
	// +required
	WWID string `json:"wwid"`

	// Size of the disk in bytes.
	// +optional
	SizeBytes int64 `json:"sizeBytes,omitempty"`

	// Volume group a PV on this disk belongs to, from the scan that
	// ignores the devices files; empty when no PV sits on this disk
	// (raw LUN) or its VG cannot be resolved (orphan PV).
	// +optional
	// +kubebuilder:validation:MaxLength=40
	// +kubebuilder:validation:Pattern="^[a-zA-Z0-9_][-a-zA-Z0-9+_.]*$"
	VgName string `json:"vgName,omitempty"`
}

// DeviceInventoryEntry is the cluster-aggregated view of one device
// across the fleet.
type DeviceInventoryEntry struct {
	// Storage device id (the spec.devices.wwid domain).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern="^[0-9A-Za-z][0-9A-Za-z._:-]*$"
	// +required
	WWID string `json:"wwid"`

	// Size in bytes as the freshest reporting node saw it (the max,
	// riding out a node mid-rescan - same convention as
	// KubuSanStorage status.vg sizes).
	// +optional
	SizeBytes int64 `json:"sizeBytes,omitempty"`

	// Owning volume group; empty while no fresh report sees a PV on
	// this device.
	// +optional
	// +kubebuilder:validation:MaxLength=40
	// +kubebuilder:validation:Pattern="^[a-zA-Z0-9_][-a-zA-Z0-9+_.]*$"
	VgName string `json:"vgName,omitempty"`

	// Fresh nodes that see this disk at all.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=256
	SeenOnNodes []string `json:"seenOnNodes,omitempty"`

	// Fresh nodes that see a PV on this disk.  A subset of
	// seenOnNodes; non-empty while vgName names a group.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=256
	PvOnNodes []string `json:"pvOnNodes,omitempty"`
}

// +kubebuilder:object:root=true

// KubuSanDeviceInventoryList contains a list of KubuSanDeviceInventory.
type KubuSanDeviceInventoryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []KubuSanDeviceInventory `json:"items"`
}

func init() {
	SchemeBuilder.Register(&KubuSanDeviceInventory{}, &KubuSanDeviceInventoryList{})
}
