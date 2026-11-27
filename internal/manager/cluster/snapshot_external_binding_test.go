// SPDX-License-Identifier: Apache-2.0

package cluster_test

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/cluster"
	"kubusan.io/kubusan/internal/manager/common/util"
)

var (
	vsGVKForTest = schema.GroupVersionKind{
		Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshot",
	}
	vscGVKForTest = schema.GroupVersionKind{
		Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotContent",
	}
)

// Issue #92 (second half): the external-snapshotter abandons a create that
// never returned a handle (CSI CreateSnapshot hit its deadline), and
// deleting the VolumeSnapshot then never triggers DeleteSnapshot - the
// internal Snapshot CR would be orphaned forever, pinning the source
// volume's thin pool. The reconciler must reclaim such never-Available CRs
// once the external object behind spec.binding is gone, and must keep
// everything it cannot prove abandoned.

// newExternalSnapshot creates a minimal VolumeSnapshot or
// VolumeSnapshotContent (test fixture CRDs, see internal/testutil/crds).
func newExternalSnapshot(t *testing.T, kind, namespace, name string) {
	t.Helper()
	obj := &unstructured.Unstructured{}
	switch kind {
	case "VolumeSnapshot":
		obj.SetGroupVersionKind(vsGVKForTest)
		obj.SetNamespace(namespace)
	case "VolumeSnapshotContent":
		obj.SetGroupVersionKind(vscGVKForTest)
	default:
		t.Fatalf("unknown kind %q", kind)
	}
	obj.SetName(name)
	if err := apiClient.Create(context.Background(), obj); err != nil {
		t.Fatalf("create %s %s: %v", kind, name, err)
	}
}

func deleteExternalSnapshot(t *testing.T, kind, namespace, name string) {
	t.Helper()
	obj := &unstructured.Unstructured{}
	if kind == "VolumeSnapshot" {
		obj.SetGroupVersionKind(vsGVKForTest)
		obj.SetNamespace(namespace)
	} else {
		obj.SetGroupVersionKind(vscGVKForTest)
	}
	obj.SetName(name)
	if err := apiClient.Delete(context.Background(), obj); err != nil {
		t.Fatalf("delete %s %s: %v", kind, name, err)
	}
}

func vsReconciler() *cluster.SnapshotReconciler {
	r := snapshotReconciler()
	r.VSReader = apiClient
	return r
}

// expectReclaimed drives the deletion flow after a reclaim request: the
// finalizer release needs one more reconcile, then the CR is gone.
func expectReclaimed(t *testing.T, name string) {
	t.Helper()
	snapshot := getSnapshot(t, name)
	if snapshot.DeletionTimestamp == nil {
		t.Fatalf("Snapshot %s was not reclaimed (no deletionTimestamp)", name)
	}
	if err := reconcileWith(t, snapshotReconciler(), snapshot); err != nil {
		t.Fatalf("deletion reconcile of %s: %v", name, err)
	}
	err := apiClient.Get(context.Background(),
		types.NamespacedName{Name: name, Namespace: config.Namespace}, &v1alpha1.Snapshot{})
	if !errors.IsNotFound(err) {
		t.Fatalf("reclaimed Snapshot %s still exists (err=%v)", name, err)
	}
}

// The binding "<ns>/<vs>" names a VolumeSnapshot: gone -> reclaim, even
// though the source Volume is alive and Available (the #93 reclaim would
// not fire here) - and no snapshot LV may be requested in the pool.
func TestSnapshotReclaimedWhenBoundVolumeSnapshotGone(t *testing.T) {
	provision(t, "vol-vsgone")
	snapshot := newSnapshot("snap-vsgone", "vol-vsgone")
	snapshot.Spec.Binding = "default/vs-vsgone"
	mustCreate(t, snapshot)

	if err := reconcileWith(t, vsReconciler(), getSnapshot(t, "snap-vsgone")); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	expectReclaimed(t, "snap-vsgone")

	if pool := getThinPoolLv(t, "vol-vsgone"); pool.Spec.FindThinLv("thin-snap-vsgone") != nil {
		t.Errorf("abandoned create requested a snapshot LV anyway: %+v", pool.Spec.ThinLvs)
	}
}

