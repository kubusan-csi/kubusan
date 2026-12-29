// SPDX-License-Identifier: Apache-2.0

package controller_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	csiclient "kubusan.io/kubusan/internal/csi/common/client"
	"kubusan.io/kubusan/internal/csi/common/validate"
	"kubusan.io/kubusan/internal/csi/controller"
)

const (
	mib = int64(1024 * 1024)
	vg  = "vg0"
)

func newServer(t *testing.T, objects ...client.Object) *controller.ControllerServer {
	t.Helper()
	fake := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(objects...).
		WithStatusSubresource(&v1alpha1.Volume{}, &v1alpha1.Snapshot{}).
		Build()
	return controller.NewControllerServer(&csiclient.CsiK8sClient{Client: fake})
}

func blockCaps() []*csi.VolumeCapability {
	return []*csi.VolumeCapability{{
		AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
	}}
}

func createReq(name string, requiredBytes int64) *csi.CreateVolumeRequest {
	return &csi.CreateVolumeRequest{
		Name:               name,
		VolumeCapabilities: blockCaps(),
		CapacityRange:      &csi.CapacityRange{RequiredBytes: requiredBytes},
		Parameters:         map[string]string{"lvmVolumeGroup": vg},
	}
}

func makeVolume(name string, sizeBytes int64, mutate func(*v1alpha1.Volume)) *v1alpha1.Volume {
	v := &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec: v1alpha1.VolumeSpec{
			VgName:     vg,
			Mode:       v1alpha1.VolumeModeThin,
			WipePolicy: v1alpha1.VolumeWipePolicyFull,
			Type:       v1alpha1.VolumeType{Block: &v1alpha1.VolumeTypeBlock{}},
			Contents:   v1alpha1.VolumeContents{ContentsType: v1alpha1.VolumeContentsTypeEmpty},
			// legacy CSI SINGLE_NODE_WRITER maps to SNMW
			AccessModes: []v1alpha1.VolumeAccessMode{v1alpha1.VolumeAccessModeSingleNodeMultiWriter},
			SizeBytes:   sizeBytes,
		},
		Status: v1alpha1.VolumeStatus{SizeBytes: sizeBytes},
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

func requireCode(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %v, got nil", want)
	}
	if got := status.Code(err); got != want {
		t.Fatalf("error code = %v (%v), want %v", got, err, want)
	}
}

func TestCreateVolumeValidation(t *testing.T) {
	s := newServer(t)
	ctx := context.Background()

	tests := []struct {
		name string
		mut  func(*csi.CreateVolumeRequest)
		want codes.Code
	}{
		{"unknown parameter", func(r *csi.CreateVolumeRequest) {
			r.Parameters["bogus"] = "1"
		}, codes.InvalidArgument},
		{"missing volume group", func(r *csi.CreateVolumeRequest) {
			delete(r.Parameters, "lvmVolumeGroup")
		}, codes.InvalidArgument},
		{"empty name", func(r *csi.CreateVolumeRequest) {
			r.Name = ""
		}, codes.InvalidArgument},
		{"invalid mode", func(r *csi.CreateVolumeRequest) {
			r.Parameters["mode"] = "Striped"
		}, codes.InvalidArgument},
		{"invalid wipe policy", func(r *csi.CreateVolumeRequest) {
			r.Parameters["wipePolicy"] = "None"
		}, codes.InvalidArgument},
		{"no capabilities", func(r *csi.CreateVolumeRequest) {
			r.VolumeCapabilities = nil
		}, codes.InvalidArgument},
		{"mixed block and mount", func(r *csi.CreateVolumeRequest) {
			r.VolumeCapabilities = append(r.VolumeCapabilities, &csi.VolumeCapability{
				AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
				AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
			})
		}, codes.InvalidArgument},
		{"zero capacity", func(r *csi.CreateVolumeRequest) {
			r.CapacityRange = &csi.CapacityRange{}
		}, codes.InvalidArgument},
		{"negative capacity", func(r *csi.CreateVolumeRequest) {
			r.CapacityRange = &csi.CapacityRange{RequiredBytes: -1}
		}, codes.InvalidArgument},
		{"mutable parameters", func(r *csi.CreateVolumeRequest) {
			r.MutableParameters = map[string]string{"x": "y"}
		}, codes.InvalidArgument},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := createReq("pvc-test", 100*mib)
			tc.mut(req)
			_, err := s.CreateVolume(ctx, req)
			requireCode(t, err, tc.want)
		})
	}
}

