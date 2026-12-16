// SPDX-License-Identifier: Apache-2.0

package cluster_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/cluster"
	"kubusan.io/kubusan/internal/manager/common/thinpoollv"
	"kubusan.io/kubusan/internal/manager/common/util"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

const (
	mib    = int64(1024 * 1024)
	testVg = "vg0"
)

// --- helpers -----------------------------------------------------------

func newThinVolume(name string) *v1alpha1.Volume {
	return &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec: v1alpha1.VolumeSpec{
			VgName:      testVg,
			Mode:        v1alpha1.VolumeModeThin,
			WipePolicy:  v1alpha1.VolumeWipePolicyFull,
			Type:        v1alpha1.VolumeType{Block: &v1alpha1.VolumeTypeBlock{}},
			Contents:    v1alpha1.VolumeContents{ContentsType: v1alpha1.VolumeContentsTypeEmpty},
			AccessModes: []v1alpha1.VolumeAccessMode{v1alpha1.VolumeAccessModeSingleNodeMultiWriter},
			SizeBytes:   100 * mib,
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

// reconcileResult returns the full verdict; the issue #463 regression test
// needs the requeue contract, not just the error.
func reconcileResult(t *testing.T, name string) (ctrl.Result, error) {
	t.Helper()
	r := &cluster.VolumeReconciler{Client: apiClient, Scheme: config.Scheme}
	return r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: name, Namespace: config.Namespace},
	})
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
func provision(t *testing.T, name string) {
	const sizeBytes = 100 * mib
	t.Helper()
	mustCreate(t, newThinVolume(name))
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
	mustCreate(t, newThinVolume("vol-create"))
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
	mustCreate(t, newThinVolume("vol-avail"))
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
	if want := "/dev/mapper/kubusan-upper-vol-avail"; volume.Status.Path != want {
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
	provision(t, "vol-grow")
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

// Filesystem volumes resize through the same online thin machinery as
// block volumes (the file system itself grows on the consuming node):
// the controller raises the thin LV spec size, keeps the volume
// Available, and reports the new size once the node does.
func TestFilesystemVolumeResizeOnline(t *testing.T) {
	volume := newThinVolume("vol-fs")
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
		t.Fatalf("resize reconcile returned %v, want WatchPending swallowed as nil", err)
	}

	pool := getThinPoolLv(t, "vol-fs")
	thinLv := pool.Spec.FindThinLv("thin-vol-fs")
	if thinLv == nil || thinLv.SizeBytes != 200*mib {
		t.Fatalf("thin LV spec = %+v, want size raised to 200 MiB", thinLv)
	}
	updated := getVolume(t, "vol-fs")
	if !meta.IsStatusConditionTrue(updated.Status.Conditions, v1alpha1.VolumeConditionAvailable) {
		t.Error("thin filesystem resize is online-capable: Available must remain True")
	}
	if cond := meta.FindStatusCondition(updated.Status.Conditions, v1alpha1.VolumeConditionAbnormal); cond != nil && cond.Status == metav1.ConditionTrue {
		t.Errorf("Abnormal = %+v, filesystem resize must not be reported as unsupported", cond)
	}
	if updated.Status.SizeBytes != 100*mib {
		t.Errorf("status.sizeBytes = %d, must stay at the old size until the node reports growth", updated.Status.SizeBytes)
	}

	// Node realizes the bigger LV.
	writeThinPoolLvStatus(t, "vol-fs", thinLvStatus("thin-vol-fs", 200*mib, v1alpha1.ThinLvStatusStateNameInactive))
	if err := reconcile(t, "vol-fs"); err != nil {
		t.Fatal(err)
	}
	updated = getVolume(t, "vol-fs")
	if updated.Status.SizeBytes != 200*mib {
		t.Errorf("status.sizeBytes = %d, want 200 MiB after node report", updated.Status.SizeBytes)
	}
}

// Deleting a thin Volume goes through: mark thin LV Removed, wait for
// the node to remove it from status, forget the LV, delete the pool and
// release the finalizer.
func TestThinVolumeDeletion(t *testing.T) {
	// The removal wait now also verifies LVM reality (NF-13): answer
	// with the LV still present so the state machine keeps waiting.
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "104857600")

	provision(t, "vol-del")
	volume := getVolume(t, "vol-del")
	if err := apiClient.Delete(context.Background(), volume); err != nil {
		t.Fatal(err)
	}

	// Step 1: the controller requests removal; the node has not acted.
	err := reconcile(t, "vol-del")
	if _, ok := err.(*util.WatchPending); !ok {
		t.Fatalf("reconcile err = %v, want *util.WatchPending", err)
	}
	// NF-13: while waiting, the controller must verify against LVM
	// reality so that an out-of-band lvremove cannot wedge deletion.
	{
		var probed bool
		for _, args := range fake.Calls("lvm") {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "lvs ") && strings.Contains(joined, "vg0/thin-vol-del") {
				probed = true
			}
		}
		if !probed {
			t.Error("expected an lvs reality probe for thin-vol-del while waiting")
		}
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

// NF-13: if the thin LV backing the Volume was removed out-of-band, the
// node can never report the removal through status. The reality probe
// must notice that the storage side is gone, prune the stale status, and
// let the finalizer drop instead of wedging the deletion forever.
func TestThinVolumeDeletionWithExternallyRemovedLv(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 1, "Failed to find logical volume vg0/thin-vol-gone")

	provision(t, "vol-gone")
	volume := getVolume(t, "vol-gone")
	if err := apiClient.Delete(context.Background(), volume); err != nil {
		t.Fatal(err)
	}

	// The node never gets to report anything: deletion must converge on
	// its own. Like the happy-path test, the ThinPoolLv Delete write
	// back inside RemoveBlob may surface one Conflict; tolerate exactly
	// that and nothing else.
	done := false
	for attempt := 0; attempt < 3 && !done; attempt++ {
		err := reconcile(t, "vol-gone")
		switch {
		case err == nil:
			done = true
		case errors.IsConflict(err):
		default:
			t.Fatalf("reconcile attempt %d: %v", attempt, err)
		}
	}
	if !done {
		t.Fatal("Volume deletion never completed despite the LV being gone")
	}

	err := apiClient.Get(context.Background(),
		types.NamespacedName{Name: "vol-gone", Namespace: config.Namespace}, &v1alpha1.Volume{})
	if !errors.IsNotFound(err) {
		t.Errorf("Volume still exists after out-of-band LV removal flow (err=%v)", err)
	}

	pool := getThinPoolLv(t, "vol-gone")
	if lv := pool.Spec.FindThinLv("thin-vol-gone"); lv != nil {
		t.Errorf("stale thin LV spec entry survived: %+v", lv)
	}
	if lv := pool.Status.FindThinLv("thin-vol-gone"); lv != nil {
		t.Errorf("stale thin LV status entry survived: %+v", lv)
	}
	if pool.DeletionTimestamp == nil {
		t.Error("emptied ThinPoolLv must be marked for deletion")
	}

	// The reality probe is what unblocked the deletion; pin that it ran.
	probed := false
	for _, args := range fake.Calls("lvm") {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "lvs ") && strings.Contains(joined, "vg0/thin-vol-gone") {
			probed = true
		}
	}
	if !probed {
		t.Error("expected an lvs reality probe for thin-vol-gone")
	}
}

