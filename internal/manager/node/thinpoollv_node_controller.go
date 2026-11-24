// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubesan.io/kubesan/api/v1alpha1"
	"kubesan.io/kubesan/internal/common/commands"
	"kubesan.io/kubesan/internal/common/config"
	"kubesan.io/kubesan/internal/common/dm"
	kubesanslices "kubesan.io/kubesan/internal/common/slices"
	"kubesan.io/kubesan/internal/manager/common/thinpoollv"
	"kubesan.io/kubesan/internal/manager/common/util"
	"kubesan.io/kubesan/internal/manager/node/autoextend"
)

type ThinPoolLvNodeReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// APIReader reads straight from the API server, bypassing the informer
	// cache. updateActivationStatus uses it so an ownership decision is
	// never taken from a snapshot that still shows the pre-handoff claim.
	APIReader client.Reader

	// recorder emits events on ThinPoolLv objects for the autoextend
	// manager (Warning ThinPoolFull / Normal ThinPoolExtended).
	recorder record.EventRecorder

	// autoextend polls usage of thin pools active on this node and grows
	// them in-driver instead of relying on the host's dmeventd thin plugin
	// (which RHCOS does not ship). See the autoextend package docs.
	autoextend *autoextend.Manager
}

func SetUpThinPoolLvNodeReconciler(mgr ctrl.Manager) error {
	r := &ThinPoolLvNodeReconciler{
		Client:    client.NewNamespacedClient(mgr.GetClient(), config.Namespace),
		APIReader: mgr.GetAPIReader(),
		Scheme:    mgr.GetScheme(),
		recorder:  mgr.GetEventRecorderFor("kubesan-thinpoollv-node"),
	}

	ops := lvmPoolOps{}
	r.autoextend = autoextend.NewManager(autoextend.ConfigFromEnv(), ops, ops, r)

	// KubeSAN VGs use their own LVM profile to avoid interfering with the
	// system-wide lvm.conf configuration. This profile is hardcoded here and is
	// put in place before creating LVs that get their configuration from the
	// profile.

	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: config.MaxConcurrentReconciles}).
		For(&v1alpha1.ThinPoolLv{}).
		Complete(r)
}

// +kubebuilder:rbac:groups=kubesan.io,resources=thinpoollvs,verbs=get;list;watch;create;update;patch;delete,namespace=kubesan-system
// +kubebuilder:rbac:groups=kubesan.io,resources=thinpoollvs/status,verbs=get;update;patch,namespace=kubesan-system
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch,namespace=kubesan-system

