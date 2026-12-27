// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/conditions"
	"kubusan.io/kubusan/internal/common/config"
)

// KubuSanNodeMaintenance reconciler (issue #483, docs/14-day2-operations.md).
//
// The declarative Day-2 node operation: one CR = one Evacuate or
// Rebalance of one node.  The design's load-bearing constraint is
// that this controller SEQUENCES AND GATES existing mechanisms and
// never bypasses them (docs/14 "The activation reality"): the actual
// relocation happens in the node managers - attach follows the pods,
// the claim follows attach (the level-triggered ActiveOnNode idiom),
// and the drain handshake serializes the flip.  This reconciler is
// therefore purely observational below Validating: it refuses while
// in-use (the uninstall guard's collector, scope narrowed to one
// node), optionally evicts via the PDB-respecting Eviction API, and
// reports per-pool relocation progress until every pool has left the
// node.
//
// MVP boundary (docs/14 "MVP boundary", reported honestly):
//
//   - Relocation initiation (issue #629): the drain handshake's
//     only EXECUTOR remains the node-side election, and its input is
//     the Volume's attach ORDER - spec.attachToNodes is the claim
//     queue ("the ThinPoolLv plans to activate the first returned
//     node", thinpoollv.InterestedNodes; the status owner is pinned
//     to the head while it stays attached, pinActivationOwnerNode).
//     The cluster-side initiator therefore ARMS that queue instead
//     of writing claims: it moves spec.targetNode to the head of the
//     claimed pool Volumes' spec.attachToNodes, and it never adds,
//     removes or fabricates an entry (attach is each node's own
//     single-writer truth - a fabricated entry would be swept as a
//     wedge by the issue #44 stale-attach sweep, and only CSI
//     staging may write entries).  Writing spec.activeOnNode from
//     here remains the rejected variant D1(b): it would race the
//     election and bypass the handshake.
//     While the source node is itself still attached the reorder is
//     inert (the owner pin outranks queue order - the in-use guard
//     blocks anyway), so arming during Blocked is safe and makes the
//     election land the handoff on the CHOSEN target the moment the
//     source's last attach entry goes away.  For a pool whose source
//     already detached, the reorder IS the initiation event: it
//     wakes the node managers, whose election then moves the claim
//     to the target through the drain handshake.  A pool the target
//     is not a consumer of cannot be armed (that would be
//     fabrication): it parks Blocked with reason
//     RelocationHandoffUnavailable, and the message names the
//     re-attach on the target that lets the initiator take over.
//   - Dead-node force path (assumptions.nodeFenced, issue #630):
//     gated by evidence, sequenced honestly. Validation refuses the
//     assertion while the kubelet heartbeat is fresh (docs/14
//     invariant 1) and requires an explicit targetNode (the takeover
//     destination); the controller then takes WaitingLeaseExpiry and
//     lets the dead owner's sanlock lease expire BY TIMEOUT - the
//     only release path, docs/14 invariant 2 - before arming the
//     node-side takeover building block (kubusan.io/force-activate
//     annotation, issue #65) on the pool Volumes. No handshake
//     imitation, no lvmlockctl: status.leaseExpiresAt carries the
//     earliest takeover time and the node-side lock-start stays the
//     sanlock authority on when the lease is really gone.
//   - Cordon: not the driver's job (docs/14 D3).
//
// Deletion mid-flight is safe without a finalizer (docs/14 "Abort"):
// nothing below this reconcile layer has destructive state, and the
// CR is a pure observer.  Terminal phases are one-shot irreversible:
// a Done maintenance CR never re-homes anything.

const (
	// nodeMaintenanceRequeue bounds the latency of the resumable wait
	// (blockers clearing, activation landing) the way the uninstall
	// guard's requeue does: the Volume/ThinPoolLv watches usually wake
	// it sooner.
	nodeMaintenanceRequeue = 30 * time.Second

	// nodeMaintenanceFieldOwner is the field manager for status SSA;
	// every status field below is owned solely by this controller.
	nodeMaintenanceFieldOwner = "kubusan-node-maintenance-controller"

	// maintenanceMaxNamed is how many blockers the Blocked condition
	// message names verbatim; the rest are counted.
	maintenanceMaxNamed = 5

	// maintenanceReasonAttached is the MaintenanceBlocker.Reason for
	// a Volume whose live or pending attachment set includes the
	// node under maintenance.
	maintenanceReasonAttached = "Attached"

	// Owner-chain kinds whose pods are never evicted: a DaemonSet pod
	// comes back on the same node immediately (eviction is noise), and
	// docs/14 keeps KubeVirt VMI handling out of the MVP.
	maintenanceKindDaemonSet = "DaemonSet"

	// leaseExpiryWindow is the fenced-node force path's lease wait
	// (issue #630).  sanlock runs with its defaults everywhere this
	// driver ships (there is no lease-time override in any config),
	// so the honest bound is the documented expiry wait this codebase
	// already budgets for the SAME physical wait: lvm2's lock-start
	// progress message "Waiting for sanlock may take a few seconds to
	// 3 min" - quoted verbatim into commands.lockStartWindow and
	// lockspace.lockspaceTakeoverNotice from the issue #350 lab
	// evidence.  3 minutes is the conservative end: arming the
	// takeover at/after it lets the node-side takeover establish
	// without an extra expiry wait, while an earlier true expiry
	// (lease long since dead) only makes it land sooner - never
	// later.  The window is additionally measured from the
	// controller's FIRST OBSERVATION that the fenced node still owns
	// a pool, which postdates the fencing itself.
	leaseExpiryWindow = 3 * time.Minute

	// fencedHeartbeatFresh is how recent a Ready=True heartbeat must
	// be for the control plane's word about a node to count as
	// evidence of LIFE against assumptions.nodeFenced (docs/14
	// invariant 1).  Kubelets heartbeat every few seconds and the
	// node-lifecycle controller flips Ready to Unknown after ~40 s of
	// silence, so 60 s is comfortably past normal jitter: within it,
	// forcing would be fencing-by-assumption against a node the
	// cluster still vouches for.
	fencedHeartbeatFresh = 60 * time.Second
)

type NodeMaintenanceReconciler struct {
	client.Client

	// APIReader reads Node objects and pods outside the driver
	// namespace straight from the API server: the manager's cache is
	// scoped to config.Namespace and the pod view needs no watch
	// (same pattern as KubuSanStorageReconciler.APIReader).
	APIReader client.Reader

	// EvictClient is NOT namespace-wrapped: Eviction API requests
	// carry the workload's own namespace.
	EvictClient client.Client

	Scheme *runtime.Scheme

	Recorder record.EventRecorder

	// Now is the clock for the fenced-node lease arithmetic (issue
	// #630).  Unset means time.Now; tests inject a fixed clock to
	// walk the WaitingLeaseExpiry sequence deterministically.
	Now func() time.Time
}

