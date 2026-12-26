// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/conditions"
	"kubusan.io/kubusan/internal/common/config"
	kubusanslices "kubusan.io/kubusan/internal/common/slices"
	"kubusan.io/kubusan/internal/manager/common/blobs"
	"kubusan.io/kubusan/internal/manager/common/thinpoollv"
	"kubusan.io/kubusan/internal/manager/common/util"
)

type VolumeReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// ClusterClient reads and deletes objects the reconciler's own
	// namespaced client cannot address: PVCs in the consumer's namespace and
	// cluster-scoped PersistentVolumes, both needed to judge whether a Volume
	// CR is abandoned.  Production wiring uses an uncached client so the
	// sweep sees the API server's current state; when it is nil the sweep
	// does not run.
	ClusterClient client.Client

	// Recorder hosts the Warning events of the abandoned-CR sweep on the
	// reclaimed Volume CR.
	Recorder record.EventRecorder
}

func SetUpVolumeReconciler(mgr ctrl.Manager) error {
	// The abandoned-CR sweep must look outside the driver namespace, and it
	// must not be fed a cache that could report a PVC or PV as absent before
	// the create that saved it landed.  A dedicated uncached client covers
	// both; the ordinary volume flow keeps using the cached, namespaced one.
	clusterClient, err := client.New(mgr.GetConfig(), client.Options{Scheme: mgr.GetScheme()})
	if err != nil {
		return err
	}

	r := &VolumeReconciler{
		Client:        client.NewNamespacedClient(mgr.GetClient(), config.Namespace),
		Scheme:        mgr.GetScheme(),
		ClusterClient: clusterClient,
		Recorder:      mgr.GetEventRecorderFor("kubusan-volume-cluster"),
	}

	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: config.MaxConcurrentReconciles}).
		For(&v1alpha1.Volume{}).
		Owns(&v1alpha1.ThinPoolLv{}, builder.MatchEveryOwner). // for ThinBlobManager
		Owns(&v1alpha1.LinearLv{}, builder.MatchEveryOwner).   // for LinearBlobManager (issue #304)
		Complete(r)
}

// +kubebuilder:rbac:groups=kubusan.io,resources=volumes,verbs=get;list;watch;create;update;patch;delete,namespace=kubusan-system
// +kubebuilder:rbac:groups=kubusan.io,resources=volumes/status,verbs=get;update;patch,namespace=kubusan-system
// +kubebuilder:rbac:groups=kubusan.io,resources=volumes/finalizers,verbs=update,namespace=kubusan-system
// The Linear lifecycle (issue #304): this controller is the producer of
// LinearLv requests and consumes their status; the LVM execution belongs
// to the node manager (see internal/manager/node/linearlv_node_controller.go).
// +kubebuilder:rbac:groups=kubusan.io,resources=linearlvs,verbs=get;list;watch;create;update;patch,namespace=kubusan-system
// +kubebuilder:rbac:groups=kubusan.io,resources=linearlvs/status,verbs=get;update;patch,namespace=kubusan-system
// The abandoned-CR sweep (issue #39) judges a Volume CR against its claim and
// its PersistentVolume.  Those live outside the driver namespace, so they need
// cluster-scoped rules; see deploy/kubernetes/rbac/cluster_controller_clusterrole.yaml.
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list
// +kubebuilder:rbac:groups="",resources=persistentvolumes,verbs=get;list

func (r *VolumeReconciler) newBlobManager(volume *v1alpha1.Volume) (blobs.BlobManager, error) {
	switch volume.Spec.Mode {
	case v1alpha1.VolumeModeThin:
		return blobs.NewThinBlobManager(r.Client, r.Scheme, volume.Spec.VgName, volume.Name), nil
	case v1alpha1.VolumeModeLinear:
		// Routes through LinearLv request CRs; no host access here (issue #304).
		return blobs.NewLinearBlobManager(r.Client, r.Scheme, volume.Spec.VgName), nil
	default:
		return nil, errors.NewBadRequest("invalid volume mode")
	}
}

