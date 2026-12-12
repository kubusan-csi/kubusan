// SPDX-License-Identifier: Apache-2.0

package commands

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Circular loop relics (issue #354)
// ---------------------------------
//
// The teardown of a KubeVirt live migration can leave, on the source
// node, a read-only /dev/loopN whose BACKING FILE is the kubelet
// volumeDevices globalMap path of the migrated volume - and that path
// is a bind of the volume's kubusan-upper dm device.  The loop thus
// reads its own dm target: a circular stack (loop -> dm bridge -> LV),
// sitting in the exact window where the dm bridge is the handoff
// placeholder.  Any LVM label scan that opens the loop AIOs through it
// and can block uninterruptibly forever (v0.21.0-rc2 forensics: the
// wedged scan's fds were loop0-3 + kubusan-upper-pvc-...).
//
// global_filter (config.LvmLockdConfig) keeps the driver's own scans
// off loop devices, but a relic is more than scan bait: it pins the dm
// target (dmsetup remove answers EBUSY, kubelet's UnmapBlockVolume
// loops on "target is busy"), so the detach of the volume itself
// stalls, and OTHER LVM users on the host (admins, pvscan, udev rules)
// still see the device.  The fix mirrors what the maintainers had to
// do by hand during the incident: recognize the circularity - a loop
// whose backing resolves to one of the driver's kubusan dm targets -
// and release it with `losetup -d` before the next LVM action runs on
// the node.
//
// Scope is deliberately the driver's OWN dm devices (name prefix
// "kubusan-", see internal/common/dm).  Those exist to be detached on
// volume teardown, so a loop pinning one is by definition a relic of a
// consumer that is already gone (or of the runtime's block-volume
// plumbing); releasing it matches kubelet's own unmap intent.  Loops on
// foreign dm targets (someone's integrity/dm-crypt setup on their own
// LV) are NOT touched - that is a data path, not our teardown residue.
//
// Releasing the loop is the documented first clearing step of the
// wedge; if a scan is already stuck BEHIND it, the task leaves D as
// soon as the carrier releases (issue #354 dossier: "losetup -d ...
// dmsetup suspend --noflush + error-table => D-lvm verliess D sofort").

const (
	// deviceMapperMajor is the kernel's device-mapper block major
	// (Documentation/admin-guide/devices.txt: 253).  A stat of the
	// loop's backing reports it as %t in hex ("fd").
	deviceMapperMajor = 253

	// kubusanDmPrefix is the name prefix of every dm device the driver
	// creates (kubusan-lower-*/kubusan-upper-*, internal/common/dm);
	// it doubles as the dm UUID prefix ("--uuid <name>").
	kubusanDmPrefix = "kubusan-"

	// defaultLoopGuardInterval bounds how often the rate-limited guard
	// MaybeDetachDmBackedLoops repeats its enumeration on a hot code
	// path (the lockspace starter's 30 s pass, the lease keeper's 5 s
	// pass).  The enumeration itself is three metadata-only commands
	// per loop device; the interval keeps the ADDITIVE cost off the
	// keeper loop, not off recovery: a relic appearing right after a
	// guard pass is cleared by the next one, at most
	// loopGuardInterval later - two orders of magnitude below any
	// human-relevant wedge window.
	defaultLoopGuardInterval = 30 * time.Second
)

// loopAllLinePattern matches a `losetup --all` listing line
//
//	/dev/loop1: [64770]:1310 (/var/lib/kubelet/.../volume-mode-pvc-e3da...)
//
// The bracketed pair is (device, inode) of the backing file - device
// in hex, inode decimal; the path is whatever opened the loop, which
// for the relic is the kubelet globalMap bind, not /dev/.
var loopAllLinePattern = regexp.MustCompile(`^(/dev/loop\d+): \[[0-9a-fA-F]+\]:\d+ \((.*)\)$`)

// DetachDmBackedLoops enumerates the host's loop devices and releases
// every loop whose backing file resolves to one of the driver's own
// device-mapper targets (kubusan-lower-*/kubusan-upper-*), returning
// the released loop device paths.  Each release is logged loudly
// (AUTO-REPAIR line) because a loop pinning a live dm target is exactly
// the issue #354 relic.
//
// Every command involved is metadata-only: `losetup --all` enumerates
// kernel loop state, `stat` reads the inode of the backing path (never
// opens the device), `cat /sys/dev/block/<maj>:<min>/dm/name` reads
// sysfs, and `losetup --detach` closes the loop's backing fd without
// touching in-flight dm I/O.  None of them can enter the circular
// stack the way a label scan does.
func DetachDmBackedLoops() ([]string, error) {
	logger := log.FromContext(context.Background())

	// All guard commands run UNBOUNDED (RunOnHostWithTimeout(-1, ...)):
	// every one of them is pure metadata (kernel loop state, stat,
	// sysfs) that cannot enter the circular stack, and skipping the
	// timeout wrapper keeps the guard from adding wrapper invocations to
	// every bounded host command's bookkeeping.
	output, err := RunOnHostWithTimeout(-1, "losetup", "--all")
	if err != nil {
		// No losetup (unlikely; util-linux is in the host's base) or a
		// host we cannot nsenter.  Degrade: the global_filter already
		// keeps OUR scans off loops, this is the extra release step.
		return nil, fmt.Errorf("could not enumerate loop devices: %s: %w", excerptOneLine(output.Combined), err)
	}

	var detached []string
	for _, line := range strings.Split(string(output.Stdout), "\n") {
		match := loopAllLinePattern.FindStringSubmatch(strings.TrimSpace(line))
		if match == nil {
			continue
		}
		loopDev, backing := match[1], match[2]
		if backing == "" {
			continue
		}
		dmName, circular := dmNameOfBlockPath(backing)
		if !circular {
			continue
		}
		if !strings.HasPrefix(dmName, kubusanDmPrefix) {
			// A loop on somebody else's dm device is their data path.
			logger.V(1).Info("loop device is backed by a foreign dm target; leaving it alone",
				"loop", loopDev, "backing", backing, "dm", dmName)
			continue
		}
		if _, err := RunOnHostWithTimeout(-1, "losetup", "--detach", loopDev); err != nil {
			logger.Error(err, "could not release the circular loop device; the dm target stays pinned",
				"loop", loopDev, "backing", backing, "dm", dmName)
			continue
		}
		logger.Error(nil, "AUTO-REPAIR: released a loop device whose backing file is a kubusan dm target - the circular teardown relic that wedged LVM scans behind P_global (issue #354); it pinned the dm target against the volume's detach",
			"loop", loopDev, "backing", backing, "dm", dmName)
		detached = append(detached, loopDev)
	}
	return detached, nil
}

// dmNameOfBlockPath resolves a host path (a loop's backing file) to the
// name of the device-mapper target it is, and reports whether it is a
// dm-backed block device at all.  stat tells us "block special file"
// plus major/minor (hex); sysfs (/sys/dev/block/<maj>:<min>/dm/name)
// answers the dm name - absent for non-dm devices, where the cat fails
// cleanly.  Nothing here opens the device, which is the whole point.
func dmNameOfBlockPath(hostPath string) (string, bool) {
	st, err := RunOnHostWithTimeout(-1, "stat", "-c", "%F %t %T", hostPath)
	if err != nil {
		return "", false
	}
	fields := strings.Fields(string(st.Stdout))
	if len(fields) != 5 || fields[0] != "block" || fields[1] != "special" || fields[2] != "file" {
		return "", false
	}
	major, err := strconv.ParseInt(fields[3], 16, 32)
	if err != nil || major != deviceMapperMajor {
		return "", false
	}
	minor, err := strconv.ParseInt(fields[4], 16, 32)
	if err != nil {
		return "", false
	}
	nameOut, err := RunOnHostWithTimeout(-1, "cat", fmt.Sprintf("/sys/dev/block/%d:%d/dm/name", major, minor))
	if err != nil {
		return "", false
	}
	name := strings.TrimSpace(string(nameOut.Stdout))
	if name == "" {
		return "", false
	}
	return name, true
}

// dmBackedLoopReleaser is the seam MaybeDetachDmBackedLoops runs; a var
// so unit tests can count guard runs without faking losetup.
var dmBackedLoopReleaser = DetachDmBackedLoops

var (
	loopGuardMu       sync.Mutex
	loopGuardChecked  time.Time
	loopGuardInterval = defaultLoopGuardInterval
	// loopGuardClock is a var for deterministic interval tests.
	loopGuardClock = time.Now
)

// MaybeDetachDmBackedLoops is the rate-limited front for
// DetachDmBackedLoops used on periodic paths (lockspace pass, lease
// keeper pass): the enumeration runs at most once per
// loopGuardInterval per process, and a running guard is never
// re-entered.  Returns the released loops (empty when rate-limited).
// Errors are logged, not returned - the guard must never fail the LVM
// work it protects; the global_filter is that work's own protection.
func MaybeDetachDmBackedLoops() []string {
	loopGuardMu.Lock()
	now := loopGuardClock()
	if !loopGuardChecked.IsZero() && now.Sub(loopGuardChecked) < loopGuardInterval {
		loopGuardMu.Unlock()
		return nil
	}
	loopGuardChecked = now
	loopGuardMu.Unlock()

	released, err := dmBackedLoopReleaser()
	if err != nil {
		log.FromContext(context.Background()).V(1).Info(
			"loop relic guard could not enumerate loop devices (continuing: the injected global_filter keeps LVM scans off loops regardless)",
			"err", err.Error())
	}
	return released
}

// resetLoopGuardForTests clears the rate limiter; test-only helper.
func resetLoopGuardForTests() {
	loopGuardMu.Lock()
	defer loopGuardMu.Unlock()
	loopGuardChecked = time.Time{}
}
