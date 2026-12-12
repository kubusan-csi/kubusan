// SPDX-License-Identifier: Apache-2.0

package controller_test

import (
	"context"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	csiclient "kubusan.io/kubusan/internal/csi/common/client"
	"kubusan.io/kubusan/internal/csi/controller"
)

// buildFakeClient and newControllerServer are shared helpers used across
// the controller test files to spin up a fake-cluster-backed server.
func buildFakeClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	return crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(objects...).
		WithStatusSubresource(&v1alpha1.Volume{}, &v1alpha1.Snapshot{}).
		Build()
}

func newControllerServer(c client.Client) *controller.ControllerServer {
	return controller.NewControllerServer(&csiclient.CsiK8sClient{Client: c})
}

func TestControllerGetCapabilities(t *testing.T) {
	s := newServer(t)
	resp, err := s.ControllerGetCapabilities(context.Background(), &csi.ControllerGetCapabilitiesRequest{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := map[csi.ControllerServiceCapability_RPC_Type]bool{}
	for _, c := range resp.Capabilities {
		if rpc := c.GetRpc(); rpc != nil {
			got[rpc.Type] = true
		}
	}
	for _, want := range []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT,
		csi.ControllerServiceCapability_RPC_LIST_SNAPSHOTS,
		csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
	} {
		if !got[want] {
			t.Errorf("capability %v missing", want)
		}
	}
}

// Capacity rounding/overflow edges surfaced through CreateVolume.
func TestCreateVolumeCapacityEdges(t *testing.T) {
	s := newServer(t)
	ctx := context.Background()

	tests := []struct {
		name string
		rng  *csi.CapacityRange
		want codes.Code
	}{
		{"minimum exceeds maximum", &csi.CapacityRange{RequiredBytes: 200 * mib, LimitBytes: 100 * mib}, codes.InvalidArgument},
		{"limit smaller than one extent", &csi.CapacityRange{RequiredBytes: 1, LimitBytes: 2}, codes.OutOfRange},
		// Issue #312 (KSA-09): a limit-only request whose limit rounds
		// below one extent used to silently produce capacity 0.
		{"limit-only below one extent", &csi.CapacityRange{LimitBytes: 2 * mib}, codes.OutOfRange},
		{"overflow when rounding", &csi.CapacityRange{RequiredBytes: math.MaxInt64}, codes.OutOfRange},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := createReq("pvc-cap", 0)
			req.CapacityRange = tc.rng
			_, err := s.CreateVolume(ctx, req)
			requireCode(t, err, tc.want)
		})
	}
}

// A request with only a limit (no required) must validate; creation then
// waits on a reconciler that never runs in the fake, so it times out.
// Issue #312 (KSA-09): the recorded size must be the largest extent
// multiple within the limit, never zero.
func TestCreateVolumeLimitOnly(t *testing.T) {
	fakeClient := buildFakeClient(t)
	s := newControllerServer(fakeClient)

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	req := createReq("pvc-limit", 0)
	req.CapacityRange = &csi.CapacityRange{LimitBytes: 64 * mib}
	if _, err := s.CreateVolume(ctx, req); err == nil {
		t.Fatal("expected watch timeout, got success")
	}

	list := &v1alpha1.VolumeList{}
	if err := fakeClient.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("volumes = %d, want 1", len(list.Items))
	}
	if list.Items[0].Spec.SizeBytes != 64*mib {
		t.Errorf("SizeBytes = %d, want 64 MiB within the limit, not 0", list.Items[0].Spec.SizeBytes)
	}
}

func snapshotSource(id string) *csi.VolumeContentSource {
	return &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Snapshot{
		Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: id},
	}}
}

func volumeSource(id string) *csi.VolumeContentSource {
	return &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Volume{
		Volume: &csi.VolumeContentSource_VolumeSource{VolumeId: id},
	}}
}

func mountCaps(fstype string) []*csi.VolumeCapability {
	return []*csi.VolumeCapability{{
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: fstype}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
	}}
}

