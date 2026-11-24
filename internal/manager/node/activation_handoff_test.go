// SPDX-License-Identifier: Apache-2.0

// Unit tests for the issue #60 activation-handoff drain protocol: the
// handshake around moving ThinPoolLv.Spec.ActiveOnNode (and the matching
// NBD export teardown) so client nodes quiesce and release the export
// before its backing device is deactivated.  These run in package node so
// they can inject the event recorder; the API layer is the
// controller-runtime fake client, mirroring attach_reclaim_test.go.

package node

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubesan.io/kubesan/api/v1alpha1"
	"kubesan.io/kubesan/internal/common/config"
	"kubesan.io/kubesan/internal/manager/common/util"
	"kubesan.io/kubesan/internal/testutil/fakeexec"
)

const (
	hNodeA = "node-a" // config.LocalNodeName for these tests
	hNodeB = "node-b"
	hNodeC = "node-c"
	hNodeD = "node-d"
	hVg    = "vg0"
	hMib   = int64(1024 * 1024)
)

// pinLocalNode makes the tests independent of suite ordering.
func pinLocalNode(t *testing.T) {
	t.Helper()
	old := config.LocalNodeName
	config.LocalNodeName = hNodeA
	t.Cleanup(func() { config.LocalNodeName = old })
}

func handoffClient(objs ...client.Object) client.Client {
	return crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.Volume{}, &v1alpha1.ThinPoolLv{}, &v1alpha1.NBDExport{}).
		Build()
}

// joinHandoffCalls flattens the recorded argument lists of a fake command.
func joinHandoffCalls(fake *fakeexec.Fake, name string) string {
	var sb strings.Builder
	for _, args := range fake.Calls(name) {
		sb.WriteString(strings.Join(args, " "))
		sb.WriteString("\n")
	}
	return sb.String()
}

// newHandoffVolume builds the Volume CR of a provisioned 100 MiB block RWX
// thin volume, attached (spec) to attachTo, attached (status) to
// attachedStatus, and referencing the given NBD export in status.
func newHandoffVolume(name, exportName string, attachTo, attachedStatus []string) *v1alpha1.Volume {
	volume := &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec: v1alpha1.VolumeSpec{
			VgName:        hVg,
			Mode:          v1alpha1.VolumeModeThin,
			Type:          v1alpha1.VolumeType{Block: &v1alpha1.VolumeTypeBlock{}},
			Contents:      v1alpha1.VolumeContents{ContentsType: v1alpha1.VolumeContentsTypeEmpty},
			SizeBytes:     100 * hMib,
			AttachToNodes: attachTo,
		},
	}
	volume.Status.SizeBytes = 100 * hMib
	volume.Status.AttachedToNodes = attachedStatus
	volume.Status.NBDExport = exportName
	apimeta.SetStatusCondition(&volume.Status.Conditions, metav1.Condition{
		Type: v1alpha1.VolumeConditionAvailable, Status: metav1.ConditionTrue, Reason: "Test",
	})
	return volume
}

// newHandoffPool builds the ThinPoolLv of a volume whose thin LV is active
// on activationNode (both spec and status) unless active is false.
func newHandoffPool(name, activationNode string, active bool) *v1alpha1.ThinPoolLv {
	pool := &v1alpha1.ThinPoolLv{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec: v1alpha1.ThinPoolLvSpec{
			VgName:       hVg,
			SizeBytes:    hMib,
			ActiveOnNode: activationNode,
			ThinLvs: []v1alpha1.ThinLvSpec{{
				Name:      "thin-" + name,
				SizeBytes: 100 * hMib,
				Contents:  v1alpha1.ThinLvContents{ContentsType: v1alpha1.ThinLvContentsTypeEmpty},
				State:     v1alpha1.ThinLvSpecState{Name: v1alpha1.ThinLvSpecStateNameActive},
			}},
		},
	}
	lvStatus := v1alpha1.ThinLvStatus{
		Name:      "thin-" + name,
		SizeBytes: 100 * hMib,
		State:     v1alpha1.ThinLvStatusState{Name: v1alpha1.ThinLvStatusStateNameInactive},
	}
	if active {
		pool.Status.ActiveOnNode = activationNode
		lvStatus.State = v1alpha1.ThinLvStatusState{
			Name:   v1alpha1.ThinLvStatusStateNameActive,
			Active: &v1alpha1.ThinLvStatusStateActive{Path: "/dev/" + hVg + "/thin-" + name},
		}
		apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
			Type: v1alpha1.ThinPoolLvConditionActive, Status: metav1.ConditionTrue, Reason: "Test",
		})
	}
	pool.Status.ThinLvs = []v1alpha1.ThinLvStatus{lvStatus}
	apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ThinPoolLvConditionAvailable, Status: metav1.ConditionTrue, Reason: "Test",
	})
	return pool
}

