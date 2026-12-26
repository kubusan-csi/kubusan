// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/conditions"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/common/blobs"
	"kubusan.io/kubusan/internal/manager/common/util"
)

type SnapshotReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// Recorder hosts the Warning events of the stranded-CR reclaim (issue
	// #93) on the reclaimed Snapshot CR.  When it is nil the events are
	// skipped and the reclaim still runs.
	Recorder record.EventRecorder

	// VSReader reads the external VolumeSnapshot / VolumeSnapshotContent
	// behind the CR's binding (issue #92).  Those objects live outside
	// the driver namespace (and the content is cluster-scoped), so this
	// must not be the namespaced client, and it reads straight from the
	// API server because the manager's cache is restricted to the driver
	// namespace.  When nil the external check is skipped (uncertainty
	// means keep).
	VSReader client.Reader
}

func SetUpSnapshotReconciler(mgr ctrl.Manager) error {
	r := &SnapshotReconciler{
		Client:   client.NewNamespacedClient(mgr.GetClient(), config.Namespace),
		Scheme:   mgr.GetScheme(),
		Recorder: mgr.GetEventRecorderFor("kubusan-snapshot-cluster"),
		VSReader: mgr.GetAPIReader(),
	}

	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: config.MaxConcurrentReconciles}).
		For(&v1alpha1.Snapshot{}).
		Owns(&v1alpha1.ThinPoolLv{}, builder.MatchEveryOwner). // for ThinBlobManager
		// Issue #93: a parked create (waiting for the source Volume) must
		// notice the source going away.  Without this watch only the CR's own
		// error-retries could wake it, and a silently parked CR never
		// re-evaluates reality at all.
		Watches(&v1alpha1.Volume{}, handler.EnqueueRequestsFromMapFunc(r.mapVolumeToSnapshots)).
		Complete(r)
}

// mapVolumeToSnapshots enqueues the Snapshot CRs whose spec.sourceVolume is
// the Volume that triggered the event.
func (r *SnapshotReconciler) mapVolumeToSnapshots(ctx context.Context, obj client.Object) []reconcile.Request {
	snapshotList := &v1alpha1.SnapshotList{}
	if err := r.List(ctx, snapshotList); err != nil {
		// The event is dropped; the bounded WatchPending requeue in Reconcile
		// guarantees the snapshots are re-examined anyway.
		log.FromContext(ctx).Error(err, "could not list Snapshots for Volume event")
		return nil
	}

	var requests []reconcile.Request
	for i := range snapshotList.Items {
		if snapshotList.Items[i].Spec.SourceVolume == obj.GetName() {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      snapshotList.Items[i].Name,
					Namespace: config.Namespace,
				},
			})
		}
	}
	return requests
}

// +kubebuilder:rbac:groups=kubusan.io,resources=snapshots,verbs=get;list;watch;create;update;patch;delete,namespace=kubusan-system
// +kubebuilder:rbac:groups=kubusan.io,resources=snapshots/status,verbs=get;update;patch,namespace=kubusan-system
// +kubebuilder:rbac:groups=kubusan.io,resources=snapshots/finalizers,verbs=update,namespace=kubusan-system

func (r *SnapshotReconciler) reconcileDeleting(ctx context.Context, blobMgr blobs.BlobManager, snapshot *v1alpha1.Snapshot) error {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	// This snapshot is gone as far as the cluster is
	// concerned, so it must not leave a freeze request naming itself on
	// the source volume.  The node watchdogs thaw their mounts at the
	// deadline whatever happens, but the request record itself would
	// outlive its owner and every later create on that volume would
	// start by cleaning up this ghost.  Best effort: a failure here
	// must not block teardown - the deadline stays the node-side
	// backstop, and the next create clears the expired record.
	r.releaseFreezeOfDeletingSnapshot(ctx, snapshot)

	// The create is over; if no live snapshot keeps this source volume's
	// freeze backoff in play, evict it (see evictQuiesceBackoffIfLast).
	// Runs before RemoveBlob so a blob removal that parks on "waiting
	// for blob removal" still starts from an evicted gate.
	r.evictQuiesceBackoffIfLast(ctx, snapshot)

	if err := blobMgr.RemoveBlob(ctx, snapshot.Name, snapshot); err != nil {
		return err
	}

	log.Info("RemoveBlob succeeded")

	if controllerutil.RemoveFinalizer(snapshot, config.Finalizer) {
		if err := r.Update(ctx, snapshot); err != nil {
			return err
		}
	}
	return nil
}

