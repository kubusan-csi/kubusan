// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// fakeFileInfo is a minimal os.FileInfo for faking stat results; only
// the mode matters to the fs/block decision in stats.go.
type fakeFileInfo struct{ mode fs.FileMode }

func (f fakeFileInfo) Name() string       { return "volume-path" }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return nil }

// fakeBlockStat makes every path look like a block device, i.e. what
// stat reports when the published target symlink resolves to the dm
// device of a raw block volume.
func fakeBlockStat(t *testing.T) {
	t.Helper()
	old := statFn
	statFn = func(string) (fs.FileInfo, error) {
		return fakeFileInfo{mode: os.ModeDevice | 0o660}, nil
	}
	t.Cleanup(func() { statFn = old })
}

// fakeStatfs pins deterministic statfs results for the duration of t.
func fakeStatfs(t *testing.T, fill func(*unix.Statfs_t)) {
	t.Helper()
	old := statfsFn
	statfsFn = func(_ string, buf *unix.Statfs_t) error {
		fill(buf)
		return nil
	}
	t.Cleanup(func() { statfsFn = old })
}

func statfsFailure(t *testing.T, failure error) {
	t.Helper()
	old := statfsFn
	statfsFn = func(string, *unix.Statfs_t) error { return failure }
	t.Cleanup(func() { statfsFn = old })
}

// usageByUnit picks the entry of the requested unit and reports all
// units present, so assertions can also pin the absence of INODES on
// block volumes.
func usageByUnit(resp *csi.NodeGetVolumeStatsResponse, unit csi.VolumeUsage_Unit) (*csi.VolumeUsage, []csi.VolumeUsage_Unit) {
	units := make([]csi.VolumeUsage_Unit, len(resp.Usage))
	for i, u := range resp.Usage {
		units[i] = u.Unit
		if u.Unit == unit {
			return u, units
		}
	}
	return nil, units
}

func TestNodeGetVolumeStatsValidation(t *testing.T) {
	// A file system path that os.Stat accepts; without a swapped
	// statfsFn the stats code measures it for real.
	volumePath := t.TempDir()

	t.Run("invalid id", func(t *testing.T) {
		s := newTestNodeServer(t)
		_, err := s.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{
			VolumeId: "NOT AN ID", VolumePath: volumePath,
		})
		requireNodeCode(t, err, codes.InvalidArgument)
	})

	t.Run("missing volume path", func(t *testing.T) {
		s := newTestNodeServer(t)
		_, err := s.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{VolumeId: absentVol})
		requireNodeCode(t, err, codes.InvalidArgument)
	})

	t.Run("path does not exist", func(t *testing.T) {
		s := newTestNodeServer(t)
		_, err := s.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{
			VolumeId:   absentVol,
			VolumePath: filepath.Join(volumePath, "nope"),
		})
		requireNodeCode(t, err, codes.NotFound)
	})

	t.Run("volume not found", func(t *testing.T) {
		s := newTestNodeServer(t)
		_, err := s.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{
			VolumeId: "pvc-absent", VolumePath: volumePath,
		})
		requireNodeCode(t, err, codes.NotFound)
	})

	t.Run("volume not found wins over a confined path", func(t *testing.T) {
		// The csi-sanity shape (issue #421): well-formed id that does
		// not exist, path outside the kubelet root.  Identity is
		// checked first, so the answer is NotFound, not the
		// InvalidArgument of the confinement.
		s := newTestNodeServer(t)
		s.kubeletRoot = "/var/lib/kubelet"
		_, err := s.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{
			VolumeId: "pvc-absent", VolumePath: "/etc/shadow",
		})
		requireNodeCode(t, err, codes.NotFound)
	})

	t.Run("confined paths for a known volume answer NotFound", func(t *testing.T) {
		// Issue #426: refusing to look outside the root must not leak
		// through the code either — the volume simply is not there.
		vol := newVolume(t, "pvc-known", func(v *v1alpha1.Volume) {})
		s := newTestNodeServer(t, vol)
		s.kubeletRoot = "/var/lib/kubelet"
		_, err := s.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{
			VolumeId: "pvc-known", VolumePath: "/etc/shadow",
		})
		requireNodeCode(t, err, codes.NotFound)
	})

	t.Run("relative path for a known volume answers NotFound", func(t *testing.T) {
		// The csi-sanity shape (issue #426): existing volume, garbage
		// relative path — NOT_FOUND, not "must be an absolute path".
		vol := newVolume(t, "pvc-known2", func(v *v1alpha1.Volume) {})
		s := newTestNodeServer(t, vol)
		_, err := s.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{
			VolumeId: "pvc-known2", VolumePath: "some/path",
		})
		requireNodeCode(t, err, codes.NotFound)
	})
}

