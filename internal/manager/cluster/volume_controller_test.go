// SPDX-License-Identifier: Apache-2.0

package cluster_test

import (
	"context"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"gitlab.com/kubesan/kubesan/api/v1alpha1"
	"gitlab.com/kubesan/kubesan/internal/common/config"
	"gitlab.com/kubesan/kubesan/internal/manager/cluster"
	"gitlab.com/kubesan/kubesan/internal/manager/common/thinpoollv"
	"gitlab.com/kubesan/kubesan/internal/manager/common/util"
)

const (
	mib    = int64(1024 * 1024)
	testVg = "vg0"
)

// --- helpers -----------------------------------------------------------

func newThinVolume(name string, sizeBytes int64) *v1alpha1.Volume {
	return &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec: v1alpha1.VolumeSpec{
			VgName:      testVg,
			Mode:        v1alpha1.VolumeModeThin,
			WipePolicy:  v1alpha1.VolumeWipePolicyFull,
			Type:        v1alpha1.VolumeType{Block: &v1alpha1.VolumeTypeBlock{}},
			Contents:    v1alpha1.VolumeContents{ContentsType: v1alpha1.VolumeContentsTypeEmpty},
			AccessModes: []v1alpha1.VolumeAccessMode{v1alpha1.VolumeAccessModeSingleNodeMultiWriter},
			SizeBytes:   sizeBytes,
		},
	}
}

func mustCreate(t *testing.T, obj client.Object) {
	t.Helper()
	if err := apiClient.Create(context.Background(), obj); err != nil {
		t.Fatalf("create %s: %v", obj.GetName(), err)
	}
}

func reconcile(t *testing.T, name string) error {
	t.Helper()
	r := &cluster.VolumeReconciler{Client: apiClient, Scheme: config.Scheme}
	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: name, Namespace: config.Namespace},
	})
	return err
}

func getVolume(t *testing.T, name string) *v1alpha1.Volume {
	t.Helper()
	volume := &v1alpha1.Volume{}
	if err := apiClient.Get(context.Background(),
		types.NamespacedName{Name: name, Namespace: config.Namespace}, volume); err != nil {
		t.Fatalf("get Volume %s: %v", name, err)
	}
	return volume
}

func getThinPoolLv(t *testing.T, name string) *v1alpha1.ThinPoolLv {
	t.Helper()
	pool := &v1alpha1.ThinPoolLv{}
	if err := apiClient.Get(context.Background(),
		types.NamespacedName{Name: name, Namespace: config.Namespace}, pool); err != nil {
		t.Fatalf("get ThinPoolLv %s: %v", name, err)
	}
	return pool
}

// writeThinPoolLvStatus plays the role of the node manager, which on a
// real cluster reports the realized LVM state in ThinPoolLv.status.
func writeThinPoolLvStatus(t *testing.T, name string, lvs ...v1alpha1.ThinLvStatus) {
	t.Helper()
	pool := getThinPoolLv(t, name)
	pool.Status.ThinLvs = lvs
	if err := apiClient.Status().Update(context.Background(), pool); err != nil {
		t.Fatalf("update ThinPoolLv %s status: %v", name, err)
	}
}

func thinLvStatus(name string, sizeBytes int64, stateName string) v1alpha1.ThinLvStatus {
	return v1alpha1.ThinLvStatus{
		Name:      name,
		SizeBytes: sizeBytes,
		State:     v1alpha1.ThinLvStatusState{Name: stateName},
	}
}

// provision drives a thin Volume to Available by reconciling and
// simulating the node manager's ThinPoolLv status report.
func provision(t *testing.T, name string, sizeBytes int64) {
	t.Helper()
	mustCreate(t, newThinVolume(name, sizeBytes))
	if err := reconcile(t, name); err != nil {
		t.Fatalf("first reconcile of %s: %v", name, err)
	}
	thinLv := thinpoollv.VolumeToThinLvName(name)
	writeThinPoolLvStatus(t, name, thinLvStatus(thinLv, sizeBytes, v1alpha1.ThinLvStatusStateNameInactive))
	if err := reconcile(t, name); err != nil {
		t.Fatalf("second reconcile of %s: %v", name, err)
	}
	volume := getVolume(t, name)
	if !meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionAvailable) {
		t.Fatalf("Volume %s not Available after provisioning flow: %+v", name, volume.Status.Conditions)
	}
}