func (r *SnapshotReconciler) reconcileNotDeleting(ctx context.Context, blobMgr blobs.BlobManager, snapshot *v1alpha1.Snapshot) error {
	// add finalizer

	if controllerutil.AddFinalizer(snapshot, config.Finalizer) {
		if err := r.Update(ctx, snapshot); err != nil {
			return err
		}
	}

	// create LVM LV if necessary

	if !meta.IsStatusConditionTrue(snapshot.Status.Conditions, v1alpha1.SnapshotConditionAvailable) {
		log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

		// Issue #92 (second half): the external side can abandon this
		// create before it ever binds a handle.  CSI CreateSnapshot waits
		// for Available and returns DeadlineExceeded when the create is
		// stuck (e.g. the pool-full livelock above); the external
		// snapshotter then keeps no snapshot handle, and if the
		// VolumeSnapshot is deleted it never calls DeleteSnapshot - so
		// nothing would ever delete this CR, and its half-created
		// snapshot LV would keep pinning the source volume's thin pool.
		// When the external object behind the binding is provably gone,
		// this CR can never be handed out: reclaim it exactly like the
		// #93 stranded creates.  Bound (Available) snapshots are never
		// touched from here.
		if abandoned, err := r.externalCreateAbandoned(ctx, snapshot); err != nil {
			return err
		} else if abandoned {
			return r.reclaimStrandedSnapshot(ctx, snapshot,
				"its external VolumeSnapshot/content is gone while the create never became available")
		}

		// Ensure the source volume is available.
		volume := &v1alpha1.Volume{}
		if err := r.Get(ctx, types.NamespacedName{Name: snapshot.Spec.SourceVolume, Namespace: config.Namespace}, volume); err != nil {
			if errors.IsNotFound(err) {
				// The source is gone for good: no future pass can ever
				// consult its freeze backoff, so evict it here rather
				// than let it outlive the volume.
				quiesceBackoffs.Delete(snapshot.Spec.SourceVolume)
				// Issue #93: the source is gone for good (Volume CR names are
				// never reused), so this create can never succeed.
				return r.reclaimStrandedSnapshot(ctx, snapshot, "its source Volume is gone")
			}
			return err
		}
		if volume.DeletionTimestamp != nil {
			// Issue #93: the source is vanishing.  Retrying forever here used
			// to strand the CR: it pins its (possibly half-created) snapshot
			// thin LV in the source's ThinPoolLv, which is exactly what keeps
			// the origin LV - and with it the deletion of the Volume CR and
			// the reclaim of its Released PV - from ever completing.
			return r.reclaimStrandedSnapshot(ctx, snapshot, "its source Volume is being deleted")
		}
		if !meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionAvailable) {
			return util.NewWatchPending("waiting for volume to become available")
		}

		// Quiesce (issue #97): hold the source file system frozen on every
		// mounting node across the thin snapshot capture.  The request
		// lives on the Volume status; the node agents confirm, and they
		// auto-thaw at the deadline whatever happens to us.
		quiescing := snapshot.Spec.Quiesce && volume.Spec.Type.Filesystem != nil

		// captureWindow is the request the capture runs under; the
		// completion recheck (issue #310) re-reads it before any Available
		// announcement.  It stays nil on the never-mounted fast path,
		// which installs no request and therefore has no window to verify.
		var captureWindow *v1alpha1.VolumeFreeze

		if quiescing {
			ready, err := r.reconcileQuiesce(ctx, blobMgr, snapshot, volume)
			if err != nil {
				return err
			}
			if !ready {
				return util.NewWatchPending("waiting for the source volume freeze")
			}
			captureWindow = volume.Status.Freeze
		}

		err := blobMgr.SnapshotBlob(ctx, snapshot.Name, snapshot.Spec.Binding, snapshot.Spec.SourceVolume, snapshot)
		if err != nil {
			// Keep the freeze request exactly as it is on the failure
			// path: while it has not expired the file systems stay frozen
			// and a retry completes under the same quiesced window; once
			// it has expired, the next pass aborts it (nodes thaw at the
			// deadline regardless) and a fresh attempt re-freezes.
			return err
		}

		log.Info("SnapshotBlob succeeded")

		if captureWindow != nil {
			// Issue #310: the window was checked BEFORE the capture was
			// ordered and the capture is asynchronous - by the time
			// SnapshotBlob can report success it may have outlived the
			// window.  Nothing may announce this capture as Available
			// before the window's state at completion has been re-verified
			// against the API server; a completion that arrives outside
			// its window goes into the same withdraw path an expired
			// window takes.
			if err := r.verifyCaptureWindowAtCompletion(ctx, blobMgr, snapshot, volume, captureWindow); err != nil {
				return err
			}
		}

		condition := metav1.Condition{
			Type:    v1alpha1.SnapshotConditionAvailable,
			Status:  metav1.ConditionTrue,
			Reason:  "Created",
			Message: "lvm logical snapshot created",
		}
		meta.SetStatusCondition(&snapshot.Status.Conditions, condition)

		sizeBytes, err := blobMgr.GetSize(ctx, snapshot.Name)
		if err != nil {
			return err
		}
		snapshot.Status.SizeBytes = sizeBytes

		if err := r.statusUpdate(ctx, snapshot); err != nil {
			return err
		}

		if quiescing {
			// The snapshot provably exists on storage: release the freeze
			// so the nodes unfreeze.  This must never fail the create -
			// the snapshot is Available - and even a failed release cannot
			// strand a frozen file system because of the node deadline.
			r.releaseQuiesce(ctx, snapshot, volume)
		}
	}

	return nil
}

// Quiesce (issue #97) freezes the source file system on every node that
// mounts it around the thin snapshot capture.  The request is a bounded,
// self-describing record on Volume.status.freeze: the controller installs
// it, the node agents stamp per-node confirmations, and every node MUST
// thaw on its own once the deadline passes - so a controller that dies
// anywhere can never leave a mounted file system frozen beyond that
// deadline.  Nothing here blocks: each pass either advances the machine
// or parks with a requeue guaranteed to wake at the deadline.
var (
	// freezeRequestWindow is how long nodes may keep a freeze request:
	// auto-thaw deadline = RequestedAt + window.
	freezeRequestWindow = 30 * time.Second

	// freezeNow is the clock; tests replace it.
	freezeNow = time.Now

	// freezeBackoffStart/freezeBackoffCap bound how quickly a freeze
	// request that keeps FAILING may be re-issued.  While a CSI
	// CreateSnapshot call is alive, external-snapshotter retries it
	// every second, and each pass used to install a fresh request,
	// re-run the doomed freeze and fire its event pair at that rate
	// (PR #98 live validation: one KubusanFreezeRequested per second
	// across the 5-minute call).  The ladder doubles per consecutive
	// failure from 10 s to a 60 s cap and resets on success.
	freezeBackoffStart = 10 * time.Second
	freezeBackoffCap   = 60 * time.Second
)

// freezeBackoff is the per-volume rate limit on freeze-request (re-)
// issuance: attempts counts consecutive failed requests (a successful
// quiesced capture resets it) and notBefore is the earliest moment the
// next request may be installed.
type freezeBackoff struct {
	attempts  int
	notBefore time.Time
}

// quiesceBackoffs tracks freezeBackoff per volume name.  Entries are
// tiny and self-expiring by timestamp; a capture that provably landed
// clears them (releaseQuiesce - reaching AllFrozen alone does NOT),
// and so does the volume's disappearance: Volume
// CR names are never reused, so a reconcile that finds a source Volume
// gone evicts its gate (reconcileNotDeleting), and so does the last
// snapshot referencing a volume when it enters deletion
// (reconcileDeleting), since nobody will ever consult the entry again.
// For a volume that still exists an armed gate must keep surviving CSI
// retries and reconciles - that is its whole purpose.
var quiesceBackoffs sync.Map // volume name -> freezeBackoff

// freezeBackoffDelay is the 10 s exponential, 60 s capped ladder for
// the n-th consecutive failed freeze request (n >= 1).
func freezeBackoffDelay(n int) time.Duration {
	d := freezeBackoffStart
	for i := 1; i < n && d < freezeBackoffCap; i++ {
		d *= 2
	}
	if d > freezeBackoffCap {
		return freezeBackoffCap
	}
	return d
}

// noteFreezeFailure records one failed freeze request for the volume
// and returns the pause before the next one may be installed.
func noteFreezeFailure(volumeName string, now time.Time) time.Duration {
	raw, _ := quiesceBackoffs.Load(volumeName)
	b, _ := raw.(freezeBackoff)
	b.attempts++
	b.notBefore = now.Add(freezeBackoffDelay(b.attempts))
	quiesceBackoffs.Store(volumeName, b)
	return b.notBefore.Sub(now)
}

// ResetQuiesceBackoff drops the recorded failure backoff of a volume.
// Tests isolate cases with it; production clears gates on a successful
// capture or when the volume is gone (see quiesceBackoffs), and every
// other gate expires by itself.
func ResetQuiesceBackoff(volumeName string) { quiesceBackoffs.Delete(volumeName) }

