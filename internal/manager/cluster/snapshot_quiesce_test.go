// SPDX-License-Identifier: Apache-2.0

package cluster_test

import (
	"context"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/cluster"
	"kubusan.io/kubusan/internal/manager/common/util"
)

// Cluster-side orchestration of quiesced snapshot creates (issue #97).
// The freeze request lives on Volume.status.freeze; the node agents
// confirm per node, the controller captures only with every mounting
// node frozen and before the auto-thaw deadline, and clears the request
// once the snapshot LV provably exists.  The envtest API server plays
// the cluster; the tests play the nodes by writing their status parts.

const (
	quiesceNodeA = "worker-a"
	quiesceNodeB = "worker-b"
)

func quiesceReconciler(rec *record.FakeRecorder) *cluster.SnapshotReconciler {
	return &cluster.SnapshotReconciler{Client: apiClient, Scheme: config.Scheme, Recorder: rec}
}

// attachVolume publishes the volume onto two nodes, the way staged
// workloads do via status.attachedToNodes.
func attachVolume(t *testing.T, name string, nodes ...string) {
	t.Helper()
	volume := getVolume(t, name)
	volume.Status.AttachedToNodes = nodes
	if err := apiClient.Status().Update(context.Background(), volume); err != nil {
		t.Fatalf("attach %s: %v", name, err)
	}
}

// confirmFreeze plays one node agent stamping its freeze confirmation
// (or failure) onto its entry of the request.
func confirmFreeze(t *testing.T, name, node string, frozenAt *metav1.Time, failure string) {
	t.Helper()
	volume := getVolume(t, name)
	entry := volume.Status.Freeze.FindNode(node)
	if entry == nil {
		t.Fatalf("volume %s freeze request has no entry for %s: %+v", name, node, volume.Status.Freeze)
	}
	entry.FrozenAt = frozenAt
	entry.Error = failure
	if err := apiClient.Status().Update(context.Background(), volume); err != nil {
		t.Fatalf("confirm freeze of %s on %s: %v", name, node, err)
	}
}

func newQuiesceSnapshot(name, sourceVolume string) *v1alpha1.Snapshot {
	snapshot := newFsSnapshot(name, sourceVolume)
	snapshot.Spec.Quiesce = true
	return snapshot
}

func drainEvents(t *testing.T, rec *record.FakeRecorder) []string {
	t.Helper()
	var seen []string
	for {
		select {
		case e := <-rec.Events:
			seen = append(seen, e)
		default:
			return seen
		}
	}
}

func expectEvent(t *testing.T, events []string, reason string) {
	t.Helper()
	for _, e := range events {
		if strings.Contains(e, reason) {
			return
		}
	}
	t.Errorf("event %s missing; saw: %v", reason, events)
}

func expectNoEvent(t *testing.T, events []string, reason string) {
	t.Helper()
	for _, e := range events {
		if strings.Contains(e, reason) {
			t.Errorf("unexpected event %s: %v", reason, events)
		}
	}
}