// With the VolumeSnapshot still present the create proceeds untouched;
// deleting the VolumeSnapshot afterwards reclaims within the next pass.
func TestSnapshotKeptWhileBoundVolumeSnapshotExists(t *testing.T) {
	if err := apiClient.Create(context.Background(),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "vsns-keep"}}); err != nil &&
		!errors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	provision(t, "vol-vskeep")
	newExternalSnapshot(t, "VolumeSnapshot", "vsns-keep", "vs-alive")

	snapshot := newSnapshot("snap-vskeep", "vol-vskeep")
	snapshot.Spec.Binding = "vsns-keep/vs-alive"
	mustCreate(t, snapshot)
	r := vsReconciler()

	if err := reconcileWith(t, r, getSnapshot(t, "snap-vskeep")); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got := getSnapshot(t, "snap-vskeep"); got.DeletionTimestamp != nil {
		t.Fatal("Snapshot reclaimed although its VolumeSnapshot exists")
	}
	// Normal create path continued: the snapshot LV is requested in the
	// source pool.
	if pool := getThinPoolLv(t, "vol-vskeep"); pool.Spec.FindThinLv("thin-snap-vskeep") == nil {
		t.Errorf("snapshot LV not requested in pool spec: %+v", pool.Spec.ThinLvs)
	}

	// The external world abandons the create: delete the VolumeSnapshot.
	deleteExternalSnapshot(t, "VolumeSnapshot", "vsns-keep", "vs-alive")
	if err := reconcileWith(t, r, getSnapshot(t, "snap-vskeep")); err != nil {
		t.Fatalf("reconcile after VS delete: %v", err)
	}
	snapshot = getSnapshot(t, "snap-vskeep")
	if snapshot.DeletionTimestamp == nil {
		t.Fatal("Snapshot not reclaimed after its VolumeSnapshot was deleted")
	}

	// The deletion flow then releases the half-created snapshot LV from
	// the source pool (the node plays along). This is the same cascade
	// the #93 reclaim proves; here it must simply finish.
	deadline := time.Now().Add(30 * time.Second)
	for {
		writeThinPoolLvStatus(t, "vol-vskeep",
			thinLvStatus("thin-vol-vskeep", 100*mib, v1alpha1.ThinLvStatusStateNameInactive))
		err := reconcileWith(t, r, snapshot)
		if err != nil {
			if _, ok := err.(*util.WatchPending); !ok {
				t.Fatalf("cascade reconcile: %v", err)
			}
		}
		if getErr := apiClient.Get(context.Background(),
			types.NamespacedName{Name: "snap-vskeep", Namespace: config.Namespace},
			&v1alpha1.Snapshot{}); errors.IsNotFound(getErr) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reclaimed Snapshot did not finish releasing its LV")
		}
	}
	if lv := getThinPoolLv(t, "vol-vskeep").Spec.FindThinLv("thin-snap-vskeep"); lv != nil {
		t.Errorf("snapshot LV still in pool spec after cascade: %+v", lv)
	}
}

// A hashed request name binds a VolumeSnapshotContent ("snapcontent-*",
// cluster-scoped): the same gone/keep decisions apply.
func TestSnapshotReclaimedWhenBoundContentGone(t *testing.T) {
	provision(t, "vol-vscgone")
	snapshot := newSnapshot("snap-vscgone", "vol-vscgone")
	snapshot.Spec.Binding = "snapcontent-0a0b0c0d-0000-0000-0000-000000000001"
	mustCreate(t, snapshot)

	if err := reconcileWith(t, vsReconciler(), getSnapshot(t, "snap-vscgone")); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	expectReclaimed(t, "snap-vscgone")
}

func TestSnapshotKeptWhileBoundContentExists(t *testing.T) {
	provision(t, "vol-vsckeep")
	newExternalSnapshot(t, "VolumeSnapshotContent", "", "snapcontent-0a0b0c0d-0000-0000-0000-000000000002")

	snapshot := newSnapshot("snap-vsckeep", "vol-vsckeep")
	snapshot.Spec.Binding = "snapcontent-0a0b0c0d-0000-0000-0000-000000000002"
	mustCreate(t, snapshot)

	if err := reconcileWith(t, vsReconciler(), getSnapshot(t, "snap-vsckeep")); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got := getSnapshot(t, "snap-vsckeep"); got.DeletionTimestamp != nil {
		t.Fatal("Snapshot reclaimed although its VolumeSnapshotContent exists")
	}
}

// Bindings without an external reference (empty, the bare "/" a direct CSI
// caller without extra-create-metadata produces, or custom orchestrator
// names) must keep the CR: uncertainty means keep.
func TestSnapshotKeptForUnverifiableBinding(t *testing.T) {
	provision(t, "vol-vsub")
	for i, binding := range []string{"", "/", "my-snapshotter-snapshot"} {
		name := "snap-vsub-" + string(rune('a'+i))
		snapshot := newSnapshot(name, "vol-vsub")
		snapshot.Spec.Binding = binding
		mustCreate(t, snapshot)
		if err := reconcileWith(t, vsReconciler(), getSnapshot(t, name)); err != nil {
			t.Fatalf("reconcile %s (binding %q): %v", name, binding, err)
		}
		if got := getSnapshot(t, name); got.DeletionTimestamp != nil {
			t.Errorf("Snapshot %s (binding %q) reclaimed although the binding has no external reference",
				name, binding)
		}
	}
}

// A Snapshot that reached Available is a bound restore source: the
// abandoned-binding check must not touch it even when the VolumeSnapshot
// is gone. (Deletion of bound snapshots is DeleteSnapshot's job.)
func TestSnapshotAvailableNeverTouchedByBindingCheck(t *testing.T) {
	provision(t, "vol-vsavail")
	snapshot := newSnapshot("snap-vsavail", "vol-vsavail")
	snapshot.Spec.Binding = "default/vs-already-gone"
	mustCreate(t, snapshot)

	// Mark Available the way the reconciler itself would.
	snapshot = getSnapshot(t, "snap-vsavail")
	meta.SetStatusCondition(&snapshot.Status.Conditions, metav1.Condition{
		Type: v1alpha1.SnapshotConditionAvailable, Status: metav1.ConditionTrue,
		Reason: "Test", Message: "already bound",
	})
	if err := apiClient.Status().Update(context.Background(), snapshot); err != nil {
		t.Fatal(err)
	}

	if err := reconcileWith(t, vsReconciler(), getSnapshot(t, "snap-vsavail")); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got := getSnapshot(t, "snap-vsavail"); got.DeletionTimestamp != nil {
		t.Error("Available Snapshot reclaimed by the binding check; bound restore sources must not be touched")
	}
}
