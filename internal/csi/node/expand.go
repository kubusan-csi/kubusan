// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/csi/common/validate"
)

// defaultFsType is the file system that gets created when the CSI
// request does not select one: NodeStageVolume passes an empty FsType
// through to mount-utils, which defaults to ext4.
const (
	defaultFsType = "ext4"
	fsTypeExt2    = "ext2"
	fsTypeExt3    = "ext3"
	fsTypeXfs     = "xfs"
)

// NodeExpandVolume grows the file system of a Filesystem volume to
// fill its (already grown) device.
//
// kubelet calls this RPC on the consuming node after
// ControllerExpandVolume succeeded, which means the backing LV was
// extended and the kubusan-lower/upper dm tables of the locally
// attached device were swapped to the new size by the node
// controllers.  What remains is the file system itself: ext2/3/4 are
// grown online on the (mounted) device with resize2fs, xfs with
// xfs_growfs against the staging target path that kubelet provides
// (the path is optional and may be omitted after NodePublishVolume;
// xfs then grows through the device name).  A request without any
// volume capability — also omitted after NodePublishVolume — picks
// the tool for the file system actually found on the device.
// Raw block volumes have no file system: the controller path already
// grew the device, and this call only verifies that the expansion has
// converged on the local node (issue #58) — a device that is still
// smaller than required fails with UNAVAILABLE so kubelet keeps
// retrying and the retries track the node-side convergence (a
// non-retriable code like FAILED_PRECONDITION makes kubelet give up on
// online expansion permanently - documented upstream behaviour, see
// ignoreNodeExpandExtraErrors in cmd/kubelet); FAILED_PRECONDITION is
// kept only where expansion is genuinely impossible, e.g. no device
// path at all.
//
// An unknown volume ID is reported as NOT_FOUND before any other
// request validation, as the CSI spec requires.
//
// The call is idempotent: if the file system already fills the device
// nothing is executed.  If the device is still smaller than requested
// (the node-side growth has not converged yet) the call fails and
// kubelet retries.
func (s *NodeServer) NodeExpandVolume(ctx context.Context, req *csi.NodeExpandVolumeRequest) (*csi.NodeExpandVolumeResponse, error) {
	log := log.FromContext(ctx)

	// validate request

	namespacedName, err := validate.ValidateVolumeID(req.VolumeId)
	if err != nil {
		return nil, err
	}

	// Look the volume up before validating the remainder of the
	// request: the CSI spec (and csi-sanity) require NOT_FOUND for an
	// unknown volume regardless of other missing fields.
	volume := &v1alpha1.Volume{}
	if err := s.client.Get(ctx, namespacedName, volume); err != nil {
		if errors.IsNotFound(err) {
			return nil, status.Error(codes.NotFound, "volume does not exist")
		}
		return nil, err
	}

	// The staging target path is optional (CSI): kubelet omits it
	// when the volume was published and expand is invoked through
	// the published path.  Nothing below strictly needs it — ext
	// grows on the device, xfs falls back to the device form.  When it
	// IS present it must stay inside the kubelet root (finding KSA-13,
	// issue #302): xfs_growfs is pointed at it below.
	if err := s.validateOptionalPath(req.StagingTargetPath, "staging target path"); err != nil {
		return nil, err
	}

	// The volume capability is optional (CSI): kubelet omits it when
	// the expansion arrives through a path it already published.
	// Without it the file system type is learned from the device
	// below; a provided capability must still be one the driver
	// supports.
	if req.VolumeCapability != nil {
		if err := validate.ValidateVolumeCapability(req.VolumeCapability); err != nil {
			return nil, err
		}
	}

	capacityRange := req.GetCapacityRange()
	requiredBytes := capacityRange.GetRequiredBytes()
	if requiredBytes <= 0 {
		requiredBytes = capacityRange.GetLimitBytes()
	}
	if requiredBytes <= 0 {
		return nil, status.Error(codes.InvalidArgument, "must specify a positive capacity range")
	}

	// A provided capability names the wanted file system (a mount type
	// without fsType defaults to ext4, as NodeStageVolume does).  When
	// kubelet omits the capability entirely the file system is learned
	// from the device below.
	fsType := ""
	if mount := req.VolumeCapability.GetMount(); mount != nil {
		fsType = mount.GetFsType()
		if fsType == "" {
			fsType = defaultFsType
		}
		switch fsType {
		case fsTypeExt2, fsTypeExt3, defaultFsType, fsTypeXfs:
			// supported; resize2fs / xfs_growfs below
		default:
			return nil, status.Errorf(codes.Unimplemented, "resizing %q file systems is not supported (ext4 and xfs only)", fsType)
		}
	}

	// Block volumes have no file system to grow, but the local device
	// must already have reached the requested size on this node.  That
	// growth is asynchronous here too (issue #58: NBD clients reconnect
	// to a recreated export and reload their dm tables in place), so
	// verify reality instead of claiming success: while the local device
	// is smaller, report UNAVAILABLE - kubelet retries it (unlike
	// FAILED_PRECONDITION, which it treats as terminal for online
	// expansion) - and its retries drive and truthfully report
	// convergence.
	if volume.Spec.Type.Block != nil || req.VolumeCapability.GetBlock() != nil {
		device := volume.Status.Path
		if device == "" {
			return nil, status.Errorf(codes.FailedPrecondition, "volume %s has no device path; it is not staged on this node", req.VolumeId)
		}
		deviceBytes, err := s.deviceSize(device)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to determine the size of %s for volume %s: %v", device, req.VolumeId, err)
		}
		if deviceBytes < requiredBytes {
			return nil, status.Errorf(codes.Unavailable,
				"block device %s for volume %s is only %d bytes, %d were requested; device growth has not converged on this node yet",
				device, req.VolumeId, deviceBytes, requiredBytes)
		}
		log.Info("NodeExpandVolume: block volume device already meets the requested size",
			"volumeId", req.VolumeId, "device", device, "deviceBytes", deviceBytes)
		return &csi.NodeExpandVolumeResponse{CapacityBytes: deviceBytes}, nil
	}

	device := volume.Status.Path
	if device == "" {
		return nil, status.Errorf(codes.FailedPrecondition, "volume %s has no device path; it is not staged on this node", req.VolumeId)
	}

	// The LV and the dm tables must already have been grown.  That
	// convergence is asynchronous on the node, so a not-yet-grown
	// device is a retriable failure (UNAVAILABLE - kubelet stops
	// retrying online expansion on FAILED_PRECONDITION), not data loss.
	deviceBytes, err := s.deviceSize(device)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to determine the size of %s for volume %s: %v", device, req.VolumeId, err)
	}
	if deviceBytes < requiredBytes {
		return nil, status.Errorf(codes.Unavailable,
			"device %s for volume %s is only %d bytes, %d were requested; device growth has not converged on this node yet",
			device, req.VolumeId, deviceBytes, requiredBytes)
	}

	// Both resize tools are idempotent, but if the file system already
	// fills the device there is nothing to do at all.  A failure to
	// measure the file system (unsupported blkid fields, ...) simply
	// falls through to the tools, which check for themselves.
	fsBytes, deviceFsType, err := s.fileSystemSize(device)
	if err == nil && fsBytes >= deviceBytes {
		log.Info("NodeExpandVolume: file system already fills the device", "volumeId", req.VolumeId, "device", device, "sizeBytes", fsBytes)
		return &csi.NodeExpandVolumeResponse{CapacityBytes: deviceBytes}, nil
	}

	if fsType == "" {
		// The request carried no capability: pick the tool that fits
		// the file system actually on the device.  If it cannot be
		// determined the call is retriable — better than silently
		// leaving a file system ungrown - hence UNAVAILABLE, which
		// kubelet retries, not FAILED_PRECONDITION, which it does not.
		if err != nil {
			return nil, status.Errorf(codes.Unavailable,
				"cannot determine the file system on %s for volume %s: %v", device, req.VolumeId, err)
		}
		switch deviceFsType {
		case fsTypeExt2, fsTypeExt3, defaultFsType:
			fsType = deviceFsType
		case fsTypeXfs:
			fsType = fsTypeXfs
		default:
			return nil, status.Errorf(codes.Unimplemented,
				"resizing %q file systems is not supported (ext4 and xfs only)", deviceFsType)
		}
	}

	// Grow the file system to the full device size.
	switch fsType {
	case fsTypeXfs:
		// xfs grows the data section of a mounted file system,
		// addressable through its mount point or its device name.
		// kubelet normally points us at the staging target (the
		// global mount); when it omits the optional staging path
		// (expansion after NodePublishVolume), fall back to the
		// device form.
		growTarget := req.StagingTargetPath
		if growTarget == "" {
			growTarget = device
		}
		if output, err := s.exec.Command("xfs_growfs", "-d", growTarget).CombinedOutput(); err != nil {
			return nil, status.Errorf(codes.Internal, "xfs_growfs failed for volume %s at %s: %v. xfs_growfs output: %s",
				req.VolumeId, growTarget, err, output)
		}
	default: // ext2/3/4
		// resize2fs grows a mounted ext file system online directly on
		// the device.
		if output, err := s.exec.Command("resize2fs", device).CombinedOutput(); err != nil {
			return nil, status.Errorf(codes.Internal, "resize2fs failed for volume %s on %s: %v. resize2fs output: %s",
				req.VolumeId, device, err, output)
		}
	}

	log.Info("NodeExpandVolume: resized file system to device size", "volumeId", req.VolumeId,
		"fsType", fsType, "device", device, "deviceBytes", deviceBytes)
	return &csi.NodeExpandVolumeResponse{CapacityBytes: deviceBytes}, nil
}

