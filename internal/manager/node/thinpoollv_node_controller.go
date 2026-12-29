// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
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
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/common/dm"
	kubusanslices "kubusan.io/kubusan/internal/common/slices"
	"kubusan.io/kubusan/internal/manager/common/thinpoollv"
	"kubusan.io/kubusan/internal/manager/common/util"
	"kubusan.io/kubusan/internal/manager/node/autoextend"
)

type ThinPoolLvNodeReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// APIReader reads straight from the API server, bypassing the informer
	// cache. updateActivationStatus uses it so an ownership decision is
	// never taken from a snapshot that still shows the pre-handoff claim.
	APIReader client.Reader

	// pathExistsOnHost probes the host device tree (/dev/<vg>/<lv>) in
	// reconcileThinLvActivations. Production uses
	// commands.PathExistsOnHost; unprivileged unit tests inject a stub
	// because /proc/1/root is unreadable for them (repo convention, see
	// VolumeNodeReconciler.reconcileLinearProbed).
	pathExistsOnHost func(hostPath string) (bool, error)

	// validatePoolMetadata answers gatePoolActivation's third
	// precondition (pre-activation metadata validation, issue #165).
	// Production uses commands.LvmThinPoolMetadataValidate; unit tests
	// inject a verdict because the production reader needs raw PV
	// access (see pathExistsOnHost for the same convention).
	validatePoolMetadata func(vgName, lvName string) (commands.ThinPoolMetadataCheck, string, error)

	// recorder emits events on ThinPoolLv objects for the autoextend
	// manager (Warning ThinPoolFull / Normal ThinPoolExtended).
	recorder record.EventRecorder

	// autoextend polls usage of thin pools active on this node and grows
	// them in-driver instead of relying on the host's dmeventd thin plugin
	// (which RHCOS does not ship). See the autoextend package docs.
	autoextend *autoextend.Manager

	// vgMetrics owns the kubusan_vg_* gauges (issue #646); this
	// reconciler only releases a deleted pool's view on its VG there,
	// so the row cannot pin the last poll value once polling stops.
	// Production is the package recorder; unit tests inject their own
	// (nil is tolerated like the other optional helpers).
	vgMetrics *vgSpaceRecorder
}

func SetUpThinPoolLvNodeReconciler(mgr ctrl.Manager) error {
	r := &ThinPoolLvNodeReconciler{
		Client:    client.NewNamespacedClient(mgr.GetClient(), config.Namespace),
		APIReader: mgr.GetAPIReader(),
		Scheme:    mgr.GetScheme(),
		recorder:  mgr.GetEventRecorderFor("kubusan-thinpoollv-node"),
		vgMetrics: vgSpace,
	}

	ops := lvmPoolOps{}
	r.autoextend = autoextend.NewManager(autoextend.ConfigFromEnv(), ops, ops, r)
	// Issue #652: the forecast layer's rate source.  The poller runs
	// on this node, and every write of an active pool passes this
	// node's PV counters, so the node-local recorder suffices - no
	// cross-node dependency.  Window off (default) or rate unknown:
	// the layer is inert and the percent threshold stays the trigger.
	r.autoextend.Rates = vgWriteRate

	// KubuSAN VGs use their own LVM profile to avoid interfering with the
	// system-wide lvm.conf configuration. This profile is hardcoded here and is
	// put in place before creating LVs that get their configuration from the
	// profile.

	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: config.MaxConcurrentReconciles}).
		For(&v1alpha1.ThinPoolLv{}).
		Complete(r)
}

// +kubebuilder:rbac:groups=kubusan.io,resources=thinpoollvs,verbs=get;list;watch;create;update;patch;delete,namespace=kubusan-system
// +kubebuilder:rbac:groups=kubusan.io,resources=thinpoollvs/status,verbs=get;update;patch,namespace=kubusan-system
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch,namespace=kubusan-system

// poolActivationDeferralRequeue is the paced retry for an activation pass
// the pre-activation gates deferred WITHOUT an error: the VG lockspace
// comes up on lockd's own clock (its starter retries independently of
// this reconcile), and no external event will kick this node when it
// does - the controller only watches ThinPoolLvs, and nothing about the
// CR changes while the lockspace starts.  A deferral that returned plain
// nil therefore stalled the first thin pool activation after a VG was
// created until some unrelated event arrived; re-arming our own timer is
// what makes the wait self-healing again.  The issue #65 takeover hold
// requeues at the same pace: there the foreign owner's status update
// normally events us, the timer only covers an owner that died before
// releasing the claim.
const poolActivationDeferralRequeue = 20 * time.Second

