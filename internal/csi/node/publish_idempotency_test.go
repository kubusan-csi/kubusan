// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/mount-utils"
)

// Finding: NodePublishVolume was not idempotent.  Kubelet replays the
// call across its restarts, and the unconditional bind stacked one more
// mount on the target per replay while NodeUnpublishVolume only ever
// removes the top one; the block symlink path had the same replay as a
// remove-and-recreate, briefly unresolvable for consumers.  A replay
// now completes as a no-op success when the contract is already in
// place.

func TestNodePublishVolumeFilesystemIdempotent(t *testing.T) {
	vol := stagedVolume(t, "pvc-fs-idem")
	target := filepath.Join(t.TempDir(), "target")
	if err := os.MkdirAll(target, 0o750); err != nil {
		t.Fatal(err)
	}

	t.Run("already-mounted target succeeds without stacking", func(t *testing.T) {
		s := newTestNodeServer(t, vol)
		// The kernel records the staged volume's DEVICE as the source of
		// its bind (not the staging path), so a publication that matches
		// the request shows the same device at both paths.
		fm := mount.NewFakeMounter([]mount.MountPoint{
			{Device: "/dev/mapper/kubusan-upper-pvc-fs-idem", Path: "/staging", Type: "ext4"},
			{Device: "/dev/mapper/kubusan-upper-pvc-fs-idem", Path: target, Type: "ext4", Opts: []string{"rw", "bind"}},
		})
		s.mounter = fm

		req := publishReq("pvc-fs-idem", "/staging", target, false)
		req.VolumeCapability = mountCaps("ext4")
		if _, err := s.NodePublishVolume(context.Background(), req); err != nil {
			t.Fatalf("re-publish on a mounted target: %v", err)
		}
		if len(fm.GetLog()) != 0 {
			t.Errorf("no mount may be attempted on an already-mounted target, got %v", fm.GetLog())
		}
		if len(fm.MountPoints) != 2 {
			t.Errorf("mount was stacked: %v", fm.MountPoints)
		}
	})

	t.Run("genuine IsMountPoint failure still errors", func(t *testing.T) {
		s := newTestNodeServer(t, vol)
		s.mounter = &failingMounter{
			FakeMounter: mount.NewFakeMounter(nil),
			isMPErr:     errors.New("failed to open /proc/self/mountinfo"),
		}

		req := publishReq("pvc-fs-idem", "/staging", target, false)
		req.VolumeCapability = mountCaps("ext4")
		_, err := s.NodePublishVolume(context.Background(), req)
		if status.Code(err) != codes.Internal {
			t.Fatalf("err = %v, want Internal", err)
		}
	})

	t.Run("missing target reads as not-mounted and mounts", func(t *testing.T) {
		s := newTestNodeServer(t, vol)
		fm := mount.NewFakeMounter(nil)
		s.mounter = fm

		missing := filepath.Join(t.TempDir(), "target")
		req := publishReq("pvc-fs-idem", "/staging", missing, false)
		req.VolumeCapability = mountCaps("ext4")
		if _, err := s.NodePublishVolume(context.Background(), req); err != nil {
			t.Fatalf("first publish to a fresh target: %v", err)
		}
		if len(fm.GetLog()) != 1 {
			t.Errorf("mount actions = %v, want exactly the bind mount", fm.GetLog())
		}
	})

	// The fake mounter reports the fs.ErrNotExist contract the real
	// mount-utils Mounter keeps (Interface docs: "should return
	// ErrNotExist when the directory does not exist"); pin that the
	// probe treats it as "not mounted", not as a hard error.
	t.Run("fs.ErrNotExist from the probe falls through", func(t *testing.T) {
		s := newTestNodeServer(t, vol)
		fresh := filepath.Join(t.TempDir(), "target")
		s.mounter = &failingMounter{
			FakeMounter: mount.NewFakeMounter(nil),
			isMPErr:     &fs.PathError{Op: "stat", Path: fresh, Err: fs.ErrNotExist},
			isMP:        false,
		}
		// IsMountPoint erroring with ErrNotExist must not abort; the
		// mount below then fails in the fake the same way it would
		// outside - the assertion here is the error is NOT the probe
		// failure.
		req := publishReq("pvc-fs-idem", "/staging", fresh, false)
		req.VolumeCapability = mountCaps("ext4")
		_, err := s.NodePublishVolume(context.Background(), req)
		if err == nil {
			return // fake mount succeeded: fine, probe did not abort
		}
		if !errors.Is(err, fs.ErrNotExist) || status.Code(err) != codes.Internal {
			t.Fatalf("err = %v, want the mount attempt to have proceeded (not a probe abort)", err)
		}
	})
}

func TestNodePublishVolumeBlockIdempotent(t *testing.T) {
	t.Run("matching symlink succeeds in place", func(t *testing.T) {
		s := newTestNodeServer(t, stagedVolume(t, "pvc-blk-idem"))

		dir := t.TempDir()
		staging := filepath.Join(dir, "stage")
		target := filepath.Join(dir, "target")
		if err := os.Symlink(staging, target); err != nil {
			t.Fatal(err)
		}
		before, err := os.Lstat(target)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := s.NodePublishVolume(context.Background(),
			publishReq("pvc-blk-idem", staging, target, false)); err != nil {
			t.Fatalf("re-publish with the symlink already correct: %v", err)
		}
		after, err := os.Lstat(target)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(before, after) {
			t.Error("the symlink must be left in place, not removed and recreated")
		}
	})

	t.Run("foreign symlink is still replaced", func(t *testing.T) {
		s := newTestNodeServer(t, stagedVolume(t, "pvc-blk-idem"))

		dir := t.TempDir()
		staging := filepath.Join(dir, "stage")
		target := filepath.Join(dir, "target")
		if err := os.Symlink(filepath.Join(dir, "somewhere-else"), target); err != nil {
			t.Fatal(err)
		}

		if _, err := s.NodePublishVolume(context.Background(),
			publishReq("pvc-blk-idem", staging, target, false)); err != nil {
			t.Fatalf("re-publish replacing a foreign symlink: %v", err)
		}
		got, err := os.Readlink(target)
		if err != nil || got != staging {
			t.Errorf("symlink = %q (err %v), want %q", got, err, staging)
		}
	})
}
