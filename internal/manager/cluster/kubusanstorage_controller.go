// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"k8s.io/apimachinery/pkg/api/equality"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/conditions"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/common/storageplan"
)

// The KubuSanStorage cluster-side reconciler (issue #131): it turns
// the per-node discovery entries (written by each node's
// KubuSanStorageNodeReconciler) into the aggregated view an
// administrator acts on - the Covered condition (which nodes see
// which declared LUN, by name), the candidate list (LUNs every node
// sees), the volume-group aggregate, and the Configured verdict.
// This controller never touches a host; the mutations it informs
// (pvcreate/vgcreate/vgextend) are executed on the nodes once
// spec.enableSetup is true (follow-up to this discovery slice).

const (
	// storageProbeFieldOwner mirrors the node-side owner; the two
	// writers partition status through server-side apply and may
	// never collide.
	storageReconcilerFieldOwner = "kubusan-storage-controller"

	// storageReconcileRequeue bounds how long time-based transitions
	// (a node going silent) take to be noticed without events.
	storageReconcileRequeue = 60 * time.Second

	// nodeComponentLabel selects the driver's node workload pods;
	// their union (over pending+running pods) is the expected-node
	// set the coverage is judged over.
	nodeComponentLabel = "app.kubernetes.io/component"
	nodeComponentValue = "node-controller-manager"

	// storageReportStaleness is the shared freshness window from the
	// storageplan package, aliased so the computation below reads
	// naturally.
	storageReportStaleness = storageplan.FreshWindow
)

type KubuSanStorageReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// APIReader reads pods straight from the API server: the
	// driver's RBAC grants pods get/list but not watch, so the pod
	// view must not go through the informer cache (same pattern as
	// VolumeReconciler.APIReader).
	APIReader client.Reader

	// Recorder hosts the Warning event of the uninstall in-use guard
	// (issue #347) on the KubuSanStorage CR that is deleting.
	Recorder record.EventRecorder

	// expectedNodes lists the nodes the driver's node workload runs
	// (or is scheduled) on.  Production is scheduledNodes; unit
	// tests inject the matrix directly.
	expectedNodes func(ctx context.Context) ([]string, error)
}

func SetUpKubuSanStorageReconciler(mgr ctrl.Manager) error {
	r := &KubuSanStorageReconciler{
		Client:    client.NewNamespacedClient(mgr.GetClient(), config.Namespace),
		APIReader: mgr.GetAPIReader(),
		Scheme:    mgr.GetScheme(),
		Recorder:  mgr.GetEventRecorderFor("kubusan-storage-cluster"),
	}
	r.expectedNodes = r.scheduledNodes

	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: config.MaxConcurrentReconciles}).
		For(&v1alpha1.KubuSanStorage{}).
		// Issue #347: the uninstall guard must wake the moment the last
		// attachment goes away, not only on its 30 s requeue - Volume
		// and ThinPoolLv changes enqueue the deleting CRs of their VG.
		Watches(&v1alpha1.Volume{}, handler.EnqueueRequestsFromMapFunc(r.mapVolumeToStorage)).
		Watches(&v1alpha1.ThinPoolLv{}, handler.EnqueueRequestsFromMapFunc(r.mapVolumeToStorage)).
		Complete(r)
}

// +kubebuilder:rbac:groups=kubusan.io,resources=kubusanstorages,verbs=get;list;watch;update,namespace=kubusan-system
// +kubebuilder:rbac:groups=kubusan.io,resources=kubusanstorages/status,verbs=get;patch,namespace=kubusan-system

// scheduledNodes derives the expected-node set from the driver's own
// node pods: every node with a pending-or-running node-controller-
// manager pod is a node that must see the declared LUNs.  Reading
// pods (get/list, ClusterRole) needs no watch, so this goes through
// the APIReader.
func (r *KubuSanStorageReconciler) scheduledNodes(ctx context.Context) ([]string, error) {
	var pods corev1.PodList
	if err := r.APIReader.List(ctx, &pods, client.InNamespace(config.Namespace),
		client.MatchingLabelsSelector{
			Selector: labels.SelectorFromSet(labels.Set{nodeComponentLabel: nodeComponentValue}),
		}); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	nodes := []string{}
	for _, pod := range pods.Items {
		if pod.Spec.NodeName == "" {
			continue
		}
		if pod.Status.Phase != corev1.PodPending && pod.Status.Phase != corev1.PodRunning {
			continue
		}
		if !seen[pod.Spec.NodeName] {
			seen[pod.Spec.NodeName] = true
			nodes = append(nodes, pod.Spec.NodeName)
		}
	}
	sort.Strings(nodes)
	return nodes, nil
}

