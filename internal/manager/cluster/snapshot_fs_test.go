// SPDX-License-Identifier: Apache-2.0

package cluster_test

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

// Filesystem-mode snapshots (issue #85). The SnapshotReconciler and the
// restore path in VolumeReconciler are deliberately volume-mode agnostic:
// the snapshot is a read-only thin LV of the whole volume and a restore
// copies raw bytes, so the file system (and everything on it) comes back
// on its own. These tests pin that the FS source flows through the exact
// same CR machinery as the block ones - no node LVM involved, only the
// simulated node-manager status writes.

// provisionVolume drives an arbitrary pre-built thin Volume to Available.
func provisionVolume(t *testing.T, volume *v1alpha1.Volume) {
	t.Helper()
	mustCreate(t, volume)
	if err := reconcile(t, volume.Name); err != nil {
		t.Fatalf("first reconcile of %s: %v", volume.Name, err)
	}
	writeThinPoolLvStatus(t, volume.Name,
		thinLvStatus("thin-"+volume.Name, 100*mib, v1alpha1.ThinLvStatusStateNameInactive))
	if err := reconcile(t, volume.Name); err != nil {
		t.Fatalf("second reconcile of %s: %v", volume.Name, err)
	}
	if !meta.IsStatusConditionTrue(getVolume(t, volume.Name).Status.Conditions,
		v1alpha1.VolumeConditionAvailable) {
		t.Fatalf("Volume %s not Available after provisioning flow", volume.Name)
	}
}

// makeSnapshotAvailable runs the SnapshotReconciler until the snapshot is
// Available, simulating the node realizing the snapshot LV in its pool.
func makeSnapshotAvailable(t *testing.T, snap *v1alpha1.Snapshot) {
	t.Helper()
	mustCreate(t, snap)
	r := snapshotReconciler()
	if err := reconcileWith(t, r, getSnapshot(t, snap.Name)); err != nil {
		t.Fatalf("first reconcile of %s: %v", snap.Name, err)
	}
	writeThinPoolLvStatus(t, snap.Spec.SourceVolume,
		thinLvStatus("thin-"+snap.Spec.SourceVolume, 100*mib, v1alpha1.ThinLvStatusStateNameInactive),
		thinLvStatus("thin-"+snap.Name, 100*mib, v1alpha1.ThinLvStatusStateNameInactive))
	if err := reconcileWith(t, r, getSnapshot(t, snap.Name)); err != nil {
		t.Fatalf("second reconcile of %s: %v", snap.Name, err)
	}
	if !meta.IsStatusConditionTrue(getSnapshot(t, snap.Name).Status.Conditions,
		v1alpha1.SnapshotConditionAvailable) {
		t.Fatalf("Snapshot %s not Available: %+v", snap.Name, getSnapshot(t, snap.Name).Status.Conditions)
	}
}

func newFsThinVolume(name string) *v1alpha1.Volume {
	volume := newThinVolume(name)
	volume.Spec.Type = v1alpha1.VolumeType{Filesystem: &v1alpha1.VolumeTypeFilesystem{FsType: "ext4"}}
	return volume
}

func newFsSnapshot(name, sourceVolume string) *v1alpha1.Snapshot {
	snapshot := newSnapshot(name, sourceVolume)
	// This is what CSI CreateSnapshot records for a Filesystem source.
	snapshot.Spec.Filesystem = &v1alpha1.VolumeTypeFilesystem{FsType: "ext4"}
	return snapshot
}