func TestCreateVolumeContentSourceSnapshot(t *testing.T) {
	ready := makeSnapshot("snapshot-a0000000-1111-2222-3333-444444444444", "pvc-src", nil)
	wrongVG := makeSnapshot("snapshot-b0000000-1111-2222-3333-444444444444", "pvc-src", func(s *v1alpha1.Snapshot) {
		s.Spec.VgName = "other-vg"
	})
	dying := makeSnapshot("snapshot-c0000000-1111-2222-3333-444444444444", "pvc-src", func(s *v1alpha1.Snapshot) {
		now := metav1.Now()
		s.DeletionTimestamp = &now
		s.Finalizers = []string{config.Finalizer}
	})
	pending := makeSnapshot("snapshot-d0000000-1111-2222-3333-444444444444", "pvc-src", func(s *v1alpha1.Snapshot) {
		s.Status.Conditions = nil
	})
	ext4Snap := makeSnapshot("snapshot-e1000000-1111-2222-3333-444444444444", "pvc-src", func(s *v1alpha1.Snapshot) {
		s.Spec.Filesystem = &v1alpha1.VolumeTypeFilesystem{FsType: "ext4"}
	})
	xfsSnap := makeSnapshot("snapshot-e2000000-1111-2222-3333-444444444444", "pvc-src", func(s *v1alpha1.Snapshot) {
		s.Spec.Filesystem = &v1alpha1.VolumeTypeFilesystem{FsType: "xfs"}
	})
	s := newServer(t, ready, wrongVG, dying, pending, ext4Snap, xfsSnap)
	ctx := context.Background()

	tests := []struct {
		name string
		src  *csi.VolumeContentSource
		mut  func(*csi.CreateVolumeRequest)
		want codes.Code
	}{
		{"unknown snapshot", snapshotSource("snapshot-e0000000-1111-2222-3333-444444444444"), nil, codes.NotFound},
		{"invalid snapshot id", snapshotSource("NOT AN ID"), nil, codes.InvalidArgument},
		{"wrong volume group", snapshotSource(wrongVG.Name), nil, codes.InvalidArgument},
		{"snapshot marked for deletion", snapshotSource(dying.Name), nil, codes.NotFound},
		{"snapshot not ready", snapshotSource(pending.Name), nil, codes.NotFound},
		{"filesystem cannot clone block", snapshotSource(ready.Name), func(r *csi.CreateVolumeRequest) {
			r.VolumeCapabilities = []*csi.VolumeCapability{{
				AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "ext4"}},
				AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
			}}
		}, codes.InvalidArgument},
		{"block cannot restore filesystem snapshot", snapshotSource(ext4Snap.Name), nil, codes.InvalidArgument},
		{"ext4 destination from xfs snapshot", snapshotSource(xfsSnap.Name), func(r *csi.CreateVolumeRequest) {
			r.VolumeCapabilities = mountCaps("ext4")
		}, codes.InvalidArgument},
		{"unspecified fstype destination from xfs snapshot", snapshotSource(xfsSnap.Name), func(r *csi.CreateVolumeRequest) {
			// mount-utils defaults an unnamed fstype to ext4, which
			// would fail to mount the xfs contents: reject up front.
			r.VolumeCapabilities = mountCaps("")
		}, codes.InvalidArgument},
		{"source larger than limit", snapshotSource(ready.Name), func(r *csi.CreateVolumeRequest) {
			r.CapacityRange = &csi.CapacityRange{RequiredBytes: 10 * mib, LimitBytes: 20 * mib}
		}, codes.OutOfRange},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := createReq("pvc-clone", 100*mib)
			req.VolumeContentSource = tc.src
			if tc.mut != nil {
				tc.mut(req)
			}
			_, err := s.CreateVolume(ctx, req)
			requireCode(t, err, tc.want)
		})
	}
}

// A valid snapshot clone proceeds to Create and then waits for a
// reconciler that never runs, so it times out after recording a
// CloneSnapshot content type.
func TestCreateVolumeSnapshotCloneRecordsContent(t *testing.T) {
	src := makeSnapshot("snapshot-a0000000-1111-2222-3333-444444444444", "pvc-src", nil)
	fakeClient := buildFakeClient(t, src)
	s := newControllerServer(fakeClient)

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	req := createReq("pvc-clone", 100*mib)
	req.VolumeContentSource = snapshotSource(src.Name)
	if _, err := s.CreateVolume(ctx, req); err == nil {
		t.Fatal("expected watch timeout, got success")
	}

	created := &v1alpha1.Volume{}
	// Find the single created volume by listing.
	list := &v1alpha1.VolumeList{}
	if err := fakeClient.List(ctx, list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("volumes = %d, want 1", len(list.Items))
	}
	created = &list.Items[0]
	if created.Spec.Contents.ContentsType != v1alpha1.VolumeContentsTypeCloneSnapshot {
		t.Errorf("ContentsType = %q, want CloneSnapshot", created.Spec.Contents.ContentsType)
	}
	if created.Spec.Contents.CloneSnapshot == nil || created.Spec.Contents.CloneSnapshot.SourceSnapshot != src.Name {
		t.Errorf("CloneSnapshot = %+v, want source %s", created.Spec.Contents.CloneSnapshot, src.Name)
	}
}

