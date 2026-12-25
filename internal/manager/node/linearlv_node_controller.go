// SPDX-License-Identifier: Apache-2.0

// Node-side execution of LinearLv requests (issue #304, KSA-01).
//
// The Linear LV lifecycle used to run LVM commands inside the cluster
// controller, which is deployed without host access in both shipped
// installs (no hostPID, capabilities.drop) - nsenter into PID 1 fails
// EPERM there, so Linear provisioning could never complete.  This
// reconciler is the other half of the fix: the cluster controller writes
// generation-aware LinearLv requests, and here - on a node manager that
// DOES have host rights (the ThinPoolLv pool provisioning moved for the
// same reason, see thinpoollv_node_controller.go) - a first-writer election
// claims each request, runs the LVM commands idempotently and reports
// LVMComplete; the cluster controller publishes afterwards (safe-to-publish).
//
// Crash semantics: the claim carries a lease.  An executor that dies
// mid-generation leaves the claim to expire, and the next storage-eligible
// node probes the storage before touching it (LV names are deterministic:
// LV name == Volume name), so failover never re-runs a destructive command
// for work that already landed - an existing, ownership-tagged LV is
// adopted, exactly like LvmLvCreateIdempotent's "already exists" rule
// (issue #307).

package node

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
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
	"kubusan.io/kubusan/internal/manager/common/storageplan"
)

type LinearLvNodeReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// APIReader reads straight from the API server, bypassing the
	// informer cache: the first-writer election must never decide from a
	// snapshot that still shows a pre-claim status (same reason as
	// ThinPoolLvNodeReconciler.APIReader).
	APIReader client.Reader

	recorder record.EventRecorder
}

func SetUpLinearLvNodeReconciler(mgr ctrl.Manager) error {
	r := &LinearLvNodeReconciler{
		Client:    client.NewNamespacedClient(mgr.GetClient(), config.Namespace),
		APIReader: mgr.GetAPIReader(),
		Scheme:    mgr.GetScheme(),
		recorder:  mgr.GetEventRecorderFor("kubusan-linearlv-node"),
	}

	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: config.MaxConcurrentReconciles}).
		For(&v1alpha1.LinearLv{}).
		Complete(r)
}

// +kubebuilder:rbac:groups=kubusan.io,resources=linearlvs,verbs=get;list;watch;update;patch,namespace=kubusan-system
// +kubebuilder:rbac:groups=kubusan.io,resources=linearlvs/status,verbs=get;update;patch,namespace=kubusan-system

const (
	// executorLease bounds how long a Claimed/Failed status keeps a
	// generation away from the next storage-eligible node.  Every LVM
	// command is bounded by commands.DefaultHostCmdTimeout (300 s), so a
	// live executor always refreshes or finishes well inside 10 minutes;
	// after that the holder is presumed dead and failover starts.  Chosen
	// generously because a premature steal means two executors racing the
	// same idempotent commands - legal, but noisier than waiting.
	executorLease = 10 * time.Minute

	// workPollRequeue re-kicks a pass that found work it could not take
	// (no eligibility signal yet, a foreign claim without a readable
	// lease): the controller watches only LinearLvs, and nothing about
	// the CR changes while we wait for inventory freshness or a lease to
	// lapse (the poolActivationDeferralRequeue lesson).
	workPollRequeue = 30 * time.Second
)

// terminalError marks an executor verdict that a plain retry cannot fix
// (a foreign LV squatting the name).  Everything else stays recoverable:
// the pass keeps the claim, records the message and returns the error for
// a backoff retry.
type terminalError struct{ err error }

func (e *terminalError) Error() string { return e.err.Error() }
func (e *terminalError) Unwrap() error { return e.err }

func terminal(format string, args ...any) error { return &terminalError{fmt.Errorf(format, args...)} }

