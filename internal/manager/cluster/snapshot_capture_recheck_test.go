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

// The post-capture deadline recheck of issue #310: SnapshotBlob only
// reports success once the node has landed the capture, and that moment
// is outside the pass' window check.  What may be announced as Available
// is decided by the state of the freeze request AT COMPLETION - these
// tests drive verifyCaptureWindowAtCompletion against the deadline
// boundary and the mid-capture request changes, on a fake clock.

// withdrawRecorder records the withdrawal teardown (RemoveBlob) of the
// capture an aborted recheck orders; everything else about the
// BlobManager is never reached from the recheck.
type withdrawRecorder struct {
	blobs.BlobManager
	removed   []string
	removeErr error
}

func (m *withdrawRecorder) RemoveBlob(_ context.Context, name string, _ client.Object) error {
	m.removed = append(m.removed, name)
	return m.removeErr
}

type recheckFixture struct {
	r      *SnapshotReconciler
	bm     *withdrawRecorder
	events func(t *testing.T) []string
	volume func(t *testing.T) *v1alpha1.Volume
	snap   *v1alpha1.Snapshot
	// freezeNow-style clock: tests move it around the window.
	setClock func(time.Time)
	plant    func(t *testing.T, freeze *v1alpha1.VolumeFreeze)
}

