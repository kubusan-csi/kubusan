// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/mount-utils"
	"k8s.io/utils/exec"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// Finding RO-1: NodePublishVolume must honour req.Readonly.  For
// Filesystem volumes the bind mount has to be established read-only;
// for Block volumes the shared device has to be made read-only at the
// kernel level before the symlink is handed out.  The driver must never
// silently return a writable publish for a read-only request: a
// failing mechanism fails the publish.

// recordingMounter wraps the fake mounter and records the option lists
// of every Mount call, which FakeMounter itself throws away - they are
// exactly what pins "readonly honoured" for Filesystem volumes.
type recordingMounter struct {
	*mount.FakeMounter
	options [][]string
}

func (m *recordingMounter) Mount(source, target, fstype string, options []string) error {
	m.options = append(m.options, slices.Clone(options))
	return m.FakeMounter.Mount(source, target, fstype, options)
}

func publishReq(id, staging, target string, ro bool) *csi.NodePublishVolumeRequest {
	return &csi.NodePublishVolumeRequest{
		VolumeId:          id,
		TargetPath:        target,
		StagingTargetPath: staging,
		VolumeCapability:  blockCapability(),
		Readonly:          ro,
	}
}

func stagedVolume(t *testing.T, name string) *v1alpha1.Volume {
	t.Helper()
	return newVolume(t, name, func(v *v1alpha1.Volume) {
		v.Spec.AttachToNodes = []string{stageNode}
	})
}

func TestNodePublishVolumeFilesystemReadonly(t *testing.T) {
	s := newTestNodeServer(t, stagedVolume(t, "pvc-fs-ro"))
	rm := &recordingMounter{FakeMounter: mount.NewFakeMounter(nil)}
	s.mounter = rm

	staging := t.TempDir()
	target := filepath.Join(t.TempDir(), "target")
	req := publishReq("pvc-fs-ro", staging, target, true)
	req.VolumeCapability = mountCaps("ext4")
	if _, err := s.NodePublishVolume(context.Background(), req); err != nil {
		t.Fatalf("readonly publish: %v", err)
	}
	if len(rm.options) != 1 {
		t.Fatalf("mount calls = %d, want exactly 1: %v", len(rm.options), rm.options)
	}
	if !slices.Contains(rm.options[0], "bind") || !slices.Contains(rm.options[0], "ro") {
		t.Errorf("mount options = %v, want bind + ro (mount-utils turns that into the bind/remount/ro pair)", rm.options[0])
	}
}

func TestNodePublishVolumeFilesystemWritableKeepsBind(t *testing.T) {
	s := newTestNodeServer(t, stagedVolume(t, "pvc-fs-rw"))
	rm := &recordingMounter{FakeMounter: mount.NewFakeMounter(nil)}
	s.mounter = rm

	req := publishReq("pvc-fs-rw", t.TempDir(), filepath.Join(t.TempDir(), "target"), false)
	req.VolumeCapability = mountCaps("ext4")
	if _, err := s.NodePublishVolume(context.Background(), req); err != nil {
		t.Fatalf("writable publish: %v", err)
	}
	if len(rm.options) != 1 || !slices.Contains(rm.options[0], "bind") || slices.Contains(rm.options[0], "ro") {
		t.Errorf("mount options = %v, want bind without ro", rm.options)
	}
}

// A failing mount for a readonly Filesystem publish must fail the
// publish (Internal) and clean up the created target, exactly like the
// writable path.
func TestNodePublishVolumeFilesystemReadonlyMountFailure(t *testing.T) {
	s := newTestNodeServer(t, stagedVolume(t, "pvc-fs-ro"))
	s.mounter = &failingMounter{FakeMounter: mount.NewFakeMounter(nil), mountErr: errors.New("mount: operation not permitted")}

	target := filepath.Join(t.TempDir(), "target")
	req := publishReq("pvc-fs-ro", t.TempDir(), target, true)
	req.VolumeCapability = mountCaps("ext4")
	_, err := s.NodePublishVolume(context.Background(), req)
	if status.Code(err) != codes.Internal {
		t.Fatalf("err = %v, want Internal", err)
	}
	if !strings.Contains(err.Error(), "bind-mount") {
		t.Errorf("err = %v, want the bind-mount failure to be surfaced", err)
	}
	if _, statErr := os.Lstat(target); !os.IsNotExist(statErr) {
		t.Errorf("target %q should have been removed after the failed mount (err=%v)", target, statErr)
	}
}

