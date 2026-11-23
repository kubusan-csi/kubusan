// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"strings"
	"testing"

	"kubesan.io/kubesan/api/v1alpha1"
	"kubesan.io/kubesan/internal/manager/common/util"
	"kubesan.io/kubesan/internal/testutil/fakeexec"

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
	// its table), info reveals the queue is SUSPENDED, then two removes.
	fake.AddSequence("dmsetup",
		fakeexec.Result{ExitCode: 0, Stdout: "kubesan-lower-pvc-1: 0 6291456 zero"},
		fakeexec.Result{ExitCode: 0, Stdout: "State: [SUSPENDED]"},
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

	tornDown, err := realitySyncLower(context.Background(), wedgedVolume(), "thin-pvc-1", 3*gib, realitySyncOptions{})
	if err != nil {
		t.Fatalf("realitySyncLower: %v", err)
	}
	if !tornDown {
		t.Fatal("expected the wedged device to be reported as torn down")
	}

	order := fake.AllCalls()
	var idxExtend, idxRemoveUpper, idxRemoveLower, idxStatus = -1, -1, -1, -1
	for i, call := range order {
		switch {
		case strings.Contains(call, "status kubesan-lower-pvc-1"):
			idxStatus = i
		case strings.Contains(call, "lvextend"):
			idxExtend = i
		case strings.Contains(call, "remove --force kubesan-upper-pvc-1"):
			idxRemoveUpper = i
		case strings.Contains(call, "remove kubesan-lower-pvc-1"):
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
		fakeexec.Result{ExitCode: 0, Stdout: "kubesan-lower-pvc-1: 0 6291456 zero"},
		fakeexec.Result{ExitCode: 0, Stdout: "State: [ACTIVE]"},
		fakeexec.Result{ExitCode: 0},
		fakeexec.Result{ExitCode: 0},
	)
	// LV reality already matches the demanded size.
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 0, Stdout: "3221225472"},
	)

	tornDown, err := realitySyncLower(context.Background(), wedgedVolume(), "thin-pvc-1", 3*gib, realitySyncOptions{})
	if err != nil || !tornDown {
		t.Fatalf("realitySyncLower = (%t, %v), want (true, nil)", tornDown, err)
	}
	if calls := joinLvmCalls(fake); strings.Contains(calls, "lvextend") {
		t.Errorf("no grow expected when the LV already meets the spec:\n%s", calls)
	}
	if dm := joinDmsetupCalls(fake); !strings.Contains(dm, "remove kubesan-lower-pvc-1") {
		t.Errorf("expected lower teardown:\n%s", dm)
	}
}

func TestRealitySyncLowerWaitsWhenLvGone(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddSequence("dmsetup",
		fakeexec.Result{ExitCode: 0, Stdout: "kubesan-lower-pvc-1: 0 6291456 zero"},
		fakeexec.Result{ExitCode: 0, Stdout: "State: [SUSPENDED]"},
	)
	fake.Add("lvm", 1, "Failed to find logical volume vg0/thin-pvc-1")

	tornDown, err := realitySyncLower(context.Background(), wedgedVolume(), "thin-pvc-1", 3*gib, realitySyncOptions{})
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
	fake.Add("dmsetup", 1, "Device kubesan-lower-pvc-1 not found.")
	fake.Add("lvm", 0, "3221225472")

	tornDown, err := realitySyncLower(context.Background(), wedgedVolume(), "thin-pvc-1", 3*gib, realitySyncOptions{})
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

	tornDown, err := realitySyncLower(context.Background(), wedgedVolume(), "thin-pvc-1", 3*gib, realitySyncOptions{})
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
	fake.Add("dmsetup", 0, "kubesan-lower-pvc-1: 0 6291456 linear /dev/mapper/vg0-thin--pvc--1 0")
	fake.Add("lvm", 0, "3221225472")

	tornDown, err := realitySyncLower(context.Background(), wedgedVolume(), "thin-pvc-1", 3*gib, realitySyncOptions{})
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
		fakeexec.Result{ExitCode: 0, Stdout: "kubesan-lower-pvc-1: 0 512 zero"},
		fakeexec.Result{ExitCode: 0, Stdout: "State: [SUSPENDED]"},
	)
	fake.Add("lvm", 0, "3221225472")

	tornDown, err := realitySyncLower(context.Background(), wedgedVolume(), "thin-pvc-1", 3*gib,
		realitySyncOptions{NbdClient: true})
	if err != nil || tornDown {
		t.Fatalf("realitySyncLower = (%t, %v), want (false, nil) during the NBD client transition", tornDown, err)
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
		fakeexec.Result{ExitCode: 0, Stdout: "kubesan-lower-pvc-1: 0 6291456 zero"},
		fakeexec.Result{ExitCode: 0, Stdout: "State: [SUSPENDED]"},
	)
	fake.Add("lvm", 0, "3221225472")

	volume := wedgedVolume()
	volume.Status.SizeBytes = 2 * gib // status lags the grown recorded blob size

	tornDown, err := realitySyncLower(context.Background(), volume, "thin-pvc-1", 3*gib,
		realitySyncOptions{ExpansionPending: true})
	if err != nil || tornDown {
		t.Fatalf("realitySyncLower = (%t, %v), want (false, nil) while the expansion converges", tornDown, err)
	}
	if calls := joinDmsetupCalls(fake); strings.Contains(calls, "remove") {
		t.Errorf("no teardown allowed while an expansion is in flight:\n%s", calls)
	}
}

// Issue #58 fallback: a live block consumer pins the dm stack, so even a
// genuine rebuild must not loop on a failing remove.  The backing LV is
// already grown at that point, and the caller's create/resume flow reloads
// the linear tables in place.
func TestRealitySyncLowerBusyRemoveFallsBackToInPlaceReload(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddSequence("dmsetup",
		// status + info show the wedge
		fakeexec.Result{ExitCode: 0, Stdout: "kubesan-lower-pvc-1: 0 6291456 zero"},
		fakeexec.Result{ExitCode: 0, Stdout: "State: [SUSPENDED]"},
		// the upper device is held open by the consuming pod
		fakeexec.Result{ExitCode: 1, Stdout: "device-mapper: remove ioctl on kubesan-upper-pvc-1 failed: Device or resource busy"},
	)
	// LV reality already matches the demanded size: no grow needed.
	fake.Add("lvm", 0, "3221225472")

	tornDown, err := realitySyncLower(context.Background(), wedgedVolume(), "thin-pvc-1", 3*gib, realitySyncOptions{})
	if err != nil {
		t.Fatalf("a busy device must not wedge the reconcile: %v", err)
	}
	if tornDown {
		t.Error("remove failed, so the device must not be reported as torn down")
	}
}
