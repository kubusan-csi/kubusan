// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"strings"
	"testing"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/manager/common/util"
	"kubusan.io/kubusan/internal/testutil/fakeexec"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Table tests for the pure reality-sync decision function (docs/4
// recommendations 1 + 1c): device state + LV state + demanded size -> action.

func TestDecideLowerSync(t *testing.T) {
	tests := []struct {
		name string
		in   lowerSyncInput
		want lowerSyncAction
	}{
		{
			// Normal provisioning: nothing exists yet; the flow creates
			// the device and the zero placeholder table is correct until
			// the resume at the end of the same reconcile.
			name: "normal create: no device yet, placeholder stays",
			in: lowerSyncInput{
				LvPresent: true, LvSizeBytes: 2 * gib,
				RecordedBytes: 2 * gib, SpecBytes: 2 * gib,
			},
			want: actionProceed,
		},
		{
			name: "healthy active linear device",
			in: lowerSyncInput{
				DeviceExists: true,
				LvPresent:    true, LvSizeBytes: 3 * gib,
				RecordedBytes: 3 * gib, SpecBytes: 3 * gib,
			},
			want: actionProceed,
		},
		{
			// The S4 wedge after a crash boot.
			name: "suspended with LV present: rebuild",
			in: lowerSyncInput{
				DeviceExists: true, Suspended: true,
				LvPresent: true, LvSizeBytes: 2 * gib,
				RecordedBytes: 3 * gib, SpecBytes: 3 * gib,
			},
			want: actionRebuild,
		},
		{
			// Explicit user-required path: LV already big enough, table
			// still zero/suspended: rebuild reloads the linear table.
			name: "suspended, LV at spec size: rebuild (re-table from reality)",
			in: lowerSyncInput{
				DeviceExists: true, Suspended: true,
				LvPresent: true, LvSizeBytes: 3 * gib,
				RecordedBytes: 3 * gib, SpecBytes: 3 * gib,
			},
			want: actionRebuild,
		},
		{
			name: "zero placeholder left by a crash, LV present: rebuild",
			in: lowerSyncInput{
				DeviceExists: true, ZeroTable: true,
				LvPresent: true, LvSizeBytes: 3 * gib,
				RecordedBytes: 3 * gib, SpecBytes: 3 * gib,
			},
			want: actionRebuild,
		},
		{
			name: "wedged device but LV gone: wait",
			in: lowerSyncInput{
				DeviceExists: true, Suspended: true, ZeroTable: true,
				LvPresent:     false,
				RecordedBytes: 3 * gib, SpecBytes: 3 * gib,
			},
			want: actionWait,
		},
		{
			name: "healthy device, LV smaller than spec: resize then table",
			in: lowerSyncInput{
				DeviceExists: true,
				LvPresent:    true, LvSizeBytes: 2 * gib,
				RecordedBytes: 2 * gib, SpecBytes: 3 * gib,
			},
			want: actionResizeThenTable,
		},
		{
			name: "healthy device, LV bigger than demanded: keep, never shrink",
			in: lowerSyncInput{
				DeviceExists: true,
				LvPresent:    true, LvSizeBytes: 4 * gib,
				RecordedBytes: 2 * gib, SpecBytes: 2 * gib,
			},
			want: actionProceed,
		},
		{
			// Issue #58: on an NBD client node the suspended zero table
			// is the driver's own stale-export transition; the attach
			// flow reconnects and reloads the tables in place.
			name: "NBD client transition: suspended/zero is designed, leave in place",
			in: lowerSyncInput{
				DeviceExists: true, Suspended: true, ZeroTable: true,
				LvPresent: true, LvSizeBytes: 3 * gib,
				RecordedBytes: 3 * gib, SpecBytes: 3 * gib,
				NbdClient: true,
			},
			want: actionProceed,
		},
		{
			// The node took over the activation and the
			// thin pool controller has not activated the LV here yet.  The
			// zero table is the issue #60 drain handshake's own transition
			// and the local consumer has the device open with its I/O
			// queued: waiting is the only correct answer.
			name: "activation hand-off onto this node: leave the transition alone",
			in: lowerSyncInput{
				DeviceExists: true, Suspended: true, ZeroTable: true,
				LvPresent: true, LvSizeBytes: 3 * gib,
				RecordedBytes: 3 * gib, SpecBytes: 3 * gib,
				HandoffPending: true,
			},
			want: actionProceed,
		},
		{
			// Same window, and the LV is not even visible locally (it is
			// still activated on the outgoing owner): still no teardown,
			// and no WatchPending-for-LV-reality dance either - the handoff
			// itself is what this node waits for.
			name: "activation hand-off onto this node, LV not local yet: proceed",
			in: lowerSyncInput{
				DeviceExists: true, Suspended: true, ZeroTable: true,
				LvPresent:     false,
				RecordedBytes: 3 * gib, SpecBytes: 3 * gib,
				HandoffPending: true,
			},
			want: actionProceed,
		},
		{
			// The hand-off guard only exempts the transitional (wedged)
			// state: a healthy device over a lagging LV still gets the
			// resize-before-table treatment on the normal path.
			name: "activation hand-off pending but device healthy: resize then table",
			in: lowerSyncInput{
				DeviceExists: true,
				LvPresent:    true, LvSizeBytes: 2 * gib,
				RecordedBytes: 2 * gib, SpecBytes: 3 * gib,
				HandoffPending: true,
			},
			want: actionResizeThenTable,
		},
		{
			// Issue #58: rebuilding over an expansion that still
			// converges through the watch-driven flow is a race; the
			// normal path's resize + in-place reload heals on the same
			// reconcile.
			name: "expansion pending: no rebuild, proceed with in-place reload",
			in: lowerSyncInput{
				DeviceExists: true, Suspended: true,
				LvPresent: true, LvSizeBytes: 3 * gib,
				RecordedBytes: 3 * gib, SpecBytes: 3 * gib,
				ExpansionPending: true,
			},
			want: actionProceed,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := decideLowerSync(tc.in); got != tc.want {
				t.Errorf("decideLowerSync(%+v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func wedgedVolume() *v1alpha1.Volume {
	return &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-1"},
		Spec: v1alpha1.VolumeSpec{
			VgName:    "vg0",
			SizeBytes: 3 * gib,
		},
	}
}

func TestRealitySyncLowerRebuildSequence(t *testing.T) {
	fake := fakeexec.New(t)
	// dm: status shows the zero table (a suspended device still prints
	// its table), info reveals the queue is SUSPENDED, the open-count
	// probe answers 0 (nobody holds the upper device, so AUTO-REPAIR may
	// tear it down), then the two removes.
	fake.AddSequence("dmsetup",
		fakeexec.Result{ExitCode: 0, Stdout: "kubusan-lower-pvc-1: 0 6291456 zero"},
		fakeexec.Result{ExitCode: 0, Stdout: "State: [SUSPENDED]"},
		fakeexec.Result{ExitCode: 0, Stdout: "0"},
		fakeexec.Result{ExitCode: 0},
		fakeexec.Result{ExitCode: 0},
	)
	// lvm: reality lags at 2 GiB (status probe + ensureThinLvSize re-read),
	// lvextend heals, final re-read reports 3 GiB.
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 0, Stdout: "2147483648"},
		fakeexec.Result{ExitCode: 0, Stdout: "2147483648"},
		fakeexec.Result{ExitCode: 0},
		fakeexec.Result{ExitCode: 0, Stdout: "3221225472"},
	)

	tornDown, repairInPlace, err := realitySyncLower(context.Background(), wedgedVolume(), "thin-pvc-1", 3*gib, realitySyncOptions{})
	if err != nil {
		t.Fatalf("realitySyncLower: %v", err)
	}
	if !tornDown {
		t.Fatal("expected the wedged device to be reported as torn down")
	}
	// Issue #596: a device that tore down cleanly comes back brand new via
	// Create + Resume -- no holder, no pending writeback, so the flushing
	// repair reload is NOT its path.
	if repairInPlace {
		t.Error("a successful teardown must not also flag the in-place flushing reload")
	}

	order := fake.AllCalls()
	var idxExtend, idxRemoveUpper, idxRemoveLower, idxStatus = -1, -1, -1, -1
	for i, call := range order {
		switch {
		case strings.Contains(call, "status kubusan-lower-pvc-1"):
			idxStatus = i
		case strings.Contains(call, "lvextend"):
			idxExtend = i
		case strings.Contains(call, "remove --force kubusan-upper-pvc-1"):
			idxRemoveUpper = i
		case strings.Contains(call, "remove kubusan-lower-pvc-1"):
			idxRemoveLower = i
		}
	}
	if idxStatus < 0 || idxExtend < 0 || idxRemoveUpper < 0 || idxRemoveLower < 0 {
		t.Fatalf("missing steps in call order:\n%s", strings.Join(order, "\n"))
	}
	// Probe first, then resize-before-table (the LV must be big enough
	// before the fresh device gets its linear table), then teardown upper
	// before lower.
	if !(idxStatus < idxExtend && idxExtend < idxRemoveUpper && idxRemoveUpper < idxRemoveLower) {
		t.Errorf("wrong rebuild order:\n%s", strings.Join(order, "\n"))
	}
}

func TestRealitySyncLowerRebuildWithoutResizeWhenSizeOk(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddSequence("dmsetup",
		fakeexec.Result{ExitCode: 0, Stdout: "kubusan-lower-pvc-1: 0 6291456 zero"},
		fakeexec.Result{ExitCode: 0, Stdout: "State: [ACTIVE]"},
		fakeexec.Result{ExitCode: 0, Stdout: "0"}, // open count: nobody holds it
		fakeexec.Result{ExitCode: 0},
		fakeexec.Result{ExitCode: 0},
	)
	// LV reality already matches the demanded size.
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 0, Stdout: "3221225472"},
	)

	tornDown, _, err := realitySyncLower(context.Background(), wedgedVolume(), "thin-pvc-1", 3*gib, realitySyncOptions{})
	if err != nil || !tornDown {
		t.Fatalf("realitySyncLower = (%t, %v), want (true, nil)", tornDown, err)
	}
	if calls := joinLvmCalls(fake); strings.Contains(calls, "lvextend") {
		t.Errorf("no grow expected when the LV already meets the spec:\n%s", calls)
	}
	if dm := joinDmsetupCalls(fake); !strings.Contains(dm, "remove kubusan-lower-pvc-1") {
		t.Errorf("expected lower teardown:\n%s", dm)
	}
}

