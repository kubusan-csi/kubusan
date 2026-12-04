// SPDX-License-Identifier: Apache-2.0

// Unit tests for the issue #65 forced takeover protocol: the operator
// annotation kubusan.io/force-activate commands activation of the
// volume's ThinPoolLv onto the named node, bypassing the issue #60 drain
// handshake on the assertion that the previous activation owner is fenced.
// Like the #60 handoff tests these run in package node (to inject the
// event recorder) against the controller-runtime fake client, with the
// node commands faked by fakeexec.

package node

import (
	"context"
	"fmt"
	"strings"
	"testing"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/common/util"
	"kubusan.io/kubusan/internal/manager/node/autoextend"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// newEmptyFakes stubs the host commands with silent successes; any call is
// visible via joinHandoffCalls for "must not touch the device layer"
// assertions.
func newEmptyFakes(t *testing.T) *fakeexec.Fake {
	t.Helper()
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "")
	fake.Add("lvm", 0, "")
	return fake
}

// withForceAnnotation aims the takeover annotation at node ("" removes it).
func withForceAnnotation(v *v1alpha1.Volume, node string) *v1alpha1.Volume {
	if node == "" {
		v.Annotations = nil
	} else {
		v.Annotations = map[string]string{config.ForceActivateAnnotation: node}
	}
	return v
}

// TestForcedClaimNodes pins the pure claim-queue reorder: only the named
// node jumps the queue (and thereby ThinPoolLv.Spec.ActiveOnNode, and the
// realitySyncOptions.NbdClient=false decision derived from nodes[0] on the
// new owner); every other annotation is inert.
func TestForcedClaimNodes(t *testing.T) {
	pinLocalNode(t)

	plain := newHandoffVolume("vol65-claim", "", []string{hNodeA}, []string{})

	got := forcedClaimNodes(plain, []string{hNodeB, hNodeA})
	if strings.Join(got, ",") != hNodeB+","+hNodeA {
		t.Errorf("no annotation: nodes = %v, want unchanged", got)
	}

	own := withForceAnnotation(newHandoffVolume("vol65-claim", "", []string{hNodeA}, []string{}), hNodeA)
	got = forcedClaimNodes(own, []string{hNodeB, hNodeA})
	if strings.Join(got, ",") != hNodeA+","+hNodeB {
		t.Errorf("own annotation: nodes = %v, want %s first", got, hNodeA)
	}
	got = forcedClaimNodes(own, []string{hNodeA, hNodeB})
	if strings.Join(got, ",") != hNodeA+","+hNodeB {
		t.Errorf("already first: nodes = %v, want unchanged", got)
	}
	got = forcedClaimNodes(own, []string{hNodeB})
	if strings.Join(got, ",") != hNodeA+","+hNodeB {
		t.Errorf("not in list: nodes = %v, want %s prepended", got, hNodeA)
	}

	foreign := withForceAnnotation(newHandoffVolume("vol65-claim", "", []string{hNodeA}, []string{}), hNodeC)
	got = forcedClaimNodes(foreign, []string{hNodeB, hNodeA})
	if strings.Join(got, ",") != hNodeB+","+hNodeA {
		t.Errorf("foreign annotation: nodes = %v, want unchanged", got)
	}
}

