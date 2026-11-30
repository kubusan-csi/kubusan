// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/utils/exec"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// NodeExpandVolume tests drive the request handling and the decision
// tree (noop / ext4 / xfs / too-small / failure) against fakeexec'd
// blockdev, blkid, resize2fs and xfs_growfs.  The real file system
// tools are exercised by the mini-lab smoke test instead.

const (
	gib = int64(1 << 30)
	mib = int64(1 << 20)
)

func mountCaps(fsType string) *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: fsType}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
	}
}

func fsVolume(t *testing.T, name string, mutate func(*v1alpha1.Volume)) *v1alpha1.Volume {
	t.Helper()
	return newVolume(t, name, func(v *v1alpha1.Volume) {
		v.Spec.Type = v1alpha1.VolumeType{Filesystem: &v1alpha1.VolumeTypeFilesystem{}}
		if mutate != nil {
			mutate(v)
		}
	})
}

// newExpandServer wires up fakeexec so the resize tool invocations are
// recorded stubs on $PATH (exec.New resolves via LookPath).

func expandVolReq(id string, bytes int64, fsType string) *csi.NodeExpandVolumeRequest {
	return &csi.NodeExpandVolumeRequest{
		VolumeId:          id,
		CapacityRange:     &csi.CapacityRange{RequiredBytes: bytes},
		StagingTargetPath: "/var/lib/kubelet/plugins/kubernetes.io/csi/staging",
		VolumeCapability:  mountCaps(fsType),
	}
}

func blkidOutput(device, fsType string, sizeBytes int64) string {
	if fsType == "xfs" {
		return "DEVNAME=" + device + "\nUUID=abc\nTYPE=xfs\nFSSIZE=" + strconv.FormatInt(sizeBytes, 10) + "\n"
	}
	return "DEVNAME=" + device + "\nUUID=abc\nBLOCK_SIZE=4096\nBLOCK_COUNT=" +
		strconv.FormatInt(sizeBytes/4096, 10) + "\nTYPE=ext4\n"
}

func TestNodeExpandVolumeValidation(t *testing.T) {
	// The volume lookup runs before the rest of the request validation
	// (the CSI spec requires NOT_FOUND for an unknown volume regardless
	// of other missing fields), so the validation cases below need a
	// volume that exists in the cluster.
	fsVol := fsVolume(t, "pvc-existing", nil)
	s := newTestNodeServer(t, fsVol)
	ctx := context.Background()

	tests := []struct {
		name string
		mut  func(*csi.NodeExpandVolumeRequest)
		want codes.Code
	}{
		{"invalid volume id", func(r *csi.NodeExpandVolumeRequest) { r.VolumeId = "not an id!" }, codes.InvalidArgument},
		{"unknown volume", func(r *csi.NodeExpandVolumeRequest) { r.VolumeId = "pvc-unknown" }, codes.NotFound},
		{"multi-node capability rejected", func(r *csi.NodeExpandVolumeRequest) {
			r.VolumeCapability.GetAccessMode().Mode = csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER
		}, codes.InvalidArgument},
		{"missing capacity range", func(r *csi.NodeExpandVolumeRequest) { r.CapacityRange = nil }, codes.InvalidArgument},
		{"non-positive capacity", func(r *csi.NodeExpandVolumeRequest) {
			r.CapacityRange = &csi.CapacityRange{RequiredBytes: 0, LimitBytes: -5}
		}, codes.InvalidArgument},
		{"unknown fsType", func(r *csi.NodeExpandVolumeRequest) {
			r.VolumeCapability = mountCaps("btrfs")
		}, codes.Unimplemented},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := expandVolReq("pvc-existing", 2*gib, "")
			tc.mut(req)
			_, err := s.NodeExpandVolume(ctx, req)
			if err == nil {
				t.Fatalf("expected %v, got nil", tc.want)
			}
			if got := status.Code(err); got != tc.want {
				t.Fatalf("code = %v (%v), want %v", got, err, tc.want)
			}
		})
	}
}

