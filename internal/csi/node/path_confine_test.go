// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"k8s.io/mount-utils"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"kubusan.io/kubusan/internal/common/config"
)

// Finding KSA-13 (issue #302): a path that arrives over the plugin
// socket is acted on with the host's mount namespace and root
// privileges, so every node RPC must refuse anything that leaves the
// kubelet root before it touches the system.

const confineRoot = "/var/lib/kubelet"

// paths that must all be refused, one per rejection shape: relative, ".."
// traversal, the name-prefix sibling of the root, and a plain path
// elsewhere on the host.
var escapePaths = []string{
	"pods/6f1e/volumes/kubernetes.io~csi/pvc-x/mount",
	"/var/lib/kubelet/../../etc/shadow",
	"/var/lib/kubelet-evil/pvc-x/mount",
	"/etc/shadow",
}

// NewNodeServer is what wires the knob into the server; the RPCs read
// the field, so a driver started without the variable is confined to the
// upstream root (issue #302).
func TestNewNodeServerKubeletRoot(t *testing.T) {
	t.Setenv(config.KubeletRootEnvVar, "")
	if got := NewNodeServer(nil).kubeletRoot; got != config.DefaultKubeletRootDir {
		t.Errorf("default kubeletRoot = %q, want %q", got, config.DefaultKubeletRootDir)
	}

	t.Setenv(config.KubeletRootEnvVar, "/srv/kubelet")
	if got := NewNodeServer(nil).kubeletRoot; got != "/srv/kubelet" {
		t.Errorf("kubeletRoot = %q, want the value of %s", got, config.KubeletRootEnvVar)
	}
}

func TestNodeRPCsRejectPathsOutsideTheKubeletRoot(t *testing.T) {
	const goodStaging = confineRoot + "/plugins/kubernetes.io/csi/driver/volumes/0a1b/globalmount"
	const goodTarget = confineRoot + "/pods/6f1e/volumes/kubernetes.io~csi/pvc-x/mount"

	confined := func(t *testing.T, objects ...client.Object) *NodeServer {
		t.Helper()
		s := newTestNodeServer(t, objects...)
		s.kubeletRoot = confineRoot
		return s
	}

	rpcs := []struct {
		name  string
		call  func(*testing.T, *NodeServer, string) error
		other func(*testing.T, *NodeServer, string) error // the second path field, if any
		// notFound marks the RPC that refuses a confined path with the
		// uniform NotFound of "the volume cannot be there" (issue #426)
		// instead of the explanatory InvalidArgument.
		notFound bool
	}{
		{"Stage", func(t *testing.T, s *NodeServer, bad string) error {
			_, err := s.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
				VolumeId: absentVol, StagingTargetPath: bad, VolumeCapability: blockCapability(),
			})
			return err
		}, nil, false},
		{"Unstage", func(t *testing.T, s *NodeServer, bad string) error {
			_, err := s.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
				VolumeId: absentVol, StagingTargetPath: bad,
			})
			return err
		}, nil, false},
		{"Publish", func(t *testing.T, s *NodeServer, bad string) error {
			_, err := s.NodePublishVolume(context.Background(), publishReq(absentVol, goodStaging, bad, false))
			return err
		}, func(t *testing.T, s *NodeServer, bad string) error {
			_, err := s.NodePublishVolume(context.Background(), publishReq(absentVol, bad, goodTarget, false))
			return err
		}, false},
		{"Unpublish", func(t *testing.T, s *NodeServer, bad string) error {
			_, err := s.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{
				VolumeId: absentVol, TargetPath: bad,
			})
			return err
		}, nil, false},
		{"Expand", func(t *testing.T, s *NodeServer, bad string) error {
			_, err := s.NodeExpandVolume(context.Background(), &csi.NodeExpandVolumeRequest{
				VolumeId: "pvc-confine", StagingTargetPath: bad,
			})
			return err
		}, nil, false},
		{"Stats", func(t *testing.T, s *NodeServer, bad string) error {
			_, err := s.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{
				// Identity precedes confinement (issue #421), so this
				// case needs the volume to exist to reach the path
				// check; "pvc-confine" is the object confined() seeds.
				VolumeId: "pvc-confine", VolumePath: bad,
			})
			return err
		}, nil, true},
	}

	for _, rpc := range rpcs {
		for _, bad := range escapePaths {
			t.Run(rpc.name+" rejects "+bad, func(t *testing.T) {
				// Expand looks the volume up before validating the rest of
				// the request (the CSI spec puts NOT_FOUND first), so it
				// needs the volume to exist to reach the path check at all.
				s := confined(t, newVolume(t, "pvc-confine", nil))
				err := rpc.call(t, s, bad)
				if rpc.notFound {
					// Stats refuses with the uniform NotFound of "the volume
					// cannot be there" (issue #426): nothing outside the root
					// is probed either way, but the code stops disclosing why.
					requireNodeCode(t, err, codes.NotFound)
					return
				}
				requireNodeCode(t, err, codes.InvalidArgument)
				if !strings.Contains(err.Error(), "kubelet root") &&
					!strings.Contains(err.Error(), "absolute path") &&
					!strings.Contains(err.Error(), "parent-directory element") {
					t.Errorf("error must explain the confinement: %v", err)
				}
			})
		}
		if rpc.other != nil {
			for _, bad := range escapePaths {
				t.Run(rpc.name+" staging rejects "+bad, func(t *testing.T) {
					s := confined(t)
					err := rpc.other(t, s, bad)
					requireNodeCode(t, err, codes.InvalidArgument)
				})
			}
		}
	}
}