func resizeSpec(t *testing.T, name string, sizeBytes int64) {
	t.Helper()
	volume := getVolume(t, name)
	volume.Spec.SizeBytes = sizeBytes
	if err := apiClient.Update(context.Background(), volume); err != nil {
		t.Fatalf("resize spec of %s: %v", name, err)
	}
}

// --- tests -------------------------------------------------------------

// A first reconcile of a thin Volume must create the per-volume
// ThinPoolLv CR and wait (silently) for the node manager.
func TestThinVolumeFirstReconcileCreatesThinPoolLv(t *testing.T) {
	mustCreate(t, newThinVolume("vol-create", 100*mib))
	if err := reconcile(t, "vol-create"); err != nil {
		t.Fatalf("reconcile returned %v, want WatchPending swallowed as nil", err)
	}

	pool := getThinPoolLv(t, "vol-create")
	if pool.Spec.VgName != testVg {
		t.Errorf("ThinPoolLv.Spec.VgName = %q, want %q", pool.Spec.VgName, testVg)
	}
	if pool.Spec.SizeBytes != 100*mib {
		t.Errorf("ThinPoolLv.Spec.SizeBytes = %d, want 100 MiB", pool.Spec.SizeBytes)
	}
	if pool.Spec.ActiveOnNode != config.LocalNodeName {
		t.Errorf("ThinPoolLv.Spec.ActiveOnNode = %q, want new LVs assigned to local node %q",
			pool.Spec.ActiveOnNode, config.LocalNodeName)
	}
	if !controllerutil.ContainsFinalizer(pool, config.Finalizer) {
		t.Error("ThinPoolLv finalizer missing")
	}
	if !slices.ContainsFunc(pool.OwnerReferences,
		func(ref metav1.OwnerReference) bool { return ref.Kind == "Volume" && ref.Name == "vol-create" }) {
		t.Errorf("Volume owner reference missing: %+v", pool.OwnerReferences)
	}

	thinLv := pool.Spec.FindThinLv("thin-vol-create")
	if thinLv == nil {
		t.Fatalf("thin LV spec missing: %+v", pool.Spec.ThinLvs)
	}
	if thinLv.SizeBytes != 100*mib || thinLv.State.Name != v1alpha1.ThinLvSpecStateNameInactive {
		t.Errorf("thin LV spec = %+v, want 100 MiB Inactive", thinLv)
	}

	volume := getVolume(t, "vol-create")
	if !controllerutil.ContainsFinalizer(volume, config.Finalizer) {
		t.Error("Volume finalizer missing after first reconcile")
	}
	if meta.FindStatusCondition(volume.Status.Conditions, v1alpha1.VolumeConditionLvCreated) != nil {
		t.Error("LvCreated must not be set while the node has not reported the LV")
	}
}

