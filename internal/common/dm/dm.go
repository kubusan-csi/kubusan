// SPDX-License-Identifier: Apache-2.0

package dm

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
)

// dmMapperPathTimeout is how long to wait for the /dev/mapper symlink
// to become visible in the host's device tree after a successful
// dmsetup mknodes, which only schedules the asynchronous udev work.
// A process mounted with the mknodes security option may also keep a
// private mount namespace for a while, lagging the host view through
// /proc/1/root.
const dmMapperPathTimeout = 10 * time.Second

// dmMapperPathPollInterval is the interval between dm mapper path probes.
const dmMapperPathPollInterval = 100 * time.Millisecond

// devicePathObserver is the host device-tree probe used by Create's
// post-mknodes sanity check.  Production uses commands.PathExistsOnHost;
// unit tests inject a stub through SetMapperPathProbeForTests (issue
// #567).  Only Create's WAITING probe travels through this variable:
// the single-shot probes (Suspend's gate) cannot stall on a readable
// but empty mapper directory, so they keep calling
// commands.PathExistsOnHost directly.
var devicePathObserver = commands.PathExistsOnHost

// mapperPathTimeout and mapperPathPollInterval are the injectable
// timing behind Create's wait loop; the consts above are the
// production defaults.
var (
	mapperPathTimeout      = dmMapperPathTimeout
	mapperPathPollInterval = dmMapperPathPollInterval
)

// SetMapperPathProbeForTests replaces the host device-tree observer and
// wait timing of Create, returning a function that restores the
// previous values.  Production must never call it.  The seam exists
// because fakeexec-based unit tests stub dmsetup and therefore create
// no real /dev/mapper device, while whether the host view under
// /proc/1/root is readable differs by machine: unreadable meant the
// probe errored and Create trusted dmsetup (fast pass), but on a host
// with a readable mapper directory every such case waited out the full
// timeout and failed with "missing expected dm mapper path" (issue
// #567).  With the observer and clock injected, a test decides the
// outcome -- visible, delayed, missing or unreadable -- explicitly and
// in milliseconds.
func SetMapperPathProbeForTests(probe func(string) (bool, error), timeout, interval time.Duration) (restore func()) {
	oldProbe, oldTimeout, oldInterval := devicePathObserver, mapperPathTimeout, mapperPathPollInterval
	devicePathObserver, mapperPathTimeout, mapperPathPollInterval = probe, timeout, interval
	return func() {
		devicePathObserver, mapperPathTimeout, mapperPathPollInterval = oldProbe, oldTimeout, oldInterval
	}
}

// This package provides the code for idempotent manipulation of
// device mapper wrappers for thin volumes using dmsetup in the host
// namespace.  Note that "dmsetup suspend/dmsetup resume" is the only
// way to live-swap which underlying block device is dereferenced,
// however, a live-swap does not close the old fd until a resume.
// During migration, we have to have the LV fd closed before we can
// deactivate the LV, and we don't have the new NBD fd to open until
// another node has activated the LV, so we have to resume on
// something else, such as the zero or error table.  But exposing the
// zero or error table to the end user would break their I/O.
//
// The solution is to use two linear devices per Volume.  On a suspend
// request, the upper layer starts a long-running suspend, then the
// lower layer can do a suspend and resume into the zero device;
// because the upper layer is still suspended, no I/O will actually go
// to the zero device, and we are guaranteed the old fd saw all I/O
// from the upper layer before it closed.  Then on a resume request,
// the lower layer does another suspend and resume into the correct
// device, all before the upper layer finally resumes.
//
// It is also worth noting that "dmsetup resume" (without a suspend)
// of a new table is the only way to get an existing device-mapper to
// see a larger size when an underlying device resizes.  The Resume()
// function works for both hot-swap and size expansion.