// The shared choke point of all five node RPCs, driven with the roots
// real clusters ship: upstream kubelet, OpenShift (same default, and its
// own path shapes below), and a relocated data directory through
// KUBUSAN_KUBELET_ROOT_DIR.  Everything here is the shape kubelet
// actually sends, so a rejection would be a regression.
func TestNodeServerAcceptsKubeletRootVariants(t *testing.T) {
	const uid = "6f1e2d3c-0b0a-4567-89ab-cdef01234567"
	variants := []struct {
		name  string
		root  string
		paths []string
	}{
		{"kubernetes default root", config.DefaultKubeletRootDir, []string{
			"/var/lib/kubelet/plugins/kubernetes.io/csi/driver/volumes/9abc8f7d6e5a/globalmount",
			"/var/lib/kubelet/pods/" + uid + "/volumes/kubernetes.io~csi/pvc-1/mount",
			"/var/lib/kubelet/pods/" + uid + "/volume-subpaths/pvc-1/app/0",
		}},
		{"openshift default root", config.DefaultKubeletRootDir, []string{
			"/var/lib/kubelet/plugins/kubernetes.io/csi/pv/pvc-1/globalmount",
			"/var/lib/kubelet/plugins/kubernetes.io/csi/volumeDevices/publish/pvc-1/" + uid,
			"/var/lib/kubelet/pods/" + uid + "/volumes/kubernetes.io~csi/pvc-1/volume-device",
			"/var/lib/kubelet/plugins/kubusan-node/socket",
		}},
		{"relocated root via " + config.KubeletRootEnvVar, "/mnt/kubelet", []string{
			"/mnt/kubelet/plugins/kubernetes.io/csi/driver/volumes/9abc8f7d6e5a/globalmount",
			"/mnt/kubelet/pods/" + uid + "/volumes/kubernetes.io~csi/pvc-1/mount",
		}},
	}
	for _, variant := range variants {
		t.Run(variant.name, func(t *testing.T) {
			s := newTestNodeServer(t)
			s.kubeletRoot = variant.root
			for _, p := range variant.paths {
				if err := s.validatePath(p, "target path"); err != nil {
					t.Errorf("root %q must accept the kubelet path %q: %v", variant.root, p, err)
				}
			}
			// The neighbour of every such root stays refused.
			if err := s.validatePath(variant.root+"-evil/pvc-1/mount", "target path"); err == nil {
				t.Errorf("root %q must refuse its name-prefix sibling", variant.root)
			}
		})
	}
}

