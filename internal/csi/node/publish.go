// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"k8s.io/mount-utils"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"golang.org/x/sys/unix"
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
	if err := s.validatePath(req.TargetPath, "target path"); err != nil {
		return nil, err
	}

	// The CSI spec requires staging_target_path on NodePublishVolume,
	// and it is the one piece of evidence tying the request to the
	// volume staged on this node: without it any request-supplied path
	// could become the bind source (finding KSA-04).  NodeStageVolume
	// has always demanded the same field.
	if req.StagingTargetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "must specify staging target path")
	}
	// Confining it too (finding KSA-13, issue #302): it is the bind
	// SOURCE, so an unconfined path here would publish arbitrary host
	// directories into a pod.  For a block volume this path is the
	// staging symlink of NodeStageVolume, resolving to the volume's own
	// device - the landing confinement must excuse (issues #411, #617;
	// the bare /dev/<vg>/<lv> of a linear volume is neither inside the
	// root nor in the dm namespace).
	if err := s.validatePathWithDevice(req.StagingTargetPath, "staging target path",
		s.volumeDeviceLanding(ctx, namespacedName)); err != nil {
		return nil, err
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
		// NodeUnpublishVolume removes only the top one.  The replay
		// completes as a no-op only after the existing mount has been
		// verified to BE this volume's publication in the requested
		// mode (finding KSA-04): an unchecked "already a mount point"
		// acked a foreign volume's mount, and acked a writable bind
		// against a readonly=true request.  (A target that vanished
		// from under us reads as fs.ErrNotExist and falls through to
		// the fresh-mount path below.)
		isMountPoint, err := s.mounter.IsMountPoint(req.TargetPath)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, status.Errorf(codes.Internal, "failed to determine whether %s is a mount point for volume %s: %v", req.TargetPath, req.VolumeId, err)
		}
		if isMountPoint {
			if err := s.verifyPublishedMount(ctx, req); err != nil {
				return nil, err
			}
			log.FromContext(ctx).Info("NodePublishVolume: target is already published as requested; treating as published", "target", req.TargetPath, "volumeId", req.VolumeId)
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
			// mount-utils establishes a read-only bind in two kernel
			// steps (the bind, then its bind+remount pass): when the
			// second step fails, the writable bind is already there.
			// An os.Remove over it failed with EBUSY in silence and
			// left the mount for the next retry to acknowledge, so the
			// rollback takes this call's own bind down first
			// (finding KSA-04).
			return nil, s.rollbackOwnBind(ctx, req, err)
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

// mountSyscall is the kernel's mount(2) entry point.  A variable so
// unprivileged unit tests can pin its arguments and inject failures
// (repo pattern: preUnmountThaw); production never reassigns it.
var mountSyscall = unix.Mount

// verifyPublishedMount decides whether an existing mount at the target
// of NodePublishVolume may be acknowledged as this request's
// publication (finding KSA-04):
//
//   - Source: the kernel records the DEVICE behind the staging mount as
//     the source of every bind of it (/proc/mounts shows "/dev/sda
//     /target", not "/staging /target"), so the target's source must be
//     exactly what the volume is staged from.  Anything else is another
//     volume's publication or a leftover, and is refused untouched:
//     unmounting it could cut a live consumer out of its data.
//   - Mode: a readonly=true request must find (or be given) a read-only
//     mount; a read-only mount must never be acked for a writable
//     request either.
//
// Any deviation is an error - kubelet retries, and a later attempt may
// find the state repaired or take teardown into its own hands; what
// must not happen is an ack of state the caller did not ask for.
func (s *NodeServer) verifyPublishedMount(ctx context.Context, req *csi.NodePublishVolumeRequest) error {
	mounts, err := s.mounter.List()
	if err != nil {
		return status.Errorf(codes.Internal, "failed to list mounts to verify the publication of volume %s at %s: %v", req.VolumeId, req.TargetPath, err)
	}

	target := topMount(mounts, req.TargetPath)
	if target == nil {
		// IsMountPoint saw the mount but the table does not: it went
		// away underneath us.  Failing is safe - the next retry sees a
		// clean slate and takes the fresh-bind path.
		return status.Errorf(codes.Internal, "%s is a mount point but does not appear in the mount table for volume %s", req.TargetPath, req.VolumeId)
	}

	staging := topMount(mounts, req.StagingTargetPath)
	if staging == nil {
		return status.Errorf(codes.FailedPrecondition,
			"%s is mounted, but volume %s is not staged at %s on this node; refusing to treat that mount as this volume's publication",
			req.TargetPath, req.VolumeId, req.StagingTargetPath)
	}

	if !sameMountSource(target.Device, staging.Device) {
		return status.Errorf(codes.FailedPrecondition,
			"%s is mounted from %q, not from the device %q volume %s is staged from; refusing to acknowledge the foreign mount, which is left untouched",
			req.TargetPath, target.Device, staging.Device, req.VolumeId)
	}

	switch {
	case req.Readonly && !mountIsReadOnly(target):
		if err := enforceBindReadOnly(req.TargetPath); err != nil {
			return status.Errorf(codes.Internal,
				"refusing to acknowledge the writable mount at %s for read-only volume %s: making it read-only failed: %v",
				req.TargetPath, req.VolumeId, err)
		}
		log.FromContext(ctx).Info("NodePublishVolume: made the existing publication read-only",
			"target", req.TargetPath, "volumeId", req.VolumeId)
	case !req.Readonly && mountIsReadOnly(target):
		return status.Errorf(codes.FailedPrecondition,
			"%s is mounted read-only but volume %s was requested writable; refusing to acknowledge it",
			req.TargetPath, req.VolumeId)
	}

	return nil
}

// enforceBindReadOnly applies MS_BIND|MS_REMOUNT|MS_RDONLY to an
// existing bind mount in place: one atomic mount(2), so no consumer
// ever sees the mountpoint while it is neither mounted nor writable.
//
// This deliberately goes to the kernel instead of s.mounter.Mount():
// mount-utils turns every bind request into a FRESH bind followed by
// the remount pass (MakeBindOptsSensitive always hands bindMountSensitive
// a doMount(["bind"]) first), which on an already-mounted target stacks
// exactly the extra mount this package's idempotency work exists to
// prevent - and NodeUnpublishVolume's single unmount would leave the
// one underneath it, writable.  The Interface has no remount-only entry
// point.  MS_BIND keeps the change on this mount: a plain remount would
// take the whole superblock - the staging mount and every other bind of
// the volume - read-only.  A bind remount ignores source, fstype and
// data (Linux >= 2.6.26), hence the empty arguments.
func enforceBindReadOnly(target string) error {
	return mountSyscall("", target, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY, "")
}

// rollbackOwnBind undoes a bind mount that THIS NodePublishVolume call
// created when its final mode could not be established: unmount the
// bind, then remove the target path it made.  The probe is sound
// because the target was not a mount point when this call started, so
// any mount there now was made by this call - a mount that predates it
// is never cleaned up here.  An unmount that fails (EBUSY: consumers
// already poking at the mount) is reported alongside the original mount
// error instead of being swallowed, because the leftover mount is
// exactly what the next retry would otherwise acknowledge.
func (s *NodeServer) rollbackOwnBind(ctx context.Context, req *csi.NodePublishVolumeRequest, mountErr error) error {
	bindFailure := status.Errorf(codes.Internal, "failed to bind-mount %s at %s for volume %s: %v",
		req.StagingTargetPath, req.TargetPath, req.VolumeId, mountErr)

	mounted, err := s.mounter.IsMountPoint(req.TargetPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return status.Errorf(codes.Internal,
			"%v; the rollback could not determine whether this call left a bind at %s (%v) - check and unmount it manually",
			bindFailure, req.TargetPath, err)
	}
	if mounted {
		if umountErr := s.mounter.Unmount(req.TargetPath); umountErr != nil {
			return status.Errorf(codes.Internal,
				"%v; unmounting the bind this call created failed as well (%v) - %s is still mounted and must be removed manually",
				bindFailure, umountErr, req.TargetPath)
		}
		log.FromContext(ctx).Info("NodePublishVolume: rolled back the bind mount created by this call",
			"target", req.TargetPath, "volumeId", req.VolumeId)
	}

	if rmErr := os.Remove(req.TargetPath); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
		return status.Errorf(codes.Internal,
			"%v; removing the target path after the rollback failed: %v", bindFailure, rmErr)
	}
	return bindFailure
}