// Returns the name of a temporary snapshot for volume cloning
func cloneVolumeSnapshotName(volumeName string) string {
	return "clone-" + volumeName
}

// Get a BlobManager, blob name, and pool for a given volume's data source.
func (r *VolumeReconciler) getDataSourceBlob(ctx context.Context, volume *v1alpha1.Volume) (blobs.BlobManager, string, string, error) {
	switch volume.Spec.Contents.ContentsType {
	case v1alpha1.VolumeContentsTypeCloneVolume:
		name := volume.Spec.Contents.CloneVolume.SourceVolume

		dataSrcVolume := &v1alpha1.Volume{}
		if err := r.Client.Get(ctx, types.NamespacedName{Name: name, Namespace: config.Namespace}, dataSrcVolume); err != nil {
			return nil, "", "", err
		}

		blobMgr, err := r.newBlobManager(dataSrcVolume)
		if err != nil {
			return nil, "", "", err
		}
		return blobMgr, name, name, nil
	case v1alpha1.VolumeContentsTypeCloneSnapshot:
		name := volume.Spec.Contents.CloneSnapshot.SourceSnapshot

		dataSrcSnapshot := &v1alpha1.Snapshot{}
		if err := r.Client.Get(ctx, types.NamespacedName{Name: name, Namespace: config.Namespace}, dataSrcSnapshot); err != nil {
			return nil, "", "", err
		}

		blobMgr := blobs.NewThinBlobManager(r.Client, r.Scheme, dataSrcSnapshot.Spec.VgName, dataSrcSnapshot.Spec.SourceVolume)
		return blobMgr, name, dataSrcSnapshot.Spec.SourceVolume, nil
	default:
		return nil, "", "", nil
	}
}

func (r *VolumeReconciler) activateDataSource(ctx context.Context, blobMgr blobs.BlobManager, volume *v1alpha1.Volume) error {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	dataSrcBlobMgr, dataSrcBlobName, dataSrcPool, err := r.getDataSourceBlob(ctx, volume)
	if err != nil {
		return err
	}

	if dataSrcBlobMgr != nil {
		// create a temporary snapshot to clone from

		tmpBlobName := cloneVolumeSnapshotName(volume.Name)
		if err := dataSrcBlobMgr.SnapshotBlob(ctx, tmpBlobName, "", dataSrcBlobName, volume); err != nil {
			return err
		}

		log.Info("Temporary snapshot created for cloning", "tmpBlobName", tmpBlobName)

		if err := dataSrcBlobMgr.ActivateBlobForCloneSource(ctx, tmpBlobName, volume); err != nil {
			return err
		}

		log.Info("Activated source blob for cloning", "tmpBlobName", tmpBlobName)
	}

	node, err := blobMgr.ActivateBlobForCloneTarget(ctx, volume.Name, dataSrcBlobMgr)
	if err != nil || node == "" {
		return err
	}

	log.Info("Activated target blob for cloning", "volumeName", volume.Name)

	// We need to get back to the same dataSrcBlobMgr, even if the
	// source Volume or Snapshot is deleted in the meantime. Do so
	// by storing in a label of the destination Volume.
	//
	// This label is an optimization and never a permission: a target deleted
	// between the SnapshotBlob above and this write has already created and
	// activated its temporary snapshot, and releaseDerivedCloneSources finds
	// that pool from the LV's deterministic name instead.
	labels := volume.GetLabels()
	if labels == nil {
		labels = make(map[string]string)
	}
	if _, exists := labels[config.PopulationNodeLabel]; !exists {
		labels[config.PopulationNodeLabel] = node
		if dataSrcPool != "" {
			labels[config.CloneSourceLabel] = dataSrcPool
		}
		volume.SetLabels(labels)
		if err := r.Update(ctx, volume); err != nil {
			return err
		}
		log.Info("Added labels to volume", "volume", volume.Name, "pool", dataSrcPool, "populationNode", node)
	}

	return nil
}

