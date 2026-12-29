// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"

	"github.com/go-logr/logr"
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
	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/common/dm"
	"kubusan.io/kubusan/internal/common/nbd"
	kubusanslices "kubusan.io/kubusan/internal/common/slices"
	"kubusan.io/kubusan/internal/manager/common/thinpoollv"
	"kubusan.io/kubusan/internal/manager/common/util"
	"kubusan.io/kubusan/internal/manager/common/workers"
)

type VolumeNodeReconciler struct {
	client.Client
	Scheme  *runtime.Scheme
	workers *workers.Workers

	// workersOnce guards the lazy initialization in workersFor(), so a
	// reconciler assembled outside SetUpVolumeNodeReconciler (tests)
	// still gets one shared worker registry instead of a nil dereference
	// on the deletion barrier.
	workersOnce sync.Once

	// APIReader reads straight from the API server, bypassing the informer
	// cache. Issue #73: decisions that park a (suspended) consumer device
	// on an export/activation transition must be taken from reality, not
	// from a cached snapshot that predates the releasing edge.
	// Nil falls back to the cached client (unit tests).
	APIReader client.Reader

	// ClusterClient is an uncached, cluster-scoped client used by the
	// stale-attach sweep (issue #44) to read pods in all namespaces and to
	// re-read Volume CRs without cache lag; the manager cache only covers
	// the driver namespace.  Nil disables the sweep (unit tests).
	ClusterClient client.Client

	// recorder emits the Warning ReclaimedStaleAttach events on Volume CRs.
	recorder record.EventRecorder
}

func SetUpVolumeNodeReconciler(mgr ctrl.Manager) error {
	// The stale-attach sweep (issue #44) must judge spec.attachToNodes
	// against pods scheduled on this node in namespaces the driver does not
	// own, which the namespace-scoped manager cache cannot serve.  A
	// dedicated uncached client covers it with point-in-time List calls, so
	// no cross-namespace watch (and no memory cost) is added — the same
	// pattern as the cluster Volume reconciler's ClusterClient.
	clusterClient, err := client.New(mgr.GetConfig(), client.Options{Scheme: mgr.GetScheme()})
	if err != nil {
		return err
	}

	r := &VolumeNodeReconciler{
		Client:        client.NewNamespacedClient(mgr.GetClient(), config.Namespace),
		Scheme:        mgr.GetScheme(),
		workers:       workers.NewWorkers(),
		APIReader:     mgr.GetAPIReader(),
		ClusterClient: clusterClient,
		recorder:      mgr.GetEventRecorderFor("kubusan-volume-node"),
	}

	b := ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: config.MaxConcurrentReconciles}).
		For(&v1alpha1.Volume{}).
		Owns(&v1alpha1.ThinPoolLv{}, builder.MatchEveryOwner). // for ThinBlobManager
		Owns(&v1alpha1.NBDExport{})
	r.workers.SetUpReconciler(b)
	return b.Complete(r)
}

// workersFor returns the background-worker registry, initializing it on
// first use (see workersOnce).  Every Run/Cancel goes through it so all
// work of one reconciler shares a single map.
func (r *VolumeNodeReconciler) workersFor() *workers.Workers {
	r.workersOnce.Do(func() {
		if r.workers == nil {
			r.workers = workers.NewWorkers()
		}
	})
	return r.workers
}

// quiescePopulation is the deletion barrier of the population device
// work (issue #306, KSA-18): it cancels the copy (dd) and zeroing
// (blkdiscard) workers of this exact Volume object (UID-keyed, so a
// same-named recreation is untouchable) and returns WatchPending until
// both are reaped - workers.Cancel is the blocking barrier that makes
// this a teardown guarantee, not a request.
//
// On the node the population label assigns, it then takes the LV out
// of activation (an active shared-VG LV cannot be lvremoved - that is
// the permanent wedge the assessment found; a vanished LV counts as
// clear) and stamps VolumeConditionPopulationQuiesced, the witness the
// cluster's deleting pass waits for before releasing the labels and
// requesting blob removal.  Nodes that do not carry the label must not
// write the witness: they cannot know whether this node's device work
// is quiet.
func (r *VolumeNodeReconciler) quiescePopulation(
	ctx context.Context,
	volume *v1alpha1.Volume,
	labels map[string]string,
) error {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName, "volumeName", volume.Name)

	if err := r.workersFor().Cancel(ddWorkName(volume)); err != nil {
		return err // WatchPending while the dd is being reaped
	}
	if err := r.workersFor().Cancel(blkdiscardWorkName(volume)); err != nil {
		return err // WatchPending while the blkdiscard is being reaped
	}

	if labels[config.PopulationNodeLabel] != config.LocalNodeName {
		// Best effort for a foreign node (issue #306): a volume whose
		// label was already lost - e.g. deleted by a pre-fix cluster
		// controller - would otherwise keep an activation nobody ever
		// takes down again, and lvremove cannot remove it.  A node
		// that cannot see the LV passes (lvmLvGone); a busy one is the
		// holder's own detach flow to resolve - erroring here would
		// only add requeue noise while the cluster waits.
		if volume.Spec.Mode == v1alpha1.VolumeModeLinear {
			if err := r.deactivateLinearForDeletion(volume); err != nil {
				log.Info("could not deactivate the deleting LV from this node", "error", err.Error())
			}
		}
		return nil // not this node's population bookkeeping to close
	}

	if volume.Spec.Mode == v1alpha1.VolumeModeLinear {
		// The population pass - or a life of this manager before the
		// restart that lost the worker map - may have left the LV
		// active; it must not survive into the lvremove, and the
		// witness below may only be stamped from reality.
		if err := r.deactivateLinearForDeletion(volume); err != nil {
			// e.g. the device is still held by an orphaned worker of a
			// previous manager life: error out, the requeue tries again.
			return err
		}
	}

	if !meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionPopulationQuiesced) {
		log.Info("Population device work quiesced for deletion")
		meta.SetStatusCondition(&volume.Status.Conditions, metav1.Condition{
			Type:    v1alpha1.VolumeConditionPopulationQuiesced,
			Status:  metav1.ConditionTrue,
			Reason:  "Quiesced",
			Message: "population device work stopped and device taken down",
		})
		return r.statusUpdate(ctx, volume)
	}
	return nil
}

// deactivateLinearForDeletion takes the Linear LV out of activation on
// this node.  An LV (or its VG) that this node cannot see is already
// clear; anything else - a busy device most of all - is reported so
// the caller can retry.
func (r *VolumeNodeReconciler) deactivateLinearForDeletion(volume *v1alpha1.Volume) error {
	output, err := commands.Lvm("lvchange",
		"--devicesfile", volume.Spec.VgName,
		"--activate", "n",
		volume.Spec.VgName+"/"+volume.Name)
	if err != nil && !lvmLvGone(err, output.Combined) {
		return err
	}
	return nil
}

// +kubebuilder:rbac:groups=kubusan.io,resources=volumes,verbs=get;list;watch;create;update;patch;delete,namespace=kubusan-system
// +kubebuilder:rbac:groups=kubusan.io,resources=volumes/status,verbs=get;update;patch,namespace=kubusan-system