func TestCreateVolumeNewVolumeWritesCorrectSpec(t *testing.T) {
	fakeClient := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithStatusSubresource(&v1alpha1.Volume{}, &v1alpha1.Snapshot{}).
		Build()
	s := controller.NewControllerServer(&csiclient.CsiK8sClient{Client: fakeClient})

	// Nobody reconciles the fake cluster, so the Available condition never
	// arrives: the call must fail via the watch context, but only after the
	// CR was created with the intended spec.
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()

	req := createReq("my-volume", 100*mib)
	_, err := s.CreateVolume(ctx, req)
	if err == nil {
		t.Fatal("expected watch timeout error, got success")
	}

	volume := &v1alpha1.Volume{}
	hashedName := validate.SafeName("my-volume", "pvc")
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: hashedName, Namespace: config.Namespace}, volume); err != nil {
		t.Fatalf("Volume CR not found under safe name %q: %v", hashedName, err)
	}
	if volume.Spec.VgName != vg || volume.Spec.SizeBytes != 100*mib {
		t.Errorf("unexpected spec: vg=%q size=%d", volume.Spec.VgName, volume.Spec.SizeBytes)
	}
	if volume.Spec.Mode != v1alpha1.VolumeModeThin {
		t.Errorf("Mode = %q, want default Thin", volume.Spec.Mode)
	}
	if volume.Spec.WipePolicy != v1alpha1.VolumeWipePolicyFull {
		t.Errorf("WipePolicy = %q, want default Full", volume.Spec.WipePolicy)
	}
	if len(volume.Finalizers) == 0 {
		t.Error("finalizer missing on created Volume")
	}
}

// Linear provisioning is un-gated (issue #304): its LV lifecycle runs
// on the nodes through LinearLv request CRs, so CreateVolume must
// accept mode=Linear instead of answering FailedPrecondition, and the
// created Volume CR must carry the mode.
func TestCreateVolumeLinearAccepted(t *testing.T) {
	fakeClient := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithStatusSubresource(&v1alpha1.Volume{}, &v1alpha1.Snapshot{}).
		Build()
	s := controller.NewControllerServer(&csiclient.CsiK8sClient{Client: fakeClient})

	// As in TestCreateVolumeNewVolumeWritesCorrectSpec nobody
	// reconciles the fake cluster: the call ends in the watch timeout
	// after the CR was created.  The point is that the request gets
	// past validation - no FailedPrecondition gate - and records
	// mode=Linear on the spec.
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()

	req := createReq("my-linear-volume", 100*mib)
	req.Parameters["mode"] = "Linear"
	_, err := s.CreateVolume(ctx, req)
	if err == nil {
		t.Fatal("expected watch timeout error, got success")
	}
	if code := status.Code(err); code == codes.FailedPrecondition {
		t.Fatalf("Linear create is still gated: %v", err)
	}

	volume := &v1alpha1.Volume{}
	hashedName := validate.SafeName("my-linear-volume", "pvc")
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: hashedName, Namespace: config.Namespace}, volume); err != nil {
		t.Fatalf("Volume CR not found under safe name %q: %v", hashedName, err)
	}
	if volume.Spec.Mode != v1alpha1.VolumeModeLinear {
		t.Errorf("Mode = %q, want Linear", volume.Spec.Mode)
	}
}

// A name that SafeName passes through unchanged (kubernetes sidecars
// produce such names: "pvc-<pv-uuid>").
const safeName = "pvc-0b0b0b0b-1111-2222-3333-444444444444"

