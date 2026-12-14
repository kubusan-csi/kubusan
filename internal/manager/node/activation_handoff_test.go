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
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/common/nbd"
	"kubusan.io/kubusan/internal/manager/common/util"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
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
		sb.WriteString(strings.Join(stripLockdConfig(args), " "))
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
			VgName: hVg,
			Mode:   v1alpha1.VolumeModeThin,
			Type:   v1alpha1.VolumeType{Block: &v1alpha1.VolumeTypeBlock{}},
			Contents: v1alpha1.VolumeContents{
				ContentsType: v1alpha1.VolumeContentsTypeEmpty,
			},
			// The block RWX this builder documents.  It is not decoration:
			// an undeclared mode reads as read-only (VolumeSpec.ReadOnly()
			// fails closed) and would make the node controller re-apply
			// BLKROSET after every resume (issue #300).
			AccessModes:   []v1alpha1.VolumeAccessMode{v1alpha1.VolumeAccessModeMultiNodeMultiWriter},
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
// on activationNode (both spec and status).
func newHandoffPool(name, activationNode string) *v1alpha1.ThinPoolLv {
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
	pool.Status.ActiveOnNode = activationNode
	lvStatus.State = v1alpha1.ThinLvStatusState{
		Name: v1alpha1.ThinLvStatusStateNameActive,
	}
	apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ThinPoolLvConditionActive, Status: metav1.ConditionTrue, Reason: "Test",
	})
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

// expectEvents drains the recorder once and checks every wanted substring
// against the same batch (the recorder is a queue: draining it twice would
// lose the events the first call already consumed).
func expectEvents(t *testing.T, rec *record.FakeRecorder, wants ...string) {
	t.Helper()
	events := drainEvents(rec)
	for _, want := range wants {
		found := false
		for _, e := range events {
			if strings.Contains(e, want) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("event %q missing, got %v", want, events)
		}
	}
}