func (r *KubuSanStorageReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var cr v1alpha1.KubuSanStorage
	if err := r.Get(ctx, req.NamespacedName, &cr); err != nil {
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// The uninstall in-use guard (issue #347) owns the deletion path
	// entirely: no coverage aggregation while a CR is Terminating.
	if cr.DeletionTimestamp != nil {
		return r.reconcileUninstall(ctx, &cr)
	}

	// Upgrade path: KubuSanStorage CRs created before the guard existed
	// pick up its finalizer on their next ordinary pass, so an uninstall
	// started later is guarded even for pre-existing CRs.
	if controllerutil.AddFinalizer(&cr, config.UninstallGuardFinalizer) {
		if err := r.Update(ctx, &cr); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}

	// Console integration: nothing to do here (issue #517 reversed the
	// marker bookkeeping of issue #469) - the plugin enabler stays
	// armed as long as the operator runs, live CRs and empty storage
	// states alike, and retires any leftover marker itself.

	// Direct construction (tests) without an injected expectation:
	// fall back to the production pod view rather than panic.
	expectedFn := r.expectedNodes
	if expectedFn == nil {
		expectedFn = r.scheduledNodes
	}
	expected, err := expectedFn(ctx)
	if err != nil {
		// Without the pod view the coverage question cannot be
		// answered honestly; retry rather than claim anything.
		return ctrl.Result{}, err
	}

	newStatus := computeKubuSanStorageStatus(&cr, expected, time.Now())

	if !storageStatusChanged(cr.Status, newStatus) {
		return ctrl.Result{RequeueAfter: storageReconcileRequeue}, nil
	}

	// Server-side apply of the aggregate fields only (conditions,
	// observedGeneration, vg, candidates); status.nodes belongs to the
	// node-side field owner and is deliberately absent here, so
	// neither writer can clobber the other's fields.
	apply := &v1alpha1.KubuSanStorage{}
	apply.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("KubuSanStorage"))
	apply.Name = cr.Name
	apply.Namespace = cr.Namespace
	apply.Status = newStatus
	if err := r.Status().Patch(ctx, apply, client.Apply,
		client.FieldOwner(storageReconcilerFieldOwner), client.ForceOwnership); err != nil {
		return ctrl.Result{}, err
	}
	logger.V(1).Info("storage status updated", "nodes", len(newStatus.Nodes))

	// Issue #484: every condition transition this controller just
	// wrote gets exactly one event on the CR, so `kubectl describe`
	// tells the coverage/configured/setup story end-to-end.
	r.emitConditionTransitions(&cr, newStatus)

	// The staleness of entries is time-based, not event-based: keep
	// re-arming so a node falling silent flips Covered within the
	// staleness window without waiting for anyone else to write.
	return ctrl.Result{RequeueAfter: storageReconcileRequeue}, nil
}