// The claimRef annotation is what lets the cluster controller recognise an
// abandoned provisioning (issue #39): CreateVolume must record the claiming
// PVC whenever external-provisioner sends its extra-create-metadata, and
// nothing at all when the metadata is missing — a CR without the annotation
// is never reclaimed.  The issue #568 (DATA-01) birth stamp of the
// binding-intent chain rides on exactly that create: it is only meaningful
// together with the claim identity.
func TestCreateVolumeRecordsClaimRef(t *testing.T) {
	tests := []struct {
		name   string
		params map[string]string
		want   string
	}{
		{
			"provisioner metadata records ns/name",
			map[string]string{
				"csi.storage.k8s.io/pvc/namespace": "default",
				"csi.storage.k8s.io/pvc/name":      "smoke-thin",
			},
			"default/smoke-thin",
		},
		{
			"half metadata records nothing",
			map[string]string{"csi.storage.k8s.io/pvc/name": "smoke-thin"},
			"",
		},
		{
			"no metadata records nothing",
			nil,
			"",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fakeClient := crfake.NewClientBuilder().
				WithScheme(config.Scheme).
				WithStatusSubresource(&v1alpha1.Volume{}, &v1alpha1.Snapshot{}).
				Build()
			s := controller.NewControllerServer(&csiclient.CsiK8sClient{Client: fakeClient})

			req := createReq(safeName, 100*mib)
			for k, v := range tc.params {
				req.Parameters[k] = v
			}

			// Nobody reconciles the fake cluster, so the Available condition
			// never arrives: the call returns via the watch timeout, but only
			// after the CR was created.
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			if _, err := s.CreateVolume(ctx, req); err == nil {
				t.Fatal("expected watch timeout error, got success")
			}

			volume := &v1alpha1.Volume{}
			if err := fakeClient.Get(context.Background(),
				client.ObjectKey{Name: safeName, Namespace: config.Namespace}, volume); err != nil {
				t.Fatalf("Volume CR not found: %v", err)
			}
			if got := volume.Annotations[config.ClaimRefAnnotation]; got != tc.want {
				t.Errorf("annotation %s = %q, want %q (annotations: %v)",
					config.ClaimRefAnnotation, got, tc.want, volume.Annotations)
			}
			// Issue #568 (DATA-01): the same atomic create carries the
			// birth stamp of the binding-intent chain - no PV exists
			// yet when CreateVolume writes the CR - and only that
			// claim-bearing create records it.
			intent := volume.Annotations[config.PvObservationAnnotation]
			raw, stamped := strings.CutPrefix(intent, config.PvObservationBirthPrefix)
			switch {
			case tc.want == "":
				if intent != "" {
					t.Errorf("annotation %s = %q on a CR without claim identity, want absent",
						config.PvObservationAnnotation, intent)
				}
			case !stamped:
				t.Errorf("annotation %s = %q, want a %q birth stamp",
					config.PvObservationAnnotation, intent, config.PvObservationBirthPrefix)
			default:
				if _, err := time.Parse(time.RFC3339, raw); err != nil {
					t.Errorf("birth stamp %q does not carry an RFC3339 time: %v", intent, err)
				}
			}
		})
	}
}

func TestCreateVolumeIdempotent(t *testing.T) {
	existing := makeVolume(safeName, 100*mib, nil)
	s := newServer(t, existing)

	resp, err := s.CreateVolume(context.Background(), createReq(safeName, 100*mib))
	if err != nil {
		t.Fatalf("idempotent re-create failed: %v", err)
	}
	if resp.Volume.VolumeId != safeName {
		t.Errorf("VolumeId = %q, want %q", resp.Volume.VolumeId, safeName)
	}
	if resp.Volume.CapacityBytes != 100*mib {
		t.Errorf("CapacityBytes = %d, want %d", resp.Volume.CapacityBytes, 100*mib)
	}
}

func TestCreateVolumeConflictingReuse(t *testing.T) {
	existing := makeVolume(safeName, 200*mib, nil)
	s := newServer(t, existing)

	// Same name but a bigger size than the existing volume is a conflict.
	_, err := s.CreateVolume(context.Background(), createReq(safeName, 300*mib))
	requireCode(t, err, codes.AlreadyExists)
}

func TestCreateVolumeSmallerReuseReportsObservedSize(t *testing.T) {
	// Issue #311 (KSA-08): a smaller request for an existing (bigger)
	// volume is idempotent and succeeds, but the response must carry the
	// observed Status.SizeBytes, never the rounded request - the
	// provisioner must not be told the volume is smaller than it is.
	existing := makeVolume(safeName, 200*mib, nil)
	s := newServer(t, existing)

	resp, err := s.CreateVolume(context.Background(), createReq(safeName, 100*mib))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.Volume.CapacityBytes != 200*mib {
		t.Errorf("CapacityBytes = %d, want the observed 200 MiB", resp.Volume.CapacityBytes)
	}
}

func TestDeleteVolume(t *testing.T) {
	t.Run("unknown id is success", func(t *testing.T) {
		s := newServer(t)
		if _, err := s.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: "pvc-gone"}); err != nil {
			t.Errorf("DeleteVolume(missing) = %v, want idempotent success", err)
		}
	})

	t.Run("invalid id", func(t *testing.T) {
		s := newServer(t)
		_, err := s.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: "BAD ID"})
		requireCode(t, err, codes.InvalidArgument)
	})

	t.Run("secrets rejected", func(t *testing.T) {
		s := newServer(t)
		_, err := s.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{
			VolumeId: "pvc-x",
			Secrets:  map[string]string{"s": "x"},
		})
		requireCode(t, err, codes.InvalidArgument)
	})

	t.Run("staged volume rejected retryably", func(t *testing.T) {
		staged := makeVolume("pvc-staged", 100*mib, func(v *v1alpha1.Volume) {
			v.Spec.AttachToNodes = []string{"node-a"}
		})
		s := newServer(t, staged)
		_, err := s.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: "pvc-staged"})
		// Aborted is the retryable code: external-provisioner must keep
		// calling DeleteVolume while the stale-attach sweep resolves the
		// missing unstage (issue #666 - FailedPrecondition was treated as
		// final and orphaned the Volume behind a Released PV).
		requireCode(t, err, codes.Aborted)
	})

	t.Run("unstaged volume deleted", func(t *testing.T) {
		// No finalizer: on a real cluster the finalizer keeps the object
		// until cleanup finishes; the fake has no controller to remove it.
		volume := makeVolume("pvc-gone", 100*mib, nil)
		volume.Finalizers = nil
		fakeClient := crfake.NewClientBuilder().
			WithScheme(config.Scheme).
			WithObjects(volume).
			WithStatusSubresource(&v1alpha1.Volume{}, &v1alpha1.Snapshot{}).
			Build()
		s := controller.NewControllerServer(&csiclient.CsiK8sClient{Client: fakeClient})

		if _, err := s.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: "pvc-gone"}); err != nil {
			t.Fatalf("DeleteVolume: %v", err)
		}
		err := fakeClient.Get(context.Background(), client.ObjectKey{Name: "pvc-gone", Namespace: config.Namespace}, &v1alpha1.Volume{})
		if err == nil {
			t.Error("Volume still exists after DeleteVolume")
		}
	})
}

