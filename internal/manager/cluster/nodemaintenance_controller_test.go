// SPDX-License-Identifier: Apache-2.0

package cluster_test

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/cluster"
)

// Issue #483 MVP: the declarative node maintenance CR (docs/14).
// Only the envtest API server runs here - no node managers, no LVM.
// The tests invoke Reconcile directly and simulate the node side the
// way the suite's other tests do: stamping Volume attachments and
// ThinPoolLv activation the way the node managers would.  That is
// exactly the contract the maintenance reconciler has: it observes
// attach and activation and never drives them (docs/14 "The
// activation reality").

func maintenanceReconciler(rec *record.FakeRecorder) *cluster.NodeMaintenanceReconciler {
	return &cluster.NodeMaintenanceReconciler{
		Client:      client.NewNamespacedClient(apiClient, config.Namespace),
		APIReader:   apiClient,
		EvictClient: apiClient,
		Scheme:      config.Scheme,
		Recorder:    rec,
	}
}

func createNodeObject(t *testing.T, ctx context.Context, name string) {
	t.Helper()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := apiClient.Create(ctx, node); err != nil {
		t.Fatalf("create Node %s: %v", name, err)
	}
	t.Cleanup(func() { _ = apiClient.Delete(ctx, node) })
}

func createMaintenance(t *testing.T, ctx context.Context, name string, spec v1alpha1.KubuSanNodeMaintenanceSpec) *v1alpha1.KubuSanNodeMaintenance {
	t.Helper()
	cr := &v1alpha1.KubuSanNodeMaintenance{}
	cr.Name = name
	cr.Namespace = config.Namespace
	cr.Spec = spec
	if err := apiClient.Create(ctx, cr); err != nil {
		t.Fatalf("create KubuSanNodeMaintenance %s: %v", name, err)
	}
	t.Cleanup(func() { _ = apiClient.Delete(ctx, cr) })
	return cr
}

func reconcileMaintOK(t *testing.T, r *cluster.NodeMaintenanceReconciler, cr *v1alpha1.KubuSanNodeMaintenance) ctrl.Result {
	t.Helper()
	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: client.ObjectKey{Namespace: cr.Namespace, Name: cr.Name},
	})
	if err != nil {
		t.Fatalf("reconcile maintenance %s: %v", cr.Name, err)
	}
	return res
}

func getMaint(t *testing.T, ctx context.Context, name string) *v1alpha1.KubuSanNodeMaintenance {
	t.Helper()
	cr := &v1alpha1.KubuSanNodeMaintenance{}
	if err := apiClient.Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: name}, cr); err != nil {
		t.Fatalf("get maintenance %s: %v", name, err)
	}
	return cr
}

// createBoundVolume creates a thin Volume bound to namespace/pvc and
// reports it attached to the given nodes (status, the way the node
// managers confirm attachments).
func createBoundVolume(t *testing.T, ctx context.Context, name, vgName, binding string, nodes ...string) {
	t.Helper()
	vol := &v1alpha1.Volume{}
	vol.Name = name
	vol.Namespace = config.Namespace
	vol.Spec = v1alpha1.VolumeSpec{
		VgName:      vgName,
		Binding:     binding,
		Mode:        v1alpha1.VolumeModeThin,
		Type:        v1alpha1.VolumeType{Block: &v1alpha1.VolumeTypeBlock{}},
		Contents:    v1alpha1.VolumeContents{ContentsType: v1alpha1.VolumeContentsTypeEmpty},
		AccessModes: []v1alpha1.VolumeAccessMode{v1alpha1.VolumeAccessModeMultiNodeSingleWriter},
		SizeBytes:   1048576,
	}
	if err := apiClient.Create(ctx, vol); err != nil {
		t.Fatalf("create Volume %s: %v", name, err)
	}
	t.Cleanup(func() { _ = apiClient.Delete(ctx, vol) })
	setVolumeAttachments(t, ctx, vol, nodes)
}

// requireExactlyOne asserts the FakeRecorder drain produced exactly
// one event of the given type and reason (format "Type Reason
// Message"); every event belongs to a condition transition, so test
// steps assert their step's single transition.
func requireExactlyOne(t *testing.T, events []string, eventType, reason string) {
	t.Helper()
	if len(events) != 1 || !strings.Contains(events[0], eventType) || !strings.Contains(events[0], reason) {
		t.Fatalf("want exactly one %s %s event, got %v", eventType, reason, events)
	}
}