func TestThinVolumeReconcileInputValidation(t *testing.T) {
	t.Run("missing volume is not an error", func(t *testing.T) {
		if err := reconcile(t, "vol-absent"); err != nil {
			t.Errorf("reconcile of absent Volume = %v, want nil", err)
		}
	})

	t.Run("block and filesystem type together is rejected by admission", func(t *testing.T) {
		volume := newThinVolume("vol-badtype")
		volume.Spec.Type.Filesystem = &v1alpha1.VolumeTypeFilesystem{FsType: "ext4"}
		// Issue #314 (KSA-11): the CEL rules on spec.type reject the
		// shape before the reconciler ever sees it.
		err := apiClient.Create(context.Background(), volume)
		if !errors.IsInvalid(err) {
			t.Errorf("create with both block and filesystem = %v, want an admission rejection", err)
		}
	})

	t.Run("clone contents without source is rejected by admission", func(t *testing.T) {
		volume := newThinVolume("vol-badcontents")
		volume.Spec.Contents.ContentsType = v1alpha1.VolumeContentsTypeCloneVolume
		// Issue #314 (KSA-11): see above for the contents union rule.
		err := apiClient.Create(context.Background(), volume)
		if !errors.IsInvalid(err) {
			t.Errorf("create CloneContents contents without a source = %v, want an admission rejection", err)
		}
	})

	// The reconciler keeps its own guards for objects that predate the
	// CEL rules (an upgraded cluster never re-admits a stored spec).
	// Such shapes can no longer be persisted through the API server, so
	// the guards are exercised against a fake client, which admits
	// anything.
	t.Run("block and filesystem type together is rejected", func(t *testing.T) {
		volume := newThinVolume("vol-badtype")
		volume.Spec.Type.Filesystem = &v1alpha1.VolumeTypeFilesystem{FsType: "ext4"}

		// Issue #316 (KSA-17): an invalid spec is definitive, not a
		// requeue - it lands on the CR as a terminal Failed condition
		// the CSI wait can see.  The CEL rules now reject this shape at
		// admission, so the legacy-object guard runs (and asserts its
		// verdict) on the fake client.
		c, err := reconcileFake(t, volume)
		if err != nil {
			t.Errorf("reconcile err = %v, want nil (terminal verdict)", err)
		}
		requireFakeVolumeTerminalFailure(t, c, "vol-badtype",
			v1alpha1.VolumeConditionFailedReasonInvalidSpec, "invalid volume type")
	})

	t.Run("clone contents without source is rejected", func(t *testing.T) {
		volume := newThinVolume("vol-badcontents")
		volume.Spec.Contents.ContentsType = v1alpha1.VolumeContentsTypeCloneVolume

		c, err := reconcileFake(t, volume)
		if err != nil {
			t.Errorf("reconcile err = %v, want nil (terminal verdict)", err)
		}
		requireFakeVolumeTerminalFailure(t, c, "vol-badcontents",
			v1alpha1.VolumeConditionFailedReasonInvalidSpec, "invalid volume contents")
	})
}