// newHandoffExport builds an NBDExport served by host for the volume, with
// the given registered clients and a healthy serving status.
func newHandoffExport(name, volumeName, host string, clients []string) *v1alpha1.NBDExport {
	export := &v1alpha1.NBDExport{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec: v1alpha1.NBDExportSpec{
			Host:      host,
			Export:    volumeName,
			Path:      "/dev/" + hVg + "/thin-" + volumeName,
			SizeBytes: 100 * hMib,
			Clients:   clients,
		},
	}
	export.Status.URI = "nbd://10.0.0.9/" + volumeName
	apimeta.SetStatusCondition(&export.Status.Conditions, metav1.Condition{
		Type: v1alpha1.NBDExportConditionAvailable, Status: metav1.ConditionTrue, Reason: "Ready",
	})
	return export
}

func getHandoffExport(t *testing.T, c client.Client, name string) *v1alpha1.NBDExport {
	t.Helper()
	export := &v1alpha1.NBDExport{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: name, Namespace: config.Namespace}, export); err != nil {
		t.Fatalf("get NBDExport %s: %v", name, err)
	}
	return export
}

func getHandoffVolume(t *testing.T, c client.Client, name string) *v1alpha1.Volume {
	t.Helper()
	volume := &v1alpha1.Volume{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: name, Namespace: config.Namespace}, volume); err != nil {
		t.Fatalf("get Volume %s: %v", name, err)
	}
	return volume
}

func getHandoffPool(t *testing.T, c client.Client, name string) *v1alpha1.ThinPoolLv {
	t.Helper()
	pool := &v1alpha1.ThinPoolLv{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: name, Namespace: config.Namespace}, pool); err != nil {
		t.Fatalf("get ThinPoolLv %s: %v", name, err)
	}
	return pool
}

func drainEvents(rec *record.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func expectEvent(t *testing.T, rec *record.FakeRecorder, want string) {
	t.Helper()
	events := drainEvents(rec)
	for _, e := range events {
		if strings.Contains(e, want) {
			return
		}
	}
	t.Errorf("event %q missing, got %v", want, events)
}

func expectNoEvent(t *testing.T, rec *record.FakeRecorder, unwanted string) {
	t.Helper()
	for _, e := range drainEvents(rec) {
		if strings.Contains(e, unwanted) {
			t.Errorf("unexpected event %q", unwanted)
		}
	}
}

func reconcileVolumeNode(t *testing.T, c client.Client, rec record.EventRecorder, name string) error {
	t.Helper()
	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme, recorder: rec}
	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: name, Namespace: config.Namespace},
	})
	return err
}

func reconcilePoolNode(t *testing.T, c client.Client, rec record.EventRecorder, name string) error {
	t.Helper()
	r := &ThinPoolLvNodeReconciler{Client: c, Scheme: config.Scheme, recorder: rec}
	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: name, Namespace: config.Namespace},
	})
	return err
}