func newRecheckFixture(t *testing.T, freeze *v1alpha1.VolumeFreeze) *recheckFixture {
	t.Helper()
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	clock := base
	old := freezeNow
	freezeNow = func() time.Time { return clock }
	t.Cleanup(func() {
		freezeNow = old
		ResetQuiesceBackoff("vol-rc")
	})

	volume := &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: "vol-rc", Namespace: config.Namespace},
		Spec: v1alpha1.VolumeSpec{
			VgName: "vg0", Mode: v1alpha1.VolumeModeThin,
			Type: v1alpha1.VolumeType{Filesystem: &v1alpha1.VolumeTypeFilesystem{FsType: "ext4"}},
		},
		Status: v1alpha1.VolumeStatus{
			AttachedToNodes: []string{"worker-a"},
			Freeze:          freeze,
		},
	}
	snapshot := &v1alpha1.Snapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snap-rc1", Namespace: config.Namespace},
		Spec:       v1alpha1.SnapshotSpec{VgName: "vg0", SourceVolume: "vol-rc", Quiesce: true},
	}
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(volume, snapshot).
		WithStatusSubresource(&v1alpha1.Volume{}, &v1alpha1.Snapshot{}).
		Build()
	rec := record.NewFakeRecorder(16)
	f := &recheckFixture{
		r:        &SnapshotReconciler{Client: c, Recorder: rec},
		bm:       &withdrawRecorder{},
		snap:     snapshot,
		setClock: func(tm time.Time) { clock = tm },
	}
	f.events = func(t *testing.T) []string {
		t.Helper()
		var seen []string
		for {
			select {
			case e := <-rec.Events:
				seen = append(seen, e)
			default:
				return seen
			}
		}
	}
	f.volume = func(t *testing.T) *v1alpha1.Volume {
		t.Helper()
		v := &v1alpha1.Volume{}
		if err := c.Get(context.Background(),
			client.ObjectKey{Name: "vol-rc", Namespace: config.Namespace}, v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	f.plant = func(t *testing.T, frz *v1alpha1.VolumeFreeze) {
		t.Helper()
		v := f.volume(t)
		v.Status.Freeze = frz
		if err := c.Status().Update(context.Background(), v); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// window is the request this snapshot installed (and that
// reconcileQuiesce let the capture run under): owner snap-rc1, one
// confirmed node.
func recheckWindow(requestedAt, deadline time.Time) *v1alpha1.VolumeFreeze {
	return &v1alpha1.VolumeFreeze{
		RequestedBy: "snap-rc1",
		RequestedAt: metav1.NewTime(requestedAt),
		Deadline:    metav1.NewTime(deadline),
		Nodes: []v1alpha1.VolumeFreezeNode{{
			Node: "worker-a", FrozenAt: &metav1.Time{Time: requestedAt.Add(time.Second)},
		}},
	}
}

// A completion observed before the deadline is the honest happy path:
// the window is still open, nothing is withdrawn, no event, and the
// request survives for the release to clear (which also resets the
// volume's failure ladder).
func TestCaptureRecheckInsideWindowPublishes(t *testing.T) {
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	f := newRecheckFixture(t, recheckWindow(base.Add(-20*time.Second), base.Add(10*time.Second)))

	captureWindow := f.volume(t).Status.Freeze.DeepCopy()
	if err := f.r.verifyCaptureWindowAtCompletion(context.Background(), f.bm, f.snap, f.volume(t), captureWindow); err != nil {
		t.Fatalf("a completion inside its window must proceed to Available, got: %v", err)
	}
	if len(f.bm.removed) != 0 {
		t.Errorf("an in-window capture must not be withdrawn: %v", f.bm.removed)
	}
	if f.volume(t).Status.Freeze == nil {
		t.Error("the request must survive for releaseQuiesce")
	}
	expectEvents := f.events(t)
	if len(expectEvents) != 0 {
		t.Errorf("no event on the honest path, saw: %v", expectEvents)
	}
	if _, armed := quiesceBackoffs.Load("vol-rc"); armed {
		t.Error("an in-window completion must not arm the failure ladder")
	}
}

// The boundary of issue #310: the capture reports success just AFTER the
// auto-thaw deadline.  It may have landed after the nodes unfroze, so it
// is withdrawn through the expired window's abort path - and NOT
// announced as Available (the returned error is what keeps reconcile
// from setting the condition).
func TestCaptureRecheckPastDeadlineWithdraws(t *testing.T) {
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	deadline := base.Add(-time.Second) // completed one second late
	f := newRecheckFixture(t, recheckWindow(base.Add(-31*time.Second), deadline))

	captureWindow := f.volume(t).Status.Freeze.DeepCopy()
	err := f.r.verifyCaptureWindowAtCompletion(context.Background(), f.bm, f.snap, f.volume(t), captureWindow)
	if err == nil {
		t.Fatal("a completion past the deadline must fail the create")
	}
	if !strings.Contains(err.Error(), "aborted") || !strings.Contains(err.Error(), "withdrawn") {
		t.Errorf("the abort must explain the withdrawal, got: %v", err)
	}
	if !strings.Contains(err.Error(), "deadline") {
		t.Errorf("the abort must name the deadline, got: %v", err)
	}
	if len(f.bm.removed) != 1 || f.bm.removed[0] != "snap-rc1" {
		t.Errorf("the late capture must be withdrawn, got: %v", f.bm.removed)
	}
	if f.volume(t).Status.Freeze != nil {
		t.Errorf("our expired window must be cleared: %+v", f.volume(t).Status.Freeze)
	}
	events := f.events(t)
	if !containsEvent(events, "KubusanFreezeTimeout") {
		t.Errorf("the timeout event must fire: %v", events)
	}
	if _, armed := quiesceBackoffs.Load("vol-rc"); !armed {
		t.Error("an aborted window must arm the failure ladder")
	}
}

// The mid-capture race the assessment named: a foreign pass clears our
// expired window while our capture is still running (the
// foreign-expired path).  At completion the request is simply gone -
// there is no window left that could vouch for the capture, so it is
// withdrawn and the create fails.
func TestCaptureRecheckRequestClearedMidCapture(t *testing.T) {
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	f := newRecheckFixture(t, recheckWindow(base.Add(-20*time.Second), base.Add(10*time.Second)))

	captureWindow := f.volume(t).Status.Freeze.DeepCopy()
	f.plant(t, nil) // the foreign pass cleared it

	err := f.r.verifyCaptureWindowAtCompletion(context.Background(), f.bm, f.snap, f.volume(t), captureWindow)
	if err == nil || !strings.Contains(err.Error(), "cleared") {
		t.Fatalf("a vanished request must abort the completion, got: %v", err)
	}
	if len(f.bm.removed) != 1 || f.bm.removed[0] != "snap-rc1" {
		t.Errorf("the capture of a vanished window must be withdrawn, got: %v", f.bm.removed)
	}
	if !containsEvent(f.events(t), "KubusanFreezeTimeout") {
		t.Error("the abort must fire the timeout event")
	}
}

// A foreign window took over while our capture ran: our completion is
// still not vouched for (it is withdrawn), but the foreign request is
// NOT ours to touch.
func TestCaptureRecheckForeignWindowSurvives(t *testing.T) {
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	foreign := &v1alpha1.VolumeFreeze{
		RequestedBy: "snap-other",
		RequestedAt: metav1.NewTime(base.Add(-5 * time.Second)),
		Deadline:    metav1.NewTime(base.Add(25 * time.Second)),
		Nodes:       []v1alpha1.VolumeFreezeNode{{Node: "worker-a", FrozenAt: &metav1.Time{Time: base}}},
	}
	f := newRecheckFixture(t, foreign)

	captureWindow := recheckWindow(base.Add(-35*time.Second), base.Add(-5*time.Second))
	err := f.r.verifyCaptureWindowAtCompletion(context.Background(), f.bm, f.snap, f.volume(t), captureWindow)
	if err == nil || !strings.Contains(err.Error(), "snap-other") {
		t.Fatalf("the abort must name the foreign window, got: %v", err)
	}
	if f.volume(t).Status.Freeze == nil || f.volume(t).Status.Freeze.RequestedBy != "snap-other" {
		t.Errorf("the foreign window must not be touched: %+v", f.volume(t).Status.Freeze)
	}
	if len(f.bm.removed) != 1 || f.bm.removed[0] != "snap-rc1" {
		t.Errorf("our unvouched capture must still be withdrawn, got: %v", f.bm.removed)
	}
	if !containsEvent(f.events(t), "KubusanFreezeTimeout") {
		t.Error("the abort must fire the timeout event")
	}
}

// Same owner, different attempt: a fresh window for this snapshot (new
// install timestamps) does not vouch for a capture that ran under the
// old one - and the fresh window must survive untouched.
func TestCaptureRecheckFreshWindowIsNotOurAttempt(t *testing.T) {
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	fresh := recheckWindow(base.Add(-2*time.Second), base.Add(28*time.Second))
	f := newRecheckFixture(t, fresh)

	captureWindow := recheckWindow(base.Add(-32*time.Second), base.Add(-2*time.Second))
	err := f.r.verifyCaptureWindowAtCompletion(context.Background(), f.bm, f.snap, f.volume(t), captureWindow)
	if err == nil || !strings.Contains(err.Error(), "fresh freeze window") {
		t.Fatalf("a different attempt's window must not vouch for this capture, got: %v", err)
	}
	if f.volume(t).Status.Freeze == nil ||
		!f.volume(t).Status.Freeze.RequestedAt.Equal(&fresh.RequestedAt) {
		t.Errorf("the fresh window must not be cleared: %+v", f.volume(t).Status.Freeze)
	}
	if len(f.bm.removed) != 1 {
		t.Errorf("the stale-attempt capture must be withdrawn, got: %v", f.bm.removed)
	}
	f.events(t)
}

// A node stamps its freeze failure after the pass' window check but
// before the completion: the file system is provably not quiesced
// anymore, so the completion is withdrawn like any other late one - and
// the event names the failing node.
func TestCaptureRecheckLateNodeErrorWithdraws(t *testing.T) {
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	f := newRecheckFixture(t, recheckWindow(base.Add(-20*time.Second), base.Add(10*time.Second)))

	captureWindow := f.volume(t).Status.Freeze.DeepCopy()
	broken := f.volume(t).Status.Freeze.DeepCopy()
	broken.Nodes[0].Error = "fsfreeze /var/lib/kubelet/...: Input/output error"
	f.plant(t, broken)

	err := f.r.verifyCaptureWindowAtCompletion(context.Background(), f.bm, f.snap, f.volume(t), captureWindow)
	if err == nil || !strings.Contains(err.Error(), "worker-a") || !strings.Contains(err.Error(), "Input/output error") {
		t.Fatalf("the abort must name the failing node, got: %v", err)
	}
	if len(f.bm.removed) != 1 {
		t.Errorf("the capture must be withdrawn, got: %v", f.bm.removed)
	}
	if f.volume(t).Status.Freeze != nil {
		t.Errorf("our broken window must be cleared: %+v", f.volume(t).Status.Freeze)
	}
	if !containsEvent(f.events(t), "KubusanFreezeTimeout") {
		t.Error("the abort must fire the timeout event")
	}
}

// Source vanished mid-capture: honest failure; the next pass runs the
// established stranded-create reclaim, which takes the capture down
// with the CR.  No freeze event, no status games.
func TestCaptureRecheckVolumeGoneFailsHonestly(t *testing.T) {
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	f := newRecheckFixture(t, recheckWindow(base.Add(-20*time.Second), base.Add(10*time.Second)))

	captureWindow := f.volume(t).Status.Freeze.DeepCopy()
	volume := f.volume(t)
	if err := f.r.Delete(context.Background(), volume); err != nil {
		t.Fatal(err)
	}

	err := f.r.verifyCaptureWindowAtCompletion(context.Background(), f.bm, f.snap, volume, captureWindow)
	if err == nil || !strings.Contains(err.Error(), "vanished") {
		t.Fatalf("a vanished source must fail the create, got: %v", err)
	}
	if _, pending := err.(*util.WatchPending); pending {
		t.Fatalf("the abort must be a plain error, got WatchPending: %v", err)
	}
	if len(f.bm.removed) != 0 {
		t.Errorf("no withdrawal here - the reclaim owns the teardown, got: %v", f.bm.removed)
	}
	if len(f.events(t)) != 0 {
		t.Error("no freeze event here - the reclaim events")
	}
}
