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
)

// The freeze-request failure backoff (PR #98 live validation): while a
// node keeps failing to freeze, external-snapshotter re-triggers the
// create every second, and each pass used to install a fresh request
// and fire its events at that same rate.  reconcileQuiesce must instead
// park for a bounded, doubling pause (10 s .. 60 s) that a successful
// window resets.  Internal test because it drives the unexported clock
// seam and reconcileQuiesce directly.

func backoffFixture(t *testing.T) (*SnapshotReconciler, client.Client, *v1alpha1.Snapshot, func(time.Duration)) {
	t.Helper()
	old := freezeNow
	base := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	freezeNow = func() time.Time { return base }
	advance := func(d time.Duration) { base = base.Add(d) }
	t.Cleanup(func() {
		freezeNow = old
		ResetQuiesceBackoff("vol-bk")
	})
	ResetQuiesceBackoff("vol-bk")

	volume := &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: "vol-bk", Namespace: config.Namespace},
		Spec: v1alpha1.VolumeSpec{
			VgName: "vg0",
			Mode:   v1alpha1.VolumeModeThin,
			Type:   v1alpha1.VolumeType{Filesystem: &v1alpha1.VolumeTypeFilesystem{FsType: "ext4"}},
		},
		Status: v1alpha1.VolumeStatus{AttachedToNodes: []string{"worker-a"}},
	}
	snapshot := &v1alpha1.Snapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snap-bk1", Namespace: config.Namespace},
		Spec:       v1alpha1.SnapshotSpec{VgName: "vg0", SourceVolume: "vol-bk", Quiesce: true},
	}
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(volume, snapshot).
		WithStatusSubresource(&v1alpha1.Volume{}, &v1alpha1.Snapshot{}).
		Build()
	r := &SnapshotReconciler{Client: c, Recorder: record.NewFakeRecorder(64)}
	_ = advance
	return r, c, snapshot, advance
}

func backoffVolume(t *testing.T, c client.Client) *v1alpha1.Volume {
	t.Helper()
	volume := &v1alpha1.Volume{}
	if err := c.Get(context.Background(),
		client.ObjectKey{Name: "vol-bk", Namespace: config.Namespace}, volume); err != nil {
		t.Fatalf("get volume: %v", err)
	}
	return volume
}

// backoffInstall runs one fresh-request pass and returns the installed
// request's node slot for the caller to stamp.
func backoffInstall(t *testing.T, r *SnapshotReconciler, c client.Client, snapshot *v1alpha1.Snapshot) {
	t.Helper()
	volume := backoffVolume(t, c)
	if ready, err := r.reconcileQuiesce(context.Background(), snapshot, volume); ready || err == nil {
		t.Fatalf("install pass: ready=%v err=%v, want parked with request", ready, err)
	}
	if volume = backoffVolume(t, c); volume.Status.Freeze == nil {
		t.Fatal("install pass did not install a request")
	}
}

// backoffFail plays the node agent reporting a freeze failure and runs
// the aborting pass.
func backoffFail(t *testing.T, r *SnapshotReconciler, c client.Client, snapshot *v1alpha1.Snapshot) {
	t.Helper()
	volume := backoffVolume(t, c)
	entry := volume.Status.Freeze.FindNode("worker-a")
	if entry == nil {
		t.Fatalf("request has no worker-a slot: %+v", volume.Status.Freeze)
	}
	entry.Error = "fsfreeze /mnt: Input/output error"
	if err := c.Status().Update(context.Background(), volume); err != nil {
		t.Fatalf("stamp node failure: %v", err)
	}
	if ready, err := r.reconcileQuiesce(context.Background(), snapshot, volume); ready || err == nil ||
		!strings.Contains(err.Error(), "failed to freeze") {
		t.Fatalf("failure pass: ready=%v err=%v, want abort with freeze error", ready, err)
	}
}

// backoffBlocked asserts one pass parks quietly on the backoff gate:
// no new request, no new events at all.
func backoffBlocked(t *testing.T, r *SnapshotReconciler, c client.Client, snapshot *v1alpha1.Snapshot, rec *record.FakeRecorder) {
	t.Helper()
	// Drop the events of the install/abort that armed the gate; only
	// events fired BY this parked pass matter here.
	for {
		select {
		case <-rec.Events:
		default:
			goto parked
		}
	}
parked:
	volume := backoffVolume(t, c)
	ready, err := r.reconcileQuiesce(context.Background(), snapshot, volume)
	if ready || err == nil || !strings.Contains(err.Error(), "backing off") {
		t.Fatalf("blocked pass: ready=%v err=%v, want parking with backoff", ready, err)
	}
	if volume = backoffVolume(t, c); volume.Status.Freeze != nil {
		t.Errorf("blocked pass must not re-install a request: %+v", volume.Status.Freeze)
	}
	drain := 0
	for {
		select {
		case e := <-rec.Events:
			drain++
			if strings.Contains(e, "KubusanFreezeRequested") || strings.Contains(e, "KubusanFreezeTimeout") {
				t.Errorf("blocked pass emitted event: %s", e)
			}
		default:
			return
		}
	}
}