func (r *NodeMaintenanceReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// +kubebuilder:rbac:groups=kubusan.io,resources=kubusannodemaintenances,verbs=get;list;watch,namespace=kubusan-system
// +kubebuilder:rbac:groups=kubusan.io,resources=kubusannodemaintenances/status,verbs=get;patch,namespace=kubusan-system
// +kubebuilder:rbac:groups="",resources=pods/eviction,verbs=create

func SetUpNodeMaintenanceReconciler(mgr ctrl.Manager) error {
	r := &NodeMaintenanceReconciler{
		Client:      client.NewNamespacedClient(mgr.GetClient(), config.Namespace),
		APIReader:   mgr.GetAPIReader(),
		EvictClient: mgr.GetClient(),
		Scheme:      mgr.GetScheme(),
		Recorder:    mgr.GetEventRecorderFor("kubusan-node-maintenance"),
	}
	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: config.MaxConcurrentReconciles}).
		For(&v1alpha1.KubuSanNodeMaintenance{}).
		// The observational phases wake the moment an attachment goes
		// away or an activation lands, not only on the requeue tick.
		Watches(&v1alpha1.Volume{}, handler.EnqueueRequestsFromMapFunc(r.mapToNonTerminal)).
		Watches(&v1alpha1.ThinPoolLv{}, handler.EnqueueRequestsFromMapFunc(r.mapToNonTerminal)).
		Complete(r)
}

// mapToNonTerminal enqueues every non-terminal maintenance CR on any
// Volume/ThinPoolLv change.  The node filter would miss exactly the
// events that matter most (an activation leaving the node under
// maintenance no longer mentions it), and the non-terminal CR count
// is one per operator-initiated operation.
func (r *NodeMaintenanceReconciler) mapToNonTerminal(ctx context.Context, _ client.Object) []ctrl.Request {
	var list v1alpha1.KubuSanNodeMaintenanceList
	if err := r.List(ctx, &list, client.InNamespace(config.Namespace)); err != nil {
		return nil // the bounded requeue is the safety net
	}
	var out []ctrl.Request
	for i := range list.Items {
		m := &list.Items[i]
		if m.Status.Phase.Terminal() || !m.DeletionTimestamp.IsZero() {
			continue
		}
		out = append(out, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: m.Namespace, Name: m.Name}})
	}
	return out
}

func (r *NodeMaintenanceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var cr v1alpha1.KubuSanNodeMaintenance
	if err := r.Get(ctx, req.NamespacedName, &cr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Invariant 5 (docs/14): completion is terminal and one-shot.  A
	// CR in a terminal phase never re-evaluates, never re-homes.
	if cr.Status.Phase.Terminal() {
		return ctrl.Result{}, nil
	}

	// Deletion mid-flight needs no action (docs/14 "Abort"): the
	// controller owns no finalizer and no destructive state.
	if !cr.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	desired := cr.DeepCopy()
	if desired.Status.Phase == "" {
		desired.Status.Phase = v1alpha1.MaintenancePhaseRequested
	}
	desired.Status.ObservedGeneration = cr.Generation

	res, err := r.advance(ctx, &cr, desired)
	if err != nil {
		return ctrl.Result{}, err
	}

	r.recordTransitions(&cr, desired)

	if err := r.writeStatus(ctx, &cr, desired); err != nil {
		return ctrl.Result{}, err
	}
	if desired.Status.Phase != cr.Status.Phase {
		logger.Info("node maintenance advanced", "phase", desired.Status.Phase)
	}
	return res, nil
}

// advance computes the next status into desired, starting from the
// persisted phase on cr.  Everything is recomputed every pass except
// the validation verdict (which is exactly-once by design); the
// phase field records the position reached, not a latch.
func (r *NodeMaintenanceReconciler) advance(ctx context.Context, cr, desired *v1alpha1.KubuSanNodeMaintenance) (ctrl.Result, error) {
	// --- Validating (first pass runs the admission-shaped checks) ---
	if !meta.IsStatusConditionTrue(cr.Status.Conditions, v1alpha1.MaintenanceConditionValidated) {
		desired.Status.Phase = v1alpha1.MaintenancePhaseValidating
		reason, message, targets, err := r.validate(ctx, cr)
		if err != nil {
			// API uncertainty is never a terminal verdict (issue #316
			// discipline): retry without touching status.
			return ctrl.Result{}, err
		}
		if reason != "" {
			desired.Status.Phase = v1alpha1.MaintenancePhaseFailed
			meta.SetStatusCondition(&desired.Status.Conditions, metav1.Condition{
				Type:               v1alpha1.MaintenanceConditionFailed,
				Status:             metav1.ConditionTrue,
				Reason:             reason,
				Message:            message,
				ObservedGeneration: cr.Generation,
			})
			return ctrl.Result{}, nil // terminal: no requeue
		}
		meta.SetStatusCondition(&desired.Status.Conditions, metav1.Condition{
			Type:               v1alpha1.MaintenanceConditionValidated,
			Status:             metav1.ConditionTrue,
			Reason:             "Validated",
			Message:            "node exists, pools claimed, no overlapping maintenance",
			ObservedGeneration: cr.Generation,
		})
		desired.Status.Targets = targets
	}

	// --- Rebalance initiation (issue #629): arm the claim queue ---
	// Runs before the Draining gate.  While the source node is still
	// attached the reorder is provably inert: the node-side election
	// pins the attached status owner to the head of the queue no
	// matter what the raw order says.  What it buys is the
	// deterministic landing point: the very election that hands the
	// claim on when the source's last attach entry goes away
	// (volume_node_controller's detach branch, or any consumer's
	// attach pass) claims nodes[0] = the chosen target, and the
	// drain handshake executes the move.  For a source that already
	// detached, the reorder is itself the wake-up event that lets
	// those elections run at all.  Evacuate with targetNode set
	// (the optional preference, docs/14) arms the same way: a
	// preference the CR may act on is not a preference it guesses
	// against - activation still lands wherever a workload attaches,
	// the arm only decides which attachment the election reads
	// first.  On the fenced-node force path the arming is inert in
	// the same way (the fenced owner stays pinned) and harmless:
	// forceRelocate's takeover annotation overrides the queue anyway
	// (forcedClaimNodes).
	if cr.Spec.TargetNode != "" {
		if err := r.initiateRelocation(ctx, cr, desired); err != nil {
			return ctrl.Result{}, err
		}
	}

	// --- Fenced-node force path (issue #630) ---
	// Skips the Draining in-use guard ON PURPOSE and takes the honest
	// lease wait instead; see forceRelocate.
	if cr.Spec.Assumptions.NodeFenced {
		return r.forceRelocate(ctx, cr, desired)
	}

	// --- Draining: the per-node in-use guard (docs/14) ---
	blockers, err := collectInUseBlockers(ctx, r.Client, "", cr.Spec.NodeName)
	if err != nil {
		return ctrl.Result{}, err
	}
	// Activation-only pools are not blockers: with no local mount
	// there is no pod and no human action that clears them - the node
	// side deactivates (no consumers left) or the election moves the
	// claim (remote consumers).  They are relocation targets instead.
	volumeBlockers := make([]inUseObject, 0, len(blockers))
	for _, b := range blockers {
		if b.kind == "Volume" {
			volumeBlockers = append(volumeBlockers, b)
		}
	}

	if len(volumeBlockers) > 0 {
		return r.blockForBlockers(ctx, cr, desired, volumeBlockers)
	}
	desired.Status.Blockers = nil

	// --- Relocating: observe the relocation the node side performs ---
	return r.relocate(ctx, cr, desired)
}

// validate runs the docs/14 "Requested -> Validating" checks and
// returns the terminal failure (reason, message) or the claimed pool
// target set.  Transient API errors return as errors without a
// verdict.
func (r *NodeMaintenanceReconciler) validate(ctx context.Context, cr *v1alpha1.KubuSanNodeMaintenance) (string, string, []v1alpha1.MaintenanceTarget, error) {
	nodeName := cr.Spec.NodeName

	// The node must exist; for the force path the kubelet heartbeat
	// on it is the cheap counter-evidence the operator's assertion is
	// checked against below (docs/14 invariant 1).
	var node corev1.Node
	if err := r.APIReader.Get(ctx, types.NamespacedName{Name: nodeName}, &node); err != nil {
		if apierrors.IsNotFound(err) {
			return "NodeNotFound", fmt.Sprintf("node %q does not exist", nodeName), nil, nil
		}
		return "", "", nil, err
	}

	// The fenced-node force path (issue #630) is gated on evidence
	// before anything else runs; see validateForceAssumption.
	if cr.Spec.Assumptions.NodeFenced {
		reason, message, err := r.validateForceAssumption(ctx, cr, &node)
		if err != nil {
			return "", "", nil, err
		}
		if reason != "" {
			return reason, message, nil, nil
		}
	} else if cr.Spec.Action == v1alpha1.MaintenanceActionRebalance {
		var target corev1.Node
		if err := r.APIReader.Get(ctx, types.NamespacedName{Name: cr.Spec.TargetNode}, &target); err != nil {
			if apierrors.IsNotFound(err) {
				return "TargetNodeNotFound", fmt.Sprintf("target node %q does not exist", cr.Spec.TargetNode), nil, nil
			}
			return "", "", nil, err
		}
		// The design's lockspace/lockstart gate on the target needs
		// host access the cluster managers deliberately do not have;
		// the ordinary pool-activation gates (docs/2) guard the target
		// whenever activation actually lands there.
	}

	var pools []string
	if len(cr.Spec.Pools) > 0 {
		pools = cr.Spec.Pools
	} else {
		// Default claim: every ThinPoolLv of the driver active on the
		// node (spec or status - a pending claim is still a claim).
		var list v1alpha1.ThinPoolLvList
		if err := r.List(ctx, &list, client.InNamespace(config.Namespace)); err != nil {
			return "", "", nil, err
		}
		for i := range list.Items {
			p := &list.Items[i]
			if p.Spec.ActiveOnNode == nodeName || p.Status.ActiveOnNode == nodeName {
				pools = append(pools, p.Name)
			}
		}
	}

	targets := make([]v1alpha1.MaintenanceTarget, 0, len(pools))
	for _, name := range pools {
		var pool v1alpha1.ThinPoolLv
		err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: config.Namespace}, &pool)
		switch {
		case apierrors.IsNotFound(err):
			// Also the honest Linear answer: Linear volumes have no
			// owner node and nothing to relocate (docs/14), so their
			// names can never resolve here.
			return "PoolNotActiveOnNode", fmt.Sprintf(
				"pool %q is not a ThinPoolLv: only Thin volumes have an owner node to evacuate or rebalance; Linear volumes activate on every consuming node natively and are handled by plain workload eviction", name), nil, nil
		case err != nil:
			return "", "", nil, err
		}
		if pool.Spec.ActiveOnNode != nodeName && pool.Status.ActiveOnNode != nodeName {
			return "PoolNotActiveOnNode", fmt.Sprintf(
				"pool %q does not report activation on node %q (spec.activeOnNode=%q, status.activeOnNode=%q)",
				name, nodeName, pool.Spec.ActiveOnNode, pool.Status.ActiveOnNode), nil, nil
		}
		targets = append(targets, v1alpha1.MaintenanceTarget{Pool: name, State: v1alpha1.MaintenanceTargetPending, ActiveOnNode: nodeName})
	}

	// One owner per pool (docs/14 invariant 4): see validateOverlap.
	if reason, message, err := r.validateOverlap(ctx, cr, pools); err != nil {
		return "", "", nil, err
	} else if reason != "" {
		return reason, message, nil, nil
	}

	return "", "", targets, nil
}

