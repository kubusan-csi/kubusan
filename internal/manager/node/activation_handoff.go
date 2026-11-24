// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"reflect"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubesan.io/kubesan/api/v1alpha1"
	"kubesan.io/kubesan/internal/manager/common/util"
)

// Activation handoff protocol (issue #60)
// ---------------------------------------
//
// An RWX volume's LVM-thin LV is activated on exactly one node
// (ThinPoolLv.Spec.ActiveOnNode); the other interested nodes consume it
// through an NBD export served there (NBDExport CR, named
// "<host>-thin-<volume>").  When the last consumer on the activation node
// unstages while other nodes still have the volume attached, activation
// (and with it the export) must migrate to a remaining interested node.
// Deactivating the thin LV (lvchange -an) while a client still has its dm
// stack mapped onto the export interrupts in-flight client reads with EIO:
// the old forensic sequence was claim flip -> deactivation -> client
// dm-suspend, i.e. a race instead of a handshake.
//
// This file implements the drain handshake that serializes the flip. The
// invariant: no node may deactivate the export's backing device (or stop
// the export server) while another node has a live mapped I/O path against
// that export.
//
// Protocol state lives entirely in the NbdExport CR (watch-driven,
// idempotent, crash-safe across manager pod restarts):
//
//  1. DRAIN REQUEST. Whoever wants to move the activation away from the
//     node currently serving the export (a node's volume controller about
//     to flip Spec.ActiveOnNode, or the export host about to tear the
//     export down for migration/resize) sets status condition
//     "Draining"=True Reason=ActivationHandoff on the NBDExport and emits
//     event ActivationDrainStarted on the Volume. The export keeps serving.
//
//  2. CLIENT QUIESCE. Every node observing Draining on the export it is
//     connected to (nbd.CheckClient reports draining exports as requiring
//     disconnect, and ConnectClient refuses them) suspends its dm stack
//     first -- completing in-flight I/O against the still-healthy export
//     and queueing the rest on the suspended upper device -- then
//     disconnects and removes itself from the export's spec.clients. The
//     clients list is the ack log: clients only leave it after their I/O
//     paths are gone.
//
//  3. RELEASE. Once spec.clients is empty, the old owner stops the export
//     server (spec.path=""), the NBDExport CR is deleted, and activation
//     migrates: the new owner claims Spec.ActiveOnNode, activates the LV,
//     (re-)exports, and the clients reconnect through the normal
//     watch-driven attach flow (including the issue #58 size machinery).
//     Suspended client dm devices resume onto the new device; the clients
//     experienced a bounded I/O pause, never EIO.
//
//  4. TIMEOUT. The drain condition's lastTransitionTime is the deadline
//     (ActivationHandoffTimeout). A client that NACKs (crashed node, wedged
//     reconcile) must not wedge the migration: after the deadline the
//     waiting side flips the condition to Reason=ActivationHandoffTimedOut,
//     emits a Warning event ActivationHandoffTimeout on the Volume, and
//     proceeds with the abrupt teardown -- today's observed behavior,
//     deliberately kept as the fallback. Hung-but-not-EIO is acceptable
//     degradation; silent corruption is not; a bounded EIO window on a
//     node that failed to participate in the handshake matches a node
//     crash and is likewise acceptable.
//
//  5. CANCELLATION. If the reason to stop the export disappears (e.g. the
//     volume was staged on the activation node again), the drain condition
//     is cleared so clients may reconnect.
//
// Watch-driven waits use util.WatchPending with RequeueAfter so the
// deadline fires even without cluster events.

const (
	// ActivationHandoffTimeout bounds how long the driver waits for NBD
	// clients to acknowledge a drain (dm-suspend + disconnect) before it
	// proceeds with the abrupt export teardown and activation migration.
	ActivationHandoffTimeout = 30 * time.Second

	// Event reasons emitted on the Volume CR (issue #60).
	ReasonActivationDrainStarted   = "ActivationDrainStarted"
	ReasonActivationDrainComplete  = "ActivationDrainComplete"
	ReasonActivationHandoffTimeout = "ActivationHandoffTimeout"

	// Reason values of the NBDExport "Draining" condition.  Transitions
	// between reasons (status stays True) let meta.SetStatusCondition
	// double as once-only latches for the events above.
	drainReasonRequested = "ActivationHandoff"
	drainReasonDrained   = "ActivationHandoffDrained"
	drainReasonTimedOut  = "ActivationHandoffTimedOut"
)