// releaseCloneSource takes this Volume's temporary clone snapshot out of one
// source pool: deactivate it, then remove it.  Removing the blob also drops
// this Volume's owner reference from the pool, which is what lets the pool's
// activation (ThinPoolLv.spec.activeOnNode) go idle again.
func (r *VolumeReconciler) releaseCloneSource(
	ctx context.Context,
	volume *v1alpha1.Volume,
	poolName string,
	vgName string,
) error {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	tmpBlobName := cloneVolumeSnapshotName(volume.Name)
	dataSrcBlobMgr := blobs.NewThinBlobManager(r.Client, r.Scheme, vgName, poolName)

	log.Info("About to deactivate source blob for cloning",
		"tmpBlobName", tmpBlobName, "pool", poolName)

	if err := dataSrcBlobMgr.DeactivateBlobForCloneSource(ctx, tmpBlobName, volume); err != nil {
		return err
	}

	log.Info("Deactivated source blob for cloning",
		"tmpBlobName", tmpBlobName, "pool", poolName)

	// delete temporary snapshot

	if err := dataSrcBlobMgr.RemoveBlob(ctx, tmpBlobName, volume); err != nil {
		return err
	}
	log.Info("Removed temporary snapshot for cloning",
		"tmpBlobName", tmpBlobName, "pool", poolName)

	return nil
}

// isCloneContents reports whether a Volume was created FROM another blob: the
// only kind that can have produced a temporary clone snapshot.
func isCloneContents(volume *v1alpha1.Volume) bool {
	switch volume.Spec.Contents.ContentsType {
	case v1alpha1.VolumeContentsTypeCloneVolume, v1alpha1.VolumeContentsTypeCloneSnapshot:
		return true
	default:
		return false
	}
}

// releaseDerivedCloneSources is the label-free cleanup path of a clone target
// that is being deleted.
//
// activateDataSource writes CloneSourceLabel only after the temporary snapshot
// exists and both sides are activated, so a target deleted inside that window
// leaves everything the cleanup needs unrecorded: the temporary snapshot LV is
// there, Active, in the source pool, and the target owns that pool - while the
// label-gated cleanup concluded there was nothing to do.  The LV never left
// Active, so thinpoollv.InterestedNodes kept the source pool pinned to its
// node forever.
//
// Writing the label first would not close the window either (the target can be
// deleted between "read the source" and "write it down").  Nothing has to be
// remembered at all: the temporary LV's name is derived from THIS Volume's
// name (cloneVolumeSnapshotName plus thinpoollv.VolumeToThinLvName), so the
// pool that carries it is the source pool - no label, and no surviving source
// Volume or Snapshot CR, required.
func (r *VolumeReconciler) releaseDerivedCloneSources(ctx context.Context, volume *v1alpha1.Volume) error {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	tempLvName := thinpoollv.VolumeToThinLvName(cloneVolumeSnapshotName(volume.Name))
	poolList := &v1alpha1.ThinPoolLvList{}
	if err := r.List(ctx, poolList, client.InNamespace(config.Namespace)); err != nil {
		// Uncertainty: keep the finalizer and let the reconcile retry.  A
		// temporary snapshot we cannot look for is not one we may leave
		// behind, and one we fail to find is storage nobody can account for.
		return err
	}

	for i := range poolList.Items {
		pool := &poolList.Items[i]
		if pool.Name == volume.Name {
			continue // our own pool: the ordinary teardown below owns it
		}
		if pool.Spec.FindThinLv(tempLvName) != nil {
			log.Info("No cloneSourcePool label, but this pool holds the temporary clone snapshot",
				"volume", volume.Name, "pool", pool.Name, "thinLv", tempLvName)
			if err := r.releaseCloneSource(ctx, volume, pool.Name, pool.Spec.VgName); err != nil {
				return err
			}
			continue
		}
		// Our owner reference outlived the LV: the teardown got as far as
		// forgetting it and lost the last Update.  The reference must go
		// before this Volume does, or the garbage collector takes the whole
		// source pool with it.
		if !slices.ContainsFunc(pool.OwnerReferences, func(ref metav1.OwnerReference) bool {
			return ref.UID == volume.UID
		}) {
			continue
		}
		log.Error(fmt.Errorf("ThinPoolLv %s still names clone target %s as its owner "+
			"although its temporary clone snapshot is gone",
			pool.Name, volume.Name),
			"clone cleanup: AUTO-REPAIR dropped the leftover owner reference",
			"volume", volume.Name)
		// The copy must be taken BEFORE the mutation: UpdateThinPoolLv only
		// writes when the pool actually differs from what it was handed as
		// the old state.
		formerPool := pool.DeepCopy()
		if err := controllerutil.RemoveOwnerReference(volume, pool, r.Scheme); err != nil {
			return err
		}
		// UpdateThinPoolLv also re-evaluates spec.activeOnNode: with the
		// temporary snapshot gone the pool has nothing left to hold a node.
		if err := thinpoollv.UpdateThinPoolLv(ctx, r.Client, formerPool, pool); err != nil {
			return err
		}
	}

	return nil
}

