// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/mount-utils"

	"kubusan.io/kubusan/api/v1alpha1"
)

// failingMounter wraps the fake mounter so a single operation (Mount, or
// the IsMountPoint probe) can be made to fail, exercising the error
// branches that the always-succeeding FakeMounter cannot reach.
type failingMounter struct {
	*mount.FakeMounter
	mountErr error
	isMPErr  error
	isMP     bool
}

func (m *failingMounter) Mount(source, target, fstype string, options []string) error {
	if m.mountErr != nil {
		return m.mountErr
	}
	return m.FakeMounter.Mount(source, target, fstype, options)
}

func (m *failingMounter) IsMountPoint(file string) (bool, error) {
	if m.isMPErr != nil {
		return false, m.isMPErr
	}
	return m.isMP, nil
}

func mountCap(fsType string) *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: fsType}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
	}
}

func TestNodePublishVolumeValidation(t *testing.T) {
	staged := newVolume(t, "pvc-stage", func(v *v1alpha1.Volume) {
		v.Spec.AttachToNodes = []string{stageNode}
	})
	otherNode := newVolume(t, "pvc-othernode", func(v *v1alpha1.Volume) {
		v.Spec.AttachToNodes = []string{"elsewhere"}
	})
	s := newTestNodeServer(t, staged, otherNode)
	ctx := context.Background()

	newReq := func() *csi.NodePublishVolumeRequest {
		return &csi.NodePublishVolumeRequest{
			VolumeId:          "pvc-stage",
			TargetPath:        filepath.Join(t.TempDir(), "target"),
			StagingTargetPath: "/staging/pvc-stage",
			VolumeCapability:  blockCapability(),
		}
	}

	tests := []struct {
		name string
		mut  func(*csi.NodePublishVolumeRequest)
		want codes.Code
	}{
		{"invalid id", func(r *csi.NodePublishVolumeRequest) { r.VolumeId = "NOT AN ID" }, codes.InvalidArgument},
		{"publish context rejected", func(r *csi.NodePublishVolumeRequest) { r.PublishContext = map[string]string{"x": "y"} }, codes.InvalidArgument},
		{"missing target path", func(r *csi.NodePublishVolumeRequest) { r.TargetPath = "" }, codes.InvalidArgument},
		{"missing staging target path", func(r *csi.NodePublishVolumeRequest) { r.StagingTargetPath = "" }, codes.InvalidArgument},
		{"missing capability", func(r *csi.NodePublishVolumeRequest) { r.VolumeCapability = nil }, codes.InvalidArgument},
		{"invalid capability", func(r *csi.NodePublishVolumeRequest) {
			r.VolumeCapability = &csi.VolumeCapability{
				AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
				AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
			}
		}, codes.InvalidArgument},
		{"volume not found", func(r *csi.NodePublishVolumeRequest) { r.VolumeId = "pvc-absent" }, codes.NotFound},
		{"not staged on node", func(r *csi.NodePublishVolumeRequest) { r.VolumeId = "pvc-othernode" }, codes.FailedPrecondition},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := newReq()
			tc.mut(req)
			_, err := s.NodePublishVolume(ctx, req)
			requireNodeCode(t, err, tc.want)
		})
	}
}

func TestNodePublishVolumeDeletionInProgress(t *testing.T) {
	dying := newVolume(t, "pvc-dying", func(v *v1alpha1.Volume) {
		now := metav1.Now()
		v.DeletionTimestamp = &now
		v.Finalizers = []string{"test/keep"}
		v.Spec.AttachToNodes = []string{stageNode}
	})
	s := newTestNodeServer(t, dying)
	_, err := s.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
		VolumeId:          "pvc-dying",
		TargetPath:        filepath.Join(t.TempDir(), "target"),
		StagingTargetPath: "/staging/pvc-dying",
		VolumeCapability:  blockCapability(),
	})
	requireNodeCode(t, err, codes.FailedPrecondition)
}

func TestNodePublishVolumeBlockSymlink(t *testing.T) {
	vol := newVolume(t, "pvc-block", func(v *v1alpha1.Volume) {
		v.Spec.AttachToNodes = []string{stageNode}
	})
	s := newTestNodeServer(t, vol)

	staging := filepath.Join(t.TempDir(), "stage")
	target := filepath.Join(t.TempDir(), "target")
	if _, err := s.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
		VolumeId:          "pvc-block",
		TargetPath:        target,
		StagingTargetPath: staging,
		VolumeCapability:  blockCapability(),
	}); err != nil {
		t.Fatalf("NodePublishVolume: %v", err)
	}
	got, err := os.Readlink(target)
	if err != nil {
		t.Fatalf("target is not a symlink: %v", err)
	}
	if got != staging {
		t.Errorf("symlink target = %q, want %q", got, staging)
	}
}

