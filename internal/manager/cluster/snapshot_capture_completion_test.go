// SPDX-License-Identifier: Apache-2.0

package cluster_test

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/manager/cluster"
	"kubusan.io/kubusan/internal/manager/common/util"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// Issue #310 at full reconcile level: SnapshotBlob only reports success
// once the executing node has landed the capture, and that moment lives
// outside the pass' window check.  The completion is re-verified against
// the freeze request before any Available announcement - and the
// restarted controller must re-enter the machine without ever
// double-publishing (the issue #97 "every CSI retry re-runs
// reconcileQuiesce" backbone).

// recheckReader plays the API server's view at the instant of the
// post-capture recheck: the reconciler's VSReader reads the source
// Volume through it, and the mutation is exactly what a concurrent pass
// (or a passing deadline) can have done to the request in the meantime.
type recheckReader struct {
	client.Reader
	mutate func(*v1alpha1.Volume)
}

func (r *recheckReader) Get(ctx context.Context, key client.ObjectKey,
	obj client.Object, opts ...client.GetOption,
) error {
	if err := r.Reader.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if v, ok := obj.(*v1alpha1.Volume); ok && r.mutate != nil {
		r.mutate(v)
	}
	return nil
}

// The race: the window was open when the capture was ordered, the node
// lands it, and by the instant the completion is observed the request
// is gone (here: a foreign pass cleared the expired window mid-capture,
// exactly the assessment's named race).  The completion is then
// WITHDRAWN - no Available, a KubusanFreezeTimeout event, and the pool
// spec ordered back out - instead of being announced as frozen.
func TestCaptureCompletingAfterItsWindowIsWithdrawn(t *testing.T) {
	// The landed LV answers present to the withdrawal's storage check:
	// the node still has to remove it, which the teardown below plays.
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "104857600")

	provisionVolume(t, newFsThinVolume("vol-q31"))
	attachVolume(t, "vol-q31", quiesceNodeA)
	mustCreate(t, newQuiesceSnapshot("snap-q311", "vol-q31"))

	rec := record.NewFakeRecorder(32)
	reader := &recheckReader{Reader: apiClient}
	r := quiesceReconciler(rec)
	r.VSReader = reader

	if err := reconcileWith(t, r, getSnapshot(t, "snap-q311")); err != nil {
		t.Fatalf("install reconcile: %v", err)
	}
	confirmFreeze(t, "vol-q31", quiesceNodeA, &metav1.Time{Time: time.Now()}, "")
	if err := reconcileWith(t, r, getSnapshot(t, "snap-q311")); err != nil {
		t.Fatalf("capture-ordering reconcile: %v", err)
	}
	// The node lands the capture - the next SnapshotBlob returns nil.
	writeThinPoolLvStatus(t, "vol-q31",
		thinLvStatus("thin-vol-q31", 100*mib, v1alpha1.ThinLvStatusStateNameInactive),
		thinLvStatus("thin-snap-q311", 100*mib, v1alpha1.ThinLvStatusStateNameInactive))
	drainEvents(t, rec)

	// The instant the completion is observed, the window no longer
	// exists on the source volume.
	reader.mutate = func(v *v1alpha1.Volume) { v.Status.Freeze = nil }

	err := reconcileWith(t, r, getSnapshot(t, "snap-q311"))
	if err == nil {
		t.Fatal("a completion outside its window must fail the create")
	}
	if _, pending := err.(*util.WatchPending); pending {
		t.Fatalf("the abort must be a plain error, got WatchPending: %v", err)
	}
	if metaAvailable(t, "snap-q311") {
		t.Fatal("a withdrawn capture must never be Available")
	}
	events := drainEvents(t, rec)
	expectEvent(t, events, "KubusanFreezeTimeout")
	expectNoEvent(t, events, "KubusanFrozen")
	expectNoEvent(t, events, "KubusanThawed")
	pool := getThinPoolLv(t, "vol-q31")
	if lv := pool.Spec.FindThinLv("thin-snap-q311"); lv == nil ||
		lv.State.Name != v1alpha1.ThinLvSpecStateNameRemoved {
		t.Errorf("the late capture must be ordered out of the pool: %+v", pool.Spec.ThinLvs)
	}

	// The withdrawal drains: the node removes the LV, the retry finishes
	// the teardown before any new window, and the CR's own teardown
	// leaves a clean volume behind.
	writeThinPoolLvStatus(t, "vol-q31",
		thinLvStatus("thin-vol-q31", 100*mib, v1alpha1.ThinLvStatusStateNameInactive))
	volume := getVolume(t, "vol-q31")
	volume.Status.Freeze = nil // played: the aborting pass owns the clear
	if err := apiClient.Status().Update(context.Background(), volume); err != nil {
		t.Fatal(err)
	}
	cluster.ResetQuiesceBackoff("vol-q31")
	if err := reconcileWith(t, r, getSnapshot(t, "snap-q311")); err != nil {
		t.Fatalf("drain reconcile: %v", err)
	}
	if pool = getThinPoolLv(t, "vol-q31"); pool.Spec.FindThinLv("thin-snap-q311") != nil {
		t.Error("the pending withdrawal must finish once the node reports the LV gone")
	}
	if err := apiClient.Delete(context.Background(), getSnapshot(t, "snap-q311")); err != nil {
		t.Fatal(err)
	}
	if err := reconcileWith(t, r, getSnapshot(t, "snap-q311")); err != nil {
		t.Fatalf("teardown reconcile: %v", err)
	}
	if volume = getVolume(t, "vol-q31"); volume.Status.Freeze != nil {
		t.Errorf("the departed snapshot must not leave a request behind: %+v", volume.Status.Freeze)
	}
	cluster.ResetQuiesceBackoff("vol-q31")
}