func TestRealitySyncLowerWaitsWhenLvGone(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddSequence("dmsetup",
		fakeexec.Result{ExitCode: 0, Stdout: "kubusan-lower-pvc-1: 0 6291456 zero"},
		fakeexec.Result{ExitCode: 0, Stdout: "State: [SUSPENDED]"},
	)
	fake.Add("lvm", 1, "Failed to find logical volume vg0/thin-pvc-1")

	tornDown, _, err := realitySyncLower(context.Background(), wedgedVolume(), "thin-pvc-1", 3*gib, realitySyncOptions{})
	if tornDown {
		t.Error("must not tear down over a missing LV")
	}
	if _, ok := err.(*util.WatchPending); !ok {
		t.Fatalf("err = %v, want WatchPending", err)
	}
	if calls := joinDmsetupCalls(fake); strings.Contains(calls, "remove") {
		t.Errorf("no teardown allowed while the LV is gone:\n%s", calls)
	}
}

func TestRealitySyncLowerAbsentDeviceIsNormalCreate(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 1, "Device kubusan-lower-pvc-1 not found.")
	fake.Add("lvm", 0, "3221225472")

	tornDown, _, err := realitySyncLower(context.Background(), wedgedVolume(), "thin-pvc-1", 3*gib, realitySyncOptions{})
	if err != nil || tornDown {
		t.Fatalf("realitySyncLower = (%t, %v), want (false, nil) for normal create", tornDown, err)
	}
	// The provisioning fast path must not consult LVM at all.
	if calls := joinLvmCalls(fake); calls != "" {
		t.Errorf("no lvm calls expected before the device exists:\n%s", calls)
	}
}