func (r *ThinPoolLvNodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	log.Info("ThinPoolLvNodeReconciler entered")
	defer log.Info("ThinPoolLvNodeReconciler exited")

	thinPoolLv := &v1alpha1.ThinPoolLv{}
	if err := r.Get(ctx, req.NamespacedName, thinPoolLv); err != nil {
		if errors.IsNotFound(err) {
			// Issue #646: the pool is gone from the API; its poller
			// will never run again, so release the pool-side view on
			// the VG gauges instead of letting the last reading linger.
			// A VG this node's storage probe still sees keeps its row
			// through that view.
			r.vgMetrics.release(vgViewSourcePool + req.Name)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Pool provisioning and teardown — the LVM work that used to run in
	// the cluster controller and moved here so the cluster manager needs
	// no host access at all (self-service install, docs/5-operator.md).
	// Any node may run these idempotent commands: lvmlockd serializes
	// shared-VG metadata changes, and the idempotent wrappers treat
	// "already exists"/"failed to find" as success, so N nodes racing
	// toward the same CR converges by construction.
	if thinPoolLv.DeletionTimestamp == nil {
		if !meta.IsStatusConditionTrue(thinPoolLv.Status.Conditions, v1alpha1.ThinPoolLvConditionAvailable) {
			return ctrl.Result{}, r.ensurePoolLvCreated(ctx, thinPoolLv)
		}
	} else {
		if err := r.removePoolLvIfUnused(ctx, thinPoolLv); err != nil {
			return ctrl.Result{}, err
		}
	}

	// only run after the pool LV exists; for a pool that never existed
	// (or is already removed) there is no per-node work left.

	if !meta.IsStatusConditionTrue(thinPoolLv.Status.Conditions, v1alpha1.ThinPoolLvConditionAvailable) {
		return ctrl.Result{}, nil
	}

	// TODO rebuild Status from on-disk thin-pool state to achieve fault tolerance (e.g. etcd out of sync with disk)

	log.Info("ThinPoolLv is available, proceeding with node reconcile()")

	inCharge, deferred, err := r.reconcileThinPoolLvActivation(ctx, thinPoolLv)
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
	if deferred {
		// The pass ended with pending activation work here and NO error
		// (lockspace not up yet, or a foreign node still holds the claim):
		// the lockspace comes up on lockd's own clock, and until it does
		// no CR change - the only thing this controller's watches react to
		// - will kick this node.  Without our own timer the first thin
		// pool activation that races a lockd start stalls until some
		// unrelated event arrives (the pre-gate behaviour was to fail the
		// lvchange, which made the error backoff requeue it).
		log.Info("pool activation deferred; requeueing to retry on this node's own clock",
			"requeueAfter", poolActivationDeferralRequeue)
		return ctrl.Result{RequeueAfter: poolActivationDeferralRequeue}, nil
	}

	// Only continue when this node is the active node and we're not undergoing deletion.
	if !inCharge {
		log.Info("ThinPoolLv is not active on this node or is being deleted")
		return ctrl.Result{}, nil
	}

	log.Info("ThinPoolLv is active on this node, proceeding")

	// Issue #92: run the autoextend pass BEFORE any creation work. A thin
	// pool at its space threshold refuses lvcreate ("free space in thin
	// pool ... reached threshold"); when this pass ran after creation,
	// that failure returned as an error and the growth that is its own
	// remedy was never reached - snapshot/clone creation livelocked in
	// exactly the state autoextend exists for (and each error retry also
	// dropped the periodic usage poll). Growing first gives the lvcreate
	// calls below room on every pass, and metadata is extended before
	// data, which is what a new snapshot device consumes.
	//
	// Requeue only while the pool is active and probed on this node; a
	// poll interval of 0 (feature disabled) or an inactive pool stops the
	// polling (the flag is applied at the end of the pass).
	autoextendPoll := false
	if thinPoolLv.DeletionTimestamp == nil {
		requeue, err := r.autoextend.Check(ctx, thinPoolLv)
		if err != nil {
			return ctrl.Result{}, err
		}
		autoextendPoll = requeue
	}

	// Issue #92: a WatchPending from creation means "thin pool full and
	// the pass above could not grow it" (VG exhausted). Swallow it and
	// keep the rest of the pass running - deactivations, removals (which
	// free pool space) and the orphan scan must never wait behind a
	// blocked create - then retry on the watch's bounded requeue below.
	var creationPending *util.WatchPending
	if thinPoolLv.DeletionTimestamp == nil {
		err = r.reconcileThinLvCreation(ctx, thinPoolLv)
		if err != nil {
			watch, ok := err.(*util.WatchPending)
			if !ok {
				return ctrl.Result{}, err
			}
			log.Info("thin LV creation waiting", "why", watch.Why)
			creationPending = watch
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

	// Requeue decisions last, in order of urgency: a waiting creation
	// retries on its own bounded clock (issue #92: never trust a watch
	// alone, #73 lesson); otherwise keep polling pool usage while the
	// pool is active.
	if creationPending != nil {
		return watchPendingResult(creationPending), nil
	}
	if autoextendPoll {
		return ctrl.Result{RequeueAfter: r.autoextend.Cfg.Interval}, nil
	}

	return ctrl.Result{}, nil
}

// ensurePoolLvCreated realizes a ThinPoolLv in the shared VG: finalizer
// first (so a deletion racing the create is still intercepted), then the
// idempotent lvcreate --activate n, then the Available condition on a
// fresh copy of the object.  This is the create half of the former
// cluster ThinPoolLv controller; it runs here, on every node, because
// the cluster manager no longer has host access.  Concurrent nodes
// converge: lvmlockd serializes the metadata update, the loser's "already
// exists" is idempotent success, and the condition write re-reads before
// stamping so a faster node's Available is not overwritten from a stale
// snapshot (issue #60 lesson).
func (r *ThinPoolLvNodeReconciler) ensurePoolLvCreated(ctx context.Context, thinPoolLv *v1alpha1.ThinPoolLv) error {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	// Issue #548: contradict the object against the API server BEFORE
	// touching storage. A create pass that lags a delete+recreate of the
	// same name (informer lag, slow lvcreate, error-backoff retry) would
	// otherwise re-create a pool the deletion flow has just removed -
	// the lab's 18:05:06 late lvcreate. The successor CR owns its own
	// create and the deletion tail owns the storage, so a pass whose
	// generation is gone (deleted, recreated under a new UID) aborts
	// without issuing lvcreate.
	live, err := r.createGenerationLive(ctx, thinPoolLv)
	if err != nil {
		return err
	}
	if !live {
		log.Info("pool create pass overtaken by deletion or recreation of the ThinPoolLv; not creating the pool LV")
		return nil
	}

	if controllerutil.AddFinalizer(thinPoolLv, config.Finalizer) {
		if err := r.Update(ctx, thinPoolLv); err != nil {
			return err
		}
	}

	// Issue #548: the LV is born carrying this CR generation's tag, so
	// any later pass - including the deletion tail of a superseded
	// generation - can prove at command time whose pool the name holds.
	genTag := commands.LvGenerationTag(string(thinPoolLv.UID))

	log.Info("creating thin pool LV", "pool", thinPoolLv.Spec.VgName+"/"+thinPoolLv.Name)
	output, err := commands.LvmLvCreateIdempotent(
		"",
		"--devicesfile", thinPoolLv.Spec.VgName,
		"--addtag", genTag,
		"--activate", "n",
		"--type", "thin-pool",
		"--metadataprofile", config.LvmProfileName,
		"--name", thinPoolLv.Name,
		"--size", fmt.Sprintf("%db", thinPoolLv.Spec.SizeBytes),
		thinPoolLv.Spec.VgName,
	)
	if err != nil {
		return err
	}
	if strings.Contains(string(output.Combined), "already exists") {
		// Adoption: the pool was created by an earlier pass or another
		// node - possibly under a different CR generation. Stamp OUR
		// generation tag (idempotent) before Available claims the LV, so
		// a superseded tail's pre-remove identity check recognises this
		// pool as the successor's and keeps its lvremove away. The stamp
		// also CLEARS foreign generation tags: one authoritative tag
		// keeps the fence unambiguous for every later holder (issue
		// #548 live re-verification - a stacked {A,B} record would both
		// block B's own deletion and blur A's tail's verdict).
		if err := commands.LvAdoptGenerationTag(thinPoolLv.Spec.VgName, thinPoolLv.Name, string(thinPoolLv.UID)); err != nil {
			return err
		}
	}

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh := &v1alpha1.ThinPoolLv{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(thinPoolLv), fresh); err != nil {
			return client.IgnoreNotFound(err)
		}
		// Issue #548: stamp only the generation this pass created the
		// pool for. A delete+recreate landing after the pre-check must
		// not let the successor inherit Available=True from a create it
		// never performed - that stamp is precisely what wedged the lab:
		// Available=True gated off the successor's own ensurePoolLvCreated
		// while the deletion tail removed the LV the stamp pointed at.
		if fresh.UID != thinPoolLv.UID || fresh.DeletionTimestamp != nil {
			log.Info("not stamping Available: the ThinPoolLv is no longer the generation this create pass started from")
			return nil
		}
		if meta.IsStatusConditionTrue(fresh.Status.Conditions, v1alpha1.ThinPoolLvConditionAvailable) {
			return nil
		}
		meta.SetStatusCondition(&fresh.Status.Conditions, metav1.Condition{
			Type:    v1alpha1.ThinPoolLvConditionAvailable,
			Status:  metav1.ConditionTrue,
			Reason:  "Created",
			Message: "thin pool logical volume created",
		})
		fresh.Status.ObservedGeneration = fresh.Generation
		return r.Status().Update(ctx, fresh)
	})
}

// removePoolLvIfUnused deletes the pool LV once every node has
// deactivated the pool and no thin LVs remain in status — the exact
// gates the former cluster reconciler applied before its lvremove.  All
// nodes evaluate the gates and race the same idempotent lvremove; the
// "failed to find" branch makes every loser a no-op and the finalizer
// removal converges on conflict retry.
func (r *ThinPoolLvNodeReconciler) removePoolLvIfUnused(ctx context.Context, thinPoolLv *v1alpha1.ThinPoolLv) error {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	// wait for node controller to deactivate thin-pool so there are no races
	if meta.IsStatusConditionTrue(thinPoolLv.Status.Conditions, v1alpha1.ThinPoolLvConditionActive) {
		return nil
	}

	// wait for all ThinLvs to be removed
	if len(thinPoolLv.Status.ThinLvs) > 0 {
		return nil
	}

	// Issue #548: the name may no longer hold THIS generation's LV. The
	// provisioning race recreates a deleted pool under the same name
	// (late lvcreate of a lagging pass, then a recreated CR); removing
	// by name here would tear out the LV the successor's Available
	// condition points at - the wedge. Every pool created after #548
	// carries its CR generation's tag, and ensurePoolLvCreated stamps it
	// onto adopted pools too, so a foreign generation tag positively
	// identifies a successor's LV: keep it on storage (the successor
	// owns it; an unreferenced one goes to the orphan scan). An LV that
	// carries this generation's tag - or a legacy LV with no generation
	// tag at all - keeps the historic idempotent lvremove.
	//
	// Issue #548 live re-verification (v0.25.11, OCP5 2026-12-24): the
	// probe's NOT-FOUND answer used to fall through to the lvremove,
	// and that fall-through is the race that survived #601. The probe
	// and the lvremove are separate LVM commands, so a successor
	// generation could lvcreate the very name between them - the
	// lagging node on n7mp2/s6jxr then lvremove'd the successor's fresh
	// pool despite its newer generation tag, because at probe time the
	// LV was simply not there yet. "Absent" therefore ends the storage
	// side of this pass: the LV this tail could legitimately remove is
	// gone, and issuing lvremove-by-name afterwards can only ever hit
	// somebody else's LV.
	//
	// Residual risk (documented, deliberately accepted): the probe and
	// the removal are still two commands. An LV that EXISTS at probe
	// time (own tag or legacy) can be lvremove'd + lvcreate'd by a
	// successor between the probe and our lvremove, which then deletes
	// the successor's pool. lvmlockd serialises metadata writers but
	// offers no compare-and-delete on LV tags, so no command sequence
	// here can be atomic; this window is however orders of magnitude
	// narrower than the pre-fix one (the successor had to create into
	// an already-removed name at exactly the wrong moment, and the
	// Available-stamp repair below catches even that with a re-create).
	tags, tagsErr := commands.LvmLvGetTags(thinPoolLv.Spec.VgName, thinPoolLv.Name)
	switch {
	case tagsErr == nil && commands.LvCarriesForeignGeneration(tags, string(thinPoolLv.UID)):
		log.Info("keeping the pool LV on storage: it carries the generation tag of a newer ThinPoolLv; foreign generation, skipping removal",
			"pool", thinPoolLv.Spec.VgName+"/"+thinPoolLv.Name)
	case lvGoneError(tagsErr):
		log.Info("pool LV is already absent on storage; not issuing lvremove - the name may be recreated by a newer generation at any moment (issue #548)",
			"pool", thinPoolLv.Spec.VgName+"/"+thinPoolLv.Name)
	default:
		// tagsErr == nil with no foreign generation (own or legacy LV),
		// or a probe that could not answer at all (lockd or devices-file
		// trouble): keep the historic idempotent lvremove - a blind
		// lvremove is no worse than a blind lvremove while the query is
		// unhealthy, and deletion must keep making progress.
		log.Info("removing thin pool LV", "pool", thinPoolLv.Spec.VgName+"/"+thinPoolLv.Name)
		if _, err := commands.LvmLvRemoveIdempotent(
			"--devicesfile", thinPoolLv.Spec.VgName,
			fmt.Sprintf("%s/%s", thinPoolLv.Spec.VgName, thinPoolLv.Name),
		); err != nil {
			return err
		}
	}

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh := &v1alpha1.ThinPoolLv{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(thinPoolLv), fresh); err != nil {
			return client.IgnoreNotFound(err)
		}
		// Issue #548: release the finalizer only on the generation this
		// teardown pass started from. The key may already resolve to a
		// recreated successor; stripping ITS finalizer would let a later
		// delete remove it without its own teardown.
		if fresh.UID != thinPoolLv.UID {
			log.Info("not releasing the finalizer: the ThinPoolLv key now holds a different generation")
			return nil
		}
		if !controllerutil.RemoveFinalizer(fresh, config.Finalizer) {
			return nil
		}
		return r.Update(ctx, fresh)
	})
}