// reconcileFake reconciles name against a fake client seeded with
// objects, for shapes the API server's CEL validation no longer admits.
func reconcileFake(t *testing.T, objects ...client.Object) (client.Client, error) {
	t.Helper()
	c := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithStatusSubresource(&v1alpha1.Volume{}, &v1alpha1.ThinPoolLv{}).
		WithObjects(objects...).
		Build()
	r := &cluster.VolumeReconciler{Client: c, Scheme: config.Scheme}
	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: objects[0].GetName(), Namespace: config.Namespace},
	})
	return c, err
}

// requireFakeVolumeTerminalFailure checks the terminal verdict on an
// object that only a fake client can hold (CEL rejects it at
// admission; it models a stored shape that predates the rules).
func requireFakeVolumeTerminalFailure(t *testing.T, c client.Client, name, wantReason, wantMessageSubstr string) {
	t.Helper()
	var volume v1alpha1.Volume
	key := types.NamespacedName{Name: name, Namespace: config.Namespace}
	if err := c.Get(context.Background(), key, &volume); err != nil {
		t.Fatalf("get fake Volume %s: %v", name, err)
	}
	cond := meta.FindStatusCondition(volume.Status.Conditions, v1alpha1.VolumeConditionFailed)
	if cond == nil {
		t.Fatalf("fake Volume %s has no Failed condition: %+v", name, volume.Status.Conditions)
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
	if volume.Status.ObservedGeneration != volume.Generation {
		t.Errorf("observedGeneration = %d, want %d", volume.Status.ObservedGeneration, volume.Generation)
	}
}

// Issue #39: the Volume reconciler also sweeps abandoned Volume CRs, judging
// each one against its claim and its PersistentVolume through a client that is
// not restricted to the driver namespace. Against the real API server that
// extra pass must not disturb an ordinary provisioning: it lists Volumes and
// PersistentVolumes, keeps everything inside the grace period, and leaves the
// volume flow to its own devices.
//
// The reclaim itself is pinned in volume_gc_test.go with a frozen clock: the
// API server always stamps creationTimestamp with the current time, so nothing
// created inside envtest can ever be old enough to look abandoned.
func TestThinVolumeReconcilesWithAbandonedCrSweep(t *testing.T) {
	volume := newThinVolume("pvc-30429fac-9f77-480c-8b6d-3c3c5da072dc")
	volume.Annotations = map[string]string{config.ClaimRefAnnotation: "default/smoke-thin"}
	mustCreate(t, volume)
	t.Cleanup(func() {
		if err := apiClient.Get(context.Background(),
			client.ObjectKeyFromObject(volume), &v1alpha1.Volume{}); err != nil {
			t.Errorf("Volume %s vanished during the sweep: %v", volume.Name, err)
		}
	})

	recorder := record.NewFakeRecorder(16)
	r := &cluster.VolumeReconciler{
		Client:        apiClient,
		Scheme:        config.Scheme,
		ClusterClient: apiClient,
		Recorder:      recorder,
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: volume.Name, Namespace: config.Namespace},
	}); err != nil {
		t.Fatalf("reconcile with the abandoned-CR sweep enabled: %v", err)
	}

	// The ordinary provisioning ran.
	if pool := getThinPoolLv(t, volume.Name); pool.Spec.VgName != testVg {
		t.Errorf("ThinPoolLv.Spec.VgName = %q, want %q", pool.Spec.VgName, testVg)
	}

	select {
	case event := <-recorder.Events:
		t.Errorf("the sweep reclaimed a Volume CR inside the grace period: %s", event)
	default:
	}
}

