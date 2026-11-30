// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

// Forced takeover protocol (issue #65)
// ------------------------------------
//
// When the node that activates a volume's thin LV dies, the volume stays
// pinned to it: ThinPoolLv.Spec.ActiveOnNode (and Status.ActiveOnNode)
// still name the dead node, and the issue #60 handshake correctly refuses
// to move the claim without proof the old owner released it.  Consumers
// cannot restart anywhere else until the dead node rejoins.
//
// This file implements the operator-commanded escape hatch.  The Volume CR
// annotation kubusan.io/force-activate (config.
// ForceActivateAnnotation) carries a node name; when that node reconciles
// the volume it takes over activation immediately:
//
//   - the volume node controller reorders the activation queue so this
//     node claims ThinPoolLv.Spec.ActiveOnNode; the claim needs no drain
//     wait because issue #60 keeps the attach path ungated (the handshake
//     only guards the export side, where devices actually go away) — and
//     the old export died with its host anyway, its registered clients
//     having no server left to ack; and
//   - the ThinPoolLv node controller overrides its "wait for the other
//     node to deactivate" hold, activates pool and thin LV locally, and
//     stamps Status.ActiveOnNode.  The NbdExport and the dm stack are
//     rebuilt by the unchanged attach flow; remaining live NBD clients of
//     the dead server (already hung/EIO) reconnect through the normal
//     watch-driven attach flow, including the issue #58 size machinery.
//
// The precondition is entirely operator judgment: the previous owner MUST
// be powered off / fenced.  LVM activation is exclusive in practice, and a
// wrong assertion while the old owner still holds the LV writable risks
// on-storage corruption.  The guardrails are visibility, not knowledge:
// every takeover emits event ActivationForcedTakeover on the Volume and
// the ThinPoolLv, latches status condition "ForceActivated"=True on the
// ThinPoolLv, and logs at WARNING level.  See docs/2-architecture.md
// ("Forced takeover") and the operator runbook in docs/1-getting-started.
//
// The protocol composes with issue #60 instead of replacing it: without
// the annotation (or with it naming a different node) every drain gate
// behaves exactly as before.  It is watch-driven, idempotent and
// crash-safe, and the ForceActivated condition latches the events to
// once per takeover.
//
// The annotation is a ONE-SHOT command (v0.16 review): it arms the
// takeover and keeps its effect - through idempotent, watch-driven
// retries - until activation is established on the named node; the
// node controller then CONSUMES it (consumeForceTakeover removes the
// annotation).  This is what stops a leftover annotation from
// re-asserting ownership forever, flipping activation back from a
// later live owner.  Consumption is itself level-triggered: a crash
// between the owner stamp and the annotation removal is completed by
// the next reconcile.  Re-annotating the SAME node name re-arms a
// fresh takeover (docs/1 runbook).  The ForceActivated latch releases
// only when the pool deactivates on the takeover node - not when the
// annotation disappears - because the consumption removes the
// annotation itself and the stale-owner stand-down guard
// (standsDownForForeignOwner) depends on the truthful latch while the
// takeover result stands.
//
// A stale owner that rejoins later must stand down, not fight: with
// Spec.ActiveOnNode and Status.ActiveOnNode naming the new owner, its
// volume controller takes the early return in reconcileThinDetaching, and
// its ThinPoolLv controller never deactivates the pool or clobbers the
// owner's status bookkeeping (see the stand-down guard in
// reconcileThinPoolLvActivation).  Until its kubelet finishes unstaging,
// the stale spec.attachToNodes entry would still win the raw claim order,
// so pinActivationOwnerNode (activation_handoff.go) keeps the status
// owner first in the queue while it remains interested, and
// holdForLocalAttach (thinpoollv_node_controller.go) refuses lvchange -an
// on any node whose claim moved without its own unstage — together these
// close the live-run race where the rejoined victim flipped the claim
// back and the takeover node deactivated under its own ext4 mount.

// ReasonActivationForcedTakeover is the Normal event emitted on the Volume
// and the ThinPoolLv when the issue #65 takeover establishes activation on
// this node.
const ReasonActivationForcedTakeover = "ActivationForcedTakeover"