// Ensure that the volume is attached to this node.
// May fail with WatchPending if another reconcile will trigger progress.
// Triggered by CSI NodeStageVolume.
func (r *VolumeNodeReconciler) reconcileThinAttaching(ctx context.Context, volume *v1alpha1.Volume, thinPoolLv *v1alpha1.ThinPoolLv) error {
	oldThinPoolLv := thinPoolLv.DeepCopy()
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	thinLvName := thinpoollv.VolumeToThinLvName(volume.Name)
	thinLvSpec := thinPoolLv.Spec.FindThinLv(thinLvName)
	thinLvStatus := thinPoolLv.Status.FindThinLv(thinLvName)
	if thinLvSpec == nil || thinLvStatus == nil || thinLvSpec.State.Name == v1alpha1.ThinLvSpecStateNameRemoved {
		return errors.NewBadRequest("unexpected missing blob")
	} else {
		thinLvSpec.State.Name = v1alpha1.ThinLvSpecStateNameActive
	}

	sizeBytes := thinLvStatus.SizeBytes
	// Remember whether the dm device survived into this reconcile: if it
	// did not, either this is the first attach or the host rebooted and
	// wiped the volatile device (NF-16, handled below).
	devicePreExisted, _ := commands.PathExistsOnHost(dm.GetDevicePath(volume.Name))

	// The node that owns LV activation: the first interested node, the
	// same claim written to the ThinPoolLv below.
	nodes := thinpoollv.InterestedNodes(ctx, thinPoolLv, volume.Spec.AttachToNodes)

	// Issue #65: the node that Status.ActiveOnNode records as actually
	// holding activation stays at the head of the queue while it is still
	// attached.  Without this, a crashed owner rejoining with a stale
	// attachToNodes entry wins the raw attach order and flips the claim
	// back to itself under the takeover node's live mount.
	nodes = pinActivationOwnerNode(thinPoolLv.Status.ActiveOnNode, nodes)

	// Issue #65: an operator-commanded forced takeover reorders the queue
	// so THIS node claims activation, overriding both the attach order and
	// the clone-source pinning.  The precondition (previous owner powered
	// off/fenced) is the operator's assertion in the annotation; log it
	// loudly because a wrong assertion risks on-storage corruption.  The
	// ActivationForcedTakeover events are emitted (latched, once) by the
	// ThinPoolLv node controller when it stamps ownership.
	if forceTakeoverRequested(volume) {
		if nodes[0] != config.LocalNodeName {
			log.Error(nil, "WARNING: "+forcedTakeoverMessage(thinPoolLv.Spec.ActiveOnNode))
		}
		nodes = forcedClaimNodes(volume, nodes)
	}

	// Issue #60: a node that was an NBD client of an export that is now
	// draining suspended its dm stack and disconnected (reconcileThinNBDCleanup
	// above).  It must RESUME here onto its new path (the local LV once it has
	// claimed activation, or the replacement export) as soon as that path
	// exists -- it must never be parked in a watch-wait while its stack stays
	// suspended, or the consumer's I/O hangs in D state forever.  The
	// activation-handoff invariant ("no node may deactivate the backing device
	// of an export that still has live client I/O paths") is enforced where the
	// device actually goes away -- the export host's reconcileThinNBDCleanup and
	// the thin pool controller's holdForExportDrain -- so this client-side
	// attach path is not gated; gating it livelocked the handoff and left the
	// just-drained stack suspended (issue #60 live failure).  A forced takeover
	// therefore claims without any drain wait here (issue #65).
	//
	// NF-11 crash recovery: if a previous crash wedged the existing lower
	// device (SUSPENDED or zero placeholder table), grow the backing LV
	// and tear it down here so the create/resume flow below rebuilds it
	// from LVM reality.  Runs before dm.Create: a create against the
	// wedged device would be a no-op, leaving the wedge in place.
	//
	// Issue #58 guards: on an NBD client node a suspended/zero lower
	// device is the driver's own stale-export transition (suspend +
	// disconnect above, reconnect + in-place reload below), and while
	// thinLvStatus has outgrown Volume.Status an online expansion is
	// still converging through the watch-driven flow.  Reality-sync must
	// not tear down over either window: live block consumers pin the dm
	// stack and kubelet never re-binds them, so a remove can never
	// deliver a new size — only the in-place table reload below can.
	//
	// The activation hand-off adds a third window: this node has claimed the
	// activation (nodes[0]) while the thin pool controller has not
	// recorded the LV active here yet, i.e. the issue #60 hand-off onto
	// this node is still running.  The stack was just suspended and its
	// NBD lower dropped onto the zero placeholder, and the pod that keeps
	// writing through it has the device open.  Reality-sync must wait
	// out that bounded window: rebuilding here took the device away from
	// the live writer (measured ~13 s of EIO in lab3), and the LV it
	// would rebuild from is still activated on the outgoing owner.
	// dm.Resume at the bottom of this function is the one atomic
	// load + resume --noflush swap that moves the open device onto the
	// local LV, and it runs as soon as the activation is recorded.
	tornDown, repairInPlace, syncErr := realitySyncLower(ctx, volume, thinLvName, sizeBytes, realitySyncOptions{
		NbdClient:        nodes[0] != config.LocalNodeName,
		HandoffPending:   nodes[0] == config.LocalNodeName && !isThinLvActiveOnLocalNode(thinPoolLv, thinLvName),
		ExpansionPending: thinLvStatus.SizeBytes > volume.Status.SizeBytes,
	})
	if syncErr != nil {
		// Issue #73: even the reality-sync wait ("backing LV gone") must
		// carry a bounded guaranteed wake like every other park here.
		if watch, ok := syncErr.(*util.WatchPending); ok && watch.RequeueAfter == 0 {
			return parkedAttach(watch.Why, volume.Name)
		}
		return syncErr
	}
	if tornDown {
		devicePreExisted = false
	}

	if err := dm.Create(ctx, volume.Name, sizeBytes); err != nil {
		return err
	}
	// NF-16 reboot recovery clears the staging symlink after a rebuild, but
	// only while a pod on this node still consumes the volume (issue #65
	// live-run finding): its kubelet retries SetUpDevice, re-stages and
	// converges.  With no local pod, kubelet is running the teardown instead
	// -- e.g. the activation handoff landing on a client node whose kubelet
	// is already unstaging the same volume -- and a device swap plus symlink
	// removal racing UnmountDevice can make kubelet skip NodeUnstageVolume
	// entirely: spec.attachToNodes keeps the stale entry, DeleteVolume
	// answers FailedPrecondition "volume is still staged" and the PV
	// wedges Released.  Uncertainty fails closed: a leftover symlink is
	// harmless (the driver's NodeUnstageVolume removes it), a wrong removal
	// is the wedge.
	if !devicePreExisted {
		consumed, podErr := localPodUsesVolumeHandle(ctx, r.ClusterClient, volume.Name)
		switch {
		case podErr != nil:
			log.Error(podErr, "could not evaluate local pod usage; keeping the block staging symlink")
		case consumed:
			clearStaleBlockStagingSymlink(ctx, volume.Name)
		default:
			log.Info("device rebuilt with no local pod consuming the volume; "+
				"leaving the block staging symlink for kubelet's teardown to unwind",
				"volume", volume.Name)
		}
	}

	// Update the ThinPool activation claims.
	thinPoolLv.Spec.ActiveOnNode = nodes[0]
	if err := thinpoollv.UpdateThinPoolLv(ctx, r.Client, oldThinPoolLv, thinPoolLv); err != nil {
		return err
	}

	var device string
	if thinPoolLv.Spec.ActiveOnNode == config.LocalNodeName {
		// This node claimed activation rights, make sure the claim
		// is honored before actually resuming the dm
		log.Info("Attaching on local node")
		if !isThinLvActiveOnLocalNode(thinPoolLv, thinLvName) {
			// Issue #73: the activation status is written by this node's
			// ThinPoolLv controller; before parking a suspended device on
			// it, re-check the ThinPoolLv against the API so a delivered
			// but uncached (or missed) status update cannot extend the
			// window.
			if freshPool := r.freshThinPoolLv(ctx, thinPoolLv.Name); freshPool != nil &&
				isThinLvActiveOnLocalNode(freshPool, thinLvName) {
				log.Info("thinlv activation already recorded on a direct API read; cached object was stale",
					"thinPoolLv", thinPoolLv.Name)
				thinPoolLv = freshPool
				if thinLvStatus = thinPoolLv.Status.FindThinLv(thinLvName); thinLvStatus != nil {
					sizeBytes = thinLvStatus.SizeBytes
				}
				if thinLvSpec = thinPoolLv.Spec.FindThinLv(thinLvName); thinLvSpec != nil {
					thinLvSpec.State.Name = v1alpha1.ThinLvSpecStateNameActive
				}
			} else {
				return parkedAttach("waiting for thinlv activation", volume.Name)
			}
		}
		// NF-11 reality-sync: a crash during an online expansion can
		// leave the thin LV smaller than the sizes recorded in the CRs
		// (the resize success was recorded before it was durable).  A
		// linear table that exceeds the backing LV makes "dmsetup
		// resume" fail with EINVAL, wedging the SUSPENDED device and
		// every consumer I/O forever, so correct reality first: grow
		// the LV to the demanded size, the same manual step that healed
		// the wedge in the power-loss spike (docs/4-power-failure-spike.md).
		resumeSizeBytes, syncErr := ensureThinLvSize(ctx, volume.Spec.VgName, thinLvName, sizeBytes, volume.Spec.SizeBytes)
		if syncErr != nil {
			return syncErr
		}
		sizeBytes = resumeSizeBytes
		device = devName(volume)
	} else {
		// Another node claimed activation rights, make sure there
		// is an NBD export, and connect to it before resuming the dm
		log.Info("Attaching via NBD client")
		clientDev, clientSize, err := r.attachClientDevice(ctx, volume)
		if err != nil {
			return err
		}
		device = clientDev
		sizeBytes = clientSize
	}
	log.Info("Device ready to attach", "device", device)
	// Issue #596 flush-before-table rule: AUTO-REPAIR's in-place reload
	// heals a device that is wedged AND open -- its queue can still hold
	// writes the consumer was acknowledged for.  That reload must not be
	// the bare load + resume --noflush of dm.Resume (which correctly
	// assumes a prior flushing Suspend() that a crash-wedged stack never
	// had); RepairReloadTables fronts each table swap with a flushing
	// suspend so those writes land instead of vanishing without EIO.
	if repairInPlace {
		if err := dm.RepairReloadTables(ctx, volume.Name, sizeBytes, device, volume.Spec.Type.Block != nil); err != nil {
			return err
		}
	} else if err := dm.Resume(ctx, volume.Name, sizeBytes, device); err != nil {
		return err
	}
	// KSA-05 (issue #300): the resume above reloaded both dm tables, and a
	// table load re-derives the kernel read-only state of the device from
	// the table -- silently clearing the BLKROSET a read-only publish had
	// set on this node's wrapper (internal/csi/node/publish.go,
	// enforceBlockReadOnly).  Re-apply it here, in the same reconcile and
	// before updateStatusAttachedToNodes records this node as attached
	// (which is exactly what CSI NodeStageVolume waits for): the size
	// convergence of a read-only Block volume can no longer leave the
	// device writable behind.  Coverage: this Resume is the only place an
	// ACTIVE device's table is reloaded outside CSI publish -- dm.Suspend
	// reloads only the lower table (the upper keeps its flag), the
	// reality-sync teardown leaves no device to write to until the resume
	// below, and Linear attach is a plain lvchange with no table at all.
	// Takeover and activation hand-off both converge here.
	if err := r.reenforceBlockReadOnly(ctx, volume); err != nil {
		return err
	}
	// The consumer is live again: forget the park progression so the next
	// transition starts waking at the minimum interval.
	attachWake.reset(volume.Name)
	return nil
}