func TestNodePublishVolumeFilesystemBindMount(t *testing.T) {
	vol := newVolume(t, "pvc-fs", func(v *v1alpha1.Volume) {
		v.Spec.AttachToNodes = []string{stageNode}
	})
	s := newTestNodeServer(t, vol)
	fm := mount.NewFakeMounter(nil)
	s.mounter = fm

	staging := t.TempDir()
	target := filepath.Join(t.TempDir(), "target")
	if _, err := s.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
		VolumeId:          "pvc-fs",
		TargetPath:        target,
		StagingTargetPath: staging,
		VolumeCapability:  mountCap("ext4"),
	}); err != nil {
		t.Fatalf("NodePublishVolume: %v", err)
	}
	if fi, err := os.Stat(target); err != nil || !fi.IsDir() {
		t.Errorf("target %q should be a created directory (err=%v)", target, err)
	}
	var mounted bool
	for _, a := range fm.GetLog() {
		if a.Action == mount.FakeActionMount && a.Target == target {
			mounted = true
		}
	}
	if !mounted {
		t.Errorf("expected a bind mount recorded at %q, got %v", target, fm.GetLog())
	}
}

// A bind mount that fails must clean up the target directory it created
// and return the mount error.
func TestNodePublishVolumeBindMountFailure(t *testing.T) {
	vol := newVolume(t, "pvc-fs", func(v *v1alpha1.Volume) {
		v.Spec.AttachToNodes = []string{stageNode}
	})
	s := newTestNodeServer(t, vol)
	s.mounter = &failingMounter{FakeMounter: mount.NewFakeMounter(nil), mountErr: errors.New("mount: permission denied")}

	target := filepath.Join(t.TempDir(), "target")
	_, err := s.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
		VolumeId:          "pvc-fs",
		TargetPath:        target,
		StagingTargetPath: t.TempDir(),
		VolumeCapability:  mountCap("ext4"),
	})
	if err == nil {
		t.Fatal("expected the mount error to be surfaced")
	}
	// Characterization test from PR #35: it pinned the then-current
	// behavior of surfacing the raw error (status code Unknown). The
	// behavior was intentionally changed so that filesystem failures are
	// reported as codes.Internal (gRPC error-code hygiene).
	if got := status.Code(err); got != codes.Internal {
		t.Errorf("code = %v, want Internal (wrapped filesystem failure)", got)
	}
	if _, statErr := os.Lstat(target); !os.IsNotExist(statErr) {
		t.Errorf("target %q should have been removed after a failed mount (err=%v)", target, statErr)
	}
}

// A block publish that cannot clear an unexpected non-empty directory at
// the target path must fail with codes.Internal, not a raw (Unknown) error.
func TestNodePublishVolumeBlockTargetFailure(t *testing.T) {
	vol := newVolume(t, "pvc-block", func(v *v1alpha1.Volume) {
		v.Spec.AttachToNodes = []string{stageNode}
	})
	s := newTestNodeServer(t, vol)

	target := t.TempDir() // a non-empty directory cannot be replaced by a symlink
	if err := os.WriteFile(filepath.Join(target, "in-use"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := s.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
		VolumeId:          "pvc-block",
		TargetPath:        target,
		StagingTargetPath: filepath.Join(t.TempDir(), "stage"),
		VolumeCapability:  blockCapability(),
	})
	if err == nil {
		t.Fatal("expected the target-clearing failure to be surfaced")
	}
	if got := status.Code(err); got != codes.Internal {
		t.Errorf("code = %v, want Internal (wrapped filesystem failure)", got)
	}
}

func TestNodeUnpublishVolumeExistingVolume(t *testing.T) {
	t.Run("removes block symlink", func(t *testing.T) {
		vol := newVolume(t, "pvc-block", nil)
		s := newTestNodeServer(t, vol)

		dir := t.TempDir()
		resolvable := filepath.Join(dir, "device")
		if err := os.WriteFile(resolvable, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(dir, "target")
		if err := os.Symlink(resolvable, target); err != nil {
			t.Fatal(err)
		}

		if _, err := s.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{
			VolumeId: "pvc-block", TargetPath: target,
		}); err != nil {
			t.Fatalf("NodeUnpublishVolume: %v", err)
		}
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			t.Errorf("symlink still present after unpublish (err=%v)", err)
		}
	})

	t.Run("unmounts a filesystem bind mount", func(t *testing.T) {
		vol := newVolume(t, "pvc-fs", nil)
		s := newTestNodeServer(t, vol)
		target := t.TempDir()
		s.mounter = mount.NewFakeMounter([]mount.MountPoint{{Path: target, Device: "/dev/staged"}})

		if _, err := s.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{
			VolumeId: "pvc-fs", TargetPath: target,
		}); err != nil {
			t.Fatalf("NodeUnpublishVolume: %v", err)
		}
		if len(s.mounter.(*mount.FakeMounter).MountPoints) != 0 {
			t.Errorf("mount point should have been cleaned up: %v", s.mounter.(*mount.FakeMounter).MountPoints)
		}
	})
}
