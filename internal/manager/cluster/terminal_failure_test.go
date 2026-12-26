// SPDX-License-Identifier: Apache-2.0

package cluster_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/cluster"
)

// Issue #316 (KSA-17): definitive provisioning failures must become a
// terminal Failed condition on the CR (which the CSI waits abort on),
// while everything transient stays a plain retry WITHOUT a condition.
// The envtest API server has no KubuSanStorage controller running, so
// these tests write the aggregated status the way the storage
// reconciler would and drive the reconcilers directly.
//
// Every test uses its own volume group name: the inventory verdict is
// keyed by vgName, and an "absent volume group" verdict written for
// one test must not leak into any other test's volumes (including the
// vg0 flows in volume_controller_test.go).

// --- helpers -----------------------------------------------------------

func newThinVolumeInVg(name, vgName string) *v1alpha1.Volume {
	volume := newThinVolume(name)
	volume.Spec.VgName = vgName
	return volume
}

// writeStorageStatus creates a KubuSanStorage for vgName and stamps
// the aggregated status (Covered verdict plus one fresh node report
// that does NOT see the volume group) the way the KubuSanStorage
// controller would.  A fresh ObservedAt with covered=true models a
// COMPLETED inventory; mutateStorageStatus flips the individual
// fields the tests need.
func writeStorageStatus(t *testing.T, name, vgName string, covered bool) {
	t.Helper()
	storage := &v1alpha1.KubuSanStorage{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec: v1alpha1.KubuSanStorageSpec{
			VgName:  vgName,
			Devices: []v1alpha1.StorageDevice{},
		},
	}
	mustCreate(t, storage)

	storage.Status.ObservedGeneration = storage.Generation
	coveredStatus := metav1.ConditionFalse
	coveredReason := "MissingNodeReports"
	if covered {
		coveredStatus = metav1.ConditionTrue
		coveredReason = "AllNodesCovered"
	}
	meta.SetStatusCondition(&storage.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.StorageConditionCovered,
		Status:             coveredStatus,
		Reason:             coveredReason,
		Message:            "written by the terminal-failure test",
		LastTransitionTime: metav1.Now(),
	})
	storage.Status.Nodes = []v1alpha1.NodeStorageState{
		{
			Name:       "node-a",
			ObservedAt: metav1.NewTime(time.Now()),
			VgVisible:  false,
		},
	}
	if err := apiClient.Status().Update(context.Background(), storage); err != nil {
		t.Fatalf("write KubuSanStorage %s status: %v", name, err)
	}
}

func mutateStorageStatus(t *testing.T, name string, mutate func(*v1alpha1.KubuSanStorage)) {
	t.Helper()
	storage := &v1alpha1.KubuSanStorage{}
	key := client.ObjectKey{Name: name, Namespace: config.Namespace}
	if err := apiClient.Get(context.Background(), key, storage); err != nil {
		t.Fatalf("get KubuSanStorage %s: %v", name, err)
	}
	mutate(storage)
	if err := apiClient.Status().Update(context.Background(), storage); err != nil {
		t.Fatalf("update KubuSanStorage %s status: %v", name, err)
	}
}

func requireVolumeTerminalFailure(t *testing.T, volumeName, wantReason, wantMessageSubstr string) {
	t.Helper()
	volume := getVolume(t, volumeName)
	cond := meta.FindStatusCondition(volume.Status.Conditions, v1alpha1.VolumeConditionFailed)
	if cond == nil {
		t.Fatalf("Volume %s has no Failed condition: %+v", volumeName, volume.Status.Conditions)
	}
	if cond.Status != metav1.ConditionTrue {
		t.Errorf("Failed = %v, want True (conditions: %+v)", cond.Status, volume.Status.Conditions)
	}
	if cond.Reason != wantReason {
		t.Errorf("Failed reason = %q, want %q", cond.Reason, wantReason)
	}
	if !strings.Contains(cond.Message, wantMessageSubstr) {
		t.Errorf("Failed message = %q, want it to contain %q", cond.Message, wantMessageSubstr)
	}
	// The verdict must be stamped for the generation it was computed
	// for - that is what makes it terminal (vs. stale) for the CSI
	// wait.
	if volume.Status.ObservedGeneration != volume.Generation {
		t.Errorf("observedGeneration = %d, want the volume's generation %d",
			volume.Status.ObservedGeneration, volume.Generation)
	}
}

