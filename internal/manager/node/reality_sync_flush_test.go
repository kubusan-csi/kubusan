// SPDX-License-Identifier: Apache-2.0

// Issue #596: the vm-migration-zero-eio suite caught a SILENT write loss --
// an in-guest writer logged 26/26 writes as successful yet one buffered log
// line never landed -- adjacent to reality-sync AUTO-REPAIR's "reloading its
// tables in place instead" on a wedged-but-open dm device.  The in-place
// reload was a bare load + resume --noflush pair on a device that could
// still hold writeback the guest had been acknowledged for; the table swap
// dropped it without any EIO reaching the guest.
//
// These tests drive the REAL attach flow (fake API + fakeexec) into that
// AUTO-REPAIR in-place branch and pin the flush-before-table rule on the
// emitted dmsetup sequence: every table swap is fronted by a flushing
// suspend (dmsetup suspend WITHOUT --noflush), the lower layer is fully
// repaired and resumed BEFORE the upper layer's flushing suspend drains the
// consumer's queued writeback through the corrected table, and only then
// does the upper layer reload and resume.  If the suspend ever disappears
// from this sequence again, these tests fail.

package node

import (
	"strings"
	"testing"

	"k8s.io/client-go/tools/record"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// firstCallWithAll locates the first recorded host command containing all
// the given strings ("dmsetup", "suspend", the device name, ...).  AllCalls
// renders every invocation as "<command> <args>"; wrapper fakes (nsenter)
// render under their own names, so the explicit "dmsetup" pins the real
// command.  Returns -1 when absent.
func firstCallWithAll(fake *fakeexec.Fake, subs ...string) int {
	for i, call := range fake.AllCalls() {
		match := true
		for _, s := range subs {
			if !strings.Contains(call, s) {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// AUTO-REPAIR found the lower device wedged (zero placeholder, SUSPENDED)
// while the consumer held the upper device open: the repair must reload the
// tables in place -- flushing suspend first.  A missing suspend here is the
// silent-write-loss bug of issue #596 resurfacing.
func TestAutoRepairInPlaceReloadFlushesBeforeTableSwaps(t *testing.T) {
	pinLocalNode(t)
	const name = "vol596-repair"
	fake := fakeexec.New(t)
	fake.AddSequence("dmsetup",
		// reality-sync observation: wedged lower device...
		fakeexec.Result{ExitCode: 0, Stdout: "kubusan-lower-" + name + ": 0 409600 zero"},
		fakeexec.Result{ExitCode: 0, Stdout: "State: [SUSPENDED]"},
		// ...held open by the live consumer -> in-place reload
		fakeexec.Result{ExitCode: 0, Stdout: "1"},
		// everything after (create idempotency, mknodes, the repair's
		// suspend/load/resume pairs) succeeds
		fakeexec.Result{ExitCode: 0},
	)
	fake.Add("lvm", 0, "209715200") // LV reality matches the demanded size
	fake.Add("blockdev", 0, "1")    // only legal here if a setro sneaks in

	rec := record.NewFakeRecorder(32)
	c := handoffClient(
		// Writable Block volume: this test is about the flush ordering, not
		// about the #300 read-only re-enforcement riding on the same flow.
		roReenforceVolume(name, []v1alpha1.VolumeAccessMode{
			v1alpha1.VolumeAccessModeSingleNodeSingleWriter,
		}, roGrownBytes),
		roReenforcePool(name),
	)
	attachWake.reset(name)

	if err := reconcileVolumeNode(t, c, rec, name); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if calls := fake.Calls("blockdev"); len(calls) != 0 {
		t.Errorf("a writable volume must not be touched with blockdev: %v", calls)
	}

	lower, upper := "kubusan-lower-"+name, "kubusan-upper-"+name
	suspendLower := firstCallWithAll(fake, "dmsetup", "suspend", lower)
	loadLower := firstCallWithAll(fake, "dmsetup", "load", lower)
	resumeLower := firstCallWithAll(fake, "dmsetup", "resume", lower)
	suspendUpper := firstCallWithAll(fake, "dmsetup", "suspend", upper)
	loadUpper := firstCallWithAll(fake, "dmsetup", "load", upper)
	resumeUpper := firstCallWithAll(fake, "dmsetup", "resume", upper)

	if suspendLower < 0 || suspendUpper < 0 {
		t.Fatalf("AUTO-REPAIR's in-place reload lost its flushing suspend (issue #596): no `dmsetup suspend %s` / `dmsetup suspend %s` in:\n%s",
			lower, upper, strings.Join(fake.AllCalls(), "\n"))
	}
	if loadLower < 0 || resumeLower < 0 || loadUpper < 0 || resumeUpper < 0 {
		t.Fatalf("the repair did not reload and resume both tables:\n%s", strings.Join(fake.AllCalls(), "\n"))
	}
	// The flush-before-table rule as a total order:
	//   suspend(lower, flush) -> load(lower) -> resume(lower)
	//     -> suspend(upper, flush) -> load(upper) -> resume(upper)
	// The upper's flushing suspend may only come after the lower table is
	// correct: the writeback it drains must land on the repaired backing
	// path, not on the wedge.
	if !(suspendLower < loadLower && loadLower < resumeLower &&
		resumeLower < suspendUpper && suspendUpper < loadUpper && loadUpper < resumeUpper) {
		t.Errorf("wrong AUTO-REPAIR reload order (issue #596 flush-before-table):\n%s",
			strings.Join(fake.AllCalls(), "\n"))
	}
	// A flushing suspend is dmsetup suspend WITHOUT --noflush: --noflush on
	// either suspend means the acknowledged-but-unlanded writes are dropped
	// again exactly like in the issue's vm-migration-zero-eio run.
	for _, idx := range []int{suspendLower, suspendUpper} {
		if strings.Contains(fake.AllCalls()[idx], "--noflush") {
			t.Errorf("repair suspend carries --noflush (silent write loss, issue #596): %s",
				fake.AllCalls()[idx])
		}
	}
	// The wedged-but-open device must never be removed away from its holder.
	if idx := firstCallWithAll(fake, "dmsetup", "remove", lower); idx >= 0 {
		t.Errorf("AUTO-REPAIR removed an open device:\n%s", strings.Join(fake.AllCalls(), "\n"))
	}
	if idx := firstCallWithAll(fake, "dmsetup", "remove", upper); idx >= 0 {
		t.Errorf("AUTO-REPAIR removed an open device:\n%s", strings.Join(fake.AllCalls(), "\n"))
	}
}

// Control case of the same flow: a clean teardown (open count 0) rebuilds a
// brand-new device and keeps the plain create + Resume -- dmsetup's own
// remove ioctl flushes in-flight I/O, so no extra suspend belongs there, and
// an added one would only widen the I/O pause of a stack nobody is holding.
func TestAutoRepairTeardownKeepsPlainResumeWithoutSuspend(t *testing.T) {
	pinLocalNode(t)
	const name = "vol596-teardown"
	fake := fakeexec.New(t)
	fake.AddSequence("dmsetup",
		fakeexec.Result{ExitCode: 0, Stdout: "kubusan-lower-" + name + ": 0 409600 zero"},
		fakeexec.Result{ExitCode: 0, Stdout: "State: [SUSPENDED]"},
		fakeexec.Result{ExitCode: 0, Stdout: "0"}, // nobody holds it
		fakeexec.Result{ExitCode: 0},              // remove, create, mknodes, load, resume
	)
	fake.Add("lvm", 0, "209715200")

	rec := record.NewFakeRecorder(32)
	c := handoffClient(
		roReenforceVolume(name, []v1alpha1.VolumeAccessMode{
			v1alpha1.VolumeAccessModeSingleNodeSingleWriter,
		}, roGrownBytes),
		roReenforcePool(name),
	)
	attachWake.reset(name)

	if err := reconcileVolumeNode(t, c, rec, name); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if idx := firstCallWithAll(fake, "dmsetup", "remove", "kubusan-upper-"+name); idx < 0 {
		t.Fatalf("the clean teardown must rebuild by removal:\n%s", strings.Join(fake.AllCalls(), "\n"))
	}
	if idx := firstCallWithAll(fake, "dmsetup", "suspend", "kubusan-lower-"+name); idx >= 0 {
		t.Errorf("a teardown nobody contends with needs no flush-suspend (remove flushes itself):\n%s",
			strings.Join(fake.AllCalls(), "\n"))
	}
}
