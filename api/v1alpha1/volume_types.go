// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Important: Run "make generate" to regenerate code after modifying this file
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

type VolumeSpec struct {
	// Should be set from creation and never updated.
	// +kubebuilder:validation:XValidation:rule=oldSelf==self
	// + This pattern is only barely more permissive than lvm VG naming rules, other than a shorter length.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern="^[a-zA-Z0-9_][-a-zA-Z0-9+_.]*$"
	// +required
	VgName string `json:"vgName"`

	// Should be set from creation and never updated, if available.
	// +kubebuilder:validation:XValidation:rule=oldSelf==self
	// +kubebuilder:validation:MaxLength=256
	// +optional
	Binding string `json:"binding,omitempty"`

	// Should be set from creation and never updated.
	// +kubebuilder:validation:XValidation:rule=oldSelf==self
	// +kubebuilder:validation:Enum=Thin;Linear
	// +required
	Mode VolumeMode `json:"mode"`

	// Should be set from creation and never updated.
	// +kubebuilder:validation:XValidation:rule=oldSelf==self
	// +kubebuilder:validation:Enum=Full;UnsafeFast
	// +default:value="Full"
	// +optional
	WipePolicy VolumeWipePolicy `json:"wipePolicy,omitempty"`

	// Should be set from creation and never updated.
	// +kubebuilder:validation:XValidation:rule=oldSelf==self
	// + Issue #314 (KSA-11): a Volume's type must name exactly one of
	// + block or filesystem; the CSI create path (getVolumeType) has
	// + always produced exactly one, so this cannot reject any existing
	// + object - spec and spec.type are immutable, so no stored value
	// + is ever re-checked against a stricter rule on update.
	// +kubebuilder:validation:XValidation:rule="has(self.block) != has(self.filesystem)",message="exactly one of block or filesystem must be set"
	// +required
	Type VolumeType `json:"type"`

	// Should be set from creation and never updated.
	// +kubebuilder:validation:XValidation:rule=oldSelf==self
	// +required
	Contents VolumeContents `json:"contents"`

	// Should be set from creation and never updated.
	// +kubebuilder:validation:XValidation:rule=oldSelf==self
	// +listType=set
	// +required
	AccessModes []VolumeAccessMode `json:"accessModes"`

	// Must be positive and a multiple of 512. May be updated at will, but the actual size will only ever increase.
	// +kubebuilder:validation:Minimum=512
	// +kubebuilder:validation:MultipleOf=512
	// +required
	SizeBytes int64 `json:"sizeBytes"`

	// May be updated at will.
	// +listType=set
	// + This rule must permit RFC 1123 DNS subdomain names.
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern="^[a-z0-9][-.a-z0-9]*$"
	// +optional
	AttachToNodes []string `json:"attachToNodes,omitempty"`
}

func (v *VolumeSpec) ReadOnly() bool {
	for _, mode := range v.AccessModes {
		switch mode {
		case VolumeAccessModeSingleNodeSingleWriter, VolumeAccessModeSingleNodeMultiWriter,
			VolumeAccessModeMultiNodeSingleWriter, VolumeAccessModeMultiNodeMultiWriter:
			return false

		case VolumeAccessModeSingleNodeReaderOnly,
			VolumeAccessModeMultiNodeReaderOnly:
		}
	}

	return true
}

type VolumeMode string
type VolumeWipePolicy string

const (
	VolumeModeThin   VolumeMode = "Thin"
	VolumeModeLinear VolumeMode = "Linear"

	VolumeWipePolicyFull       VolumeWipePolicy = "Full"
	VolumeWipePolicyUnsafeFast VolumeWipePolicy = "UnsafeFast"
)

// + TODO make this a proper discriminated union
type VolumeType struct {
	Block      *VolumeTypeBlock      `json:"block,omitempty"`
	Filesystem *VolumeTypeFilesystem `json:"filesystem,omitempty"`
}

type VolumeTypeBlock struct {
}

type VolumeTypeFilesystem struct {
	// +required
	FsType string `json:"fsType"`

	// +listType=atomic
	// +optional
	MountOptions []string `json:"mountOptions,omitempty"`
}