// A Filesystem snapshot restores into a Filesystem volume (issue #85):
// the created Volume records CloneSnapshot contents plus the requested
// file system type. The fstype need not be named when the snapshot's
// contents resolve to the mount-utils default (ext4). Like
// TestCreateVolumeSnapshotCloneRecordsContent, the watch on the fake
// cluster times out after the Volume is recorded.
func TestCreateVolumeRestoreFilesystemFromSnapshot(t *testing.T) {
	tests := []struct {
		name          string
		snapFsType    string
		requestFsType string
	}{
		{"ext4 snapshot to ext4 volume", "ext4", "ext4"},
		{"xfs snapshot to xfs volume", "xfs", "xfs"},
		{"ext4 snapshot to unnamed fstype", "ext4", ""},
		{"unnamed fstype snapshot to ext4 volume", "", "ext4"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src := makeSnapshot("snapshot-a0000000-1111-2222-3333-444444444444", "pvc-src", func(s *v1alpha1.Snapshot) {
				s.Spec.Filesystem = &v1alpha1.VolumeTypeFilesystem{FsType: tc.snapFsType}
			})
			fakeClient := buildFakeClient(t, src)
			s := newControllerServer(fakeClient)

			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()

			req := createReq("pvc-clone", 100*mib)
			req.VolumeCapabilities = mountCaps(tc.requestFsType)
			req.VolumeContentSource = snapshotSource(src.Name)
			if _, err := s.CreateVolume(ctx, req); err == nil {
				t.Fatal("expected watch timeout, got success")
			}

			list := &v1alpha1.VolumeList{}
			if err := fakeClient.List(ctx, list); err != nil {
				t.Fatal(err)
			}
			if len(list.Items) != 1 {
				t.Fatalf("volumes = %d, want 1", len(list.Items))
			}
			created := list.Items[0]
			if created.Spec.Contents.ContentsType != v1alpha1.VolumeContentsTypeCloneSnapshot {
				t.Errorf("ContentsType = %q, want CloneSnapshot", created.Spec.Contents.ContentsType)
			}
			if created.Spec.Type.Filesystem == nil {
				t.Fatalf("restored volume lost its Filesystem type: %+v", created.Spec.Type)
			}
			if created.Spec.Type.Filesystem.FsType != tc.requestFsType {
				t.Errorf("recorded fsType = %q, want the requested %q",
					created.Spec.Type.Filesystem.FsType, tc.requestFsType)
			}
		})
	}
}

func TestCreateVolumeContentSourceVolume(t *testing.T) {
	ready := makeVolume("pvc-ready", 100*mib, nil)
	wrongVG := makeVolume("pvc-wrongvg", 100*mib, func(v *v1alpha1.Volume) { v.Spec.VgName = "other" })
	linear := makeVolume("pvc-linear", 100*mib, func(v *v1alpha1.Volume) { v.Spec.Mode = v1alpha1.VolumeModeLinear })
	fsSrc := makeVolume("pvc-fssrc", 100*mib, func(v *v1alpha1.Volume) {
		v.Spec.Type = v1alpha1.VolumeType{Filesystem: &v1alpha1.VolumeTypeFilesystem{FsType: "ext4"}}
	})
	fsSrcXfs := makeVolume("pvc-fssrc-xfs", 100*mib, func(v *v1alpha1.Volume) {
		v.Spec.Type = v1alpha1.VolumeType{Filesystem: &v1alpha1.VolumeTypeFilesystem{FsType: "xfs"}}
	})
	dying := makeVolume("pvc-dying", 100*mib, func(v *v1alpha1.Volume) {
		now := metav1.Now()
		v.DeletionTimestamp = &now
		v.Finalizers = []string{config.Finalizer}
	})
	pending := makeVolume("pvc-pending", 100*mib, func(v *v1alpha1.Volume) { v.Status.Conditions = nil })
	s := newServer(t, ready, wrongVG, linear, fsSrc, fsSrcXfs, dying, pending)
	ctx := context.Background()

	tests := []struct {
		name string
		src  string
		mut  func(*csi.CreateVolumeRequest)
		want codes.Code
	}{
		{"unknown source volume", "pvc-absent", nil, codes.NotFound},
		{"invalid source id", "NOT AN ID", nil, codes.InvalidArgument},
		{"source deletion in progress", "pvc-dying", nil, codes.NotFound},
		{"wrong volume group", "pvc-wrongvg", nil, codes.InvalidArgument},
		{"clone linear volume", "pvc-linear", nil, codes.InvalidArgument},
		{"block destination from filesystem source", "pvc-fssrc", nil, codes.InvalidArgument},
		{"ext4 destination from xfs filesystem source", "pvc-fssrc-xfs", func(r *csi.CreateVolumeRequest) {
			r.VolumeCapabilities = mountCaps("ext4")
		}, codes.InvalidArgument},
		{"filesystem from block source", "pvc-ready", func(r *csi.CreateVolumeRequest) {
			r.VolumeCapabilities = []*csi.VolumeCapability{{
				AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "ext4"}},
				AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
			}}
		}, codes.InvalidArgument},
		{"source not ready", "pvc-pending", nil, codes.NotFound},
		{"source larger than limit", "pvc-ready", func(r *csi.CreateVolumeRequest) {
			r.CapacityRange = &csi.CapacityRange{RequiredBytes: 10 * mib, LimitBytes: 20 * mib}
		}, codes.OutOfRange},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := createReq("pvc-clone", 200*mib)
			req.VolumeContentSource = volumeSource(tc.src)
			if tc.mut != nil {
				tc.mut(req)
			}
			_, err := s.CreateVolume(ctx, req)
			requireCode(t, err, tc.want)
		})
	}

	t.Run("unsupported content source", func(t *testing.T) {
		req := createReq("pvc-clone", 100*mib)
		req.VolumeContentSource = &csi.VolumeContentSource{} // neither volume nor snapshot
		_, err := s.CreateVolume(ctx, req)
		requireCode(t, err, codes.InvalidArgument)
	})
}

