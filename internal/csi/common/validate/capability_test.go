// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

// Issue #314 (KSA-11): the supported file system set is shared by the
// controller's CreateVolume gate and derived from what the node can
// actually format (e2fsprogs + xfsprogs in the image) and grow
// (NodeExpandVolume). The empty string means "unspecified" and resolves
// to the mount-utils default everywhere.
func TestIsSupportedFsType(t *testing.T) {
	t.Parallel()

	for _, fsType := range []string{"", "ext2", "ext3", "ext4", "xfs"} {
		if !IsSupportedFsType(fsType) {
			t.Errorf("IsSupportedFsType(%q) = false, want true", fsType)
		}
	}
	for _, fsType := range []string{"btrfs", "vfat", "nfs", "ext5", "XFS", " ext4"} {
		if IsSupportedFsType(fsType) {
			t.Errorf("IsSupportedFsType(%q) = true, want false", fsType)
		}
	}
}

func TestNormalizeVolumeCapability(t *testing.T) {
	t.Parallel()

	block, err := NormalizeVolumeCapability(&csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}},
	})
	if err != nil {
		t.Fatalf("NormalizeVolumeCapability(block) = %v, want nil", err)
	}
	if !block.IsBlock || block.FsType != "" || block.MountFlags != nil {
		t.Errorf("normalized block = %+v, want IsBlock only", block)
	}

	mount, err := NormalizeVolumeCapability(&csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{
			FsType:     "xfs",
			MountFlags: []string{"noatime"},
		}},
	})
	if err != nil {
		t.Fatalf("NormalizeVolumeCapability(mount) = %v, want nil", err)
	}
	if mount.IsBlock || mount.FsType != "xfs" || len(mount.MountFlags) != 1 || mount.MountFlags[0] != "noatime" {
		t.Errorf("normalized mount = %+v, want xfs with its mount flags", mount)
	}

	// Neither access type, and a nil capability, are InvalidArgument.
	for name, capability := range map[string]*csi.VolumeCapability{
		"neither": {},
		"nil":     nil,
	} {
		if _, err := NormalizeVolumeCapability(capability); err == nil {
			t.Errorf("NormalizeVolumeCapability(%s) = nil error, want InvalidArgument", name)
		}
	}
}

// Normalization deliberately does NOT gate on fsType support: the node
// plugin keeps its existing checks (NodeExpandVolume answers an
// unknown-but-named type with Unimplemented, not InvalidArgument), so
// ValidateVolumeCapability must keep accepting it (issue #314: unify
// without diverging the node path).
func TestValidateVolumeCapabilityLeavesUnknownFsTypeToNodeChecks(t *testing.T) {
	t.Parallel()

	capability := &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "btrfs"}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
	}
	if err := ValidateVolumeCapability(capability); err != nil {
		t.Errorf("ValidateVolumeCapability(btrfs) = %v, want nil (the node's own checks reject it later)", err)
	}
}
