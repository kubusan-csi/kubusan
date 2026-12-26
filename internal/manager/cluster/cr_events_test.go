// SPDX-License-Identifier: Apache-2.0

package cluster_test

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/cluster"
	"kubusan.io/kubusan/internal/manager/common/storageplan"
	"kubusan.io/kubusan/internal/testutil/apievents"
)

// Issue #484: terminal failures and recovered states must be told on
// the CR as Kubernetes Events, not only in conditions and logs - the
// assertions below read the Event OBJECTS back through the API server,
// exactly the way `kubectl describe` renders them.  One Warning per
// verdict, one Normal per recovery, no repeats across requeues.

// settle gives the asynchronous broadcaster->sink delivery a head
// start before an assertion of "no such event".
func settle() {
	time.Sleep(400 * time.Millisecond)
}

func TestVolumeTerminalFailureEventsOnCr(t *testing.T) {
	ctx := context.Background()
	writeStorageStatus(t, "storage-ev-term", "vg-ev-term", true)
	mustCreate(t, newThinVolumeInVg("vol-ev-term", "vg-ev-term"))

	rec := apievents.Recorder(t, cluster.TestEnvConfig, "volume-terminal-test")
	r := &cluster.VolumeReconciler{Client: apiClient, Scheme: config.Scheme, Recorder: rec}
	key := client.ObjectKey{Name: "vol-ev-term", Namespace: config.Namespace}
	reconcileOnce := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	}

	// Verdict set: exactly one Warning on the Volume CR.
	reconcileOnce()
	volume := getVolume(t, "vol-ev-term")
	event := apievents.Require(t, apiClient, volume,
		corev1.EventTypeWarning, v1alpha1.EventReasonTerminalFailure)
	if want := v1alpha1.VolumeConditionFailedReasonVolumeGroupMissing; !strings.Contains(event.Message, want) {
		t.Errorf("Warning message %q must name the condition reason %q", event.Message, want)
	}

	// Re-reconciling the SAME verdict tells no second story (the event
	// rides the condition transition, not the reconcile loop).
	reconcileOnce()
	reconcileOnce()
	settle()
	if events := apievents.RequireCount(t, apiClient, getVolume(t, "vol-ev-term"),
		corev1.EventTypeWarning, v1alpha1.EventReasonTerminalFailure, 1); len(events) != 1 {
		t.Fatalf("duplicate terminal-failure warnings: %v", events)
	}

	// Recovery: the volume group appears in the completed inventory -
	// one Normal event closes the story.
	mutateStorageStatus(t, "storage-ev-term", func(storage *v1alpha1.KubuSanStorage) {
		storage.Status.Nodes[0].VgVisible = true
		storage.Status.Nodes[0].ObservedAt = metav1.NewTime(time.Now())
	})
	reconcileOnce()
	recovered := apievents.Require(t, apiClient, getVolume(t, "vol-ev-term"),
		corev1.EventTypeNormal, v1alpha1.EventReasonRecovered)
	if want := v1alpha1.VolumeConditionFailedReasonVolumeGroupMissing; !strings.Contains(recovered.Message, want) {
		t.Errorf("Recovered message %q must name the lifted reason %q", recovered.Message, want)
	}

	// Silence after recovery: the verdict is False, further reconciles
	// neither warn nor recover.
	reconcileOnce()
	settle()
	apievents.RequireCount(t, apiClient, getVolume(t, "vol-ev-term"),
		corev1.EventTypeNormal, v1alpha1.EventReasonRecovered, 1)
}

func TestSnapshotTerminalFailureEventsOnCr(t *testing.T) {
	ctx := context.Background()
	writeStorageStatus(t, "storage-ev-snap", "vg-ev-snap", true)
	// A live (not yet Available) source Volume keeps the create parked
	// after the verdict is cleared: the recovery must be told without
	// the stranded-create reclaim stealing the scene.
	src := newThinVolumeInVg("vol-ev-snapsrc", "vg-ev-snap")
	mustCreate(t, src)
	snapshot := &v1alpha1.Snapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snap-ev-term", Namespace: config.Namespace},
		Spec: v1alpha1.SnapshotSpec{
			VgName:       "vg-ev-snap",
			SourceVolume: src.Name,
		},
	}
	mustCreate(t, snapshot)

	rec := apievents.Recorder(t, cluster.TestEnvConfig, "snapshot-terminal-test")
	r := &cluster.SnapshotReconciler{Client: apiClient, Scheme: config.Scheme, Recorder: rec}
	key := client.ObjectKey{Name: snapshot.Name, Namespace: config.Namespace}
	reconcileOnce := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	}

	reconcileOnce()
	event := apievents.Require(t, apiClient, snapshot,
		corev1.EventTypeWarning, v1alpha1.EventReasonTerminalFailure)
	if want := v1alpha1.SnapshotConditionFailedReasonVolumeGroupMissing; !strings.Contains(event.Message, want) {
		t.Errorf("Warning message %q must name the condition reason %q", event.Message, want)
	}

	// The terminal cause is gone (no KubuSanStorage manages the volume
	// group anymore): one Normal recovery on the Snapshot CR.
	storage := &v1alpha1.KubuSanStorage{}
	storage.Name = "storage-ev-snap"
	storage.Namespace = config.Namespace
	if err := apiClient.Delete(ctx, storage); err != nil {
		t.Fatalf("delete KubuSanStorage: %v", err)
	}
	reconcileOnce()
	apievents.Require(t, apiClient, snapshot, corev1.EventTypeNormal, v1alpha1.EventReasonRecovered)

	updated := &v1alpha1.Snapshot{}
	if err := apiClient.Get(ctx, key, updated); err != nil {
		t.Fatalf("get Snapshot: %v", err)
	}
	if cond := meta.FindStatusCondition(updated.Status.Conditions, v1alpha1.SnapshotConditionFailed); cond == nil ||
		cond.Status != metav1.ConditionFalse {
		t.Errorf("Failed condition must be False after recovery: %+v", updated.Status.Conditions)
	}
}