// Regression: on live hosts dmsetup status fails with "Device does not
// exist." (not "not found") for unknown devices; treating that as an
// error aborted every fresh attach.
func TestRealitySyncLowerAbsentDeviceDoesNotExistPhrasing(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 1, "Device does not exist.")
	fake.Add("lvm", 0, "3221225472")

	tornDown, _, err := realitySyncLower(context.Background(), wedgedVolume(), "thin-pvc-1", 3*gib, realitySyncOptions{})
	if err != nil || tornDown {
		t.Fatalf("realitySyncLower = (%t, %v), want (false, nil)", tornDown, err)
	}
}

// joinDmsetupCalls flattens the recorded argument lists of the fake dmsetup.
func joinDmsetupCalls(fake *fakeexec.Fake) string {
	var sb strings.Builder
	for _, args := range fake.Calls("dmsetup") {
		sb.WriteString(strings.Join(args, " "))
		sb.WriteString("\n")
	}
	return sb.String()
}

func TestRealitySyncLowerHealthyDeviceUntouched(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "kubusan-lower-pvc-1: 0 6291456 linear /dev/mapper/vg0-thin--pvc--1 0")
	fake.Add("lvm", 0, "3221225472")

	tornDown, _, err := realitySyncLower(context.Background(), wedgedVolume(), "thin-pvc-1", 3*gib, realitySyncOptions{})
	if err != nil || tornDown {
		t.Fatalf("realitySyncLower = (%t, %v), want (false, nil) for a healthy device", tornDown, err)
	}
	if calls := joinDmsetupCalls(fake); strings.Contains(calls, "remove") {
		t.Errorf("steady-state device must not be removed:\n%s", calls)
	}
}