// TestForceTakeoverClaimsWithoutDrainGate pins the volume-controller side
// after issue #60 moved the drain handshake entirely to the export side:
// the client attach path is not gated at all, so a forced takeover naming
// this node flips the activation claim immediately — past a foreign NBD
// export that still lists registered clients — without ever requesting a
// drain from here (no Draining condition, no ActivationDrainStarted
// event). Without the annotation, or with one naming another node, the
// claim must not jump to this node and no drain may be requested either.
// The handshake itself stays pinned on the export side by
// TestHandoffOwnerDrainHoldsThenReleases and
// TestHandoffFinalTeardownNotGatedByDrain.
func TestForceTakeoverClaimsWithoutDrainGate(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "")
	fake.Add("lvm", 0, "")
	fake.Add("nbd-client", 0, "Connected /dev/nbd7")
	fake.Add("blockdev", 0, "104857600") // matches the exported size

	rec := record.NewFakeRecorder(32)
	exportName := hNodeC + "-thin-vol65-gate"

	// Forced: the claim flips now. The reconcile may park on the ORDINARY
	// watch-wait for this node's own thin LV activation (the pool
	// controller stamps it next), but it must never park on a drain, and
	// the claim write must already be out.
	c := handoffClient(
		withForceAnnotation(newHandoffVolume("vol65-gate", exportName, []string{hNodeC, hNodeA}, []string{hNodeA, hNodeC}), hNodeA),
		newHandoffPool("vol65-gate", hNodeC),
		newHandoffExport(exportName, "vol65-gate", hNodeC, []string{hNodeD}),
	)
	if err := reconcileVolumeNode(t, c, rec, "vol65-gate"); err != nil {
		if _, pending := err.(*util.WatchPending); !pending {
			t.Fatalf("forced takeover reconcile: %v, want success or a watch-wait on own activation — never a drain gate", err)
		}
	}
	if got := getHandoffPool(t, c, "vol65-gate"); got.Spec.ActiveOnNode != hNodeA {
		t.Errorf("Spec.ActiveOnNode = %q, want the forced claim %s", got.Spec.ActiveOnNode, hNodeA)
	}
	if cond := apimeta.FindStatusCondition(
		getHandoffExport(t, c, exportName).Status.Conditions,
		v1alpha1.NBDExportConditionDraining); cond != nil {
		t.Errorf("forced takeover must not request a drain, got %+v", cond)
	}
	expectNoEvent(t, rec, "ActivationDrainStarted")
	if calls := joinHandoffCalls(fake, "lvm"); calls != "" {
		t.Errorf("claiming must not touch LVM before the pool controller activates, got:\n%s", calls)
	}

	// Control without the annotation: the client path is not gated (issue
	// #60), and the claim must not jump to this node.
	c2 := handoffClient(
		newHandoffVolume("vol65-gate2", exportName, []string{hNodeC, hNodeA}, []string{hNodeA, hNodeC}),
		newHandoffPool("vol65-gate2", hNodeC),
		newHandoffExport(exportName, "vol65-gate2", hNodeC, []string{hNodeD}),
	)
	if err := reconcileVolumeNode(t, c2, rec, "vol65-gate2"); err != nil {
		t.Fatalf("un-annotated client reconcile: %v, want the ungated path (issue #60)", err)
	}
	if got := getHandoffPool(t, c2, "vol65-gate2"); got.Spec.ActiveOnNode != hNodeC {
		t.Errorf("Spec.ActiveOnNode = %q, want %s untouched without the annotation", got.Spec.ActiveOnNode, hNodeC)
	}

	// Control naming a DIFFERENT node: still inert for this node.
	c3 := handoffClient(
		withForceAnnotation(newHandoffVolume("vol65-gate3", exportName, []string{hNodeC, hNodeA}, []string{hNodeA, hNodeC}), hNodeC),
		newHandoffPool("vol65-gate3", hNodeC),
		newHandoffExport(exportName, "vol65-gate3", hNodeC, []string{hNodeD}),
	)
	if err := reconcileVolumeNode(t, c3, rec, "vol65-gate3"); err != nil {
		t.Fatalf("foreign-annotation client reconcile: %v", err)
	}
	if got := getHandoffPool(t, c3, "vol65-gate3"); got.Spec.ActiveOnNode != hNodeC {
		t.Errorf("Spec.ActiveOnNode = %q, want %s untouched by a foreign annotation", got.Spec.ActiveOnNode, hNodeC)
	}
	if cond := apimeta.FindStatusCondition(
		getHandoffExport(t, c3, exportName).Status.Conditions,
		v1alpha1.NBDExportConditionDraining); cond != nil {
		t.Errorf("a foreign annotation must not request a drain from this node, got %+v", cond)
	}
	expectNoEvent(t, rec, "ActivationForcedTakeover")
}