// Create the wrappers in the filesystem so that the device can be opened;
// however, I/O to the device is not possible until Resume() is used.
func Create(ctx context.Context, name string, sizeBytes int64) error {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	// Use of --notable instead of zeroTable() is not portable to older
	// versions of device-mapper.
	_, err := commands.DmsetupCreateIdempotent("--uuid", lowerName(name), "--table", zeroTable(sizeBytes), "--addnodeoncreate", lowerName(name))
	if err != nil {
		log.Error(err, "dm lower create failed")
		return err
	}

	// At least with device-mapper 1.02.199, we have to avoid udev to
	// not hang, at which point not even --addnodeoncreate will create
	// a /dev/mapper entry without a separate mknodes call.  Thankfully,
	// our use of the device does not depend on udev.
	_, err = commands.DmsetupCreateIdempotent("--uuid", upperName(name), "--table", upperTable(sizeBytes, name), "--noudevsync", upperName(name))
	if err != nil {
		log.Error(err, "dm upper create failed")
		_, _ = commands.DmsetupRemoveIdempotent(lowerName(name))
		return err
	}

	_, err = commands.Dmsetup("mknodes", upperName(name))
	if err != nil {
		log.Error(err, "dm upper mknodes failed")
		_ = Remove(ctx, name)
		return err
	}

	// Sanity check that the filesystem devices exist in /dev/mapper now,
	// useful since dmsetup does not accept / in its device names.  A
	// probe that cannot read the host's device tree (the node manager
	// normally can, via hostPID + privileges; unit tests cannot) must
	// not fail a create that dmsetup itself reported successful.
	//
	// The probe may also briefly report the path missing even though it
	// can read the host's device tree: udev processing of the dm event
	// is asynchronous, and a process mounted with the mknodes security
	// option can keep a private mount namespace for a while, so the
	// symlink and the dm node that dmsetup created in the host
	// namespace may not be visible through /proc/1/root yet (os.Stat
	// follows the symlink, so a not-yet-created target reads as
	// ENOENT).  Failures here used to tear the device down and make the
	// reconciler loop, wedging volume attachment on agent nodes; wait
	// briefly for the path to appear before declaring failure.
	start := time.Now()
	exists, err := waitForMapperPath(devicePathObserver, GetDevicePath(name),
		mapperPathTimeout, mapperPathPollInterval)
	if err == nil && exists && time.Since(start) > dmMapperPathPollInterval {
		log.Info("dm mapper path became visible after a delay",
			"path", GetDevicePath(name), "elapsed", time.Since(start).Round(time.Millisecond).String())
	}
	if err == nil && !exists {
		err = errors.NewBadRequest("missing expected dm mapper path")
	} else if err != nil {
		log.Info("could not verify the dm mapper path; trusting dmsetup", "err", err.Error())
		err = nil
	}
	if err != nil {
		log.Error(err, "dm mknode failed")
		_ = Remove(ctx, name)
		return err
	}

	return nil
}

// waitForMapperPath polls probe for the /dev/mapper path of a freshly
// created device until it becomes visible in the host's device tree,
// probe returns an error, or timeout elapses.  It returns the final
// probe result; (false, nil) after the timeout means the path never
// appeared.  Split out from Create so the waiting logic is testable
// without dmsetup.
func waitForMapperPath(probe func(string) (bool, error), mapperPath string, timeout, interval time.Duration) (bool, error) {
	deadline := time.Now().Add(timeout)
	for {
		exists, err := probe(mapperPath)
		if err != nil || exists || time.Now().After(deadline) {
			return exists, err
		}
		time.Sleep(interval)
	}
}

// Suspend the device by queuing I/O until the next Resume.  Do not try
// to sync any filesystem if the device is block storage.
func Suspend(ctx context.Context, name string, skipSync bool) error {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	if exists, err := commands.PathExistsOnHost(GetDevicePath(name)); err == nil && exists {
		// The upper device is not hot-swapping, so no need to
		// force it to fully flush.
		_, err := commands.DmsetupSuspendIdempotent(upperName(name), "--noflush", "--nolockfs")
		if err != nil {
			log.Error(err, "dm upper suspend failed")
			return err
		}

		// The lower layer absolutely must flush (all I/O from
		// before the upper layer suspended must reach the
		// LV).  However, dmsetup should not try to do
		// filesystem magic if this is a block volume.
		args := []string{lowerName(name)}
		if skipSync {
			args = append(args, "--nolockfs")
		}
		_, err = commands.DmsetupSuspendIdempotent(args...)
		if err != nil {
			log.Error(err, "dm lower suspend failed")
			return err
		}

		// Resume the lower layer on a new table, so that the
		// old device is released.  The smaller size doesn't
		// matter, since there will be no I/O anyways.
		err = loadTable(lowerName(name), zeroTable(512))
		if err != nil {
			log.Error(err, "dm lower resume failed")
			return err
		}
	}

	return nil
}