func (r *ThinPoolLvNodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	log.Info("ThinPoolLvNodeReconciler entered")
	defer log.Info("ThinPoolLvNodeReconciler exited")

	thinPoolLv := &v1alpha1.ThinPoolLv{}
	if err := r.Get(ctx, req.NamespacedName, thinPoolLv); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// only run after the cluster controller has created the thin-pool

	if !meta.IsStatusConditionTrue(thinPoolLv.Status.Conditions, v1alpha1.ThinPoolLvConditionAvailable) {
		return ctrl.Result{}, nil
	}

	// TODO rebuild Status from on-disk thin-pool state to achieve fault tolerance (e.g. etcd out of sync with disk)

	log.Info("ThinPoolLv is available, proceeding with node reconcile()")

	inCharge, err := r.reconcileThinPoolLvActivation(ctx, thinPoolLv)
	if watch, ok := err.(*util.WatchPending); ok {
		// issue #60: waiting for NBD clients to drain before deactivating;
		// the watch that releases us updates the export, but re-arm the
		// deadline in case it never fires.
		log.Info("reconcile waiting for Watch", "why", watch.Why)
		return watchPendingResult(watch), nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	// Only continue when this node is the active node and we're not undergoing deletion.
	if !inCharge {
		log.Info("ThinPoolLv is not active on this node or is being deleted")
		return ctrl.Result{}, nil
	}

	log.Info("ThinPoolLv is active on this node, proceeding")

	if thinPoolLv.DeletionTimestamp == nil {
		err = r.reconcileThinLvCreation(ctx, thinPoolLv)
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	err = r.reconcileThinLvActivations(ctx, thinPoolLv)
	if err != nil {
		return ctrl.Result{}, err
	}

	err = r.reconcileThinLvDeletion(ctx, thinPoolLv)
	if err != nil {
		return ctrl.Result{}, err
	}

	// NF-14: piggyback the per-VG orphan LV reality scan on this
	// reconcile. It runs at most once per orphanScanInterval per VG,
	// starting with the very first pass after process start (the
	// post-crash boot where the leaked provisioning shows up), and never
	// fails the pool reconcile.
	if thinPoolLv.DeletionTimestamp == nil {
		maybeScanOrphans(ctx, r.Client, r.recorder, thinPoolLv.Spec.VgName, thinPoolLv)
	}

	// Thin pool usage monitoring + auto-expansion (replaces reliance on the
	// host dmeventd thin plugin, absent on RHCOS). Requeue only while the
	// pool is active and probed on this node; a poll interval of 0 (feature
	// disabled) or an inactive pool stops the polling.
	if thinPoolLv.DeletionTimestamp == nil {
		requeue, err := r.autoextend.Check(ctx, thinPoolLv)
		if err != nil {
			return ctrl.Result{}, err
		}
		if requeue {
			return ctrl.Result{RequeueAfter: r.autoextend.Cfg.Interval}, nil
		}
	}

	// lvm v2.03.30 and earlier have a bug where an lvremove of a
	// thin lv can accidentally leave the thin pool exclusively locked.
	// See https://gitlab.com/lvmteam/lvm2/-/commit/e3f0af8f1f.
	// Workaround: deactivate the pool again.
	// TODO Drop this for less lock churn once we depend on fixed lvm.
	if thinPoolLv.Status.ActiveOnNode == "" {
		if output, err := commands.Lvm(
			"lvchange",
			"--devicesfile", thinPoolLv.Spec.VgName,
			"--activate", "n",
			thinPoolLv.Spec.VgName+"/"+thinPoolLv.Name,
		); err != nil && !strings.Contains(string(output.Combined), "ailed to find") {
			// NF-13: a pool LV that is gone from storage cannot be
			// deactivated and needs no lock-churn workaround either.
			return ctrl.Result{}, err
		}
	}

	return ctrl.Result{}, nil
}

// Activate or deactive the pool on the current node, if necessary.
// Returns true if the reconciler should handle ThinLvs as well.
func (r *ThinPoolLvNodeReconciler) reconcileThinPoolLvActivation(ctx context.Context, thinPoolLv *v1alpha1.ThinPoolLv) (bool, error) {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)
	thinPoolIsActive, err := dm.IsLvmActive(ctx, thinPoolLv.Spec.VgName, thinPoolLv.Name)
	if err != nil {
		return false, err
	}
	thinPoolLvShouldBeActive := thinPoolLv.Spec.ActiveOnNode == config.LocalNodeName &&
		kubesanslices.Any(thinPoolLv.Spec.ThinLvs, func(spec v1alpha1.ThinLvSpec) bool { return spec.State.Name == v1alpha1.ThinLvSpecStateNameActive })

	if thinPoolLvShouldBeActive {
		forced := false
		// If another node needs to deactivate first, wait for it.
		if thinPoolLv.Status.ActiveOnNode != "" && thinPoolLv.Status.ActiveOnNode != config.LocalNodeName {
			// Issue #65: unless the operator commands a forced takeover
			// (asserting the other node is fenced), waiting is correct:
			// deactivating while the pool may still be busy elsewhere
			// risks on-storage corruption.
			if !forcedTakeoverForPool(ctx, r.Client, thinPoolLv.Name) {
				return false, nil
			}
			forced = true
			log.Error(nil, "WARNING: "+forcedTakeoverMessage(thinPoolLv.Status.ActiveOnNode))
		}
		if !thinPoolIsActive {
			// activate LVM thin pool LV

			_, err := commands.Lvm(
				"lvchange",
				"--devicesfile", thinPoolLv.Spec.VgName,
				"--activate", "ey",
				"--monitor", "y",
				thinPoolLv.Spec.VgName+"/"+thinPoolLv.Name,
			)
			if err != nil {
				return true, err
			}
		}

		condition := metav1.Condition{
			Type:    v1alpha1.ThinPoolLvConditionActive,
			Status:  metav1.ConditionTrue,
			Reason:  "Activated",
			Message: "thin pool activated",
		}
		// Issue #65: the ForceActivated condition doubles as the once-only
		// latch for the ActivationForcedTakeover events (Volume +
		// ThinPoolLv); it releases when the annotation goes away.
		forcedLatched := false
		formerOwner := ""
		// Issue #60 live-run: commit the claim against the latest object,
		// not the copy this reconcile started from. While this node was
		// activating, the previous owner may still be finishing its own
		// teardown, and re-writing a whole stale status copy from here
		// would regress whatever that node just committed. Only the
		// ownership fields are touched, on the fresh copy -- including the
		// forced-takeover latch, whose claim of a fenced former owner must
		// be evaluated against write-time reality too (issue #65 composes
		// with the write-time guard: pins decide WHO claims, the guard
		// decides WHEN writes happen).
		if err := r.updateActivationStatus(ctx, thinPoolLv, func(fresh *v1alpha1.ThinPoolLv) (bool, error) {
			changed := meta.SetStatusCondition(&fresh.Status.Conditions, condition)
			formerOwner = fresh.Status.ActiveOnNode
			if forced {
				forcedLatched = meta.SetStatusCondition(&fresh.Status.Conditions, metav1.Condition{
					Type:    v1alpha1.ThinPoolLvConditionForceActivated,
					Status:  metav1.ConditionTrue,
					Reason:  forceActivatedReasonTakeover,
					Message: forcedTakeoverMessage(fresh.Status.ActiveOnNode),
				})
			} else if cond := meta.FindStatusCondition(fresh.Status.Conditions, v1alpha1.ThinPoolLvConditionForceActivated); cond != nil && cond.Status == metav1.ConditionTrue {
				// The operator discharged the takeover contract by removing
				// (or re-aiming) the annotation: release the latch quietly.
				meta.SetStatusCondition(&fresh.Status.Conditions, metav1.Condition{
					Type:    v1alpha1.ThinPoolLvConditionForceActivated,
					Status:  metav1.ConditionFalse,
					Reason:  forceActivatedReasonReleased,
					Message: "force-activate annotation removed or aimed at another node",
				})
				forcedLatched = true // force the status update below
				changed = true
			}
			if fresh.Status.ActiveOnNode != config.LocalNodeName {
				fresh.Status.ActiveOnNode = config.LocalNodeName
				changed = true
			}
			return changed, nil
		}); err != nil {
			return true, err
		}
		if forcedLatched {
			r.forcedTakeoverEvents(ctx, thinPoolLv, formerOwner)
		}
	} else if thinPoolIsActive || thinPoolLv.Status.ActiveOnNode == config.LocalNodeName {
		// Issue #65 stand-down guard: the CRs say ANOTHER node owns
		// activation (typical after a forced takeover while this node was
		// off).  Whatever looks active locally is a stale remnant of this
		// node's view; deactivating here and clearing the owner's status
		// bookkeeping would fight the new owner, so stand down and leave
		// both alone.  Nothing consumes the remnant locally: consumers go
		// through the volume controllers, which take their own early
		// return in reconcileThinDetaching for the same claim state.
		if thinPoolLv.Spec.ActiveOnNode != config.LocalNodeName &&
			thinPoolLv.Status.ActiveOnNode != "" && thinPoolLv.Status.ActiveOnNode != config.LocalNodeName {
			log.Info("activation belongs to another node (issue #65); standing down without deactivating or touching its status bookkeeping",
				"activeOnNode", thinPoolLv.Status.ActiveOnNode, "specActiveOnNode", thinPoolLv.Spec.ActiveOnNode,
				"locallyActive", thinPoolIsActive)
			return false, nil
		}

		// Issue #60 last-line guard: never deactivate this pool (and with
		// it the thin LV backing this node's NBD export) while an export
		// hosted here still has registered clients with live I/O paths.
		// The volume node controller normally finished the drain handshake
		// before letting Spec.ActiveOnNode move; requesting it here too
		// keeps odd paths self-healing, bounded by the handoff deadline.
		if err := r.holdForExportDrain(ctx, thinPoolLv); err != nil {
			return false, err
		}

		// Deactivate all LVM thin LVs. The `vgchange
		// --activate n --force` flag could be used on the
		// thin-pool LV instead of deactivating thin LVs
		// individually. However, the `--force` flag would hide
		// issues like thin LVs going out of sync with
		// Status.ThinLvs[] so fail noisily to aid debugging.

		for i := range thinPoolLv.Status.ThinLvs {
			thinLvStatus := &thinPoolLv.Status.ThinLvs[i]

			output, err := commands.Lvm(
				"lvchange",
				"--devicesfile", thinPoolLv.Spec.VgName,
				"--activate", "n",
				thinPoolLv.Spec.VgName+"/"+thinLvStatus.Name,
			)
			if err != nil {
				if strings.Contains(string(output.Combined), "ailed to find") {
					// Ignore error if lv is already gone
				} else {
					return false, err
				}
			}

			thinLvStatus.State = v1alpha1.ThinLvStatusState{
				Name: v1alpha1.ThinLvStatusStateNameInactive,
			}
		}

		// deactivate LVM thin pool LV

		output, err := commands.Lvm(
			"lvchange",
			"--devicesfile", thinPoolLv.Spec.VgName,
			"--activate", "n",
			thinPoolLv.Spec.VgName+"/"+thinPoolLv.Name,
		)
		if err != nil {
			if !strings.Contains(string(output.Combined), "ailed to find") {
				return false, err
			}
			// NF-13: the pool LV was removed from storage out-of-band
			// (e.g. a manual lvremove). Nothing is left to deactivate;
			// report reality so the node controller keeps managing the
			// ThinPoolLv (and the Volume deletion finalizer can
			// progress) instead of erroring out here forever.
			log.Info("thin pool LV is already gone from storage; treating deactivation as complete",
				"pool", thinPoolLv.Spec.VgName+"/"+thinPoolLv.Name)
		}

		condition := metav1.Condition{
			Type:    v1alpha1.ThinPoolLvConditionActive,
			Status:  metav1.ConditionFalse,
			Reason:  "Deactivated",
			Message: "thin pool deactivated",
		}
		// Issue #60 (live-run): the claim marker, the Active condition and
		// the thin-LV states belong to whatever node Status.ActiveOnNode
		// names -- and that must be checked at WRITE time on a fresh copy.
		// The LVM teardown above takes seconds; committing this node's
		// view from the (cached, whole-status) reconcile copy afterwards
		// resurrected the pre-handoff state over the new owner's stamp,
		// and each side's re-stamp re-triggered the other's deactivation
		// branch -- livelocking all three nodes for 18 minutes in the
		// field. Deactivate our local devices regardless (that is what
		// the branch is for), but commit only while the fields still
		// belong to us (or are empty), and only the fields we changed.
		// The issue #65 ForceActivated latch release joins that guarded
		// write: it is this node's takeover bookkeeping, so it commits
		// exactly under the same ownership condition, never over a new
		// owner's stamp.
		deactivated := map[string]bool{}
		for i := range thinPoolLv.Status.ThinLvs {
			deactivated[thinPoolLv.Status.ThinLvs[i].Name] = true
		}
		if err := r.updateActivationStatus(ctx, thinPoolLv, func(fresh *v1alpha1.ThinPoolLv) (bool, error) {
			if fresh.Status.ActiveOnNode != "" && fresh.Status.ActiveOnNode != config.LocalNodeName {
				// Ownership moved on mid-write; our local teardown is
				// done and the new owner commits its own reality.
				return false, nil
			}
			changed := meta.SetStatusCondition(&fresh.Status.Conditions, condition)
			if cond := meta.FindStatusCondition(fresh.Status.Conditions, v1alpha1.ThinPoolLvConditionForceActivated); cond != nil && cond.Status == metav1.ConditionTrue {
				// A force-activated pool going inactive releases its latch too
				// (issue #65): the next takeover must be visible as a new event.
				changed = meta.SetStatusCondition(&fresh.Status.Conditions, metav1.Condition{
					Type:    v1alpha1.ThinPoolLvConditionForceActivated,
					Status:  metav1.ConditionFalse,
					Reason:  forceActivatedReasonDeactivated,
					Message: "force-activated pool deactivated on this node",
				}) || changed
			}
			if fresh.Status.ActiveOnNode != "" {
				fresh.Status.ActiveOnNode = ""
				changed = true
			}
			for i := range fresh.Status.ThinLvs {
				if !deactivated[fresh.Status.ThinLvs[i].Name] {
					continue
				}
				if fresh.Status.ThinLvs[i].State.Name != v1alpha1.ThinLvStatusStateNameInactive {
					fresh.Status.ThinLvs[i].State = v1alpha1.ThinLvStatusState{
						Name: v1alpha1.ThinLvStatusStateNameInactive,
					}
					changed = true
				}
			}
			return changed, nil
		}); err != nil {
			return false, err
		}
	}

	inCharge := thinPoolLv.Spec.ActiveOnNode == config.LocalNodeName &&
		(thinPoolLv.Status.ActiveOnNode == "" || thinPoolLv.Status.ActiveOnNode == config.LocalNodeName) &&
		(thinPoolLv.DeletionTimestamp == nil || len(thinPoolLv.Spec.ThinLvs) > 0)
	return inCharge, nil
}

// holdForExportDrain enforces the issue #60 invariant at the one place
// where backing devices actually go away: the lvchange -an sequence of
// reconcileThinPoolLvActivation.  When this node still hosts an NBD export
// of the volume with registered clients, the drain handshake is requested
// and awaited: the return is a util.WatchPending (armed with the deadline
// requeue) while clients quiesce and release the export, and nil once they
// are gone or the deadline passed (loudly, see awaitActivationDrain).
func (r *ThinPoolLvNodeReconciler) holdForExportDrain(ctx context.Context, thinPoolLv *v1alpha1.ThinPoolLv) error {
	// NBD exports served by this node for this volume are named
	// "<node>-thin-<volume>" (reconcileThinNBDSetup); there is one pool per
	// volume and the pool shares the Volume's name.
	export := &v1alpha1.NBDExport{}
	name := config.LocalNodeName + "-" + thinpoollv.VolumeToThinLvName(thinPoolLv.Name)
	err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: config.Namespace}, export)
	if errors.IsNotFound(err) {
		return nil // no export for this volume served here: nothing can have live I/O paths
	}
	if err != nil {
		return err
	}
	if len(export.Spec.Clients) == 0 {
		return nil // no registered clients: nothing can have live I/O paths
	}

	volume := &v1alpha1.Volume{}
	if err := r.Get(ctx, types.NamespacedName{Name: thinPoolLv.Name, Namespace: config.Namespace}, volume); err != nil {
		// Events are best effort; a Volume that is already gone is fine.
		volume = nil
	}
	return awaitActivationDrain(ctx, r.Client, export, volume, r.recorder)
}

