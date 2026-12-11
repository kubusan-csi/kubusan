// SPDX-License-Identifier: Apache-2.0

package controller_test

import (
	"context"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/csi/controller"
)

// A name that validate.SafeName passes through unchanged for the
// "snapshot" prefix (the sidecars produce such names).
const snapName = "snapshot-0b0b0b0b-1111-2222-3333-444444444444"

// makeSnapshot builds a Snapshot CR that reports itself Available so the
// post-create watch in CreateSnapshot succeeds without a reconciler.
func makeSnapshot(name, sourceVolume string, mutate func(*v1alpha1.Snapshot)) *v1alpha1.Snapshot {
	s := &v1alpha1.Snapshot{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec: v1alpha1.SnapshotSpec{
			VgName:       vg,
			SourceVolume: sourceVolume,
		},
		Status: v1alpha1.SnapshotStatus{SizeBytes: 50 * mib},
	}
	meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.SnapshotConditionAvailable,
		Status:             metav1.ConditionTrue,
		Reason:             "Test",
		LastTransitionTime: metav1.Now(),
	})
	if mutate != nil {
		mutate(s)
	}
	return s
}

func createSnapReq(name, sourceVolume string) *csi.CreateSnapshotRequest {
	return &csi.CreateSnapshotRequest{
		Name:           name,
		SourceVolumeId: sourceVolume,
	}
}

func TestCreateSnapshotValidation(t *testing.T) {
	thin := makeVolume("pvc-src", 100*mib, nil)
	linear := makeVolume("pvc-lin", 100*mib, func(v *v1alpha1.Volume) {
		v.Spec.Mode = v1alpha1.VolumeModeLinear
	})
	notReady := makeVolume("pvc-notready", 100*mib, func(v *v1alpha1.Volume) {
		v.Status.Conditions = nil
	})
	dying := makeVolume("pvc-dying", 100*mib, func(v *v1alpha1.Volume) {
		now := metav1.Now()
		v.DeletionTimestamp = &now
		v.Finalizers = []string{config.Finalizer}
	})
	s := newServer(t, thin, linear, notReady, dying)
	ctx := context.Background()

	tests := []struct {
		name string
		req  *csi.CreateSnapshotRequest
		want codes.Code
	}{
		{"invalid source id", createSnapReq(snapName, "NOT AN ID"), codes.InvalidArgument},
		{"source volume missing", createSnapReq(snapName, "pvc-absent"), codes.NotFound},
		{"source marked for deletion", createSnapReq(snapName, "pvc-dying"), codes.NotFound},
		{"linear source", createSnapReq(snapName, "pvc-lin"), codes.Unimplemented},
		{"source not ready", createSnapReq(snapName, "pvc-notready"), codes.NotFound},
		{"empty snapshot name", createSnapReq("", "pvc-src"), codes.InvalidArgument},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.CreateSnapshot(ctx, tc.req)
			requireCode(t, err, tc.want)
		})
	}

	t.Run("secrets rejected", func(t *testing.T) {
		req := createSnapReq(snapName, "pvc-src")
		req.Secrets = map[string]string{"s": "x"}
		_, err := s.CreateSnapshot(ctx, req)
		requireCode(t, err, codes.InvalidArgument)
	})

	t.Run("unexpected parameters", func(t *testing.T) {
		req := createSnapReq(snapName, "pvc-src")
		req.Parameters = map[string]string{"bogus": "1"}
		_, err := s.CreateSnapshot(ctx, req)
		requireCode(t, err, codes.InvalidArgument)
	})
}