// handoffNode builds a cluster Node object with the given Ready condition
// ("" leaves the node with no conditions at all).
func handoffNode(name string, ready corev1.ConditionStatus) *corev1.Node {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if ready != "" {
		node.Status.Conditions = []corev1.NodeCondition{
			{Type: corev1.NodeReady, Status: ready, Reason: "kubelet heartbeat", Message: "test"},
		}
	}
	return node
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
func fabricateDrainAge(t *testing.T, c client.Client, exportName string) {
	age := ActivationHandoffTimeout + time.Minute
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
		newHandoffPool("vol60-owner", hNodeA),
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

// TestHandoffClientResumesAfterReconnect pins the client side of the issue
// #60 handshake (live-failure signature): after a draining export forced
// this node to quiesce (disconnect, suspended dm stack), the attach flow
// must RESUME the stack onto the replacement export's freshly connected
// device as soon as that path exists.  The attach path itself is deliberately
// NOT gated on the handoff (that gating livelocked the migration and left
// just-drained stacks suspended forever); the invariant is enforced on the
// export host and in the pool controller instead.
func TestHandoffClientResumesAfterReconnect(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "")
	fake.Add("lvm", 0, "")
	fake.Add("nbd-client", 0, "Connected /dev/nbd7")
	fake.Add("blockdev", 0, "104857600") // matches the exported size

	rec := record.NewFakeRecorder(32)
	exportName := hNodeC + "-thin-vol60-resume"
	c := handoffClient(
		// node-c is migrating activation away: node-b is the next owner,
		// this node (node-a) remains a pure NBD client.
		newHandoffVolume("vol60-resume", exportName, []string{hNodeB, hNodeA}, []string{hNodeA, hNodeC}),
		newHandoffPool("vol60-resume", hNodeC),
		newHandoffExport(exportName, "vol60-resume", hNodeC, []string{hNodeA}),
	)

	// Establish a live client path the way ConnectClient does in production
	// (the fake nbd-client maps the export URI onto /dev/nbd7), then let the
	// old owner request the drain (its own reconcile does that on the export
	// host; simulated here on the shared CR).
	export := getHandoffExport(t, c, exportName)
	if _, err := nbd.ConnectClient(context.Background(), c, export); err != nil {
		t.Fatalf("pre-connect: %v", err)
	}
	export = getHandoffExport(t, c, exportName)
	apimeta.SetStatusCondition(&export.Status.Conditions, metav1.Condition{
		Type:   v1alpha1.NBDExportConditionDraining,
		Status: metav1.ConditionTrue,
		Reason: "ActivationHandoff",
	})
	if err := c.Status().Update(context.Background(), export); err != nil {
		t.Fatal(err)
	}
	// The disconnect path reads the sysfs backend of the connection first.
	fake.Add("cat", 0, export.Status.URI)

	// Pass 1: quiesce. The client must release the nbd device and leave
	// spec.clients (its drain ack), and must not connect again while the
	// export is draining.
	if err := reconcileVolumeNode(t, c, rec, "vol60-resume"); err != nil {
		t.Fatalf("reconcile pass 1: %v", err)
	}
	if calls := joinHandoffCalls(fake, "nbd-client"); !strings.Contains(calls, "--disconnect") {
		t.Errorf("client did not disconnect from the draining export:\n%s", calls)
	}
	if got := getHandoffExport(t, c, exportName); slices.Contains(got.Spec.Clients, hNodeA) {
		t.Error("client must remove itself from spec.clients to ack the drain")
	}

	// The old owner (node-b) completes the handover and re-exports; from the
	// client's point of view all that matters is the Volume CR now referencing
	// a new healthy export.
	replacement := newHandoffExport(hNodeB+"-thin-vol60-resume", "vol60-resume", hNodeB, nil)
	replacement.Status.URI = "nbd://10.0.0.8/vol60-resume"
	if err := c.Create(context.Background(), replacement); err != nil {
		t.Fatal(err)
	}
	v := getHandoffVolume(t, c, "vol60-resume")
	v.Status.NBDExport = replacement.Name
	if err := c.Status().Update(context.Background(), v); err != nil {
		t.Fatal(err)
	}

	// Pass 2: the stack must come back to life -- a fresh connection to the
	// replacement export AND a dmsetup resume routing the lower table onto
	// the reconnected nbd device.  A client parked while its stack stays
	// suspended is exactly the bug this test pins.
	if err := reconcileVolumeNode(t, c, rec, "vol60-resume"); err != nil {
		t.Fatalf("reconcile pass 2: %v", err)
	}
	if calls := joinHandoffCalls(fake, "nbd-client"); !strings.Contains(calls, "10.0.0.8") {
		t.Errorf("client did not connect to the replacement export:\n%s", calls)
	}
	dm := joinHandoffCalls(fake, "dmsetup")
	if !strings.Contains(dm, "resume") {
		t.Errorf("the quiesced dm stack was never resumed after reconnect:\n%s", dm)
	}
	if !strings.Contains(dm, "kubusan-lower-vol60-resume") || !strings.Contains(dm, "/dev/nbd7") {
		t.Errorf("the lower dm table must route onto the reconnected NBD device:\n%s", dm)
	}
	if got := getHandoffExport(t, c, replacement.Name); !slices.Contains(got.Spec.Clients, hNodeA) {
		t.Errorf("reconnected client not registered on the replacement export: %v", got.Spec.Clients)
	}
}

// TestHandoffFinalTeardownNotGatedByDrain pins the other half of the fix:
// the drain handshake only protects a REMOTE live I/O path.  When this
// export host is the last node holding the volume (final unstage, volume
// going away), there is nothing left to protect and the teardown must run
// synchronously -- even when stale spec.clients entries from long-gone
// nodes remain (their DisconnectClient will never arrive).  Gating that
// teardown on the drain is what wedged NodeUnstageVolume ("volume is still
// staged") in the issue #60 live failure.  The same teardown while a peer
// is still attached is a migration and must keep gating.
func TestHandoffFinalTeardownNotGatedByDrain(t *testing.T) {
	pinLocalNode(t)
	fakeexec.New(t)

	rec := record.NewFakeRecorder(32)

	// Final teardown: node-b left the attach list long ago, but its entry
	// lingered in spec.clients.
	exportName := hNodeA + "-thin-vol60-final"
	c := handoffClient(
		newHandoffVolume("vol60-final", exportName, nil, []string{hNodeA}),
		newHandoffPool("vol60-final", hNodeA),
		newHandoffExport(exportName, "vol60-final", hNodeA, []string{hNodeB}),
	)
	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme, recorder: rec}
	if err := r.reconcileThinNBDCleanup(context.Background(),
		getHandoffVolume(t, c, "vol60-final"),
		getHandoffPool(t, c, "vol60-final"), 100*hMib); err != nil {
		t.Fatalf("final teardown must not wait on a drain handshake, got: %v", err)
	}
	expectNoEvent(t, rec, "ActivationDrainStarted")
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: exportName, Namespace: config.Namespace}, &v1alpha1.NBDExport{}); !apierrors.IsNotFound(err) {
		t.Errorf("final teardown must delete the export synchronously, got err %v", err)
	}
	if v := getHandoffVolume(t, c, "vol60-final"); v.Status.NBDExport != "" {
		t.Errorf("status.NBDExport = %q, want cleared", v.Status.NBDExport)
	}

	// Contrast: the same export with a still-interested remote node IS a
	// migration -- there the drain handshake must keep holding the export.
	exportName2 := hNodeA + "-thin-vol60-migrate"
	c2 := handoffClient(
		newHandoffVolume("vol60-migrate", exportName2, []string{hNodeB}, []string{hNodeA, hNodeB}),
		newHandoffPool("vol60-migrate", hNodeA),
		newHandoffExport(exportName2, "vol60-migrate", hNodeA, []string{hNodeB}),
	)
	r2 := &VolumeNodeReconciler{Client: c2, Scheme: config.Scheme, recorder: rec}
	err := r2.reconcileThinNBDCleanup(context.Background(),
		getHandoffVolume(t, c2, "vol60-migrate"),
		getHandoffPool(t, c2, "vol60-migrate"), 100*hMib)
	wp, pending := err.(*util.WatchPending)
	if !pending {
		t.Fatalf("migration teardown must hold on the drain, got: %v", err)
	}
	if wp.RequeueAfter <= 0 || wp.RequeueAfter > ActivationHandoffTimeout {
		t.Errorf("drain WatchPending RequeueAfter = %v, want (0, %v]", wp.RequeueAfter, ActivationHandoffTimeout)
	}
	expectEvent(t, rec, "ActivationDrainStarted")
	if got := getHandoffExport(t, c2, exportName2); got.Spec.Path == "" {
		t.Error("the export must keep serving while the drain is in flight")
	}
}