func (r *LinearLvNodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	log.Info("LinearLvNodeReconciler entered")
	defer log.Info("LinearLvNodeReconciler exited")

	linearLv := &v1alpha1.LinearLv{}
	if err := r.Get(ctx, req.NamespacedName, linearLv); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if linearLv.DeletionTimestamp != nil {
		return ctrl.Result{}, r.reconcileDeleting(ctx, linearLv)
	}

	// Resume our own in-flight claim: no eligibility gate here.  The
	// claim is ours; if the storage vanished underneath us the commands
	// fail loudly and the backoff retries, and standing down would strand
	// the generation until the lease expires for nobody.
	resume := linearLv.Status.Phase == v1alpha1.LinearLvPhaseClaimed &&
		linearLv.Status.ObservedGeneration == linearLv.Generation &&
		linearLv.Status.ExecutorNode == config.LocalNodeName

	if !resume {
		switch {
		case claimableAgainst(linearLv):
			if eligible, err := r.storageEligible(ctx, linearLv.Spec.VgName); err != nil {
				return ctrl.Result{}, err
			} else if !eligible {
				// Not a storage-eligible node for this VG: other nodes race;
				// the requeue covers the inventory turning fresh without any
				// event on this CR.
				log.Info("node is not storage-eligible for this VG; not claiming",
					"vg", linearLv.Spec.VgName)
				return ctrl.Result{RequeueAfter: workPollRequeue}, nil
			}

			claimed, err := r.claim(ctx, linearLv)
			if err != nil {
				return ctrl.Result{}, err
			}
			if !claimed {
				// A foreign node holds an unexpired claim (or won the race).
				return ctrl.Result{RequeueAfter: r.recheckDelay(ctx, linearLv.Name)}, nil
			}
			// Re-read so the work below sees the status the claim produced.
			if err := r.Get(ctx, req.NamespacedName, linearLv); err != nil {
				return ctrl.Result{}, client.IgnoreNotFound(err)
			}
		case (linearLv.Status.Phase == v1alpha1.LinearLvPhaseClaimed ||
			linearLv.Status.Phase == v1alpha1.LinearLvPhaseFailed) && !leaseExpired(linearLv):
			// A live foreign executor owns this generation; wake up at its
			// lease boundary in case it dies silently.
			return ctrl.Result{RequeueAfter: r.recheckDelay(ctx, linearLv.Name)}, nil
		default:
			// LVMComplete awaits the cluster's publication; Published
			// generations are done; nothing to do here.
			return ctrl.Result{}, nil
		}
	}

	err := r.execute(ctx, linearLv)
	if err == nil {
		return ctrl.Result{}, nil
	}

	if term, ok := err.(*terminalError); ok {
		// Loud, terminal, and retryable only after the lease lets another
		// (or this, when the obstruction clears) node try again.
		log.Error(term, "linear LV request failed terminally")
		r.sendEvent(linearLv, corev1.EventTypeWarning, "LinearLvFailed", term.Error())
		if sErr := r.stampFailed(ctx, linearLv, term.Error()); sErr != nil {
			return ctrl.Result{}, sErr
		}
		return ctrl.Result{}, term
	}

	// Transient failure: record it on the claim and let the backoff retry
	// the resumed pass quickly; the claim stays ours.
	if sErr := r.stampMessage(ctx, linearLv, err.Error()); sErr != nil {
		log.Error(sErr, "could not record linear LV failure message")
	}
	return ctrl.Result{}, err
}

// reconcileDeleting releases our finalizer once the storage side matches
// what the deletion means: a Remove request's LV is removed (idempotent,
// adopting a crash between lvremove and the status write), any other
// deletion (owner-GC of a request whose LV was already handled, or a
// manual delete of a mid-air request) must NEVER touch the LV - the
// Volume CR, not the request, owns the data decision.
func (r *LinearLvNodeReconciler) reconcileDeleting(ctx context.Context, linearLv *v1alpha1.LinearLv) error {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	if !controllerutil.ContainsFinalizer(linearLv, config.Finalizer) {
		return nil // nobody claimed us; nothing to guard
	}

	if linearLv.Spec.Mode == v1alpha1.LinearLvModeRemove {
		if err := r.removeLinearLv(ctx, linearLv); err != nil {
			return err
		}
	} else {
		log.Info("LinearLv deleted without Remove mode; leaving the LV itself alone (data decision belongs to the Volume)",
			"mode", linearLv.Spec.Mode)
	}

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh := &v1alpha1.LinearLv{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(linearLv), fresh); err != nil {
			return client.IgnoreNotFound(err)
		}
		if !controllerutil.RemoveFinalizer(fresh, config.Finalizer) {
			return nil
		}
		return r.Update(ctx, fresh)
	})
}