// Idempotent re-create of an Available snapshot returns the snapshot.
func TestCreateSnapshotIdempotent(t *testing.T) {
	src := makeVolume("pvc-src", 100*mib, nil)
	existing := makeSnapshot(snapName, "pvc-src", nil)
	s := newServer(t, src, existing)

	resp, err := s.CreateSnapshot(context.Background(), createSnapReq(snapName, "pvc-src"))
	if err != nil {
		t.Fatalf("idempotent re-create failed: %v", err)
	}
	if resp.Snapshot.SnapshotId != snapName {
		t.Errorf("SnapshotId = %q, want %q", resp.Snapshot.SnapshotId, snapName)
	}
	if resp.Snapshot.SourceVolumeId != "pvc-src" {
		t.Errorf("SourceVolumeId = %q, want pvc-src", resp.Snapshot.SourceVolumeId)
	}
	if !resp.Snapshot.ReadyToUse {
		t.Error("ReadyToUse = false, want true")
	}
	if resp.Snapshot.SizeBytes != 50*mib {
		t.Errorf("SizeBytes = %d, want %d", resp.Snapshot.SizeBytes, 50*mib)
	}
}

// Metadata parameters synthesized by --extra-create-metadata are accepted.
func TestCreateSnapshotKnownParameters(t *testing.T) {
	src := makeVolume("pvc-src", 100*mib, nil)
	existing := makeSnapshot(snapName, "pvc-src", nil)
	s := newServer(t, src, existing)

	req := createSnapReq(snapName, "pvc-src")
	req.Parameters = map[string]string{
		"csi.storage.k8s.io/volumesnapshot/name":        "vs",
		"csi.storage.k8s.io/volumesnapshot/namespace":   "default",
		"csi.storage.k8s.io/volumesnapshotcontent/name": "vsc",
	}
	if _, err := s.CreateSnapshot(context.Background(), req); err != nil {
		t.Fatalf("known parameters should be accepted, got %v", err)
	}
}

func TestCreateSnapshotConflict(t *testing.T) {
	src := makeVolume("pvc-src", 100*mib, nil)

	t.Run("different source volume", func(t *testing.T) {
		existing := makeSnapshot(snapName, "pvc-other", nil)
		s := newServer(t, src, existing)
		_, err := s.CreateSnapshot(context.Background(), createSnapReq(snapName, "pvc-src"))
		requireCode(t, err, codes.AlreadyExists)
	})

	t.Run("deletion in progress", func(t *testing.T) {
		existing := makeSnapshot(snapName, "pvc-src", func(s *v1alpha1.Snapshot) {
			now := metav1.Now()
			s.DeletionTimestamp = &now
			s.Finalizers = []string{config.Finalizer}
		})
		s := newServer(t, src, existing)
		_, err := s.CreateSnapshot(context.Background(), createSnapReq(snapName, "pvc-src"))
		requireCode(t, err, codes.AlreadyExists)
	})
}

// Issue #311 (KSA-08): a retry of an Available snapshot resolves against
// the snapshot's own recorded fields, so a source volume deleted after
// the successful snapshot can no longer wedge the provisioner.
func TestCreateSnapshotIdempotentAfterSourceDeleted(t *testing.T) {
	ctx := context.Background()

	t.Run("deleted source volume", func(t *testing.T) {
		existing := makeSnapshot(snapName, "pvc-src", nil)
		s := newServer(t, existing) // "pvc-src" deliberately absent

		resp, err := s.CreateSnapshot(ctx, createSnapReq(snapName, "pvc-src"))
		if err != nil {
			t.Fatalf("idempotent re-create with deleted source failed: %v", err)
		}
		if resp.Snapshot.SnapshotId != snapName {
			t.Errorf("SnapshotId = %q, want %q", resp.Snapshot.SnapshotId, snapName)
		}
		if resp.Snapshot.SourceVolumeId != "pvc-src" {
			t.Errorf("SourceVolumeId = %q, want pvc-src", resp.Snapshot.SourceVolumeId)
		}
		if !resp.Snapshot.ReadyToUse || resp.Snapshot.SizeBytes != 50*mib {
			t.Errorf("unexpected snapshot in response: %+v", resp.Snapshot)
		}
	})

	t.Run("different source still rejected", func(t *testing.T) {
		existing := makeSnapshot(snapName, "pvc-src", nil)
		s := newServer(t, existing) // neither source volume exists

		_, err := s.CreateSnapshot(ctx, createSnapReq(snapName, "pvc-other"))
		requireCode(t, err, codes.AlreadyExists)
	})

	t.Run("quiesce mismatch still rejected", func(t *testing.T) {
		quiet := makeSnapshot(snapName, "pvc-src", func(s *v1alpha1.Snapshot) { s.Spec.Quiesce = true })
		s := newServer(t, quiet) // source volume deliberately absent

		_, err := s.CreateSnapshot(ctx, createSnapReq(snapName, "pvc-src"))
		requireCode(t, err, codes.AlreadyExists)
	})
}

