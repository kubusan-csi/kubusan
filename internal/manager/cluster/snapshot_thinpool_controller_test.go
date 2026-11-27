// SPDX-License-Identifier: Apache-2.0

package cluster_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/cluster"
	"kubusan.io/kubusan/internal/manager/common/util"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// Reconciler tests for the other two cluster controllers. The
// SnapshotReconciler works on pure CRD logic (thin snapshots are spec
// entries that the node manager realizes); the ThinPoolLvReconciler
// talks LVM directly, so the fakeexec PATH stubs stand in for it.

func reconcileWith(t *testing.T, r interface {
	Reconcile(context.Context, ctrl.Request) (ctrl.Result, error)
}, kind client.Object) error {
	t.Helper()
	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: kind.GetName(), Namespace: config.Namespace},
	})
	return err
}

func newSnapshot(name, sourceVolume string) *v1alpha1.Snapshot {
	return &v1alpha1.Snapshot{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec: v1alpha1.SnapshotSpec{
			VgName:       testVg,
			SourceVolume: sourceVolume,
		},
	}
}

func getSnapshot(t *testing.T, name string) *v1alpha1.Snapshot {
	t.Helper()
	snapshot := &v1alpha1.Snapshot{}
	if err := apiClient.Get(context.Background(),
		types.NamespacedName{Name: name, Namespace: config.Namespace}, snapshot); err != nil {
		t.Fatalf("get Snapshot %s: %v", name, err)
	}
	return snapshot
}

func snapshotReconciler() *cluster.SnapshotReconciler {
	return &cluster.SnapshotReconciler{Client: apiClient, Scheme: config.Scheme}
}

func TestSnapshotBecomesAvailable(t *testing.T) {
	provision(t, "vol-snap")
	mustCreate(t, newSnapshot("snap-snap1", "vol-snap"))
	r := snapshotReconciler()

	if err := reconcileWith(t, r, getSnapshot(t, "snap-snap1")); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}

	// The temporary snapshot LV is requested in the source volume's pool.
	pool := getThinPoolLv(t, "vol-snap")
	snapLv := pool.Spec.FindThinLv("thin-snap-snap1")
	if snapLv == nil {
		t.Fatalf("snapshot thin LV missing from pool spec: %+v", pool.Spec.ThinLvs)
	}
	if snapLv.Contents.ContentsType != v1alpha1.ThinLvContentsTypeSnapshot ||
		snapLv.Contents.Snapshot == nil ||
		snapLv.Contents.Snapshot.SourceThinLvName != "thin-vol-snap" {
		t.Errorf("snapshot contents = %+v, want Snapshot of thin-vol-snap", snapLv.Contents)
	}
	if !snapLv.ReadOnly {
		t.Error("snapshot thin LV must be requested read-only")
	}

	snapshot := getSnapshot(t, "snap-snap1")
	if !controllerutil.ContainsFinalizer(snapshot, config.Finalizer) {
		t.Error("Snapshot finalizer missing")
	}
	if meta.FindStatusCondition(snapshot.Status.Conditions, v1alpha1.SnapshotConditionAvailable) != nil {
		t.Error("Available must not be set before the node reports the LV")
	}

	// Node realizes the snapshot LV in the pool status.
	writeThinPoolLvStatus(t, "vol-snap",
		thinLvStatus("thin-vol-snap", 100*mib, v1alpha1.ThinLvStatusStateNameInactive),
		thinLvStatus("thin-snap-snap1", 100*mib, v1alpha1.ThinLvStatusStateNameInactive))
	if err := reconcileWith(t, r, getSnapshot(t, "snap-snap1")); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}

	snapshot = getSnapshot(t, "snap-snap1")
	if !meta.IsStatusConditionTrue(snapshot.Status.Conditions, v1alpha1.SnapshotConditionAvailable) {
		t.Errorf("Snapshot not Available: %+v", snapshot.Status.Conditions)
	}
	if snapshot.Status.SizeBytes != 100*mib {
		t.Errorf("status.sizeBytes = %d, want 100 MiB (thin LV status size)", snapshot.Status.SizeBytes)
	}
}