func requireNoTerminalFailure(t *testing.T, volumeName string) {
	t.Helper()
	volume := getVolume(t, volumeName)
	if cond := meta.FindStatusCondition(volume.Status.Conditions, v1alpha1.VolumeConditionFailed); cond != nil {
		t.Errorf("Volume %s must carry no Failed condition while failures are transient: %+v",
			volumeName, cond)
	}
}

// --- definitive: volume group missing from a completed inventory ----

// A completed inventory (Covered=True, fresh reports) in which no node
// sees the volume group is definitive: the reconcile must report the
// terminal condition with the manager's explanation and stop
// requeueing, so the waiting CreateVolume RPC can fail immediately.
func TestVolumeTerminalFailureWhenVolumeGroupMissing(t *testing.T) {
	writeStorageStatus(t, "storage-missing", "vg-missing", true)
	mustCreate(t, newThinVolumeInVg("vol-vgmissing", "vg-missing"))

	if err := reconcile(t, "vol-vgmissing"); err != nil {
		t.Fatalf("reconcile err = %v, want nil (terminal verdict)", err)
	}
	requireVolumeTerminalFailure(t, "vol-vgmissing",
		v1alpha1.VolumeConditionFailedReasonVolumeGroupMissing,
		// Issue #484 gap 3: the verdict names the inventory gauge it
		// was decided from (docs/15 "From conditions to metrics").
		`see metric kubusan_storage_vg_exists{vg="vg-missing"}`)

	// Re-reconciling keeps the verdict stable (no flicker) and never
	// starts blob work: no ThinPoolLv was created behind the verdict.
	if err := reconcile(t, "vol-vgmissing"); err != nil {
		t.Fatalf("second reconcile err = %v, want nil", err)
	}
	requireVolumeTerminalFailure(t, "vol-vgmissing",
		v1alpha1.VolumeConditionFailedReasonVolumeGroupMissing,
		`see metric kubusan_storage_vg_exists{vg="vg-missing"}`)
	pool := &v1alpha1.ThinPoolLv{}
	err := apiClient.Get(context.Background(),
		client.ObjectKey{Name: "vol-vgmissing", Namespace: config.Namespace}, pool)
	if err == nil {
		t.Error("a terminally failed volume must not have created its ThinPoolLv")
	}
}