// A brand-new snapshot is created with the right spec; nobody reconciles
// the fake cluster, so the wait for Available surfaces as a context error.
func TestCreateSnapshotNewWritesSpec(t *testing.T) {
	src := makeVolume("pvc-src", 100*mib, nil)
	fakeClient := buildFakeClient(t, src)
	s := newControllerServer(fakeClient)

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	_, err := s.CreateSnapshot(ctx, createSnapReq(snapName, "pvc-src"))
	if err == nil {
		t.Fatal("expected watch timeout error, got success")
	}

	snapshot := &v1alpha1.Snapshot{}
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: snapName, Namespace: config.Namespace}, snapshot); err != nil {
		t.Fatalf("Snapshot CR not found: %v", err)
	}
	if snapshot.Spec.VgName != vg || snapshot.Spec.SourceVolume != "pvc-src" {
		t.Errorf("unexpected spec: vg=%q source=%q", snapshot.Spec.VgName, snapshot.Spec.SourceVolume)
	}
	if len(snapshot.Finalizers) == 0 {
		t.Error("finalizer missing on created Snapshot")
	}
	if snapshot.Spec.Filesystem != nil {
		t.Errorf("block snapshot must not record a filesystem: %+v", snapshot.Spec.Filesystem)
	}
}

// A Filesystem-mode source is snapshotted exactly like a block-mode one
// (issue #85): the Snapshot CR records the source's file system as the
// captured contents, so restores can reject obviously mismatched
// requests even after the source volume is gone. As in
// TestCreateSnapshotNewWritesSpec, the wait for Available surfaces as a
// context timeout because nobody reconciles the fake cluster.
func TestCreateSnapshotFilesystemRecordsContents(t *testing.T) {
	tests := []struct {
		name   string
		fsType string
	}{
		{"named fstype recorded", "ext4"},
		{"xfs recorded", "xfs"},
		{"default fstype recorded as requested", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src := makeVolume("pvc-src", 100*mib, func(v *v1alpha1.Volume) {
				v.Spec.Type = v1alpha1.VolumeType{Filesystem: &v1alpha1.VolumeTypeFilesystem{FsType: tc.fsType}}
			})
			fakeClient := buildFakeClient(t, src)
			s := newControllerServer(fakeClient)

			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()

			if _, err := s.CreateSnapshot(ctx, createSnapReq(snapName, "pvc-src")); err == nil {
				t.Fatal("expected watch timeout error, got success")
			}

			snapshot := &v1alpha1.Snapshot{}
			if err := fakeClient.Get(ctx, client.ObjectKey{Name: snapName, Namespace: config.Namespace}, snapshot); err != nil {
				t.Fatalf("Snapshot CR not found: %v", err)
			}
			if snapshot.Spec.Filesystem == nil {
				t.Fatalf("filesystem contents not recorded on the Snapshot CR")
			}
			if snapshot.Spec.Filesystem.FsType != tc.fsType {
				t.Errorf("recorded fsType = %q, want %q", snapshot.Spec.Filesystem.FsType, tc.fsType)
			}
		})
	}
}