// Issue #58: on an NBD client node the suspended zero-table device is the
// driver's own stale-export transition (suspend + NBD disconnect, then
// reconnect + in-place table reload).  AUTO-REPAIR must leave it alone —
// and may not even consult the local LVM, because the backing LV is
// activated on another node.
func TestRealitySyncLowerNbdClientLeavesTransitionInPlace(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddSequence("dmsetup",
		fakeexec.Result{ExitCode: 0, Stdout: "kubusan-lower-pvc-1: 0 512 zero"},
		fakeexec.Result{ExitCode: 0, Stdout: "State: [SUSPENDED]"},
	)
	fake.Add("lvm", 0, "3221225472")

	tornDown, repairInPlace, err := realitySyncLower(context.Background(), wedgedVolume(), "thin-pvc-1", 3*gib,
		realitySyncOptions{NbdClient: true})
	if err != nil || tornDown {
		t.Fatalf("realitySyncLower = (%t, %v, %v), want (false, false, nil) during the NBD client transition", tornDown, repairInPlace, err)
	}
	// Issue #596: the NBD client transition is designed around a flushed
	// suspend + plain in-place resume; flagging it for the flushing repair
	// reload would pause a queue the #60 handshake already parked on purpose.
	if repairInPlace {
		t.Error("the NBD client transition must not select the flushing repair reload")
	}
	if calls := joinDmsetupCalls(fake); strings.Contains(calls, "remove") {
		t.Errorf("the transition device must not be removed (live consumers cannot be re-bound):\n%s", calls)
	}
	if calls := joinLvmCalls(fake); calls != "" {
		t.Errorf("no LVM consultation expected on an NBD client node:\n%s", calls)
	}
}