// --- offline (linear) resize -------------------------------------------

func newLinearVolume(name string) *v1alpha1.Volume {
	volume := newThinVolume(name)
	volume.Spec.Mode = v1alpha1.VolumeModeLinear
	return volume
}

// markProvisioned writes the status the node manager leaves behind once a
// linear volume is created, wiped and released: size and path reported, the
// data source completed, the volume Available and not Abnormal.
func markProvisioned(t *testing.T, name, path string, sizeBytes int64) {
	t.Helper()
	volume := getVolume(t, name)
	volume.Status.Path = path
	volume.Status.SizeBytes = sizeBytes
	for _, condition := range []metav1.Condition{
		{
			Type:    v1alpha1.VolumeConditionLvCreated,
			Status:  metav1.ConditionTrue,
			Reason:  "Created",
			Message: "lvm logical volume created",
		},
		{
			Type:    v1alpha1.VolumeConditionDataSourceCompleted,
			Status:  metav1.ConditionTrue,
			Reason:  "Completed",
			Message: "wipe completed",
		},
		{
			Type:    v1alpha1.VolumeConditionAvailable,
			Status:  metav1.ConditionTrue,
			Reason:  "Available",
			Message: "volume ready for use",
		},
		{
			Type:    v1alpha1.VolumeConditionAbnormal,
			Status:  metav1.ConditionFalse,
			Reason:  "Available",
			Message: "volume ready for use",
		},
	} {
		meta.SetStatusCondition(&volume.Status.Conditions, condition)
	}
	if err := apiClient.Status().Update(context.Background(), volume); err != nil {
		t.Fatalf("mark %s provisioned: %v", name, err)
	}
}

// A linear volume can only be resized offline, so the pass that starts the
// resize must retire all three conditions at once.  They used to be chained
// with '||', which short-circuited after the first change: the first pass of
// an offline resize flipped DataSourceCompleted and left Available=True and
// Abnormal untouched - the volume advertised itself as ready, and nothing as
// abnormal, for the whole resize and re-wipe window.
func TestLinearVolumeOfflineResizeMarksUnavailable(t *testing.T) {
	// Issue #304: the resize is ROUTED through a LinearLv request; the
	// cluster controller must not run any LVM itself.  The fake answers
	// nothing successfully - if a host command slips back in, the test
	// fails.
	fake := fakeexec.New(t)
	fake.Add("lvm", 1, "refused: cluster controller has no host access")

	mustCreate(t, newLinearVolume("vol-lin-resize"))
	markProvisioned(t, "vol-lin-resize", "/dev/vg0/vol-lin-resize", 100*mib)
	resizeSpec(t, "vol-lin-resize", 200*mib)

	if err := reconcile(t, "vol-lin-resize"); err != nil {
		t.Fatalf("resize reconcile = %v, want nil", err)
	}
	if calls := fake.Calls("lvm"); len(calls) != 0 {
		t.Errorf("cluster controller ran LVM during linear resize, want none: %v", calls)
	}

	volume := getVolume(t, "vol-lin-resize")
	for _, want := range []struct {
		condType string
		status   metav1.ConditionStatus
	}{
		{v1alpha1.VolumeConditionDataSourceCompleted, metav1.ConditionFalse},
		{v1alpha1.VolumeConditionAvailable, metav1.ConditionFalse},
		{v1alpha1.VolumeConditionAbnormal, metav1.ConditionTrue},
	} {
		got := meta.FindStatusCondition(volume.Status.Conditions, want.condType)
		if got == nil {
			t.Errorf("condition %s is missing: %+v", want.condType, volume.Status.Conditions)
			continue
		}
		if got.Status != want.status {
			t.Errorf("condition %s = %s, want %s: %+v", want.condType, got.Status, want.status, got)
		}
		if got.Reason != "Resizing" {
			t.Errorf("condition %s reason = %q, want Resizing", want.condType, got.Reason)
		}
	}
}