// fabricateDrainAge back-dates the Draining condition so deadline behavior is
// testable without sleeping.
func fabricateDrainAge(t *testing.T, c client.Client, exportName string, age time.Duration) {
	t.Helper()
	export := getHandoffExport(t, c, exportName)
	cond := apimeta.FindStatusCondition(export.Status.Conditions, v1alpha1.NBDExportConditionDraining)
	if cond == nil {
		t.Fatalf("export %s has no Draining condition to age", exportName)
	}
	cond.LastTransitionTime = metav1.NewTime(time.Now().Add(-age))
	if err := c.Status().Update(context.Background(), export); err != nil {
		t.Fatalf("age Draining condition on %s: %v", exportName, err)
	}
}

// TestHandoffOwnerDrainHoldsThenReleases pins the core of issue #60 on the
// activation-owning node: when the last consumer leaves while another node
// is still attached through the NBD export, the export must keep serving
// (spec.path intact, thin LV not deactivated, claim not moved) until the
// remaining client has released it; only then may the teardown and the
// activation handover proceed.
func TestHandoffOwnerDrainHoldsThenReleases(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "")
	fake.Add("lvm", 0, "")

	rec := record.NewFakeRecorder(32)
	exportName := hNodeA + "-thin-vol60-owner"
	c := handoffClient(
		// node-a lost its last consumer: it is gone from the attach
		// list, while node-b still consumes the volume through the
		// export served here.
		newHandoffVolume("vol60-owner", exportName, []string{hNodeB}, []string{hNodeA, hNodeB}),
		newHandoffPool("vol60-owner", hNodeA, true),
		newHandoffExport(exportName, "vol60-owner", hNodeA, []string{hNodeB}),
	)

	// Pass 1: the drain is requested, but the export must NOT be stopped
	// and the activation must NOT move while node-b is still registered.
	if err := reconcileVolumeNode(t, c, rec, "vol60-owner"); err != nil {
		t.Fatalf("reconcile pass 1: %v", err)
	}
	got := getHandoffExport(t, c, exportName)
	if got.Spec.Path == "" {
		t.Error("export.Spec.Path was cleared while clients were still registered: the serving export must survive the drain request")
	}
	if !apimeta.IsStatusConditionTrue(got.Status.Conditions, v1alpha1.NBDExportConditionDraining) {
		t.Error("Draining condition not requested on the export")
	}
	if cond := apimeta.FindStatusCondition(got.Status.Conditions, v1alpha1.NBDExportConditionDraining); cond.Reason != "ActivationHandoff" {
		t.Errorf("Draining reason = %q, want ActivationHandoff", cond.Reason)
	}
	expectEvent(t, rec, "ActivationDrainStarted")
	if pool := getHandoffPool(t, c, "vol60-owner"); pool.Spec.ActiveOnNode != hNodeA {
		t.Errorf("claim moved to %q during the drain, want %q", pool.Spec.ActiveOnNode, hNodeA)
	}
	if v := getHandoffVolume(t, c, "vol60-owner"); !slices.Contains(v.Status.AttachedToNodes, hNodeA) {
		t.Error("status.AttachedToNodes must still contain this node until the drain completes (blocks NodeUnstage)")
	}
	if calls := joinHandoffCalls(fake, "dmsetup"); calls != "" {
		t.Errorf("no host device operations may happen while holding the drain, got:\n%s", calls)
	}

	// Pass 2: the client on node-b quiesced and disconnected (ack).
	got = getHandoffExport(t, c, exportName)
	got.Spec.Clients = nil
	if err := c.Update(context.Background(), got); err != nil {
		t.Fatal(err)
	}
	if err := reconcileVolumeNode(t, c, rec, "vol60-owner"); err != nil {
		t.Fatalf("reconcile pass 2: %v", err)
	}
	expectEvent(t, rec, "ActivationDrainComplete")
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: exportName, Namespace: config.Namespace}, &v1alpha1.NBDExport{}); !apierrors.IsNotFound(err) {
		t.Errorf("drained export should be deleted, got err %v", err)
	}
	if pool := getHandoffPool(t, c, "vol60-owner"); pool.Spec.ActiveOnNode != hNodeB {
		t.Errorf("claim = %q after the drain, want migration to %q", pool.Spec.ActiveOnNode, hNodeB)
	}
	v := getHandoffVolume(t, c, "vol60-owner")
	if v.Status.NBDExport != "" {
		t.Errorf("status.NBDExport = %q, want cleared", v.Status.NBDExport)
	}
	if !slices.Contains(v.Status.AttachedToNodes, hNodeB) || slices.Contains(v.Status.AttachedToNodes, hNodeA) {
		t.Errorf("status.AttachedToNodes = %v, want only %s", v.Status.AttachedToNodes, hNodeB)
	}
	// And no second complete event (once-only latch).
	expectNoEvent(t, rec, "ActivationDrainComplete")
}

