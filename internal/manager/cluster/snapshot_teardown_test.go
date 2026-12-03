// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/common/blobs"
	"kubusan.io/kubusan/internal/manager/common/util"
)

// Round-2 review Q2, the mid-teardown variant: when the node HAD
// reported the leaked snapshot LV, withdrawing the order parks on the
// removal (and needs the node-side LVM reality check, so this is
// driven with a fake BlobManager rather than through envtest).  Until
// the withdrawal finishes, no new window may open - a new window's
// capture would collect the dying entry instead of freezing fresh.

// removeScript is a BlobManager whose only real method is RemoveBlob:
// it hands out the queued results (nil = teardown complete) and counts
// the calls.
type removeScript struct {
	blobs.BlobManager
	results []error
	calls   int
	names   []string // blob names RemoveBlob was called with
}

func (f *removeScript) RemoveBlob(_ context.Context, name string, _ client.Object) error {
	f.calls++
	f.names = append(f.names, name)
	if len(f.results) == 0 {
		return nil
	}
	err := f.results[0]
	f.results = f.results[1:]
	return err
}

func TestQuiesceAbandonedCaptureTeardownGatesNewWindow(t *testing.T) {
	old := freezeNow
	base := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	freezeNow = func() time.Time { return base }
	t.Cleanup(func() {
		freezeNow = old
		ResetQuiesceBackoff("vol-qgt")
		abandonedQuiesceCaptures.Delete("snap-qgt1")
	})
	ResetQuiesceBackoff("vol-qgt")
	abandonedQuiesceCaptures.Delete("snap-qgt1")

	volume := &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: "vol-qgt", Namespace: config.Namespace},
		Spec: v1alpha1.VolumeSpec{
			VgName: "vg0", Mode: v1alpha1.VolumeModeThin,
			Type: v1alpha1.VolumeType{Filesystem: &v1alpha1.VolumeTypeFilesystem{FsType: "ext4"}},
		},
		Status: v1alpha1.VolumeStatus{AttachedToNodes: []string{"worker-a"}},
	}
	snapshot := &v1alpha1.Snapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snap-qgt1", Namespace: config.Namespace},
		Spec:       v1alpha1.SnapshotSpec{VgName: "vg0", SourceVolume: "vol-qgt", Quiesce: true},
	}
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(volume, snapshot).
		WithStatusSubresource(&v1alpha1.Volume{}, &v1alpha1.Snapshot{}).
		Build()
	r := &SnapshotReconciler{Client: c, Recorder: record.NewFakeRecorder(64)}
	fresh := func() *v1alpha1.Volume {
		v := &v1alpha1.Volume{}
		if err := c.Get(context.Background(),
			client.ObjectKey{Name: "vol-qgt", Namespace: config.Namespace}, v); err != nil {
			t.Fatal(err)
		}
		return v
	}

	// An expired window with a node already confirmed aborts AND
	// withdraws its pending capture; a pending removal marks the
	// snapshot as draining.
	victim := fresh()
	victim.Status.Freeze = &v1alpha1.VolumeFreeze{
		RequestedBy: "snap-qgt1",
		RequestedAt: metav1.NewTime(base.Add(-30 * time.Second)),
		Deadline:    metav1.NewTime(base),
		Nodes: []v1alpha1.VolumeFreezeNode{{
			Node: "worker-a", FrozenAt: &metav1.Time{Time: base},
		}},
	}
	if err := c.Status().Update(context.Background(), victim); err != nil {
		t.Fatal(err)
	}
	script := &removeScript{results: []error{util.NewWatchPending("waiting for blob removal")}}
	if _, err := r.reconcileQuiesce(context.Background(), script, snapshot, fresh()); err == nil ||
		!strings.Contains(err.Error(), "aborted") {
		t.Fatalf("expired window must abort, got %v", err)
	}
	if script.calls != 1 {
		t.Errorf("the aborting pass must withdraw the pending capture, RemoveBlob calls=%d", script.calls)
	}
	if _, draining := abandonedQuiesceCaptures.Load("snap-qgt1"); !draining {
		t.Fatal("a pending teardown must keep the draining marker")
	}

	// Retry passes with the failure gate expired still must NOT open a
	// fresh window while the teardown runs (the node still has the LV).
	ResetQuiesceBackoff("vol-qgt")
	script.results = []error{util.NewWatchPending("waiting for blob removal")}
	ready, err := r.reconcileQuiesce(context.Background(), script, snapshot, fresh())
	if ready || err == nil {
		t.Fatalf("draining pass must park, got ready=%v err=%v", ready, err)
	}
	if _, wp := err.(*util.WatchPending); !wp {
		t.Errorf("draining parks as WatchPending, got %T: %v", err, err)
	}
	if v := fresh(); v.Status.Freeze != nil {
		t.Errorf("no new window during the teardown: %+v", v.Status.Freeze)
	}
	if script.calls != 2 {
		t.Errorf("the drain must drive RemoveBlob again, calls=%d", script.calls)
	}

	// The node removed the LV: the same-kind pass finishes the
	// withdrawal and opens a fresh window in one go.
	script.results = nil // RemoveBlob now reports fully withdrawn
	ready, err = r.reconcileQuiesce(context.Background(), script, snapshot, fresh())
	if ready {
		t.Fatal("install pass parks too (waiting for confirmations), not ready")
	}
	if err == nil {
		t.Fatal("install pass must park with a WatchPending")
	}
	if _, draining := abandonedQuiesceCaptures.Load("snap-qgt1"); draining {
		t.Error("a finished teardown must clear the draining marker")
	}
	if v := fresh(); v.Status.Freeze == nil || v.Status.Freeze.RequestedBy != "snap-qgt1" {
		t.Fatalf("a fresh window must open after the abandoned capture is gone: %+v", v.Status.Freeze)
	}
}