func TestSnapshotWaitsForSourceVolume(t *testing.T) {
	// Source exists but is not Available yet: silent wait.
	mustCreate(t, newThinVolume("vol-slow"))
	if err := reconcile(t, "vol-slow"); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, newSnapshot("snap-slow1", "vol-slow"))

	if err := reconcileWith(t, snapshotReconciler(), getSnapshot(t, "snap-slow1")); err != nil {
		t.Errorf("reconcile = %v, want WatchPending swallowed as nil", err)
	}
	snapshot := getSnapshot(t, "snap-slow1")
	if meta.FindStatusCondition(snapshot.Status.Conditions, v1alpha1.SnapshotConditionAvailable) != nil {
		t.Error("Available set although source volume is not available")
	}
}

func TestSnapshotMissingSource(t *testing.T) {
	// Issue #93: a Snapshot whose source Volume is gone can never become
	// available; instead of retrying the create forever (which stranded the
	// CR and pinned the source's storage on the live cluster), the reclaim
	// deletes the CR: the finalizer makes this a delete request, resolved by
	// the deletion flow below.
	mustCreate(t, newSnapshot("snap-orphan", "vol-nowhere"))

	if err := reconcileWith(t, snapshotReconciler(), getSnapshot(t, "snap-orphan")); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	orphan := getSnapshot(t, "snap-orphan")
	if orphan.DeletionTimestamp == nil {
		t.Fatal("orphaned Snapshot CR (source never existed) was not reclaimed")
	}
	// Second reconcile runs the deletion flow; no ThinPoolLv exists, so the
	// finalizer is released and the CR is gone.
	if err := reconcileWith(t, snapshotReconciler(), orphan); err != nil {
		t.Fatalf("deletion reconcile: %v", err)
	}
	err := apiClient.Get(context.Background(),
		types.NamespacedName{Name: "snap-orphan", Namespace: config.Namespace}, &v1alpha1.Snapshot{})
	if !errors.IsNotFound(err) {
		t.Errorf("orphaned Snapshot still exists (err=%v)", err)
	}
}

// TestSnapshotOrphanWedgeSelfHeals is the envtest repro of issue #93: a
// Snapshot CR is mid-creation (its thin LV already requested in the source
// pool, node not done, CR not Available) when the source Volume CR is
// deleted. The Volume then waits in its deletion for its blob, and before
// the fix the Snapshot create failed with "source not found" forever:
// neither CR could ever complete, and the Released PV behind it leaked.
// The bound keeps the two CRs alive until their finalizers are released,
// exactly like the live wedge kept the origin's ThinPoolLv.
func TestSnapshotOrphanWedgeSelfHeals(t *testing.T) {
	// Answer the LV reality check with "present": the node must drive the
	// teardown, AUTO-REPAIR must not fire.
	fakeWedge := fakeexec.New(t)
	fakeWedge.Add("lvm", 0, "104857600")

	provision(t, "vol-wedge")
	mustCreate(t, newSnapshot("snap-wedge", "vol-wedge"))
	snapR := snapshotReconciler()

	// Snapshot is mid-creation: LV requested in the pool, node has not
	// confirmed it, so the Snapshot is not Available.
	if err := reconcileWith(t, snapR, getSnapshot(t, "snap-wedge")); err != nil {
		t.Fatalf("snapshot create reconcile: %v", err)
	}
	pool := getThinPoolLv(t, "vol-wedge")
	if pool.Spec.FindThinLv("thin-snap-wedge") == nil {
		t.Fatal("snapshot LV not requested in pool spec")
	}

	// The consumer disappears with the snapshot still unbound: delete the
	// source Volume. Its finalizer keeps it (and its pool) Terminating.
	if err := apiClient.Delete(context.Background(), getVolume(t, "vol-wedge")); err != nil {
		t.Fatal(err)
	}
	volume := getVolume(t, "vol-wedge")
	if volume.DeletionTimestamp == nil {
		t.Fatal("source Volume deletion did not park on the finalizer")
	}

	// Reconciling the Volume now parks on "waiting for blob removal"
	// (WatchPending surfaces as an error during deletion, retried with
	// backoff) because the snapshot LV still lives in the pool.
	if err := reconcile(t, "vol-wedge"); err == nil {
		t.Fatal("Volume deletion should not complete while the snapshot LV is still requested")
	}

	// The wedge used to be closed only by manually deleting the orphan.
	// Since the fix the Snapshot reconcile reclaims it within one bounded
	// pass, and its own deletion flow releases the snapshot LV from the pool.
	// The node is played on every pass: once the LV is Removed in the spec
	// it disappears from the status.
	deadline := time.Now().Add(30 * time.Second)
	for {
		snapshot := &v1alpha1.Snapshot{}
		err := apiClient.Get(context.Background(),
			types.NamespacedName{Name: "snap-wedge", Namespace: config.Namespace}, snapshot)
		if errors.IsNotFound(err) {
			break // reclaimed and fully released
		}
		if err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("orphaned Snapshot CR not reclaimed within bounded time")
		}
		writeThinPoolLvStatus(t, "vol-wedge",
			thinLvStatus("thin-vol-wedge", 100*mib, v1alpha1.ThinLvStatusStateNameInactive))
		if err := reconcileWith(t, snapR, snapshot); err != nil {
			if _, ok := err.(*util.WatchPending); !ok {
				t.Fatalf("orphan reclaim reconcile: %v", err)
			}
		}
	}

	// With the snapshot released, the node finishes the origin LV and the
	// Volume deletion completes: the cascade self-heals. The node's job on
	// every pass: origin entries that the spec marked Removed are dropped
	// from the status.
	deadline = time.Now().Add(30 * time.Second)
	for {
		writeThinPoolLvStatus(t, "vol-wedge")
		err := reconcile(t, "vol-wedge")
		volume := &v1alpha1.Volume{}
		getErr := apiClient.Get(context.Background(),
			types.NamespacedName{Name: "vol-wedge", Namespace: config.Namespace}, volume)
		if errors.IsNotFound(getErr) {
			break // volume deletion finally completed
		}
		if getErr != nil {
			t.Fatal(getErr)
		}
		if time.Now().After(deadline) {
			t.Fatal("Volume deletion still wedged after the orphan was reclaimed")
		}
		if err != nil {
			// WatchPending (waiting for the cascade to drain) and the
			// transient 409 (RemoveBlob marks the now-empty pool for
			// deletion, racing its own final update — production absorbs
			// this in the backoff-retry) are both fine; keep going.
			if _, ok := err.(*util.WatchPending); !ok && !errors.IsConflict(err) {
				t.Fatalf("volume deletion reconcile: %v", err)
			}
		}
	}
}