// validateOverlap enforces docs/14 invariant 4: no other non-terminal
// CR may target the same node or claim overlapping pools.  An older
// sibling wins deterministically; a deleting CR releases its claim
// (deletion is abort, not a lock).
func (r *NodeMaintenanceReconciler) validateOverlap(ctx context.Context, cr *v1alpha1.KubuSanNodeMaintenance, pools []string) (string, string, error) {
	var siblings v1alpha1.KubuSanNodeMaintenanceList
	if err := r.List(ctx, &siblings, client.InNamespace(config.Namespace)); err != nil {
		return "", "", err
	}
	for i := range siblings.Items {
		other := &siblings.Items[i]
		if other.Name == cr.Name || !other.DeletionTimestamp.IsZero() {
			continue
		}
		if other.Status.Phase.Terminal() {
			continue
		}
		overlaps := other.Spec.NodeName == cr.Spec.NodeName
		if !overlaps {
			for _, p := range other.Spec.Pools {
				if slices.Contains(pools, p) {
					overlaps = true
					break
				}
			}
		}
		if !overlaps {
			continue
		}
		if other.CreationTimestamp.Before(&cr.CreationTimestamp) ||
			(other.CreationTimestamp.Equal(&cr.CreationTimestamp) && other.Name < cr.Name) {
			return "OverlappingMaintenance", fmt.Sprintf(
				"non-terminal KubuSanNodeMaintenance %q already targets node %q or an overlapping pool set; one owner per pool at a time (delete or wait for it)", other.Name, cr.Spec.NodeName), nil
		}
	}
	return "", "", nil
}

