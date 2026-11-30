// SPDX-License-Identifier: Apache-2.0

package dm

import (
	"context"
	"errors"
	"strings"
	"testing"

	"kubusan.io/kubusan/internal/common/commands"
)

type recoveryFake struct {
	events []string // every dmsetup / host / ioctl touch, in order

	removeScript func(call int, args []string) (commands.Output, error)
	majorMinor   string
	deviceFound  bool
	mountinfo    string
	mountinfoErr error
	openCount    string
	openErr      error
	thawed       bool
	thawErr      error
	umountErr    error
}

func (f *recoveryFake) install(t *testing.T) {
	t.Helper()
	oldRemove, oldMM, oldMountinfo := dmsetupRemove, hostDeviceMajorMinor, readHostMountinfo
	oldSysfs, oldRun, oldThaw := readSysfs, runOnHost, thawMount
	oldPrefix := hostRootPrefix
	t.Cleanup(func() {
		dmsetupRemove, hostDeviceMajorMinor, readHostMountinfo = oldRemove, oldMM, oldMountinfo
		readSysfs, runOnHost, thawMount = oldSysfs, oldRun, oldThaw
		hostRootPrefix = oldPrefix
	})
	hostRootPrefix = "" // keep the recovery's paths inspectable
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
	readSysfs = func(path string) ([]byte, error) {
		f.events = append(f.events, "read "+path)
		if f.openErr != nil {
			return nil, f.openErr
		}
		return []byte(f.openCount + "\n"), nil
	}
	runOnHost = func(_ context.Context, command ...string) (commands.Output, error) {
		f.events = append(f.events, "host "+strings.Join(command, " "))
		if len(command) > 0 && command[0] == "umount" && f.umountErr != nil {
			return commands.Output{}, f.umountErr
		}
		return commands.Output{}, nil
	}
	thawMount = func(path string) (bool, error) {
		f.events = append(f.events, "fithaw "+path)
		return f.thawed, f.thawErr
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

// leakSignature sets the fake to exactly the Q8 state: EBUSY removes,
// no mount, one kernel reference, and a real thaw.
func leakSignature() *recoveryFake {
	return &recoveryFake{
		removeScript: busyOutput,
		majorMinor:   "253:9",
		deviceFound:  true,
		mountinfo:    "12 22 8:1 / / rw - ext4 rw",
		openCount:    "1",
		thawed:       true,
	}
}

// TestRemoveForDetachRecoveryFiresOnceOnLeakSignature: remove EBUSY +
// no mount + open=1 -> exactly one temporary mount/FITHAW/umount cycle
// and exactly one retry, which succeeds.
func TestRemoveForDetachRecoveryFiresOnceOnLeakSignature(t *testing.T) {
	f := leakSignature()
	f.removeScript = func(call int, args []string) (commands.Output, error) {
		if call == 1 { // the very first upper remove
			return busyOutput(call, args)
		}
		return okOutput(call, args)
	}
	f.install(t)

	if err := RemoveForDetach(context.Background(), "ns--vol"); err != nil {
		t.Fatalf("RemoveForDetach = %v, want success after recovery", err)
	}

	want := []string{
		"dmsetup remove --force kubusan-upper-ns--vol",
		"stat /dev/mapper/kubusan-upper-ns--vol",
		"read mountinfo",
		"read sys/dev/block/253:9/open",
		"host mkdir -p /tmp/kubusan-frozen-recover-ns--vol",
		"host mount /dev/mapper/kubusan-upper-ns--vol /tmp/kubusan-frozen-recover-ns--vol",
		"fithaw /tmp/kubusan-frozen-recover-ns--vol",
		"host umount /tmp/kubusan-frozen-recover-ns--vol",
		"dmsetup remove --force kubusan-upper-ns--vol",
		"dmsetup remove kubusan-lower-ns--vol",
	}
	if got := strings.Join(f.events, "\n"); got != strings.Join(want, "\n") {
		t.Errorf("sequence:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
	}
}

// TestRemoveForDetachSuccessNeverRemounts: the healthy detach must not
// touch any recovery primitive.
func TestRemoveForDetachSuccessNeverRemounts(t *testing.T) {
	f := leakSignature()
	f.removeScript = okOutput
	f.install(t)

	if err := RemoveForDetach(context.Background(), "ns--vol"); err != nil {
		t.Fatalf("RemoveForDetach = %v", err)
	}
	for _, e := range f.events {
		if !strings.HasPrefix(e, "dmsetup remove ") {
			t.Errorf("recovery primitive ran on the success path: %s", e)
		}
	}
	if len(f.events) != 2 {
		t.Errorf("events = %v, want only the two removes", f.events)
	}
}

// TestRemoveForDetachLookupErrorsAreNoops: any lookup failure (no
// device node, unreadable mount table, unreadable open count) means we
// cannot prove the signature, so nothing is mounted and the original
// EBUSY surfaces for today's bounded-wait behavior.
func TestRemoveForDetachLookupErrorsAreNoops(t *testing.T) {
	cases := map[string]func(*recoveryFake){
		"no device node":  func(f *recoveryFake) { f.deviceFound = false },
		"mountinfo error": func(f *recoveryFake) { f.mountinfoErr = errors.New("no perm") },
		"open count error": func(f *recoveryFake) {
			f.openErr = errors.New("sysfs gone")
		},
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			f := leakSignature()
			mut(f)
			f.install(t)

			err := RemoveForDetach(context.Background(), "ns--vol")
			if err == nil || !strings.Contains(err.Error(), "Device or resource busy") {
				t.Fatalf("err = %v, want the original EBUSY", err)
			}
			for _, e := range f.events {
				if strings.HasPrefix(e, "host mount ") || strings.HasPrefix(e, "host mkdir ") || strings.HasPrefix(e, "fithaw") {
					t.Fatalf("mounted the device despite an unprovable signature: %v", f.events)
				}
			}
			if countPrefix(f.events, "dmsetup remove") != 1 {
				t.Errorf("remove retried without a confirmed signature: %v", f.events)
			}
		})
	}
}

// TestRemoveForDetachMountedDeviceIsLegitimateUse: with a live mount
// the EBUSY is real use; mounting behind the user is forbidden.
func TestRemoveForDetachMountedDeviceIsLegitimateUse(t *testing.T) {
	f := leakSignature()
	f.mountinfo = "12 22 253:9 / /var/lib/kubelet/pods/x/volumes/y rw - ext4 rw"
	f.install(t)

	err := RemoveForDetach(context.Background(), "ns--vol")
	if err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("err = %v, want the original EBUSY", err)
	}
	for _, e := range f.events {
		if strings.HasPrefix(e, "host mount ") {
			t.Fatalf("mounted a device that is still mounted: %v", f.events)
		}
	}
}

