// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/csi/common/validate"
)

// Issue #411: the staging path of a raw-block volume is by design the
// driver's own symlink onto its device-mapper wrapper
// (/dev/mapper/kubusan-upper-<volume>, see stage.go and dm.go), and
// publish chains a second symlink through it.  Once the device exists,
// re-validation of those paths resolves outside the kubelet root, so the
// confinement of #302 must accept exactly that landing — through the
// one helper all five node RPCs funnel paths by.  The dm namespace is
// faked via validate.SetDriverDevicePrefixForTest; no real device is
// needed because confinement only resolves paths.

type blockLandingFixture struct {
	// root is the kubelet root the server confines to.
	root string
	// staging is root/.../globalmount, a symlink onto device — the
	// staging shape NodeStageVolume itself creates.
	staging string
	// target is root/pods/.../volume-device, a symlink through staging
	// onto device — the publish shape of publish.go.
	target string
	// device stands in for /dev/mapper/kubusan-upper-pvc-blk.
	device string
}

// newBlockLandingFixture builds the raw-block landing shapes of issue
// #411 under a temp kubelet root and points the driver's dm namespace
// at a temp directory.  Tests using it must set the server's
// kubeletRoot to the fixture root — newTestNodeServer's default "/"
// would hide the very confinement under test.
func newBlockLandingFixture(t *testing.T) blockLandingFixture {
	t.Helper()
	root := t.TempDir()
	dmDir := filepath.Join(t.TempDir(), "mapper")
	restore := validate.SetDriverDevicePrefixForTest(filepath.Join(dmDir, "kubusan-"))
	t.Cleanup(restore)
	if err := os.MkdirAll(dmDir, 0o750); err != nil {
		t.Fatal(err)
	}
	device := filepath.Join(dmDir, "kubusan-upper-pvc-blk")
	if err := os.WriteFile(device, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	f := blockLandingFixture{root: root, device: device}
	f.staging = filepath.Join(root, "plugins/kubernetes.io/csi/driver/volumes/0a1b", "globalmount")
	if err := os.MkdirAll(filepath.Dir(f.staging), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(device, f.staging); err != nil {
		t.Fatal(err)
	}
	f.target = filepath.Join(root, "pods/6f1e/volumes/kubernetes.io~csi/pvc-blk", "volume-device")
	if err := os.MkdirAll(filepath.Dir(f.target), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.staging, f.target); err != nil {
		t.Fatal(err)
	}
	return f
}

// The shared helper of every node RPC: both symlink shapes must pass,
// and a symlink landing anywhere else must keep the exact rejection of
// #302 — the exception is name-scoped, not a general loosening.
func TestNodeValidatePathAcceptsDriverDeviceLanding(t *testing.T) {
	f := newBlockLandingFixture(t)
	s := newTestNodeServer(t)
	s.kubeletRoot = f.root

	for _, p := range []string{f.staging, f.target} {
		if err := s.validatePath(p, "target path"); err != nil {
			t.Errorf("the block symlink %q must be accepted: %v", p, err)
		}
	}

	foreign := filepath.Join(f.root, "pods", "escape")
	if err := os.Symlink("/etc/passwd", foreign); err != nil {
		t.Fatal(err)
	}
	err := s.validatePath(foreign, "target path")
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("a symlink landing outside the driver's namespace must keep the symlink refusal, got %v", err)
	}
}

// The first RPC the live cluster hit: NodeStageVolume's idempotent
// re-stage now validates an already-symlinked staging path while the
// device exists (issue #411).  With the confinement fixed the RPC
// reaches its KSA-04 "symlink already in place" branch and succeeds.
func TestNodeStageVolumeRestagesBlockLandingSymlink(t *testing.T) {
	f := newBlockLandingFixture(t)
	vol := newVolume(t, "pvc-blk", func(v *v1alpha1.Volume) {
		v.Status.Path = f.device
		v.Spec.AttachToNodes = []string{stageNode}
		v.Status.AttachedToNodes = []string{stageNode}
	})
	s := newTestNodeServer(t, vol)
	s.kubeletRoot = f.root

	if _, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
		VolumeId:          "pvc-blk",
		StagingTargetPath: f.staging,
		VolumeCapability:  blockCapability(),
	}); err != nil {
		t.Fatalf("re-stage with the device present must succeed, got %v", err)
	}
}

// The stats block leg: kubelet asks for VolumeStats on the
// volumeDevices symlink, which chains onto the dm wrapper.  os.Stat
// follows it to the (faked) device, so the RPC must answer instead of
// refusing the path.
func TestNodeGetVolumeStatsAcceptsBlockLandingSymlink(t *testing.T) {
	f := newBlockLandingFixture(t)
	vol := newVolume(t, "pvc-blk", func(v *v1alpha1.Volume) {
		// Linear reports the cluster status size without probing the
		// dm device, so nothing here needs a real device-mapper.
		v.Spec.Mode = v1alpha1.VolumeModeLinear
		v.Status.SizeBytes = 1234
	})
	s := newTestNodeServer(t, vol)
	s.kubeletRoot = f.root

	// The faked landing is a regular file; a production landing is the
	// dm device.  Report the target as a block device so the stats RPC
	// takes its raw-block leg (statfs would otherwise measure the temp
	// dir's filesystem).
	realStat := statFn
	statFn = func(name string) (fs.FileInfo, error) {
		st, err := realStat(name)
		if err != nil {
			return nil, err
		}
		if name == f.target {
			return blockFileInfo{st}, nil
		}
		return st, nil
	}
	t.Cleanup(func() { statFn = realStat })

	resp, err := s.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{
		VolumeId:   "pvc-blk",
		VolumePath: f.target,
	})
	if err != nil {
		t.Fatalf("stats on the block volumeDevices symlink must succeed, got %v", err)
	}
	if resp.Usage[0].Total != 1234 {
		t.Errorf("Total = %d, want 1234", resp.Usage[0].Total)
	}
}

// blockFileInfo presents an existing file as a block device for the
// injectable statFn (os.FileInfo passthrough with an overridden Mode).
type blockFileInfo struct{ fs.FileInfo }

func (b blockFileInfo) Mode() fs.FileMode { return b.FileInfo.Mode() | os.ModeDevice }
