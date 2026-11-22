// SPDX-License-Identifier: Apache-2.0

package node_test

import (
	"context"
	"slices"
	"strings"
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
	"gitlab.com/kubesan/kubesan/internal/manager/node"
	"gitlab.com/kubesan/kubesan/internal/testutil/fakeexec"
)

const (
	nodeA  = "node-a"
	nodeB  = "node-b"
	mib    = int64(1024 * 1024)
	testVg = "vg0"
)

// --- helpers -----------------------------------------------------------

func mustCreate(t *testing.T, obj client.Object) {
	t.Helper()
	if err := apiClient.Create(context.Background(), obj); err != nil {
		t.Fatalf("create %s: %v", obj.GetName(), err)
	}
}

func reconcilePool(t *testing.T, name string) error {
	t.Helper()
	r := &node.ThinPoolLvNodeReconciler{Client: apiClient, Scheme: config.Scheme}
	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: name, Namespace: config.Namespace},
	})
	return err
}

func reconcileVolume(t *testing.T, name string) error {
	t.Helper()
	r := &node.VolumeNodeReconciler{Client: apiClient, Scheme: config.Scheme}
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

func getPool(t *testing.T, name string) *v1alpha1.ThinPoolLv {
	t.Helper()
	pool := &v1alpha1.ThinPoolLv{}
	if err := apiClient.Get(context.Background(),
		types.NamespacedName{Name: name, Namespace: config.Namespace}, pool); err != nil {
		t.Fatalf("get ThinPoolLv %s: %v", name, err)
	}
	return pool
}

func newVolume(name string, attachTo []string) *v1alpha1.Volume {
	return &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec: v1alpha1.VolumeSpec{
			VgName:        testVg,
			Mode:          v1alpha1.VolumeModeThin,
			Type:          v1alpha1.VolumeType{Block: &v1alpha1.VolumeTypeBlock{}},
			Contents:      v1alpha1.VolumeContents{ContentsType: v1alpha1.VolumeContentsTypeEmpty},
			AccessModes:   []v1alpha1.VolumeAccessMode{v1alpha1.VolumeAccessModeSingleNodeMultiWriter},
			SizeBytes:     100 * mib,
			AttachToNodes: attachTo,
		},
	}
}

// markVolumeAvailable fills the status the cluster controller would
// have produced for a provisioned volume.
func markVolumeAvailable(t *testing.T, name string, sizeBytes int64) {
	t.Helper()
	volume := getVolume(t, name)
	volume.Status.SizeBytes = sizeBytes
	meta.SetStatusCondition(&volume.Status.Conditions, metav1.Condition{
		Type: v1alpha1.VolumeConditionAvailable, Status: metav1.ConditionTrue, Reason: "Test",
	})
	if err := apiClient.Status().Update(context.Background(), volume); err != nil {
		t.Fatalf("mark %s available: %v", name, err)
	}
}