// reenforceBlockReadOnly re-applies the kernel read-only flag on this node's
// device of a read-only Block volume, after the attach flow (re)loaded that
// device's tables (issue #300, finding KSA-05).
//
// The truth source for "read-only on this node" is the Volume CR: the access
// modes come from the StorageClass declaration, and the publish side refuses
// a mixed RW + ROX publication of one Block volume on one node, so
// spec.ReadOnly() cannot contradict what consumers were handed out.  Block
// gating matters the other way too: a Filesystem volume's read-only publish
// is a bind mount, not a device flag, and setting the device read-only under
// a live file system would be an unrequested I/O failure.
//
// Failure is loud and fatal for the reconcile: a read-only volume must never
// stay writable in silence, so the error both keeps NodeStageVolume waiting
// (status.AttachedToNodes is only updated once this returns nil) and raises
// a ReadOnlyEnforceFailed warning event for the operator while the controller
// retries every pass.
func (r *VolumeNodeReconciler) reenforceBlockReadOnly(ctx context.Context, volume *v1alpha1.Volume) error {
	if volume.Spec.Type.Block == nil || !volume.Spec.ReadOnly() {
		return nil
	}
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName, "volumeName", volume.Name)
	device := dm.GetDevicePath(volume.Name)
	if err := commands.SetBlockReadOnly(device); err != nil {
		log.Error(err, "could not re-apply read-only to the volume's device after reloading its tables", "device", device)
		if r.recorder != nil {
			r.recorder.Eventf(volume, corev1.EventTypeWarning, "ReadOnlyEnforceFailed",
				"re-enforcing read-only on %s after a device reload failed: %v; "+
					"the volume may be writable on this node although it is published read-only; "+
					"the node controller keeps retrying", device, err)
		}
		return fmt.Errorf("read-only re-enforcement failed for volume %s on device %s: %w", volume.Name, device, err)
	}
	log.Info("re-applied read-only after reloading the device tables", "device", device)
	return nil
}

// attachClientDevice resolves and connects the NBD client device for a
// volume whose activation lives on another node, and returns the device
// plus the size its tables must be loaded for.  Failures with WatchPending
// mark a transition wait, always carrying a bounded guaranteed wake
// (issue #73).
//
// The export is resolved from reality, not from whatever the informer
// cache last happened to deliver: the named export may be mid-transition
// (drained away or recreated under the same name by the new activation
// node), and a stale Status.NBDExport may coexist with an export that
// already serves this volume.  Only when no live export exists at all do
// we park, so a lost watch event costs seconds, not the 12-18 min
// measured before this fix.
func (r *VolumeNodeReconciler) attachClientDevice(
	ctx context.Context,
	volume *v1alpha1.Volume,
) (string, int64, error) {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	var nbdExport *v1alpha1.NBDExport
	if volume.Status.NBDExport != "" {
		var err error
		nbdExport, err = r.exportGet(ctx, volume.Status.NBDExport, false)
		if err != nil {
			return "", 0, err
		}
		if !exportReady(nbdExport) {
			fresh, err := r.exportGet(ctx, volume.Status.NBDExport, true)
			if err != nil {
				return "", 0, err
			}
			if exportReady(fresh) {
				log.Info("NBD export is ready on a direct API read; cached object was stale",
					"export", volume.Status.NBDExport)
				nbdExport = fresh
			}
		}
	}
	if !exportReady(nbdExport) {
		if live := r.findLiveExport(ctx, volume.Name); exportReady(live) {
			log.Info("found the live NBD export for this volume although the cached status did not name it",
				"export", live.Name, "statusExport", volume.Status.NBDExport)
			nbdExport = live
		} else {
			return "", 0, parkedAttach("waiting for NBD server", volume.Name)
		}
	}

	device, err := nbd.ConnectClient(ctx, r.Client, nbdExport)
	if err != nil {
		// ConnectClient rejects with WatchPending while the export is
		// draining/degraded: bound that wait the same way.
		if watch, ok := err.(*util.WatchPending); ok {
			return "", 0, parkedAttach(watch.Why, volume.Name)
		}
		return "", 0, err
	}
	// Issue #58: an NBD client device takes its size from the server
	// at connect time and never grows afterwards.  If this node
	// inherited a connection made before an expansion (manager pod
	// restart mid-transition leaves the connection, and the export
	// is recreated under the same URI), /dev/nbdN still reports the
	// old size while the export already demands the new one; loading
	// the linear table onto it would loop on EINVAL forever with no
	// event to heal it.  Release the stale connection so the next
	// reconcile connects fresh at the exported size.
	if devBytes, sizeErr := commands.BlockDeviceSize(device); sizeErr == nil &&
		nbdExport.Spec.SizeBytes > devBytes {
		log.Info("NBD client device is smaller than the export; reconnecting for the expanded size",
			"device", device, "deviceBytes", devBytes, "exportSizeBytes", nbdExport.Spec.SizeBytes)
		if err := nbd.DisconnectClient(ctx, r.Client, nbdExport); err != nil {
			return "", 0, err
		}
		return "", 0, parkedAttach("reconnecting stale-size NBD client device", volume.Name)
	} else if sizeErr != nil {
		log.Error(sizeErr, "could not verify the NBD client device size against the export", "device", device)
	}
	return device, nbdExport.Spec.SizeBytes, nil
}

// detachDmBackedLoops is the issue #354 relic sweep seam: forced (every
// detach, see reconcileThinDetaching); the periodic paths - the lockspace
// starter's pass and the lockd lease keeper - use the rate-limited
// commands.MaybeDetachDmBackedLoops instead.  A var so unit tests can
// stub or count the sweep without faking losetup.
var detachDmBackedLoops = commands.DetachDmBackedLoops

// Ensure that the volume is detached from this node.
// Triggered by CSI NodeUnstageVolume.
func (r *VolumeNodeReconciler) reconcileThinDetaching(ctx context.Context, volume *v1alpha1.Volume, thinPoolLv *v1alpha1.ThinPoolLv) error {
	oldThinPoolLv := thinPoolLv.DeepCopy()

	// Issue #354 detach ORDER: a circular loop relic (a /dev/loopN whose
	// backing file is a kubusan dm target of this node - the kubelet
	// globalMap bind the migration handed off through) pins the dm stack
	// against the removal below (dmsetup remove EBUSY, kubelet looping
	// on "UnmapBlockVolume: target is busy") and is the exact stack the
	// next LVM action on this node would scan into.  Release it FIRST;
	// this is the step the maintainers performed by hand to clear the
	// incident (losetup -d, then everything self-healed).
	if released, err := detachDmBackedLoops(); err != nil {
		// Best effort: the sweep must not fail the detach, and the
		// injected global_filter keeps our own scans off loops even
		// while a relic survives this pass.
		log.FromContext(ctx).V(1).Info("loop relic sweep could not run before the dm teardown; continuing",
			"err", err.Error())
	} else if len(released) > 0 {
		log.FromContext(ctx).Info("released circular loop relics before the dm teardown",
			"loops", released, "volume", volume.Name)
	}

	// RemoveForDetach, not Remove: the kernel-6.19 frozen-superblock
	// leak (umount succeeded outside the driver, the device stays open,
	// remove is EBUSY) is a real possibility here, and this flow is the
	// one that has to say what is going on rather than park on a bare
	// "Device or resource busy".  It does NOT recover on its own any
	// more - the automatic thaw cycle was unsafe and never fired; see
	// internal/common/dm/frozen_recovery.go.
	if err := dm.RemoveForDetach(ctx, volume.Name); err != nil {
		return err
	}

	if thinPoolLv.Status.ActiveOnNode != config.LocalNodeName && thinPoolLv.Spec.ActiveOnNode != config.LocalNodeName {
		return nil // it's not attached to this node
	}

	thinLvName := thinpoollv.VolumeToThinLvName(volume.Name)
	thinLvSpec := thinPoolLv.Spec.FindThinLv(thinLvName)
	if len(volume.Spec.AttachToNodes) == 0 && thinLvSpec != nil && thinLvSpec.State.Name == v1alpha1.ThinLvSpecStateNameActive {
		thinLvSpec.State.Name = v1alpha1.ThinLvSpecStateNameInactive
	}
	nodes := thinpoollv.InterestedNodes(ctx, thinPoolLv, volume.Spec.AttachToNodes)

	// Issue #65: keep the claim on the node that Status.ActiveOnNode
	// records as actually holding activation while it is still interested
	// — any other node's detach must not flip it away under the owner's
	// mount.  This detach itself handing the claim on is the point of the
	// flow, so skip the pin exactly when this node is the owner leaving.
	if thinPoolLv.Status.ActiveOnNode != config.LocalNodeName {
		nodes = pinActivationOwnerNode(thinPoolLv.Status.ActiveOnNode, nodes)
	}

	// Issue #60: do NOT gate a detaching node on the activation handoff.
	// This node's dm stack was just torn down (dm.Remove above), so it no
	// longer has a live I/O path: the invariant the handoff protects ("no
	// node deactivates an export's backing while another node maps it") does
	// not apply to a node that is leaving, and the export-host case is
	// already enforced earlier in the same reconcile by
	// reconcileThinNBDCleanup plus the pool controller's holdForExportDrain.
	// Gating the detach here is what regressed NodeUnstageVolume: a detaching
	// client parked on a peer's drain and never reached
	// updateStatusAttachedToNodes(false), so the staging record never cleared
	// and DeleteVolume reported "volume is still staged" (issue #60).

	if len(nodes) == 0 {
		thinPoolLv.Spec.ActiveOnNode = ""
	} else {
		thinPoolLv.Spec.ActiveOnNode = nodes[0]
	}
	if err := thinpoollv.UpdateThinPoolLv(ctx, r.Client, oldThinPoolLv, thinPoolLv); err != nil {
		return err
	}
	if len(volume.Spec.AttachToNodes) == 0 {
		thinLvStatus := thinPoolLv.Status.FindThinLv(thinLvName)
		if thinLvStatus != nil && thinLvStatus.State.Name == v1alpha1.ThinLvStatusStateNameActive {
			return util.NewWatchPending("waiting for thinlv deactivation")
		}
	}
	return nil
}

