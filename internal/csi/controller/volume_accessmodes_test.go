// SPDX-License-Identifier: Apache-2.0

package controller_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	csiclient "kubusan.io/kubusan/internal/csi/common/client"
	"kubusan.io/kubusan/internal/csi/controller"
)

// v0.16.0 review (Medium, reproduced): CreateVolume accepted a
// Filesystem volume capability with any MULTI_NODE_* access mode; the
// Volume CR was created and NodeStageVolume - which rejects multi-node
// mount capabilities - then failed every kubelet retry forever.  The
// combination is refused at creation now; ValidateVolumeCapabilities
// mirrors the rejection, and Block multi-node stays exactly as it was
// (the supported RWX data path).

func newFakeClient(t *testing.T) client.WithWatch {
	t.Helper()
	return crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithStatusSubresource(&v1alpha1.Volume{}, &v1alpha1.Snapshot{}).
		Build()
}

func serverWithFake(fake client.WithWatch) *controller.ControllerServer {
	return controller.NewControllerServer(&csiclient.CsiK8sClient{Client: fake})
}

func caps(mode csi.VolumeCapability_AccessMode_Mode, block bool) []*csi.VolumeCapability {
	c := &csi.VolumeCapability{
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: mode},
	}
	if block {
		c.AccessType = &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}}
	} else {
		c.AccessType = &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}
	}
	return []*csi.VolumeCapability{c}
}

func TestCreateVolumeRejectsFilesystemMultiNode(t *testing.T) {
	multiNode := []csi.VolumeCapability_AccessMode_Mode{
		csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
		csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER,
		csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
	}
	for _, mode := range multiNode {
		t.Run(mode.String(), func(t *testing.T) {
			fake := newFakeClient(t)
			s := serverWithFake(fake)

			req := createReq("pvc-fs-mn", 100*mib)
			req.VolumeCapabilities = caps(mode, false)
			_, err := s.CreateVolume(context.Background(), req)
			requireCode(t, err, codes.InvalidArgument)
			if !strings.Contains(err.Error(), "multi-node") {
				t.Errorf("err = %v, want it to explain the multi-node rejection", err)
			}

			list := &v1alpha1.VolumeList{}
			if err := fake.List(context.Background(), list); err != nil {
				t.Fatal(err)
			}
			if len(list.Items) != 0 {
				t.Errorf("no Volume CR may be created, got %d", len(list.Items))
			}
		})
	}
}

// Single-node Filesystem creates keep working: the call passes
// validation and only parks on the Available watch nobody answers in
// the fake cluster (the established success pattern of this suite), so
// a non-InvalidArgument outcome proves acceptance.
func TestCreateVolumeFilesystemSingleNodeStillAccepted(t *testing.T) {
	for _, mode := range []csi.VolumeCapability_AccessMode_Mode{
		csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER,
	} {
		t.Run(mode.String(), func(t *testing.T) {
			s := serverWithFake(newFakeClient(t))

			req := createReq("pvc-fs-sn", 100*mib)
			req.VolumeCapabilities = caps(mode, false)

			ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			defer cancel()
			_, err := s.CreateVolume(ctx, req)
			if status.Code(err) == codes.InvalidArgument {
				t.Fatalf("single-node Filesystem creation must pass validation, got %v", err)
			}
		})
	}
}

// Block + multi-node is EXACTLY as before: validation accepts it and
// the call proceeds to the (never-answered in the fake) Available
// watch.  The cross-node guard in NodeStageVolume protects single-node
// semantics; multi-node Block is the supported RWX data path.
func TestCreateVolumeBlockMultiNodeUnaffected(t *testing.T) {
	for _, mode := range []csi.VolumeCapability_AccessMode_Mode{
		csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
		csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER,
		csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
	} {
		t.Run(mode.String(), func(t *testing.T) {
			s := serverWithFake(newFakeClient(t))

			req := createReq("pvc-blk-mn", 100*mib)
			req.VolumeCapabilities = caps(mode, true)

			ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			defer cancel()
			_, err := s.CreateVolume(ctx, req)
			if status.Code(err) == codes.InvalidArgument {
				t.Fatalf("Block multi-node must not be rejected by the Filesystem guard, got %v", err)
			}
		})
	}
}