// Reason values of the ThinPoolLv "ForceActivated" condition.  The
// latch has exactly two exits: local deactivation (below) and a
// superseded takeover; the consumed force-activate annotation is gone
// by design, so "annotation removed" is deliberately NOT one of them.
const (
	forceActivatedReasonTakeover    = "ForcedTakeover"
	forceActivatedReasonDeactivated = "Deactivated"
)

// forcedTakeoverRequested reports whether the Volume's force-activate
// annotation names the local node.  An absent, empty or foreign annotation
// is inert.
func forceTakeoverRequested(volume *v1alpha1.Volume) bool {
	if volume == nil || config.LocalNodeName == "" {
		return false
	}
	return volume.GetAnnotations()[config.ForceActivateAnnotation] == config.LocalNodeName
}

// forcedTakeoverForPool reports whether the Volume behind this ThinPoolLv
// (same name, same namespace) commands a forced takeover onto this node.
// A missing Volume (deletion in progress) is inert.
func forcedTakeoverForPool(ctx context.Context, c client.Client, poolName string) bool {
	volume := &v1alpha1.Volume{}
	if err := c.Get(ctx, types.NamespacedName{Name: poolName, Namespace: config.Namespace}, volume); err != nil {
		// Missing Volume (deletion in progress) or a transient API
		// problem: treat as inert; the next watch event retries.  The
		// pool controller must not wedge.
		return false
	}
	return forceTakeoverRequested(volume)
}

// forcedClaimNodes reorders the activation queue (the InterestedNodes
// result) so that this node gets the activation claim when the Volume
// commands a forced takeover.  It is the identity function otherwise, and
// pure so it can be pinned without the device layer.
func forcedClaimNodes(volume *v1alpha1.Volume, nodes []string) []string {
	if !forceTakeoverRequested(volume) {
		return nodes
	}
	i := slices.Index(nodes, config.LocalNodeName)
	switch {
	case i == 0:
		return nodes
	case i > 0:
		out := make([]string, 0, len(nodes))
		out = append(out, config.LocalNodeName)
		out = append(out, slices.DeleteFunc(slices.Clone(nodes), func(n string) bool {
			return n == config.LocalNodeName
		})...)
		return out
	default:
		// Not in the list (only reachable on odd transitions): the
		// operator command still wins, put us first.
		return append([]string{config.LocalNodeName}, nodes...)
	}
}

// forcedTakeoverMessage describes a takeover for events and logs.  It is
// deliberately blunt about who asserted what.
func forcedTakeoverMessage(formerOwner string) string {
	if formerOwner == "" {
		formerOwner = "<none>"
	}
	return fmt.Sprintf(
		"Forced activation takeover from node %q on the operator's assertion that it is powered off/fenced via the %s annotation; a wrong assertion risks on-storage corruption",
		formerOwner, config.ForceActivateAnnotation)
}

// activationHeldByForeignNode reports whether the pool's activation status
// is currently recorded on another, still-unreleased node: this node must
// wait for that node to deactivate before activating here (issue #60).
func activationHeldByForeignNode(thinPoolLv *v1alpha1.ThinPoolLv) bool {
	return thinPoolLv.Status.ActiveOnNode != "" &&
		thinPoolLv.Status.ActiveOnNode != config.LocalNodeName
}

// standsDownForForeignOwner reports whether the activation bookkeeping on
// this ThinPoolLv unambiguously belongs to another node ESTABLISHED BY A
// FORCED TAKEOVER: neither the spec claim nor the status ownership names
// us, the status does name somebody, and the ForceActivated latch is still
// set — meaning that owner was stamped by an operator takeover while this
// node was fenced away, its local view (and possibly its DRBD view of the
// LVM metadata) is a stale remnant, and this node must not deactivate the
// pool nor touch the owner's status bookkeeping.
//
// Plain (non-takeover) migrations deliberately do NOT stand down: there
// both nodes are live with coherent metadata, and the late old owner's
// local deactivation must still run (issue #60 live-run: skipping it
// wedged teardown); the write-time guard in updateActivationStatus is what
// protects the new owner's status there, not the skip.
func standsDownForForeignOwner(thinPoolLv *v1alpha1.ThinPoolLv) bool {
	return thinPoolLv.Spec.ActiveOnNode != config.LocalNodeName &&
		thinPoolLv.Status.ActiveOnNode != "" &&
		thinPoolLv.Status.ActiveOnNode != config.LocalNodeName &&
		isForceActivated(thinPoolLv)
}