// Handle any NBD client or server that needs to be cleaned up before
// detaching or migrating a node activation.
func (r *VolumeNodeReconciler) reconcileThinNBDCleanup(ctx context.Context, volume *v1alpha1.Volume, thinPoolLv *v1alpha1.ThinPoolLv, sizeBytes int64) error {
	nbdExport := &v1alpha1.NBDExport{}
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	if volume.Status.NBDExport == "" {
		return nil
	}
	err := r.Get(ctx, types.NamespacedName{Name: volume.Status.NBDExport, Namespace: config.Namespace}, nbdExport)
	if errors.IsNotFound(err) {
		// Issue #86: the export is gone.  Its server had to stop serving
		// it before the finalizer let the CR die, so any connection this
		// node still holds to it is a dead path -- and once the name is
		// cleared below, nothing will ever look it up again (the early
		// return at the top of this function is blind to it from then on,
		// and a manager restart merely inherits it via nbd.Startup()).
		// Quiesce the consumer stack first -- completing/erroreing
		// in-flight I/O against the dm target instead of ripping the
		// device away under it -- then release the dead device.  The
		// attach flow resumes onto the replacement path as soon as one
		// exists, or parks with its bounded wake (issue #73).
		if held := nbd.ExportConnections(volume.Name); len(held) > 0 {
			log.Error(fmt.Errorf("NbdExport %s vanished while this node was still connected to it", volume.Status.NBDExport),
				"AUTO-REPAIR: releasing stale NBD client connection to a deleted export",
				"devices", held)
			if err := dm.Suspend(ctx, volume.Name, volume.Spec.Type.Block != nil); err != nil {
				return err
			}
			nbd.DisconnectExport(volume.Name)
		}
		volume.Status.NBDExport = ""
		err = r.statusUpdate(ctx, volume)
	}
	if err != nil {
		return err
	}

	connected, disconnect, transportDead := nbd.CheckClient(ctx, r.Client, nbdExport)
	if disconnect {
		// Issue #73: a stale cached drain/degraded observation must not
		// (re)suspend a consumer stack that is healthy on the export's
		// current URI -- that ordering flap re-parked consumers whose
		// resume had already succeeded.  Confirm against the API server
		// before suspending; a read failure keeps the original decision
		// (fail toward the #60 drain handshake).
		if fresh, err := r.exportGet(ctx, nbdExport.Name, true); err != nil {
			log.Error(err, "could not re-check the NBD export before client cleanup; proceeding with the cached observation",
				"export", nbdExport.Name)
		} else if fresh == nil {
			// Really gone: CheckClient of a deleted export never asked
			// for a disconnect we should perform.
			disconnect, transportDead = false, false
		} else {
			_, disconnectFresh, deadFresh := nbd.CheckClient(ctx, r.Client, fresh)
			if !disconnectFresh {
				log.Info("NBD export no longer requires a client disconnect on a direct API read; cached object was stale",
					"export", nbdExport.Name)
			}
			disconnect, transportDead = disconnectFresh, deadFresh
			nbdExport = fresh
		}
	}
	if (connected && !slices.Contains(volume.Spec.AttachToNodes, config.LocalNodeName)) || disconnect {
		if err := r.releaseNBDClient(ctx, volume, nbdExport, disconnect && transportDead); err != nil {
			return err
		}
	}

	if nbd.ShouldStopExport(nbdExport, thinpoollv.InterestedNodes(ctx, thinPoolLv, volume.Spec.AttachToNodes), sizeBytes) {
		// Issue #60: the drain handshake serializes an ACTIVATION MOVE.  It
		// only protects a live remote I/O path, so it applies only while
		// another node (not this export host) still has the volume attached.
		// A final teardown -- this node is the last consumer, or the volume
		// is going away -- has no remote path to protect: gating it here is
		// what regressed NodeUnstage/detach into a drain-timeout watch (issue
		// #60).  So request/await the drain only for a real migration; a final
		// teardown tears the export down synchronously.
		servingAnotherNode := kubusanslices.Any(
			thinpoollv.InterestedNodes(ctx, thinPoolLv, volume.Spec.AttachToNodes),
			func(n string) bool { return n != config.LocalNodeName })

		if servingAnotherNode {
			// While the export is still serving a healthy backing device,
			// run the drain handshake first: clients suspend their dm
			// stacks (completing in-flight I/O) and disconnect before the
			// server stops and before this node's thin pool controller may
			// deactivate the backing LV.  A teardown that already started the
			// old abrupt way (spec.path cleared, or a degraded export whose
			// clients are being kicked regardless) keeps its old behavior.
			//
			// Exception: past the drain deadline the handshake must run
			// again even though this very loop has already cleared spec.path
			// (drainHandshakeDue); its dead-client prune is the only thing that drops
			// clients whose nodes die AFTER the first deadline pass, and
			// awaitClientDetach arms its wake exactly back into this code.
			if drainHandshakeDue(nbdExport) {
				if err := awaitActivationDrain(ctx, r.Client, r.APIReader, nbdExport, volume, r.recorder); err != nil {
					return err
				}
			}
		} else if len(nbdExport.Spec.Clients) > 0 {
			// Nobody else is attached: any leftover spec.clients entry belongs
			// to a node that has already detached and will never send a
			// DisconnectClient (its pod is gone; its manager may be too).  The
			// export controller's reconcileDeleting parks forever while
			// spec.clients is non-empty, so drop the stale entries and let the
			// export -- and this node's staging record -- go now.
			log.Info("dropping stale NBD clients on final export teardown",
				"export", volume.Status.NBDExport, "staleClients", nbdExport.Spec.Clients)
			nbdExport.Spec.Clients = nil
			if err := r.Update(ctx, nbdExport); err != nil {
				return err
			}
		}

		log.Info("Cleaning up NBD server", "export", volume.Status.NBDExport)
		if nbdExport.Spec.Path != "" {
			nbdExport.Spec.Path = ""
			if err := r.Update(ctx, nbdExport); err != nil {
				return err
			}
		}
		if len(nbdExport.Spec.Clients) == 0 {
			propagation := client.PropagationPolicy(metav1.DeletePropagationBackground)
			if err := r.Delete(ctx, nbdExport, propagation); err != nil && !errors.IsNotFound(err) {
				return err
			}
			volume.Status.NBDExport = ""
			if err := r.statusUpdate(ctx, volume); err != nil {
				return err
			}
		} else {
			return awaitClientDetach(nbdExport)
		}
	} else if nbdExport.Spec.Host == config.LocalNodeName {
		// Issue #60: the reason to stop this (locally hosted) export went
		// away while a drain was in flight, e.g. the volume was staged on
		// the activation node again.  Retract the drain request so clients
		// may reconnect.
		if err := cancelActivationDrain(ctx, r.Client, nbdExport); err != nil {
			return err
		}
	}
	return nil
}

// releaseNBDClient quiesces this node's consumer stack and disconnects
// it from the export.  transportDead says the disconnect demand came
// from the probe PROVING the connection dead (the issue #86
// AUTO-REPAIR shape of docs/8) rather than from a transition (drain,
// degraded, moved backend).  Issue #645: this is the route live
// self-healing actually takes -- the attach probe in ConnectClient
// never sees the dead cache entry because this cleanup releases it
// first -- so the release counts into
// kubusan_nbd_client_reconnects_total here, after the disconnect
// succeeded (a failed one retries on the next pass and must not count
// twice).  Only a probed-dead release counts: transitions are planned
// events, not transport deaths.  The attach-probe route counts its own
// releases inside nbd (client.go); a connection is released by exactly
// one route, so one dead connection increments exactly once.  The
// KubuSanNBDClientReconnects alert consumes the series.
func (r *VolumeNodeReconciler) releaseNBDClient(
	ctx context.Context,
	volume *v1alpha1.Volume,
	nbdExport *v1alpha1.NBDExport,
	transportDead bool,
) error {
	if transportDead {
		log.FromContext(ctx).Info("AUTO-REPAIR: releasing dead NBD client connection for a fresh reconnect",
			"export", volume.Status.NBDExport)
	} else {
		log.FromContext(ctx).Info("Cleaning up NBD client", "export", volume.Status.NBDExport)
	}
	if err := dm.Suspend(ctx, volume.Name, volume.Spec.Type.Block != nil); err != nil {
		return err
	}
	if err := nbd.DisconnectClient(ctx, r.Client, nbdExport); err != nil {
		return err
	}
	if transportDead {
		nbd.RecordClientReconnect()
	}
	return nil
}