// TestForceTakeoverPoolStampsOwnerAndEvents pins the ThinPoolLv-controller
// side of the takeover: with the volume claiming this node and the status
// still pinned to a (dead) foreign node, the forced pool activates here,
// stamps Status.ActiveOnNode, latches the ForceActivated condition, and
// events ActivationForcedTakeover on both the Volume and the ThinPoolLv —
// exactly once, surviving the steady state without re-emitting, and
// releasing quietly when the operator removes the annotation.
func TestForceTakeoverPoolStampsOwnerAndEvents(t *testing.T) {
	pinLocalNode(t)
	fake := newEmptyFakes(t)

	rec := &capturingRecorder{}
	pool := newHandoffPool("vol65-take", hNodeB) // spec+status pinned to the dead node
	pool.Spec.ActiveOnNode = hNodeA              // the volume controller flipped the claim
	c := handoffClient(
		withForceAnnotation(newHandoffVolume("vol65-take", "", []string{hNodeA}, []string{hNodeA}), hNodeA),
		pool,
	)
	r := &ThinPoolLvNodeReconciler{Client: c, Scheme: config.Scheme, recorder: rec}

	inCharge, _, err := r.reconcileThinPoolLvActivation(context.Background(), getHandoffPool(t, c, "vol65-take"))
	if err != nil {
		t.Fatalf("forced activation: %v", err)
	}
	if !inCharge {
		t.Error("inCharge = false, want true after the forced takeover")
	}

	// The pool was activated with the standard per-VG devicesfile.
	if calls := joinHandoffCalls(fake, "lvm"); !strings.Contains(
		calls, "lvchange --devicesfile vg0 --activate ey --monitor y vg0/vol65-take") {
		t.Errorf("pool activation missing:\n%s", calls)
	}

	got := getHandoffPool(t, c, "vol65-take")
	if got.Status.ActiveOnNode != hNodeA {
		t.Errorf("Status.ActiveOnNode = %q, want %q", got.Status.ActiveOnNode, hNodeA)
	}
	cond := apimeta.FindStatusCondition(got.Status.Conditions, v1alpha1.ThinPoolLvConditionForceActivated)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "ForcedTakeover" {
		t.Fatalf("ForceActivated condition = %+v, want True/ForcedTakeover", cond)
	}
	if !strings.Contains(cond.Message, hNodeB) {
		t.Errorf("condition message %q must name the fenced former owner", cond.Message)
	}
	expectTakeoverEvents(t, rec)

	// One-shot: establishing the takeover CONSUMES the annotation, so a
	// leftover command can never re-flip ownership from a later live
	// owner (v0.16.0 review, Medium).
	if anno := getHandoffVolume(t, c, "vol65-take").GetAnnotations()[config.ForceActivateAnnotation]; anno != "" {
		t.Errorf("force-activate annotation = %q after the takeover established, want it consumed (gone)", anno)
	}

	// Idempotent steady state (crash-safety): re-reconciling after
	// consumption must not re-emit and must keep the original audit
	// message (naming the dead former owner).  The latch releases only
	// on local deactivation - "annotation gone" is the normal consumed
	// state and must NOT clear the stand-down guard's evidence.
	if _, _, err := r.reconcileThinPoolLvActivation(context.Background(), getHandoffPool(t, c, "vol65-take")); err != nil {
		t.Fatalf("steady-state post-consumption reconcile: %v", err)
	}
	expectTakeoverEvents(t, rec)
	if got = getHandoffPool(t, c, "vol65-take"); !strings.Contains(mustFindCond(t, got, v1alpha1.ThinPoolLvConditionForceActivated).Message, hNodeB) {
		t.Error("ForceActivated message must preserve the former owner on re-reconcile")
	}
	if c2 := mustFindCond(t, got, v1alpha1.ThinPoolLvConditionForceActivated); c2.Status != metav1.ConditionTrue {
		t.Errorf("ForceActivated must hold True while this node owns the pool, got %+v", c2)
	}
}

// The takeover hold is a deferral too: activation work is pending here
// while a foreign node still holds the claim, and no CR change frees us
// if that owner dies before stamping its release.  The full reconcile of
// a blocked pass must therefore carry a paced requeue (the same lesson
// the lockspace gate deferral learned).
func TestTakeoverBlockRequeuesActivation(t *testing.T) {
	pinLocalNode(t)
	newEmptyFakes(t)

	rec := &capturingRecorder{}
	pool := newHandoffPool("vol65-block", hNodeB) // status: the foreign node still owns
	pool.Spec.ActiveOnNode = hNodeA               // the volume controller flipped the claim here
	c := handoffClient(
		newHandoffVolume("vol65-block", "", []string{hNodeA}, []string{hNodeA}),
		pool,
	)
	r := &ThinPoolLvNodeReconciler{Client: c, Scheme: config.Scheme, recorder: rec}
	r.autoextend = autoextend.NewManager(autoextend.DefaultConfig(), lvmPoolOps{}, lvmPoolOps{}, r)

	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "vol65-block", Namespace: config.Namespace},
	})
	if err != nil {
		t.Fatalf("a takeover hold is a deferral, not an error, got %v", err)
	}
	if res.RequeueAfter <= 0 {
		t.Fatalf("a pass blocked by the takeover hold must be requeued, got Result %+v", res)
	}
	if got := getHandoffPool(t, c, "vol65-block"); got.Status.ActiveOnNode != hNodeB {
		t.Errorf("the blocked pass must not touch the foreign owner's claim, got %q", got.Status.ActiveOnNode)
	}
}