// validateForceAssumption runs the gated checks the fenced-node force
// path (issue #630) makes against the operator's nodeFenced
// assertion, once the node object has been read:
//
//   - an explicit spec.targetNode is required: the force-activate
//     takeover names exactly one node, and "wherever the workloads
//     re-attach" is not a destination once the source cannot host
//     them any more (an Evacuate may carry targetNode as the optional
//     preference - the force path makes it load-bearing);
//   - docs/14 invariant 1 "No fencing-by-assumption": a node the
//     cluster still vouches for (fresh Ready heartbeat) with
//     nodeFenced=true is a wrong assertion, and a takeover against a
//     live owner risks on-storage corruption.  Terminal either way:
//     the fix is fencing the node or dropping the assumption - a new
//     CR, the driver never guesses which side of the fence the node
//     is on;
//   - the target must exist: the takeover lands there, and its
//     lock-start is where sanlock decides the lease is gone.
//
// Returns the terminal verdict (reason, message), ("" , "") when the
// assertion holds, or a transient API error without a verdict.
func (r *NodeMaintenanceReconciler) validateForceAssumption(ctx context.Context, cr *v1alpha1.KubuSanNodeMaintenance, node *corev1.Node) (string, string, error) {
	if cr.Spec.TargetNode == "" {
		return "ForceTargetRequired",
			"assumptions.nodeFenced=true requests the fenced-node forced takeover, which needs an explicit spec.targetNode: the takeover activates the pools on one named node, and with the source fenced no election can pick a destination",
			nil
	}
	if nodeHeartbeatFresh(node, r.now()) {
		return "NodeNotFenced", fmt.Sprintf(
				"assumptions.nodeFenced=true asserts node %q is powered off / fenced, but its kubelet heartbeat is younger than %s (Ready heartbeat at %s): the forced takeover would activate against a live owner and risks on-storage corruption - power the node off (or fence it) and re-run, or drop the assumption and use the live-node path",
				cr.Spec.NodeName, fencedHeartbeatFresh, nodeHeartbeatTime(node).UTC().Format(time.RFC3339)),
			nil
	}
	var target corev1.Node
	if err := r.APIReader.Get(ctx, types.NamespacedName{Name: cr.Spec.TargetNode}, &target); err != nil {
		if apierrors.IsNotFound(err) {
			return "TargetNodeNotFound", fmt.Sprintf("target node %q does not exist", cr.Spec.TargetNode), nil
		}
		return "", "", err
	}
	return "", "", nil
}

// initiateRelocation arms every claimed pool's claim queue for
// cr.Spec.TargetNode: it moves the target to the head of the pool
// Volume's spec.attachToNodes, the order the node-side election
// already follows ("Order matters; the ThinPoolLv plans to activate
// the first returned node").  This is the cluster-side relocation
// initiator of issue #629 - the honest shape of the "election-
// compatible preferred activation node" input from docs/14 "MVP
// boundary": it feeds the EXISTING election instead of inventing a
// second claim path, and it never writes ThinPoolLv.spec.activeOnNode
// (rejected variant D1(b)).
//
// The entry set is left exactly as CSI staging wrote it: an entry is
// only ever reordered, never added or removed.  Fabricating the
// target's entry would lie about attach (activation only lands where
// a workload attaches), and the issue #44 stale-attach sweep would
// reclaim the fabricated entry the moment the export opens nothing,
// flipping the pool back off the target behind the CR's back.  A pool
// the target is not (yet) a consumer of is therefore simply not
// armed; relocate() reports that gap honestly.
//
// Writes happen only when the order actually changes, so the audit
// event (MaintenanceRelocationInitiated, Normal) fires exactly once
// per real re-arm, and a node-manager staging write racing the reorder
// costs nothing but a retry on the next bounded pass (the level-
// triggered re-assertion is what keeps the queue armed while the CR
// is non-terminal).
func (r *NodeMaintenanceReconciler) initiateRelocation(ctx context.Context, cr, desired *v1alpha1.KubuSanNodeMaintenance) error {
	target := cr.Spec.TargetNode
	logger := log.FromContext(ctx)

	for i := range desired.Status.Targets {
		t := &desired.Status.Targets[i]
		if t.State == v1alpha1.MaintenanceTargetDone {
			continue // a pool that already left the node needs no queue
		}
		var vol v1alpha1.Volume
		if err := r.Get(ctx, types.NamespacedName{Name: t.Pool, Namespace: config.Namespace}, &vol); err != nil {
			if apierrors.IsNotFound(err) {
				continue // the pool is going away; observePool reports Done
			}
			return err
		}
		attach := vol.Spec.AttachToNodes
		if len(attach) == 0 || attach[0] == target || !slices.Contains(attach, target) {
			continue // already armed, or the target is not a consumer (see above)
		}
		ordered := make([]string, 0, len(attach))
		ordered = append(ordered, target)
		for _, n := range attach {
			if n != target {
				ordered = append(ordered, n)
			}
		}
		vol.Spec.AttachToNodes = ordered
		if err := r.Update(ctx, &vol); err != nil {
			if apierrors.IsConflict(err) {
				// A node manager staged/unstaged concurrently; the
				// next pass re-asserts against fresh state.
				return nil
			}
			return err
		}
		logger.Info("relocation initiated: pool claim queue ordered for the target node",
			"pool", t.Pool, "targetNode", target, "queue", ordered)
		if r.Recorder != nil {
			r.Recorder.Eventf(cr, corev1.EventTypeNormal, v1alpha1.EventReasonMaintenanceRelocationInitiated,
				"pool %s: moved target node %s to the head of Volume %s's attach order (the claim queue the node-side election follows); activation lands on %s when node %q hands the claim on through the drain handshake",
				t.Pool, target, vol.Name, target, cr.Spec.NodeName)
		}
	}
	return nil
}

// blockForBlockers holds the operation in Blocked (resumable) with
// the blocker report on status and the edge-triggered Warning event.
// With evictionPolicy Evict it first asks the Eviction API (PDB-
// respecting by construction) so the operation can complete without
// a human; a refused eviction re-arms as BlockedByDisruptionBudget.
func (r *NodeMaintenanceReconciler) blockForBlockers(
	ctx context.Context,
	cr, desired *v1alpha1.KubuSanNodeMaintenance,
	blockers []inUseObject,
) (ctrl.Result, error) {
	message := maintenanceBlockedMessage(blockers)
	reason := v1alpha1.MaintenanceReasonVolumesInUse

	if cr.Spec.EvictionPolicy == v1alpha1.MaintenanceEvictionPolicyEvict {
		pdbBlocked, err := r.evictBackingPods(ctx, cr, blockers)
		if err != nil {
			return ctrl.Result{}, err
		}
		if pdbBlocked {
			reason = v1alpha1.MaintenanceReasonDisruptionBudget
			message += "; at least one eviction was refused by an unsatisfiable PodDisruptionBudget - the CR waits, it never forces (docs/14)"
		}
	}

	desired.Status.Phase = v1alpha1.MaintenancePhaseBlocked
	// Issue #484: the wait names the record that shows whether the
	// blockers still have I/O to drain on the node (docs/15 "From
	// conditions to metrics"); the edge-triggered event below rides
	// the same message, so both `describe` views point at Prometheus.
	message = conditions.Message("KubuSanNodeMaintenance", v1alpha1.MaintenanceConditionBlocked, reason,
		map[string]string{"node": cr.Spec.NodeName}, message)
	meta.SetStatusCondition(&desired.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.MaintenanceConditionBlocked,
		Status:             metav1.ConditionTrue,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: cr.Generation,
	})
	desired.Status.Blockers = make([]v1alpha1.MaintenanceBlocker, 0, len(blockers))
	for _, b := range blockers {
		desired.Status.Blockers = append(desired.Status.Blockers, v1alpha1.MaintenanceBlocker{
			Kind:   b.kind,
			Name:   b.name,
			Nodes:  b.nodes,
			Reason: maintenanceReasonAttached,
		})
	}
	return ctrl.Result{RequeueAfter: nodeMaintenanceRequeue}, nil
}

