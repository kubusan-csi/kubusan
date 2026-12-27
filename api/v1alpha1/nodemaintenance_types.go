// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Important: Run "make generate" to regenerate code after modifying this file
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// KubuSanNodeMaintenance is the declarative Day-2 node operation of
// issue #483 (docs/14-day2-operations.md): one CR = one evacuation or
// rebalance of one node, with the audit trail (`kubectl describe
// kmaint <name>` shows conditions, events, per-pool targets and the
// in-use blocker list).
//
// MVP scope (docs/14 "MVP boundary"): the live-node paths only. The
// controller gates and sequences EXISTING mechanisms - it never
// bypasses detach or the drain handshake and never cordons (D3).
// It never writes ThinPoolLv.spec.activeOnNode (rejected variant
// D1(b)); the cluster-side relocation initiator of issue #629 works
// through the node-side election's own input: it may RE-ORDER
// Volume.spec.attachToNodes (the claim queue the election follows)
// to put spec.targetNode first, but it never adds, removes or
// fabricates an entry - attach entries stay the CSI writers' own.
// The dead-node force path is a documented gap, not a
// half-implementation.

// MaintenanceAction selects the operation. Evacuate gets every KubuSAN
// workload off the node; activation relocates wherever the workloads
// re-attach (docs/14 "The activation reality"). Rebalance names an
// explicit destination; see the MVP boundary notes in docs/14 for
// where the MVP stops.
// +kubebuilder:validation:Enum:=Evacuate;Rebalance
type MaintenanceAction string

const (
	MaintenanceActionEvacuate  MaintenanceAction = "Evacuate"
	MaintenanceActionRebalance MaintenanceAction = "Rebalance"
)

// MaintenanceEvictionPolicy is the in-use stance of the Draining
// phase, the per-node re-read of the uninstall guard (issue #347):
//
//   - Refuse (default): the CR blocks naming every blocker and its
//     nodes; a human or a node-lifecycle controller evacuates the
//     workloads; the CR resumes automatically. Zero new privilege.
//   - Evict: the controller issues Eviction API evictions (PDB-
//     respecting by construction) for the pods on the node backing
//     those attachments, and waits. An unsatisfiable PDB keeps the
//     eviction pending and the CR reports BlockedByDisruptionBudget
//     rather than forcing. Never evicts pods unrelated to KubuSAN
//     volumes.
//
// +kubebuilder:validation:Enum:=Refuse;Evict
type MaintenanceEvictionPolicy string

const (
	MaintenanceEvictionPolicyRefuse MaintenanceEvictionPolicy = "Refuse"
	MaintenanceEvictionPolicyEvict  MaintenanceEvictionPolicy = "Evict"
)

// MaintenancePhase is the position of the CR in the docs/14 state
// machine. PartialDone and Aborted are declared now (schema-
// compatibility, the D2c "reserved value" idiom) but no MVP code path
// sets them: PartialDone needs the Rebalance relocation hook (a pool
// can only stall mid-relocation once relocation is driven) and
// Aborted needs an abort surface with a finalizer; deleting the CR
// mid-flight is already safe without one (docs/14 "Abort").
// +kubebuilder:validation:Enum:=Requested;Validating;Draining;Relocating;Blocked;PartialDone;Done;Aborted;Failed
type MaintenancePhase string

const (
	MaintenancePhaseRequested   MaintenancePhase = "Requested"
	MaintenancePhaseValidating  MaintenancePhase = "Validating"
	MaintenancePhaseDraining    MaintenancePhase = "Draining"
	MaintenancePhaseRelocating  MaintenancePhase = "Relocating"
	MaintenancePhaseBlocked     MaintenancePhase = "Blocked"
	MaintenancePhasePartialDone MaintenancePhase = "PartialDone"
	MaintenancePhaseDone        MaintenancePhase = "Done"
	MaintenancePhaseAborted     MaintenancePhase = "Aborted"

	// MaintenancePhaseFailed is the terminal validation verdict of
	// docs/14: "the user edits or deletes, the driver never guesses".
	MaintenancePhaseFailed MaintenancePhase = "Failed"
)

// Terminal reports whether no future reconcile will move the CR again
// (docs/14 invariant 5: completion is terminal and one-shot - a
// finished maintenance CR never re-homes anything).
func (p MaintenancePhase) Terminal() bool {
	return p == MaintenancePhaseDone || p == MaintenancePhaseFailed ||
		p == MaintenancePhaseAborted || p == MaintenancePhasePartialDone
}

// MaintenanceTargetState is the per-pool sub-state of the docs/14
// status.targets list.
// +kubebuilder:validation:Enum:=Pending;LocalDrain;Handoff;Done;Blocked
type MaintenanceTargetState string