func (r *VolumeReconciler) deactivateDataSource(ctx context.Context, blobMgr blobs.BlobManager, volume *v1alpha1.Volume) error {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	if err := blobMgr.DeactivateBlobForCloneTarget(ctx, volume.Name); err != nil {
		return err
	}

	log.Info("Deactivated target blob for cloning", "volumeName", volume.Name)

	labels := volume.GetLabels()
	if pool, exists := labels[config.CloneSourceLabel]; exists {
		if err := r.releaseCloneSource(ctx, volume, pool, volume.Spec.VgName); err != nil {
			return err
		}
	} else if volume.DeletionTimestamp != nil && isCloneContents(volume) {
		// The label is an optimization here, never a precondition: a deleting
		// clone target must release what it created even when nothing tells
		// us where it put it.
		if err := r.releaseDerivedCloneSources(ctx, volume); err != nil {
			return err
		}
	}

	// clean up labels
	if _, exists := labels[config.PopulationNodeLabel]; exists {
		delete(labels, config.PopulationNodeLabel)
		delete(labels, config.CloneSourceLabel)
		volume.SetLabels(labels)
		if err := r.Update(ctx, volume); err != nil {
			return err
		}
		log.Info("Deleted label from volume", "volume", volume.Name)
	}

	return nil
}

func (r *VolumeReconciler) reconcileDeleting(ctx context.Context, blobMgr blobs.BlobManager, volume *v1alpha1.Volume) error {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	if len(volume.Status.AttachedToNodes) > 0 {
		log.Info("reconcileDeleting waiting for AttachedToNodes[] to become empty")
		return nil // wait until no longer attached
	}

	// KSA-18 (issue #306): while a population-node label exists, the
	// teardown waits for that node's PopulationQuiesced confirmation.
	// Releasing the clone source and removing the blob underneath a
	// not-yet-stopped dd - or before the node deactivated its LV -
	// strands the teardown: lvremove of an active shared-VG LV fails
	// forever, the finalizer never releases, and the node that lost
	// the label has no entry left into its stop path.  The node's
	// status update drives the next reconcile, exactly like the
	// AttachedToNodes drain above.
	if _, labeled := volume.Labels[config.PopulationNodeLabel]; labeled &&
		!meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionPopulationQuiesced) {
		log.Info("reconcileDeleting waiting for the population node to confirm quiescence")
		return nil
	}

	if err := r.deactivateDataSource(ctx, blobMgr, volume); err != nil {
		return err
	}

	if err := blobMgr.RemoveBlob(ctx, volume.Name, volume); err != nil {
		// During deletion, if there were multiple
		// OwnerReferences, we have no guarantee when
		// kubernetes will remove our reference.  But once our
		// reference is gone, we no longer get reconcile
		// events when the child changes state, so we must let
		// WatchPending errors through to trigger exponential
		// backoff so we can still poll the ThinPoolLv.
		return err
	}

	log.Info("RemoveBlob succeeded")

	if controllerutil.RemoveFinalizer(volume, config.Finalizer) {
		if err := r.Update(ctx, volume); err != nil {
			return err
		}
	}
	return nil
}