// createProvisionedPool creates the per-volume ThinPoolLv with the
// volume's thin LV in spec and the given status, as the cluster and
// node controllers would have left it after provisioning.
func createProvisionedPool(t *testing.T, volumeName string, statusActive bool, activeOnNode string) {
	t.Helper()
	thinLv := thinpoollvName(volumeName)
	pool := &v1alpha1.ThinPoolLv{
		ObjectMeta: metav1.ObjectMeta{Name: volumeName, Namespace: config.Namespace},
		Spec: v1alpha1.ThinPoolLvSpec{
			VgName:       testVg,
			SizeBytes:    mib,
			ActiveOnNode: "",
			ThinLvs: []v1alpha1.ThinLvSpec{{
				Name:      thinLv,
				SizeBytes: 100 * mib,
				ReadOnly:  false,
				Contents:  v1alpha1.ThinLvContents{ContentsType: v1alpha1.ThinLvContentsTypeEmpty},
				State:     v1alpha1.ThinLvSpecState{Name: v1alpha1.ThinLvSpecStateNameInactive},
			}},
		},
	}
	mustCreate(t, pool)

	lvStatus := v1alpha1.ThinLvStatus{
		Name:      thinLv,
		SizeBytes: 100 * mib,
		State:     v1alpha1.ThinLvStatusState{Name: v1alpha1.ThinLvStatusStateNameInactive},
	}
	if statusActive {
		lvStatus.State = v1alpha1.ThinLvStatusState{
			Name:   v1alpha1.ThinLvStatusStateNameActive,
			Active: &v1alpha1.ThinLvStatusStateActive{Path: "/dev/" + testVg + "/" + thinLv},
		}
	}
	pool = getPool(t, volumeName)
	pool.Status.ActiveOnNode = activeOnNode
	pool.Status.ThinLvs = []v1alpha1.ThinLvStatus{lvStatus}
	meta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ThinPoolLvConditionAvailable, Status: metav1.ConditionTrue, Reason: "Test",
	})
	if statusActive {
		meta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
			Type: v1alpha1.ThinPoolLvConditionActive, Status: metav1.ConditionTrue, Reason: "Test",
		})
	}
	if err := apiClient.Status().Update(context.Background(), pool); err != nil {
		t.Fatalf("set pool %s status: %v", volumeName, err)
	}
}

func thinpoollvName(volumeName string) string { return "thin-" + volumeName }

func setPoolStatus(t *testing.T, name string, mutate func(*v1alpha1.ThinPoolLv)) {
	t.Helper()
	pool := getPool(t, name)
	mutate(pool)
	if err := apiClient.Status().Update(context.Background(), pool); err != nil {
		t.Fatalf("update pool %s status: %v", name, err)
	}
}

// setVolumeStatus updates the status subresource directly.
func setVolumeStatus(t *testing.T, name string, mutate func(*v1alpha1.Volume)) {
	t.Helper()
	volume := getVolume(t, name)
	mutate(volume)
	if err := apiClient.Status().Update(context.Background(), volume); err != nil {
		t.Fatalf("update volume %s status: %v", name, err)
	}
}

func setVolumeSpec(t *testing.T, name string, mutate func(*v1alpha1.Volume)) {
	t.Helper()
	volume := getVolume(t, name)
	mutate(volume)
	if err := apiClient.Update(context.Background(), volume); err != nil {
		t.Fatalf("update volume %s spec: %v", name, err)
	}
}

// joinCalls flattens the recorded argument lists of a fake command.
func joinCalls(fake *fakeexec.Fake, name string) string {
	var sb strings.Builder
	for _, args := range fake.Calls(name) {
		sb.WriteString(strings.Join(args, " "))
		sb.WriteString("\n")
	}
	return sb.String()
}

// --- ThinPoolLv node reconciler ----------------------------------------