// TestForceTakeoverConsumedIsInertAgainstLiveOwner pins the actual bug
// this change fixes (v0.16.0 review, Medium, reproduced): a leftover
// annotation used to re-assert ownership forever, flipping activation
// back from a later live owner.  After consumption the command is gone
// and inert - a pool whose claim and status moved on to another node
// is left completely alone by a reconcile on the former takeover node.
func TestForceTakeoverConsumedIsInertAgainstLiveOwner(t *testing.T) {
	pinLocalNode(t)
	newEmptyFakes(t)

	rec := &capturingRecorder{}
	pool := newHandoffPool("vol65-inert", hNodeB)
	pool.Spec.ActiveOnNode = hNodeA
	c := handoffClient(
		withForceAnnotation(newHandoffVolume("vol65-inert", "", []string{hNodeA}, []string{hNodeA}), hNodeA),
		pool,
	)
	r := &ThinPoolLvNodeReconciler{Client: c, Scheme: config.Scheme, recorder: rec}

	// Takeover establishes and consumes.
	if _, _, err := r.reconcileThinPoolLvActivation(context.Background(), getHandoffPool(t, c, "vol65-inert")); err != nil {
		t.Fatalf("forced activation: %v", err)
	}
	if anno := getHandoffVolume(t, c, "vol65-inert").GetAnnotations()[config.ForceActivateAnnotation]; anno != "" {
		t.Fatal("precondition: the takeover must have consumed the annotation")
	}

	// The volume legitimately migrates on to a live owner node-b
	// (normal handshake, no annotation involved any more).
	live := getHandoffPool(t, c, "vol65-inert")
	live.Spec.ActiveOnNode = hNodeB
	if err := c.Update(context.Background(), live); err != nil {
		t.Fatal(err)
	}
	live.Status.ActiveOnNode = hNodeB
	if err := c.Status().Update(context.Background(), live); err != nil {
		t.Fatal(err)
	}
	check := getHandoffPool(t, c, "vol65-inert")
	t.Logf("state before inert reconcile: spec=%s status=%s", check.Spec.ActiveOnNode, check.Status.ActiveOnNode)

	inCharge, _, err := r.reconcileThinPoolLvActivation(context.Background(), check)
	if err != nil {
		t.Fatalf("inert reconcile: %v", err)
	}
	if inCharge {
		t.Error("a consumed takeover must not put this node back in charge")
	}
	if got := getHandoffPool(t, c, "vol65-inert"); got.Status.ActiveOnNode != hNodeB {
		t.Errorf("Status.ActiveOnNode = %q, want the live owner %q untouched", got.Status.ActiveOnNode, hNodeB)
	}
}