// requireEvent asserts that at least one event of the given type and
// reason is present (phases that legitimately emit more than one
// event per pass are asserted this way).
func requireEvent(t *testing.T, events []string, eventType, reason string) {
	t.Helper()
	for _, e := range events {
		if strings.Contains(e, eventType) && strings.Contains(e, reason) {
			return
		}
	}
	t.Errorf("want a %s %s event, got %v", eventType, reason, events)
}

func createPodOnNode(t *testing.T, ctx context.Context, name, namespace, node, claim string, ready bool) *corev1.Pod {
	t.Helper()
	pod := &corev1.Pod{}
	pod.Name = name
	pod.Namespace = namespace
	pod.Labels = map[string]string{"app": name}
	pod.Spec = corev1.PodSpec{
		NodeName: node,
		Containers: []corev1.Container{{
			Name:  "main",
			Image: "example.invalid/noop",
			VolumeMounts: []corev1.VolumeMount{
				{Name: "data", MountPath: "/data"},
			},
		}},
		Volumes: []corev1.Volume{{
			Name: "data",
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
			},
		}},
	}
	if err := apiClient.Create(ctx, pod); err != nil {
		t.Fatalf("create Pod %s/%s: %v", namespace, name, err)
	}
	t.Cleanup(func() { _ = apiClient.Delete(ctx, pod) })
	if ready {
		fresh := &corev1.Pod{}
		if err := apiClient.Get(ctx, client.ObjectKeyFromObject(pod), fresh); err != nil {
			t.Fatalf("get Pod: %v", err)
		}
		// The Eviction API only counts a pod against a PDB when it is
		// Running and Ready (the shape a real kubelet reports);
		// envtest has no kubelet, so the status must be stamped.
		fresh.Status.Phase = corev1.PodRunning
		fresh.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		if err := apiClient.Status().Update(ctx, fresh); err != nil {
			t.Fatalf("stamp Pod ready: %v", err)
		}
	}
	return pod
}

func createClaim(t *testing.T, ctx context.Context, name, namespace string) {
	t.Helper()
	pvc := &corev1.PersistentVolumeClaim{}
	pvc.Name = name
	pvc.Namespace = namespace
	pvc.Spec = corev1.PersistentVolumeClaimSpec{
		AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
		Resources: corev1.VolumeResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Mi")},
		},
	}
	if err := apiClient.Create(ctx, pvc); err != nil {
		t.Fatalf("create PVC %s/%s: %v", namespace, name, err)
	}
	t.Cleanup(func() { _ = apiClient.Delete(ctx, pvc) })
}