// evictQuiesceBackoffIfLast forgets the freeze-failure backoff of a
// deleting snapshot's source volume once no OTHER live snapshot still
// references it: with the last reference going, nobody will ever consult
// the gate again, and Volume CR names are never reused, so the entry
// would leak for the process lifetime.  Snapshots that are themselves
// being deleted do not count (their freeze attempts are over, and each
// of them runs this same eviction).  Uncertainty means keep: a failed
// List just skips, and the next deleting pass retries.  A snapshot
// created concurrently with the last deletion may miss the armed gate
// and get one extra freeze attempt - a failure there simply re-arms it.
func (r *SnapshotReconciler) evictQuiesceBackoffIfLast(ctx context.Context, snapshot *v1alpha1.Snapshot) {
	if _, armed := quiesceBackoffs.Load(snapshot.Spec.SourceVolume); !armed {
		return // nothing tracked for this volume: no List, nothing to forget
	}

	snapshotList := &v1alpha1.SnapshotList{}
	if err := r.List(ctx, snapshotList); err != nil {
		log.FromContext(ctx).Error(err, "quiesce: could not list Snapshots to evict the source volume's freeze backoff; keeping it")
		return
	}
	for i := range snapshotList.Items {
		if snapshotList.Items[i].Spec.SourceVolume == snapshot.Spec.SourceVolume &&
			snapshotList.Items[i].DeletionTimestamp == nil {
			return // a live create on the same volume still owns the gate
		}
	}
	quiesceBackoffs.Delete(snapshot.Spec.SourceVolume)
}

// abandonedQuiesceCaptures marks snapshots whose async capture was
// withdrawn when their freeze window was aborted, and whose ThinPoolLv
// teardown has not finished yet.  Like quiesceBackoffs this is process
// memory (lost on leader change; the residual is then the pre-fix
// status quo - a leaked entry a later window could collect - and the
// releaseQuiesce window check keeps even that from being announced as
// a frozen capture).
var abandonedQuiesceCaptures sync.Map // snapshot name -> struct{}

// removeAbandonedCapture drives the blob-level teardown of a capture
// whose window was aborted and returns nil once the order is fully
// withdrawn from the ThinPoolLv.  Any non-finished outcome keeps the
// marker set (under blobName) so every later pass retries before a new
// window opens.  A nil blobMgr (pure-decision unit tests) is a no-op
// success.
func (r *SnapshotReconciler) removeAbandonedCapture(ctx context.Context, blobMgr blobs.BlobManager, blobName string, owner client.Object) error {
	if blobMgr == nil {
		return nil
	}
	err := blobMgr.RemoveBlob(ctx, blobName, owner)
	if err == nil {
		abandonedQuiesceCaptures.Delete(blobName)
		return nil
	}
	abandonedQuiesceCaptures.Store(blobName, struct{}{})
	return err
}

// withdrawAbortedCapture is called by the aborting pass right after it
// cleared the request.  An earlier AllFrozen pass may have ordered the
// snapshot LV into the ThinPoolLv spec, and that creation is
// asynchronous: a pool at its threshold re-probes every 10 s, so the
// lvcreate - and with it the "capture" - can land at any point AFTER
// the nodes auto-thawed at the deadline.  Nothing on the cluster side
// timestamps the thin LV's creation (ThinLvStatus carries no time), so
// there is no trustworthy comparison of capture time against the
// window; what the controller CAN do is withdraw the order itself.
// Both outcomes of the race are tolerated by design: a node that has
// not started lvcreate never creates the LV, and one mid-lvcreate or
// already done creates it, reports it, and this teardown deletes it
// again - in neither case is a post-thaw capture handed out or
// announced.  A still-pending removal is fine:
// the marker makes later pass(es) finish it before any new freeze.
//
// Issue #310 (the open half): the durable close of this gap is a
// freeze-attempt UID plus per-attempt completion evidence reported by
// the executing node - a creation timestamp keyed to the attempt, so a
// completion could be proven (not merely inferred from the request's
// state) to belong to the frozen seconds.  Both halves live in schema'd
// status (VolumeFreeze, ThinLvStatus), so any such field is a CRD
// schema change; an annotation stamped only by the controller and
// matched by nobody on the node side would add writes without adding a
// guarantee.  It was therefore left out deliberately - the window's
// (requestedBy, requestedAt, deadline) triple is the attempt identity
// the cluster side can verify on its own (see sameFreezeWindow and
// verifyCaptureWindowAtCompletion).
func (r *SnapshotReconciler) withdrawAbortedCapture(ctx context.Context, blobMgr blobs.BlobManager, snapshot *v1alpha1.Snapshot) {
	err := r.removeAbandonedCapture(ctx, blobMgr, snapshot.Name, snapshot)
	if err == nil {
		return
	}
	if _, pending := err.(*util.WatchPending); pending {
		log.FromContext(ctx).Info("quiesce: the aborted window's snapshot LV is still being torn down; later passes finish it before re-freezing")
		return
	}
	log.FromContext(ctx).Error(err, "quiesce: could not withdraw the aborted window's snapshot LV; retrying before any new freeze")
}

// withdrawForeignAbortedCapture withdraws the capture a FOREIGN
// snapshot's aborted window may have ordered.  The teardown and
// the draining marker belong to the foreign snapshot: whoever clears
// its expired window must run them, because after the clear that
// snapshot's own passes no longer know the window ever existed.  A
// foreign Snapshot CR that is already gone still gets its LV ordered
// out (owner references to a deleted object are garbage-collected by
// k8s, so a name-only stand-in suffices for the removal).
func (r *SnapshotReconciler) withdrawForeignAbortedCapture(ctx context.Context, blobMgr blobs.BlobManager, foreignName string) {
	foreign := &v1alpha1.Snapshot{}
	err := r.Get(ctx, types.NamespacedName{Name: foreignName, Namespace: config.Namespace}, foreign)
	if err != nil && !errors.IsNotFound(err) {
		abandonedQuiesceCaptures.Store(foreignName, struct{}{})
		log.FromContext(ctx).Error(err, "quiesce: could not read the foreign snapshot whose expired window was cleared; its capture teardown is marked for retry", "foreignSnapshot", foreignName)
		return
	}
	if errors.IsNotFound(err) {
		foreign = &v1alpha1.Snapshot{ObjectMeta: metav1.ObjectMeta{Name: foreignName, Namespace: config.Namespace}}
	}
	r.withdrawAbortedCapture(ctx, blobMgr, foreign)
}

