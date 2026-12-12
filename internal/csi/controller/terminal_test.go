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

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	csiclient "kubusan.io/kubusan/internal/csi/common/client"
	"kubusan.io/kubusan/internal/csi/controller"
)

// Issue #316 (KSA-17): the waits in CreateVolume, ControllerExpandVolume
// and CreateSnapshot must abort on a FRESH terminal Failed condition and
// surface the manager's message as FailedPrecondition, instead of
// polling Steps: math.MaxInt until the CSI deadline suffocates the RPC.

const missingVgMessage = "volume group \"vg0\" does not exist on any node with a fresh storage report"

// failVolume stamps a fresh (generation-aware) terminal failure on the
// volume's status, exactly the way the cluster managers do: Available
// gone, Failed True with the manager's message, observedGeneration
// matching the object's generation.
func failVolume(v *v1alpha1.Volume) {
	meta.RemoveStatusCondition(&v.Status.Conditions, v1alpha1.VolumeConditionAvailable)
	meta.SetStatusCondition(&v.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.VolumeConditionFailed,
		Status:             metav1.ConditionTrue,
		Reason:             v1alpha1.VolumeConditionFailedReasonVolumeGroupMissing,
		Message:            missingVgMessage,
		LastTransitionTime: metav1.Now(),
	})
	v.Status.ObservedGeneration = v.GetGeneration()
}

func newTerminalServer(objects ...client.Object) *controller.ControllerServer {
	fake := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(objects...).
		WithStatusSubresource(&v1alpha1.Volume{}, &v1alpha1.Snapshot{}).
		Build()
	return controller.NewControllerServer(&csiclient.CsiK8sClient{Client: fake})
}

// A Volume the manager terminally rejected fails CreateVolume
// immediately with FailedPrecondition carrying the manager's message.
func TestCreateVolumeAbortsOnTerminalFailure(t *testing.T) {
	failed := makeVolume(safeName, 100*mib, failVolume)
	s := newTerminalServer(failed)

	// No context deadline: the call must fail on its own, not on a
	// timeout - that is the whole point of the terminal condition.
	_, err := s.CreateVolume(context.Background(), createReq(safeName, 100*mib))
	requireCode(t, err, codes.FailedPrecondition)
	if !strings.Contains(err.Error(), missingVgMessage) {
		t.Errorf("error = %v, want it to carry the manager's message", err)
	}
	if !strings.Contains(err.Error(), v1alpha1.VolumeConditionFailedReasonVolumeGroupMissing) {
		t.Errorf("error = %v, want it to name the reason %q",
			err, v1alpha1.VolumeConditionFailedReasonVolumeGroupMissing)
	}
}

// A terminal verdict reported for an OLDER generation is stale: the
// spec changed and the manager has not re-evaluated, so the wait must
// keep waiting (here: until the test deadline) instead of failing the
// RPC on the stale verdict.
func TestCreateVolumeIgnoresStaleTerminalFailure(t *testing.T) {
	stale := makeVolume(safeName, 100*mib, func(v *v1alpha1.Volume) {
		failVolume(v)
		v.Status.ObservedGeneration = v.GetGeneration() - 1
		v.Spec.SizeBytes = 120 * mib // a newer spec than the verdict
	})
	s := newTerminalServer(stale)

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err := s.CreateVolume(ctx, createReq(safeName, 100*mib))
	if err == nil {
		t.Fatal("expected the wait to run into the deadline, got success")
	}
	if status.Code(err) == codes.FailedPrecondition {
		t.Errorf("stale verdict aborted the wait (%v), want a plain timeout", err)
	}
	if strings.Contains(err.Error(), v1alpha1.VolumeConditionFailedReasonVolumeGroupMissing) {
		t.Errorf("stale verdict surfaced in %v, want only the timeout", err)
	}
}

// An expansion against a terminally failed volume fails the same way.
func TestControllerExpandVolumeAbortsOnTerminalFailure(t *testing.T) {
	failed := makeVolume(safeName, 100*mib, failVolume)
	s := newTerminalServer(failed)

	_, err := s.ControllerExpandVolume(context.Background(), &csi.ControllerExpandVolumeRequest{
		VolumeId:      safeName,
		CapacityRange: &csi.CapacityRange{RequiredBytes: 200 * mib},
	})
	requireCode(t, err, codes.FailedPrecondition)
	if !strings.Contains(err.Error(), missingVgMessage) {
		t.Errorf("error = %v, want it to carry the manager's message", err)
	}
}

// The snapshot wait behaves identically: a terminally failed Snapshot
// CR fails CreateSnapshot immediately and explained.
func TestCreateSnapshotAbortsOnTerminalFailure(t *testing.T) {
	src := makeVolume("pvc-src", 100*mib, nil)
	failed := makeSnapshot(snapName, "pvc-src", func(s *v1alpha1.Snapshot) {
		meta.RemoveStatusCondition(&s.Status.Conditions, v1alpha1.SnapshotConditionAvailable)
		meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{
			Type:               v1alpha1.SnapshotConditionFailed,
			Status:             metav1.ConditionTrue,
			Reason:             v1alpha1.SnapshotConditionFailedReasonVolumeGroupMissing,
			Message:            missingVgMessage,
			LastTransitionTime: metav1.Now(),
		})
		s.Status.ObservedGeneration = s.GetGeneration()
	})
	s := newTerminalServer(src, failed)

	_, err := s.CreateSnapshot(context.Background(), createSnapReq(snapName, "pvc-src"))
	requireCode(t, err, codes.FailedPrecondition)
	if !strings.Contains(err.Error(), missingVgMessage) {
		t.Errorf("error = %v, want it to carry the manager's message", err)
	}
}