// --- temporary clone snapshot cleanup -------------------------------------

// countingPoolListClient counts the ThinPoolLv lists a reconcile performs, so
// the labeled fast path can be pinned not to go looking for pools at all.
type countingPoolListClient struct {
	client.Client
	poolLists *int
}

func (c countingPoolListClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*v1alpha1.ThinPoolLvList); ok {
		*c.poolLists++
	}
	return c.Client.List(ctx, list, opts...)
}

// reportNodePoolState is the node manager's job: every ThinLv the pool spec
// asks for appears in status in the state the spec asks for.  The cluster
// controller waits for exactly that at each step of the clone teardown.
func reportNodePoolState(t *testing.T, poolName string) {
	t.Helper()
	pool := getThinPoolLv(t, poolName)
	statuses := make([]v1alpha1.ThinLvStatus, 0, len(pool.Spec.ThinLvs))
	for _, lv := range pool.Spec.ThinLvs {
		state := v1alpha1.ThinLvStatusStateNameInactive
		switch lv.State.Name {
		case v1alpha1.ThinLvSpecStateNameActive:
			state = v1alpha1.ThinLvStatusStateNameActive
		case v1alpha1.ThinLvSpecStateNameRemoved:
			state = v1alpha1.ThinLvStatusStateNameRemoved
		}
		size := lv.SizeBytes
		if reported := pool.Status.FindThinLv(lv.Name); reported != nil && reported.SizeBytes > size {
			size = reported.SizeBytes
		}
		statuses = append(statuses, thinLvStatus(lv.Name, size, state))
	}
	writeThinPoolLvStatus(t, poolName, statuses...)
}

// volumeOwnerRef mirrors what controllerutil.SetOwnerReference writes.
func volumeOwnerRef(volume *v1alpha1.Volume) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: config.Domain + "/v1alpha1",
		Kind:       "Volume",
		Name:       volume.Name,
		UID:        volume.UID,
	}
}

// cloneFixture creates a thin source Volume whose pool also holds the
// temporary clone snapshot of `target`, activated and owned by that target -
// the state a clone target leaves behind once SnapshotBlob and both
// activations succeeded.  `labels` are the target's labels; empty means the
// target was deleted inside the window before activateDataSource wrote them.
func cloneFixture(t *testing.T, source, target string, labels map[string]string) {
	t.Helper()

	mustCreate(t, newThinVolume(source))

	cloneVolume := newThinVolume(target)
	cloneVolume.Labels = labels
	cloneVolume.Spec.Contents = v1alpha1.VolumeContents{
		ContentsType: v1alpha1.VolumeContentsTypeCloneVolume,
		CloneVolume:  &v1alpha1.VolumeContentsCloneVolume{SourceVolume: source},
	}
	cloneVolume.Finalizers = []string{config.Finalizer}
	mustCreate(t, cloneVolume)

	pool := &v1alpha1.ThinPoolLv{
		ObjectMeta: metav1.ObjectMeta{
			Name:      source,
			Namespace: config.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				volumeOwnerRef(getVolume(t, source)),
				volumeOwnerRef(getVolume(t, target)),
			},
		},
		Spec: v1alpha1.ThinPoolLvSpec{
			VgName:       testVg,
			SizeBytes:    1024 * mib,
			ActiveOnNode: config.LocalNodeName,
			ThinLvs: []v1alpha1.ThinLvSpec{
				{
					Name:      "thin-" + source,
					SizeBytes: 100 * mib,
					Contents:  v1alpha1.ThinLvContents{ContentsType: v1alpha1.ThinLvContentsTypeEmpty},
					State:     v1alpha1.ThinLvSpecState{Name: v1alpha1.ThinLvSpecStateNameInactive},
				},
				{
					Name:     "thin-clone-" + target,
					ReadOnly: true,
					Contents: v1alpha1.ThinLvContents{
						ContentsType: v1alpha1.ThinLvContentsTypeSnapshot,
						Snapshot:     &v1alpha1.ThinLvContentsSnapshot{SourceThinLvName: "thin-" + source},
					},
					State: v1alpha1.ThinLvSpecState{Name: v1alpha1.ThinLvSpecStateNameActive},
				},
			},
		},
	}
	mustCreate(t, pool)
	writeThinPoolLvStatus(t, source,
		thinLvStatus("thin-"+source, 100*mib, v1alpha1.ThinLvStatusStateNameInactive),
		thinLvStatus("thin-clone-"+target, 100*mib, v1alpha1.ThinLvStatusStateNameActive))
}