// TestSnapshotStrandedRestoreKept proves the one guard on the reclaim: a
// restore volume that has not finished its data population still reads the
// snapshot LV, so the stranded Snapshot must survive until that volume is
// done with it.
func TestSnapshotStrandedRestoreKept(t *testing.T) {
	provision(t, "vol-rg")
	mustCreate(t, newSnapshot("snap-rg", "vol-rg"))
	snapR := snapshotReconciler()
	// One reconcile: the snapshot LV is requested in the pool and the node
	// realizes it, but the Snapshot CR itself is never reconciled to
	// Available (the incident's 403-between-lvcreate-and-status window).
	if err := reconcileWith(t, snapR, getSnapshot(t, "snap-rg")); err != nil {
		t.Fatal(err)
	}
	writeThinPoolLvStatus(t, "vol-rg",
		thinLvStatus("thin-vol-rg", 100*mib, v1alpha1.ThinLvStatusStateNameInactive),
		thinLvStatus("thin-snap-rg", 100*mib, v1alpha1.ThinLvStatusStateNameInactive))

	// A restore volume sourced from the snapshot, not done populating.
	restoring := newThinVolume("vol-restoring")
	restoring.Spec.Contents = v1alpha1.VolumeContents{
		ContentsType: v1alpha1.VolumeContentsTypeCloneSnapshot,
		CloneSnapshot: &v1alpha1.VolumeContentsCloneSnapshot{
			SourceSnapshot: "snap-rg",
		},
	}
	mustCreate(t, restoring)

	// Source vanishes while the restore is still reading the snapshot LV.
	if err := apiClient.Delete(context.Background(), getVolume(t, "vol-rg")); err != nil {
		t.Fatal(err)
	}

	if err := reconcileWith(t, snapR, getSnapshot(t, "snap-rg")); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if snapshot := getSnapshot(t, "snap-rg"); snapshot.DeletionTimestamp != nil {
		t.Error("Snapshot reclaimed while a restore volume was still populating from it")
	}

	// Restore finished: the reclaim may proceed.
	restoring = getVolume(t, "vol-restoring")
	meta.SetStatusCondition(&restoring.Status.Conditions, metav1.Condition{
		Type: v1alpha1.VolumeConditionDataSourceCompleted, Status: metav1.ConditionTrue,
		Reason: "Completed", Message: "test",
	})
	if err := apiClient.Status().Update(context.Background(), restoring); err != nil {
		t.Fatal(err)
	}
	if err := reconcileWith(t, snapR, getSnapshot(t, "snap-rg")); err != nil {
		t.Fatalf("reconcile after restore completed: %v", err)
	}
	if snapshot := getSnapshot(t, "snap-rg"); snapshot.DeletionTimestamp == nil {
		t.Error("Snapshot not reclaimed after the restore volume completed")
	}
}