// A fsType the driver can produce but not grow (btrfs) fails with
// Unimplemented and never touches any tool.  A block volume verifies
// the local device (issue #58): success once it reached the requested
// size, retriable Unavailable while node-side growth has not
// converged (kubelet stops retrying FailedPrecondition upstream).
func TestNodeExpandVolumeDecisionBranches(t *testing.T) {
	fsVol := fsVolume(t, "pvc-fs", nil)
	blockVol := newVolume(t, "pvc-blk", nil)
	noDevice := fsVolume(t, "pvc-nodevice", func(v *v1alpha1.Volume) { v.Status.Path = "" })

	t.Run("block volume with a converged device succeeds without fs tools", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("blockdev", 0, strconv.FormatInt(2*gib, 10))
		s := newTestNodeServer(t, blockVol)
		s.exec = exec.New()

		// fsType is irrelevant here: the volume itself is block.
		resp, err := s.NodeExpandVolume(context.Background(), expandVolReq("pvc-blk", 2*gib, "ext4"))
		if err != nil {
			t.Fatalf("block expansion should succeed once the device reached the size, got %v", err)
		}
		if resp.CapacityBytes != 2*gib {
			t.Errorf("CapacityBytes = %d, want %d", resp.CapacityBytes, 2*gib)
		}
		if calls := fake.Calls("blockdev"); len(calls) != 1 || calls[0][1] != blockVol.Status.Path {
			t.Errorf("blockdev calls = %v, want one size check on %s", calls, blockVol.Status.Path)
		}
		for _, tool := range []string{"blkid", "resize2fs", "xfs_growfs"} {
			if calls := fake.Calls(tool); len(calls) != 0 {
				t.Errorf("%s called %d times, want 0", tool, len(calls))
			}
		}
	})

	t.Run("block volume still growing on this node is retriable", func(t *testing.T) {
		fake := fakeexec.New(t)
		// NBD reconnect / dm reload has not delivered 2 GiB yet.
		fake.Add("blockdev", 0, strconv.FormatInt(1*gib, 10))
		s := newTestNodeServer(t, blockVol)
		s.exec = exec.New()

		_, err := s.NodeExpandVolume(context.Background(), expandVolReq("pvc-blk", 2*gib, "ext4"))
		if status.Code(err) != codes.Unavailable {
			t.Fatalf("expected Unavailable (kubelet only retries that) while the device lags, got %v", err)
		}
		if !strings.Contains(err.Error(), "has not converged") {
			t.Errorf("error should explain the pending convergence, got %v", err)
		}
	})

	t.Run("block volume without a staged device path is retriable", func(t *testing.T) {
		fake := fakeexec.New(t)
		blockNoDevice := newVolume(t, "pvc-blk-nodevice", func(v *v1alpha1.Volume) { v.Status.Path = "" })
		s := newTestNodeServer(t, blockNoDevice)
		s.exec = exec.New()

		_, err := s.NodeExpandVolume(context.Background(), expandVolReq("pvc-blk-nodevice", 2*gib, ""))
		if status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("expected FailedPrecondition for an unstaged block volume, got %v", err)
		}
		if calls := fake.Calls("blockdev"); len(calls) != 0 {
			t.Errorf("no tool may run without a device path, got %v", calls)
		}
	})

	t.Run("unsupported fsType does not touch tools", func(t *testing.T) {
		fake := fakeexec.New(t)
		s := newTestNodeServer(t, fsVol)
		s.exec = exec.New()

		_, err := s.NodeExpandVolume(context.Background(), expandVolReq("pvc-fs", 2*gib, "btrfs"))
		if status.Code(err) != codes.Unimplemented {
			t.Fatalf("expected Unimplemented, got %v", err)
		}
		if len(fake.Calls("blockdev")) != 0 {
			t.Error("no tool must run before the fsType is known to be supported")
		}
	})

	t.Run("volume without a staged device path", func(t *testing.T) {
		s := newTestNodeServer(t, noDevice)
		s.exec = exec.New()

		_, err := s.NodeExpandVolume(context.Background(), expandVolReq("pvc-nodevice", 2*gib, "ext4"))
		if status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("expected FailedPrecondition, got %v", err)
		}
	})
}