// evictBackingPods issues Eviction API requests for the pods on the
// node under maintenance that back the blocker volumes, resolving
// each Volume through its spec.binding ("namespace/pvcname" claim
// reference) to the pods consuming that claim on that node.  It
// NEVER evicts pods unrelated to KubuSAN volumes (docs/14), never
// force-deletes, and never touches VMI-backed pods beyond what the
// Eviction API itself decides (VMI awareness is a follow-up, docs/14
// D2c).  A 429 from the Eviction API means an unsatisfiable PDB; the
// eviction simply did not happen and the CR reports it.
func (r *NodeMaintenanceReconciler) evictBackingPods(ctx context.Context, cr *v1alpha1.KubuSanNodeMaintenance, blockers []inUseObject) (bool, error) {
	logger := log.FromContext(ctx)
	pdbBlocked := false
	seen := map[string]bool{}

	for _, b := range blockers {
		var vol v1alpha1.Volume
		if err := r.Get(ctx, types.NamespacedName{Name: b.name, Namespace: config.Namespace}, &vol); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return false, err
		}
		pvcNamespace, pvcName, ok := strings.Cut(vol.Spec.Binding, "/")
		if !ok || pvcNamespace == "" || pvcName == "" {
			continue // no claim binding to resolve: a pure Refuse-style blocker
		}

		var pods corev1.PodList
		if err := r.APIReader.List(ctx, &pods,
			client.InNamespace(pvcNamespace),
			client.MatchingFields{"spec.nodeName": cr.Spec.NodeName}); err != nil {
			return false, err
		}
		for i := range pods.Items {
			pod := &pods.Items[i]
			key := pod.Namespace + "/" + pod.Name
			if seen[key] || !pod.DeletionTimestamp.IsZero() || !podUsesClaim(pod, pvcName) {
				continue
			}
			if ownerKind(pod, maintenanceKindDaemonSet) {
				continue // would come back on this same node; not a relocation
			}
			seen[key] = true

			eviction := &policyv1.Eviction{ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace}}
			err := r.EvictClient.SubResource("eviction").Create(ctx, pod, eviction)
			switch {
			case err == nil:
				logger.Info("evicted pod backing a KubuSAN attachment", "pod", key, "volume", b.name)
			case apierrors.IsTooManyRequests(err):
				pdbBlocked = true
			case apierrors.IsNotFound(err):
				// Gone under us - the detach will follow on its own.
			default:
				return false, err
			}
		}
	}
	return pdbBlocked, nil
}

func podUsesClaim(pod *corev1.Pod, claimName string) bool {
	for _, v := range pod.Spec.Volumes {
		if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == claimName {
			return true
		}
	}
	return false
}

func ownerKind(pod *corev1.Pod, kind string) bool {
	for _, o := range pod.OwnerReferences {
		if o.Kind == kind {
			return true
		}
	}
	return false
}

// relocate observes the relocation the node side performs (attach
// follows the pods, the claim follows attach, the drain handshake
// serializes the flip) and advances to Done when every claimed pool
// has left the node.
func (r *NodeMaintenanceReconciler) relocate(ctx context.Context, cr, desired *v1alpha1.KubuSanNodeMaintenance) (ctrl.Result, error) {
	desired.Status.Phase = v1alpha1.MaintenancePhaseRelocating

	// The gap this phase can still park on is action-specific and,
	// since issue #629, narrower: Rebalance pools whose target IS a
	// consumer have been armed by initiateRelocation (advance), and
	// the node-side election lands the handoff there - what remains
	// here is the observable wait, not a missing hook.  Only a pool
	// the target cannot take (target not attached to its Volume:
	// arming it would mean fabricating an attach entry) parks
	// Blocked.
	rebalance := cr.Spec.Action == v1alpha1.MaintenanceActionRebalance

	gapPools, allDone, err := r.observeTargets(ctx, cr, desired, rebalance)
	if err != nil {
		return ctrl.Result{}, err
	}

	if len(gapPools) > 0 {
		// Blocked-before-Relocate, the one move the initiator may
		// not make (see initiateRelocation): activation only lands
		// where a workload attaches, so a target that is not a
		// consumer of the pool can only be reached by a re-attach
		// the operator (or the workload's own placement) performs.
		// The CR says exactly that instead of forcing or fabricating.
		desired.Status.Phase = v1alpha1.MaintenancePhaseBlocked
		meta.SetStatusCondition(&desired.Status.Conditions, metav1.Condition{
			Type:   v1alpha1.MaintenanceConditionBlocked,
			Status: metav1.ConditionTrue,
			Reason: v1alpha1.MaintenanceReasonRelocationHandoffGaps,
			Message: fmt.Sprintf("pool(s) %s still activate on node %q, and the chosen target %q is not a consumer of them (no entry in the volumes' spec.attachToNodes): activation only lands where a workload attaches, and the cluster-side initiator never fabricates attach entries (docs/14) - re-attach a workload of pool(s) %s on node %q and the maintenance arms the claim queue there, completing the move through the drain handshake",
				strings.Join(gapPools, ", "), cr.Spec.NodeName, cr.Spec.TargetNode, strings.Join(gapPools, ", "), cr.Spec.TargetNode),
			ObservedGeneration: cr.Generation,
		})
		return ctrl.Result{RequeueAfter: nodeMaintenanceRequeue}, nil
	}

	// Still waiting on the node side?  Retract any previous Blocked.
	blocked := meta.FindStatusCondition(cr.Status.Conditions, v1alpha1.MaintenanceConditionBlocked)
	if blocked != nil && blocked.Status == metav1.ConditionTrue &&
		blocked.Reason == v1alpha1.MaintenanceReasonRelocationHandoffGaps {
		meta.SetStatusCondition(&desired.Status.Conditions, metav1.Condition{
			Type:               v1alpha1.MaintenanceConditionBlocked,
			Status:             metav1.ConditionFalse,
			Reason:             "Relocating",
			Message:            "the relocation wait cleared itself",
			ObservedGeneration: cr.Generation,
		})
	} else if blocked != nil {
		meta.SetStatusCondition(&desired.Status.Conditions, metav1.Condition{
			Type:               v1alpha1.MaintenanceConditionBlocked,
			Status:             metav1.ConditionFalse,
			Reason:             "Relocating",
			Message:            "no blockers on the node any more",
			ObservedGeneration: cr.Generation,
		})
	}

	if allDone {
		desired.Status.Phase = v1alpha1.MaintenancePhaseDone
		meta.SetStatusCondition(&desired.Status.Conditions, metav1.Condition{
			Type:               v1alpha1.MaintenanceConditionComplete,
			Status:             metav1.ConditionTrue,
			Reason:             "Relocated",
			Message:            "every claimed pool reports activation away from the node and no Volume of the node reports attachments",
			ObservedGeneration: cr.Generation,
		})
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: nodeMaintenanceRequeue}, nil
}

