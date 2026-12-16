// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/nbd"
	"kubusan.io/kubusan/internal/manager/common/util"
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
//     4b. DEAD CLIENTS. Proceeding past the deadline
//     is not enough on its own: the export teardown (and the online
//     expansion that recreates the export) waits for spec.clients to go
//     EMPTY, and a client whose node died can never send its
//     DisconnectClient, so the export -- and with it the migration, the
//     expansion and the volume's deletion -- would stall forever.  Once
//     (and only once) the deadline has passed, awaitActivationDrain
//     prunes from spec.clients every client whose NODE is provably not
//     healthy: the Node object is gone from the cluster, or its Ready
//     condition is not True.  A client on a Ready node is never pruned,
//     and an unreadable Node is kept (fail closed: uncertainty means the
//     client may still be live).  Pruning is loud: a Warning event
//     ActivationDrainPrunedClients on the Volume names every pruned
//     client.  Nothing here touches Volume.spec.attachToNodes -- that
//     list is the cross-node RWO guard and only the
//     forced-takeover runbook may change it.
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

	// ReasonActivationDrainPruned is the Warning event naming the clients
	// that were dropped from NbdExport.spec.clients after the drain
	// deadline because their node is not healthy.
	ReasonActivationDrainPruned = "ActivationDrainPrunedClients"

	// ReasonDeletionPrunedDisconnected is the Warning event naming the
	// clients the issue #448 deletion escape dropped from an export that
	// could not wait for a disconnect that was never coming: past the
	// grace these nodes hold no established connection to the export,
	// so whatever consumed it died before its DisconnectClient.
	ReasonDeletionPrunedDisconnected = "NBDExportDeletionPrunedClients"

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