// TestHandoffGateBlocksClaimPastForeignClients pins the claim side of the
// handshake: reconcileThinAttaching (and detaching) must not move
// Spec.ActiveOnNode away from the node serving the export while that export
// still has registered clients.
func TestHandoffGateBlocksClaimPastForeignClients(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "")
	fake.Add("lvm", 0, "")

	rec := record.NewFakeRecorder(32)
	exportName := hNodeC + "-thin-vol60-gate"
	c := handoffClient(
		// node-c left the attach list; this node (node-a) is the next
		// activation owner, node-d is still a connected client.
		newHandoffVolume("vol60-gate", exportName, []string{hNodeA}, []string{hNodeA, hNodeC, hNodeD}),
		newHandoffPool("vol60-gate", hNodeC, true),
		newHandoffExport(exportName, "vol60-gate", hNodeC, []string{hNodeA, hNodeD}),
	)

	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme, recorder: rec}
	volume := getHandoffVolume(t, c, "vol60-gate")

	// While node-d is registered, claiming activation for node-a must
	// hold with a deadline-armed WatchPending and request the drain.
	err := r.ensureActivationHandoff(context.Background(), volume, []string{hNodeA})
	wp, pending := err.(*util.WatchPending)
	if !pending {
		t.Fatalf("gate err = %v, want WatchPending while a client remains", err)
	}
	if wp.RequeueAfter <= 0 || wp.RequeueAfter > ActivationHandoffTimeout {
		t.Errorf("gate WatchPending RequeueAfter = %v, want (0, %v]", wp.RequeueAfter, ActivationHandoffTimeout)
	}
	got := getHandoffExport(t, c, exportName)
	if !apimeta.IsStatusConditionTrue(got.Status.Conditions, v1alpha1.NBDExportConditionDraining) {
		t.Error("gate did not request the drain on the serving export")
	}
	expectEvent(t, rec, "ActivationDrainStarted")

	// Once every client is released, the gate opens (exactly once).
	got.Spec.Clients = nil
	if err := c.Update(context.Background(), got); err != nil {
		t.Fatal(err)
	}
	if err := r.ensureActivationHandoff(context.Background(), volume, []string{hNodeA}); err != nil {
		t.Fatalf("gate after drain: %v", err)
	}
	expectEvent(t, rec, "ActivationDrainComplete")

	// A timed-out drain must not block the handoff forever: proceed with
	// a loud Warning event, once.
	exportName2 := hNodeC + "-thin-vol60-gate2"
	c2 := handoffClient(
		newHandoffVolume("vol60-gate2", exportName2, []string{hNodeA}, []string{hNodeA}),
		newHandoffPool("vol60-gate2", hNodeC, true),
		newHandoffExport(exportName2, "vol60-gate2", hNodeC, []string{hNodeD}),
	)
	r2 := &VolumeNodeReconciler{Client: c2, Scheme: config.Scheme, recorder: rec}
	volume2 := getHandoffVolume(t, c2, "vol60-gate2")
	if err := r2.ensureActivationHandoff(context.Background(), volume2, []string{hNodeA}); err == nil {
		t.Fatal("fresh drain must hold, want WatchPending")
	}
	fabricateDrainAge(t, c2, exportName2, ActivationHandoffTimeout+time.Minute)
	if err := r2.ensureActivationHandoff(context.Background(), volume2, []string{hNodeA}); err != nil {
		t.Fatalf("gate after timeout: %v", err)
	}
	expectEvent(t, rec, "Warning ActivationHandoffTimeout")
	if cond := apimeta.FindStatusCondition(
		getHandoffExport(t, c2, exportName2).Status.Conditions,
		v1alpha1.NBDExportConditionDraining); cond.Reason != "ActivationHandoffTimedOut" {
		t.Errorf("Draining reason = %q, want ActivationHandoffTimedOut", cond.Reason)
	}
	// No repeat of the timeout event on further calls.
	if err := r2.ensureActivationHandoff(context.Background(), volume2, []string{hNodeA}); err != nil {
		t.Fatalf("gate after timeout pass 2: %v", err)
	}
	expectNoEvent(t, rec, "ActivationHandoffTimeout")

	// A claim moving with no export at all needs no handshake.
	volNoExport := getHandoffVolume(t, c2, "vol60-gate2")
	volNoExport.Status.NBDExport = ""
	if err := r2.ensureActivationHandoff(context.Background(), volNoExport, []string{hNodeA}); err != nil {
		t.Errorf("no-export handoff: %v", err)
	}

	if calls := joinHandoffCalls(fake, "lvm"); calls != "" {
		t.Errorf("the gate must not touch LVM, got:\n%s", calls)
	}
}

