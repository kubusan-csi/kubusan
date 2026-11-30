// SPDX-License-Identifier: Apache-2.0

package quiesce

import (
	"errors"
	"syscall"
	"testing"

	"github.com/go-logr/logr"
)

// TestFithawOnUnfrozenPath: FITHAW anywhere that is not a frozen
// superblock must never claim to have unfrozen something, and must
// never pretend success.  Depending on the file system and our
// privileges the kernel answers EINVAL ("nothing frozen", translated to
// a clean (false, nil)), ENOTBLK, or EPERM (e.g. tmpfs demands
// CAP_SYS_ADMIN even to thaw); the last two must surface as errors so a
// caller never mistakes "could not check" for "nothing was frozen".
func TestFithawOnUnfrozenPath(t *testing.T) {
	thawed, err := Fithaw(t.TempDir())
	if thawed {
		t.Error("Fithaw claims it unfroze a plain directory")
	}
	if err != nil && isErrno(err, syscall.EINVAL) {
		t.Error("EINVAL must be translated to the clean no-op (false, nil)")
	}
}

func isErrno(err error, target syscall.Errno) bool {
	var errno syscall.Errno
	return errors.As(err, &errno) && errno == target
}

func TestThawBeforeUnmountNeverPanics(t *testing.T) {
	// The unmount sites call this unconditionally, on paths that may be
	// gone by the time it runs; its whole contract is "log and move on".
	ThawBeforeUnmount(logr.Discard(), t.TempDir())
	ThawBeforeUnmount(logr.Discard(), "/definitely/not/here")
}
