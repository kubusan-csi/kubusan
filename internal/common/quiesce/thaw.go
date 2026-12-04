// SPDX-License-Identifier: Apache-2.0

// Package quiesce holds the primitives of volume quiescing that more
// than one binary needs.  Today that is one ioctl: unfreezing a file
// system through a mounted path.
//
// The kernel fact this package exists for (measured on the lab3 node,
// kernel 6.19, see the lab3 evidence round): umount of a FROZEN file
// system succeeds - exit 0, mount gone from the table - but the kernel
// never releases the superblock's hold on the backing block device.
// The device mapper device sits at open=1 with zero userspace holders,
// dmsetup remove answers EBUSY forever, and every remount of the device
// comes back still frozen: the first write hangs in D state in
// mnt_want_write -> percpu_rwsem_wait and not even a timeout escapes.
// The only way out is FITHAW issued through a mountable path on that
// same superblock (FITHAW on the raw block device answers EINVAL), and
// the state does not travel with the LV to another node.  So any code
// that unmounts a volume mount MUST thaw it first, whoever froze it and
// whether or not anyone remembers freezing it; that is one ioctl on an
// already-open fd and it kills the whole leak class.
package quiesce

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"github.com/go-logr/logr"
)

// IoctlFITHAW is _IOWR('X', 120, int) from linux/fs.h (see also the
// derivation comment in internal/manager/node/freeze.go).
const IoctlFITHAW = uintptr(0xC0045878)

// Fithaw issues FITHAW (unfreeze) against the mounted file system at
// path and reports whether the ioctl actually unfroze anything.  Like
// the node watchdog's ensure-thaw, it is deliberately blind: an
// unfrozen superblock answers EINVAL ("nothing frozen"), a file system
// without freeze support answers the same way and has nothing to thaw,
// and both translate to a clean (false, nil).  A path that is not a
// mount at all answers ENOTBLK; that is reported as an error, because
// callers that pass a mount path usually mean it.
func Fithaw(path string) (bool, error) {
	// #nosec G304 -- the path is a volume mount path handed to us by the
	// CSI call or read from the host mount table; whoever controls those
	// controls the node already.
	f, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("opening %s for FITHAW: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), IoctlFITHAW, 0); errno != 0 {
		if errors.Is(errno, syscall.EINVAL) {
			return false, nil // nothing was frozen here
		}
		return false, fmt.Errorf("FITHAW on %s: %w", path, errno)
	}
	return true, nil
}

// ThawBeforeUnmount is the one-line rule every driver unmount site
// obeys: best-effort FITHAW on the mount, loudly logged when it does
// thaw something (on a healthy stack nothing should be frozen at
// unmount time - the watchdog releases every window).  It cannot fail:
// a thaw failure must never block an unmount - the unmount either
// succeeds - and then the device leak the kernel leaves behind is the
// detach path's problem to recover - or it fails busy, which the
// caller already handles.
func ThawBeforeUnmount(log logr.Logger, path string) {
	thawed, err := Fithaw(path)
	if err != nil {
		log.Error(err, "pre-unmount thaw could not run; unmounting anyway", "path", path)
		return
	}
	if thawed {
		log.Info("thawed a frozen file system before unmounting it (a freeze window should have released it first)", "path", path)
	}
}