// awaitClientDetach is the wait for the last NBD clients to leave a drained
// export before it is deleted.  This is the wait that a dead client used
// to make infinite.  awaitActivationDrain has already
// pruned every client whose node is provably unhealthy; whatever is left is
// a client on a node that still looked healthy when the deadline fired (or
// a Node the API could not answer for).  Past the deadline the wait is
// re-armed with the deadline itself as a guaranteed wake, so the next pass
// re-checks those nodes instead of sleeping until some unrelated watch
// event arrives -- a node that really died reports NotReady within the next
// pass and is then pruned.
func awaitClientDetach(nbdExport *v1alpha1.NBDExport) error {
	if drainDeadlinePassed(nbdExport) {
		return util.NewWatchPendingAfter(
			"waiting for NBD clients to detach from the drained export", ActivationHandoffTimeout)
	}
	return util.NewWatchPending("waiting for NBD clients to detach")
}

// Handle the creation of any NBD export
func (r *VolumeNodeReconciler) reconcileThinNBDSetup(ctx context.Context, volume *v1alpha1.Volume, thinPoolLv *v1alpha1.ThinPoolLv) error {
	thinLvName := thinpoollv.VolumeToThinLvName(volume.Name)
	thinLvStatus := thinPoolLv.Status.FindThinLv(thinLvName)
	nodes := thinpoollv.InterestedNodes(ctx, thinPoolLv, volume.Spec.AttachToNodes)
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	if !isThinLvActiveOnLocalNode(thinPoolLv, thinLvName) {
		return nil
	}
	if !slices.Contains(nodes, config.LocalNodeName) || len(nodes) == 1 {
		return nil
	}

	name := config.LocalNodeName + "-" + thinpoollv.VolumeToThinLvName(volume.Name)
	if volume.Status.NBDExport == name {
		return nil
	}

	log.Info("setting up NBD export")
	export := &v1alpha1.NBDExport{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: config.Namespace,
			Labels:    config.CommonLabels,
		},
		Spec: v1alpha1.NBDExportSpec{
			Host:      config.LocalNodeName,
			Export:    volume.Name,
			Path:      devName(volume),
			SizeBytes: thinLvStatus.SizeBytes,
		},
	}
	controllerutil.AddFinalizer(export, config.Finalizer)
	if err := controllerutil.SetControllerReference(volume, export, r.Scheme); err != nil {
		return err
	}

	if err := client.IgnoreAlreadyExists(r.Client.Create(ctx, export)); err != nil {
		return err
	}

	volume.Status.NBDExport = name
	return r.statusUpdate(ctx, volume)
}

func isThinLvActiveOnLocalNode(thinPoolLv *v1alpha1.ThinPoolLv, name string) bool {
	thinLvStatus := thinPoolLv.Status.FindThinLv(name)
	return thinLvStatus != nil && thinPoolLv.Status.ActiveOnNode == config.LocalNodeName && thinLvStatus.State.Name == v1alpha1.ThinLvStatusStateNameActive
}

// ensureThinLvSize compares the actual size of the thin LV backing a
// volume against the size its CRs demand and grows the LV when reality
// lags behind the recorded state. An unclean reboot in
// the middle of an online expansion can leave the thin LV at the old
// size while Volume.Status already reports the new one; loading a linear
// table bigger than the backing LV fails with EINVAL, so the node
// controller would loop "dmsetup resume -> Invalid argument" forever and
// wedge every consumer I/O on the suspended device. Growing the LV
// before the tables are (re)loaded lets the normal resume converge —
// exactly the manual lvresize that healed the wedge in the power-loss
// spike. An LV that is bigger than expected is never shrunk (that would
// destroy data); we just keep exposing the smaller recorded size.
// Returns the size the dm tables should be built for. Every repair is
// logged loudly as the first step of the planned reality-sync feature.
func ensureThinLvSize(ctx context.Context, vgName string, lvName string, recordedBytes int64, specBytes int64) (int64, error) {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName, "lv", vgName+"/"+lvName)

	// Never resume with a table smaller than what the Volume CR demands;
	// the recorded (status) size may itself lag behind spec.
	desired := recordedBytes
	if specBytes > desired {
		desired = specBytes
	}

	actualBytes, err := commands.LvmSize(vgName, lvName)
	if err != nil {
		log.Error(err, "reality-sync: could not read backing LV size")
		return 0, err
	}

	switch {
	case actualBytes == desired:
		return desired, nil
	case actualBytes > desired:
		// Bigger backing LV than recorded is safe: the smaller table
		// still loads. Shrinking would destroy data, so only complain.
		log.Error(fmt.Errorf("backing LV %s/%s is %d bytes but only %d bytes are recorded",
			vgName, lvName, actualBytes, desired),
			"reality-sync: AUTO-REPAIR backing LV is larger than recorded; keeping it and exposing the smaller recorded size",
			"recordedBytes", recordedBytes, "specBytes", specBytes)
		return desired, nil
	}

	// actualBytes < desired: grow the LV so that the linear table load can
	// succeed. LvmLvExtendIdempotent tolerates "already large enough".
	log.Error(fmt.Errorf("backing LV %s/%s is %d bytes but %d bytes are recorded",
		vgName, lvName, actualBytes, desired),
		"reality-sync: AUTO-REPAIR growing backing LV before loading dm tables",
		"recordedBytes", recordedBytes, "specBytes", specBytes)
	if _, err := commands.LvmLvExtendIdempotent(
		"--devicesfile", vgName,
		"--size", fmt.Sprintf("%db", desired),
		vgName+"/"+lvName,
	); err != nil {
		log.Error(err, "reality-sync: AUTO-REPAIR failed to grow backing LV")
		return 0, err
	}

	actualBytes, err = commands.LvmSize(vgName, lvName)
	if err != nil {
		return 0, err
	}
	if actualBytes < desired {
		err := fmt.Errorf("backing LV %s/%s is still %d bytes after attempted grow to %d bytes",
			vgName, lvName, actualBytes, desired)
		log.Error(err, "reality-sync: AUTO-REPAIR incomplete")
		return 0, err
	}
	log.Info("reality-sync: backing LV grown to recorded size", "sizeBytes", actualBytes)
	return desired, nil
}

// Update Volume.Status.AttachedToNodes[] from the ThinPoolLv.
func (r *VolumeNodeReconciler) updateStatusAttachedToNodes(ctx context.Context, volume *v1alpha1.Volume, attached bool, thinPoolLv *v1alpha1.ThinPoolLv) error {
	needsUpdate := false
	if attached {
		if !slices.Contains(volume.Status.AttachedToNodes, config.LocalNodeName) {
			volume.Status.AttachedToNodes = append(volume.Status.AttachedToNodes, config.LocalNodeName)
			needsUpdate = true

		}
		thinLvName := thinpoollv.VolumeToThinLvName(volume.Name)
		if isThinLvActiveOnLocalNode(thinPoolLv, thinLvName) {
			thinLvStatus := thinPoolLv.Status.FindThinLv(thinLvName)
			if thinLvStatus.SizeBytes > volume.Status.SizeBytes {
				volume.Status.SizeBytes = thinLvStatus.SizeBytes
				needsUpdate = true
			}
		}
	} else {
		if slices.Contains(volume.Status.AttachedToNodes, config.LocalNodeName) {
			volume.Status.AttachedToNodes = kubusanslices.RemoveAll(volume.Status.AttachedToNodes, config.LocalNodeName)
			needsUpdate = true
		}
	}

	if needsUpdate {
		if err := r.statusUpdate(ctx, volume); err != nil {
			return err
		}
	}
	return nil
}

func devName(volume *v1alpha1.Volume) string {
	return "/dev/" + volume.Spec.VgName + "/" + thinpoollv.VolumeToThinLvName(volume.Name)
}

type ddWork struct {
	targetPathOnHost string
	sourcePathOnHost string

	// preWipeBytes is the size of the target device to zero out before
	// copying, or 0 to copy without wiping.  Linear
	// targets pass their full size; see wipeTarget.
	preWipeBytes int64
}

