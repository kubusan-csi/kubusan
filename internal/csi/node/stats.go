// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"io/fs"
	"os"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/dm"
	"kubusan.io/kubusan/internal/csi/common/validate"
)

// statFn is the stat(2) entry point that tells a raw block volume's
// published device path from a file system volume's mount point.  A
// variable so unprivileged unit tests can fake a block device (repo
// pattern: mountSyscall in publish.go); production never reassigns it.
var statFn = os.Stat

// statfsFn is the statfs(2) entry point that measures file system
// volumes.  A variable so unprivileged unit tests can pin
// deterministic numbers and inject failures (repo pattern:
// procMountsPath in stage.go); production never reassigns it.
var statfsFn = unix.Statfs

// isBlockDevice reports whether a published volume path names a block
// device (stat(2) S_ISBLK): the device bit set and the character bit
// clear.  NodePublishVolume symlinks a raw block volume's target path
// at the dm device and os.Stat resolves the symlink chain, so the mode
// seen here is the device's.  Anything else at the path - the bind
// mount a file system volume leaves behind - is measured with statfs.
func isBlockDevice(fi fs.FileInfo) bool {
	mode := fi.Mode()
	return mode&os.ModeDevice != 0 && mode&os.ModeCharDevice == 0
}

// Returns statistics for a given volume from this node's perspective.
func (s *NodeServer) NodeGetVolumeStats(ctx context.Context, req *csi.NodeGetVolumeStatsRequest) (*csi.NodeGetVolumeStatsResponse, error) {

	// input validation
	namespacedName, err := validate.ValidateVolumeID(req.VolumeId)
	if err != nil {
		return nil, err
	}

	if req.VolumePath == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume Path not provided")
	}
	// Volume identity before path trust (issue #421): an unknown volume
	// answers NotFound whatever path comes with it — csi-sanity probes
	// exactly that shape, and confining first would mask the truthful
	// "does not exist" behind InvalidArgument.
	//
	// retrieve the volume
	volume := &v1alpha1.Volume{}
	if err := s.client.Get(ctx, namespacedName, volume); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil, status.Error(codes.NotFound, req.VolumeId+" does not exist")
		}
		return nil, err
	}

	// Finding KSA-13, issue #302: the path is probed straight from the
	// request; confining it keeps a caller from using this RPC to
	// confirm the existence of arbitrary host paths.  For a raw block
	// volume the published path is the symlink chain onto the volume's
	// device, excused by the volume fetched above (issues #411, #617).
	// A refusal is answered NotFound (issue #426): the volume cannot exist at a path
	// we do not trust, which is exactly what the CSI spec says to
	// report, and nothing outside the root is probed either way — the
	// answer just does not disclose why.
	if err := s.validatePathWithDevice(req.VolumePath, "volume path", volume.Status.Path); err != nil {
		return nil, status.Errorf(codes.NotFound, "Failed to find a volume at %s", req.VolumePath)
	}

	st, err := statFn(req.VolumePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, status.Error(codes.NotFound, "Failed to find a volume at "+req.VolumePath)
		}
		return nil, err
	}

	abnormal := false
	message := "Volume is operational"
	cond := meta.FindStatusCondition(volume.Status.Conditions, v1alpha1.VolumeConditionAbnormal)
	if cond != nil && cond.Status == metav1.ConditionTrue {
		abnormal = true
		message = cond.Message
	}

	usage, err := s.volumeUsage(ctx, st, req.VolumePath, volume)
	if err != nil {
		return nil, err
	}

	return &csi.NodeGetVolumeStatsResponse{
		Usage: usage,
		VolumeCondition: &csi.VolumeCondition{
			Abnormal: abnormal,
			Message:  message,
		},
	}, nil
}

// volumeUsage answers what this node sees of the volume's consumption
// (finding KSA-16, issue #315).  The path decides the semantics: a raw
// block volume can only ever report the device's bytes - file-system
// metrics there would be invented - while a file system volume is
// measured on the mounted file system itself, which is what kubelet
// publishes as kubelet_volume_stats_*.
func (s *NodeServer) volumeUsage(ctx context.Context, st fs.FileInfo, path string, volume *v1alpha1.Volume) ([]*csi.VolumeUsage, error) {
	if isBlockDevice(st) {
		// Raw block volume: byte-only semantics.
		//
		// When resizing thin volumes, this node may still see a
		// smaller size through the device mapper than what the
		// underlying LV has been sized to.  The controller reports
		// the cluster size, but this gRPC call reports what _this_
		// node sees.
		sizeBytes := volume.Status.SizeBytes
		if volume.Spec.Mode == v1alpha1.VolumeModeThin {
			var err error
			sizeBytes, err = dm.GetSize(ctx, volume.Name)
			if err != nil {
				return nil, err
			}
		}
		return []*csi.VolumeUsage{
			{
				Total: sizeBytes,
				Unit:  csi.VolumeUsage_BYTES,
			},
		}, nil
	}

	// File system volume: measure the mounted file system through the
	// bind mount at the published path.  statfs' Total is the FILE
	// SYSTEM's size, which is exactly right for a volume whose growth
	// was only half-applied: the device may already be bigger than the
	// still-un-resized file system, and reporting the device size
	// (Status.SizeBytes) would promise space the workload cannot use.
	var stats unix.Statfs_t
	if err := statfsFn(path, &stats); err != nil {
		if errors.Is(err, unix.ENOENT) {
			// The volume vanished between the existence check and
			// here; same answer as os.IsNotExist above.
			return nil, status.Error(codes.NotFound, "Failed to find a volume at "+path)
		}
		// Never fall back to the device size here: that is precisely
		// the misleading metric this call exists to fix.  kubelet
		// retries and the operator sees the real error.
		return nil, status.Errorf(codes.Internal, "failed to read file system statistics of %s: %v", path, err)
	}

	// Byte math multiplies the block counts by the FRAGMENT size, not
	// by f_bsize: statfs(2)/statvfs(3) express f_blocks, f_bfree and
	// f_bavail in f_frsize units - f_bsize is only the optimal I/O
	// transfer size - and GNU df multiplies the same way.  File
	// systems that leave f_frsize zero fall back to f_bsize.
	// Available is f_bavail, the space unprivileged writers actually
	// get (root reservation excluded), matching how kubelet documents
	// available_bytes; Used is total - free (f_bfree), the df
	// convention, so the reservation counts as used.
	//
	// The uint64 -> int64 widenings cannot overflow for this driver: a
	// file system here never exceeds the LVM logical volume behind it,
	// which is far below 2^63 bytes, and statfs(2) itself reports
	// EOVERFLOW for values a consumer could not represent.
	frag := stats.Frsize
	if frag == 0 {
		frag = stats.Bsize
	}
	total := int64(stats.Blocks) * frag // #nosec G115 -- fs size < 2^63 bytes, see above
	free := int64(stats.Bfree) * frag   // #nosec G115 -- fs size < 2^63 bytes, see above
	return []*csi.VolumeUsage{
		{
			Total:     total,
			Available: int64(stats.Bavail) * frag, // #nosec G115 -- fs size < 2^63 bytes, see above
			Used:      total - free,
			Unit:      csi.VolumeUsage_BYTES,
		},
		{
			Total:     int64(stats.Files),                      // #nosec G115 -- inode counts < 2^63, see above
			Available: int64(stats.Ffree),                      // #nosec G115 -- inode counts < 2^63, see above
			Used:      int64(stats.Files) - int64(stats.Ffree), // #nosec G115 -- inode counts < 2^63, see above
			Unit:      csi.VolumeUsage_INODES,
		},
	}, nil
}