// drainCondition is this export's Draining condition, or nil.
func drainCondition(export *v1alpha1.NBDExport) *metav1.Condition {
	return meta.FindStatusCondition(export.Status.Conditions, v1alpha1.NBDExportConditionDraining)
}

// drainRequested reports whether a drain of this export has been requested
// (including one already drained or timed out -- anything waiting was asked).
func drainRequested(export *v1alpha1.NBDExport) bool {
	cond := drainCondition(export)
	return cond != nil && cond.Status == metav1.ConditionTrue
}

// drainDeadlinePassed reports whether a requested drain has outlived
// ActivationHandoffTimeout.
func drainDeadlinePassed(export *v1alpha1.NBDExport) bool {
	cond := drainCondition(export)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		return false
	}
	return time.Since(cond.LastTransitionTime.Time) > ActivationHandoffTimeout
}

// drainRequeueAfter is the time left until the drain deadline, clamped into
// [1s, ActivationHandoffTimeout] for a fresh request.
func drainRequeueAfter(export *v1alpha1.NBDExport) time.Duration {
	remaining := ActivationHandoffTimeout
	if cond := drainCondition(export); cond != nil {
		remaining = ActivationHandoffTimeout - time.Since(cond.LastTransitionTime.Time)
	}
	if remaining < time.Second {
		remaining = time.Second
	}
	if remaining > ActivationHandoffTimeout {
		remaining = ActivationHandoffTimeout
	}
	return remaining
}

// handoffEvent emits a handoff event on the given object (Volume or
// ThinPoolLv), tolerating the nil recorder of unit-constructed reconcilers
// and a nil object we have not loaded (including typed-nil pointers passed
// through the interface).
func handoffEvent(recorder record.EventRecorder, obj client.Object, eventType, reason, message string) {
	if recorder == nil || obj == nil {
		return
	}
	if v := reflect.ValueOf(obj); v.Kind() == reflect.Ptr && v.IsNil() {
		return
	}
	recorder.Event(obj, eventType, reason, message)
}

// exportStatusUpdate stamps the observed generation and persists the status
// conditions we just mutated.
func exportStatusUpdate(ctx context.Context, c client.Client, export *v1alpha1.NBDExport) error {
	export.Status.ObservedGeneration = export.Generation
	return c.Status().Update(ctx, export)
}

// awaitActivationDrain implements the waiting side of the issue #60
// handshake for one export.  It returns:
//
//   - nil when it is safe to proceed: the export has no registered clients
//     left (they were asked and they acked), or the drain deadline has
//     passed (a Warning event ActivationHandoffTimeout was recorded);
//   - a util.WatchPending armed with a deadline requeue while clients are
//     still being asked to quiesce and disconnect;
//   - any other error from the API.
//
// volume (for events) and recorder may be nil.
func awaitActivationDrain(ctx context.Context, c client.Client, export *v1alpha1.NBDExport, volume *v1alpha1.Volume, recorder record.EventRecorder) error {
	log := log.FromContext(ctx).WithValues("export", export.Name, "nodeName", export.Spec.Host)

	if len(export.Spec.Clients) == 0 {
		// Every asked client has suspended its dm stack and released its
		// connection (spec.clients is removed by DisconnectClient only
		// after nbd-client disconnects).  Latch the completion event onto
		// the condition reason transition so it fires exactly once.
		if cond := drainCondition(export); cond != nil && cond.Status == metav1.ConditionTrue && cond.Reason != drainReasonDrained {
			meta.SetStatusCondition(&export.Status.Conditions, metav1.Condition{
				Type:    v1alpha1.NBDExportConditionDraining,
				Status:  metav1.ConditionTrue,
				Reason:  drainReasonDrained,
				Message: "all NBD clients quiesced and disconnected",
			})
			if err := exportStatusUpdate(ctx, c, export); err != nil {
				return err
			}
			handoffEvent(recorder, volume, corev1.EventTypeNormal, ReasonActivationDrainComplete,
				"All NBD clients released the export before the activation handoff")
		}
		return nil
	}

	// Request the drain (idempotent; emits ActivationDrainStarted once).
	if !drainRequested(export) {
		log.Info("requesting NBD client drain for activation handoff", "clients", export.Spec.Clients)
		meta.SetStatusCondition(&export.Status.Conditions, metav1.Condition{
			Type:    v1alpha1.NBDExportConditionDraining,
			Status:  metav1.ConditionTrue,
			Reason:  drainReasonRequested,
			Message: "activation is migrating; NBD clients must quiesce and disconnect",
		})
		if err := exportStatusUpdate(ctx, c, export); err != nil {
			return err
		}
		handoffEvent(recorder, volume, corev1.EventTypeNormal, ReasonActivationDrainStarted,
			"Asking NBD clients to quiesce before the activation handoff")
		return util.NewWatchPendingAfter("waiting for NBD clients to drain from the export", drainRequeueAfter(export))
	}

	if drainDeadlinePassed(export) {
		// NACKed drain: fall back to the abrupt teardown (the pre-#60
		// behavior), loudly.
		if cond := drainCondition(export); cond.Reason != drainReasonTimedOut {
			log.Info("WARNING: proceeding with NBD export teardown although these clients did not drain",
				"clients", export.Spec.Clients, "timeout", ActivationHandoffTimeout.String())
			meta.SetStatusCondition(&export.Status.Conditions, metav1.Condition{
				Type:    v1alpha1.NBDExportConditionDraining,
				Status:  metav1.ConditionTrue,
				Reason:  drainReasonTimedOut,
				Message: "NBD clients did not drain in time; export teardown proceeded",
			})
			if err := exportStatusUpdate(ctx, c, export); err != nil {
				return err
			}
			handoffEvent(recorder, volume, corev1.EventTypeWarning, ReasonActivationHandoffTimeout,
				"NBD clients did not drain within the activation handoff timeout; proceeding with the abrupt teardown")
		}
		return nil
	}

	return util.NewWatchPendingAfter("waiting for NBD clients to drain from the export", drainRequeueAfter(export))
}

