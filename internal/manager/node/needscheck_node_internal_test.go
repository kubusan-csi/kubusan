// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"strings"
	"testing"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/node/autoextend"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// needsCheckPool builds a pool whose creation work is pinned to this
// node while the pool itself is inactive on it (dmsetup stub answers
// "no devices"): the exact shape of an activation pass.
func needsCheckPool(name, vgName string) *v1alpha1.ThinPoolLv {
	return &v1alpha1.ThinPoolLv{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec: v1alpha1.ThinPoolLvSpec{
			VgName:       vgName,
			SizeBytes:    64 * mibInternal,
			ActiveOnNode: config.LocalNodeName,
			ThinLvs: []v1alpha1.ThinLvSpec{{
				Name:      "thin-vol-" + name,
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
}

// lvchangeIssued reports the LVM activations among the recorded calls
// (every lvchange that is not a deactivation).
func lvchangeIssued(fake *fakeexec.Fake) []string {
	var out []string
	for _, args := range fake.Calls("lvm") {
		if lvmVerb(args) == "lvchange" && !containsArgPair(args, "--activate", "n") {
			out = append(out, strings.Join(stripLockdConfig(args), " "))
		}
	}
	return out
}

// Issue #165: a thin pool whose metadata carries the needs-check flag
// must never be (re-)activated through the driver's
// validation-skipping settings - that is the silent-mapping-loss shape
// of the incident (pool TransId reset to 1, mappings gone, tdata
// payload still physically present).  The node controller must refuse
// activation loudly: error the reconcile (paced retry), stamp
// Available=False/ThinPoolNeedsCheck, event the pool - and not issue a
// single activating lvchange.
func TestNeedsCheckPoolRefusesActivation(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "") // pool not active on this node at entry
	fake.AddSequence("lvm",
		// Gate 1: the lockspace comes up; gate 2: the metadata state
		// reads needs-check ("C").  No further command may target the
		// pool with activation semantics.
		fakeexec.Result{ExitCode: 0, Stdout: ""},
		fakeexec.Result{ExitCode: 0, Stdout: "twi---tzC-"},
		// tail for read-only calls around the error path.
		fakeexec.Result{ExitCode: 0, Stdout: ""},
	)

	pool := needsCheckPool("pool-nc", "vgnc")
	c := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(pool).
		WithStatusSubresource(&v1alpha1.ThinPoolLv{}).
		Build()

	rec := &capturingRecorder{}
	r := &ThinPoolLvNodeReconciler{Client: c, Scheme: config.Scheme, recorder: rec}
	r.autoextend = autoextend.NewManager(autoextend.DefaultConfig(), lvmPoolOps{}, lvmPoolOps{}, r)

	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "pool-nc", Namespace: config.Namespace},
	}); err == nil {
		t.Fatal("a needs-check pool must fail the reconcile (retried), got nil")
	}

	if issued := lvchangeIssued(fake); len(issued) != 0 {
		t.Fatalf("needs-check pool must never be activated:\n%s", strings.Join(issued, "\n"))
	}

	got := &v1alpha1.ThinPoolLv{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: "pool-nc", Namespace: config.Namespace}, got); err != nil {
		t.Fatal(err)
	}
	cond := apimeta.FindStatusCondition(got.Status.Conditions, v1alpha1.ThinPoolLvConditionAvailable)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "ThinPoolNeedsCheck" {
		t.Fatalf("Available condition = %+v, want False/ThinPoolNeedsCheck", cond)
	}

	var evented bool
	for _, e := range rec.events {
		if strings.Contains(e, "pool-nc") && strings.Contains(e, "ThinPoolNeedsCheck") {
			evented = true
		}
	}
	if !evented {
		t.Fatalf("the pool must be evented ThinPoolNeedsCheck, events: %v", rec.events)
	}
}

// The lockspace gate: with lock-start failing (lockd restart window),
// the pool activation is deferred without touching LVM for it - an
// lvchange through the lockspace-down window is the incident's
// takeover shape (issue #165).
func TestNeedsCheckPoolWaitsForLockspace(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "") // pool not active on this node at entry
	fake.AddSequence("lvm",
		// Gate 1 fails: lockspace not up.
		fakeexec.Result{ExitCode: 5, Stdout: "VG nc not started. VG lock skipped: lock start in progress."},
		// tail for read-only calls on the deferred path.
		fakeexec.Result{ExitCode: 0, Stdout: ""},
	)

	pool := needsCheckPool("pool-nc2", "vgnc2")
	c := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(pool).
		WithStatusSubresource(&v1alpha1.ThinPoolLv{}).
		Build()

	r := &ThinPoolLvNodeReconciler{Client: c, Scheme: config.Scheme, recorder: &capturingRecorder{}}
	r.autoextend = autoextend.NewManager(autoextend.DefaultConfig(), lvmPoolOps{}, lvmPoolOps{}, r)

	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "pool-nc2", Namespace: config.Namespace},
	}); err != nil {
		t.Fatalf("deferral is not an error, got %v", err)
	}

	if issued := lvchangeIssued(fake); len(issued) != 0 {
		t.Fatalf("no lvchange while the lockspace is not up:\n%s", strings.Join(issued, "\n"))
	}
}
