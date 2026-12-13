// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/mount-utils"
	"k8s.io/utils/exec"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// The heavy blkid/mkfs/mount orchestration inside mount-utils'
// SafeFormatAndMount is exercised by the integration suites. This covers
// the staging request path that delegates to it.
//
// An already-mounted staging target is not mounted again - but the
// resize still runs (finding KSA-04): a retry whose first attempt died
// between "mounted" and "resized" must complete the enlargement, so
// the mount and the resize are separate retryable steps rather than one
// early return.  The pending resize is what mount-utils reports for an
// ext4 device here (it lets resize2fs do the size comparison), so this
// test scripts the whole retry conversation.
func TestNodeStageVolumeFilesystemAlreadyMountedStillResizes(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("blockdev", 0, "0") // the device is writable
	fake.Add("blkid", 0, "TYPE=ext4")
	fake.Add("resize2fs", 0, "")

	vol := newVolume(t, "pvc-fs", func(v *v1alpha1.Volume) {
		// Attach watch must pass without a reconciler.
		v.Status.AttachedToNodes = []string{stageNode}
	})
	s := newTestNodeServer(t, vol)
	s.exec = exec.New()

	staging := t.TempDir()
	// Pre-register the staging path as an existing mount of the volume's
	// own device: formatAndMount must not mount again.
	s.mounter = mount.NewFakeMounter([]mount.MountPoint{{Path: staging, Device: vol.Status.Path, Type: "ext4"}})

	if _, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
		VolumeId:          "pvc-fs",
		StagingTargetPath: staging,
		VolumeCapability:  mountCap("ext4"),
	}); err != nil {
		t.Fatalf("NodeStageVolume: %v", err)
	}
	// Nothing new was mounted (already mounted) and no symlink was made.
	for _, a := range s.mounter.(*mount.FakeMounter).GetLog() {
		if a.Action == mount.FakeActionMount {
			t.Errorf("unexpected mount action on an already-mounted target: %v", a)
		}
	}
	// The resize step ran against the volume's device: the previous code
	// returned early here and left the file system permanently
	// unenlarged after a "mount OK, resize failed" retry.
	calls := fake.Calls("resize2fs")
	if len(calls) != 1 || len(calls[0]) != 1 || calls[0][0] != vol.Status.Path {
		t.Errorf("resize2fs calls = %v, want exactly one resize of %s", calls, vol.Status.Path)
	}
}

// A symlink at the staging path that points at a DIFFERENT device is a
// conflict, not something to overwrite (finding KSA-04): the link may be
// another volume's staging, and replacing it would silently repoint that
// volume's consumers.  Only kubelet's placeholder (a plain directory) is
// replaced.
func TestNodeStageVolumeBlockConflictingSymlinkIsRefused(t *testing.T) {
	vol := newVolume(t, "pvc-block", func(v *v1alpha1.Volume) {
		v.Status.AttachedToNodes = []string{stageNode}
	})
	s := newTestNodeServer(t, vol)

	staging := filepath.Join(t.TempDir(), "stage")
	if err := os.Symlink("/dev/nowhere", staging); err != nil {
		t.Fatal(err)
	}

	_, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
		VolumeId:          "pvc-block",
		StagingTargetPath: staging,
		VolumeCapability:  blockCapability(),
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("err = %v, want FailedPrecondition", err)
	}
	got, rerr := os.Readlink(staging)
	if rerr != nil || got != "/dev/nowhere" {
		t.Errorf("the conflicting symlink must be left alone, found %q (err=%v)", got, rerr)
	}
}

// kubelet places an empty directory where a block volume is staged: it
// is a placeholder, not state, and is replaced by the symlink.
func TestNodeStageVolumeBlockReplacesPlaceholderDir(t *testing.T) {
	vol := newVolume(t, "pvc-block", func(v *v1alpha1.Volume) {
		v.Status.AttachedToNodes = []string{stageNode}
	})
	s := newTestNodeServer(t, vol)

	staging := filepath.Join(t.TempDir(), "stage")
	if err := os.Mkdir(staging, 0o750); err != nil {
		t.Fatal(err)
	}

	if _, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
		VolumeId:          "pvc-block",
		StagingTargetPath: staging,
		VolumeCapability:  blockCapability(),
	}); err != nil {
		t.Fatalf("NodeStageVolume: %v", err)
	}
	got, err := os.Readlink(staging)
	if err != nil || got != vol.Status.Path {
		t.Errorf("symlink = %q (err %v), want %q", got, err, vol.Status.Path)
	}
}
