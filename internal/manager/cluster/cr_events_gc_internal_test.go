// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/testutil/apievents"
)

// Issue #484: the abandoned-CR sweep already tells its Warning half
// (RetainedByPvObservation among others); this test pins the recovery
// half against the API server - when the CR's PersistentVolume is back,
// the stale absence record goes away with one Normal
// AbandonedVolumeCrRecovered event on the Volume CR, so `kubectl
// describe` shows the suspected-abandonment story closing.
func TestAbandonedCrSweepRecoveryEventOnVolumeCr(t *testing.T) {
	ctx := context.Background()
	const name = "pvc-0f47b0d6-2d3e-4f5a-8b9c-1d2e3f4a5b6c"

	volume := &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: config.Namespace,
			Annotations: map[string]string{
				config.ClaimRefAnnotation:    "default/ev-gc-claim",
				config.PvGoneSinceAnnotation: time.Now().Add(-time.Hour).Format(time.RFC3339),
			},
		},
		Spec: v1alpha1.VolumeSpec{
			VgName:      "vg-ev-gc",
			Mode:        v1alpha1.VolumeModeThin,
			WipePolicy:  v1alpha1.VolumeWipePolicyFull,
			Type:        v1alpha1.VolumeType{Block: &v1alpha1.VolumeTypeBlock{}},
			Contents:    v1alpha1.VolumeContents{ContentsType: v1alpha1.VolumeContentsTypeEmpty},
			AccessModes: []v1alpha1.VolumeAccessMode{v1alpha1.VolumeAccessModeSingleNodeMultiWriter},
			SizeBytes:   100 << 20,
		},
	}
	if err := TestEnvClient.Create(ctx, volume); err != nil {
		t.Fatalf("create Volume: %v", err)
	}
	t.Cleanup(func() { _ = TestEnvClient.Delete(ctx, volume) })

	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{
			AccessModes:                   []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			Capacity:                      corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("100Mi")},
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete,
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{Driver: "kubusan.io", VolumeHandle: name},
			},
		},
	}
	if err := TestEnvClient.Create(ctx, pv); err != nil {
		t.Fatalf("create PersistentVolume: %v", err)
	}
	t.Cleanup(func() { _ = TestEnvClient.Delete(ctx, pv) })

	rec := apievents.Recorder(t, TestEnvConfig, "abandoned-cr-sweep-test")
	scanAbandonedVolumeCrs(ctx, TestEnvClient, rec)

	// The recovery: the absence record is stale once the PV is back.
	apievents.Require(t, TestEnvClient, volume,
		corev1.EventTypeNormal, EventReasonAbandonedVolumeCrRecovered)

	// And the same pass tells the retention Warning on the CR: the PV
	// proved the volume was bound. (The sweep's pre-existing Warning
	// half of the story, asserted through the API as well.)
	apievents.Require(t, TestEnvClient, volume,
		corev1.EventTypeWarning, "RetainedByPvObservation")

	fresh := &v1alpha1.Volume{}
	if err := TestEnvClient.Get(ctx, client.ObjectKeyFromObject(volume), fresh); err != nil {
		t.Fatalf("get Volume: %v", err)
	}
	if _, present := fresh.Annotations[config.PvGoneSinceAnnotation]; present {
		t.Error("the stale absence record was not cleared")
	}

	// A follow-up sweep with the PV still present re-observes nothing
	// new: no second recovery event (the record is already gone).
	scanAbandonedVolumeCrs(ctx, TestEnvClient, rec)
	apievents.RequireCount(t, TestEnvClient, volume,
		corev1.EventTypeNormal, EventReasonAbandonedVolumeCrRecovered, 1)
}
