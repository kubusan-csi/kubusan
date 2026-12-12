// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"slices"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The file system types this driver can produce. The exact list follows
// from the code that formats and grows Filesystem volumes, not from a
// wish list:
//
//   - NodeStageVolume formats through k8s.io/mount-utils'
//     SafeFormatAndMount, which runs `mkfs.<fstype>`; the driver image
//     installs exactly e2fsprogs (mkfs.ext2, mkfs.ext3, mkfs.ext4) and
//     xfsprogs (mkfs.xfs) - see the Containerfile.
//   - NodeExpandVolume grows exactly the same set - resize2fs for the
//     ext family, xfs_growfs for xfs - and reports Unimplemented for
//     anything else (internal/csi/node/expand.go).
//
// docs/1-getting-started.md advertises ext4 (the default) and xfs; the
// remaining e2fsprogs members are produced and grown by the very same
// installed binaries and the same resize switch, so the controller
// accepts them too rather than inventing a narrower set.
const (
	FsTypeExt2 = "ext2"
	FsTypeExt3 = "ext3"
	FsTypeExt4 = "ext4"
	FsTypeXfs  = "xfs"
)

// SupportedFsTypes lists every file system type a volume capability may
// name, in the order the message below reports them.
var SupportedFsTypes = []string{FsTypeExt2, FsTypeExt3, FsTypeExt4, FsTypeXfs}

// IsSupportedFsType reports whether an fstype names a file system the
// driver can format and grow. The empty string means "unspecified" and
// resolves to FsTypeExt4 everywhere (the mount-utils default), so it is
// supported as well.
func IsSupportedFsType(fsType string) bool {
	return fsType == "" || slices.Contains(SupportedFsTypes, fsType)
}

// VolumeCapabilityAccess is the normalized semantic content of the
// access-type half of a CSI volume capability: which access type the
// request named and, for a mount, with what parameters. Defining the
// extraction once here keeps the controller and the node plugin from
// drifting apart when they validate capabilities (issue #314).
type VolumeCapabilityAccess struct {
	// IsBlock is true when the capability names a raw block volume.
	IsBlock bool
	// FsType is the requested file system type; the empty string means
	// the caller left it unspecified, which every layer resolves to
	// FsTypeExt4.
	FsType string
	// MountFlags are the requested mount flags, in the order the caller
	// gave them.
	MountFlags []string
}

// NormalizeVolumeCapability validates that a capability names exactly
// one supported access type (block or mount) and returns its normalized
// content. The CSI access type is a protobuf oneof, so "both" cannot be
// represented; the error case is "neither" (or a nil capability). Every
// failure is InvalidArgument.
func NormalizeVolumeCapability(capability *csi.VolumeCapability) (VolumeCapabilityAccess, error) {
	if capability == nil {
		return VolumeCapabilityAccess{}, status.Error(codes.InvalidArgument, "expected a block or mount volume")
	}
	if capability.GetBlock() != nil {
		return VolumeCapabilityAccess{IsBlock: true}, nil
	}
	if mount := capability.GetMount(); mount != nil {
		return VolumeCapabilityAccess{FsType: mount.FsType, MountFlags: mount.MountFlags}, nil
	}
	return VolumeCapabilityAccess{}, status.Error(codes.InvalidArgument, "expected a block or mount volume")
}