// storageEligible answers whether this node may run LVM work for vgName,
// from the inventory signals that already exist (issue #270/272): the
// node's own fresh entry in the device-inventory CR must currently
// resolve the VG (status.nodes[].volumeGroups).  That is exactly the
// property "can see and activate this shared VG" - a node that does not
// report it must not claim, so operators can schedule the cluster manager
// (and unqualified nodes) freely away from the storage workers.
func (r *LinearLvNodeReconciler) storageEligible(ctx context.Context, vgName string) (bool, error) {
	inv := &v1alpha1.KubuSanDeviceInventory{}
	key := types.NamespacedName{Name: config.DeviceInventoryCRName, Namespace: config.Namespace}
	if err := r.reader().Get(ctx, key, inv); err != nil {
		if errors.IsNotFound(err) {
			// No inventory at all (brand-new install): nobody has proof
			// of storage access yet; claiming blind would put LVM commands
			// on nodes without the VG.  The cluster controller creates the
			// CR immediately at startup, so this is a startup race the
			// workPollRequeue rides out.
			return false, nil
		}
		return false, err
	}
	now := time.Now()
	for i := range inv.Status.Nodes {
		node := &inv.Status.Nodes[i]
		if node.Name != config.LocalNodeName {
			continue
		}
		if now.Sub(node.ObservedAt.Time) > storageplan.FreshWindow {
			return false, nil // stale report: say nothing about now
		}
		return slices.Contains(node.VolumeGroups, vgName), nil
	}
	return false, nil
}

// claim takes the first-writer election for the current generation with a
// fresh (uncached) read and an optimistic-concurrency write, following the
// guarded-commit discipline ThinPoolLv established.  The brief sketched
// SSA for this step; the guarded status write is what ThinPoolLv actually
// prescribes ("ownership checks at WRITE time on a fresh copy") and it
// composes with the phase state machine in one write.
func (r *LinearLvNodeReconciler) claim(ctx context.Context, linearLv *v1alpha1.LinearLv) (bool, error) {
	log := log.FromContext(ctx).WithValues("linearLv", linearLv.Name, "nodeName", config.LocalNodeName)

	// The finalizer first (so a deletion racing the claim is still
	// intercepted by reconcileDeleting and the LV cannot vanish with the
	// CR while work is in flight).
	if controllerutil.AddFinalizer(linearLv, config.Finalizer) {
		if err := r.Update(ctx, linearLv); err != nil {
			return false, err
		}
	}

	taken := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh := &v1alpha1.LinearLv{}
		if err := r.reader().Get(ctx, client.ObjectKeyFromObject(linearLv), fresh); err != nil {
			return client.IgnoreNotFound(err)
		}
		if !claimableAgainst(fresh) {
			taken = false
			return nil
		}
		now := metav1.Now()
		fresh.Status.Phase = v1alpha1.LinearLvPhaseClaimed
		fresh.Status.ExecutorNode = config.LocalNodeName
		fresh.Status.ClaimedAt = &now
		fresh.Status.ObservedGeneration = fresh.Generation
		fresh.Status.Message = ""
		if err := r.Status().Update(ctx, fresh); err != nil {
			return err
		}
		taken = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if taken {
		log.Info("Claimed LinearLv request", "generation", linearLv.Generation,
			"mode", linearLv.Spec.Mode)
	}
	return taken, nil
}

// claimableAgainst is the first-writer election rule evaluated at write
// time on a fresh copy:
//
//   - Claimed/Failed generations belong to their holder until the lease
//     expires; expiry makes them fair game (crash failover, terminal retry).
//   - Every other phase (Pending, LVMComplete, Published) is claimable
//     exactly when a spec change bumped the generation past what the
//     status observed: a grow or remove request after a published create
//     (or a create after a crashed predecessor's stale completion) is new
//     work even though the object once completed.
func claimableAgainst(fresh *v1alpha1.LinearLv) bool {
	switch fresh.Status.Phase {
	case v1alpha1.LinearLvPhaseClaimed, v1alpha1.LinearLvPhaseFailed:
		return leaseExpired(fresh)
	default:
		return fresh.Status.ObservedGeneration < fresh.Generation
	}
}

// leaseExpired reports whether the holder of the current claim/verdict has
// outlived executorLease.  A missing ClaimedAt predates the lease protocol
// and counts as expired.
func leaseExpired(linearLv *v1alpha1.LinearLv) bool {
	if linearLv.Status.ClaimedAt == nil {
		return true
	}
	return time.Since(linearLv.Status.ClaimedAt.Time) > executorLease
}