// Validation failures are terminal: Failed condition, Warning event,
// no requeue - "the user edits or deletes, the driver never guesses"
// (docs/14).  The dead-node assumption is the MVP's loud refusal:
// the forced takeover path is not implemented, the docs/1 runbook is
// the supported procedure.
func TestNodeMaintenanceValidationFailures(t *testing.T) {
	ctx := context.Background()

	t.Run("missing node", func(t *testing.T) {
		cr := createMaintenance(t, ctx, "vmaint-missing-node", v1alpha1.KubuSanNodeMaintenanceSpec{
			NodeName: "vmaint-no-such-node",
			Action:   v1alpha1.MaintenanceActionEvacuate,
		})
		rec := record.NewFakeRecorder(16)
		res := reconcileMaintOK(t, maintenanceReconciler(rec), cr)
		if res.RequeueAfter != 0 {
			t.Errorf("terminal verdict must not requeue: %+v", res)
		}
		got := getMaint(t, ctx, cr.Name)
		if got.Status.Phase != v1alpha1.MaintenancePhaseFailed {
			t.Errorf("phase = %q, want Failed", got.Status.Phase)
		}
		cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.MaintenanceConditionFailed)
		if cond == nil || cond.Reason != "NodeNotFound" {
			t.Errorf("Failed condition = %+v, want reason NodeNotFound", cond)
		}
		events := drainEvents(t, rec)
		requireExactlyOne(t, events, "Warning", "MaintenanceValidationFailed")
		// Terminal and one-shot: a later pass re-verdicts nothing.
		reconcileMaintOK(t, maintenanceReconciler(rec), cr)
		if again := drainEvents(t, rec); len(again) != 0 {
			t.Errorf("terminal CR re-fired events: %v", again)
		}
	})

	t.Run("nodeFenced refused - forced path not implemented in MVP", func(t *testing.T) {
		createNodeObject(t, ctx, "vmaint-fenced")
		cr := createMaintenance(t, ctx, "vmaint-fenced-cr", v1alpha1.KubuSanNodeMaintenanceSpec{
			NodeName:    "vmaint-fenced",
			Action:      v1alpha1.MaintenanceActionEvacuate,
			Assumptions: v1alpha1.MaintenanceAssumptions{NodeFenced: true},
		})
		rec := record.NewFakeRecorder(16)
		reconcileMaintOK(t, maintenanceReconciler(rec), cr)
		got := getMaint(t, ctx, cr.Name)
		if got.Status.Phase != v1alpha1.MaintenancePhaseFailed {
			t.Fatalf("phase = %q, want Failed", got.Status.Phase)
		}
		cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.MaintenanceConditionFailed)
		if cond == nil || cond.Reason != "ForcedPathNotImplemented" {
			t.Fatalf("Failed condition = %+v, want ForcedPathNotImplemented", cond)
		}
		for _, want := range []string{"not implemented in the MVP", "forced-takeover runbook"} {
			if !strings.Contains(cond.Message, want) {
				t.Errorf("message %q missing %q", cond.Message, want)
			}
		}
	})

	t.Run("pool name must resolve to a ThinPoolLv - Linear has no relocation", func(t *testing.T) {
		createNodeObject(t, ctx, "vmaint-linear")
		cr := createMaintenance(t, ctx, "vmaint-linear-cr", v1alpha1.KubuSanNodeMaintenanceSpec{
			NodeName: "vmaint-linear",
			Action:   v1alpha1.MaintenanceActionEvacuate,
			Pools:    []string{"linear-thing"},
		})
		reconcileMaintOK(t, maintenanceReconciler(record.NewFakeRecorder(16)), cr)
		got := getMaint(t, ctx, cr.Name)
		cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.MaintenanceConditionFailed)
		if got.Status.Phase != v1alpha1.MaintenancePhaseFailed || cond == nil || cond.Reason != "PoolNotActiveOnNode" {
			t.Fatalf("phase/condition = %q/%+v, want Failed/PoolNotActiveOnNode", got.Status.Phase, cond)
		}
		if !strings.Contains(cond.Message, "Linear") {
			t.Errorf("message %q must explain the Linear exclusion", cond.Message)
		}
	})

	t.Run("overlap refuses a second live operation on the same node", func(t *testing.T) {
		createNodeObject(t, ctx, "vmaint-overlap")
		createMaintenance(t, ctx, "vmaint-overlap-a", v1alpha1.KubuSanNodeMaintenanceSpec{
			NodeName: "vmaint-overlap",
			Action:   v1alpha1.MaintenanceActionEvacuate,
		})
		// The first CR has not reconciled yet, but its creation
		// timestamp is strictly older: the younger sibling loses.
		cr := createMaintenance(t, ctx, "vmaint-overlap-b", v1alpha1.KubuSanNodeMaintenanceSpec{
			NodeName: "vmaint-overlap",
			Action:   v1alpha1.MaintenanceActionEvacuate,
		})
		reconcileMaintOK(t, maintenanceReconciler(record.NewFakeRecorder(16)), cr)
		got := getMaint(t, ctx, cr.Name)
		cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.MaintenanceConditionFailed)
		if got.Status.Phase != v1alpha1.MaintenancePhaseFailed || cond == nil || cond.Reason != "OverlappingMaintenance" {
			t.Errorf("phase/condition = %q/%+v, want Failed/OverlappingMaintenance", got.Status.Phase, cond)
		}
	})

	t.Run("CEL: Rebalance requires targetNode and pools", func(t *testing.T) {
		bad := &v1alpha1.KubuSanNodeMaintenance{}
		bad.Name = "vmaint-cel-a"
		bad.Namespace = config.Namespace
		bad.Spec = v1alpha1.KubuSanNodeMaintenanceSpec{
			NodeName: "vmaint-cel-node",
			Action:   v1alpha1.MaintenanceActionRebalance,
		}
		if err := apiClient.Create(ctx, bad); err == nil || !strings.Contains(err.Error(), "targetNode") {
			t.Errorf("Rebalance without targetNode: want CEL rejection naming targetNode, got %v", err)
		}

		bad2 := bad.DeepCopy()
		bad2.Name = "vmaint-cel-b"
		bad2.Spec.TargetNode = "vmaint-cel-dest"
		if err := apiClient.Create(ctx, bad2); err == nil || !strings.Contains(err.Error(), "pool list") {
			t.Errorf("Rebalance without pools: want CEL rejection naming the pool list, got %v", err)
		}

		bad3 := bad.DeepCopy()
		bad3.Name = "vmaint-cel-c"
		bad3.Spec.Action = v1alpha1.MaintenanceActionEvacuate
		bad3.Spec.TargetNode = "vmaint-cel-node" // same node: must be refused
		if err := apiClient.Create(ctx, bad3); err == nil || !strings.Contains(err.Error(), "other than the node") {
			t.Errorf("targetNode == nodeName: want CEL rejection, got %v", err)
		}
	})
}

