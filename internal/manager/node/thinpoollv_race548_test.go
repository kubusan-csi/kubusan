// SPDX-License-Identifier: Apache-2.0

// Tests for the issue #548 provisioning race, reconstructed from the lab
// evidence (acm1, 2026-12-20): a late lvcreate pass for ThinPoolLv
// generation A landed AFTER the deletion flow had removed thin LV and
// pool, the provisioner recreated the CR (generation B, same name), and
// the deletion tail's lvremove-by-name then tore out the pool that the
// recreated CR's Available condition pointed at - the successor waited
// forever for an LV neither create path re-issued (lvs exit 5 "Failed to
// find logical volume" on every activation gate).
//
// The fix fences the two passes against the CR generation (UID):
//   - ensurePoolLvCreated contradicts the object against the API server
//     before lvcreate and only stamps Available on its own generation,
//   - every pool LV carries its creator's generation tag (adopted pools
//     get it stamped before Available), and
//   - removePoolLvIfUnused refuses to lvremove an LV whose tags prove a
//     newer generation owns it, and never strips a successor's finalizer.
//
// The LVM binary is the fakeexec PATH stub; the API is the
// controller-runtime fake client, mirroring
// thinpoollv_poolcreation_test.go.  Passes are driven as direct calls to
// the two fenced functions with the exact stale copies a lagging informer
// hands a reconcile, which makes the interleaving deterministic - the
// shape the external reassessment asked for ("deterministic reconciler
// test with controllable command completion").

package node

import (
	"context"
	"testing"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

const (
	raceGenA = "aaaaaaaa-0000-0000-0000-000000000001" // deleted generation
	raceGenB = "bbbbbbbb-0000-0000-0000-000000000002" // recreated generation
)

// racePool builds a ThinPoolLv carrying an explicit generation UID, so a
// test can hand the reconciler the stale copy a lagging cache holds
// while the live object has moved on.
func racePool(name, uid string) *v1alpha1.ThinPoolLv {
	pool := barePool(name)
	pool.UID = types.UID(uid)
	return pool
}

func poolReconciler(c client.Client) *ThinPoolLvNodeReconciler {
	return &ThinPoolLvNodeReconciler{Client: c, Scheme: config.Scheme, recorder: record.NewFakeRecorder(32)}
}

// lvmCallCount counts recorded invocations of an LVM verb.
func lvmCallCount(fake *fakeexec.Fake, verb string) int {
	var n int
	for _, args := range fake.Calls("lvm") {
		if lvmVerb(args) == verb {
			n++
		}
	}
	return n
}

func poolTags(gen string) string {
	return commands.ManagedTag + "," + commands.LvGenerationTag(gen)
}

// TestPoolLateCreateAbortedByDeletion pins the lab's 18:05:06 shape: a
// create pass enters ensurePoolLvCreated with a cached copy that
// contradicts neither deletion nor recreation, but the live object has
// already been deleted (terminating, or recreated CRs will be its own
// generation). The pass must abort WITHOUT issuing lvcreate - the
// deletion tail owns the storage, the successor owns its create.
func TestPoolLateCreateAbortedByDeletion(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "") // must never be reached

	t.Run("terminating", func(t *testing.T) {
		pool := racePool("late-term", raceGenA)
		controllerutil.AddFinalizer(pool, config.Finalizer)
		c := handoffClient(pool)

		// what the racing pass read from its cache BEFORE the delete
		stale := getHandoffPool(t, c, "late-term")

		if err := c.Delete(context.Background(), pool); err != nil {
			t.Fatalf("delete: %v", err)
		}

		if err := poolReconciler(c).ensurePoolLvCreated(context.Background(), stale); err != nil {
			t.Fatalf("a deleted CR must not error the late create: %v", err)
		}
		if n := lvmCallCount(fake, "lvcreate"); n != 0 {
			t.Errorf("late create re-created storage: %d lvcreate calls", n)
		}
		if apimeta.IsStatusConditionTrue(getHandoffPool(t, c, "late-term").Status.Conditions,
			v1alpha1.ThinPoolLvConditionAvailable) {
			t.Error("Available stamped on a terminating CR")
		}
	})

	t.Run("already-gone", func(t *testing.T) {
		pool := racePool("late-gone", raceGenA)
		c := handoffClient(pool)
		stale := getHandoffPool(t, c, "late-gone")

		if err := c.Delete(context.Background(), pool); err != nil {
			t.Fatalf("delete: %v", err)
		}

		if err := poolReconciler(c).ensurePoolLvCreated(context.Background(), stale); err != nil {
			t.Fatalf("a vanished CR must not error the late create: %v", err)
		}
		if n := lvmCallCount(fake, "lvcreate"); n != 0 {
			t.Errorf("create ran for a vanished CR: %d lvcreate calls", n)
		}
	})
}