// zeroRange zeroes the byte range [offset, offset+length) of a device.
// It is the single sanitization primitive shared by both Linear wipe
// call sites - the clone/restore pre-wipe (ddWork.wipeTarget) and the
// Block tail pass (blkdiscardWork) - so both honour the same guarantee
// on the same devices.
//
// blkdiscard --zeroout is the fast path, matching each call site's
// historical command: it guarantees zeros on readback (a bare discard
// could leave stale bytes on a device without deterministic-read-zeroes
// discard), and because post-discard reads return zeros, the sparse
// copies stay both fast and safe.  --offset is passed only when
// non-zero (the pre-wipe always starts at 0 and never passed it, and a
// tail pass at offset 0 starts at the same byte blkdiscard defaults
// to); no --length, because both call sites wipe a range that ends at
// the end of the device, which is where blkdiscard stops on its own -
// callers must pass length == deviceSize - offset to keep the dd
// fallback exactly as wide as this implicit end.
//
// Devices without discard/write-zeroes support fail blkdiscard; fall
// back to writing zeros with dd.  (Before this primitive existed, only
// the pre-wipe fell back - the tail pass failed the work outright, so
// the same "allocation is zeroed" guarantee silently held on one path
// and not the other.)  The dd range must be exact: dd skips `seek`
// output blocks before writing `count` blocks, so the block size has to
// divide both offset and length.  LV sizes and safe-offset values are
// multiples of the VG extent size (4 MiB by default, 512 bytes at
// minimum), so bs=512 always divides; bs=1M is preferred when it
// divides exactly, and count must be exact: writing past the end of a
// block device fails the wipe.
func zeroRange(ctx context.Context, log logr.Logger, device string, offset, length int64) error {
	if length <= 0 {
		return nil
	}
	args := []string{"blkdiscard", "--zeroout"}
	if offset > 0 {
		args = append(args, "--offset", strconv.FormatInt(offset, 10))
	}
	args = append(args, device)
	log.Info("blkdiscard zeroing device range",
		"device", device, "offset", offset, "length", length, "command", args)
	_, err := commands.RunOnHostContext(ctx, args...)
	if err == nil {
		return nil
	}
	log.Info("blkdiscard failed, falling back to dd of=/dev/zero",
		"device", device, "error", err.Error())

	blockSize := int64(1024 * 1024)
	if offset%blockSize != 0 || length%blockSize != 0 {
		blockSize = 512
	}
	ddArgs := []string{"dd", "if=/dev/zero", "of=" + device,
		"bs=" + strconv.FormatInt(blockSize, 10)}
	if offset > 0 {
		ddArgs = append(ddArgs, "seek="+strconv.FormatInt(offset/blockSize, 10))
	}
	ddArgs = append(ddArgs,
		"count="+strconv.FormatInt(length/blockSize, 10),
		"conv=fsync",
	)
	_, err = commands.RunOnHostContext(ctx, ddArgs...)
	return err
}

// wipeTarget zeroes the whole target device before the sparse copy.
//
// The copy below uses conv=sparse and skips zero blocks in the SOURCE.
// Without a pre-wipe, the target LV keeps whatever bytes it held from a
// previous tenant exactly where the source had zeros - inside the copied
// range, which the [sourceSize, targetSize) tail wipe of
// reconcileLinearPopulating never covers.
//
// The zeroing itself is the shared zeroRange primitive: blkdiscard
// --zeroout fast path, dd zero-fill fallback for devices without
// discard support.
//
// The wipe lives inside the dd work item so that a retry - workers.Run
// re-invokes the whole work after an error or a manager restart - always
// re-zeros before re-copying.  safe-offset stays 0 until a full copy
// lands, so a re-run can never touch bytes that were already exposed.
func (w *ddWork) wipeTarget(ctx context.Context, log logr.Logger) error {
	log.Info("Zeroing target LV before sparse copy", "targetPathOnHost", w.targetPathOnHost, "bytes", w.preWipeBytes)
	return zeroRange(ctx, log, w.targetPathOnHost, 0, w.preWipeBytes)
}

func (w *ddWork) Run(ctx context.Context) error {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	if w.preWipeBytes > 0 {
		if err := w.wipeTarget(ctx, log); err != nil {
			log.Error(err, "target wipe failed")
			return err
		}
	}

	log.Info("Starting to populate new volume", "sourcePathOnHost", w.sourcePathOnHost, "targetPathOnHost", w.targetPathOnHost)
	_, err := commands.RunOnHostContext(
		ctx,
		"dd",
		"if="+w.sourcePathOnHost,
		"of="+w.targetPathOnHost,
		"bs=1M",
		"conv=fsync,nocreat,sparse",
	)
	if err != nil {
		log.Error(err, "dd failed")
		return err
	}

	// To test long-running operations: _, err := commands.RunOnHostContext(ctx, "sleep", "30")
	log.Info("Finished populating new volume", "sourcePathOnHost", w.sourcePathOnHost, "targetPathOnHost", w.targetPathOnHost)
	return nil
}

// ddWorkName is the registry key of the copy work of THIS Volume
// object.  The key carries the object's UID, not just its name
// (issue #306, KSA-18): a recreation under the same name must never
// adopt the previous object's live worker (workers.Run would wait on
// it - or worse, complete its own population from its done-result
// without ever copying), and a deletion must never cancel work that
// belongs to the new object.
func ddWorkName(volume *v1alpha1.Volume) string {
	return "dd-" + volume.Name + "/" + string(volume.UID)
}

// Populate an activated destination volume from a snapshot source, and
// return its size.  preWipeBytes > 0 zeroes that many bytes of the target
// before the copy (Linear targets, see ddWork.wipeTarget); pass 0 where the
// target provably reads back zeros in untouched areas.
//
// Callers must only invoke this for a Volume that is NOT being deleted:
// Reconcile cancels and reaps the population workers of a deleting
// Volume before the population branch is reachable (issue #306).
func (r *VolumeNodeReconciler) reconcileSourcePopulating(ctx context.Context, volume *v1alpha1.Volume, targetPathOnHost string, preWipeBytes int64) (int64, error) {
	if volume.Spec.Contents.ContentsType == v1alpha1.VolumeContentsTypeEmpty {
		return 0, errors.NewBadRequest("unexpected empty source")
	}

	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	// Cross-VG cloning is not supported, so it's safe to use the target Volume's VG
	vgName := volume.Spec.VgName
	sourceLv := thinpoollv.VolumeToThinLvName("clone-" + volume.Name)
	sourcePathOnHost := "/dev/" + vgName + "/" + sourceLv

	// We should only reach here on node where data source is already activated

	if exists, _ := commands.PathExistsOnHost(sourcePathOnHost); !exists {
		log.Info("Source path does not exist on host", "path", sourcePathOnHost)
		// Issue #611 root fix: the cluster now labels the population
		// node with the node where the source blob is activated
		// (LinearBlobManager.ActivateBlobForCloneTarget), so this
		// branch should be unreachable for its historical cause.  It
		// must nevertheless never loop silently (issue #611 fix
		// direction, deferred hardening): after BOUNDED retries
		// (counted per Volume UID in the reconciler, e.g. 5), stamp
		// VolumeConditionAbnormal (Reason "MissingSourceMount") and
		// emit one latched Warning event, then continue at a slow
		// bounded requeue (issue #73 parkedAttach pattern) instead of
		// the error-backoff loop - the source pool can still hand its
		// activation to this node, and then the copy must resume.
		// A unit test for this needs a seam over
		// commands.PathExistsOnHost (plain os.Stat under
		// /proc/1/root today); fakeexec covers exec'd commands only.
		return 0, errors.NewBadRequest("unexpected missing source mount")
	}
	if exists, _ := commands.PathExistsOnHost(targetPathOnHost); !exists {
		log.Info("Target path does not exist on host", "path", targetPathOnHost)
		return 0, errors.NewBadRequest("unexpected missing destination mount")
	}

	work := &ddWork{
		sourcePathOnHost: sourcePathOnHost,
		targetPathOnHost: targetPathOnHost,
		preWipeBytes:     preWipeBytes,
	}

	err := r.workersFor().Run(ddWorkName(volume), volume, work)
	if err != nil {
		return 0, err
	}
	return commands.LvmSize(vgName, sourceLv)
}

// Populate a Thin volume from a snapshot source.
func (r *VolumeNodeReconciler) reconcileThinPopulating(ctx context.Context, volume *v1alpha1.Volume) error {
	// Empty volumes were done as no-op in cluster reconcile.
	// No pre-wipe: a thin target is a fresh thin LV and unprovisioned
	// blocks read back as zeros (the dm-thin guarantee that pool
	// provisioning rests on), so a skipped sparse block exposes nothing.
	_, err := r.reconcileSourcePopulating(ctx, volume, devName(volume), 0)
	return err
}

type blkdiscardWork struct {
	device string
	offset int64
	// size is the device size in bytes; the wipe covers
	// [offset, size).  It is only needed to keep the dd fallback of
	// zeroRange exactly as wide as the range blkdiscard zeroes to the
	// end of the device.
	size int64
}

// Run zeroes the [offset, size) tail of the device.  Like the pre-wipe
// (ddWork.wipeTarget) it rides in a work item, so a retried reconcile
// re-zeros the same range; zeroing is idempotent, so re-running after a
// partial pass or a manager restart is safe.  zeroRange gives this pass
// the same dd fallback the pre-wipe always had (issue #327).
func (w *blkdiscardWork) Run(ctx context.Context) error {
	log := log.FromContext(ctx)
	return zeroRange(ctx, log, w.device, w.offset, w.size-w.offset)
}

// Returns a unique name for a blkdiscard work item.  Like the copy
// work (ddWorkName), the key carries the object's UID so a recreation
// under the same name can never share the worker (issue #306).
func blkdiscardWorkName(volume *v1alpha1.Volume) string {
	return "blkdiscard/" + volume.Spec.VgName + "/" + volume.Name + "/" + string(volume.UID)
}

