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
//
// The v0.17.0-beta ocp4bm UAT adds the third leg: the assigned node must
// ACTIVATE the pool for pending creation work, because the usage probe
// and lvextend only work against an active pool. These tests start with
// the pool inactive on the node, so the recorded call sequence now opens
// with the on-demand activation.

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
	fake.Add("dmsetup", 0, "") // pool not active on this node at entry
	results := []fakeexec.Result{
		// Issue #165 activation gates: lockspace up first, then the
		// needs-check state of the pool (clean here), then the
		// pre-activation metadata read (unverifiable tail answer ->
		// proceed, matching these tests' focus).
		{ExitCode: 0, Stdout: ""},
		{ExitCode: 0, Stdout: "twi---tz--"},
		{ExitCode: 0, Stdout: ""},
		// On-demand activation of the pool for the pinned creation.
		{ExitCode: 0, Stdout: ""},
		// autoextend usage probe (pass 1): data 100% >= threshold.
		{ExitCode: 0, Stdout: `{"report":[{"lv":[{"lv_name":"pool-92","lv_size":"67108864","data_percent":"100.00","metadata_percent":""}]}]}`},
		// volume group free space.
		{ExitCode: 0, Stdout: `{"report":[{"vg":[{"vg_name":"` + vgName + `","vg_free":"` + vgFreeBytes + `","vg_size":"10737418240"}]}]}`},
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
		if lvmVerb(args) == "lvcreate" {
			created = true
		}
	}
	if !created {
		t.Fatalf("lvcreate was never attempted; calls: %v", fakeCalls)
	}
	// The node entered with an inactive pool, so the pass must begin
	// with the on-demand pool activation -- before the usage probe
	// (which needs an active pool to measure) and before the lvcreate.
	if idx := activationCallIndexes(fake); len(idx) == 0 {
		t.Fatalf("pool never activated although the create pinned it to this node:\n%s", joinInternal(fake))
	}
	// The activation established this node as the owner.
	fresh := &v1alpha1.ThinPoolLv{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: "pool-92", Namespace: config.Namespace}, fresh); err != nil {
		t.Fatal(err)
	}
	if fresh.Status.ActiveOnNode != config.LocalNodeName {
		t.Errorf("Status.ActiveOnNode = %q after on-demand activation, want %q",
			fresh.Status.ActiveOnNode, config.LocalNodeName)
	}
	return res, err, fake, c
}

// activationCallIndexes lists the lvm calls activating the pool
// ("lvchange ... --activate ey ...").
func activationCallIndexes(fake *fakeexec.Fake) []int {
	var idx []int
	for i, args := range fake.Calls("lvm") {
		if lvmVerb(args) == "lvchange" && !containsArgPair(args, "--activate", "n") {
			idx = append(idx, i)
		}
	}
	return idx
}

// stripLockdConfig removes the injected "--config <block>" pair that
// commands.Lvm() carries after the verb, so Contains-style assertions
// describe the driver's LVM invocation itself.
func stripLockdConfig(args []string) []string {
	stripped := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if args[i] == "--config" && i+1 < len(args) {
			i++
			continue
		}
		stripped = append(stripped, args[i])
	}
	return stripped
}

// lvmVerb returns the LVM verb of a recorded command.  commands.Lvm()
// injects a --config block directly after the verb; the skip branch
// keeps the helper honest for either order.
func lvmVerb(args []string) string {
	if len(args) >= 3 && args[0] == "--config" {
		return args[2]
	}
	if len(args) > 0 {
		return args[0]
	}
	return ""
}