func TestPoolNodeSkipsUntilAvailable(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")
	fake.Add("dmsetup", 0, "")

	pool := &v1alpha1.ThinPoolLv{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-wait", Namespace: config.Namespace},
		Spec:       v1alpha1.ThinPoolLvSpec{VgName: testVg, SizeBytes: mib},
	}
	mustCreate(t, pool)

	if err := reconcilePool(t, "pool-wait"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got := joinCalls(fake, "lvm") + joinCalls(fake, "dmsetup"); got != "" {
		t.Errorf("no host commands expected before the pool is Available, got:\n%s", got)
	}
}

func TestPoolNodeIgnoresForeignPool(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")
	fake.Add("dmsetup", 0, "")

	createProvisionedPool(t, "pool-foreign", false, "")
	// The cluster controller assigned activation to another node.
	pool := getPool(t, "pool-foreign")
	pool.Spec.ActiveOnNode = nodeB
	if err := apiClient.Update(context.Background(), pool); err != nil {
		t.Fatal(err)
	}

	if err := reconcilePool(t, "pool-foreign"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got := joinCalls(fake, "lvm"); got != "" {
		t.Errorf("no lvm invocations expected for a foreign pool, got:\n%s", got)
	}
	if pool = getPool(t, "pool-foreign"); pool.Status.ActiveOnNode != "" {
		t.Errorf("Status.ActiveOnNode = %q, want untouched", pool.Status.ActiveOnNode)
	}
}

func TestPoolNodeWaitsForForeignNodeToDeactivate(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")
	fake.Add("dmsetup", 0, "")

	createProvisionedPool(t, "pool-handover", false, nodeB)
	pool := getPool(t, "pool-handover")
	pool.Spec.ActiveOnNode = nodeA
	pool.Spec.ThinLvs[0].State.Name = v1alpha1.ThinLvSpecStateNameActive
	if err := apiClient.Update(context.Background(), pool); err != nil {
		t.Fatal(err)
	}

	if err := reconcilePool(t, "pool-handover"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got := joinCalls(fake, "lvm"); got != "" {
		t.Errorf("must not activate while %q still reports active, got:\n%s", nodeB, got)
	}
	if pool = getPool(t, "pool-handover"); pool.Status.ActiveOnNode != nodeB {
		t.Errorf("Status.ActiveOnNode = %q, want %q unchanged", pool.Status.ActiveOnNode, nodeB)
	}
}

func TestPoolNodeDeactivatesPoolAssignedElsewhere(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")
	fake.Add("dmsetup", 0, "")

	// Pool was active on this node, spec no longer wants it here.
	createProvisionedPool(t, "pool-deact", true, nodeA)
	pool := getPool(t, "pool-deact")
	pool.Spec.ThinLvs[0].State.Name = v1alpha1.ThinLvSpecStateNameInactive
	if err := apiClient.Update(context.Background(), pool); err != nil {
		t.Fatal(err)
	}

	if err := reconcilePool(t, "pool-deact"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	calls := joinCalls(fake, "lvm")
	for _, want := range []string{"lvchange --devicesfile vg0 --activate n vg0/thin-pool-deact", "vg0/pool-deact"} {
		if !strings.Contains(calls, want) {
			t.Errorf("lvm calls missing %q:\n%s", want, calls)
		}
	}

	pool = getPool(t, "pool-deact")
	if pool.Status.ActiveOnNode != "" {
		t.Errorf("Status.ActiveOnNode = %q, want cleared", pool.Status.ActiveOnNode)
	}
	if meta.IsStatusConditionTrue(pool.Status.Conditions, v1alpha1.ThinPoolLvConditionActive) {
		t.Error("Active condition must be False after deactivation")
	}
	if lv := pool.Status.FindThinLv("thin-pool-deact"); lv == nil ||
		lv.State.Name != v1alpha1.ThinLvStatusStateNameInactive {
		t.Errorf("status thin LV = %+v, want Inactive", lv)
	}
}

// NF-13: the pool LV was removed from storage out-of-band while the
// status still claims it is active here. Deactivation must tolerate the
// missing LV and report reality (pool inactive) instead of erroring out
// forever — otherwise the ThinPoolLv and its Volume owner never converge.
func TestPoolNodeDeactivationToleratesGonePoolLv(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 1, "Failed to find logical volume vg0/pool-gone")
	fake.Add("dmsetup", 0, "")

	// Pool was active on this node, spec no longer wants it here.
	createProvisionedPool(t, "pool-gone", true, nodeA)
	pool := getPool(t, "pool-gone")
	pool.Spec.ThinLvs[0].State.Name = v1alpha1.ThinLvSpecStateNameInactive
	if err := apiClient.Update(context.Background(), pool); err != nil {
		t.Fatal(err)
	}

	if err := reconcilePool(t, "pool-gone"); err != nil {
		t.Fatalf("reconcile with gone pool LV: %v", err)
	}

	pool = getPool(t, "pool-gone")
	if pool.Status.ActiveOnNode != "" {
		t.Errorf("Status.ActiveOnNode = %q, want cleared", pool.Status.ActiveOnNode)
	}
	if meta.IsStatusConditionTrue(pool.Status.Conditions, v1alpha1.ThinPoolLvConditionActive) {
		t.Error("Active condition must be False once the gone pool is 'deactivated'")
	}
	if lv := pool.Status.FindThinLv("thin-pool-gone"); lv == nil ||
		lv.State.Name != v1alpha1.ThinLvStatusStateNameInactive {
		t.Errorf("status thin LV = %+v, want Inactive", lv)
	}
	// And the gone-LV tolerance must not swallow unrelated failures.
	if calls := joinCalls(fake, "lvm"); !strings.Contains(calls, "--activate n vg0/pool-gone") {
		t.Errorf("expected pool deactivation attempt:\n%s", calls)
	}
}

// --- Volume node reconciler (thin) --------------------------------------

// Note: the ATTACH flow (reconcileThinAttaching) is exercised by the
// integration suites, not here: dm.Create ends with a sanity check of
// /dev/mapper through /proc/1/root, which unprivileged unit test
// processes cannot see. What is covered here is the skip gate, the
// missing pool error, and the full DETACH handshake.

func TestVolumeNodeSkipsUntilAvailable(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")
	fake.Add("dmsetup", 0, "")

	mustCreate(t, newVolume("vol-notready", []string{nodeA}))
	if err := reconcileVolume(t, "vol-notready"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got := joinCalls(fake, "lvm") + joinCalls(fake, "dmsetup"); got != "" {
		t.Errorf("no host commands expected before the volume is Available, got:\n%s", got)
	}
}

func TestVolumeNodeMissingPoolReportsError(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")
	fake.Add("dmsetup", 0, "")
	mustCreate(t, newVolume("vol-nopool", []string{nodeA}))
	markVolumeAvailable(t, "vol-nopool", 100*mib)

	err := reconcileVolume(t, "vol-nopool")
	if !errors.IsNotFound(err) {
		t.Errorf("reconcile err = %v, want NotFound for missing ThinPoolLv", err)
	}
}

func TestVolumeNodeDetachWaitsThenReleases(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")
	fake.Add("dmsetup", 0, "")

	// Attached and staged on this node.
	mustCreate(t, newVolume("vol-det", []string{nodeA}))
	markVolumeAvailable(t, "vol-det", 100*mib)
	setVolumeStatus(t, "vol-det", func(v *v1alpha1.Volume) {
		v.Status.AttachedToNodes = []string{nodeA}
	})
	createProvisionedPool(t, "vol-det", true, nodeA)
	pool := getPool(t, "vol-det")
	pool.Spec.ThinLvs[0].State.Name = v1alpha1.ThinLvSpecStateNameActive
	if err := apiClient.Update(context.Background(), pool); err != nil {
		t.Fatal(err)
	}

	// CSI NodeUnstage clears the attach list.
	setVolumeSpec(t, "vol-det", func(v *v1alpha1.Volume) { v.Spec.AttachToNodes = nil })

	// Pass 1: dm devices removed, thin LV deactivation requested; the
	// pool status still shows Active, so the node reports
	// attachment-waiting (WatchPending swallowed by Reconcile).
	if err := reconcileVolume(t, "vol-det"); err != nil {
		t.Fatalf("detach pass 1: %v", err)
	}
	if calls := joinCalls(fake, "dmsetup"); !strings.Contains(calls, "remove") {
		t.Errorf("dmsetup remove missing:\n%s", calls)
	}
	pool = getPool(t, "vol-det")
	if lv := pool.Spec.FindThinLv("thin-vol-det"); lv == nil ||
		lv.State.Name != v1alpha1.ThinLvSpecStateNameInactive {
		t.Errorf("thin LV spec = %+v, want deactivation requested", lv)
	}
	// The activation claim must remain until the pool's node actually
	// deactivates the thin LV (recalcActiveOnNode re-asserts it).
	if pool.Spec.ActiveOnNode != nodeA {
		t.Errorf("pool.Spec.ActiveOnNode = %q, want %q until deactivation done", pool.Spec.ActiveOnNode, nodeA)
	}
	if volume := getVolume(t, "vol-det"); !slices.Contains(volume.Status.AttachedToNodes, nodeA) {
		t.Error("status must keep reporting the node until the thin LV is inactive")
	}

	// Pass 2: the pool node marked the LV inactive.
	setPoolStatus(t, "vol-det", func(p *v1alpha1.ThinPoolLv) {
		p.Status.ActiveOnNode = ""
		p.Status.ThinLvs = []v1alpha1.ThinLvStatus{{
			Name: "thin-vol-det", SizeBytes: 100 * mib,
			State: v1alpha1.ThinLvStatusState{Name: v1alpha1.ThinLvStatusStateNameInactive},
		}}
	})
	if err := reconcileVolume(t, "vol-det"); err != nil {
		t.Fatalf("detach pass 2: %v", err)
	}
	if volume := getVolume(t, "vol-det"); slices.Contains(volume.Status.AttachedToNodes, nodeA) {
		t.Errorf("status.AttachedToNodes = %v, want node removed", volume.Status.AttachedToNodes)
	}
}

// --- NBDExport node reconciler (host-independent parts) -----------------

func TestNBDExportNodeIgnoresForeignHost(t *testing.T) {
	fakeexec.New(t)

	export := &v1alpha1.NBDExport{
		ObjectMeta: metav1.ObjectMeta{Name: "exp-foreign", Namespace: config.Namespace},
		Spec: v1alpha1.NBDExportSpec{
			Host: nodeB, Export: "vol-x", Path: "/dev/vg0/thin-vol-x", SizeBytes: mib,
		},
	}
	mustCreate(t, export)

	r := &node.NBDExportNodeReconciler{Client: apiClient, Scheme: config.Scheme}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "exp-foreign", Namespace: config.Namespace},
	}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	got := &v1alpha1.NBDExport{}
	if err := apiClient.Get(context.Background(),
		types.NamespacedName{Name: "exp-foreign", Namespace: config.Namespace}, got); err != nil {
		t.Fatal(err)
	}
	if len(got.Finalizers) != 0 {
		t.Errorf("foreign export touched: finalizers %v", got.Finalizers)
	}
}

func TestNBDExportNodeDeletionWaitsForClients(t *testing.T) {
	fakeexec.New(t)

	export := &v1alpha1.NBDExport{
		ObjectMeta: metav1.ObjectMeta{
			Name: "exp-del", Namespace: config.Namespace, Finalizers: []string{config.Finalizer},
		},
		Spec: v1alpha1.NBDExportSpec{
			Host: nodeA, Export: "vol-y", Path: "/dev/vg0/thin-vol-y", SizeBytes: mib,
			Clients: []string{nodeB},
		},
	}
	mustCreate(t, export)
	r := &node.NBDExportNodeReconciler{Client: apiClient, Scheme: config.Scheme}
	reconcileExport := func() {
		if _, err := r.Reconcile(context.Background(), ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "exp-del", Namespace: config.Namespace},
		}); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	}

	// Mark for deletion while node-b is still a client.
	if err := apiClient.Delete(context.Background(), export); err != nil {
		t.Fatal(err)
	}
	reconcileExport()

	got := &v1alpha1.NBDExport{}
	if err := apiClient.Get(context.Background(),
		types.NamespacedName{Name: "exp-del", Namespace: config.Namespace}, got); err != nil {
		t.Fatal(err)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.NBDExportConditionAvailable)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "Deleting" {
		t.Errorf("Available = %+v, want False/Deleting so no new clients attach", cond)
	}
	if !controllerutil.ContainsFinalizer(got, config.Finalizer) {
		t.Error("finalizer must be kept while clients remain")
	}
}