// abortFreezeWindow is the single abort path of every freeze window that
// ends without its capture being announced: the timeout, the node freeze
// failure and the dead foreign window (reconcileQuiesce), and the
// post-capture deadline recheck of issue #310.  It arms the volume's
// failure ladder, fires the one honest KubusanFreezeTimeout event on the
// source Volume, clears the request when clearRequest is set, and runs
// withdraw - the teardown of whatever the window may have ordered into
// the ThinPoolLv.  It always returns freezeErr: the create fails,
// external-snapshotter retries CreateSnapshot against a fresh window,
// and the ladder paces those retries.
func (r *SnapshotReconciler) abortFreezeWindow(
	ctx context.Context,
	log logr.Logger,
	volume *v1alpha1.Volume,
	freezeErr error,
	logMsg string,
	clearRequest bool,
	withdraw func(),
	keyvals ...any,
) error {
	log.Error(freezeErr, logMsg, append([]any{"retryAfter", noteFreezeFailure(volume.Name, freezeNow()).String()}, keyvals...)...)
	r.emitEvent(volume, corev1.EventTypeWarning, "KubusanFreezeTimeout", freezeErr.Error())
	if clearRequest {
		if err := r.clearFreeze(ctx, volume); err != nil {
			return err
		}
	}
	withdraw()
	return freezeErr
}

// sameFreezeWindow reports whether both describe the ONE freeze request.
// Its identity is the owner name plus the install timestamps: a fresh
// window for the same snapshot always carries a later requestedAt (a
// request is re-issued only after the old window was cleared, which
// happens at the earliest when it expires - a full window later - or
// after its capture completed), so the triple pins down exactly which
// attempt a capture ran under.
//
// Issue #310: a dedicated per-attempt UID would be the stronger
// identity, but VolumeFreeze is a schema'd status struct - a new field
// (and the durable per-attempt completion evidence of the executing
// node, e.g. a creation timestamp on ThinLvStatus) is a CRD schema
// change, and a free-floating annotation nobody on the node side keys
// would guarantee nothing.  It was therefore left out deliberately;
// see the note at withdrawAbortedCapture.
func sameFreezeWindow(a, b *v1alpha1.VolumeFreeze) bool {
	return a != nil && b != nil &&
		a.RequestedBy == b.RequestedBy &&
		a.RequestedAt.Equal(&b.RequestedAt) &&
		a.Deadline.Equal(&b.Deadline)
}

// verifyCaptureWindowAtCompletion is the post-capture deadline recheck
// (issue #310).  reconcileQuiesce checked the window BEFORE the capture
// was ordered, and the capture is asynchronous: by the time SnapshotBlob
// reports success, the deadline may have passed, a node may have stamped
// a late freeze error, or a foreign pass may have cleared the expired
// request mid-capture.  Nothing on the cluster side timestamps the thin
// LV's creation, so the capture itself can never prove it ran inside the
// frozen seconds; what the controller CAN verify is the state of the
// freeze request AT COMPLETION, and it verifies it here: the snapshot
// may be announced as Available only while the very window it was
// captured under is still open.  A window that ended during the capture
// means the capture MAY have landed after the nodes auto-thawed - the
// honest answer is then the same abort path an expired window takes,
// and a post-thaw capture is WITHDRAWN rather than handed out unproven.
// It returns nil only when the snapshot may proceed to Available.
func (r *SnapshotReconciler) verifyCaptureWindowAtCompletion(
	ctx context.Context,
	blobMgr blobs.BlobManager,
	snapshot *v1alpha1.Snapshot,
	volume *v1alpha1.Volume,
	captureWindow *v1alpha1.VolumeFreeze,
) error {
	log := log.FromContext(ctx).WithValues("snapshot", snapshot.Name, "volume", volume.Name)
	now := freezeNow()

	// Straight from the API server when one is wired: the manager's
	// cached client could deliver a pre-completion copy and miss the one
	// verdict that must not arrive stale - a late node freeze error.
	fresh := &v1alpha1.Volume{}
	reader := client.Reader(r)
	if r.VSReader != nil {
		reader = r.VSReader
	}
	if err := reader.Get(ctx, types.NamespacedName{Name: volume.Name, Namespace: config.Namespace}, fresh); err != nil {
		if errors.IsNotFound(err) {
			// The source is vanishing; the next pass runs the established
			// stranded-create reclaim, which tears the capture down with
			// it.  Fail the create honestly in the meantime.
			return fmt.Errorf("snapshot %s aborted: its source Volume vanished while the capture was running", snapshot.Name)
		}
		return err
	}

	freeze := fresh.Status.Freeze
	if sameFreezeWindow(freeze, captureWindow) && freeze.Active(now) {
		return nil
	}

	var why string
	switch {
	case freeze == nil:
		why = "its freeze request was cleared while the capture was running"
	case freeze.RequestedBy != snapshot.Name:
		why = fmt.Sprintf("a foreign freeze request (%s) replaced its window while the capture was running", freeze.RequestedBy)
	case freezeNodeErrors(freeze) != "":
		why = "node(s) failed to freeze the file system: " + freezeNodeErrors(freeze)
	case !sameFreezeWindow(freeze, captureWindow):
		why = fmt.Sprintf("a fresh freeze window (requested %s) replaced the window this capture ran under (requested %s)",
			freeze.RequestedAt.Time.Format(time.RFC3339), captureWindow.RequestedAt.Time.Format(time.RFC3339))
	default:
		why = fmt.Sprintf("its freeze window ended while the capture was running (deadline %s)", freeze.Deadline.Time.Format(time.RFC3339))
	}
	freezeErr := fmt.Errorf("snapshot %s aborted: %s;"+
		" the capture may have landed after the nodes auto-thawed, so it is withdrawn;"+
		" all nodes auto-thaw at that deadline, so the file systems are no longer guaranteed quiesced",
		snapshot.Name, why)
	// The same abort path an expired window takes - ladder, event,
	// withdrawal.  The request is cleared only when it is still the very
	// window this capture ran under; a foreign or fresh window is not
	// ours to clear.
	return r.abortFreezeWindow(ctx, log, fresh, freezeErr,
		"quiesce: CAPTURE COMPLETED OUTSIDE ITS FREEZE WINDOW, withdrawing it",
		sameFreezeWindow(freeze, captureWindow),
		func() { r.withdrawAbortedCapture(ctx, blobMgr, snapshot) })
}