// TestHandoffOwnerTeardownProceedsAfterTimeout pins the deadline fallback on
// the export-hosting node: a client that never acks must not wedge the
// teardown forever; it proceeds (spec.path cleared) with a Warning event,
// matching the pre-#60 behavior.
// TestHandoffOwnerTeardownProceedsAfterTimeout pins the deadline fallback of
// issue #60 together with the bounded drain: past the deadline the
// teardown proceeds despite the deaf client, loudly, and because that
// client's node is gone from the cluster it is pruned from spec.clients --
// otherwise the export (and the activation migration, and any expansion
// riding on it) would wait forever for a DisconnectClient that can never
// arrive.
func TestHandoffOwnerTeardownProceedsAfterTimeout(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "")
	fake.Add("lvm", 0, "")

	rec := record.NewFakeRecorder(32)
	exportName := hNodeA + "-thin-vol60-deaf"
	c := handoffClient(
		newHandoffVolume("vol60-deaf", exportName, []string{hNodeB}, []string{hNodeA, hNodeB}),
		newHandoffPool("vol60-deaf", hNodeA),
		newHandoffExport(exportName, "vol60-deaf", hNodeA, []string{hNodeD}),
		// NOTE: no Node object for hNodeD: decommissioned, or it never
		// rejoined.  That is the strictest "dead" case there is.
	)

	// Pass 1: drain requested, export still serving.
	if err := reconcileVolumeNode(t, c, rec, "vol60-deaf"); err != nil {
		t.Fatalf("reconcile pass 1: %v", err)
	}
	expectEvent(t, rec, "ActivationDrainStarted")
	expectNoEvent(t, rec, "ActivationDrainPrunedClients")
	if got := getHandoffExport(t, c, exportName); got.Spec.Path == "" {
		t.Error("export stopped before the drain deadline")
	}
	if got := getHandoffExport(t, c, exportName); !slices.Contains(got.Spec.Clients, hNodeD) {
		t.Errorf("clients = %v before the deadline, want %s still registered (no early prune)", got.Spec.Clients, hNodeD)
	}

	// Pass 2 (deadline passed): the teardown proceeds despite the deaf
	// client, loudly, and the client whose node is gone is pruned so the
	// export can actually be released.
	fabricateDrainAge(t, c, exportName)
	if err := reconcileVolumeNode(t, c, rec, "vol60-deaf"); err != nil {
		t.Fatalf("reconcile pass 2: %v", err)
	}
	expectEvents(t, rec, "Warning ActivationHandoffTimeout", "Warning ActivationDrainPrunedClients")
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: exportName, Namespace: config.Namespace}, &v1alpha1.NBDExport{}); !apierrors.IsNotFound(err) {
		t.Errorf("export with a dead client should be released after the deadline, got err %v", err)
	}
	if v := getHandoffVolume(t, c, "vol60-deaf"); v.Status.NBDExport != "" {
		t.Errorf("status.NBDExport = %q, want cleared after the export was released", v.Status.NBDExport)
	}
	// With the export gone there is nothing left to protect, so the claim
	// migrates to the surviving node (issue #60 step 3).
	if pool := getHandoffPool(t, c, "vol60-deaf"); pool.Spec.ActiveOnNode != hNodeB {
		t.Errorf("claim = %q after the export was released, want %q", pool.Spec.ActiveOnNode, hNodeB)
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
	pool := newHandoffPool("vol60-pool", hNodeA)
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

// TestHandoffPoolDeactivationPreservesForeignClaim pins the live-run fix:
// when the export host's last consumer leaves, the old owner's (late)
// deactivation must still run locally, but it may no longer stamp
// Status.ActiveOnNode="" once the NEW owner has already claimed the status
// -- that blind clear transiently erased the migrated activation (status
// watchers, and the new owner's volume controller behind "waiting for
// thinlv activation", saw the handoff regress).
func TestHandoffPoolDeactivationPreservesForeignClaim(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	// non-empty dmsetup info output => this (old owner) node still has the
	// pool LV active while the claim is already owned elsewhere.
	fake.Add("dmsetup", 0, "lvs output")
	fake.Add("lvm", 0, "")

	rec := record.NewFakeRecorder(32)
	// spec AND status already migrated to node-b; node-a still active.
	pool := newHandoffPool("vol60-clobber", hNodeB)
	c := handoffClient(
		newHandoffVolume("vol60-clobber", "", []string{hNodeB}, []string{hNodeB}),
		pool,
	)

	if err := reconcilePoolNode(t, c, rec, "vol60-clobber"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if calls := joinHandoffCalls(fake, "lvm"); !strings.Contains(calls, "--activate n "+hVg+"/thin-vol60-clobber") {
		t.Errorf("local deactivation must still run, got:\n%s", calls)
	}
	got := getHandoffPool(t, c, "vol60-clobber")
	if got.Status.ActiveOnNode != hNodeB {
		t.Errorf("Status.ActiveOnNode = %q, want the new owner's claim %q left intact", got.Status.ActiveOnNode, hNodeB)
	}
	if !apimeta.IsStatusConditionTrue(got.Status.Conditions, v1alpha1.ThinPoolLvConditionActive) {
		t.Error("the Active condition belongs to the new owner and must not be flipped False by the old owner")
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
	pool := newHandoffPool("vol60-cancel", hNodeA)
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

// fightPoolClient builds the handoff fake client wrapped so that every
// ThinPoolLv *status* update made through it first lets a counterMove
// writer commit against the bare client (simulating the other node's
// reconciler landing its write in the window between this reconcile's
// read and its commit), and optionally fails the very first update with a
// Conflict.  It returns the wrapped client plus a pointer counting the
// update attempts that reached the API.
func fightPoolClient(
	t *testing.T,
	counterMove func(base client.Client),
	conflictFirst bool,
	objs ...client.Object,
) (client.WithWatch, *int) {
	t.Helper()
	base := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.Volume{}, &v1alpha1.ThinPoolLv{}, &v1alpha1.NBDExport{}).
		Build()
	attempts := new(int)
	wrapped := interceptor.NewClient(base, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, cl client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			pool, ok := obj.(*v1alpha1.ThinPoolLv)
			if !ok || subResource != "status" {
				return cl.SubResource(subResource).Update(ctx, obj, opts...)
			}
			if *attempts == 0 && counterMove != nil {
				counterMove(base)
			}
			*attempts++
			if conflictFirst && *attempts == 1 {
				return apierrors.NewConflict(
					schema.GroupResource{Group: "kubusan.io", Resource: "thinpoollvs"},
					pool.Name, errors.New("simulated conflict"))
			}
			return cl.SubResource(subResource).Update(ctx, obj, opts...)
		},
	})
	return wrapped, attempts
}

func fightPoolKey(name string) types.NamespacedName {
	return types.NamespacedName{Name: name, Namespace: config.Namespace}
}

// TestHandoffClaimFightDeactivationYieldsToStampedNewOwner replays the
// acc3-rwx2 livelock seed: the old owner (this node) walks into its
// deactivation branch while the object it read still carries its own
// claim, and the new owner stamps itself into the API exactly in the
// write window that the slow local LVM teardown opens.  The old owner's
// local teardown must still run, but its status write must lose to the
// stamp -- committing the stale view is what made both nodes re-stamp
// each other in the field.
func TestHandoffClaimFightDeactivationYieldsToStampedNewOwner(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	// non-empty dmsetup info output => pool LV still active on this node.
	fake.Add("dmsetup", 0, "pool still locally active")
	fake.Add("lvm", 0, "")

	rec := record.NewFakeRecorder(32)
	pool := newHandoffPool("vol60-fight", hNodeA) // status: old owner is us
	pool.Spec.ActiveOnNode = hNodeB               // the election moved on
	volume := newHandoffVolume("vol60-fight", "", []string{hNodeB}, []string{hNodeB})

	fought := false
	counterMove := func(base client.Client) {
		fresh := &v1alpha1.ThinPoolLv{}
		if err := base.Get(context.Background(), fightPoolKey("vol60-fight"), fresh); err != nil {
			t.Errorf("fighting writer get: %v", err)
			return
		}
		fresh.Status.ActiveOnNode = hNodeB
		fresh.Status.ThinLvs[0].State = v1alpha1.ThinLvStatusState{
			Name: v1alpha1.ThinLvStatusStateNameActive,
		}
		apimeta.SetStatusCondition(&fresh.Status.Conditions, metav1.Condition{
			Type: v1alpha1.ThinPoolLvConditionActive, Status: metav1.ConditionTrue, Reason: "Activated",
		})
		if err := base.Status().Update(context.Background(), fresh); err != nil {
			t.Errorf("fighting writer update: %v", err)
		}
		fought = true
	}

	c, _ := fightPoolClient(t, counterMove, false, volume, pool)
	if err := reconcilePoolNode(t, c, rec, "vol60-fight"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if !fought {
		t.Fatal("the fighting writer never ran: the deactivation never reached its status write")
	}
	got := getHandoffPool(t, c, "vol60-fight")
	if got.Status.ActiveOnNode != hNodeB {
		t.Errorf("claim = %q, want node-b's stamp intact", got.Status.ActiveOnNode)
	}
	if got.Status.ThinLvs[0].State.Name != v1alpha1.ThinLvStatusStateNameActive {
		t.Errorf("thin LV state = %q, want node-b's Active state intact", got.Status.ThinLvs[0].State.Name)
	}
	if !apimeta.IsStatusConditionTrue(got.Status.Conditions, v1alpha1.ThinPoolLvConditionActive) {
		t.Error("the Active condition must stay True for the new owner")
	}
	if calls := joinHandoffCalls(fake, "lvm"); !strings.Contains(calls, "--activate n "+hVg+"/thin-vol60-fight") {
		t.Errorf("local deactivation must still run, got:\n%s", calls)
	}
}

// TestHandoffClaimFightConflictRetryCommitsOwnClear pins the other half of
// updateActivationStatus: an uncontested clear must survive a transient
// Conflict by re-reading, re-evaluating ownership against the fresh copy
// and re-applying -- not by giving up, and not by blindly resending a
// stale whole-status snapshot.
func TestHandoffClaimFightConflictRetryCommitsOwnClear(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "pool still locally active")
	fake.Add("lvm", 0, "")

	rec := record.NewFakeRecorder(32)
	pool := newHandoffPool("vol60-retry", hNodeA)
	pool.Spec.ActiveOnNode = hNodeB
	volume := newHandoffVolume("vol60-retry", "", []string{hNodeB}, []string{hNodeB})

	c, attempts := fightPoolClient(t, nil, true, volume, pool)
	if err := reconcilePoolNode(t, c, rec, "vol60-retry"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if *attempts < 2 {
		t.Errorf("status update attempts = %d, want the Conflict to be retried", *attempts)
	}
	got := getHandoffPool(t, c, "vol60-retry")
	if got.Status.ActiveOnNode != "" {
		t.Errorf("claim = %q, want the uncontested clear to land empty", got.Status.ActiveOnNode)
	}
	if got.Status.ThinLvs[0].State.Name != v1alpha1.ThinLvStatusStateNameInactive {
		t.Errorf("thin LV state = %q, want Inactive after the committed clear", got.Status.ThinLvs[0].State.Name)
	}
	if !apimeta.IsStatusConditionFalse(got.Status.Conditions, v1alpha1.ThinPoolLvConditionActive) {
		t.Error("Active condition must be False after the committed clear")
	}
}

// TestHandoffClaimFightStampKeepsForeignFields proves that ownership
// commits no longer haul whole stale statuses through: while this node
// stamps itself as the new activation owner, an unrelated concurrent
// writer must keep the status fields it owns.
func TestHandoffClaimFightStampKeepsForeignFields(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	// empty dmsetup info output => pool not active yet: this node activates
	// and stamps its claim.
	fake.Add("dmsetup", 0, "")
	fake.Add("lvm", 0, "")

	rec := record.NewFakeRecorder(32)
	pool := newHandoffPool("vol60-stamp", "") // unclaimed status
	pool.Spec.ActiveOnNode = hNodeA           // the election picked us
	volume := newHandoffVolume("vol60-stamp", "", []string{hNodeA}, []string{hNodeA})

	counterMove := func(base client.Client) {
		fresh := &v1alpha1.ThinPoolLv{}
		if err := base.Get(context.Background(), fightPoolKey("vol60-stamp"), fresh); err != nil {
			t.Errorf("fighting writer get: %v", err)
			return
		}
		fresh.Status.ThinLvs[0].SizeBytes = 110 * hMib
		if err := base.Status().Update(context.Background(), fresh); err != nil {
			t.Errorf("fighting writer update: %v", err)
		}
	}

	c, _ := fightPoolClient(t, counterMove, false, volume, pool)
	// Errors past the committed stamp (e.g. the fake command queue running
	// dry in the follow-up ThinLvs pass) are irrelevant here; the pool
	// status is what this pins.
	_ = reconcilePoolNode(t, c, rec, "vol60-stamp")

	got := getHandoffPool(t, c, "vol60-stamp")
	if got.Status.ActiveOnNode != hNodeA {
		t.Errorf("claim = %q, want this node's activation stamp", got.Status.ActiveOnNode)
	}
	if got.Status.ThinLvs[0].SizeBytes != 110*hMib {
		t.Errorf("thin LV status size = %d, want the concurrent writer's 110 MiB preserved (no whole stale status write)", got.Status.ThinLvs[0].SizeBytes)
	}
}

// TestHandoffHealthyClientNeverPrunedAfterDeadline pins the other half of
// the rule: the prune is about nodes that CANNOT answer, not about
// clients we merely would like gone.  A client whose node is Ready stays on
// the export past the drain deadline -- the deadline only authorizes the
// abrupt teardown of the export, it does not evict a live consumer.
func TestHandoffHealthyClientNeverPrunedAfterDeadline(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "")
	fake.Add("lvm", 0, "")

	rec := record.NewFakeRecorder(32)
	exportName := hNodeA + "-thin-vol11-alive"
	c := handoffClient(
		newHandoffVolume("vol11-alive", exportName, []string{hNodeB}, []string{hNodeA, hNodeB}),
		newHandoffPool("vol11-alive", hNodeA),
		newHandoffExport(exportName, "vol11-alive", hNodeA, []string{hNodeD}),
		handoffNode(hNodeD, corev1.ConditionTrue),
	)

	// Pass 1: drain requested, nothing pruned.
	if err := reconcileVolumeNode(t, c, rec, "vol11-alive"); err != nil {
		t.Fatalf("reconcile pass 1: %v", err)
	}
	expectEvent(t, rec, "ActivationDrainStarted")

	// Pass 2: deadline passed.  The export starts its abrupt teardown, but
	// the Ready client keeps its registration and the export lives.
	fabricateDrainAge(t, c, exportName)
	if err := reconcileVolumeNode(t, c, rec, "vol11-alive"); err != nil {
		t.Fatalf("reconcile pass 2: %v", err)
	}
	expectEvents(t, rec, "Warning ActivationHandoffTimeout")
	got := getHandoffExport(t, c, exportName)
	if !slices.Contains(got.Spec.Clients, hNodeD) {
		t.Errorf("clients = %v, want %s kept: a Ready node may still be serving I/O", got.Spec.Clients, hNodeD)
	}
	// The second half of the contract: no prune event for a healthy node.
	if events := drainEvents(rec); strings.Contains(strings.Join(events, "\n"), "ActivationDrainPrunedClients") {
		t.Errorf("no prune expected for a Ready client node, got %v", events)
	}

	// Pass 3: the client finally acks, and only now is the export released.
	got.Spec.Clients = nil
	if err := c.Update(context.Background(), got); err != nil {
		t.Fatal(err)
	}
	if err := reconcileVolumeNode(t, c, rec, "vol11-alive"); err != nil {
		t.Fatalf("reconcile pass 3: %v", err)
	}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: exportName, Namespace: config.Namespace}, &v1alpha1.NBDExport{}); !apierrors.IsNotFound(err) {
		t.Errorf("export should be deleted once the healthy client acked, got err %v", err)
	}
}