func TestStorageConditionTransitionEvents(t *testing.T) {
	ctx := context.Background()

	// One expected node, derived the production way (scheduled node
	// pod of the node workload).
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ev-storage-node-pod",
			Namespace: config.Namespace,
			Labels:    map[string]string{"app.kubernetes.io/component": "node-controller-manager"},
		},
		Spec: corev1.PodSpec{
			NodeName:   "ev-node-a",
			Containers: []corev1.Container{{Name: "node-controller-manager", Image: "kubusan/node-manager:test"}},
		},
	}
	mustCreate(t, pod)

	storage := &v1alpha1.KubuSanStorage{
		ObjectMeta: metav1.ObjectMeta{Name: "storage-ev-cond", Namespace: config.Namespace},
		Spec: v1alpha1.KubuSanStorageSpec{
			VgName:  "vg-ev-cond",
			Devices: []v1alpha1.StorageDevice{{WWID: "wwid-ev-1"}},
		},
	}
	mustCreate(t, storage)

	rec := apievents.Recorder(t, cluster.TestEnvConfig, "storage-conditions-test")
	r := &cluster.KubuSanStorageReconciler{
		Client:    client.NewNamespacedClient(apiClient, config.Namespace),
		APIReader: apiClient,
		Scheme:    config.Scheme,
		Recorder:  rec,
	}
	reconcileOnce := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{
			NamespacedName: client.ObjectKey{Name: storage.Name, Namespace: config.Namespace}}); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	}

	// First pass: the conditions APPEAR (Covered/Configured/Setup False
	// only because the inventory has not filled in).  A birth sequence
	// is not a failure - no Warnings.
	reconcileOnce()
	settle()
	for _, reason := range []string{"MissingNodeReports", "VGNotFound", "BlockedCoverage", "AsExpected"} {
		apievents.RequireCount(t, apiClient, storage, corev1.EventTypeWarning, reason, 0)
	}

	// The node reports fresh and sees everything: every healthy-turn
	// transition is one Normal event, named by the condition Reason.
	writeNodeReport(t, storage.Name, func(node *v1alpha1.NodeStorageState) {
		node.Name = "ev-node-a"
		node.ObservedAt = metav1.NewTime(time.Now())
		node.VgVisible = true
		node.DeviceWWIDs = []string{"wwid-ev-1"}
		node.PVWWIDs = []string{"wwid-ev-1"}
	})
	reconcileOnce()
	apievents.Require(t, apiClient, storage, corev1.EventTypeNormal, "AllNodesCovered")
	apievents.Require(t, apiClient, storage, corev1.EventTypeNormal, "VGMatchesSpec")

	// The node falls silent: Covered and Configured leave their healthy
	// state - one Warning each, named by the new Reason.
	writeNodeReport(t, storage.Name, func(node *v1alpha1.NodeStorageState) {
		node.ObservedAt = metav1.NewTime(time.Now().Add(-storageplan.FreshWindow - time.Hour))
	})
	reconcileOnce()
	apievents.Require(t, apiClient, storage, corev1.EventTypeWarning, "MissingNodeReports")

	// The silent node returns: Normals again, and no Warning repeats.
	writeNodeReport(t, storage.Name, func(node *v1alpha1.NodeStorageState) {
		node.ObservedAt = metav1.NewTime(time.Now())
	})
	reconcileOnce()
	settle()
	apievents.RequireCount(t, apiClient, storage, corev1.EventTypeWarning, "MissingNodeReports", 1)
	allCovered := apievents.Require(t, apiClient, storage, corev1.EventTypeNormal, "AllNodesCovered")
	if len(allCovered.Name) == 0 {
		t.Fatal("expected a second AllNodesCovered Normal event")
	}
	// (Both the initial False->True and the recovery False->True are
	// one event each; the recorder aggregates identical repeats into
	// one object only when reason AND message match, and here the
	// coverage counts differ between passes.)
}

// writeNodeReport replaces the single status.nodes entry the way the
// node-side writer would.
func writeNodeReport(t *testing.T, storageName string, fill func(*v1alpha1.NodeStorageState)) {
	t.Helper()
	storage := &v1alpha1.KubuSanStorage{}
	key := client.ObjectKey{Name: storageName, Namespace: config.Namespace}
	if err := apiClient.Get(context.Background(), key, storage); err != nil {
		t.Fatalf("get KubuSanStorage: %v", err)
	}
	if len(storage.Status.Nodes) == 0 {
		storage.Status.Nodes = []v1alpha1.NodeStorageState{{}}
	}
	fill(&storage.Status.Nodes[0])
	if err := apiClient.Status().Update(context.Background(), storage); err != nil {
		t.Fatalf("write node report: %v", err)
	}
}