// Prepare a Volume for expansion.  Filesystem and block volumes share
// the same growth machinery; only blob managers that cannot expand
// online (linear) need special handling: consumers must be gone and
// the volume reports itself unavailable until the LV resize is done.
// The file system of an expanded volume grows on the consuming node
// (NodeExpandVolume) or via resize-on-mount in NodeStageVolume.
// conditionReasonResizing is the machine-readable reason the
// volume reports while its controller- or node-side resize runs.
const conditionReasonResizing = "Resizing"

func (r *VolumeReconciler) reconcilePrepareForResize(ctx context.Context, blobMgr blobs.BlobManager, volume *v1alpha1.Volume, online bool) error {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)
	needsUpdate := false

	log.Info("resize needed")
	if blobMgr.ExpansionMustBeOffline() {
		if online {
			return util.NewWatchPending("waiting for volume to be offline")
		}
		condition1 := metav1.Condition{
			Type:    v1alpha1.VolumeConditionDataSourceCompleted,
			Status:  metav1.ConditionFalse,
			Reason:  conditionReasonResizing,
			Message: "volume is unavailable while resizing",
		}
		condition2 := metav1.Condition{
			Type:    v1alpha1.VolumeConditionAvailable,
			Status:  metav1.ConditionFalse,
			Reason:  conditionReasonResizing,
			Message: "volume is unavailable while resizing",
		}
		condition3 := metav1.Condition{
			Type:    v1alpha1.VolumeConditionAbnormal,
			Status:  metav1.ConditionTrue,
			Reason:  conditionReasonResizing,
			Message: "volume unavailable during expansion",
		}
		// All three must be set, in every case, even when the first one
		// already changed something: '|' short-circuited, so the first pass
		// of an offline resize flipped DataSourceCompleted and never touched
		// Available or Abnormal - the volume advertised itself as Available
		// (and not Abnormal) while its LV was being resized and wiped.
		changed := meta.SetStatusCondition(&volume.Status.Conditions, condition1)
		if meta.SetStatusCondition(&volume.Status.Conditions, condition2) {
			changed = true
		}
		if meta.SetStatusCondition(&volume.Status.Conditions, condition3) {
			changed = true
		}
		if changed {
			needsUpdate = true
		}
	}
	if needsUpdate {
		return r.statusUpdate(ctx, volume)
	}
	return nil
}

