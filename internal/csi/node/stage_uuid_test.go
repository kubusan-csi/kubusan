// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/mount-utils"
	"k8s.io/utils/exec"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// A snapshot/clone copy of an xfs file system carries the source UUID,
// which the kernel refuses to mount twice on one node.  Staging such a
// volume must regenerate the UUID (replaying a possibly dirty log via a
// temporary nouuid mount first) and leave everything else alone.

const uuidTestDevice = "/dev/mapper/kubusan-upper-pvc-restore"

func cloneVolume() *v1alpha1.Volume {
	volume := &v1alpha1.Volume{}
	volume.Name = "pvc-restore"
	volume.Spec.Contents.ContentsType = v1alpha1.VolumeContentsTypeCloneSnapshot
	return volume
}

// fakeXfsSysfs points xfsSysfsUUIDGlob at a directory tree holding one
// uuid file per mounted xfs file system.
func fakeXfsSysfs(t *testing.T, uuids ...string) {
	t.Helper()

	root := t.TempDir()
	for i, uuid := range uuids {
		dir := filepath.Join(root, "xfs"+strconv.Itoa(i))
		if err := os.Mkdir(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "uuid"), []byte(uuid+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	old := xfsSysfsUUIDGlob
	xfsSysfsUUIDGlob = filepath.Join(root, "xfs*", "uuid")
	t.Cleanup(func() { xfsSysfsUUIDGlob = old })
}

func TestEnsureUniqueFilesystemUUIDRegeneratesOnConflict(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("blkid", 0, "DEVNAME="+uuidTestDevice+"\nUUID=aaa\nTYPE=xfs\n")
	fake.Add("xfs_admin", 0, "Setting changing UUID to ...")
	fakeXfsSysfs(t, "aaa") // the source is mounted on this node

	mounter := mount.NewFakeMounter(nil)
	s := &NodeServer{mounter: mounter, exec: exec.New()}

	if err := s.ensureUniqueFilesystemUUID(context.Background(), cloneVolume(), uuidTestDevice, "/staging"); err != nil {
		t.Fatalf("ensureUniqueFilesystemUUID: %v", err)
	}

	// Recovered through a temporary mount of the device as xfs (with
	// the nouuid option, which FakeMounter does not record but the live
	// suite verifies)...
	var mounted *mount.FakeAction
	for i := range mounter.GetLog() {
		if action := mounter.GetLog()[i]; action.Action == string(mount.FakeActionMount) {
			mounted = &mounter.GetLog()[i]
		}
	}
	if mounted == nil {
		t.Fatal("expected a temporary mount for log replay, FakeMounter log shows none")
	}
	if mounted.FSType != "xfs" || mounted.Source != uuidTestDevice {
		t.Errorf("temporary mount = %+v, want device %s as xfs", mounted, uuidTestDevice)
	}
	if mps, _ := mounter.List(); len(mps) != 0 {
		t.Errorf("the temporary mount must be cleaned up, mount points left: %+v", mps)
	}

	// ...and then given a fresh UUID.
	calls := fake.Calls("xfs_admin")
	if len(calls) != 1 {
		t.Fatalf("xfs_admin calls = %d, want 1", len(calls))
	}
	want := []string{"-U", "generate", uuidTestDevice}
	if len(calls[0]) != 3 || calls[0][0] != want[0] || calls[0][1] != want[1] || calls[0][2] != want[2] {
		t.Errorf("xfs_admin args = %v, want %v", calls[0], want)
	}
}

func TestEnsureUniqueFilesystemUUIDNoOps(t *testing.T) {
	t.Run("no UUID conflict with anything mounted", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("blkid", 0, "DEVNAME="+uuidTestDevice+"\nUUID=aaa\nTYPE=xfs\n")
		fakeXfsSysfs(t, "zzz") // a different xfs is mounted

		mounter := mount.NewFakeMounter(nil)
		s := &NodeServer{mounter: mounter, exec: exec.New()}

		if err := s.ensureUniqueFilesystemUUID(context.Background(), cloneVolume(), uuidTestDevice, "/staging"); err != nil {
			t.Fatalf("ensureUniqueFilesystemUUID: %v", err)
		}
		if calls := fake.Calls("xfs_admin"); len(calls) != 0 {
			t.Errorf("xfs_admin must not run without a conflict: %v", calls)
		}
		if mps, _ := mounter.List(); len(mps) != 0 {
			t.Errorf("no mount is needed without a conflict: %+v", mps)
		}
	})

	t.Run("ext4 copies mount fine with a duplicate UUID", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("blkid", 0, "DEVNAME="+uuidTestDevice+"\nUUID=aaa\nTYPE=ext4\n")
		fakeXfsSysfs(t, "aaa")

		mounter := mount.NewFakeMounter(nil)
		s := &NodeServer{mounter: mounter, exec: exec.New()}

		if err := s.ensureUniqueFilesystemUUID(context.Background(), cloneVolume(), uuidTestDevice, "/staging"); err != nil {
			t.Fatalf("ensureUniqueFilesystemUUID: %v", err)
		}
		if calls := fake.Calls("xfs_admin"); len(calls) != 0 {
			t.Errorf("xfs_admin must not run for ext4: %v", calls)
		}
	})

	t.Run("unformatted copy is left to formatAndMount", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("blkid", 2, "") // blkid exits 2 on unrecognized content
		fakeXfsSysfs(t)

		mounter := mount.NewFakeMounter(nil)
		s := &NodeServer{mounter: mounter, exec: exec.New()}

		if err := s.ensureUniqueFilesystemUUID(context.Background(), cloneVolume(), uuidTestDevice, "/staging"); err != nil {
			t.Fatalf("ensureUniqueFilesystemUUID: %v", err)
		}
		if calls := fake.Calls("xfs_admin"); len(calls) != 0 {
			t.Errorf("xfs_admin must not run on an unformatted device: %v", calls)
		}
	})

	t.Run("idempotent re-stage of an already mounted target", func(t *testing.T) {
		fake := fakeexec.New(t)
		fakeXfsSysfs(t)

		mounter := mount.NewFakeMounter([]mount.MountPoint{{Path: "/staging", Device: uuidTestDevice}})
		s := &NodeServer{mounter: mounter, exec: exec.New()}

		if err := s.ensureUniqueFilesystemUUID(context.Background(), cloneVolume(), uuidTestDevice, "/staging"); err != nil {
			t.Fatalf("ensureUniqueFilesystemUUID: %v", err)
		}
		if calls := fake.Calls("blkid"); len(calls) != 0 {
			t.Errorf("already mounted staging must short-circuit before any tool: %v", calls)
		}
	})
}