// forcedTakeoverEvents records the issue #65 takeover on both the
// ThinPoolLv and its Volume (best effort), latched by the caller to fire
// exactly once per takeover via the ForceActivated condition transition.
func (r *ThinPoolLvNodeReconciler) forcedTakeoverEvents(ctx context.Context, thinPoolLv *v1alpha1.ThinPoolLv, formerOwner string) {
	message := forcedTakeoverMessage(formerOwner)
	handoffEvent(r.recorder, thinPoolLv, corev1.EventTypeNormal, ReasonActivationForcedTakeover, message)
	volume := &v1alpha1.Volume{}
	if err := r.Get(ctx, types.NamespacedName{Name: thinPoolLv.Name, Namespace: config.Namespace}, volume); err != nil {
		log.FromContext(ctx).Info("could not load Volume for the forced-takeover event", "err", err.Error())
		return
	}
	handoffEvent(r.recorder, volume, corev1.EventTypeNormal, ReasonActivationForcedTakeover, message)
}

func (r *ThinPoolLvNodeReconciler) reconcileThinLvDeletion(ctx context.Context, thinPoolLv *v1alpha1.ThinPoolLv) error {
	needUpdate := false
	log := log.FromContext(ctx)

	// remove thin LVs from thin-pool that have been marked for removal in Spec.ThinLvs[]

	for i := 0; i < len(thinPoolLv.Spec.ThinLvs); i++ {
		thinLvSpec := &thinPoolLv.Spec.ThinLvs[i]
		if thinLvSpec.State.Name != v1alpha1.ThinLvSpecStateNameRemoved {
			continue
		}

		log.Info("Deleting", "thin LV", thinLvSpec.Name)

		err := r.removeThinLv(ctx, thinPoolLv, thinLvSpec.Name)
		if err != nil {
			return err
		}

		needUpdate = true
	}

	if !needUpdate {
		return nil
	}

	// drop thin LVs from Status.ThinLvs[] that were removed by Spec.ThinLvs[]

	newThinLvs := make([]v1alpha1.ThinLvStatus, 0, len(thinPoolLv.Spec.ThinLvs))
	for i := 0; i < len(thinPoolLv.Status.ThinLvs); i++ {
		thinLvStatus := &thinPoolLv.Status.ThinLvs[i]
		thinLvSpec := thinPoolLv.Spec.FindThinLv(thinLvStatus.Name)
		if thinLvSpec == nil {
			err := errors.NewBadRequest(fmt.Sprintf("spec for volume \"%s\" went missing without requesting state Removed", thinLvStatus.Name))
			log.Error(err, "refusing to remove ThinLv")
			return err
		} else if thinLvSpec.State.Name != v1alpha1.ThinLvSpecStateNameRemoved {
			newThinLvs = append(newThinLvs, *thinLvStatus)
		}
	}
	thinPoolLv.Status.ThinLvs = newThinLvs

	return r.statusUpdate(ctx, thinPoolLv)
}