// An FS-mode source volume snapshots like a block source: the node-facing
// request is the identical read-only thin snapshot LV in the source
// pool, and the Snapshot CR becomes Available. The API server also
// enforces the new CRD field here: it is accepted at create and immutable
// afterwards.
func TestFilesystemSnapshotBecomesAvailable(t *testing.T) {
	provisionVolume(t, newFsThinVolume("vol-fssnap"))
	makeSnapshotAvailable(t, newFsSnapshot("snap-fssnap1", "vol-fssnap"))

	pool := getThinPoolLv(t, "vol-fssnap")
	snapLv := pool.Spec.FindThinLv("thin-snap-fssnap1")
	if snapLv == nil {
		t.Fatalf("snapshot thin LV missing from pool spec: %+v", pool.Spec.ThinLvs)
	}
	if snapLv.Contents.ContentsType != v1alpha1.ThinLvContentsTypeSnapshot ||
		snapLv.Contents.Snapshot == nil ||
		snapLv.Contents.Snapshot.SourceThinLvName != "thin-vol-fssnap" {
		t.Errorf("snapshot contents = %+v, want Snapshot of thin-vol-fssnap", snapLv.Contents)
	}
	if !snapLv.ReadOnly {
		t.Error("snapshot thin LV must be requested read-only")
	}

	// spec.filesystem must be readable back and create-once.
	snapshot := getSnapshot(t, "snap-fssnap1")
	if snapshot.Spec.Filesystem == nil || snapshot.Spec.Filesystem.FsType != "ext4" {
		t.Fatalf("recorded filesystem = %+v, want ext4", snapshot.Spec.Filesystem)
	}
	snapshot.Spec.Filesystem.FsType = "xfs"
	if err := apiClient.Update(context.Background(), snapshot); err == nil {
		t.Error("changing snapshot spec.filesystem must be rejected")
	}
	snapshot = getSnapshot(t, "snap-fssnap1")
	snapshot.Spec.Filesystem = nil
	if err := apiClient.Update(context.Background(), snapshot); err == nil {
		t.Error("clearing snapshot spec.filesystem must be rejected")
	}
}

