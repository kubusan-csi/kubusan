// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	kubusanslices "kubusan.io/kubusan/internal/common/slices"
	"kubusan.io/kubusan/internal/csi/common/validate"
)

const (
	// TODO: It would be nice to use:
	// vgs --devicesfile=$VG --options=vg_extent_size --no-heading --no-suffix --units=b $VG
	// to determine the PE size at runtime, as well as validate that
	// the VG has properly been locked.  But doing that from the CSI
	// process requires privileges that for now we have left to only
	// the managers.  So we hard-code the default 4MiB extent size.
	defaultExtentSize = 4 * 1024 * 1024
)

func (s *ControllerServer) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	// The easiest way to reject unknown parameters is to see if a
	// copy of only known parameters is the same length.
	knownParameters := copyKnownParameters(req.Parameters)
	if len(req.Parameters) > len(knownParameters) {
		return nil, status.Error(codes.InvalidArgument, "unexpected parameters")
	}

	lvmVolumeGroup := req.Parameters["lvmVolumeGroup"]
	if lvmVolumeGroup == "" {
		return nil, status.Error(codes.InvalidArgument, "missing/empty parameter \"lvmVolumeGroup\"")
	}

	if req.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "must specify volume name")
	}

	volumeMode, err := getVolumeMode(req.Parameters)
	if err != nil {
		return nil, err
	}

	wipePolicy, err := getWipePolicy(req.Parameters)
	if err != nil {
		return nil, err
	}

	volumeType, err := getVolumeType(req.VolumeCapabilities)
	if err != nil {
		return nil, err
	}

	accessModes, err := getVolumeAccessModes(req.VolumeCapabilities)
	if err != nil {
		return nil, err
	}

	// Filesystem + multi-node passes CreateVolume today and then wedges
	// NodeStageVolume forever (the stage path rejects the capability),
	// so refuse it here instead.
	if msg := validateFilesystemMultiNode(volumeType, accessModes); msg != "" {
		return nil, status.Error(codes.InvalidArgument, msg)
	}

	capacity, limit, err := validateCapacity(req.CapacityRange, defaultExtentSize)
	if err != nil {
		return nil, err
	}

	// We don't advertise MODIFY_VOLUME, so mutable parameters are unexpected.
	if len(req.MutableParameters) > 0 {
		return nil, status.Error(codes.InvalidArgument, "no mutable parameters supported")
	}

	// Kubernetes object names are typically DNS Subdomain Names (RFC
	// 1123). Only lowercase characters are allowed.  When invoked by
	// the kubernetes csi-sidecar, the names match pvc-uuid, which
	// we prefer to use as-is since it is already a valid object name.
	//
	// However, CSI permits a much larger range of Unicode names,
	// other than a few control characters; since csi-sanity uses
	// such names, we map those through a hash.
	//
	// See https://kubernetes.io/docs/concepts/overview/working-with-objects/names/
	name := validate.SafeName(req.Name, "pvc")
	binding := req.Name
	if binding == name {
		pvcNamespace := req.Parameters["csi.storage.k8s.io/pvc/namespace"]
		pvcName := req.Parameters["csi.storage.k8s.io/pvc/name"]
		binding = pvcNamespace + "/" + pvcName
	}

	// Record which PVC this provisioning was started for.  The cluster
	// controller's abandoned-CR sweep needs the claim identity to tell a
	// leaked CR (the provisioner died before it created the PV, then
	// retried under a different name) from a volume somebody is still
	// waiting for; spec.binding is not usable for that because it keeps the
	// raw CSI volume name whenever the name had to be hashed.  Without both
	// extra-create-metadata parameters there is nothing to record, and a CR
	// without the annotation is never reclaimed.
	//
	// The same atomic create carries the issue #568 (DATA-01) birth stamp
	// of the binding-intent chain: this call runs before the provisioner
	// writes the PV it named after the volumeHandle it awaits here, so no
	// PV can exist yet, and the cluster manager may only treat a long
	// absence as provable abandoned provisioning when the CR was born
	// under its continuous observation.  A CR created without the
	// annotation (older drivers) keeps the conservative report-only
	// branch of the sweep until an administrator re-arms it.
	var annotations map[string]string
	pvcNamespace := req.Parameters["csi.storage.k8s.io/pvc/namespace"]
	pvcName := req.Parameters["csi.storage.k8s.io/pvc/name"]
	if pvcNamespace != "" && pvcName != "" {
		annotations = map[string]string{
			config.ClaimRefAnnotation: pvcNamespace + "/" + pvcName,
			config.PvObservationAnnotation: config.PvObservationBirthPrefix +
				time.Now().UTC().Format(time.RFC3339),
		}
	}

	// Resolve an already-existing target *before* inspecting the source:
	// the source of a completed clone or restore may well be deleted by
	// the time the provisioner's retry lands, and that retry must still
	// be able to confirm the volume it has already created (issue #311).
	// What this call asks the volume to contain follows from the request
	// alone; the recorded spec settles compatibility.
	requestedContents, err := requestedVolumeContents(req)
	if err != nil {
		return nil, err
	}

	volume := &v1alpha1.Volume{}
	err = s.client.Get(ctx, types.NamespacedName{Name: name, Namespace: config.Namespace}, volume)
	if err == nil {
		if msg := validateVolume(volume, capacity, limit, requestedContents, req.VolumeCapabilities, req.Parameters); msg != "" {
			return nil, status.Error(codes.AlreadyExists, msg)
		}
	} else if !errors.IsNotFound(err) {
		return nil, err
	} else {
		// The create path: only here must the live source exist, be
		// ready, and match the destination.
		//
		// Issue #641 capacity-floor admission runs first and only on
		// this path: a retry whose target already exists must never
		// be refused after the fact (the issue #311 idempotency
		// contract), while a genuinely new commitment may not drive
		// the volume group under its reserve floor.
		if err := s.admitCapacityFloor(ctx, lvmVolumeGroup, capacity); err != nil {
			return nil, err
		}

		volumeContents, cErr := s.getVolumeContents(ctx, req, lvmVolumeGroup, capacity, volumeType)
		if cErr != nil {
			return nil, cErr
		}

		volume = &v1alpha1.Volume{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Namespace:   config.Namespace,
				Labels:      config.CommonLabels,
				Annotations: annotations,
			},
			Spec: v1alpha1.VolumeSpec{
				VgName:      lvmVolumeGroup,
				Binding:     binding,
				Mode:        volumeMode,
				WipePolicy:  wipePolicy,
				Type:        *volumeType,
				Contents:    *volumeContents,
				AccessModes: accessModes,
				SizeBytes:   capacity,
			},
		}
		controllerutil.AddFinalizer(volume, config.Finalizer)

		err = s.client.Create(ctx, volume)
		if errors.IsAlreadyExists(err) {
			// Lost the race against a concurrent request: re-resolve
			// the target and confirm it, exactly as above.
			volume = &v1alpha1.Volume{}
			if getErr := s.client.Get(ctx, types.NamespacedName{Name: name, Namespace: config.Namespace}, volume); getErr != nil {
				return nil, getErr
			}
			if msg := validateVolume(volume, capacity, limit, requestedContents, req.VolumeCapabilities, req.Parameters); msg != "" {
				return nil, status.Error(codes.AlreadyExists, msg)
			}
		} else if err != nil {
			return nil, err
		}
	}

	err = s.client.WatchVolumeUntil(ctx, volume, func() bool {
		return meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionAvailable)
	})
	if err != nil {
		// Issue #316 (KSA-17): a fresh terminal Failed condition
		// aborts the wait; translate it into FailedPrecondition with
		// the manager's message instead of dying in a timeout.
		return nil, terminalFailureStatus(err)
	}

	resp := &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			// Report the observed size, never the rounded request: a
			// retry with a smaller compatible request must not
			// understate an existing, larger volume (issue #311).
			CapacityBytes: volume.Status.SizeBytes,
			VolumeId:      name,
			ContentSource: req.VolumeContentSource,
		},
	}

	return resp, nil
}

