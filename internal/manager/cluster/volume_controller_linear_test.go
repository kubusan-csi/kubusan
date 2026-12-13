// SPDX-License-Identifier: Apache-2.0

// Cluster-side tests for the Linear lifecycle routing of issue #304: the
// VolumeReconciler's Linear branch must drive LinearLv request CRs
// (create/grow/remove) and publish Volume status only after a node
// reported LVMComplete (safe-to-publish).  The cluster controller runs NO
// LVM: every test installs a fakeexec whose "lvm" always fails, so a host
// command slipping back into this controller is a hard test failure.
// The node manager's side of each exchange is simulated by writing the
// LinearLv status the way internal/manager/node/linearlv_node_controller.go
// produces it (same pattern as writeThinPoolLvStatus for the thin path).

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

const linExecutor = "storage-node-1"

// noLvmOnCluster installs the host-command fake whose lvm always fails:
// it pins that the cluster controller keeps zero LVM invocations (issue
// #304 is precisely that it has no host access).
func noLvmOnCluster(t *testing.T) {
	t.Helper()
	fake := fakeexec.New(t)
	fake.Add("lvm", 1, "refused: cluster controller has no host access")
	t.Cleanup(func() {
		if calls := fake.Calls("lvm"); len(calls) != 0 {
			t.Errorf("cluster controller ran %d LVM invocations, want 0: %v", len(calls), calls)
		}
	})
}

func getLinearLv(t *testing.T, name string) *v1alpha1.LinearLv {
	t.Helper()
	linearLv := &v1alpha1.LinearLv{}
	if err := apiClient.Get(context.Background(),
		types.NamespacedName{Name: name, Namespace: config.Namespace}, linearLv); err != nil {
		t.Fatalf("get LinearLv %s: %v", name, err)
	}
	return linearLv
}

// reportLinearLvNodeStatus plays the node manager: complete the CURRENT
// generation of the request the way the node executor would.
func reportLinearLvNodeStatus(t *testing.T, name string, sizeBytes int64, lvPath string) {
	t.Helper()
	linearLv := getLinearLv(t, name)
	linearLv.Status.Phase = v1alpha1.LinearLvPhaseLVMComplete
	linearLv.Status.ObservedGeneration = linearLv.Generation
	linearLv.Status.ExecutorNode = linExecutor
	linearLv.Status.SizeBytes = sizeBytes
	linearLv.Status.LvPath = lvPath
	if err := apiClient.Status().Update(context.Background(), linearLv); err != nil {
		t.Fatalf("report LinearLv %s status: %v", name, err)
	}
}

// reconcileLinearVolume provisions a linear volume up to the published
// create: request observed, node reported the LV, cluster published LvCreated.
func provisionLinear(t *testing.T, name string) {
	t.Helper()
	mustCreate(t, newLinearVolume(name))
	if err := reconcile(t, name); err != nil {
		t.Fatalf("first reconcile of %s: %v", name, err)
	}
	reportLinearLvNodeStatus(t, name, 100*mib, "/dev/vg0/"+name)
	if err := reconcile(t, name); err != nil {
		t.Fatalf("second reconcile of %s: %v", name, err)
	}
}

