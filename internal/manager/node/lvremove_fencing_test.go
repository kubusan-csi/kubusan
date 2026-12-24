// SPDX-License-Identifier: Apache-2.0

// Tests for the issue #548 PRE-lvremove fencing added after the LIVE
// re-verification on OCP5 (2026-12-24, main@745b2e2b) proved the race
// still open: the deletion tails lagging on FOREIGN nodes ran their
// lvs identity probe, got the authoritative answer "Failed to find
// logical volume" (the pool of generation A had just been removed), and
// then fell through to the idempotent lvremove - which in the meantime
// hit the SUCCESSOR's freshly created pool under the same name, tags
// and all. The successor's Available stamp then pointed at a deleted LV
// and its node reconciles looped "could not read the needs-check state"
// for >20 minutes with CreateVolume wedged behind it.
//
// The fixes pinned here:
//   - removePoolLvIfUnused no longer falls through to lvremove when the
//     identity probe says the LV is GONE: an absent LV is exactly the
//     shape in which a name-based lvremove can only strike a successor.
//     The tail converges without touching storage.
//   - gatePoolActivation treats its needs-check probe answering "gone"
//     as proof of a stale Available stamp and repairs the stamp
//     (repairStaleAvailableStamp: Available=False / MissingOnStorage)
//     instead of looping the error - the next pass then runs the fenced
//     ensurePoolLvCreated, the wedge's cure.
//   - ensurePoolLvCreated's adoption stamps its generation tag and
//     CLEARS foreign ones, keeping the fence's ownership record
//     unambiguous for every later holder.
//
// Mock pattern per repo convention: fakeexec PATH stub for the lvm
// binary, controller-runtime fake client for the API, direct calls to
// the fenced functions with the exact stale copies the race produces.
// Shared helpers (pinLocalNode, handoffClient, racePool, poolTags, ...)
// live in activation_handoff_test.go / thinpoollv_race548_test.go.

package node

import (
	"context"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// TestPoolDeleteTailSkipsLvRemoveWhenPoolAlreadyGone pins the OCP5
// failure shape: the terminating generation A's tail runs on a foreign
// node, its identity probe answers "LV absent" (the tail that raced
// first already removed it), and a successor may lvcreate the same name
// at any moment. The pass must NOT issue lvremove - name-based, it
// could only hit the successor's pool - yet it must still complete the
// deletion (release its own finalizer) without error.
func TestPoolDeleteTailSkipsLvRemoveWhenPoolAlreadyGone(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	// Every lvm call answers the probe's "gone"; a repeated call (an
	// illegal lvremove) would "succeed" silently, so the assertion is
	// the recorded call list, not the error.
	fake.Add("lvm", 5, `  Failed to find logical volume "vg0/tail-gone"`)

	pool := racePool("tail-gone", raceGenA)
	controllerutil.AddFinalizer(pool, config.Finalizer)
	apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ThinPoolLvConditionAvailable, Status: metav1.ConditionTrue, Reason: "Created",
	})
	c := handoffClient(pool)
	if err := c.Delete(context.Background(), pool); err != nil {
		t.Fatalf("delete: %v", err)
	}
	terminating := getHandoffPool(t, c, "tail-gone")

	if err := poolReconciler(c).removePoolLvIfUnused(context.Background(), terminating); err != nil {
		t.Fatalf("tail with absent LV: %v", err)
	}
	if n := lvmCallCount(fake, "lvremove"); n != 0 {
		t.Errorf("tail lvremove'd despite the probe answering gone: %d lvremove calls (a successor create in this window is exactly the #548 wedge)", n)
	}
	if !poolGone(t, c, "tail-gone") {
		t.Error("terminating CR stuck behind its finalizer although the skip must still converge")
	}
}