// observeTargets refreshes the per-pool sub-states on desired from
// each pool's spec and status plus its Volume (the observePool
// witnesses) and reports the pools parked in a handoff gap the live
// Rebalance initiator cannot arm, and whether every target is Done.
// The force path (issue #630) passes rebalance=false: takeover
// reaches the target regardless of current consumer status, so gap
// parking has no place there.
func (r *NodeMaintenanceReconciler) observeTargets(ctx context.Context, cr, desired *v1alpha1.KubuSanNodeMaintenance, rebalance bool) ([]string, bool, error) {
	var gapPools []string
	allDone := true
	for i := range desired.Status.Targets {
		target := &desired.Status.Targets[i]
		state, activeOn, gap, err := r.observePool(ctx, cr.Spec.NodeName, cr.Spec.TargetNode, target.Pool, rebalance)
		if err != nil {
			return nil, false, err
		}
		target.State = state
		target.ActiveOnNode = activeOn
		if gap {
			gapPools = append(gapPools, target.Pool)
		}
		allDone = allDone && state == v1alpha1.MaintenanceTargetDone
	}
	return gapPools, allDone, nil
}

// forceRelocate drives the fenced-node force path (issue #630): the
// honest WaitingLeaseExpiry wait for the dead owner's sanlock lease
// to expire BY TIMEOUT, then arming the issue #65 force-activate
// takeover toward the target node, then observing the takeover land
// the same way the live path observes relocation.
//
// The honesty contract of docs/14 invariant 2 ("No lease violence")
// is what lives here:
//
//   - The lease is never touched.  No lvmlockctl --kill/--release,
//     no handshake imitation: the controller only DEFERS arming until
//     the documented expiry window has passed (leaseExpiryWindow,
//     derived from lvm2's own takeover bound), and what it arms is
//     the existing node-side takeover, which still lets sanlock
//     itself decide via lock-start if the lease somehow lives longer.
//     status.leaseExpiresAt documents the decision point; it is
//     measured from this controller's first observation, which
//     postdates the fencing, so it is conservative - arming later
//     than the true expiry costs time, arming earlier could cost
//     data.
//   - The Draining in-use guard is skipped ON PURPOSE: its report is
//     unresolvable on a fenced node (the node cannot unmount what
//     died with it, its kubelet cannot unstage, and its stale attach
//     entries are the issue #44 sweep's work on the surviving
//     nodes), so holding Blocked there would fake a human step that
//     cannot happen.  Validation refused this path while the kubelet
//     heartbeat was still fresh (invariant 1), which is the
//     evidence-based half of the same contract.
//   - The takeover establishes when a workload stages on the target
//     (reconcileThinAttaching runs forcedClaimNodes); the cluster
//     side cannot fabricate that attach, so after arming, the CR
//     waits observably - pools leaving the fenced node, per-pool
//     Done events, terminal Done - exactly like the live path.
func (r *NodeMaintenanceReconciler) forceRelocate(ctx context.Context, cr, desired *v1alpha1.KubuSanNodeMaintenance) (ctrl.Result, error) {
	now := r.now()
	logger := log.FromContext(ctx)

	// The blocker report of this path is structurally unresolvable
	// (see above); the phase and the WaitingLeaseExpiry condition
	// carry the truth instead.
	desired.Status.Blockers = nil

	_, allDone, err := r.observeTargets(ctx, cr, desired, false)
	if err != nil {
		return ctrl.Result{}, err
	}

	if allDone {
		desired.Status.Phase = v1alpha1.MaintenancePhaseDone
		reason, message := "ForcedTakeoverComplete", "every claimed pool reports activation away from fenced node "+cr.Spec.NodeName
		if w := meta.FindStatusCondition(cr.Status.Conditions, v1alpha1.MaintenanceConditionWaitingLeaseExpiry); w != nil && w.Status == metav1.ConditionTrue {
			// The pools left while the CR was still waiting (the
			// takeover landed on a first arm, or the pools went away
			// on their own): retire the wait honestly.
			meta.SetStatusCondition(&desired.Status.Conditions, metav1.Condition{
				Type:               v1alpha1.MaintenanceConditionWaitingLeaseExpiry,
				Status:             metav1.ConditionFalse,
				Reason:             "LeaseWaitResolved",
				Message:            "every claimed pool left the fenced node before the takeover was armed",
				ObservedGeneration: cr.Generation,
			})
		}
		meta.SetStatusCondition(&desired.Status.Conditions, metav1.Condition{
			Type:               v1alpha1.MaintenanceConditionComplete,
			Status:             metav1.ConditionTrue,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: cr.Generation,
		})
		return ctrl.Result{}, nil
	}

	// Anchor the lease window exactly once, on the first pass that
	// finds a claimed pool still active on the fenced node: the
	// documented expiry then never moves, and a path that had nothing
	// to wait for carries no lease timestamp at all.
	if desired.Status.LeaseExpiresAt == nil {
		expiry := metav1.NewTime(now.Add(leaseExpiryWindow))
		desired.Status.LeaseExpiresAt = &expiry
	}
	expiry := desired.Status.LeaseExpiresAt.Time

	if now.Before(expiry) {
		desired.Status.Phase = v1alpha1.MaintenancePhaseWaitingLeaseExpiry
		firstObserved := expiry.Add(-leaseExpiryWindow)
		meta.SetStatusCondition(&desired.Status.Conditions, metav1.Condition{
			Type:   v1alpha1.MaintenanceConditionWaitingLeaseExpiry,
			Status: metav1.ConditionTrue,
			Reason: v1alpha1.MaintenanceReasonLeaseExpiryPending,
			Message: fmt.Sprintf(
				"node %q is fenced (operator assertion, heartbeat-refused at validation) and pools still report activation there; the sanlock lease timeout is the only release path for a dead owner's activation (docs/14 invariant 2 - no lease violence). The forced takeover is armed no earlier than %s: %s window from first observation %s; the fencing itself precedes that observation, so the true lease expiry is at or before the armed time",
				cr.Spec.NodeName, expiry.UTC().Format(time.RFC3339), leaseExpiryWindow, firstObserved.UTC().Format(time.RFC3339)),
			ObservedGeneration: cr.Generation,
		})
		return ctrl.Result{RequeueAfter: expiry.Sub(now)}, nil
	}

	// The lease window has passed: arm the takeover.  Writing the
	// annotation only when the value differs keeps this idempotent;
	// re-asserting while the node side consumes it is the docs/1
	// runbook's own semantics (annotating the SAME node re-arms a
	// fresh takeover) and level-triggers a crash between establishing
	// activation and consuming the annotation.
	for i := range desired.Status.Targets {
		t := &desired.Status.Targets[i]
		if t.State == v1alpha1.MaintenanceTargetDone {
			continue // this pool has left the fenced node; its one-shot command stays consumed
		}
		var vol v1alpha1.Volume
		err := r.Get(ctx, types.NamespacedName{Name: t.Pool, Namespace: config.Namespace}, &vol)
		if apierrors.IsNotFound(err) {
			continue // the pool is going away; observePool reports Done next pass
		}
		if err != nil {
			return ctrl.Result{}, err
		}
		if vol.GetAnnotations()[config.ForceActivateAnnotation] == cr.Spec.TargetNode {
			continue // already armed (or establishing on the target right now)
		}
		if vol.Annotations == nil {
			vol.Annotations = map[string]string{}
		}
		vol.Annotations[config.ForceActivateAnnotation] = cr.Spec.TargetNode
		if err := r.Update(ctx, &vol); err != nil {
			if apierrors.IsConflict(err) {
				// A node manager staged/consumed concurrently; the
				// bounded pass re-asserts against fresh state.
				return ctrl.Result{RequeueAfter: nodeMaintenanceRequeue}, nil
			}
			return ctrl.Result{}, err
		}
		logger.Info("fenced-node forced takeover armed: the force-activate annotation names the target node",
			"pool", t.Pool, "fencedNode", cr.Spec.NodeName, "targetNode", cr.Spec.TargetNode)
	}

	desired.Status.Phase = v1alpha1.MaintenancePhaseRelocating
	meta.SetStatusCondition(&desired.Status.Conditions, metav1.Condition{
		Type:   v1alpha1.MaintenanceConditionWaitingLeaseExpiry,
		Status: metav1.ConditionFalse,
		Reason: v1alpha1.MaintenanceReasonForcedTakeoverArmed,
		Message: fmt.Sprintf(
			"lease window elapsed at %s; the force-activate takeover toward node %q is armed on the pools still owned by fenced node %q (issue #65 one-shot command, consumed when the takeover establishes): activation lands when a workload of the pool stages on %q; the node-side takeover still lets sanlock itself expire the lease before lock-start succeeds - the driver sequenced around the wait, never through it",
			expiry.UTC().Format(time.RFC3339), cr.Spec.TargetNode, cr.Spec.NodeName, cr.Spec.TargetNode),
		ObservedGeneration: cr.Generation,
	})
	return ctrl.Result{RequeueAfter: nodeMaintenanceRequeue}, nil
}

