// SPDX-License-Identifier: Apache-2.0

package dm

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

func TestNames(t *testing.T) {
	t.Parallel()

	if got := lowerName("vol-1"); got != "kubusan-lower-vol-1" {
		t.Errorf("lowerName() = %q, want %q", got, "kubusan-lower-vol-1")
	}
	if got := upperName("vol-1"); got != "kubusan-upper-vol-1" {
		t.Errorf("upperName() = %q, want %q", got, "kubusan-upper-vol-1")
	}
	if got := GetDevicePath("vol-1"); got != "/dev/mapper/kubusan-upper-vol-1" {
		t.Errorf("GetDevicePath() = %q, want %q", got, "/dev/mapper/kubusan-upper-vol-1")
	}
}

func TestTables(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		got  string
		want string
	}{
		{"zero", zeroTable(1024), "0 2 zero"},
		{"zero exact 512", zeroTable(512), "0 1 zero"},
		{"lower", lowerTable(1024, "/dev/mapper/vg-lv"), "0 2 linear /dev/mapper/vg-lv 0"},
		{"upper", upperTable(2048, "vol-1"), "0 4 linear /dev/mapper/kubusan-lower-vol-1 0"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.got != tc.want {
				t.Errorf("got %q, want %q", tc.got, tc.want)
			}
		})
	}
}

func TestWaitForMapperPath(t *testing.T) {
	t.Parallel()

	const (
		timeout  = 300 * time.Millisecond
		interval = 10 * time.Millisecond
	)

	// A path that appears after a few polls (the asynchronous udev
	// case that used to fail the create) must succeed.
	var calls int
	appears := func(string) (bool, error) {
		calls++
		return calls >= 3, nil
	}
	exists, err := waitForMapperPath(appears, "/dev/mapper/kubusan-upper-vol-1", timeout, interval)
	if err != nil {
		t.Errorf("waitForMapperPath() error = %v, want nil", err)
	}
	if !exists {
		t.Error("waitForMapperPath() = false, want true once the path appears")
	}
	if calls < 3 {
		t.Errorf("waitForMapperPath() probed %d times, want at least 3", calls)
	}

	// A path that never appears must give up at the timeout with
	// (false, nil), so the caller reports "missing expected dm mapper
	// path" instead of looping forever.
	missing := func(string) (bool, error) { return false, nil }
	start := time.Now()
	exists, err = waitForMapperPath(missing, "/dev/mapper/kubusan-upper-vol-1", timeout, interval)
	if err != nil {
		t.Errorf("waitForMapperPath() error = %v, want nil", err)
	}
	if exists {
		t.Error("waitForMapperPath() = true, want false after the timeout")
	}
	if elapsed := time.Since(start); elapsed < timeout {
		t.Errorf("waitForMapperPath() gave up after %v, want at least %v", elapsed, timeout)
	}

	// A probe error (e.g. cannot read /proc/1/root) must be returned
	// untransformed on the first poll, so Create can trust dmsetup.
	wantErr := errors.New("cannot read host device tree")
	failing := func(string) (bool, error) { return false, wantErr }
	exists, err = waitForMapperPath(failing, "/dev/mapper/kubusan-upper-vol-1", timeout, interval)
	if err != wantErr {
		t.Errorf("waitForMapperPath() error = %v, want %v", err, wantErr)
	}
	if exists {
		t.Error("waitForMapperPath() = true, want false on probe error")
	}
}

