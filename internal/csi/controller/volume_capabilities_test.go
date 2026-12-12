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

	"kubusan.io/kubusan/api/v1alpha1"
)

// Issue #314 (KSA-11): the old capability consistency check compared
// structs that contain pointers (`*volumeType != vt`), so two
// semantically identical capabilities were unequal and any
// multi-capability request - which is what a multi-access-mode PVC or
// csi-sanity sends - failed with "inconsistent volume capabilities".
// The comparison is semantic now: nil-ness of Block/Filesystem must
// match, then DeepEqual of the structures behind the pointers.

// mountCap builds one mount capability with the given fsType, mount
// flags and access mode, freshly allocated every time so capabilities
// never share pointers.
func mountCap(fstype string, flags []string, mode csi.VolumeCapability_AccessMode_Mode) *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{
			FsType:     fstype,
			MountFlags: flags,
		}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: mode},
	}
}

func blockCap(mode csi.VolumeCapability_AccessMode_Mode) *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: mode},
	}
}

// Separate but semantically identical capabilities - the same mount
// parameters in a distinct object per access mode - pass validation.
// A request that passes validation then parks on the Available watch
// nobody answers in the fake cluster (the established success pattern
// of this suite), so the recorded CR proves acceptance.
func TestCreateVolumeAcceptsIdenticalSeparateCapabilities(t *testing.T) {
	tests := map[string][]*csi.VolumeCapability{
		"two mount caps, same ext4": {
			mountCap("ext4", []string{"noatime"}, csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
			mountCap("ext4", []string{"noatime"}, csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER),
		},
		"three block caps, same block": {
			blockCap(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
			blockCap(csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER),
			blockCap(csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY),
		},
	}

	for name, caps := range tests {
		t.Run(name, func(t *testing.T) {
			fake := newFakeClient(t)
			s := serverWithFake(fake)

			req := createReq("pvc-multicap", 100*mib)
			req.VolumeCapabilities = caps

			ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			defer cancel()
			_, err := s.CreateVolume(ctx, req)
			if status.Code(err) == codes.InvalidArgument {
				t.Fatalf("identical capabilities must pass validation, got %v", err)
			}

			list := &v1alpha1.VolumeList{}
			if err := fake.List(context.Background(), list); err != nil {
				t.Fatal(err)
			}
			if len(list.Items) != 1 {
				t.Fatalf("created CRs = %d, want the one validated volume", len(list.Items))
			}
		})
	}
}

// Semantically different capabilities in one request stay rejected.
func TestCreateVolumeRejectsSemanticallyDifferentCapabilities(t *testing.T) {
	tests := []struct {
		name    string
		caps    []*csi.VolumeCapability
		message string
	}{
		{
			name: "ext4 vs xfs",
			caps: []*csi.VolumeCapability{
				mountCap("ext4", nil, csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
				mountCap("xfs", nil, csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER),
			},
			message: "inconsistent volume capabilities",
		},
		{
			name: "different mount flags",
			caps: []*csi.VolumeCapability{
				mountCap("ext4", []string{"noatime"}, csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
				mountCap("ext4", []string{"nodiratime"}, csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
			},
			message: "inconsistent volume capabilities",
		},
		{
			name: "named fsType vs unspecified",
			caps: []*csi.VolumeCapability{
				mountCap("", nil, csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
				mountCap("ext4", nil, csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
			},
			message: "inconsistent volume capabilities",
		},
		{
			name: "block vs mount",
			caps: []*csi.VolumeCapability{
				blockCap(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
				mountCap("ext4", nil, csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
			},
			message: "cannot be both block and mount",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := serverWithFake(newFakeClient(t))

			req := createReq("pvc-diffcaps", 100*mib)
			req.VolumeCapabilities = tc.caps
			_, err := s.CreateVolume(context.Background(), req)
			if status.Code(err) != codes.InvalidArgument {
				t.Fatalf("err = %v, want InvalidArgument", err)
			}
			if !strings.Contains(err.Error(), tc.message) {
				t.Errorf("err = %v, want it to mention %q", err, tc.message)
			}
		})
	}
}

// Issue #314 (KSA-11), validation divergence: an arbitrary fsType was
// accepted at the controller and only failed at mkfs time on the node,
// after the claim was bound. CreateVolume now enforces the supported
// set derived from the formatting/resize code (validate.SupportedFsTypes:
// mkfs.ext2/3/4 + mkfs.xfs are what the image installs and what
// NodeExpandVolume grows).
func TestCreateVolumeFsTypeValidation(t *testing.T) {
	for _, fsType := range []string{"btrfs", "vfat", "ext4x", "nfs", "XFS"} {
		t.Run("unknown "+fsType, func(t *testing.T) {
			s := serverWithFake(newFakeClient(t))

			req := createReq("pvc-badfs", 100*mib)
			req.VolumeCapabilities = []*csi.VolumeCapability{
				mountCap(fsType, nil, csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
			}
			_, err := s.CreateVolume(context.Background(), req)
			if status.Code(err) != codes.InvalidArgument {
				t.Fatalf("err = %v, want InvalidArgument for fsType %q", err, fsType)
			}
			if !strings.Contains(err.Error(), "fsType") {
				t.Errorf("err = %v, want it to name the rejected fsType", err)
			}
		})
	}

	for _, fsType := range []string{"ext2", "ext3", "ext4", "xfs", ""} {
		t.Run("supported "+fsType, func(t *testing.T) {
			fake := newFakeClient(t)
			s := serverWithFake(fake)

			req := createReq("pvc-goodfs", 100*mib)
			req.VolumeCapabilities = []*csi.VolumeCapability{
				mountCap(fsType, nil, csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
			}

			ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			defer cancel()
			_, err := s.CreateVolume(ctx, req)
			if status.Code(err) == codes.InvalidArgument {
				t.Fatalf("fsType %q must pass validation, got %v", fsType, err)
			}

			list := &v1alpha1.VolumeList{}
			if err := fake.List(context.Background(), list); err != nil {
				t.Fatal(err)
			}
			if len(list.Items) != 1 {
				t.Fatalf("created CRs = %d, want the one validated volume", len(list.Items))
			}
		})
	}
}

// A ValidateVolumeCapabilities request with an unknown fsType is not
// Confirmed: the check runs through the same supported set, but the
// call reports it in the response message rather than as an error.
func TestValidateVolumeCapabilitiesRejectsUnknownFsType(t *testing.T) {
	vol := makeVolume("pvc-ext4-vol", 100*mib, func(v *v1alpha1.Volume) {
		v.Spec.Type = v1alpha1.VolumeType{Filesystem: &v1alpha1.VolumeTypeFilesystem{FsType: "ext4"}}
	})
	s := newServer(t, vol)

	resp, err := s.ValidateVolumeCapabilities(context.Background(), &csi.ValidateVolumeCapabilitiesRequest{
		VolumeId: "pvc-ext4-vol",
		VolumeCapabilities: []*csi.VolumeCapability{
			mountCap("btrfs", nil, csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
		},
		Parameters: map[string]string{"lvmVolumeGroup": vg},
	})
	if err != nil {
		t.Fatalf("incompatible capabilities must be reported in the response, got %v", err)
	}
	if resp.Confirmed != nil {
		t.Errorf("btrfs must not be Confirmed")
	}
	if !strings.Contains(resp.Message, "fsType") {
		t.Errorf("message = %q, want it to explain the fsType rejection", resp.Message)
	}
}
