// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Important: Run "make generate" to regenerate code after modifying this file
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// The immutability of spec.filesystem is enforced at the spec level,
// not on the field itself: field-level transition rules (oldSelf==self)
// are not evaluated when the field is removed, which would allow
// clearing the record of what a filesystem snapshot captured.
//
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.filesystem) || (has(self.filesystem) && self.filesystem == oldSelf.filesystem)",message="spec.filesystem records the contents captured at snapshot time and is create-once"
type SnapshotSpec struct {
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
	// + This is roughly RFC 1123 label name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern="^[a-z0-9][-a-z0-9]*$"
	// +required
	SourceVolume string `json:"sourceVolume"`

	// Filesystem records the file system that was present on the
	// source volume when the snapshot was taken, if the source was a
	// Filesystem-mode volume.  The snapshot captures the raw logical
	// volume, so the file system (and its data) comes back intact on
	// any restore; by default it is crash-consistent, i.e. equivalent
	// to what the file system would look like after an unclean
	// shutdown.  A snapshot created through a VolumeSnapshotClass
	// with the kubusan.io/quiesce parameter captures the file system
	// inside a bounded driver-side freeze window (beta):
	// file-system consistency on the mounting node, never
	// guest-level.
	//
	// Block-mode snapshots leave this unset.  Snapshots created by
	// older drivers also leave it unset and can therefore only be
	// restored as block volumes (filesystem snapshots did not exist
	// before this field).  Restores only accept destinations whose
	// volume mode - and file system type, when both sides name one -
	// match these contents.
	//
	// Should be set from creation and never updated.
	// +optional
	Filesystem *VolumeTypeFilesystem `json:"filesystem,omitempty"`

	// Quiesce records that the snapshot create requested a driver-side
	// file system freeze of the source volume before the thin snapshot
	// LV was captured (VolumeSnapshotClass parameter kubusan.io/quiesce,
	// issue #97).  The SnapshotReconciler holds its freeze request on the
	// source Volume's status until the snapshot provably exists, so the
	// flag must survive controller restarts; for Filesystem-mode sources
	// written by an older driver (field absent) the create simply ran
	// crash-consistent, like today's default.
	//
	// Should be set from creation and never updated.
	// +kubebuilder:validation:XValidation:rule="oldSelf == self",message="spec.quiesce records the create request and is create-once"
	// +optional
	Quiesce bool `json:"quiesce"`
	// Quiesce is deliberately not omitempty: a stored false must remain
	// visible to the CEL transition rule above, or clearing it would
	// skip validation entirely.  (Implementation note, kept out of the
	// docstring because controller-gen surfaces that in 'kubectl
	// explain'.)
}

const (
	SnapshotConditionAvailable = "Available"

	// SnapshotConditionFailed marks a capture failure the manager
	// considers terminal for the snapshot's current spec generation,
	// with the same generation-aware semantics as
	// VolumeConditionFailed: the CSI driver aborts its waits on a
	// fresh True verdict instead of timing out (issue #316,
	// assessment KSA-17).
	SnapshotConditionFailed = "Failed"

	// SnapshotConditionFailedReasonVolumeGroupMissing: the source
	// volume's volume group is absent from a COMPLETED device
	// inventory (see VolumeConditionFailedReasonVolumeGroupMissing);
	// no capture can succeed until the volume group exists.
	SnapshotConditionFailedReasonVolumeGroupMissing = "VolumeGroupMissing"

	// SnapshotConditionFailedReasonReconciling is the Reason while
	// the condition is False: a previously terminal failure no longer
	// applies and reconciliation continues.
	SnapshotConditionFailedReasonReconciling = "Reconciling"
)

type SnapshotStatus struct {
	// The generation of the spec used to produce this status.  Useful
	// as a witness when waiting for status to change.
	// +kubebuilder:validation:XValidation:rule=self>=oldSelf
	// +required
	ObservedGeneration int64 `json:"observedGeneration"`

	// Conditions
	// Available: The snapshot can be sourced by volumes.
	// Failed: A terminal failure of this spec generation; see
	// SnapshotConditionFailed for the generation-aware semantics.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// The size of the snapshot, immutable once set.
	// +kubebuilder:validation:XValidation:rule=oldSelf==self
	// +required
	SizeBytes int64 `json:"sizeBytes"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=snap;snaps,categories=kubusan;lv
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Source",type=string,JSONPath=`.spec.sourceVolume`,description='Volume that this snapshot was created on'
// +kubebuilder:printcolumn:name="Binding",type=string,JSONPath=`.spec.binding`,description='VS object bound to this snapshot',priority=1
// +kubebuilder:printcolumn:name="Available",type=date,JSONPath=`.status.conditions[?(@.type=="Available")].lastTransitionTime`,description='Time since snapshot was available'
// +kubebuilder:printcolumn:name="Size",type=integer,JSONPath=`.status.sizeBytes`,description='Size of snapshot'
// +kubebuilder:selectablefield:JSONPath=`.spec.vgName`
// +kubebuilder:selectablefield:JSONPath=`.spec.sourceVolume`

type Snapshot struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec SnapshotSpec `json:"spec"`

	// +optional
	Status SnapshotStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

type SnapshotList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Snapshot `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Snapshot{}, &SnapshotList{})
}