// Reconcile cluster-wide aspects of a Volume that has not been deleted.
func (r *VolumeReconciler) reconcileNotDeleting(ctx context.Context, blobMgr blobs.BlobManager, volume *v1alpha1.Volume) error {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)
	needsUpdate := false
	needsResize := volume.Status.SizeBytes > 0 && volume.Spec.SizeBytes > volume.Status.SizeBytes
	online := len(volume.Spec.AttachToNodes)+len(volume.Status.AttachedToNodes) > 0

	// add finalizer

	if controllerutil.AddFinalizer(volume, config.Finalizer) {
		if err := r.Update(ctx, volume); err != nil {
			return err
		}
	}

	// Prepare for a resize, if needed.

	if needsResize {
		if err := r.reconcilePrepareForResize(ctx, blobMgr, volume, online); err != nil {
			return err
		}
	}

	// create or expand LVM LV if necessary

	if !meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionLvCreated) || needsResize {
		if err := blobMgr.CreateBlob(ctx, volume.Name, volume.Spec.Binding, volume.Spec.SizeBytes, volume); err != nil {
			return err
		}

		log.Info("CreateBlob succeeded")

		volume.Status.Path = blobMgr.GetPath(volume.Name)
		if blobMgr.SizeNeedsCheck(online) {
			sizeBytes, err := blobMgr.GetSize(ctx, volume.Name)
			if err != nil {
				return err
			}
			if sizeBytes > volume.Status.SizeBytes {
				needsUpdate = true
				volume.Status.SizeBytes = sizeBytes
			}
		}
		condition := metav1.Condition{
			Type:    v1alpha1.VolumeConditionLvCreated,
			Status:  metav1.ConditionTrue,
			Reason:  "Created",
			Message: "lvm logical volume created",
		}
		if meta.SetStatusCondition(&volume.Status.Conditions, condition) {
			needsUpdate = true
		}

		if needsUpdate {
			if err := r.statusUpdate(ctx, volume); err != nil {
				return err
			}
		}
		needsUpdate = false
	}

	// Ensure initial contents are populated.

	if !meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionDataSourceCompleted) {
		if err := r.activateDataSource(ctx, blobMgr, volume); err != nil {
			return err
		}

		log.Info("activateDataSource succeeded")

		// Shortcut when data population is not required
		if volume.Spec.Contents.ContentsType == v1alpha1.VolumeContentsTypeEmpty && !blobMgr.ExpansionMustBeOffline() {
			condition := metav1.Condition{
				Type:    v1alpha1.VolumeConditionDataSourceCompleted,
				Status:  metav1.ConditionTrue,
				Reason:  "Completed",
				Message: "population from data source completed",
			}
			if meta.SetStatusCondition(&volume.Status.Conditions, condition) {
				needsUpdate = true
			}
		}
	}

	if !meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionAvailable) &&
		meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionDataSourceCompleted) {
		if err := r.deactivateDataSource(ctx, blobMgr, volume); err != nil {
			return err
		}

		condition := metav1.Condition{
			Type:    v1alpha1.VolumeConditionAvailable,
			Status:  metav1.ConditionTrue,
			Reason:  "Available",
			Message: "volume ready for use",
		}
		meta.SetStatusCondition(&volume.Status.Conditions, condition)
		condition = metav1.Condition{
			Type:    v1alpha1.VolumeConditionAbnormal,
			Status:  metav1.ConditionFalse,
			Reason:  "Available",
			Message: "volume ready for use",
		}
		meta.SetStatusCondition(&volume.Status.Conditions, condition)

		needsUpdate = true
	}

	if needsUpdate {
		if err := r.statusUpdate(ctx, volume); err != nil {
			return err
		}
	}

	return nil
}

