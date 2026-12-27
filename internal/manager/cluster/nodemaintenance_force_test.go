// SPDX-License-Identifier: Apache-2.0

package cluster_test

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

// Issue #630: the fenced-node force path.  The reconciler must take
// the honest WaitingLeaseExpiry sequence (wait the documented sanlock
// lease window, docs/14 invariant 2 "No lease violence") and only
// then arm the issue #65 force-activate annotation - never imitate
// the handshake, never touch the lease.  The injected clock walks
// the sequence deterministically; the node side (staging, sanlock,
// LVM) stays simulated the way this suite always simulates it: by
// stamping what the node managers would report.

// stampNodeReady stamps the Ready condition with an explicit
// heartbeat time - the cheap evidence of life validate() checks
// assumptions.nodeFenced against (docs/14 invariant 1).
func stampNodeReady(t *testing.T, ctx context.Context, name string, status corev1.ConditionStatus, heartbeat time.Time) {
	t.Helper()
	node := &corev1.Node{}
	if err := apiClient.Get(ctx, client.ObjectKey{Name: name}, node); err != nil {
		t.Fatalf("get Node %s: %v", name, err)
	}
	node.Status.Conditions = []corev1.NodeCondition{{
		Type:               corev1.NodeReady,
		Status:             status,
		LastHeartbeatTime:  metav1.NewTime(heartbeat),
		LastTransitionTime: metav1.NewTime(heartbeat),
	}}
	if err := apiClient.Status().Update(ctx, node); err != nil {
		t.Fatalf("stamp Ready condition on Node %s: %v", name, err)
	}
}

func getVolumeAnnotation(t *testing.T, ctx context.Context, name, key string) string {
	t.Helper()
	vol := &v1alpha1.Volume{}
	if err := apiClient.Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: name}, vol); err != nil {
		t.Fatalf("get Volume %s: %v", name, err)
	}
	return vol.GetAnnotations()[key]
}

