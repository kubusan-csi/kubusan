// SPDX-License-Identifier: Apache-2.0

// Cross-mode populate tests (issue #611): a Linear target populated from a
// thin source (CloneVolume / CloneSnapshot restore) must direct population
// to the node where the SOURCE blob is activated, not to the LinearLv
// executor. The copy (dd) reads /dev/<vg>/thin-clone-<volume>, which only
// exists where the source thin pool is active: lvmlockd keeps a thin pool
// (and every LV inside it) active on exactly one node. The OCP5 failure
// this pins: the cluster activated the temporary clone snapshot on the
// source pool's node while the population label named a different node,
// and the node controller there looped on 'unexpected missing source
// mount' forever (volume_node_controller.go).
//
// The test simulates the two nodes by writing the exact statuses the node
// managers produce: ThinPoolLv.status.activeOnNode = the pool node,
// LinearLv.status.executorNode = a DIFFERENT node. On the thin->thin path
// the existing restore tests pin the same invariant (snapshot_fs_test.go);
// they could never catch the divergence because all roles collapse onto
// config.LocalNodeName there.

package cluster_test

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

const (
	// crossModePoolNode is where the source thin pool is activated (the
	// only place the temporary thin-clone-* LV exists on a host).
	crossModePoolNode = "pool-node-1"
	// crossModeExecNode is the node that won the LinearLv first-writer
	// claim for the target's LV creation. It must NOT receive the
	// population label when a clone source exists (issue #611).
	crossModeExecNode = "executor-node-9"
)

// activateThinPoolOn plays the node manager of crossModePoolNode: the pool
// reports its realized thin LVs and that IT holds the activation.
func activateThinPoolOn(t *testing.T, name string, lvs ...v1alpha1.ThinLvStatus) {
	t.Helper()
	pool := getThinPoolLv(t, name)
	pool.Status.ThinLvs = lvs
	pool.Status.ActiveOnNode = crossModePoolNode
	if err := apiClient.Status().Update(context.Background(), pool); err != nil {
		t.Fatalf("update ThinPoolLv %s status: %v", name, err)
	}
}

// reportLinearLvCreatedOn plays the executor of crossModeExecNode: the LV
// of the current generation is realized, reported from THIS node.
func reportLinearLvCreatedOn(t *testing.T, name string, sizeBytes int64, lvPath string) {
	t.Helper()
	linearLv := getLinearLv(t, name)
	linearLv.Status.Phase = v1alpha1.LinearLvPhaseLVMComplete
	linearLv.Status.ObservedGeneration = linearLv.Generation
	linearLv.Status.ExecutorNode = crossModeExecNode
	linearLv.Status.SizeBytes = sizeBytes
	linearLv.Status.LvPath = lvPath
	if err := apiClient.Status().Update(context.Background(), linearLv); err != nil {
		t.Fatalf("report LinearLv %s status: %v", name, err)
	}
}

// driveLinearCloneToSourceActivated runs a linear clone/restore Volume
// through: LV creation by the executor, the temporary clone snapshot
// appearing in the source pool spec, its activation requested there.  The
// pool must already report crossModePoolNode as its activation node.
// After this returns, the caller writes the final status (clone LV
// Active) and reconciles once more to reach the label assertion.
func driveLinearCloneToSourceActivated(t *testing.T, restore *v1alpha1.Volume, sourcePool, sourceLv string) {
	t.Helper()
	name := restore.Name
	mustCreate(t, restore)

	// Step 1: the linear LV creation request; the executor (NOT the pool
	// node) claims and completes it.
	if err := reconcile(t, name); err != nil {
		t.Fatalf("first reconcile of %s: %v", name, err)
	}
	reportLinearLvCreatedOn(t, name, 100*mib, "/dev/vg0/"+name)

	// Step 2: LvCreated publishes and activateDataSource requests the
	// temporary clone snapshot of the source LV in the source pool.
	if err := reconcile(t, name); err != nil {
		t.Fatalf("reconcile after executor completion of %s: %v", name, err)
	}
	pool := getThinPoolLv(t, sourcePool)
	cloneLv := pool.Spec.FindThinLv("thin-clone-" + name)
	if cloneLv == nil || cloneLv.Contents.ContentsType != v1alpha1.ThinLvContentsTypeSnapshot ||
		cloneLv.Contents.Snapshot == nil || cloneLv.Contents.Snapshot.SourceThinLvName != sourceLv {
		t.Fatalf("source pool %s = %+v, want temporary snapshot %q of %q",
			sourcePool, pool.Spec.ThinLvs, "thin-clone-"+name, sourceLv)
	}

	// Step 3: the pool node realizes the temporary LV (inactive); the
	// controller requests its activation.
	writeThinPoolLvStatus(t, sourcePool,
		thinLvStatus(sourceLv, 100*mib, v1alpha1.ThinLvStatusStateNameInactive),
		thinLvStatus("thin-clone-"+name, 100*mib, v1alpha1.ThinLvStatusStateNameInactive))
	if err := reconcile(t, name); err != nil {
		t.Fatalf("reconcile after clone LV realization of %s: %v", name, err)
	}
	pool = getThinPoolLv(t, sourcePool)
	if lv := pool.Spec.FindThinLv("thin-clone-" + name); lv == nil ||
		lv.State.Name != v1alpha1.ThinLvSpecStateNameActive {
		t.Fatalf("source pool %s = %+v, want thin-clone-%s Active in spec", sourcePool, pool.Spec.ThinLvs, name)
	}
}

