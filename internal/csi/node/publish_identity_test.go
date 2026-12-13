// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/mount-utils"
)

// Finding KSA-04: the idempotent re-publish acknowledged "the target is
// a mount point" without checking WHICH mount - a stale bind of another
// volume, or a writable bind replayed against a readonly=true request,
// passed as success.  An idempotent success is only allowed after the
// existing mount has been verified against the request: the source must
// be the device the volume is staged from, and req.Readonly must be
// enforced against the mount's effective flags (an MS_BIND|MS_REMOUNT|
// MS_RDONLY pass, erroring out when enforcement fails).  Foreign state
// is refused untouched - cleaning it up could tear down another
// volume's publication.

const identDevice = "/dev/mapper/kubusan-upper-pvc-fs-ident"

// stagedFilesystemMount builds the mount table a healthy publication
// leaves behind: the volume's device mounted at the staging path, and a
// bind of that very device at the target (the kernel records the
// device, not the staging path, as the bind's source).
func stagedFilesystemMount(staging, target string, readonly bool) []mount.MountPoint {
	opts := []string{"rw", "bind"}
	if readonly {
		opts = []string{"ro", "bind"}
	}
	return []mount.MountPoint{
		{Device: identDevice, Path: staging, Type: "ext4"},
		{Device: identDevice, Path: target, Type: "ext4", Opts: opts},
	}
}

// mountCall records one mountSyscall invocation.
type mountCall struct {
	target string
	flags  uintptr
}

// installFakeMountSyscall replaces the kernel entry point for the
// duration of the test and returns the recorded calls.
func installFakeMountSyscall(t *testing.T, err error) *[]mountCall {
	t.Helper()
	calls := &[]mountCall{}
	old := mountSyscall
	t.Cleanup(func() { mountSyscall = old })
	mountSyscall = func(source, target, fstype string, flags uintptr, data string) error {
		*calls = append(*calls, mountCall{target: target, flags: flags})
		return err
	}
	return calls
}

