// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"slices"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/csi/common/validate"
)

func (s *ControllerServer) CreateSnapshot(ctx context.Context, req *csi.CreateSnapshotRequest) (*csi.CreateSnapshotResponse, error) {
	// validate request

	namespacedName, err := validate.ValidateVolumeID(req.SourceVolumeId)
	if err != nil {
		return nil, err
	}

	switch {
	case req.Name == "":
		return nil, status.Error(codes.InvalidArgument, "must specify snapshot name")

	// At present, we don't use secrets, so this should be empty.
	case len(req.Secrets) > 0:
		return nil, status.Error(codes.InvalidArgument, "unexpected secrets")

	// At present, we only expect parameters synthesized by
	// --extra-create-metadata in controller-plugin.yaml, to get at
	// the VS/VSC name and namespace, plus the VolumeSnapshotClass
	// parameters the driver owns: kubusan.io/quiesce (issue #97).
	case len(req.Parameters) > 0:
		for key := range req.Parameters {
			switch key {
			default:
				return nil, status.Error(codes.InvalidArgument, "unexpected parameters")
			case "csi.storage.k8s.io/volumesnapshot/name":
			case "csi.storage.k8s.io/volumesnapshot/namespace":
			case "csi.storage.k8s.io/volumesnapshotcontent/name":
			case QuiesceParameter:
			}
		}
	}

	quiesce, err := parseQuiesce(req.Parameters)
	if err != nil {
		return nil, err
	}

	name := validate.SafeName(req.Name, "snapshot")
	binding := req.Name
	if binding == name {
		vsNamespace := req.Parameters["csi.storage.k8s.io/volumesnapshot/namespace"]
		vsName := req.Parameters["csi.storage.k8s.io/volumesnapshot/name"]
		binding = vsNamespace + "/" + vsName
	}

	// Resolve an already-existing snapshot *before* inspecting the
	// source volume: the source may have been deleted after the snapshot
	// was created, and the snapshot's own recorded fields suffice to
	// confirm an idempotent retry (issue #311).
	snapshot := &v1alpha1.Snapshot{}
	err = s.client.Get(ctx, types.NamespacedName{Name: name, Namespace: config.Namespace}, snapshot)
	if err == nil {
		if msg := validateSnapshot(snapshot, req.SourceVolumeId, quiesce); msg != "" {
			return nil, status.Error(codes.AlreadyExists, msg)
		}
	} else if !errors.IsNotFound(err) {
		return nil, err
	} else {
		// The create path: only here must the live source volume exist
		// and be snapshot-able.
		volume := &v1alpha1.Volume{}
		err = s.client.Get(ctx, namespacedName, volume)
		if errors.IsNotFound(err) {
			return nil, status.Error(codes.NotFound, "volume not found")
		}
		if err != nil {
			return nil, err
		}

		switch {
		case volume.DeletionTimestamp != nil:
			return nil, status.Error(codes.NotFound, "volume is marked for deletion")

		case volume.Spec.Mode != v1alpha1.VolumeModeThin:
			return nil, status.Error(codes.Unimplemented, "snapshots are only supported on thin volumes")

		case !meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionAvailable):
			return nil, status.Error(codes.NotFound, "source volume is not ready yet")

		case quiesce && volume.Spec.Type.Filesystem == nil:
			// A Block-mode volume has no mounted file system here to
			// freeze; refusing beats silently returning the
			// crash-consistent snapshot the user did not ask for.
			return nil, status.Error(codes.InvalidArgument,
				"kubusan.io/quiesce requires a Filesystem-mode source volume (a Block volume has no file system to freeze)")
		}

		// create snapshot
		//
		// Filesystem-mode volumes are snapshotted exactly like block-mode
		// ones: an LVM thin snapshot of the whole logical volume.  The
		// snapshot therefore captures the raw bytes of the volume,
		// including whatever file system the consumer had created on it.
		// Without the quiesce parameter that capture is crash-consistent -
		// equivalent to pulling the plug and copying the device afterwards
		// (issue #85; see docs/2-architecture.md "Snapshots and restores").
		// With kubusan.io/quiesce the driver freezes the file system on
		// every mounting node around the capture; that orchestration runs
		// in the cluster SnapshotReconciler off the Snapshot.spec.quiesce
		// flag recorded below (issue #97).  Recording the source volume's
		// file system type lets restores reject obviously mismatched
		// requests even after the source volume itself is gone.

		snapshot = &v1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: config.Namespace,
				Labels:    config.CommonLabels,
			},
			Spec: v1alpha1.SnapshotSpec{
				VgName:       volume.Spec.VgName,
				Binding:      binding,
				SourceVolume: req.SourceVolumeId,
				Quiesce:      quiesce,
			},
		}
		if volume.Spec.Type.Filesystem != nil {
			// MountOptions are deliberately not copied: they belong to the
			// source's provisioning request, not to the captured contents.
			snapshot.Spec.Filesystem = &v1alpha1.VolumeTypeFilesystem{
				FsType: volume.Spec.Type.Filesystem.FsType,
			}
		}
		controllerutil.AddFinalizer(snapshot, config.Finalizer)

		err = s.client.Create(ctx, snapshot)
		if errors.IsAlreadyExists(err) {
			// Lost the race against a concurrent request: re-resolve the
			// target and confirm it, exactly as above.
			snapshot = &v1alpha1.Snapshot{}
			if getErr := s.client.Get(ctx, types.NamespacedName{Name: name, Namespace: config.Namespace}, snapshot); getErr != nil {
				return nil, getErr
			}
			if msg := validateSnapshot(snapshot, req.SourceVolumeId, quiesce); msg != "" {
				return nil, status.Error(codes.AlreadyExists, msg)
			}
		} else if err != nil {
			return nil, err
		}
	}

	err = s.client.WatchSnapshotUntil(ctx, snapshot, func() bool {
		return meta.IsStatusConditionTrue(snapshot.Status.Conditions, v1alpha1.SnapshotConditionAvailable)
	})
	if err != nil {
		// Issue #316 (KSA-17): a fresh terminal Failed condition
		// aborts the wait; translate it into FailedPrecondition with
		// the manager's message instead of dying in a timeout.
		return nil, terminalFailureStatus(err)
	}

	condition := meta.FindStatusCondition(snapshot.Status.Conditions, v1alpha1.SnapshotConditionAvailable)

	resp := &csi.CreateSnapshotResponse{
		Snapshot: &csi.Snapshot{
			SizeBytes:      snapshot.Status.SizeBytes,
			SnapshotId:     snapshot.Name,
			SourceVolumeId: snapshot.Spec.SourceVolume,
			CreationTime:   timestamppb.New(condition.LastTransitionTime.Time),
			ReadyToUse:     true,
		},
	}

	return resp, nil
}

