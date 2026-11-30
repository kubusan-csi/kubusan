// SPDX-License-Identifier: Apache-2.0

package node

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// End-to-end proof of the FIFREEZE/FITHAW ioctls against a real kernel:
// a loop-mounted ext4 file system, frozen through the production code
// path (ioctlFreezeMount, including its st_dev superblock guard), with a
// writer goroutine that must HANG while the superblock is frozen and
// complete after the production thaw.
//
// This is the test that catches ioctl-constant regressions which every
// mock happily accepts: the PR #98 live validation found the first one
// (type 'f' instead of 'X' - no kernel has ever answered anything but
// ENOTTY to that), which no amount of faked freezeOps could see.
//
// Requires root and a kernel with loop support; both are absent in
// unprivileged CI containers, so the test skips there and MUST run in
// any real environment test (lab VMs have it).  Run it with e.g.
//
//	sudo env PATH="$PATH" HOME="$HOME" \
//	    go test ./internal/manager/node/ -run TestFreezeIoctlOnRealFileSystem -v

//nolint:gocyclo // one linear lifecycle script (loop, mount, freeze, writer, thaw); every branch is a reality gate, splitting it would scatter the sequence
func TestFreezeIoctlOnRealFileSystem(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: FIFREEZE/FITHAW and loop mounts are privileged")
	}
	for _, bin := range []string{"losetup", "mkfs.ext4"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed: cannot build a real test file system", bin)
		}
	}

	dir := t.TempDir()
	backing := filepath.Join(dir, "fs.img")
	f, err := os.Create(backing) // #nosec G304 -- path inside our own t.TempDir()
	if err != nil {
		t.Fatalf("create backing file: %v", err)
	}
	if err := f.Truncate(64 << 20); err != nil {
		t.Fatalf("size backing file: %v", err)
	}
	_ = f.Close()

	// #nosec G204 -- fixed arguments over the TempDir file / loop we set up
	loopOut, err := exec.Command("losetup", "-f", "--show", backing).CombinedOutput()
	loop := strings.TrimSpace(string(loopOut))
	if err != nil {
		// Loop support is a host-kernel module: absent in LXC-style
		// containers even for root ("failed to set up loop device").
		t.Skipf("no loop device available here: %v (%s)", err, loopOut)
	}
	defer func() {
		_ = exec.Command("losetup", "-d", loop).Run() // #nosec G204 -- our own loop device
	}()

	// #nosec G204 -- fixed arguments over the loop device we set up
	if out, err := exec.Command("mkfs.ext4", "-q", "-F", loop).CombinedOutput(); err != nil {
		t.Fatalf("mkfs.ext4 %s: %v (%s)", loop, err, out)
	}
	mountpoint := filepath.Join(dir, "mnt")
	if err := os.MkdirAll(mountpoint, 0o750); err != nil {
		t.Fatalf("create mountpoint: %v", err)
	}
	mounted := false
	mountTarget := volumeMount{MajorMinor: "unset"}
	defer func() {
		// Order matters: a frozen superblock can never be unmounted, and
		// thawing an unfrozen file system maps to success by design.
		if mounted {
			if _, err := ioctlThawMount(mountTarget); err != nil {
				t.Errorf("cleanup thaw on %s: %v", mountTarget.Path, err)
			}
			// #nosec G204 -- fixed arguments over the mountpoint we set up
			if out, err := exec.Command("umount", mountpoint).CombinedOutput(); err != nil {
				t.Errorf("cleanup umount: %v (%s)", err, out)
			}
		}
	}()

	// #nosec G204 -- fixed arguments over the loop device we set up
	if out, err := exec.Command("mount", loop, mountpoint).CombinedOutput(); err != nil {
		t.Fatalf("mount %s: %v (%s)", loop, err, out)
	}
	mounted = true

	info, err := os.Stat(mountpoint)
	if err != nil {
		t.Fatalf("stat mountpoint: %v", err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("unsupported stat type %T", info.Sys())
	}
	major, minor := decomposeDevice(st.Dev)
	mountTarget = volumeMount{Path: mountpoint, MajorMinor: fmt.Sprintf("%d:%d", major, minor)}

	// The regression itself, named: the ioctl number the first PR #98
	// revision sent (_IOWR('f', 119, int)) is unknown to every kernel.
	probe, err := os.Open(mountpoint) // #nosec G304 -- our own mountpoint
	if err != nil {
		t.Fatalf("open mountpoint: %v", err)
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, probe.Fd(), 0xC0046677, 0); errno != syscall.ENOTTY {
		t.Errorf("the old _IOWR('f',119,int) constant returned %v, want ENOTTY (kernel header changed?)", errno)
	}
	_ = probe.Close()

	// Freeze through the production path: fd via hostRootPrefix, st_dev
	// guard, FIFREEZE.
	if err := ioctlFreezeMount(mountTarget); err != nil {
		t.Fatalf("FIFREEZE through production path: %v", err)
	}
	t.Logf("frozen: %s (loop %s)", mountTarget.Path, loop)

	// A writer must block while the file system is frozen: on ext4 both
	// the open-for-write and the write ride the frozen journal.
	writes := make(chan error, 1)
	go func() {
		// #nosec G304 -- file inside the test's own mount
		f, err := os.OpenFile(filepath.Join(mountpoint, "probe"), os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			writes <- fmt.Errorf("open: %w", err)
			return
		}
		if _, err := f.Write([]byte("hello")); err != nil {
			writes <- fmt.Errorf("write: %w", err)
			_ = f.Close()
			return
		}
		_ = f.Close()
		writes <- nil
	}()
	select {
	case err := <-writes:
		t.Fatalf("writer completed while the file system was frozen (err=%v): the ioctl did not freeze the superblock", err)
	case <-time.After(3 * time.Second):
		t.Log("writer hangs while frozen: confirmed")
	}

	// And the production thaw must release it.  (The reported "really
	// thawed" bool is pinned by the unit-level spy tests; here we only
	// need the release itself.)
	if _, err := ioctlThawMount(mountTarget); err != nil {
		t.Fatalf("FITHAW through production path (writer still blocked!): %v", err)
	}
	select {
	case err := <-writes:
		if err != nil {
			t.Fatalf("writer failed after thaw: %v", err)
		}
		t.Log("writer completed after thaw: confirmed")
	case <-time.After(15 * time.Second):
		t.Fatal("writer still blocked 15s after a successful thaw")
	}

	// FITHAW on an unfrozen superblock: the kernel demands a frozen one
	// and answers EINVAL ("nothing frozen") - the blind ensure-thaw
	// design rests on ioctlThawMount translating exactly that into
	// success, so a repeated or pointless thaw is still a clean pass -
	// and reports thawed=false, which is what keeps the KubusanThawed
	// event honest.
	if thawed, err := ioctlThawMount(mountTarget); err != nil {
		t.Errorf("blind FITHAW on an unfrozen superblock must map to success, got: %v", err)
	} else if thawed {
		t.Errorf("nothing was frozen, thawed must be false")
	}
	// And name the kernel contract the translation implements: the raw
	// ioctl is NOT a silent no-op (older kernels before the unified
	// freeze may differ, hence the OR).
	thawer, err := os.Open(mountpoint) // #nosec G304 -- our own mountpoint
	if err != nil {
		t.Fatalf("open mountpoint for the raw thaw probe: %v", err)
	}
	defer func() { _ = thawer.Close() }()
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, thawer.Fd(), ioctlFITHAW, 0); errno != 0 && errno != syscall.EINVAL {
		t.Errorf("raw FITHAW on an unfrozen superblock returned %v, want success or EINVAL", errno)
	}
}