// topMount returns the entry a process at path currently sees: the LAST
// matching entry of the mount table, since a later mount shadows the
// ones stacked below it.  A mounter's List() is the same evidence
// IsMountPoint works from (the real mounter reads /proc/mounts; the
// node plugin shares the host mount namespace with bidirectional
// propagation, see procMountsPath in stage.go).
func topMount(mounts []mount.MountPoint, path string) *mount.MountPoint {
	for i := len(mounts) - 1; i >= 0; i-- {
		if mountPathsMatch(mounts[i].Path, path) {
			return &mounts[i]
		}
	}
	return nil
}

// mountPathsMatch compares a mount-table path with a request path.
// The kernel records canonical paths (symlinks in the prefix resolved),
// so a request path resolving onto the table path also matches.
func mountPathsMatch(tablePath, requestPath string) bool {
	table := filepath.Clean(tablePath)
	if table == filepath.Clean(requestPath) {
		return true
	}
	if resolved, err := filepath.EvalSymlinks(requestPath); err == nil {
		return filepath.Clean(resolved) == table
	}
	return false
}

// sameMountSource compares two mount sources.  Both sides usually come
// from the same table (a bind carries its staging mount's devname
// verbatim), but a request-side device path may name a udev symlink
// while the table carries the resolved node, so equal resolved paths
// count as the same device too.
func sameMountSource(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && filepath.Clean(ra) == filepath.Clean(rb)
}