const (
	VolumeContentsTypeEmpty         = "Empty"
	VolumeContentsTypeCloneVolume   = "CloneVolume"
	VolumeContentsTypeCloneSnapshot = "CloneSnapshot"
)

// +union
// + Issue #314 (KSA-11): the union fields must match the discriminator:
// + CloneVolume names cloneVolume, CloneSnapshot names cloneSnapshot,
// + Empty names neither - never a conflicting combination.  The CSI
// + create path (requestedVolumeContents/getVolumeContents) has always
// + written exactly this shape, contents are immutable, and the shipped
// + manifests contain no Volume objects, so the rule cannot reject any
// + existing object.
// +kubebuilder:validation:XValidation:rule="self.contentsType == 'Empty' ? !has(self.cloneVolume) && !has(self.cloneSnapshot) : self.contentsType == 'CloneVolume' ? has(self.cloneVolume) && !has(self.cloneSnapshot) : !has(self.cloneVolume) && has(self.cloneSnapshot)",message="the cloneVolume and cloneSnapshot fields must match contentsType: exactly the one it names, no other"
type VolumeContents struct {
	// +unionDiscriminator
	// +kubebuilder:validation:Enum:="Empty";"CloneVolume";"CloneSnapshot"
	// +required
	ContentsType string `json:"contentsType"`

	// +optional
	CloneVolume *VolumeContentsCloneVolume `json:"cloneVolume,omitempty"`

	// +optional
	CloneSnapshot *VolumeContentsCloneSnapshot `json:"cloneSnapshot,omitempty"`
}

type VolumeContentsCloneVolume struct {
	// + This is roughly one RFC 1123 label name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern="^[a-z0-9][-a-z0-9]*$"
	// +required
	SourceVolume string `json:"sourceVolume"`
}

type VolumeContentsCloneSnapshot struct {
	// + This is roughly one RFC 1123 label name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern="^[a-z0-9][-a-z0-9]*$"
	// +required
	SourceSnapshot string `json:"sourceSnapshot"`
}

type VolumeAccessMode string

const (
	VolumeAccessModeSingleNodeReaderOnly   VolumeAccessMode = "SingleNodeReaderOnly"
	VolumeAccessModeSingleNodeSingleWriter VolumeAccessMode = "SingleNodeSingleWriter"
	VolumeAccessModeSingleNodeMultiWriter  VolumeAccessMode = "SingleNodeMultiWriter"

	VolumeAccessModeMultiNodeReaderOnly   VolumeAccessMode = "MultiNodeReaderOnly"
	VolumeAccessModeMultiNodeSingleWriter VolumeAccessMode = "MultiNodeSingleWriter"
	VolumeAccessModeMultiNodeMultiWriter  VolumeAccessMode = "MultiNodeMultiWriter"
)

const (
	VolumeConditionLvCreated           = "LvCreated"
	VolumeConditionDataSourceCompleted = "DataSourceCompleted"
	VolumeConditionAvailable           = "Available"
	VolumeConditionAbnormal            = "Abnormal"

	// VolumeConditionPopulationQuiesced is the population node's
	// confirmation, set during deletion, that its population device
	// work (the dd copy / blkdiscard zeroing) has stopped and the
	// device is taken down.  The cluster teardown - releasing the
	// population label and removing the blob - waits for this witness
	// so it can never strand a running device work or remove an active
	// LV (issue #306, assessment KSA-18).
	VolumeConditionPopulationQuiesced = "PopulationQuiesced"

	// VolumeConditionFailed marks a provisioning failure the manager
	// considers terminal for the volume's current spec generation:
	// retrying the identical request cannot succeed, so the CSI
	// driver aborts its waits on this condition instead of letting
	// every RPC suffocate in a timeout (issue #316, assessment
	// KSA-17).
	//
	// The condition is generation-aware on purpose: it is only
	// terminal while status.observedGeneration equals
	// metadata.generation, because a spec change invalidates the
	// manager's verdict (the next reconcile re-evaluates and either
	// re-reports the failure for the new generation or clears it).
	// The manager sets it only for the whitelisted terminal reasons
	// below; transient failures (API hiccups, incomplete inventory)
	// stay plain retryable errors without a condition, so a flaking
	// dependency cannot make volumes blink red.
	VolumeConditionFailed = "Failed"

	// VolumeConditionFailedReasonVolumeGroupMissing: the volume's
	// volume group is absent from a COMPLETED device inventory - the
	// KubuSanStorage managing that volume group reports every
	// expected node fresh (Covered) and no fresh report sees the
	// volume group.  Until the volume group exists (onboarding, see
	// docs/1), no amount of retrying creates it.
	VolumeConditionFailedReasonVolumeGroupMissing = "VolumeGroupMissing"

	// VolumeConditionFailedReasonInvalidSpec: the spec violates the
	// invariants the reconciler requires (volume type, contents or
	// mode); no admission or LVM action will ever accept it, only a
	// spec change (or deleting the CR) can.
	VolumeConditionFailedReasonInvalidSpec = "InvalidSpec"

	// VolumeConditionFailedReasonReconciling is the Reason while the
	// condition is False: a previously terminal failure no longer
	// applies and reconciliation continues.
	VolumeConditionFailedReasonReconciling = "Reconciling"
)