// The create cycle: request created Pending by the volume reconcile, the
// volume stays unpublished until the node reports LVMComplete, then the
// cluster publishes (LvCreated, path, size, Published phase) and directs
// population to the EXECUTOR node - never the cluster pod's own node
// (the blob_manager_linear.go:81 trap of issue #304).
func TestLinearVolumeCreateCycle(t *testing.T) {
	noLvmOnCluster(t)
	mustCreate(t, newLinearVolume("vol-lin-create"))

	if err := reconcile(t, "vol-lin-create"); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}

	linearLv := getLinearLv(t, "vol-lin-create")
	if linearLv.Spec.Mode != v1alpha1.LinearLvModeCreate {
		t.Errorf("request mode = %q, want Create", linearLv.Spec.Mode)
	}
	if linearLv.Spec.RequestedSizeBytes != 100*mib {
		t.Errorf("requestedSizeBytes = %d, want %d", linearLv.Spec.RequestedSizeBytes, 100*mib)
	}
	if linearLv.Spec.VolumeName != "vol-lin-create" || linearLv.Spec.VgName != testVg {
		t.Errorf("request identity mismatch: %+v", linearLv.Spec)
	}

	volume := getVolume(t, "vol-lin-create")
	if !controllerutil.ContainsFinalizer(volume, config.Finalizer) {
		t.Error("volume finalizer missing")
	}
	owned := false
	for _, ref := range linearLv.OwnerReferences {
		if ref.UID == volume.UID && ref.Kind == "Volume" {
			owned = true
		}
	}
	if !owned {
		t.Error("LinearLv has no owner reference to the Volume; Owns() watch cannot fire")
	}
	if meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionLvCreated) {
		t.Error("LvCreated published before the node completed the LV (safe-to-publish violated)")
	}
	if volume.Status.SizeBytes != 0 {
		t.Errorf("status.sizeBytes = %d before completion, want 0", volume.Status.SizeBytes)
	}

	// Node completes the LVM work.
	reportLinearLvNodeStatus(t, "vol-lin-create", 100*mib, "/dev/vg0/vol-lin-create")
	if err := reconcile(t, "vol-lin-create"); err != nil {
		t.Fatalf("reconcile after LVMComplete: %v", err)
	}

	volume = getVolume(t, "vol-lin-create")
	if !meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionLvCreated) {
		t.Errorf("LvCreated not published after node completion: %+v", volume.Status.Conditions)
	}
	if volume.Status.Path != "/dev/vg0/vol-lin-create" {
		t.Errorf("status.path = %q", volume.Status.Path)
	}
	if volume.Status.SizeBytes != 100*mib {
		t.Errorf("status.sizeBytes = %d, want %d", volume.Status.SizeBytes, 100*mib)
	}

	linearLv = getLinearLv(t, "vol-lin-create")
	if linearLv.Status.Phase != v1alpha1.LinearLvPhasePublished {
		t.Errorf("request phase = %q, want Published", linearLv.Status.Phase)
	}

	// Population must be directed at the executor node (where the LV was
	// realized), and NOT at config.LocalNodeName (the cluster pod).
	if node := volume.Labels[config.PopulationNodeLabel]; node != linExecutor {
		t.Errorf("populationNode label = %q, want executor %q", node, linExecutor)
	}
	if node, ok := volume.Labels[config.PopulationNodeLabel]; ok && node == "manager-node" {
		t.Error("population node regressed to the cluster manager's node (issue #304 trap)")
	}

	// Available only comes after the node-side population (issue #305's
	// domain): simulate its completion, then expect Available and the
	// population label cleaned up.
	volume = getVolume(t, "vol-lin-create")
	meta.SetStatusCondition(&volume.Status.Conditions, metav1.Condition{
		Type: v1alpha1.VolumeConditionDataSourceCompleted, Status: metav1.ConditionTrue, Reason: "Completed",
	})
	if err := apiClient.Status().Update(context.Background(), volume); err != nil {
		t.Fatal(err)
	}
	if err := reconcile(t, "vol-lin-create"); err != nil {
		t.Fatalf("reconcile after population: %v", err)
	}
	volume = getVolume(t, "vol-lin-create")
	if !meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionAvailable) {
		t.Errorf("volume not Available after population: %+v", volume.Status.Conditions)
	}
	if _, ok := volume.Labels[config.PopulationNodeLabel]; ok {
		t.Error("populationNode label not cleaned up on Available")
	}
}