func TestQuiesceBackoffBlocksAndLadders(t *testing.T) {
	r, c, snapshot, advance := backoffFixture(t)
	rec := r.Recorder.(*record.FakeRecorder)

	// 1st failure: request installed, node fails, abort arms a 10 s
	// pause.
	backoffInstall(t, r, c, snapshot)
	backoffFail(t, r, c, snapshot)
	backoffBlocked(t, r, c, snapshot, rec)
	advance(9 * time.Second)
	backoffBlocked(t, r, c, snapshot, rec)
	advance(2 * time.Second) // now 11 s after the failure

	// 2nd attempt runs; failing again doubles the pause to 20 s.
	backoffInstall(t, r, c, snapshot)
	backoffFail(t, r, c, snapshot)
	advance(15 * time.Second)
	backoffBlocked(t, r, c, snapshot, rec)
	advance(6 * time.Second)

	// 3rd attempt: this time the node confirms and the window succeeds
	// (AllFrozen), which must reset the ladder.
	backoffInstall(t, r, c, snapshot)
	volume := backoffVolume(t, c)
	entry := volume.Status.Freeze.FindNode("worker-a")
	entry.FrozenAt = &metav1.Time{Time: freezeNow()}
	if err := c.Status().Update(context.Background(), volume); err != nil {
		t.Fatalf("confirm freeze: %v", err)
	}
	if ready, err := r.reconcileQuiesce(context.Background(), snapshot, volume); !ready || err != nil {
		t.Fatalf("success pass: ready=%v err=%v, want capture", ready, err)
	}
	if _, armed := quiesceBackoffs.Load("vol-bk"); armed {
		t.Error("a successful freeze window must reset the failure backoff")
	}
	// The release that follows a capture clears the request (played
	// here directly; the ladder must now start from its bottom again).
	volume = backoffVolume(t, c)
	volume.Status.Freeze = nil
	if err := c.Status().Update(context.Background(), volume); err != nil {
		t.Fatalf("release request after capture: %v", err)
	}

	// Post-success, the next failure starts at the BOTTOM of the ladder
	// again: blocked for 10 s, allowed right after.
	backoffInstall(t, r, c, snapshot)
	backoffFail(t, r, c, snapshot)
	advance(9 * time.Second)
	backoffBlocked(t, r, c, snapshot, rec)
	advance(2 * time.Second)
	backoffInstall(t, r, c, snapshot)
}

func TestFreezeBackoffDelayLadder(t *testing.T) {
	for _, tc := range []struct {
		attempt int
		want    time.Duration
	}{
		{1, 10 * time.Second},
		{2, 20 * time.Second},
		{3, 40 * time.Second},
		{4, 60 * time.Second},
		{5, 60 * time.Second},
		{64, 60 * time.Second},
	} {
		if got := freezeBackoffDelay(tc.attempt); got != tc.want {
			t.Errorf("freezeBackoffDelay(%d) = %v, want %v", tc.attempt, got, tc.want)
		}
	}
}

// The event-count promise from the live validation: one warning per
// failed attempt, silence while parked.  (backoffBlocked covers the
// parked half; this covers consecutive aborts.)
func TestQuiesceBackoffEventsOncePerWindow(t *testing.T) {
	r, c, snapshot, advance := backoffFixture(t)
	rec := r.Recorder.(*record.FakeRecorder)

	drainTimeouts := func() int {
		n := 0
		for {
			select {
			case e := <-rec.Events:
				if strings.Contains(e, "KubusanFreezeTimeout") {
					n++
				}
			default:
				return n
			}
		}
	}

	backoffInstall(t, r, c, snapshot)
	backoffFail(t, r, c, snapshot)
	if n := drainTimeouts(); n != 1 {
		t.Fatalf("first abort emitted %d KubusanFreezeTimeout events, want exactly 1", n)
	}
	advance(11 * time.Second)
	backoffInstall(t, r, c, snapshot)
	backoffFail(t, r, c, snapshot)
	if n := drainTimeouts(); n != 1 {
		t.Fatalf("second abort emitted %d KubusanFreezeTimeout events, want exactly 1 per window", n)
	}
	advance(21 * time.Second)
	backoffInstall(t, r, c, snapshot)
	backoffFail(t, r, c, snapshot)
	if n := drainTimeouts(); n != 1 {
		t.Fatalf("third abort emitted %d KubusanFreezeTimeout events, want exactly 1 per window", n)
	}
}