// drainHandshakeDue reports whether the activation-drain handshake must run
// for this export on the owner's cleanup pass: normally on the first
// teardown turn, while spec.path still points at this host and the export is
// healthy; and - past the drain deadline - once more while clients are
// registered, because that re-entry is what lets the deadline prune drop
// clients whose nodes became unreachable after the first pass (the export's
// spec.path has by then been cleared by the very loop that re-enters).
func drainHandshakeDue(export *v1alpha1.NBDExport) bool {
	if export.Spec.Path != "" && !nbd.ExportDegraded(export) {
		return true
	}
	return drainRequested(export) && drainDeadlinePassed(export) && len(export.Spec.Clients) > 0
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
	if v := reflect.ValueOf(obj); v.Kind() == reflect.Pointer && v.IsNil() {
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

// clientNodeUnhealthy reports whether the node an NBD client lives on can
// no longer run its node controller manager, together with a
// human-readable reason.  This is the client-prune decision, and it is
// deliberately the narrowest one that is still useful:
//
//   - the Node object is gone from the cluster (the machine was decommissioned,
//     or it never rejoined after being deleted): unambiguously dead;
//   - the Node's Ready condition is not True (False or Unknown): the kubelet has
//     stopped heartbeating, so nothing on that node will ever send the
//     DisconnectClient that empties spec.clients.
//
// Everything else -- above all a Ready node, and any Node the reader cannot
// answer for -- is treated as healthy: a client we are not sure about stays,
// and its export keeps serving it.  Reading must go straight to the API
// server (Nodes are cluster-scoped and outside the driver's cached
// namespace), which is why callers pass an APIReader.
func clientNodeUnhealthy(ctx context.Context, reader client.Reader, nodeName string) (bool, string, error) {
	node := &corev1.Node{}
	err := reader.Get(ctx, types.NamespacedName{Name: nodeName}, node)
	if apierrors.IsNotFound(err) {
		return true, "node is gone from the cluster", nil
	}
	if err != nil {
		return false, "", err
	}
	cond := nodeReadyCondition(node)
	switch {
	case cond == nil:
		return true, "node reports no Ready condition", nil
	case cond.Status != corev1.ConditionTrue:
		return true, fmt.Sprintf("node is NotReady (%s=%s)", cond.Reason, cond.Status), nil
	}
	return false, "", nil
}

// nodeReadyCondition returns the Node's Ready condition, or nil when the
// node reports none.  Node conditions are []corev1.NodeCondition, so the
// generic meta.FindStatusCondition helper does not apply.
func nodeReadyCondition(node *corev1.Node) *corev1.NodeCondition {
	for i := range node.Status.Conditions {
		if node.Status.Conditions[i].Type == corev1.NodeReady {
			return &node.Status.Conditions[i]
		}
	}
	return nil
}

// pruneUnhealthyClients implements the bounded-wait promise: after the
// drain deadline has passed, clients whose node is provably not healthy
// (see clientNodeUnhealthy) are dropped from the export's spec.clients so
// that the export can be released and the activation hand-off -- or the
// online expansion waiting for the same export -- can finish.  It emits one
// loud Warning event naming the pruned clients and returns them.
//
// Callers must only call this once the deadline has passed: pruning before
// that would interrupt a client that is still draining, which is exactly
// what the issue #60 handshake exists to prevent.  eventObj receives the
// Warning event (the Volume, or the export itself when it is the deletion
// path that is stuck); recorder may be nil.  direct may be nil, in which
// case the cached client answers the Node lookups (unit tests).
func pruneUnhealthyClients(
	ctx context.Context,
	c client.Client,
	direct client.Reader,
	export *v1alpha1.NBDExport,
	eventObj client.Object,
	recorder record.EventRecorder,
) ([]string, error) {
	if len(export.Spec.Clients) == 0 {
		return nil, nil
	}
	log := log.FromContext(ctx).WithValues("export", export.Name)
	reader := direct
	if reader == nil {
		reader = c
	}

	var kept, pruned []string
	for _, nodeName := range export.Spec.Clients {
		unhealthy, reason, err := clientNodeUnhealthy(ctx, reader, nodeName)
		switch {
		case err != nil:
			// Fail closed: a Node we cannot read may still be a live
			// consumer, and the deadline fallback only authorizes the
			// abrupt teardown of THIS export, not the eviction of a client
			// we cannot prove dead.  The next reconcile looks again.
			log.Error(err, "could not check the health of an NBD client's node; keeping the client on the export",
				"client", nodeName)
			kept = append(kept, nodeName)
		case unhealthy:
			pruned = append(pruned, nodeName+" ("+reason+")")
		default:
			kept = append(kept, nodeName)
		}
	}
	if len(pruned) == 0 {
		return nil, nil
	}

	export.Spec.Clients = kept
	if err := c.Update(ctx, export); err != nil {
		return nil, err
	}
	log.Error(errors.New("dropping NBD clients whose node is not healthy from an export that cannot wait for them"),
		"AUTO-REPAIR: releasing an NBD export whose dead clients could never acknowledge the drain",
		"prunedClients", strings.Join(pruned, ", "),
		"remainingClients", strings.Join(kept, ", "),
		"timeout", ActivationHandoffTimeout.String())
	handoffEvent(recorder, eventObj, corev1.EventTypeWarning, ReasonActivationDrainPruned,
		"NBD clients did not drain within the activation handoff timeout and their node is not healthy; "+
			"removed them from the export so the handoff can proceed: "+strings.Join(pruned, ", "))
	return pruned, nil
}

// awaitActivationDrain implements the waiting side of the issue #60
// handshake for one export.  It returns:
//
//   - nil when it is safe to proceed: the export has no registered clients
//     left (they were asked and they acked), or the drain deadline has
//     passed (a Warning event ActivationHandoffTimeout was recorded, and
//     clients whose node is not healthy were pruned from spec.clients with
//     a Warning event ActivationDrainPrunedClients);
//   - a util.WatchPending armed with a deadline requeue while clients are
//     still being asked to quiesce and disconnect;
//   - any other error from the API.
//
// volume (for events) and recorder may be nil.  direct reads Node objects
// straight from the API server (they are cluster-scoped, outside the
// driver's cached namespace); nil falls back to the cached client.
func awaitActivationDrain(ctx context.Context, c client.Client, direct client.Reader, export *v1alpha1.NBDExport, volume *v1alpha1.Volume, recorder record.EventRecorder) error {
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
		// "Proceed" must also mean "finish".  The
		// export teardown waits for spec.clients to empty, and a client on
		// a dead node can never send its DisconnectClient, so without this
		// the handoff (and the expansion riding on the same export) stalls
		// forever on a machine that is not coming back.  Only nodes that
		// are provably unhealthy are pruned, and only past the deadline;
		// Volume.spec.attachToNodes is intentionally left alone (it is the
		// cross-node single-writer guard, governed by the forced-takeover
		// runbook).
		if _, err := pruneUnhealthyClients(ctx, c, direct, export, volume, recorder); err != nil {
			return err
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

// The client prune (pruneUnhealthyClients) reads the Node objects of
// the export's clients to decide whether they can still acknowledge a
// drain.  Nodes are cluster-scoped, so this needs a cluster-scoped nodes
// get; the read goes through the manager's APIReader (no cache, no watch).
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get
