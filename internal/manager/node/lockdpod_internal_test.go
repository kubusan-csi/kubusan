// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"strconv"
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
// pin both halves - the phantom-lease evidence parser (what justifies
// deleting the pod) and the deletion bound itself (NEVER a pod that
// is not this node's own lockd DaemonSet pod, never a fresh one), on
// the fake client with the provisioner's clock seam.

const (
	phantomNodeA = "node-a.ocponbm.infra-as-code.org"
	phantomNodeB = "node-b.ocponbm.infra-as-code.org"
)

// pinNodeA pins the node identity the escalation judges pod ownership
// and lease owners against.
func pinNodeA(t *testing.T) {
	t.Helper()
	old := config.LocalNodeName
	config.LocalNodeName = phantomNodeA
	t.Cleanup(func() { config.LocalNodeName = old })
}

func lockdLeaseDump(ownID, otherID int) string {
	return "VG test-vg1 lock_type=sanlock Qe0LHx-8GdP-KC0a-b1fM-example\n" +
		"  LS 1766000000 sanlock lvm_test--vg1 lock_start_count 1 lock_start_pid 4242\n" +
		"  Lock 5767162215664671181 lvm_test--vg1_lv1 mode local_ex\n" +
		"    Owner " + phantomNodeA + " host_id " + itoa(ownID) + " LV lv1 mode w\n" +
		"  Lock 5767162215664671182 lvm_test--vg1_lv2 mode local_ex\n" +
		"    Owner " + phantomNodeB + " host_id " + itoa(otherID) + " LV lv2 mode w\n" +
		"GLOBAL\n" +
		"  Lock 1468... global mode local_ex\n" +
		"    Owner none host_id 0 LV - mode -\n"
}

func itoa(i int) string { return strconv.Itoa(i) }

func TestParseLockctlLeaseOwners(t *testing.T) {
	dump := lockdLeaseDump(1, 3) +
		"    Owner malformed host_id notanumber LV lvX mode w\n" +
		"    Owner\n" +
		"  not an owner line at all\n"
	owners, ids := parseLockctlLeaseOwners(dump)
	if len(owners) != 2 || owners[0] != phantomNodeA || ids[0] != 1 ||
		owners[1] != phantomNodeB || ids[1] != 3 {
		t.Fatalf("unexpected owners/ids: %v / %v", owners, ids)
	}
}

func TestOwnsForeignIDLease(t *testing.T) {
	pinNodeA(t)
	// This node's name on a lease under an id that is NOT the
	// reserved one is the #637 phantom; the reserved id, or a
	// FOREIGN node's mismatch, are not (docs/14 invariant 2 - a
	// foreign lease is that node's own self-heal to run).
	if !ownsForeignIDLease(lockdLeaseDump(1, 3), 2) {
		t.Error("a lease of this node under id 1 with id 2 reserved must read as the phantom")
	}
	if ownsForeignIDLease(lockdLeaseDump(2, 3), 2) {
		t.Error("this node's leases under the RESERVED id are not the phantom")
	}
	if ownsForeignIDLease(lockdLeaseDump(2, 9), 2) {
		t.Error("a foreign node's mismatching lease must not escalate THIS node (its own provisioner heals it)")
	}
	if ownsForeignIDLease("", 2) {
		t.Error("the empty dump can carry no phantom")
	}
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

// provisionerEscalationFixture wires the provisioner fixture with the
// #637 seams: a counted lockd-pod delete and a canned lease dump.
func provisionerEscalationFixture(t *testing.T, deleteErr error) (*provisionerFixture, func() int) {
	t.Helper()
	f := newProvisionerFixture(t)
	f.socket = true
	f.hostID = 2
	f.daemonIDs = map[string]int{"test-vg1": 1} // the mismatch
	f.restartActs = true                        // KubuSAN-managed pair
	deletes := 0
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
	f, deletes := provisionerEscalationFixture(t, nil)
	// No phantom in the dump: only the streak drives the escalation.
	f.p.leaseDump = func() (string, error) { return lockdLeaseDump(2, 3), nil }
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	// Pass 1: mismatch, restart #1 (the #351 cure stays first).
	if runPassAt(t, f, t0) {
		t.Fatal("the mismatching pass must fail")
	}
	if f.restarts != 1 || deletes() != 0 {
		t.Fatalf("pass 1: restarts=%d deletes=%d, want 1 restart, no delete yet", f.restarts, deletes())
	}
	// Pass 2 (backoff 30 s later): streak 1, no phantom -> restart #2.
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

func TestProvisionerEscalatesOnPhantomLeaseEvidence(t *testing.T) {
	pinNodeA(t)
	f, deletes := provisionerEscalationFixture(t, nil)
	// The daemon's OWN dump names this node on a live lease under
	// the old id 1 while id 2 is reserved: the direct #637 evidence
	// escalates after a single acted restart, skipping the streak.
	f.p.leaseDump = func() (string, error) { return lockdLeaseDump(1, 3), nil }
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
		t.Fatalf("phantom evidence: deletes=%d, want the escalation on pass 2", deletes())
	}
	evs := f.rec.find(EventReasonHostIDLockdPodDeleted)
	if len(evs) != 1 || !strings.Contains(evs[0].message, "phantom-lease") {
		t.Fatalf("want the phantom-lease trigger named, got %+v", evs)
	}
}

func TestProvisionerNeverEscalatesHostManagedStack(t *testing.T) {
	pinNodeA(t)
	f, deletes := provisionerEscalationFixture(t, nil)
	f.restartActs = false // host-managed daemons: never signaled, never churned
	f.p.leaseDump = func() (string, error) { return lockdLeaseDump(1, 3), nil }
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	// Ten passes over half an hour, phantom evidence and all: a
	// host-managed stack has NO acted restart, so the escalation
	// ladder does not exist there (docs/1 posture).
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
	f, deletes := provisionerEscalationFixture(t, context.DeadlineExceeded)
	f.p.leaseDump = func() (string, error) { return lockdLeaseDump(1, 3), nil }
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
