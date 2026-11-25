// SPDX-License-Identifier: Apache-2.0

package dm

import (
	"context"
	"errors"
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

// dmsetup is fed by the same libdevmapper that emits the DM_DISABLE_UDEV
// warning on stderr; the table parser must not see it (lab3 incident F-3).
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