// recheckDelay waits only as long as the blocking lease still runs, so a
// dead executor is replaced at its lease boundary rather than on a poll
// tick.
func (r *LinearLvNodeReconciler) recheckDelay(ctx context.Context, name string) time.Duration {
	fresh := &v1alpha1.LinearLv{}
	if err := r.reader().Get(ctx, types.NamespacedName{Name: name, Namespace: config.Namespace}, fresh); err != nil {
		return workPollRequeue
	}
	if fresh.Status.ClaimedAt == nil {
		return workPollRequeue
	}
	remaining := executorLease - time.Since(fresh.Status.ClaimedAt.Time)
	if remaining < time.Second {
		remaining = time.Second
	}
	if remaining > 2*workPollRequeue {
		remaining = 2 * workPollRequeue
	}
	return remaining
}

// execute runs the LVM work for the claimed generation and reports
// LVMComplete through a guarded status write.
func (r *LinearLvNodeReconciler) execute(ctx context.Context, linearLv *v1alpha1.LinearLv) error {
	log := log.FromContext(ctx).WithValues("linearLv", linearLv.Name, "nodeName", config.LocalNodeName)

	var (
		sizeBytes int64
		lvPath    string
		err       error
	)
	switch linearLv.Spec.Mode {
	case v1alpha1.LinearLvModeCreate, v1alpha1.LinearLvModeGrow:
		sizeBytes, err = r.ensureLinearLv(ctx, linearLv)
		if err == nil {
			lvPath = fmt.Sprintf("/dev/%s/%s", linearLv.Spec.VgName, linearLv.Spec.VolumeName)
		}
	case v1alpha1.LinearLvModeRemove:
		err = r.removeLinearLv(ctx, linearLv)
	default:
		err = terminal("unsupported LinearLv mode %q", linearLv.Spec.Mode)
	}
	if err != nil {
		return err
	}

	// Issue #616: a cross-mode clone target is populated on the node
	// where the SOURCE thin pool is active (lvmlockd whole-locks the pool
	// and every LV in it there), and sanlock keeps a whole-LV active on
	// exactly ONE node.  lvcreate brought this LV up HERE; the
	// executor's own Volume-level release (reconcileLinear) only runs
	// once the Volume is Available - which waits for that population -
	// so holding on to the activation deadlocks the population node with
	// "LV locked by other host" (OCP5 evidence in issue #616).  Release
	// now, strictly before LVMComplete: at this point the generation
	// provably has no consumer (the CSI CreateVolume blocks until
	// Available, so no PV exists yet, hence no mount and no population
	// label), and the release precedes publication and label by
	// construction.  Gate on Create: Grow may converge an LV whose
	// previous generation is still mounted elsewhere while Available is
	// revoked, and non-clone/empty targets keep today's behaviour
	// bit-for-bit (their population runs on THIS node and ends with
	// lvchange -an).  Adoption of a crashed predecessor's create takes
	// the same path under the same predicate: generation 1 of a clone
	// target could never have been mounted, and a retry after a failed
	// release must converge instead of silently keeping the LV active.
	if linearLv.Spec.Mode == v1alpha1.LinearLvModeCreate {
		cloneTarget, err := r.ownerIsCloneTarget(ctx, linearLv)
		if err != nil {
			return err
		}
		if cloneTarget {
			if err := r.releaseCreateActivation(ctx, linearLv); err != nil {
				return err // claim stays; the retry pass adopts and releases
			}
		}
	}

	log.Info("LinearLv LVM work done", "mode", linearLv.Spec.Mode, "sizeBytes", sizeBytes)
	return r.stampComplete(ctx, linearLv, sizeBytes, lvPath)
}

// ownerIsCloneTarget answers whether the Volume owning this request was
// created FROM a data source (CloneVolume / CloneSnapshot restore) and
// will therefore be populated on the source pool's activation node, not
// here (issue #616).  It reads through the uncached reader, like the
// claim election.  A missing owner (deletion racing the create) is NOT a
// clone target for release purposes: the deletion flow deactivates the LV
// on every node anyway (deactivateLinearForDeletion), so releasing here
// would be redundant guesswork.
func (r *LinearLvNodeReconciler) ownerIsCloneTarget(ctx context.Context, linearLv *v1alpha1.LinearLv) (bool, error) {
	for _, ref := range linearLv.OwnerReferences {
		if ref.Kind != "Volume" {
			continue
		}
		volume := &v1alpha1.Volume{}
		if err := r.reader().Get(ctx, types.NamespacedName{
			Name: ref.Name, Namespace: linearLv.Namespace,
		}, volume); err != nil {
			if errors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}
		switch volume.Spec.Contents.ContentsType {
		case v1alpha1.VolumeContentsTypeCloneVolume, v1alpha1.VolumeContentsTypeCloneSnapshot:
			return true, nil
		}
		return false, nil
	}
	return false, nil
}