// reconcileQuiesce drives the freeze request for this snapshot and
// reports whether the capture may proceed right now.  It returns
// WatchPending (possibly via RequeueAfter, which Reconcile honors) while
// waiting, and a plain error - after cleaning up and recording a
// KubusanFreezeTimeout event - when the request expired or a node
// failed: external-snapshotter then retries CreateSnapshot against the
// same Snapshot CR, which installs a fresh freeze request, so a slow but
// live data path eventually succeeds while a dead one eventually times
// out for the CSI call's context.
//
// blobMgr is needed to withdraw the async capture an aborted window may
// have ordered into the ThinPoolLv (see abandonQuiescedPendingCapture);
// unit tests that drive the pure decision may pass nil.
func (r *SnapshotReconciler) reconcileQuiesce(
	ctx context.Context,
	blobMgr blobs.BlobManager,
	snapshot *v1alpha1.Snapshot,
	volume *v1alpha1.Volume,
) (bool, error) {
	log := log.FromContext(ctx).WithValues("snapshot", snapshot.Name, "volume", volume.Name)
	now := freezeNow()
	freeze := volume.Status.Freeze

	if freeze != nil {
		expired := !now.Before(freeze.Deadline.Time)
		switch {
		case freeze.RequestedBy != snapshot.Name && expired:
			// A foreign request whose nodes must have thawed anyway.
			// Clearing it quietly (the old behavior) was NOT a no-op:
			// the foreign window may already have ordered its capture
			// into the ThinPoolLv, and nobody ever withdrew it - and
			// this create sails into a fresh freeze with no event, no
			// failure ladder and no pace.  A dead foreign window is a
			// freeze failure for this volume just like this snapshot's
			// own expired window (case expired below): run the same
			// abort path - event, backoff ladder, withdrawal of the
			// foreign capture with its draining marker.
			freezeErr := fmt.Errorf("snapshot %s aborted: the expired freeze request of snapshot %s (deadline %s) was cleared and all nodes auto-thaw at that deadline; the volume is backing off before a fresh window",
				snapshot.Name, freeze.RequestedBy, freeze.Deadline.Time.Format(time.RFC3339))
			return false, r.abortFreezeWindow(ctx, log, volume, freezeErr,
				"quiesce: FOREIGN FREEZE WINDOW EXPIRED, withdrawing its capture", true,
				func() { r.withdrawForeignAbortedCapture(ctx, blobMgr, freeze.RequestedBy) },
				"foreignSnapshot", freeze.RequestedBy)
		case freeze.RequestedBy != snapshot.Name:
			// Somebody else's live request owns the file systems: never
			// double-freeze; wait it out (its deadline is the bound).
			return false, util.NewWatchPendingAfter(
				fmt.Sprintf("waiting for freeze request of snapshot %s to end", freeze.RequestedBy),
				untilOr(freeze.Deadline.Time, now))
		case freezeNodeErrors(freeze) != "":
			freezeErr := fmt.Errorf("snapshot %s aborted: node(s) failed to freeze the file system: %s",
				snapshot.Name, freezeNodeErrors(freeze))
			return false, r.abortFreezeWindow(ctx, log, volume, freezeErr,
				"quiesce: FREEZE FAILED, thawing", true,
				func() { r.withdrawAbortedCapture(ctx, blobMgr, snapshot) })
		case expired:
			// Honest reason: with every node
			// confirmed this window died on the capture, not on the
			// freeze - say which.
			var pending []string
			for i := range freeze.Nodes {
				if freeze.Nodes[i].FrozenAt == nil {
					pending = append(pending, freeze.Nodes[i].Node)
				}
			}
			why := fmt.Sprintf("not every mounting node confirmed the freeze before its deadline (unconfirmed: %v)", pending)
			if len(pending) == 0 {
				why = "every mounting node confirmed the freeze, but the snapshot logical volume had not landed on storage before the deadline"
			}
			freezeErr := fmt.Errorf("snapshot %s aborted: %s (%s);"+
				" all nodes auto-thaw at that deadline, so the file systems are no longer guaranteed quiesced",
				snapshot.Name, why, freeze.Deadline.Time.Format(time.RFC3339))
			return false, r.abortFreezeWindow(ctx, log, volume, freezeErr,
				"quiesce: FREEZE TIMEOUT", true,
				func() { r.withdrawAbortedCapture(ctx, blobMgr, snapshot) })
		case freeze.AllFrozen():
			// Every mounting node has stopped writers on this volume's
			// file system and the deadline has not passed: capture now.
			// The failure ladder is NOT reset here:
			// reaching this branch only proves the nodes freeze again -
			// a capture that can never land (pool at its threshold)
			// hits it in every window and would permanently re-arm the
			// bottom rung, freezing the application ~30 s out of every
			// 40 s until the VolumeSnapshot goes away.  The reset
			// happens in releaseQuiesce, once the capture provably
			// exists.
			return true, nil
		default:
			var pending []string
			for i := range freeze.Nodes {
				if freeze.Nodes[i].FrozenAt == nil {
					pending = append(pending, freeze.Nodes[i].Node)
				}
			}
			log.Info("waiting for freeze confirmations", "pendingNodes", pending,
				"deadline", freeze.Deadline.Time.Format(time.RFC3339))
			return false, util.NewWatchPendingAfter("waiting for freeze confirmation", untilOr(freeze.Deadline.Time, now))
		}
	}

	// Fresh request.  An unattached volume has no mounted file system on
	// any node; nothing writes to it, so it is trivially consistent and
	// the capture may proceed without a freeze round-trip.
	nodes := freezeNodeList(volume)
	if len(nodes) == 0 {
		log.Info("quiesce requested for a volume attached to no node: the file system cannot be written, skipping freeze")
		return true, nil
	}

	// A freeze that keeps failing earns this volume a pause before the
	// next request (external-snapshotter retriggers this path every
	// second otherwise): park instead of re-issuing, and say nothing -
	// the KubusanFreezeTimeout event of the failed attempt already told
	// the whole story, once.
	if raw, seen := quiesceBackoffs.Load(volume.Name); seen {
		if gate, ok := raw.(freezeBackoff); ok && now.Before(gate.notBefore) {
			log.Info("quiesce: backing off before re-issuing a freeze request after failed attempts",
				"failedAttempts", gate.attempts, "retryAt", gate.notBefore.Format(time.RFC3339))
			return false, util.NewWatchPendingAfter(
				fmt.Sprintf("backing off after %d failed freeze request(s)", gate.attempts),
				untilOr(gate.notBefore, now))
		}
	}

	// A leaked capture of THIS snapshot (an aborted window had ordered
	// the snapshot LV into the ThinPoolLv) must be
	// fully withdrawn before a new window opens: otherwise the new
	// window's SnapshotBlob collects the dying entry - a file system
	// frozen for nothing and an LV that vanishes under the "Available"
	// stamp - instead of creating a fresh one inside its frozen
	// seconds.  Park quietly while the node finishes the removal; no
	// events, the KubusanFreezeTimeout of the aborted attempt already
	// told the story.
	if _, draining := abandonedQuiesceCaptures.Load(snapshot.Name); draining {
		if err := r.removeAbandonedCapture(ctx, blobMgr, snapshot.Name, snapshot); err != nil {
			return false, err
		}
	}

	volume.Status.Freeze = &v1alpha1.VolumeFreeze{
		RequestedBy: snapshot.Name,
		RequestedAt: metav1.Time{Time: now},
		Deadline:    metav1.Time{Time: now.Add(freezeRequestWindow)},
	}
	for _, node := range nodes {
		volume.Status.Freeze.Nodes = append(volume.Status.Freeze.Nodes, v1alpha1.VolumeFreezeNode{Node: node})
	}
	if err := r.volumeStatusUpdate(ctx, volume); err != nil {
		// Conflict or blip: nothing has been frozen yet, so a plain retry
		// is harmless and keeps the whole deadline budget.
		return false, err
	}
	r.emitEvent(volume, corev1.EventTypeNormal, "KubusanFreezeRequested",
		fmt.Sprintf("snapshot %s requested a file system freeze on nodes %v until %s (auto-thaw at that deadline)",
			snapshot.Name, nodes, volume.Status.Freeze.Deadline.Time.Format(time.RFC3339)))
	log.Info("freeze request installed", "nodes", nodes,
		"deadline", volume.Status.Freeze.Deadline.Time.Format(time.RFC3339))
	return false, util.NewWatchPendingAfter("waiting for freeze request delivery", untilOr(volume.Status.Freeze.Deadline.Time, now))
}

