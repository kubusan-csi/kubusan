// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/mount-utils"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"gitlab.com/kubesan/kubesan/api/v1alpha1"
	"gitlab.com/kubesan/kubesan/internal/common/config"
	csiclient "gitlab.com/kubesan/kubesan/internal/csi/common/client"
)

// Node staging tests use a fake Kubernetes client and a fake mounter.
// The filesystem happy path (blkid/mkfs orchestration inside
// mount-utils) is exercised by the integration suites instead; these
// tests pin down the request handling, attach/detach bookkeeping, and
// the block-mode symlink contract.

const (
	stageNode = "stage-node-1"
	absentVol = "pvc-x"
)

func newVolume(t *testing.T, name string, mutate func(*v1alpha1.Volume)) *v1alpha1.Volume {
	t.Helper()
	v := &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec: v1alpha1.VolumeSpec{
			VgName:      "vg0",
			Mode:        v1alpha1.VolumeModeThin,
			WipePolicy:  v1alpha1.VolumeWipePolicyFull,
			Type:        v1alpha1.VolumeType{Block: &v1alpha1.VolumeTypeBlock{}},
			Contents:    v1alpha1.VolumeContents{ContentsType: v1alpha1.VolumeContentsTypeEmpty},
			AccessModes: []v1alpha1.VolumeAccessMode{v1alpha1.VolumeAccessModeSingleNodeMultiWriter},
			SizeBytes:   4 * 1024 * 1024,
		},
		Status: v1alpha1.VolumeStatus{
			SizeBytes: 4 * 1024 * 1024,
			Path:      "/dev/mapper/kubesan-upper-" + name,
		},
	}
	meta.SetStatusCondition(&v.Status.Conditions, metav1.Condition{
		Type:   v1alpha1.VolumeConditionAvailable,
		Status: metav1.ConditionTrue,
		Reason: "Test",
	})
	if mutate != nil {
		mutate(v)
	}
	return v
}

func newTestNodeServer(t *testing.T, objects ...client.Object) *NodeServer {
	t.Helper()
	oldNode := config.LocalNodeName
	config.LocalNodeName = stageNode
	t.Cleanup(func() { config.LocalNodeName = oldNode })

	fake := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(objects...).
		WithStatusSubresource(&v1alpha1.Volume{}).
		Build()
	return &NodeServer{
		client:  &csiclient.CsiK8sClient{Client: fake},
		mounter: mount.NewFakeMounter(nil),
		exec:    nil, // not needed for block staging / unmount tests
	}
}

func blockCapability() *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
	}
}

func TestNodeStageVolumeValidation(t *testing.T) {
	s := newTestNodeServer(t)
	ctx := context.Background()
	newReq := func() *csi.NodeStageVolumeRequest {
		return &csi.NodeStageVolumeRequest{
			VolumeId:          "BAD ID",
			StagingTargetPath: "/tmp/does-not-matter",
			VolumeCapability:  blockCapability(),
		}
	}

	tests := []struct {
		name string
		mut  func(*csi.NodeStageVolumeRequest)
		want codes.Code
	}{
		{"invalid volume id", func(*csi.NodeStageVolumeRequest) {}, codes.InvalidArgument},
		{"publish context rejected", func(r *csi.NodeStageVolumeRequest) {
			r.VolumeId = absentVol
			r.PublishContext = map[string]string{"x": "y"}
		}, codes.InvalidArgument},
		{"missing staging path", func(r *csi.NodeStageVolumeRequest) {
			r.VolumeId = absentVol
			r.StagingTargetPath = ""
		}, codes.InvalidArgument},
		{"multi-node mount capability rejected", func(r *csi.NodeStageVolumeRequest) {
			r.VolumeId = absentVol
			r.VolumeCapability = &csi.VolumeCapability{
				AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
				AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
			}
		}, codes.InvalidArgument},
		{"unknown volume", func(r *csi.NodeStageVolumeRequest) {
			r.VolumeId = "pvc-missing"
		}, codes.NotFound},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := newReq()
			tc.mut(req)
			_, err := s.NodeStageVolume(ctx, req)
			if err == nil {
				t.Fatalf("expected %v, got nil", tc.want)
			}
			if got := status.Code(err); got != tc.want {
				t.Fatalf("code = %v (%v), want %v", got, err, tc.want)
			}
		})
	}
}

func TestNodeStageVolumeBlockSymlink(t *testing.T) {
	volume := newVolume(t, "pvc-block", func(v *v1alpha1.Volume) {
		// Status already reports the local node so the attach watch
		// succeeds immediately (no reconciler in the fake cluster).
		v.Status.AttachedToNodes = []string{stageNode}
	})
	s := newTestNodeServer(t, volume)

	staging := filepath.Join(t.TempDir(), "stage")
	_, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
		VolumeId:          "pvc-block",
		StagingTargetPath: staging,
		VolumeCapability:  blockCapability(),
	})
	if err != nil {
		t.Fatalf("NodeStageVolume: %v", err)
	}

	got, err := os.Readlink(staging)
	if err != nil {
		t.Fatalf("staging path %q is not a symlink: %v", staging, err)
	}
	if got != volume.Status.Path {
		t.Errorf("symlink target = %q, want %q", got, volume.Status.Path)
	}

	// The spec must record the attachment request.
	stored := &v1alpha1.Volume{}
	if err := s.client.Get(context.Background(), client.ObjectKey{Name: "pvc-block", Namespace: config.Namespace}, stored); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(stored.Spec.AttachToNodes, stageNode) {
		t.Errorf("Spec.AttachToNodes = %v, want it to contain %q", stored.Spec.AttachToNodes, stageNode)
	}
}

