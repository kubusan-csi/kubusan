// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1t "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubesan.io/kubesan/api/v1alpha1"
	"kubesan.io/kubesan/internal/common/config"
	"kubesan.io/kubesan/internal/manager/common/util"
)

// --- helpers -----------------------------------------------------------

const (
	handoffHost = "node-a"
	handoffMib  = int64(1024 * 1024)
)

func handoffClient(export *v1alpha1.NBDExport) *crfake.ClientBuilder {
	return crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(export).
		WithStatusSubresource(export)
}

func getExport(t *testing.T, c client.Client, name string) *v1alpha1.NBDExport {
	t.Helper()
	export := &v1alpha1.NBDExport{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: config.Namespace}, export); err != nil {
		t.Fatalf("get export: %v", err)
	}
	return export
}

func drainCond(t *testing.T, export *v1alpha1.NBDExport) metav1t.Condition {
	t.Helper()
	cond := meta.FindStatusCondition(export.Status.Conditions, v1alpha1.NBDExportConditionDraining)
	if cond == nil {
		t.Fatalf("expected a Draining condition on %s, got none", export.Name)
	}
	return *cond
}

func servingExport() *v1alpha1.NBDExport {
	return &v1alpha1.NBDExport{
		ObjectMeta: metav1t.ObjectMeta{
			Name:      "node-a-thin-vol1",
			Namespace: config.Namespace,
		},
		Spec: v1alpha1.NBDExportSpec{
			Host:      handoffHost,
			Export:    "vol1",
			Path:      "/dev/mapper/kubesan__vol1",
			SizeBytes: 16 * handoffMib,
			Clients:   []string{"node-b"},
		},
		Status: v1alpha1.NBDExportStatus{URI: "node-a-ip:10809:vol1"},
	}
}

func newRecorder() (*record.FakeRecorder, <-chan string) {
	rec := record.NewFakeRecorder(16)
	return rec, rec.Events
}

func expectEvent(t *testing.T, events <-chan string, want string) {
	t.Helper()
	select {
	case got := <-events:
		if !strings.HasPrefix(got, want) {
			t.Fatalf("event = %q, want prefix %q", got, want)
		}
	case <-time.After(time.Second):
		t.Fatalf("missing event %q", want)
	}
}

func expectNoEvent(t *testing.T, events <-chan string) {
	t.Helper()
	select {
	case got := <-events:
		t.Fatalf("unexpected event %q", got)
	default:
	}
}

func servingVolume() *v1alpha1.Volume {
	return &v1alpha1.Volume{
		ObjectMeta: metav1t.ObjectMeta{Name: "vol1", Namespace: config.Namespace},
	}
}

// --- tests -------------------------------------------------------------

// A requested drain waits for clients with a deadline requeue, then latches
// a once-only completion when the ack log (spec.clients) empties.
func TestHandoffRequestThenDrained(t *testing.T) {
	export := servingExport()
	c := handoffClient(export).Build()
	rec, events := newRecorder()

	err := awaitActivationDrain(context.Background(), c, getExport(t, c, export.Name), servingVolume(), rec)
	watch, ok := err.(*util.WatchPending)
	if !ok {
		t.Fatalf("err = %v (%T), want WatchPending", err, err)
	}
	if watch.RequeueAfter <= 0 || watch.RequeueAfter > ActivationHandoffTimeout {
		t.Fatalf("RequeueAfter = %v, want (0, %v]", watch.RequeueAfter, ActivationHandoffTimeout)
	}
	stored := getExport(t, c, export.Name)
	if cond := drainCond(t, stored); cond.Reason != drainReasonRequested {
		t.Fatalf("reason = %q, want %q", cond.Reason, drainReasonRequested)
	}
	expectEvent(t, events, "Normal ActivationDrainStarted")

	// Asking again must not re-request or duplicate the event.
	if err := awaitActivationDrain(context.Background(), c, stored, servingVolume(), rec); err == nil {
		t.Fatal("expected to keep waiting while clients are registered")
	}
	expectNoEvent(t, events)

	// Client acks by releasing the export.
	stored.Spec.Clients = nil
	if err := c.Update(context.Background(), stored); err != nil {
		t.Fatalf("update: %v", err)
	}
	if err := awaitActivationDrain(context.Background(), c, getExport(t, c, export.Name), servingVolume(), rec); err != nil {
		t.Fatalf("err = %v, want nil once drained", err)
	}
	if cond := drainCond(t, getExport(t, c, export.Name)); cond.Reason != drainReasonDrained {
		t.Fatalf("reason = %q, want %q", cond.Reason, drainReasonDrained)
	}
	expectEvent(t, events, "Normal ActivationDrainComplete")

	if err := awaitActivationDrain(context.Background(), c, getExport(t, c, export.Name), servingVolume(), rec); err != nil {
		t.Fatalf("err = %v, want nil (idempotent)", err)
	}
	expectNoEvent(t, events)
}

// A client that never acks must not wedge the migration: past the deadline
// the waiter proceeds loudly, exactly once.
func TestHandoffTimeout(t *testing.T) {
	export := servingExport()
	export.Status.Conditions = []metav1t.Condition{{
		Type:               v1alpha1.NBDExportConditionDraining,
		Status:             metav1t.ConditionTrue,
		Reason:             drainReasonRequested,
		LastTransitionTime: metav1t.NewTime(time.Now().Add(-2 * ActivationHandoffTimeout)),
	}}
	c := handoffClient(export).Build()
	rec, events := newRecorder()

	if err := awaitActivationDrain(context.Background(), c, export, servingVolume(), rec); err != nil {
		t.Fatalf("err = %v, want nil after the deadline", err)
	}
	if cond := drainCond(t, getExport(t, c, export.Name)); cond.Reason != drainReasonTimedOut {
		t.Fatalf("reason = %q, want %q", cond.Reason, drainReasonTimedOut)
	}
	expectEvent(t, events, "Warning ActivationHandoffTimeout")

	if err := awaitActivationDrain(context.Background(), c, getExport(t, c, export.Name), servingVolume(), rec); err != nil {
		t.Fatalf("err = %v, want nil (idempotent)", err)
	}
	expectNoEvent(t, events)
}

// Retracting a drain that became unnecessary reopens the export for
// connections (the condition must stop reading as "draining").
func TestHandoffCancel(t *testing.T) {
	export := servingExport()
	export.Status.Conditions = []metav1t.Condition{{
		Type:   v1alpha1.NBDExportConditionDraining,
		Status: metav1t.ConditionTrue,
		Reason: drainReasonRequested,
	}}
	c := handoffClient(export).Build()

	if err := cancelActivationDrain(context.Background(), c, export); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if err := awaitActivationDrain(context.Background(), c, getExport(t, c, export.Name), nil, nil); err == nil {
		// no drain in effect but still clients: awaitActivationDrain is only
		// ever called for exports that need to stop; it must (re-)request.
		t.Fatal("await after cancel should re-request")
	}
	if cond := drainCond(t, getExport(t, c, export.Name)); cond.Reason != drainReasonRequested {
		t.Fatalf("reason = %q, want a fresh %q", cond.Reason, drainReasonRequested)
	}

	// Cancelling twice, and cancelling an untouched export, are no-ops.
	if err := cancelActivationDrain(context.Background(), c, getExport(t, c, export.Name)); err != nil {
		t.Fatalf("second cancel: %v", err)
	}
	fresh := servingExport()
	if err := cancelActivationDrain(context.Background(), handoffClient(fresh).Build(), fresh); err != nil {
		t.Fatalf("cancel on untouched export: %v", err)
	}
}
