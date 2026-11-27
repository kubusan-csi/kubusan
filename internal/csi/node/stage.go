// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"k8s.io/mount-utils"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	kubusanslices "kubusan.io/kubusan/internal/common/slices"
	"kubusan.io/kubusan/internal/csi/common/validate"
)

func (s *NodeServer) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	// validate request

	namespacedName, err := validate.ValidateVolumeID(req.VolumeId)
	if err != nil {
		return nil, err
	}

	if err := validate.ValidateVolumeContext(req.PublishContext); err != nil {
		return nil, err
	}

	if req.StagingTargetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "must specify staging target path")
	}

	if err := validate.ValidateVolumeCapability(req.VolumeCapability); err != nil {
		return nil, err
	}

	// attach volume to local node

	volume := &v1alpha1.Volume{}
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := s.client.Get(ctx, namespacedName, volume); err != nil {
			if errors.IsNotFound(err) {
				return status.Error(codes.NotFound, "volume does not exist")
			}
			return err
		}

		if volume.DeletionTimestamp != nil {
			return status.Error(codes.FailedPrecondition, "volume deletion is already in progress")
		}

		if !slices.Contains(volume.Spec.AttachToNodes, config.LocalNodeName) {
			volume.Spec.AttachToNodes = kubusanslices.AppendUnique(volume.Spec.AttachToNodes, config.LocalNodeName)

			// TODO would s.client.Patch be better?
			if err := s.client.Update(ctx, volume); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// wait until volume is attached to local node

	err = s.client.WatchVolumeUntil(ctx, volume, func() bool {
		return slices.Contains(volume.Status.AttachedToNodes, config.LocalNodeName)
	})
	if err != nil {
		return nil, err
	}

	// mount filesystem
	if mount := req.VolumeCapability.GetMount(); mount != nil {
		path := volume.Status.Path

		// a volume cloned from a snapshot or another volume carries the
		// source file system's UUID; give it its own before mounting (xfs
		// refuses to mount a second copy of a UUID it already has mounted)
		if volume.Spec.Contents.ContentsType != v1alpha1.VolumeContentsTypeEmpty {
			if err := s.ensureUniqueFilesystemUUID(ctx, volume, path, req.StagingTargetPath); err != nil {
				return nil, err
			}
		}

		// format and mount (Filesystem volumes only)
		if err := s.formatAndMount(path, req.StagingTargetPath, mount.FsType, mount.MountFlags); err != nil {
			return nil, err
		}
	} else {

		// create symlink to device for NodePublishVolume() (block volumes only)
		err = os.Remove(req.StagingTargetPath)
		if err != nil && !os.IsNotExist(err) {
			return nil, status.Errorf(codes.Internal, "failed to clear staging path %s for volume %s: %v", req.StagingTargetPath, req.VolumeId, err)
		}

		err = os.Symlink(volume.Status.Path, req.StagingTargetPath)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to symlink device %s to staging path %s for volume %s: %v", volume.Status.Path, req.StagingTargetPath, req.VolumeId, err)
		}
	}

	// success

	return &csi.NodeStageVolumeResponse{}, nil
}

func (s *NodeServer) NodeUnstageVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	// validate request

	namespacedName, err := validate.ValidateVolumeID(req.VolumeId)
	if err != nil {
		return nil, err
	}

	if req.StagingTargetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "must specify staging target path")
	}

	// unmount file system, if necessary
	sure, err := s.mounter.IsMountPoint(req.StagingTargetPath)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to determine whether %s is a mount point for volume %s: %v", req.StagingTargetPath, req.VolumeId, err)
	}
	if sure {
		if err := mount.CleanupMountPoint(req.StagingTargetPath, s.mounter, true); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to clean up mount point %s for volume %s: %v", req.StagingTargetPath, req.VolumeId, err)
		}
	} else {
		// filesystem volumes can enter this branch if they were unmounted earlier

		// remove symlink to device (for block volumes only, is no op for filesystems)
		fileInfo, err := os.Lstat(req.StagingTargetPath)
		if err != nil {
			if !os.IsNotExist(err) {
				return nil, status.Errorf(codes.Internal, "error determining if dir %s is a symbolic link", req.StagingTargetPath)
			}
		} else if fileInfo.Mode()&os.ModeSymlink != 0 {
			err = os.Remove(req.StagingTargetPath)

			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to remove staging symlink %s for volume %s: %v", req.StagingTargetPath, req.VolumeId, err)
			}
		}
	}

	// detach volume from local node

	volume := &v1alpha1.Volume{}
	var volumeGone bool
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := s.client.Get(ctx, namespacedName, volume); err != nil {
			if errors.IsNotFound(err) {
				// The volume object is gone, so there is nothing left to
				// detach. This must be success, not NotFound: kubelet
				// retries NOT_FOUND from NodeUnstage forever (finding
				// NF-12), and the CSI spec requires us to treat unknown
				// volumes as already unstaged.
				volumeGone = true
				return nil
			}
			return err
		}

		if slices.Contains(volume.Spec.AttachToNodes, config.LocalNodeName) {
			volume.Spec.AttachToNodes = kubusanslices.RemoveAll(volume.Spec.AttachToNodes, config.LocalNodeName)

			// TODO would s.client.Patch via $deleteFromScalarList be better?
			if err := s.client.Update(ctx, volume); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if volumeGone {
		log.FromContext(ctx).Info("NodeUnstageVolume: volume not found; treating as already detached", "volumeId", req.VolumeId)
		return &csi.NodeUnstageVolumeResponse{}, nil
	}

	// wait until volume is detached from local node

	err = s.client.WatchVolumeUntil(ctx, volume, func() bool {
		return !slices.Contains(volume.Status.AttachedToNodes, config.LocalNodeName)
	})
	if err != nil {
		return nil, err
	}

	// success

	return &csi.NodeUnstageVolumeResponse{}, nil
}