// The snapshot reconciler reports the same verdict on Snapshot CRs.
func TestSnapshotTerminalFailureWhenVolumeGroupMissing(t *testing.T) {
	writeStorageStatus(t, "storage-snapmissing", "vg-snapmissing", true)

	snapshot := &v1alpha1.Snapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snap-vgmissing", Namespace: config.Namespace},
		Spec: v1alpha1.SnapshotSpec{
			VgName:       "vg-snapmissing",
			SourceVolume: "pvc-some-source",
		},
	}
	mustCreate(t, snapshot)

	r := &cluster.SnapshotReconciler{Client: apiClient, Scheme: config.Scheme}
	result, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: client.ObjectKey{Name: "snap-vgmissing", Namespace: config.Namespace}})
	if err != nil {
		t.Fatalf("reconcile err = %v, want nil (terminal verdict)", err)
	}
	if result.RequeueAfter != 0 {
		t.Errorf("result = %+v, want no requeue behind a terminal verdict", result)
	}

	updated := &v1alpha1.Snapshot{}
	if err := apiClient.Get(context.Background(),
		client.ObjectKey{Name: "snap-vgmissing", Namespace: config.Namespace}, updated); err != nil {
		t.Fatalf("get Snapshot: %v", err)
	}
	cond := meta.FindStatusCondition(updated.Status.Conditions, v1alpha1.SnapshotConditionFailed)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("Snapshot has no terminal Failed condition: %+v", updated.Status.Conditions)
	}
	if cond.Reason != v1alpha1.SnapshotConditionFailedReasonVolumeGroupMissing {
		t.Errorf("reason = %q, want %q", cond.Reason, v1alpha1.SnapshotConditionFailedReasonVolumeGroupMissing)
	}
	if !strings.Contains(cond.Message, "vg-snapmissing") {
		t.Errorf("message = %q, want it to name the volume group", cond.Message)
	}
	// Issue #484 gap 3: same metric reference contract as the Volume
	// verdict (docs/15 "From conditions to metrics").
	if !strings.Contains(cond.Message,
		`see metric kubusan_storage_vg_exists{vg="vg-snapmissing"}`) {
		t.Errorf("message must carry the metric reference: %q", cond.Message)
	}
	if updated.Status.ObservedGeneration != updated.Generation {
		t.Errorf("observedGeneration = %d, want generation %d",
			updated.Status.ObservedGeneration, updated.Generation)
	}
}

// --- retryable: inventory incomplete or unreadable -------------------

// An inventory the fleet has not finished filling (Covered False, or
// no fresh reports, or no KubuSanStorage for the volume group) means
// the verdict is unknown, not negative: keep retrying silently.
func TestVolumeKeepsRetryingWhileInventoryIncomplete(t *testing.T) {
	t.Run("covered false keeps provisioning", func(t *testing.T) {
		writeStorageStatus(t, "storage-notcovered", "vg-notcovered", false)
		mustCreate(t, newThinVolumeInVg("vol-notcovered", "vg-notcovered"))

		if err := reconcile(t, "vol-notcovered"); err != nil {
			t.Fatalf("reconcile err = %v, want nil (retryable)", err)
		}
		requireNoTerminalFailure(t, "vol-notcovered")
		// The ordinary flow proceeded: the ThinPoolLv exists.
		getThinPoolLv(t, "vol-notcovered")
	})

	t.Run("no fresh reports keeps provisioning", func(t *testing.T) {
		writeStorageStatus(t, "storage-stale", "vg-stale", true)
		mutateStorageStatus(t, "storage-stale", func(storage *v1alpha1.KubuSanStorage) {
			storage.Status.Nodes[0].ObservedAt = metav1.NewTime(time.Now().Add(-time.Hour))
		})

		mustCreate(t, newThinVolumeInVg("vol-stalereports", "vg-stale"))
		if err := reconcile(t, "vol-stalereports"); err != nil {
			t.Fatalf("reconcile err = %v, want nil (retryable)", err)
		}
		requireNoTerminalFailure(t, "vol-stalereports")
	})

	t.Run("volume group without KubuSanStorage keeps provisioning", func(t *testing.T) {
		// No storage CR for the volume group (managed outside the CR,
		// or the operator has not created one yet): no completed
		// report exists, hence no terminal verdict.
		mustCreate(t, newThinVolumeInVg("vol-nostorage", "vg-nostorage"))
		if err := reconcile(t, "vol-nostorage"); err != nil {
			t.Fatalf("reconcile err = %v, want nil (retryable)", err)
		}
		requireNoTerminalFailure(t, "vol-nostorage")
	})
}

// blipClient fails List calls for one object type, modelling an API
// server that briefly refuses that very read.
type blipClient struct {
	client.Client
	listErr error
}

func (c *blipClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*v1alpha1.KubuSanStorageList); ok {
		return c.listErr
	}
	return c.Client.List(ctx, list, opts...)
}