func TestSnapshotDeletion(t *testing.T) {
	// Snapshot removal also verifies LVM reality (NF-13): answer with
	// the LV present so the state machine keeps waiting for the node.
	fakeSnap := fakeexec.New(t)
	fakeSnap.Add("lvm", 0, "104857600")

	provision(t, "vol-snapdel")
	mustCreate(t, newSnapshot("snap-del1", "vol-snapdel"))
	r := snapshotReconciler()
	if err := reconcileWith(t, r, getSnapshot(t, "snap-del1")); err != nil {
		t.Fatal(err)
	}
	writeThinPoolLvStatus(t, "vol-snapdel",
		thinLvStatus("thin-vol-snapdel", 100*mib, v1alpha1.ThinLvStatusStateNameInactive),
		thinLvStatus("thin-snap-del1", 100*mib, v1alpha1.ThinLvStatusStateNameInactive))
	if err := reconcileWith(t, r, getSnapshot(t, "snap-del1")); err != nil {
		t.Fatal(err)
	}

	snapshot := getSnapshot(t, "snap-del1")
	if err := apiClient.Delete(context.Background(), snapshot); err != nil {
		t.Fatal(err)
	}

	// Step 1: removal requested in the source pool; WatchPending is
	// NOT swallowed during deletion.
	err := reconcileWith(t, r, getSnapshot(t, "snap-del1"))
	if _, ok := err.(*util.WatchPending); !ok {
		t.Fatalf("reconcile err = %v, want *util.WatchPending", err)
	}
	pool := getThinPoolLv(t, "vol-snapdel")
	lv := pool.Spec.FindThinLv("thin-snap-del1")
	if lv == nil || lv.State.Name != v1alpha1.ThinLvSpecStateNameRemoved {
		t.Fatalf("pool spec = %+v, want thin-snap-del1 Removed", pool.Spec.ThinLvs)
	}

	// Step 2: node reports Removed; controller forgets the LV.
	writeThinPoolLvStatus(t, "vol-snapdel",
		thinLvStatus("thin-vol-snapdel", 100*mib, v1alpha1.ThinLvStatusStateNameInactive),
		thinLvStatus("thin-snap-del1", 100*mib, v1alpha1.ThinLvStatusStateNameRemoved))
	err = reconcileWith(t, r, getSnapshot(t, "snap-del1"))
	if _, ok := err.(*util.WatchPending); !ok {
		t.Fatalf("reconcile err = %v, want second *util.WatchPending for status cleanup", err)
	}

	// Step 3: node drops the status entry; snapshot is released and the
	// still-in-use pool survives.
	writeThinPoolLvStatus(t, "vol-snapdel",
		thinLvStatus("thin-vol-snapdel", 100*mib, v1alpha1.ThinLvStatusStateNameInactive))
	if err := reconcileWith(t, r, getSnapshot(t, "snap-del1")); err != nil {
		t.Fatalf("final reconcile: %v", err)
	}
	err = apiClient.Get(context.Background(),
		types.NamespacedName{Name: "snap-del1", Namespace: config.Namespace}, &v1alpha1.Snapshot{})
	if !errors.IsNotFound(err) {
		t.Errorf("Snapshot still exists (err=%v)", err)
	}
	if pool = getThinPoolLv(t, "vol-snapdel"); pool.DeletionTimestamp != nil {
		t.Error("pool of a live source volume must not be marked for deletion")
	}
}

// --- ThinPoolLvReconciler (LVM via fakeexec) --------------------------