// TestHandoffOwnerTeardownProceedsAfterTimeout pins the deadline fallback on
// the export-hosting node: a client that never acks must not wedge the
// teardown forever; it proceeds (spec.path cleared) with a Warning event,
// matching the pre-#60 behavior.
func TestHandoffOwnerTeardownProceedsAfterTimeout(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "")
	fake.Add("lvm", 0, "")

	rec := record.NewFakeRecorder(32)
	exportName := hNodeA + "-thin-vol60-deaf"
	c := handoffClient(
		newHandoffVolume("vol60-deaf", exportName, []string{hNodeB}, []string{hNodeA, hNodeB}),
		newHandoffPool("vol60-deaf", hNodeA, true),
		newHandoffExport(exportName, "vol60-deaf", hNodeA, []string{hNodeD}),
	)

	// Pass 1: drain requested, export still serving.
	if err := reconcileVolumeNode(t, c, rec, "vol60-deaf"); err != nil {
		t.Fatalf("reconcile pass 1: %v", err)
	}
	expectEvent(t, rec, "ActivationDrainStarted")
	if got := getHandoffExport(t, c, exportName); got.Spec.Path == "" {
		t.Error("export stopped before the drain deadline")
	}

	// Pass 2 (deadline passed): the teardown proceeds despite the deaf
	// client, loudly, and the export is kept for its final release.
	fabricateDrainAge(t, c, exportName, ActivationHandoffTimeout+time.Minute)
	if err := reconcileVolumeNode(t, c, rec, "vol60-deaf"); err != nil {
		t.Fatalf("reconcile pass 2: %v", err)
	}
	expectEvent(t, rec, "Warning ActivationHandoffTimeout")
	if got := getHandoffExport(t, c, exportName); got.Spec.Path != "" {
		t.Error("export.Spec.Path must be cleared once the drain deadline passed")
	}
	// The activation stays until the export is released (the volume's
	// unstage waits on it, as before #60).
	if pool := getHandoffPool(t, c, "vol60-deaf"); pool.Spec.ActiveOnNode != hNodeA {
		t.Errorf("claim = %q, want %q while the export still exists", pool.Spec.ActiveOnNode, hNodeA)
	}
}