// A brief failure to read the inventory (API blip) is transient: the
// reconcile retries with the error and the CR stays free of any
// Failed condition.
func TestVolumeInventoryReadFailureStaysRetryable(t *testing.T) {
	mustCreate(t, newThinVolumeInVg("vol-apiblipped", "vg-apiblipped"))

	blip := errors.New("etcdserver: request timed out")
	failing := &blipClient{Client: apiClient, listErr: blip}

	r := &cluster.VolumeReconciler{Client: failing, Scheme: config.Scheme}
	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: client.ObjectKey{Name: "vol-apiblipped", Namespace: config.Namespace}})
	if !errors.Is(err, blip) {
		t.Fatalf("reconcile err = %v, want the transient List error to propagate for a retry", err)
	}
	requireNoTerminalFailure(t, "vol-apiblipped")
}

// --- recovery ---------------------------------------------------------

// Once the volume group appears in the completed inventory, the
// verdict is cleared with a single False transition and provisioning
// resumes.
func TestVolumeTerminalFailureClearsWhenVolumeGroupAppears(t *testing.T) {
	writeStorageStatus(t, "storage-reappears", "vg-reappears", true)
	mustCreate(t, newThinVolumeInVg("vol-reappears", "vg-reappears"))

	if err := reconcile(t, "vol-reappears"); err != nil {
		t.Fatalf("reconcile err = %v, want nil", err)
	}
	requireVolumeTerminalFailure(t, "vol-reappears",
		v1alpha1.VolumeConditionFailedReasonVolumeGroupMissing, "vg-reappears")

	mutateStorageStatus(t, "storage-reappears", func(storage *v1alpha1.KubuSanStorage) {
		storage.Status.Nodes[0].VgVisible = true
		storage.Status.Nodes[0].ObservedAt = metav1.NewTime(time.Now())
	})

	if err := reconcile(t, "vol-reappears"); err != nil {
		t.Fatalf("reconcile after the volume group appeared = %v, want nil", err)
	}
	volume := getVolume(t, "vol-reappears")
	cond := meta.FindStatusCondition(volume.Status.Conditions, v1alpha1.VolumeConditionFailed)
	if cond == nil {
		t.Fatal("Failed condition vanished instead of transitioning to False")
	}
	if cond.Status != metav1.ConditionFalse {
		t.Errorf("Failed = %v, want False after recovery", cond.Status)
	}
	if cond.Reason != v1alpha1.VolumeConditionFailedReasonReconciling {
		t.Errorf("reason = %q, want %q", cond.Reason, v1alpha1.VolumeConditionFailedReasonReconciling)
	}
	// Provisioning resumed: the ThinPoolLv now exists.
	getThinPoolLv(t, "vol-reappears")

	// Further reconciles must not touch the condition again (one
	// False transition, then silence - no flicker).
	before := getVolume(t, "vol-reappears")
	if err := reconcile(t, "vol-reappears"); err != nil {
		t.Fatalf("third reconcile = %v, want nil", err)
	}
	after := getVolume(t, "vol-reappears")
	beforeCond := meta.FindStatusCondition(before.Status.Conditions, v1alpha1.VolumeConditionFailed)
	afterCond := meta.FindStatusCondition(after.Status.Conditions, v1alpha1.VolumeConditionFailed)
	if !beforeCond.LastTransitionTime.Equal(&afterCond.LastTransitionTime) {
		t.Errorf("Failed condition transitioned again: %v -> %v",
			beforeCond.LastTransitionTime, afterCond.LastTransitionTime)
	}
}

// A plain transient reconcile state (here: the pending node work on
// an ordinary volume) must never make the Failed condition appear,
// however often the reconciler retries.
func TestTransientReconcileErrorsNeverSetFailed(t *testing.T) {
	mustCreate(t, newThinVolume("vol-transient"))

	for i := 0; i < 3; i++ {
		if err := reconcile(t, "vol-transient"); err != nil {
			t.Fatalf("reconcile %d = %v, want nil", i, err)
		}
		requireNoTerminalFailure(t, "vol-transient")
	}
}