// Filesystem-to-filesystem cloning works through the same LV-level copy
// machinery as block cloning (issue #85): the destination records
// CloneVolume contents and its own file system type; NodeStageVolume
// will find the copied file system already on the volume. The fake
// cluster never reconciles, so the watch times out after the create.
func TestCreateVolumeCloneFilesystemRecordsContent(t *testing.T) {
	fsSrc := makeVolume("pvc-fssrc", 100*mib, func(v *v1alpha1.Volume) {
		v.Spec.Type = v1alpha1.VolumeType{Filesystem: &v1alpha1.VolumeTypeFilesystem{FsType: "ext4"}}
	})
	fakeClient := buildFakeClient(t, fsSrc)
	s := newControllerServer(fakeClient)

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	req := createReq("pvc-clone", 200*mib)
	req.VolumeCapabilities = mountCaps("ext4")
	req.VolumeContentSource = volumeSource("pvc-fssrc")
	if _, err := s.CreateVolume(ctx, req); err == nil {
		t.Fatal("expected watch timeout, got success")
	}

	list := &v1alpha1.VolumeList{}
	if err := fakeClient.List(ctx, list); err != nil {
		t.Fatal(err)
	}
	var created *v1alpha1.Volume
	for i := range list.Items {
		if list.Items[i].Name != "pvc-fssrc" {
			created = &list.Items[i]
		}
	}
	if len(list.Items) != 2 || created == nil {
		t.Fatalf("volumes = %d, want the source plus one clone", len(list.Items))
	}
	if created.Spec.Contents.ContentsType != v1alpha1.VolumeContentsTypeCloneVolume {
		t.Errorf("ContentsType = %q, want CloneVolume", created.Spec.Contents.ContentsType)
	}
	if created.Spec.Contents.CloneVolume == nil || created.Spec.Contents.CloneVolume.SourceVolume != "pvc-fssrc" {
		t.Errorf("CloneVolume = %+v, want source pvc-fssrc", created.Spec.Contents.CloneVolume)
	}
	if created.Spec.Type.Filesystem == nil || created.Spec.Type.Filesystem.FsType != "ext4" {
		t.Errorf("clone lost its Filesystem type: %+v", created.Spec.Type)
	}
}

// Issue #311 (KSA-08): an idempotent CreateVolume retry must resolve the
// already-created target from its recorded spec, because the source of a
// completed clone or restore may be deleted by the time the provisioner
// retries.  The observed status size is reported, not the request.
func TestCreateVolumeIdempotentAfterSourceDeleted(t *testing.T) {
	const srcSnapshot = "snapshot-a0000000-1111-2222-3333-444444444444"

	clone := makeVolume(safeName, 200*mib, func(v *v1alpha1.Volume) {
		v.Spec.Contents = v1alpha1.VolumeContents{
			ContentsType: v1alpha1.VolumeContentsTypeCloneVolume,
			CloneVolume:  &v1alpha1.VolumeContentsCloneVolume{SourceVolume: "pvc-src"},
		}
	})
	restore := makeVolume(safeName, 200*mib, func(v *v1alpha1.Volume) {
		v.Spec.Contents = v1alpha1.VolumeContents{
			ContentsType:  v1alpha1.VolumeContentsTypeCloneSnapshot,
			CloneSnapshot: &v1alpha1.VolumeContentsCloneSnapshot{SourceSnapshot: srcSnapshot},
		}
	})

	t.Run("clone retry with deleted source volume", func(t *testing.T) {
		s := newServer(t, clone) // "pvc-src" deliberately absent

		req := createReq(safeName, 200*mib)
		req.VolumeContentSource = volumeSource("pvc-src")
		resp, err := s.CreateVolume(context.Background(), req)
		if err != nil {
			t.Fatalf("clone retry with deleted source failed: %v", err)
		}
		if resp.Volume.VolumeId != safeName {
			t.Errorf("VolumeId = %q, want %q", resp.Volume.VolumeId, safeName)
		}
		if resp.Volume.CapacityBytes != 200*mib {
			t.Errorf("CapacityBytes = %d, want the observed 200 MiB", resp.Volume.CapacityBytes)
		}
	})

	t.Run("restore retry with deleted snapshot and smaller request", func(t *testing.T) {
		// Also a smaller compatible retry: the response must carry the
		// observed 200 MiB, not the requested 100 MiB.
		s := newServer(t, restore) // the snapshot deliberately absent

		req := createReq(safeName, 100*mib)
		req.VolumeContentSource = snapshotSource(srcSnapshot)
		resp, err := s.CreateVolume(context.Background(), req)
		if err != nil {
			t.Fatalf("restore retry with deleted source failed: %v", err)
		}
		if resp.Volume.CapacityBytes != 200*mib {
			t.Errorf("CapacityBytes = %d, want the observed 200 MiB", resp.Volume.CapacityBytes)
		}
	})

	t.Run("incompatible reuse is still rejected", func(t *testing.T) {
		ctx := context.Background()

		t.Run("different clone source", func(t *testing.T) {
			s := newServer(t, clone)
			req := createReq(safeName, 200*mib)
			req.VolumeContentSource = volumeSource("pvc-other")
			_, err := s.CreateVolume(ctx, req)
			requireCode(t, err, codes.AlreadyExists)
		})

		t.Run("source-less request for a cloned volume", func(t *testing.T) {
			s := newServer(t, clone)
			_, err := s.CreateVolume(ctx, createReq(safeName, 200*mib))
			requireCode(t, err, codes.AlreadyExists)
		})

		t.Run("request larger than existing volume", func(t *testing.T) {
			s := newServer(t, restore)
			req := createReq(safeName, 300*mib)
			req.VolumeContentSource = snapshotSource(srcSnapshot)
			_, err := s.CreateVolume(ctx, req)
			requireCode(t, err, codes.AlreadyExists)
		})
	})
}