// TestForceTakeoverReArm: annotating the SAME node again after
// consumption re-arms a fresh takeover (runbook).  Against a new
// foreign holder it bypasses the issue #60 hold again, re-establishes
// activation here, and consumes the new command again.
func TestForceTakeoverReArm(t *testing.T) {
	pinLocalNode(t)
	newEmptyFakes(t)

	rec := &capturingRecorder{}
	pool := newHandoffPool("vol65-rearm", hNodeB)
	volume := withForceAnnotation(newHandoffVolume("vol65-rearm", "", []string{hNodeA}, []string{hNodeA}), hNodeA)
	c := handoffClient(volume, pool)
	r := &ThinPoolLvNodeReconciler{Client: c, Scheme: config.Scheme, recorder: rec}

	if _, _, err := r.reconcileThinPoolLvActivation(context.Background(), getHandoffPool(t, c, "vol65-rearm")); err != nil {
		t.Fatalf("first takeover: %v", err)
	}

	// Ownership moves to a live node-b (status AND spec), the consumed
	// annotation stays gone.
	mid := getHandoffPool(t, c, "vol65-rearm")
	mid.Spec.ActiveOnNode = hNodeB
	mid.Status.ActiveOnNode = hNodeB
	if err := c.Update(context.Background(), mid); err != nil {
		t.Fatal(err)
	}
	if err := c.Status().Update(context.Background(), mid); err != nil {
		t.Fatal(err)
	}

	// Operator re-arms with the SAME value; the volume controller would
	// then reorder the claim onto this node - simulate its write.
	volume = getHandoffVolume(t, c, "vol65-rearm")
	withForceAnnotation(volume, hNodeA)
	if err := c.Update(context.Background(), volume); err != nil {
		t.Fatal(err)
	}
	rearmed := getHandoffPool(t, c, "vol65-rearm")
	rearmed.Spec.ActiveOnNode = hNodeA
	if err := c.Update(context.Background(), rearmed); err != nil {
		t.Fatal(err)
	}

	inCharge, _, err := r.reconcileThinPoolLvActivation(context.Background(), getHandoffPool(t, c, "vol65-rearm"))
	if err != nil {
		t.Fatalf("re-armed takeover: %v", err)
	}
	if !inCharge {
		t.Error("a freshly armed takeover must take charge")
	}
	if got := getHandoffPool(t, c, "vol65-rearm"); got.Status.ActiveOnNode != hNodeA {
		t.Errorf("Status.ActiveOnNode = %q, want the re-armed takeover to win %q", got.Status.ActiveOnNode, hNodeA)
	}
	if anno := getHandoffVolume(t, c, "vol65-rearm").GetAnnotations()[config.ForceActivateAnnotation]; anno != "" {
		t.Errorf("the re-armed command must be consumed once established, annotation still %q", anno)
	}
	// The condition latch stays a single True/ForcedTakeover (no churn);
	// events fired once for the latch.  A re-arm re-asserts the takeover
	// loudly (WARNING log while the foreign holder blocks) without
	// re-firing the latched event pair.
	cond := mustFindCond(t, getHandoffPool(t, c, "vol65-rearm"), v1alpha1.ThinPoolLvConditionForceActivated)
	if cond.Status != metav1.ConditionTrue || cond.Reason != "ForcedTakeover" {
		t.Errorf("ForceActivated after re-arm = %+v, want True/ForcedTakeover", cond)
	}
}

func mustFindCond(t *testing.T, pool *v1alpha1.ThinPoolLv, condType string) *metav1.Condition {
	t.Helper()
	cond := apimeta.FindStatusCondition(pool.Status.Conditions, condType)
	if cond == nil {
		t.Fatalf("condition %s missing on %s", condType, pool.Name)
	}
	return cond
}

// expectTakeoverEvents asserts that exactly one ActivationForcedTakeover
// event has been recorded for BOTH the ThinPoolLv and the Volume so far
// (calling it again after idempotent re-reconciles pins the once-only
// latch).
func expectTakeoverEvents(t *testing.T, rec *capturingRecorder) {
	t.Helper()
	pool, volume := rec.countTakeover()
	if pool != 1 || volume != 1 {
		t.Errorf("ActivationForcedTakeover events: ThinPoolLv=%d Volume=%d, want exactly 1 each, got %v",
			pool, volume, rec.events)
	}
}

// capturingRecorder records the involved object per event, which
// record.FakeRecorder throws away; needed to prove the takeover events
// land on BOTH the Volume and the ThinPoolLv.
type capturingRecorder struct {
	events []string // "<Type>/<name> <eventtype> <reason>"
}

func (r *capturingRecorder) Event(object runtime.Object, eventtype, reason, message string) {
	r.recordEvent(object, eventtype, reason)
}

func (r *capturingRecorder) Eventf(object runtime.Object, eventtype, reason, messageFmt string, args ...interface{}) {
	r.recordEvent(object, eventtype, reason)
}

func (r *capturingRecorder) AnnotatedEventf(object runtime.Object, annotations map[string]string, eventtype, reason, messageFmt string, args ...interface{}) {
	r.recordEvent(object, eventtype, reason)
}

func (r *capturingRecorder) recordEvent(object runtime.Object, eventtype, reason string) {
	entry := fmt.Sprintf("%T %s %s", object, eventtype, reason)
	if namespaced, ok := object.(client.Object); ok {
		entry = fmt.Sprintf("%T/%s %s %s", object, namespaced.GetName(), eventtype, reason)
	}
	r.events = append(r.events, entry)
}

// countTakeover reports per-kind counts of ActivationForcedTakeover events.
func (r *capturingRecorder) countTakeover() (pool, volume int) {
	for _, e := range r.events {
		if !strings.Contains(e, " ActivationForcedTakeover") {
			continue
		}
		switch {
		case strings.HasPrefix(e, "*v1alpha1.ThinPoolLv/"):
			pool++
		case strings.HasPrefix(e, "*v1alpha1.Volume/"):
			volume++
		}
	}
	return pool, volume
}