// repairStaleAvailableStamp is the stamp-versus-storage repair of issue
// #548's live re-verification: an Available=True condition may outlive
// the pool LV it points at when a lagging deletion tail on ANOTHER node
// removes the successor's pool. While the stamp stands it gates
// ensurePoolLvCreated off, the activation gate's needs-check probe loops
// on lvs exit 5 "Failed to find logical volume", and the CreateVolume
// waiting behind this volume never converges. The gate calls this when
// storage answers its probe AUTHORITATIVELY GONE (evidence = the
// lvGoneError); repairing the stamp (Available=False, reason
// MissingOnStorage) hands the object back to ensurePoolLvCreated, the
// "the watcher re-creates the missing LV for a pending CR" remedy issue
// #548 demands. The re-created pool carries THIS generation's tag
// (create pass plus the adoption stamp), restoring the fence's single
// ownership record.
//
// Safety bounds:
//   - only the gate's own authoritative "gone" (lvGoneError) is
//     evidence; a query that cannot answer (lockd trouble, a VG this
//     node never imported) never reaches this function and never
//     repairs - corrective action needs proof, not silence;
//   - a pool with recorded thin LVs is NOT self-healed. Re-creating a
//     thin pool means its thin LVs come back as EMPTY devices; silently
//     resurrecting volumes over lost data is worse than a visible
//     wedge, so that shape only gets a loud log line and the gate's
//     error keeps looping for the operator;
//   - the flip commits against a fresh API-server copy that must still
//     be this generation and not terminating - the same discipline as
//     the Available stamping in ensurePoolLvCreated.
//
// It returns repaired=true when the stamp was contradicted; the caller
// must NOT raise the loop error (the status write events the repairing
// reconcile, on any node).
func (r *ThinPoolLvNodeReconciler) repairStaleAvailableStamp(ctx context.Context, thinPoolLv *v1alpha1.ThinPoolLv) (bool, error) {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	if len(thinPoolLv.Status.ThinLvs) > 0 {
		log.Error(nil, "the Available stamp points at a pool LV that is absent on storage while thin LVs are still recorded; not self-healing - re-creating the pool would resurrect those volumes as empty devices. Inspect the VG metadata (and backup) before deleting and recreating this volume",
			"pool", thinPoolLv.Spec.VgName+"/"+thinPoolLv.Name,
			"thinLvs", len(thinPoolLv.Status.ThinLvs))
		return false, nil
	}

	log.Info("Available stamp points at a pool LV that is absent on storage; contradicting it so a later pass re-creates the pool (issue #548)",
		"pool", thinPoolLv.Spec.VgName+"/"+thinPoolLv.Name)

	repaired := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		reader := client.Reader(r.Client)
		if r.APIReader != nil {
			reader = r.APIReader
		}
		fresh := &v1alpha1.ThinPoolLv{}
		if err := reader.Get(ctx, client.ObjectKeyFromObject(thinPoolLv), fresh); err != nil {
			return client.IgnoreNotFound(err)
		}
		if fresh.UID != thinPoolLv.UID {
			log.Info("not contradicting the Available stamp: the ThinPoolLv key now holds a different generation")
			return nil
		}
		if fresh.DeletionTimestamp != nil {
			// The deletion tail owns this object; it must not race a
			// create on the way out.
			return nil
		}
		if !meta.IsStatusConditionTrue(fresh.Status.Conditions, v1alpha1.ThinPoolLvConditionAvailable) {
			return nil // another pass already corrected (or re-earned) the stamp
		}
		meta.SetStatusCondition(&fresh.Status.Conditions, metav1.Condition{
			Type:               v1alpha1.ThinPoolLvConditionAvailable,
			Status:             metav1.ConditionFalse,
			Reason:             "MissingOnStorage",
			Message:            fmt.Sprintf("the thin pool LV %s/%s was absent on storage although the ThinPoolLv claimed Available; contradicting the stamp so the pool is re-created (issue #548)", thinPoolLv.Spec.VgName, thinPoolLv.Name),
			ObservedGeneration: fresh.Generation,
		})
		fresh.Status.ObservedGeneration = fresh.Generation
		if err := r.Status().Update(ctx, fresh); err != nil {
			return err
		}
		repaired = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if repaired {
		r.recorder.Event(thinPoolLv, corev1.EventTypeWarning, "PoolLvMissingOnStorage",
			fmt.Sprintf("the thin pool LV %s/%s was absent on storage; the Available stamp was contradicted and the pool will be re-created (issue #548)", thinPoolLv.Spec.VgName, thinPoolLv.Name))
	}
	return repaired, nil
}