// ext4: device already grown by the controller path, fs still small
// → resize2fs runs on the dm device once.
func TestNodeExpandVolumeExt4HappyPath(t *testing.T) {
	vol := fsVolume(t, "pvc-fs", nil)
	fake := fakeexec.New(t)
	fake.Add("blockdev", 0, strconv.FormatInt(2*gib, 10))
	fake.Add("blkid", 0, blkidOutput(vol.Status.Path, "ext4", 1*gib))
	fake.Add("resize2fs", 0, "resize2fs 1.47.0 (5-Feb-2023)")
	s := newTestNodeServer(t, vol)
	s.exec = exec.New()

	resp, err := s.NodeExpandVolume(context.Background(), expandVolReq("pvc-fs", 2*gib, ""))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.CapacityBytes != 2*gib {
		t.Errorf("CapacityBytes = %d, want %d", resp.CapacityBytes, 2*gib)
	}

	calls := fake.Calls("resize2fs")
	if len(calls) != 1 {
		t.Fatalf("resize2fs calls = %d, want 1", len(calls))
	}
	if len(calls[0]) != 1 || calls[0][0] != vol.Status.Path {
		t.Errorf("resize2fs args = %v, want [%s]", calls[0], vol.Status.Path)
	}
	if len(fake.Calls("xfs_growfs")) != 0 {
		t.Error("xfs_growfs must not run for ext4")
	}
}