// The happy path, including RWX multi-node: the request names every
// mounting node; the snapshot is captured only when ALL confirmed and
// (crucially) the freeze is HELD until the snapshot thin LV is realized
// on storage; then the request is cleared and the nodes may thaw.
func TestQuiesceTwoNodeHappyPath(t *testing.T) {
	provisionVolume(t, newFsThinVolume("vol-qhp"))
	attachVolume(t, "vol-qhp", quiesceNodeA, quiesceNodeB)
	mustCreate(t, newQuiesceSnapshot("snap-qhp1", "vol-qhp"))

	rec := record.NewFakeRecorder(32)
	r := quiesceReconciler(rec)

	// Pass 1: the controller installs the request naming both nodes and
	// parks; nothing is captured yet.
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qhp1")); err != nil {
		t.Fatalf("install reconcile: %v", err)
	}
	volume := getVolume(t, "vol-qhp")
	if volume.Status.Freeze == nil {
		t.Fatal("freeze request not installed")
	}
	if volume.Status.Freeze.RequestedBy != "snap-qhp1" {
		t.Errorf("requestedBy = %q, want snap-qhp1", volume.Status.Freeze.RequestedBy)
	}
	if got := len(volume.Status.Freeze.Nodes); got != 2 {
		t.Fatalf("freeze nodes = %d, want 2: %+v", got, volume.Status.Freeze.Nodes)
	}
	if !volume.Status.Freeze.Deadline.After(volume.Status.Freeze.RequestedAt.Time) {
		t.Errorf("deadline %v must be after requestedAt %v",
			volume.Status.Freeze.Deadline, volume.Status.Freeze.RequestedAt)
	}
	expectEvent(t, drainEvents(t, rec), "KubusanFreezeRequested")
	if metaAvailable(t, "snap-qhp1") {
		t.Fatal("snapshot must wait for the freeze")
	}
	if pool := getThinPoolLv(t, "vol-qhp"); pool.Spec.FindThinLv("thin-snap-qhp1") != nil {
		t.Fatal("snapshot LV must not be requested before the nodes confirm")
	}

	// Node A confirms: still not enough for RWX.
	confirmFreeze(t, "vol-qhp", quiesceNodeA, &metav1.Time{Time: time.Now()}, "")
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qhp1")); err != nil {
		t.Fatalf("partial-confirm reconcile: %v", err)
	}
	if metaAvailable(t, "snap-qhp1") {
		t.Fatal("snapshot must wait for the LAST mounting node")
	}
	if volume = getVolume(t, "vol-qhp"); volume.Status.Freeze == nil {
		t.Fatal("freeze request must stay installed while pending")
	}

	// Node B confirms; the controller requests the snapshot LV, but it
	// is not yet realized by the pool node: the request must be held.
	confirmFreeze(t, "vol-qhp", quiesceNodeB, &metav1.Time{Time: time.Now()}, "")
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qhp1")); err != nil {
		t.Fatalf("all-frozen reconcile: %v", err)
	}
	pool := getThinPoolLv(t, "vol-qhp")
	if pool.Spec.FindThinLv("thin-snap-qhp1") == nil {
		t.Fatal("snapshot LV not requested although all nodes are frozen")
	}
	if volume = getVolume(t, "vol-qhp"); volume.Status.Freeze == nil {
		t.Fatal("freeze request must be held until the snapshot LV exists on storage")
	}
	if metaAvailable(t, "snap-qhp1") {
		t.Fatal("snapshot must not be Available before the LV is realized")
	}

	// The pool node realizes the snapshot LV; the create completes and
	// the freeze is released so the nodes thaw.
	writeThinPoolLvStatus(t, "vol-qhp",
		thinLvStatus("thin-vol-qhp", 100*mib, v1alpha1.ThinLvStatusStateNameInactive),
		thinLvStatus("thin-snap-qhp1", 100*mib, v1alpha1.ThinLvStatusStateNameInactive))
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qhp1")); err != nil {
		t.Fatalf("completion reconcile: %v", err)
	}
	if !metaAvailable(t, "snap-qhp1") {
		t.Fatal("snapshot not Available after the LV was realized")
	}
	if volume = getVolume(t, "vol-qhp"); volume.Status.Freeze != nil {
		t.Errorf("freeze request must be cleared after capture: %+v", volume.Status.Freeze)
	}
	events := drainEvents(t, rec)
	expectEvent(t, events, "KubusanFrozen")
	expectEvent(t, events, "KubusanThawed")
	expectNoEvent(t, events, "KubusanFreezeTimeout")
}

