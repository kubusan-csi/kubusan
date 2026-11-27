// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"kubusan.io/kubusan/api/v1alpha1"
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
		if !meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.SnapshotConditionAvailable) {
			return util.NewWatchPending("waiting for volume to become available")
		}

		err := blobMgr.SnapshotBlob(ctx, snapshot.Name, snapshot.Spec.Binding, snapshot.Spec.SourceVolume, snapshot)
		if err != nil {
			return err
		}

		log.Info("SnapshotBlob succeeded")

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
	}

	return nil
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
		err = r.reconcileNotDeleting(ctx, blobMgr, snapshot)
	}

	if watch, ok := err.(*util.WatchPending); ok && snapshot.DeletionTimestamp == nil {
		log.Info("SnapshotReconciler waiting for Watch", "why", watch.Why)
		// Issue #93: never trust the watch alone (the #73 lesson).  The
		// Volume watch usually wakes us; this bounded requeue guarantees the
		// create re-evaluates reality even if that event is lost.
		return ctrl.Result{RequeueAfter: snapshotWatchPendingRequeue}, nil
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