// createGenerationLive reports whether the ThinPoolLv behind
// thinPoolLv's key is still the very generation this pass read AND is
// not marked for deletion - the issue #548 contradiction check before
// lvcreate. It reads straight from the API server where an APIReader is
// configured (the updateActivationStatus convention): the check must
// not be answered from the very informer cache the race lags. A
// vanished object reads back as not-live.
func (r *ThinPoolLvNodeReconciler) createGenerationLive(ctx context.Context, thinPoolLv *v1alpha1.ThinPoolLv) (bool, error) {
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	live := &v1alpha1.ThinPoolLv{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(thinPoolLv), live); err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return live.UID == thinPoolLv.UID && live.DeletionTimestamp == nil, nil
}

// poolShouldBeActiveHere reports whether the thin pool must be active on
// this node: either one of its thin LVs is in spec state Active, or
// Spec.ActiveOnNode pins work here that can only run against an active
// pool - pending thin LV creation (including snapshots) and extension
// (observed in the v0.17.0-beta ocp4bm UAT). Those specs stay Inactive
// until the LV
// exists, so the old "some LV is Active" check left the pool deactivated
// while Spec.ActiveOnNode was pinned for exactly that work: lvcreate
// --snapshot hit the issue #92 threshold refusal against an inactive
// pool whose usage autoextend could not even measure, and the create
// livelocked on its bounded retry. Activation here is the pool only (no
// Volume attach, no staging, no export); once the work lands, the
// requesting controller clears Spec.ActiveOnNode and the deactivation
// branch winds the pool back down. Deactivation/removal transitions are
// deliberately NOT folded in - see thinpoollv.CreationOrExtensionPending.
func poolShouldBeActiveHere(thinPoolLv *v1alpha1.ThinPoolLv) bool {
	if thinPoolLv.Spec.ActiveOnNode != config.LocalNodeName {
		return false
	}
	if kubusanslices.Any(thinPoolLv.Spec.ThinLvs, func(spec v1alpha1.ThinLvSpec) bool { return spec.State.Name == v1alpha1.ThinLvSpecStateNameActive }) {
		return true
	}
	return thinpoollv.CreationOrExtensionPending(thinPoolLv)
}

