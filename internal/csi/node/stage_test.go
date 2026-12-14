// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/mount-utils"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	csiclient "kubusan.io/kubusan/internal/csi/common/client"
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
			Path:      "/dev/mapper/kubusan-upper-" + name,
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
		// Tests place their fake staging and publish paths under
		// t.TempDir(), not under a kubelet root, so the confinement of
		// finding KSA-13 is opened up here; path_confine_test.go covers
		// it against a real root (and "/" is the widest root there is:
		// absolute paths and ".." elements are still rejected).
		kubeletRoot: "/",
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

// NodeStageVolume must not let a second node stage a volume
// whose access modes are single-node. attachRequired=false keeps the
// attach-detach controller out of the loop and the scheduler does not
// enforce RWO, so the live lab saw two ext4 rw globalmounts of one
// RWO PVC (the second node's mount-fsck "corrected errors" under the
// first node's open files).

func TestNodeStageVolumeRejectsForeignSingleNodeOwner(t *testing.T) {
	const remote = "other-node-2"

	// stagedElsewhere puts the volume in the state a second node
	// would find it in: the remote node is already in the attach
	// spec; Status already reports the local node so that the
	// "proceed" cases pass the attach watch without a reconciler.
	stagedElsewhere := func(mut func(*v1alpha1.Volume)) *v1alpha1.Volume {
		return newVolume(t, "pvc-rwo", func(v *v1alpha1.Volume) {
			v.Spec.AccessModes = []v1alpha1.VolumeAccessMode{v1alpha1.VolumeAccessModeSingleNodeSingleWriter}
			v.Spec.AttachToNodes = []string{remote}
			v.Status.AttachedToNodes = []string{remote, stageNode}
			if mut != nil {
				mut(v)
			}
		})
	}

	stageReq := func(t *testing.T) *csi.NodeStageVolumeRequest {
		return &csi.NodeStageVolumeRequest{
			VolumeId:          "pvc-rwo",
			StagingTargetPath: filepath.Join(t.TempDir(), "stage"),
			VolumeCapability:  blockCapability(), // SINGLE_NODE_WRITER
		}
	}

	t.Run("foreign node + single-node modes -> FailedPrecondition", func(t *testing.T) {
		s := newTestNodeServer(t, stagedElsewhere(nil))
		_, err := s.NodeStageVolume(context.Background(), stageReq(t))
		if err == nil || status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("expected FailedPrecondition, got %v", err)
		}
		// The error must name the volume, the foreign node, and the
		// force-takeover annotation, so the operator gets the runbook
		// pointer right from the pod events.
		for _, want := range []string{"pvc-rwo", remote, config.ForceActivateAnnotation} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not mention %q", err, want)
			}
		}
		// The spec must NOT have been touched.
		stored := &v1alpha1.Volume{}
		if err := s.client.Get(context.Background(), client.ObjectKey{Name: "pvc-rwo", Namespace: config.Namespace}, stored); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(stored.Spec.AttachToNodes, stageNode) {
			t.Errorf("Spec.AttachToNodes = %v, want the local node not appended", stored.Spec.AttachToNodes)
		}
	})

	t.Run("foreign node + RWX -> proceeds", func(t *testing.T) {
		s := newTestNodeServer(t, stagedElsewhere(func(v *v1alpha1.Volume) {
			v.Spec.AccessModes = []v1alpha1.VolumeAccessMode{v1alpha1.VolumeAccessModeMultiNodeMultiWriter}
		}))
		if _, err := s.NodeStageVolume(context.Background(), stageReq(t)); err != nil {
			t.Fatalf("RWX staging must not be blocked: %v", err)
		}
	})

	t.Run("mixed modes containing a multi-node mode -> proceeds", func(t *testing.T) {
		s := newTestNodeServer(t, stagedElsewhere(func(v *v1alpha1.Volume) {
			v.Spec.AccessModes = []v1alpha1.VolumeAccessMode{
				v1alpha1.VolumeAccessModeSingleNodeSingleWriter,
				v1alpha1.VolumeAccessModeMultiNodeSingleWriter,
			}
		}))
		if _, err := s.NodeStageVolume(context.Background(), stageReq(t)); err != nil {
			t.Fatalf("volume admitting multi-node modes must not be blocked: %v", err)
		}
	})

	t.Run("active force takeover exempts the takeover node", func(t *testing.T) {
		s := newTestNodeServer(t, stagedElsewhere(func(v *v1alpha1.Volume) {
			v.Annotations = map[string]string{config.ForceActivateAnnotation: stageNode}
		}))
		if _, err := s.NodeStageVolume(context.Background(), stageReq(t)); err != nil {
			t.Fatalf("force-takeover target must not be blocked: %v", err)
		}
	})

	// One-shot semantics (issue #65 refinement): completing a takeover
	// CONSUMES the annotation (the node controller removes it), so a
	// consumed command no longer exempts - the state of this volume is
	// exactly "annotation absent" and staging is blocked until the
	// stale foreign entry is reclaimed or the operator re-arms.
	t.Run("consumed takeover (annotation gone) does not exempt", func(t *testing.T) {
		s := newTestNodeServer(t, stagedElsewhere(nil))
		_, err := s.NodeStageVolume(context.Background(), stageReq(t))
		if err == nil || status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("expected FailedPrecondition without an armed annotation, got %v", err)
		}
	})

	t.Run("takeover annotation aimed at a third node is inert", func(t *testing.T) {
		s := newTestNodeServer(t, stagedElsewhere(func(v *v1alpha1.Volume) {
			v.Annotations = map[string]string{config.ForceActivateAnnotation: "third-node"}
		}))
		_, err := s.NodeStageVolume(context.Background(), stageReq(t))
		if err == nil || status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("expected FailedPrecondition, got %v", err)
		}
	})

	t.Run("re-stage on the node already holding it -> idempotent", func(t *testing.T) {
		volume := newVolume(t, "pvc-rwo", func(v *v1alpha1.Volume) {
			v.Spec.AccessModes = []v1alpha1.VolumeAccessMode{v1alpha1.VolumeAccessModeSingleNodeSingleWriter}
			v.Spec.AttachToNodes = []string{stageNode}
			v.Status.AttachedToNodes = []string{stageNode}
		})
		s := newTestNodeServer(t, volume)
		if _, err := s.NodeStageVolume(context.Background(), stageReq(t)); err != nil {
			t.Fatalf("same-node re-stage must stay idempotent: %v", err)
		}
	})
}

