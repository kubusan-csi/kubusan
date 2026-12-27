// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/internal/common/config"
)

// Issue #637: the lockd-pod re-registration escalation.  The tests
// pin both halves - the evidence bound (escalate only when an acted
// restart demonstrably did not converge, and never against a host-
// managed stack) and the deletion bound itself (NEVER a pod that is
// not this node's own lockd DaemonSet pod, never a fresh one), on the
// fake client with the provisioner's clock seam.

const (
	phantomNodeA = "node-a.ocponbm.infra-as-code.org"
	phantomNodeB = "node-b.ocponbm.infra-as-code.org"
)

// pinNodeA pins the node identity the escalation judges pod ownership
// against.
func pinNodeA(t *testing.T) {
	t.Helper()
	old := config.LocalNodeName
	config.LocalNodeName = phantomNodeA
	t.Cleanup(func() { config.LocalNodeName = old })
}

// lockdTestPod builds a kubusan-lockd pod on the given node, started
// age ago (base is the tests' fake "now"), DaemonSet-owned unless
// stray.
func lockdTestPod(name, node string, age time.Duration, base time.Time, stray bool) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: config.Namespace,
			Labels:    map[string]string{lockdComponentLabel: lockdComponentValue},
		},
		Spec: corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{
			Phase:     corev1.PodRunning,
			StartTime: &metav1.Time{Time: base.Add(-age)},
		},
	}
	if !stray {
		pod.OwnerReferences = []metav1.OwnerReference{{Kind: "DaemonSet", Name: "kubusan-lockd"}}
	}
	return pod
}

