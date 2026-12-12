// SPDX-License-Identifier: Apache-2.0

package commands

import (
	"strings"
	"testing"
	"time"

	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// --- issue #354: circular loop relic release ----------------------------

// The incident shape: a read-only /dev/loopN whose backing file is the
// kubelet volumeDevices globalMap bind of this node's kubusan-upper dm
// device (the migration handoff bridge).  The guard must release exactly
// that loop - loops on regular files, on non-dm block devices and on
// FOREIGN dm targets stay untouched.
func TestDetachDmBackedLoopsReleasesCircularRelic(t *testing.T) {
	fake := fakeexec.New(t)

	const relicBacking = "/var/lib/kubelet/plugins/kubernetes.io/csi/volumeDevices/publish/pvc-7/node-a/volume-mode-pvc-7"
	// losetup --all answers (and harmlessly repeats on the detach).
	fake.Add("losetup", 0, strings.Join([]string{
		"/dev/loop0: [64770]:1310 (" + relicBacking + ")",
		"/dev/loop1: [64770]:1311 (/home/user/disk.img)",
		"/dev/loop2: [0000]:66 (/dev/loop2)",
		"/dev/loop3: [64770]:1312 (/dev/dm-9)",
	}, "\n")+"\n")
	// stat answers per backing, in listing order (only dm majors then
	// reach the sysfs cat):
	//   loop0 -> dm 253:0 (the kubusan upper device)
	//   loop1 -> regular file
	//   loop2 -> loop major 7
	//   loop3 -> dm 253:9 (foreign)
	fake.AddSequence("stat",
		fakeexec.Result{ExitCode: 0, Stdout: "block special file fd 0"},
		fakeexec.Result{ExitCode: 0, Stdout: "regular file 41"},
		fakeexec.Result{ExitCode: 0, Stdout: "block special file 7 2"},
		fakeexec.Result{ExitCode: 0, Stdout: "block special file fd 9"},
	)
	fake.AddSequence("cat",
		fakeexec.Result{ExitCode: 0, Stdout: "kubusan-upper-pvc-7"},
		fakeexec.Result{ExitCode: 0, Stdout: "foreign-vg-somelv"},
	)

	detached, err := DetachDmBackedLoops()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(detached) != 1 || detached[0] != "/dev/loop0" {
		t.Fatalf("detached = %v, want [/dev/loop0]", detached)
	}

	calls := fake.Calls("losetup")
	if len(calls) != 2 {
		t.Fatalf("recorded %d losetup calls, want 2: %v", len(calls), calls)
	}
	if len(calls[1]) != 2 || calls[1][0] != "--detach" || calls[1][1] != "/dev/loop0" {
		t.Errorf("losetup detach call = %v, want [--detach /dev/loop0]", calls[1])
	}
	// The guard must never wrap its metadata-only commands (no wedge
	// risk, no wrapper noise on the host command bookkeeping).
	if extra := fake.Calls("timeout"); len(extra) != 0 {
		t.Errorf("guard must run unbounded, got timeout calls %v", extra)
	}
}

func TestDetachDmBackedLoopsNothingToRelease(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("losetup", 0, "")

	detached, err := DetachDmBackedLoops()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(detached) != 0 {
		t.Fatalf("detached = %v, want none", detached)
	}
	// Only the enumeration; no detach, no stat.
	if calls := fake.Calls("losetup"); len(calls) != 1 {
		t.Errorf("recorded %d losetup calls, want 1: %v", len(calls), calls)
	}
	if calls := fake.Calls("stat"); len(calls) != 0 {
		t.Errorf("stat must not run without loop devices, got %v", calls)
	}
}

// A host without a usable losetup (or no nsenter) degrades to an error,
// never a panic - the callers keep going because the injected
// global_filter is the primary protection.
func TestDetachDmBackedLoopsEnumerationFailure(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("losetup", 1, "losetup: cannot open /dev/loop-control")

	detached, err := DetachDmBackedLoops()
	if err == nil {
		t.Fatal("expected an error when the enumeration fails")
	}
	if detached != nil {
		t.Errorf("detached = %v, want nil on failure", detached)
	}
	if calls := fake.Calls("losetup"); len(calls) != 1 {
		t.Errorf("recorded %d losetup calls, want 1: %v", len(calls), calls)
	}
}

// A failing detach (loop already gone, EBUSY) must not error the guard -
// the caller keeps requeueing its detach and the next sweep retries.
func TestDetachDmBackedLoopsToleratesDetachFailure(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddSequence("losetup",
		fakeexec.Result{ExitCode: 0, Stdout: "/dev/loop0: [64770]:1310 (/backing-a)"},
		fakeexec.Result{ExitCode: 1, Stdout: "losetup: /dev/loop0: detach failed: Device or resource busy"},
	)
	fake.Add("stat", 0, "block special file fd 0")
	fake.Add("cat", 0, "kubusan-upper-x")

	detached, err := DetachDmBackedLoops()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(detached) != 0 {
		t.Fatalf("detached = %v, want none (the detach failed)", detached)
	}
}

// The periodic front runs the sweep at most once per interval and never
// re-enters a running one; the interval is test-driven.
func TestMaybeDetachDmBackedLoopsRateLimited(t *testing.T) {
	oldReleaser := dmBackedLoopReleaser
	oldClock := loopGuardClock
	t.Cleanup(func() {
		dmBackedLoopReleaser = oldReleaser
		loopGuardClock = oldClock
		resetLoopGuardForTests()
	})
	resetLoopGuardForTests()

	runs := 0
	now := time.Unix(1000000, 0)
	loopGuardClock = func() time.Time { return now }
	dmBackedLoopReleaser = func() ([]string, error) {
		runs++
		return []string{"/dev/loop9"}, nil
	}

	if got := MaybeDetachDmBackedLoops(); len(got) != 1 {
		t.Fatalf("first run released %v, want [/dev/loop9]", got)
	}
	// Immediate repeats - the lease keeper's 5 s cadence inside the
	// interval - are rate-limited away.
	now = now.Add(5 * time.Second)
	if got := MaybeDetachDmBackedLoops(); got != nil {
		t.Errorf("within interval released %v, want nil", got)
	}
	now = now.Add(20 * time.Second)
	if got := MaybeDetachDmBackedLoops(); got != nil {
		t.Errorf("still within 30 s released %v, want nil", got)
	}
	now = now.Add(31 * time.Second)
	if got := MaybeDetachDmBackedLoops(); len(got) != 1 {
		t.Errorf("after the interval released %v, want [/dev/loop9]", got)
	}
	if runs != 2 {
		t.Errorf("sweep ran %d times, want 2", runs)
	}
}