// TestPoolLateCreateDoesNotStampRecreatedCR pins the stamping half of the
// wedge: when the recreation lands between the pre-create check and the
// Available write (the exact lab ordering - the pool was re-created by
// the late lvcreate itself), the pass may have touched storage but it
// must NOT stamp Available onto the successor CR. An inherited Available
// is what gated the successor's own ensurePoolLvCreated off while the
// deletion tail removed the pool the stamp pointed at.
func TestPoolLateCreateDoesNotStampRecreatedCR(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")

	base := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(racePool("late-stamp", raceGenA)).
		WithStatusSubresource(&v1alpha1.ThinPoolLv{}).
		Build()
	stale := getHandoffPool(t, base, "late-stamp")
	successor := racePool("late-stamp", raceGenB)

	// Generation A disappears and generation B appears in the window
	// between the pre-create contradiction check and the Available
	// stamping read.
	var gets int
	wrapped := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			gets++
			if gets == 1 {
				return c.Get(ctx, key, obj, opts...) // pre-check still sees generation A
			}
			if pool, ok := obj.(*v1alpha1.ThinPoolLv); ok {
				successor.DeepCopyInto(pool) // recreated
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	if err := poolReconciler(wrapped).ensurePoolLvCreated(context.Background(), stale); err != nil {
		t.Fatalf("late create pass: %v", err)
	}

	// The window allowed the lvcreate through (storage-side fencing is
	// the generation tag's job, checked by the tail tests)...
	if n := lvmCallCount(fake, "lvcreate"); n != 1 {
		t.Fatalf("expected the racy lvcreate itself, got %d calls", n)
	}
	// ...but the successor must not inherit Available from a create it
	// never performed.
	if apimeta.IsStatusConditionTrue(getHandoffPool(t, base, "late-stamp").Status.Conditions,
		v1alpha1.ThinPoolLvConditionAvailable) {
		t.Fatal("stale pass stamped Available on the object")
	}
}

// TestPoolDeleteTailKeepsSuccessorPool pins the "finalizer tail removed
// the just-recreated pool" half: the terminating generation's tail may
// only lvremove an LV its own generation tag still identifies. With the
// recreated pool LV carrying generation B's tag, no lvremove may leave,
// and the successor's finalizer must survive the stale tail.
func TestPoolDeleteTailKeepsSuccessorPool(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.AddSequence("lvm",
		// the tail's identity probe: the on-disk pool belongs to B
		fakeexec.Result{ExitCode: 0, Stdout: poolTags(raceGenB)},
	)

	live := racePool("tail-fight", raceGenB)
	controllerutil.AddFinalizer(live, config.Finalizer)
	apimeta.SetStatusCondition(&live.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ThinPoolLvConditionAvailable, Status: metav1.ConditionTrue, Reason: "Created",
	})
	c := handoffClient(live)

	// the lagging tail of generation A, already past the gates
	staleA := racePool("tail-fight", raceGenA)
	controllerutil.AddFinalizer(staleA, config.Finalizer)
	now := metav1.Now()
	staleA.DeletionTimestamp = &now

	if err := poolReconciler(c).removePoolLvIfUnused(context.Background(), staleA); err != nil {
		t.Fatalf("stale tail: %v", err)
	}
	if n := lvmCallCount(fake, "lvremove"); n != 0 {
		t.Errorf("stale tail removed the successor's pool: %d lvremove calls", n)
	}
	got := getHandoffPool(t, c, "tail-fight")
	if !controllerutil.ContainsFinalizer(got, config.Finalizer) {
		t.Error("stale tail stripped the successor's finalizer")
	}
	if !apimeta.IsStatusConditionTrue(got.Status.Conditions, v1alpha1.ThinPoolLvConditionAvailable) {
		t.Error("successor status clobbered")
	}
}