// The full Evacuate/Refuse story: Blocked with the blocker report
// (resumable, NOT a hard failure), resume when the attachments go
// away, Relocating while the node side moves the activation, Done as
// a one-shot terminal - with the event story on the CR end-to-end.
// A pod on the node must survive the whole Refuse run (zero new
// privilege is the point of the default policy).
func TestNodeMaintenanceEvacuateRefuseBlocksResumesAndCompletes(t *testing.T) {
	ctx := context.Background()
	const node = "evac-refuse-w1"
	createNodeObject(t, ctx, node)
	createActivePool(t, ctx, "evac-refuse-pool", "vg-evac-refuse", node)
	createBoundVolume(t, ctx, "evac-refuse-pool", "vg-evac-refuse", "default/evac-refuse-claim", node)
	createClaim(t, ctx, "evac-refuse-claim", "default")
	pod := createPodOnNode(t, ctx, "evac-refuse-pod", "default", node, "evac-refuse-claim", true)

	cr := createMaintenance(t, ctx, "evac-refuse", v1alpha1.KubuSanNodeMaintenanceSpec{
		NodeName: node,
		Action:   v1alpha1.MaintenanceActionEvacuate,
	})

	rec := record.NewFakeRecorder(32)
	r := maintenanceReconciler(rec)

	// Pass 1: in-use refusal - Blocked with the blocker list on
	// status, once-per-blocker-set Warning, bounded requeue.
	res := reconcileMaintOK(t, r, cr)
	if res.RequeueAfter == 0 {
		t.Errorf("blocked pass must requeue, got %+v", res)
	}
	got := getMaint(t, ctx, cr.Name)
	if got.Status.Phase != v1alpha1.MaintenancePhaseBlocked {
		t.Fatalf("phase = %q, want Blocked", got.Status.Phase)
	}
	if len(got.Status.Blockers) != 1 || got.Status.Blockers[0].Name != "evac-refuse-pool" ||
		got.Status.Blockers[0].Reason != "Attached" {
		t.Errorf("blockers = %+v, want the attached Volume named", got.Status.Blockers)
	}
	if len(got.Status.Targets) != 1 || got.Status.Targets[0].Pool != "evac-refuse-pool" ||
		got.Status.Targets[0].State != v1alpha1.MaintenanceTargetPending {
		t.Errorf("targets = %+v, want the active pool claimed as Pending", got.Status.Targets)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.MaintenanceConditionBlocked)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "VolumesInUse" ||
		!strings.Contains(cond.Message, "evac-refuse-pool") || !strings.Contains(cond.Message, node) {
		t.Errorf("Blocked condition = %+v", cond)
	}
	// Issue #484 gap 3: the wait names the record an operator charts to
	// see whether the blocker still has I/O to drain (docs/15 "From
	// conditions to metrics").
	if cond != nil && !strings.Contains(cond.Message,
		`see metric kubusan:node_disk_megabytes_per_second{node="evac-refuse-w1"}`) {
		t.Errorf("Blocked message must carry the metric reference: %q", cond.Message)
	}
	if err := apiClient.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{}); err != nil {
		t.Errorf("Refuse policy must never touch the pod: %v", err)
	}
	events := drainEvents(t, rec)
	requireExactlyOne(t, events, "Warning", "MaintenanceBlockedVolumesInUse")
	if !strings.Contains(events[0], "evac-refuse-pool") {
		t.Errorf("block event must name the blocker: %q", events[0])
	}

	// External drain happens (the runbook model): attachments gone.
	// The CR resumes itself - Normal event - and observes the pool
	// still active: Relocating, waiting on the node side.
	vol := &v1alpha1.Volume{}
	if err := apiClient.Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: "evac-refuse-pool"}, vol); err != nil {
		t.Fatalf("get volume: %v", err)
	}
	setVolumeAttachments(t, ctx, vol, []string{})

	reconcileMaintOK(t, r, cr)
	got = getMaint(t, ctx, cr.Name)
	if got.Status.Phase != v1alpha1.MaintenancePhaseRelocating {
		t.Fatalf("phase = %q, want Relocating", got.Status.Phase)
	}
	if got.Status.Blockers != nil {
		t.Errorf("blockers must clear with the attachments: %+v", got.Status.Blockers)
	}
	if cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.MaintenanceConditionBlocked); cond == nil ||
		cond.Status != metav1.ConditionFalse {
		t.Errorf("Blocked must retract on resume: %+v", cond)
	}
	events = drainEvents(t, rec)
	requireExactlyOne(t, events, "Normal", "MaintenanceResumed")

	// The node side lands the relocation (simulated the way the
	// suite stamps node behavior): activation left the node.
	setActivePoolNode(t, ctx, &v1alpha1.ThinPoolLv{ObjectMeta: metav1.ObjectMeta{
		Name: "evac-refuse-pool", Namespace: config.Namespace,
	}}, "evac-refuse-w2")

	reconcileMaintOK(t, r, cr)
	got = getMaint(t, ctx, cr.Name)
	if got.Status.Phase != v1alpha1.MaintenancePhaseDone {
		t.Fatalf("phase = %q, want Done", got.Status.Phase)
	}
	if !meta.IsStatusConditionTrue(got.Status.Conditions, v1alpha1.MaintenanceConditionComplete) {
		t.Errorf("Complete condition missing: %+v", got.Status.Conditions)
	}
	if len(got.Status.Targets) != 1 || got.Status.Targets[0].State != v1alpha1.MaintenanceTargetDone ||
		got.Status.Targets[0].ActiveOnNode != "evac-refuse-w2" {
		t.Errorf("targets = %+v, want the pool Done on its new owner", got.Status.Targets)
	}
	events = drainEvents(t, rec)
	requireEvent(t, events, "Normal", "MaintenancePoolRelocated")
	requireEvent(t, events, "Normal", "MaintenanceComplete")

	// One-shot irreversible (docs/14 invariant 5): a stale Done CR
	// never re-homes anything - even when the world moves back.
	setActivePoolNode(t, ctx, &v1alpha1.ThinPoolLv{ObjectMeta: metav1.ObjectMeta{
		Name: "evac-refuse-pool", Namespace: config.Namespace,
	}}, node)
	setVolumeAttachments(t, ctx, vol, []string{node})
	reconcileMaintOK(t, r, cr)
	if again := getMaint(t, ctx, cr.Name); again.Status.Phase != v1alpha1.MaintenancePhaseDone {
		t.Errorf("Done CR moved off terminal phase: %q", again.Status.Phase)
	}
	if ev := drainEvents(t, rec); len(ev) != 0 {
		t.Errorf("terminal CR emitted events: %v", ev)
	}
}

