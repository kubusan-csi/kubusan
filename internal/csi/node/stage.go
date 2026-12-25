// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	stderrors "errors"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"k8s.io/mount-utils"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	kubusanslices "kubusan.io/kubusan/internal/common/slices"
	"kubusan.io/kubusan/internal/common/takeover"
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
	// Finding KSA-13, issue #302: this path becomes a mount target with
	// the host's mount namespace, so it must stay inside the kubelet root.
	// A block-volume re-stage finds this RPC's own staging symlink here,
	// which resolves to the volume's device (issues #411, #617), so the
	// landing is vouched for by that device.
	if err := s.validatePathWithDevice(req.StagingTargetPath, "staging target path",
		s.volumeDeviceLanding(ctx, namespacedName)); err != nil {
		return nil, err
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

		// Cross-node enforcement of single-node volumes.
		// attachRequired=false keeps these volumes invisible to the
		// attach-detach controller and the scheduler does not enforce
		// RWO, so an unrelated pod binding the same PVC reaches
		// NodeStageVolume while another node still holds it.  Before
		// this check the local node was simply appended and both nodes
		// mounted read-write (live lab: the second node's mount-fsck
		// "corrected errors" on a file system node1 was actively
		// writing).  Re-staging on the node that already holds the
		// volume stays idempotent.
		if stagesConflictingWithRemoteOwner(volume, req.VolumeCapability) {
			remote := foreignAttachNode(volume)
			return status.Errorf(codes.FailedPrecondition,
				"volume %s is attached to node %q and its access modes are single-node; refusing to stage it on node %s as well. "+
					"If %q is powered off or fenced, take over per the force-takeover runbook by annotating the volume with %s=%s",
				volume.Name, remote, config.LocalNodeName, remote, config.ForceActivateAnnotation, config.LocalNodeName)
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
		fromSource := volume.Spec.Contents.ContentsType != v1alpha1.VolumeContentsTypeEmpty
		if fromSource {
			if err := s.ensureUniqueFilesystemUUID(ctx, volume, path, req.StagingTargetPath); err != nil {
				return nil, err
			}
		}

		// format and mount (Filesystem volumes only)
		if err := s.formatAndMount(path, req.StagingTargetPath, mount.FsType, mount.MountFlags); err != nil {
			// mount(8) refusing what blkid calls a valid xfs is the
			// signature of the duplicate-UUID conflict coming back as
			// "bad superblock"; if the pre-check did not see the mount,
			// regenerate the UUID now and retry once.
			if fromSource && mountFailureSuggestsUUIDRegen(err, s.blkidFields(path)) {
				log.FromContext(ctx).Info("Mount failed despite a valid xfs superblock, regenerating the file system UUID and retrying",
					"volumeId", volume.Name, "device", path)
				if regenErr := s.regenerateFilesystemUUID(volume, path); regenErr != nil {
					// keep reporting the original mount failure, but make
					// the recovery failure visible while debugging
					log.FromContext(ctx).Error(regenErr, "Could not regenerate the file system UUID after the mount failure",
						"volumeId", volume.Name, "device", path)
				} else if retryErr := s.formatAndMount(path, req.StagingTargetPath, mount.FsType, mount.MountFlags); retryErr != nil {
					log.FromContext(ctx).Error(retryErr, "Mount still failing after file system UUID regeneration",
						"volumeId", volume.Name, "device", path)
				} else {
					return &csi.NodeStageVolumeResponse{}, nil
				}
			}

			return nil, err
		}
	} else {

		// create symlink to device for NodePublishVolume() (block volumes only)
		//
		// Idempotent re-stage (finding KSA-04): a symlink that already
		// points at the volume's device stays exactly where it is -
		// remove-and-recreate opened a window in which a consumer
		// resolving the staging path saw nothing.  A symlink pointing at
		// a DIFFERENT device is not stale scratch but another volume's
		// staging (or this volume's link to a device the CR no longer
		// names) and is reported, never silently overwritten.  What gets
		// replaced is kubelet's placeholder: the empty directory it
		// leaves where a block volume should be staged.
		existing, linkErr := os.Readlink(req.StagingTargetPath)
		switch {
		case linkErr == nil && existing == volume.Status.Path:
			log.FromContext(ctx).Info("NodeStageVolume: staging symlink already in place; treating as staged",
				"stagingTargetPath", req.StagingTargetPath, "volumeId", req.VolumeId)
		case linkErr == nil:
			return nil, status.Errorf(codes.FailedPrecondition,
				"staging path %s is already a symlink to %q, not to device %q of volume %s; refusing to replace it",
				req.StagingTargetPath, existing, volume.Status.Path, req.VolumeId)
		default:
			err = os.Remove(req.StagingTargetPath)
			if err != nil && !os.IsNotExist(err) {
				return nil, status.Errorf(codes.Internal, "failed to clear staging path %s for volume %s: %v", req.StagingTargetPath, req.VolumeId, err)
			}

			// Nothing after this symlink creation can fail, so there is
			// no later failure a created link would have to be rolled
			// back for; keep it that way if steps are added below.
			err = os.Symlink(volume.Status.Path, req.StagingTargetPath)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to symlink device %s to staging path %s for volume %s: %v", volume.Status.Path, req.StagingTargetPath, req.VolumeId, err)
			}
		}
	}

	// success

	// The issue #65 takeover this staging may have completed is a
	// ONE-SHOT command: consume the force-activate annotation here too,
	// not only in the ThinPoolLv node controller.  Linear/volume-mode
	// volumes have no ThinPoolLv, so without this the annotation named
	// this node forever and stagesConflictingWithRemoteOwner stayed
	// exempt - re-opening exactly the two-writers-on-one-RWO-window the
	// guard exists for, long after the deliberate takeover was over.
	// Best effort: staging itself succeeded, and both consumers re-check
	// the annotation on a fresh read, so a failed cleanup only leaves
	// the (pre-existing) exemption in place and a later stage or
	// reconcile removes it.
	if forcedTakeoverRequestedLocally(volume) {
		if err := s.consumeForceTakeover(ctx, namespacedName); err != nil {
			log.FromContext(ctx).Error(err,
				"could not consume the completed force-activate takeover annotation; the single-node guard stays exempt for this volume until a later stage or reconcile removes it",
				"volumeId", req.VolumeId, "node", config.LocalNodeName)
		}
	}

	return &csi.NodeStageVolumeResponse{}, nil
}