func TestDeleteOwnLockdPodOnlyOwnNode(t *testing.T) {
	pinNodeA(t)
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	c := fake.NewClientBuilder().WithScheme(config.Scheme).WithRuntimeObjects(
		[]runtime.Object{
			lockdTestPod("kubusan-lockd-own", phantomNodeA, 30*time.Minute, now, false),
			lockdTestPod("kubusan-lockd-other", phantomNodeB, 30*time.Minute, now, false),
			lockdTestPod("kubusan-lockd-stray", phantomNodeA, 30*time.Minute, now, true),
		}...,
	).Build()
	p := &HostProvisioner{Client: c, now: func() time.Time { return now }}

	got, err := p.deleteOwnLockdPod(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got != "kubusan-lockd-own" {
		t.Fatalf("deleted %q, want this node's own lockd pod", got)
	}
	// The foreign node's pod and the stray (not DaemonSet-owned)
	// pod are untouched: THE invariant under test.
	for _, name := range []string{"kubusan-lockd-other", "kubusan-lockd-stray"} {
		pods := &corev1.PodList{}
		if err := c.List(context.Background(), pods, client.InNamespace(config.Namespace)); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, item := range pods.Items {
			if item.Name == name {
				found = true
			}
			if item.Name == "kubusan-lockd-own" {
				t.Fatalf("%s survived the escalation", item.Name)
			}
		}
		if !found {
			t.Fatalf("%s must NOT have been deleted", name)
		}
	}
}

func TestDeleteOwnLockdPodRestraint(t *testing.T) {
	pinNodeA(t)
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	// A lockd pod younger than lockdPodMinAge is re-registering
	// RIGHT NOW - deleting it would undo the escalation.
	young := lockdTestPod("kubusan-lockd-young", phantomNodeA, 10*time.Second, now, false)
	c := fake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(young).Build()
	p := &HostProvisioner{Client: c, now: func() time.Time { return now }}
	if name, err := p.deleteOwnLockdPod(context.Background()); err != nil || name != "" {
		t.Fatalf("young pod: got (%q, %v), want nothing to do", name, err)
	}

	// Same pod once past the restraint window IS deletable.
	later := now.Add(lockdPodMinAge + time.Second)
	p.now = func() time.Time { return later }
	if name, err := p.deleteOwnLockdPod(context.Background()); err != nil || name != "kubusan-lockd-young" {
		t.Fatalf("aged pod: got (%q, %v), want the delete", name, err)
	}
}

func TestDeleteOwnLockdPodSkipsTerminating(t *testing.T) {
	pinNodeA(t)
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	pod := lockdTestPod("kubusan-lockd-gone", phantomNodeA, 30*time.Minute, now, false)
	pod.Finalizers = []string{"kubusan.io/test-blocker"}
	c := fake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(pod).Build()
	if err := c.Delete(context.Background(), pod); err != nil {
		t.Fatal(err) // now Terminating (finalizer holds it)
	}
	p := &HostProvisioner{Client: c, now: func() time.Time { return now }}
	if name, err := p.deleteOwnLockdPod(context.Background()); err != nil || name != "" {
		t.Fatalf("terminating pod: got (%q, %v), want nothing to do (the DaemonSet is already recreating)", name, err)
	}
}

// escalationFixture modes: how the fake restart seam treats the
// daemon's stale registrations, which is what the two escalation
// triggers read.
const (
	// escalateSame: the restart changes nothing - the same
	// lockspaces stay registered under the same foreign id (the
	// #637 stale-registration trigger).
	escalateSame = "same"
	// escalateMove: every restart re-registers under a DIFFERENT
	// wrong id - no signature repeats, so only the restart streak
	// (hostIDForceLockdAfterRestarts) can escalate.
	escalateMove = "move"
	// escalateHostManaged: the restart never acts (host-managed
	// daemons, docs/1): no escalation rung exists at all.
	escalateHostManaged = "host-managed"
)

// provisionerEscalationFixture wires the standard provisioner fixture
// for #637: reserved id 2 against a daemon registered under 1 (the
// mismatch), a restart seam behaving per mode, and a counted
// lockd-pod delete seam.
func provisionerEscalationFixture(t *testing.T, deleteErr error, mode string) (*provisionerFixture, func() int) {
	t.Helper()
	f := newProvisionerFixture(t)
	f.socket = true
	f.hostID = 2
	f.daemonIDs = map[string]int{"test-vg1": 1} // the mismatch
	deletes := 0
	f.p.restartLockStack = func() (bool, error) {
		f.restarts++
		if mode == escalateHostManaged {
			return false, nil // KubuSAN never signals host daemons
		}
		if mode == escalateMove {
			f.daemonIDs["test-vg1"] = 7 + f.restarts // wrong again, differently
		}
		// escalateSame: registrations stand untouched.
		return true, nil
	}
	f.p.deleteLockdPod = func(context.Context) (string, error) {
		deletes++
		if deleteErr != nil {
			return "", deleteErr
		}
		return "kubusan-lockd-node-a", nil
	}
	return f, func() int { return deletes }
}

func runPassAt(t *testing.T, f *provisionerFixture, at time.Time) bool {
	t.Helper()
	f.fakeNow = at
	return f.p.pass(context.Background(), logr.Discard())
}

func TestProvisionerEscalatesAfterRestartStreak(t *testing.T) {
	pinNodeA(t)
	// Registrations MOVE with every restart (never the same stale
	// signature twice): only the plain streak can escalate here.
	f, deletes := provisionerEscalationFixture(t, nil, escalateMove)
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	// Pass 1: mismatch, restart #1 (the #351 cure stays first).
	if runPassAt(t, f, t0) {
		t.Fatal("the mismatching pass must fail")
	}
	if f.restarts != 1 || deletes() != 0 {
		t.Fatalf("pass 1: restarts=%d deletes=%d, want 1 restart, no delete yet", f.restarts, deletes())
	}
	// Pass 2 (backoff 30 s later): streak 1, signature changed -> restart #2.
	if runPassAt(t, f, t0.Add(30*time.Second)) {
		t.Fatal("the mismatching pass must fail")
	}
	if f.restarts != 2 || deletes() != 0 {
		t.Fatalf("pass 2: restarts=%d deletes=%d, want 2 restarts, no delete yet", f.restarts, deletes())
	}
	// Pass 3 (backoff 60 s later): the streak crossed the threshold -
	// the escalation REPLACES the next futile restart.
	if runPassAt(t, f, t0.Add(90*time.Second)) {
		t.Fatal("the mismatching pass must fail")
	}
	if deletes() != 1 {
		t.Fatalf("pass 3: deletes=%d, want the lockd pod deleted", deletes())
	}
	if f.restarts != 2 {
		t.Fatalf("escalated pass must not also restart the pair (restarts=%d)", f.restarts)
	}
	evs := f.rec.find(EventReasonHostIDLockdPodDeleted)
	if len(evs) != 1 || evs[0].eventType != "Warning" {
		t.Fatalf("want one Warning escalation event, got %+v", evs)
	}
	if !strings.Contains(evs[0].message, "kubusan-lockd-node-a") || !strings.Contains(evs[0].message, "#637") {
		t.Errorf("escalation event must name the pod and the issue: %s", evs[0].message)
	}
	if !strings.Contains(evs[0].message, "restart-streak") {
		t.Errorf("the event must name the streak trigger: %s", evs[0].message)
	}
	// The mismatch condition now carries the escalation phrase.
	if n := len(f.mismatches); n == 0 || !strings.Contains(f.mismatches[n-1], "deleted this node's lockd pod") {
		t.Errorf("the reported verdict must carry the escalation, got %q", f.mismatches[n-1])
	}
	// Backoff: inside lockdPodDeleteBackoff NOTHING fires - neither
	// deletion nor restart.
	if runPassAt(t, f, t0.Add(90*time.Second+time.Minute)) {
		t.Fatal("the mismatching pass must fail")
	}
	if deletes() != 1 || f.restarts != 2 {
		t.Fatalf("inside the backoff: deletes=%d restarts=%d, want no action", deletes(), f.restarts)
	}
	// Past the backoff with the mismatch STILL standing, the
	// escalation re-arms (bounded repeat, not a one-shot).
	if runPassAt(t, f, t0.Add(90*time.Second+lockdPodDeleteBackoff+time.Second)) {
		t.Fatal("the mismatching pass must fail")
	}
	if deletes() != 2 {
		t.Fatalf("after the backoff: deletes=%d, want a second bounded escalation", deletes())
	}
}

func TestProvisionerEscalatesOnUnchangedStaleRegistrations(t *testing.T) {
	pinNodeA(t)
	// The restart acted but the daemon keeps the SAME lockspace under
	// the SAME foreign id - it will not give the renewal id up, and
	// waiting for the streak (or worse, the lease timeout) is what
	// issue #637 measured.  Escalate at the earliest re-check.
	f, deletes := provisionerEscalationFixture(t, nil, escalateSame)
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	if runPassAt(t, f, t0) {
		t.Fatal("the mismatching pass must fail")
	}
	if deletes() != 0 {
		t.Fatal("the first pass must still be the plain #351 restart")
	}
	if runPassAt(t, f, t0.Add(30*time.Second)) {
		t.Fatal("the mismatching pass must fail")
	}
	if deletes() != 1 {
		t.Fatalf("unchanged stale registrations: deletes=%d, want the escalation on pass 2", deletes())
	}
	evs := f.rec.find(EventReasonHostIDLockdPodDeleted)
	if len(evs) != 1 || !strings.Contains(evs[0].message, "stale-registration") {
		t.Fatalf("want the stale-registration trigger named, got %+v", evs)
	}
}

func TestProvisionerNeverEscalatesHostManagedStack(t *testing.T) {
	pinNodeA(t)
	// Host-managed daemons never act on a restart, so neither
	// trigger's precondition (an ACTED restart) can ever form.
	f, deletes := provisionerEscalationFixture(t, nil, escalateHostManaged)
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	// Ten passes over half an hour with a steady mismatch: the
	// escalation ladder does not exist on host-managed stacks
	// (docs/1 posture).
	for i := 0; i < 10; i++ {
		if runPassAt(t, f, t0.Add(time.Duration(i)*3*time.Minute)) {
			t.Fatal("a mismatching pass must fail")
		}
	}
	if deletes() != 0 {
		t.Fatalf("host-managed stack: deletes=%d, want ZERO pod deletions", deletes())
	}
	if !strings.Contains(f.mismatches[len(f.mismatches)-1], "does not restart host-managed") {
		t.Errorf("the verdict must stay the documented report-and-wait, got %q", f.mismatches[len(f.mismatches)-1])
	}
}

func TestProvisionerEscalationBacksOffOnDeleteFailure(t *testing.T) {
	pinNodeA(t)
	f, deletes := provisionerEscalationFixture(t, context.DeadlineExceeded, escalateSame)
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	runPassAt(t, f, t0) // restart #1
	runPassAt(t, f, t0.Add(30*time.Second))
	if deletes() != 1 {
		t.Fatalf("escalation must be attempted, deletes=%d", deletes())
	}
	msg := f.mismatches[len(f.mismatches)-1]
	if !strings.Contains(msg, "forcing lockd re-registration failed") {
		t.Errorf("the verdict must name the failure, got %q", msg)
	}
	// The failed attempt is backed off, not hammered per pass.
	if runPassAt(t, f, t0.Add(time.Minute)) {
		t.Fatal("the mismatching pass must fail")
	}
	if deletes() != 1 {
		t.Fatalf("delete failure must back off, deletes=%d", deletes())
	}
}