// A Snapshot restore into a Linear StorageClass: the temporary clone
// snapshot is activated inside the source pool on crossModePoolNode, the
// linear LV was created by crossModeExecNode.  The population label must
// name the POOL node (where dd can see /dev/vg0/thin-clone-<volume>),
// never the executor (issue #611).
func TestLinearRestoreFromThinSnapshotPopulatesOnSourceActivationNode(t *testing.T) {
	noLvmOnCluster(t)

	provisionVolume(t, newFsThinVolume("vol-xsrc"))
	makeSnapshotAvailable(t, newFsSnapshot("snap-xsrc1", "vol-xsrc"))

	// The source pool is active on a node with no relation to whichever
	// node will claim the linear LV creation.
	activateThinPoolOn(t, "vol-xsrc",
		thinLvStatus("thin-vol-xsrc", 100*mib, v1alpha1.ThinLvStatusStateNameInactive),
		thinLvStatus("thin-snap-xsrc1", 100*mib, v1alpha1.ThinLvStatusStateNameInactive))

	restore := newLinearVolume("vol-xrestore")
	restore.Spec.Type = v1alpha1.VolumeType{Filesystem: &v1alpha1.VolumeTypeFilesystem{FsType: "ext4"}}
	restore.Spec.Contents = v1alpha1.VolumeContents{
		ContentsType:  v1alpha1.VolumeContentsTypeCloneSnapshot,
		CloneSnapshot: &v1alpha1.VolumeContentsCloneSnapshot{SourceSnapshot: "snap-xsrc1"},
	}
	driveLinearCloneToSourceActivated(t, restore, "vol-xsrc", "thin-snap-xsrc1")

	// Step 4: the pool node activates the temporary LV. The population
	// node is now decided - it must follow the source activation.
	activateThinPoolOn(t, "vol-xsrc",
		thinLvStatus("thin-vol-xsrc", 100*mib, v1alpha1.ThinLvStatusStateNameInactive),
		thinLvStatus("thin-snap-xsrc1", 100*mib, v1alpha1.ThinLvStatusStateNameInactive),
		thinLvStatus("thin-clone-vol-xrestore", 100*mib, v1alpha1.ThinLvStatusStateNameActive))
	if err := reconcile(t, "vol-xrestore"); err != nil {
		t.Fatalf("reconcile after source activation of vol-xrestore: %v", err)
	}

	volume := getVolume(t, "vol-xrestore")
	if node := volume.Labels[config.PopulationNodeLabel]; node != crossModePoolNode {
		t.Errorf("populationNode label = %q, want source-activation node %q: dd reads the temporary clone LV, which exists only where the thin pool is active (issue #611)",
			node, crossModePoolNode)
	}
	if node, ok := volume.Labels[config.PopulationNodeLabel]; ok && node == crossModeExecNode {
		t.Errorf("regression #611: population label points at the LinearLv executor %q, which cannot see the thin clone blob", crossModeExecNode)
	}
	if pool := volume.Labels[config.CloneSourceLabel]; pool != "vol-xsrc" {
		t.Errorf("cloneSource label = %q, want vol-xsrc", pool)
	}
	// Population itself still belongs to the node manager.
	if meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionDataSourceCompleted) {
		t.Error("DataSourceCompleted must wait for the population node")
	}
}

// The CloneVolume twin (tests/t/clone.sh shape): a linear Volume cloned
// from a thin Volume (no Snapshot CR). Same invariant, different
// getDataSourceBlob branch.
func TestLinearCloneOfThinVolumePopulatesOnSourceActivationNode(t *testing.T) {
	noLvmOnCluster(t)

	provisionVolume(t, newThinVolume("vol-xcsrc"))

	activateThinPoolOn(t, "vol-xcsrc",
		thinLvStatus("thin-vol-xcsrc", 100*mib, v1alpha1.ThinLvStatusStateNameInactive))

	clone := newLinearVolume("vol-xclone")
	clone.Spec.Contents = v1alpha1.VolumeContents{
		ContentsType: v1alpha1.VolumeContentsTypeCloneVolume,
		CloneVolume:  &v1alpha1.VolumeContentsCloneVolume{SourceVolume: "vol-xcsrc"},
	}
	driveLinearCloneToSourceActivated(t, clone, "vol-xcsrc", "thin-vol-xcsrc")

	activateThinPoolOn(t, "vol-xcsrc",
		thinLvStatus("thin-vol-xcsrc", 100*mib, v1alpha1.ThinLvStatusStateNameInactive),
		thinLvStatus("thin-clone-vol-xclone", 100*mib, v1alpha1.ThinLvStatusStateNameActive))
	if err := reconcile(t, "vol-xclone"); err != nil {
		t.Fatalf("reconcile after source activation of vol-xclone: %v", err)
	}

	volume := getVolume(t, "vol-xclone")
	if node := volume.Labels[config.PopulationNodeLabel]; node != crossModePoolNode {
		t.Errorf("populationNode label = %q, want source-activation node %q (issue #611)", node, crossModePoolNode)
	}
	if pool := volume.Labels[config.CloneSourceLabel]; pool != "vol-xcsrc" {
		t.Errorf("cloneSource label = %q, want vol-xcsrc", pool)
	}
}