func getVolumeMode(parameters map[string]string) (v1alpha1.VolumeMode, error) {
	mode := parameters["mode"]
	if mode == "" {
		return v1alpha1.VolumeModeThin, nil
	}

	if mode != string(v1alpha1.VolumeModeThin) && mode != string(v1alpha1.VolumeModeLinear) {
		return "", status.Error(codes.InvalidArgument, "invalid volume mode")
	}

	return v1alpha1.VolumeMode(mode), nil
}

func getWipePolicy(parameters map[string]string) (v1alpha1.VolumeWipePolicy, error) {
	switch policy := parameters["wipePolicy"]; policy {
	case "":
		fallthrough
	case string(v1alpha1.VolumeWipePolicyFull):
		return v1alpha1.VolumeWipePolicyFull, nil
	case string(v1alpha1.VolumeWipePolicyUnsafeFast):
		return v1alpha1.VolumeWipePolicyUnsafeFast, nil
	}
	return "", status.Error(codes.InvalidArgument, "invalid volume wipe policy")
}

func getVolumeType(capabilities []*csi.VolumeCapability) (*v1alpha1.VolumeType, error) {
	var volumeType *v1alpha1.VolumeType
	var isTypeBlock bool
	var isTypeMount bool

	for _, capability := range capabilities {
		access, err := validate.NormalizeVolumeCapability(capability)
		if err != nil {
			return nil, err
		}

		// An unknown fsType used to be recorded on the Volume and only
		// failed much later at mkfs time on the node, after the PVC was
		// already bound; reject it here instead (issue #314). The node
		// keeps its existing checks (NodeExpandVolume's own switch);
		// this is the same supported set the formatting and resize code
		// implements, see validate.SupportedFsTypes.
		if !access.IsBlock && !validate.IsSupportedFsType(access.FsType) {
			return nil, status.Errorf(codes.InvalidArgument,
				"unsupported fsType %q: the driver can format and grow %s (an unspecified fsType means %s)",
				access.FsType, strings.Join(validate.SupportedFsTypes, ", "), validate.FsTypeExt4)
		}

		var vt v1alpha1.VolumeType

		if access.IsBlock {
			isTypeBlock = true
			vt.Block = &v1alpha1.VolumeTypeBlock{}
		} else {
			isTypeMount = true
			vt.Filesystem = &v1alpha1.VolumeTypeFilesystem{
				FsType:       access.FsType,
				MountOptions: access.MountFlags,
			}
		}

		if isTypeBlock && isTypeMount {
			return nil, status.Error(codes.InvalidArgument, "volume access type cannot be both block and mount")
		}

		if volumeType == nil {
			volumeType = &v1alpha1.VolumeType{}
			*volumeType = vt
		} else if !volumeTypesEqual(volumeType, &vt) {
			return nil, status.Error(codes.InvalidArgument, "inconsistent volume capabilities")
		}
	}

	if volumeType == nil {
		return nil, status.Error(codes.InvalidArgument, "missing volume capabilities")
	}

	return volumeType, nil
}