// A node that never confirms: once the deadline passes the controller
// aborts (clear request + Warning event + error for the CSI retry) and
// the NEXT attempt installs a fresh request.  The nodes themselves thaw
// at the deadline no matter what (covered by the node-side tests).
func TestQuiesceTimeoutAbortsAndRetries(t *testing.T) {
	provisionVolume(t, newFsThinVolume("vol-qto"))
	attachVolume(t, "vol-qto", quiesceNodeA, quiesceNodeB)
	mustCreate(t, newQuiesceSnapshot("snap-qto1", "vol-qto"))

	rec := record.NewFakeRecorder(32)
	r := quiesceReconciler(rec)

	if err := reconcileWith(t, r, getSnapshot(t, "snap-qto1")); err != nil {
		t.Fatalf("install reconcile: %v", err)
	}
	// Node A freezes; node B is silent.  Then the deadline passes -
	// played by moving the request's deadline into the past, exactly
	// what the node watchdog reacts to in reality.
	confirmFreeze(t, "vol-qto", quiesceNodeA, &metav1.Time{Time: time.Now()}, "")
	volume := getVolume(t, "vol-qto")
	volume.Status.Freeze.Deadline = metav1.Time{Time: time.Now().Add(-time.Second)}
	if err := apiClient.Status().Update(context.Background(), volume); err != nil {
		t.Fatalf("expire the request: %v", err)
	}

	err := reconcileWith(t, r, getSnapshot(t, "snap-qto1"))
	if err == nil {
		t.Fatal("expired freeze must fail the create, not wait forever")
	}
	if !strings.Contains(err.Error(), "deadline") {
		t.Errorf("error should explain the timeout, got: %v", err)
	}
	if volume = getVolume(t, "vol-qto"); volume.Status.Freeze != nil {
		t.Errorf("aborted request must be cleared: %+v", volume.Status.Freeze)
	}
	events := drainEvents(t, rec)
	expectEvent(t, events, "KubusanFreezeTimeout")
	if metaAvailable(t, "snap-qto1") {
		t.Fatal("snapshot must not be Available without a complete freeze")
	}
	if pool := getThinPoolLv(t, "vol-qto"); pool.Spec.FindThinLv("thin-snap-qto1") != nil {
		t.Fatal("timed-out create must not capture the snapshot LV")
	}

	// A retry while the failure backoff is still running must NOT
	// re-install the request (external-snapshotter calls every second;
	// the pause ladder keeps those passes quiet - the full ladder is
	// unit-tested against a fake clock in package cluster).  Parking is
	// a clean RequeueAfter, i.e. no error out of Reconcile.
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qto1")); err != nil {
		t.Fatalf("retry during backoff must park cleanly: %v", err)
	}
	if volume = getVolume(t, "vol-qto"); volume.Status.Freeze != nil {
		t.Errorf("retry during backoff must not re-install a request: %+v", volume.Status.Freeze)
	}
	expectNoEvent(t, drainEvents(t, rec), "KubusanFreezeRequested")

	// Once the pause has passed (played by clearing the recorded gate),
	// the retry installs a fresh request and can still succeed once the
	// nodes confirm and the LV is realized.
	cluster.ResetQuiesceBackoff("vol-qto")
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qto1")); err != nil {
		t.Fatalf("retry install reconcile: %v", err)
	}
	if volume = getVolume(t, "vol-qto"); volume.Status.Freeze == nil ||
		volume.Status.Freeze.RequestedBy != "snap-qto1" {
		t.Fatalf("retry must install a fresh request, got %+v", volume.Status.Freeze)
	}
	confirmFreeze(t, "vol-qto", quiesceNodeA, &metav1.Time{Time: time.Now()}, "")
	confirmFreeze(t, "vol-qto", quiesceNodeB, &metav1.Time{Time: time.Now()}, "")
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qto1")); err != nil {
		t.Fatalf("retry capture reconcile: %v", err)
	}
	writeThinPoolLvStatus(t, "vol-qto",
		thinLvStatus("thin-vol-qto", 100*mib, v1alpha1.ThinLvStatusStateNameInactive),
		thinLvStatus("thin-snap-qto1", 100*mib, v1alpha1.ThinLvStatusStateNameInactive))
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qto1")); err != nil {
		t.Fatalf("retry completion reconcile: %v", err)
	}
	if !metaAvailable(t, "snap-qto1") {
		t.Fatal("retry did not complete the snapshot")
	}
	if volume = getVolume(t, "vol-qto"); volume.Status.Freeze != nil {
		t.Errorf("freeze request must be cleared after the retry captured: %+v", volume.Status.Freeze)
	}
}