// Issue #58: while an online expansion converges (thin LV status already
// grew past the published Volume status), reality-sync must not rebuild
// over the pending watch-driven in-place reload.
func TestRealitySyncLowerExpansionPendingNoRebuild(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddSequence("dmsetup",
		fakeexec.Result{ExitCode: 0, Stdout: "kubusan-lower-pvc-1: 0 6291456 zero"},
		fakeexec.Result{ExitCode: 0, Stdout: "State: [SUSPENDED]"},
	)
	fake.Add("lvm", 0, "3221225472")

	volume := wedgedVolume()
	volume.Status.SizeBytes = 2 * gib // status lags the grown recorded blob size

	tornDown, repairInPlace, err := realitySyncLower(context.Background(), volume, "thin-pvc-1", 3*gib,
		realitySyncOptions{ExpansionPending: true})
	if err != nil || tornDown {
		t.Fatalf("realitySyncLower = (%t, %v), want (false, nil) while the expansion converges", tornDown, err)
	}
	if repairInPlace {
		t.Error("the converging expansion's own in-place reload must not be rewritten into the flushing repair reload")
	}
	if calls := joinDmsetupCalls(fake); strings.Contains(calls, "remove") {
		t.Errorf("no teardown allowed while an expansion is in flight:\n%s", calls)
	}
}

// Issue #58 fallback: even with a clean open-count probe, a consumer can
// open the device between the probe and the teardown (kubelet never
// re-binds a published block volume), so a genuine rebuild must not loop on
// a failing remove.  The backing LV is already grown at that point, and the
// caller's create/resume flow reloads the linear tables in place.
func TestRealitySyncLowerBusyRemoveFallsBackToInPlaceReload(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddSequence("dmsetup",
		// status + info show the wedge
		fakeexec.Result{ExitCode: 0, Stdout: "kubusan-lower-pvc-1: 0 6291456 zero"},
		fakeexec.Result{ExitCode: 0, Stdout: "State: [SUSPENDED]"},
		// nobody held it at probe time...
		fakeexec.Result{ExitCode: 0, Stdout: "0"},
		// ...but the consumer opened it before the remove landed
		fakeexec.Result{ExitCode: 1, Stdout: "device-mapper: remove ioctl on kubusan-upper-pvc-1 failed: Device or resource busy"},
	)
	// LV reality already matches the demanded size: no grow needed.
	fake.Add("lvm", 0, "3221225472")

	tornDown, repairInPlace, err := realitySyncLower(context.Background(), wedgedVolume(), "thin-pvc-1", 3*gib, realitySyncOptions{})
	if err != nil {
		t.Fatalf("a busy device must not wedge the reconcile: %v", err)
	}
	// Issue #596: falling back to an in-place reload on a device a consumer
	// just opened means its queue can hold acknowledged writeback -- the
	// caller must reload through dm.RepairReloadTables (flush-before-table),
	// which this flag selects.
	if !repairInPlace {
		t.Error("busy-remove fallback must report repairInPlace so the reload flushes before every table swap")
	}
	if tornDown {
		t.Error("remove failed, so the device must not be reported as torn down")
	}
}