func TestEnsureUniqueFilesystemUUIDFailures(t *testing.T) {
	t.Run("xfs_admin failure is reported", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("blkid", 0, "DEVNAME="+uuidTestDevice+"\nUUID=aaa\nTYPE=xfs\n")
		fake.Add("xfs_admin", 1, "filesystem is mounted")
		fakeXfsSysfs(t, "aaa")

		mounter := mount.NewFakeMounter(nil)
		s := &NodeServer{mounter: mounter, exec: exec.New()}

		err := s.ensureUniqueFilesystemUUID(context.Background(), cloneVolume(), uuidTestDevice, "/staging")
		if status.Code(err) != codes.Internal {
			t.Fatalf("error = %v, want Internal", err)
		}
	})

	t.Run("unmount after recovery is reported", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("blkid", 0, "DEVNAME="+uuidTestDevice+"\nUUID=aaa\nTYPE=xfs\n")
		fakeXfsSysfs(t, "aaa")

		mounter := mount.NewFakeMounter(nil)
		mounter.UnmountFunc = func(string) error { return os.ErrInvalid }
		s := &NodeServer{mounter: mounter, exec: exec.New()}

		err := s.ensureUniqueFilesystemUUID(context.Background(), cloneVolume(), uuidTestDevice, "/staging")
		if status.Code(err) != codes.Internal {
			t.Fatalf("error = %v, want Internal", err)
		}
		if calls := fake.Calls("xfs_admin"); len(calls) != 0 {
			t.Errorf("xfs_admin must not run when the recovery mount could not be torn down: %v", calls)
		}
	})
}