// RepairReloadTables reloads both tables onto devPath/sizeBytes on a device
// that may be OPEN with writeback still pending against its old table.  It
// replaces Resume() in the repair paths (reality-sync AUTO-REPAIR's in-place
// reload of a wedged-open device, issue #596).
//
// The flush-before-table rule (issue #596): every table swap on a device that
// can still have writes acknowledged-but-unlanded MUST be preceded by a
// flushing suspend -- dmsetup suspend WITHOUT --noflush; the flush is the
// default.  A bare load + resume --noflush swaps the table underneath a queue
// that was never drained: the writes the application was already told "OK"
// about die silently -- no EIO ever reaches the guest (vm-migration-zero-eio
// caught exactly this adjacent to an AUTO-REPAIR in-place reload).
//
// Resume() must not carry this obligation: its load + resume --noflush pair
// is correct only because the normal flow guarantees a prior Suspend() that
// flushed, or a same-backing-device size expansion.  A crash-wedged or
// drain-transitioned stack breaks exactly that precondition -- dm.Suspend()
// suspends the upper with --noflush, and a crash may have suspended (or
// killed the flush of) either layer -- so the repair path establishes the
// flush itself, in this order:
//
//  1. flushing suspend of the lower device: anything still in flight against
//     the old backing path completes there before its table changes.  On a
//     device that is already suspended the suspend is an accepted no-op and
//     the deferred I/O it still holds replays onto the correct table in
//     step 2.
//  2. lower table reload + resume: the backing path becomes correct while the
//     consumer's queue stays parked on the upper layer's suspended queue, so
//     nobody can reach the half-repaired stack.
//  3. flushing suspend of the upper device: the consumer's writeback queued
//     behind that queue is now submitted -- through the ALREADY-corrected
//     lower table, so it lands on the right backing device -- and completes
//     before the upper's own table swap.
//  4. upper table reload + resume: the consumer runs again on the repaired
//     stack.
//
// skipSync mirrors Suspend(): pass true for block volumes so dmsetup keeps
// its filesystem magic off a device with no file system on it.
func RepairReloadTables(ctx context.Context, name string, sizeBytes int64, devPath string, skipSync bool) error {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	// 1. Flush the lower queue before its table moves (no --noflush here;
	// --nolockfs because a mounted file system never lives on this layer --
	// same choice Suspend() makes for the lower device).
	if _, err := commands.DmsetupSuspendIdempotent(lowerName(name), "--nolockfs"); err != nil {
		log.Error(err, "dm lower flushing suspend failed")
		return err
	}

	// 2. Correct the backing path under the parked consumer.
	if err := loadTable(lowerName(name), lowerTable(sizeBytes, devPath)); err != nil {
		log.Error(err, "dm lower load failed")
		return err
	}

	// 3. Drain the consumer's queued writeback through the corrected lower
	// table before the upper table moves (no --noflush here, that is the
	// whole point of this function).
	args := []string{upperName(name)}
	if skipSync {
		args = append(args, "--nolockfs")
	}
	if _, err := commands.DmsetupSuspendIdempotent(args...); err != nil {
		log.Error(err, "dm upper flushing suspend failed")
		return err
	}

	// 4. Upper table + release the repaired stack.
	if err := loadTable(upperName(name), upperTable(sizeBytes, name)); err != nil {
		log.Error(err, "dm upper load failed")
		return err
	}
	return nil
}

// Perform a load/resume pair of the given table into a given device.
// Only called after the device's queue was flushed (by Suspend(), or by a
// flushing suspend inside RepairReloadTables) or the backing device is
// unchanged (size expansion); the resume --noflush here relies on that
// (issue #596: repairing a possibly-busy device must go through
// RepairReloadTables, not through a bare loadTable pair).
func loadTable(device string, table string) error {
	_, err := commands.Dmsetup("load", device, "--table", table)
	if err != nil {
		return err
	}

	// Either the device was previously suspended (we flushed at
	// the time of suspend, and there has been no I/O since) or we
	// are extending the storage (and therefore keeping the same
	// backing device); either way, we do not need to wait for a
	// flush or filesystem lock on load.
	_, err = commands.Dmsetup("resume", "--noflush", "--nolockfs", device)
	return err
}

