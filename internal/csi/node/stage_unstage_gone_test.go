// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/mount-utils"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

// v0.16.0 review (Medium, reproduced): once the staging path was gone,
// NodeUnstageVolume failed the mount-point probe with Internal forever.
// kubelet retried, never succeeded, and the volume stayed attached
// although there was nothing left to unmount.  fs.ErrNotExist now means
// "already unmounted": teardown proceeds with the detach bookkeeping,
// mirroring the volumeGone handling.

func unstagedVolume(t *testing.T, name string) *v1alpha1.Volume {
	t.Helper()
	return newVolume(t, name, func(v *v1alpha1.Volume) {
		v.Spec.AttachToNodes = []string{stageNode}
		// Nothing reconciles the fake cluster, so the detach watch
		// condition must hold up-front.
		v.Status.AttachedToNodes = nil
	})
}

func assertDetached(t *testing.T, s *NodeServer, name string) {
	t.Helper()
	stored := &v1alpha1.Volume{}
	if err := s.client.Get(context.Background(), client.ObjectKey{Name: name, Namespace: config.Namespace}, stored); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(stored.Spec.AttachToNodes, stageNode) {
		t.Errorf("Spec.AttachToNodes = %v, want the node removed (detach bookkeeping must run)", stored.Spec.AttachToNodes)
	}
}

func TestNodeUnstageVolumeMissingStagingPathProceeds(t *testing.T) {
	t.Run("staging path never existed", func(t *testing.T) {
		s := newTestNodeServer(t, unstagedVolume(t, "pvc-gone"))
		gone := filepath.Join(t.TempDir(), "stage") // deliberately not created

		if _, err := s.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
			VolumeId:          "pvc-gone",
			StagingTargetPath: gone,
		}); err != nil {
			t.Fatalf("unstage with a gone staging path must succeed, got %v", err)
		}
		assertDetached(t, s, "pvc-gone")
	})

	t.Run("probe reports an explicit fs.ErrNotExist", func(t *testing.T) {
		// Pin the wrapping contract (mount-utils Interface: "It should
		// return ErrNotExist when the directory does not exist") via the
		// fake's per-path error injection.
		s := newTestNodeServer(t, unstagedVolume(t, "pvc-gone2"))
		fm := mount.NewFakeMounter(nil)
		gone := filepath.Join(t.TempDir(), "stage")
		fm.MountCheckErrors = map[string]error{gone: &fs.PathError{Op: "stat", Path: gone, Err: fs.ErrNotExist}}
		s.mounter = fm

		if _, err := s.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
			VolumeId:          "pvc-gone2",
			StagingTargetPath: gone,
		}); err != nil {
			t.Fatalf("fs.ErrNotExist must be treated as already unstaged, got %v", err)
		}
		assertDetached(t, s, "pvc-gone2")
	})

	t.Run("a genuine probe failure still errors", func(t *testing.T) {
		s := newTestNodeServer(t, unstagedVolume(t, "pvc-probe"))
		fm := mount.NewFakeMounter(nil)
		staging := t.TempDir()
		fm.MountCheckErrors = map[string]error{staging: errors.New("cannot read /proc/self/mountinfo")}
		s.mounter = fm

		_, err := s.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
			VolumeId:          "pvc-probe",
			StagingTargetPath: staging,
		})
		if status.Code(err) != codes.Internal {
			t.Fatalf("err = %v, want Internal for a non-ENOENT probe failure", err)
		}
	})
}