// mountIsReadOnly reports a mount table entry's effective read-only
// state: the kernel writes "ro" into the options field when the mount
// itself is read-only - including a bind made read-only via
// MS_BIND|MS_REMOUNT|MS_RDONLY over a writable superblock - and "rw"
// otherwise.  Entries mount-utils' FakeMounter records carry explicit
// options only and default to writable.
func mountIsReadOnly(mp *mount.MountPoint) bool {
	return slices.Contains(mp.Opts, "ro")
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
//   - A node-side dm table reload (the size convergence of an attached
//     volume, issue #58; the rebuild after a crash or an activation
//     hand-off) re-derives the dm device's read-only state from the
//     table and thereby CLEARS this flag: the kernel carries no
//     read-only state in a table load.  The node volume controller
//     re-applies and verifies read-only after every such reload of a
//     volume whose access modes declare read-only
//     (VolumeNodeReconciler.reenforceBlockReadOnly plus
//     commands.SetBlockReadOnly, issue #300), in the same pass and
//     before the node reports the volume attached.  What remains is the
//     window of a consumer that already holds the device open; docs/1
//     "Read-only mounts" states the guarantee exactly as the code gives
//     it.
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
	if err := s.validatePath(req.TargetPath, "target path"); err != nil {
		return nil, err
	}

	// Proceed with unmounting

	// A probe error is not evidence that nothing is mounted (finding
	// KSA-13, issue #302).  Swallowing it used to fall through to the
	// block-volume branch below, which answers the teardown by removing
	// the target path: an UNKNOWN state was thereby resolved to "no
	// mount, nothing to do" - and kubelet, told success, forgot about a
	// path whose mount state nobody had actually established.  Teardown
	// now fails closed, exactly like the publish-side probe: kubelet
	// retries, and the next attempt sees real state.  A genuinely
	// missing path still reads as fs.ErrNotExist and takes the
	// already-gone path, so the idempotent teardown of a vanished target
	// is unaffected.
	isMountPoint, err := s.mounter.IsMountPoint(req.TargetPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, status.Errorf(codes.Internal, "failed to determine whether %s is a mount point for volume %s: %v", req.TargetPath, req.VolumeId, err)
	}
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
	// retries NOT_FOUND indefinitely, even across control-plane rebuilds.
	// The CSI spec requires us to treat an unknown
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