// Deletion routes through the same request: mode flips to Remove, the
// Volume finalizer holds until the node reports LVMComplete of that
// generation, and only then does the Volume go away.
func TestLinearVolumeDeletionHoldsFinalizer(t *testing.T) {
	noLvmOnCluster(t)
	provisionLinear(t, "vol-lin-del")

	volume := getVolume(t, "vol-lin-del")
	if err := apiClient.Delete(context.Background(), volume); err != nil {
		t.Fatal(err)
	}
	// The population this provisioning directed at the executor node
	// is quiesced before the teardown may move on (issue #306).
	markVolumeQuiesced(t, "vol-lin-del")

	// Step 1: the controller requests removal; the node has not acted.
	err := reconcile(t, "vol-lin-del")
	if _, ok := err.(*util.WatchPending); !ok {
		t.Fatalf("reconcile err = %v, want *util.WatchPending", err)
	}
	linearLv := getLinearLv(t, "vol-lin-del")
	if linearLv.Spec.Mode != v1alpha1.LinearLvModeRemove {
		t.Errorf("request mode = %q, want Remove", linearLv.Spec.Mode)
	}
	if linearLv.Status.ObservedGeneration >= linearLv.Generation {
		t.Error("Remove generation must be newer than the last observed status")
	}
	volume = getVolume(t, "vol-lin-del")
	if !controllerutil.ContainsFinalizer(volume, config.Finalizer) {
		t.Fatal("volume finalizer released before the LV was removed")
	}

	// Step 2: node completes the removal; the finalizer releases.
	reportLinearLvNodeStatus(t, "vol-lin-del", 0, "")
	if err := reconcile(t, "vol-lin-del"); err != nil {
		t.Fatalf("reconcile after removal completed: %v", err)
	}
	err = apiClient.Get(context.Background(),
		types.NamespacedName{Name: "vol-lin-del", Namespace: config.Namespace}, &v1alpha1.Volume{})
	if !errors.IsNotFound(err) {
		t.Errorf("volume still present after LVMComplete(Remove): %v", err)
	}
}

// Grow: a spec resize raises requestedSizeBytes monotonically, re-marks
// the request Grow, bumps its generation and keeps the published size
// until the node reports the extended LV.  An old claim/completion of the
// previous generation must never satisfy the new one.
func TestLinearVolumeGrowMonotonicGeneration(t *testing.T) {
	noLvmOnCluster(t)
	provisionLinear(t, "vol-lin-grow")

	created := getLinearLv(t, "vol-lin-grow")
	gen1 := created.Generation
	if gen1 < 1 {
		t.Fatalf("unexpected LinearLv generation %d after provisioning", gen1)
	}

	resizeSpec(t, "vol-lin-grow", 300*mib)
	if err := reconcile(t, "vol-lin-grow"); err != nil {
		t.Fatalf("resize reconcile: %v", err)
	}

	grown := getLinearLv(t, "vol-lin-grow")
	if grown.Spec.RequestedSizeBytes != 300*mib {
		t.Errorf("requestedSizeBytes = %d, want %d", grown.Spec.RequestedSizeBytes, 300*mib)
	}
	if grown.Spec.Mode != v1alpha1.LinearLvModeGrow {
		t.Errorf("request mode = %q, want Grow", grown.Spec.Mode)
	}
	if grown.Generation <= gen1 {
		t.Errorf("generation did not advance: %d -> %d", gen1, grown.Generation)
	}
	volume := getVolume(t, "vol-lin-grow")
	if volume.Status.SizeBytes != 100*mib {
		t.Errorf("status.sizeBytes = %d before node growth report, want the old %d",
			volume.Status.SizeBytes, 100*mib)
	}

	// A stale completion of the previous generation must NOT publish.
	stale := getLinearLv(t, "vol-lin-grow")
	stale.Status.Phase = v1alpha1.LinearLvPhaseLVMComplete
	stale.Status.ObservedGeneration = gen1
	stale.Status.SizeBytes = 300 * mib
	if err := apiClient.Status().Update(context.Background(), stale); err != nil {
		t.Fatal(err)
	}
	if err := reconcile(t, "vol-lin-grow"); err != nil {
		t.Fatalf("reconcile against stale completion: %v", err)
	}
	if v := getVolume(t, "vol-lin-grow"); v.Status.SizeBytes != 100*mib {
		t.Errorf("status.sizeBytes published from a stale generation: %d", v.Status.SizeBytes)
	}

	// The node completes the CURRENT generation.
	reportLinearLvNodeStatus(t, "vol-lin-grow", 300*mib, "/dev/vg0/vol-lin-grow")
	if err := reconcile(t, "vol-lin-grow"); err != nil {
		t.Fatalf("reconcile after growth report: %v", err)
	}
	volume = getVolume(t, "vol-lin-grow")
	if volume.Status.SizeBytes != 300*mib {
		t.Errorf("status.sizeBytes = %d, want %d", volume.Status.SizeBytes, 300*mib)
	}
	if got := getLinearLv(t, "vol-lin-grow"); got.Status.Phase != v1alpha1.LinearLvPhasePublished {
		t.Errorf("request phase = %q, want Published", got.Status.Phase)
	}
}