// emitConditionTransitions fires one event per condition status
// transition (issue #484).  Warning when the CR leaves a healthy
// state, Normal when it arrives in one: Covered, Configured and Setup
// are healthy when True; Abnormal is the mirror image (healthy when
// False).  The event's Reason is the condition's own machine-readable
// Reason, so event and condition can never drift apart.
//
// A condition appearing for the FIRST time is deliberately silent: a
// freshly created CR opens with Covered/Configured/Setup False purely
// because the inventory has not filled in yet - that is the normal
// birth sequence, not a failure, and Warning events for it would
// train operators to ignore Warnings.  Transitions after that are
// exactly the states an operator wants told: covered -> silent nodes,
// VG vanished, setup executor failed - and every recovery back.
func (r *KubuSanStorageReconciler) emitConditionTransitions(
	cr *v1alpha1.KubuSanStorage, newStatus v1alpha1.KubuSanStorageStatus,
) {
	if r.Recorder == nil {
		return
	}
	for _, w := range []struct {
		condType   string
		healthyIsT bool
	}{
		{StorageConditionCovered, true},
		{StorageConditionConfigured, true},
		{StorageConditionSetup, true},
		{StorageConditionAbnormal, false},
	} {
		old := meta.FindStatusCondition(cr.Status.Conditions, w.condType)
		next := meta.FindStatusCondition(newStatus.Conditions, w.condType)
		if old == nil || next == nil || old.Status == next.Status {
			continue // no transition: nothing new to tell
		}
		eventType := corev1.EventTypeWarning
		if (next.Status == metav1.ConditionTrue) == w.healthyIsT {
			eventType = corev1.EventTypeNormal
		}
		r.Recorder.Eventf(cr, eventType, next.Reason,
			"condition %s turned %s: %s", w.condType, next.Status, next.Message)
	}
}

// storageStatusChanged reports whether the aggregate fields need a
// write.  status.nodes is excluded by ownership, not by value: the
// cluster controller never writes it.
func storageStatusChanged(current, candidate v1alpha1.KubuSanStorageStatus) bool {
	return current.ObservedGeneration != candidate.ObservedGeneration ||
		!equality.Semantic.DeepEqual(current.Conditions, candidate.Conditions) ||
		!equality.Semantic.DeepEqual(current.Vg, candidate.Vg) ||
		!equality.Semantic.DeepEqual(current.CandidateWWIDs, candidate.CandidateWWIDs) ||
		!equality.Semantic.DeepEqual(current.Devices, candidate.Devices)
}

// Condition types owned by this controller (documented on the type);
// aliased to the API package constants so node and cluster cannot
// drift apart.
const (
	StorageConditionCovered    = v1alpha1.StorageConditionCovered
	StorageConditionConfigured = v1alpha1.StorageConditionConfigured
	StorageConditionSetup      = v1alpha1.StorageConditionSetup
	StorageConditionAbnormal   = v1alpha1.StorageConditionAbnormal
)