// A node reports it could not freeze: the create aborts immediately
// (no reason to wait for the other nodes or the deadline), with the
// failure in the event, and every node's request goes away so they
// ensure-thaw.
func TestQuiesceNodeErrorAborts(t *testing.T) {
	provisionVolume(t, newFsThinVolume("vol-qerr"))
	attachVolume(t, "vol-qerr", quiesceNodeA, quiesceNodeB)
	mustCreate(t, newQuiesceSnapshot("snap-qerr1", "vol-qerr"))

	rec := record.NewFakeRecorder(32)
	r := quiesceReconciler(rec)
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qerr1")); err != nil {
		t.Fatalf("install reconcile: %v", err)
	}
	confirmFreeze(t, "vol-qerr", quiesceNodeA, nil, "fsfreeze /var/lib/kubelet/...: Input/output error")

	err := reconcileWith(t, r, getSnapshot(t, "snap-qerr1"))
	if err == nil {
		t.Fatal("a failed freeze must abort the create")
	}
	if !strings.Contains(err.Error(), quiesceNodeA) || !strings.Contains(err.Error(), "Input/output error") {
		t.Errorf("abort should name the failing node, got: %v", err)
	}
	if volume := getVolume(t, "vol-qerr"); volume.Status.Freeze != nil {
		t.Errorf("failed request must be cleared: %+v", volume.Status.Freeze)
	}
	events := drainEvents(t, rec)
	expectEvent(t, events, "KubusanFreezeTimeout")
	expectNoEvent(t, events, "KubusanFrozen")
}

// An expired request owned by another (crashed or replaced) snapshot is
// dead: the next create runs the SAME honest abort path an owner
// timeout uses (N5) - KubusanFreezeTimeout event, freeze-failure
// backoff, withdrawal of the foreign capture - instead of clearing the
// window quietly and sailing into a fresh freeze unimpeded.
func TestQuiesceClearsForeignExpiredRequest(t *testing.T) {
	provisionVolume(t, newFsThinVolume("vol-qfor"))
	attachVolume(t, "vol-qfor", quiesceNodeA)
	volume := getVolume(t, "vol-qfor")
	volume.Status.Freeze = &v1alpha1.VolumeFreeze{
		RequestedBy: "snap-ghost",
		RequestedAt: metav1.Time{Time: time.Now().Add(-2 * time.Minute)},
		Deadline:    metav1.Time{Time: time.Now().Add(-time.Minute)},
		Nodes:       []v1alpha1.VolumeFreezeNode{{Node: quiesceNodeA}},
	}
	if err := apiClient.Status().Update(context.Background(), volume); err != nil {
		t.Fatalf("plant foreign request: %v", err)
	}
	mustCreate(t, newQuiesceSnapshot("snap-qfor1", "vol-qfor"))

	rec := record.NewFakeRecorder(32)
	r := quiesceReconciler(rec)

	// The takeover attempt ABORTS with a plain error (external-
	// snapshotter sees the failure and its CreateSnapshot retry rides
	// the backoff ladder), the dead window is cleared, and the volume
	// gets its KubusanFreezeTimeout event.
	err := reconcileWith(t, r, getSnapshot(t, "snap-qfor1"))
	if err == nil {
		t.Fatal("an expired foreign window must abort via the same path as an owner timeout, not be taken over quietly")
	}
	if _, pending := err.(*util.WatchPending); pending {
		t.Fatalf("the takeover must be a plain abort error, got WatchPending: %v", err)
	}
	if !strings.Contains(err.Error(), "snap-ghost") {
		t.Errorf("the abort must name the dead foreign window: %v", err)
	}
	if volume := getVolume(t, "vol-qfor"); volume.Status.Freeze != nil {
		t.Fatalf("expired foreign request must be cleared: %+v", volume.Status.Freeze)
	}
	expectEvent(t, drainEvents(t, rec), "KubusanFreezeTimeout")

	// The failure ladder now paces the retry: no silent re-freeze.
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qfor1")); err != nil {
		t.Fatalf("backoff reconcile: %v", err)
	}
	if volume := getVolume(t, "vol-qfor"); volume.Status.Freeze != nil {
		t.Errorf("the backoff gate must park the next window: %+v", volume.Status.Freeze)
	}

	cluster.ResetQuiesceBackoff("vol-qfor")
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qfor1")); err != nil {
		t.Fatalf("install reconcile: %v", err)
	}
	if volume := getVolume(t, "vol-qfor"); volume.Status.Freeze == nil ||
		volume.Status.Freeze.RequestedBy != "snap-qfor1" {
		t.Fatalf("own request must be installed after the dead window was aborted and the backoff passed: %+v", volume.Status.Freeze)
	}
}