// consumeForceTakeover removes the kubusan.io/force-activate annotation
// from the Volume once staging on the named node has succeeded (see
// takeover.Consume for the ONE-SHOT semantics) -- the same consumption
// the thin-pool path performs once activation is established, reached
// here because linear/volume-mode volumes have no ThinPoolLv.
func (s *NodeServer) consumeForceTakeover(ctx context.Context, namespacedName client.ObjectKey) error {
	return takeover.Consume(ctx, s.client, namespacedName, "takeover staged")
}

// capabilityIsSingleNode reports whether a CSI access mode pins the
// volume to one node.  Everything that is not an explicit MULTI_NODE_*
// (including MODE_UNSPECIFIED and unknown future values) is treated as
// single-node-capable only, mirroring the strictness of the volume's
// own mode list.
func capabilityIsSingleNode(mode csi.VolumeCapability_AccessMode_Mode) bool {
	switch mode {
	case csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
		csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER,
		csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER:
		return false
	default:
		return true
	}
}

// volumeAdmitsMultiNode reports whether any of the access modes the
// Volume CR was provisioned with legally admits multi-node use (an
// RWX volume, or an ROX combination).  Such volumes may be staged on
// several nodes, so the single-node cross-node guard does not apply.
func volumeAdmitsMultiNode(volume *v1alpha1.Volume) bool {
	for _, mode := range volume.Spec.AccessModes {
		switch mode {
		case v1alpha1.VolumeAccessModeMultiNodeReaderOnly,
			v1alpha1.VolumeAccessModeMultiNodeSingleWriter,
			v1alpha1.VolumeAccessModeMultiNodeMultiWriter:
			return true
		}
	}
	return false
}

