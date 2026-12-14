// SPDX-License-Identifier: Apache-2.0

package commands_test

import (
	"strings"
	"testing"

	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// Issue #300 (finding KSA-05): a device-mapper table load re-derives the
// kernel read-only state from the table, so everyone who reloads a table of
// a read-only volume has to set the flag again through this helper and may
// only trust it once --getro confirms.  Same semantics as the CSI publish
// enforcement it mirrors (internal/csi/node/publish.go): set, verify, and
// fail when the device is still writable.

const roDevice = "/dev/mapper/kubusan-upper-pvc-1"

func TestSetBlockReadOnly(t *testing.T) {
	t.Run("set and verified", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.AddSequence("blockdev",
			fakeexec.Result{ExitCode: 0},              // --setro
			fakeexec.Result{ExitCode: 0, Stdout: "1"}, // --getro
		)

		if err := commands.SetBlockReadOnly(roDevice); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		calls := fake.Calls("blockdev")
		if len(calls) != 2 {
			t.Fatalf("blockdev calls = %v, want --setro then --getro", calls)
		}
		if len(calls[0]) != 2 || calls[0][0] != "--setro" || calls[0][1] != roDevice {
			t.Errorf("first blockdev call = %v, want [--setro %s]", calls[0], roDevice)
		}
		if len(calls[1]) != 2 || calls[1][0] != "--getro" || calls[1][1] != roDevice {
			t.Errorf("second blockdev call = %v, want [--getro %s]", calls[1], roDevice)
		}
	})

	t.Run("setro failure is reported without verifying", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("blockdev", 1, "blockdev: could not open /dev/mapper/kubusan-upper-pvc-1")

		err := commands.SetBlockReadOnly(roDevice)
		if err == nil {
			t.Fatal("expected an error when --setro fails")
		}
		if !strings.Contains(err.Error(), roDevice) {
			t.Errorf("error must name the device, got %v", err)
		}
		if calls := fake.Calls("blockdev"); len(calls) != 1 {
			t.Errorf("blockdev calls = %v, want only the failed --setro", calls)
		}
	})

	t.Run("unverifiable read-only state fails", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.AddSequence("blockdev",
			fakeexec.Result{ExitCode: 0}, // --setro succeeds
			fakeexec.Result{ExitCode: 1, Stdout: "blockdev: ioctl error"},
		)

		if err := commands.SetBlockReadOnly(roDevice); err == nil {
			t.Fatal("a state that cannot be read back must not be trusted")
		}
	})

	t.Run("device still writable after setro fails", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.AddSequence("blockdev",
			fakeexec.Result{ExitCode: 0},              // --setro "succeeds"
			fakeexec.Result{ExitCode: 0, Stdout: "0"}, // --getro: still writable
		)

		err := commands.SetBlockReadOnly(roDevice)
		if err == nil {
			t.Fatal("expected an error when the device stays writable")
		}
		if !strings.Contains(err.Error(), "writable") || !strings.Contains(err.Error(), roDevice) {
			t.Errorf("error must name the device and the writable state, got %v", err)
		}
	})
}