func TestDeleteSnapshot(t *testing.T) {
	t.Run("invalid id", func(t *testing.T) {
		s := newServer(t)
		_, err := s.DeleteSnapshot(context.Background(), &csi.DeleteSnapshotRequest{SnapshotId: "NOT AN ID"})
		requireCode(t, err, codes.InvalidArgument)
	})

	t.Run("secrets rejected", func(t *testing.T) {
		s := newServer(t)
		_, err := s.DeleteSnapshot(context.Background(), &csi.DeleteSnapshotRequest{
			SnapshotId: snapName,
			Secrets:    map[string]string{"s": "x"},
		})
		requireCode(t, err, codes.InvalidArgument)
	})

	t.Run("unknown snapshot is idempotent success", func(t *testing.T) {
		s := newServer(t)
		if _, err := s.DeleteSnapshot(context.Background(), &csi.DeleteSnapshotRequest{SnapshotId: snapName}); err != nil {
			t.Errorf("DeleteSnapshot(missing) = %v, want idempotent success", err)
		}
	})

	t.Run("existing snapshot deleted", func(t *testing.T) {
		snap := makeSnapshot(snapName, "pvc-src", nil)
		snap.Finalizers = nil // no controller in the fake to drop the finalizer
		fakeClient := buildFakeClient(t, snap)
		s := newControllerServer(fakeClient)

		if _, err := s.DeleteSnapshot(context.Background(), &csi.DeleteSnapshotRequest{SnapshotId: snapName}); err != nil {
			t.Fatalf("DeleteSnapshot: %v", err)
		}
		err := fakeClient.Get(context.Background(), client.ObjectKey{Name: snapName, Namespace: config.Namespace}, &v1alpha1.Snapshot{})
		if err == nil {
			t.Error("Snapshot still exists after DeleteSnapshot")
		}
	})
}