// A live foreign request is never double-frozen or stolen; the create
// just parks until it is gone (its deadline bounds the wait).
func TestQuiesceWaitsForLiveForeignRequest(t *testing.T) {
	provisionVolume(t, newFsThinVolume("vol-qlive"))
	attachVolume(t, "vol-qlive", quiesceNodeA)
	volume := getVolume(t, "vol-qlive")
	volume.Status.Freeze = &v1alpha1.VolumeFreeze{
		RequestedBy: "snap-other",
		RequestedAt: metav1.Time{Time: time.Now()},
		Deadline:    metav1.Time{Time: time.Now().Add(time.Minute)},
		Nodes:       []v1alpha1.VolumeFreezeNode{{Node: quiesceNodeA, FrozenAt: &metav1.Time{Time: time.Now()}}},
	}
	if err := apiClient.Status().Update(context.Background(), volume); err != nil {
		t.Fatalf("plant live foreign request: %v", err)
	}
	mustCreate(t, newQuiesceSnapshot("snap-qlive1", "vol-qlive"))

	r := quiesceReconciler(record.NewFakeRecorder(32))
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qlive1")); err != nil {
		t.Fatalf("parking reconcile: %v", err)
	}
	if volume := getVolume(t, "vol-qlive"); volume.Status.Freeze == nil ||
		volume.Status.Freeze.RequestedBy != "snap-other" {
		t.Errorf("a live foreign request must not be touched: %+v", volume.Status.Freeze)
	}
	if metaAvailable(t, "snap-qlive1") {
		t.Fatal("must not capture while a foreign freeze owns the volume")
	}
}

// A quiesce request for a volume that is attached nowhere: an unmounted
// file system cannot be written, so the capture proceeds immediately
// without a freeze round-trip.
func TestQuiesceUnmountedVolumeFastPath(t *testing.T) {
	provisionVolume(t, newFsThinVolume("vol-qoff"))
	mustCreate(t, newQuiesceSnapshot("snap-qoff1", "vol-qoff"))

	rec := record.NewFakeRecorder(32)
	r := quiesceReconciler(rec)
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qoff1")); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	if volume := getVolume(t, "vol-qoff"); volume.Status.Freeze != nil {
		t.Errorf("no freeze request expected for an unattached volume: %+v", volume.Status.Freeze)
	}
	if pool := getThinPoolLv(t, "vol-qoff"); pool.Spec.FindThinLv("thin-snap-qoff1") == nil {
		t.Fatal("capture should proceed directly")
	}
	expectNoEvent(t, drainEvents(t, rec), "KubusanFreezeRequested")

	writeThinPoolLvStatus(t, "vol-qoff",
		thinLvStatus("thin-vol-qoff", 100*mib, v1alpha1.ThinLvStatusStateNameInactive),
		thinLvStatus("thin-snap-qoff1", 100*mib, v1alpha1.ThinLvStatusStateNameInactive))
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qoff1")); err != nil {
		t.Fatalf("completion reconcile: %v", err)
	}
	if !metaAvailable(t, "snap-qoff1") {
		t.Fatal("snapshot not Available")
	}
	// Honesty gate: nothing was ever frozen here, so the release must
	// not claim it was (PR #98 live validation found exactly that).
	expectNoEvent(t, drainEvents(t, rec), "KubusanFrozen")
	expectNoEvent(t, drainEvents(t, rec), "KubusanThawed")
}