// cancelActivationDrain retracts a drain request that became unnecessary
// (the export no longer needs to stop).  Connected clients that have not
// disconnected yet may keep their connection; those that already
// disconnected reconnect through the normal attach flow.
func cancelActivationDrain(ctx context.Context, c client.Client, export *v1alpha1.NBDExport) error {
	cond := drainCondition(export)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		return nil
	}
	log := log.FromContext(ctx).WithValues("export", export.Name)
	log.Info("export no longer needs to stop; retracting the activation drain request")
	meta.SetStatusCondition(&export.Status.Conditions, metav1.Condition{
		Type:    v1alpha1.NBDExportConditionDraining,
		Status:  metav1.ConditionFalse,
		Reason:  "ActivationHandoffCancelled",
		Message: "activation handoff is no longer required",
	})
	return exportStatusUpdate(ctx, c, export)
}

// pinActivationOwnerNode keeps the node that actually holds LV activation
// (ThinPoolLv.Status.ActiveOnNode — the node where the device tree and any
// local mount live) at the head of the interested-nodes queue for as long
// as it remains interested.  The raw attach order is not enough: the live
// issue #65 test showed a crashed owner rejoining with its stale
// spec.attachToNodes entry (kubelet had not run NodeUnstageVolume yet, and
// the issue #44 stale-attach sweep is not something the takeover may
// depend on) flipping Spec.ActiveOnNode back to itself; the takeover node
// then ran its deactivation branch — lvchange -an — under its own live
// mount and aborted the ext4 journal.  The status owner is sticky until it
// detaches itself (NodeUnstageVolume removes it from the list, which also
// lets the detach branch hand the claim on) or a forced takeover overrides
// the pin (forcedClaimNodes reorders after it, so the operator annotation
// always wins).  Pure and the identity function otherwise.
func pinActivationOwnerNode(owner string, nodes []string) []string {
	if owner == "" || len(nodes) == 0 || nodes[0] == owner || !slices.Contains(nodes, owner) {
		return nodes
	}
	out := make([]string, 0, len(nodes))
	out = append(out, owner)
	for _, n := range nodes {
		if n != owner {
			out = append(out, n)
		}
	}
	return out
}

// watchPendingResult converts a WatchPending into a Reconcile result,
// honoring the optional deadline requeue (issue #60).
func watchPendingResult(watch *util.WatchPending) ctrl.Result {
	res := ctrl.Result{}
	if watch.RequeueAfter > 0 {
		res.RequeueAfter = watch.RequeueAfter
	}
	return res
}
