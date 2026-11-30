// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"

	"k8s.io/mount-utils"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/csi/common/validate"
)

func (s *NodeServer) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	// validate request

	namespacedName, err := validate.ValidateVolumeID(req.VolumeId)
	if err != nil {
		return nil, err
	}

	if err := validate.ValidateVolumeContext(req.PublishContext); err != nil {
		return nil, err
	}

	if req.TargetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "must specify target path")
	}

	if req.VolumeCapability == nil {
		return nil, status.Error(codes.InvalidArgument, "must specify volume capability")
	}

	if err := validate.ValidateVolumeCapability(req.VolumeCapability); err != nil {
		return nil, err
	}

	// Check that volume still exists

	volume := &v1alpha1.Volume{}
	err = s.client.Get(ctx, namespacedName, volume)
	if k8serrors.IsNotFound(err) {
		return nil, status.Error(codes.NotFound, "volume not found")
	}
	if err != nil {
		return nil, err
	}

	if !slices.Contains(volume.Spec.AttachToNodes, config.LocalNodeName) {
		return nil, status.Error(codes.FailedPrecondition, "volume is not staged on node")
	}

	if volume.DeletionTimestamp != nil {
		return nil, status.Error(codes.FailedPrecondition, "volume deletion is already in progress")
	}

	// Proceed with publishing

	if req.VolumeCapability.GetMount() != nil {
		// create bind mount for Filesystem volumes

		// Idempotent re-publish: kubelet replays NodePublishVolume
		// across its restarts, and a second bind mount stacked on the
		// same target would leave one more mount per restart while
		// NodeUnpublishVolume removes only the top one.  If the target
		// is already a mount point the publish contract is fulfilled -
		// succeed without stacking.  (A target that vanished from
		// under us reads as fs.ErrNotExist and falls through to the
		// fresh-mount path below.)
		isMountPoint, err := s.mounter.IsMountPoint(req.TargetPath)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, status.Errorf(codes.Internal, "failed to determine whether %s is a mount point for volume %s: %v", req.TargetPath, req.VolumeId, err)
		}
		if isMountPoint {
			log.FromContext(ctx).Info("NodePublishVolume: target is already mounted; treating as published", "target", req.TargetPath, "volumeId", req.VolumeId)
			return &csi.NodePublishVolumeResponse{}, nil
		}

		err = os.MkdirAll(req.TargetPath, 0750)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to create target path %s for volume %s: %v", req.TargetPath, req.VolumeId, err)
		}

		// Honour req.Readonly (finding RO-1): pass "ro" alongside "bind"
		// and let mount-utils do the bind followed by its
		// bind+remount+ro pass.  The kernel only applies read-only to a
		// bind mount at remount time (MS_BIND|MS_REMOUNT|MS_RDONLY);
		// mount(8) silently ignores "ro" on the initial bind, so passing
		// it here is what makes the mount actually read-only.  If the
		// mount fails, the publish fails - kubelet never gets a writable
		// mount it did not ask for.
		options := []string{"bind"}
		if req.Readonly {
			options = append(options, "ro")
		}

		err = s.mounter.Mount(req.StagingTargetPath, req.TargetPath, "none", options)
		if err != nil {
			_ = os.Remove(req.TargetPath)
			return nil, status.Errorf(codes.Internal, "failed to bind-mount %s at %s for volume %s: %v", req.StagingTargetPath, req.TargetPath, req.VolumeId, err)
		}
	} else {
		// Block volumes: enforce device-level read-only BEFORE handing
		// out the path, then create the symlink.
		if req.Readonly {
			if err := s.enforceBlockReadOnly(ctx, req); err != nil {
				return nil, err
			}
		}

		// create symlink to device for Kubernetes (replace if there is a file, empty dir, or symlink in its place;
		// Kubernetes places an empty directory at the path where block volumes should be staged/published)

		// Idempotent re-publish: if the symlink already points at the
		// staging path, succeed without removing it - delete-and-create
		// would open a window in which a consumer resolving the target
		// sees nothing.
		if existing, lerr := os.Readlink(req.TargetPath); lerr == nil && existing == req.StagingTargetPath {
			log.FromContext(ctx).Info("NodePublishVolume: target symlink already in place; treating as published", "target", req.TargetPath, "volumeId", req.VolumeId)
			return &csi.NodePublishVolumeResponse{}, nil
		}

		err := os.Remove(req.TargetPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, status.Errorf(codes.Internal, "failed to clear target path %s for volume %s: %v", req.TargetPath, req.VolumeId, err)
		}

		err = os.Symlink(req.StagingTargetPath, req.TargetPath)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to symlink %s to %s for volume %s: %v", req.StagingTargetPath, req.TargetPath, req.VolumeId, err)
		}
	}

	// success

	resp := &csi.NodePublishVolumeResponse{}

	return resp, nil
}

