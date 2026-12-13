// SPDX-License-Identifier: Apache-2.0

// Linear expansion must not acknowledge before the population stage
// of the expansion (the tail zeroing of the newly grown space) is
// done - issue #305, assessment KSA-07.
//
// The cluster resize pass marks DataSourceCompleted false ("volume is
// unavailable while resizing") and writes the enlarged
// Status.SizeBytes while the population node still has to zero the
// tail.  Waiting on size alone acknowledged the PVC resize with the
// wipe running underneath - and a manager restart between lvextend
// and the zeroing left nothing that would ever re-fail the
// acknowledgment, because from the size's point of view everything was
// already done.

package controller_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"kubusan.io/kubusan/api/v1alpha1"
)

// resizingLinearVolumeAtGrownSize reproduces the mid-resize status of
// a Linear volume: the LV is extended and the enlarged size published,
// but the population stage (tail zeroing) has not completed.
func resizingLinearVolumeAtGrownSize(name string, specBytes, statusBytes int64) *v1alpha1.Volume {
	return makeVolume(name, specBytes, func(v *v1alpha1.Volume) {
		v.Spec.Mode = v1alpha1.VolumeModeLinear
		v.Status.SizeBytes = statusBytes
		meta.RemoveStatusCondition(&v.Status.Conditions, v1alpha1.VolumeConditionAvailable)
		meta.SetStatusCondition(&v.Status.Conditions, metav1.Condition{
			Type:    v1alpha1.VolumeConditionDataSourceCompleted,
			Status:  metav1.ConditionFalse,
			Reason:  "Resizing",
			Message: "volume is unavailable while resizing",
		})
	})
}

// The size already equals the request while DataSourceCompleted is
// pending: the RPC must keep waiting, not acknowledge.
func TestControllerExpandLinearWaitsForPopulation(t *testing.T) {
	s := newServer(t, resizingLinearVolumeAtGrownSize("pvc-lin-pop", 100*mib, 200*mib))

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err := s.ControllerExpandVolume(ctx, expandReq("pvc-lin-pop", 200*mib))
	if err == nil {
		t.Fatal("expansion acknowledged while the tail zeroing (population) had not completed")
	}
	// The wait must simply still be waiting - not any other verdict.
	if status.Code(err) == codes.FailedPrecondition {
		t.Errorf("wait aborted with a verdict instead of staying pending: %v", err)
	}
	if !strings.Contains(err.Error(), "deadline") {
		t.Logf("wait ended with: %v", err)
	}
}

// Once the population stage reports done next to the grown size, the
// same request succeeds immediately - the expansion stays an
// idempotent, repeatedly-answerable wait like every other stage.
func TestControllerExpandLinearAcksAfterPopulation(t *testing.T) {
	vol := resizingLinearVolumeAtGrownSize("pvc-lin-popdone", 100*mib, 200*mib)
	meta.SetStatusCondition(&vol.Status.Conditions, metav1.Condition{
		Type:    v1alpha1.VolumeConditionDataSourceCompleted,
		Status:  metav1.ConditionTrue,
		Reason:  "Completed",
		Message: "population from data source completed",
	})
	s := newServer(t, vol)

	resp, err := s.ControllerExpandVolume(context.Background(), expandReq("pvc-lin-popdone", 200*mib))
	if err != nil {
		t.Fatalf("expansion after completed population: %v", err)
	}
	if resp.CapacityBytes != 200*mib {
		t.Errorf("CapacityBytes = %d, want %d", resp.CapacityBytes, 200*mib)
	}
}

// A THIN volume expansion is not affected: the thin target reads back
// zeros without a wipe, so the size remains the whole contract.
func TestControllerExpandThinStillAcksOnSize(t *testing.T) {
	vol := makeVolume("pvc-thin-size", 100*mib, func(v *v1alpha1.Volume) {
		v.Status.SizeBytes = 200 * mib
	})
	s := newServer(t, vol)

	resp, err := s.ControllerExpandVolume(context.Background(), expandReq("pvc-thin-size", 200*mib))
	if err != nil {
		t.Fatalf("thin expansion on size: %v", err)
	}
	if resp.CapacityBytes != 200*mib {
		t.Errorf("CapacityBytes = %d, want %d", resp.CapacityBytes, 200*mib)
	}
}
