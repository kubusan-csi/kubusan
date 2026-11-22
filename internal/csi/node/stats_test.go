// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"gitlab.com/kubesan/kubesan/api/v1alpha1"
	"gitlab.com/kubesan/kubesan/internal/testutil/fakeexec"
)

func TestNodeGetVolumeStats(t *testing.T) {
	// A file system path that os.Stat accepts; the stats code never
	// reads it beyond existence, so an empty directory works.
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

	// Linear volumes report the cluster status size without probing the
	// dm device, so no external command runs.
	t.Run("linear volume uses status size", func(t *testing.T) {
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
		if resp.Usage[0].Total != 99*mib {
			t.Errorf("Total = %d, want %d", resp.Usage[0].Total, 99*mib)
		}
		if resp.VolumeCondition.Abnormal {
			t.Error("VolumeCondition.Abnormal = true, want false")
		}
	})

	t.Run("thin volume reads the dm device", func(t *testing.T) {
		fake := fakeexec.New(t)
		// dmsetup table prints "<offset> <sectors> <target> ..."; the
		// device size is 512 * sectors.
		fake.Add("dmsetup", 0, "0 2048 linear /dev/mapper/kubesan-lower-pvc-thin 0")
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
		fake := fakeexec.New(t)
		fake.Add("dmsetup", 1, "Device kubesan-upper-pvc-thin not found.")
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

func requireNodeCode(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %v, got nil", want)
	}
	if got := status.Code(err); got != want {
		t.Fatalf("error code = %v (%v), want %v", got, err, want)
	}
}