// Issue #312 (KSA-09): a clone destination must be at least as large as
// the source logical volume - the node copies the source in full, so an
// under-sized clone fails the copy and re-queues forever.  Checking only
// against limit_bytes was not enough: without a limit - or with a limit
// far above the source - an under-sized destination sailed through and
// the doomed volume was created.
func TestCreateVolumeCloneDestinationSmallerThanSource(t *testing.T) {
	tests := []struct {
		name string
		rng  *csi.CapacityRange
	}{
		{"required below source, no limit", &csi.CapacityRange{RequiredBytes: 50 * mib}},
		{"required below source, limit far above it", &csi.CapacityRange{RequiredBytes: 50 * mib, LimitBytes: 500 * mib}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src := makeVolume("pvc-src", 100*mib, nil)
			fakeClient := buildFakeClient(t, src)
			s := newControllerServer(fakeClient)
			ctx := context.Background()

			req := createReq("pvc-clone", 0)
			req.CapacityRange = tc.rng
			req.VolumeContentSource = volumeSource(src.Name)
			_, err := s.CreateVolume(ctx, req)
			requireCode(t, err, codes.OutOfRange)

			// The rejection must land before any storage is created.
			list := &v1alpha1.VolumeList{}
			if err := fakeClient.List(ctx, list); err != nil {
				t.Fatal(err)
			}
			if len(list.Items) != 1 || list.Items[0].Name != src.Name {
				t.Errorf("rejected clone left %d volumes behind, want only the source", len(list.Items))
			}
		})
	}

	t.Run("destination equal to source is accepted", func(t *testing.T) {
		src := makeVolume("pvc-src", 100*mib, nil)
		fakeClient := buildFakeClient(t, src)
		s := newControllerServer(fakeClient)

		// Nobody reconciles the fake cluster, so the call times out on
		// the availability watch after recording the clone.
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()

		req := createReq("pvc-clone", 100*mib)
		req.VolumeContentSource = volumeSource(src.Name)
		if _, err := s.CreateVolume(ctx, req); err == nil {
			t.Fatal("expected watch timeout, got success")
		}

		list := &v1alpha1.VolumeList{}
		if err := fakeClient.List(ctx, list); err != nil {
			t.Fatal(err)
		}
		if len(list.Items) != 2 {
			t.Fatalf("volumes = %d, want the source plus the accepted clone", len(list.Items))
		}
		var clone *v1alpha1.Volume
		for i := range list.Items {
			if list.Items[i].Name != src.Name {
				clone = &list.Items[i]
			}
		}
		if clone == nil || clone.Spec.SizeBytes != 100*mib {
			t.Errorf("clone = %+v, want 100 MiB recorded", clone)
		}
	})
}