// deviceSize reports the size of the block device in bytes, using the
// same tool that k8s.io/mount-utils uses for size checks.
func (s *NodeServer) deviceSize(device string) (int64, error) {
	output, err := s.exec.Command("blockdev", "--getsize64", device).CombinedOutput()
	if err != nil {
		return 0, fmt.Errorf("blockdev --getsize64 %s failed: %v. blockdev output: %s", device, err, output)
	}
	sizeBytes, err := strconv.ParseInt(strings.TrimSpace(string(output)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("could not parse blockdev --getsize64 output for %s: %q", device, output)
	}
	return sizeBytes, nil
}

// fileSystemSize reports the size of the file system currently on the
// device in bytes together with its type, or an error if it cannot be
// determined (unformatted devices included).  blkid's export format
// provides what we need for ext and xfs: block_count*block_size and
// the total xfs data area.
func (s *NodeServer) fileSystemSize(device string) (int64, string, error) {
	output, err := s.exec.Command("blkid", "-o", "export", device).CombinedOutput()
	if err != nil {
		// blkid also exits non-zero for unrecognized content.
		return 0, "", fmt.Errorf("blkid %s failed: %v. blkid output: %s", device, err, output)
	}

	fields := make(map[string]string)
	for _, line := range strings.Split(string(output), "\n") {
		if key, value, found := strings.Cut(line, "="); found {
			fields[key] = value
		}
	}

	fsType := fields["TYPE"]
	switch fsType {
	case fsTypeExt2, fsTypeExt3, defaultFsType:
		blockCount, err := strconv.ParseInt(fields["BLOCK_COUNT"], 10, 64)
		if err == nil {
			blockSize, err := strconv.ParseInt(fields["BLOCK_SIZE"], 10, 64)
			if err == nil && blockCount > 0 && blockSize > 0 {
				return blockCount * blockSize, fsType, nil
			}
		}
	case fsTypeXfs:
		if fsSize, err := strconv.ParseInt(fields["FSSIZE"], 10, 64); err == nil && fsSize > 0 {
			return fsSize, fsType, nil
		}
	}
	return 0, fsType, fmt.Errorf("blkid did not report a known file system size for %s: %q", device, output)
}
