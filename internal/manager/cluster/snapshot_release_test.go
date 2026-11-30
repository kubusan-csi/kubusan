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

// Round-2 review Q2, the event-honesty half: "captured while the file
// system was frozen" may only be claimed while the freeze window is
// provably still active.  A completion that trickles in after the
// nodes' auto-thaw gets the thaw notification only - under-claiming at
// the deadline boundary is acceptable, over-claiming is not.
func TestReleaseQuiesceClaimsFrozenOnlyInsideWindow(t *testing.T) {
	old := freezeNow
	base := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	freezeNow = func() time.Time { return base }
	t.Cleanup(func() {
		freezeNow = old
		ResetQuiesceBackoff("vol-qrl")
	})

	request := func(deadline time.Time) *v1alpha1.VolumeFreeze {
		return &v1alpha1.VolumeFreeze{
			RequestedBy: "snap-rl1",
			RequestedAt: metav1.NewTime(deadline.Add(-30 * time.Second)),
			Deadline:    metav1.NewTime(deadline),
			Nodes: []v1alpha1.VolumeFreezeNode{{
				Node: "worker-a", FrozenAt: &metav1.Time{Time: deadline.Add(-20 * time.Second)},
			}},
		}
	}
	volume := &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: "vol-qrl", Namespace: config.Namespace},
		Spec: v1alpha1.VolumeSpec{
			VgName: "vg0", Mode: v1alpha1.VolumeModeThin,
			Type: v1alpha1.VolumeType{Filesystem: &v1alpha1.VolumeTypeFilesystem{FsType: "ext4"}},
		},
		Status: v1alpha1.VolumeStatus{
			AttachedToNodes: []string{"worker-a"},
			Freeze:          request(base.Add(10 * time.Second)), // window still active
		},
	}
	snapshot := &v1alpha1.Snapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snap-rl1", Namespace: config.Namespace},
		Spec:       v1alpha1.SnapshotSpec{VgName: "vg0", SourceVolume: "vol-qrl", Quiesce: true},
	}
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(volume, snapshot).
		WithStatusSubresource(&v1alpha1.Volume{}, &v1alpha1.Snapshot{}).
		Build()
	rec := record.NewFakeRecorder(16)
	r := &SnapshotReconciler{Client: c, Recorder: rec}

	drain := func(t *testing.T) []string {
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
	plant := func(t *testing.T, freeze *v1alpha1.VolumeFreeze) *v1alpha1.Volume {
		t.Helper()
		v := &v1alpha1.Volume{}
		if err := c.Get(context.Background(),
			client.ObjectKey{Name: "vol-qrl", Namespace: config.Namespace}, v); err != nil {
			t.Fatal(err)
		}
		v.Status.Freeze = freeze
		if err := c.Status().Update(context.Background(), v); err != nil {
			t.Fatal(err)
		}
		return v
	}

	// Released inside the active window: the claim is honest.
	r.releaseQuiesce(context.Background(), snapshot, plant(t, request(base.Add(10*time.Second))))
	events := drain(t)
	if !containsEvent(events, "KubusanFrozen") || !containsEvent(events, "KubusanThawed") {
		t.Errorf("in-window release must announce frozen and thawed, saw %v", events)
	}

	// Released after the deadline (late completion): the frozen claim
	// would be a lie; the thaw notification stays.
	r.releaseQuiesce(context.Background(), snapshot, plant(t, request(base.Add(-1*time.Second))))
	events = drain(t)
	if containsEvent(events, "KubusanFrozen") {
		t.Errorf("a release past the deadline must not claim a frozen capture: %v", events)
	}
	if !containsEvent(events, "KubusanThawed") {
		t.Errorf("the thaw notification must stay: %v", events)
	}
}

func containsEvent(events []string, reason string) bool {
	for _, e := range events {
		if strings.Contains(e, reason) {
			return true
		}
	}
	return false
}