func TestNodeMaintenanceFencedWaitingLeaseExpiryTakeover(t *testing.T) {
	ctx := context.Background()
	const (
		fenced = "force630-dead"
		dest   = "force630-dest"
		pool   = "force630-pool"
	)
	base := time.Now().Truncate(time.Second)
	clock := base

	createNodeObject(t, ctx, fenced)
	// The fenced witness: kubelet silent, Ready Unknown - validation
	// must accept nodeFenced against this (issue #630 acceptance).
	stampNodeReady(t, ctx, fenced, corev1.ConditionUnknown, base.Add(-5*time.Minute))
	createNodeObject(t, ctx, dest)
	thinp := createActivePool(t, ctx, pool, "vg-force630", fenced)
	// The wedge this path exists for: the dead node's stale attach
	// entries.  The live path blocks on such a report forever (see
	// TestNodeMaintenanceEvacuateRefuseBlocks...); the force path
	// bypasses it ON PURPOSE.
	createBoundVolume(t, ctx, pool, "vg-force630", "default/force630-claim", fenced)
	createClaim(t, ctx, "force630-claim")

	rec := record.NewFakeRecorder(64)
	r := maintenanceReconciler(rec)
	r.Now = func() time.Time { return clock }

	cr := createMaintenance(t, ctx, "force630", v1alpha1.KubuSanNodeMaintenanceSpec{
		NodeName:    fenced,
		Action:      v1alpha1.MaintenanceActionEvacuate,
		TargetNode:  dest,
		Assumptions: v1alpha1.MaintenanceAssumptions{NodeFenced: true},
	})

	// Pass 1: validation ACCEPTS nodeFenced (the heartbeat evidence
	// holds) and the CR enters WaitingLeaseExpiry with the lease
	// expiry documented, instead of forcing right away.
	res := reconcileMaintOK(t, r, cr)
	got := getMaint(t, ctx, cr.Name)
	if got.Status.Phase != v1alpha1.MaintenancePhaseWaitingLeaseExpiry {
		t.Fatalf("phase = %q, want WaitingLeaseExpiry", got.Status.Phase)
	}
	if got.Status.LeaseExpiresAt == nil {
		t.Fatal("status.leaseExpiresAt must document the earliest takeover time")
	}
	if want := base.Add(3 * time.Minute); !got.Status.LeaseExpiresAt.Time.Equal(want) {
		t.Errorf("leaseExpiresAt = %s, want %s", got.Status.LeaseExpiresAt.Time, want)
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > 3*time.Minute {
		t.Errorf("waiting pass must requeue by the expiry, got %+v", res)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.MaintenanceConditionWaitingLeaseExpiry)
	if cond == nil || cond.Status != metav1.ConditionTrue ||
		cond.Reason != v1alpha1.MaintenanceReasonLeaseExpiryPending {
		t.Fatalf("WaitingLeaseExpiry condition = %+v, want True/LeaseExpiryPending", cond)
	}
	for _, want := range []string{"no lease violence", fenced, base.Add(3 * time.Minute).UTC().Format(time.RFC3339)} {
		if !strings.Contains(cond.Message, want) {
			t.Errorf("condition message %q missing %q", cond.Message, want)
		}
	}
	// NOT armed yet: arming before the lease window is the exact
	// thing invariant 2 forbids.
	if ann := getVolumeAnnotation(t, ctx, pool, config.ForceActivateAnnotation); ann != "" {
		t.Errorf("takeover armed before the lease window: %s=%q", config.ForceActivateAnnotation, ann)
	}
	requireExactlyOne(t, drainEvents(t, rec), "Warning", v1alpha1.EventReasonMaintenanceLeaseExpiryWait)

	// Pass 2 (inside the window): the wait holds honestly - same
	// expiry, no arm, no new events.
	clock = base.Add(2 * time.Minute)
	reconcileMaintOK(t, r, cr)
	got = getMaint(t, ctx, cr.Name)
	if got.Status.Phase != v1alpha1.MaintenancePhaseWaitingLeaseExpiry {
		t.Fatalf("phase inside the window = %q, want WaitingLeaseExpiry", got.Status.Phase)
	}
	if got.Status.LeaseExpiresAt == nil || !got.Status.LeaseExpiresAt.Time.Equal(base.Add(3*time.Minute)) {
		t.Errorf("the documented expiry must not move: %+v", got.Status.LeaseExpiresAt)
	}
	if ann := getVolumeAnnotation(t, ctx, pool, config.ForceActivateAnnotation); ann != "" {
		t.Errorf("takeover armed inside the lease window: %s=%q", config.ForceActivateAnnotation, ann)
	}
	if events := drainEvents(t, rec); len(events) != 0 {
		t.Errorf("a held wait must stay silent, got %v", events)
	}

	// Pass 3 (window elapsed): arm the takeover with the issue #65
	// one-shot annotation, and observe from Relocating on.
	clock = base.Add(3*time.Minute + time.Second)
	res = reconcileMaintOK(t, r, cr)
	got = getMaint(t, ctx, cr.Name)
	if got.Status.Phase != v1alpha1.MaintenancePhaseRelocating {
		t.Fatalf("phase after the window = %q, want Relocating", got.Status.Phase)
	}
	if ann := getVolumeAnnotation(t, ctx, pool, config.ForceActivateAnnotation); ann != dest {
		t.Errorf("force-activate annotation = %q, want %q", ann, dest)
	}
	cond = meta.FindStatusCondition(got.Status.Conditions, v1alpha1.MaintenanceConditionWaitingLeaseExpiry)
	if cond == nil || cond.Status != metav1.ConditionFalse ||
		cond.Reason != v1alpha1.MaintenanceReasonForcedTakeoverArmed {
		t.Fatalf("WaitingLeaseExpiry condition = %+v, want False/ForcedTakeoverArmed", cond)
	}
	if res.RequeueAfter <= 0 {
		t.Errorf("armed pass waiting for the node side must requeue, got %+v", res)
	}
	requireExactlyOne(t, drainEvents(t, rec), "Warning", v1alpha1.EventReasonMaintenanceForcedTakeoverArmed)

	// Pass 4: the node side lands it - a workload staged on the
	// target, forcedClaimNodes took the claim, the pool stamps the
	// takeover owner (the issue #65 machinery).  The CR observes the
	// pool leaving the fenced node and completes as one-shot terminal.
	setActivePoolNode(t, ctx, thinp, dest)
	reconcileMaintOK(t, r, cr)
	got = getMaint(t, ctx, cr.Name)
	if got.Status.Phase != v1alpha1.MaintenancePhaseDone {
		t.Fatalf("phase = %q, want Done", got.Status.Phase)
	}
	if len(got.Status.Targets) != 1 || got.Status.Targets[0].State != v1alpha1.MaintenanceTargetDone ||
		got.Status.Targets[0].ActiveOnNode != dest {
		t.Errorf("targets = %+v, want the pool Done on %s", got.Status.Targets, dest)
	}
	complete := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.MaintenanceConditionComplete)
	if complete == nil || complete.Status != metav1.ConditionTrue || complete.Reason != "ForcedTakeoverComplete" {
		t.Errorf("Complete condition = %+v, want True/ForcedTakeoverComplete", complete)
	}
	events := drainEvents(t, rec)
	requireEvent(t, events, "Normal", v1alpha1.EventReasonMaintenancePoolRelocated)
	requireEvent(t, events, "Normal", v1alpha1.EventReasonMaintenanceComplete)
}