// After the node reports the thin LV in status, the next reconcile must
// mark the Volume fully Available with path and size filled in.
func TestThinVolumeBecomesAvailable(t *testing.T) {
	mustCreate(t, newThinVolume("vol-avail", 100*mib))
	if err := reconcile(t, "vol-avail"); err != nil {
		t.Fatal(err)
	}
	writeThinPoolLvStatus(t, "vol-avail", thinLvStatus("thin-vol-avail", 100*mib, v1alpha1.ThinLvStatusStateNameInactive))
	if err := reconcile(t, "vol-avail"); err != nil {
		t.Fatal(err)
	}

	volume := getVolume(t, "vol-avail")
	for _, condType := range []string{
		v1alpha1.VolumeConditionLvCreated,
		v1alpha1.VolumeConditionDataSourceCompleted,
		v1alpha1.VolumeConditionAvailable,
	} {
		if !meta.IsStatusConditionTrue(volume.Status.Conditions, condType) {
			t.Errorf("condition %s not True: %+v", condType, volume.Status.Conditions)
		}
	}
	if cond := meta.FindStatusCondition(volume.Status.Conditions, v1alpha1.VolumeConditionAbnormal); cond != nil && cond.Status != metav1.ConditionFalse {
		t.Errorf("Abnormal = %+v, want False once Available", cond)
	}
	if volume.Status.SizeBytes != 100*mib {
		t.Errorf("status.sizeBytes = %d, want 100 MiB", volume.Status.SizeBytes)
	}
	if want := "/dev/mapper/kubesan-upper-vol-avail"; volume.Status.Path != want {
		t.Errorf("status.path = %q, want %q", volume.Status.Path, want)
	}
	if volume.Status.ObservedGeneration != volume.Generation {
		t.Errorf("observedGeneration = %d, want %d", volume.Status.ObservedGeneration, volume.Generation)
	}

	// With the LV created and status complete, the pool no longer needs
	// activation and the controller clears the assignment.
	pool := getThinPoolLv(t, "vol-avail")
	if pool.Spec.ActiveOnNode != "" {
		t.Errorf("ThinPoolLv.Spec.ActiveOnNode = %q, want cleared after provisioning", pool.Spec.ActiveOnNode)
	}
}

// Growing a thin Volume is a two-step process: the controller raises the
// thin LV size in the ThinPoolLv spec and waits for the node to
// realize it.
func TestThinVolumeResizeWaitsForNode(t *testing.T) {
	provision(t, "vol-grow", 100*mib)
	resizeSpec(t, "vol-grow", 200*mib)

	if err := reconcile(t, "vol-grow"); err != nil {
		t.Fatalf("resize reconcile returned %v, want WatchPending swallowed as nil", err)
	}

	pool := getThinPoolLv(t, "vol-grow")
	thinLv := pool.Spec.FindThinLv("thin-vol-grow")
	if thinLv == nil || thinLv.SizeBytes != 200*mib {
		t.Fatalf("thin LV spec = %+v, want size raised to 200 MiB", thinLv)
	}
	volume := getVolume(t, "vol-grow")
	if volume.Status.SizeBytes != 100*mib {
		t.Errorf("status.sizeBytes = %d, must stay at provisioned size until node reports growth", volume.Status.SizeBytes)
	}
	if !meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionAvailable) {
		t.Error("thin resize is online-capable: Available must remain True")
	}

	// Node realizes the bigger LV.
	writeThinPoolLvStatus(t, "vol-grow", thinLvStatus("thin-vol-grow", 200*mib, v1alpha1.ThinLvStatusStateNameInactive))
	if err := reconcile(t, "vol-grow"); err != nil {
		t.Fatal(err)
	}
	volume = getVolume(t, "vol-grow")
	if volume.Status.SizeBytes != 200*mib {
		t.Errorf("status.sizeBytes = %d, want 200 MiB after node report", volume.Status.SizeBytes)
	}
}

// Filesystem resize is not implemented yet (Phase 3 will change this
// characterization test): the controller reports Abnormal instead of
// touching the blob.
func TestFilesystemVolumeResizeUnsupported(t *testing.T) {
	volume := newThinVolume("vol-fs", 100*mib)
	volume.Spec.Type = v1alpha1.VolumeType{Filesystem: &v1alpha1.VolumeTypeFilesystem{FsType: "ext4"}}
	mustCreate(t, volume)
	if err := reconcile(t, "vol-fs"); err != nil {
		t.Fatal(err)
	}
	writeThinPoolLvStatus(t, "vol-fs", thinLvStatus("thin-vol-fs", 100*mib, v1alpha1.ThinLvStatusStateNameInactive))
	if err := reconcile(t, "vol-fs"); err != nil {
		t.Fatal(err)
	}

	resizeSpec(t, "vol-fs", 200*mib)
	if err := reconcile(t, "vol-fs"); err != nil {
		t.Fatal(err)
	}

	updated := getVolume(t, "vol-fs")
	cond := meta.FindStatusCondition(updated.Status.Conditions, v1alpha1.VolumeConditionAbnormal)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "ResizeUnsupported" {
		t.Errorf("Abnormal = %+v, want True/ResizeUnsupported for filesystem resize", cond)
	}
}

