// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Important: Run "make generate" to regenerate code after modifying this file
// NOTE: json tags are required.  Any new fields you add must have json tags for the status to be serialized.

// LinearLv routes the lifecycle of one linear LVM logical volume from the
// cluster controller (which has no host access, issue #304) to a
// storage-eligible node-controller-manager that claims the request, runs
// the LVM commands with its host privileges and reports the result.  It is
// the Linear counterpart of the role ThinPoolLv plays for thin volumes.
//
// Design deviations from the issue sketch, with reasons:
//
//   - There is no Spec.Generation field.  Kubernetes maintains
//     metadata.generation for exactly this purpose (it counts spec changes
//     and is what Status.ObservedGeneration is compared against); a spec
//     field would duplicate it with a second source of truth that can be
//     driven backwards by a stale writer.
//   - Status additionally carries SizeBytes and ClaimedAt: the cluster
//     reconciler must publish the size the node actually realized (LVM
//     rounds, grow publishes the extended size), and the lease-style claim
//     needs a stamp to expire on.

type LinearLvSpec struct {
	// The Volume CR this request belongs to.  Its name is also the LV
	// name (the existing linear convention: LV name == Volume name), and
	// it should be set from creation and never updated.
	// + This is roughly one RFC 1123 label name, matching Volume names.
	// +kubebuilder:validation:XValidation:rule=oldSelf==self
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern="^[a-z0-9][-a-z0-9]*$"
	// +required
	VolumeName string `json:"volumeName"`

	// Should be set from creation and never updated.
	// +kubebuilder:validation:XValidation:rule=oldSelf==self
	// + This pattern is only barely more permissive than lvm VG naming rules, other than a shorter length.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern="^[a-zA-Z0-9_][-a-zA-Z0-9+_.]*$"
	// +required
	VgName string `json:"vgName"`

	// The CSI binding of the volume, used for the ownership tag stamped on
	// the LV (issue #307 adoption check).  Set from creation.
	// +kubebuilder:validation:XValidation:rule=oldSelf==self
	// +kubebuilder:validation:MaxLength=256
	// +optional
	Binding string `json:"binding,omitempty"`

	// What the executor is asked to realize.  Create and Grow are
	// requests to "ensure the LV exists at requestedSizeBytes" (the
	// distinction is for audit: the executor runs one idempotent
	// ensure-size path either way); Remove asks for lvremove.  A request
	// that ever reached Remove never comes back.
	// +kubebuilder:validation:Enum:="Create";"Grow";"Remove"
	// +kubebuilder:validation:XValidation:rule=`oldSelf=="Remove"?self=="Remove":true`
	// +required
	Mode string `json:"mode"`

	// The size the LV must have once this generation is complete.  Must be
	// a multiple of 512.  Monotonic: a Grow request raises it, it never
	// comes down (linear LVs never shrink).
	// +kubebuilder:validation:Minimum=512
	// +kubebuilder:validation:MultipleOf=512
	// +kubebuilder:validation:XValidation:rule=oldSelf<=self
	// +required
	RequestedSizeBytes int64 `json:"requestedSizeBytes"`
}

const (
	LinearLvModeCreate = "Create"
	LinearLvModeGrow   = "Grow"
	LinearLvModeRemove = "Remove"
)

const (
	// Request written by the cluster controller, not yet claimed.
	LinearLvPhasePending = "Pending"

	// A storage-eligible node manager holds the claim and is running (or
	// resuming) the LVM work for the observed generation.
	LinearLvPhaseClaimed = "Claimed"

	// The executor finished the LVM work for the observed generation;
	// awaiting publication by the cluster controller.
	LinearLvPhaseLVMComplete = "LVMComplete"

	// The cluster controller published the result to the owning Volume;
	// this generation is done.
	LinearLvPhasePublished = "Published"

	// The executor failed the observed generation.  It auto-retries once
	// the claim lease expires (executor failover doubles as retry); the
	// condition-like Message explains the last attempt.
	LinearLvPhaseFailed = "Failed"
)

type LinearLvStatus struct {
	// The generation of the spec used to produce this status.  Useful
	// as a witness when waiting for status to change.
	// +kubebuilder:validation:XValidation:rule=self>=oldSelf
	// +required
	ObservedGeneration int64 `json:"observedGeneration"`

	// Lifecycle phase, see the LinearLvPhase* constants.
	// +kubebuilder:validation:Enum:="Pending";"Claimed";"LVMComplete";"Published";"Failed"
	// +kubebuilder:default=Pending
	// +required
	Phase string `json:"phase"`

	// The node whose node-controller-manager holds (or held) the claim
	// for the observed generation.  The cluster controller uses it as the
	// population node: the linear LV lives in a shared VG this node has
	// proven access to, so the content work (wipe/copy of issue #305's
	// domain) belongs there, never on the cluster manager's own node.
	// + This rule must permit RFC 1123 DNS subdomain names.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern="^[a-z0-9][-.a-z0-9]*$"
	// +optional
	ExecutorNode string `json:"executorNode,omitempty"`

	// When the current claim was taken.  A Claimed/Failed status whose
	// lease outlives the executor is fair game for the next storage-
	// eligible node (crash failover without a second destructive
	// command: LV names are deterministic and the executor probes
	// before it creates).
	// +optional
	ClaimedAt *metav1.Time `json:"claimedAt,omitempty"`

	// Last executor verdict, for operators (empty while healthy).
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Message string `json:"message,omitempty"`

	// The size the executor actually observed on the LV when it completed
	// the observed generation (0 until LVMComplete).
	// +optional
	SizeBytes int64 `json:"sizeBytes,omitempty"`

	// The device path the completed LV has on nodes that activate the VG
	// (empty until LVMComplete of a create/grow, empty again on Remove).
	// + This rule must permit VG plus LV names. It could be written tighter
	// + but that adds CEL cost.
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern="^(|/dev/[-_+/a-z0-9]+)$"
	// +optional
	LvPath string `json:"lvPath,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=llv;llvs,categories=kubusan
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="VG",type=string,JSONPath=`.spec.vgName`,description=`VG owning the linear LV`
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=`.spec.mode`,description=`Requested LVM operation`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`,description=`Lifecycle phase of the request`
// +kubebuilder:printcolumn:name="Executor",type=string,JSONPath=`.status.executorNode`,description=`Node manager currently executing the request`
// +kubebuilder:printcolumn:name="Size",type=integer,JSONPath=`.spec.requestedSizeBytes`,description=`Requested LV size in bytes`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`,description='Time since resource was created'
// +kubebuilder:selectablefield:JSONPath=`.spec.vgName`
// +kubebuilder:selectablefield:JSONPath=`.status.phase`
// +kubebuilder:selectablefield:JSONPath=`.status.executorNode`

// LinearLv is the Schema for the linearlvs API
type LinearLv struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec LinearLvSpec `json:"spec"`

	// +optional
	Status LinearLvStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// LinearLvList contains a list of LinearLv
type LinearLvList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []LinearLv `json:"items"`
}

func init() {
	SchemeBuilder.Register(&LinearLv{}, &LinearLvList{})
}