// Populate a Linear volume from any source.
//
// Callers must only invoke this for a Volume that is NOT being deleted:
// Reconcile cancels and reaps the population workers of a deleting
// Volume before the population branch is reachable, and this function's
// first LVM step ACTIVATES the LV (issue #306).
func (r *VolumeNodeReconciler) reconcileLinearPopulating(ctx context.Context, volume *v1alpha1.Volume) error {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	// Activate so that the node reconciler can run dd and/or blkdiscard.
	_, err := commands.Lvm("lvchange",
		"--devicesfile", volume.Spec.VgName,
		"--activate", "ey",
		volume.Spec.VgName+"/"+volume.Name)
	if err != nil {
		return err
	}

	targetPathOnHost := "/dev/" + volume.Spec.VgName + "/" + volume.Name
	LvmLvKeySafeOffset := config.Domain + "/safe-offset"
	offset, err := commands.LvmLvGetCounter(volume.Spec.VgName, volume.Name, LvmLvKeySafeOffset)
	if err != nil {
		return err
	}
	log.Info("populating linear volume", "offset", offset)

	// Populate the data, but only if it has not yet been populated.
	if volume.Spec.Contents.ContentsType != v1alpha1.VolumeContentsTypeEmpty && offset == 0 {
		log.Info("populating linear volume from source")
		// The copy uses conv=sparse and skips zero blocks in the
		// source, which would otherwise leave the LV's previous tenant's
		// bytes visible inside the copied range.  Hand the copy work a
		// full zero-fill of the target first (ddWork.wipeTarget); the
		// wipe rides along with the copy so a retried reconcile re-runs
		// wipe+copy as one unit while safe-offset is still 0.
		// UnsafeFast is the documented opt-out of every wipe guarantee,
		// so it skips the pre-wipe too.
		var preWipeBytes int64
		if volume.Spec.WipePolicy != v1alpha1.VolumeWipePolicyUnsafeFast {
			preWipeBytes, err = commands.LvmSize(volume.Spec.VgName, volume.Name)
			if err != nil {
				return err
			}
		}
		offset, err = r.reconcileSourcePopulating(ctx, volume, targetPathOnHost, preWipeBytes)
		if err != nil {
			return err
		}

		_, err = commands.LvmLvUpdateCounterIfLower(volume.Spec.VgName, volume.Name, LvmLvKeySafeOffset, offset)
		if err != nil {
			return err
		}
	}

	// Linear volumes contain the previous contents of the disk, which can
	// be an information leak if multiple users have access to the same
	// Volume Group. Zero the LV to avoid security issues.  Filesystems,
	// or an explicit UnsafeFast wipe policy, can skip this wipe.
	// (Clones and restores from a source get an additional full-LV
	// pre-wipe before dd, so their copied range is covered
	// whatever this tail pass skips.)
	//
	// We track how much of the image has been zeroed and then
	// exposed to the user with a counter tag, in order to support
	// image expansion.  We must never touch an offset prior to
	// the stored value, and must never expose the image to the
	// user while the stored value is less than the lv size.
	if volume.Spec.Type.Block != nil {
		sizeBytes, err := commands.LvmSize(volume.Spec.VgName, volume.Name)
		if err != nil {
			return err
		}

		if offset < sizeBytes && volume.Spec.WipePolicy != v1alpha1.VolumeWipePolicyUnsafeFast {
			log.Info("populating linear volume with zeroes")
			work := &blkdiscardWork{
				device: targetPathOnHost,
				offset: offset,
				size:   sizeBytes,
			}
			if err := r.workersFor().Run(blkdiscardWorkName(volume), volume, work); err != nil {
				return err
			}
		}

		_, err = commands.LvmLvUpdateCounterIfLower(volume.Spec.VgName, volume.Name, LvmLvKeySafeOffset, sizeBytes)
		if err != nil {
			return err
		}
	}

	log.Info("done populating linear volume")
	_, err = commands.Lvm("lvchange",
		"--devicesfile", volume.Spec.VgName,
		"--activate", "n",
		volume.Spec.VgName+"/"+volume.Name)
	return err
}

func (r *VolumeNodeReconciler) reconcileThin(ctx context.Context, volume *v1alpha1.Volume) error {
	thinPoolLv := &v1alpha1.ThinPoolLv{}

	if err := r.Get(ctx, types.NamespacedName{Name: volume.Name, Namespace: config.Namespace}, thinPoolLv); err != nil {
		if volume.DeletionTimestamp != nil {
			return client.IgnoreNotFound(err)
		}
		return err
	}

	thinLvName := thinpoollv.VolumeToThinLvName(volume.Name)
	thinLvStatus := thinPoolLv.Status.FindThinLv(thinLvName)
	if thinLvStatus == nil {
		if volume.DeletionTimestamp != nil && !slices.Contains(volume.Status.AttachedToNodes, config.LocalNodeName) {
			return nil
		}
		return errors.NewBadRequest("unexpected missing blob")
	}
	if err := r.reconcileThinNBDCleanup(ctx, volume, thinPoolLv, thinLvStatus.SizeBytes); err != nil {
		// Online expansion of a volume with NBD clients (issue #26):
		// the backing thin LV is already grown (thinLvStatus says so)
		// and only the stale-size export still holds old-size clients.
		// Their detach, the export recreate and this node's dm reload
		// are watch-driven and idempotent, so do not make
		// ControllerExpandVolume wait for them: publish the new size
		// now.  Consumers tolerate the remaining window — kubelet's
		// NodeExpandVolume retries until the local device has caught
		// up (FailedPrecondition) — while the resizer's expansion
		// operation completes without a deadline on secondary nodes.
		_, pending := err.(*util.WatchPending)
		if pending &&
			volume.DeletionTimestamp == nil &&
			slices.Contains(volume.Spec.AttachToNodes, config.LocalNodeName) &&
			slices.Contains(volume.Status.AttachedToNodes, config.LocalNodeName) &&
			thinLvStatus.SizeBytes > volume.Status.SizeBytes &&
			isThinLvActiveOnLocalNode(thinPoolLv, thinLvName) {
			log.FromContext(ctx).Info("publishing expanded size while NBD clients detach from the stale export",
				"volume", volume.Name, "sizeBytes", thinLvStatus.SizeBytes)
			if updateErr := r.updateStatusAttachedToNodes(ctx, volume, true, thinPoolLv); updateErr != nil {
				return updateErr
			}
		}
		return err
	}

	var attached bool
	var err error
	if volume.DeletionTimestamp == nil && slices.Contains(volume.Spec.AttachToNodes, config.LocalNodeName) {
		err = r.reconcileThinAttaching(ctx, volume, thinPoolLv)
		attached = true
	} else {
		err = r.reconcileThinDetaching(ctx, volume, thinPoolLv)
		attached = false
	}

	if err != nil {
		return err
	}

	if err := r.updateStatusAttachedToNodes(ctx, volume, attached, thinPoolLv); err != nil {
		return err
	}

	if err := r.reconcileThinNBDSetup(ctx, volume, thinPoolLv); err != nil {
		return err
	}

	return nil
}

func (r *VolumeNodeReconciler) reconcileLinear(ctx context.Context, volume *v1alpha1.Volume) error {
	return r.reconcileLinearProbed(ctx, volume, commands.PathExistsOnHost)
}

// reconcileLinearProbed is reconcileLinear with the host device-tree probe
// injected, so unprivileged unit tests can pretend the LV device is active
// (PathExistsOnHost consults /proc/1/root and cannot see test fixtures).
func (r *VolumeNodeReconciler) reconcileLinearProbed(
	ctx context.Context,
	volume *v1alpha1.Volume,
	pathExists func(string) (bool, error),
) error {
	shouldBeActive := volume.DeletionTimestamp == nil && slices.Contains(volume.Spec.AttachToNodes, config.LocalNodeName)
	isActiveInStatus := slices.Contains(volume.Status.AttachedToNodes, config.LocalNodeName)

	path := fmt.Sprintf("/dev/%s/%s", volume.Spec.VgName, volume.Name)
	isActuallyActive, err := pathExists(path)
	if err != nil {
		return err
	}

	if shouldBeActive && !isActuallyActive {
		// activate LVM LV on local node

		_, err := commands.Lvm(
			"lvchange",
			"--devicesfile", volume.Spec.VgName,
			"--activate", "sy",
			fmt.Sprintf("%s/%s", volume.Spec.VgName, volume.Name),
		)
		if err != nil {
			return err
		}
		isActuallyActive = true
	} else if !shouldBeActive && isActuallyActive {
		// deactivate LVM LV from local node

		output, err := commands.Lvm(
			"lvchange",
			"--devicesfile", volume.Spec.VgName,
			"--activate", "n",
			fmt.Sprintf("%s/%s", volume.Spec.VgName, volume.Name),
		)
		if err != nil {
			if !lvmLvGone(err, output.Combined) {
				return err
			}
			// NF-13: the LV was removed from storage out-of-band.
			// There is nothing left to deactivate; report reality so
			// Status.AttachedToNodes[] drains and a Volume waiting
			// for it (typically deletion) can progress instead of
			// erroring out here forever.
			log.FromContext(ctx).Info("LV is already gone from storage; treating deactivation as complete",
				"lv", fmt.Sprintf("%s/%s", volume.Spec.VgName, volume.Name))
		}
		isActuallyActive = false
	}

	// update status to reflect reality if necessary

	if !isActiveInStatus && isActuallyActive {
		volume.Status.AttachedToNodes = append(volume.Status.AttachedToNodes, config.LocalNodeName)
	} else if isActiveInStatus && !isActuallyActive {
		volume.Status.AttachedToNodes = kubusanslices.RemoveAll(volume.Status.AttachedToNodes, config.LocalNodeName)
	} else {
		return nil // done, no need to update Status
	}

	err = r.statusUpdate(ctx, volume)
	return err
}

