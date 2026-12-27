// SPDX-License-Identifier: Apache-2.0

package v1alpha1

// Shared Kubernetes Event reasons (issue #484).
//
// Terminal failures and their recovery follow the condition pattern of
// issue #316: the verdict lives on the CR as a condition, and the same
// verdict gets exactly one Warning event when it is set and exactly one
// Normal event when it is lifted - both ON THE CR, so `kubectl describe`
// tells the whole story without log access.  Events ride the condition
// TRANSITIONS, never the reconcile loop: a verdict repeated across
// requeues adds nothing new to tell.
const (
	// EventReasonTerminalFailure marks the Warning event fired when a
	// CR enters a terminal verdict (Failed=True with a definitive
	// Reason such as VolumeGroupMissing or InvalidSpec).  The message
	// names the condition Reason and the manager's explanation; only a
	// spec fix, an inventory change, or deleting the CR can turn the
	// verdict around.
	EventReasonTerminalFailure = "TerminalFailure"

	// EventReasonRecovered marks the Normal event fired when a
	// terminal verdict that was previously set is lifted
	// (Failed=True -> False) and reconciliation resumes.  It is the
	// recovery half of EventReasonTerminalFailure and only ever fires
	// for a CR that had a verdict to recover from.
	EventReasonRecovered = "Recovered"
)

// KubuSanNodeMaintenance event reasons (issue #483, docs/14 "Events
// and conditions").  Like the uninstall guard's once-per-blocker-set
// Warning events, these ride the condition transitions of the
// maintenance CR - never the reconcile loop - so `kubectl describe
// kmaint <name>` tells the operation story end-to-end.
const (
	// EventReasonMaintenanceValidationFailed is the Warning event
	// accompanying the terminal Failed validation verdict (docs/14:
	// "the user edits or deletes, the driver never guesses").
	EventReasonMaintenanceValidationFailed = "MaintenanceValidationFailed"

	// EventReasonMaintenanceBlockedVolumesInUse is the Warning event
	// fired once per distinct blocker set while the Draining phase
	// refuses (docs/14 "Refusal while in use" - the uninstall guard
	// shape, scoped to one node).
	EventReasonMaintenanceBlockedVolumesInUse = "MaintenanceBlockedVolumesInUse"

	// EventReasonMaintenanceBlockedByDisruptionBudget is the Warning
	// event fired once when an Eviction attempt comes back refused
	// by an unsatisfiable PodDisruptionBudget (HTTP 429): the CR
	// reports the wait instead of forcing.
	EventReasonMaintenanceBlockedByDisruptionBudget = "MaintenanceBlockedByDisruptionBudget"

	// EventReasonMaintenanceResumed is the Normal event fired when a
	// previously True Blocked condition is lifted - clearing a
	// blocker is a normal follow-up (docs/14 state machine).
	EventReasonMaintenanceResumed = "MaintenanceResumed"

	// EventReasonMaintenanceRelocationBlocked is the Warning event
	// fired once when the CR parks Blocked before Relocate because a
	// pool needs its activation handoff toward a chosen destination
	// the initiator cannot arm for: the target is not a consumer of
	// that pool (issue #629 - activation only lands where a workload
	// attaches, and the cluster side never fabricates attach
	// entries).
	EventReasonMaintenanceRelocationBlocked = "MaintenanceBlockedRelocationHandoff"

	// EventReasonMaintenanceRelocationInitiated is the Normal event
	// fired per pool whenever the issue #629 initiator actually
	// re-orders that pool's claim queue (Volume spec.attachToNodes)
	// to put the maintenance CR's target node first.  Re-orders are
	// by construction rare (writes happen only when the order
	// differs), so this is the audit edge of the initiation without
	// needing a latch.
	EventReasonMaintenanceRelocationInitiated = "MaintenanceRelocationInitiated"

	// EventReasonMaintenancePoolRelocated is the Normal event fired
	// per pool exactly once when its target transitions to Done.
	EventReasonMaintenancePoolRelocated = "MaintenancePoolRelocated"

	// EventReasonMaintenanceComplete is the Normal event fired once
	// when the CR reaches the terminal Done phase.
	EventReasonMaintenanceComplete = "MaintenanceComplete"

	// EventReasonMaintenanceLeaseExpiryWait is the Warning event
	// fired once when the fenced-node force path enters
	// WaitingLeaseExpiry (issue #630): the message names the lease
	// window and the earliest takeover time - the driver letting the
	// sanlock lease expire instead of touching it (docs/14 invariant
	// 2).
	EventReasonMaintenanceLeaseExpiryWait = "MaintenanceWaitingLeaseExpiry"

	// EventReasonMaintenanceForcedTakeoverArmed is the Warning event
	// fired once when the lease window has passed and the controller
	// arms the issue #65 force-activate annotation on the claimed
	// pool Volumes toward the target node (issue #630). Loud by
	// design: from here on, a wrong fencing assertion is the only
	// thing standing between the takeover and on-storage corruption.
	EventReasonMaintenanceForcedTakeoverArmed = "MaintenanceForcedTakeoverArmed"
)
