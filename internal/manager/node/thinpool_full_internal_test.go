// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/common/util"
	"kubusan.io/kubusan/internal/manager/node/autoextend"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// Issue #92: lvcreate refuses new thin volumes while the pool sits at its
// space threshold ("free space in thin pool ... reached threshold"). The
// node reconciler must (a) run the autoextend pass BEFORE creation work,
// and (b) treat the refusal as a bounded wait, not a hard error - the
// pre-fix order hard-errored before autoextend.Check was reached, so the
// pool that needed growing never grew and snapshot creation livelocked.

const (
	mibInternal = int64(1024 * 1024)
	// The lvcreate rejection LVM emits at the pool threshold (exit code 5),
	// as captured on the affected hosts.
	thresholdError = `command "lvm lvcreate ..." failed with exit code 5: ` +
		`  Cannot create new thin volume, free space in thin pool vg92/pool-92 reached threshold.`
)

// newFullPoolReconciler wires a ThinPoolLv whose data usage sits at 100%
// while a new thin LV waits to be created, and drives one Reconcile.
func reconcileFullPool(t *testing.T, vgName string, vgFreeBytes string) (ctrl.Result, error, *fakeexec.Fake, client.Client) {
	t.Helper()

	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "") // pool not active on this node: activation is a no-op
	results := []fakeexec.Result{
		// autoextend usage probe (pass 1): data 100% >= threshold.
		{ExitCode: 0, Stdout: `{"report":[{"lv":[{"lv_name":"pool-92","lv_size":"67108864","data_percent":"100.00","metadata_percent":""}]}]}`},
		// volume group free space.
		{ExitCode: 0, Stdout: `{"report":[{"vg":[{"vg_name":"` + vgName + `","vg_free":"` + vgFreeBytes + `"}]}]}`},
	}
	if vgFreeBytes != "0" {
		results = append(results,
			// lvextend the pool data LV (only called when the VG has free space).
			fakeexec.Result{ExitCode: 0, Stdout: ""},
			// post-extension size read.
			fakeexec.Result{ExitCode: 0, Stdout: "80530637"},
		)
	}
	results = append(results,
		// lvcreate for the waiting thin LV: pool threshold refusal.
		fakeexec.Result{ExitCode: 5, Stdout: "  Cannot create new thin volume, free space in thin pool " + vgName + "/pool-92 reached threshold."},
		// tail for the orphan LV scan and any remaining read-only calls.
		fakeexec.Result{ExitCode: 0, Stdout: ""},
	)
	fake.AddSequence("lvm", results...)

	pool := &v1alpha1.ThinPoolLv{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-92", Namespace: config.Namespace},
		Spec: v1alpha1.ThinPoolLvSpec{
			VgName:    vgName,
			SizeBytes: 64 * mibInternal,
			// Owned by this node, no activation to perform, no thin LVs
			// realized yet: the only work is the pending create below.
			ActiveOnNode: config.LocalNodeName,
			ThinLvs: []v1alpha1.ThinLvSpec{{
				Name:      "thin-vol-92",
				SizeBytes: 64 * mibInternal,
				Contents:  v1alpha1.ThinLvContents{ContentsType: v1alpha1.ThinLvContentsTypeEmpty},
				State:     v1alpha1.ThinLvSpecState{Name: v1alpha1.ThinLvSpecStateNameInactive},
			}},
		},
		Status: v1alpha1.ThinPoolLvStatus{
			Conditions: []metav1.Condition{{
				Type: v1alpha1.ThinPoolLvConditionAvailable, Status: metav1.ConditionTrue,
				Reason: "Test", Message: "pool exists",
			}},
		},
	}

	c := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(pool).
		WithStatusSubresource(&v1alpha1.ThinPoolLv{}).
		Build()

	r := &ThinPoolLvNodeReconciler{Client: c, Scheme: config.Scheme}
	r.autoextend = autoextend.NewManager(autoextend.DefaultConfig(), lvmPoolOps{}, lvmPoolOps{}, r)

	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "pool-92", Namespace: config.Namespace},
	})

	// The lvcreate must have been attempted: the assertions below inspect
	// what happened around it.
	fakeCalls := fake.Calls("lvm")
	var created bool
	for _, args := range fakeCalls {
		if len(args) > 0 && args[0] == "lvcreate" {
			created = true
		}
	}
	if !created {
		t.Fatalf("lvcreate was never attempted; calls: %v", fakeCalls)
	}
	return res, err, fake, c
}