// xfs: grown through the staging target (mount point), not the device.
func TestNodeExpandVolumeXfsHappyPath(t *testing.T) {
	vol := fsVolume(t, "pvc-fs", nil)
	fake := fakeexec.New(t)
	fake.Add("blockdev", 0, strconv.FormatInt(2*gib, 10))
	fake.Add("blkid", 0, blkidOutput(vol.Status.Path, "xfs", 1*gib))
	fake.Add("xfs_growfs", 0, "data blocks changed from 262144 to 524288")
	s := newTestNodeServer(t, vol)
	s.exec = exec.New()

	resp, err := s.NodeExpandVolume(context.Background(), expandVolReq("pvc-fs", 2*gib, "xfs"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.CapacityBytes != 2*gib {
		t.Errorf("CapacityBytes = %d, want %d", resp.CapacityBytes, 2*gib)
	}

	calls := fake.Calls("xfs_growfs")
	if len(calls) != 1 {
		t.Fatalf("xfs_growfs calls = %d, want 1", len(calls))
	}
	want := []string{"-d", expandVolReq("pvc-fs", 2*gib, "xfs").StagingTargetPath}
	if len(calls[0]) != 2 || calls[0][0] != want[0] || calls[0][1] != want[1] {
		t.Errorf("xfs_growfs args = %v, want %v", calls[0], want)
	}
	if len(fake.Calls("resize2fs")) != 0 {
		t.Error("resize2fs must not run for xfs")
	}
}

// The staging target path is optional: kubelet omits it when the
// expansion arrives after NodePublishVolume (csi-sanity "should work
// if node-expand is called after node-publish").  xfs then grows
// through the device name of the mounted file system, ext through the
// device as usual.
func TestNodeExpandVolumeWithoutStagingPath(t *testing.T) {
	t.Run("xfs", func(t *testing.T) {
		vol := fsVolume(t, "pvc-fs", nil)
		fake := fakeexec.New(t)
		fake.Add("blockdev", 0, strconv.FormatInt(2*gib, 10))
		fake.Add("blkid", 0, blkidOutput(vol.Status.Path, "xfs", 1*gib))
		fake.Add("xfs_growfs", 0, "data blocks changed from 262144 to 524288")
		s := newTestNodeServer(t, vol)
		s.exec = exec.New()

		req := expandVolReq("pvc-fs", 2*gib, "xfs")
		req.StagingTargetPath = ""
		if _, err := s.NodeExpandVolume(context.Background(), req); err != nil {
			t.Fatalf("expansion without staging path should succeed, got %v", err)
		}
		calls := fake.Calls("xfs_growfs")
		if len(calls) != 1 || calls[0][0] != "-d" || calls[0][1] != vol.Status.Path {
			t.Errorf("xfs_growfs calls = %v, want [-d %s]", calls, vol.Status.Path)
		}
	})

	t.Run("ext4", func(t *testing.T) {
		vol := fsVolume(t, "pvc-fs", nil)
		fake := fakeexec.New(t)
		fake.Add("blockdev", 0, strconv.FormatInt(2*gib, 10))
		fake.Add("blkid", 0, blkidOutput(vol.Status.Path, "ext4", 1*gib))
		fake.Add("resize2fs", 0, "resize2fs 1.47.0 (5-Feb-2023)")
		s := newTestNodeServer(t, vol)
		s.exec = exec.New()

		req := expandVolReq("pvc-fs", 2*gib, "ext4")
		req.StagingTargetPath = ""
		if _, err := s.NodeExpandVolume(context.Background(), req); err != nil {
			t.Fatalf("expansion without staging path should succeed, got %v", err)
		}
		if calls := fake.Calls("resize2fs"); len(calls) != 1 || calls[0][0] != vol.Status.Path {
			t.Errorf("resize2fs calls = %v, want [%s]", calls, vol.Status.Path)
		}
	})
}

// A request without any volume capability (also omitted by kubelet in
// the after-publish case) learns the file system from the device.
func TestNodeExpandVolumeWithoutCapability(t *testing.T) {
	t.Run("ext4 device grows with resize2fs", func(t *testing.T) {
		vol := fsVolume(t, "pvc-fs", nil)
		fake := fakeexec.New(t)
		fake.Add("blockdev", 0, strconv.FormatInt(2*gib, 10))
		fake.Add("blkid", 0, blkidOutput(vol.Status.Path, "ext4", 1*gib))
		fake.Add("resize2fs", 0, "resize2fs 1.47.0 (5-Feb-2023)")
		s := newTestNodeServer(t, vol)
		s.exec = exec.New()

		req := expandVolReq("pvc-fs", 2*gib, "")
		req.VolumeCapability = nil
		req.StagingTargetPath = ""
		if _, err := s.NodeExpandVolume(context.Background(), req); err != nil {
			t.Fatalf("expansion without capability should succeed, got %v", err)
		}
		if calls := fake.Calls("resize2fs"); len(calls) != 1 || calls[0][0] != vol.Status.Path {
			t.Errorf("resize2fs calls = %v, want [%s]", calls, vol.Status.Path)
		}
	})

	t.Run("xfs device grows with xfs_growfs -d device", func(t *testing.T) {
		vol := fsVolume(t, "pvc-fs", nil)
		fake := fakeexec.New(t)
		fake.Add("blockdev", 0, strconv.FormatInt(2*gib, 10))
		fake.Add("blkid", 0, blkidOutput(vol.Status.Path, "xfs", 1*gib))
		fake.Add("xfs_growfs", 0, "data blocks changed from 262144 to 524288")
		s := newTestNodeServer(t, vol)
		s.exec = exec.New()

		req := expandVolReq("pvc-fs", 2*gib, "")
		req.VolumeCapability = nil
		req.StagingTargetPath = ""
		if _, err := s.NodeExpandVolume(context.Background(), req); err != nil {
			t.Fatalf("expansion without capability should succeed, got %v", err)
		}
		calls := fake.Calls("xfs_growfs")
		if len(calls) != 1 || calls[0][0] != "-d" || calls[0][1] != vol.Status.Path {
			t.Errorf("xfs_growfs calls = %v, want [-d %s]", calls, vol.Status.Path)
		}
	})

	t.Run("unreadable file system is retriable", func(t *testing.T) {
		vol := fsVolume(t, "pvc-fs", nil)
		fake := fakeexec.New(t)
		fake.Add("blockdev", 0, strconv.FormatInt(2*gib, 10))
		fake.Add("blkid", 1, "")
		s := newTestNodeServer(t, vol)
		s.exec = exec.New()

		req := expandVolReq("pvc-fs", 2*gib, "")
		req.VolumeCapability = nil
		_, err := s.NodeExpandVolume(context.Background(), req)
		if status.Code(err) != codes.Unavailable {
			t.Fatalf("expected Unavailable for an undetectable file system (kubelet must retry), got %v", err)
		}
	})
}

// Idempotency: once the file system fills the device, a repeat call
// (kubelet retries) succeeds without invoking the resize tools.
func TestNodeExpandVolumeAlreadyFull(t *testing.T) {
	vol := fsVolume(t, "pvc-fs", nil)
	fake := fakeexec.New(t)
	fake.Add("blockdev", 0, strconv.FormatInt(2*gib, 10))
	fake.Add("blkid", 0, blkidOutput(vol.Status.Path, "ext4", 2*gib))
	fake.Add("resize2fs", 0, "")
	s := newTestNodeServer(t, vol)
	s.exec = exec.New()

	resp, err := s.NodeExpandVolume(context.Background(), expandVolReq("pvc-fs", 2*gib, "ext4"))
	if err != nil {
		t.Fatalf("already-full resize should succeed, got %v", err)
	}
	if resp.CapacityBytes != 2*gib {
		t.Errorf("CapacityBytes = %d, want %d", resp.CapacityBytes, 2*gib)
	}
	if calls := fake.Calls("resize2fs"); len(calls) != 0 {
		t.Errorf("resize2fs called %d times on a full file system, want 0", len(calls))
	}
}

// blkid cannot always tell us (unformatted, unknown tooling output);
// then we let the idempotent tools decide and still resize.
func TestNodeExpandVolumeUnknownFsSizeFallsThrough(t *testing.T) {
	vol := fsVolume(t, "pvc-fs", nil)
	fake := fakeexec.New(t)
	fake.Add("blockdev", 0, strconv.FormatInt(2*gib, 10))
	fake.Add("blkid", 2, "")
	fake.Add("resize2fs", 0, "")
	s := newTestNodeServer(t, vol)
	s.exec = exec.New()

	if _, err := s.NodeExpandVolume(context.Background(), expandVolReq("pvc-fs", 2*gib, "ext4")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls := fake.Calls("resize2fs"); len(calls) != 1 {
		t.Fatalf("resize2fs calls = %d, want 1 (fall through to the tool)", len(calls))
	}
}

// The node-side dm growth is asynchronous: while the device still
// lags the requested size the call must fail retriable - UNAVAILABLE,
// the code kubelet keeps retrying for online expansion
// (FAILED_PRECONDITION is terminal upstream, which is what made a
// merely-lagging device a permanently "resized but ungrown" volume).
func TestNodeExpandVolumeDeviceTooSmall(t *testing.T) {
	vol := fsVolume(t, "pvc-fs", nil)
	fake := fakeexec.New(t)
	fake.Add("blockdev", 0, strconv.FormatInt(1*gib, 10))
	fake.Add("blkid", 0, blkidOutput(vol.Status.Path, "ext4", 1*gib))
	fake.Add("resize2fs", 0, "")
	s := newTestNodeServer(t, vol)
	s.exec = exec.New()

	_, err := s.NodeExpandVolume(context.Background(), expandVolReq("pvc-fs", 2*gib, "ext4"))
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("expected Unavailable, got %v", err)
	}
	if len(fake.Calls("resize2fs")) != 0 {
		t.Error("resize2fs must not run when the device is too small")
	}
}

// Failing tools surface as Internal with their output for debugging;
// kubelet retries.
func TestNodeExpandVolumeResizeFails(t *testing.T) {
	vol := fsVolume(t, "pvc-fs", nil)
	fake := fakeexec.New(t)
	fake.Add("blockdev", 0, strconv.FormatInt(2*gib, 10))
	fake.Add("blkid", 0, blkidOutput(vol.Status.Path, "ext4", 1*gib))
	fake.Add("resize2fs", 1, "resize2fs: Attempt blocks extent failed")
	s := newTestNodeServer(t, vol)
	s.exec = exec.New()

	_, err := s.NodeExpandVolume(context.Background(), expandVolReq("pvc-fs", 2*gib, "ext4"))
	if status.Code(err) != codes.Internal {
		t.Fatalf("expected Internal, got %v", err)
	}
	if msg := status.Convert(err).Message(); !strings.Contains(msg, "resize2fs") || !strings.Contains(msg, "Attempt blocks extent failed") {
		t.Errorf("error message %q must name the tool and include its output", msg)
	}
}

func TestNodeExpandVolumeDeviceSizeProbeFails(t *testing.T) {
	vol := fsVolume(t, "pvc-fs", nil)
	fake := fakeexec.New(t)
	fake.Add("blockdev", 1, "blockdev: could not open /dev/mapper/kubusan-upper-pvc-fs")
	fake.Add("resize2fs", 0, "")
	s := newTestNodeServer(t, vol)
	s.exec = exec.New()

	_, err := s.NodeExpandVolume(context.Background(), expandVolReq("pvc-fs", 3*gib, "ext4"))
	if status.Code(err) != codes.Internal {
		t.Fatalf("expected Internal, got %v", err)
	}
	if len(fake.Calls("resize2fs")) != 0 {
		t.Error("resize2fs must not run when the device size is unknown")
	}
}

func TestNodeExpandVolumeBadBlockdevOutput(t *testing.T) {
	vol := fsVolume(t, "pvc-fs", nil)
	fake := fakeexec.New(t)
	fake.Add("blockdev", 0, "not-a-number")
	s := newTestNodeServer(t, vol)
	s.exec = exec.New()

	_, err := s.NodeExpandVolume(context.Background(), expandVolReq("pvc-fs", 500*mib, "ext4"))
	if status.Code(err) != codes.Internal {
		t.Fatalf("expected Internal, got %v", err)
	}
}