// deleteCloneTarget drives the deletion of the target to completion, reporting
// the LVM state the node would report at every waiting point.
func deleteCloneTarget(t *testing.T, poolLists *int, target, source string) {
	t.Helper()

	volume := getVolume(t, target)
	if err := apiClient.Delete(context.Background(), volume); err != nil {
		t.Fatalf("delete %s: %v", target, err)
	}
	// The clone's population (dd from the temporary snapshot) quiesces
	// on its node before the teardown may release anything (issue #306).
	// Labeled fixtures need this witness; unlabeled ones ignore it.
	markVolumeQuiesced(t, target)

	r := &cluster.VolumeReconciler{
		Client: countingPoolListClient{Client: apiClient, poolLists: poolLists},
		Scheme: config.Scheme,
	}
	for round := 0; round < 12; round++ {
		_, err := r.Reconcile(context.Background(), ctrl.Request{
			NamespacedName: types.NamespacedName{Name: target, Namespace: config.Namespace},
		})
		if err != nil {
			if _, pending := err.(*util.WatchPending); !pending {
				t.Fatalf("round %d of deleting %s: %v", round, target, err)
			}
		}
		gone := &v1alpha1.Volume{}
		if err := apiClient.Get(context.Background(),
			types.NamespacedName{Name: target, Namespace: config.Namespace}, gone); errors.IsNotFound(err) {
			return
		}
		reportNodePoolState(t, source)
	}
	t.Fatalf("Volume %s was never deleted", target)
}

// assertCloneSourceReleased pins the outcome: the temporary snapshot is gone
// from the source pool, the target no longer owns that pool, and the pool is
// no longer pinned to a node.
func assertCloneSourceReleased(t *testing.T, source, target string) {
	t.Helper()

	pool := getThinPoolLv(t, source)
	if lv := pool.Spec.FindThinLv("thin-clone-" + target); lv != nil {
		t.Errorf("temporary clone snapshot still in the source pool spec: %+v", lv)
	}
	if lv := pool.Status.FindThinLv("thin-clone-" + target); lv != nil {
		t.Errorf("temporary clone snapshot still in the source pool status: %+v", lv)
	}
	if slices.ContainsFunc(pool.OwnerReferences,
		func(ref metav1.OwnerReference) bool { return ref.Kind == "Volume" && ref.Name == target }) {
		t.Errorf("the deleted target still owns the source pool: %+v", pool.OwnerReferences)
	}
	if pool.Spec.ActiveOnNode != "" {
		t.Errorf("the source pool is still pinned to %q: an Active clone snapshot "+
			"is what InterestedNodes pins it with", pool.Spec.ActiveOnNode)
	}
	// The source itself must survive its clone target.
	if lv := pool.Spec.FindThinLv("thin-" + source); lv == nil {
		t.Errorf("the source volume's own LV was removed with its clone: %+v", pool.Spec.ThinLvs)
	}
}

