// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"k8s.io/mount-utils"

	"gitlab.com/kubesan/kubesan/api/v1alpha1"
)

// The heavy blkid/mkfs/mount orchestration inside mount-utils'
// SafeFormatAndMount is exercised by the integration suites. This covers
// the staging request path that delegates to it, including the
// idempotency short-circuit when the target is already a mount point.
func TestNodeStageVolumeFilesystem(t *testing.T) {
	vol := newVolume(t, "pvc-fs", func(v *v1alpha1.Volume) {
		// Attach watch must pass without a reconciler.
		v.Status.AttachedToNodes = []string{stageNode}
	})
	s := newTestNodeServer(t, vol)

	staging := t.TempDir()
	// Pre-register the staging path as an existing mount so formatAndMount
	// returns early: the file system is already mounted.
	s.mounter = mount.NewFakeMounter([]mount.MountPoint{{Path: staging, Device: vol.Status.Path}})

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
}

func TestNodeStageVolumeBlockReplacesExistingSymlink(t *testing.T) {
	vol := newVolume(t, "pvc-block", func(v *v1alpha1.Volume) {
		v.Status.AttachedToNodes = []string{stageNode}
	})
	s := newTestNodeServer(t, vol)

	staging := filepath.Join(t.TempDir(), "stage")
	// A stale symlink is removed and replaced with the correct one.
	if err := os.Symlink("/dev/nowhere", staging); err != nil {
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
	if err != nil {
		t.Fatalf("staging path is not a symlink: %v", err)
	}
	if got != vol.Status.Path {
		t.Errorf("symlink target = %q, want %q", got, vol.Status.Path)
	}
}