// Regression (issue #630 acceptance): WITHOUT assumptions.nodeFenced
// nothing about the dead-node story changes - the ordinary Evacuate
// keeps its in-use blockers on the stale attachments of the silent
// node and parks Blocked, exactly as before; no lease wait, no arm,
// no takeover.
func TestNodeMaintenanceDeadNodeWithoutFencedStaysBlocked(t *testing.T) {
	ctx := context.Background()
	const node = "force630-plain"
	createNodeObject(t, ctx, node)
	stampNodeReady(t, ctx, node, corev1.ConditionUnknown, time.Now().Add(-5*time.Minute))
	createActivePool(t, ctx, "force630-plain-pool", "vg-force630-plain", node)
	createBoundVolume(t, ctx, "force630-plain-pool", "vg-force630-plain", "default/force630-plain-claim", node)

	rec := record.NewFakeRecorder(32)
	r := maintenanceReconciler(rec)
	cr := createMaintenance(t, ctx, "force630-plain", v1alpha1.KubuSanNodeMaintenanceSpec{
		NodeName: node,
		Action:   v1alpha1.MaintenanceActionEvacuate,
	})
	res := reconcileMaintOK(t, r, cr)
	got := getMaint(t, ctx, cr.Name)
	if got.Status.Phase != v1alpha1.MaintenancePhaseBlocked {
		t.Fatalf("phase = %q, want Blocked (unchanged live-path behavior)", got.Status.Phase)
	}
	if res.RequeueAfter == 0 {
		t.Errorf("Blocked must requeue, got %+v", res)
	}
	if len(got.Status.Blockers) != 1 || got.Status.Blockers[0].Name != "force630-plain-pool" {
		t.Errorf("blockers = %+v, want the stale-attached pool named", got.Status.Blockers)
	}
	if got.Status.LeaseExpiresAt != nil {
		t.Errorf("no lease arithmetic without nodeFenced: %+v", got.Status.LeaseExpiresAt)
	}
	if cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.MaintenanceConditionWaitingLeaseExpiry); cond != nil {
		t.Errorf("no WaitingLeaseExpiry condition without nodeFenced: %+v", cond)
	}
	if ann := getVolumeAnnotation(t, ctx, "force630-plain-pool", config.ForceActivateAnnotation); ann != "" {
		t.Errorf("no takeover arm without nodeFenced: %q", ann)
	}
}

