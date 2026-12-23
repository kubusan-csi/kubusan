// SPDX-License-Identifier: Apache-2.0

// Issue #596: reality-sync AUTO-REPAIR reloads the tables of a wedged device
// that a live consumer still holds open ("reloading its tables in place
// instead").  A bare load + resume --noflush on such a device swaps the table
// underneath writeback the consumer was already acknowledged for, and those
// writes die without any EIO -- vm-migration-zero-eio caught exactly this.
// RepairReloadTables is the fix; the ordering IS the fix, so these tests pin
// the dmsetup call sequence: flushing suspend (no --noflush) -> load ->
// resume, lower fully before the upper's suspend.

package dm

import (
	"context"
	"strings"
	"testing"

	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// callIndex returns the position of the first recorded dmsetup call that
// carries all the given strings as arguments (in any position: "resume" is
// followed by its flags, not by the device name), or -1.
func callIndex(fake *fakeexec.Fake, parts ...string) int {
	for i, args := range fake.Calls("dmsetup") {
		joined := " " + strings.Join(args, " ") + " "
		match := true
		for _, p := range parts {
			if !strings.Contains(joined, " "+p+" ") {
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

// hasFlag reports whether the given dmsetup call carries flag.
func hasFlag(fake *fakeexec.Fake, idx int, flag string) bool {
	if idx < 0 {
		return false
	}
	return strings.Contains(strings.Join(fake.Calls("dmsetup")[idx], " "), flag)
}

func TestRepairReloadTablesFlushOrdering(t *testing.T) {
	for _, tc := range []struct {
		name     string
		skipSync bool
	}{
		{name: "filesystem volume (lockfs allowed)"},
		{name: "block volume (nolockfs)", skipSync: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := fakeexec.New(t)
			fake.Add("dmsetup", 0, "")

			const name = "pvc-596"
			if err := RepairReloadTables(context.Background(), name, 1024, "/dev/mapper/vg0-thin-pvc--596", tc.skipSync); err != nil {
				t.Fatalf("RepairReloadTables: %v", err)
			}
			order := fake.Calls("dmsetup")

			suspendLower := callIndex(fake, "suspend", "kubusan-lower-"+name)
			loadLower := callIndex(fake, "load", "kubusan-lower-"+name)
			resumeLower := callIndex(fake, "resume", "kubusan-lower-"+name)
			suspendUpper := callIndex(fake, "suspend", "kubusan-upper-"+name)
			loadUpper := callIndex(fake, "load", "kubusan-upper-"+name)
			resumeUpper := callIndex(fake, "resume", "kubusan-upper-"+name)

			// Every step must exist exactly once, in the flush-before-table
			// order documented on RepairReloadTables.  A missing suspend is
			// the bug this test guards: it fails the sequence here, loudly,
			// instead of silently losing the consumer's acknowledged writes.
			if suspendLower < 0 || loadLower < 0 || resumeLower < 0 ||
				suspendUpper < 0 || loadUpper < 0 || resumeUpper < 0 {
				t.Fatalf("missing steps in repair reload sequence:\n%s", strings.Join(fake.AllCalls(), "\n"))
			}
			if !(suspendLower < loadLower && loadLower < resumeLower &&
				resumeLower < suspendUpper && suspendUpper < loadUpper && loadUpper < resumeUpper) {
				t.Errorf("wrong repair reload order:\n%s", strings.Join(fake.AllCalls(), "\n"))
			}
			if len(fake.Calls("dmsetup")) != 6 {
				t.Errorf("want exactly the 6 scripted calls, got:\n%s", strings.Join(fake.AllCalls(), "\n"))
			}

			// The flush flag semantics: the two SUSPENDS are the flush
			// points and must never carry --noflush (dmsetup flushes by
			// default); the --noflush belongs on the resumes only, where the
			// queue was just flushed by the matching suspend.
			if hasFlag(fake, suspendLower, "--noflush") || hasFlag(fake, suspendUpper, "--noflush") {
				t.Errorf("a repair suspend must flush (no --noflush):\n%s", strings.Join(fake.AllCalls(), "\n"))
			}
			if !hasFlag(fake, resumeLower, "--noflush") || !hasFlag(fake, resumeUpper, "--noflush") {
				t.Errorf("resumes after a flushing suspend should stay --noflush:\n%s", strings.Join(fake.AllCalls(), "\n"))
			}
			// dmsetup's filesystem magic never belongs on the lower layer
			// (a mounted file system lives on the upper wrapper), and the
			// caller's skipSync decision governs the upper suspend -- same
			// convention as Suspend().
			if !hasFlag(fake, suspendLower, "--nolockfs") {
				t.Errorf("the lower flush suspend must skip the filesystem lock:\n%s", strings.Join(fake.AllCalls(), "\n"))
			}
			if hasFlag(fake, suspendUpper, "--nolockfs") != tc.skipSync {
				t.Errorf("upper suspend --nolockfs = %t, want %t:\n%s",
					hasFlag(fake, suspendUpper, "--nolockfs"), tc.skipSync, strings.Join(fake.AllCalls(), "\n"))
			}

			// The reloaded tables are the correct reality, not placeholders.
			if idx := callIndex(fake, "load", "kubusan-lower-"+name); !hasFlag(fake, idx, "linear /dev/mapper/vg0-thin-pvc--596 0") {
				t.Errorf("lower table must map onto the backing device:\n%s", strings.Join(order[loadLower], " "))
			}
			if idx := callIndex(fake, "load", "kubusan-upper-"+name); !hasFlag(fake, idx, "linear /dev/mapper/kubusan-lower-"+name+" 0") {
				t.Errorf("upper table must map onto the lower wrapper:\n%s", strings.Join(order[loadUpper], " "))
			}
		})
	}
}

// A repair must not half-reload: if any step fails, RepairReloadTables stops
// before the next table swap (a resume onto the just-loaded correct table can
// still happen only via loadTable's own pairing; the later layers never get
// touched).
func TestRepairReloadTablesStopsOnFailure(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddSequence("dmsetup",
		fakeexec.Result{ExitCode: 0}, // suspend lower: ok
		fakeexec.Result{ExitCode: 1, Stdout: "device-mapper: reload ioctl failed: Invalid argument"},
	)

	err := RepairReloadTables(context.Background(), "pvc-596b", 1024, "/dev/mapper/vg0-thin-pvc--596b", true)
	if err == nil {
		t.Fatal("a failing lower load must fail the repair")
	}
	if idx := callIndex(fake, "suspend", "kubusan-upper-pvc-596b"); idx >= 0 {
		t.Errorf("the upper device must not be touched after the lower reload failed:\n%s",
			strings.Join(fake.AllCalls(), "\n"))
	}
}