// --- ControllerExpandVolume tests.  The filesystem case used to be a
// --- characterization test of the Unimplemented gate; it now covers the
// --- Phase 3 expansion path (node expansion is delegated to
// --- NodeServer.NodeExpandVolume).

func expandReq(id string, bytes int64) *csi.ControllerExpandVolumeRequest {
	return &csi.ControllerExpandVolumeRequest{
		VolumeId:      id,
		CapacityRange: &csi.CapacityRange{RequiredBytes: bytes},
	}
}

func TestControllerExpandVolume(t *testing.T) {
	t.Run("unknown volume", func(t *testing.T) {
		s := newServer(t)
		_, err := s.ControllerExpandVolume(context.Background(), expandReq("pvc-nope", 100*mib))
		requireCode(t, err, codes.NotFound)
	})

	t.Run("filesystem volumes grow and require node expansion", func(t *testing.T) {
		// Status already at the requested size, so this exercises the
		// response contract without a reconciler; the fs case and the
		// block case share the exact same growth machinery.
		fsVol := makeVolume("pvc-fs", 200*mib, func(v *v1alpha1.Volume) {
			v.Spec.Type = v1alpha1.VolumeType{Filesystem: &v1alpha1.VolumeTypeFilesystem{FsType: "ext4"}}
		})
		s := newServer(t, fsVol)
		resp, err := s.ControllerExpandVolume(context.Background(), expandReq("pvc-fs", 200*mib))
		if err != nil {
			t.Fatalf("filesystem expansion should succeed, got %v", err)
		}
		if resp.CapacityBytes != 200*mib {
			t.Errorf("CapacityBytes = %d, want 200 MiB", resp.CapacityBytes)
		}
		if !resp.NodeExpansionRequired {
			t.Error("NodeExpansionRequired = false, want true for filesystem volumes")
		}
	})

	t.Run("attached linear volume needs offline expansion", func(t *testing.T) {
		linVol := makeVolume("pvc-lin", 100*mib, func(v *v1alpha1.Volume) {
			v.Spec.Mode = v1alpha1.VolumeModeLinear
			v.Spec.AttachToNodes = []string{"node-a"}
		})
		s := newServer(t, linVol)
		_, err := s.ControllerExpandVolume(context.Background(), expandReq("pvc-lin", 200*mib))
		requireCode(t, err, codes.FailedPrecondition)
	})

	t.Run("shrink request succeeds as no-op", func(t *testing.T) {
		vol := makeVolume("pvc-big", 400*mib, nil)
		s := newServer(t, vol)
		resp, err := s.ControllerExpandVolume(context.Background(), expandReq("pvc-big", 200*mib))
		if err != nil {
			t.Fatalf("shrink should be a successful no-op, got %v", err)
		}
		if resp.CapacityBytes != 400*mib {
			t.Errorf("CapacityBytes = %d, want unchanged 400 MiB", resp.CapacityBytes)
		}
		if resp.NodeExpansionRequired {
			t.Error("NodeExpansionRequired = true, want false for block volumes")
		}
	})

	t.Run("growth waits for status and succeeds when already satisfied", func(t *testing.T) {
		// Status already at the requested size: the watch condition is met
		// on first check, so this completes without a reconciler.
		grown := makeVolume("pvc-grow", 300*mib, nil)
		s := newServer(t, grown)
		resp, err := s.ControllerExpandVolume(context.Background(), expandReq("pvc-grow", 300*mib))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.CapacityBytes != 300*mib {
			t.Errorf("CapacityBytes = %d, want 300 MiB", resp.CapacityBytes)
		}
	})
}