// TestRemoveForDetachZeroOpenIsNotTheLeak: EBUSY with open=0 is some
// other kernel condition; a mount cycle cannot fix it.
func TestRemoveForDetachZeroOpenIsNotTheLeak(t *testing.T) {
	f := leakSignature()
	f.openCount = "0"
	f.install(t)

	err := RemoveForDetach(context.Background(), "ns--vol")
	if err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("err = %v, want the original EBUSY", err)
	}
	for _, e := range f.events {
		if strings.HasPrefix(e, "host mount ") {
			t.Fatalf("mounted for a non-leak EBUSY: %v", f.events)
		}
	}
}

// TestRemoveForDetachRetryHappensExactlyOnce: even if the retry still
// says EBUSY, there is no second recovery cycle and no third remove;
// the error surfaces for the requeue.
func TestRemoveForDetachRetryHappensExactlyOnce(t *testing.T) {
	f := leakSignature() // busyOutput forever
	f.install(t)

	err := RemoveForDetach(context.Background(), "ns--vol")
	if err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("err = %v, want the still-failing EBUSY", err)
	}
	if got := countPrefix(f.events, "dmsetup remove"); got != 2 {
		t.Errorf("remove calls = %d, want exactly 2 (original + one retry)", got)
	}
	if got := countPrefix(f.events, "host mount "); got != 1 {
		t.Errorf("mount cycles = %d, want exactly 1", got)
	}
}

// TestRemoveForDetachNotFrozenMeansNoRetry: if the brief mount shows an
// unfrozen superblock, the busy reference is something else - the mount
// is dropped again and the remove is NOT retried.
func TestRemoveForDetachNotFrozenMeansNoRetry(t *testing.T) {
	f := leakSignature()
	f.thawed = false
	f.install(t)

	err := RemoveForDetach(context.Background(), "ns--vol")
	if err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("err = %v, want the original EBUSY", err)
	}
	if countPrefix(f.events, "dmsetup remove") != 1 {
		t.Errorf("remove retried although nothing was thawed: %v", f.events)
	}
	if !hasEvent(f.events, "host umount /tmp/kubusan-frozen-recover-ns--vol") {
		t.Errorf("temporary mount not dropped: %v", f.events)
	}
}

// TestRemoveForDetachThawFailureStillUmounts: a failing FITHAW must not
// strand the temporary mount.
func TestRemoveForDetachThawFailureStillUmounts(t *testing.T) {
	f := leakSignature()
	f.thawErr = errors.New("FITHAW: EPERM")
	f.install(t)

	if err := RemoveForDetach(context.Background(), "ns--vol"); err == nil {
		t.Fatal("want the original EBUSY")
	}
	if !hasEvent(f.events, "host umount /tmp/kubusan-frozen-recover-ns--vol") {
		t.Errorf("temporary mount not dropped after failed FITHAW: %v", f.events)
	}
	if countPrefix(f.events, "dmsetup remove") != 1 {
		t.Errorf("remove retried after a failed thaw: %v", f.events)
	}
}

func hasEvent(events []string, want string) bool {
	for _, e := range events {
		if e == want {
			return true
		}
	}
	return false
}