// Deleting a thin Volume goes through: mark thin LV Removed, wait for
// the node to remove it from status, forget the LV, delete the pool and
// release the finalizer.
func TestThinVolumeDeletion(t *testing.T) {
	provision(t, "vol-del", 100*mib)
	volume := getVolume(t, "vol-del")
	if err := apiClient.Delete(context.Background(), volume); err != nil {
		t.Fatal(err)
	}

	// Step 1: the controller requests removal; the node has not acted.
	err := reconcile(t, "vol-del")
	if _, ok := err.(*util.WatchPending); !ok {
		t.Fatalf("reconcile err = %v, want *util.WatchPending", err)
	}
	pool := getThinPoolLv(t, "vol-del")
	thinLv := pool.Spec.FindThinLv("thin-vol-del")
	if thinLv == nil || thinLv.State.Name != v1alpha1.ThinLvSpecStateNameRemoved {
		t.Fatalf("thin LV spec = %+v, want state Removed requested", thinLv)
	}

	// Step 2: node reports Removed, but the status entry lingers until
	// the controller forgets the LV from the spec.
	writeThinPoolLvStatus(t, "vol-del", thinLvStatus("thin-vol-del", 100*mib, v1alpha1.ThinLvStatusStateNameRemoved))
	err = reconcile(t, "vol-del")
	if _, ok := err.(*util.WatchPending); !ok {
		t.Fatalf("reconcile err = %v, want second *util.WatchPending for cleanup", err)
	}
	if pool = getThinPoolLv(t, "vol-del"); pool.Spec.FindThinLv("thin-vol-del") != nil {
		t.Error("thin LV must be forgotten from spec once status reports Removed")
	}

	// Step 3: node drops the status entry. Characterized bug: client.
	// Delete does not write the server's response back to the in-memory
	// object, so the ThinPoolLv update that follows inside RemoveBlob
	// always conflicts (the server already stamped deletionTimestamp).
	// On a real cluster controller-runtime absorbs this by requeueing
	// the reconcile with backoff; here we do the one manual retry.
	writeThinPoolLvStatus(t, "vol-del")
	err = reconcile(t, "vol-del")
	if !errors.IsConflict(err) {
		t.Fatalf("reconcile err = %v, want Conflict (Delete write-back bug)", err)
	}
	if err := reconcile(t, "vol-del"); err != nil {
		t.Fatalf("reconcile retry: %v", err)
	}
	err = apiClient.Get(context.Background(),
		types.NamespacedName{Name: "vol-del", Namespace: config.Namespace}, &v1alpha1.Volume{})
	if !errors.IsNotFound(err) {
		t.Errorf("Volume still exists after deletion flow (err=%v)", err)
	}
	if pool = getThinPoolLv(t, "vol-del"); pool.DeletionTimestamp == nil {
		t.Error("empty ThinPoolLv must be marked for deletion")
	}
}

func TestThinVolumeReconcileInputValidation(t *testing.T) {
	t.Run("missing volume is not an error", func(t *testing.T) {
		if err := reconcile(t, "vol-absent"); err != nil {
			t.Errorf("reconcile of absent Volume = %v, want nil", err)
		}
	})

	t.Run("block and filesystem type together is rejected", func(t *testing.T) {
		volume := newThinVolume("vol-badtype", 100*mib)
		volume.Spec.Type.Filesystem = &v1alpha1.VolumeTypeFilesystem{FsType: "ext4"}
		mustCreate(t, volume)

		err := reconcile(t, "vol-badtype")
		if !errors.IsBadRequest(err) {
			t.Errorf("reconcile err = %v, want BadRequest", err)
		}
	})

	t.Run("clone contents without source is rejected", func(t *testing.T) {
		volume := newThinVolume("vol-badcontents", 100*mib)
		volume.Spec.Contents.ContentsType = v1alpha1.VolumeContentsTypeCloneVolume
		mustCreate(t, volume)

		err := reconcile(t, "vol-badcontents")
		if !errors.IsBadRequest(err) {
			t.Errorf("reconcile err = %v, want BadRequest", err)
		}
	})
}