// releaseCreateActivation takes the freshly realized clone-target LV out
// of activation on this node (issue #616).  An LV (or VG) that vanished
// under us is clear as far as this release is concerned.  Everything else
// is an error the caller fails the pass with: the claim stays and the
// retry reaches the same release through the adoption path, so a transient
// lockd hiccup cannot leave the activation dangling.
func (r *LinearLvNodeReconciler) releaseCreateActivation(ctx context.Context, linearLv *v1alpha1.LinearLv) error {
	log := log.FromContext(ctx).WithValues("linearLv", linearLv.Name, "nodeName", config.LocalNodeName)
	output, err := commands.Lvm("lvchange",
		"--devicesfile", linearLv.Spec.VgName,
		"--activate", "n",
		linearLv.Spec.VgName+"/"+linearLv.Spec.VolumeName)
	if err != nil && !lvmLvGone(err, output.Combined) {
		return err
	}
	log.Info("Released the create-time activation of the clone target LV (issue #616): the population node owns activation from here")
	return nil
}

// ensureLinearLv realizes "an LV named VolumeName exists at
// requestedSizeBytes" with the existing linear naming and creation
// conventions (LV name == Volume name, the same lvcreate flags the
// pre-#304 cluster path used).  The existence probe is what makes
// executor failover safe: a crashed predecessor's lvcreate is adopted
// (ownership tags prove it, issue #307), never re-run destructively.
func (r *LinearLvNodeReconciler) ensureLinearLv(ctx context.Context, linearLv *v1alpha1.LinearLv) (int64, error) {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)
	vgName := linearLv.Spec.VgName
	lvName := linearLv.Spec.VolumeName

	tags, err := commands.LvmLvGetTags(vgName, lvName)
	switch {
	case err == nil: // LV exists
		if !commands.LvCarriesOwnershipTag(tags, linearLv.Spec.Binding) {
			return 0, terminal("refusing to adopt pre-existing volume %s/%s: it does not carry the %q ownership tag (tags: %s)",
				vgName, lvName, commands.ManagedTag, strings.Join(tags, " "))
		}
		log.Info("Adopting existing linear LV (idempotent after a crash or double request)",
			"lv", vgName+"/"+lvName)
	case lvGoneError(err):
		log.Info("Creating linear LV", "lv", vgName+"/"+lvName,
			"sizeBytes", linearLv.Spec.RequestedSizeBytes)
		if _, err := commands.LvmLvCreateIdempotent(
			linearLv.Spec.Binding,
			"--devicesfile", vgName,
			"--activate", "ey",
			"--zero", "y",
			"--wipesignatures", "n", // wipe without asking
			"--type", "linear",
			"--metadataprofile", config.LvmProfileName,
			"--name", lvName,
			"--size", fmt.Sprintf("%db", linearLv.Spec.RequestedSizeBytes),
			vgName,
		); err != nil {
			return 0, err
		}
	default:
		return 0, err
	}

	// Converge the size in every path (fresh create may round differently;
	// a grow must extend; an adopted LV may be smaller than requested).
	// lvextend only ever grows and is idempotent at target size.
	if _, err := commands.LvmLvExtendIdempotent(
		"--devicesfile", vgName,
		"--size", fmt.Sprintf("%db", linearLv.Spec.RequestedSizeBytes),
		vgName+"/"+lvName,
	); err != nil {
		return 0, err
	}

	return commands.LvmSize(vgName, lvName)
}

// removeLinearLv idempotently removes the LV, probing first so a failover
// after a crashed lvremove costs only the probe (no second destructive
// call).
func (r *LinearLvNodeReconciler) removeLinearLv(ctx context.Context, linearLv *v1alpha1.LinearLv) error {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)
	vgName := linearLv.Spec.VgName
	lvName := linearLv.Spec.VolumeName

	if _, err := commands.LvmLvGetTags(vgName, lvName); err != nil {
		if lvGoneError(err) {
			log.Info("linear LV is already gone; removal is complete", "lv", vgName+"/"+lvName)
			return nil
		}
		return err
	}

	log.Info("Removing linear LV", "lv", vgName+"/"+lvName)
	_, err := commands.LvmLvRemoveIdempotent(
		"--devicesfile", vgName,
		fmt.Sprintf("%s/%s", vgName, lvName),
	)
	return err
}