// takeoverGate answers the issue #65 takeover question for one pass:
// whether a foreign node still holds the activation claim (and this
// node must wait) and whether the Volume's one-shot force annotation
// overrides that hold.  It keeps the loud per-flip warning next to the
// hold test it belongs to.
func takeoverGate(ctx context.Context, c client.Client, thinPoolLv *v1alpha1.ThinPoolLv, log logr.Logger) (blocked bool, forced bool) {
	forced = forcedTakeoverForPool(ctx, c, thinPoolLv.Name)
	// If another node needs to deactivate first, wait for it —
	// unless the operator asserts that node is powered off/fenced,
	// which is exactly what the takeover annotation is for.
	if activationHeldByForeignNode(thinPoolLv) {
		if !forced {
			return true, forced
		}
		// One loud warning per flip: on the next reconcile this
		// node is the recorded owner and the hold is gone.
		log.Error(nil, "WARNING: "+forcedTakeoverMessage(thinPoolLv.Status.ActiveOnNode))
	}
	return false, forced
}

// gatePoolActivation enforces the activation preconditions of issue #165
// before ANY command may (re-)activate a thin pool here:
//
//  1. the VG's lockspace must be up - an lvchange that slips through
//     the lockd-restart window runs without the sanlock guard the
//     whole design rests on (vgchange --lock-start is idempotent, so
//     this costs one command per activation pass);
//  2. the pool's metadata must not carry the needs-check flag - the
//     only warning dm-thin leaves after an unclean pool teardown.  The
//     driver's activation settings (config.LvmLockdConfig) deliberately
//     skip metadata validation, so such an "activates fine" at the LVM
//     while the kernel comes back with an unvalidated pool: the
//     incident's silent-mapping-loss shape (TransId reset, mappings
//     gone, payload still physically in tdata).
//  3. the pool's metadata must survive the validation LVM skipped even
//     for the needs-check-less damage shape: an unreadable (torn or
//     zeroed) dm-thin superblock reports clean lv_attr, and activating
//     it makes the kernel format a fresh empty metadata set over the
//     old one (see commands.LvmThinPoolMetadataValidate).
//
// It returns proceed=false with a nil error when the pass is merely
// deferred (lockspace down): the lockspace comes up on lockd's own
// clock, and no external event will kick this node when it does, so the
// caller must requeue the deferred pass (poolActivationDeferralRequeue).
// proceed=false with an error means activation is refused: it has then
// already raised the error state (loud log, Warning event,
// Available=False with a ThinPool* reason) for the operator, and the
// error backoff is the paced retry - the caller must NOT requeue on top.
func (r *ThinPoolLvNodeReconciler) gatePoolActivation(
	ctx context.Context, thinPoolLv *v1alpha1.ThinPoolLv, log logr.Logger,
) (bool, error) {
	if _, err := commands.LvmLockStart(thinPoolLv.Spec.VgName); err != nil {
		log.Info("lockspace is not up; deferring pool activation on this pass",
			"vg", thinPoolLv.Spec.VgName, "err", err.Error())
		return false, nil
	}
	needsCheck, err := commands.LvmThinPoolNeedsCheck(thinPoolLv.Spec.VgName, thinPoolLv.Name)
	if err != nil {
		// Issue #548 live re-verification (OCP5, v0.25.11): when storage
		// answers the probe AUTHORITATIVELY GONE, the Available stamp
		// this pass is gating on is stale - a lagging deletion tail on
		// another node lvremove'd the pool the stamp points at (the
		// tail's own fence passed before its probe, or predates the
		// not-found fix in removePoolLvIfUnused). The plain error then
		// looped "could not read the needs-check state of thin pool …"
		// for >20 min, because a create that could heal it is gated
		// off by that very Available stamp, and CreateVolume piled up
		// behind the volume. Contradict the stamp instead: the guarded
		// write below releases ensurePoolLvCreated on this or any other
		// node, whose fenced create pass re-creates the pool with the
		// right generation tag.
		if lvGoneError(err) {
			if corrected, repairErr := r.repairStaleAvailableStamp(ctx, thinPoolLv); repairErr != nil {
				return false, repairErr
			} else if corrected {
				log.Info("pool LV behind the Available stamp is absent on storage; contradicted the stamp, activation defers until the create pass re-creates it (issue #548)",
					"pool", thinPoolLv.Spec.VgName+"/"+thinPoolLv.Name)
				// Deferral, not error: the status write events the
				// repairing pass; no backoff on a probe that can never
				// succeed for an absent LV.
				return false, nil
			}
			// Repair refused (recorded thin LVs guard below): fall
			// through to the loud error - that shape needs an operator.
		}
		return false, fmt.Errorf("could not read the needs-check state of thin pool %s: %w", thinPoolLv.Name, err)
	}
	if needsCheck {
		return false, r.refusePoolActivation(ctx, thinPoolLv, "ThinPoolNeedsCheck",
			fmt.Sprintf("thin pool %s metadata is flagged needs-check; activation refused to protect its mappings - repair the metadata (thin_check/thin_repair) before this volume comes back", thinPoolLv.Name), log)
	}
	check, detail, err := r.metadataValidator()(thinPoolLv.Spec.VgName, thinPoolLv.Name)
	if err != nil {
		return false, fmt.Errorf("could not validate the metadata of thin pool %s before activation: %w", thinPoolLv.Name, err)
	}
	switch check {
	case commands.MetadataZeroSuperblock, commands.MetadataDamaged:
		return false, r.refusePoolActivation(ctx, thinPoolLv, "ThinPoolMetadataUnreadable",
			fmt.Sprintf("thin pool %s metadata failed the pre-activation check (%s); activation refused to protect its mappings - repairing it (thin_check/thin_repair over the pool's _tmeta, see the ThinPoolNeedsCheck section of the operator guide) must come before this volume comes back", thinPoolLv.Name, detail), log)
	case commands.MetadataNeedsCheck:
		return false, r.refusePoolActivation(ctx, thinPoolLv, "ThinPoolNeedsCheck",
			fmt.Sprintf("thin pool %s metadata is flagged needs-check (%s); activation refused to protect its mappings - repair the metadata (thin_check/thin_repair) before this volume comes back", thinPoolLv.Name, detail), log)
	case commands.MetadataUnchecked, commands.MetadataActiveHere, commands.MetadataFreshPool:
		log.Info("proceeding with pool activation without a deep metadata validation",
			"pool", thinPoolLv.Name, "why", detail)
	}
	return true, nil
}