// Issue #312 (KSA-09), snapshot analogue: a restore destination smaller
// than the captured snapshot size fails the node-side copy for good, so
// it must be refused with OutOfRange before any storage exists.
func TestCreateVolumeRestoreDestinationSmallerThanSnapshot(t *testing.T) {
	// makeSnapshot captures 50 MiB.
	const snapName = "snapshot-a0000000-1111-2222-3333-444444444444"

	t.Run("below snapshot size rejected before create", func(t *testing.T) {
		snap := makeSnapshot(snapName, "pvc-src", nil)
		fakeClient := buildFakeClient(t, snap)
		s := newControllerServer(fakeClient)
		ctx := context.Background()

		req := createReq("pvc-restore", 20*mib)
		req.CapacityRange.LimitBytes = 500 * mib
		req.VolumeContentSource = snapshotSource(snapName)
		_, err := s.CreateVolume(ctx, req)
		requireCode(t, err, codes.OutOfRange)

		list := &v1alpha1.VolumeList{}
		if err := fakeClient.List(ctx, list); err != nil {
			t.Fatal(err)
		}
		if len(list.Items) != 0 {
			t.Errorf("rejected restore created %d volumes, want none", len(list.Items))
		}
	})

	t.Run("request equal to snapshot size accepted", func(t *testing.T) {
		snap := makeSnapshot(snapName, "pvc-src", nil)
		fakeClient := buildFakeClient(t, snap)
		s := newControllerServer(fakeClient)

		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()

		req := createReq("pvc-restore", 50*mib)
		req.VolumeContentSource = snapshotSource(snapName)
		if _, err := s.CreateVolume(ctx, req); err == nil {
			t.Fatal("expected watch timeout, got success")
		}

		list := &v1alpha1.VolumeList{}
		if err := fakeClient.List(ctx, list); err != nil {
			t.Fatal(err)
		}
		if len(list.Items) != 1 {
			t.Fatalf("volumes = %d, want the accepted restore", len(list.Items))
		}
		// The 50 MiB request is rounded up to the next 4 MiB extent
		// boundary (52 MiB), which still meets the snapshot minimum.
		if list.Items[0].Spec.SizeBytes != 52*mib {
			t.Errorf("restore size = %d, want 52 MiB (50 MiB rounded up to the extent size)", list.Items[0].Spec.SizeBytes)
		}
	})
}