// forcedTakeoverRequestedLocally reports whether the operator has
// invoked the issue #65 force-takeover protocol for this node: the
// Volume's kubusan.io/force-activate annotation names the local node,
// asserting the previous owner is powered off / fenced.  The operator
// has then already resolved the multi-writer question deliberately,
// so NodeStageVolume must not block the takeover it was asked for.
// The command is one-shot: completing a takeover CONSUMES the
// annotation (NodeStageVolume removes it after a successful stage on
// the named node, and the ThinPoolLv node controller removes it once
// activation is established), so a consumed takeover no longer exempts
// - while the fenced former owner still lingers in Spec.AttachToNodes,
// kubelet's staging retries ride out the stale entry until the reclaim
// or a re-annotation.  (Must mirror forceTakeoverRequested in
// internal/manager/node, which the CSI plugin does not import.)
func forcedTakeoverRequestedLocally(volume *v1alpha1.Volume) bool {
	return config.LocalNodeName != "" &&
		volume.GetAnnotations()[config.ForceActivateAnnotation] == config.LocalNodeName
}

// stagesConflictingWithRemoteOwner reports whether this stage request
// would put a second node on a volume the access modes reserve for
// one: the request itself is single-node, the volume admits no
// multi-node mode, no force-takeover exempts it, and
// Spec.AttachToNodes already names a different node.
func stagesConflictingWithRemoteOwner(volume *v1alpha1.Volume, capability *csi.VolumeCapability) bool {
	if !capabilityIsSingleNode(capability.GetAccessMode().GetMode()) {
		return false
	}
	if volumeAdmitsMultiNode(volume) {
		return false
	}
	if forcedTakeoverRequestedLocally(volume) {
		return false
	}
	return foreignAttachNode(volume) != ""
}