// refusePoolActivation raises the shared error state for a refused
// activation: loud log line, Warning event and Available=False with
// the given reason, then the reconcile error that drives the paced
// retry.
func (r *ThinPoolLvNodeReconciler) refusePoolActivation(
	ctx context.Context, thinPoolLv *v1alpha1.ThinPoolLv, reason, msg string, log logr.Logger,
) error {
	log.Error(nil, "REFUSING ACTIVATION: "+msg)
	r.recorder.Event(thinPoolLv, corev1.EventTypeWarning, reason, msg)
	meta.SetStatusCondition(&thinPoolLv.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.ThinPoolLvConditionAvailable,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: thinPoolLv.Generation,
	})
	if err := r.Status().Update(ctx, thinPoolLv); err != nil {
		return err
	}
	return fmt.Errorf("%s", msg)
}

// metadataValidator answers the gate's third precondition, overridable
// in unprivileged unit tests (the production implementation reads raw
// PV extents).
func (r *ThinPoolLvNodeReconciler) metadataValidator() func(vgName, lvName string) (commands.ThinPoolMetadataCheck, string, error) {
	if r.validatePoolMetadata != nil {
		return r.validatePoolMetadata
	}
	return commands.LvmThinPoolMetadataValidate
}

// reconcileThinPoolLvActivation activates or deactivates the pool on the
// current node, if necessary.  inCharge says whether this node should
// handle the pool's ThinLvs as well.  deferred reports a pass that ended
// while activation work here is still pending but without an error -
// the takeover hold on a foreign owner or the activation gate's
// lockspace check: neither wait is tied to a CR change, so the caller
// must requeue (see poolActivationDeferralRequeue).  Refusals are errors
// on purpose: they raise their state and the error backoff is their
// paced retry.
func (r *ThinPoolLvNodeReconciler) reconcileThinPoolLvActivation(
	ctx context.Context, thinPoolLv *v1alpha1.ThinPoolLv,
) (inCharge bool, deferred bool, err error) {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)
	thinPoolIsActive, err := dm.IsLvmActive(ctx, thinPoolLv.Spec.VgName, thinPoolLv.Name)
	if err != nil {
		return false, false, err
	}
	// See poolShouldBeActiveHere: on-demand activation for pending work.
	thinPoolLvShouldBeActive := poolShouldBeActiveHere(thinPoolLv)

	if thinPoolLvShouldBeActive {
		// See Issue #65: does the Volume command a forced takeover onto this
		// node?  The annotation is one-shot but stays armed until the
		// takeover establishes, so consult it on every pass, not only
		// while the foreign claim blocks us; the successful commit below
		// consumes it.
		blocked, forced := takeoverGate(ctx, r.Client, thinPoolLv, log)
		if blocked {
			return false, true, nil
		}
		if !thinPoolIsActive {
			proceed, guardErr := r.gatePoolActivation(ctx, thinPoolLv, log)
			if guardErr != nil {
				return false, false, guardErr
			}
			if !proceed {
				return false, true, nil
			}

			// activate LVM thin pool LV

			if _, lvmErr := commands.Lvm(
				"lvchange",
				"--devicesfile", thinPoolLv.Spec.VgName,
				"--activate", "ey",
				"--monitor", "y",
				thinPoolLv.Spec.VgName+"/"+thinPoolLv.Name,
			); lvmErr != nil {
				return true, false, lvmErr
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
		// ThinPoolLv); it releases when this node stops owning the pool
		// (deactivation), NOT when the annotation goes away - completing
		// a takeover consumes the annotation itself.
		//
		// Issue #60 live-run: commit the claim against the latest object,
		// not the copy this reconcile started from; see
		// commitActivationClaim.
		if err := r.commitActivationClaim(ctx, thinPoolLv, condition, forced); err != nil {
			return true, false, err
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
		if standsDownForForeignOwner(thinPoolLv) {
			log.Info("activation belongs to another node (issue #65); standing down without deactivating or touching its status bookkeeping",
				"activeOnNode", thinPoolLv.Status.ActiveOnNode, "specActiveOnNode", thinPoolLv.Spec.ActiveOnNode,
				"locallyActive", thinPoolIsActive)
			// Not a deferral: this node has no pending work here, and any
			// ownership move is a CR change that events us.
			return false, false, nil
		}

		// Issue #60 last-line guard: never deactivate this pool (and with
		// it the thin LV backing this node's NBD export) while an export
		// hosted here still has registered clients with live I/O paths.
		// The volume node controller normally finished the drain handshake
		// before letting Spec.ActiveOnNode move; requesting it here too
		// keeps odd paths self-healing, bounded by the handoff deadline.
		//
		// Issue #65 live-run guard: if the Volume still lists THIS node in
		// spec.attachToNodes, the claim did not move because we detached —
		// some other reconcile flipped it (e.g. a stale-owner flip racing
		// a takeover).  Deactivating now would pull the LV out from under
		// a possibly live local mount, exactly how the takeover lab
		// aborted an ext4 journal.  Hold until our own unstage takes us
		// out of the list; a Volume that is gone or being deleted does
		// not hold (deletion must keep making progress).
		if err := r.holdDeactivationGates(ctx, thinPoolLv); err != nil {
			return false, false, err
		}

		// Deactivate all LVM thin LVs. The `vgchange
		// --activate n --force` flag could be used on the
		// thin-pool LV instead of deactivating thin LVs
		// individually. However, the `--force` flag would hide
		// issues like thin LVs going out of sync with
		// Status.ThinLvs[] so fail noisily to aid debugging.

		if err := deactivateThinLvLocally(thinPoolLv); err != nil {
			return false, false, err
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
				return false, false, err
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
			if isForceActivated(fresh) {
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
			return false, false, err
		}
	}

	inCharge = thinPoolLv.Spec.ActiveOnNode == config.LocalNodeName &&
		(thinPoolLv.Status.ActiveOnNode == "" || thinPoolLv.Status.ActiveOnNode == config.LocalNodeName) &&
		(thinPoolLv.DeletionTimestamp == nil || len(thinPoolLv.Spec.ThinLvs) > 0)
	return inCharge, false, nil
}

// deactivateThinLvLocally deactivates all of the pool's thin LVs on this
// node (per Status.ThinLvs[]) and marks their status Inactive; the caller
// stamps the pool itself.  A gone LV is not an error (NF-13 family).
func deactivateThinLvLocally(thinPoolLv *v1alpha1.ThinPoolLv) error {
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
				return err
			}
		}

		thinLvStatus.State = v1alpha1.ThinLvStatusState{
			Name: v1alpha1.ThinLvStatusStateNameInactive,
		}
	}
	return nil
}

