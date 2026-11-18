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
)

// NF-12: NodeUnpublishVolume must succeed for unknown volumes. Returning
// NOT_FOUND sends kubelet into an endless teardown-retry loop that even
// survives a control-plane rebuild, so "volume is gone" has to be success
// once the local target path has been cleaned up.
func TestNodeUnpublishVolumeUnknownVolume(t *testing.T) {
	t.Run("missing volume succeeds and removes the target", func(t *testing.T) {
		s := newTestNodeServer(t)
		target := filepath.Join(t.TempDir(), "target")
		if err := os.WriteFile(target, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := s.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{
			VolumeId:   "pvc-unknown",
			TargetPath: target,
		}); err != nil {
			t.Fatalf("expected success for unknown volume (NF-12), got %v", err)
		}
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			t.Errorf("target path still present after unpublish (err=%v)", err)
		}
	})

	t.Run("missing volume with already-gone target succeeds", func(t *testing.T) {
		s := newTestNodeServer(t)
		if _, err := s.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{
			VolumeId:   "pvc-unknown",
			TargetPath: filepath.Join(t.TempDir(), "does-not-exist"),
		}); err != nil {
			t.Fatalf("expected success when nothing exists (NF-12), got %v", err)
		}
	})

	t.Run("invalid volume id is still rejected", func(t *testing.T) {
		s := newTestNodeServer(t)
		_, err := s.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{
			VolumeId:   "not an id!",
			TargetPath: t.TempDir(),
		})
		if err == nil || status.Code(err) != codes.InvalidArgument {
			t.Fatalf("expected InvalidArgument, got %v", err)
		}
	})

	t.Run("missing target path is still rejected", func(t *testing.T) {
		s := newTestNodeServer(t)
		_, err := s.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{
			VolumeId: absentVol,
		})
		if err == nil || status.Code(err) != codes.InvalidArgument {
			t.Fatalf("expected InvalidArgument, got %v", err)
		}
	})
}