// Controller restart mid-capture (issue #310's test demand): the first
// life installs the window, gets it confirmed and orders the capture;
// then it dies.  The new life must re-enter through reconcileQuiesce -
// neither re-freezing nor publishing anything the old life did not -
// and the eventual completion must publish exactly once, even across
// further retries.
func TestQuiesceControllerRestartMidCapture(t *testing.T) {
	provisionVolume(t, newFsThinVolume("vol-qrs"))
	attachVolume(t, "vol-qrs", quiesceNodeA)
	mustCreate(t, newQuiesceSnapshot("snap-qrs1", "vol-qrs"))

	// Life 1: install, confirm, order the capture - then the controller
	// dies with the LV unrealized.
	rec1 := record.NewFakeRecorder(32)
	r1 := quiesceReconciler(rec1)
	if err := reconcileWith(t, r1, getSnapshot(t, "snap-qrs1")); err != nil {
		t.Fatalf("install reconcile: %v", err)
	}
	confirmFreeze(t, "vol-qrs", quiesceNodeA, &metav1.Time{Time: time.Now()}, "")
	if err := reconcileWith(t, r1, getSnapshot(t, "snap-qrs1")); err != nil {
		t.Fatalf("capture-ordering reconcile: %v", err)
	}
	drainEvents(t, rec1)

	// Life 2: every CSI retry re-runs reconcileQuiesce first.  The
	// restarted controller finds the same live, confirmed window, waits
	// for the unrealized capture, and touches nothing: no re-freeze, no
	// abort, no Available.
	rec2 := record.NewFakeRecorder(32)
	r2 := quiesceReconciler(rec2)
	if err := reconcileWith(t, r2, getSnapshot(t, "snap-qrs1")); err != nil {
		t.Fatalf("restarted waiting reconcile: %v", err)
	}
	events := drainEvents(t, rec2)
	expectNoEvent(t, events, "KubusanFreezeRequested")
	expectNoEvent(t, events, "KubusanFreezeTimeout")
	if volume := getVolume(t, "vol-qrs"); volume.Status.Freeze == nil ||
		volume.Status.Freeze.RequestedBy != "snap-qrs1" {
		t.Errorf("the live window must survive the restart: %+v", volume.Status.Freeze)
	}
	if metaAvailable(t, "snap-qrs1") {
		t.Fatal("nothing may be Available before the capture lands")
	}

	// The node lands the capture inside the window: the restarted life
	// completes the create and releases the freeze.
	writeThinPoolLvStatus(t, "vol-qrs",
		thinLvStatus("thin-vol-qrs", 100*mib, v1alpha1.ThinLvStatusStateNameInactive),
		thinLvStatus("thin-snap-qrs1", 100*mib, v1alpha1.ThinLvStatusStateNameInactive))
	if err := reconcileWith(t, r2, getSnapshot(t, "snap-qrs1")); err != nil {
		t.Fatalf("completion reconcile: %v", err)
	}
	if !metaAvailable(t, "snap-qrs1") {
		t.Fatal("the restarted controller did not complete the snapshot")
	}
	if volume := getVolume(t, "vol-qrs"); volume.Status.Freeze != nil {
		t.Errorf("the freeze must be released after the capture: %+v", volume.Status.Freeze)
	}
	events = drainEvents(t, rec2)
	expectEvent(t, events, "KubusanFrozen")
	expectEvent(t, events, "KubusanThawed")
	expectNoEvent(t, events, "KubusanFreezeTimeout")

	// Further retries against the Available snapshot publish nothing
	// new: the completion is single-shot even across the restart.
	if err := reconcileWith(t, r2, getSnapshot(t, "snap-qrs1")); err != nil {
		t.Fatalf("post-Available reconcile: %v", err)
	}
	events = drainEvents(t, rec2)
	expectNoEvent(t, events, "KubusanFrozen")
	expectNoEvent(t, events, "KubusanThawed")
	expectNoEvent(t, events, "KubusanFreezeRequested")
	cluster.ResetQuiesceBackoff("vol-qrs")
}