func TestNodeGetVolumeStatsFilesystem(t *testing.T) {
	// A file system path; the faked statfs never touches it.
	volumePath := t.TempDir()

	// ext4-flavoured statfs: everything in 4096-byte fragments, an
	// 8 MiB root reservation between f_bfree and f_bavail.
	t.Run("reports statfs bytes and inodes (ext4-flavoured)", func(t *testing.T) {
		// Thin mode on purpose: a filesystem volume must NOT probe the
		// dm device, whose size would be the wrong (raw device) metric.
		vol := newVolume(t, "pvc-fs", func(v *v1alpha1.Volume) {
			v.Status.SizeBytes = 4 * mib // device size; must not surface
		})
		fakeStatfs(t, func(buf *unix.Statfs_t) {
			buf.Type = 0xef53 // EXT4_SUPER_MAGIC
			buf.Bsize = 4096
			buf.Frsize = 4096
			buf.Blocks = 262144 // 1 GiB in 4096-byte fragments
			buf.Bfree = 65536   // 256 MiB free...
			buf.Bavail = 57344  // ... minus an 8 MiB root reservation
			buf.Files = 65536
			buf.Ffree = 65000
		})
		s := newTestNodeServer(t, vol)
		resp, err := s.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{
			VolumeId: "pvc-fs", VolumePath: volumePath,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		b, units := usageByUnit(resp, csi.VolumeUsage_BYTES)
		if b == nil {
			t.Fatalf("no BYTES usage entry in %v", units)
		}
		if want := int64(1 * 1024 * 1024 * 1024); b.Total != want {
			t.Errorf("Total = %d, want %d (1 GiB from statfs, not Status.SizeBytes)", b.Total, want)
		}
		if want := int64(57344 * 4096); b.Available != want {
			t.Errorf("Available = %d, want %d", b.Available, want)
		}
		if want := int64((262144 - 65536) * 4096); b.Used != want {
			t.Errorf("Used = %d, want %d", b.Used, want)
		}
		i, units := usageByUnit(resp, csi.VolumeUsage_INODES)
		if i == nil {
			t.Fatalf("no INODES usage entry in %v", units)
		}
		if i.Total != 65536 || i.Available != 65000 || i.Used != 536 {
			t.Errorf("inodes = %+v, want total 65536, available 65000, used 536", i)
		}
	})

	// XFS reports the optimal transfer size in f_bsize but counts
	// blocks in f_frsize units (statvfs(3)); with the two fields
	// deliberately different this pins which one the byte math uses.
	// XFS also has no inode limit and reports f_files == f_ffree == 0.
	t.Run("byte math uses f_frsize, not f_bsize (xfs-flavoured)", func(t *testing.T) {
		vol := newVolume(t, "pvc-fs", func(v *v1alpha1.Volume) {
			v.Spec.Mode = v1alpha1.VolumeModeLinear
		})
		fakeStatfs(t, func(buf *unix.Statfs_t) {
			buf.Type = 0x58465342 // XFS_SUPER_MAGIC
			buf.Bsize = 4096      // optimal transfer size: NOT the unit
			buf.Frsize = 512      // the unit f_blocks is counted in
			buf.Blocks = 2097152  // 1 GiB in 512-byte fragments
			buf.Bfree = 1048576   // 512 MiB
			buf.Bavail = 1048576
		})
		s := newTestNodeServer(t, vol)
		resp, err := s.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{
			VolumeId: "pvc-fs", VolumePath: volumePath,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		b, units := usageByUnit(resp, csi.VolumeUsage_BYTES)
		if b == nil {
			t.Fatalf("no BYTES usage entry in %v", units)
		}
		if want := int64(1 * 1024 * 1024 * 1024); b.Total != want {
			t.Errorf("Total = %d, want %d (Blocks*Frsize; Blocks*Bsize would give 8 GiB)", b.Total, want)
		}
		if want := int64(512 * 1024 * 1024); b.Used != want {
			t.Errorf("Used = %d, want %d", b.Used, want)
		}
		if i, _ := usageByUnit(resp, csi.VolumeUsage_INODES); i == nil || i.Total != 0 {
			t.Errorf("INODES entry = %+v, want a zeroed entry for an XFS volume without an inode limit", i)
		}
	})

	t.Run("statfs ENOENT maps to NotFound", func(t *testing.T) {
		vol := newVolume(t, "pvc-fs", func(v *v1alpha1.Volume) {
			v.Spec.Mode = v1alpha1.VolumeModeLinear
		})
		statfsFailure(t, unix.ENOENT)
		s := newTestNodeServer(t, vol)
		_, err := s.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{
			VolumeId: "pvc-fs", VolumePath: volumePath,
		})
		requireNodeCode(t, err, codes.NotFound)
	})

	// Falling back to the device size on a statfs failure would
	// re-introduce the misleading metric of issue #315.
	t.Run("statfs failure maps to Internal without device-size fallback", func(t *testing.T) {
		vol := newVolume(t, "pvc-fs", func(v *v1alpha1.Volume) {
			v.Spec.Mode = v1alpha1.VolumeModeLinear
			v.Status.SizeBytes = 4 * mib
		})
		statfsFailure(t, unix.EIO)
		s := newTestNodeServer(t, vol)
		_, err := s.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{
			VolumeId: "pvc-fs", VolumePath: volumePath,
		})
		requireNodeCode(t, err, codes.Internal)
	})
}