// TestPoolDeleteTailKeepsAmbiguouslyTaggedPool documents the fail-safe
// side of the probe: if storage ever answers with STACKED generation
// tags (a pre-fix LV adopted while #601 stamped the successor, before
// the adoption-clear below prunes them), the tail keeps the LV. Keeping
// an ambiguous LV is recoverable (orphan scan, operator); deleting the
// wrong generation is not.
func TestPoolDeleteTailKeepsAmbiguouslyTaggedPool(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, commands.ManagedTag+","+commands.LvGenerationTag(raceGenA)+","+commands.LvGenerationTag(raceGenB))

	pool := racePool("tail-stacked", raceGenA)
	controllerutil.AddFinalizer(pool, config.Finalizer)
	apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ThinPoolLvConditionAvailable, Status: metav1.ConditionTrue, Reason: "Created",
	})
	c := handoffClient(pool)
	if err := c.Delete(context.Background(), pool); err != nil {
		t.Fatalf("delete: %v", err)
	}
	terminating := getHandoffPool(t, c, "tail-stacked")

	if err := poolReconciler(c).removePoolLvIfUnused(context.Background(), terminating); err != nil {
		t.Fatalf("tail with stacked tags: %v", err)
	}
	if n := lvmCallCount(fake, "lvremove"); n != 0 {
		t.Errorf("stacked generation tags must fail safe to keeping the LV, got %d lvremove calls", n)
	}
	// The terminating generation still converges (its CR is gone; the
	// ambiguous LV is left to the orphan scan, never to a blind remove).
	if !poolGone(t, c, "tail-stacked") {
		t.Error("terminating CR stuck behind its finalizer")
	}
}

// TestPoolAdoptionClearsForeignGenerationTag pins the unambiguous
// ownership record: an adopting pass (its lvcreate lost to "already
// exists") stamps its own generation tag AND prunes foreign ones, so a
// later deletion of EITHER generation reads the fence correctly -
// generation A's late tail sees only B's tag (keeps), and B's own
// deletion sees only its own tag (removes). Without the prune, B's own
// deletion would find a foreign stamp and leak the pool forever.
func TestPoolAdoptionClearsForeignGenerationTag(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.AddSequence("lvm",
		// lvcreate loses to the pool an earlier pass created for A
		fakeexec.Result{ExitCode: 5, Stdout: `  Logical volume "adopt-clear" already exists in volume group "vg0"`},
		// ownership verification probe inside LvmLvCreateIdempotent
		fakeexec.Result{ExitCode: 0, Stdout: poolTags(raceGenA)},
		// LvAdoptGenerationTag's own tag read
		fakeexec.Result{ExitCode: 0, Stdout: poolTags(raceGenA)},
		// lvchange --addtag (own)
		fakeexec.Result{ExitCode: 0, Stdout: ""},
		// lvchange --deltag (prune foreign A)
		fakeexec.Result{ExitCode: 0, Stdout: ""},
	)

	c := handoffClient(racePool("adopt-clear", raceGenB))
	if err := poolReconciler(c).ensurePoolLvCreated(context.Background(),
		getHandoffPool(t, c, "adopt-clear")); err != nil {
		t.Fatalf("adopting with foreign tag: %v", err)
	}

	var added, pruned bool
	for _, args := range fake.Calls("lvm") {
		if lvmVerb(args) != "lvchange" {
			continue
		}
		if containsArgPair(args, "--addtag", commands.LvGenerationTag(raceGenB)) {
			added = true
		}
		if containsArgPair(args, "--deltag", commands.LvGenerationTag(raceGenA)) {
			pruned = true
		}
	}
	if !added {
		t.Error("adopting generation's tag was not stamped")
	}
	if !pruned {
		t.Error("foreign generation tag was not pruned - the fence record stays ambiguous")
	}
	if !apimeta.IsStatusConditionTrue(getHandoffPool(t, c, "adopt-clear").Status.Conditions,
		v1alpha1.ThinPoolLvConditionAvailable) {
		t.Error("adopted pool not Available")
	}
}