// --- Online expansion while NBD clients hold the stale export -----------

// createLiveExport wires up the export a running RWX attach leaves
// behind: served by nodeA, connected by nodeB, at the given size.
func createLiveExport(t *testing.T, name, volumeName string, sizeBytes int64) *v1alpha1.NBDExport {
	t.Helper()
	export := &v1alpha1.NBDExport{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec: v1alpha1.NBDExportSpec{
			Host: nodeA, Export: volumeName,
			Path: "/dev/" + testVg + "/" + thinpoollvName(volumeName), SizeBytes: sizeBytes,
			Clients: []string{nodeB},
		},
	}
	mustCreate(t, export)
	return export
}

func getExport(t *testing.T, name string) *v1alpha1.NBDExport {
	t.Helper()
	got := &v1alpha1.NBDExport{}
	if err := apiClient.Get(context.Background(),
		types.NamespacedName{Name: name, Namespace: config.Namespace}, got); err != nil {
		t.Fatalf("get NBDExport %s: %v", name, err)
	}
	return got
}

// Issue #26: an online expansion must not keep ControllerExpandVolume
// waiting for NBD clients to detach from the stale-size export.  As
// soon as the thin LV is grown (pool status), the primary publishes
// the new Volume size even while the export teardown is pending.
func TestVolumeNodeExpansionPublishesSizeDuringExportTeardown(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")
	fake.Add("dmsetup", 0, "")

	mustCreate(t, newVolume("vol-exp", []string{nodeA, nodeB}))
	markVolumeAvailable(t, "vol-exp", 100*mib)
	setVolumeStatus(t, "vol-exp", func(v *v1alpha1.Volume) {
		v.Status.AttachedToNodes = []string{nodeA, nodeB}
		v.Status.NBDExport = nodeA + "-thin-vol-exp"
	})
	createProvisionedPool(t, "vol-exp", true, nodeA)
	createLiveExport(t, nodeA+"-thin-vol-exp", "vol-exp", 100*mib)

	// ControllerExpandVolume requested 200 MiB and the thinpoollv node
	// controller grew the thin LV (status) accordingly.
	setVolumeSpec(t, "vol-exp", func(v *v1alpha1.Volume) { v.Spec.SizeBytes = 200 * mib })
	setPoolStatus(t, "vol-exp", func(p *v1alpha1.ThinPoolLv) {
		p.Status.ThinLvs[0].SizeBytes = 200 * mib
	})

	if err := reconcileVolume(t, "vol-exp"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if v := getVolume(t, "vol-exp"); v.Status.SizeBytes != 200*mib {
		t.Errorf("status.SizeBytes = %d, want %d published while clients detach",
			v.Status.SizeBytes, 200*mib)
	}
	// The teardown itself started (stopping flag) but the export stays
	// until node-b releases it; recreate happens in a later reconcile.
	if e := getExport(t, nodeA+"-thin-vol-exp"); e.Spec.Path != "" {
		t.Errorf("export.Spec.Path = %q, want \"\" (stopping)", e.Spec.Path)
	}
}

// The same pending teardown WITHOUT a size increase (here: degraded
// export) must not touch the volume status.
func TestVolumeNodeTeardownWithoutExpansionKeepsSize(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")
	fake.Add("dmsetup", 0, "")

	mustCreate(t, newVolume("vol-teardown", []string{nodeA, nodeB}))
	markVolumeAvailable(t, "vol-teardown", 100*mib)
	setVolumeStatus(t, "vol-teardown", func(v *v1alpha1.Volume) {
		v.Status.AttachedToNodes = []string{nodeA, nodeB}
		v.Status.NBDExport = nodeA + "-thin-vol-teardown"
	})
	createProvisionedPool(t, "vol-teardown", true, nodeA)
	export := createLiveExport(t, nodeA+"-thin-vol-teardown", "vol-teardown", 100*mib)

	// Degraded: was serving (URI set) but is no longer Available.
	export = getExport(t, export.Name)
	export.Status.URI = "nbd://1.2.3.4:10809/exp"
	meta.SetStatusCondition(&export.Status.Conditions, metav1.Condition{
		Type: v1alpha1.NBDExportConditionAvailable, Status: metav1.ConditionFalse, Reason: "Test",
	})
	if err := apiClient.Status().Update(context.Background(), export); err != nil {
		t.Fatal(err)
	}

	if err := reconcileVolume(t, "vol-teardown"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if v := getVolume(t, "vol-teardown"); v.Status.SizeBytes != 100*mib {
		t.Errorf("status.SizeBytes = %d, want unchanged 100 MiB", v.Status.SizeBytes)
	}
}
