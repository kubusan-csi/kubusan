// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/manager/common/storageplan"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// The issue #491 self-heal is tested through the reconciler's command
// seams: what matters is WHICH registered lockspaces get cleared (only
// ghosts - gone here AND unseen in every fresh report), that a lock
// any live node sees is never touched, that a -218-class verb failure
// heals and retries instead of wedging, and that every path is bounded
// per pass.

// staleGhostFixture wires a reconciler whose lockspace dump reports
// managed + ghosts; goneHers lists the names vgReadGone confirms as
// gone, clearErr makes every clear attempt fail.
type staleGhostFixture struct {
	dumpOnce   *string // dump for the first (pre-flight) query only, when set
	dump       string  // dump for every other query
	goneHere   map[string]bool
	readErr    map[string]error
	clearErr   error
	clearCalls []string
	lvmCalls   []string
	lvmErrs    []string // canned vgcreate failures, consumed per call
	restartErr error
	restarts   int
	fake       *record.FakeRecorder
}

func (f *staleGhostFixture) reconciler() *KubuSanStorageNodeReconciler {
	f.fake = record.NewFakeRecorder(32)
	dumpCalls := 0
	return &KubuSanStorageNodeReconciler{
		Recorder: f.fake,
		lvm: func(args ...string) (commands.Output, error) {
			f.lvmCalls = append(f.lvmCalls, strings.Join(args, " "))
			if args[0] != "vgcreate" {
				return commands.Output{}, nil
			}
			if len(f.lvmErrs) > 0 {
				msg := f.lvmErrs[0]
				f.lvmErrs = f.lvmErrs[1:]
				return commands.Output{Stderr: []byte(msg)}, fmt.Errorf("exit code 5: %s", msg)
			}
			return commands.Output{}, nil
		},
		lvmUnscoped: func(args ...string) (commands.Output, error) { return commands.Output{}, nil },
		runHost:     (&lvmRecorder{}).runHost,
		importDevices: func(vg string) (commands.Output, error) {
			return commands.Output{}, nil
		},
		lockspaceDump: func() (string, error) {
			dumpCalls++
			if dumpCalls == 1 && f.dumpOnce != nil {
				return *f.dumpOnce, nil
			}
			return f.dump, nil
		},
		vgReadGone: func(vg string) (bool, error) {
			if err, bad := f.readErr[vg]; bad {
				return false, err
			}
			return f.goneHere[vg], nil
		},
		clearStaleVG: func(vg string) error {
			f.clearCalls = append(f.clearCalls, vg)
			return f.clearErr
		},
		restartLocks: func() (bool, error) {
			f.restarts++
			return true, f.restartErr
		},
	}
}

