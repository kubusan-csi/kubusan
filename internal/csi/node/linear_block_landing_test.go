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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"kubusan.io/kubusan/api/v1alpha1"
)

// Issue #617: a linear-mode volume has no dm wrapper, so its
// Status.Path is the bare LVM device /dev/<vg>/<lv> (blob_manager_linear
// GetPath), which lies outside BOTH the kubelet root and the driver's
// dm namespace that the #411 exception covers.  NodeStageVolume's block
// leg symlinks the staging path onto that device; every later
// re-validation of the staging path (re-stage, publish, unstage) and of
// the published target symlink (stats) then resolved to a landing the
// confinement refused with "leads outside the kubelet root through a
// symbolic link" - the driver rejecting its own staging shape.  Pod
// startup failed in NodePublishVolume and NodeUnstageVolume leaked the
// volume (OCP5, pvc-dffc269d).  Confinement must therefore accept the
// hop that lands exactly on the request's own volume device.

type bareBlockLandingFixture struct {
	// root is the kubelet root the server confines to.
	root string
	// staging is the globalmount symlink NodeStageVolume creates, onto
	// the BARE device - no dm namespace involved.
	staging string
	// device stands in for /dev/test-vg1/pvc-lin.
	device string
	// target is the volumeDevices path kubelet prepares for the pod;
	// NodePublishVolume replaces its empty directory with a symlink
	// through staging.
	target string
}

func newBareBlockLandingFixture(t *testing.T) bareBlockLandingFixture {
	t.Helper()
	root := t.TempDir()
	// A plain file under a VG-shaped directory stands in for the LVM
	// device node; confinement only resolves paths.
	vgDir := filepath.Join(t.TempDir(), "test-vg1")
	if err := os.MkdirAll(vgDir, 0o750); err != nil {
		t.Fatal(err)
	}
	device := filepath.Join(vgDir, "pvc-lin")
	if err := os.WriteFile(device, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	f := bareBlockLandingFixture{root: root, device: device}
	f.staging = filepath.Join(root, "plugins/kubernetes.io/csi/driver/volumes/0a1b", "globalmount")
	if err := os.MkdirAll(filepath.Dir(f.staging), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(device, f.staging); err != nil {
		t.Fatal(err)
	}
	f.target = filepath.Join(root, "pods/6f1e/volumes/kubernetes.io~csi/pvc-lin", "volume-device")
	if err := os.MkdirAll(f.target, 0o750); err != nil { // kubelet's empty placeholder dir
		t.Fatal(err)
	}
	return f
}

func bareLinearVolume(t *testing.T, f bareBlockLandingFixture, mutate func(*v1alpha1.Volume)) *v1alpha1.Volume {
	t.Helper()
	return newVolume(t, "pvc-lin", func(v *v1alpha1.Volume) {
		v.Spec.Mode = v1alpha1.VolumeModeLinear
		v.Status.Path = f.device
		if mutate != nil {
			mutate(v)
		}
	})
}

// The trap, pinned: the bare device landing is NOT part of the dm
// namespace exception, so the plain helper must keep refusing it - the
// acceptance must be vouched for by the volume's own device.
func TestBareLinearStagingSymlinkNeedsTheVolumeDevice(t *testing.T) {
	f := newBareBlockLandingFixture(t)
	s := newTestNodeServer(t)
	s.kubeletRoot = f.root

	if err := s.validatePath(f.staging, "staging target path"); err == nil ||
		!strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("the bare device landing must be refused without the volume's device, got %v", err)
	}
	if err := s.validatePathWithDevice(f.staging, "staging target path", f.device); err != nil {
		t.Errorf("the volume's own device must excuse its staging symlink: %v", err)
	}

	// A hop that merely shares the device's name prefix is not the
	// device, and stays refused.
	related := f.device + "-other"
	if err := os.WriteFile(related, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	lookalike := filepath.Join(f.root, "plugins", "lookalike")
	if err := os.Symlink(related, lookalike); err != nil {
		t.Fatal(err)
	}
	if err := s.validatePathWithDevice(lookalike, "staging target path", f.device); err == nil ||
		!strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("a landing that is only name-similar to the volume device must stay refused, got %v", err)
	}
}

// Re-stage (kubelet retry after response loss): the staging path is
// already this driver's symlink onto the bare device; the RPC must
// reach its KSA-04 "symlink already in place" branch instead of
// refusing the path.
func TestNodeStageVolumeRestagesBareLinearSymlink(t *testing.T) {
	f := newBareBlockLandingFixture(t)
	vol := bareLinearVolume(t, f, func(v *v1alpha1.Volume) {
		v.Spec.AttachToNodes = []string{stageNode}
		v.Status.AttachedToNodes = []string{stageNode}
	})
	s := newTestNodeServer(t, vol)
	s.kubeletRoot = f.root

	if _, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
		VolumeId:          "pvc-lin",
		StagingTargetPath: f.staging,
		VolumeCapability:  blockCapability(),
	}); err != nil {
		t.Fatalf("re-stage of the bare-device symlink must succeed, got %v", err)
	}
}