// OpenCount is the stale-attach sweep's last guard (issue #44 follow-up),
// so its answers must be exact: a number, "absent" (nothing can be open), or
// an error - which callers read as "in use".
func TestOpenCount(t *testing.T) {
	tests := []struct {
		name    string
		exit    int
		stdout  string
		stderr  string
		want    int
		wantErr bool
	}{
		{name: "closed", stdout: "0\n", want: 0},
		{name: "mounted", stdout: "1\n", want: 1},
		{name: "column padding", stdout: "  2 \n", want: 2},
		{name: "libdevmapper warning", stdout: "3\n",
			stderr: "  Udev is running and DM_DISABLE_UDEV environment variable is set.\n", want: 3},
		// Nothing exists that could be opened: the volume is not attached
		// here, which is a definite "free" and not uncertainty.
		{name: "absent device", exit: 1, stderr: "Device kubusan-upper-vol not found.", want: 0},
		{name: "vanished mid-query", exit: 1, stderr: "Device does not exist.", want: 0},
		// Everything else is uncertainty: the caller must read it as "in
		// use" rather than as permission to tear the device down.
		{name: "command fails", exit: 1, stderr: "Command failed while scanning procfs", wantErr: true},
		{name: "no output", wantErr: true},
		{name: "unparsable", stdout: "open\n", wantErr: true},
		{name: "unexpected columns", stdout: "1 2\n", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := fakeexec.New(t)
			fake.AddWithStderr("dmsetup", tc.exit, tc.stdout, tc.stderr)

			got, err := OpenCount("vol")
			if (err != nil) != tc.wantErr {
				t.Fatalf("OpenCount() = %d, %v; want error = %v", got, err, tc.wantErr)
			}
			if err == nil && got != tc.want {
				t.Errorf("OpenCount() = %d, want %d", got, tc.want)
			}
		})
	}

	// The guard must ask about the wrapper consumers actually open, not the
	// backing LV: that is the whole meaning of the number.
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "0")
	if _, err := OpenCount("vol"); err != nil {
		t.Fatalf("OpenCount() = %v", err)
	}
	calls := fake.Calls("dmsetup")
	if len(calls) != 1 {
		t.Fatalf("dmsetup ran %d times, want 1", len(calls))
	}
	want := "info --columns --noheadings --options open kubusan-upper-vol"
	if got := strings.Join(calls[0], " "); got != want {
		t.Errorf("dmsetup %s, want %s", got, want)
	}
}

// dmsetup is fed by the same libdevmapper that emits the DM_DISABLE_UDEV
// warning on stderr; the table parser must not see it (the lab3 udev-warning
// incident).
func TestGetSizeIgnoresStderrNoise(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddWithStderr("dmsetup", 0, "0 2048 linear /dev/mapper/lower 0\n",
		"  Udev is running and DM_DISABLE_UDEV environment variable is set. "+
			"Bypassing udev, device-mapper library will manage device nodes in device directory.\n")

	size, err := GetSize(context.Background(), "vol")
	if err != nil {
		t.Fatalf("GetSize() unexpected error: %v", err)
	}
	if size != 2048*512 {
		t.Errorf("GetSize() = %d, want %d", size, 2048*512)
	}
}

// Observed in the v0.17.0-beta ocp4bm UAT: on a node hosting NO dm
// device at all -
// the fully quiesced node - dmsetup answers every --select query with the
// fallback sentence "No devices found" on stdout and exit 0.  The
// selection probe must read that as inactive; taking it for a report row
// makes every lookup report "active" exactly when nothing is.
func TestIsLvmActive(t *testing.T) {
	tests := []struct {
		name    string
		exit    int
		stdout  string
		stderr  string
		want    bool
		wantErr bool
	}{
		{name: "report row", stdout: "vg-pool  253:0 LVM-xyz 1 0 0 rw\n", want: true},
		{name: "quiesced node sentinel", stdout: "No devices found\n", want: false},
		{name: "devices present, no match", stdout: "", want: false},
		{name: "libdevmapper warning is not a row", stdout: "",
			stderr: "  Udev is running and DM_DISABLE_UDEV environment variable is set.\n", want: false},
		{name: "command fails", exit: 1, stderr: "Command failed while scanning procfs", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := fakeexec.New(t)
			fake.AddWithStderr("dmsetup", tc.exit, tc.stdout, tc.stderr)
			got, err := IsLvmActive(context.Background(), "vg", "lv")
			if (err != nil) != tc.wantErr {
				t.Fatalf("IsLvmActive() = %v, %v; want error = %v", got, err, tc.wantErr)
			}
			if err == nil && got != tc.want {
				t.Errorf("IsLvmActive() = %v, want %v", got, tc.want)
			}
		})
	}
}