// validateSnapshot checks an already-existing snapshot against a
// (re-)create request.  Returns "" if the request is compatible (an
// idempotent retry), or a string describing the conflict.  The snapshot's
// recorded fields are authoritative: a retry stays decidable even after
// the source volume is gone (issue #311).
func validateSnapshot(snapshot *v1alpha1.Snapshot, sourceVolumeID string, quiesce bool) string {
	switch {
	case snapshot.DeletionTimestamp != nil:
		return "snapshot deletion is already in progress"
	case sourceVolumeID != snapshot.Spec.SourceVolume:
		return "snapshot already exists with different source"
	case quiesce != snapshot.Spec.Quiesce:
		return "snapshot already exists with a different quiesce setting"
	}
	return ""
}

func (s *ControllerServer) DeleteSnapshot(ctx context.Context, req *csi.DeleteSnapshotRequest) (*csi.DeleteSnapshotResponse, error) {
	// validate request

	if _, err := validate.ValidateSnapshotID(req.SnapshotId); err != nil {
		return nil, err
	}

	// At present, we don't use secrets, so this should be empty.
	if len(req.Secrets) > 0 {
		return nil, status.Error(codes.InvalidArgument, "unexpected secrets")
	}

	// delete snapshot

	snapshot := &v1alpha1.Snapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      req.SnapshotId,
			Namespace: config.Namespace,
		},
	}

	if err := s.client.DeleteAndConfirm(ctx, snapshot); err != nil {
		return nil, err
	}

	// success

	resp := &csi.DeleteSnapshotResponse{}

	return resp, nil
}