// volumeTypesEqual compares two volume types semantically. The old
// `*volumeType != vt` compared structs that contain pointers, so two
// semantically identical capabilities - which is what every
// multi-capability request carries, one per access mode - came out
// unequal and the whole request failed (issue #314). Equal means: the
// same nil-ness of Block and Filesystem (one nil, one set is the
// block-vs-mount mismatch caught above), and DeepEqual of the
// structures behind the pointers.
func volumeTypesEqual(a, b *v1alpha1.VolumeType) bool {
	if (a.Block == nil) != (b.Block == nil) || (a.Filesystem == nil) != (b.Filesystem == nil) {
		return false
	}
	return reflect.DeepEqual(*a, *b)
}

// requestedVolumeContents derives the contents a CreateVolume request
// asks for from the request alone, without inspecting the source object.
// Confirming an already-existing target must not depend on the source
// still existing: after a successful clone or restore the source may be
// deleted, and then only the recorded spec can settle whether a retry is
// idempotent (issue #311). The create path verifies the live source
// through getVolumeContents.
func requestedVolumeContents(req *csi.CreateVolumeRequest) (*v1alpha1.VolumeContents, error) {
	volumeContents := &v1alpha1.VolumeContents{}

	if req.VolumeContentSource == nil {
		// Empty source
		volumeContents.ContentsType = v1alpha1.VolumeContentsTypeEmpty

	} else if source := req.VolumeContentSource.GetVolume(); source != nil {
		// Volume source; the live checks run on the create path.
		if _, err := validate.ValidateVolumeID(source.VolumeId); err != nil {
			return nil, err
		}
		volumeContents.ContentsType = v1alpha1.VolumeContentsTypeCloneVolume
		volumeContents.CloneVolume = &v1alpha1.VolumeContentsCloneVolume{
			SourceVolume: source.VolumeId,
		}

	} else if source := req.VolumeContentSource.GetSnapshot(); source != nil {
		// Snapshot source; the live checks run on the create path.
		if _, err := validate.ValidateSnapshotID(source.SnapshotId); err != nil {
			return nil, err
		}
		volumeContents.ContentsType = v1alpha1.VolumeContentsTypeCloneSnapshot
		volumeContents.CloneSnapshot = &v1alpha1.VolumeContentsCloneSnapshot{
			SourceSnapshot: source.SnapshotId,
		}

	} else {
		return nil, status.Error(codes.InvalidArgument, "unsupported volume content source")
	}

	return volumeContents, nil
}