type VolumeStatus struct {
	// The generation of the spec used to produce this status.  Useful
	// as a witness when waiting for status to change.
	// +kubebuilder:validation:XValidation:rule=self>=oldSelf
	// +required
	ObservedGeneration int64 `json:"observedGeneration"`

	// Conditions
	// LvCreated: An empty LVM Logical Volume has been created but may
	// still require population from a data source
	// DataSourceCompleted: Data has been populated from the data source
	// Available: The LVM volume has been created
	// DataSourceCompleted: Any data source has been copied into the LVM,
	// so that it is now ready to be attached to nodes
	// Abnormal: Indicates the health of a volume
	// PopulationQuiesced: During deletion, the population node stopped
	// its device work and took the device down (see
	// VolumeConditionPopulationQuiesced)
	// Failed: A terminal failure of this spec generation; see
	// VolumeConditionFailed for the generation-aware semantics
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Reflects the current size of the volume.
	// +kubebuilder:validation:XValidation:rule=oldSelf<=self
	// +required
	SizeBytes int64 `json:"sizeBytes"`

	// Reflects the nodes to which the volume is attached.
	// +listType=set
	// + This rule must permit RFC 1123 DNS subdomain names.
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern="^[a-z0-9][-.a-z0-9]*$"
	// +optional
	AttachedToNodes []string `json:"attachedToNodes,omitempty"`

	// The path at which the volume is available on nodes to which it is attached.
	// + This rule must permit VG plus LV names. It could be written tighter
	// + to ensure the basename matches our LV rules, but that adds CEL cost.
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern="^(|/dev/[-_+/a-z0-9]+)$"
	// +optional
	Path string `json:"path,omitempty"`

	// The name of any NBDExport serving this volume.
	// + The name is derived from the active node's name, which in clusters
	// + such as OpenShift is an FQDN; dots must therefore be allowed.
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern="^[a-z0-9][-a-z0-9.]*$"
	// +optional
	NBDExport string `json:"nbdExport,omitempty"`

	// Freeze is a bounded file system quiesce request issued by a
	// snapshot create with the kubusan.io/quiesce parameter (issue #97).
	// The cluster SnapshotReconciler installs and clears it; the node
	// agent reconcilers of the listed nodes stamp their confirmations.
	// Every listed node MUST have thawed its mount by Deadline no matter
	// what happens to the controller, so a crash anywhere can never leave
	// the file system frozen beyond that deadline.
	// +optional
	Freeze *VolumeFreeze `json:"freeze,omitempty"`
}

// VolumeFreeze describes one in-flight quiesce request.  Ownership of the
// whole field belongs to the request identified by RequestedBy; a foreign
// or expired request is garbage that the next snapshot reconcile clears.
type VolumeFreeze struct {
	// RequestedBy is the name of the Snapshot CR that owns the request.
	// + This is one RFC 1123 label name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern="^[a-z0-9][-a-z0-9]*$"
	// +required
	RequestedBy string `json:"requestedBy"`

	// RequestedAt is when the controller installed the request.
	// +required
	RequestedAt metav1.Time `json:"requestedAt"`

	// Deadline is the hard auto-thaw deadline: each listed node unfreezes
	// its mount on its own once this time passes - whether or not it ever
	// confirmed the freeze, and even if the controller is gone.
	// +required
	Deadline metav1.Time `json:"deadline"`

	// Nodes lists the nodes whose mounts must be frozen (the nodes the
	// volume was attached to when the request was installed).
	// +listType=map
	// +listMapKey=node
	// +optional
	Nodes []VolumeFreezeNode `json:"nodes,omitempty"`
}