// computeKubuSanStorageStatus derives the aggregate status from the
// CR spec and the per-node entries.  Pure function (time injected):
// the whole coverage/quorum matrix is unit-testable without hosts or
// an API server.  Nodes outside the fresh window are "silent": they
// are counted against coverage but contribute no device facts, so a
// half-dead cluster can never masquerade as covered.
func computeKubuSanStorageStatus(cr *v1alpha1.KubuSanStorage, expected []string, now time.Time) v1alpha1.KubuSanStorageStatus {
	status := v1alpha1.KubuSanStorageStatus{
		ObservedGeneration: cr.Generation,
		Conditions:         append([]metav1.Condition{}, cr.Status.Conditions...),
	}

	fresh := map[string]v1alpha1.NodeStorageState{}
	var silent, errored, setupFailed []string
	for _, node := range cr.Status.Nodes {
		if now.Sub(node.ObservedAt.Time) > storageReportStaleness {
			silent = append(silent, node.Name)
			continue
		}
		fresh[node.Name] = node
		if node.Error != "" {
			errored = append(errored, node.Name)
		}
		if node.SetupError != "" {
			setupFailed = append(setupFailed, node.Name)
		}
	}
	sort.Strings(silent)
	sort.Strings(errored)

	// Every expected node must have a fresh entry.
	var missingReports []string
	for _, name := range expected {
		if _, ok := fresh[name]; !ok {
			missingReports = append(missingReports, name)
		}
	}
	// Every fresh node must see every declared device.  The message
	// keeps the namentliche-Meldung design point (#131): it says
	// which LUN is missing WHERE.
	var notVisible []string
	for _, dev := range cr.Spec.Devices {
		for _, name := range expected {
			node, ok := fresh[name]
			if !ok {
				continue // counted in missingReports already
			}
			if !containsWWID(node.DeviceWWIDs, dev.WWID) {
				notVisible = append(notVisible, fmt.Sprintf("%s:%s", dev.WWID, name))
			}
		}
	}

	switch {
	case len(missingReports) > 0:
		setCond(&status, StorageConditionCovered, metav1.ConditionFalse,
			"MissingNodeReports",
			// Issue #484: name the gauge the coverage verdict reads -
			// the missing nodes are exactly the ones whose per-node
			// inventory rows stop refreshing (docs/15 "From conditions
			// to metrics").
			conditions.Message("KubuSanStorage", StorageConditionCovered, "MissingNodeReports",
				map[string]string{"vg": cr.Spec.VgName},
				"no fresh storage report from: "+strings.Join(missingReports, ", ")))
	case len(notVisible) > 0:
		setCond(&status, StorageConditionCovered, metav1.ConditionFalse,
			"DevicesNotVisible",
			conditions.Message("KubuSanStorage", StorageConditionCovered, "DevicesNotVisible",
				map[string]string{"vg": cr.Spec.VgName},
				"device:node pairs where the device is not visible: "+strings.Join(notVisible, ", ")))
	default:
		setCond(&status, StorageConditionCovered, metav1.ConditionTrue,
			"AllNodesCovered",
			fmt.Sprintf("all %d expected nodes see all %d declared devices",
				len(expected), len(cr.Spec.Devices)))
	}

	// Configured: the VG exists, is visible everywhere, and its PV
	// set matches the declared device set exactly.
	updateConfigured(&status, cr, fresh)

	// Setup: the authorized onboarding actions' gate-and-progress
	// view, evaluated over the just-set Covered/Configured verdicts.
	covered := meta.IsStatusConditionTrue(status.Conditions, StorageConditionCovered)
	configured := meta.IsStatusConditionTrue(status.Conditions, StorageConditionConfigured)
	updateSetup(&status, cr, fresh, covered, configured)

	// The volume-group aggregate from the fresh VG-visible reports:
	// the VG lives on the shared disks, so reporting nodes agree;
	// union/max just rides out a node that is mid-scan.
	status.Vg = aggregateVg(fresh)

	// Candidates: devices every expected node sees.  Not every node
	// reporting fresh means the answer is unknowable, and an honest
	// empty list beats an optimistic one (Covered names the silent
	// nodes meanwhile).
	if len(missingReports) == 0 {
		status.CandidateWWIDs = intersectDevices(expected, fresh)
	}

	// Device pool inventory (issue #270): union over fresh reports,
	// one entry per device id, naming the owning VG and the nodes
	// that see a PV on it.  Unlike candidates this is a *fact list*,
	// not a safety verdict, so silent nodes shrink it (their pairs
	// simply do not contribute) instead of invalidating it.
	status.Devices = aggregateDevices(fresh)

	switch {
	case len(errored) > 0:
		setCond(&status, StorageConditionAbnormal, metav1.ConditionTrue,
			"ProbeErrors",
			// Issue #484: the distilled trio is what the probes write;
			// KubuSanVGStatusDrift watches it against the nodes' own
			// reading (docs/15).
			conditions.Message("KubuSanStorage", StorageConditionAbnormal, "ProbeErrors",
				map[string]string{"storage": cr.Name, "vg": cr.Spec.VgName},
				"storage probe reported problems on: "+strings.Join(errored, ", ")))
	case len(setupFailed) > 0:
		setCond(&status, StorageConditionAbnormal, metav1.ConditionTrue,
			"SetupFailures",
			conditions.Message("KubuSanStorage", StorageConditionAbnormal, "SetupFailures",
				map[string]string{"storage": cr.Name, "vg": cr.Spec.VgName},
				"storage setup actions failed on: "+strings.Join(setupFailed, ", ")))
	default:
		setCond(&status, StorageConditionAbnormal, metav1.ConditionFalse,
			"AsExpected", "no storage probe reports problems")
	}

	return status
}