// nodeHeartbeatFresh reports whether the Node still carries evidence
// of life the control plane vouches for: Ready=True with a
// lastHeartbeatTime no older than fencedHeartbeatFresh.  An absent
// Ready condition, False/Unknown, or a stale heartbeat all mean "no
// evidence of life", which is what assumptions.nodeFenced asserts -
// the node-lifecycle controller flips Ready to Unknown within about
// 40 s of kubelet silence, so the stale case only covers the brief
// window where TSP updates lag.
func nodeHeartbeatFresh(node *corev1.Node, now time.Time) bool {
	cond := nodeReadyCondition(node)
	return cond != nil && cond.Status == corev1.ConditionTrue &&
		!cond.LastHeartbeatTime.Time.Before(now.Add(-fencedHeartbeatFresh))
}

// nodeHeartbeatTime returns the Ready heartbeat time for messages
// (zero time when there is none).
func nodeHeartbeatTime(node *corev1.Node) time.Time {
	if cond := nodeReadyCondition(node); cond != nil {
		return cond.LastHeartbeatTime.Time
	}
	return time.Time{}
}

func nodeReadyCondition(node *corev1.Node) *corev1.NodeCondition {
	for i := range node.Status.Conditions {
		if node.Status.Conditions[i].Type == corev1.NodeReady {
			return &node.Status.Conditions[i]
		}
	}
	return nil
}