// TestPoolDeleteTailRemovesOwnAndLegacyPool guards the other direction:
// a pool LV tagged with the terminating CR's own generation - and a
// legacy LV carrying no generation tag at all - is still removed, so
// normal teardown does not start leaking pools.
func TestPoolDeleteTailRemovesOwnAndLegacyPool(t *testing.T) {
	pinLocalNode(t)

	cases := []struct {
		name string
		tags string
	}{
		{"own-generation", poolTags(raceGenA)},
		{"legacy-untagged", commands.ManagedTag},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := fakeexec.New(t)
			fake.AddSequence("lvm",
				fakeexec.Result{ExitCode: 0, Stdout: tc.tags}, // identity probe
				fakeexec.Result{ExitCode: 0, Stdout: ""},      // lvremove
			)

			pool := racePool("tail-own-"+tc.name, raceGenA)
			controllerutil.AddFinalizer(pool, config.Finalizer)
			apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
				Type: v1alpha1.ThinPoolLvConditionAvailable, Status: metav1.ConditionTrue, Reason: "Created",
			})
			c := handoffClient(pool)
			if err := c.Delete(context.Background(), pool); err != nil {
				t.Fatalf("delete: %v", err)
			}
			terminating := getHandoffPool(t, c, "tail-own-"+tc.name)

			if err := poolReconciler(c).removePoolLvIfUnused(context.Background(), terminating); err != nil {
				t.Fatalf("tail: %v", err)
			}
			if n := lvmCallCount(fake, "lvremove"); n != 1 {
				t.Errorf("%s pool must be removed, got %d lvremove calls", tc.name, n)
			}
			if !poolGone(t, c, "tail-own-"+tc.name) {
				t.Error("terminating CR stuck behind its finalizer")
			}
		})
	}
}

// TestPoolAdoptedPoolGetsGenerationTag pins the adoption half of the
// fencing: when this generation's lvcreate loses to an existing pool
// (another node, or the late create of the OLD generation that the lab
// observed), it must stamp its own generation tag onto the pool BEFORE
// Available claims it - otherwise the old generation's deletion tail
// would find no foreign tag and lvremove the pool out from under the
// successor.
func TestPoolAdoptedPoolGetsGenerationTag(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.AddSequence("lvm",
		// lvcreate loses to the pool the old generation re-created late
		fakeexec.Result{ExitCode: 5, Stdout: `  Logical volume "adopted" already exists in volume group "vg0"`},
		// ownership query (issue #307): a driver pool, tagged for A
		fakeexec.Result{ExitCode: 0, Stdout: poolTags(raceGenA)},
		// LvmLvAddTag: stamp generation B (idempotent lvchange --addtag)
		fakeexec.Result{ExitCode: 0, Stdout: ""},
	)

	c := handoffClient(racePool("adopted", raceGenB))
	if err := poolReconciler(c).ensurePoolLvCreated(context.Background(),
		getHandoffPool(t, c, "adopted")); err != nil {
		t.Fatalf("adopting a pool: %v", err)
	}

	var tagged bool
	for _, args := range fake.Calls("lvm") {
		if lvmVerb(args) == "lvchange" && containsArgPair(args, "--addtag", commands.LvGenerationTag(raceGenB)) {
			tagged = true
		}
	}
	if !tagged {
		t.Error("adopted pool was not stamped with this generation's tag")
	}
	if !apimeta.IsStatusConditionTrue(getHandoffPool(t, c, "adopted").Status.Conditions,
		v1alpha1.ThinPoolLvConditionAvailable) {
		t.Error("adopted pool not Available")
	}
}