func TestListVolumes(t *testing.T) {
	good := makeVolume("pvc-good", 100*mib, nil)
	abnormal := makeVolume("pvc-bad", 100*mib, func(v *v1alpha1.Volume) {
		v.Status.AttachedToNodes = []string{"node-a"}
		meta.SetStatusCondition(&v.Status.Conditions, metav1.Condition{
			Type: v1alpha1.VolumeConditionAbnormal, Status: metav1.ConditionTrue,
			Reason: "Boom", Message: "disk on fire",
		})
	})

	t.Run("empty", func(t *testing.T) {
		s := newServer(t)
		resp, err := s.ListVolumes(context.Background(), &csi.ListVolumesRequest{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(resp.Entries) != 0 || resp.NextToken != "" {
			t.Errorf("entries=%d nextToken=%q, want empty", len(resp.Entries), resp.NextToken)
		}
	})

	t.Run("lists volumes with condition", func(t *testing.T) {
		s := newServer(t, good, abnormal)
		resp, err := s.ListVolumes(context.Background(), &csi.ListVolumesRequest{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(resp.Entries) != 2 {
			t.Fatalf("entries = %d, want 2", len(resp.Entries))
		}
		var sawAbnormal bool
		for _, e := range resp.Entries {
			if e.Volume.VolumeId == "pvc-bad" {
				sawAbnormal = true
				if !e.Status.VolumeCondition.Abnormal || e.Status.VolumeCondition.Message != "disk on fire" {
					t.Errorf("abnormal condition not reported: %+v", e.Status.VolumeCondition)
				}
			}
		}
		if !sawAbnormal {
			t.Error("pvc-bad entry missing")
		}
	})

	t.Run("pagination", func(t *testing.T) {
		s := newServer(t, good, abnormal)
		resp, err := s.ListVolumes(context.Background(), &csi.ListVolumesRequest{MaxEntries: 1})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(resp.Entries) != 1 || resp.NextToken == "" {
			t.Fatalf("entries=%d nextToken=%q, want 1 entry and a next token", len(resp.Entries), resp.NextToken)
		}
	})
}

func TestListVolumesErrors(t *testing.T) {
	vol := makeVolume("pvc-good", 100*mib, nil)
	s := newServer(t, vol)

	tests := []struct {
		name string
		req  *csi.ListVolumesRequest
		want codes.Code
	}{
		{"invalid starting token", &csi.ListVolumesRequest{StartingToken: "x"}, codes.Aborted},
		{"starting token past end", &csi.ListVolumesRequest{StartingToken: "9"}, codes.Aborted},
		{"negative max entries", &csi.ListVolumesRequest{MaxEntries: -1}, codes.InvalidArgument},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.ListVolumes(context.Background(), tc.req)
			requireCode(t, err, tc.want)
		})
	}
}

func TestControllerGetVolume(t *testing.T) {
	abnormal := makeVolume("pvc-bad", 100*mib, func(v *v1alpha1.Volume) {
		v.Status.AttachedToNodes = []string{"node-a"}
		meta.SetStatusCondition(&v.Status.Conditions, metav1.Condition{
			Type: v1alpha1.VolumeConditionAbnormal, Status: metav1.ConditionTrue,
			Reason: "Boom", Message: "disk on fire",
		})
	})
	s := newServer(t, abnormal)

	t.Run("ok", func(t *testing.T) {
		resp, err := s.ControllerGetVolume(context.Background(), &csi.ControllerGetVolumeRequest{VolumeId: "pvc-bad"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.Volume.VolumeId != "pvc-bad" || !resp.Status.VolumeCondition.Abnormal {
			t.Errorf("unexpected response: %+v", resp)
		}
	})
	t.Run("not found", func(t *testing.T) {
		_, err := s.ControllerGetVolume(context.Background(), &csi.ControllerGetVolumeRequest{VolumeId: "pvc-absent"})
		requireCode(t, err, codes.NotFound)
	})
	t.Run("invalid id", func(t *testing.T) {
		_, err := s.ControllerGetVolume(context.Background(), &csi.ControllerGetVolumeRequest{VolumeId: "NOT AN ID"})
		requireCode(t, err, codes.InvalidArgument)
	})
}

func TestValidateVolumeCapabilities(t *testing.T) {
	block := makeVolume("pvc-block", 100*mib, func(v *v1alpha1.Volume) {
		v.Spec.AccessModes = []v1alpha1.VolumeAccessMode{
			v1alpha1.VolumeAccessModeSingleNodeMultiWriter,
			v1alpha1.VolumeAccessModeMultiNodeReaderOnly,
			v1alpha1.VolumeAccessModeSingleNodeSingleWriter,
			v1alpha1.VolumeAccessModeSingleNodeReaderOnly,
			v1alpha1.VolumeAccessModeMultiNodeSingleWriter,
			v1alpha1.VolumeAccessModeMultiNodeMultiWriter,
		}
	})
	s := newServer(t, block)
	ctx := context.Background()

	t.Run("confirmed", func(t *testing.T) {
		resp, err := s.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{
			VolumeId:           "pvc-block",
			VolumeCapabilities: blockCaps(),
			Parameters:         map[string]string{"lvmVolumeGroup": vg},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.Confirmed == nil {
			t.Errorf("expected confirmation, got message %q", resp.Message)
		}
	})

	// Every access mode maps through getVolumeAccessMode here without a
	// watch, so a single volume listing all modes covers each branch.
	t.Run("all access modes accepted", func(t *testing.T) {
		modes := []csi.VolumeCapability_AccessMode_Mode{
			csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
			csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
			csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER,
			csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
			csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER,
			csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER,
		}
		for _, m := range modes {
			resp, err := s.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{
				VolumeId: "pvc-block",
				VolumeCapabilities: []*csi.VolumeCapability{{
					AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}},
					AccessMode: &csi.VolumeCapability_AccessMode{Mode: m},
				}},
				Parameters: map[string]string{"lvmVolumeGroup": vg},
			})
			if err != nil {
				t.Fatalf("mode %v: unexpected error %v", m, err)
			}
			if resp.Confirmed == nil {
				t.Errorf("mode %v: expected confirmation, got %q", m, resp.Message)
			}
		}
	})

	t.Run("incompatible capabilities returns a message", func(t *testing.T) {
		resp, err := s.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{
			VolumeId: "pvc-block",
			VolumeCapabilities: []*csi.VolumeCapability{{
				AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "ext4"}},
				AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
			}},
			Parameters: map[string]string{"lvmVolumeGroup": vg},
		})
		if err != nil {
			t.Fatalf("incompatible capabilities must not error, got %v", err)
		}
		if resp.Confirmed != nil || resp.Message == "" {
			t.Errorf("expected a rejection message, got confirmed=%v msg=%q", resp.Confirmed, resp.Message)
		}
	})

	t.Run("volume not found", func(t *testing.T) {
		_, err := s.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{
			VolumeId:           "pvc-absent",
			VolumeCapabilities: blockCaps(),
		})
		requireCode(t, err, codes.NotFound)
	})

	badReqs := []struct {
		name string
		mut  func(*csi.ValidateVolumeCapabilitiesRequest)
	}{
		{"invalid id", func(r *csi.ValidateVolumeCapabilitiesRequest) { r.VolumeId = "NOT AN ID" }},
		{"volume context rejected", func(r *csi.ValidateVolumeCapabilitiesRequest) { r.VolumeContext = map[string]string{"x": "y"} }},
		{"missing capabilities", func(r *csi.ValidateVolumeCapabilitiesRequest) { r.VolumeCapabilities = nil }},
		{"secrets rejected", func(r *csi.ValidateVolumeCapabilitiesRequest) { r.Secrets = map[string]string{"s": "x"} }},
		{"mutable parameters rejected", func(r *csi.ValidateVolumeCapabilitiesRequest) { r.MutableParameters = map[string]string{"a": "b"} }},
	}
	for _, tc := range badReqs {
		t.Run(tc.name, func(t *testing.T) {
			req := &csi.ValidateVolumeCapabilitiesRequest{
				VolumeId:           "pvc-block",
				VolumeCapabilities: blockCaps(),
				Parameters:         map[string]string{"lvmVolumeGroup": vg},
			}
			tc.mut(req)
			_, err := s.ValidateVolumeCapabilities(ctx, req)
			requireCode(t, err, codes.InvalidArgument)
		})
	}
}