func (r *VolumeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	log.Info("VolumeReconciler entered")
	defer log.Info("VolumeReconciler exited")

	volume := &v1alpha1.Volume{}
	if err := r.Get(ctx, req.NamespacedName, volume); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Issue #39: piggyback the abandoned-Volume-CR sweep on this reconcile.
	// It runs at most once per volumeCrGcInterval, never fails the volume
	// reconcile, and skips CRs already on their way out.
	if volume.DeletionTimestamp == nil {
		if reclaimed := maybeSweepAbandonedVolumeCrs(ctx, r.ClusterClient, r.Recorder); reclaimed[req.Name] {
			// This CR is exactly what the sweep just reclaimed: stop here and
			// let the resulting delete event drive the normal teardown.
			return ctrl.Result{}, nil
		}
		// Issue #308 (KSA-03): the durable "a PV was observed" evidence must
		// not depend on a throttled sweep pass happening to look at the right
		// moment - every reconcile that sees the volume's PersistentVolume
		// stamps it.
		if stamped := observePersistentVolumeForReconcile(ctx, r.ClusterClient, r.Recorder, volume, gcNow(), log); stamped {
			// The stamp wrote to the CR; continue from a fresh copy so the
			// flow below never races its own write.
			if err := r.Get(ctx, req.NamespacedName, volume); err != nil {
				return ctrl.Result{}, client.IgnoreNotFound(err)
			}
		}
	}

	blobMgr, err := r.newBlobManager(volume)
	if err != nil {
		// Issue #316 (KSA-17): an unusable mode can never be
		// reconciled; report it on the CR instead of a naked requeue
		// the waiting CSI RPC cannot see.
		return r.reportInvalidSpec(ctx, volume, err)
	}

	if volume.DeletionTimestamp != nil {
		err := r.reconcileDeleting(ctx, blobMgr, volume)
		return ctrl.Result{}, err
	}

	if kubusanslices.CountNonNil(
		volume.Spec.Type.Block,
		volume.Spec.Type.Filesystem,
	) != 1 {
		return r.reportInvalidSpec(ctx, volume, errors.NewBadRequest("invalid volume type"))
	}

	switch volume.Spec.Contents.ContentsType {
	case v1alpha1.VolumeContentsTypeEmpty:
		if kubusanslices.CountNonNil(
			volume.Spec.Contents.CloneVolume,
			volume.Spec.Contents.CloneSnapshot,
		) != 0 {
			return r.reportInvalidSpec(ctx, volume, errors.NewBadRequest("invalid volume contents"))
		}

	case v1alpha1.VolumeContentsTypeCloneVolume:
		if volume.Spec.Contents.CloneVolume == nil || volume.Spec.Contents.CloneSnapshot != nil {
			return r.reportInvalidSpec(ctx, volume, errors.NewBadRequest("invalid volume contents"))
		}

	case v1alpha1.VolumeContentsTypeCloneSnapshot:
		if volume.Spec.Contents.CloneSnapshot == nil || volume.Spec.Contents.CloneVolume != nil {
			return r.reportInvalidSpec(ctx, volume, errors.NewBadRequest("invalid volume contents"))
		}
	}

	// Issue #316 (KSA-17): a volume group that is absent from a
	// COMPLETED device inventory will never host this volume - say so
	// on the CR so the waiting CreateVolume RPC fails immediately and
	// explained.  An unreadable or incomplete inventory returns the
	// error for a silent retry (see terminal_failure.go).
	if msg, err := vgMissingVerdict(ctx, r.Client, volume.Spec.VgName, time.Now()); err != nil {
		return ctrl.Result{}, err
	} else if msg != "" {
		if err := r.setTerminalFailure(ctx, volume,
			v1alpha1.VolumeConditionFailedReasonVolumeGroupMissing, msg); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// The terminal verdict no longer applies (if there was one): one
	// False transition, then the normal flow.
	if err := r.clearTerminalFailure(ctx, volume); err != nil {
		return ctrl.Result{}, err
	}

	err = r.reconcileNotDeleting(ctx, blobMgr, volume)
	if watch, ok := err.(*util.WatchPending); ok {
		log.Info("reconcile waiting for Watch", "why", watch.Why)
		// Issue #463: never trust the watch alone (the #73/#93 lesson,
		// written for the snapshot controller, applies verbatim here).
		// A live same-name delete/recreate burst swallowed the ThinPoolLv
		// wake events: the parked reconcile - and with it the CSI
		// CreateVolume RPC - waited forever for an event nobody would
		// ever send.  The bounded requeue re-evaluates reality even when
		// the watch stays silent, and a wait that carries its own
		// deadline wakes at the earlier of the two.
		requeue := volumeWatchPendingRequeue
		if watch.RequeueAfter > 0 && watch.RequeueAfter < requeue {
			requeue = watch.RequeueAfter
		}
		return ctrl.Result{RequeueAfter: requeue}, nil
	}
	return ctrl.Result{}, err
}

// volumeWatchPendingRequeue bounds how long a parked volume reconcile may
// wait for its watch event before re-checking reality (issue #463).
var volumeWatchPendingRequeue = 15 * time.Second

func (r *VolumeReconciler) statusUpdate(ctx context.Context, volume *v1alpha1.Volume) error {
	volume.Status.ObservedGeneration = volume.Generation
	return r.Status().Update(ctx, volume)
}

// reportInvalidSpec turns a spec rejection into the terminal
// VolumeConditionFailed verdict the waiting CSI RPC can observe
// (issue #316, KSA-17) and stops the requeue storm: only a spec
// change - or deleting the CR - can fix an invalid spec.
//
// Deleting CRs keep the old plain-error behaviour: their teardown
// belongs to the finalizer flow, and a failure condition on an
// object that is going away explains nothing.
func (r *VolumeReconciler) reportInvalidSpec(ctx context.Context, volume *v1alpha1.Volume, err error) (ctrl.Result, error) {
	if volume.DeletionTimestamp != nil {
		return ctrl.Result{}, err
	}
	if err := r.setTerminalFailure(ctx, volume,
		v1alpha1.VolumeConditionFailedReasonInvalidSpec, err.Error()); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// setTerminalFailure records the definitive failure verdict on the
// Volume, bumping status.observedGeneration to the generation the
// verdict was computed for - that is what makes the condition
// generation-aware for the CSI waits.  An unchanged verdict causes no
// write; note that a spec change alone therefore keeps the stale
// verdict NOT terminal (the observedGeneration check in the CSI
// client), until this reconcile re-reports it for the new generation.
func (r *VolumeReconciler) setTerminalFailure(ctx context.Context, volume *v1alpha1.Volume, reason, message string) error {
	// Issue #484: the verdict names the inventory gauge it was decided
	// from (VolumeGroupMissing; docs/15 "From conditions to metrics"),
	// so `kubectl describe volume` hands over the PromQL selector that
	// proves it.  Reasons without a documented correlation - InvalidSpec
	// explains itself - keep the bare message.
	message = conditions.Message("Volume", v1alpha1.VolumeConditionFailed, reason,
		map[string]string{"vg": volume.Spec.VgName}, message)
	changed := meta.SetStatusCondition(&volume.Status.Conditions, metav1.Condition{
		Type:    v1alpha1.VolumeConditionFailed,
		Status:  metav1.ConditionTrue,
		Reason:  reason,
		Message: message,
	})
	if !changed && volume.Status.ObservedGeneration == volume.Generation {
		return nil
	}
	if err := r.statusUpdate(ctx, volume); err != nil {
		return err
	}
	// Issue #484: the terminal verdict gets its Warning event on the CR
	// so `kubectl describe` tells the story end-to-end.  The event
	// rides the condition transition (changed), not the reconcile: a
	// verdict merely re-observed for a new generation is the same story
	// already told.
	if changed && r.Recorder != nil {
		r.Recorder.Eventf(volume, corev1.EventTypeWarning, v1alpha1.EventReasonTerminalFailure,
			"terminal failure (%s): %s", reason, message)
	}
	return nil
}

// clearTerminalFailure transitions a previously set Failed condition
// back to False once the terminal cause is gone (volume group
// onboarded, spec fixed).  Volumes that never failed are not touched,
// so transient errors alone never make the condition flicker
// (issue #316).
func (r *VolumeReconciler) clearTerminalFailure(ctx context.Context, volume *v1alpha1.Volume) error {
	cond := meta.FindStatusCondition(volume.Status.Conditions, v1alpha1.VolumeConditionFailed)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		return nil
	}
	previous := cond.Reason
	meta.SetStatusCondition(&volume.Status.Conditions, metav1.Condition{
		Type:    v1alpha1.VolumeConditionFailed,
		Status:  metav1.ConditionFalse,
		Reason:  v1alpha1.VolumeConditionFailedReasonReconciling,
		Message: "the terminal failure no longer applies; reconciliation continues",
	})
	if err := r.statusUpdate(ctx, volume); err != nil {
		return err
	}
	// Issue #484: the recovery half of the terminal verdict's story -
	// one Normal event per True->False transition, naming the verdict
	// that was lifted.
	if r.Recorder != nil {
		r.Recorder.Eventf(volume, corev1.EventTypeNormal, v1alpha1.EventReasonRecovered,
			"the terminal failure (%s) no longer applies; reconciliation continues", previous)
	}
	return nil
}