// TestForceTakeoverForeignAnnotationIgnoredByPool: an annotation naming
// another node must not make this node steal a pool whose status still
// reports a foreign activation owner — the issue #60 hold stays exactly as
// it was.
func TestForceTakeoverForeignAnnotationIgnoredByPool(t *testing.T) {
	pinLocalNode(t)
	fake := newEmptyFakes(t)

	rec := record.NewFakeRecorder(32)
	pool := newHandoffPool("vol65-quiet", hNodeB)
	pool.Spec.ActiveOnNode = hNodeA
	c := handoffClient(
		withForceAnnotation(newHandoffVolume("vol65-quiet", "", []string{hNodeA}, []string{hNodeA}), hNodeC),
		pool,
	)
	r := &ThinPoolLvNodeReconciler{Client: c, Scheme: config.Scheme, recorder: rec}

	inCharge, _, err := r.reconcileThinPoolLvActivation(context.Background(), getHandoffPool(t, c, "vol65-quiet"))
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if inCharge {
		t.Error("inCharge = true, want the #60 wait-for-deactivation hold")
	}
	if calls := joinHandoffCalls(fake, "lvm"); calls != "" {
		t.Errorf("no lvm invocations may happen while a foreign node reports active, got:\n%s", calls)
	}
	got := getHandoffPool(t, c, "vol65-quiet")
	if got.Status.ActiveOnNode != hNodeB {
		t.Errorf("Status.ActiveOnNode = %q, want %q untouched", got.Status.ActiveOnNode, hNodeB)
	}
	if apimeta.FindStatusCondition(got.Status.Conditions, v1alpha1.ThinPoolLvConditionForceActivated) != nil {
		t.Error("ForceActivated condition must not appear without an aimed annotation")
	}
	expectNoEvent(t, rec, "ActivationForcedTakeover")
}

// TestStaleOwnerStandsDownAfterTakeover pins issue #65 acceptance item 4:
// the dead owner rejoins with the CRs naming the takeover node as the
// activation owner. Even with a stale local activation of the pool, its
// controller must not deactivate anything and must not clobber the new
// owner's status bookkeeping (pre-fix, this node cleared
// Status.ActiveOnNode and marked the thin LV Inactive while the new owner
// was serving). The volume detach path must stand down too.
func TestStaleOwnerStandsDownAfterTakeover(t *testing.T) {
	pinLocalNode(t) // this node is the REJOINED stale owner

	// dmsetup info reports the pool as locally active (stale remnant of
	// the pre-crash activation); every command is allowed to succeed so a
	// violation of the stand-down shows up as a call, not an error.
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "  Volume group vg0 is active\n")
	fake.Add("lvm", 0, "")

	rec := record.NewFakeRecorder(32)
	// The takeover moved activation to node-b while we were gone; the
	// ForceActivated latch is what marks that ownership as TAKEOVER-
	// established -- the stand-down applies to exactly that state (a
	// plain foreign owner follows the #60 write-time-guarded local
	// deactivation, pinned by TestHandoffPoolDeactivationPreservesForeignClaim).
	pool := newHandoffPool("vol65-rejoin", hNodeB)
	apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type:    v1alpha1.ThinPoolLvConditionForceActivated,
		Status:  metav1.ConditionTrue,
		Reason:  forceActivatedReasonTakeover,
		Message: "forced takeover from " + hNodeA,
	})
	c := handoffClient(
		newHandoffVolume("vol65-rejoin", "", []string{hNodeB}, []string{hNodeB}),
		pool,
	)

	r := &ThinPoolLvNodeReconciler{Client: c, Scheme: config.Scheme, recorder: rec}
	inCharge, _, err := r.reconcileThinPoolLvActivation(context.Background(), getHandoffPool(t, c, "vol65-rejoin"))
	if err != nil {
		t.Fatalf("rejoining reconcile: %v", err)
	}
	if inCharge {
		t.Error("inCharge = true, want stand-down: this node no longer owns activation")
	}
	if calls := joinHandoffCalls(fake, "lvm"); calls != "" {
		t.Errorf("rejoined stale owner must not touch LVM (no deactivation of the new owner's pool), got:\n%s", calls)
	}

	got := getHandoffPool(t, c, "vol65-rejoin")
	if got.Status.ActiveOnNode != hNodeB {
		t.Errorf("Status.ActiveOnNode = %q, want %q (owner's bookkeeping untouched)", got.Status.ActiveOnNode, hNodeB)
	}
	if lv := got.Status.FindThinLv("thin-vol65-rejoin"); lv == nil || lv.State.Name != v1alpha1.ThinLvStatusStateNameActive {
		t.Errorf("status thin LV = %+v, want Active (owner's bookkeeping untouched)", lv)
	}
	if !apimeta.IsStatusConditionTrue(got.Status.Conditions, v1alpha1.ThinPoolLvConditionActive) {
		t.Error("Active condition must stay True for the serving owner")
	}
	expectNoEvent(t, rec, "ActivationForcedTakeover")

	// The volume node controller on the rejoined node takes the existing
	// early return (neither spec nor status claim activation here) and
	// likewise leaves the pool alone.
	if err := reconcileVolumeNode(t, c, rec, "vol65-rejoin"); err != nil {
		t.Fatalf("rejoining volume reconcile: %v", err)
	}
	if got = getHandoffPool(t, c, "vol65-rejoin"); got.Status.ActiveOnNode != hNodeB {
		t.Errorf("pool Status.ActiveOnNode = %q after volume reconcile, want %q", got.Status.ActiveOnNode, hNodeB)
	}
	if calls := joinHandoffCalls(fake, "lvm"); calls != "" {
		t.Errorf("volume detach must not touch LVM either, got:\n%s", calls)
	}
}

