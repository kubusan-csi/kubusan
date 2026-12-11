// SPDX-License-Identifier: Apache-2.0

// Tests for the pool LV provisioning and teardown that moved out of the
// cluster ThinPoolLv controller into this node reconciler (self-service
// install, docs/5-operator.md): the cluster manager runs without host
// access, so lvcreate/lvremove for the pool itself happen here, raced
// idempotently by every node and serialized by lvmlockd.  The LVM binary
// is the fakeexec PATH stub; the API is the controller-runtime fake
// client, mirroring activation_handoff_test.go.

package node

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

func barePool(name string) *v1alpha1.ThinPoolLv {
	return &v1alpha1.ThinPoolLv{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec:       v1alpha1.ThinPoolLvSpec{VgName: hVg, SizeBytes: hMib},
	}
}

func TestPoolNodeReconcilerCreatesPool(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")
	fake.Add("dmsetup", 0, "")

	c := handoffClient(barePool("poolcreate"))
	rec := record.NewFakeRecorder(32)

	if err := reconcilePoolNode(t, c, rec, "poolcreate"); err != nil {
		t.Fatalf("create pass: %v", err)
	}

	joined := joinHandoffCalls(fake, "lvm")
	if !strings.Contains(joined, "lvcreate") {
		t.Fatalf("lvcreate missing from LVM calls:\n%s", joined)
	}
	for _, want := range []string{"--type thin-pool", "--name poolcreate", "--size 1048576b"} {
		if !strings.Contains(joined, want) {
			t.Errorf("lvcreate invocation %q missing %q", joined, want)
		}
	}

	got := getHandoffPool(t, c, "poolcreate")
	if !apimeta.IsStatusConditionTrue(got.Status.Conditions, v1alpha1.ThinPoolLvConditionAvailable) {
		t.Errorf("pool not Available: %+v", got.Status.Conditions)
	}
	if !controllerutil.ContainsFinalizer(got, config.Finalizer) {
		t.Error("ThinPoolLv finalizer missing after create")
	}

	// A second pass must not repeat the LVM work (the condition gates it).
	before := len(fake.Calls("lvm"))
	if err := reconcilePoolNode(t, c, rec, "poolcreate"); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if after := len(fake.Calls("lvm")); after != before {
		t.Errorf("lvm re-invoked while Available: %d calls before, %d after", before, after)
	}
}

// TestPoolNodeReconcilerCreateLosesRace pins the concurrent-node case:
// another node created the pool first, our lvcreate reports "already
// exists"; that is idempotent success, not an error, and the Available
// condition still lands.
func TestPoolNodeReconcilerCreateLosesRace(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	// losing lvcreate (exit 5 "already exists") is followed by the ownership
	// tag query (issue #307): the pre-existing pool must carry the managed tag
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 5, Stdout: `  Logical volume "poolrace" already exists in volume group "vg0"`},
		fakeexec.Result{ExitCode: 0, Stdout: `kubusan.io/managed`})
	fake.Add("dmsetup", 0, "")

	c := handoffClient(barePool("poolrace"))
	if err := reconcilePoolNode(t, c, record.NewFakeRecorder(32), "poolrace"); err != nil {
		t.Fatalf("losing lvcreate must not fail the pass: %v", err)
	}
	got := getHandoffPool(t, c, "poolrace")
	if !apimeta.IsStatusConditionTrue(got.Status.Conditions, v1alpha1.ThinPoolLvConditionAvailable) {
		t.Errorf("pool not Available after losing the race: %+v", got.Status.Conditions)
	}
}

func deletePool(t *testing.T, c client.Client, pool *v1alpha1.ThinPoolLv) {
	t.Helper()
	if err := c.Delete(context.Background(), pool); err != nil {
		t.Fatalf("delete pool: %v", err)
	}
}

func setPoolStatus(t *testing.T, c client.Client, name string, mutate func(*v1alpha1.ThinPoolLv)) {
	t.Helper()
	pool := getHandoffPool(t, c, name)
	mutate(pool)
	if err := c.Status().Update(context.Background(), pool); err != nil {
		t.Fatalf("update pool status: %v", err)
	}
}