// lvGoneError recognizes LVM's "failed to find" answer (both spellings,
// and a missing VG, which cannot carry the LV either) as "absent" — the
// same convention as LvmLvRemoveIdempotent and thinLvExistsOnStorage.
func lvGoneError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "ailed to find")
}

// stampComplete reports LVMComplete through the guarded fresh write: only
// while we still hold the claim for that generation.  If the claim moved
// on mid-work, our idempotent LVM work was harmless and the new owner
// commits its own reality (issue #60 lesson).
func (r *LinearLvNodeReconciler) stampComplete(ctx context.Context, linearLv *v1alpha1.LinearLv, sizeBytes int64, lvPath string) error {
	return r.guardedStatusUpdate(ctx, linearLv, func(fresh *v1alpha1.LinearLv) bool {
		if fresh.Status.Phase != v1alpha1.LinearLvPhaseClaimed ||
			fresh.Status.ExecutorNode != config.LocalNodeName ||
			fresh.Status.ObservedGeneration != fresh.Generation {
			return false
		}
		fresh.Status.Phase = v1alpha1.LinearLvPhaseLVMComplete
		fresh.Status.SizeBytes = sizeBytes
		fresh.Status.LvPath = lvPath
		fresh.Status.Message = ""
		return true
	})
}

// stampFailed records the terminal verdict for the generation we hold.
func (r *LinearLvNodeReconciler) stampFailed(ctx context.Context, linearLv *v1alpha1.LinearLv, message string) error {
	return r.guardedStatusUpdate(ctx, linearLv, func(fresh *v1alpha1.LinearLv) bool {
		if fresh.Status.Phase != v1alpha1.LinearLvPhaseClaimed ||
			fresh.Status.ExecutorNode != config.LocalNodeName ||
			fresh.Status.ObservedGeneration != fresh.Generation {
			return false
		}
		fresh.Status.Phase = v1alpha1.LinearLvPhaseFailed
		fresh.Status.Message = clipMessage(message)
		return true
	})
}

// stampMessage records a transient failure without leaving Claimed, so the
// resume path keeps this node's fast backoff retry.
func (r *LinearLvNodeReconciler) stampMessage(ctx context.Context, linearLv *v1alpha1.LinearLv, message string) error {
	return r.guardedStatusUpdate(ctx, linearLv, func(fresh *v1alpha1.LinearLv) bool {
		if fresh.Status.Phase != v1alpha1.LinearLvPhaseClaimed ||
			fresh.Status.ExecutorNode != config.LocalNodeName ||
			fresh.Status.ObservedGeneration != fresh.Generation {
			return false
		}
		updated := clipMessage(message)
		if fresh.Status.Message == updated {
			return false
		}
		fresh.Status.Message = updated
		return true
	})
}

func clipMessage(message string) string {
	const maxMessageLen = 512
	if len(message) <= maxMessageLen {
		return message
	}
	return message[:maxMessageLen]
}

// guardedStatusUpdate applies mutate to a fresh copy obtained through the
// uncached reader and writes only the fields mutate changed, retrying
// conflicts - the claim discipline of ThinPoolLvNodeReconciler.
// updateActivationStatus, transplanted to LinearLv's smaller surface.
func (r *LinearLvNodeReconciler) guardedStatusUpdate(
	ctx context.Context,
	linearLv *v1alpha1.LinearLv,
	mutate func(*v1alpha1.LinearLv) bool,
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh := &v1alpha1.LinearLv{}
		if err := r.reader().Get(ctx, client.ObjectKeyFromObject(linearLv), fresh); err != nil {
			return client.IgnoreNotFound(err)
		}
		if !mutate(fresh) {
			linearLv.Status = fresh.Status
			linearLv.ResourceVersion = fresh.ResourceVersion
			return nil
		}
		if err := r.Status().Update(ctx, fresh); err != nil {
			return err
		}
		linearLv.Status = fresh.Status
		linearLv.ResourceVersion = fresh.ResourceVersion
		return nil
	})
}

func (r *LinearLvNodeReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// sendEvent best-effort mirrors ThinPoolLv's event discipline; the
// recorder is nil in tests that do not need it.
func (r *LinearLvNodeReconciler) sendEvent(linearLv *v1alpha1.LinearLv, eventType, reason, message string) {
	if r.recorder == nil {
		return
	}
	// Fetch the newest object so the event cannot be recorded against a
	// stale resourceVersion; events are documentation, never blocking.
	fresh := &v1alpha1.LinearLv{}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(linearLv), fresh); err != nil {
		return
	}
	r.recorder.Event(fresh, eventType, reason, message)
}