// The other half of the contract: real kubelet paths — upstream and
// OpenShift shapes — are accepted, so the confinement cannot break a
// supported cluster.
func TestNodePublishVolumeAcceptsKubeletShapedPaths(t *testing.T) {
	root := t.TempDir()
	staging := filepath.Join(root, "plugins/kubernetes.io/csi/driver/volumes/0a1b2c3d", "globalmount")
	target := filepath.Join(root, "pods/6f1e2d3c-0b0a-4567-89ab-cdef01234567/volumes/kubernetes.io~csi/pvc-fs-idem", "mount")
	if err := os.MkdirAll(staging, 0o750); err != nil {
		t.Fatal(err)
	}

	s := newTestNodeServer(t, stagedVolume(t, "pvc-fs-idem"))
	s.kubeletRoot = root
	req := publishReq("pvc-fs-idem", staging, target, false)
	req.VolumeCapability = mountCaps("ext4")
	if _, err := s.NodePublishVolume(context.Background(), req); err != nil {
		t.Fatalf("publish through kubelet-shaped paths: %v", err)
	}
	if _, err := os.Lstat(target); err != nil {
		t.Errorf("target was not created: %v", err)
	}
}

// probeFailureMounter answers the mount probe with an error while
// recording the teardown calls that must not follow it.
type probeFailureMounter struct {
	*mount.FakeMounter
	probeErr error
	unmounts int
}

func (m *probeFailureMounter) IsMountPoint(string) (bool, error) {
	return false, m.probeErr
}

func (m *probeFailureMounter) Unmount(target string) error {
	m.unmounts++
	return m.FakeMounter.Unmount(target)
}

// An IsMountPoint error says nothing about the state of the target.  It
// used to be swallowed, which resolved "unknown" into "not mounted, no
// symlink here either" and answered kubelet with success after removing
// (or trying to remove) the target path — issue #302.
func TestNodeUnpublishVolumeProbeErrorFailsClosed(t *testing.T) {
	probeErr := errors.New("open /proc/mounts: permission denied")

	t.Run("empty target directory survives and the call fails", func(t *testing.T) {
		s := newTestNodeServer(t)
		um := &probeFailureMounter{FakeMounter: mount.NewFakeMounter(nil), probeErr: probeErr}
		s.mounter = um
		// An empty directory is exactly what the old code removed and
		// then acknowledged.
		target := t.TempDir()

		_, err := s.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{
			VolumeId:   absentVol,
			TargetPath: target,
		})
		requireNodeCode(t, err, codes.Internal)
		if !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("the probe error must reach the caller: %v", err)
		}
		if _, statErr := os.Lstat(target); statErr != nil {
			t.Errorf("target %q must be untouched (err=%v)", target, statErr)
		}
		if um.unmounts != 0 {
			t.Errorf("unmount attempts = %d, want 0", um.unmounts)
		}
	})

	t.Run("block symlink is not removed", func(t *testing.T) {
		s := newTestNodeServer(t)
		s.mounter = &probeFailureMounter{FakeMounter: mount.NewFakeMounter(nil), probeErr: probeErr}
		target := filepath.Join(t.TempDir(), "volume")
		if err := os.Symlink("/dev/mapper/kubusan-upper-pvc-x", target); err != nil {
			t.Fatal(err)
		}

		_, err := s.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{
			VolumeId:   absentVol,
			TargetPath: target,
		})
		requireNodeCode(t, err, codes.Internal)
		if _, statErr := os.Lstat(target); statErr != nil {
			t.Errorf("symlink %q must be untouched (err=%v)", target, statErr)
		}
	})

	// The fail-closed rule must not swallow the ordinary teardown of a
	// target that is simply gone (NF-12).
	t.Run("a missing target still succeeds", func(t *testing.T) {
		s := newTestNodeServer(t)
		s.mounter = &notExistProbeMounter{FakeMounter: mount.NewFakeMounter(nil)}
		if _, err := s.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{
			VolumeId:   absentVol,
			TargetPath: filepath.Join(t.TempDir(), "gone"),
		}); err != nil {
			t.Fatalf("expected success for a vanished target, got %v", err)
		}
	})
}

// notExistProbeMounter reports the probe the way a real mounter reports
// a path that is not there.
type notExistProbeMounter struct {
	*mount.FakeMounter
}

func (m *notExistProbeMounter) IsMountPoint(string) (bool, error) {
	return false, os.ErrNotExist
}