// TestPoolGateContradictsStaleAvailableStamp pins the wedge-breaker on
// its exact lab signature: the CR claims Available while the pool LV
// is gone, this node wants to activate (a lagging tail lvremove'd the
// pool under the successor's stamp), and the gate's needs-check probe
// answers "Failed to find logical volume". The gate must NOT return
// the loop error - it contradicts the stamp (Available=False /
// MissingOnStorage, deferral) so the next pass runs the fenced
// ensurePoolLvCreated. Before this fix this exact call looped for
// >20 min and the CreateVolume behind the volume never returned.
func TestPoolGateContradictsStaleAvailableStamp(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 0, Stdout: ""},                                                // lockspace up
		fakeexec.Result{ExitCode: 5, Stdout: `  Failed to find logical volume "vg0/gate-gone"`}, // needs-check: GONE
	)

	pool := racePool("gate-gone", raceGenB)
	controllerutil.AddFinalizer(pool, config.Finalizer)
	apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ThinPoolLvConditionAvailable, Status: metav1.ConditionTrue, Reason: "Created",
	})
	c := handoffClient(pool)

	proceed, err := poolReconciler(c).gatePoolActivation(context.Background(),
		getHandoffPool(t, c, "gate-gone"), logr.Discard())
	if err != nil {
		t.Fatalf("the gate must break the loop, not repeat it: %v", err)
	}
	if proceed {
		t.Fatal("activating a pool LV that is absent cannot proceed")
	}

	got := getHandoffPool(t, c, "gate-gone")
	if apimeta.IsStatusConditionTrue(got.Status.Conditions, v1alpha1.ThinPoolLvConditionAvailable) {
		t.Fatal("stale Available stamp survived the authoritative 'gone' - ensurePoolLvCreated stays gated off (the wedge)")
	}
	cond := apimeta.FindStatusCondition(got.Status.Conditions, v1alpha1.ThinPoolLvConditionAvailable)
	if cond == nil || cond.Reason != "MissingOnStorage" {
		t.Errorf("expected reason MissingOnStorage, got %+v", cond)
	}
	if !controllerutil.ContainsFinalizer(got, config.Finalizer) {
		t.Error("repair must not touch finalizers")
	}
	// The repair pass must not mutate storage itself - the create is
	// the next (fenced) reconcile's job.
	if n := lvmCallCount(fake, "lvcreate") + lvmCallCount(fake, "lvremove"); n != 0 {
		t.Errorf("stamp repair must not touch storage: %d mutating calls", n)
	}
}

// TestPoolGateKeepsLoopErrorWithoutGoneProof guards the repair's
// restraint at the gate: a needs-check query that merely CANNOT ANSWER
// (lockd trouble) is not proof of absence - the pre-existing loud error
// stands and the stamp is untouched, or every lockd hiccup would tear
// Available off healthy pools.
func TestPoolGateKeepsLoopErrorWithoutGoneProof(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 0, Stdout: ""}, // lockspace up
		fakeexec.Result{ExitCode: 5, Stdout: "  Cannot lock vg0: lvmlockd connection failed"},
	)

	pool := racePool("gate-flaky", raceGenB)
	apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ThinPoolLvConditionAvailable, Status: metav1.ConditionTrue, Reason: "Created",
	})
	c := handoffClient(pool)

	_, err := poolReconciler(c).gatePoolActivation(context.Background(),
		getHandoffPool(t, c, "gate-flaky"), logr.Discard())
	if err == nil || !strings.Contains(err.Error(), "needs-check state") {
		t.Fatalf("an unanswerable probe must keep the historic gate error, got: %v", err)
	}
	if !apimeta.IsStatusConditionTrue(getHandoffPool(t, c, "gate-flaky").Status.Conditions,
		v1alpha1.ThinPoolLvConditionAvailable) {
		t.Error("unanswerable probe must not contradict the Available stamp")
	}
}