const (
	// MaintenanceTargetPending: activation is still on the source
	// node and that node still holds local attachments of the pool.
	MaintenanceTargetPending MaintenanceTargetState = "Pending"

	// MaintenanceTargetLocalDrain: a Volume of the pool still lists
	// the source node in its live or pending attachment set - the
	// local mount pins the pool there until the detach lands.
	MaintenanceTargetLocalDrain MaintenanceTargetState = "LocalDrain"

	// MaintenanceTargetHandoff: activation is still on the source
	// node with no local mount left; the node-side election and the
	// drain handshake take it from here (docs/2 "Activation handoff").
	MaintenanceTargetHandoff MaintenanceTargetState = "Handoff"

	// MaintenanceTargetDone: the pool reports activation away from
	// the source node (re-attached elsewhere, or cleanly deactivated).
	MaintenanceTargetDone MaintenanceTargetState = "Done"

	// MaintenanceTargetBlocked: the pool needs its activation handoff
	// toward a chosen destination the initiator cannot arm for (the
	// target is not a consumer of this pool - issue #629 narrowed
	// the docs/14 "MVP boundary" gap to this case); it resumes when
	// the target attaches and the CR re-arms, or the operator
	// resolves it.
	MaintenanceTargetBlocked MaintenanceTargetState = "Blocked"
)

// KubuSanNodeMaintenanceSpec declares the operation. Everything is
// immutable after creation except nothing: one CR is one operation,
// re-running means a new CR (docs/14 invariant 5), so the whole spec
// is immutable.
//
// +kubebuilder:validation:XValidation:rule=`self.action != "Rebalance" || (has(self.targetNode) && self.targetNode != "")`,message="action Rebalance requires an explicit targetNode (docs/14 D4)"
// +kubebuilder:validation:XValidation:rule=`self.action != "Rebalance" || (has(self.pools) && size(self.pools) > 0)`,message="action Rebalance requires an explicit pool list: an open-ended rebalance is a scheduler, not an operation (docs/14)"
// +kubebuilder:validation:XValidation:rule=`!has(self.targetNode) || self.targetNode == "" || self.targetNode != self.nodeName`,message="targetNode must name a node other than the node under maintenance"
type KubuSanNodeMaintenanceSpec struct {
	// The node to evacuate / clear.
	// + This rule must permit RFC 1123 DNS subdomain names.
	// +kubebuilder:validation:XValidation:rule=oldSelf==self
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern="^[a-z0-9][-.a-z0-9]*$"
	// +required
	NodeName string `json:"nodeName"`

	// +kubebuilder:validation:XValidation:rule=oldSelf==self
	// +required
	Action MaintenanceAction `json:"action"`

	// Rebalance: the explicit destination node. Evacuate: an optional
	// preference only - activation lands wherever the workload
	// re-attaches, the field is recorded, never guessed against.
	// Either way, when the target is a consumer of a claimed pool's
	// Volume, the controller keeps that node at the head of the
	// Volume's spec.attachToNodes (the claim queue the node-side
	// election follows, issue #629), so the drain handshake lands
	// the activation there; a target that is not yet a consumer is
	// reported as a resumable blocker, never fabricated into the
	// list.
	// + This rule must permit RFC 1123 DNS subdomain names.
	// +kubebuilder:validation:XValidation:rule=oldSelf==self
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern="^(|[a-z0-9][-.a-z0-9]*)$"
	// +optional
	TargetNode string `json:"targetNode,omitempty"`

	// Optional restriction of the operation to these ThinPoolLvs;
	// default = every ThinPoolLv of the driver active on nodeName at
	// validation time. Named pools must exist and report activation
	// on nodeName; naming anything else (for example the PV of a
	// Linear volume, which has no owner node and nothing to relocate)
	// fails validation.
	// +kubebuilder:validation:XValidation:rule=oldSelf==self
	// +listType=set
	// +kubebuilder:validation:MaxItems=1024
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern="^[a-z0-9][-a-z0-9]*$"
	// +optional
	Pools []string `json:"pools,omitempty"`

	// +kubebuilder:validation:XValidation:rule=oldSelf==self
	// +optional
	Assumptions MaintenanceAssumptions `json:"assumptions,omitempty"`

	// In-use stance of the Draining phase; see
	// MaintenanceEvictionPolicy.
	// +kubebuilder:validation:XValidation:rule=oldSelf==self
	// +kubebuilder:default:=Refuse
	// +optional
	EvictionPolicy MaintenanceEvictionPolicy `json:"evictionPolicy,omitempty"`
}

// MaintenanceAssumptions carries the operator's assertions about the
// node. MVP: nodeFenced=true is refused at validation - the forced
// takeover path needs the WaitingLeaseExpiry sequencing of docs/14
// and is NOT implemented in the MVP; the manual runbook in docs/1
// ("forced takeover") is the supported procedure.
type MaintenanceAssumptions struct {
	// Must be set true to acknowledge that the node is confirmed
	// powered off / fenced. No MVP path consumes it; any CR asserting
	// it fails validation with ForcedPathNotImplemented.
	// +kubebuilder:validation:XValidation:rule=oldSelf==self
	// +optional
	NodeFenced bool `json:"nodeFenced,omitempty"`
}

