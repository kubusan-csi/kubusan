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