// Get a (possibly filtered) list of snapshots.
//
// Pagination (issue #313, KSA-10): the continuation token indexes the
// filtered, name-sorted entry list - see paginationWindow.  A direct
// SnapshotId lookup bypasses the listing (and paging) entirely.
func (s *ControllerServer) ListSnapshots(ctx context.Context, req *csi.ListSnapshotsRequest) (*csi.ListSnapshotsResponse, error) {

	// validate pagination inputs
	if req.MaxEntries < 0 {
		return nil, status.Error(codes.InvalidArgument, "MaxEntries cannot be negative")
	}

	// At present, we don't use secrets, so this should be empty.
	if len(req.Secrets) > 0 {
		return nil, status.Error(codes.InvalidArgument, "unexpected secrets")
	}

	// return snapshot with specific snapshot ID or empty entry list if not found
	if req.SnapshotId != "" {
		if req.StartingToken != "" {
			return nil, status.Error(codes.Aborted, "StartingToken should be empty if SnapshotId is specified")
		}

		namespacedName, err := validate.ValidateSnapshotID(req.SnapshotId)
		if err != nil {
			return nil, err
		}

		// Direct Get for the single-ID request: it must not pay for a
		// full collection scan, and paging parameters do not apply to
		// it (issue #313).
		snapshot := &v1alpha1.Snapshot{}
		if err := s.client.Get(ctx, namespacedName, snapshot); err != nil {
			if errors.IsNotFound(err) {
				return &csi.ListSnapshotsResponse{}, nil
			}
			return nil, err
		}

		entry := getListSnapshotEntry(snapshot, req.SourceVolumeId)
		if entry == nil {
			return nil, status.Error(codes.NotFound, "Snapshot not available")
		}

		return &csi.ListSnapshotsResponse{
			Entries: []*csi.ListSnapshotsResponse_Entry{
				entry,
			},
		}, nil
	}

	// retrieve all snapshots
	// TODO consider using client.MatchingFields for faster listing when req.SourceVolumeId is set
	snapshotList := &v1alpha1.SnapshotList{}
	if err := s.client.List(ctx, snapshotList); err != nil {
		return nil, err
	}

	// Sort by snapshot name - the unique, stable key the continuation
	// token is bound to (issue #313).
	slices.SortFunc(snapshotList.Items, func(snapA, snapB v1alpha1.Snapshot) int {
		return strings.Compare(snapA.Name, snapB.Name)
	})

	// Build the complete FILTERED entry list first: the token must index
	// this very list, not the raw items.  The old code counted matches
	// page-locally but consumed the token as an absolute index into the
	// unfiltered items, repeating and skipping snapshots whenever the
	// filter dropped anything (issue #313).
	listSnapEntries := make([]*csi.ListSnapshotsResponse_Entry, 0, len(snapshotList.Items))
	for i := range snapshotList.Items {
		entry := getListSnapshotEntry(&snapshotList.Items[i], req.SourceVolumeId)
		if entry != nil {
			listSnapEntries = append(listSnapEntries, entry)
		}
	}

	start, end, nextToken, err := paginationWindow("snapshot", len(listSnapEntries), req.StartingToken, req.MaxEntries)
	if err != nil {
		return nil, err
	}

	return &csi.ListSnapshotsResponse{
		Entries:   listSnapEntries[start:end],
		NextToken: nextToken,
	}, nil
}

// Helper function for ListSnapshots() that returns a populated ListSnapshotsResponse_Entry.
// Filters entries based on whether a sourceVolume was provided
func getListSnapshotEntry(snapshot *v1alpha1.Snapshot, sourceVolume string) *csi.ListSnapshotsResponse_Entry {
	cond := meta.FindStatusCondition(snapshot.Status.Conditions, v1alpha1.SnapshotConditionAvailable)
	if cond == nil {
		return nil
	}

	if sourceVolume != "" && sourceVolume != snapshot.Spec.SourceVolume {
		return nil
	}

	return &csi.ListSnapshotsResponse_Entry{
		Snapshot: &csi.Snapshot{
			SizeBytes:      snapshot.Status.SizeBytes,
			SnapshotId:     snapshot.Name,
			SourceVolumeId: snapshot.Spec.SourceVolume,
			CreationTime:   timestamppb.New(cond.LastTransitionTime.Time),
			ReadyToUse:     true,
		},
	}
}

// QuiesceParameter is the VolumeSnapshotClass parameter that requests an
// application-adjacent (file-system-consistent) snapshot: the driver
// freezes the source file system on every node mounting it around the
// thin snapshot capture (issue #97).  Only its exact literal "true" is
// accepted as enabling; absent or "false" keep the crash-consistent
// default, anything else is an InvalidArgument, because a silently
// ignored typo would sell a weaker snapshot than the class promises.
const QuiesceParameter = "kubusan.io/quiesce"

func parseQuiesce(parameters map[string]string) (bool, error) {
	raw, ok := parameters[QuiesceParameter]
	if !ok || raw == "" {
		return false, nil
	}
	switch raw {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, status.Errorf(codes.InvalidArgument,
			"parameter %s must be \"true\" or \"false\", got %q", QuiesceParameter, raw)
	}
}