func TestNodePublishVolumeIdentityAckMatches(t *testing.T) {
	vol := stagedVolume(t, "pvc-fs-ident")

	dir := t.TempDir()
	staging := filepath.Join(dir, "stage")
	target := filepath.Join(dir, "target")
	for _, p := range []string{staging, target} {
		if err := os.MkdirAll(p, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	s := newTestNodeServer(t, vol)
	fm := mount.NewFakeMounter(stagedFilesystemMount(staging, target, false))
	s.mounter = fm

	req := publishReq("pvc-fs-ident", staging, target, false)
	req.VolumeCapability = mountCaps("ext4")
	if _, err := s.NodePublishVolume(context.Background(), req); err != nil {
		t.Fatalf("re-publish of the same rw publication: %v", err)
	}
	if len(fm.GetLog()) != 0 {
		t.Errorf("no mount or unmount may be attempted on a matching publication, got %v", fm.GetLog())
	}
}

func TestNodePublishVolumeIdentityEnforcesReadonly(t *testing.T) {
	vol := stagedVolume(t, "pvc-fs-ident")

	dir := t.TempDir()
	staging := filepath.Join(dir, "stage")
	target := filepath.Join(dir, "target")
	for _, p := range []string{staging, target} {
		if err := os.MkdirAll(p, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	newReq := func(ro bool) *csi.NodePublishVolumeRequest {
		req := publishReq("pvc-fs-ident", staging, target, ro)
		req.VolumeCapability = mountCaps("ext4")
		return req
	}

	t.Run("writable mount replayed as readonly: remounted ro, then acked", func(t *testing.T) {
		s := newTestNodeServer(t, vol)
		fm := mount.NewFakeMounter(stagedFilesystemMount(staging, target, false))
		s.mounter = fm
		calls := installFakeMountSyscall(t, nil)

		if _, err := s.NodePublishVolume(context.Background(), newReq(true)); err != nil {
			t.Fatalf("readonly re-publish over a writable mount: %v", err)
		}
		if len(*calls) != 1 {
			t.Fatalf("mount syscalls = %v, want exactly the read-only remount", *calls)
		}
		if (*calls)[0].target != target {
			t.Errorf("remount target = %q, want %q", (*calls)[0].target, target)
		}
		// The remount must carry MS_BIND|MS_REMOUNT|MS_RDONLY: without
		// MS_BIND the kernel takes the whole superblock (and with it the
		// staging mount and every other bind of the volume) read-only;
		// without MS_RDONLY the mount stays writable, which is the bug.
		if want := uintptr(unix.MS_BIND | unix.MS_REMOUNT | unix.MS_RDONLY); (*calls)[0].flags != want {
			t.Errorf("remount flags = %#x, want %#x (MS_BIND|MS_REMOUNT|MS_RDONLY)", (*calls)[0].flags, want)
		}
		// The bind this call found must not be unmounted or stacked.
		for _, a := range fm.GetLog() {
			t.Errorf("no mount/unmount action expected, got %v", a)
		}
	})

	t.Run("failed read-only remount: error, no ack, existing mount untouched", func(t *testing.T) {
		s := newTestNodeServer(t, vol)
		fm := mount.NewFakeMounter(stagedFilesystemMount(staging, target, false))
		s.mounter = fm
		installFakeMountSyscall(t, errors.New("mount operation errno: 30 read-only file system"))

		_, err := s.NodePublishVolume(context.Background(), newReq(true))
		if status.Code(err) != codes.Internal {
			t.Fatalf("err = %v, want Internal", err)
		}
		if !strings.Contains(err.Error(), "read-only") {
			t.Errorf("err = %v, want the read-only enforcement failure named", err)
		}
		if len(fm.GetLog()) != 0 {
			t.Errorf("the mount that predates this call must not be unmounted or stacked, got %v", fm.GetLog())
		}
		if len(fm.MountPoints) != 2 {
			t.Errorf("mount table must be untouched, got %v", fm.MountPoints)
		}
		if _, statErr := os.Lstat(target); statErr != nil {
			t.Errorf("target %q must be left in place (err=%v)", target, statErr)
		}
	})

	t.Run("already read-only: acked without another remount", func(t *testing.T) {
		s := newTestNodeServer(t, vol)
		s.mounter = mount.NewFakeMounter(stagedFilesystemMount(staging, target, true))
		calls := installFakeMountSyscall(t, nil)

		if _, err := s.NodePublishVolume(context.Background(), newReq(true)); err != nil {
			t.Fatalf("readonly re-publish of a readonly publication: %v", err)
		}
		if len(*calls) != 0 {
			t.Errorf("no remount expected on an already read-only mount, got %v", *calls)
		}
	})

	t.Run("read-only mount for a writable request: refused", func(t *testing.T) {
		s := newTestNodeServer(t, vol)
		fm := mount.NewFakeMounter(stagedFilesystemMount(staging, target, true))
		s.mounter = fm

		_, err := s.NodePublishVolume(context.Background(), newReq(false))
		if err == nil {
			t.Fatal("a writable request must not ack a read-only mount")
		}
		if len(fm.GetLog()) != 0 {
			t.Errorf("no mount/unmount action expected, got %v", fm.GetLog())
		}
	})
}

func TestNodePublishVolumeIdentityForeignMount(t *testing.T) {
	vol := stagedVolume(t, "pvc-fs-ident")

	dir := t.TempDir()
	staging := filepath.Join(dir, "stage")
	target := filepath.Join(dir, "target")
	for _, p := range []string{staging, target} {
		if err := os.MkdirAll(p, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	newReq := func() *csi.NodePublishVolumeRequest {
		req := publishReq("pvc-fs-ident", staging, target, false)
		req.VolumeCapability = mountCaps("ext4")
		return req
	}

	t.Run("target bound from another volume's device", func(t *testing.T) {
		s := newTestNodeServer(t, vol)
		fm := mount.NewFakeMounter([]mount.MountPoint{
			{Device: identDevice, Path: staging, Type: "ext4"},
			{Device: "/dev/mapper/kubusan-upper-pvc-other", Path: target, Type: "ext4", Opts: []string{"rw", "bind"}},
		})
		s.mounter = fm

		_, err := s.NodePublishVolume(context.Background(), newReq())
		if status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("err = %v, want FailedPrecondition", err)
		}
		if !strings.Contains(err.Error(), "kubusan-upper-pvc-other") {
			t.Errorf("err = %v, want the foreign source named", err)
		}
		// The foreign mount belongs to somebody else: no unmount, no
		// mount, no removal of the target.
		if len(fm.GetLog()) != 0 {
			t.Errorf("a foreign mount must not be touched, got %v", fm.GetLog())
		}
		if _, statErr := os.Lstat(target); statErr != nil {
			t.Errorf("target %q must be left in place (err=%v)", target, statErr)
		}
	})

	t.Run("staging path is not mounted on this node", func(t *testing.T) {
		s := newTestNodeServer(t, vol)
		fm := mount.NewFakeMounter([]mount.MountPoint{
			{Device: identDevice, Path: target, Type: "ext4", Opts: []string{"rw", "bind"}},
		})
		s.mounter = fm

		_, err := s.NodePublishVolume(context.Background(), newReq())
		if status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("err = %v, want FailedPrecondition", err)
		}
		if len(fm.GetLog()) != 0 {
			t.Errorf("nothing may be mounted or unmounted here, got %v", fm.GetLog())
		}
	})
}