// The RPC the live cluster hit first (issue #617, FailedMapVolume):
// publish validates the staging symlink while it exists and lands on
// the bare device; it must create the target symlink, not refuse.
func TestNodePublishVolumeBlockWithBareLinearStagingSymlink(t *testing.T) {
	f := newBareBlockLandingFixture(t)
	vol := bareLinearVolume(t, f, func(v *v1alpha1.Volume) {
		v.Spec.AttachToNodes = []string{stageNode}
	})
	s := newTestNodeServer(t, vol)
	s.kubeletRoot = f.root

	if _, err := s.NodePublishVolume(context.Background(),
		publishReq("pvc-lin", f.staging, f.target, false)); err != nil {
		t.Fatalf("publish must accept the volume's own staging symlink, got %v", err)
	}
	if link, err := os.Readlink(f.target); err != nil || link != f.staging {
		t.Errorf("target symlink = %q (err %v), want %q", link, err, f.staging)
	}
}

// The leak fix (suite leak-check caught linearlv pvc-a89131a9):
// unstage runs the same confinement over the existing staging symlink.
// It must tear the symlink down and run the detach bookkeeping.
func TestNodeUnstageVolumeRemovesBareLinearStagingSymlink(t *testing.T) {
	f := newBareBlockLandingFixture(t)
	vol := bareLinearVolume(t, f, func(v *v1alpha1.Volume) {
		v.Spec.AttachToNodes = []string{stageNode}
		// Nothing reconciles the fake cluster, so the detach watch
		// condition must hold up-front.
		v.Status.AttachedToNodes = nil
	})
	s := newTestNodeServer(t, vol)
	s.kubeletRoot = f.root

	if _, err := s.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
		VolumeId:          "pvc-lin",
		StagingTargetPath: f.staging,
	}); err != nil {
		t.Fatalf("unstage of the bare-device symlink must succeed, got %v", err)
	}
	if _, err := os.Lstat(f.staging); !os.IsNotExist(err) {
		t.Errorf("staging symlink must be removed, Lstat = %v", err)
	}
	assertDetached(t, s, "pvc-lin")
}

// The stats leg: kubelet asks for stats on the published volumeDevices
// symlink, whose chain lands on the bare device.
func TestNodeGetVolumeStatsAcceptsBareLinearSymlink(t *testing.T) {
	f := newBareBlockLandingFixture(t)
	// The published shape: replace kubelet's placeholder dir with the
	// symlink NodePublishVolume would have left.
	if err := os.Remove(f.target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.staging, f.target); err != nil {
		t.Fatal(err)
	}
	vol := bareLinearVolume(t, f, func(v *v1alpha1.Volume) {
		v.Status.SizeBytes = 1234
	})
	s := newTestNodeServer(t, vol)
	s.kubeletRoot = f.root

	// Present the target as a block device so the stats RPC takes its
	// raw-block leg (repo pattern: statFn fake in block_landing_test.go).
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
		VolumeId:   "pvc-lin",
		VolumePath: f.target,
	})
	if err != nil {
		t.Fatalf("stats on the bare-device chain must succeed, got %v", err)
	}
	if resp.Usage[0].Total != 1234 {
		t.Errorf("Total = %d, want 1234", resp.Usage[0].Total)
	}
}

// The exception is device-scoped, not a blanket /dev allowance: with
// the volume present, a staging symlink onto a foreign path keeps the
// #302 refusal on every RPC that consults it.
func TestBareLinearLandingStaysConfinedToTheVolumesDevice(t *testing.T) {
	f := newBareBlockLandingFixture(t)
	foreign := filepath.Join(f.root, "plugins", "escape")
	if err := os.Symlink("/etc/shadow", foreign); err != nil {
		t.Fatal(err)
	}
	vol := bareLinearVolume(t, f, func(v *v1alpha1.Volume) {
		v.Spec.AttachToNodes = []string{stageNode}
		v.Status.AttachedToNodes = []string{stageNode}
	})
	s := newTestNodeServer(t, vol)
	s.kubeletRoot = f.root
	ctx := context.Background()

	calls := map[string]func() error{
		"stage": func() error {
			_, err := s.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
				VolumeId: "pvc-lin", StagingTargetPath: foreign, VolumeCapability: blockCapability()})
			return err
		},
		"publish": func() error {
			_, err := s.NodePublishVolume(ctx, publishReq("pvc-lin", foreign, f.target, false))
			return err
		},
		"unstage": func() error {
			_, err := s.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{
				VolumeId: "pvc-lin", StagingTargetPath: foreign})
			return err
		},
	}
	for name, call := range calls {
		err := call()
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s with a foreign staging symlink: err = %v, want InvalidArgument", name, err)
		}
		if err != nil && !strings.Contains(err.Error(), "symbolic link") {
			t.Errorf("%s: error must name the symbolic link: %v", name, err)
		}
	}
}