// A linear volume created before this feature (no LinearLv request at
// all, marked provisioned by hand) must be ADOPTED on deletion: the
// Remove request targets the deterministic LV name, so the node's
// idempotent lvremove can clean the legacy volume up.
func TestLinearVolumeDeletionAdoptsLegacyVolume(t *testing.T) {
	noLvmOnCluster(t)
	mustCreate(t, newLinearVolume("vol-lin-legacy"))
	markProvisioned(t, "vol-lin-legacy", "/dev/vg0/vol-lin-legacy", 100*mib)
	// A legacy volume went through provisioning under the old code, which
	// left the finalizer behind; the test never ran the ordinary
	// reconcile, so stamp it by hand.
	legacy := getVolume(t, "vol-lin-legacy")
	controllerutil.AddFinalizer(legacy, config.Finalizer)
	if err := apiClient.Update(context.Background(), legacy); err != nil {
		t.Fatal(err)
	}

	if err := apiClient.Delete(context.Background(), getVolume(t, "vol-lin-legacy")); err != nil {
		t.Fatal(err)
	}
	err := reconcile(t, "vol-lin-legacy")
	if _, ok := err.(*util.WatchPending); !ok {
		t.Fatalf("delete reconcile err = %v, want *util.WatchPending while requesting removal", err)
	}

	linearLv := getLinearLv(t, "vol-lin-legacy")
	if linearLv.Spec.Mode != v1alpha1.LinearLvModeRemove {
		t.Errorf("legacy volume deletion mode = %q, want Remove", linearLv.Spec.Mode)
	}
	if linearLv.Spec.VolumeName != "vol-lin-legacy" {
		t.Errorf("legacy adoption must target the LV by volume name, got %q", linearLv.Spec.VolumeName)
	}

	// The reconcile keeps the finalizer until the node confirms.
	err = reconcile(t, "vol-lin-legacy")
	if _, ok := err.(*util.WatchPending); !ok {
		t.Fatalf("reconcile err = %v, want *util.WatchPending until node confirms", err)
	}
	volume := getVolume(t, "vol-lin-legacy")
	if !controllerutil.ContainsFinalizer(volume, config.Finalizer) {
		t.Fatal("finalizer released before legacy LV removal was confirmed")
	}

	reportLinearLvNodeStatus(t, "vol-lin-legacy", 0, "")
	if err := reconcile(t, "vol-lin-legacy"); err != nil {
		t.Fatal(err)
	}
	err = apiClient.Get(context.Background(),
		types.NamespacedName{Name: "vol-lin-legacy", Namespace: config.Namespace}, &v1alpha1.Volume{})
	if !errors.IsNotFound(err) {
		t.Errorf("legacy volume still present after confirmed removal: %v", err)
	}
}

// Deleting a linear volume whose LinearLv request is merely Pending (the
// node never ran anything) still converges: the request flips to Remove
// and the Volume keeps waiting for the node's completion before its
// finalizer releases.
func TestLinearVolumeDeletionBeforeClaim(t *testing.T) {
	noLvmOnCluster(t)
	mustCreate(t, newLinearVolume("vol-lin-early"))
	if err := reconcile(t, "vol-lin-early"); err != nil {
		t.Fatal(err)
	}

	if err := apiClient.Delete(context.Background(), getVolume(t, "vol-lin-early")); err != nil {
		t.Fatal(err)
	}
	if err := reconcile(t, "vol-lin-early"); err == nil {
		t.Fatal("delete reconcile should wait for the node to confirm removal")
	}
	if mode := getLinearLv(t, "vol-lin-early").Spec.Mode; mode != v1alpha1.LinearLvModeRemove {
		t.Errorf("mode = %q, want Remove", mode)
	}
	if v := getVolume(t, "vol-lin-early"); !controllerutil.ContainsFinalizer(v, config.Finalizer) {
		t.Error("volume finalizer released although no node confirmed removal")
	}
}