func callIndexes(fake *fakeexec.Fake, verb string) []int {
	var idx []int
	for i, args := range fake.Calls("lvm") {
		if len(args) > 0 && args[0] == verb {
			idx = append(idx, i)
		}
	}
	return idx
}

// Pool full, VG has free space: the pass grows the pool BEFORE the
// lvcreate attempt and the waiting create is a bounded retry, not a hard
// error (pre-fix: the lvcreate error returned before autoextend was ever
// reached, so no lvextend call could appear at all).
func TestPoolFullExtendsBeforeCreateAndRetries(t *testing.T) {
	res, err, fake, c := reconcileFullPool(t, "vg92free", "5368709120") // 5 GiB VG free
	if err != nil {
		t.Fatalf("reconcile: %v (pool-full must not hard-error, issue #92)", err)
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > time.Minute {
		t.Errorf("RequeueAfter = %v, want a bounded retry for the waiting create", res.RequeueAfter)
	}

	extend := callIndexes(fake, "lvextend")
	if len(extend) == 0 {
		t.Fatalf("pool not extended although the VG has free space:\n%s", joinInternal(fake))
	}
	createIdx := callIndexes(fake, "lvcreate")
	if extend[0] >= createIdx[0] {
		t.Errorf("autoextend ran after lvcreate (extend call %d, create call %d):\n%s",
			extend[0], createIdx[0], joinInternal(fake))
	}
	if !strings.Contains(joinInternal(fake), "--size 80530432b") {
		t.Errorf("lvextend did not grow the pool by the policy amount (64MiB*1.2):\n%s", joinInternal(fake))
	}

	// Reality recorded through the Sink: the pool is expandable again;
	// the failed lvcreate left no status entry behind.
	fresh := &v1alpha1.ThinPoolLv{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: "pool-92", Namespace: config.Namespace}, fresh); err != nil {
		t.Fatal(err)
	}
	cond := meta.FindStatusCondition(fresh.Status.Conditions, autoextend.ConditionExpandable)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("Expandable condition = %+v, want True after a successful extension", cond)
	}
	if lv := fresh.Status.FindThinLv("thin-vol-92"); lv != nil {
		t.Errorf("failed lvcreate recorded status %+v", lv)
	}
}

// Pool full and the VG is exhausted: still no hard error - the create
// waits on the bounded requeue and the pool reports Expandable=False
// (which is what makes the ThinPoolFull Warning event land on the CR).
func TestPoolFullVgExhaustedWaitsBounded(t *testing.T) {
	res, err, fake, c := reconcileFullPool(t, "vg92full", "0")
	if err != nil {
		t.Fatalf("reconcile: %v (VG-full must not hard-error either)", err)
	}
	if res.RequeueAfter <= 0 {
		t.Errorf("RequeueAfter = %v, want bounded retry", res.RequeueAfter)
	}
	if idx := callIndexes(fake, "lvextend"); len(idx) != 0 {
		t.Errorf("lvextend called although the VG has no free space:\n%s", joinInternal(fake))
	}
	fresh := &v1alpha1.ThinPoolLv{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: "pool-92", Namespace: config.Namespace}, fresh); err != nil {
		t.Fatal(err)
	}
	cond := meta.FindStatusCondition(fresh.Status.Conditions, autoextend.ConditionExpandable)
	if cond == nil || cond.Status != metav1.ConditionFalse ||
		cond.Reason != autoextend.ConditionReasonVGFreeExhausted {
		t.Errorf("Expandable condition = %+v, want False/VGFreeExhausted", cond)
	}
}

// Unit pin for the error classification: only the pool threshold refusal
// becomes a bounded wait; anything else keeps failing the reconcile.
func TestThinPoolFullWatchPending(t *testing.T) {
	if got := thinPoolFullWatchPending(nil); got != nil {
		t.Errorf("nil error became %v", got)
	}
	watch, ok := thinPoolFullWatchPending(errors.New(thresholdError)).(*util.WatchPending)
	if !ok {
		t.Fatalf("threshold refusal not converted to WatchPending")
	}
	if watch.RequeueAfter != thinPoolFullRetry {
		t.Errorf("RequeueAfter = %v, want bounded %v", watch.RequeueAfter, thinPoolFullRetry)
	}
	other := errors.New("lvcreate: Check of volume group vg0 failed")
	if got := thinPoolFullWatchPending(other); got != other {
		t.Errorf("unrelated error became %v, want passthrough", got)
	}
}

func joinInternal(fake *fakeexec.Fake) string {
	var sb strings.Builder
	for _, args := range fake.Calls("lvm") {
		sb.WriteString(strings.Join(args, " "))
		sb.WriteString("\n")
	}
	return sb.String()
}