// TestRepairStaleAvailableStamp covers the guarded flip itself: it
// contradicts the stamp on its own generation and refuses on the
// shapes that must stay loud or untouched.
func TestRepairStaleAvailableStamp(t *testing.T) {
	available := func(pool *v1alpha1.ThinPoolLv) {
		apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
			Type: v1alpha1.ThinPoolLvConditionAvailable, Status: metav1.ConditionTrue, Reason: "Created",
		})
	}

	t.Run("flips-own-generation", func(t *testing.T) {
		pool := racePool("repair-flip", raceGenB)
		controllerutil.AddFinalizer(pool, config.Finalizer)
		available(pool)
		c := handoffClient(pool)

		repaired, err := poolReconciler(c).repairStaleAvailableStamp(context.Background(),
			getHandoffPool(t, c, "repair-flip"))
		if err != nil || !repaired {
			t.Fatalf("repaired=%v err=%v, want true/nil", repaired, err)
		}
		got := getHandoffPool(t, c, "repair-flip")
		if apimeta.IsStatusConditionTrue(got.Status.Conditions, v1alpha1.ThinPoolLvConditionAvailable) {
			t.Error("Available still True")
		}
		if cond := apimeta.FindStatusCondition(got.Status.Conditions, v1alpha1.ThinPoolLvConditionAvailable); cond == nil || cond.Reason != "MissingOnStorage" {
			t.Errorf("expected reason MissingOnStorage, got %+v", cond)
		}
		if !controllerutil.ContainsFinalizer(got, config.Finalizer) {
			t.Error("finalizer must survive the repair")
		}
	})

	t.Run("refused-while-thin-lvs-recorded", func(t *testing.T) {
		// Re-creating a pool with recorded thin LVs resurrects those
		// volumes as EMPTY devices - the repair must stay visible-loud,
		// never silent-destructive.
		pool := racePool("repair-thin", raceGenB)
		available(pool)
		pool.Status.ThinLvs = []v1alpha1.ThinLvStatus{{
			Name:      "thin-repair-thin",
			State:     v1alpha1.ThinLvStatusState{Name: v1alpha1.ThinLvStatusStateNameInactive},
			SizeBytes: hMib,
		}}
		c := handoffClient(pool)

		repaired, err := poolReconciler(c).repairStaleAvailableStamp(context.Background(),
			getHandoffPool(t, c, "repair-thin"))
		if err != nil || repaired {
			t.Fatalf("repaired=%v err=%v, want false/nil (refused)", repaired, err)
		}
		if !apimeta.IsStatusConditionTrue(getHandoffPool(t, c, "repair-thin").Status.Conditions,
			v1alpha1.ThinPoolLvConditionAvailable) {
			t.Error("stamp must stay untouched in the refused shape")
		}
	})

	t.Run("skips-recreated-generation", func(t *testing.T) {
		// The flip commits against a fresh read; if the key already
		// holds a SUCCESSOR (delete+recreate raced the evidence), the
		// successor's stamp must not be contradicted by the old
		// generation's gate pass.
		base := crfake.NewClientBuilder().
			WithScheme(config.Scheme).
			WithObjects(racePool("repair-successor", raceGenB)).
			WithStatusSubresource(&v1alpha1.ThinPoolLv{}).
			Build()
		stale := getHandoffPool(t, base, "repair-successor")
		successor := racePool("repair-successor", raceGenA)
		available(successor)

		wrapped := interceptor.NewClient(base, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if pool, ok := obj.(*v1alpha1.ThinPoolLv); ok {
					successor.DeepCopyInto(pool)
					return nil
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})

		repaired, err := poolReconciler(wrapped).repairStaleAvailableStamp(context.Background(), stale)
		if err != nil || repaired {
			t.Fatalf("repaired=%v err=%v, want false/nil (generation moved on)", repaired, err)
		}
	})

	t.Run("skips-terminating", func(t *testing.T) {
		pool := racePool("repair-dying", raceGenB)
		controllerutil.AddFinalizer(pool, config.Finalizer)
		available(pool)
		c := handoffClient(pool)
		if err := c.Delete(context.Background(), pool); err != nil {
			t.Fatalf("delete: %v", err)
		}

		repaired, err := poolReconciler(c).repairStaleAvailableStamp(context.Background(),
			getHandoffPool(t, c, "repair-dying"))
		if err != nil || repaired {
			t.Fatalf("repaired=%v err=%v, want false/nil (deletion tail owns the object)", repaired, err)
		}
	})
}