// releaseQuiesce clears our own freeze request once the snapshot
// provably exists, letting the nodes thaw.  Callers must not fail the
// create on a release failure: the snapshot is already Available, and
// the per-node auto-thaw deadline guarantees the freeze cannot outlive
// the window even if clearing keeps failing.
//
// Both events are gated on the request this snapshot actually installed
// AND that was confirmed (all nodes stamped): the fast path for a never-
// mounted volume never installs one, and must not claim a freeze it did
// not perform (PR #98 live validation finding).  The KubusanFrozen
// claim additionally requires the window to still be ACTIVE at release:
// "captured while frozen" may only be stated while
// the frozen seconds are provably still running, never for a completion
// that trickled in after the nodes' auto-thaw.  Under-claiming at the
// deadline boundary is acceptable; over-claiming is not.
//
// Issue #310 moved the deadline decision that WITHDRAWS upstream, to
// verifyCaptureWindowAtCompletion: a completion that arrives outside
// its window never reaches this function (and never reaches Available -
// it is withdrawn there).  What remains here is the event-honesty gate
// for a completion that was in-window at verification and crossed the
// deadline during the status update; withdrawing an already-published
// Available snapshot is not on the table, so at worst the frozen claim
// goes unclaimed here.
func (r *SnapshotReconciler) releaseQuiesce(ctx context.Context, snapshot *v1alpha1.Snapshot, volume *v1alpha1.Volume) {
	log := log.FromContext(ctx).WithValues("snapshot", snapshot.Name, "volume", volume.Name)

	// Completing a capture is the ONLY event that resets the volume's
	// freeze-failure ladder (see reconcileQuiesce).
	// This also covers the fast path for a volume attached to no node
	// (no request was ever installed): a stale gate must never park a
	// healthy follow-up create.
	quiesceBackoffs.Delete(volume.Name)

	// Conflict-tolerant like the node agents' confirmations: re-read and
	// clear, because the nodes' KubusanThawed should be a few seconds
	// away, not the full auto-thaw deadline.
	cleared, confirmed, inWindow := false, false, false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh := &v1alpha1.Volume{}
		if err := r.Get(ctx, types.NamespacedName{Name: volume.Name, Namespace: config.Namespace}, fresh); err != nil {
			return client.IgnoreNotFound(err)
		}
		if fresh.Status.Freeze == nil || fresh.Status.Freeze.RequestedBy != snapshot.Name {
			return nil // already gone, or a newer request took over (we are Available; not ours anymore)
		}
		confirmed = fresh.Status.Freeze.AllFrozen()
		inWindow = fresh.Status.Freeze.Active(freezeNow())
		fresh.Status.Freeze = nil
		if err := r.Status().Update(ctx, fresh); err != nil {
			return err
		}
		cleared = true
		return nil
	})
	if err != nil {
		log.Error(err, "quiesce: could not release the freeze request; the nodes auto-thaw at its deadline regardless")
		return
	}
	if !cleared || !confirmed || r.Recorder == nil {
		return
	}
	if inWindow {
		r.Recorder.Eventf(volume, corev1.EventTypeNormal, "KubusanFrozen",
			"snapshot %s captured while the file system was frozen on every mounting node", snapshot.Name)
	}
	r.Recorder.Eventf(volume, corev1.EventTypeNormal, "KubusanThawed",
		"freeze request of snapshot %s released; mounting nodes are unfreezing the file system", snapshot.Name)
}

// releaseFreezeOfDeletingSnapshot clears the freeze request of a
// snapshot that is on its way out, so the request never outlives the
// CR that installed it.  Only OUR request is
// touched; everything else is somebody else's window.  All failures
// are log-only: teardown must not wait on this - the nodes auto-thaw
// at the deadline anyway.
func (r *SnapshotReconciler) releaseFreezeOfDeletingSnapshot(ctx context.Context, snapshot *v1alpha1.Snapshot) {
	log := log.FromContext(ctx).WithValues("snapshot", snapshot.Name)
	volume := &v1alpha1.Volume{}
	if err := r.Get(ctx, types.NamespacedName{Name: snapshot.Spec.SourceVolume, Namespace: config.Namespace}, volume); err != nil {
		if !errors.IsNotFound(err) {
			log.Error(err, "quiesce: could not read the source volume to release the freeze request of a deleting snapshot")
		}
		return
	}
	if volume.Status.Freeze == nil || volume.Status.Freeze.RequestedBy != snapshot.Name {
		return
	}
	if err := r.clearFreeze(ctx, volume); err != nil {
		log.Error(err, "quiesce: could not clear our freeze request during snapshot teardown; the nodes auto-thaw at its deadline")
		return
	}
	log.Info("quiesce: cleared our freeze request because the snapshot is being deleted")
}

// clearFreeze removes the freeze request from the Volume status.
func (r *SnapshotReconciler) clearFreeze(ctx context.Context, volume *v1alpha1.Volume) error {
	volume.Status.Freeze = nil
	return r.volumeStatusUpdate(ctx, volume)
}

func (r *SnapshotReconciler) volumeStatusUpdate(ctx context.Context, volume *v1alpha1.Volume) error {
	volume.Status.ObservedGeneration = volume.Generation
	return r.Status().Update(ctx, volume)
}

func (r *SnapshotReconciler) emitEvent(obj client.Object, eventType, reason, message string) {
	if r.Recorder != nil {
		r.Recorder.Event(obj, eventType, reason, message)
	}
}

// freezeNodeErrors renders every node's freeze failure (empty when all
// nodes are fine).
func freezeNodeErrors(freeze *v1alpha1.VolumeFreeze) string {
	var parts []string
	for i := range freeze.Nodes {
		if freeze.Nodes[i].Error != "" {
			parts = append(parts, fmt.Sprintf("%s: %s", freeze.Nodes[i].Node, freeze.Nodes[i].Error))
		}
	}
	return strings.Join(parts, "; ")
}

// freezeNodeList is the deduplicated, sorted set of nodes whose mounts
// must be frozen: everything the volume is attached to right now.
func freezeNodeList(volume *v1alpha1.Volume) []string {
	nodes := slices.Clone(volume.Status.AttachedToNodes)
	slices.Sort(nodes)
	return slices.Compact(nodes)
}