// Issue #313 (KSA-10): a continuation token outliving the whole
// collection must be rejected as Aborted - it used to reach a
// negative-capacity make() and panic the controller pod.
func TestListVolumesEmptyCollectionStaleToken(t *testing.T) {
	s := newServer(t)
	_, err := s.ListVolumes(context.Background(), &csi.ListVolumesRequest{StartingToken: "5"})
	requireCode(t, err, codes.Aborted)
}

// Issue #313 (KSA-10) exact repro: StartingToken "5" and MaxEntries 0
// against a collection that emptied in the meantime must be Aborted -
// the old guards passed on the empty list and the positional paging hit
// the negative-capacity make() panic.
func TestListVolumesStaleTokenZeroMaxEntriesNoPanic(t *testing.T) {
	s := newServer(t)
	_, err := s.ListVolumes(context.Background(), &csi.ListVolumesRequest{
		StartingToken: "5",
		MaxEntries:    0,
	})
	requireCode(t, err, codes.Aborted)
}

// The continuation token is bound to a stable (namespace, name) order
// (issue #313): walking single-entry pages must visit every volume
// exactly once in sorted order, no matter what order the objects were
// created in.
func TestListVolumesSortedPagination(t *testing.T) {
	c := makeVolume("pvc-ccc", 100*mib, nil)
	a := makeVolume("pvc-aaa", 100*mib, nil)
	b := makeVolume("pvc-bbb", 100*mib, nil)
	s := newServer(t, c, a, b)

	var got []string
	token := ""
	for page := 0; ; page++ {
		if page > 10 {
			t.Fatal("pagination does not terminate")
		}
		resp, err := s.ListVolumes(context.Background(), &csi.ListVolumesRequest{
			MaxEntries:    1,
			StartingToken: token,
		})
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		for _, e := range resp.Entries {
			got = append(got, e.Volume.VolumeId)
		}
		if resp.NextToken == "" {
			break
		}
		token = resp.NextToken
	}

	want := []string{"pvc-aaa", "pvc-bbb", "pvc-ccc"}
	if !slices.Equal(got, want) {
		t.Errorf("paged listing = %v, want %v (stable sorted, no repeats or skips)", got, want)
	}
}

// MaxEntries == 0 means "everything up to the end" (CSI semantics), also
// when a token resumes the listing mid-way.
func TestListVolumesZeroMaxEntriesFinishesListing(t *testing.T) {
	a := makeVolume("pvc-aaa", 100*mib, nil)
	b := makeVolume("pvc-bbb", 100*mib, nil)
	c := makeVolume("pvc-ccc", 100*mib, nil)
	s := newServer(t, a, b, c)

	resp, err := s.ListVolumes(context.Background(), &csi.ListVolumesRequest{MaxEntries: 2})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if len(resp.Entries) != 2 || resp.NextToken == "" {
		t.Fatalf("first page entries=%d nextToken=%q, want 2 entries and a next token",
			len(resp.Entries), resp.NextToken)
	}

	resp2, err := s.ListVolumes(context.Background(), &csi.ListVolumesRequest{
		MaxEntries:    0,
		StartingToken: resp.NextToken,
	})
	if err != nil {
		t.Fatalf("final page with MaxEntries=0: %v", err)
	}
	if len(resp2.Entries) != 1 || resp2.NextToken != "" {
		t.Fatalf("final page entries=%d nextToken=%q, want 1 entry and no token",
			len(resp2.Entries), resp2.NextToken)
	}
}

// Pruning across calls: a token that lands exactly at the shrunk end
// (the volume behind the cursor was deleted) completes the listing
// gracefully - empty page, empty token.
func TestListVolumesTokenAtEndAfterPrune(t *testing.T) {
	a := makeVolume("pvc-aaa", 100*mib, nil)
	b := makeVolume("pvc-bbb", 100*mib, nil)
	fakeClient := buildFakeClient(t, a, b)
	s := newControllerServer(fakeClient)

	resp, err := s.ListVolumes(context.Background(), &csi.ListVolumesRequest{MaxEntries: 1})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if len(resp.Entries) != 1 || resp.NextToken == "" {
		t.Fatalf("first page entries=%d nextToken=%q, want 1 entry and a next token",
			len(resp.Entries), resp.NextToken)
	}

	// Remove the volume the token points at.
	if err := fakeClient.Delete(context.Background(), b); err != nil {
		t.Fatal(err)
	}

	resp2, err := s.ListVolumes(context.Background(), &csi.ListVolumesRequest{
		StartingToken: resp.NextToken,
	})
	if err != nil {
		t.Fatalf("token at end after prune: %v", err)
	}
	if len(resp2.Entries) != 0 || resp2.NextToken != "" {
		t.Errorf("after prune entries=%d nextToken=%q, want empty list and no token",
			len(resp2.Entries), resp2.NextToken)
	}
}