func (r *VolumeNodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// TODO: Avoid running while the cluster-wide Volume controller or another instance of the node-local Volume
	// controller is reconciling the same Volume, OR make sure that there are no races.

	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	log.Info("VolumeNodeReconciler entered")
	defer log.Info("VolumeNodeReconciler exited")

	volume := &v1alpha1.Volume{}
	if err := r.Get(ctx, req.NamespacedName, volume); err != nil {
		if errors.IsNotFound(err) {
			// The reconciler sees every Volume deletion here (the watch
			// event enqueues exactly this name): once the CR is gone and
			// no mount of it is left on this host, forget its quiesce
			// state so per-volume memory cannot outlive the volume.
			evictQuiesceStateIfGone(req.Name, productionFreezeOps)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// NF-16 / issue #44: piggyback the stale-attach sweep on this reconcile.
	// It runs at most once per staleAttachScanInterval per node and never
	// fails the volume reconcile.  When it still has pending observations it
	// returns how long until the next pass is due, so a wedged volume gets
	// its confirming second look even when nothing else generates events.
	nextSweep := maybeSweepStaleAttach(ctx, r.Client, r.ClusterClient, r.recorder)
	withSweepRequeue := func(res ctrl.Result, err error) (ctrl.Result, error) {
		if err == nil && res.RequeueAfter == 0 && nextSweep > 0 {
			res.RequeueAfter = nextSweep
		}
		return res, err
	}

	labels := volume.GetLabels()

	// KSA-18 (issue #306): a Volume on its way out stops its
	// population device work before anything else - whether or not the
	// population label still points at this node, because the cluster
	// deletes that label in its deleting pass and the node would then
	// have no entry left into the stop path.  The workers are keyed by
	// the object's UID, so this reaps THIS object's work and never a
	// same-named recreation's.  WatchPending until the goroutines are
	// reaped; nothing device-facing runs meanwhile.

	if volume.DeletionTimestamp != nil {
		err := r.quiescePopulation(ctx, volume, labels)
		if err != nil {
			if watch, ok := err.(*util.WatchPending); ok {
				log.Info("reconcile waiting for population workers to be reaped", "why", watch.Why)
				return withSweepRequeue(ctrl.Result{}, nil)
			}
			return withSweepRequeue(ctrl.Result{}, err)
		}
	}

	// perform data population

	if volume.DeletionTimestamp == nil &&
		meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionLvCreated) &&
		!meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionDataSourceCompleted) &&
		labels != nil && labels[config.PopulationNodeLabel] == config.LocalNodeName {
		var err error

		switch volume.Spec.Mode {
		case v1alpha1.VolumeModeThin:
			err = r.reconcileThinPopulating(ctx, volume)
		case v1alpha1.VolumeModeLinear:
			err = r.reconcileLinearPopulating(ctx, volume)
		default:
			err = errors.NewBadRequest("invalid volume mode for data population")
		}

		if err != nil {
			if watch, ok := err.(*util.WatchPending); ok {
				log.Info("reconcile waiting for Watch during data population", "why", watch.Why)
				return withSweepRequeue(ctrl.Result{}, nil) // wait until Watch triggers
			}
			return withSweepRequeue(ctrl.Result{}, err)
		}

		// signal to the cluster controller that data population is done

		condition := metav1.Condition{
			Type:    v1alpha1.VolumeConditionDataSourceCompleted,
			Status:  metav1.ConditionTrue,
			Reason:  "Completed",
			Message: "population from data source completed",
		}
		if meta.SetStatusCondition(&volume.Status.Conditions, condition) {
			if err := r.statusUpdate(ctx, volume); err != nil {
				return withSweepRequeue(ctrl.Result{}, err)
			}
		}
	}

	// check if ready for operation

	if !meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionAvailable) {
		return withSweepRequeue(ctrl.Result{}, nil)
	}

	var err error

	switch volume.Spec.Mode {
	case v1alpha1.VolumeModeThin:
		err = r.reconcileThin(ctx, volume)
	case v1alpha1.VolumeModeLinear:
		err = r.reconcileLinear(ctx, volume)
	default:
		err = errors.NewBadRequest("invalid volume mode")
	}

	// Quiesce (issue #97): make this node's mount match the freeze
	// request on its status - freeze while a live request lists us,
	// revert otherwise.  This runs on EVERY pass, whatever the device
	// flow above decided: the expired-request thaw,
	// the released-request thaw and the deadline wake-up are what make
	// the freeze window bounded, and a broken or pending device path
	// must not postpone them.  Only starting a NEW freeze is gated on
	// the device flow having settled.  The wake this returns keeps the
	// auto-thaw watchdog armed even without watch events.
	if wake := r.ensureQuiesceState(ctx, volume, productionFreezeOps, err == nil); wake > 0 {
		if nextSweep == 0 || wake < nextSweep {
			nextSweep = wake
		}
	}

	if watch, ok := err.(*util.WatchPending); ok {
		log.Info("reconcile waiting for Watch", "why", watch.Why)
		// withSweepRequeue keeps a deadline requeue requested by the
		// waiting code (issue #60 drain timeouts).
		return withSweepRequeue(watchPendingResult(watch), nil)
	}

	return withSweepRequeue(ctrl.Result{}, err)
}

func (r *VolumeNodeReconciler) statusUpdate(ctx context.Context, volume *v1alpha1.Volume) error {
	volume.Status.ObservedGeneration = volume.Generation
	return r.Status().Update(ctx, volume)
}

// defaultKubeletRoot is the host location of the kubelet's data directory.
// The node controller manager container does not mount it, so access goes
// through the host's root file system as visible via hostPID, the same way
// commands.PathExistsOnHost reaches the host.
const defaultKubeletRoot = "/var/lib/kubelet"

// localPodUsesVolumeHandle answers whether any pod scheduled on this node
// references the CSI volume handle (our Volume CR name) through its bound
// PV.  It shares the issue #44 sweep's authoritative chain; callers must
// fail closed on error (treat as "in use").
func localPodUsesVolumeHandle(ctx context.Context, clusterClient client.Client, volumeName string) (bool, error) {
	if clusterClient == nil {
		return true, nil // no cluster-wide view: assume in use
	}
	used, err := staleAttachUsedHandles(ctx, clusterClient)
	if err != nil {
		return false, err
	}
	return used[volumeName], nil
}

// clearStaleBlockStagingSymlink deletes a stale block-volume staging symlink
// left behind by a host reboot.  Callers must gate it on local pod
// consumption (see the call site in reconcileThinAttaching and issue #65):
// removing it from under a running kubelet teardown wedges unstage.
//
// NodeStageVolume stages a raw block volume by replacing kubelet's staging
// directory with a symlink to the volatile /dev/mapper device.  After a host
// reboot the dm device is gone but the symlink survives, so kubelet's
// MkdirAll of the staging path fails with "not a directory" *before* it ever
// calls NodeStageVolume again: the driver never gets a chance to re-stage and
// the pod wedges forever.  Once this reconcile (re)builds the device, delete
// the symlink that points at our own device path; kubelet's endless
// SetUpDevice retries then recreate the directory and stage normally.
// Anything else found at the staging path (nothing, a directory, a mount
// point, or a symlink to another target) is left untouched.
func clearStaleBlockStagingSymlink(ctx context.Context, volumeName string) {
	// kubelet derives the staging directory name from the CSI volume
	// handle, which is our Volume name.
	hostStagingPath := filepath.Join(defaultKubeletRoot, "plugins/kubernetes.io/csi/volumeDevices/staging", volumeName)
	containerStagingPath := filepath.Join("/proc/1/root", hostStagingPath)
	clearStaleBlockStagingSymlinkAt(log.FromContext(ctx), containerStagingPath, dm.GetDevicePath(volumeName))
}

// clearStaleBlockStagingSymlinkAt is the testable core of
// clearStaleBlockStagingSymlink: stagingPath is a path already reachable from
// inside the container (e.g. via the /proc/1/root prefix).
func clearStaleBlockStagingSymlinkAt(log logr.Logger, stagingPath, devicePath string) {
	fileInfo, err := os.Lstat(stagingPath)
	if err != nil {
		return // nothing there, or unreadable: nothing safe to do
	}
	if fileInfo.Mode()&os.ModeSymlink == 0 {
		return // kubelet's fresh directory or a mount point, leave alone
	}
	target, err := os.Readlink(stagingPath)
	if err != nil {
		return
	}
	if target != devicePath {
		return // not our symlink, leave alone
	}
	if err := os.Remove(stagingPath); err != nil && !os.IsNotExist(err) {
		log.Error(err, "failed to remove stale block staging symlink", "path", stagingPath)
		return
	}
	log.Info("removed stale block staging symlink after device rebuild; kubelet will re-stage", "path", stagingPath)
}