// Evict policy: the controller asks the Eviction API for the pods
// backing the node's KubuSAN attachments - and only those.  With no
// PDB in the way the eviction happens and the CR waits for the
// detach to follow.
func TestNodeMaintenanceEvictEvictsBackingPodOnly(t *testing.T) {
	ctx := context.Background()
	const node = "evict-w1"
	createNodeObject(t, ctx, node)
	createActivePool(t, ctx, "evict-pool", "vg-evict", node)
	createBoundVolume(t, ctx, "evict-pool", "vg-evict", "default/evict-claim", node)
	createClaim(t, ctx, "evict-claim", "default")
	pod := createPodOnNode(t, ctx, "evict-pod", "default", node, "evict-claim", true)
	// A pod NOT backing a KubuSAN volume must survive (docs/14:
	// "Never evicts pods unrelated to KubuSAN volumes").
	unrelated := &corev1.Pod{}
	unrelated.Name = "evict-unrelated"
	unrelated.Namespace = "default"
	unrelated.Spec = corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "x", Image: "example.invalid/noop"}}}
	if err := apiClient.Create(ctx, unrelated); err != nil {
		t.Fatalf("create unrelated pod: %v", err)
	}
	t.Cleanup(func() { _ = apiClient.Delete(ctx, unrelated) })

	cr := createMaintenance(t, ctx, "evict-op", v1alpha1.KubuSanNodeMaintenanceSpec{
		NodeName:       node,
		Action:         v1alpha1.MaintenanceActionEvacuate,
		EvictionPolicy: v1alpha1.MaintenanceEvictionPolicyEvict,
	})

	rec := record.NewFakeRecorder(32)
	r := maintenanceReconciler(rec)
	reconcileMaintOK(t, r, cr)

	// The Eviction API request put the pod into graceful deletion.
	// envtest has no kubelet, so the object survives with a deletion
	// timestamp - that is the observable half of a successful
	// eviction here.
	evicted := &corev1.Pod{}
	if err := apiClient.Get(ctx, client.ObjectKeyFromObject(pod), evicted); err != nil {
		t.Fatalf("get backing pod: %v", err)
	}
	if evicted.DeletionTimestamp.IsZero() {
		t.Errorf("backing pod was not evicted: %+v", evicted.DeletionTimestamp)
	}
	if err := apiClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: "evict-unrelated"}, &corev1.Pod{}); err != nil {
		t.Errorf("unrelated pod must survive Evict: %v", err)
	}

	// The attachment is still stamped (the node side has not run the
	// unstage): still Blocked, waiting for the detach to follow.
	got := getMaint(t, ctx, cr.Name)
	if got.Status.Phase != v1alpha1.MaintenancePhaseBlocked {
		t.Fatalf("phase = %q, want Blocked until the detach lands", got.Status.Phase)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.MaintenanceConditionBlocked)
	if cond == nil || cond.Reason != "VolumesInUse" {
		t.Errorf("Blocked condition = %+v", cond)
	}
	drainEvents(t, rec)
}