// TestHandoffClientWaitStaysBoundedAfterDeadline pins the other half of
// The bounded-wait contract: after the deadline pass cleared spec.path
// and the healthy
// client kept its registration, awaitClientDetach's deadline re-arm must
// actually RE-CHECK the remaining clients.  A client whose node only
// dies after the first prune round must be dropped by a later pass -
// the old code gated the drain on spec.path, which the first deadline
// pass had already cleared, so the promised re-check never ran and the
// wait was infinite again.
func TestHandoffClientDiesAfterPathClearedIsPrunedOnRecheck(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "")
	fake.Add("lvm", 0, "")

	rec := record.NewFakeRecorder(32)
	exportName := hNodeA + "-thin-vol11-late"
	c := handoffClient(
		newHandoffVolume("vol11-late", exportName, []string{hNodeB}, []string{hNodeA, hNodeB}),
		newHandoffPool("vol11-late", hNodeA),
		newHandoffExport(exportName, "vol11-late", hNodeA, []string{hNodeD}),
		handoffNode(hNodeD, corev1.ConditionTrue), // alive when the deadline fires...
	)

	// Pass 1: drain requested.
	if err := reconcileVolumeNode(t, c, rec, "vol11-late"); err != nil {
		t.Fatalf("reconcile pass 1: %v", err)
	}
	expectEvent(t, rec, "ActivationDrainStarted")

	// Pass 2 (deadline passed): abrupt teardown proceeds; the then-Ready
	// client is kept (correctly) and spec.path is cleared.
	fabricateDrainAge(t, c, exportName)
	if err := reconcileVolumeNode(t, c, rec, "vol11-late"); err != nil {
		t.Fatalf("reconcile pass 2: %v", err)
	}
	got := getHandoffExport(t, c, exportName)
	if got.Spec.Path != "" {
		t.Errorf("spec.path = %q, want the deadline pass to have cleared it", got.Spec.Path)
	}
	if !slices.Contains(got.Spec.Clients, hNodeD) {
		t.Fatalf("clients = %v, want the then-Ready %s kept until it proves dead", got.Spec.Clients, hNodeD)
	}
	drainEvents(rec)

	// node-d goes down WITHOUT ever acking the drain.  (Delete+recreate:
	// the controller-runtime fake client does not persist status changes
	// through Update for these fixtures.)
	dying := handoffNode(hNodeD, corev1.ConditionTrue)
	if err := c.Get(context.Background(), types.NamespacedName{Name: hNodeD}, dying); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(context.Background(), dying); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(context.Background(), handoffNode(hNodeD, corev1.ConditionFalse)); err != nil {
		t.Fatal(err)
	}

	// Pass 3 (the wake awaitClientDetach armed): the re-check must prune
	// the now-dead client and release the export.
	if err := reconcileVolumeNode(t, c, rec, "vol11-late"); err != nil {
		t.Fatalf("reconcile pass 3: %v", err)
	}
	expectEvent(t, rec, "Warning ActivationDrainPrunedClients")
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: exportName, Namespace: config.Namespace}, &v1alpha1.NBDExport{}); !apierrors.IsNotFound(err) {
		t.Errorf("export must be released after the late death of its only client is noticed, got err %v", err)
	}
	if v := getHandoffVolume(t, c, "vol11-late"); v.Status.NBDExport != "" {
		t.Errorf("status.NBDExport = %q, want cleared", v.Status.NBDExport)
	}
}

