// SPDX-License-Identifier: Apache-2.0

// The expansion pipeline on the cluster side (issue #305, KSA-07):
// the resize marks the population stage of the expansion - a Linear
// volume goes un-available, the LV grows, and the enlarged size is
// published while the tail zeroing on the executor node has not even
// started.  Only the population node's DataSourceCompleted closes the
// expansion.  This test pins that intermediate state - the one the
// CSI-side wait predicate must not acknowledge - and the completion
// path out of it.

package cluster_test

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

func TestLinearResizeReArmsPopulationBeforeCompleting(t *testing.T) {
	noLvmOnCluster(t)
	provisionLinear(t, "vol-lin-repop")

	// Drive the original population to completion: the cluster then
	// declares the volume Available and releases the population label.
	volume := getVolume(t, "vol-lin-repop")
	meta.SetStatusCondition(&volume.Status.Conditions, metav1.Condition{
		Type: v1alpha1.VolumeConditionDataSourceCompleted, Status: metav1.ConditionTrue, Reason: "Completed",
	})
	if err := apiClient.Status().Update(context.Background(), volume); err != nil {
		t.Fatal(err)
	}
	if err := reconcile(t, "vol-lin-repop"); err != nil {
		t.Fatalf("reconcile after population: %v", err)
	}
	if !meta.IsStatusConditionTrue(getVolume(t, "vol-lin-repop").Status.Conditions,
		v1alpha1.VolumeConditionAvailable) {
		t.Fatal("fixture: volume not Available after initial population")
	}

	// Resize: the cluster marks the volume unavailable-while-resizing,
	// which starts by re-opening the population stage.
	resizeSpec(t, "vol-lin-repop", 300*mib)
	if err := reconcile(t, "vol-lin-repop"); err != nil {
		t.Fatalf("resize reconcile: %v", err)
	}
	volume = getVolume(t, "vol-lin-repop")
	if meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionDataSourceCompleted) {
		t.Error("resize must re-open DataSourceCompleted for a Linear volume")
	}

	// A node extends the LV and reports the grown size.
	reportLinearLvNodeStatus(t, "vol-lin-repop", 300*mib, "/dev/vg0/vol-lin-repop")
	if err := reconcile(t, "vol-lin-repop"); err != nil {
		t.Fatalf("reconcile after grow: %v", err)
	}

	// THE WINDOW: the enlarged size is published while the tail zeroing
	// has not run.  DataSourceCompleted stays false and the population
	// is re-armed on the executor node - what the CSI wait must treat
	// as "not done".
	volume = getVolume(t, "vol-lin-repop")
	if volume.Status.SizeBytes != 300*mib {
		t.Errorf("grown size not published: %d", volume.Status.SizeBytes)
	}
	if meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionDataSourceCompleted) {
		t.Error("population reported complete before the tail zeroing ran")
	}
	if meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionAvailable) {
		t.Error("volume Available before the expansion's population completed")
	}
	if node := volume.Labels[config.PopulationNodeLabel]; node != linExecutor {
		t.Errorf("population not re-armed on the executor node: label = %q, want %q", node, linExecutor)
	}

	// The node finishes zeroing: the expansion completes and the
	// population machinery stands down again.
	volume = getVolume(t, "vol-lin-repop")
	meta.SetStatusCondition(&volume.Status.Conditions, metav1.Condition{
		Type: v1alpha1.VolumeConditionDataSourceCompleted, Status: metav1.ConditionTrue, Reason: "Completed",
	})
	if err := apiClient.Status().Update(context.Background(), volume); err != nil {
		t.Fatal(err)
	}
	if err := reconcile(t, "vol-lin-repop"); err != nil {
		t.Fatalf("reconcile after zeroing: %v", err)
	}
	volume = getVolume(t, "vol-lin-repop")
	if !meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionAvailable) {
		t.Errorf("expansion did not complete after population: %+v", volume.Status.Conditions)
	}
	if _, labeled := volume.Labels[config.PopulationNodeLabel]; labeled {
		t.Error("population label not released after the completed expansion")
	}
}
