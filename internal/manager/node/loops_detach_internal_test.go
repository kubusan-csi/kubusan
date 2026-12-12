// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// Issue #354 detach ORDER: the circular loop relic (here: /dev/loop0
// whose backing stat-resolves to this node's kubusan-upper dm device)
// must be released BEFORE the dm teardown - a loop holding the upper
// device makes dmsetup remove EBUSY and leaves kubelet looping on
// "UnmapBlockVolume: target is busy".

func relicPool() *v1alpha1.ThinPoolLv {
	return &v1alpha1.ThinPoolLv{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-7-pool", Namespace: config.Namespace},
		Spec:       v1alpha1.ThinPoolLvSpec{ActiveOnNode: hNodeB},
		Status:     v1alpha1.ThinPoolLvStatus{ActiveOnNode: hNodeB},
	}
}

func relicVolume() *v1alpha1.Volume {
	return &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-7", Namespace: config.Namespace},
	}
}

func TestThinDetachReleasesLoopRelicBeforeDmRemove(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "")
	fake.Add("losetup", 0, "/dev/loop0: [64770]:1310 (/var/lib/kubelet/pods/x/volume-mode-pvc-7)\n")
	fake.Add("stat", 0, "block special file fd 0")
	fake.Add("cat", 0, "kubusan-upper-pvc-7")

	r := &VolumeNodeReconciler{}
	if err := r.reconcileThinDetaching(context.Background(), relicVolume(), relicPool()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	detachAt, removeAt := -1, -1
	for i, call := range fake.AllCalls() {
		if detachAt < 0 && strings.HasPrefix(call, "losetup --detach /dev/loop0") {
			detachAt = i
		}
		if removeAt < 0 && detachAt >= 0 &&
			strings.HasPrefix(call, "dmsetup ") && strings.Contains(call, "remove") {
			removeAt = i
		}
	}
	if detachAt < 0 {
		t.Fatalf("the circular loop was never released; calls: %v", fake.AllCalls())
	}
	if removeAt < 0 {
		t.Fatalf("no dmsetup remove after the release; calls: %v", fake.AllCalls())
	}
}

func TestThinDetachWithoutRelicRunsNoDetach(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "")
	fake.Add("losetup", 0, "")

	r := &VolumeNodeReconciler{}
	if err := r.reconcileThinDetaching(context.Background(), relicVolume(), relicPool()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, call := range fake.AllCalls() {
		if strings.HasPrefix(call, "losetup --detach") {
			t.Errorf("no relic existed, yet detached: %q", call)
		}
	}
}

// The periodic guard: the lockspace pass sweeps relics before the first
// LVM command of its VG loop (vgimportdevices and vgchange --lock-start
// are exactly the classes that historically walked into a relic).
func TestLockspacePassSweepsRelicsBeforeLvm(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")

	rec := record.NewFakeRecorder(32)
	s := newTestLockspaceStarter(t, rec, testPool("pool-sweep", "vg-sweep"))
	swept := 0
	s.releaseLoops = func() []string {
		swept++
		if n := len(fake.Calls("lvm")); n != 0 {
			t.Errorf("relic sweep ran after %d lvm commands, must run first", n)
		}
		return nil
	}
	runLockspacePass(t, s)

	if swept != 1 {
		t.Fatalf("sweep ran %d times per pass, want 1", swept)
	}
	if n := len(fake.Calls("lvm")); n == 0 {
		t.Fatal("the pass never reached its lvm commands")
	}
}