// updateSetup derives the Setup condition: the single place an
// administrator reads why the onboarding has not happened (or what
// it is doing).  Gate order matters: coverage first (a mutation on a
// cluster where some node cannot see the LUN would create exactly
// the half-onboarded state the wizard exists to prevent), then the
// content gate, then the opt-in itself, then executor failures,
// then the running verdict.  The executor named here is the SAME
// deterministic election the nodes use (storageplan package), so the
// message cannot point at a node that will not act.
func updateSetup(status *v1alpha1.KubuSanStorageStatus, cr *v1alpha1.KubuSanStorage,
	fresh map[string]v1alpha1.NodeStorageState, covered, configured bool) {
	if configured {
		setCond(status, StorageConditionSetup, metav1.ConditionTrue,
			"Completed", "the volume group matches the spec; no actions pending")
		return
	}

	if len(cr.Spec.Devices) == 0 {
		// The wizard's documented look-first state (docs/1 step 1):
		// nothing is declared, so NOTHING is pending - regardless of
		// whether the VG already exists.  Without this branch a not
		// yet existing VG would report NotAuthorized ("actions
		// pending") or even Running while the executor provably
		// plans zero actions (storageplan.Plan refuses empty specs).
		setCond(status, StorageConditionSetup, metav1.ConditionTrue,
			"NoDevicesDeclared",
			"spec.devices is empty; status.candidateWWIDs lists what every node can see")
		return
	}

	pvUnion := storageplan.PVUnion(fresh)
	missing := storageplan.Missing(cr, pvUnion)
	vgNeeded := !storageplan.VGExists(fresh)
	if !vgNeeded && len(missing) == 0 {
		// Nothing to mutate (yet): e.g. the VG is hidden on one node
		// (Configured says why) or reports are mid-flight.
		setCond(status, StorageConditionSetup, metav1.ConditionTrue,
			"NoActionsPending", "nothing to create or extend right now")
		return
	}

	if !covered {
		setCond(status, StorageConditionSetup, metav1.ConditionFalse,
			"BlockedCoverage",
			"setup refused: not every node sees every declared device (see the Covered condition)")
		return
	}

	// Content gate: a missing device reported with content on any
	// fresh node and lacking its per-device release value.
	allowed := map[string]bool{}
	for _, dev := range cr.Spec.Devices {
		allowed[dev.WWID] = dev.AllowExistingContent
	}
	var blocked []string
	for _, wwid := range missing {
		if allowed[wwid] {
			continue
		}
		for _, node := range fresh {
			if containsWWID(node.DevicesWithContent, wwid) {
				blocked = append(blocked, wwid)
				break
			}
		}
	}
	if len(blocked) > 0 {
		sort.Strings(blocked)
		setCond(status, StorageConditionSetup, metav1.ConditionFalse,
			"BlockedContent",
			"devices carry content and need allowExistingContent: "+strings.Join(blocked, ", "))
		return
	}

	if !cr.Spec.EnableSetup {
		setCond(status, StorageConditionSetup, metav1.ConditionFalse,
			"NotAuthorized",
			"actions pending but spec.enableSetup is false; set it to true to run pvcreate/vgcreate/vgextend")
		return
	}

	// Executor already failed this pass or the last one: quote it.
	for _, name := range sortedKeys(fresh) {
		if msg := fresh[name].SetupError; msg != "" {
			// Issue #484 gap 3: a failed create/extend leaves the VG
			// gauge at its pre-action value - the chart that shows the
			// action never landed (docs/15).
			setCond(status, StorageConditionSetup, metav1.ConditionFalse, "Failed",
				conditions.Message("KubuSanStorage", StorageConditionSetup, "Failed",
					map[string]string{labelStorage: cr.Name, "vg": cr.Spec.VgName},
					fmt.Sprintf("executor %s: %s", name, msg)))
			return
		}
	}

	executor := ""
	if vgNeeded {
		executor = storageplan.VGCreateExecutor(cr, fresh)
	} else {
		executor = storageplan.ExecutorForDevice(missing[0], fresh)
	}
	if executor == "" {
		// Covered says this cannot happen; report honestly if it ever does.
		setCond(status, StorageConditionSetup, metav1.ConditionFalse,
			"NoExecutor", "no fresh report can reach every device needed")
		return
	}
	verb := "extending"
	if vgNeeded {
		verb = "creating"
	}
	setCond(status, StorageConditionSetup, metav1.ConditionTrue,
		"Running", fmt.Sprintf("%s volume group %q on executor %s", verb, cr.Spec.VgName, executor))
}