// The force-activate annotation must be ONE-SHOT on the
// linear/volume node path too, not just on the thin-pool path.  Before
// the fix NodeStageVolume exempted the named node forever: a takeover
// completed, the annotation survived (only the ThinPoolLv reconciler
// consumed it, and linear volumes have none), and the RWO guard stayed
// disabled for every future conflict on that volume - while the stage
// error message itself instructs the operator to set it.
func TestNodeStageVolumeForceTakeoverConsumedOnVolumePath(t *testing.T) {
	const remote = "dead-node-b"

	linearRWO := func(mut func(*v1alpha1.Volume)) *v1alpha1.Volume {
		return newVolume(t, "pvc-linear-rwo", func(v *v1alpha1.Volume) {
			v.Spec.Mode = v1alpha1.VolumeModeLinear
			v.Spec.AccessModes = []v1alpha1.VolumeAccessMode{v1alpha1.VolumeAccessModeSingleNodeSingleWriter}
			v.Spec.AttachToNodes = []string{remote}
			v.Status.AttachedToNodes = []string{remote, stageNode}
			if mut != nil {
				mut(v)
			}
		})
	}
	req := func(t *testing.T) *csi.NodeStageVolumeRequest {
		return &csi.NodeStageVolumeRequest{
			VolumeId:          "pvc-linear-rwo",
			StagingTargetPath: filepath.Join(t.TempDir(), "stage"),
			VolumeCapability:  blockCapability(),
		}
	}
	stored := func(t *testing.T, s *NodeServer) *v1alpha1.Volume {
		v := &v1alpha1.Volume{}
		if err := s.client.Get(context.Background(), client.ObjectKey{Name: "pvc-linear-rwo", Namespace: config.Namespace}, v); err != nil {
			t.Fatal(err)
		}
		return v
	}

	// Stage 1: takeover onto stageNode with the annotation armed. The
	// stage must succeed AND consume the annotation exactly like the
	// thin-pool reconciler does.
	s := newTestNodeServer(t, linearRWO(func(v *v1alpha1.Volume) {
		v.Annotations = map[string]string{config.ForceActivateAnnotation: stageNode}
	}))
	if _, err := s.NodeStageVolume(context.Background(), req(t)); err != nil {
		t.Fatalf("armed takeover must stage: %v", err)
	}
	if got := stored(t, s).GetAnnotations()[config.ForceActivateAnnotation]; got != "" {
		t.Errorf("completed takeover left the annotation %q behind: on the linear path nothing consumes it, so the RWO guard stays disabled forever", got)
	}

	// Stage 2: the takeover result stands (only stageNode holds the
	// volume): staging stays idempotent even with the annotation gone.
	takeoverStand := linearRWO(nil)
	takeoverStand.Spec.AttachToNodes = []string{stageNode}
	s2 := newTestNodeServer(t, takeoverStand)
	if _, err := s2.NodeStageVolume(context.Background(), req(t)); err != nil {
		t.Fatalf("re-stage on the established owner must stay idempotent: %v", err)
	}

	// Stage 3: a new conflict while remote holds again (the consumed
	// command must NOT exempt anybody): rejected.
	reconflict := linearRWO(func(v *v1alpha1.Volume) {
		v.Status.AttachedToNodes = []string{remote}
	})
	s3 := newTestNodeServer(t, reconflict)
	_, err := s3.NodeStageVolume(context.Background(), req(t))
	if err == nil || status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a stale (consumed) takeover must not exempt a fresh conflict, got %v", err)
	}
}