// foreignAttachNode returns the first node in Spec.AttachToNodes that
// is not the local node, or "" if the volume is attached nowhere or
// only here (the idempotent re-stage case).
func foreignAttachNode(volume *v1alpha1.Volume) string {
	for _, node := range volume.Spec.AttachToNodes {
		if node != config.LocalNodeName {
			return node
		}
	}
	return ""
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
	// Finding KSA-13, issue #302: teardown unmounts and removes this
	// path, so an unconfined one is an unconfined destructive operation.
	// For a block volume the path IS the staging symlink onto the
	// volume's device (issue #411) - refusing its bare linear landing
	// here made unstage fail forever and leaked the volume (issue #617),
	// so the device is vouched for by the Volume CR before the rule runs.
	if err := s.validatePathWithDevice(req.StagingTargetPath, "staging target path",
		s.volumeDeviceLanding(ctx, namespacedName)); err != nil {
		return nil, err
	}

	// unmount file system, if necessary
	sure, err := s.mounter.IsMountPoint(req.StagingTargetPath)
	if err != nil && !stderrors.Is(err, fs.ErrNotExist) {
		return nil, status.Errorf(codes.Internal, "failed to determine whether %s is a mount point for volume %s: %v", req.StagingTargetPath, req.VolumeId, err)
	}
	if err != nil {
		// The staging path is gone.  It used to be reported as
		// Internal, which kubelet retried forever: NodeUnstage never
		// completed and the volume stayed attached even though there
		// was nothing left to unmount (v0.16.0 review, Medium).  A
		// missing path means nothing is mounted there - treat it as
		// already unmounted and run the detach bookkeeping below,
		// mirroring the volumeGone handling a few lines down.
		log.FromContext(ctx).Info("NodeUnstageVolume: staging path does not exist; treating as already unmounted",
			"stagingTargetPath", req.StagingTargetPath, "volumeId", req.VolumeId)
	}
	if sure {
		// Never unmount a frozen superblock (kernel 6.19): the
		// unmount itself succeeds but the kernel keeps the device
		// pinned at open=1 forever, and any later mount comes back
		// frozen.  Blind FITHAW first: EINVAL-tolerant, so it costs
		// one ioctl when nothing is frozen and kills the leak when
		// something is, whoever froze it.  (A variable so unprivileged
		// unit tests can watch it run before the unmount.)
		preUnmountThaw(log.FromContext(ctx), req.StagingTargetPath)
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

// procMountsPath is the mounts table used to enumerate the file systems
// currently mounted on this node.  A variable so tests can fake it.
// (The node plugin shares the host mount namespace with bidirectional
// propagation, so kubelet's volume mounts are visible here exactly as
// kubelet addressed them.)
var procMountsPath = "/proc/mounts"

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
	fields := s.blkidFields(device)
	if fields["TYPE"] != fsTypeXfs || fields["UUID"] == "" {
		return nil
	}

	// Only act when the UUID is actually mounted on this node: a copy of
	// an unmounted file system mounts fine, so cloning must not churn
	// UUIDs for no reason.
	conflict, err := s.mountedFilesystemsUseUUID(ctx, fields["UUID"])
	if err != nil {
		return err
	}
	if !conflict {
		return nil
	}

	log.FromContext(ctx).Info(
		"Regenerating file system UUID: a clone/restore copy of a file system mounted on this node would fail to mount",
		"volumeId", volume.Name, "device", device, "uuid", fields["UUID"])

	return s.regenerateFilesystemUUID(volume, device)
}

// regenerateFilesystemUUID replaces the UUID of an unmounted xfs file
// system with a fresh one.
func (s *NodeServer) regenerateFilesystemUUID(volume *v1alpha1.Volume, device string) error {
	// Replay the (possibly dirty) log, then unmount so xfs_admin accepts
	// the new identity.
	tempDir, err := os.MkdirTemp("", "kubusan-fs-uuid-")
	if err != nil {
		return status.Errorf(codes.Internal, "failed to create temporary mount point for regenerating the file system UUID of volume %s: %v", volume.Name, err)
	}
	defer func() { _ = os.Remove(tempDir) }()

	if err := s.mounter.Mount(device, tempDir, fsTypeXfs, []string{"nouuid"}); err != nil {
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

// mountFailureSuggestsUUIDRegen reports whether a formatAndMount failure
// on a clone/restore volume looks like the duplicate-UUID conflict: a
// "mount failed" (as opposed to a format or I/O error) on a device that
// blkid nevertheless reads as a valid xfs file system.  This is the
// fallback check for the case where the pre-mount lookup did not see the
// source mount; it deliberately only depends on the error text and the
// device's own superblock, so it works regardless of how (or whether)
// other mounts are visible to this process.
func mountFailureSuggestsUUIDRegen(err error, deviceFields map[string]string) bool {
	return err != nil && strings.Contains(err.Error(), "mount failed") &&
		deviceFields["TYPE"] == fsTypeXfs
}

// blkidFields returns the blkid export fields of a device (TYPE, UUID,
// ...), or an empty map when blkid cannot make sense of its content.
func (s *NodeServer) blkidFields(device string) map[string]string {
	output, err := s.exec.Command("blkid", "-o", "export", device).CombinedOutput()
	if err != nil {
		return nil // blkid also exits non-zero on unrecognized content
	}

	fields := map[string]string{}
	for _, kv := range strings.Fields(string(output)) {
		key, value, found := strings.Cut(kv, "=")
		if found {
			fields[key] = value
		}
	}

	return fields
}

// mountedFilesystemsUseUUID reports whether any xfs file system
// currently mounted on this node carries the given UUID.  The mounted
// devices come from the kernel's mounts table; each xfs one gets a
// cheap (superblock only) blkid query for its UUID.
func (s *NodeServer) mountedFilesystemsUseUUID(ctx context.Context, uuid string) (bool, error) {
	data, err := os.ReadFile(procMountsPath) // #nosec G304 -- fixed path, standard kernel interface
	if err != nil {
		return false, status.Errorf(codes.Internal, "failed to read %s to check mounted file system UUIDs: %v", procMountsPath, err)
	}

	checked := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[2] != fsTypeXfs || checked[fields[0]] {
			continue
		}
		checked[fields[0]] = true

		output, err := s.exec.Command("blkid", "-s", "UUID", "-o", "value", fields[0]).CombinedOutput()
		if err != nil {
			continue // device gone or unprobeable: nothing to conflict with
		}
		if strings.TrimSpace(string(output)) == uuid {
			log.FromContext(ctx).Info("Found mounted xfs file system with the same UUID as a clone/restore copy",
				"uuid", uuid, "mountedDevice", fields[0])
			return true, nil
		}
	}

	return false, nil
}

// Mount a file system from a device and format it, if necessary.
//
// Mounting and resizing are separate retryable steps (finding KSA-04):
// a retry that finds the target already mounted must still run the
// resize, because the attempt that did the mounting may have failed
// before or during it and left the file system smaller than its device.
// "Already mounted" is only success once the mount is verified to carry
// THIS volume's device - the unchecked short-circuit resized nothing
// and, worse, acked a stale mount of some other device for this volume.
func (s *NodeServer) formatAndMount(source string, target string, fstype string, mountFlags []string) error {
	f := mount.NewSafeFormatAndMount(s.mounter, s.exec)

	// already mounted?  (A probe that cannot answer reads as "not
	// mounted", as before: FormatAndMount then has the last word.)
	mounted := false
	if sure, err := f.IsMountPoint(target); err == nil {
		mounted = sure
	}
	if mounted {
		if err := s.verifyStagedDevice(target, source); err != nil {
			return err
		}
	} else {
		// format, if necessary, and then mount
		if err := f.FormatAndMountSensitive(source, target, fstype, nil, mountFlags); err != nil {
			return status.Errorf(codes.Internal, "format and mount failed source=%s target=%s fstype=%s: %v", source, target, fstype, err)
		}
	}

	// cloned volumes may be larger than the file system, so resize.  This
	// runs on every attempt, including one that found the mount already
	// in place: NeedResize compares device size against file system size
	// and the grow tools themselves are a no-op on a full-size file
	// system, so repeating the step is how a "mounted, resize failed"
	// retry converges.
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

// verifyStagedDevice checks an existing mount against the device it is
// supposed to carry before formatAndMount treats it as this volume's
// staging.  The mount table (mount.Interface.List, the same evidence
// IsMountPoint works from) says which device a path is mounted from;
// anything other than the volume's own device is refused untouched -
// formatting, resizing or handing out another volume's file system is
// exactly what the unchecked "already mounted" return allowed.
func (s *NodeServer) verifyStagedDevice(target string, source string) error {
	mounts, err := s.mounter.List()
	if err != nil {
		return status.Errorf(codes.Internal, "failed to list mounts to verify what %s is mounted from: %v", target, err)
	}

	existing := topMount(mounts, target)
	if existing == nil {
		// IsMountPoint saw the mount, the table does not: it went away
		// underneath us.  Failing is safe - the next retry sees a clean
		// slate and mounts again.
		return status.Errorf(codes.Internal, "%s is a mount point but does not appear in the mount table", target)
	}

	if !sameMountSource(existing.Device, source) {
		return status.Errorf(codes.FailedPrecondition,
			"%s is mounted from %q, which is not the volume's device %q; refusing to use the foreign mount, which is left untouched",
			target, existing.Device, source)
	}

	return nil
}