// isForceActivated reports whether the issue #65 ForceActivated condition
// is currently True on this pool.
func isForceActivated(thinPoolLv *v1alpha1.ThinPoolLv) bool {
	cond := meta.FindStatusCondition(thinPoolLv.Status.Conditions, v1alpha1.ThinPoolLvConditionForceActivated)
	return cond != nil && cond.Status == metav1.ConditionTrue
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
	return awaitActivationDrain(ctx, r.Client, r.APIReader, export, volume, r.recorder)
}

// holdDeactivationGates runs the last-line holds that must pass before this
// node deactivates the pool and its thin LVs (holdForExportDrain,
// holdForLocalAttach).
func (r *ThinPoolLvNodeReconciler) holdDeactivationGates(ctx context.Context, thinPoolLv *v1alpha1.ThinPoolLv) error {
	if err := r.holdForExportDrain(ctx, thinPoolLv); err != nil {
		return err
	}
	return r.holdForLocalAttach(ctx, thinPoolLv)
}

// holdForLocalAttach refuses LV deactivation on this node while the Volume
// behind this pool (same name, same namespace) still lists this node in
// spec.attachToNodes: kubelet has not finished NodeUnstageVolume here, so a
// local mount may still be consuming the device (issue #65 live test: a
// rejoined stale owner flipped the claim back and the outgoing owner ran
// lvchange -an under its own mounted filesystem).  A Volume that is gone or
// being deleted does not hold; the recheck is armed with a requeue because
// this controller only watches ThinPoolLv.
func (r *ThinPoolLvNodeReconciler) holdForLocalAttach(ctx context.Context, thinPoolLv *v1alpha1.ThinPoolLv) error {
	volume := &v1alpha1.Volume{}
	found := true
	err := r.Get(ctx, types.NamespacedName{Name: thinPoolLv.Name, Namespace: config.Namespace}, volume)
	if err != nil {
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		found = false // the Volume is already gone: nothing to protect
	}
	if !found || volume.DeletionTimestamp != nil ||
		!slices.Contains(volume.Spec.AttachToNodes, config.LocalNodeName) {
		return nil // no live attach claim here: free to deactivate
	}
	log.FromContext(ctx).Info("holding LV deactivation: the volume still has this node attached (issue #65)",
		"volume", volume.Name, "attachToNodes", volume.Spec.AttachToNodes)
	return util.NewWatchPendingAfter("waiting for this node's unstage before deactivating the LV", 30*time.Second)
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

	// Issue #647: deleting the CR supersedes the per-entry spec state.
	// A raw `kubectl delete thinpoollv` cannot mark spec.thinLvs[].state
	// Removed, while removePoolLvIfUnused gates the pool teardown on an
	// empty status.ThinLvs - without this equivalence the teardown waits
	// for a spec change that can never arrive (the CR is going away, no
	// event will ever carry one), the finalizer holds forever and the
	// CR's name stays unusable for every later provisioning
	// ("AlreadyExists: object is being deleted", the v0.25.13
	// acceptance-suite collision).  With a deletionTimestamp every spec
	// entry therefore counts as Removed - exactly the convergence path
	// the manual repair (patching the entries to Removed) proved on the
	// wedged lab CR, just driven by the controller itself.
	deleting := thinPoolLv.DeletionTimestamp != nil

	// remove thin LVs from thin-pool that have been marked for removal in Spec.ThinLvs[]

	for i := 0; i < len(thinPoolLv.Spec.ThinLvs); i++ {
		thinLvSpec := &thinPoolLv.Spec.ThinLvs[i]
		if thinLvSpec.State.Name != v1alpha1.ThinLvSpecStateNameRemoved && !deleting {
			continue
		}

		log.Info("Deleting", "thin LV", thinLvSpec.Name)

		err := r.removeThinLv(ctx, thinPoolLv, thinLvSpec.Name)
		if err != nil {
			return err
		}

		needUpdate = true
	}

	if !needUpdate && !deleting {
		return nil
	}

	// drop thin LVs from Status.ThinLvs[] that were removed by Spec.ThinLvs[]

	newThinLvs := make([]v1alpha1.ThinLvStatus, 0, len(thinPoolLv.Spec.ThinLvs))
	for i := 0; i < len(thinPoolLv.Status.ThinLvs); i++ {
		thinLvStatus := &thinPoolLv.Status.ThinLvs[i]
		thinLvSpec := thinPoolLv.Spec.FindThinLv(thinLvStatus.Name)
		if thinLvSpec == nil {
			if deleting {
				// Reality without a spec entry: with the CR going away
				// the LV is taken by this teardown too - remove it from
				// storage idempotently instead of refusing (the missing
				// -spec guard below only protects the steady state from
				// spec/status divergence bugs).
				if err := r.removeThinLv(ctx, thinPoolLv, thinLvStatus.Name); err != nil {
					return err
				}
				continue
			}
			err := errors.NewBadRequest(fmt.Sprintf("spec for volume \"%s\" went missing without requesting state Removed", thinLvStatus.Name))
			log.Error(err, "refusing to remove ThinLv")
			return err
		} else if deleting {
			// removed from storage by the pass above
			continue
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
	pathExists := r.pathExistsOnHost
	if pathExists == nil {
		pathExists = commands.PathExistsOnHost
	}
	// Update thin LV activations to match spec

	for i := range thinPoolLv.Status.ThinLvs {
		thinLvStatus := &thinPoolLv.Status.ThinLvs[i]
		thinLvSpec := thinPoolLv.Spec.FindThinLv(thinLvStatus.Name)

		shouldBeActive := thinLvSpec != nil && thinLvSpec.State.Name == v1alpha1.ThinLvSpecStateNameActive
		isActiveInStatus := thinLvStatus.State.Name == v1alpha1.ThinLvStatusStateNameActive

		path := "/dev/" + thinPoolLv.Spec.VgName + "/" + thinLvStatus.Name
		isActuallyActive, err := pathExists(path)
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
			return thinPoolFullWatchPending(err)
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
			return thinPoolFullWatchPending(err)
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

// thinPoolFullRetry is the bounded wakeup used when lvcreate refuses to
// allocate because the pool is at its space threshold. It only paces the
// retry of a create the autoextend pass could not unblock on this node
// (VG free exhausted), so a modest delay is fine and keeps the lvcreate
// chatter sane.
const thinPoolFullRetry = 10 * time.Second

// thinPoolFullWatchPending converts LVM's "thin pool at threshold" refusal
// into a WatchPending error (issue #92).
//
// lvcreate refuses new thin volumes (exit code 5) once the pool's data or
// metadata usage crossed its autoextend threshold - "Cannot create new
// thin volume, free space in thin pool <pool> reached threshold" (and the
// metadata-space variants). Unlike a broken request, this is a waitable
// condition: the autoextend pass grows the pool (metadata before data - a
// new snapshot device consumes metadata too) and a later pass creates the
// LV. Returning it as a hard error livelocked snapshot creation before the
// fix, so Reconcile requeues it with a bounded delay instead. Unknown
// errors pass through unchanged.
func thinPoolFullWatchPending(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if strings.Contains(msg, "free space in thin pool") || strings.Contains(msg, "reached threshold") {
		return util.NewWatchPendingAfter(
			"thin pool is at its space threshold and could not be extended on this node; retrying (issue #92)",
			thinPoolFullRetry,
		)
	}
	return err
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
			// Carry the storage generation of the read too: the caller's
			// copy may status-update again later in the same reconcile
			// (autoextend's Expandable condition, a created thin LV), and
			// re-writing through the pre-claim resourceVersion would
			// conflict against our own claim write.
			thinPoolLv.ResourceVersion = fresh.ResourceVersion
			return nil
		}
		fresh.Status.ObservedGeneration = fresh.Generation
		if err := r.Status().Update(ctx, fresh); err != nil {
			return err
		}
		thinPoolLv.Status = fresh.Status
		thinPoolLv.ResourceVersion = fresh.ResourceVersion
		return nil
	})
}

// commitActivationClaim stamps this node as the activation owner (Active
// condition True, Status.ActiveOnNode local) through the write-time guard
// of updateActivationStatus, maintaining the issue #65 ForceActivated
// latch on the SAME fresh copy: the latch claims a fenced former owner,
// so it must be evaluated -- and its ActivationForcedTakeover events
// emitted -- against write-time reality, never a stale reconcile copy
// (issue #65 composes with the issue #60 guard: the claim pins decide WHO
// claims, the guard decides WHEN writes happen).  When the claim was
// forced, committing it also CONSUMES the one-shot force-activate
// annotation (consumeForceTakeover) - establishment and consumption share
// one code path, so an established takeover can never leave the command
// armed.
func (r *ThinPoolLvNodeReconciler) commitActivationClaim(
	ctx context.Context,
	thinPoolLv *v1alpha1.ThinPoolLv,
	condition metav1.Condition,
	forced bool,
) error {
	var takeoverLatched bool
	formerOwner := ""
	if err := r.updateActivationStatus(ctx, thinPoolLv, func(fresh *v1alpha1.ThinPoolLv) (bool, error) {
		changed := meta.SetStatusCondition(&fresh.Status.Conditions, condition)
		latched, forceCondChanged := r.syncForceActivatedCondition(fresh, forced)
		takeoverLatched = latched
		formerOwner = fresh.Status.ActiveOnNode
		if fresh.Status.ActiveOnNode != config.LocalNodeName {
			fresh.Status.ActiveOnNode = config.LocalNodeName
			changed = true
		}
		return changed || forceCondChanged, nil
	}); err != nil {
		return err
	}
	if takeoverLatched {
		r.forcedTakeoverEvents(ctx, thinPoolLv, formerOwner)
	}
	if forced {
		// Issue #65 one-shot: this commit established the takeover the
		// annotation commanded - this node now holds the activation
		// claim.  Consume the annotation so it can never re-flip
		// ownership from a later live owner; the ForceActivated latch -
		// held until this node deactivates the pool - keeps the takeover
		// auditable and the stale-owner stand-down guard armed.
		// Annotating the same node again re-arms (docs/1 runbook).
		if err := r.consumeForceTakeover(ctx, thinPoolLv.Name); err != nil {
			return err
		}
	}
	return nil
}