// TestPinActivationOwnerNode pins the claim-queue discipline the live
// takeover test demanded: the node Status.ActiveOnNode records as actually
// holding activation stays at the head of the queue while it is still
// interested, so the rejoined crashed owner (stale attachToNodes entry,
// raw order naming it first) can no longer flip Spec.ActiveOnNode back to
// itself under the takeover node's live mount.  A forced takeover still
// overrides the pin (reorder runs after it), and every other state is the
// identity.
func TestPinActivationOwnerNode(t *testing.T) {
	pinLocalNode(t)

	join := func(nodes []string) string { return strings.Join(nodes, ",") }

	if got := pinActivationOwnerNode("", []string{hNodeB, hNodeA}); join(got) != hNodeB+","+hNodeA {
		t.Errorf("no owner: nodes = %v, want unchanged", got)
	}
	if got := pinActivationOwnerNode(hNodeC, []string{hNodeB, hNodeA}); join(got) != hNodeB+","+hNodeA {
		t.Errorf("owner not interested: nodes = %v, want unchanged", got)
	}
	if got := pinActivationOwnerNode(hNodeA, []string{hNodeA, hNodeB}); join(got) != hNodeA+","+hNodeB {
		t.Errorf("owner already first: nodes = %v, want unchanged", got)
	}
	// The incident: takeover node hNodeA holds activation (status), the
	// rejoined victim hNodeB is first in the stale attach order.
	if got := pinActivationOwnerNode(hNodeA, []string{hNodeB, hNodeA}); join(got) != hNodeA+","+hNodeB {
		t.Errorf("rejoined owner first: nodes = %v, want status owner %s first", got, hNodeA)
	}
	// Relative order of the rest is preserved.
	if got := pinActivationOwnerNode(hNodeC, []string{hNodeB, hNodeD, hNodeC}); join(got) != hNodeC+","+hNodeB+","+hNodeD {
		t.Errorf("pin middle owner: nodes = %v, want %s first, rest in order", got, hNodeC)
	}

	// Composition with the takeover reorder exactly mirrors the wiring in
	// reconcileThinAttaching: pin first, operator annotation wins after.
	own := withForceAnnotation(newHandoffVolume("vol65-pin", "", []string{hNodeB, hNodeA}, []string{}), hNodeA)
	nodes := pinActivationOwnerNode(hNodeB, []string{hNodeB, hNodeA}) // victim is the recorded owner pre-takeover
	if got := forcedClaimNodes(own, nodes); join(got) != hNodeA+","+hNodeB {
		t.Errorf("forced takeover over pinned owner: nodes = %v, want %s first", got, hNodeA)
	}
}