// "dmsetup remove --force" does not politely refuse an
// open device -- it takes the mapped device away from its holders, who then
// face an error target and start seeing EIO until a resume reloads a real
// table (measured ~13 s of Buffer I/O errors for a live O_DIRECT writer in
// lab3 during an activation hand-off).  AUTO-REPAIR must therefore never
// attempt a teardown while the upper device is open on this node: leaving
// it alone and letting the caller reload the tables in place is the only
// option that cannot hurt the consumer.
func TestRealitySyncLowerNeverRemovesOpenDevice(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddSequence("dmsetup",
		fakeexec.Result{ExitCode: 0, Stdout: "kubusan-lower-pvc-1: 0 6291456 zero"},
		fakeexec.Result{ExitCode: 0, Stdout: "State: [SUSPENDED]"},
		// the consuming pod holds the upper device open
		fakeexec.Result{ExitCode: 0, Stdout: "1"},
	)
	fake.Add("lvm", 0, "3221225472")

	tornDown, repairInPlace, err := realitySyncLower(context.Background(), wedgedVolume(), "thin-pvc-1", 3*gib, realitySyncOptions{})
	if err != nil {
		t.Fatalf("an open device must not wedge the reconcile: %v", err)
	}
	if tornDown {
		t.Error("an open device must never be reported as torn down")
	}
	// Issue #596: the in-place reload of an OPEN wedged device is the exact
	// path that swallowed acknowledged writeback; it must be flagged for the
	// flushing reload, never for a bare load + resume --noflush.
	if !repairInPlace {
		t.Error("open-device rebuild must report repairInPlace so the caller flushes before each table swap")
	}
	if calls := joinDmsetupCalls(fake); strings.Contains(calls, "remove") {
		t.Errorf("AUTO-REPAIR must not touch an open device (its holder would see EIO):\n%s", calls)
	}
}

// An open count we cannot read means uncertainty, and uncertainty means
// somebody may be holding the volume: same rule as attach_reclaim's veto.
func TestRealitySyncLowerUnreadableOpenCountKeepsDevice(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddSequence("dmsetup",
		fakeexec.Result{ExitCode: 0, Stdout: "kubusan-lower-pvc-1: 0 6291456 zero"},
		fakeexec.Result{ExitCode: 0, Stdout: "State: [SUSPENDED]"},
		fakeexec.Result{ExitCode: 1, Stdout: "device-mapper: info ioctl on kubusan-upper-pvc-1 failed: Operation not permitted"},
	)
	fake.Add("lvm", 0, "3221225472")

	tornDown, repairInPlace, err := realitySyncLower(context.Background(), wedgedVolume(), "thin-pvc-1", 3*gib, realitySyncOptions{})
	if err != nil {
		t.Fatalf("an unreadable open count must not wedge the reconcile: %v", err)
	}
	if tornDown {
		t.Error("an unreadable open count must be treated as open")
	}
	if !repairInPlace {
		t.Error("an unreadable open count may hide a live writer: the in-place reload must be the flushing kind")
	}
	if calls := joinDmsetupCalls(fake); strings.Contains(calls, "remove") {
		t.Errorf("no teardown allowed while the open count is unknown:\n%s", calls)
	}
}

// While this node has claimed the activation but the LV
// is not active here yet (the issue #60 hand-off is still running), the
// transitional zero table is the driver's own doing and the local consumer
// has it open.  AUTO-REPAIR must not even consult the local LVM -- the LV
// is activated on the outgoing owner -- and must not touch the stack.
func TestRealitySyncLowerHandoffPendingLeavesTransitionInPlace(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddSequence("dmsetup",
		fakeexec.Result{ExitCode: 0, Stdout: "kubusan-lower-pvc-1: 0 512 zero"},
		fakeexec.Result{ExitCode: 0, Stdout: "State: [SUSPENDED]"},
	)
	fake.Add("lvm", 0, "3221225472")

	tornDown, repairInPlace, err := realitySyncLower(context.Background(), wedgedVolume(), "thin-pvc-1", 3*gib,
		realitySyncOptions{HandoffPending: true})
	if err != nil || tornDown {
		t.Fatalf("realitySyncLower = (%t, %v), want (false, nil) during an activation hand-off", tornDown, err)
	}
	if repairInPlace {
		t.Error("the hand-off transition must not select the flushing repair reload (the #60 handshake owns the queue)")
	}
	if calls := joinDmsetupCalls(fake); strings.Contains(calls, "remove") {
		t.Errorf("the hand-off transition device must not be removed (its holder would see EIO):\n%s", calls)
	}
	if calls := joinLvmCalls(fake); calls != "" {
		t.Errorf("no LVM consultation expected while the activation is still on the outgoing node:\n%s", calls)
	}
}