// TestHandoffPrunesOnlyUnhealthyClients pins the granularity of the
// prune: one dead node must not take a healthy co-client down with it.
func TestHandoffPrunesOnlyUnhealthyClients(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "")
	fake.Add("lvm", 0, "")

	rec := record.NewFakeRecorder(32)
	exportName := hNodeA + "-thin-vol11-mixed"
	c := handoffClient(
		newHandoffVolume("vol11-mixed", exportName, []string{hNodeB}, []string{hNodeA, hNodeB}),
		newHandoffPool("vol11-mixed", hNodeA),
		// node-b drains properly and is Ready; node-c crashed and its
		// kubelet stopped heartbeating (Ready=False).
		newHandoffExport(exportName, "vol11-mixed", hNodeA, []string{hNodeB, hNodeC}),
		handoffNode(hNodeB, corev1.ConditionTrue),
		handoffNode(hNodeC, corev1.ConditionFalse),
	)

	// Pass 1 installs the drain request; pass 2 runs past the deadline.
	if err := reconcileVolumeNode(t, c, rec, "vol11-mixed"); err != nil {
		t.Fatalf("reconcile pass 1: %v", err)
	}
	fabricateDrainAge(t, c, exportName)
	if err := reconcileVolumeNode(t, c, rec, "vol11-mixed"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got := getHandoffExport(t, c, exportName)
	if !slices.Contains(got.Spec.Clients, hNodeB) {
		t.Errorf("clients = %v, want the Ready %s kept", got.Spec.Clients, hNodeB)
	}
	if slices.Contains(got.Spec.Clients, hNodeC) {
		t.Errorf("clients = %v, want the NotReady %s pruned", got.Spec.Clients, hNodeC)
	}
	// The event names the pruned client (and only that one).
	events := drainEvents(rec)
	var pruned string
	for _, e := range events {
		if strings.Contains(e, "ActivationDrainPrunedClients") {
			pruned = e
		}
	}
	if pruned == "" {
		t.Fatalf("ActivationDrainPrunedClients event missing, got %v", events)
	}
	if !strings.Contains(pruned, hNodeC) || strings.Contains(pruned, hNodeB) {
		t.Errorf("prune event names the wrong clients: %q", pruned)
	}
}