// Determine what to populate the volume with, and ensure that any source
// exists in vgName, fits within the destination capacity derived from the
// request, and that the source contents (raw block or a particular file
// system) match the volume mode being created.  Only for the create path:
// a retry whose target already exists resolves against the recorded spec
// instead, so deleting the source cannot wedge it (issue #311).
func (s *ControllerServer) getVolumeContents(ctx context.Context, req *csi.CreateVolumeRequest, vgName string, capacity int64, volumeType *v1alpha1.VolumeType) (*v1alpha1.VolumeContents, error) {
	volumeContents := &v1alpha1.VolumeContents{}

	if req.VolumeContentSource == nil {
		// Empty source
		volumeContents.ContentsType = v1alpha1.VolumeContentsTypeEmpty

	} else if source := req.VolumeContentSource.GetVolume(); source != nil {
		// Volume source
		name, err := validate.ValidateVolumeID(source.VolumeId)
		if err != nil {
			return nil, err
		}
		volume := &v1alpha1.Volume{}
		err = s.client.Get(ctx, name, volume)
		// TODO: Once we get Conditions["Error"] reporting working,
		// it may be nicer to do these checks only in the manager
		// code, instead of duplicating them here as fail-fast checks.
		switch {
		case errors.IsNotFound(err):
			return nil, status.Error(codes.NotFound, "source volume does not exist")

		case err != nil:
			return nil, status.Errorf(codes.InvalidArgument, "unable to inspect source volume: %v", err)

		case volume.DeletionTimestamp != nil:
			return nil, status.Error(codes.NotFound, "source volume is marked for deletion")

		case volume.Spec.VgName != vgName:
			// TODO We could possibly relax this for multiple VGs that share a common node in topology
			return nil, status.Error(codes.InvalidArgument, "source volume does not live in same volume group as destination")
		}

		// A clone copies the whole logical volume, so the destination
		// must be able to consume the source's contents as-is:
		// Filesystem-from-Filesystem and Block-from-Block.
		if msg := validateContentSourceContents(volumeType, volume.Spec.Type.Filesystem); msg != "" {
			return nil, status.Error(codes.InvalidArgument, msg)
		}

		switch {
		case volume.Spec.Mode == v1alpha1.VolumeModeLinear:
			// Cloning a linear volume is not possible.
			return nil, status.Error(codes.InvalidArgument, "cannot clone from a linear volume")

		case !meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionAvailable):
			return nil, status.Error(codes.NotFound, "source volume is not ready yet")

		case volume.Status.SizeBytes > capacity:
			// The clone copies the whole source logical volume, so a
			// destination smaller than the source can never hold its
			// contents: the node-side copy would fail and re-queue the
			// volume forever (issue #312).  validateCapacity guarantees
			// capacity <= limit, so this one check also covers a
			// limit_bytes below the source size.
			return nil, status.Errorf(codes.OutOfRange, "requested destination capacity %d is smaller than the source volume size %d", capacity, volume.Status.SizeBytes)
		}
		volumeContents.ContentsType = v1alpha1.VolumeContentsTypeCloneVolume
		volumeContents.CloneVolume = &v1alpha1.VolumeContentsCloneVolume{
			SourceVolume: source.VolumeId,
		}

	} else if source := req.VolumeContentSource.GetSnapshot(); source != nil {
		// Snapshot source
		name, err := validate.ValidateSnapshotID(source.SnapshotId)
		if err != nil {
			return nil, err
		}
		snapshot := &v1alpha1.Snapshot{}
		err = s.client.Get(ctx, name, snapshot)
		switch {
		case errors.IsNotFound(err):
			return nil, status.Error(codes.NotFound, "source snapshot does not exist")

		case err != nil:
			return nil, status.Errorf(codes.InvalidArgument, "unable to inspect source snapshot: %v", err)

		case snapshot.DeletionTimestamp != nil:
			return nil, status.Error(codes.NotFound, "source snapshot is marked for deletion")

		case snapshot.Spec.VgName != vgName:
			// TODO We could possibly relax this for multiple VGs that share a common node in topology
			return nil, status.Error(codes.InvalidArgument, "source snapshot does not live in same volume group as destination")
		}

		// The snapshot captured the whole source logical volume; the
		// recorded source type (see CreateSnapshot) tells us whether
		// those contents are raw block or a particular file system, so
		// obviously doomed restores fail here instead of at mount time.
		if msg := validateContentSourceContents(volumeType, snapshot.Spec.Filesystem); msg != "" {
			return nil, status.Error(codes.InvalidArgument, msg)
		}

		switch {
		case !meta.IsStatusConditionTrue(snapshot.Status.Conditions, v1alpha1.SnapshotConditionAvailable):
			return nil, status.Error(codes.NotFound, "source snapshot is not ready yet")

		case snapshot.Status.SizeBytes > capacity:
			// The restore copies the whole captured source volume, so a
			// destination smaller than the snapshot size is doomed for
			// the same reason as an under-sized clone (issue #312).
			return nil, status.Errorf(codes.OutOfRange, "requested destination capacity %d is smaller than the source snapshot size %d", capacity, snapshot.Status.SizeBytes)
		}
		volumeContents.ContentsType = v1alpha1.VolumeContentsTypeCloneSnapshot
		volumeContents.CloneSnapshot = &v1alpha1.VolumeContentsCloneSnapshot{
			SourceSnapshot: source.SnapshotId,
		}

	} else {
		return nil, status.Error(codes.InvalidArgument, "unsupported volume content source")
	}

	return volumeContents, nil
}

// defaultFsType is the file system that k8s.io/mount-utils creates, and
// assumes when mounting, if the volume capability does not name one
// (see formatAndMountSensitive in mount_linux.go).  Restores must not
// mix it silently with a differently-formatted snapshot, so the
// comparison below resolves both sides through it.
const defaultFsType = "ext4"

// validateContentSourceContents checks whether a volume of the given
// type can be populated from a source whose captured contents are
// described by sourceFilesystem (nil for raw block contents).  Returns
// "" if compatible, or a message describing the incompatibility.
//
// Snapshots and clones copy the raw logical volume, so the consumer has
// to match what was captured: a Filesystem volume restored from a
// filesystem snapshot simply mounts the file system that is already on
// the volume (NodeStageVolume formats only when blkid finds nothing),
// and a Block volume gets raw contents.  Converting between the two -
// or between file system types, once each side's type is known - would
// either destroy the captured data (mkfs over the restore) or fail at
// mount time.
func validateContentSourceContents(volumeType *v1alpha1.VolumeType, sourceFilesystem *v1alpha1.VolumeTypeFilesystem) string {
	if volumeType.Filesystem == nil {
		if sourceFilesystem != nil {
			return "cannot create block device from a filesystem source"
		}
		return ""
	}
	if sourceFilesystem == nil {
		return "cannot create filesystem volume from a block device source"
	}
	sourceFsType := sourceFilesystem.FsType
	if sourceFsType == "" {
		sourceFsType = defaultFsType
	}
	requestedFsType := volumeType.Filesystem.FsType
	if requestedFsType == "" {
		requestedFsType = defaultFsType
	}
	if requestedFsType != sourceFsType {
		return fmt.Sprintf("cannot create %s filesystem volume from a %s filesystem source", requestedFsType, sourceFsType)
	}
	return ""
}

