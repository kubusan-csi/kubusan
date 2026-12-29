// SPDX-License-Identifier: Apache-2.0

package node_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/conditions"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/node"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

const (
	nodeA  = "node-a"
	nodeB  = "node-b"
	mib    = int64(1024 * 1024)
	testVg = "vg0"
)

// --- helpers -----------------------------------------------------------

// readyNode registers a cluster node with the given Ready condition, so the
// The client prune has something realistic to judge.
func readyNode(name string, ready corev1.ConditionStatus) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	n.Status.Conditions = []corev1.NodeCondition{
		{Type: corev1.NodeReady, Status: ready, Reason: "test"},
	}
	return n
}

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
// have produced for a provisioned 100 MiB volume.
func markVolumeAvailable(t *testing.T, name string) {
	t.Helper()
	volume := getVolume(t, name)
	volume.Status.SizeBytes = 100 * mib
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
			Name: v1alpha1.ThinLvStatusStateNameActive,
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

// joinCalls flattens the recorded argument lists of a fake command,
// hiding the injected "--config <block>" pair that commands.Lvm()
// carries after the verb (Contains-style assertions then describe the
// driver's LVM invocation itself).
func joinCalls(fake *fakeexec.Fake, name string) string {
	var sb strings.Builder
	for _, args := range fake.Calls(name) {
		stripped := make([]string, 0, len(args))
		for i := 0; i < len(args); i++ {
			if args[i] == "--config" && i+1 < len(args) {
				i++
				continue
			}
			stripped = append(stripped, args[i])
		}
		sb.WriteString(strings.Join(stripped, " "))
		sb.WriteString("\n")
	}
	return sb.String()
}

// --- ThinPoolLv node reconciler ----------------------------------------

func TestPoolNodeCreatesUntilAvailable(t *testing.T) {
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
	// The pool LV create is node work now (the cluster manager has no
	// host access); activation probes (dmsetup) stay behind the Available
	// condition of this very pass.
	got := joinCalls(fake, "lvm")
	if !strings.Contains(got, "lvcreate") || !strings.Contains(got, "--type thin-pool") {
		t.Errorf("expected pool lvcreate on a pool without the Available condition, got:\n%s", got)
	}
	if probe := joinCalls(fake, "dmsetup"); probe != "" {
		t.Errorf("no activation probes expected on the create pass, got:\n%s", probe)
	}
	if got := getPool(t, "pool-wait"); !meta.IsStatusConditionTrue(got.Status.Conditions, v1alpha1.ThinPoolLvConditionAvailable) {
		t.Errorf("pool not Available after the create pass: %+v", got.Status.Conditions)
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

// Note: the ATTACH flow (reconcileThinAttaching) is exercised here with
// the process-wide mapper-path observer injected in suite_test.go
// (issue #567): the fake dmsetup never creates a real /dev/mapper
// device, and the observer - not the test host - decides what Create
// sees.  What remains integration-only is the real udev/mapper
// visibility itself (dm.TestCreateRealMapperVisibility, privileged).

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
	markVolumeAvailable(t, "vol-nopool")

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
	markVolumeAvailable(t, "vol-det")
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

// TestNBDExportNodeHealthFailureAnnotatesCondition (issue #484 gap 3):
// the DeviceError verdict of a degraded export resolves to the degraded
// gauge this very code path pins, and to the KubuSanNBDExportDegraded
// runbook - one describe line answers "what to chart" and "what to do".
func TestNBDExportNodeHealthFailureAnnotatesCondition(t *testing.T) {
	fakeexec.New(t)

	export := &v1alpha1.NBDExport{
		ObjectMeta: metav1.ObjectMeta{
			Name: "exp-sick", Namespace: config.Namespace, Finalizers: []string{config.Finalizer},
		},
		Spec: v1alpha1.NBDExportSpec{
			Host: nodeA, Export: "vol-sick", Path: "/dev/vg0/thin-vol-sick", SizeBytes: mib,
			Clients: []string{nodeB},
		},
	}
	mustCreate(t, export)

	// Pretend the export is serving (URI set, Available=True) so the
	// pass reaches the health check instead of starting an export.
	key := types.NamespacedName{Name: "exp-sick", Namespace: config.Namespace}
	got := &v1alpha1.NBDExport{}
	if err := apiClient.Get(context.Background(), key, got); err != nil {
		t.Fatal(err)
	}
	got.Status.URI = "nbd://127.0.0.1:10809/vol-sick"
	meta.SetStatusCondition(&got.Status.Conditions, metav1.Condition{
		Type: v1alpha1.NBDExportConditionAvailable, Status: metav1.ConditionTrue,
		Reason: "Ready", Message: "NBD Export is ready",
	})
	if err := apiClient.Status().Update(context.Background(), got); err != nil {
		t.Fatalf("status update: %v", err)
	}

	r := &node.NBDExportNodeReconciler{Client: apiClient, Scheme: config.Scheme,
		CheckExportHealth: func(_ context.Context, exportName string) error {
			return fmt.Errorf("nbd server lost export %s", exportName)
		}}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err == nil {
		t.Error("want the health error surfaced by reconcile")
	}

	if err := apiClient.Get(context.Background(), key, got); err != nil {
		t.Fatal(err)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.NBDExportConditionAvailable)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "DeviceError" {
		t.Fatalf("Available = %+v, want False/DeviceError", cond)
	}
	// docs/15 "From conditions to metrics": selector first, prose, then
	// the runbook - all in one message.  The export label value is the
	// CR name, matching what RecordExportDegraded pins.
	if want := fmt.Sprintf(`see metric kubusan_nbd_export_degraded{node=%q,export="exp-sick"}`,
		config.LocalNodeName); !strings.Contains(cond.Message, want) {
		t.Errorf("message %q must reference %q", cond.Message, want)
	}
	if want := `(runbook ` + conditions.RunbookBase + `#kubusannbdexportdegraded)`; !strings.Contains(cond.Message, want) {
		t.Errorf("message %q must name the runbook %q", cond.Message, want)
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
	// node-b is a healthy member of the cluster: it can still acknowledge
	// the drain, so the deletion must wait for it (the drain prune only
	// drops clients whose node is provably unhealthy).
	mustCreate(t, readyNode(nodeB, corev1.ConditionTrue))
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

// The same wait must not become forever waits.  An
// export deleted while its only client sits on a node that is NotReady can
// never receive that client's DisconnectClient, so the reconcile drops the
// dead client (loudly) instead of pinning the export - and with it the
// backing LV on this host - for a machine that is not coming back.
func TestNBDExportNodeDeletionPrunesDeadClients(t *testing.T) {
	fakeexec.New(t)

	export := &v1alpha1.NBDExport{
		ObjectMeta: metav1.ObjectMeta{
			Name: "exp-del-dead", Namespace: config.Namespace, Finalizers: []string{config.Finalizer},
		},
		Spec: v1alpha1.NBDExportSpec{
			Host: nodeA, Export: "vol-d", Path: "/dev/vg0/thin-vol-d", SizeBytes: mib,
			// Its own client node name: the shared envtest API keeps the
			// node objects of other tests around, and this one needs the
			// opposite Ready verdict.
			Clients: []string{"node-dead"},
		},
	}
	mustCreate(t, export)
	mustCreate(t, readyNode("node-dead", corev1.ConditionFalse))
	if err := apiClient.Delete(context.Background(), export); err != nil {
		t.Fatal(err)
	}

	r := &node.NBDExportNodeReconciler{Client: apiClient, Scheme: config.Scheme}
	// Stopping the export needs a real qemu-storage-daemon, which this
	// environment does not have: the error is expected and irrelevant, the
	// client list has already been pruned by the time it happens.
	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "exp-del-dead", Namespace: config.Namespace},
	}); err == nil {
		t.Log("reconcile unexpectedly succeeded (a QMP socket exists on this host?)")
	}

	got := &v1alpha1.NBDExport{}
	if err := apiClient.Get(context.Background(),
		types.NamespacedName{Name: "exp-del-dead", Namespace: config.Namespace}, got); err != nil {
		t.Fatal(err)
	}
	if len(got.Spec.Clients) != 0 {
		t.Errorf("clients = %v, want the client on the NotReady node pruned so the deletion can finish", got.Spec.Clients)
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
	// After the drain releases the export, the owner's attach flow
	// resumes in this same test and consults the real LV size, so the lvm
	// stub must answer with a number (the grown 200 MiB).
	fake.Add("lvm", 0, "209715200")
	fake.Add("dmsetup", 0, "")
	// reconcile #2 (after the drain ack) rebuilds this node's own attach,
	// which reality-checks the thin LV size via "lvm lvs ...".
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 0, Stdout: "209715200"},
	)

	mustCreate(t, newVolume("vol-exp", []string{nodeA, nodeB}))
	markVolumeAvailable(t, "vol-exp")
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
	// Issue #60: the teardown now starts with the drain handshake.  The
	// export keeps serving while node-b quiesces, so it is only stopped
	// (and recreated at the new size) once node-b releases it.
	e := getExport(t, nodeA+"-thin-vol-exp")
	if cond := meta.FindStatusCondition(e.Status.Conditions, v1alpha1.NBDExportConditionDraining); cond == nil ||
		cond.Reason != "ActivationHandoff" || e.Spec.Path == "" {
		t.Errorf("expected a requested drain with the export still serving, got cond %+v path %q", cond, e.Spec.Path)
	}
	// node-b acks by disconnecting; the next reconcile completes the
	// teardown: the stale export is gone or already recreated at the
	// expanded size.
	e.Spec.Clients = nil
	if err := apiClient.Update(context.Background(), e); err != nil {
		t.Fatalf("release export: %v", err)
	}
	if err := reconcileVolume(t, "vol-exp"); err != nil {
		t.Fatalf("reconcile after drain: %v", err)
	}
	got := &v1alpha1.NBDExport{}
	err := apiClient.Get(context.Background(),
		types.NamespacedName{Name: nodeA + "-thin-vol-exp", Namespace: config.Namespace}, got)
	if err == nil && got.Spec.SizeBytes != 200*mib {
		t.Errorf("recreated export size = %d, want %d", got.Spec.SizeBytes, 200*mib)
	} else if err != nil && !errors.IsNotFound(err) {
		t.Fatalf("get export after drain: %v", err)
	}
}

// The same pending teardown WITHOUT a size increase (here: degraded
// export) must not touch the volume status.
func TestVolumeNodeTeardownWithoutExpansionKeepsSize(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")
	fake.Add("dmsetup", 0, "")

	mustCreate(t, newVolume("vol-teardown", []string{nodeA, nodeB}))
	markVolumeAvailable(t, "vol-teardown")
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

// --- Issue #58: online resize convergence on the NBD client node --------

// createClientExport wires up an export served by nodeB (the LV-activating
// node) with the given size and URI, as the recreate during an online
// expansion leaves it: no clients attached yet.
func createClientExport(t *testing.T, name, volumeName string, sizeBytes int64, uri string) {
	t.Helper()
	export := &v1alpha1.NBDExport{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec: v1alpha1.NBDExportSpec{
			Host: nodeB, Export: volumeName,
			Path: "/dev/" + testVg + "/" + thinpoollvName(volumeName), SizeBytes: sizeBytes,
		},
	}
	mustCreate(t, export)
	export = getExport(t, name)
	export.Status.URI = uri
	meta.SetStatusCondition(&export.Status.Conditions, metav1.Condition{
		Type: v1alpha1.NBDExportConditionAvailable, Status: metav1.ConditionTrue, Reason: "Ready",
	})
	if err := apiClient.Status().Update(context.Background(), export); err != nil {
		t.Fatalf("set export %s status: %v", name, err)
	}
}

// createRwxClientVolume provisions the CR triangle for a volume whose LV
// activation lives on nodeB while this node (nodeA) consumes it through an
// NBD client, after an online expansion to 200 MiB.
func createRwxClientVolume(t *testing.T, name string) {
	t.Helper()
	mustCreate(t, newVolume(name, []string{nodeB, nodeA}))
	markVolumeAvailable(t, name)
	setVolumeStatus(t, name, func(v *v1alpha1.Volume) {
		v.Status.AttachedToNodes = []string{nodeB, nodeA}
		v.Status.NBDExport = nodeB + "-thin-" + name
		v.Status.SizeBytes = 200 * mib
	})
	setVolumeSpec(t, name, func(v *v1alpha1.Volume) { v.Spec.SizeBytes = 200 * mib })
	createProvisionedPool(t, name, true, nodeB)
	setPoolStatus(t, name, func(p *v1alpha1.ThinPoolLv) {
		p.Status.ThinLvs[0].SizeBytes = 200 * mib
	})
}

// Issue #58: the stale-export transition on the NBD client node leaves the
// dm stack SUSPENDED on the zero table.  The reconcile must NOT AUTO-REPAIR
// it away (a live block consumer pins the device and kubelet never re-binds
// a published block device): it must reconnect to the recreated, grown
// export and reload the dm tables IN PLACE, which is what delivers the new
// size to the holder of the bind-mounted device.
func TestVolumeNodeClientResizeReloadsInPlace(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddSequence("dmsetup",
		// reality-sync probe sees the designed transition state
		fakeexec.Result{ExitCode: 0, Stdout: "kubusan-lower-vol-rwx-client: 0 512 zero"},
		fakeexec.Result{ExitCode: 0, Stdout: "State: [SUSPENDED]"},
	) // remaining dmsetup (create idempotency, load, resume) succeeds
	fake.Add("lvm", 0, "")
	fake.Add("nbd-client", 0, "Connected /dev/nbd7")
	fake.Add("blockdev", 0, "209715200") // fresh connection at the exported size

	createRwxClientVolume(t, "vol-rwx-client")
	createClientExport(t, nodeB+"-thin-vol-rwx-client", "vol-rwx-client", 200*mib, "nbd://10.130.0.5/vol-rwx-client")

	if err := reconcileVolume(t, "vol-rwx-client"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	dm := joinCalls(fake, "dmsetup")
	if strings.Contains(dm, "remove") {
		t.Errorf("the transition device must be reloaded in place, never removed:\n%s", dm)
	}
	if !strings.Contains(dm, "load") || !strings.Contains(dm, "resume") {
		t.Errorf("expected an in-place table reload onto the NBD device:\n%s", dm)
	}
	if !strings.Contains(dm, "/dev/nbd7") {
		t.Errorf("the lower table must point at the reconnected NBD device:\n%s", dm)
	}
	if calls := fake.Calls("nbd-client"); len(calls) != 1 {
		t.Errorf("nbd-client calls = %d, want one fresh connect", len(calls))
	}
	if e := getExport(t, nodeB+"-thin-vol-rwx-client"); !slices.Contains(e.Spec.Clients, nodeA) {
		t.Errorf("export clients = %v, want %s registered", e.Spec.Clients, nodeA)
	}
}

// Issue #58 robustness: an nbd client device takes its size from the server
// at connect time.  If this node inherited (or re-created) a connection that
// predates the expansion, /dev/nbdN stays small while the recreated export
// already demands more: the reconcile must drop the stale connection and
// retry, instead of looping on "dmsetup resume -> EINVAL" forever.
func TestVolumeNodeClientReconnectsStaleSizeDevice(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "kubusan-lower-vol-rwx-stale: 0 102400 linear /dev/nbd7 0")
	fake.Add("lvm", 0, "")
	fake.Add("nbd-client", 0, "Connected /dev/nbd7")
	// The inherited device still reports the pre-expansion size.
	fake.Add("blockdev", 0, "104857600")
	fake.Add("cat", 0, "nbd://10.130.0.6/vol-rwx-stale") // /sys/block backend

	createRwxClientVolume(t, "vol-rwx-stale")
	createClientExport(t, nodeB+"-thin-vol-rwx-stale", "vol-rwx-stale", 200*mib, "nbd://10.130.0.6/vol-rwx-stale")

	if err := reconcileVolume(t, "vol-rwx-stale"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if dm := joinCalls(fake, "dmsetup"); strings.Contains(dm, "resume") {
		t.Errorf("no resume may load a table bigger than the stale NBD device:\n%s", dm)
	}
	if e := getExport(t, nodeB+"-thin-vol-rwx-stale"); slices.Contains(e.Spec.Clients, nodeA) {
		t.Errorf("the stale connection must be released for a fresh reconnect, clients = %v", e.Spec.Clients)
	}
	if calls := joinCalls(fake, "nbd-client"); !strings.Contains(calls, "--disconnect") {
		t.Errorf("expected an nbd-client disconnect:\n%s", calls)
	}
}