// An unsatisfiable PDB (maxUnavailable 0 over a Ready pod) refuses
// the eviction with 429: the CR reports BlockedByDisruptionBudget
// and the pod stays - it never forces (docs/14).  Note the wall
// clock: the Eviction API request itself PENDS server-side (that is
// the documented semantic - the apiserver re-checks the budget until
// it frees up or its timeout expires, then answers 429), so this
// test costs one pending timeout (~100 s).  That is the API, not the
// controller: per maintenance CR at most one eviction pends at a
// time, serialized by the workqueue.
func TestNodeMaintenanceEvictHonorsDisruptionBudget(t *testing.T) {
	ctx := context.Background()
	const node = "evict-pdb-w1"
	createNodeObject(t, ctx, node)
	createBoundVolume(t, ctx, "evict-pdb-pool", "vg-evict-pdb", "default/evict-pdb-claim", node)
	createClaim(t, ctx, "evict-pdb-claim", "default")
	createPodOnNode(t, ctx, "evict-pdb-pod", "default", node, "evict-pdb-claim", true)

	pdb := &policyv1.PodDisruptionBudget{}
	pdb.Name = "evict-pdb"
	pdb.Namespace = "default"
	zero := intstr.FromInt32(0)
	pdb.Spec.MaxUnavailable = &zero
	pdb.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "evict-pdb-pod"}}
	if err := apiClient.Create(ctx, pdb); err != nil {
		t.Fatalf("create PDB: %v", err)
	}
	t.Cleanup(func() { _ = apiClient.Delete(ctx, pdb) })

	cr := createMaintenance(t, ctx, "evict-pdb-op", v1alpha1.KubuSanNodeMaintenanceSpec{
		NodeName:       node,
		Action:         v1alpha1.MaintenanceActionEvacuate,
		EvictionPolicy: v1alpha1.MaintenanceEvictionPolicyEvict,
	})

	rec := record.NewFakeRecorder(32)
	r := maintenanceReconciler(rec)
	reconcileMaintOK(t, r, cr)

	survivor := &corev1.Pod{}
	if err := apiClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: "evict-pdb-pod"}, survivor); err != nil {
		t.Errorf("pod behind an unsatisfiable PDB must survive: %v", err)
	} else if !survivor.DeletionTimestamp.IsZero() {
		t.Errorf("pod behind an unsatisfiable PDB must not even be marked for deletion: %v", survivor.DeletionTimestamp)
	}
	got := getMaint(t, ctx, cr.Name)
	cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.MaintenanceConditionBlocked)
	if got.Status.Phase != v1alpha1.MaintenancePhaseBlocked || cond == nil ||
		cond.Reason != "DisruptionBudget" {
		t.Fatalf("phase/condition = %q/%+v, want Blocked/DisruptionBudget", got.Status.Phase, cond)
	}
	events := drainEvents(t, rec)
	requireEvent(t, events, "Warning", "MaintenanceBlockedByDisruptionBudget")
}