// N5, the review repro: TWO snapshots on one volume; the first one's
// window has expired (nodes confirmed, so its capture may already be
// ordered).  The second snapshot's pass must NOT take the window over
// quietly - that hid the possibly-ordered foreign capture from every
// withdrawal path and re-armed a fresh freeze with no event, no
// failure ladder and no pace.  It must run the SAME abort path as an
// owner timeout: KubusanFreezeTimeout event, backoff ladder, and
// withdrawal + draining marker for the FOREIGN snapshot's capture.
func TestQuiesceForeignExpiredWindowAbortsLikeOwnerTimeout(t *testing.T) {
	old := freezeNow
	base := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	freezeNow = func() time.Time { return base }
	t.Cleanup(func() {
		freezeNow = old
		ResetQuiesceBackoff("vol-qfx")
		abandonedQuiesceCaptures.Delete("snap-qfx-old")
	})
	ResetQuiesceBackoff("vol-qfx")
	abandonedQuiesceCaptures.Delete("snap-qfx-old")

	volume := &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: "vol-qfx", Namespace: config.Namespace},
		Spec: v1alpha1.VolumeSpec{
			VgName: "vg0", Mode: v1alpha1.VolumeModeThin,
			Type: v1alpha1.VolumeType{Filesystem: &v1alpha1.VolumeTypeFilesystem{FsType: "ext4"}},
		},
		Status: v1alpha1.VolumeStatus{AttachedToNodes: []string{"worker-a"}},
	}
	owner := &v1alpha1.Snapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snap-qfx-old", Namespace: config.Namespace},
		Spec:       v1alpha1.SnapshotSpec{VgName: "vg0", SourceVolume: "vol-qfx", Quiesce: true},
	}
	taker := &v1alpha1.Snapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snap-qfx-new", Namespace: config.Namespace},
		Spec:       v1alpha1.SnapshotSpec{VgName: "vg0", SourceVolume: "vol-qfx", Quiesce: true},
	}
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(volume, owner, taker).
		WithStatusSubresource(&v1alpha1.Volume{}, &v1alpha1.Snapshot{}).
		Build()
	rec := record.NewFakeRecorder(64)
	r := &SnapshotReconciler{Client: c, Recorder: rec}
	fresh := func() *v1alpha1.Volume {
		v := &v1alpha1.Volume{}
		if err := c.Get(context.Background(),
			client.ObjectKey{Name: "vol-qfx", Namespace: config.Namespace}, v); err != nil {
			t.Fatal(err)
		}
		return v
	}

	victim := fresh()
	victim.Status.Freeze = &v1alpha1.VolumeFreeze{
		RequestedBy: "snap-qfx-old",
		RequestedAt: metav1.NewTime(base.Add(-30 * time.Second)),
		Deadline:    metav1.NewTime(base),
		Nodes: []v1alpha1.VolumeFreezeNode{{
			Node: "worker-a", FrozenAt: &metav1.Time{Time: base},
		}},
	}
	if err := c.Status().Update(context.Background(), victim); err != nil {
		t.Fatal(err)
	}

	script := &removeScript{results: []error{util.NewWatchPending("waiting for blob removal")}}
	ready, err := r.reconcileQuiesce(context.Background(), script, taker, fresh())
	if ready {
		t.Fatal("an expired foreign window must never hand out a capture")
	}
	if err == nil {
		t.Fatal("taking over an expired foreign window must abort like an owner timeout")
	}
	if _, pending := err.(*util.WatchPending); pending {
		t.Fatalf("the takeover must be a plain abort error, not a quiet WatchPending: %v", err)
	}
	if !strings.Contains(err.Error(), "snap-qfx-old") {
		t.Errorf("the abort must name the dead foreign window: %v", err)
	}

	// The FOREIGN snapshot's capture is the one being withdrawn, and a
	// pending teardown marks the foreign snapshot as draining so its
	// own next window finishes the removal before re-freezing.
	if script.calls != 1 || script.names[0] != "snap-qfx-old" {
		t.Errorf("the aborting pass must withdraw the FOREIGN capture; RemoveBlob calls=%d names=%v", script.calls, script.names)
	}
	if _, draining := abandonedQuiesceCaptures.Load("snap-qfx-old"); !draining {
		t.Error("a pending foreign teardown must keep the draining marker on the foreign snapshot")
	}
	if _, draining := abandonedQuiesceCaptures.Load("snap-qfx-new"); draining {
		t.Error("the taking snapshot must not inherit the foreign draining marker")
	}

	// Honest on the outside too: the volume gets its freeze-timeout event.
	sawTimeout := false
drain:
	for {
		select {
		case e := <-rec.Events:
			if strings.Contains(e, "KubusanFreezeTimeout") {
				sawTimeout = true
			}
		default:
			break drain
		}
	}
	if !sawTimeout {
		t.Error("clearing a dead foreign window must emit KubusanFreezeTimeout on the volume")
	}

	if v := fresh(); v.Status.Freeze != nil {
		t.Errorf("the dead window must be cleared: %+v", v.Status.Freeze)
	}

	// The failure ladder paces the retry: no silent re-freeze behind
	// the taking snapshot.
	ready, err = r.reconcileQuiesce(context.Background(), script, taker, fresh())
	if ready {
		t.Fatal("the backoff gate must not capture")
	}
	if _, pending := err.(*util.WatchPending); !pending {
		t.Fatalf("the second pass must park in the backoff, got %v", err)
	}
	if v := fresh(); v.Status.Freeze != nil {
		t.Errorf("no new window while the backoff is armed: %+v", v.Status.Freeze)
	}
}