// Defensive: a Block-mode snapshot carrying the flag (the CSI boundary
// rejects those, but the CR alone must not make the reconciler freeze
// or park) flows exactly like the crash-consistent path.
func TestQuiesceOnBlockSourceIsANoOp(t *testing.T) {
	provisionVolume(t, newThinVolume("vol-qblk"))
	attachVolume(t, "vol-qblk", quiesceNodeA)
	snapshot := newSnapshot("snap-qblk1", "vol-qblk")
	snapshot.Spec.Quiesce = true
	mustCreate(t, snapshot)

	r := quiesceReconciler(record.NewFakeRecorder(32))
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qblk1")); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	if volume := getVolume(t, "vol-qblk"); volume.Status.Freeze != nil {
		t.Errorf("block volumes must not get freeze requests: %+v", volume.Status.Freeze)
	}
	if pool := getThinPoolLv(t, "vol-qblk"); pool.Spec.FindThinLv("thin-snap-qblk1") == nil {
		t.Fatal("block capture should proceed directly")
	}
}

// The create-once API rule (verified by the API server itself): a bound
// snapshot cannot change its quiesce setting after the fact.
func TestQuiesceSpecImmutable(t *testing.T) {
	provisionVolume(t, newFsThinVolume("vol-qimm"))
	snapshot := newQuiesceSnapshot("snap-qimm1", "vol-qimm")
	mustCreate(t, snapshot)

	fresh := getSnapshot(t, "snap-qimm1")
	fresh.Spec.Quiesce = false
	if err := apiClient.Update(context.Background(), fresh); err == nil {
		t.Error("clearing spec.quiesce after creation must be rejected")
	}

	plain := newSnapshot("snap-qimm2", "vol-qimm")
	mustCreate(t, plain)
	fresh = getSnapshot(t, "snap-qimm2")
	if fresh.Spec.Quiesce {
		t.Error("plain creates must default to quiesce=false")
	}
	fresh.Spec.Quiesce = true
	if err := apiClient.Update(context.Background(), fresh); err == nil {
		t.Error("enabling spec.quiesce after creation must be rejected")
	}
}

func metaAvailable(t *testing.T, snapshotName string) bool {
	t.Helper()
	snapshot := &v1alpha1.Snapshot{}
	if err := apiClient.Get(context.Background(),
		client.ObjectKey{Name: snapshotName, Namespace: config.Namespace}, snapshot); err != nil {
		t.Fatalf("get Snapshot %s: %v", snapshotName, err)
	}
	return meta.IsStatusConditionTrue(snapshot.Status.Conditions, v1alpha1.SnapshotConditionAvailable)
}

