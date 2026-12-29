// SPDX-License-Identifier: Apache-2.0

// Tests for the issue #647 teardown wedge: a raw `kubectl delete
// thinpoollv` on a pool whose spec.thinLvs still lists entries (states
// Inactive) never finalized - removePoolLvIfUnused gates the pool
// removal on an empty status.ThinLvs, but only reconcileThinLvDeletion
// shrinks it, and that reacted solely to spec entries marked Removed,
// which a CR delete cannot produce.  The wedged lab CR (OCP5,
// 2026-12-29, main@731441ce) held its name hostage for the next
// provisioning ("AlreadyExists: object is being deleted").
//
// The fix pinned here: with a deletionTimestamp every spec entry counts
// as Removed, and a status entry without spec is removed with the CR
// instead of refusing.  The steady-state guard (missing spec without a
// removal request stays a BadRequest) must survive unchanged.
//
// Mock pattern per repo convention: fakeexec PATH stub for the lvm
// binary, controller-runtime fake client for the API, direct calls into
// the reconciler methods with the exact terminating copies the wedge
// produced.  Shared helpers live in activation_handoff_test.go /
// thinpoollv_race548_test.go.

package node

import (
	"context"
	"testing"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

func TestRawPoolDeleteRemovesThinLvsAndConverges(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "") // every lvm verb succeeds idempotently

	pool := racePool("raw-delete", raceGenA)
	controllerutil.AddFinalizer(pool, config.Finalizer)
	apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ThinPoolLvConditionAvailable, Status: metav1.ConditionTrue, Reason: "Created",
	})
	pool.Spec.ThinLvs = []v1alpha1.ThinLvSpec{{
		Name:      "thin-a",
		SizeBytes: 104857600,
		State:     v1alpha1.ThinLvSpecState{Name: v1alpha1.ThinLvSpecStateNameInactive},
	}}
	pool.Status.ThinLvs = []v1alpha1.ThinLvStatus{{
		Name:      "thin-a",
		SizeBytes: 104857600,
		State:     v1alpha1.ThinLvStatusState{Name: v1alpha1.ThinLvStatusStateNameInactive},
	}}

	c := handoffClient(pool)
	if err := c.Delete(context.Background(), pool); err != nil {
		t.Fatalf("delete: %v", err)
	}
	terminating := getHandoffPool(t, c, "raw-delete")
	if terminating.DeletionTimestamp == nil {
		t.Fatal("fixture: expected a terminating pool")
	}

	// Pass 1 (the wedge's missing step): the deletion pass must remove
	// the thin LV although NO spec entry says Removed.
	if err := poolReconciler(c).reconcileThinLvDeletion(context.Background(), terminating); err != nil {
		t.Fatalf("terminating pool with Inactive spec entries: %v", err)
	}
	if n := lvmCallCount(fake, "lvremove"); n < 1 {
		t.Fatalf("raw delete must remove the thin LVs, lvm saw %d lvremove calls (the #647 wedge)", n)
	}

	// status must have shrunk to empty - the gate removePoolLvIfUnused
	// waits on.
	fresh := getHandoffPool(t, c, "raw-delete")
	if len(fresh.Status.ThinLvs) != 0 {
		t.Errorf("status.ThinLvs must be empty after the deletion pass, got %d entries", len(fresh.Status.ThinLvs))
	}

	// Pass 2: with an empty status the pool tail completes and the
	// finalizer is released (full wedge cure, same reconcile as always).
	if err := poolReconciler(c).removePoolLvIfUnused(context.Background(), fresh); err != nil {
		t.Fatalf("pool tail after thin LV removal: %v", err)
	}
	if !poolGone(t, c, "raw-delete") {
		t.Error("raw delete of a pool with thin LVs still wedges behind the finalizer")
	}
}