func poolGone(t *testing.T, c client.Client, name string) bool {
	t.Helper()
	err := c.Get(context.Background(),
		types.NamespacedName{Name: name, Namespace: config.Namespace}, &v1alpha1.ThinPoolLv{})
	return apierrors.IsNotFound(err)
}

func TestPoolNodeReconcilerWaitsBeforeRemovingPool(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")
	fake.Add("dmsetup", 0, "")

	c := handoffClient(barePool("pool2"))
	rec := record.NewFakeRecorder(32)
	if err := reconcilePoolNode(t, c, rec, "pool2"); err != nil {
		t.Fatal(err)
	}

	deletePool(t, c, getHandoffPool(t, c, "pool2"))

	// While some node reports the pool Active, removal must wait.
	setPoolStatus(t, c, "pool2", func(p *v1alpha1.ThinPoolLv) {
		apimeta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{
			Type: v1alpha1.ThinPoolLvConditionActive, Status: metav1.ConditionTrue, Reason: "Test",
		})
	})
	if err := reconcilePoolNode(t, c, rec, "pool2"); err != nil {
		t.Fatal(err)
	}
	if joined := joinHandoffCalls(fake, "lvm"); strings.Contains(joined, "lvremove") {
		t.Errorf("lvremove ran while the pool is Active:\n%s", joined)
	}
	if !controllerutil.ContainsFinalizer(getHandoffPool(t, c, "pool2"), config.Finalizer) {
		t.Fatal("pool finalizer removed while still Active")
	}

	// Inactive, but thin LVs lingering in status: still wait.
	setPoolStatus(t, c, "pool2", func(p *v1alpha1.ThinPoolLv) {
		apimeta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{
			Type: v1alpha1.ThinPoolLvConditionActive, Status: metav1.ConditionFalse, Reason: "Test",
		})
		p.Status.ThinLvs = []v1alpha1.ThinLvStatus{{Name: "thin-x", SizeBytes: hMib}}
	})
	if err := reconcilePoolNode(t, c, rec, "pool2"); err != nil {
		t.Fatal(err)
	}
	if joined := joinHandoffCalls(fake, "lvm"); strings.Contains(joined, "lvremove") {
		t.Errorf("lvremove ran while thin LVs remain in status:\n%s", joined)
	}

	// Inactive and empty: lvremove and release the finalizer.
	setPoolStatus(t, c, "pool2", func(p *v1alpha1.ThinPoolLv) {
		p.Status.ThinLvs = nil
	})
	if err := reconcilePoolNode(t, c, rec, "pool2"); err != nil {
		t.Fatalf("final pass: %v", err)
	}
	if joined := joinHandoffCalls(fake, "lvm"); !strings.Contains(joined, "lvremove") {
		t.Errorf("lvremove not invoked once the pool is empty and inactive:\n%s", joined)
	}
	if !poolGone(t, c, "pool2") {
		t.Error("pool still present after the removal flow")
	}
}

// TestPoolNodeReconcilerDeletesNeverCreatedPool covers the cold-teardown
// case: a pool whose lvcreate never succeeded is deleted; the gates pass
// (no Active condition, no thin LVs), the idempotent lvremove shrugs at
// the missing LV and the finalizer releases.
func TestPoolNodeReconcilerDeletesNeverCreatedPool(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")
	fake.Add("dmsetup", 0, "")

	pool := barePool("poolgone")
	controllerutil.AddFinalizer(pool, config.Finalizer)
	c := handoffClient(pool)
	deletePool(t, c, pool)

	if err := reconcilePoolNode(t, c, record.NewFakeRecorder(32), "poolgone"); err != nil {
		t.Fatalf("teardown of a never-created pool: %v", err)
	}
	if joined := joinHandoffCalls(fake, "lvm"); !strings.Contains(joined, "lvremove") {
		t.Errorf("lvremove not invoked:\n%s", joined)
	}
	if !poolGone(t, c, "poolgone") {
		t.Error("pool stuck behind its finalizer")
	}
}