// Resume I/O on the volume, as routed through devPath, possibly with a
// larger size.
func Resume(ctx context.Context, name string, sizeBytes int64, devPath string) error {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	if err := loadTable(lowerName(name), lowerTable(sizeBytes, devPath)); err != nil {
		log.Error(err, "dm lower load failed")
		return err
	}

	if err := loadTable(upperName(name), upperTable(sizeBytes, name)); err != nil {
		log.Error(err, "dm upper load failed")
		return err
	}
	return nil
}

// Tear down the wrappers.  Should only be called when the device is not in use.
// (The detach path goes through RemoveForDetach, which adds an honest
// diagnosis when the device turns out to be still open; dmsetupRemove is
// the seam both share.)
func Remove(ctx context.Context, name string) error {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	// --force is necessary to make udev see EIO instead of hanging
	_, err := dmsetupRemove("--force", upperName(name))
	if err != nil {
		log.Error(err, "dm upper remove failed")
		return err
	}

	_, err = dmsetupRemove(lowerName(name))
	if err != nil {
		log.Error(err, "dm lower remove failed")
		return err
	}

	return nil
}

func GetDevicePath(name string) string {
	return "/dev/mapper/" + upperName(name)
}

func lowerName(name string) string {
	return "kubusan-lower-" + name
}

func upperName(name string) string {
	return "kubusan-upper-" + name
}

func zeroTable(sizeBytes int64) string {
	return fmt.Sprintf("0 %d zero", sizeBytes/512)
}

func lowerTable(sizeBytes int64, device string) string {
	return fmt.Sprintf("0 %d linear %s 0", sizeBytes/512, device)
}

func upperTable(sizeBytes int64, name string) string {
	return fmt.Sprintf("0 %d linear /dev/mapper/%s 0", sizeBytes/512, lowerName(name))
}

// Return the size of the device mapper.
func GetSize(ctx context.Context, name string) (int64, error) {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	output, err := commands.Dmsetup("table", upperName(name))
	if err != nil {
		log.Error(err, "dm upper table failed")
		return 0, err
	}
	// stdout only: libdevmapper warnings on stderr must not corrupt the table.
	words := strings.Split(string(output.Stdout), " ")
	if len(words) < 2 {
		log.Error(err, "dm upper table failed")
		return 0, errors.NewBadRequest("dm table parse failed")
	}
	sectors, err := strconv.ParseInt(words[1], 10, 64)
	if err != nil {
		log.Error(err, "dm upper table failed")
		return 0, err
	}
	return 512 * sectors, nil
}

// DeviceStatus is the on-host runtime state of a kubusan device-mapper
// wrapper, as observed through "dmsetup status".
type DeviceStatus struct {
	// Exists is true when the device is present in the kernel.
	Exists bool
	// Suspended is true when the device's queue is suspended; consumer
	// I/O against it blocks until a resume (docs/4-power-failure-spike.md
	// S4: a crash mid-expansion leaves the lower device SUSPENDED with a
	// zero table and every read hangs forever).
	Suspended bool
	// ZeroTable is true when the active table is a "zero" placeholder
	// rather than the linear mapping onto the backing LV.
	ZeroTable bool
}

