// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/mount-utils"
)

// Finding KSA-04 (rollback half): mount-utils establishes a read-only
// bind in two kernel steps - the plain bind, then the bind+remount pass.
// When the second step fails, the FIRST one already succeeded: a
// writable bind sat at the target while the publish returned an error,
// and the only "cleanup" was an os.Remove that silently failed on the
// busy directory.  Kubelet's next retry then acknowledged that writable
// mount.  A bind created by the failing call must now be unmounted and
// its path removed, and an unmount that fails (EBUSY) must be reported,
// not swallowed.  A mount that predates the call is never touched.

// partialMounter simulates mount-utils' two-step read-only bind: the
// bind itself lands in the table, the remount pass fails.
type partialMounter struct {
	*mount.FakeMounter
}

func (m *partialMounter) Mount(source, target, fstype string, options []string) error {
	if err := m.FakeMounter.Mount(source, target, fstype, options); err != nil {
		return err
	}
	return errors.New("mount failed: exit status 32 (bind+remount,ro pass)")
}

func TestNodePublishVolumeRollsBackOwnBind(t *testing.T) {
	vol := stagedVolume(t, "pvc-fs-rb")

	staging := t.TempDir()
	target := filepath.Join(t.TempDir(), "target")

	newReq := func() *csi.NodePublishVolumeRequest {
		req := publishReq("pvc-fs-rb", staging, target, true)
		req.VolumeCapability = mountCaps("ext4")
		return req
	}

	t.Run("bind created, read-only pass failed: bind unmounted and target removed", func(t *testing.T) {
		s := newTestNodeServer(t, vol)
		fm := &partialMounter{FakeMounter: mount.NewFakeMounter(nil)}
		s.mounter = fm

		_, err := s.NodePublishVolume(context.Background(), newReq())
		if status.Code(err) != codes.Internal {
			t.Fatalf("err = %v, want Internal", err)
		}
		if !strings.Contains(err.Error(), "bind-mount") {
			t.Errorf("err = %v, want the bind-mount failure surfaced", err)
		}
		if len(fm.MountPoints) != 0 {
			t.Errorf("the bind this call created must be unmounted, table = %v", fm.MountPoints)
		}
		var unmounted bool
		for _, a := range fm.GetLog() {
			if a.Action == mount.FakeActionUnmount && a.Target == target {
				unmounted = true
			}
		}
		if !unmounted {
			t.Errorf("expected an unmount of %q, got %v", target, fm.GetLog())
		}
		if _, statErr := os.Lstat(target); !os.IsNotExist(statErr) {
			t.Errorf("target %q must be removed after the rollback (err=%v)", target, statErr)
		}
	})

	t.Run("unmount busy: both failures reported, nothing silently removed", func(t *testing.T) {
		s := newTestNodeServer(t, vol)
		fm := &partialMounter{FakeMounter: mount.NewFakeMounter(nil)}
		fm.UnmountFunc = func(path string) error { return syscall.EBUSY }
		s.mounter = fm

		_, err := s.NodePublishVolume(context.Background(), newReq())
		if status.Code(err) != codes.Internal {
			t.Fatalf("err = %v, want Internal", err)
		}
		if !strings.Contains(err.Error(), "busy") {
			t.Errorf("err = %v, want the EBUSY unmount failure named, not swallowed", err)
		}
		// The busy bind is still there - say so instead of pretending
		// the rollback succeeded.
		if len(fm.MountPoints) != 1 {
			t.Errorf("the busy bind must remain reported, table = %v", fm.MountPoints)
		}
	})

	t.Run("mount failed before creating anything: target directory removed", func(t *testing.T) {
		s := newTestNodeServer(t, vol)
		s.mounter = &failingMounter{
			FakeMounter: mount.NewFakeMounter(nil),
			mountErr:    errors.New("mount: permission denied"),
		}

		_, err := s.NodePublishVolume(context.Background(), newReq())
		if status.Code(err) != codes.Internal {
			t.Fatalf("err = %v, want Internal", err)
		}
		if _, statErr := os.Lstat(target); !os.IsNotExist(statErr) {
			t.Errorf("target %q must be removed after the failed mount (err=%v)", target, statErr)
		}
	})
}