func getVolumeAccessModes(capabilities []*csi.VolumeCapability) ([]v1alpha1.VolumeAccessMode, error) {
	modes, err := kubusanslices.TryMap(capabilities, getVolumeAccessMode)
	if err != nil {
		return nil, err
	}

	return kubusanslices.Deduplicate(modes), nil
}

// validateFilesystemMultiNode returns "" when a volume of the given
// type can serve the given access modes, or a message explaining the
// rejection.
//
// Filesystem volumes with any MULTI_NODE_* mode used to pass
// CreateVolume and then wedge NodeStageVolume forever: the stage path
// rejects multi-node mount capabilities, kubelet retried the
// InvalidArgument, and the pod sat in ContainerCreating with the
// attach list growing (v0.16.0 review, Medium, reproduced).  Shared
// Filesystem volumes are a planned future feature (see the support
// matrix in docs/1-getting-started.md); until that lands, refuse the
// combination at creation with InvalidArgument and say so.
//
// Block volumes are deliberately unaffected: multi-node Block is the
// supported RWX data path (NBD), and the cross-node guard in
// NodeStageVolume protects single-node semantics.
func validateFilesystemMultiNode(volumeType *v1alpha1.VolumeType, accessModes []v1alpha1.VolumeAccessMode) string {
	if volumeType.Filesystem == nil {
		return ""
	}
	for _, mode := range accessModes {
		switch mode {
		case v1alpha1.VolumeAccessModeMultiNodeReaderOnly,
			v1alpha1.VolumeAccessModeMultiNodeSingleWriter,
			v1alpha1.VolumeAccessModeMultiNodeMultiWriter:
			return fmt.Sprintf("Filesystem volumes do not support the multi-node access mode %q; multi-node (shared) Filesystem volumes are unsupported until that feature lands, and multi-node Block volumes are the supported multi-node data path", mode)
		}
	}
	return ""
}

func getVolumeAccessMode(capability *csi.VolumeCapability) (v1alpha1.VolumeAccessMode, error) {
	switch capability.AccessMode.Mode {
	case csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER:
		return v1alpha1.VolumeAccessModeSingleNodeMultiWriter, nil

	case csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY:
		return v1alpha1.VolumeAccessModeSingleNodeReaderOnly, nil

	case csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY:
		return v1alpha1.VolumeAccessModeMultiNodeReaderOnly, nil

	case csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER:
		return v1alpha1.VolumeAccessModeMultiNodeSingleWriter, nil

	case csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER:
		return v1alpha1.VolumeAccessModeMultiNodeMultiWriter, nil

	case csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER:
		return v1alpha1.VolumeAccessModeSingleNodeSingleWriter, nil

	case csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER:
		return v1alpha1.VolumeAccessModeSingleNodeMultiWriter, nil

	default:
		return "", status.Error(codes.InvalidArgument, "invalid volume access mode")
	}
}

func validateCapacity(capacityRange *csi.CapacityRange, extentSize int64) (capacity, limit int64, err error) {
	var minCapacity, maxCapacity int64
	if capacityRange == nil {
		// The capacity_range field is OPTIONAL in the CSI spec and the
		// plugin MAY choose an implementation-defined capacity range.
		// The csi-sanity test suite assumes the plugin chooses the
		// capacity range, so we have to pick a number here instead of
		// returning an error.
		const gigabyte int64 = 1024 * 1024 * 1024
		minCapacity = gigabyte
		maxCapacity = gigabyte
	} else {
		minCapacity = capacityRange.RequiredBytes
		maxCapacity = capacityRange.LimitBytes
	}

	// CSI says that if capacityRange was provided, at least one of the
	// two parameters must be non-zero, and that negatives aren't allowed.
	if minCapacity == 0 && maxCapacity == 0 {
		return -1, -1, status.Error(codes.InvalidArgument, "at least one of minimum and maximum capacity must be given")
	} else if minCapacity < 0 || maxCapacity < 0 {
		return -1, -1, status.Error(codes.InvalidArgument, "capacity must be non-negative")
	}

	limit = maxCapacity
	if maxCapacity == 0 {
		maxCapacity = minCapacity + extentSize - 1
	} else if maxCapacity < minCapacity {
		return -1, -1, status.Error(codes.InvalidArgument, "minimum capacity must not exceed maximum capacity")
	}

	if minCapacity+extentSize-1 < 0 {
		return -1, -1, status.Error(codes.OutOfRange, "integer overflow when rounding capacity")
	}

	// Round capacities towards extent boundaries.
	minCapacity = (minCapacity + extentSize - 1) / extentSize * extentSize
	maxCapacity = maxCapacity / extentSize * extentSize

	if minCapacity == 0 {
		// A limit-only request: the CSI spec lets the plugin choose any
		// capacity up to limit_bytes, so we pick the largest extent
		// multiple that fits.  The smallest volume this backend can
		// build is one extent, so a limit that rounds below that cannot
		// be satisfied; the CSI spec requires OutOfRange for capacity
		// ranges the plugin cannot fulfil, while inventing a minimum
		// above the caller's explicit limit would violate that limit.
		// Returning zero here - the old behaviour - handed out a
		// zero-size volume that wedges every later step (issue #312).
		if maxCapacity == 0 {
			return -1, -1, status.Errorf(codes.OutOfRange, "capacity limit is smaller than one extent (%d bytes), the minimum volume size", extentSize)
		}
		return maxCapacity, limit, nil
	} else if maxCapacity < minCapacity {
		return -1, -1, status.Errorf(codes.OutOfRange, "capacity must allow for a multiple of the extent size %d", extentSize)
	} else {
		return minCapacity, limit, nil
	}
}