// MaintenanceTarget is the per-pool sub-state of the relocation.
type MaintenanceTarget struct {
	// ThinPoolLv name.
	// +required
	Pool string `json:"pool"`

	// +required
	State MaintenanceTargetState `json:"state"`

	// The pool's reported activation owner observed on this pass
	// ("" = deactivated).
	// +optional
	ActiveOnNode string `json:"activeOnNode,omitempty"`
}

// MaintenanceBlocker is one CR still holding the Draining phase
// hostage - the in-use refusal report, uninstall-guard style, scoped
// to one node.
type MaintenanceBlocker struct {
	// "Volume".
	// +required
	Kind string `json:"kind"`

	// +required
	Name string `json:"name"`

	// Every node of the attachment set, sorted.
	// +optional
	// +listType=atomic
	Nodes []string `json:"nodes,omitempty"`

	// Why this object blocks: Attached (live or pending attachment on
	// the node under maintenance).
	// +required
	Reason string `json:"reason"`
}

// Maintenance condition types.
const (
	// MaintenanceConditionValidated is True once the first-pass
	// validation of docs/14 ("Requested -> Validating") has passed.
	// It is not re-run afterwards; every later re-check is the
	// resumable Draining/Relocating logic, not validation.
	MaintenanceConditionValidated = "Validated"

	// MaintenanceConditionBlocked is the recoverable wait: True while
	// the operation cannot advance on its own, with Reason naming why
	// (VolumesInUse, DisruptionBudget, RelocationHandoffUnavailable).
	// Clearing the cause is a normal follow-up - the CR resumes on
	// its own (docs/14 state machine).
	MaintenanceConditionBlocked = "Blocked"

	// MaintenanceConditionComplete is True on Done.
	MaintenanceConditionComplete = "Complete"

	// MaintenanceConditionFailed is the TERMINAL validation verdict
	// (docs/14): only a spec fix (new CR) or deletion turns it
	// around. Reason is the definitive cause (NodeNotFound,
	// TargetNodeNotFound, PoolNotActiveOnNode, OverlappingMaintenance,
	// ForcedPathNotImplemented).
	MaintenanceConditionFailed = "Failed"
)

// Blocked condition reasons.
const (
	MaintenanceReasonVolumesInUse          = "VolumesInUse"
	MaintenanceReasonDisruptionBudget      = "DisruptionBudget"
	MaintenanceReasonRelocationHandoffGaps = "RelocationHandoffUnavailable"
)

type KubuSanNodeMaintenanceStatus struct {
	// The generation of the spec used to produce this status.
	// +kubebuilder:validation:XValidation:rule=self>=oldSelf
	// +required
	ObservedGeneration int64 `json:"observedGeneration"`

	// +kubebuilder:validation:Enum:=Requested;Validating;Draining;Relocating;Blocked;PartialDone;Done;Aborted;Failed
	// +required
	Phase MaintenancePhase `json:"phase"`

	// Conditions (terminal-conditions style, issue #316 lineage):
	// Validated, Blocked, Complete, Failed.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Per-pool sub-state, claimed at validation time and maintained
	// until a terminal phase.
	// +optional
	// +listType=map
	// +listMapKey=pool
	Targets []MaintenanceTarget `json:"targets,omitempty"`

	// The in-use refusal report while Blocked with reason
	// VolumesInUse: every Volume whose live or pending attachment set
	// includes the node under maintenance (the uninstall guard's
	// collector, docs/14 "Refusal while in use"). Cleared when empty.
	// +optional
	// +listType=atomic
	Blockers []MaintenanceBlocker `json:"blockers,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=kmaint;kmaints,categories=kubusan
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.spec.nodeName`,description='Node under maintenance'
// +kubebuilder:printcolumn:name="Action",type=string,JSONPath=`.spec.action`,description='Evacuate or Rebalance'
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`,description='State machine position (docs/14)'
// +kubebuilder:printcolumn:name="Blocked",type=string,JSONPath=`.status.conditions[?(@.type=="Blocked")].reason`,description='Why the operation waits when it does'
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`,description='Time since the operation was requested'
// +kubebuilder:selectablefield:JSONPath=`.spec.nodeName`
// +kubebuilder:selectablefield:JSONPath=`.status.phase`

type KubuSanNodeMaintenance struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec KubuSanNodeMaintenanceSpec `json:"spec"`

	// +optional
	Status KubuSanNodeMaintenanceStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

type KubuSanNodeMaintenanceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []KubuSanNodeMaintenance `json:"items"`
}

func init() {
	SchemeBuilder.Register(&KubuSanNodeMaintenance{}, &KubuSanNodeMaintenanceList{})
}