// The restore provision path driven by an FS snapshot: destination pool
// created, temporary snapshot of the snapshot's LV requested in the
// source pool, both clone participants activated, and the population
// labels recorded - the same sequence the block tests exercise, proving
// the cluster controller treats the captured file system as opaque bytes.
func TestFilesystemSnapshotRestoreProvisions(t *testing.T) {
	provisionVolume(t, newFsThinVolume("vol-fsrc"))
	makeSnapshotAvailable(t, newFsSnapshot("snap-fsrc1", "vol-fsrc"))

	// The node manager would activate a pool where a consumer needs it;
	// cloning needs the source pool (and thus the snapshot LV) active on
	// some node, and the destination joins it there.
	pool := getThinPoolLv(t, "vol-fsrc")
	pool.Status.ActiveOnNode = config.LocalNodeName
	if err := apiClient.Status().Update(context.Background(), pool); err != nil {
		t.Fatalf("activate source pool: %v", err)
	}

	restore := newFsThinVolume("vol-frestore")
	restore.Spec.Contents = v1alpha1.VolumeContents{
		ContentsType:  v1alpha1.VolumeContentsTypeCloneSnapshot,
		CloneSnapshot: &v1alpha1.VolumeContentsCloneSnapshot{SourceSnapshot: "snap-fsrc1"},
	}
	restore.Spec.SizeBytes = 150 * mib
	mustCreate(t, restore)

	// Step 1: destination pool and thin LV are requested; wait for the
	// node (simulated below).
	if err := reconcile(t, "vol-frestore"); err != nil {
		t.Fatalf("first reconcile of restore volume: %v", err)
	}
	writeThinPoolLvStatus(t, "vol-frestore",
		thinLvStatus("thin-vol-frestore", 150*mib, v1alpha1.ThinLvStatusStateNameInactive))

	// Step 2: LvCreated completes and the temporary clone-source snapshot
	// of the snapshot LV is requested in the source pool (the wait for
	// the node is swallowed as nil).
	if err := reconcile(t, "vol-frestore"); err != nil {
		t.Fatalf("second reconcile of restore volume: %v", err)
	}
	pool = getThinPoolLv(t, "vol-fsrc")
	cloneLv := pool.Spec.FindThinLv("thin-clone-vol-frestore")
	if cloneLv == nil ||
		cloneLv.Contents.ContentsType != v1alpha1.ThinLvContentsTypeSnapshot ||
		cloneLv.Contents.Snapshot == nil ||
		cloneLv.Contents.Snapshot.SourceThinLvName != "thin-snap-fsrc1" {
		t.Fatalf("source pool = %+v, want temporary snapshot of thin-snap-fsrc1", pool.Spec.ThinLvs)
	}
	if meta.IsStatusConditionTrue(getVolume(t, "vol-frestore").Status.Conditions,
		v1alpha1.VolumeConditionDataSourceCompleted) {
		t.Error("DataSourceCompleted must wait for the node to populate")
	}

	// Step 3: node realizes the temporary LV; the controller activates it
	// as the clone source and waits for the activation report.
	writeThinPoolLvStatus(t, "vol-fsrc",
		thinLvStatus("thin-vol-fsrc", 100*mib, v1alpha1.ThinLvStatusStateNameInactive),
		thinLvStatus("thin-snap-fsrc1", 100*mib, v1alpha1.ThinLvStatusStateNameInactive),
		thinLvStatus("thin-clone-vol-frestore", 100*mib, v1alpha1.ThinLvStatusStateNameInactive))
	if err := reconcile(t, "vol-frestore"); err != nil {
		t.Fatalf("third reconcile of restore volume: %v", err)
	}
	pool = getThinPoolLv(t, "vol-fsrc")
	if lv := pool.Spec.FindThinLv("thin-clone-vol-frestore"); lv == nil ||
		lv.State.Name != v1alpha1.ThinLvSpecStateNameActive {
		t.Fatalf("source pool = %+v, want thin-clone-vol-frestore Active in spec", pool.Spec.ThinLvs)
	}

	// Step 4: node activates the temporary LV; the destination is set to
	// activate on the same node and waits for its own report.
	writeThinPoolLvStatus(t, "vol-fsrc",
		thinLvStatus("thin-vol-fsrc", 100*mib, v1alpha1.ThinLvStatusStateNameInactive),
		thinLvStatus("thin-snap-fsrc1", 100*mib, v1alpha1.ThinLvStatusStateNameInactive),
		thinLvStatus("thin-clone-vol-frestore", 100*mib, v1alpha1.ThinLvStatusStateNameActive))
	if err := reconcile(t, "vol-frestore"); err != nil {
		t.Fatalf("fourth reconcile of restore volume: %v", err)
	}
	if pool = getThinPoolLv(t, "vol-frestore"); pool.Spec.ActiveOnNode != config.LocalNodeName {
		t.Errorf("destination pool activeOnNode = %q, want %q", pool.Spec.ActiveOnNode, config.LocalNodeName)
	}

	// Step 5: destination LV active; the cluster controller records where
	// population (the dd from the temporary snapshot, type-agnostic) runs
	// and which pool the clone source lives in.
	writeThinPoolLvStatus(t, "vol-frestore",
		thinLvStatus("thin-vol-frestore", 150*mib, v1alpha1.ThinLvStatusStateNameActive))
	if err := reconcile(t, "vol-frestore"); err != nil {
		t.Fatalf("fifth reconcile of restore volume: %v", err)
	}
	labels := getVolume(t, "vol-frestore").GetLabels()
	if labels[config.PopulationNodeLabel] != config.LocalNodeName {
		t.Errorf("populationNode label = %q, want %q", labels[config.PopulationNodeLabel], config.LocalNodeName)
	}
	if labels[config.CloneSourceLabel] != "vol-fsrc" {
		t.Errorf("cloneSource label = %q, want vol-fsrc", labels[config.CloneSourceLabel])
	}
	// Population itself belongs to the node manager (dd of the raw LV,
	// then DataSourceCompleted); the cluster side must not declare the
	// restored volume Available before that.
	volume := getVolume(t, "vol-frestore")
	if meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionDataSourceCompleted) ||
		meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionAvailable) {
		t.Errorf("restored volume advanced past the population handoff: %+v", volume.Status.Conditions)
	}
}