// Round-2 review Q6: deleting the snapshot releases the freeze request
// it installed.  The node watchdogs would thaw at the deadline anyway,
// but the request record itself must not outlive its owner: after this
// reconcile the volume looks exactly like no freeze was ever pending,
// so the nodes' released-request ensure-thaw (and every later create)
// sees a clean slate instead of a ghost.
func TestQuiesceDeletingSnapshotReleasesItsRequest(t *testing.T) {
	provisionVolume(t, newFsThinVolume("vol-qgone"))
	attachVolume(t, "vol-qgone", quiesceNodeA)
	mustCreate(t, newQuiesceSnapshot("snap-qgone1", "vol-qgone"))

	r := quiesceReconciler(record.NewFakeRecorder(32))
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qgone1")); err != nil {
		t.Fatalf("install reconcile: %v", err)
	}
	if volume := getVolume(t, "vol-qgone"); volume.Status.Freeze == nil ||
		volume.Status.Freeze.RequestedBy != "snap-qgone1" {
		t.Fatalf("freeze request not installed: %+v", volume.Status.Freeze)
	}

	// The user deletes the VolumeSnapshot; external-snapshotter calls
	// DeleteSnapshot; the CR's deletion flow runs.
	if err := apiClient.Delete(context.Background(), getSnapshot(t, "snap-qgone1")); err != nil {
		t.Fatalf("delete the snapshot: %v", err)
	}
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qgone1")); err != nil {
		t.Fatalf("deletion reconcile: %v", err)
	}
	if volume := getVolume(t, "vol-qgone"); volume.Status.Freeze != nil {
		t.Errorf("a deleting snapshot must clear its freeze request: %+v", volume.Status.Freeze)
	}
	// And the CR itself finishes: the finalizer was released.
	snap := &v1alpha1.Snapshot{}
	if err := apiClient.Get(context.Background(),
		client.ObjectKey{Name: "snap-qgone1", Namespace: config.Namespace}, snap); !apierrors.IsNotFound(err) {
		t.Errorf("snapshot CR should be gone after the deletion reconcile, got err=%v", err)
	}
}

// The sibling entry point of Q6: a never-bound CR reclaimed by the
// source-is-vanishing path clears its request from the (still existing,
// just Terminating) source volume too.
func TestQuiesceReclaimedStrandedSnapshotReleasesItsRequest(t *testing.T) {
	provisionVolume(t, newFsThinVolume("vol-qrec"))
	mustCreate(t, newQuiesceSnapshot("snap-qrec1", "vol-qrec"))

	// Plant the request the abandoned create had installed (played
	// directly; the create never got a confirmation and external-
	// snapshotter is long gone).
	volume := getVolume(t, "vol-qrec")
	volume.Status.Freeze = &v1alpha1.VolumeFreeze{
		RequestedBy: "snap-qrec1",
		RequestedAt: metav1.Time{Time: time.Now()},
		Deadline:    metav1.Time{Time: time.Now().Add(30 * time.Second)},
		Nodes:       []v1alpha1.VolumeFreezeNode{{Node: quiesceNodeA}},
	}
	if err := apiClient.Status().Update(context.Background(), volume); err != nil {
		t.Fatalf("plant request: %v", err)
	}

	// The source volume starts being deleted; its mounts are still
	// live until the node teardown reaches them.
	if err := apiClient.Delete(context.Background(), getVolume(t, "vol-qrec")); err != nil {
		t.Fatalf("delete the source volume: %v", err)
	}

	r := quiesceReconciler(record.NewFakeRecorder(32))
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qrec1")); err != nil {
		t.Fatalf("reclaim reconcile: %v", err)
	}
	if volume := getVolume(t, "vol-qrec"); volume.Status.Freeze != nil {
		t.Errorf("a reclaimed stranded snapshot must clear its freeze request: %+v", volume.Status.Freeze)
	}
	// The CR is on its way out (Terminating; the finalizer release
	// finishes on the next deletion pass, which is not this test).
	if snap := getSnapshot(t, "snap-qrec1"); snap.DeletionTimestamp == nil {
		t.Error("reclaim must delete the stranded snapshot CR")
	}
}