// TestPoolLateRetryDoesNotWedgeRecreatedPool replays the lab timeline of
// issue #548 end to end:
//
//	18:05:05  the deletion flow's tail removes the pool (generation A,
//	          its own tag -> removal proceeds) and releases the CR;
//	18:05:06  the late lvcreate retry of generation A arrives -> must be
//	          suppressed, no pool comes back;
//	          the provisioner recreates the CR (generation B); its own
//	          create brings the pool up, tagged for B, and stamps
//	          Available on its own generation only;
//	          a second lagging copy of generation A's deletion tail
//	          arrives -> the identity probe answers "generation B owns
//	          this LV", so no lvremove leaves and the successor's
//	          finalizer stands.
//
// The successor CR ends Ready (Available + finalizer intact) with
// exactly one pool create and one pool remove on record - no wedge, no
// orphan, no operator cleanup.
func TestPoolLateRetryDoesNotWedgeRecreatedPool(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 0, Stdout: poolTags(raceGenA)}, // 18:05:05 probe: ours
		fakeexec.Result{ExitCode: 0, Stdout: ""},                 // 18:05:05 lvremove
		fakeexec.Result{ExitCode: 0, Stdout: ""},                 // generation B lvcreate
		fakeexec.Result{ExitCode: 0, Stdout: poolTags(raceGenB)}, // lagging tail's probe: B's
	)

	poolA := racePool("race548", raceGenA)
	controllerutil.AddFinalizer(poolA, config.Finalizer)
	apimeta.SetStatusCondition(&poolA.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ThinPoolLvConditionAvailable, Status: metav1.ConditionTrue, Reason: "Created",
	})
	c := handoffClient(poolA)
	staleCacheA := getHandoffPool(t, c, "race548") // what the lagging create pass holds

	// 18:05:05 - deletion: terminating copy, then the tail.
	if err := c.Delete(context.Background(), getHandoffPool(t, c, "race548")); err != nil {
		t.Fatalf("delete: %v", err)
	}
	terminatingA := getHandoffPool(t, c, "race548")
	r := poolReconciler(c)
	if err := r.removePoolLvIfUnused(context.Background(), terminatingA); err != nil {
		t.Fatalf("deletion tail: %v", err)
	}
	if !poolGone(t, c, "race548") {
		t.Fatal("generation A did not complete its deletion")
	}
	if n := lvmCallCount(fake, "lvremove"); n != 1 {
		t.Fatalf("deletion should have removed the pool exactly once, got %d", n)
	}

	// 18:05:06 - the late lvcreate retry of generation A.
	if err := r.ensurePoolLvCreated(context.Background(), staleCacheA); err != nil {
		t.Fatalf("late create retry: %v", err)
	}
	if n := lvmCallCount(fake, "lvcreate"); n != 0 {
		t.Fatalf("late retry re-created the deleted pool: %d lvcreate calls", n)
	}

	// The provisioner recreates the CR; its own create pass runs.
	b := racePool("race548", raceGenB)
	if err := c.Create(context.Background(), b); err != nil {
		t.Fatalf("recreate: %v", err)
	}
	liveB := getHandoffPool(t, c, "race548")
	if err := r.ensurePoolLvCreated(context.Background(), liveB); err != nil {
		t.Fatalf("successor create: %v", err)
	}

	// A second, lagging copy of generation A's tail lands on B's pool.
	if err := r.removePoolLvIfUnused(context.Background(), terminatingA); err != nil {
		t.Fatalf("lagging stale tail: %v", err)
	}

	if n := lvmCallCount(fake, "lvremove"); n != 1 {
		t.Errorf("successor's pool was removed (%d lvremove calls total)", n)
	}
	if n := lvmCallCount(fake, "lvcreate"); n != 1 {
		t.Errorf("expected exactly the successor's lvcreate, got %d", n)
	}
	got := getHandoffPool(t, c, "race548")
	if got.UID != liveB.UID {
		t.Fatalf("successor CR replaced: UID %s", got.UID)
	}
	if !apimeta.IsStatusConditionTrue(got.Status.Conditions, v1alpha1.ThinPoolLvConditionAvailable) {
		t.Error("successor not Available - the #548 wedge persists")
	}
	if !controllerutil.ContainsFinalizer(got, config.Finalizer) {
		t.Error("successor's finalizer was stripped by the stale tail")
	}
	// The successor's lvcreate must carry its own generation tag: that
	// tag is what turned the lagging tail above into a no-op.
	var creationTagged bool
	for _, args := range fake.Calls("lvm") {
		if lvmVerb(args) == "lvcreate" && containsArgPair(args, "--addtag", commands.LvGenerationTag(raceGenB)) {
			creationTagged = true
		}
	}
	if !creationTagged {
		t.Error("successor lvcreate lacked its generation tag")
	}
}
