// SPDX-License-Identifier: Apache-2.0

package dm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/quiesce"
)

// The Q8 leak and its recovery (lab3, kernel 6.19; evidence
// /tmp/opencode/lab3-work/q8*.log).
//
// A file system frozen with FIFREEZE can be UNMOUNTED - the umount
// succeeds - yet the kernel keeps the frozen superblock's reference to
// the backing block device alive forever: no userspace process is left,
// no /sys holders, but the dm device stays at open=1 and every
// dmsetup remove answers "Device or resource busy".  Remounting the
// device comes back still frozen (first write in D state), and the only
// way to drop the reference is FITHAW through a mountable path on that
// superblock.  The driver itself can no longer create that state (every
// unmount thaws first, see internal/common/quiesce), but a freeze can
// still survive an unmount performed OUTSIDE the driver - kubelet
// racing a mount helper, an operator's umount - so the detach path
// recovers instead of parking the volume forever:
//
//	remove EBUSY + no mount of the device + open count > 0
//	  -> mount it briefly, FITHAW, umount, retry the remove once.
//
// Every lookup or recovery failure leaves today's behavior untouched:
// the original error surfaces and the reconcile requeues.

// RemoveForDetach is the detach-path variant of Remove: identical when
// the teardown succeeds or fails for any reason other than the Q8
// signature, and one bounded recovery cycle otherwise.
func RemoveForDetach(ctx context.Context, name string) error {
	err := Remove(ctx, name)
	if err == nil || !dmRemoveBusy(err) {
		return err
	}
	if !recoverFrozenRemove(ctx, name) {
		return err
	}
	log.FromContext(ctx).Info("retrying dm remove after frozen-superblock recovery", "device", GetDevicePath(name))
	if retryErr := Remove(ctx, name); retryErr != nil {
		log.FromContext(ctx).Error(retryErr,
			"dm remove STILL failing after the frozen-superblock recovery cycle; this is not the Q8 leak",
			"device", GetDevicePath(name))
		return retryErr
	}
	log.FromContext(ctx).Error(
		fmt.Errorf("volume %s carried a frozen superblock past its last unmount", name),
		"AUTO-REPAIR: detached after thawing a leaked freeze via temporary mount (kernel 6.19 Q8 leak; the freezer was outside the driver's memory)",
		"device", GetDevicePath(name))
	return nil
}

// dmRemoveBusy recognizes dmsetup's EBUSY answer on remove
// ("device-mapper: remove ioctl on X failed: Device or resource busy").
func dmRemoveBusy(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Device or resource busy")
}

// recoverFrozenRemove checks the Q8 leak signature and, only then, runs
// the temporary mount -> FITHAW -> umount cycle.  It reports whether the
// remove should be retried; every negative branch is a plain no-op so a
// busy device in legitimate use is never mounted behind its user.
func recoverFrozenRemove(ctx context.Context, name string) bool {
	log := log.FromContext(ctx)
	device := GetDevicePath(name)

	// Lookup errors are no-ops: no device node, no host mount table, no
	// open count -> we cannot prove the signature, so we do not guess.
	majorMinor, ok := hostDeviceMajorMinor(device)
	if !ok {
		log.Info("frozen-superblock recovery: no local device node, nothing to recover", "device", device)
		return false
	}
	mountinfo, err := readHostMountinfo()
	if err != nil {
		log.Error(err, "frozen-superblock recovery: cannot read the host mount table", "device", device)
		return false
	}
	if mountsOf(string(mountinfo), majorMinor) {
		// Somebody has it mounted: the EBUSY is real use, and mounting
		// it a second time would be exactly wrong.
		log.Info("frozen-superblock recovery: device is still mounted, EBUSY is legitimate use", "device", device)
		return false
	}
	open, err := hostDeviceOpenCount(majorMinor)
	if err != nil {
		log.Error(err, "frozen-superblock recovery: cannot read the device open count", "device", device)
		return false
	}
	if open == 0 {
		// Nothing holds it open yet remove says busy: some other kernel
		// condition; mounting cannot fix what is not the freeze leak.
		log.Info("frozen-superblock recovery: open count is zero, not the freeze leak", "device", device)
		return false
	}

	log.Error(fmt.Errorf("remove EBUSY, no mount, open count %d on %s", open, majorMinor),
		"frozen-superblock recovery: mounting the device briefly to issue FITHAW (kernel 6.19 Q8 leak)",
		"device", device)

	temp := filepath.Join("/tmp", "kubusan-frozen-recover-"+name)
	if _, err := runOnHost(ctx, "mkdir", "-p", temp); err != nil {
		log.Error(err, "frozen-superblock recovery: cannot create the temporary mount point", "temp", temp)
		return false
	}
	if _, err := runOnHost(ctx, "mount", device, temp); err != nil {
		// The superblock stays frozen; nothing we can do from here, and
		// the caller proceeds with today's bounded-wait behavior.
		log.Error(err, "frozen-superblock recovery: temporary mount failed", "device", device, "temp", temp)
		return false
	}
	thawed, err := thawMount(filepath.Join(hostRootPrefix, temp))
	// Whatever FITHAW did, the temporary mount must go again - a
	// leftover mount would disguise every later remove as legitimate
	// use - and only a REAL thaw can have dropped the leaked
	// reference, so only that gates a retry.
	_, umountErr := runOnHost(ctx, "umount", temp)
	switch {
	case err != nil:
		log.Error(err, "frozen-superblock recovery: FITHAW failed on the temporary mount", "temp", temp)
	case !thawed:
		log.Info("frozen-superblock recovery: the device was not frozen; the busy reference is something else", "device", device)
	default:
		log.Info("frozen-superblock recovery: unfroze the leaked superblock", "device", device)
	}
	if umountErr != nil {
		log.Error(umountErr,
			"frozen-superblock recovery: could not umount the temporary mount; leaving it and reporting the original failure",
			"temp", temp)
		return false
	}
	return err == nil && thawed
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

// hostDeviceOpenCount reads the kernel's reference count for the block
// device ("1" for the leaked frozen superblock, "0" once it is gone)
// from sysfs; hostRootPrefix keeps it on the host's view like every
// other host read this package makes.
func hostDeviceOpenCount(majorMinor string) (int, error) {
	raw, err := readSysfs(filepath.Join(hostRootPrefix, "sys/dev/block", majorMinor, "open"))
	if err != nil {
		return 0, err
	}
	open, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return 0, fmt.Errorf("parsing open count %q: %w", raw, err)
	}
	return open, nil
}

// Seams for the host touches above (unprivileged unit tests can neither
// mount nor read the host's tables); production never reassigns them.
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
	readSysfs = func(path string) ([]byte, error) {
		// #nosec G304 -- callers pass only our own sysfs and /proc paths
		// built from constants plus a kernel-formatted major:minor.
		return os.ReadFile(path)
	}
	// #nosec G304 -- constant host path (hostPID makes this the host's
	// mount table), like every other /proc read this manager performs.
	readHostMountinfo = func() ([]byte, error) { return os.ReadFile("/proc/1/mountinfo") }
	runOnHost         = commands.RunOnHostContext
	thawMount         = quiesce.Fithaw
)
