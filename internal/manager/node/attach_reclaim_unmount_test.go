// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/go-logr/logr"

	"kubusan.io/kubusan/internal/common/commands"
)

// staleTestDev is the fake volume device behind the staging mounts below.
const staleTestDev = "253:7"

// TestStaleUnmountThawsBeforeUmount pins the frozen-umount rule on the host sweep:
// every stale kubelet mount gets a blind FITHAW (through the host-root
// view of the mount) strictly before its umount, because umounting a
// frozen superblock on kernel 6.19 succeeds yet pins the dm device at
// open=1 forever (and the next mount comes back frozen).
func TestStaleUnmountThawsBeforeUmount(t *testing.T) {
	oldMM, oldInfo, oldThaw, oldRun := hostDeviceMajorMinor, readHostMountinfo, preUnmountThaw, runOnHost
	t.Cleanup(func() {
		hostDeviceMajorMinor, readHostMountinfo, preUnmountThaw, runOnHost = oldMM, oldInfo, oldThaw, oldRun
	})

	hostDeviceMajorMinor = func(string) (string, bool) { return staleTestDev, true }
	// One staging mount and one zombie bind below the kubelet root for
	// 253:7; one unrelated mount must be left alone.
	readHostMountinfo = func() ([]byte, error) {
		return []byte(strings.Join([]string{
			"91 22 " + staleTestDev + " / /var/lib/kubelet/plugins/kubernetes.io/csi/kubusan/c87b/globalmount rw - ext4 rw",
			"92 91 " + staleTestDev + " /sub /var/lib/kubelet/pods/aaa/volumes/kubernetes.io~csi/pv-b/mount rw - ext4 rw",
			"93 22 8:1 / /home rw - ext4 rw",
		}, "\n")), nil
	}
	var events []string
	preUnmountThaw = func(_ logr.Logger, path string) { events = append(events, "thaw:"+path) }
	runOnHost = func(_ context.Context, command ...string) (commands.Output, error) {
		events = append(events, strings.Join(command, " "))
		return commands.Output{}, nil
	}

	unmountStaleKubeletMounts(context.Background(), logr.Discard(), "/dev/mapper/kubusan-upper-default-x")

	// deepest-first: bind gets its thaw+umount before the global mount,
	// each thaw immediately preceding the umount it protects.  The thaw
	// runs against the host-root view of the mount (the manager process,
	// not nsenter), the umount against the host path via nsenter.
	want := []string{
		"thaw:/proc/1/root/var/lib/kubelet/pods/aaa/volumes/kubernetes.io~csi/pv-b/mount",
		"umount /var/lib/kubelet/pods/aaa/volumes/kubernetes.io~csi/pv-b/mount",
		"thaw:/proc/1/root/var/lib/kubelet/plugins/kubernetes.io/csi/kubusan/c87b/globalmount",
		"umount /var/lib/kubelet/plugins/kubernetes.io/csi/kubusan/c87b/globalmount",
	}
	if strings.Join(events, "\n") != strings.Join(want, "\n") {
		t.Errorf("event sequence:\n%v\nwant:\n%v", events, want)
	}
}

// TestStaleUnmountThawFailureStillUmounts: the guard is best-effort - a
// thaw that cannot run (a missing device node, EACCES on the open) must
// never block the umount the sweep is there to perform.
func TestStaleUnmountThawFailureStillUmounts(t *testing.T) {
	oldMM, oldInfo, oldThaw, oldRun := hostDeviceMajorMinor, readHostMountinfo, preUnmountThaw, runOnHost
	t.Cleanup(func() {
		hostDeviceMajorMinor, readHostMountinfo, preUnmountThaw, runOnHost = oldMM, oldInfo, oldThaw, oldRun
	})

	hostDeviceMajorMinor = func(string) (string, bool) { return staleTestDev, true }
	readHostMountinfo = func() ([]byte, error) {
		return []byte("91 22 " + staleTestDev + " / /var/lib/kubelet/plugins/kubernetes.io/csi/kubusan/c87b/globalmount rw - ext4 rw"), nil
	}
	// The production guard swallows errors internally; the seam stands in
	// for it having done so on an unreachable path: no panic, umount runs.
	preUnmountThaw = func(logr.Logger, string) {}
	umounts := 0
	runOnHost = func(_ context.Context, command ...string) (commands.Output, error) {
		umounts++
		return commands.Output{}, errors.New("umount failed: target is busy")
	}

	unmountStaleKubeletMounts(context.Background(), logr.Discard(), "/dev/mapper/kubusan-upper-default-x")

	if umounts != 1 {
		t.Errorf("umount attempts = %d, want 1 (thaw trouble must not skip the umount)", umounts)
	}
}

// TestStaleUnmountNoDeviceNoUnmount: without a local device node (never
// attached here, or already detached) the sweep must not touch the host
// mount table at all.
func TestStaleUnmountNoDeviceNoUnmount(t *testing.T) {
	oldMM, oldInfo, oldRun := hostDeviceMajorMinor, readHostMountinfo, runOnHost
	t.Cleanup(func() { hostDeviceMajorMinor, readHostMountinfo, runOnHost = oldMM, oldInfo, oldRun })

	hostDeviceMajorMinor = func(string) (string, bool) { return "", false }
	infoRead := false
	readHostMountinfo = func() ([]byte, error) { infoRead = true; return nil, nil }
	runOnHost = func(_ context.Context, command ...string) (commands.Output, error) {
		t.Errorf("host command %v without a local device node", command)
		return commands.Output{}, nil
	}

	unmountStaleKubeletMounts(context.Background(), logr.Discard(), "/dev/mapper/kubusan-upper-default-x")

	if infoRead {
		t.Error("host mount table read although no local device exists")
	}
}
