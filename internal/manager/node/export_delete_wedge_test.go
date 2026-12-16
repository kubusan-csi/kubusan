// SPDX-License-Identifier: Apache-2.0

package node_test

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/node"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// Issue #448: a client entry whose node is healthy but holds no
// ESTABLISHED connection to the export can never send the
// DisconnectClient that releases the deletion wait (the workload that
// consumed the export died before it, or the CR was deleted out of
// band).  Past the grace the wire decides -- and the wire is stubbed
// here, exactly as the reconciler reads it in production.

// wiredNode is a Ready node advertising an InternalIP to match the
// (stubbed) wire against.
func wiredNode(name, ip string) *corev1.Node {
	n := readyNode(name, corev1.ConditionTrue)
	n.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}}
	return n
}

func wedgedExport(t *testing.T, name, client string) {
	t.Helper()
	export := &v1alpha1.NBDExport{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: config.Namespace, Finalizers: []string{config.Finalizer},
		},
		Spec: v1alpha1.NBDExportSpec{
			Host: nodeA, Export: "vol-" + name, Path: "/dev/vg0/thin-vol-" + name, SizeBytes: mib,
			Clients: []string{client},
		},
	}
	mustCreate(t, export)
	if err := apiClient.Delete(context.Background(), export); err != nil {
		t.Fatalf("delete %s: %v", name, err)
	}
}

func mustGetExport(t *testing.T, name string) *v1alpha1.NBDExport {
	t.Helper()
	got := &v1alpha1.NBDExport{}
	if err := apiClient.Get(context.Background(),
		types.NamespacedName{Name: name, Namespace: config.Namespace}, got); err != nil {
		t.Fatal(err)
	}
	return got
}

// reconcileExport returns the controller's wait signal alongside any
// error; StopExport fails without a qemu-storage-daemon socket, which
// is expected and irrelevant once the client bookkeeping is the point.
func reconcileExport(t *testing.T, r *node.NBDExportNodeReconciler, name string) ctrl.Result {
	t.Helper()
	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: name, Namespace: config.Namespace},
	})
	if err != nil {
		t.Logf("reconcile returned %v (expected without a QMP socket)", err)
	}
	return res
}

func TestNBDExportDeletionPrunesDisconnectedHealthyClient(t *testing.T) {
	fakeexec.New(t)

	wedgedExport(t, "exp-wedge", "node-wedge")
	mustCreate(t, wiredNode("node-wedge", "10.99.0.2"))

	r := &node.NBDExportNodeReconciler{
		Client: apiClient, Scheme: config.Scheme,
		WireClientIPs:     func() (map[string]bool, error) { return map[string]bool{}, nil },
		DeletionWireGrace: time.Nanosecond,
	}
	reconcileExport(t, r, "exp-wedge")

	got := mustGetExport(t, "exp-wedge")
	if len(got.Spec.Clients) != 0 {
		t.Errorf("clients = %v, want the wired-absent client pruned so the deletion finishes (issue #448)", got.Spec.Clients)
	}
}

func TestNBDExportDeletionKeepsWiredClient(t *testing.T) {
	fakeexec.New(t)

	wedgedExport(t, "exp-wired", "node-wired")
	mustCreate(t, wiredNode("node-wired", "10.99.0.3"))

	r := &node.NBDExportNodeReconciler{
		Client: apiClient, Scheme: config.Scheme,
		WireClientIPs:     func() (map[string]bool, error) { return map[string]bool{"10.99.0.3": true}, nil },
		DeletionWireGrace: time.Nanosecond,
	}
	res := reconcileExport(t, r, "exp-wired")

	if got := mustGetExport(t, "exp-wired"); len(got.Spec.Clients) != 1 {
		t.Errorf("clients = %v, want the client verifiably attached on the wire kept", got.Spec.Clients)
	}
	if res.RequeueAfter <= 0 {
		t.Errorf("RequeueAfter = %v, want the wait requeued without external events", res.RequeueAfter)
	}
	if !controllerutil.ContainsFinalizer(mustGetExport(t, "exp-wired"), config.Finalizer) {
		t.Error("finalizer must be kept while a wired client remains")
	}
}

// Fail closed: a node advertising no address cannot be matched against
// the wire, and "could not prove it away" must not become "removed".
func TestNBDExportDeletionKeepsUnmatchableClient(t *testing.T) {
	fakeexec.New(t)

	wedgedExport(t, "exp-unmatch", "node-unmatch")
	mustCreate(t, readyNode("node-unmatch", corev1.ConditionTrue)) // no addresses

	r := &node.NBDExportNodeReconciler{
		Client: apiClient, Scheme: config.Scheme,
		WireClientIPs:     func() (map[string]bool, error) { return map[string]bool{}, nil },
		DeletionWireGrace: time.Nanosecond,
	}
	reconcileExport(t, r, "exp-unmatch")

	if got := mustGetExport(t, "exp-unmatch"); len(got.Spec.Clients) != 1 {
		t.Errorf("clients = %v, want the unmatchable client kept (fail closed)", got.Spec.Clients)
	}
}

// Before the grace even an empty wire must not prune: the client's own
// controller may still be mid-detach and is entitled to its
// DisconnectClient (this is the pre-existing wait, asserted with the
// requeue the escalation added).
func TestNBDExportDeletionWaitsBeforeGrace(t *testing.T) {
	fakeexec.New(t)

	wedgedExport(t, "exp-early", "node-early")
	mustCreate(t, wiredNode("node-early", "10.99.0.4"))

	r := &node.NBDExportNodeReconciler{
		Client: apiClient, Scheme: config.Scheme,
		WireClientIPs: func() (map[string]bool, error) { return map[string]bool{}, nil },
	}
	res := reconcileExport(t, r, "exp-early")

	if got := mustGetExport(t, "exp-early"); len(got.Spec.Clients) != 1 {
		t.Errorf("clients = %v, want the wait held until the grace passes", got.Spec.Clients)
	}
	if res.RequeueAfter <= 0 {
		t.Errorf("RequeueAfter = %v, want the deadline escalation requeued", res.RequeueAfter)
	}
	if cond := meta.FindStatusCondition(mustGetExport(t, "exp-early").Status.Conditions,
		v1alpha1.NBDExportConditionAvailable); cond == nil || cond.Reason != "Deleting" {
		t.Errorf("Available = %+v, want False/Deleting", cond)
	}
}