func TestRawPoolDeleteAlsoRemovesStatusOnlyLVs(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")

	pool := racePool("orphan-under-delete", raceGenA)
	controllerutil.AddFinalizer(pool, config.Finalizer)
	apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ThinPoolLvConditionAvailable, Status: metav1.ConditionTrue, Reason: "Created",
	})
	// reality (status) without a spec entry - on the steady-state path a
	// BadRequest refusal; while the CR dies the teardown takes it too.
	pool.Status.ThinLvs = []v1alpha1.ThinLvStatus{{
		Name:      "gone-from-spec",
		SizeBytes: 104857600,
		State:     v1alpha1.ThinLvStatusState{Name: v1alpha1.ThinLvStatusStateNameInactive},
	}}

	c := handoffClient(pool)
	if err := c.Delete(context.Background(), pool); err != nil {
		t.Fatalf("delete: %v", err)
	}
	terminating := getHandoffPool(t, c, "orphan-under-delete")

	if err := poolReconciler(c).reconcileThinLvDeletion(context.Background(), terminating); err != nil {
		t.Fatalf("status entry without spec during deletion: %v", err)
	}
	if n := lvmCallCount(fake, "lvremove"); n < 1 {
		t.Errorf("the status-only LV must be removed with the CR, got %d lvremove calls", n)
	}
	fresh := getHandoffPool(t, c, "orphan-under-delete")
	if len(fresh.Status.ThinLvs) != 0 {
		t.Errorf("status.ThinLvs must be empty, got %d entries", len(fresh.Status.ThinLvs))
	}
}

// TestSteadyStateDeletionGuardUnchanged pins what the #647 fix must NOT
// change: without a deletionTimestamp the pass ignores non-Removed
// entries and keeps refusing reality-without-spec.
func TestSteadyStateDeletionGuardUnchanged(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "") // must never be reached for the Inactive case

	pool := racePool("steady-state", raceGenA)
	pool.Spec.ThinLvs = []v1alpha1.ThinLvSpec{{
		Name:      "thin-a",
		SizeBytes: 104857600,
		State:     v1alpha1.ThinLvSpecState{Name: v1alpha1.ThinLvSpecStateNameInactive},
	}}
	pool.Status.ThinLvs = []v1alpha1.ThinLvStatus{{
		Name:      "thin-a",
		SizeBytes: 104857600,
		State:     v1alpha1.ThinLvStatusState{Name: v1alpha1.ThinLvStatusStateNameInactive},
	}}
	c := handoffClient(pool)

	live := getHandoffPool(t, c, "steady-state")
	if err := poolReconciler(c).reconcileThinLvDeletion(context.Background(), live); err != nil {
		t.Fatalf("steady-state pass: %v", err)
	}
	if n := lvmCallCount(fake, "lvremove"); n != 0 {
		t.Errorf("steady state must not remove anything, got %d lvremove calls", n)
	}

	// status-without-spec still refused while the CR lives - on a pass
	// that actually removes something (the guard has always only
	// evaluated once a deletion shrank the status list).
	pool2 := racePool("steady-orphan", raceGenB)
	pool2.Spec.ThinLvs = []v1alpha1.ThinLvSpec{{
		Name:      "other",
		SizeBytes: 104857600,
		State:     v1alpha1.ThinLvSpecState{Name: v1alpha1.ThinLvSpecStateNameRemoved},
	}}
	c2 := handoffClient(pool2)
	// status subresource: seed the reality list the way the controller
	// would have, via a status update on the stored object.
	live2 := getHandoffPool(t, c2, "steady-orphan")
	live2.Status.ThinLvs = []v1alpha1.ThinLvStatus{{
		Name:      "gone-from-spec",
		SizeBytes: 104857600,
		State:     v1alpha1.ThinLvStatusState{Name: v1alpha1.ThinLvStatusStateNameInactive},
	}}
	if err := c2.Status().Update(context.Background(), live2); err != nil {
		t.Fatalf("seed status: %v", err)
	}
	live2 = getHandoffPool(t, c2, "steady-orphan")
	if err := poolReconciler(c2).reconcileThinLvDeletion(context.Background(), live2); err == nil {
		t.Error("steady state must keep refusing a status entry without spec (BadRequest guard)")
	}
}