// The label path: cleanup finds the source pool through the label.
func TestCloneTargetWithLabelReleasesTempSnapshot(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "104857600") // the temporary LV really exists until removed

	cloneFixture(t, "vol-labeled-src", "vol-labeled-tgt", map[string]string{
		config.CloneSourceLabel:    "vol-labeled-src",
		config.PopulationNodeLabel: config.LocalNodeName,
	})

	var poolLists int
	deleteCloneTarget(t, &poolLists, "vol-labeled-tgt", "vol-labeled-src")
	assertCloneSourceReleased(t, "vol-labeled-src", "vol-labeled-tgt")
	if poolLists != 0 {
		t.Errorf("the labeled path listed ThinPoolLvs %d times, want 0 (the label is the fast path)", poolLists)
	}
}

// The window: the target was deleted after the temporary snapshot was created
// and activated, but before activateDataSource wrote the label.  Nothing tells
// the cleanup where to look, and looking nowhere is exactly what leaked the LV
// and pinned the source pool's activation forever.
func TestCloneTargetWithoutLabelReleasesTempSnapshot(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "104857600")

	cloneFixture(t, "vol-window-src", "vol-window-tgt", nil)

	var poolLists int
	deleteCloneTarget(t, &poolLists, "vol-window-tgt", "vol-window-src")
	assertCloneSourceReleased(t, "vol-window-src", "vol-window-tgt")
	if poolLists == 0 {
		t.Error("the unlabeled path did not look for the source pool")
	}
}

// A target whose temporary snapshot is already gone but whose owner reference
// outlived the last Update of the teardown: deleting the target must not take
// the source pool down with it, so the leftover reference goes first.
func TestCloneTargetWithoutLabelDropsLeftoverOwnerRef(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "104857600")

	cloneFixture(t, "vol-orphan-src", "vol-orphan-tgt", nil)

	// What is left is only the reference: the LV is forgotten from spec and
	// status.
	pool := getThinPoolLv(t, "vol-orphan-src")
	pool.Spec.ThinLvs = []v1alpha1.ThinLvSpec{
		{
			Name:      "thin-vol-orphan-src",
			SizeBytes: 100 * mib,
			Contents:  v1alpha1.ThinLvContents{ContentsType: v1alpha1.ThinLvContentsTypeEmpty},
			State:     v1alpha1.ThinLvSpecState{Name: v1alpha1.ThinLvSpecStateNameInactive},
		},
	}
	if err := apiClient.Update(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	writeThinPoolLvStatus(t, "vol-orphan-src",
		thinLvStatus("thin-vol-orphan-src", 100*mib, v1alpha1.ThinLvStatusStateNameInactive))

	deleteCloneTarget(t, new(int), "vol-orphan-tgt", "vol-orphan-src")
	assertCloneSourceReleased(t, "vol-orphan-src", "vol-orphan-tgt")
}

// An ordinary (non-clone) Volume must not be dragged into the pool search.
func TestPlainVolumeDeletionDoesNotSearchPools(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "104857600")

	mustCreate(t, func() *v1alpha1.Volume {
		volume := newThinVolume("vol-plain")
		volume.Finalizers = []string{config.Finalizer}
		return volume
	}())

	var poolLists int
	deleteCloneTarget(t, &poolLists, "vol-plain", "vol-plain")
	if poolLists != 0 {
		t.Errorf("deleting a non-clone Volume listed ThinPoolLvs %d times, want 0", poolLists)
	}
}

// Issue #463: a parked create (WatchPending swallowed to a nil error)
// must still come back on a bounded requeue.  Without it, one lost
// watch event - found live when a same-name delete/recreate burst
// swallowed the ThinPoolLv wake-ups - wedged the CSI CreateVolume call
// forever: the volume sat with an empty status while both controllers
// waited for an event nobody was going to send.
func TestThinVolumeParkedCreateRequeues(t *testing.T) {
	mustCreate(t, newThinVolume("vol-requeue"))
	result, err := reconcileResult(t, "vol-requeue")
	if err != nil {
		t.Fatalf("reconcile returned %v, want WatchPending swallowed as nil", err)
	}
	if result.RequeueAfter <= 0 {
		t.Errorf("RequeueAfter = %v, want the bounded #463 wake-up (> 0)", result.RequeueAfter)
	}
}
