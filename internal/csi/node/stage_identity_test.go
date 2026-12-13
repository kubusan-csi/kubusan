// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"os"
	"path/filepath"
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

// Finding KSA-04 (staging half): the mount and the resize must be
// retried as separate steps, and "already mounted" is only success if
// what is mounted is the volume's OWN device - a stale mount of another
// device must not be resized and handed out.

func TestNodeStageVolumeFilesystemForeignMountIsRefused(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("blockdev", 0, "0")
	fake.Add("blkid", 0, "TYPE=ext4")
	fake.Add("resize2fs", 0, "")

	vol := newVolume(t, "pvc-fs-foreign", func(v *v1alpha1.Volume) {
		v.Status.AttachedToNodes = []string{stageNode}
	})
	s := newTestNodeServer(t, vol)
	s.exec = exec.New()

	staging := t.TempDir()
	// Something else's device is mounted at the staging path.
	s.mounter = mount.NewFakeMounter([]mount.MountPoint{
		{Path: staging, Device: "/dev/mapper/kubusan-upper-other", Type: "ext4"},
	})

	// The request's fsType is irrelevant to the verdict: the identity
	// check refuses the mount before any format or mount decision.
	_, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
		VolumeId:          "pvc-fs-foreign",
		StagingTargetPath: staging,
		VolumeCapability:  mountCap("xfs"),
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("err = %v, want FailedPrecondition", err)
	}
	if !strings.Contains(err.Error(), "kubusan-upper-other") {
		t.Errorf("err = %v, want the foreign device named", err)
	}
	// The foreign mount is left untouched: nothing resized, nothing
	// mounted over.
	if calls := fake.Calls("resize2fs"); len(calls) != 0 {
		t.Errorf("the foreign file system must not be resized, got %v", calls)
	}
	for _, a := range s.mounter.(*mount.FakeMounter).GetLog() {
		if a.Action == mount.FakeActionMount {
			t.Errorf("nothing may be mounted over a foreign mount, got %v", a)
		}
	}
}

func TestNodeStageVolumeBlockReplaysMatchingSymlink(t *testing.T) {
	vol := newVolume(t, "pvc-block-idem", func(v *v1alpha1.Volume) {
		v.Status.AttachedToNodes = []string{stageNode}
	})
	s := newTestNodeServer(t, vol)

	staging := filepath.Join(t.TempDir(), "stage")
	if err := os.Symlink(vol.Status.Path, staging); err != nil {
		t.Fatal(err)
	}
	before, err := os.Lstat(staging)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
		VolumeId:          "pvc-block-idem",
		StagingTargetPath: staging,
		VolumeCapability:  blockCapability(),
	}); err != nil {
		t.Fatalf("re-stage with the symlink already correct: %v", err)
	}

	after, err := os.Lstat(staging)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Error("the symlink must be left in place, not removed and recreated")
	}
}