// The honest MVP boundary for Rebalance (docs/14 "MVP boundary"):
// with no local mount left but remote consumers, the handoff toward
// the CHOSEN destination cannot be initiated cluster-side - the CR
// advances to the boundary and parks Blocked (reason
// RelocationHandoffUnavailable), then converges normally once the
// activation leaves the node (re-attach-driven).
func TestNodeMaintenanceRebalanceBlocksBeforeRelocate(t *testing.T) {
	ctx := context.Background()
	const src, dst = "rebal-w1", "rebal-w2"
	createNodeObject(t, ctx, src)
	createNodeObject(t, ctx, dst)
	createActivePool(t, ctx, "rebal-pool", "vg-rebal", src)
	// Consumers are remote only: no blocker on src, activation still
	// on src, destination is the CR's chosen rebal-w2.
	createBoundVolume(t, ctx, "rebal-pool", "vg-rebal", "default/rebal-claim", "rebal-w3")

	cr := createMaintenance(t, ctx, "rebal-op", v1alpha1.KubuSanNodeMaintenanceSpec{
		NodeName:   src,
		Action:     v1alpha1.MaintenanceActionRebalance,
		TargetNode: dst,
		Pools:      []string{"rebal-pool"},
	})

	rec := record.NewFakeRecorder(32)
	r := maintenanceReconciler(rec)
	res := reconcileMaintOK(t, r, cr)
	if res.RequeueAfter == 0 {
		t.Errorf("the relocation wait must requeue, got %+v", res)
	}
	got := getMaint(t, ctx, cr.Name)
	if got.Status.Phase != v1alpha1.MaintenancePhaseBlocked {
		t.Fatalf("phase = %q, want Blocked before Relocate", got.Status.Phase)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.MaintenanceConditionBlocked)
	if cond == nil || cond.Reason != "RelocationHandoffUnavailable" ||
		!strings.Contains(cond.Message, "rebal-pool") || !strings.Contains(cond.Message, dst) {
		t.Fatalf("Blocked condition = %+v", cond)
	}
	if len(got.Status.Targets) != 1 || got.Status.Targets[0].State != v1alpha1.MaintenanceTargetHandoff {
		t.Errorf("targets = %+v, want the pool observed as Handoff", got.Status.Targets)
	}
	events := drainEvents(t, rec)
	requireEvent(t, events, "Warning", "MaintenanceBlockedRelocationHandoff")

	// The gap is resumable: when the activation leaves the node
	// (here: the consumers detach and the node side deactivates),
	// the same CR proceeds to Done without edits.
	vol := &v1alpha1.Volume{}
	if err := apiClient.Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: "rebal-pool"}, vol); err != nil {
		t.Fatalf("get volume: %v", err)
	}
	setVolumeAttachments(t, ctx, vol, []string{})
	setActivePoolNode(t, ctx, &v1alpha1.ThinPoolLv{ObjectMeta: metav1.ObjectMeta{
		Name: "rebal-pool", Namespace: config.Namespace,
	}}, "")

	reconcileMaintOK(t, r, cr)
	got = getMaint(t, ctx, cr.Name)
	if got.Status.Phase != v1alpha1.MaintenancePhaseDone {
		t.Fatalf("phase = %q, want Done after the activation left", got.Status.Phase)
	}
	events = drainEvents(t, rec)
	requireEvent(t, events, "Normal", "MaintenanceResumed")
}