// ValidateVolumeCapabilities mirrors the creation-time rejection: even
// for a legacy Filesystem CR that still carries multi-node modes
// (provisioned before this fix), a multi-node mount capability must not
// be Confirmed - confirming it would only send the consumer into the
// NodeStageVolume dead-end.
func TestValidateVolumeCapabilitiesFilesystemMultiNodeRejected(t *testing.T) {
	legacy := makeVolume("pvc-fs-legacy", 100*mib, func(v *v1alpha1.Volume) {
		v.Spec.Type = v1alpha1.VolumeType{Filesystem: &v1alpha1.VolumeTypeFilesystem{}}
		v.Spec.AccessModes = []v1alpha1.VolumeAccessMode{
			v1alpha1.VolumeAccessModeSingleNodeMultiWriter,
			v1alpha1.VolumeAccessModeMultiNodeReaderOnly,
		}
	})
	s := newServer(t, legacy)
	ctx := context.Background()

	resp, err := s.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{
		VolumeId:           "pvc-fs-legacy",
		VolumeCapabilities: caps(csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY, false),
		Parameters:         map[string]string{"lvmVolumeGroup": vg},
	})
	if err != nil {
		t.Fatalf("incompatible capabilities must be reported in the response, got %v", err)
	}
	if resp.Confirmed != nil || !strings.Contains(resp.Message, "multi-node") {
		t.Errorf("expected the multi-node rejection message, got confirmed=%v msg=%q", resp.Confirmed, resp.Message)
	}

	// The same volume's single-node modes stay confirmed.
	resp, err = s.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{
		VolumeId:           "pvc-fs-legacy",
		VolumeCapabilities: caps(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER, false),
		Parameters:         map[string]string{"lvmVolumeGroup": vg},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Confirmed == nil {
		t.Errorf("single-node mount must stay confirmed, got %q", resp.Message)
	}
}

// A multi-node Block volume keeps its modes confirmed - the guard
// fires on the Filesystem type only.
func TestValidateVolumeCapabilitiesBlockMultiNodeConfirmed(t *testing.T) {
	block := makeVolume("pvc-blk-mn", 100*mib, func(v *v1alpha1.Volume) {
		v.Spec.AccessModes = []v1alpha1.VolumeAccessMode{
			v1alpha1.VolumeAccessModeMultiNodeMultiWriter,
		}
	})
	s := newServer(t, block)

	resp, err := s.ValidateVolumeCapabilities(context.Background(), &csi.ValidateVolumeCapabilitiesRequest{
		VolumeId:           "pvc-blk-mn",
		VolumeCapabilities: caps(csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER, true),
		Parameters:         map[string]string{"lvmVolumeGroup": vg},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Confirmed == nil {
		t.Errorf("Block RWX must stay confirmed, got %q", resp.Message)
	}
}

// A successfully validated single-node Filesystem creation carries
// exactly the single-node modes it asked for.
func TestCreatedFilesystemVolumeCarriesSingleNodeModes(t *testing.T) {
	fake := newFakeClient(t)
	s := serverWithFake(fake)

	req := createReq("pvc-fs-modes", 100*mib)
	req.VolumeCapabilities = caps(csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER, false)

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	_, _ = s.CreateVolume(ctx, req) // parks on the fake Available watch

	list := &v1alpha1.VolumeList{}
	if err := fake.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("expected the created CR, got %d items", len(list.Items))
	}
	for _, mode := range list.Items[0].Spec.AccessModes {
		switch mode {
		case v1alpha1.VolumeAccessModeMultiNodeReaderOnly,
			v1alpha1.VolumeAccessModeMultiNodeSingleWriter,
			v1alpha1.VolumeAccessModeMultiNodeMultiWriter:
			t.Errorf("created Filesystem volume carries multi-node mode %q", mode)
		}
	}
	if !slices.Contains(list.Items[0].Spec.AccessModes, v1alpha1.VolumeAccessModeSingleNodeMultiWriter) {
		t.Errorf("AccessModes = %v, want the requested single-node mode", list.Items[0].Spec.AccessModes)
	}
}