func (s *ControllerServer) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	// validate request

	namespacedName, err := validate.ValidateVolumeID(req.VolumeId)
	if err != nil {
		return nil, err
	}

	// At present, we don't use secrets, so this should be empty.
	if len(req.Secrets) > 0 {
		return nil, status.Error(codes.InvalidArgument, "unexpected secrets")
	}

	// ensure volume is not currently staged

	volume := &v1alpha1.Volume{}
	err = s.client.Get(ctx, namespacedName, volume)
	if errors.IsNotFound(err) {
		return &csi.DeleteVolumeResponse{}, nil
	}
	if err != nil {
		return nil, err
	}
	if len(volume.Spec.AttachToNodes) > 0 {
		// Aborted, not FailedPrecondition (issue #666): this wedge is
		// transient by design - the node's stale-attach sweep (#44)
		// resolves a missing NodeUnstageVolume within its grace period.
		// external-provisioner treats FailedPrecondition as final and
		// stops retrying, which turned a resolvable race into a
		// permanent Released-PV orphan; Aborted keeps it retrying until
		// the sweep clears the entry.
		return nil, status.Error(codes.Aborted, "volume is still staged")
	}

	// delete volume

	if err := s.client.DeleteAndConfirm(ctx, volume); err != nil {
		return nil, err
	}

	// success

	resp := &csi.DeleteVolumeResponse{}

	return resp, nil
}

// Checks whether the existing volume is compatible with a capabilities array.
// Returns "" if compatible, or a string describing an inconsistency.
func validateCapabilities(volume *v1alpha1.Volume, capabilities []*csi.VolumeCapability) string {
	volumeType, err := getVolumeType(capabilities)
	switch {
	case err != nil:
		return "incompatible volume type: " + err.Error()
	case volumeType.Block != nil && volume.Spec.Type.Filesystem != nil:
		return "incompatible volume type: cannot change block to filesystem"
	case volumeType.Filesystem != nil && volume.Spec.Type.Block != nil:
		return "incompatible volume type: cannot change filesystem to block"
	case volumeType.Filesystem != nil && volume.Spec.Type.Filesystem != nil && !reflect.DeepEqual(volumeType.Filesystem, volume.Spec.Type.Filesystem):
		return fmt.Sprintf("incompatible volume type: filesystem mismatch %v vs. %v", volumeType.Filesystem, volume.Spec.Type.Filesystem)
	}

	// A subset of access modes is still okay
	accessModes, err := getVolumeAccessModes(capabilities)
	if err != nil {
		return "incomptible access modes"
	}
	for _, mode := range accessModes {
		if !slices.Contains(volume.Spec.AccessModes, mode) {
			return "incompatible access modes"
		}
	}

	// Mirror the CreateVolume rejection: a (pre-existing) Filesystem
	// volume whose CR still carries multi-node modes must not be
	// confirmed either - its consumers would only run into the
	// NodeStageVolume dead-end the creation guard exists to prevent.
	if msg := validateFilesystemMultiNode(volumeType, accessModes); msg != "" {
		return msg
	}

	return ""
}