// observePool computes one target's sub-state from the pool's spec
// and status plus its Volume (a thin pool is named after its volume).
// The returned gap is the one move the issue #629 initiator cannot
// make for itself: the pool is still active on the source with no
// local mount left, remote consumers exist, and the chosen target is
// not among them - arming it would mean fabricating an attach entry.
// When the target IS attached there is no gap: initiateRelocation has
// already moved it to the head of the claim queue and the node-side
// election lands the handoff there (the wait is observable, not a
// park).  Evacuate has no gap either: its destination is wherever the
// workloads re-attach, which is exactly what the election follows.
func (r *NodeMaintenanceReconciler) observePool(ctx context.Context, nodeName, targetNode, poolName string, rebalance bool) (v1alpha1.MaintenanceTargetState, string, bool, error) {
	var pool v1alpha1.ThinPoolLv
	err := r.Get(ctx, types.NamespacedName{Name: poolName, Namespace: config.Namespace}, &pool)
	if apierrors.IsNotFound(err) {
		// The pool is gone from the cluster: no activation can remain
		// anywhere, let alone on the node under maintenance.
		return v1alpha1.MaintenanceTargetDone, "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}

	activeOn := pool.Status.ActiveOnNode
	if activeOn == "" {
		// Not yet reported: the claim is the best available witness;
		// "" means the node side plans no activation anywhere.
		activeOn = pool.Spec.ActiveOnNode
	}
	if activeOn != nodeName {
		return v1alpha1.MaintenanceTargetDone, activeOn, false, nil
	}

	// Activation is still on the node.  A local mount keeps it pinned
	// (and is a Draining blocker anyway); with remote consumers only,
	// the node-side election moves the claim when attach changes -
	// and since issue #629 the maintenance CR itself can make that
	// change by ordering the queue for the target (initiate-
	// Relocation).  The gap remains exactly where the initiator's arm
	// cannot reach: remote consumers exist, but the chosen target is
	// not one of them.
	var vol v1alpha1.Volume
	err = r.Get(ctx, types.NamespacedName{Name: poolName, Namespace: config.Namespace}, &vol)
	switch {
	case apierrors.IsNotFound(err):
		return v1alpha1.MaintenanceTargetHandoff, activeOn, false, nil
	case err != nil:
		return "", "", false, err
	}
	attach := append([]string{}, vol.Status.AttachedToNodes...)
	attach = append(attach, vol.Spec.AttachToNodes...)
	if slices.Contains(attach, nodeName) {
		return v1alpha1.MaintenanceTargetLocalDrain, activeOn, false, nil
	}
	gap := rebalance && len(attach) > 0 && !slices.Contains(attach, targetNode)
	return v1alpha1.MaintenanceTargetHandoff, activeOn, gap, nil
}

// maintenanceBlockedMessage renders the Blocked condition message:
// count, up to maintenanceMaxNamed blockers with their nodes, and the
// pointer to what actually clears the block (the uninstall guard's
// rendering, docs/14 re-read for the maintenance use case).
func maintenanceBlockedMessage(blockers []inUseObject) string {
	named := blockers
	suffix := ""
	if len(named) > maintenanceMaxNamed {
		suffix = fmt.Sprintf("; +%d more", len(named)-maintenanceMaxNamed)
		named = named[:maintenanceMaxNamed]
	}
	described := make([]string, 0, len(named))
	for _, b := range named {
		described = append(described, fmt.Sprintf("%s %s (nodes: %s)", b.kind, b.name, strings.Join(b.nodes, ",")))
	}
	return fmt.Sprintf("%d object(s) still in use on the node under maintenance: %s%s; "+
		"the CR resumes automatically when the attachments are gone - drain or delete the "+
		"workloads (or set evictionPolicy: Evict to let the driver ask via the Eviction API)",
		len(blockers), strings.Join(described, "; "), suffix)
}

// recordTransitions fires exactly the events the condition edges
// describe (issue #484 discipline: verdicts ride transitions, never
// the reconcile loop).
func (r *NodeMaintenanceReconciler) recordTransitions(cr, desired *v1alpha1.KubuSanNodeMaintenance) {
	if r.Recorder == nil {
		return
	}
	before, after := cr.Status.Conditions, desired.Status.Conditions

	// Terminal validation verdict: one Warning, named by the design.
	prevFailed := meta.FindStatusCondition(before, v1alpha1.MaintenanceConditionFailed)
	failed := meta.FindStatusCondition(after, v1alpha1.MaintenanceConditionFailed)
	if (prevFailed == nil || prevFailed.Status != metav1.ConditionTrue) &&
		failed != nil && failed.Status == metav1.ConditionTrue {
		r.Recorder.Eventf(cr, corev1.EventTypeWarning, v1alpha1.EventReasonMaintenanceValidationFailed, "%s: %s", failed.Reason, failed.Message)
	}

	prevBlocked := meta.FindStatusCondition(before, v1alpha1.MaintenanceConditionBlocked)
	blocked := meta.FindStatusCondition(after, v1alpha1.MaintenanceConditionBlocked)
	switch {
	case blocked != nil && blocked.Status == metav1.ConditionTrue && isMaintenanceBlockedTransition(prevBlocked, blocked):
		r.Recorder.Eventf(cr, corev1.EventTypeWarning, maintenanceBlockEventReason(blocked.Reason), "%s", blocked.Message)
	case prevBlocked != nil && prevBlocked.Status == metav1.ConditionTrue &&
		blocked != nil && blocked.Status != metav1.ConditionTrue:
		r.Recorder.Eventf(cr, corev1.EventTypeNormal, v1alpha1.EventReasonMaintenanceResumed, "the maintenance block lifted: %s", blocked.Message)
	}

	// The fenced-node force path's two edges (issue #630).
	recordLeaseEdges(r.Recorder, cr, before, after)

	// Per-pool relocation, exactly once per pool reaching Done.
	for i := range desired.Status.Targets {
		t := &desired.Status.Targets[i]
		if t.State != v1alpha1.MaintenanceTargetDone {
			continue
		}
		prev := cr.Status.Targets
		oldState := v1alpha1.MaintenanceTargetState("")
		for j := range prev {
			if prev[j].Pool == t.Pool {
				oldState = prev[j].State
			}
		}
		if oldState != v1alpha1.MaintenanceTargetDone {
			r.Recorder.Eventf(cr, corev1.EventTypeNormal, v1alpha1.EventReasonMaintenancePoolRelocated,
				"pool %s left node %s (now active on %s)", t.Pool, cr.Spec.NodeName, orDeactivated(t.ActiveOnNode))
		}
	}

	prevComplete := meta.FindStatusCondition(before, v1alpha1.MaintenanceConditionComplete)
	complete := meta.FindStatusCondition(after, v1alpha1.MaintenanceConditionComplete)
	if (prevComplete == nil || prevComplete.Status != metav1.ConditionTrue) &&
		complete != nil && complete.Status == metav1.ConditionTrue {
		r.Recorder.Eventf(cr, corev1.EventTypeNormal, v1alpha1.EventReasonMaintenanceComplete,
			"node maintenance complete: node %s is clear", cr.Spec.NodeName)
	}
}

// recordLeaseEdges fires the fenced-node force path's two events
// (issue #630): entering the honest lease wait (Warning - the wait is
// the dangerous-node's safety net working) and arming the takeover
// out of it (Warning - from here on, the fencing assertion is all
// that stands between the takeover and on-storage corruption).  The
// armed edge requires the ForcedTakeoverArmed reason so a wait
// resolved by the pools leaving (LeaseWaitResolved) does not claim an
// arming that never happened.
func recordLeaseEdges(rec record.EventRecorder, cr *v1alpha1.KubuSanNodeMaintenance, before, after []metav1.Condition) {
	prevWait := meta.FindStatusCondition(before, v1alpha1.MaintenanceConditionWaitingLeaseExpiry)
	wait := meta.FindStatusCondition(after, v1alpha1.MaintenanceConditionWaitingLeaseExpiry)
	switch {
	case (prevWait == nil || prevWait.Status != metav1.ConditionTrue) &&
		wait != nil && wait.Status == metav1.ConditionTrue:
		rec.Eventf(cr, corev1.EventTypeWarning, v1alpha1.EventReasonMaintenanceLeaseExpiryWait,
			"%s: %s", wait.Reason, wait.Message)
	case prevWait != nil && prevWait.Status == metav1.ConditionTrue &&
		wait != nil && wait.Status != metav1.ConditionTrue &&
		wait.Reason == v1alpha1.MaintenanceReasonForcedTakeoverArmed:
		rec.Eventf(cr, corev1.EventTypeWarning, v1alpha1.EventReasonMaintenanceForcedTakeoverArmed,
			"%s: %s", wait.Reason, wait.Message)
	}
}

// isMaintenanceBlockedTransition is the uninstall guard's once-per-
// blocker-set edge rule: newly blocked, a changed reason, or a
// changed message re-fires; an identical hold stays silent.
func isMaintenanceBlockedTransition(prev, now *metav1.Condition) bool {
	return prev == nil || prev.Status != metav1.ConditionTrue || prev.Reason != now.Reason || prev.Message != now.Message
}

func maintenanceBlockEventReason(reason string) string {
	switch reason {
	case v1alpha1.MaintenanceReasonDisruptionBudget:
		return v1alpha1.EventReasonMaintenanceBlockedByDisruptionBudget
	case v1alpha1.MaintenanceReasonRelocationHandoffGaps:
		return v1alpha1.EventReasonMaintenanceRelocationBlocked
	default:
		return v1alpha1.EventReasonMaintenanceBlockedVolumesInUse
	}
}

func orDeactivated(node string) string {
	if node == "" {
		return "deactivated"
	}
	return node
}

// writeStatus writes the computed status through server-side apply
// under the controller's field owner - the same layout as the
// uninstall guard, with the existing conditions preserved into the
// apply so unrelated conditions stay valid.
func (r *NodeMaintenanceReconciler) writeStatus(ctx context.Context, cr, desired *v1alpha1.KubuSanNodeMaintenance) error {
	if equality.Semantic.DeepEqual(cr.Status, desired.Status) {
		return nil
	}
	apply := &v1alpha1.KubuSanNodeMaintenance{}
	apply.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("KubuSanNodeMaintenance"))
	apply.Name = cr.Name
	apply.Namespace = cr.Namespace
	apply.Status = desired.Status
	if err := r.Status().Patch(ctx, apply, client.Apply,
		client.FieldOwner(nodeMaintenanceFieldOwner), client.ForceOwnership); err != nil {
		return client.IgnoreNotFound(err)
	}
	return nil
}