func TestListSnapshots(t *testing.T) {
	// Two Available snapshots from different source volumes plus one that
	// is not yet Available (must be filtered out of every listing).
	a := makeSnapshot("snapshot-a0000000-1111-2222-3333-444444444444", "pvc-aaa", nil)
	b := makeSnapshot("snapshot-b0000000-1111-2222-3333-444444444444", "pvc-bbb", nil)
	pending := makeSnapshot("snapshot-c0000000-1111-2222-3333-444444444444", "pvc-ccc", func(s *v1alpha1.Snapshot) {
		s.Status.Conditions = nil
	})

	t.Run("empty cluster", func(t *testing.T) {
		s := newServer(t)
		resp, err := s.ListSnapshots(context.Background(), &csi.ListSnapshotsRequest{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(resp.Entries) != 0 {
			t.Errorf("entries = %d, want 0", len(resp.Entries))
		}
	})

	t.Run("lists available snapshots", func(t *testing.T) {
		s := newServer(t, a, b, pending)
		resp, err := s.ListSnapshots(context.Background(), &csi.ListSnapshotsRequest{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(resp.Entries) != 2 {
			t.Fatalf("entries = %d, want 2 (pending filtered out)", len(resp.Entries))
		}
	})

	t.Run("filter by source volume", func(t *testing.T) {
		s := newServer(t, a, b, pending)
		resp, err := s.ListSnapshots(context.Background(), &csi.ListSnapshotsRequest{SourceVolumeId: "pvc-aaa"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(resp.Entries) != 1 || resp.Entries[0].Snapshot.SourceVolumeId != "pvc-aaa" {
			t.Fatalf("entries = %v, want a single pvc-aaa entry", resp.Entries)
		}
	})

	t.Run("pagination yields a next token", func(t *testing.T) {
		s := newServer(t, a, b, pending)
		resp, err := s.ListSnapshots(context.Background(), &csi.ListSnapshotsRequest{MaxEntries: 1})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(resp.Entries) != 1 || resp.NextToken == "" {
			t.Fatalf("entries=%d nextToken=%q, want 1 entry and a next token", len(resp.Entries), resp.NextToken)
		}
		// Second page must finish the list.
		resp2, err := s.ListSnapshots(context.Background(), &csi.ListSnapshotsRequest{
			MaxEntries: 1, StartingToken: resp.NextToken,
		})
		if err != nil {
			t.Fatalf("second page: %v", err)
		}
		if len(resp2.Entries) != 1 || resp2.NextToken != "" {
			t.Fatalf("second page entries=%d nextToken=%q, want 1 entry and no token", len(resp2.Entries), resp2.NextToken)
		}
	})

	t.Run("single snapshot by id", func(t *testing.T) {
		s := newServer(t, a, b)
		resp, err := s.ListSnapshots(context.Background(), &csi.ListSnapshotsRequest{SnapshotId: a.Name})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(resp.Entries) != 1 || resp.Entries[0].Snapshot.SnapshotId != a.Name {
			t.Fatalf("entries = %v, want only %s", resp.Entries, a.Name)
		}
	})

	t.Run("unknown snapshot id returns empty", func(t *testing.T) {
		s := newServer(t, a)
		resp, err := s.ListSnapshots(context.Background(), &csi.ListSnapshotsRequest{
			SnapshotId: "snapshot-d0000000-1111-2222-3333-444444444444",
		})
		if err != nil {
			t.Fatalf("unknown snapshot id should be a successful empty result, got %v", err)
		}
		if len(resp.Entries) != 0 {
			t.Errorf("entries = %d, want 0", len(resp.Entries))
		}
	})

	t.Run("not-ready snapshot by id is NotFound", func(t *testing.T) {
		s := newServer(t, pending)
		_, err := s.ListSnapshots(context.Background(), &csi.ListSnapshotsRequest{SnapshotId: pending.Name})
		requireCode(t, err, codes.NotFound)
	})
}

func TestListSnapshotsErrors(t *testing.T) {
	a := makeSnapshot("snapshot-a0000000-1111-2222-3333-444444444444", "pvc-aaa", nil)

	tests := []struct {
		name string
		req  *csi.ListSnapshotsRequest
		want codes.Code
	}{
		{"invalid starting token", &csi.ListSnapshotsRequest{StartingToken: "abc"}, codes.Aborted},
		{"negative starting token", &csi.ListSnapshotsRequest{StartingToken: "-1"}, codes.Aborted},
		{"negative max entries", &csi.ListSnapshotsRequest{MaxEntries: -1}, codes.InvalidArgument},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newServer(t, a)
			_, err := s.ListSnapshots(context.Background(), tc.req)
			requireCode(t, err, tc.want)
		})
	}

	t.Run("starting token past end", func(t *testing.T) {
		s := newServer(t, a)
		_, err := s.ListSnapshots(context.Background(), &csi.ListSnapshotsRequest{StartingToken: "5"})
		requireCode(t, err, codes.Aborted)
	})

	t.Run("secrets rejected", func(t *testing.T) {
		s := newServer(t, a)
		_, err := s.ListSnapshots(context.Background(), &csi.ListSnapshotsRequest{
			Secrets: map[string]string{"s": "x"},
		})
		requireCode(t, err, codes.InvalidArgument)
	})

	t.Run("snapshot id with starting token rejected", func(t *testing.T) {
		s := newServer(t, a)
		_, err := s.ListSnapshots(context.Background(), &csi.ListSnapshotsRequest{
			SnapshotId:    a.Name,
			StartingToken: "0",
		})
		requireCode(t, err, codes.Aborted)
	})
}

// The kubusan.io/quiesce VolumeSnapshotClass parameter (issue #97) is
// accepted for Filesystem sources and recorded on the Snapshot CR spec
// for the cluster reconciler to orchestrate; it is rejected for Block
// sources (no mounted file system to freeze) and for any value other
// than the literals "true"/"false" (a silently ignored typo would sell
// a weaker snapshot than the class promises).
func TestCreateSnapshotQuiesceParameter(t *testing.T) {
	fsSrc := makeVolume("pvc-src", 100*mib, func(v *v1alpha1.Volume) {
		v.Spec.Type = v1alpha1.VolumeType{Filesystem: &v1alpha1.VolumeTypeFilesystem{FsType: "ext4"}}
	})
	blockSrc := makeVolume("pvc-src", 100*mib, nil)

	t.Run("true recorded for filesystem source", func(t *testing.T) {
		fakeClient := buildFakeClient(t, fsSrc)
		s := newControllerServer(fakeClient)
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()

		req := createSnapReq(snapName, "pvc-src")
		req.Parameters = map[string]string{controller.QuiesceParameter: "true"}
		if _, err := s.CreateSnapshot(ctx, req); err == nil {
			t.Fatal("expected watch timeout error, got success")
		}
		snapshot := &v1alpha1.Snapshot{}
		if err := fakeClient.Get(ctx, client.ObjectKey{Name: snapName, Namespace: config.Namespace}, snapshot); err != nil {
			t.Fatalf("Snapshot CR not found: %v", err)
		}
		if !snapshot.Spec.Quiesce {
			t.Error("spec.quiesce = false, want true")
		}
	})

	t.Run("false and absent keep the crash-consistent default", func(t *testing.T) {
		for _, params := range []map[string]string{nil, {controller.QuiesceParameter: "false"}} {
			fakeClient := buildFakeClient(t, fsSrc)
			s := newControllerServer(fakeClient)
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			req := createSnapReq(snapName, "pvc-src")
			req.Parameters = params
			if _, err := s.CreateSnapshot(ctx, req); err == nil {
				t.Fatal("expected watch timeout error, got success")
			}
			cancel()
			snapshot := &v1alpha1.Snapshot{}
			if err := fakeClient.Get(context.Background(),
				client.ObjectKey{Name: snapName, Namespace: config.Namespace}, snapshot); err != nil {
				t.Fatalf("Snapshot CR not found: %v", err)
			}
			if snapshot.Spec.Quiesce {
				t.Errorf("spec.quiesce = true for parameters %v, want false", params)
			}
		}
	})

	t.Run("rejected on block source", func(t *testing.T) {
		s := newServer(t, blockSrc)
		req := createSnapReq(snapName, "pvc-src")
		req.Parameters = map[string]string{controller.QuiesceParameter: "true"}
		_, err := s.CreateSnapshot(context.Background(), req)
		requireCode(t, err, codes.InvalidArgument)
	})

	t.Run("rejected with an unusable value", func(t *testing.T) {
		for _, raw := range []string{"TRUE", "yes", "1"} {
			s := newServer(t, fsSrc)
			req := createSnapReq(snapName, "pvc-src")
			req.Parameters = map[string]string{controller.QuiesceParameter: raw}
			_, err := s.CreateSnapshot(context.Background(), req)
			requireCode(t, err, codes.InvalidArgument)
		}
	})

	t.Run("idempotent only for the same setting", func(t *testing.T) {
		quiet := makeSnapshot(snapName, "pvc-src", func(s *v1alpha1.Snapshot) { s.Spec.Quiesce = true })
		s := newServer(t, fsSrc, quiet)
		_, err := s.CreateSnapshot(context.Background(), createSnapReq(snapName, "pvc-src"))
		requireCode(t, err, codes.AlreadyExists)

		resp, err := s.CreateSnapshot(context.Background(), func() *csi.CreateSnapshotRequest {
			req := createSnapReq(snapName, "pvc-src")
			req.Parameters = map[string]string{controller.QuiesceParameter: "true"}
			return req
		}())
		if err != nil {
			t.Fatalf("same-setting re-create must stay idempotent: %v", err)
		}
		if resp.Snapshot.SnapshotId != snapName {
			t.Errorf("SnapshotId = %q, want %q", resp.Snapshot.SnapshotId, snapName)
		}
	})
}

// Issue #313 (KSA-10): stale token against an emptied snapshot
// collection: Aborted, not the negative-capacity make() panic.
func TestListSnapshotsEmptyCollectionStaleToken(t *testing.T) {
	s := newServer(t)
	_, err := s.ListSnapshots(context.Background(), &csi.ListSnapshotsRequest{StartingToken: "5"})
	requireCode(t, err, codes.Aborted)
}