// Checks whether the existing volume is compatible with another creation
// or validation request. Returns "" if compatible, or a string describing
// an inconsistency if incompatible.
func validateVolume(volume *v1alpha1.Volume, size int64, limit int64, source *v1alpha1.VolumeContents, capabilities []*csi.VolumeCapability, parameters map[string]string) string {
	if volume.DeletionTimestamp != nil {
		return "volume deletion is already in progress"
	}

	if size > volume.Spec.SizeBytes || (limit > 0 && limit < volume.Spec.SizeBytes) {
		return "incompatible sizes"
	}
	switch {
	case source == &volume.Spec.Contents: // same pointer
	case source.ContentsType != volume.Spec.Contents.ContentsType:
		return "incompatible source contents"
	case source.ContentsType == v1alpha1.VolumeContentsTypeEmpty: // match
	case source.ContentsType == v1alpha1.VolumeContentsTypeCloneVolume && source.CloneVolume != nil && volume.Spec.Contents.CloneVolume != nil && *source.CloneVolume == *volume.Spec.Contents.CloneVolume: // match
	case source.ContentsType == v1alpha1.VolumeContentsTypeCloneSnapshot && source.CloneSnapshot != nil && volume.Spec.Contents.CloneSnapshot != nil && *source.CloneSnapshot == *volume.Spec.Contents.CloneSnapshot: // match
	default:
		return "incompatible source contents"
	}

	lvmVolumeGroup := parameters["lvmVolumeGroup"]
	if lvmVolumeGroup != volume.Spec.VgName {
		return "incompatible parameter \"lvmVolumeGroup\""
	}

	if volumeMode, err := getVolumeMode(parameters); err != nil || volumeMode != volume.Spec.Mode {
		return "incompatible parameter \"mode\""
	}

	if wipePolicy, err := getWipePolicy(parameters); err != nil || wipePolicy != volume.Spec.WipePolicy {
		return "incompatible parameter \"wipePolicy\""
	}

	return validateCapabilities(volume, capabilities)
}

func (s *ControllerServer) ValidateVolumeCapabilities(ctx context.Context, req *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	// validate request
	namespacedName, err := validate.ValidateVolumeID(req.VolumeId)
	if err != nil {
		return nil, err
	}

	if err := validate.ValidateVolumeContext(req.VolumeContext); err != nil {
		return nil, err
	}

	if len(req.VolumeCapabilities) == 0 {
		return nil, status.Error(codes.InvalidArgument, "missing capability to verify")
	}

	// At present, we don't use secrets, so this should be empty.
	if len(req.Secrets) > 0 {
		return nil, status.Error(codes.InvalidArgument, "unexpected secrets")
	}

	// We don't advertise MODIFY_VOLUME, so mutable parameters are unexpected.
	if len(req.MutableParameters) > 0 {
		return nil, status.Error(codes.InvalidArgument, "no mutable parameters supported")
	}

	// lookup volume
	volume := &v1alpha1.Volume{}
	err = s.client.Get(ctx, namespacedName, volume)
	if errors.IsNotFound(err) {
		return nil, status.Error(codes.NotFound, "volume not found")
	}
	if err != nil {
		return nil, err
	}

	// Check input compatibility with volume.
	if msg := validateVolume(volume, volume.Spec.SizeBytes, 0, &volume.Spec.Contents, req.VolumeCapabilities, req.Parameters); msg != "" {
		return &csi.ValidateVolumeCapabilitiesResponse{
			Message: msg,
		}, nil
	}

	// Copy out only the capabilities and parameters we actually checked.
	return &csi.ValidateVolumeCapabilitiesResponse{
		Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{
			VolumeCapabilities: req.VolumeCapabilities,
			Parameters:         copyKnownParameters(req.Parameters),
		},
	}, nil
}

func copyKnownParameters(parameters map[string]string) map[string]string {
	result := make(map[string]string, len(parameters))
	for key, value := range parameters {
		switch key {
		default:
			continue
		case "lvmVolumeGroup":
		case "mode":
		case "wipePolicy":
		case "csi.storage.k8s.io/pvc/name":
		case "csi.storage.k8s.io/pvc/namespace":
		case "csi.storage.k8s.io/pv/name":
		}
		result[key] = value
	}
	return result
}

func (s *ControllerServer) ListVolumes(ctx context.Context, req *csi.ListVolumesRequest) (*csi.ListVolumesResponse, error) {

	// retrieve all volumes
	volumeList := &v1alpha1.VolumeList{}
	if err := s.client.List(ctx, volumeList); err != nil {
		return nil, err
	}

	// The continuation token indexes this list positionally, so it must
	// be sorted by a stable key first (issue #313): the (cached) client
	// makes no ordering guarantees, and paging over an unstable order
	// repeats and skips volumes between calls.
	slices.SortFunc(volumeList.Items, func(volA, volB v1alpha1.Volume) int {
		if cmp := strings.Compare(volA.Namespace, volB.Namespace); cmp != 0 {
			return cmp
		}
		return strings.Compare(volA.Name, volB.Name)
	})

	start, end, nextToken, err := paginationWindow("volume", len(volumeList.Items), req.StartingToken, req.MaxEntries)
	if err != nil {
		return nil, err
	}

	listVolumeEntries := make([]*csi.ListVolumesResponse_Entry, 0, end-start)

	for i := start; i < end; i++ {
		volume := volumeList.Items[i]
		abnormal := false
		message := "Volume is operational"
		cond := meta.FindStatusCondition(volume.Status.Conditions, v1alpha1.VolumeConditionAbnormal)

		if cond != nil && cond.Status == metav1.ConditionTrue {
			abnormal = true
			message = cond.Message
		}

		entry := csi.ListVolumesResponse_Entry{
			Volume: &csi.Volume{
				CapacityBytes: volume.Status.SizeBytes,
				VolumeId:      volume.Name,
			},
			Status: &csi.ListVolumesResponse_VolumeStatus{
				VolumeCondition: &csi.VolumeCondition{
					Abnormal: abnormal,
					Message:  message,
				},
				PublishedNodeIds: volume.Status.AttachedToNodes,
			},
		}

		listVolumeEntries = append(listVolumeEntries, &entry)
	}

	return &csi.ListVolumesResponse{
		Entries:   listVolumeEntries,
		NextToken: nextToken,
	}, nil
}