func (f *staleGhostFixture) events() []string {
	var out []string
	for {
		select {
		case e := <-f.fake.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

// freshNodes builds status.nodes entries observed "now" (fresh by
// storageplan.FreshWindow).
func freshNodes(entries ...v1alpha1.NodeStorageState) []v1alpha1.NodeStorageState {
	for i := range entries {
		entries[i].ObservedAt = metav1.Now()
	}
	return entries
}

const ghostDump = `VG kubusan-vg lock_type=sanlock ABCdef-uuid
 LS sanlock lvm_kubusan-vg
VG test-vg1 lock_type=sanlock XYZ789-uuid
 LS sanlock lvm_test-vg1
`

func vgCreateActions() []storageplan.Action {
	return []storageplan.Action{{Kind: storageplan.ActionVGCreate, WWID: "6001405aaaa"}}
}

func sPtr(s string) *string { return &s }

func TestGlobalLockFailure(t *testing.T) {
	hit := func(s string) bool { return globalLockFailure(commands.Output{Stderr: []byte(s)}) }
	if !hit("  vgcreate failed: Global lock failed: error -218") {
		t.Error("the lab's exact answer must match")
	}
	if !hit("Global lock failed: check that global lockspace is started") {
		t.Error("the #370 spelling shares the prefix and may match")
	}
	if !hit("sanlock cmd_acquire invalid lockspace -28") {
		t.Error("sanlock's invalid-lockspace shape must match")
	}
	if hit("  Volume group \"x\" already exists") || hit("lvmlockd is not running") {
		t.Error("ordinary answers must NOT match the global-lock class")
	}
}

func TestLockspaceDumpVGs(t *testing.T) {
	got := lockspaceDumpVGs(ghostDump + "VG GLOBAL lock_type=global\nVG test-vg1 dup\nVG bad/name skip\nVG -nope skip\nLK VG un ver 0\n")
	want := "kubusan-vg test-vg1"
	if strings.Join(got, " ") != want {
		t.Errorf("got %q, want %q", strings.Join(got, " "), want)
	}
	// The older single-line spelling (pre-#138 hosts).
	got = lockspaceDumpVGs("VG old lockspace lock_start sanlock\n")
	if len(got) != 1 || got[0] != "old" {
		t.Errorf("old spelling: got %v", got)
	}
	if lockspaceDumpVGs("") != nil {
		t.Error("empty dump lists nothing")
	}
}

// Stale lockspace detected -> cleanup invoked -> success event, and
// the pending vgcreate proceeds: the pre-flight sweep catches the
// poison before the first verb can eat it.
func TestSetupPreflightClearsStaleGhost(t *testing.T) {
	f := &staleGhostFixture{
		dump:     ghostDump,
		goneHere: map[string]bool{"test-vg1": true}, // kubusan-vg reads fine
	}
	r := f.reconciler()
	cr := setupCR(v1alpha1.StorageDevice{WWID: "6001405aaaa"})
	cr.Status.Nodes = freshNodes(v1alpha1.NodeStorageState{Name: "n1"})

	if msg := r.runSetupActions(context.Background(), cr, vgCreateActions()); msg != "" {
		t.Fatalf("setup must proceed after clearing the ghost, got %q", msg)
	}
	if strings.Join(f.clearCalls, ",") != "test-vg1" {
		t.Errorf("only the ghost may be cleared, got %v", f.clearCalls)
	}
	events := strings.Join(f.events(), "\n")
	if !strings.Contains(events, "Normal StaleLockspaceCleared") || !strings.Contains(events, "test-vg1") {
		t.Errorf("success event naming the ghost missing:\n%s", events)
	}
	if strings.Contains(events, "Warning") {
		t.Errorf("no Warning expected on the clean heal:\n%s", events)
	}
}

// A -218 on the verb itself (ghost appeared after the pre-flight, or
// an unguarded path): the verb-level heal sweeps, clears, retries once
// and the retry succeeds.
func TestSetupVerbHeals218AndRetries(t *testing.T) {
	f := &staleGhostFixture{
		dumpOnce: sPtr(""), // pre-flight: daemon knows nothing yet
		dump:     ghostDump,
		goneHere: map[string]bool{"test-vg1": true},
		lvmErrs:  []string{"  Global lock failed: error -218"}, // first vgcreate only
	}
	r := f.reconciler()
	cr := setupCR(v1alpha1.StorageDevice{WWID: "6001405aaaa"})
	cr.Status.Nodes = freshNodes(v1alpha1.NodeStorageState{Name: "n1"})

	if msg := r.runSetupActions(context.Background(), cr, vgCreateActions()); msg != "" {
		t.Fatalf("the -218 must heal and the retry succeed, got %q", msg)
	}
	if strings.Join(f.clearCalls, ",") != "test-vg1" {
		t.Errorf("ghost must be cleared once, got %v", f.clearCalls)
	}
	var vgcreates int
	for _, c := range f.lvmCalls {
		if strings.HasPrefix(c, "vgcreate") {
			vgcreates++
		}
	}
	if vgcreates != 2 {
		t.Errorf("one failure + one retry expected, got %d vgcreate calls: %v", vgcreates, f.lvmCalls)
	}
	events := strings.Join(f.events(), "\n")
	if !strings.Contains(events, "Normal StaleLockspaceCleared") {
		t.Errorf("success event missing:\n%s", events)
	}
}

// Live foreign lock -> NO cleanup, keeps waiting, distinct reason.
func TestSetupLiveForeignLockspaceNeverCleared(t *testing.T) {
	t.Run("readable on this node", func(t *testing.T) {
		f := &staleGhostFixture{
			dump:     ghostDump,
			goneHere: map[string]bool{}, // nothing is gone; both readable
			lvmErrs:  []string{"  Global lock failed: error -218", "  Global lock failed: error -218"},
		}
		r := f.reconciler()
		cr := setupCR(v1alpha1.StorageDevice{WWID: "6001405aaaa"})
		cr.Status.Nodes = freshNodes(v1alpha1.NodeStorageState{Name: "n1"})

		msg := r.runSetupActions(context.Background(), cr, vgCreateActions())
		if msg == "" {
			t.Fatal("a failure the heal may not touch must still fail the pass")
		}
		if len(f.clearCalls) != 0 {
			t.Errorf("readable VGs must never be cleared: %v", f.clearCalls)
		}
		if f.restarts != 0 {
			t.Errorf("no restart without a cleared ghost: %d", f.restarts)
		}
		if !strings.Contains(msg, "live volume group") {
			t.Errorf("failure must name the live-VG refusal, got %q", msg)
		}
		events := strings.Join(f.events(), "\n")
		if !strings.Contains(events, "Warning StaleLockspaceRefused") {
			t.Errorf("distinct refusal event missing:\n%s", events)
		}
	})

	t.Run("fresh report elsewhere sees its PVs", func(t *testing.T) {
		f := &staleGhostFixture{
			dump:     ghostDump,
			goneHere: map[string]bool{"test-vg1": true}, // gone HERE...
			lvmErrs:  []string{"  Global lock failed: error -218", "  Global lock failed: error -218"},
		}
		r := f.reconciler()
		cr := setupCR(v1alpha1.StorageDevice{WWID: "6001405aaaa"})
		// ... but node n2 fresh-sees PVs owned by exactly that VG.
		cr.Status.Nodes = freshNodes(
			v1alpha1.NodeStorageState{Name: "n1"},
			v1alpha1.NodeStorageState{
				Name:      "n2",
				DeviceVGs: []v1alpha1.DeviceVG{{WWID: "6001405cccc", VgName: "test-vg1"}},
			})

		msg := r.runSetupActions(context.Background(), cr, vgCreateActions())
		if msg == "" {
			t.Fatal("a foreign live VG must not let the pass succeed on a -218")
		}
		if len(f.clearCalls) != 0 {
			t.Errorf("a VG any fresh report claims must never be cleared: %v", f.clearCalls)
		}
		if !strings.Contains(msg, "live foreign VG") {
			t.Errorf("failure must name the cross-node evidence, got %q", msg)
		}
		events := strings.Join(f.events(), "\n")
		if !strings.Contains(events, "Warning StaleLockspaceRefused") || !strings.Contains(events, "n2") {
			t.Errorf("refusal event naming the reporting node missing:\n%s", events)
		}
	})

	t.Run("unreadable state is unknown not gone", func(t *testing.T) {
		f := &staleGhostFixture{
			dump:     ghostDump,
			readErr:  map[string]error{"test-vg1": errors.New("I/O error reading label")},
			lvmErrs:  []string{"  Global lock failed: error -218", "  Global lock failed: error -218"},
			goneHere: map[string]bool{},
		}
		r := f.reconciler()
		cr := setupCR(v1alpha1.StorageDevice{WWID: "6001405aaaa"})
		cr.Status.Nodes = freshNodes(v1alpha1.NodeStorageState{Name: "n1"})
		if msg := r.runSetupActions(context.Background(), cr, vgCreateActions()); msg == "" {
			t.Fatal("an unknown VG state must fail the pass, not clear")
		}
		if len(f.clearCalls) != 0 {
			t.Errorf("unknown is never permission to destroy: %v", f.clearCalls)
		}
	})
}

// The managed VG's own name can be the ghost (re-used LUN from an
// install that used the same VG name) - and the VgVisible safety net
// keeps it alive the moment any fresh node sees the VG.
func TestSetupManagedNameGhostSafety(t *testing.T) {
	f := &staleGhostFixture{
		dump:     ghostDump,
		goneHere: map[string]bool{"test-vg1": true, "kubusan-vg": true},
		lvmErrs:  []string{"  Global lock failed: error -218", "  Global lock failed: error -218"},
	}
	r := f.reconciler()
	cr := setupCR(v1alpha1.StorageDevice{WWID: "6001405aaaa"})
	cr.Status.Nodes = freshNodes(
		v1alpha1.NodeStorageState{Name: "n1"},
		v1alpha1.NodeStorageState{Name: "n2", VgVisible: true}) // the VG exists elsewhere!

	msg := r.runSetupActions(context.Background(), cr, vgCreateActions())
	if msg == "" {
		t.Fatal("the -218 still fails the pass")
	}
	for _, c := range f.clearCalls {
		if c == "kubusan-vg" {
			t.Errorf("the managed VG is visible on a fresh report - never clear it: %v", f.clearCalls)
		}
	}
	// The test-vg1 ghost itself is still cleared (unseen everywhere).
	var sawGhost bool
	for _, c := range f.clearCalls {
		if c == "test-vg1" {
			sawGhost = true
		}
	}
	if !sawGhost {
		t.Errorf("ghost test-vg1 should still be cleared, got %v", f.clearCalls)
	}
	// A blocked verdict also forbids the restart escalation, even
	// though the sweep cleared the other ghost.
	if f.restarts != 0 {
		t.Errorf("no lock-stack restart while a live VG is blocked: %d", f.restarts)
	}
	if !strings.Contains(msg, "kubusan-vg") || !strings.Contains(msg, "not clearing") {
		t.Errorf("failure must name the managed-VG refusal, got %q", msg)
	}
	events := strings.Join(f.events(), "\n")
	if !strings.Contains(events, "Warning StaleLockspaceRefused") || !strings.Contains(events, "kubusan-vg") {
		t.Errorf("refusal event for the managed VG missing:\n%s", events)
	}
}

// Cleanup failure -> bounded retries WITH events: exactly one clear
// attempt per ghost per heal (pre-flight + triggered = 2 per pass),
// a Warning event per failure, the -218 message carrying the failed
// verdict and the cure - and a second pass that behaves identically
// (level-triggered, still bounded).  No restart here: the dump also
// lists kubusan-vg READABLE on this node, a forbidden verdict that
// forbids the lock-stack restart (it would take that live VG's
// lockspace down too); the failed clear alone escalating is the next
// test.
func TestSetupStaleGhostClearFailureBounded(t *testing.T) {
	f := &staleGhostFixture{
		dump:     ghostDump,
		goneHere: map[string]bool{"test-vg1": true},
		clearErr: errors.New("lvmlockctl --drop test-vg1: connection refused"),
		lvmErrs: []string{
			"  Global lock failed: error -218", "  Global lock failed: error -218",
			"  Global lock failed: error -218", "  Global lock failed: error -218",
		},
	}
	r := f.reconciler()
	cr := setupCR(v1alpha1.StorageDevice{WWID: "6001405aaaa"})
	cr.Status.Nodes = freshNodes(v1alpha1.NodeStorageState{Name: "n1"})

	msg := r.runSetupActions(context.Background(), cr, vgCreateActions())
	if msg == "" {
		t.Fatal("a failing cure must not fake success")
	}
	if len(f.clearCalls) != 2 {
		t.Errorf("bounded: one attempt per heal (pre-flight + triggered), got %v", f.clearCalls)
	}
	if f.restarts != 0 {
		t.Errorf("no lock-stack restart while the readable kubusan-vg forbids it: %d", f.restarts)
	}
	events := strings.Join(f.events(), "\n")
	if strings.Count(events, "Warning StaleLockspaceClearFailed") != 2 {
		t.Errorf("one Warning per failed attempt expected:\n%s", events)
	}
	if !strings.Contains(msg, "lvmlockctl --drop") || !strings.Contains(msg, "issue #491") {
		t.Errorf("the failure must carry the failed-clear verdict and the cure per the issue, got %q", msg)
	}
	// Second pass (the reconcile loop's retry): same bound, no drift.
	if msg2 := r.runSetupActions(context.Background(), cr, vgCreateActions()); msg2 == "" {
		t.Fatal("still failing, still reported")
	}
	if len(f.clearCalls) != 4 {
		t.Errorf("second pass must stay bounded the same way, got %v", f.clearCalls)
	}
	if f.restarts != 0 {
		t.Errorf("second pass stays forbidden too, got %d restarts", f.restarts)
	}
}

// The incident's exact shape end-to-end (real dump strings, hyphenated
// ghost): the clear "succeeds" but the post-verification inside
// clearStaleGhostVG catches the daemon still listing the ghost and
// returns an error - a FAILED clear is no forbidden verdict, so the
// pass must still escalate exactly once to a lock-stack restart
// (before the fix this state wedged forever).
func TestSetupFalseSuccessClearStillEscalates(t *testing.T) {
	f := &staleGhostFixture{
		dump:     "VG ghostsrc-vg lock_type=sanlock ABCdef-uuid\n LS sanlock lvm_ghostsrc-vg\n",
		goneHere: map[string]bool{"ghostsrc-vg": true},
		clearErr: errors.New("lvmlockd still lists the lockspace ghostsrc-vg after the clear commands answered success: the ghost is not gone"),
		lvmErrs:  []string{"  Global lock failed: error -218", "  Global lock failed: error -218"},
	}
	r := f.reconciler()
	cr := setupCR(v1alpha1.StorageDevice{WWID: "6001405aaaa"})
	cr.Status.Nodes = freshNodes(v1alpha1.NodeStorageState{Name: "n1"})

	msg := r.runSetupActions(context.Background(), cr, vgCreateActions())
	if msg == "" {
		t.Fatal("a ghost that survives the clear must fail the pass")
	}
	if f.restarts != 1 {
		t.Errorf("the false-success clear must escalate exactly once, got %d", f.restarts)
	}
	if !strings.Contains(msg, "restarted the KubuSAN lock stack") ||
		!strings.Contains(msg, "still lists the lockspace ghostsrc-vg") {
		t.Errorf("failure must report the escalation AND which ghost resisted, got %q", msg)
	}
	events := strings.Join(f.events(), "\n")
	if !strings.Contains(events, "Warning StaleLockspaceClearFailed") ||
		!strings.Contains(events, "Normal StaleLockspaceLockStackRestarted") {
		t.Errorf("failed-clear Warning plus restart event expected:\n%s", events)
	}
}

// Clearing helped but the daemon keeps refusing the global lock even
// though its dump is clean now (the realistic lab shape: the kill
// removed the ghost, the in-memory lease-carrier state is still
// poisoned): escalate EXACTLY once to a restart of the KubuSAN lock
// stack, with the restart event and a message that promises the
// automatic retry.
func TestSetupEscalatesToLockStackRestartOnce(t *testing.T) {
	f := &staleGhostFixture{
		dumpOnce: sPtr(ghostDump), // the pre-flight clears it...
		dump:     "",              // ... the daemon is clean afterwards
		goneHere: map[string]bool{"test-vg1": true},
		lvmErrs:  []string{"  Global lock failed: error -218"},
	}
	r := f.reconciler()
	cr := setupCR(v1alpha1.StorageDevice{WWID: "6001405aaaa"})
	cr.Status.Nodes = freshNodes(v1alpha1.NodeStorageState{Name: "n1"})

	msg := r.runSetupActions(context.Background(), cr, vgCreateActions())
	if msg == "" {
		t.Fatal("a still-poisoned lock must fail the pass")
	}
	if f.restarts != 1 {
		t.Errorf("exactly one escalation per pass, got %d", f.restarts)
	}
	if strings.Join(f.clearCalls, ",") != "test-vg1" {
		t.Errorf("the ghost should have been cleared once by the pre-flight, got %v", f.clearCalls)
	}
	if !strings.Contains(msg, "restarted the KubuSAN lock stack") {
		t.Errorf("message must report the escalation, got %q", msg)
	}
	events := strings.Join(f.events(), "\n")
	if !strings.Contains(events, "Normal StaleLockspaceLockStackRestarted") {
		t.Errorf("restart event missing:\n%s", events)
	}
}

// A reconciler without the host seams (every pre-existing unit test of
// runSetupActions) must be untouched by the self-heal.
func TestSetupSelfHealNilSeamsPassthrough(t *testing.T) {
	var lvmCalls int
	r := &KubuSanStorageNodeReconciler{
		lvm: func(args ...string) (commands.Output, error) {
			lvmCalls++
			if args[0] == "vgcreate" {
				return commands.Output{Stderr: []byte("  Global lock failed: error -218")},
					errors.New("exit code 5")
			}
			return commands.Output{}, nil
		},
		lvmUnscoped: func(args ...string) (commands.Output, error) { return commands.Output{}, nil },
		runHost:     (&lvmRecorder{}).runHost,
	}
	cr := setupCR(v1alpha1.StorageDevice{WWID: "6001405aaaa"})
	msg := r.runSetupActions(context.Background(), cr, vgCreateActions())
	// The verb still fails (no seams to heal with) and the bare pass
	// runs exactly one vgcreate - no phantom heal calls.
	if !strings.Contains(msg, "error -218") || lvmCalls != 1 {
		t.Errorf("nil seams must pass the failure through unchanged, got msg=%q calls=%d", msg, lvmCalls)
	}
}

// Freshness: a stale report naming the VG as a PV must NOT keep the
// ghost alive forever - storageplan.Fresh drops it (the host-seen
// signal only counts while fresh; the planGate guarantees the reports
// behind a setup pass are fresh in production).
func TestSetupStaleReportDoesNotShieldGhost(t *testing.T) {
	f := &staleGhostFixture{
		dumpOnce: sPtr(ghostDump),
		dump:     "",
		goneHere: map[string]bool{"test-vg1": true},
	}
	r := f.reconciler()
	cr := setupCR(v1alpha1.StorageDevice{WWID: "6001405aaaa"})
	cr.Status.Nodes = []v1alpha1.NodeStorageState{{
		Name:       "n2",
		ObservedAt: metav1.NewTime(metav1.Now().Add(-2 * storageplan.FreshWindow)),
		DeviceVGs:  []v1alpha1.DeviceVG{{WWID: "6001405cccc", VgName: "test-vg1"}},
	}}
	if msg := r.runSetupActions(context.Background(), cr, vgCreateActions()); msg != "" {
		t.Fatalf("outdated foreign sightings must not shield a ghost forever, got %q", msg)
	}
	if strings.Join(f.clearCalls, ",") != "test-vg1" {
		t.Errorf("ghost should be cleared on stale-only evidence, got %v", f.clearCalls)
	}
}

// The re-used-LUN variant where the old install used the SAME VG name
// as the CR: while no fresh report sees the managed VG anywhere (the
// setup phase's normal view - it is about to be created), its dead
// registration is a ghost like any other and gets cleared.
func TestSetupManagedNameGhostClearedWhenUnseen(t *testing.T) {
	f := &staleGhostFixture{
		dumpOnce: sPtr(ghostDump),
		dump:     "",
		goneHere: map[string]bool{"test-vg1": true, "kubusan-vg": true},
	}
	r := f.reconciler()
	cr := setupCR(v1alpha1.StorageDevice{WWID: "6001405aaaa"})
	cr.Status.Nodes = freshNodes(v1alpha1.NodeStorageState{Name: "n1"})

	if msg := r.runSetupActions(context.Background(), cr, vgCreateActions()); msg != "" {
		t.Fatalf("both dead registrations must be cleared, got %q", msg)
	}
	if strings.Join(f.clearCalls, ",") != "kubusan-vg,test-vg1" {
		t.Errorf("expected both ghosts cleared, got %v", f.clearCalls)
	}
}

// --- clearStaleGhostVG: the real command shape and the post-verification ---
//
// Fixtures mirror the strings seen on the real daemon on 2026-12-20
// (issue #491 follow-up): hyphenated ghost VG "ghostsrc-vg" whose dm
// carrier answers under the dm-escaped name "ghostsrc--vg-lvmlock",
// and the false-success clear that exited 0 on every verb while the
// lockspace stayed registered.  Command capture runs the production
// invocation path against fakeexec's stub PATH; the two post-verify
// probes are the package seams (staleLockspaceVerifyDump /
// staleLockspaceCarrierGone).  No t.Parallel: fakeexec edits the
// process environment.

// clearGhostSeams plants an lvmlockd pid for findLockDaemonPID and
// clean answers for both post-verification probes; each test
// overrides what it needs.
func clearGhostSeams(t *testing.T) {
	t.Helper()
	oldProc := hostProcRoot
	hostProcRoot = writeFakeProc(t, "4711", "lvmlockd", "--foreground", "--pid-file", "/run/lvmlockd.pid")
	t.Cleanup(func() { hostProcRoot = oldProc })

	oldDump := staleLockspaceVerifyDump
	staleLockspaceVerifyDump = func() (string, error) { return "", nil }
	t.Cleanup(func() { staleLockspaceVerifyDump = oldDump })

	oldCarrier := staleLockspaceCarrierGone
	staleLockspaceCarrierGone = func(string) bool { return true }
	t.Cleanup(func() { staleLockspaceCarrierGone = oldCarrier })
}

func TestClearStaleGhostVGWorkingRecipe(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvmlockctl", 0, "")
	fake.Add("rm", 0, "")
	fake.Add("dmsetup", 0, "")
	clearGhostSeams(t)

	if err := clearStaleGhostVG("ghostsrc-vg"); err != nil {
		t.Fatalf("a fully working clear must succeed, got %v", err)
	}

	lvm := fake.Calls("lvmlockctl")
	if len(lvm) != 1 || strings.Join(lvm[0], " ") != "--drop ghostsrc-vg --stderr" {
		t.Errorf("the registration must be dropped with 'lvmlockctl --drop <vg> --stderr', got %v", lvm)
	}
	// The old false-success shape (--force swallowing the VG name)
	// must be gone from every recorded invocation, wrappers included.
	if all := strings.Join(fake.AllCalls(), "\n"); strings.Contains(all, "--force") || strings.Contains(all, "--kill") {
		t.Errorf("--kill/--force must never run again:\n%s", all)
	}

	// The dm carrier: escaped spelling first (the real device name for
	// a hyphenated VG), raw second as a harmless second attempt.
	dm := fake.Calls("dmsetup")
	if len(dm) != 2 ||
		strings.Join(dm[0], " ") != "remove ghostsrc--vg-lvmlock" ||
		strings.Join(dm[1], " ") != "remove ghostsrc-vg-lvmlock" {
		t.Errorf("escaped carrier name must be removed (raw as belt-and-braces), got %v", dm)
	}

	rm := fake.Calls("rm")
	if len(rm) != 1 || strings.Join(rm[0], " ") != "-f /etc/lvm/devices/ghostsrc-vg" {
		t.Errorf("stale devices file must be removed, got %v", rm)
	}

	// The purge order the ghost contract demands: drop before the dm
	// remove before the devices file.
	all := fake.AllCalls()
	idx := func(needle string) int {
		for i, c := range all {
			if strings.Contains(c, needle) {
				return i
			}
		}
		return -1
	}
	drop, remove, devices := idx("lvmlockctl --drop"), idx("dmsetup remove ghostsrc--vg-lvmlock"), idx("rm -f /etc/lvm/devices/ghostsrc-vg")
	if drop < 0 || remove < 0 || devices < 0 || !(drop < remove && remove < devices) {
		t.Errorf("order must be drop(%d) -> dm remove(%d) -> devices file(%d): %v", drop, remove, devices, all)
	}
}

// The false-success regression guard: every clear command exits 0 and
// the real incident dump STILL names the ghost - clearStaleGhostVG
// must return an error so healStaleLockspaces' bounded retry and the
// lock-stack restart escalation take over (the wedge that persisted
// through 13 "successful" clears).
func TestClearStaleGhostVGFalseSuccessRegression(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvmlockctl", 0, "") // the daemon "accepts" the drop...
	fake.Add("rm", 0, "")
	fake.Add("dmsetup", 0, "") // ... and dmsetup "removes" cleanly...
	clearGhostSeams(t)
	staleLockspaceVerifyDump = func() (string, error) {
		// ... but the real daemon re-answers with the ghost still
		// registered (verified live: --kill --force exited 0, --info
		// still listed it).
		return "VG ghostsrc-vg lock_type=sanlock ABCdef-uuid\n LS sanlock lvm_ghostsrc-vg\n", nil
	}

	err := clearStaleGhostVG("ghostsrc-vg")
	if err == nil || !strings.Contains(err.Error(), "still lists the lockspace ghostsrc-vg") {
		t.Fatalf("a dump that still names the ghost after 'successful' clears must be an error, got %v", err)
	}
}

// An unanswerable post-verification (the dump query itself fails) is
// an unknown, not a success.
func TestClearStaleGhostVGUnverifiableIsError(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvmlockctl", 0, "")
	fake.Add("rm", 0, "")
	fake.Add("dmsetup", 0, "")
	clearGhostSeams(t)
	staleLockspaceVerifyDump = func() (string, error) {
		return "", errors.New("could not query the lvmlockd daemon: connection refused")
	}

	if err := clearStaleGhostVG("ghostsrc-vg"); err == nil ||
		!strings.Contains(err.Error(), "could not re-check the registered lockspaces") {
		t.Fatalf("a failed re-check must not pass as a cleared ghost, got %v", err)
	}
}

// The dm counterpart of the false success: DmsetupRemoveIdempotent
// swallows "No such device or address" (exit-code blindness), but the
// carrier still answers dmsetup info - residual, reported as error.
func TestClearStaleGhostVGDmCarrierResidual(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvmlockctl", 0, "")
	fake.Add("rm", 0, "")
	fake.AddWithStderr("dmsetup", 1, "", "No such device or address: ghostsrc-vg-lvmlock.") // idempotent-swallowed
	clearGhostSeams(t)
	// The escaped carrier survives every remove attempt (the incident
	// state: the un-escaped name removed "successfully" nothing).
	staleLockspaceCarrierGone = func(dmName string) bool {
		return dmName != "ghostsrc--vg-lvmlock"
	}

	err := clearStaleGhostVG("ghostsrc-vg")
	if err == nil || !strings.Contains(err.Error(), "ghostsrc--vg-lvmlock is still present") {
		t.Fatalf("a carrier that outlives the removes must be reported, got %v", err)
	}
}

// A VG name without hyphens has exactly one carrier spelling - the
// raw and the escaped candidate must not double-remove it.
func TestStaleLockDmNames(t *testing.T) {
	if got := staleLockDmNames("testvg"); strings.Join(got, ",") != "testvg-lvmlock" {
		t.Errorf("plain name: got %v", got)
	}
	// The incident names, dm-escaped as LVM really carves them.
	if got := staleLockDmNames("ghostsrc-vg"); strings.Join(got, ",") != "ghostsrc--vg-lvmlock,ghostsrc-vg-lvmlock" {
		t.Errorf("ghostsrc-vg: got %v", got)
	}
	if got := staleLockDmNames("test-vg1"); strings.Join(got, ",") != "test--vg1-lvmlock,test-vg1-lvmlock" {
		t.Errorf("test-vg1: got %v", got)
	}
}