// untilOr is the bounded wake for a wait with a deadline: exactly at the
// deadline (never busy-work, never late by more than one pass).
func untilOr(deadline, now time.Time) time.Duration {
	d := deadline.Sub(now)
	if d < time.Second {
		return time.Second
	}
	return d
}

// reclaimStrandedSnapshot ends the creation loop of a never-bound Snapshot
// whose source Volume is gone or vanishing (issue #93).
//
// Such a CR can never reach Available: a thin snapshot needs a living origin,
// and CSI CreateSnapshot rejects a source that is deleted or marked for
// deletion just like this reconcile does.  Before the fix it retried
// "source not found" forever instead, and every retry kept the block on the
// origin's teardown in place: the (possibly half-created) snapshot thin LV
// stays in the source volume's ThinPoolLv, so the node can never report the
// origin LV as removed, so RemoveBlob keeps returning "waiting for blob
// removal" for the Volume, and its Released PV never finishes reclaiming.
// Nobody else can clean up either: the CR never got a deletionTimestamp (the
// external VolumeSnapshot/content that owned it is long gone, which is the
// only thing that ever requests its deletion), so the wedge required manual
// CR removal on the live cluster.
//
// The self-heal follows the abandoned-CR sweep of issue #39: deleting the CR
// is the complete remedy, because the normal deletion flow (reconcileDeleting
// -> RemoveBlob -> finalizer release) then removes the snapshot LV, releases
// the ThinPoolLv and lets the origin Volume's deletion cascade finish.
// Reclaiming is safe only because the CR is never bound: a Snapshot that
// reached Available is a restore source the CSI world may still reference,
// and this code runs exclusively on the not-yet-Available path.  Like the
// #39 sweep, uncertainty means keep: any List error aborts the pass and is
// retried, and a Volume still being populated from this snapshot keeps it.
func (r *SnapshotReconciler) reclaimStrandedSnapshot(ctx context.Context, snapshot *v1alpha1.Snapshot, reason string) error {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	// A restore volume that has not finished its data population still
	// reads the snapshot LV; keep the CR alive until it has (its delete or
	// completion events will reconcile us again).
	volumeList := &v1alpha1.VolumeList{}
	if err := r.List(ctx, volumeList); err != nil {
		return err
	}
	for i := range volumeList.Items {
		volume := &volumeList.Items[i]
		if volume.Spec.Contents.ContentsType != v1alpha1.VolumeContentsTypeCloneSnapshot ||
			volume.Spec.Contents.CloneSnapshot == nil ||
			volume.Spec.Contents.CloneSnapshot.SourceSnapshot != snapshot.Name {
			continue
		}
		if !meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionDataSourceCompleted) {
			log.Info("snapshot create reconciler: keeping stranded Snapshot CR, a Volume is still being populated from it",
				"snapshot", snapshot.Name, "volume", volume.Name)
			return nil
		}
	}

	log.Error(fmt.Errorf("Snapshot CR %s (source %s) can never be created: %s",
		snapshot.Name, snapshot.Spec.SourceVolume, reason),
		"snapshot create reconciler: AUTO-REPAIR removing orphaned Snapshot CR",
		"sourceVolume", snapshot.Spec.SourceVolume)

	// This CR is removed without ever releasing its
	// hold, so it must not leave a freeze request naming itself on a
	// source volume that still exists (the vanishing-source reclaim
	// runs while the volume is only being deleted - its mounts are
	// still live until the node teardown reaches them).  Best effort
	// like every other freeze release: the node deadline is the
	// backstop.
	for i := range volumeList.Items {
		if volumeList.Items[i].Name != snapshot.Spec.SourceVolume {
			continue
		}
		if volumeList.Items[i].Status.Freeze != nil &&
			volumeList.Items[i].Status.Freeze.RequestedBy == snapshot.Name {
			if err := r.clearFreeze(ctx, &volumeList.Items[i]); err != nil {
				log.Error(err, "quiesce: could not clear our freeze request while reclaiming the stranded snapshot")
			}
		}
		break
	}

	if r.Recorder != nil {
		r.Recorder.Eventf(snapshot, corev1.EventTypeWarning, "ReclaimedStrandedSnapshotCr",
			"reclaimed orphaned Snapshot CR %s: %s and the snapshot never became available, "+
				"so it can never be created or restored from; deleting it releases its hold on the "+
				"source volume's logical volumes",
			snapshot.Name, reason)
	}
	return client.IgnoreNotFound(r.Delete(ctx, snapshot))
}

// +kubebuilder:rbac:groups=kubusan.io,resources=snapshots,verbs=get;list;watch;create;update;patch;delete,namespace=kubusan-system
// +kubebuilder:rbac:groups=kubusan.io,resources=snapshots/status,verbs=get;update;patch,namespace=kubusan-system
// +kubebuilder:rbac:groups=kubusan.io,resources=snapshots/finalizers,verbs=update,namespace=kubusan-system
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=get
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshotcontents,verbs=get

// External snapshot objects the bindings of internal Snapshot CRs may
// refer to (issue #92).  Read as unstructured on purpose: the driver does
// not import the external-snapshotter client and only ever needs to know
// whether the object exists.
var (
	volumeSnapshotGVK = schema.GroupVersionKind{
		Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshot",
	}
	volumeSnapshotContentGVK = schema.GroupVersionKind{
		Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotContent",
	}
)

// externalCreateAbandoned reports whether the external object behind
// snapshot.Spec.Binding is provably gone (issue #92).
//
// CSI CreateSnapshot stores in spec.binding either "<vs-namespace>/<vs-
// name>" (the external-snapshotter sends a request name the driver
// accepts verbatim) or, for a hashed request name, the request name
// itself - a "snapcontent-<uuid>" VolumeSnapshotContent.  Both forms are
// checked; anything else (empty, the bare "/" a direct CSI caller without
// extra-create-metadata produces, custom orchestrator names) has no
// external reference to verify and keeps the CR.
//
// This runs exclusively on the never-Available path, which is what makes
// the reclaim safe: a CR that never reached Available was never returned
// as a CSI snapshot handle, so no external consumer can be referencing
// it, and in-cluster restore consumers are guarded by
// reclaimStrandedSnapshot.  Uncertainty means keep: any read error other
// than NotFound (including "no matches for kind" when the snapshot API
// is not installed, or transient API failures) aborts the check.
func (r *SnapshotReconciler) externalCreateAbandoned(ctx context.Context, snapshot *v1alpha1.Snapshot) (bool, error) {
	log := log.FromContext(ctx)

	if r.VSReader == nil {
		return false, nil // not wired: uncertainty means keep
	}

	var gvk schema.GroupVersionKind
	var key types.NamespacedName
	binding := snapshot.Spec.Binding
	if ns, name, ok := strings.Cut(binding, "/"); ok {
		if ns == "" || name == "" {
			return false, nil // malformed binding: no verifiable reference
		}
		gvk, key = volumeSnapshotGVK, types.NamespacedName{Namespace: ns, Name: name}
	} else if strings.HasPrefix(binding, "snapcontent-") {
		gvk, key = volumeSnapshotContentGVK, types.NamespacedName{Name: binding}
	} else {
		return false, nil // no external reference in the binding
	}

	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	err := r.VSReader.Get(ctx, key, obj)
	if errors.IsNotFound(err) {
		log.Info("external VolumeSnapshot/content behind the binding is gone",
			"snapshot", snapshot.Name, "binding", binding)
		return true, nil
	}
	if err != nil {
		if meta.IsNoMatchError(err) {
			// The snapshot.storage.k8s.io API is not installed (no
			// external-snapshotter): nothing can delete this CR through
			// CSI either, but guessing is not reclaiming - keep.
			log.V(1).Info("snapshot.storage.k8s.io API not installed; skipping external binding check",
				"snapshot", snapshot.Name)
			return false, nil
		}
		return false, err
	}
	return false, nil
}