func TestThinPoolLvReconcilerCreatesPool(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")

	pool := &v1alpha1.ThinPoolLv{
		ObjectMeta: metav1.ObjectMeta{Name: "pool1", Namespace: config.Namespace},
		Spec:       v1alpha1.ThinPoolLvSpec{VgName: testVg, SizeBytes: 1024 * mib},
	}
	mustCreate(t, pool)
	r := &cluster.ThinPoolLvReconciler{Client: apiClient, Scheme: config.Scheme}

	if err := reconcileWith(t, r, pool); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	calls := fake.Calls("lvm")
	if len(calls) != 1 {
		t.Fatalf("lvm calls = %d, want exactly 1 lvcreate: %v", len(calls), calls)
	}
	joined := strings.Join(calls[0], " ")
	for _, want := range []string{"lvcreate", "--type thin-pool", "--name pool1", "--size 1073741824b"} {
		if !strings.Contains(joined, want) {
			t.Errorf("lvm invocation %q missing %q", joined, want)
		}
	}

	got := getThinPoolLv(t, "pool1")
	if !meta.IsStatusConditionTrue(got.Status.Conditions, v1alpha1.ThinPoolLvConditionAvailable) {
		t.Errorf("pool not Available: %+v", got.Status.Conditions)
	}
	if !controllerutil.ContainsFinalizer(got, config.Finalizer) {
		t.Error("ThinPoolLv finalizer missing")
	}

	// Second reconcile must not repeat the LVM work.
	if err := reconcileWith(t, r, got); err != nil {
		t.Fatal(err)
	}
	if calls := fake.Calls("lvm"); len(calls) != 1 {
		t.Errorf("lvm re-invoked while Available: %v", calls)
	}
}

func TestThinPoolLvReconcilerWaitsBeforeRemovingPool(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")

	pool := &v1alpha1.ThinPoolLv{
		ObjectMeta: metav1.ObjectMeta{Name: "pool2", Namespace: config.Namespace},
		Spec:       v1alpha1.ThinPoolLvSpec{VgName: testVg, SizeBytes: 1024 * mib},
	}
	mustCreate(t, pool)
	r := &cluster.ThinPoolLvReconciler{Client: apiClient, Scheme: config.Scheme}
	if err := reconcileWith(t, r, pool); err != nil {
		t.Fatal(err)
	}

	// While the node reports the pool Active, deletion must wait.
	pool = getThinPoolLv(t, "pool2")
	meta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ThinPoolLvConditionActive, Status: metav1.ConditionTrue, Reason: "Test",
	})
	if err := apiClient.Status().Update(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	if err := apiClient.Delete(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	if err := reconcileWith(t, r, getThinPoolLv(t, "pool2")); err != nil {
		t.Fatal(err)
	}
	if !controllerutil.ContainsFinalizer(getThinPoolLv(t, "pool2"), config.Finalizer) {
		t.Fatal("pool finalizer removed while still Active")
	}

	// Active, but thin LVs lingering in status: still wait.
	pool = getThinPoolLv(t, "pool2")
	meta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ThinPoolLvConditionActive, Status: metav1.ConditionFalse, Reason: "Test",
	})
	pool.Status.ThinLvs = []v1alpha1.ThinLvStatus{
		thinLvStatus("thin-x", mib, v1alpha1.ThinLvStatusStateNameInactive),
	}
	if err := apiClient.Status().Update(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	if err := reconcileWith(t, r, getThinPoolLv(t, "pool2")); err != nil {
		t.Fatal(err)
	}
	if !controllerutil.ContainsFinalizer(getThinPoolLv(t, "pool2"), config.Finalizer) {
		t.Fatal("pool finalizer removed while ThinLvs remain in status")
	}

	// Inactive and empty: lvremove and release.
	pool = getThinPoolLv(t, "pool2")
	pool.Status.ThinLvs = nil
	if err := apiClient.Status().Update(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	if err := reconcileWith(t, r, getThinPoolLv(t, "pool2")); err != nil {
		t.Fatalf("final reconcile: %v", err)
	}

	var removed bool
	for _, args := range fake.Calls("lvm") {
		if slices.Contains(args, "lvremove") {
			removed = true
		}
	}
	if !removed {
		t.Error("lvremove not invoked once pool is empty and inactive")
	}
	err := apiClient.Get(context.Background(),
		types.NamespacedName{Name: "pool2", Namespace: config.Namespace}, &v1alpha1.ThinPoolLv{})
	if !errors.IsNotFound(err) {
		t.Errorf("pool still present after removal flow (err=%v)", err)
	}
}