func sortedKeys(fresh map[string]v1alpha1.NodeStorageState) []string {
	keys := make([]string, 0, len(fresh))
	for k := range fresh {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func updateConfigured(status *v1alpha1.KubuSanStorageStatus, cr *v1alpha1.KubuSanStorage,
	fresh map[string]v1alpha1.NodeStorageState) {
	var hidden, pvUnion []string
	anyVisible := false
	perNodePVs := map[string][]string{}
	for name, node := range fresh {
		if !node.VgVisible {
			hidden = append(hidden, name)
			continue
		}
		anyVisible = true
		perNodePVs[name] = node.PVWWIDs
		pvUnion = append(pvUnion, node.PVWWIDs...)
	}
	sort.Strings(hidden)

	declared := make([]string, 0, len(cr.Spec.Devices))
	for _, dev := range cr.Spec.Devices {
		declared = append(declared, dev.WWID)
	}

	switch {
	case !anyVisible:
		reason := "VGNotFound"
		msg := fmt.Sprintf("volume group %q is not visible on any reporting node", cr.Spec.VgName)
		if !cr.Spec.EnableSetup {
			msg += " and spec.enableSetup is false (nothing will be created)"
		}
		// Issue #484 gap 3: the existence gauge reads 0 exactly while
		// this verdict stands (docs/15 "From conditions to metrics").
		setCond(status, StorageConditionConfigured, metav1.ConditionFalse, reason,
			conditions.Message("KubuSanStorage", StorageConditionConfigured, reason,
				map[string]string{labelStorage: cr.Name, "vg": cr.Spec.VgName}, msg))
	case len(hidden) > 0:
		setCond(status, StorageConditionConfigured, metav1.ConditionFalse,
			"VGNotVisibleEverywhere",
			fmt.Sprintf("volume group %q not visible on: %s (typically a missing devices file or lockspace, docs/1)",
				cr.Spec.VgName, strings.Join(hidden, ", ")))
	default:
		missing, extra := setDiff(declared, pvUnion)
		if len(missing) > 0 || len(extra) > 0 {
			msg := fmt.Sprintf("volume group %q PV set differs from spec", cr.Spec.VgName)
			if len(missing) > 0 {
				msg += "; declared but not a PV: " + strings.Join(missing, ", ")
			}
			if len(extra) > 0 {
				msg += "; PV but not declared: " + strings.Join(extra, ", ")
			}
			// Issue #484 gap 3: the per-device PV rows are the metric
			// face of exactly this set diff (docs/15).
			setCond(status, StorageConditionConfigured, metav1.ConditionFalse, "PVSetMismatch",
				conditions.Message("KubuSanStorage", StorageConditionConfigured, "PVSetMismatch",
					map[string]string{"vg": cr.Spec.VgName}, msg))
		} else {
			setCond(status, StorageConditionConfigured, metav1.ConditionTrue,
				"VGMatchesSpec",
				fmt.Sprintf("volume group %q exists on every node and spans exactly the declared devices",
					cr.Spec.VgName))
		}
	}
}

func aggregateVg(fresh map[string]v1alpha1.NodeStorageState) *v1alpha1.VolumeGroupState {
	vg := &v1alpha1.VolumeGroupState{}
	pvSeen := map[string]bool{}
	for _, node := range fresh {
		if !node.VgVisible {
			continue
		}
		vg.Exists = true
		if node.VgSizeBytes > vg.SizeBytes {
			vg.SizeBytes = node.VgSizeBytes
		}
		if node.VgFreeBytes > vg.FreeBytes {
			vg.FreeBytes = node.VgFreeBytes
		}
		// Issue #652: the write rate is a fleet SUM, not a max - a
		// kernel only counts the writes it issues itself, so each node
		// contributes its own pace (NBD remote writes count on the
		// export host, never twice).  Silent nodes contribute 0,
		// under-estimating toward the fail-open direction.
		vg.WriteRateBytesPerSec += node.VgWriteRateBytesPerSec
		for _, id := range node.PVWWIDs {
			if !pvSeen[id] {
				pvSeen[id] = true
				vg.PvWWIDs = append(vg.PvWWIDs, id)
			}
		}
	}
	if !vg.Exists {
		// Absent beats an empty-but-present aggregate: nil means
		// "no node has seen it", which is what the docs promise.
		return nil
	}
	sort.Strings(vg.PvWWIDs)
	if vg.SizeBytes > 0 { // Derived usage for printers and the console (issue #273):
		// size and free are maxed over nodes independently, so a
		// fleet mid-rescan can disagree; clamp before dividing.
		used := vg.SizeBytes - vg.FreeBytes
		if used < 0 {
			used = 0
		}
		if used > vg.SizeBytes {
			used = vg.SizeBytes
		}
		percent := used * 100 / vg.SizeBytes
		vg.UsedPercent = &percent
	}
	return vg
}

// aggregateDevices distills the fleet-wide device->VG inventory
// (issue #270) from the fresh reports' per-node deviceVGs pairs:
// the union, one entry per device id, owning VG from the first
// non-empty report (nodes visited in name order so the choice is
// deterministic across passes) and the node names that see a PV on
// it.  Raw device visibility stays candidateWWIDs' story; an entry
// here always means "at least one fresh node sees a PV on it".
func aggregateDevices(fresh map[string]v1alpha1.NodeStorageState) []v1alpha1.DevicePoolEntry {
	byWWID := map[string]*v1alpha1.DevicePoolEntry{}
	names := make([]string, 0, len(fresh))
	for name := range fresh {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, pair := range fresh[name].DeviceVGs {
			entry := byWWID[pair.WWID]
			if entry == nil {
				entry = &v1alpha1.DevicePoolEntry{WWID: pair.WWID}
				byWWID[pair.WWID] = entry
			}
			if entry.VgName == "" && pair.VgName != "" {
				entry.VgName = pair.VgName
			}
			entry.PvOnNodes = append(entry.PvOnNodes, name)
		}
	}
	if len(byWWID) == 0 {
		return nil
	}
	out := make([]v1alpha1.DevicePoolEntry, 0, len(byWWID))
	for _, entry := range byWWID {
		sort.Strings(entry.PvOnNodes)
		out = append(out, *entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].WWID < out[j].WWID })
	return out
}

func intersectDevices(expected []string, fresh map[string]v1alpha1.NodeStorageState) []string {
	var out []string
	for i, name := range expected {
		node := fresh[name]
		if i == 0 {
			out = append(out, node.DeviceWWIDs...)
			continue
		}
		next := out[:0]
		for _, id := range out {
			if containsWWID(node.DeviceWWIDs, id) {
				next = append(next, id)
			}
		}
		out = next
	}
	sort.Strings(out)
	return out
}

func containsWWID(ids []string, id string) bool {
	for _, s := range ids {
		if s == id {
			return true
		}
	}
	return false
}

// setDiff returns the elements of want that are absent from have and
// vice versa, both sorted and de-duplicated.
func setDiff(want, have []string) (missing, extra []string) {
	haveSet := map[string]bool{}
	wantSet := map[string]bool{}
	for _, s := range have {
		haveSet[s] = true
	}
	for _, s := range want {
		wantSet[s] = true
		if !haveSet[s] && !missingHas(missing, s) {
			missing = append(missing, s)
		}
	}
	for _, s := range have {
		if !wantSet[s] && !missingHas(extra, s) {
			extra = append(extra, s)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	return missing, extra
}

func missingHas(list []string, s string) bool {
	for _, e := range list {
		if e == s {
			return true
		}
	}
	return false
}

// setCond records a condition owned by this controller, stamped with
// the spec generation the verdict describes (issue #309, KSA-06):
// the node-side setup gate must be able to tell a Covered=True about
// the CURRENT spec from one left over from an older generation, so
// every condition this controller computes carries the generation its
// inputs were read at.  The stamp rides the status's own
// ObservedGeneration, which computeKubuSanStorageStatus fills from
// cr.Generation before the first setCond call; a spec bump therefore
// changes every condition (observedGeneration only, LastTransitionTime
// stays) and storageStatusChanged forces the re-stamped write.
func setCond(status *v1alpha1.KubuSanStorageStatus, condType string,
	state metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             state,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: status.ObservedGeneration,
	})
}