// Handles both LV creation and expansion
func (r *ThinPoolLvNodeReconciler) reconcileThinLvCreation(ctx context.Context, thinPoolLv *v1alpha1.ThinPoolLv) error {
	log := log.FromContext(ctx)
	for i := range thinPoolLv.Spec.ThinLvs {
		thinLvSpec := &thinPoolLv.Spec.ThinLvs[i]
		thinLvStatus := thinPoolLv.Status.FindThinLv(thinLvSpec.Name)

		if thinLvSpec.State.Name == v1alpha1.ThinLvSpecStateNameRemoved {
			// nothing to do here
		} else if thinLvStatus == nil {
			log.Info("Creating", "thin LV", thinLvSpec.Name)

			err := r.createThinLv(ctx, thinPoolLv, thinLvSpec)
			if err != nil {
				return err
			}
		} else if thinLvSpec.SizeBytes > thinLvStatus.SizeBytes && !thinLvSpec.ReadOnly {
			log.Info("Expanding", "thin LV", thinLvSpec.Name)

			err := r.expandThinLv(ctx, thinPoolLv, thinLvSpec, thinLvStatus)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func (r *ThinPoolLvNodeReconciler) reconcileThinLvActivations(ctx context.Context, thinPoolLv *v1alpha1.ThinPoolLv) error {
	// Update thin LV activations to match spec

	for i := range thinPoolLv.Status.ThinLvs {
		thinLvStatus := &thinPoolLv.Status.ThinLvs[i]
		thinLvSpec := thinPoolLv.Spec.FindThinLv(thinLvStatus.Name)

		shouldBeActive := thinLvSpec != nil && thinLvSpec.State.Name == v1alpha1.ThinLvSpecStateNameActive
		isActiveInStatus := thinLvStatus.State.Name == v1alpha1.ThinLvStatusStateNameActive

		path := "/dev/" + thinPoolLv.Spec.VgName + "/" + thinLvStatus.Name
		isActuallyActive, err := commands.PathExistsOnHost(path)
		if err != nil {
			return err
		}

		if shouldBeActive {
			if !isActuallyActive {
				// activate LVM thin LV

				_, err = commands.Lvm(
					"lvchange",
					"--devicesfile", thinPoolLv.Spec.VgName,
					"--activate", "ey",
					thinPoolLv.Spec.VgName+"/"+thinLvStatus.Name,
				)
				if err != nil {
					return err
				}
			}

			// update status to reflect reality if necessary

			if !isActiveInStatus {
				thinLvStatus.State = v1alpha1.ThinLvStatusState{
					Name: v1alpha1.ThinLvStatusStateNameActive,
					Active: &v1alpha1.ThinLvStatusStateActive{
						Path: path,
					},
				}

				if err := r.statusUpdate(ctx, thinPoolLv); err != nil {
					return err
				}
			}
		} else {
			if isActuallyActive {
				// deactivate LVM thin LV

				_, err = commands.Lvm(
					"lvchange",
					"--devicesfile", thinPoolLv.Spec.VgName,
					"--activate", "n",
					thinPoolLv.Spec.VgName+"/"+thinLvStatus.Name,
				)
				if err != nil {
					return err
				}
			}

			// update status to reflect reality if necessary

			if isActiveInStatus {
				thinLvStatus.State = v1alpha1.ThinLvStatusState{
					Name: v1alpha1.ThinLvStatusStateNameInactive,
				}

				if err := r.statusUpdate(ctx, thinPoolLv); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

func (r *ThinPoolLvNodeReconciler) createThinLv(ctx context.Context, thinPoolLv *v1alpha1.ThinPoolLv, thinLvSpec *v1alpha1.ThinLvSpec) error {
	log := log.FromContext(ctx)

	switch thinLvSpec.Contents.ContentsType {
	case v1alpha1.ThinLvContentsTypeEmpty:
		// create empty LVM thin LV
		log.Info("Creating an empty thin LV")

		_, err := commands.LvmLvCreateIdempotent(
			thinLvSpec.Binding,
			"--devicesfile", thinPoolLv.Spec.VgName,
			"--type", "thin",
			"--name", thinLvSpec.Name,
			"--thinpool", thinPoolLv.Name,
			"--virtualsize", fmt.Sprintf("%db", thinLvSpec.SizeBytes),
			thinPoolLv.Spec.VgName,
		)
		if err != nil {
			return err
		}

		// deactivate LVM thin LV (`--activate n` has no effect on `lvcreate --type thin`)

		_, err = commands.Lvm(
			"lvchange",
			"--devicesfile", thinPoolLv.Spec.VgName,
			"--activate", "n",
			fmt.Sprintf("%s/%s", thinPoolLv.Spec.VgName, thinLvSpec.Name),
		)
		if err != nil {
			return err
		}

	case v1alpha1.ThinLvContentsTypeSnapshot:
		if thinLvSpec.Contents.Snapshot == nil {
			log.Info("Missing snapshot contents", "thin LV", thinLvSpec.Name)
			return nil
		}

		log.Info("Creating a snapshot LV")

		sourceLv := thinLvSpec.Contents.Snapshot.SourceThinLvName

		if thinPoolLv.Status.FindThinLv(sourceLv) == nil {
			// source thin LV does not (currently) exist
			return nil
		}

		// create snapshot LVM thin LV

		_, err := commands.LvmLvCreateIdempotent(
			thinLvSpec.Binding,
			"--devicesfile", thinPoolLv.Spec.VgName,
			"--name", thinLvSpec.Name,
			"--snapshot",
			"--setactivationskip", "n",
			"--permission", "r",
			fmt.Sprintf("%s/%s", thinPoolLv.Spec.VgName, sourceLv),
		)
		if err != nil {
			return err
		}

	default:
		// unknown LVM thin LV contents
		log.Info("Unknown contents", "thin LV", thinLvSpec.Name)
		return nil
	}

	size, err := commands.LvmSize(thinPoolLv.Spec.VgName, thinLvSpec.Name)
	if err != nil {
		return err
	}

	thinLvStatus := v1alpha1.ThinLvStatus{
		Name: thinLvSpec.Name,
		State: v1alpha1.ThinLvStatusState{
			Name: v1alpha1.ThinLvStatusStateNameInactive,
		},
		SizeBytes: size,
	}

	thinPoolLv.Status.ThinLvs = append(thinPoolLv.Status.ThinLvs, thinLvStatus)

	if err := r.statusUpdate(ctx, thinPoolLv); err != nil {
		return err
	}

	log.Info("Successfully created", "thin LV", thinLvSpec.Name)

	return nil
}

func (r *ThinPoolLvNodeReconciler) removeThinLv(_ context.Context, thinPoolLv *v1alpha1.ThinPoolLv, thinLvName string) error {
	_, err := commands.LvmLvRemoveIdempotent(
		"--devicesfile", thinPoolLv.Spec.VgName,
		fmt.Sprintf("%s/%s", thinPoolLv.Spec.VgName, thinLvName),
	)
	return err
}

func (r *ThinPoolLvNodeReconciler) expandThinLv(ctx context.Context, thinPoolLv *v1alpha1.ThinPoolLv, thinLvSpec *v1alpha1.ThinLvSpec, thinLvStatus *v1alpha1.ThinLvStatus) error {
	log := log.FromContext(ctx)

	_, err := commands.LvmLvExtendIdempotent(
		"--devicesfile", thinPoolLv.Spec.VgName,
		"--size", fmt.Sprintf("%db", thinLvSpec.SizeBytes),
		thinPoolLv.Spec.VgName+"/"+thinLvSpec.Name,
	)
	if err != nil {
		return err
	}

	size, err := commands.LvmSize(thinPoolLv.Spec.VgName, thinLvSpec.Name)
	if err != nil {
		return err
	}

	thinLvStatus.SizeBytes = size
	if err := r.statusUpdate(ctx, thinPoolLv); err != nil {
		return err
	}

	log.Info("Successfully expanded", "thin LV", thinLvSpec.Name)

	return nil
}

func (r *ThinPoolLvNodeReconciler) statusUpdate(ctx context.Context, thinPoolLv *v1alpha1.ThinPoolLv) error {
	thinPoolLv.Status.ObservedGeneration = thinPoolLv.Generation
	return r.Status().Update(ctx, thinPoolLv)
}

// updateActivationStatus commits an activation-ownership status transition
// (the claim marker, the Active condition, and the thin-LV states this node
// just deactivated) against the LATEST object instead of the copy the
// reconcile started with:
//
//   - the read bypasses the informer cache (APIReader), because during a
//     handoff the cached view lags exactly through the window where the
//     ownership decision must be made,
//   - mutate receives the fresh copy and reports whether anything needs
//     changing, so ownership checks happen at write time, not at the much
//     earlier (and LVM-slowed) read,
//   - only mutate's changes land -- never a whole stale status -- so a
//     late writer cannot regress fields a different node owns,
//   - optimistic-concurrency conflicts re-read, re-evaluate and re-apply.
//
// The caller's copy carries the freshest status either way, so later
// decisions in the same reconcile see reality too.
func (r *ThinPoolLvNodeReconciler) updateActivationStatus(
	ctx context.Context,
	thinPoolLv *v1alpha1.ThinPoolLv,
	mutate func(*v1alpha1.ThinPoolLv) (bool, error),
) error {
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	key := types.NamespacedName{Name: thinPoolLv.Name, Namespace: thinPoolLv.Namespace}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh := &v1alpha1.ThinPoolLv{}
		if err := reader.Get(ctx, key, fresh); err != nil {
			return err
		}
		changed, err := mutate(fresh)
		if err != nil {
			return err
		}
		if !changed {
			thinPoolLv.Status = fresh.Status
			return nil
		}
		fresh.Status.ObservedGeneration = fresh.Generation
		if err := r.Status().Update(ctx, fresh); err != nil {
			return err
		}
		thinPoolLv.Status = fresh.Status
		return nil
	})
}