// enforceBlockReadOnly makes a Block volume genuinely read-only on this
// node for a NodePublishVolume request with readonly=true (finding
// RO-1).
//
// Mechanism: staging symlinks this node's dm upper wrapper
// (/dev/mapper/kubusan-upper-<volume>), and every consumer on the node
// shares that one device; there is no per-open read-only layer to hand
// out.  So the driver sets the kernel's read-only state of the device
// itself (blockdev(8) BLKROSET) and verifies it took (BLKGETRO via
// --getro) before the symlink is created.  From then on every write by
// any consumer on this node fails with EROFS.
//
// Documented semantics and supported scope:
//   - Read-only wins for the lifetime of the device on this node: once
//     published read-only, the device stays read-only until it is
//     detached (a takeover rebuilds a fresh - writable - dm wrapper,
//     and later publishes re-enforce).  A later writable publish of the
//     same volume on the same node does NOT clear the flag: clearing
//     it would silently hand out writable underneath a live read-only
//     consumer, which is the exact thing this finding was about.
//     Mixed RW + ROX consumers on one node are not supported.
//   - Enforcement is per consuming node, on that node's dm wrapper.
//     The NBD export protocol cannot distinguish clients, so remote
//     consumers of an RWX volume on other nodes are out of scope
//     (Block RWX remains the supported multi-node data path).
//   - A node-side dm table reload (size-convergence, issue #58)
//     re-derives the dm device's read-only state from the table, which
//     can clear the flag until the next publish; treat RO as enforced
//     at publish time, and treat expansion of an ROX block volume as
//     outside the tested scope for now.
//
// Any failure fails the publish: kubelet must never see a writable
// device it did not ask for.
func (s *NodeServer) enforceBlockReadOnly(ctx context.Context, req *csi.NodePublishVolumeRequest) error {
	if output, err := s.exec.Command("blockdev", "--setro", req.StagingTargetPath).CombinedOutput(); err != nil {
		return status.Errorf(codes.Internal,
			"refusing to publish block volume %s read-only: could not set device %s read-only: %v. blockdev output: %s",
			req.VolumeId, req.StagingTargetPath, err, output)
	}
	output, err := s.exec.Command("blockdev", "--getro", req.StagingTargetPath).CombinedOutput()
	if err != nil {
		return status.Errorf(codes.Internal,
			"refusing to publish block volume %s read-only: could not verify the read-only state of device %s: %v. blockdev output: %s",
			req.VolumeId, req.StagingTargetPath, err, output)
	}
	if strings.TrimSpace(string(output)) != "1" {
		return status.Errorf(codes.Internal,
			"refusing to publish block volume %s read-only: device %s is still writable after BLKROSET",
			req.VolumeId, req.StagingTargetPath)
	}
	log.FromContext(ctx).Info("published block volume read-only",
		"volumeId", req.VolumeId, "device", req.StagingTargetPath)
	return nil
}

func (s *NodeServer) NodeUnpublishVolume(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	// validate request

	namespacedName, err := validate.ValidateVolumeID(req.VolumeId)
	if err != nil {
		return nil, err
	}

	if req.TargetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "must specify target path")
	}

	// Proceed with unmounting

	isMountPoint, err := s.mounter.IsMountPoint(req.TargetPath)
	if err == nil && isMountPoint {
		// remove bind mount created by NodePublishVolume for a Filesystem volume

		err := mount.CleanupMountPoint(req.TargetPath, s.mounter, true)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to clean up mount point %s for volume %s: %v", req.TargetPath, req.VolumeId, err)
		}
	} else {
		// remove symlink created by NodePublishVolume for a Block volume

		err := os.Remove(req.TargetPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, status.Errorf(codes.Internal, "failed to remove target path %s for volume %s: %v", req.TargetPath, req.VolumeId, err)
		}
	}

	// The unmount/symlink removal above is all that NodeUnpublishVolume
	// does locally, so it has already completed regardless of whether the
	// volume object still exists. Reporting NotFound here would poison
	// kubelet with endless teardown retries: observed kubelet (v1.37)
	// retries NOT_FOUND indefinitely, even across control-plane rebuilds
	// (finding NF-12). The CSI spec requires us to treat an unknown
	// volume as already unpublished.

	volume := &v1alpha1.Volume{}
	err = s.client.Get(ctx, namespacedName, volume)
	if k8serrors.IsNotFound(err) {
		log.FromContext(ctx).Info("NodeUnpublishVolume: volume not found; treating as already unpublished", "volumeId", req.VolumeId)
		return &csi.NodeUnpublishVolumeResponse{}, nil
	}
	if err != nil {
		return nil, err
	}

	// success

	resp := &csi.NodeUnpublishVolumeResponse{}

	return resp, nil
}