// A block stage whose staging path cannot be cleared (here: a non-empty
// directory, so os.Remove fails with ENOTEMPTY) must surface codes.Internal.
// The equivalent failure used to escape as a raw error (status code
// Unknown); the behavior was intentionally changed for gRPC error-code
// hygiene.
func TestNodeStageVolumeBlockSymlinkFailure(t *testing.T) {
	volume := newVolume(t, "pvc-block", func(v *v1alpha1.Volume) {
		v.Status.AttachedToNodes = []string{stageNode}
	})
	s := newTestNodeServer(t, volume)

	staging := t.TempDir()
	if err := os.WriteFile(filepath.Join(staging, "in-use"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
		VolumeId:          "pvc-block",
		StagingTargetPath: staging,
		VolumeCapability:  blockCapability(),
	})
	if err == nil {
		t.Fatal("expected the staging-path failure to be surfaced")
	}
	if got := status.Code(err); got != codes.Internal {
		t.Errorf("code = %v, want Internal (wrapped filesystem failure)", got)
	}
}

func TestNodeStageVolumeDeletionInProgress(t *testing.T) {
	volume := newVolume(t, "pvc-dying", func(v *v1alpha1.Volume) {
		now := metav1.Now()
		v.DeletionTimestamp = &now
		v.Finalizers = []string{"test/keep"} // required for a stored deletionTimestamp
	})
	s := newTestNodeServer(t, volume)

	_, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
		VolumeId:          "pvc-dying",
		StagingTargetPath: filepath.Join(t.TempDir(), "stage"),
		VolumeCapability:  blockCapability(),
	})
	if err == nil || status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition, got %v", err)
	}
}

func TestNodeUnstageVolumeRemovesSymlinkAndDetaches(t *testing.T) {
	volume := newVolume(t, "pvc-block", func(v *v1alpha1.Volume) {
		v.Spec.AttachToNodes = []string{stageNode}
		// Status starts without the node: nothing reconciles the fake
		// cluster, so the detach watch condition must hold up-front.
		v.Status.AttachedToNodes = nil
	})
	s := newTestNodeServer(t, volume)

	dir := t.TempDir()
	// Point the symlink at an existing file: mount-utils stats the
	// staging path and a dangling link would already fail IsMountPoint
	// (on a real node the device path resolves).
	resolvable := filepath.Join(dir, "device")
	if err := os.WriteFile(resolvable, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	staging := filepath.Join(dir, "stage")
	if err := os.Symlink(resolvable, staging); err != nil {
		t.Fatal(err)
	}

	_, err := s.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
		VolumeId:          "pvc-block",
		StagingTargetPath: staging,
	})
	if err != nil {
		t.Fatalf("NodeUnstageVolume: %v", err)
	}

	if _, err := os.Lstat(staging); !os.IsNotExist(err) {
		t.Errorf("symlink still present after unstage (err=%v)", err)
	}

	stored := &v1alpha1.Volume{}
	if err := s.client.Get(context.Background(), client.ObjectKey{Name: "pvc-block", Namespace: config.Namespace}, stored); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(stored.Spec.AttachToNodes, stageNode) {
		t.Errorf("Spec.AttachToNodes = %v, want node removed", stored.Spec.AttachToNodes)
	}
}

func TestNodeUnstageVolumeValidation(t *testing.T) {
	t.Run("invalid id", func(t *testing.T) {
		s := newTestNodeServer(t)
		_, err := s.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
			VolumeId:          "not an id!",
			StagingTargetPath: "/tmp/x",
		})
		if err == nil || status.Code(err) != codes.InvalidArgument {
			t.Fatalf("expected InvalidArgument, got %v", err)
		}
	})

	t.Run("missing staging path", func(t *testing.T) {
		s := newTestNodeServer(t)
		_, err := s.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{VolumeId: absentVol})
		if err == nil || status.Code(err) != codes.InvalidArgument {
			t.Fatalf("expected InvalidArgument, got %v", err)
		}
	})

	// NF-12: unlike NodeStageVolume, unstaging an unknown volume must
	// succeed idempotently. kubelet retries NOT_FOUND (and several other
	// codes) forever, which wedged pod teardown indefinitely (finding
	// NF-12), and the CSI spec requires success for unknown volumes here.
	t.Run("unknown volume succeeds idempotently", func(t *testing.T) {
		s := newTestNodeServer(t)
		dir := t.TempDir()
		// Existing plain directory so the mount-point probe succeeds.
		_, err := s.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
			VolumeId:          "pvc-missing",
			StagingTargetPath: dir,
		})
		if err != nil {
			t.Fatalf("expected success for unknown volume (NF-12), got %v", err)
		}
	})

	t.Run("unknown volume succeeds with a plain existing staging path", func(t *testing.T) {
		s := newTestNodeServer(t)
		// A staging directory left behind by kubelet after the volume
		// object was deleted: teardown must complete without error.
		_, err := s.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
			VolumeId:          "pvc-missing",
			StagingTargetPath: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("expected success for unknown volume with leftover staging dir, got %v", err)
		}
	})
}