// TestHandoffPoolDeactivationGuard pins the last-line invariant at the
// actual lvchange -an site: the thin pool node controller will not
// deactivate the pool on this node while an export it hosts still has
// registered clients -- and it requests the drain to break stalemates.
func TestHandoffPoolDeactivationGuard(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "") // "not active" responses
	fake.Add("lvm", 0, "")

	rec := record.NewFakeRecorder(32)
	exportName := hNodeA + "-thin-vol60-pool"
	pool := newHandoffPool("vol60-pool", hNodeA, true)
	pool.Spec.ActiveOnNode = "" // migration decided elsewhere
	pool.Spec.ThinLvs[0].State.Name = v1alpha1.ThinLvSpecStateNameInactive
	c := handoffClient(
		newHandoffVolume("vol60-pool", exportName, nil, []string{hNodeB}),
		pool,
		newHandoffExport(exportName, "vol60-pool", hNodeA, []string{hNodeD}),
	)

	// Pass 1: client registered -> hold the deactivation, request drain.
	if err := reconcilePoolNode(t, c, rec, "vol60-pool"); err != nil {
		t.Fatalf("reconcile pass 1: %v", err)
	}
	if calls := joinHandoffCalls(fake, "lvm"); calls != "" {
		t.Errorf("pool deactivation must wait for the export drain, got:\n%s", calls)
	}
	got := getHandoffExport(t, c, exportName)
	if !apimeta.IsStatusConditionTrue(got.Status.Conditions, v1alpha1.NBDExportConditionDraining) {
		t.Error("pool guard did not request the drain")
	}
	expectEvent(t, rec, "ActivationDrainStarted")
	if pool = getHandoffPool(t, c, "vol60-pool"); pool.Status.ActiveOnNode != hNodeA {
		t.Error("pool status must stay active on this node during the hold")
	}

	// Pass 2: client released -> deactivate normally.
	got.Spec.Clients = nil
	if err := c.Update(context.Background(), got); err != nil {
		t.Fatal(err)
	}
	if err := reconcilePoolNode(t, c, rec, "vol60-pool"); err != nil {
		t.Fatalf("reconcile pass 2: %v", err)
	}
	if calls := joinHandoffCalls(fake, "lvm"); !strings.Contains(calls, "--activate n "+hVg+"/thin-vol60-pool") {
		t.Errorf("thin LV deactivation missing after the drain:\n%s", calls)
	}
	if pool = getHandoffPool(t, c, "vol60-pool"); pool.Status.ActiveOnNode != "" {
		t.Errorf("pool Status.ActiveOnNode = %q, want cleared after deactivation", pool.Status.ActiveOnNode)
	}
}

// TestHandoffDrainCancelledWhenStopUnnecessary pins protocol step 5: an
// export that no longer needs to stop retracts its drain request so clients
// may (re)connect.
func TestHandoffDrainCancelledWhenStopUnnecessary(t *testing.T) {
	pinLocalNode(t)
	fakeexec.New(t)

	rec := record.NewFakeRecorder(32)
	exportName := hNodeA + "-thin-vol60-cancel"
	// The activation node is still interested (the export keeps serving):
	// ShouldStopExport is false, so the stale drain must be retracted.
	volume := newHandoffVolume("vol60-cancel", exportName, []string{hNodeA, hNodeB}, []string{hNodeA, hNodeB})
	pool := newHandoffPool("vol60-cancel", hNodeA, true)
	export := newHandoffExport(exportName, "vol60-cancel", hNodeA, []string{hNodeB})
	apimeta.SetStatusCondition(&export.Status.Conditions, metav1.Condition{
		Type: v1alpha1.NBDExportConditionDraining, Status: metav1.ConditionTrue, Reason: "ActivationHandoff",
	})
	c := handoffClient(volume, pool, export)

	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme, recorder: rec}
	if err := r.reconcileThinNBDCleanup(context.Background(),
		getHandoffVolume(t, c, "vol60-cancel"),
		getHandoffPool(t, c, "vol60-cancel"), 100*hMib); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	got := getHandoffExport(t, c, exportName)
	if apimeta.IsStatusConditionTrue(got.Status.Conditions, v1alpha1.NBDExportConditionDraining) {
		t.Error("Draining condition must be retracted when the export no longer needs to stop")
	}
	if got.Spec.Path == "" {
		t.Error("a cancelled export must keep serving")
	}
}