func (r *SnapshotReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	log.Info("SnapshotReconciler entered")
	defer log.Info("SnapshotReconciler exited")

	snapshot := &v1alpha1.Snapshot{}
	if err := r.Get(ctx, req.NamespacedName, snapshot); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	log.Info("SnapshotReconciler NewThinBlobManager", "name", snapshot.Name)

	// This is a hack: the CSI gRPC handler doesn't have direct access to
	// the VG name and the ThinBlobManager doesn't use the VG name for
	// snapshot creation/deletion, so an empty string can be passed here.
	vgName := ""

	blobMgr := blobs.NewThinBlobManager(r.Client, r.Scheme, vgName, snapshot.Spec.SourceVolume)

	var err error
	if snapshot.DeletionTimestamp != nil {
		err = r.reconcileDeleting(ctx, blobMgr, snapshot)
	} else {
		// Issue #316 (KSA-17): a source volume group absent from a
		// completed device inventory can never host the capture -
		// report the terminal condition so the waiting
		// CreateSnapshot RPC fails immediately and explained.  An
		// unreadable or incomplete inventory retries silently (see
		// terminal_failure.go).
		msg, vgErr := vgMissingVerdict(ctx, r.Client, snapshot.Spec.VgName, time.Now())
		if vgErr != nil {
			return ctrl.Result{}, vgErr
		}
		if msg != "" {
			if err := r.setTerminalFailure(ctx, snapshot,
				v1alpha1.SnapshotConditionFailedReasonVolumeGroupMissing, msg); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, nil
		}
		if err := r.clearTerminalFailure(ctx, snapshot); err != nil {
			return ctrl.Result{}, err
		}
		err = r.reconcileNotDeleting(ctx, blobMgr, snapshot)
	}

	if watch, ok := err.(*util.WatchPending); ok && snapshot.DeletionTimestamp == nil {
		log.Info("SnapshotReconciler waiting for Watch", "why", watch.Why)
		// Issue #93: never trust the watch alone (the #73 lesson).  The
		// Volume watch usually wakes us; this bounded requeue guarantees the
		// create re-evaluates reality even if that event is lost.  A wait
		// with its own deadline (quiesce freeze windows, issue #97) wakes
		// at the earlier of the two.
		requeue := snapshotWatchPendingRequeue
		if watch.RequeueAfter > 0 && watch.RequeueAfter < requeue {
			requeue = watch.RequeueAfter
		}
		return ctrl.Result{RequeueAfter: requeue}, nil
	}

	return ctrl.Result{}, err
}

// snapshotWatchPendingRequeue bounds how long a parked create may wait for
// its watch event before re-checking the source against reality.
var snapshotWatchPendingRequeue = 15 * time.Second

func (r *SnapshotReconciler) statusUpdate(ctx context.Context, snapshot *v1alpha1.Snapshot) error {
	snapshot.Status.ObservedGeneration = snapshot.Generation
	return r.Status().Update(ctx, snapshot)
}

// setTerminalFailure records the definitive failure verdict on the
// Snapshot, bumping status.observedGeneration to the generation the
// verdict was computed for; the CSI wait treats the condition as
// terminal only while those match (issue #316, KSA-17).  See
// VolumeReconciler.setTerminalFailure for the shared semantics.
func (r *SnapshotReconciler) setTerminalFailure(ctx context.Context, snapshot *v1alpha1.Snapshot, reason, message string) error {
	// Issue #484: same metric reference contract as the Volume
	// reconciler (docs/15 "From conditions to metrics").
	message = conditions.Message("Snapshot", v1alpha1.SnapshotConditionFailed, reason,
		map[string]string{"vg": snapshot.Spec.VgName}, message)
	changed := meta.SetStatusCondition(&snapshot.Status.Conditions, metav1.Condition{
		Type:    v1alpha1.SnapshotConditionFailed,
		Status:  metav1.ConditionTrue,
		Reason:  reason,
		Message: message,
	})
	if !changed && snapshot.Status.ObservedGeneration == snapshot.Generation {
		return nil
	}
	if err := r.statusUpdate(ctx, snapshot); err != nil {
		return err
	}
	// Issue #484: the terminal verdict gets its Warning event on the
	// CR (transition-triggered, exactly like the Volume reconciler's).
	if changed && r.Recorder != nil {
		r.Recorder.Eventf(snapshot, corev1.EventTypeWarning, v1alpha1.EventReasonTerminalFailure,
			"terminal failure (%s): %s", reason, message)
	}
	return nil
}

// clearTerminalFailure transitions a previously set Failed condition
// back to False once the terminal cause is gone; snapshots that never
// failed are not touched (issue #316).
func (r *SnapshotReconciler) clearTerminalFailure(ctx context.Context, snapshot *v1alpha1.Snapshot) error {
	cond := meta.FindStatusCondition(snapshot.Status.Conditions, v1alpha1.SnapshotConditionFailed)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		return nil
	}
	previous := cond.Reason
	meta.SetStatusCondition(&snapshot.Status.Conditions, metav1.Condition{
		Type:    v1alpha1.SnapshotConditionFailed,
		Status:  metav1.ConditionFalse,
		Reason:  v1alpha1.SnapshotConditionFailedReasonReconciling,
		Message: "the terminal failure no longer applies; reconciliation continues",
	})
	if err := r.statusUpdate(ctx, snapshot); err != nil {
		return err
	}
	// Issue #484: one Normal event per True->False transition - the
	// recovery half of the verdict's story on the CR itself.
	if r.Recorder != nil {
		r.Recorder.Eventf(snapshot, corev1.EventTypeNormal, v1alpha1.EventReasonRecovered,
			"the terminal failure (%s) no longer applies; reconciliation continues", previous)
	}
	return nil
}
