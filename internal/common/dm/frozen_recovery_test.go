// SPDX-License-Identifier: Apache-2.0

package dm

import (
	"context"
	"errors"
	"strings"
	"testing"

	"kubusan.io/kubusan/internal/common/commands"
)

// The automatic frozen-umount recovery cycle is gone (v0.17 review).  Its
// signature check read /sys/dev/block/MAJ:MIN/open - a file no kernel
// provides - so it never fired; "fixing" the read would have put a
// blind rw mount behind the FIRST transient opener of an unmounted
// device.  RemoveForDetach is now diagnosis only: it never mounts,
// never thaws, never retries on its own, and the error tells the
// operator the truth ("frozen device still open; manual recovery
// required") when the device is demonstrably not in legitimate use.

type recoveryFake struct {
	events []string // every dmsetup / host touch, in order

	removeScript func(call int, args []string) (commands.Output, error)
	majorMinor   string
	deviceFound  bool
	mountinfo    string
	mountinfoErr error
}

func (f *recoveryFake) install(t *testing.T) {
	t.Helper()
	oldRemove, oldMM, oldMountinfo := dmsetupRemove, hostDeviceMajorMinor, readHostMountinfo
	oldPrefix := hostRootPrefix
	t.Cleanup(func() {
		dmsetupRemove, hostDeviceMajorMinor, readHostMountinfo = oldRemove, oldMM, oldMountinfo
		hostRootPrefix = oldPrefix
	})
	hostRootPrefix = "" // keep the diagnosis' paths inspectable
	dmsetupRemove = func(args ...string) (commands.Output, error) {
		f.events = append(f.events, "dmsetup remove "+strings.Join(args, " "))
		return f.removeScript(countPrefix(f.events, "dmsetup remove "), args)
	}
	hostDeviceMajorMinor = func(devicePath string) (string, bool) {
		f.events = append(f.events, "stat "+devicePath)
		return f.majorMinor, f.deviceFound
	}
	readHostMountinfo = func() ([]byte, error) {
		f.events = append(f.events, "read mountinfo")
		return []byte(f.mountinfo), f.mountinfoErr
	}
}

func countPrefix(events []string, prefix string) int {
	n := 0
	for _, e := range events {
		if strings.HasPrefix(e, prefix) {
			n++
		}
	}
	return n
}

func busyOutput(call int, _ []string) (commands.Output, error) {
	return commands.Output{Combined: []byte("device-mapper: remove ioctl failed: Device or resource busy")},
		errors.New("dmsetup remove failed: Device or resource busy")
}

func okOutput(int, []string) (commands.Output, error) { return commands.Output{}, nil }

// busyUnmounted is the state that used to trigger the recovery cycle:
// EBUSY removes, no mount, an open kernel reference.
func busyUnmounted() *recoveryFake {
	return &recoveryFake{
		removeScript: busyOutput,
		majorMinor:   "253:9",
		deviceFound:  true,
		mountinfo:    "12 22 8:1 / / rw - ext4 rw",
	}
}

// TestRemoveForDetachSuccessPathTouchesNothing: the healthy detach must
// not run any diagnostic either.
func TestRemoveForDetachSuccessPathTouchesNothing(t *testing.T) {
	f := busyUnmounted()
	f.removeScript = okOutput
	f.install(t)

	if err := RemoveForDetach(context.Background(), "ns--vol"); err != nil {
		t.Fatalf("RemoveForDetach = %v", err)
	}
	for _, e := range f.events {
		if !strings.HasPrefix(e, "dmsetup remove ") {
			t.Errorf("diagnostic ran on the success path: %s", e)
		}
	}
	if len(f.events) != 2 {
		t.Errorf("events = %v, want only the two removes", f.events)
	}
}

// TestRemoveForDetachNeverMounts: the leak signature - exactly the
// state the removed recovery used to act on - must now produce NO
// mount, mkdir, umount or FITHAW of any kind and exactly one remove.
// The old pin of this file asserted the opposite (a full mount/FITHAW/
// umount cycle behind the fake sysfs open count); the removal deleted both
// behavior and the fake that made it look alive.
func TestRemoveForDetachNeverMounts(t *testing.T) {
	f := busyUnmounted()
	f.install(t)

	err := RemoveForDetach(context.Background(), "ns--vol")
	if err == nil || !strings.Contains(err.Error(), "Device or resource busy") {
		t.Fatalf("err = %v, want the original EBUSY", err)
	}
	if got := countPrefix(f.events, "dmsetup remove"); got != 1 {
		t.Errorf("remove calls = %d, want exactly 1 (no self-retry without a fix)", got)
	}
	for _, e := range f.events {
		if strings.Contains(e, "mount") && !strings.HasPrefix(e, "read mountinfo") ||
			strings.HasPrefix(e, "host ") || strings.HasPrefix(e, "fithaw") {
			t.Errorf("the removed recovery ran again: %v", f.events)
		}
	}
}

// TestRemoveForDetachUnmountedButOpenSaysManualRecovery: not mounted
// anywhere, yet busy -> the error must state the manual-recovery
// verdict (and keep the dmsetup text for errors.Is-style consumers).
func TestRemoveForDetachUnmountedButOpenSaysManualRecovery(t *testing.T) {
	f := busyUnmounted()
	f.install(t)

	err := RemoveForDetach(context.Background(), "ns--vol")
	if err == nil {
		t.Fatal("want the EBUSY")
	}
	for _, want := range []string{"manual recovery required", "not mounted anywhere", "253:9"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

// TestRemoveForDetachMountedDeviceIsLegitimateUse: with a live mount
// the EBUSY is real use; the message must not cry "manual recovery"
// over a device the diagnosis saw mounted, and nothing may be mounted
// behind the user either way.
func TestRemoveForDetachMountedDeviceIsLegitimateUse(t *testing.T) {
	f := busyUnmounted()
	f.mountinfo = "12 22 253:9 / /var/lib/kubelet/pods/x/volumes/y rw - ext4 rw"
	f.install(t)

	err := RemoveForDetach(context.Background(), "ns--vol")
	if err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("err = %v, want the original EBUSY", err)
	}
	if strings.Contains(err.Error(), "manual recovery") {
		t.Errorf("mounted device reported as needing manual recovery: %v", err)
	}
}

// TestRemoveForDetachLookupErrorsSayNothingTheyCannotBack: no device
// node or unreadable mount table -> only the original dmsetup error,
// no invented diagnosis.
func TestRemoveForDetachLookupErrorsSayNothingTheyCannotBack(t *testing.T) {
	cases := map[string]func(*recoveryFake){
		"no device node":  func(f *recoveryFake) { f.deviceFound = false },
		"mountinfo error": func(f *recoveryFake) { f.mountinfoErr = errors.New("no perm") },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			f := busyUnmounted()
			mut(f)
			f.install(t)

			err := RemoveForDetach(context.Background(), "ns--vol")
			if err == nil || !strings.Contains(err.Error(), "Device or resource busy") {
				t.Fatalf("err = %v, want the original EBUSY", err)
			}
			if strings.Contains(err.Error(), "manual recovery") {
				t.Errorf("diagnosis invented from a failed lookup: %v", err)
			}
			if countPrefix(f.events, "dmsetup remove") != 1 {
				t.Errorf("remove retried although nothing was proven: %v", f.events)
			}
		})
	}
}