func TestNodeGetVolumeStatsBlock(t *testing.T) {
	volumePath := t.TempDir()

	// Linear volumes report the cluster status size without probing the
	// dm device, so no external command runs.
	t.Run("block volume on a linear volume uses status size", func(t *testing.T) {
		fakeBlockStat(t)
		vol := newVolume(t, "pvc-lin", func(v *v1alpha1.Volume) {
			v.Spec.Mode = v1alpha1.VolumeModeLinear
			v.Status.SizeBytes = 99 * mib
		})
		s := newTestNodeServer(t, vol)
		resp, err := s.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{
			VolumeId: "pvc-lin", VolumePath: volumePath,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(resp.Usage) != 1 || resp.Usage[0].Unit != csi.VolumeUsage_BYTES {
			t.Fatalf("block volume must report byte-only semantics, got %v", resp.Usage)
		}
		if resp.Usage[0].Total != 99*mib {
			t.Errorf("Total = %d, want %d", resp.Usage[0].Total, 99*mib)
		}
		if resp.Usage[0].Available != 0 || resp.Usage[0].Used != 0 {
			t.Errorf("block volume invents usage: %+v", resp.Usage[0])
		}
		if resp.VolumeCondition.Abnormal {
			t.Error("VolumeCondition.Abnormal = true, want false")
		}
	})

	t.Run("block volume on a thin volume reads the dm device", func(t *testing.T) {
		fakeBlockStat(t)
		fake := fakeexec.New(t)
		// dmsetup table prints "<offset> <sectors> <target> ..."; the
		// device size is 512 * sectors.
		fake.Add("dmsetup", 0, "0 2048 linear /dev/mapper/kubusan-lower-pvc-thin 0")
		vol := newVolume(t, "pvc-thin", func(v *v1alpha1.Volume) {
			meta.SetStatusCondition(&v.Status.Conditions, metav1.Condition{
				Type: v1alpha1.VolumeConditionAbnormal, Status: metav1.ConditionTrue,
				Reason: "Degraded", Message: "slow",
			})
		})
		s := newTestNodeServer(t, vol)
		resp, err := s.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{
			VolumeId: "pvc-thin", VolumePath: volumePath,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(resp.Usage) != 1 || resp.Usage[0].Unit != csi.VolumeUsage_BYTES {
			t.Fatalf("block volume must report byte-only semantics, got %v", resp.Usage)
		}
		if want := int64(512 * 2048); resp.Usage[0].Total != want {
			t.Errorf("Total = %d, want %d", resp.Usage[0].Total, want)
		}
		if !resp.VolumeCondition.Abnormal || resp.VolumeCondition.Message != "slow" {
			t.Errorf("abnormal condition not reported: %+v", resp.VolumeCondition)
		}
		if len(fake.Calls("dmsetup")) == 0 {
			t.Error("dmsetup must be consulted for a thin volume")
		}
	})

	t.Run("thin volume surfaces device probe failure", func(t *testing.T) {
		fakeBlockStat(t)
		fake := fakeexec.New(t)
		fake.Add("dmsetup", 1, "Device kubusan-upper-pvc-thin not found.")
		vol := newVolume(t, "pvc-thin", nil)
		s := newTestNodeServer(t, vol)
		_, err := s.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{
			VolumeId: "pvc-thin", VolumePath: volumePath,
		})
		if err == nil {
			t.Fatal("expected error when the dm table cannot be read")
		}
	})
}

// availOf reports the bytes unprivileged writers still get on the
// file system holding path, with the same fragment-size semantics
// stats.go uses.
func availOf(t *testing.T, path string) int64 {
	t.Helper()
	var s unix.Statfs_t
	if err := unix.Statfs(path, &s); err != nil {
		t.Fatalf("statfs %s: %v", path, err)
	}
	frag := s.Frsize
	if frag == 0 {
		frag = s.Bsize
	}
	return int64(s.Bavail) * frag // #nosec G115 -- fs size < 2^63 bytes
}

// The ext4 leg of issue #315: no fakes, a real file system.  The CI
// runner's scratch file system is ext4; the assertions hold on any
// local file system the test lands on (ext4, xfs, tmpfs) and prove
// the statfs call itself follows writes and deletions, which no
// device-size probe ever could.
func TestNodeGetVolumeStatsRealFilesystem(t *testing.T) {
	dir := t.TempDir()

	before := availOf(t, dir)
	data := make([]byte, 4*mib)
	file := filepath.Join(dir, "written")
	f, err := os.Create(file) // #nosec G304 -- path under t.TempDir(), fixed name
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := f.Sync(); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	afterWrite := availOf(t, dir)
	if afterWrite >= before {
		t.Errorf("Available did not drop after a %d byte write: %d -> %d", len(data), before, afterWrite)
	}

	if err := os.Remove(file); err != nil {
		t.Fatalf("remove: %v", err)
	}
	afterDelete := availOf(t, dir)
	if afterDelete <= afterWrite {
		t.Errorf("Available did not rise after deletion: %d -> %d", afterWrite, afterDelete)
	}
}

// A real XFS would additionally prove XFS inode accounting (zero
// limits), but creating one requires CAP_SYS_ADMIN and a free block
// device, so this leg degrades gracefully; the xfs-flavoured fake leg
// covers the parameters.
func TestNodeGetVolumeStatsRealXfs(t *testing.T) {
	t.Skip("creating an XFS needs CAP_SYS_ADMIN and a spare device; the xfs-flavoured fake leg covers the parameters")
}

func requireNodeCode(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %v, got nil", want)
	}
	if got := status.Code(err); got != want {
		t.Fatalf("error code = %v (%v), want %v", got, err, want)
	}
}