// TestPruneUnhealthyClientsKeepsUnreadableNodes pins the fail-closed rule:
// an API we cannot read is not evidence of a dead node.
func TestPruneUnhealthyClientsKeepsUnreadableNodes(t *testing.T) {
	pinLocalNode(t)
	exportName := hNodeA + "-thin-vol11-api"
	c := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(newHandoffExport(exportName, "vol11-api", hNodeA, []string{hNodeB})).
		WithStatusSubresource(&v1alpha1.Volume{}, &v1alpha1.ThinPoolLv{}, &v1alpha1.NBDExport{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Node); ok {
					return errors.New("apiserver unavailable")
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).
		Build()

	export := getHandoffExport(t, c, exportName)
	pruned, err := pruneUnhealthyClients(context.Background(), c, nil, export, export, nil)
	if err != nil {
		t.Fatalf("pruneUnhealthyClients: %v", err)
	}
	if len(pruned) != 0 {
		t.Errorf("pruned = %v, want nothing pruned when Node health is unreadable", pruned)
	}
	if !slices.Contains(export.Spec.Clients, hNodeB) {
		t.Errorf("clients = %v, want %s kept on an unreadable API", export.Spec.Clients, hNodeB)
	}
}

// TestHandoffClientWaitStaysBoundedAfterDeadline pins the guaranteed wake
// behind the bounded wait: a client that still looked healthy when the drain
// deadline fired keeps the export release waiting, and that wait must be
// re-armed with the deadline itself.  Without it the release sleeps until
// some unrelated watch event arrives - and a node that only becomes
// NotReady later would never be re-examined, which is the same infinite
// wait in a different costume.
func TestHandoffClientWaitStaysBoundedAfterDeadline(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "")
	fake.Add("lvm", 0, "")

	rec := record.NewFakeRecorder(32)
	exportName := hNodeA + "-thin-vol11-rearm"
	c := handoffClient(
		newHandoffVolume("vol11-rearm", exportName, []string{hNodeB}, []string{hNodeA, hNodeB}),
		newHandoffPool("vol11-rearm", hNodeA),
		newHandoffExport(exportName, "vol11-rearm", hNodeA, []string{hNodeD}),
		handoffNode(hNodeD, corev1.ConditionTrue), // healthy: never pruned
	)
	if err := reconcileVolumeNode(t, c, rec, "vol11-rearm"); err != nil {
		t.Fatalf("reconcile pass 1: %v", err)
	}
	fabricateDrainAge(t, c, exportName)

	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme, recorder: rec}
	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "vol11-rearm", Namespace: config.Namespace},
	})
	if err != nil {
		t.Fatalf("reconcile past the deadline: %v", err)
	}
	if res.RequeueAfter != ActivationHandoffTimeout {
		t.Errorf("RequeueAfter = %v, want the %v deadline re-armed while clients remain on the drained export",
			res.RequeueAfter, ActivationHandoffTimeout)
	}
	if got := getHandoffExport(t, c, exportName); got.Spec.Path != "" {
		t.Error("the abrupt teardown must still start past the deadline, even for a healthy-but-silent client")
	}
}