// GetStatus reports the runtime state of a volume's lower dm device.  A
// device that does not (yet) exist is reported with a zero-value status
// and no error: the normal provisioning flow creates it, and the zero
// placeholder table is correct behavior until the first Resume().
func GetStatus(ctx context.Context, name string) (DeviceStatus, error) {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	output, err := commands.Dmsetup("status", lowerName(name))
	if err != nil {
		if dmDeviceAbsent(output.Combined) {
			return DeviceStatus{}, nil // device absent
		}
		log.Error(err, "dm lower status failed")
		return DeviceStatus{}, err
	}

	status := DeviceStatus{Exists: true}
	// "dmsetup status <dev>" prefixes the state with "<dev>: "; the name
	// itself can never contain ':'.  Parse stdout only; stderr may carry
	// libdevmapper warnings (e.g. the DM_DISABLE_UDEV notice).
	line := string(output.Stdout)
	if i := strings.IndexByte(line, ':'); i >= 0 {
		line = line[i+1:]
	}
	fields := strings.Fields(line)
	switch {
	case len(fields) == 0:
		// present but unparseable: leave as plain "exists"
	case fields[0] == "suspended":
		status.Suspended = true
	case len(fields) >= 3 && fields[2] == "zero":
		// "<start> <sectors> zero"
		status.ZeroTable = true
	}

	// "dmsetup status" succeeds even for a queue-suspended device and
	// only shows the table; the suspend flag lives in "dmsetup info"
	// ("State: [SUSPENDED]").  Verified against a live host: status on a
	// suspended zero-table device prints the table with exit 0.
	if !status.Suspended {
		infoOut, infoErr := commands.Dmsetup("info", lowerName(name))
		if infoErr != nil {
			if dmDeviceAbsent(infoOut.Combined) {
				return DeviceStatus{}, nil // vanished between status and info
			}
			log.Error(infoErr, "dm lower info failed")
			return DeviceStatus{}, infoErr
		}
		for _, l := range strings.Split(string(infoOut.Stdout), "\n") {
			if strings.HasPrefix(strings.TrimSpace(l), "State:") &&
				strings.Contains(l, "SUSPENDED") {
				status.Suspended = true
				break
			}
		}
	}

	return status, nil
}

// dmDeviceAbsent recognizes dmsetup's several phrasings for "no such
// device": "not found" from the device list, and "Device does not
// exist." / "No such device or address" from direct queries.
func dmDeviceAbsent(output []byte) bool {
	s := string(output)
	return strings.Contains(s, "not found") ||
		strings.Contains(s, "does not exist") ||
		strings.Contains(s, "No such device")
}

// Determine if the given VG/LV device is active on the current node.
// Querying via dmsetup is faster than using lvs, because it does not
// require any coordination with lvmlockd.
func IsLvmActive(ctx context.Context, vgName string, lvName string) (bool, error) {
	output, err := commands.Dmsetup("info",
		"--select", "vg_name="+vgName+" && lv_name="+lvName,
		"--columns",
		"--noheadings",
	)
	if err != nil {
		return false, err
	}
	// stdout only: a stderr warning is not a report row. And when the node
	// hosts no dm device at all, dmsetup answers ANY selection with the
	// fallback sentence "No devices found" on stdout, exit 0 (measured on
	// the lab3 guests; with at least one dm device present an unmatched
	// selection prints nothing). That state is the fully quiesced node,
	// not an active LV: mistaking the sentinel for a report row made every
	// lookup report "active" exactly when nothing was (v0.17.0-beta
	// ocp4bm UAT: the on-demand thin-pool activation for a snapshot create
	// skipped its lvchange on the quiesced owner node, the pool stayed
	// inactive under the stamped claim, and the create livelocked).
	report := bytes.TrimSpace(output.Stdout)
	if len(report) == 0 || bytes.Equal(report, []byte("No devices found")) {
		return false, nil
	}
	return true, nil
}

// OpenCount reports how many times the volume's upper device-mapper wrapper
// (/dev/mapper/kubusan-upper-<name>) is open on this host right now.  The
// driver never opens the upper wrapper itself - its table only references the
// lower wrapper, which is what makes the upper device's count the answer to
// "does anybody consume this volume here": every mount of the device or of a
// file system on it counts, and so does a raw opener (a VM process, dd, a
// mount we did not find in the kubelet tree).
//
// A device that does not exist cannot be open, so that reports (0, nil).
// Anything dmsetup cannot answer confidently - permissions, a locked device
// state, output that is not a single number - is returned as an error, and
// callers must treat it like a non-zero count: uncertainty means somebody may
// be holding the volume.
func OpenCount(name string) (int, error) {
	output, err := commands.Dmsetup("info",
		"--columns",
		"--noheadings",
		"--options", "open",
		upperName(name),
	)
	if err != nil {
		if dmDeviceAbsent(output.Combined) {
			return 0, nil
		}
		return 0, err
	}
	fields := strings.Fields(string(output.Stdout))
	if len(fields) != 1 {
		return 0, fmt.Errorf("unexpected dmsetup open report for %s: %q",
			upperName(name), string(output.Stdout))
	}
	open, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0, fmt.Errorf("could not parse the open count of %s: %w", upperName(name), err)
	}
	if open < 0 {
		return 0, fmt.Errorf("negative open count for %s: %d", upperName(name), open)
	}
	return open, nil
}
