// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

// quiesceBackoffs eviction (deleted-volume hygiene): an armed freeze-
// failure gate must vanish with the volume it belongs to, while for a
// volume that still exists it must keep surviving reconciles and CSI
// retries.  Internal test because it inspects the unexported map.

func evictionSnapshot(name, source string) *v1alpha1.Snapshot {
	return &v1alpha1.Snapshot{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec:       v1alpha1.SnapshotSpec{VgName: "vg0", SourceVolume: source, Quiesce: true},
	}
}

func evictionReconciler(objs ...client.Object) (*SnapshotReconciler, client.Client) {
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.Volume{}, &v1alpha1.Snapshot{}).
		Build()
	return &SnapshotReconciler{Client: c, Recorder: record.NewFakeRecorder(64)}, c
}

func reconcileSnapshot(t *testing.T, r *SnapshotReconciler, name string) {
	t.Helper()
	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: name, Namespace: config.Namespace},
	}); err != nil {
		t.Fatalf("reconcile %s: %v", name, err)
	}
}

// The source Volume is gone for good (names are never reused): the pass
// that notices must evict the armed gate - and must still run the issue
// #93 reclaim.
func TestQuiesceBackoffEvictedWhenSourceVolumeGone(t *testing.T) {
	old := freezeNow
	freezeNow = func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) }
	t.Cleanup(func() {
		freezeNow = old
		ResetQuiesceBackoff("vol-evg")
	})

	r, c := evictionReconciler(evictionSnapshot("snap-evg", "vol-evg"))
	noteFreezeFailure("vol-evg", freezeNow())
	if _, armed := quiesceBackoffs.Load("vol-evg"); !armed {
		t.Fatal("fixture did not arm the backoff")
	}

	reconcileSnapshot(t, r, "snap-evg")

	if _, armed := quiesceBackoffs.Load("vol-evg"); armed {
		t.Error("the freeze backoff of a deleted volume must not outlive it")
	}
	snapshot := &v1alpha1.Snapshot{}
	if err := c.Get(context.Background(),
		client.ObjectKey{Name: "snap-evg", Namespace: config.Namespace}, snapshot); err != nil {
		t.Fatalf("get stranded snapshot: %v", err)
	}
	if snapshot.DeletionTimestamp == nil {
		t.Error("the source-gone reclaim (issue #93) must still run")
	}
}

// A volume that still exists keeps its armed gate across reconciles -
// surviving exactly these retries is the gate's purpose.
func TestQuiesceBackoffSurvivesWhileVolumeExists(t *testing.T) {
	old := freezeNow
	freezeNow = func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) }
	t.Cleanup(func() {
		freezeNow = old
		ResetQuiesceBackoff("vol-evs")
	})

	volume := &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: "vol-evs", Namespace: config.Namespace},
		Spec: v1alpha1.VolumeSpec{
			VgName: "vg0",
			Mode:   v1alpha1.VolumeModeThin,
			Type:   v1alpha1.VolumeType{Filesystem: &v1alpha1.VolumeTypeFilesystem{FsType: "ext4"}},
		},
	}
	r, _ := evictionReconciler(evictionSnapshot("snap-evs", "vol-evs"), volume)
	noteFreezeFailure("vol-evs", freezeNow())

	reconcileSnapshot(t, r, "snap-evs")

	if _, armed := quiesceBackoffs.Load("vol-evs"); !armed {
		t.Error("an armed gate must survive reconciles of an existing volume")
	}
}

// With the last snapshot referencing a volume gone, its deleting pass
// evicts the gate; a live sibling keeps it.
func TestQuiesceBackoffEvictedWithLastSnapshot(t *testing.T) {
	old := freezeNow
	freezeNow = func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) }
	t.Cleanup(func() {
		freezeNow = old
		ResetQuiesceBackoff("vol-evl")
	})

	deleting := evictionSnapshot("snap-evl1", "vol-evl")
	deleting.Finalizers = []string{config.Finalizer}
	sibling := evictionSnapshot("snap-evl2", "vol-evl")
	sibling.Finalizers = []string{config.Finalizer}

	r, c := evictionReconciler(deleting, sibling)
	ctx := context.Background()
	// Both CRs enter deletion (a ThinPoolLv exists nowhere in this fake
	// cluster, so RemoveBlob completes and releases the finalizers).
	if err := c.Delete(ctx, deleting); err != nil {
		t.Fatalf("delete snap-evl1: %v", err)
	}
	if err := c.Delete(ctx, sibling); err != nil {
		t.Fatalf("delete snap-evl2: %v", err)
	}

	noteFreezeFailure("vol-evl", freezeNow())

	// The sibling is already marked for deletion too, so snap-evl1's
	// pass is free to evict (each deleting snapshot runs the same
	// eviction; none of them will freeze again).
	reconcileSnapshot(t, r, "snap-evl1")
	if _, armed := quiesceBackoffs.Load("vol-evl"); armed {
		t.Error("the last deleting snapshot must evict the source volume's gate")
	}
}

func TestQuiesceBackoffKeptForLiveSiblingSnapshot(t *testing.T) {
	old := freezeNow
	freezeNow = func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) }
	t.Cleanup(func() {
		freezeNow = old
		ResetQuiesceBackoff("vol-evk")
	})

	deleting := evictionSnapshot("snap-evk1", "vol-evk")
	deleting.Finalizers = []string{config.Finalizer}
	live := evictionSnapshot("snap-evk2", "vol-evk")
	live.Finalizers = []string{config.Finalizer}

	r, c := evictionReconciler(deleting, live)
	if err := c.Delete(context.Background(), deleting); err != nil {
		t.Fatalf("delete snap-evk1: %v", err)
	}

	noteFreezeFailure("vol-evk", freezeNow())

	reconcileSnapshot(t, r, "snap-evk1")

	if _, armed := quiesceBackoffs.Load("vol-evk"); !armed {
		t.Error("a live snapshot on the same volume still owns the gate")
	}
	// sanity: the deleting CR really is on its way out
	gone := &v1alpha1.Snapshot{}
	if err := c.Get(context.Background(),
		client.ObjectKey{Name: "snap-evk1", Namespace: config.Namespace}, gone); !errors.IsNotFound(err) {
		t.Errorf("snap-evk1 should be fully deleted, got err=%v obj=%+v", err, gone)
	}
}