// xfsSysfsUUIDGlob locates the UUID of every mounted xfs file system
// through sysfs (one tiny read per mounted xfs instead of blkid-ing
// every device in /proc/mounts).  A variable so tests can fake sysfs.
var xfsSysfsUUIDGlob = "/sys/fs/xfs/*/uuid"

// ensureUniqueFilesystemUUID gives a file system that was copied from a
// snapshot or another volume its own UUID while it is still unmounted.
//
// The copy is byte-identical to the source, so both carry the same file
// system UUID.  xfs treats that as an error: the kernel driver refuses
// to mount a second copy of a UUID it already has mounted ("Filesystem
// has duplicate UUID ... can't mount", surfaced by mount(8) as the
// misleading "bad superblock"), which breaks the common flow of
// restoring a snapshot while the source volume is still mounted on the
// same node.  ext4 mounts duplicate UUIDs happily, so it needs nothing.
//
// Regenerating requires a clean log; a crash-consistent copy may have a
// dirty one, so the log is replayed through a temporary `nouuid` mount
// first.  Convergence is automatic: once this volume has its own UUID
// the conflict check comes up empty and this function does nothing.
func (s *NodeServer) ensureUniqueFilesystemUUID(ctx context.Context, volume *v1alpha1.Volume, device string, target string) error {
	// already staged and mounted: nothing to do (idempotent re-stage)
	if sure, err := s.mounter.IsMountPoint(target); sure && err == nil {
		return nil
	}

	// blkid tells us whether this really is an xfs with a UUID; an
	// unformatted or foreign copy is left to formatAndMount as before.
	output, err := s.exec.Command("blkid", "-o", "export", device).CombinedOutput()
	if err != nil {
		return nil // blkid also fails on unformatted content
	}
	fields := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		key, value, found := strings.Cut(line, "=")
		if found {
			fields[key] = value
		}
	}
	if fields["TYPE"] != fsTypeXfs || fields["UUID"] == "" {
		return nil
	}

	// Only act when the UUID is actually in use on this node: mounting
	// a copy of an absent file system is fine, and cloning an unmounted
	// source must not churn the UUID for no reason.
	mounted, err := filepath.Glob(xfsSysfsUUIDGlob)
	if err != nil {
		return nil // an unusable sysfs pattern simply means "no conflict known"
	}
	conflict := false
	for _, uuidFile := range mounted {
		if data, err := os.ReadFile(uuidFile); err == nil && // #nosec G304 -- names come from our own sysfs glob
			strings.TrimSpace(string(data)) == fields["UUID"] {
			conflict = true
			break
		}
	}
	if !conflict {
		return nil
	}

	log.FromContext(ctx).Info(
		"Regenerating file system UUID: a clone/restore copy of a file system mounted on this node would fail to mount",
		"volumeId", volume.Name, "device", device, "uuid", fields["UUID"])

	// Replay the (possibly dirty) log, then unmount so xfs_admin accepts
	// the new identity.
	tempDir, err := os.MkdirTemp("", "kubusan-fs-uuid-")
	if err != nil {
		return status.Errorf(codes.Internal, "failed to create temporary mount point for regenerating the file system UUID of volume %s: %v", volume.Name, err)
	}
	defer func() { _ = os.Remove(tempDir) }()

	if err := s.mounter.Mount(device, tempDir, "xfs", []string{"nouuid"}); err != nil {
		return status.Errorf(codes.Internal,
			"failed to mount %s for file system UUID regeneration of volume %s: %v", device, volume.Name, err)
	}
	if err := mount.CleanupMountPoint(tempDir, s.mounter, true); err != nil {
		return status.Errorf(codes.Internal,
			"failed to unmount %s after file system UUID regeneration of volume %s: %v", device, volume.Name, err)
	}

	if output, err := s.exec.Command("xfs_admin", "-U", "generate", device).CombinedOutput(); err != nil {
		return status.Errorf(codes.Internal,
			"xfs_admin failed regenerating the file system UUID of volume %s on %s: %v. xfs_admin output: %s",
			volume.Name, device, err, output)
	}

	return nil
}

// Mount a file system from a device and format it, if necessary.
func (s *NodeServer) formatAndMount(source string, target string, fstype string, mountFlags []string) error {
	f := mount.NewSafeFormatAndMount(s.mounter, s.exec)

	// already mounted?

	if sure, err := f.IsMountPoint(target); sure && err == nil {
		return nil
	}

	// format, if necessary, and then mount

	if err := f.FormatAndMountSensitive(source, target, fstype, nil, mountFlags); err != nil {
		return status.Errorf(codes.Internal, "format and mount failed source=%s target=%s fstype=%s: %v", source, target, fstype, err)
	}

	// cloned volumes may be larger than the file system, so resize

	resizeFs := mount.NewResizeFs(s.exec)
	needResize, err := resizeFs.NeedResize(source, target)
	if err != nil {
		return status.Errorf(codes.Internal, "failed to determine whether to resize source=%s target=%s fstype=%s: %v", source, target, fstype, err)
	}
	if needResize {
		_, err := resizeFs.Resize(source, target)
		if err != nil {
			return status.Errorf(codes.Internal, "failed to resize source=%s target=%s fstype=%s: %v", source, target, fstype, err)
		}
	}
	return nil
}