// TestNodeMaintenanceFencedValidationFailures covers the fenced-node
// force path's terminal validation verdicts (issue #630): the
// nodeFenced assertion is checked against evidence and needs a
// destination - "the user edits or deletes, the driver never guesses"
// (docs/14), now with the force path implemented instead of the old
// MVP refusal.
func TestNodeMaintenanceFencedValidationFailures(t *testing.T) {
	ctx := context.Background()
	t.Run("nodeFenced requires an explicit targetNode", func(t *testing.T) {
		createNodeObject(t, ctx, "vmaint-fenced")
		cr := createMaintenance(t, ctx, "vmaint-fenced-cr", v1alpha1.KubuSanNodeMaintenanceSpec{
			NodeName:    "vmaint-fenced",
			Action:      v1alpha1.MaintenanceActionEvacuate,
			Assumptions: v1alpha1.MaintenanceAssumptions{NodeFenced: true},
		})
		rec := record.NewFakeRecorder(16)
		res := reconcileMaintOK(t, maintenanceReconciler(rec), cr)
		if res.RequeueAfter != 0 {
			t.Errorf("terminal verdict must not requeue: %+v", res)
		}
		got := getMaint(t, ctx, cr.Name)
		if got.Status.Phase != v1alpha1.MaintenancePhaseFailed {
			t.Fatalf("phase = %q, want Failed", got.Status.Phase)
		}
		cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.MaintenanceConditionFailed)
		if cond == nil || cond.Reason != "ForceTargetRequired" {
			t.Fatalf("Failed condition = %+v, want ForceTargetRequired", cond)
		}
		if !strings.Contains(cond.Message, "targetNode") {
			t.Errorf("message %q must name the missing targetNode", cond.Message)
		}
		events := drainEvents(t, rec)
		requireExactlyOne(t, events, "Warning", "MaintenanceValidationFailed")
	})

	t.Run("nodeFenced refuses a node the heartbeat still vouches for", func(t *testing.T) {
		// docs/14 invariant 1: the operator's assertion is checked
		// against observable evidence.  A fresh Ready heartbeat names
		// a LIVE node; forcing against it risks on-storage corruption,
		// so the verdict is terminal (issue #630).
		createNodeObject(t, ctx, "vmaint-fenced-live")
		stampNodeReady(t, ctx, "vmaint-fenced-live", corev1.ConditionTrue, time.Now())
		cr := createMaintenance(t, ctx, "vmaint-fenced-live-cr", v1alpha1.KubuSanNodeMaintenanceSpec{
			NodeName:    "vmaint-fenced-live",
			Action:      v1alpha1.MaintenanceActionEvacuate,
			TargetNode:  "vmaint-fenced-live-dest",
			Assumptions: v1alpha1.MaintenanceAssumptions{NodeFenced: true},
		})
		createNodeObject(t, ctx, "vmaint-fenced-live-dest")
		rec := record.NewFakeRecorder(16)
		reconcileMaintOK(t, maintenanceReconciler(rec), cr)
		got := getMaint(t, ctx, cr.Name)
		cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.MaintenanceConditionFailed)
		if got.Status.Phase != v1alpha1.MaintenancePhaseFailed || cond == nil || cond.Reason != "NodeNotFenced" {
			t.Fatalf("phase/condition = %q/%+v, want Failed/NodeNotFenced", got.Status.Phase, cond)
		}
		if !strings.Contains(cond.Message, "heartbeat") {
			t.Errorf("message %q must explain the heartbeat evidence", cond.Message)
		}
		requireExactlyOne(t, drainEvents(t, rec), "Warning", "MaintenanceValidationFailed")
	})

	t.Run("nodeFenced requires an existing targetNode", func(t *testing.T) {
		createNodeObject(t, ctx, "vmaint-fenced-notgt")
		cr := createMaintenance(t, ctx, "vmaint-fenced-notgt-cr", v1alpha1.KubuSanNodeMaintenanceSpec{
			NodeName:    "vmaint-fenced-notgt",
			Action:      v1alpha1.MaintenanceActionEvacuate,
			TargetNode:  "vmaint-fenced-notgt-dest",
			Assumptions: v1alpha1.MaintenanceAssumptions{NodeFenced: true},
		})
		reconcileMaintOK(t, maintenanceReconciler(record.NewFakeRecorder(16)), cr)
		got := getMaint(t, ctx, cr.Name)
		cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.MaintenanceConditionFailed)
		if got.Status.Phase != v1alpha1.MaintenancePhaseFailed || cond == nil || cond.Reason != "TargetNodeNotFound" {
			t.Fatalf("phase/condition = %q/%+v, want Failed/TargetNodeNotFound", got.Status.Phase, cond)
		}
	})

}