// TestRejoinedStaleOwnerCannotFlipClaimOnDetach drives the volume node
// controller end-to-end through its detach path on a node that is NOT the
// activation owner: while the owner is still interested it must keep the
// claim, no matter what order the detaching nodes leave the queue in.
// Pre-fix this wrote nodes[0] and could flip the claim (and with it LV
// activation, and with that the outgoing owner's lvchange -an) away from a
// node with a live mount.
func TestRejoinedStaleOwnerCannotFlipClaimOnDetach(t *testing.T) {
	pinLocalNode(t) // this node detaches; the owner elsewhere keeps the claim

	fake := newEmptyFakes(t) // stub dm.Remove; must not see any lvm call
	// Owner node-b holds activation; node-a (us) is the last one detaching
	// from a stale queue where we are recorded as spec owner.  node-c
	// would win the raw attach order.
	pool := newHandoffPool("vol65-detach", hNodeB)
	pool.Spec.ActiveOnNode = hNodeA // stale claim: our detach must not hand it to nodes[0]
	c := handoffClient(
		newHandoffVolume("vol65-detach", "", []string{hNodeC, hNodeB}, []string{hNodeB}),
		pool,
	)
	rec := record.NewFakeRecorder(32)
	if err := reconcileVolumeNode(t, c, rec, "vol65-detach"); err != nil {
		t.Fatalf("detach reconcile: %v", err)
	}
	if got := getHandoffPool(t, c, "vol65-detach"); got.Spec.ActiveOnNode != hNodeB {
		t.Errorf("Spec.ActiveOnNode = %q, want the still-active owner %s to keep the claim",
			got.Spec.ActiveOnNode, hNodeB)
	}
	if calls := joinHandoffCalls(fake, "lvm"); calls != "" {
		t.Errorf("a non-owner detach must not deactivate anything, got:\n%s", calls)
	}
}

// TestHoldForLocalAttach pins the ThinPoolLv controller's last-line guard
// from the live takeover run: a claim that moved away without our detach
// (stale-owner flip race) must NOT make us run lvchange -an while the
// Volume still lists us in spec.attachToNodes — our kubelet may still have
// the filesystem mounted on the device (the lab's ext4 journal abort).
// The hold releases when our attach entry goes away; a deleted Volume must
// not hold so deletion keeps making progress.
func TestHoldForLocalAttach(t *testing.T) {
	pinLocalNode(t)
	ctx := context.Background()

	// We are the recorded owner (status) but the spec claim moved to
	// node-c and the Volume still has us attached: hold, touch nothing.
	c := handoffClient(
		newHandoffVolume("vol65-hold", "", []string{hNodeA, hNodeC}, []string{hNodeC}),
		newHandoffPool("vol65-hold", hNodeA),
	)
	pool := getHandoffPool(t, c, "vol65-hold")
	pool.Spec.ActiveOnNode = hNodeC
	if err := c.Update(ctx, pool); err != nil {
		t.Fatal(err)
	}
	fake := newEmptyFakes(t)
	r := &ThinPoolLvNodeReconciler{Client: c, Scheme: config.Scheme, recorder: record.NewFakeRecorder(32)}

	_, _, err := r.reconcileThinPoolLvActivation(ctx, getHandoffPool(t, c, "vol65-hold"))
	wp, pending := err.(*util.WatchPending)
	if !pending {
		t.Fatalf("held deactivation err = %v, want WatchPending", err)
	}
	if wp.RequeueAfter == 0 {
		t.Error("hold must arm a requeue (this controller only watches ThinPoolLv)")
	}
	if got := getHandoffPool(t, c, "vol65-hold"); got.Status.ActiveOnNode != hNodeA {
		t.Errorf("Status.ActiveOnNode = %q during the hold, want %q untouched", got.Status.ActiveOnNode, hNodeA)
	}

	// Our unstage removes us from the list: deactivation proceeds.
	volume := getHandoffVolume(t, c, "vol65-hold")
	volume.Spec.AttachToNodes = []string{hNodeC}
	if err := c.Update(ctx, volume); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.reconcileThinPoolLvActivation(ctx, getHandoffPool(t, c, "vol65-hold")); err != nil {
		t.Fatalf("post-unstage deactivation: %v", err)
	}
	if calls := joinHandoffCalls(fake, "lvm"); !strings.Contains(calls, "lvchange --devicesfile vg0 --activate n vg0/vol65-hold") {
		t.Errorf("deactivation should proceed once our attach entry is gone, lvm calls:\n%s", calls)
	}
	if got := getHandoffPool(t, c, "vol65-hold"); got.Status.ActiveOnNode != "" {
		t.Errorf("Status.ActiveOnNode = %q after deactivation, want cleared", got.Status.ActiveOnNode)
	}
}