func TestNodePublishVolumeBlockReadonlySetsDeviceRO(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("blockdev", 0, "1") // --setro succeeds; --getro reports 1

	s := newTestNodeServer(t, stagedVolume(t, "pvc-blk-ro"))
	s.exec = exec.New()

	staging := filepath.Join(t.TempDir(), "stage")
	target := filepath.Join(t.TempDir(), "target")
	if _, err := s.NodePublishVolume(context.Background(), publishReq("pvc-blk-ro", staging, target, true)); err != nil {
		t.Fatalf("readonly block publish: %v", err)
	}

	calls := fake.Calls("blockdev")
	if len(calls) != 2 {
		t.Fatalf("blockdev calls = %v, want --setro then --getro", calls)
	}
	if len(calls[0]) != 2 || calls[0][0] != "--setro" || calls[0][1] != staging {
		t.Errorf("first blockdev call = %v, want [--setro %s]", calls[0], staging)
	}
	if len(calls[1]) != 2 || calls[1][0] != "--getro" || calls[1][1] != staging {
		t.Errorf("second blockdev call = %v, want [--getro %s]", calls[1], staging)
	}
	got, err := os.Readlink(target)
	if err != nil || got != staging {
		t.Errorf("symlink = %q (err %v), want %q", got, err, staging)
	}
}

// The read-only enforcement runs BEFORE the symlink exists: if the
// kernel refuses (or the state cannot be verified), no device path is
// handed out at all.
func TestNodePublishVolumeBlockReadonlyFailureRefusesPublish(t *testing.T) {
	t.Run("setro fails", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("blockdev", 1, "")

		s := newTestNodeServer(t, stagedVolume(t, "pvc-blk-ro"))
		s.exec = exec.New()

		staging := filepath.Join(t.TempDir(), "stage")
		target := filepath.Join(t.TempDir(), "target")
		_, err := s.NodePublishVolume(context.Background(), publishReq("pvc-blk-ro", staging, target, true))
		if status.Code(err) != codes.Internal {
			t.Fatalf("err = %v, want Internal", err)
		}
		if !strings.Contains(err.Error(), "read-only") {
			t.Errorf("err = %v, want it to name the read-only enforcement", err)
		}
		if _, lerr := os.Lstat(target); !os.IsNotExist(lerr) {
			t.Errorf("target symlink must not exist after a failed enforcement (err=%v)", lerr)
		}
		if calls := fake.Calls("blockdev"); len(calls) != 1 {
			t.Errorf("blockdev calls = %v, want only the failed --setro", calls)
		}
	})

	t.Run("device still writable after setro", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.AddSequence("blockdev",
			fakeexec.Result{ExitCode: 0, Stdout: ""},  // --setro succeeds
			fakeexec.Result{ExitCode: 0, Stdout: "0"}) // --getro reports writable

		s := newTestNodeServer(t, stagedVolume(t, "pvc-blk-ro"))
		s.exec = exec.New()

		staging := filepath.Join(t.TempDir(), "stage")
		target := filepath.Join(t.TempDir(), "target")
		_, err := s.NodePublishVolume(context.Background(), publishReq("pvc-blk-ro", staging, target, true))
		if status.Code(err) != codes.Internal {
			t.Fatalf("err = %v, want Internal", err)
		}
		if !strings.Contains(err.Error(), "still writable") {
			t.Errorf("err = %v, want the verification failure to be surfaced", err)
		}
		if _, lerr := os.Lstat(target); !os.IsNotExist(lerr) {
			t.Errorf("target symlink must not exist when the device stayed writable (err=%v)", lerr)
		}
	})
}

func TestNodePublishVolumeBlockWritableDoesNotTouchRO(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("blockdev", 0, "1")

	s := newTestNodeServer(t, stagedVolume(t, "pvc-blk-rw"))
	s.exec = exec.New()

	staging := filepath.Join(t.TempDir(), "stage")
	target := filepath.Join(t.TempDir(), "target")
	if _, err := s.NodePublishVolume(context.Background(), publishReq("pvc-blk-rw", staging, target, false)); err != nil {
		t.Fatalf("writable block publish: %v", err)
	}
	if calls := fake.Calls("blockdev"); len(calls) != 0 {
		t.Errorf("blockdev calls = %v, want none for a writable publish", calls)
	}
}
