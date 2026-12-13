// SPDX-License-Identifier: Apache-2.0

// Deletion while population runs (issue #306, assessment KSA-18).
//
// The cluster's deleting pass used to delete the populationNode label
// unconditionally.  Once it was gone, the population node had no entry
// left into its cancel/deactivate branch: the LV stayed active, the
// lvremove of the shared-VG LV failed forever (permanent teardown
// wedge, finalizer stuck), and a background dd could outlive the CR -
// into a recreation under the same name.
//
// The contract these tests pin: while the population label exists, the
// teardown waits for the node's PopulationQuiesced confirmation -
// neither the label cleanup, the clone-source release, nor the blob
// removal may proceed before it - and completes normally once the
// witness arrived.  No source snapshot may be released under a still
// running device work, and no finalizer may get stuck.

package cluster_test

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/common/util"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// markVolumeQuiesced plays the population node: the device work is
// stopped and taken down, confirmed on the Volume status.
func markVolumeQuiesced(t *testing.T, name string) {
	t.Helper()
	volume := getVolume(t, name)
	meta.SetStatusCondition(&volume.Status.Conditions, metav1.Condition{
		Type:   v1alpha1.VolumeConditionPopulationQuiesced,
		Status: metav1.ConditionTrue,
		Reason: "Quiesced",
	})
	if err := apiClient.Status().Update(context.Background(), volume); err != nil {
		t.Fatalf("mark %s quiesced: %v", name, err)
	}
}

// A linear volume deleted mid-population: the deleting pass must keep
// the population label (and everything hanging off it) until the node
// confirms quiescence; only then may it request the LV removal, and
// the Volume then goes away without a stuck finalizer.
func TestLinearDeletionWaitsForPopulationQuiescence(t *testing.T) {
	noLvmOnCluster(t)
	provisionLinear(t, "vol-lin-quiesce") // LvCreated, population label set, DataSourceCompleted pending

	volume := getVolume(t, "vol-lin-quiesce")
	if _, labeled := volume.Labels[config.PopulationNodeLabel]; !labeled {
		t.Fatal("fixture: population label missing before deletion")
	}
	if err := apiClient.Delete(context.Background(), volume); err != nil {
		t.Fatal(err)
	}

	// Without the quiescence witness the teardown must hold every
	// door: no label release, no Remove request.
	if err := reconcile(t, "vol-lin-quiesce"); err != nil {
		if _, pending := err.(*util.WatchPending); !pending {
			t.Fatalf("deleting reconcile before quiescence: %v", err)
		}
		t.Errorf("teardown proceeded before the node confirmed quiescence: %v", err)
	}
	volume = getVolume(t, "vol-lin-quiesce")
	if _, labeled := volume.Labels[config.PopulationNodeLabel]; !labeled {
		t.Errorf("population label released before the node confirmed quiescence "+
			"(the node loses its teardown barrier, the LV stays active, deletion wedges): %v", volume.Labels)
	}
	if mode := getLinearLv(t, "vol-lin-quiesce").Spec.Mode; mode == v1alpha1.LinearLvModeRemove {
		t.Error("LV removal requested under a population that has not quiesced")
	}
	if !controllerutil.ContainsFinalizer(volume, config.Finalizer) {
		t.Error("finalizer released before quiescence")
	}

	// The node stops its device work, deactivates the LV and confirms.
	markVolumeQuiesced(t, "vol-lin-quiesce")
	err := reconcile(t, "vol-lin-quiesce")
	if _, pending := err.(*util.WatchPending); !pending {
		t.Fatalf("reconcile after quiescence err = %v, want WatchPending on the Remove request", err)
	}
	if _, labeled := getVolume(t, "vol-lin-quiesce").Labels[config.PopulationNodeLabel]; labeled {
		t.Error("population label not released after quiescence")
	}
	if mode := getLinearLv(t, "vol-lin-quiesce").Spec.Mode; mode != v1alpha1.LinearLvModeRemove {
		t.Errorf("request mode = %q after quiescence, want Remove", mode)
	}

	// The node completes the removal: no finalizer may remain.
	reportLinearLvNodeStatus(t, "vol-lin-quiesce", 0, "")
	if err := reconcile(t, "vol-lin-quiesce"); err != nil {
		t.Fatalf("reconcile after removal completed: %v", err)
	}
	err = apiClient.Get(context.Background(),
		types.NamespacedName{Name: "vol-lin-quiesce", Namespace: config.Namespace}, &v1alpha1.Volume{})
	if !errors.IsNotFound(err) {
		t.Errorf("volume still present after confirmed removal: %v", err)
	}
}

// A clone target deleted mid-copy: releasing the temporary source
// snapshot (and deactivating it) under a still running dd is exactly
// what the quiescence witness prevents.  Until then the CloneSourceLabel
// bookkeeping and the snapshot itself must stay untouched; once the
// witness arrived, the ordinary cleanup completes and the source pool
// is left as if the clone never happened.
func TestCloneDeletionWaitsForQuiescenceBeforeReleasingSource(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "104857600")

	cloneFixture(t, "vol-q-src", "vol-q-tgt", map[string]string{
		config.CloneSourceLabel:    "vol-q-src",
		config.PopulationNodeLabel: config.LocalNodeName,
	})

	volume := getVolume(t, "vol-q-tgt")
	if err := apiClient.Delete(context.Background(), volume); err != nil {
		t.Fatal(err)
	}
	if err := reconcile(t, "vol-q-tgt"); err != nil {
		if _, pending := err.(*util.WatchPending); !pending {
			t.Fatalf("deleting reconcile before quiescence: %v", err)
		}
		t.Errorf("teardown proceeded before the node confirmed quiescence: %v", err)
	}

	volume = getVolume(t, "vol-q-tgt")
	if _, labeled := volume.Labels[config.PopulationNodeLabel]; !labeled {
		t.Error("population label released before quiescence")
	}
	if _, labeled := volume.Labels[config.CloneSourceLabel]; !labeled {
		t.Error("clone source label released before quiescence (the cleanup bookkeeping must survive until then)")
	}
	pool := getThinPoolLv(t, "vol-q-src")
	if lv := pool.Spec.FindThinLv("thin-clone-vol-q-tgt"); lv == nil {
		t.Error("the temporary clone snapshot was released under a population that has not quiesced")
	}

	// Quiesced: the ordinary teardown releases everything.
	markVolumeQuiesced(t, "vol-q-tgt")
	for round := 0; round < 12; round++ {
		if err := reconcile(t, "vol-q-tgt"); err != nil {
			if _, pending := err.(*util.WatchPending); !pending {
				t.Fatalf("round %d after quiescence: %v", round, err)
			}
		}
		gone := &v1alpha1.Volume{}
		if err := apiClient.Get(context.Background(),
			types.NamespacedName{Name: "vol-q-tgt", Namespace: config.Namespace}, gone); errors.IsNotFound(err) {
			break
		}
		reportNodePoolState(t, "vol-q-src")
	}
	assertCloneSourceReleased(t, "vol-q-src", "vol-q-tgt")
}