// VolumeFreezeNode is one node's part of a quiesce request.
type VolumeFreezeNode struct {
	// Node is the Kubernetes node name.
	// + This rule must permit RFC 1123 DNS subdomain names.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern="^[a-z0-9][-.a-z0-9]*$"
	// +required
	Node string `json:"node"`

	// FrozenAt is stamped by the node's manager once its mount of this
	// volume's file system is frozen (or once it proved that no such
	// mount exists on that node, which is trivially consistent).
	// +optional
	FrozenAt *metav1.Time `json:"frozenAt,omitempty"`

	// Error reports that this node could not freeze its mount; the
	// controller aborts the snapshot create and every node thaws.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Error string `json:"error,omitempty"`
}

func (v *VolumeStatus) IsAttachedToNode(node string) bool {
	return slices.Contains(v.AttachedToNodes, node)
}

// FindNode returns this node's entry of the freeze request, or nil when
// the node is not part of the request (or no request exists).
func (f *VolumeFreeze) FindNode(node string) *VolumeFreezeNode {
	if f == nil {
		return nil
	}
	for i := range f.Nodes {
		if f.Nodes[i].Node == node {
			return &f.Nodes[i]
		}
	}
	return nil
}

// Active reports whether the freeze request still commands a frozen
// mount: before its auto-thaw deadline and without any node having
// failed it.  After Deadline every node must have thawed by itself, so
// the controller may no longer treat the file systems as quiesced.
func (f *VolumeFreeze) Active(now time.Time) bool {
	if f == nil || !now.Before(f.Deadline.Time) {
		return false
	}
	for i := range f.Nodes {
		if f.Nodes[i].Error != "" {
			return false
		}
	}
	return true
}

// AllFrozen reports whether every listed node confirmed its freeze.
// An empty request is not "all frozen": the controller only calls this
// on requests that have nodes.
func (f *VolumeFreeze) AllFrozen() bool {
	if f == nil || len(f.Nodes) == 0 {
		return false
	}
	for i := range f.Nodes {
		if f.Nodes[i].FrozenAt == nil {
			return false
		}
	}
	return true
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=vol;vols,categories=kubusan;lv
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="VG",type=string,JSONPath=`.spec.vgName`,description='VG owning the volume'
// +kubebuilder:printcolumn:name="Path",type=string,JSONPath=`.status.path`,description='Path to volume in nodes where it is active',priority=1
// +kubebuilder:printcolumn:name="Binding",type=string,JSONPath=`.spec.binding`,description='PVC object bound to this volume',priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`,description='Time since resource was created'
// +kubebuilder:printcolumn:name="Available",type=date,JSONPath=`.status.conditions[?(@.type=="Available")].lastTransitionTime`,description='Time since last volume creation or expansion'
// +kubebuilder:printcolumn:name="Primary Node",type=string,JSONPath=`.status.attachedToNodes[0]`,description='Primary node where volume is currently active'
// + TODO determine if there is a way to print a column "Active Nodes" that displays the number of items in the .status.attachedToNodes array
// +kubebuilder:printcolumn:name="Size",type=integer,JSONPath=`.status.sizeBytes`,description='Size of volume'
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=`.spec.mode`,description='Mode of volume (thin or linear)',priority=2
// +kubebuilder:printcolumn:name="FSType",type=string,JSONPath=`.spec.type.filesystem.fsType`,description='Filesystem type (blank if block)',priority=2
// +kubebuilder:selectablefield:JSONPath=`.spec.vgName`
// +kubebuilder:selectablefield:JSONPath=`.spec.mode`

// Volume is the Schema for the volumes API
type Volume struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec VolumeSpec `json:"spec"`

	// +optional
	Status VolumeStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// VolumeList contains a list of Volume
type VolumeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Volume `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Volume{}, &VolumeList{})
}