// Round-2 review Q2: the capture is asynchronous - AllFrozen merely
// ORDERS the snapshot LV into the ThinPoolLv, and a slow data path
// (pool at its threshold, node re-probing every 10 s) can land the
// actual lvcreate long after the nodes auto-thawed.  An aborted window
// must therefore withdraw the order: no leaked LV behind a cleared
// request, and a retried window performs a fresh capture inside its
// own frozen seconds - and only that one may claim KubusanFrozen.
func TestQuiesceTimeoutTearsDownPendingCapture(t *testing.T) {
	provisionVolume(t, newFsThinVolume("vol-qleak"))
	attachVolume(t, "vol-qleak", quiesceNodeA)
	mustCreate(t, newQuiesceSnapshot("snap-qleak1", "vol-qleak"))

	rec := record.NewFakeRecorder(32)
	r := quiesceReconciler(rec)

	// Window 1: install, confirm, AllFrozen -> the snapshot LV gets
	// ordered; the (silent) node never realizes it and the deadline
	// passes.
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qleak1")); err != nil {
		t.Fatalf("install reconcile: %v", err)
	}
	confirmFreeze(t, "vol-qleak", quiesceNodeA, &metav1.Time{Time: time.Now()}, "")
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qleak1")); err != nil {
		t.Fatalf("all-frozen reconcile: %v", err)
	}
	if pool := getThinPoolLv(t, "vol-qleak"); pool.Spec.FindThinLv("thin-snap-qleak1") == nil {
		t.Fatal("snapshot LV not ordered although all nodes are frozen")
	}
	drainEvents(t, rec) // KubusanFreezeRequested and friends

	volume := getVolume(t, "vol-qleak")
	volume.Status.Freeze.Deadline = metav1.Time{Time: time.Now().Add(-time.Second)}
	if err := apiClient.Status().Update(context.Background(), volume); err != nil {
		t.Fatalf("expire the request: %v", err)
	}

	// The aborting pass: request cleared, timeout event - and the
	// pending capture withdrawn from the pool spec.
	err := reconcileWith(t, r, getSnapshot(t, "snap-qleak1"))
	if err == nil || !strings.Contains(err.Error(), "aborted") {
		t.Fatalf("expired window must abort, got: %v", err)
	}
	if volume = getVolume(t, "vol-qleak"); volume.Status.Freeze != nil {
		t.Errorf("request must be cleared: %+v", volume.Status.Freeze)
	}
	if pool := getThinPoolLv(t, "vol-qleak"); pool.Spec.FindThinLv("thin-snap-qleak1") != nil {
		t.Error("an aborted window must withdraw its pending snapshot LV")
	}
	expectEvent(t, drainEvents(t, rec), "KubusanFreezeTimeout")
	expectNoEvent(t, drainEvents(t, rec), "KubusanFrozen")

	// The retry captures fresh: a new window, a newly ordered LV, and
	// the frozen-capture event only once THAT one lands inside the
	// still-active window.
	cluster.ResetQuiesceBackoff("vol-qleak")
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qleak1")); err != nil {
		t.Fatalf("retry install reconcile: %v", err)
	}
	confirmFreeze(t, "vol-qleak", quiesceNodeA, &metav1.Time{Time: time.Now()}, "")
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qleak1")); err != nil {
		t.Fatalf("retry capture reconcile: %v", err)
	}
	if pool := getThinPoolLv(t, "vol-qleak"); pool.Spec.FindThinLv("thin-snap-qleak1") == nil {
		t.Fatal("the retry must re-order a fresh snapshot LV")
	}
	writeThinPoolLvStatus(t, "vol-qleak",
		thinLvStatus("thin-vol-qleak", 100*mib, v1alpha1.ThinLvStatusStateNameInactive),
		thinLvStatus("thin-snap-qleak1", 100*mib, v1alpha1.ThinLvStatusStateNameInactive))
	if err := reconcileWith(t, r, getSnapshot(t, "snap-qleak1")); err != nil {
		t.Fatalf("retry completion reconcile: %v", err)
	}
	if !metaAvailable(t, "snap-qleak1") {
		t.Fatal("the retry did not complete the snapshot")
	}
	expectEvent(t, drainEvents(t, rec), "KubusanFrozen")
}