func containsArgPair(args []string, flag, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

func callIndexes(fake *fakeexec.Fake, verb string) []int {
	var idx []int
	for i, args := range fake.Calls("lvm") {
		if lvmVerb(args) == verb {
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
	if act := activationCallIndexes(fake); act[0] >= extend[0] {
		t.Errorf("pool activated only after the lvextend (activation call %d, extend call %d):\n%s",
			act[0], extend[0], joinInternal(fake))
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
		sb.WriteString(strings.Join(stripLockdConfig(args), " "))
		sb.WriteString("\n")
	}
	return sb.String()
}

// Deterministic OCP repro from the v0.17.0-beta UAT: a volume was
// filled past the autoextend threshold while its writer pod ran; the pod
// left, the node controller deactivated the thin LV and the pool; then a
// snapshot was requested. Pre-fix, the snapshot lvcreate fired against
// the inactive pool: LVM refused with the issue #92 threshold error, the
// autoextend pass skipped the pool because usage is not measurable while
// inactive, and the bounded retry livelocked forever (VolumeSnapshot
// never ready). The fix activates the pool for creation work pinned to
// this node, so the SAME pass measures, extends and completes the
// snapshot. This test pins that convergence: activation -> extend ->
// lvcreate --snapshot succeeds -> thin LV recorded, no retry pending.
func TestSnapshotOnDeactivatedPoolActivatesExtendsAndConverges(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "") // pool not active on this node at entry
	fake.AddSequence("lvm",
		// Issue #165 activation gates: lockspace must be up first, then
		// the pool's metadata state is read (clean here), then the
		// pre-activation metadata read (unverifiable tail answer ->
		// proceed, matching this test's focus).
		fakeexec.Result{ExitCode: 0, Stdout: ""},
		fakeexec.Result{ExitCode: 0, Stdout: "twi---tz--"},
		fakeexec.Result{ExitCode: 0, Stdout: ""},
		// On-demand activation of the pool for the pinned snapshot create.
		fakeexec.Result{ExitCode: 0, Stdout: ""},
		// usage probe on the now-active pool: data at 100%.
		fakeexec.Result{ExitCode: 0, Stdout: `{"report":[{"lv":[{"lv_name":"pool-f5","lv_size":"67108864","data_percent":"100.00","metadata_percent":""}]}]}`},
		// volume group free space.
		fakeexec.Result{ExitCode: 0, Stdout: `{"report":[{"vg":[{"vg_name":"vgf5","vg_free":"5368709120","vg_size":"10737418240"}]}]}`},
		// lvextend the pool data LV.
		fakeexec.Result{ExitCode: 0, Stdout: ""},
		// post-extension size read.
		fakeexec.Result{ExitCode: 0, Stdout: "80530637"},
		// snapshot lvcreate: succeeds on the active, extended pool.
		fakeexec.Result{ExitCode: 0, Stdout: ""},
		// LvmSize of the snapshot LV after the create.
		fakeexec.Result{ExitCode: 0, Stdout: "536870912"},
		// tail for the orphan LV scan.
		fakeexec.Result{ExitCode: 0, Stdout: ""},
	)

	pool := &v1alpha1.ThinPoolLv{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-f5", Namespace: config.Namespace},
		Spec: v1alpha1.ThinPoolLvSpec{
			VgName:       "vgf5",
			SizeBytes:    64 * mibInternal,
			ActiveOnNode: config.LocalNodeName,
			ThinLvs: []v1alpha1.ThinLvSpec{
				{
					// source volume LV: created earlier, quiet (its pod left;
					// the pool and this LV are deactivated).
					Name:      "thin-vol-f5src",
					SizeBytes: 64 * mibInternal,
					Contents:  v1alpha1.ThinLvContents{ContentsType: v1alpha1.ThinLvContentsTypeEmpty},
					State:     v1alpha1.ThinLvSpecState{Name: v1alpha1.ThinLvSpecStateNameInactive},
				},
				{
					// the pending snapshot create (no Status entry).
					Name:     "thin-snap-f5",
					ReadOnly: true,
					Binding:  "snapshot-ns/snapshot-f5",
					Contents: v1alpha1.ThinLvContents{
						ContentsType: v1alpha1.ThinLvContentsTypeSnapshot,
						Snapshot: &v1alpha1.ThinLvContentsSnapshot{
							SourceThinLvName: "thin-vol-f5src",
						},
					},
					State: v1alpha1.ThinLvSpecState{Name: v1alpha1.ThinLvSpecStateNameInactive},
				},
			},
		},
		Status: v1alpha1.ThinPoolLvStatus{
			Conditions: []metav1.Condition{{
				Type: v1alpha1.ThinPoolLvConditionAvailable, Status: metav1.ConditionTrue,
				Reason: "Test", Message: "pool exists",
			}},
			ThinLvs: []v1alpha1.ThinLvStatus{{
				Name:      "thin-vol-f5src",
				SizeBytes: 64 * mibInternal,
				State:     v1alpha1.ThinLvStatusState{Name: v1alpha1.ThinLvStatusStateNameInactive},
			}},
		},
	}

	c := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(pool).
		WithStatusSubresource(&v1alpha1.ThinPoolLv{}).
		Build()

	r := &ThinPoolLvNodeReconciler{
		Client: c, Scheme: config.Scheme,
		// no LV is actually active here and none is requested active
		pathExistsOnHost: func(string) (bool, error) { return false, nil },
	}
	r.autoextend = autoextend.NewManager(autoextend.DefaultConfig(), lvmPoolOps{}, lvmPoolOps{}, r)

	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "pool-f5", Namespace: config.Namespace},
	})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	// Convergence, not a retry storm: no 10 s threshold-refusal requeue,
	// only the routine autoextend poll remains.
	if res.RequeueAfter == thinPoolFullRetry {
		t.Errorf("RequeueAfter = %v: the snapshot create still waits on the pool-full retry", res.RequeueAfter)
	}

	// Order pin: activate -> probe/extend -> snapshot create.
	act := activationCallIndexes(fake)
	if len(act) == 0 {
		t.Fatalf("pool never activated:\n%s", joinInternal(fake))
	}
	extend := callIndexes(fake, "lvextend")
	if len(extend) == 0 {
		t.Fatalf("pool never extended although the VG has free space:\n%s", joinInternal(fake))
	}
	createIdx := callIndexes(fake, "lvcreate")
	if len(createIdx) == 0 {
		t.Fatalf("lvcreate never attempted:\n%s", joinInternal(fake))
	}
	if act[0] >= extend[0] || extend[0] >= createIdx[0] {
		t.Errorf("want activation < extend < lvcreate, got %d / %d / %d:\n%s",
			act[0], extend[0], createIdx[0], joinInternal(fake))
	}
	var snapshotCreate bool
	for _, args := range fake.Calls("lvm") {
		for _, a := range args {
			if a == "--snapshot" {
				snapshotCreate = true
			}
		}
	}
	if !snapshotCreate {
		t.Errorf("lvcreate was not a snapshot create:\n%s", joinInternal(fake))
	}

	// Reality recorded: the snapshot LV exists (inactive, sized) and the
	// pool is claimed by this node through the regular activation stamp.
	fresh := &v1alpha1.ThinPoolLv{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: "pool-f5", Namespace: config.Namespace}, fresh); err != nil {
		t.Fatal(err)
	}
	snapLv := fresh.Status.FindThinLv("thin-snap-f5")
	if snapLv == nil || snapLv.SizeBytes != 536870912 {
		t.Errorf("snapshot thin LV status = %+v, want recorded with size 536870912", snapLv)
	}
	if fresh.Status.ActiveOnNode != config.LocalNodeName {
		t.Errorf("Status.ActiveOnNode = %q, want %q", fresh.Status.ActiveOnNode, config.LocalNodeName)
	}
	if cond := meta.FindStatusCondition(fresh.Status.Conditions, v1alpha1.ThinPoolLvConditionActive); cond == nil ||
		cond.Status != metav1.ConditionTrue {
		t.Errorf("Active condition = %+v, want True after on-demand activation", cond)
	}
}