func (s *ControllerServer) ControllerGetVolume(ctx context.Context, req *csi.ControllerGetVolumeRequest) (*csi.ControllerGetVolumeResponse, error) {

	// input validation
	namespacedName, err := validate.ValidateVolumeID(req.VolumeId)
	if err != nil {
		return nil, err
	}

	// retrieve the volume
	volume := &v1alpha1.Volume{}
	if err := s.client.Get(ctx, namespacedName, volume); err != nil {
		if errors.IsNotFound(err) {
			return nil, status.Error(codes.NotFound, req.VolumeId+" does not exist")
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

	return &csi.ControllerGetVolumeResponse{
		Volume: &csi.Volume{
			CapacityBytes: volume.Status.SizeBytes,
			VolumeId:      volume.Name,
		},
		Status: &csi.ControllerGetVolumeResponse_VolumeStatus{
			VolumeCondition: &csi.VolumeCondition{
				Abnormal: abnormal,
				Message:  message,
			},
			PublishedNodeIds: volume.Status.AttachedToNodes,
		},
	}, nil
}

// Expand the size of a volume.
func (s *ControllerServer) ControllerExpandVolume(ctx context.Context, req *csi.ControllerExpandVolumeRequest) (*csi.ControllerExpandVolumeResponse, error) {
	// validate request
	namespacedName, err := validate.ValidateVolumeID(req.VolumeId)
	if err != nil {
		return nil, err
	}

	capacity, _, err := validateCapacity(req.CapacityRange, defaultExtentSize)
	if err != nil {
		return nil, err
	}

	// At present, we don't use secrets, so this should be empty.
	if len(req.Secrets) > 0 {
		return nil, status.Error(codes.InvalidArgument, "unexpected secrets")
	}

	if req.VolumeCapability != nil {
		if err := validate.ValidateVolumeCapability(req.VolumeCapability); err != nil {
			return nil, err
		}
	}

	// lookup volume
	volume := &v1alpha1.Volume{}
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := s.client.Get(ctx, namespacedName, volume); err != nil {
			if errors.IsNotFound(err) {
				return status.Error(codes.NotFound, "volume does not exist")
			}
			return err
		}

		if req.VolumeCapability != nil {
			if msg := validateCapabilities(volume, []*csi.VolumeCapability{req.VolumeCapability}); msg != "" {
				return status.Error(codes.InvalidArgument, msg)
			}
		}

		if volume.Spec.Mode == v1alpha1.VolumeModeLinear && len(volume.Spec.AttachToNodes)+len(volume.Status.AttachedToNodes) > 0 {
			return status.Error(codes.FailedPrecondition, "linear volume can only be expanded offline")
		}

		if capacity > volume.Spec.SizeBytes {
			volume.Spec.SizeBytes = capacity
			if err := s.client.Update(ctx, volume); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	err = s.client.WatchVolumeUntil(ctx, volume, func() bool {
		if capacity > volume.Status.SizeBytes {
			return false
		}
		// KSA-07 (issue #305): for Linear volumes the enlarged size is
		// published BEFORE the expansion's device work is done - the
		// tail zeroing of the new space runs as a population stage on
		// the executor node after the resize.  Size alone would
		// acknowledge the resize with the wipe still running (and a
		// restart between lvextend and zeroing would leave nothing to
		// re-fail this ack), so the expansion counts complete only
		// when the population stage reports done beside the size.
		// That witness is always this expansion's: the resize pass
		// marks DataSourceCompleted false (and that write survives
		// restarts) BEFORE Status.SizeBytes grows, so a completed
		// condition next to the grown size postdates this resize.
		if volume.Spec.Mode == v1alpha1.VolumeModeLinear {
			return meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionDataSourceCompleted)
		}
		return true
	})
	if err != nil {
		// Issue #316 (KSA-17): abort on a fresh terminal Failed
		// condition with the manager's message, not a timeout.
		return nil, terminalFailureStatus(err)
	}

	return &csi.ControllerExpandVolumeResponse{
		CapacityBytes: volume.Status.SizeBytes,
		// Filesystem volumes additionally need resize2fs/xfs_growfs on
		// the consuming node, which kubelet triggers via
		// NodeExpandVolume.  Block volumes are done: the consumer sees
		// the grown device directly.
		NodeExpansionRequired: volume.Spec.Type.Filesystem != nil,
	}, nil
}
