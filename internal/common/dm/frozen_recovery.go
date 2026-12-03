// SPDX-License-Identifier: Apache-2.0

package dm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/internal/common/commands"
)

// The Q8 leak and its HONEST reporting (lab3, kernel 6.19; evidence
// /tmp/opencode/lab3-work/q8*.log).
//
// A file system frozen with FIFREEZE can be UNMOUNTED - the umount
// succeeds - yet the kernel keeps the frozen superblock's reference to
// the backing block device alive forever: no userspace process is left,
// no /sys holders, but the dm device stays open and every dmsetup
// remove answers "Device or resource busy".  Remounting the device comes
// back still frozen (first write in D state), and the way to drop the
// reference is FITHAW through a mountable path on that superblock.  The
// driver itself can no longer create that state (every unmount thaws
// first, see internal/common/quiesce), but a freeze can still survive
// an unmount performed OUTSIDE the driver - kubelet racing a mount
// helper, an operator's umount.
//
// This file used to recover automatically: on remove EBUSY it checked
// "no mount + open count > 0" and then ran a temporary mount -> FITHAW
// -> umount cycle.  Finding N6 (v0.17 review) removed that recovery,
// not because the leak is gone, but because the code could never prove
// it and the "fix as written" was a hazard:
//
//   - the decisive read, /sys/dev/block/MAJ:MIN/open, exists on no
//     kernel (verified against 6.x sysfs trees; the file is simply
//     absent).  The check always errored, recovery never fired, and the
//     code silently degraded to "report the original error" - dead code
//     wearing an AUTO-REPAIR log line.
//   - repairing the detection "honestly" would have made the cycle live
//     for the FIRST TIME: any transient opener - udev, a scanner, a
//     plain block-mode volume held by a pod that is coming up - matches
//     "no mount + open > 0", and the cycle then mounts the device
//     read-write with no fstype argument behind the holder's back.
//
// What remains is only the read-only diagnosis (does the device node
// exist, is it mounted anywhere on the host) so the failing detach names
// what the operator should look at, and an error that says the truth:
// frozen device still open; manual recovery required.

// RemoveForDetach is the detach-path variant of Remove: identical when
// the teardown succeeds; on remove EBUSY it adds a read-only diagnosis
// to the logs and - when the device is not mounted anywhere, i.e. not
// in legitimate use - to the error, and returns the failure for the
// reconcile to requeue.  It never mounts, thaws or otherwise touches
// the device (N6).
func RemoveForDetach(ctx context.Context, name string) error {
	err := Remove(ctx, name)
	if err == nil || !dmRemoveBusy(err) {
		return err
	}

	// Lookup errors leave only the original error: we cannot tell
	// legitimate use from the leak, so we say nothing we cannot back.
	majorMinor, ok := hostDeviceMajorMinor(GetDevicePath(name))
	if !ok {
		return err
	}
	mountinfo, mErr := readHostMountinfo()
	if mErr != nil {
		return err
	}
	if mountsOf(string(mountinfo), majorMinor) {
		// Somebody has it mounted: the EBUSY is real use, nothing more
		// to say.
		log.FromContext(ctx).Info("dm remove busy: device is still mounted, legitimate use",
			"device", GetDevicePath(name))
		return err
	}

	// Not mounted, yet the kernel keeps it open.  Without an open-count
	// or holder interface there is no honest way to tell the Q8 frozen
	// superblock apart from any other invisible reference from here, and
	// no safe automatic fix; say so, loudly, and let the requeue keep
	// trying (a holder that goes away makes the next remove succeed).
	busyErr := fmt.Errorf(
		"%w: %s is not mounted anywhere on this host but still held open; frozen device still open; manual recovery required "+
			"(check for a stray FIFREEZE - thaw via a temporary mount + FITHAW - or for holders in /sys/dev/block/%s/holders and lsof; this detach retries)",
		err, GetDevicePath(name), majorMinor)
	log.FromContext(ctx).Error(busyErr,
		"detach blocked by an unmounted but still-open device; the automatic Q8 thaw recovery was removed as unsafe (review finding N6), manual recovery required",
		"device", GetDevicePath(name), "majorMinor", majorMinor)
	return busyErr
}

// dmRemoveBusy recognizes dmsetup's EBUSY answer on remove
// ("device-mapper: remove ioctl on X failed: Device or resource busy").
func dmRemoveBusy(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Device or resource busy")
}

// mountsOf reports whether the host mount table has any mount backed by
// majorMinor (mountinfo field 3).
func mountsOf(mountinfo, majorMinor string) bool {
	for _, line := range strings.Split(mountinfo, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 5 && fields[2] == majorMinor {
			return true
		}
	}
	return false
}

// Seams for the host touches above (unprivileged unit tests can neither
// stat the host's device nodes nor read the host's tables); production
// never reassigns them.
var (
	hostRootPrefix = "/proc/1/root"

	// dmsetupRemove is the single dmsetup-remove entry both Remove and
	// its detach wrapper go through.
	dmsetupRemove = commands.DmsetupRemoveIdempotent

	hostDeviceMajorMinor = func(devicePath string) (string, bool) {
		info, err := os.Stat(filepath.Join(hostRootPrefix, devicePath))
		if err != nil {
			return "", false
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Rdev == 0 {
			return "", false
		}
		major, minor := (stat.Rdev>>8)&0xfff|stat.Rdev>>32&^0xfff, stat.Rdev&0xff|stat.Rdev>>12&^0xff
		return fmt.Sprintf("%d:%d", major, minor), true
	}
	// #nosec G304 -- constant host path (hostPID makes this the host's
	// mount table), like every other /proc read this manager performs.
	readHostMountinfo = func() ([]byte, error) { return os.ReadFile("/proc/1/mountinfo") }
)