// syncForceActivatedCondition maintains the issue #65 ForceActivated
// condition on a pool that is (or is being) activated on this node, and
// returns whether it just latched the ActivationForcedTakeover events
// (takeoverLatched) and whether the condition changed at all (so the
// caller persists it together with the status stamp).
//
// The latch holds once set and releases ONLY when this node
// deactivates the pool (see the Deactivated transition in
// reconcileThinPoolLvActivation) - never merely because the
// force-activate annotation went away: consumption of the completed
// takeover removes that annotation, and the stand-down guard for the
// fenced owner (standsDownForForeignOwner) needs the latch to stay
// truthful while the takeover result stands.
func (r *ThinPoolLvNodeReconciler) syncForceActivatedCondition(thinPoolLv *v1alpha1.ThinPoolLv, forced bool) (takeoverLatched, condChanged bool) {
	cond := meta.FindStatusCondition(thinPoolLv.Status.Conditions, v1alpha1.ThinPoolLvConditionForceActivated)
	if forced && (cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != forceActivatedReasonTakeover) {
		// True transition: latches the events to once per takeover, and
		// the message (built before the status stamp) preserves the
		// fenced former owner for the audit trail.
		takeoverLatched = meta.SetStatusCondition(&thinPoolLv.Status.Conditions, metav1.Condition{
			Type:    v1alpha1.ThinPoolLvConditionForceActivated,
			Status:  metav1.ConditionTrue,
			Reason:  forceActivatedReasonTakeover,
			Message: forcedTakeoverMessage(thinPoolLv.Status.ActiveOnNode),
		})
		condChanged = takeoverLatched
	}
	return takeoverLatched, condChanged
}

// consumeForceTakeover removes the force-activate annotation from the
// Volume behind poolName after the takeover it commanded has been
// established on this node, making the operator command ONE-SHOT
// (v0.16.0 review, Medium: a leftover annotation re-asserted ownership
// level-triggered forever and could flip activation back from a later
// live owner).
//
// The takeover itself is fully functional while the annotation is
// present, with idempotent watch-driven retries; consumption runs only
// after commitActivationClaim stamped this node as the activation
// owner.  A crash in between is level-triggered recovery material: the
// next pass finds the annotation still aimed here with activation
// established and consumes it again (no-op once gone).
//
// Re-arming: annotating the SAME node name again after consumption is
// a fresh, armed command (docs/1 runbook).  The optimistic-lock
// conflict retry only removes the annotation while it still names this
// node as read, and a no-op when it no longer does.
func (r *ThinPoolLvNodeReconciler) consumeForceTakeover(ctx context.Context, poolName string) error {
	key := types.NamespacedName{Name: poolName, Namespace: config.Namespace}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		volume := &v1alpha1.Volume{}
		if err := r.Get(ctx, key, volume); err != nil {
			if apierrors.IsNotFound(err) {
				// The Volume is gone (deletion in progress): there is
				// no command left to consume.
				return nil
			}
			return err
		}
		if volume.GetAnnotations()[config.ForceActivateAnnotation] != config.LocalNodeName {
			return nil // already consumed, gone, or aimed elsewhere
		}
		delete(volume.Annotations, config.ForceActivateAnnotation)
		if err := r.Update(ctx, volume); err != nil {
			return err
		}
		log.FromContext(ctx).Info("force-activate takeover established; consumed the one-shot annotation "+
			"(annotate the same node again to command another takeover)",
			"volume", key.Name, "node", config.LocalNodeName)
		return nil
	})
}
