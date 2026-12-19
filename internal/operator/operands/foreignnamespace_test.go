// SPDX-License-Identifier: Apache-2.0

// Degradation tests for issue #497: a Forbidden on the install
// namespace's PSA labels means the namespace is NOT ours — the KSA-14
// RBAC pins namespaces get+patch to the two shipped install names
// (deploy/kubernetes/rbac/operand_bootstrap.yaml), #485 (OwnNamespace)
// makes any third name the normal OLM case, and a cluster PSA policy
// denies privileged label values the same 403 way.  A permanent
// verdict cannot be retried away, so the pass must degrade (one log
// line, one Warning event, the remaining ensure steps still deploy)
// instead of deadlocking the whole install in the 10 s retry loop.
// The pinned happy path — labels applied in kubusan-system — is pinned
// by TestReconcileCreatesOperands (envtest) and
// TestOrderPSALabelsBeforeDaemonSets.

package operands_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"kubusan.io/kubusan/internal/operator/operands"
)

// forbiddenNamespace answers like the platform does for a foreign
// namespace: a 403 on the namespaces resource itself, from the RBAC
// name pin or from the pod-security admission webhook.
func forbiddenNamespace(verb string) error {
	return apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, testNamespace,
		errors.New("user cannot "+verb+" namespaces"))
}

// isNamespaceGet reports the reconciler's own read of the install
// namespace (ensureNamespace reads it unstructured); everything else
// must pass through to the fake client.
func isNamespaceGet(obj client.Object) bool {
	u, ok := obj.(*unstructured.Unstructured)
	return ok && u.GetKind() == "Namespace"
}

// drainEvents returns what the fake recorder received.  The send into
// its buffered channel is synchronous, so everything Reconcile
// emitted is already there when it returned.
func drainEvents(rec *record.FakeRecorder) []string {
	var out []string
	for {
		select {
		case ev := <-rec.Events:
			out = append(out, ev)
		default:
			return out
		}
	}
}

// checkDegradedPass pins the documented degraded state of a pass on a
// foreign namespace: the pass itself succeeded, the workloads landed,
// and exactly one Warning event names the administrator's
// responsibility.
func checkDegradedPass(t *testing.T, err error, daemonSetsCreated int, cl client.Client, rec *record.FakeRecorder) {
	t.Helper()
	if err != nil {
		t.Fatalf("a Forbidden PSA step must degrade, not fail the pass: %v", err)
	}
	if daemonSetsCreated == 0 {
		t.Fatal("the Forbidden PSA step aborted the remaining ensure steps; the DaemonSets must still deploy")
	}
	ds := &unstructured.Unstructured{}
	ds.SetGroupVersionKind(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "DaemonSet"})
	if err := cl.Get(context.Background(),
		client.ObjectKey{Namespace: testNamespace, Name: "node-controller-manager"}, ds); err != nil {
		t.Errorf("node DaemonSet must converge on a foreign namespace: %v", err)
	}
	events := drainEvents(rec)
	if len(events) != 1 {
		t.Fatalf("degraded pass recorded %d events, want exactly one: %v", len(events), events)
	}
	const wantPrefix = "Warning ForeignInstallNamespace "
	if !strings.HasPrefix(events[0], wantPrefix) {
		t.Fatalf("event = %q, want prefix %q", events[0], wantPrefix)
	}
	for _, want := range []string{"foreign", "administrator's responsibility"} {
		if !strings.Contains(events[0], want) {
			t.Errorf("event %q must name the degraded contract (%q)", events[0], want)
		}
	}
}

// TestForeignNamespaceGetForbiddenDegrades models the exact live
// failure of issue #497: the KSA-14 name pin denies even READING the
// install namespace, so the operand used to retry every 10 s forever
// and no workload ever appeared.  The pass must now converge with the
// Warning event.
func TestForeignNamespaceGetForbiddenDegrades(t *testing.T) {
	ctx := context.Background()
	rec := record.NewFakeRecorder(32)
	daemonSetsCreated := 0
	cl := fake.NewClientBuilder().
		WithScheme(sccScheme(t)).
		WithObjects(&namespaceObject).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if isNamespaceGet(obj) {
					return forbiddenNamespace("get")
				}
				return c.Get(ctx, key, obj, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if isDaemonSet(obj) {
					daemonSetsCreated++
				}
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
	r := &operands.Reconciler{
		Client: cl, APIPresence: sccStub(), Namespace: testNamespace, Recorder: rec,
	}

	checkDegradedPass(t, r.Reconcile(ctx), daemonSetsCreated, cl, rec)
}

// TestForeignNamespacePatchForbiddenDegrades models the readable but
// unlabellable namespace: RBAC (or a pod-security admission webhook)
// denies the label Patch with 403.  Same degradation; the namespace
// provably keeps whatever label policy is its own.
func TestForeignNamespacePatchForbiddenDegrades(t *testing.T) {
	ctx := context.Background()
	rec := record.NewFakeRecorder(32)
	daemonSetsCreated := 0
	patchesDenied := 0
	cl := fake.NewClientBuilder().
		WithScheme(sccScheme(t)).
		WithObjects(&namespaceObject).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if isNamespaceGet(obj) {
					patchesDenied++
					return forbiddenNamespace("patch")
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if isDaemonSet(obj) {
					daemonSetsCreated++
				}
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
	r := &operands.Reconciler{
		Client: cl, APIPresence: sccStub(), Namespace: testNamespace, Recorder: rec,
	}

	checkDegradedPass(t, r.Reconcile(ctx), daemonSetsCreated, cl, rec)
	if patchesDenied == 0 {
		t.Fatal("the label patch was never attempted; the test proved nothing")
	}
	ns := &corev1.Namespace{}
	if err := cl.Get(ctx, client.ObjectKey{Name: testNamespace}, ns); err != nil {
		t.Fatal(err)
	}
	if len(ns.Labels) != 0 {
		t.Errorf("a denied patch must leave the namespace's label policy untouched, got %v", ns.Labels)
	}
}

// TestForeignNamespaceNilRecorderDegrades pins the degradation itself
// against the event wiring: a Reconciler built without a Recorder (the
// shape unit tests and any embedder use) must degrade just the same.
func TestForeignNamespaceNilRecorderDegrades(t *testing.T) {
	ctx := context.Background()
	cl := fake.NewClientBuilder().
		WithScheme(sccScheme(t)).
		WithObjects(&namespaceObject).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if isNamespaceGet(obj) {
					return forbiddenNamespace("get")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
	r := &operands.Reconciler{Client: cl, APIPresence: sccStub(), Namespace: testNamespace}

	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("a Forbidden PSA step must degrade with a nil Recorder too: %v", err)
	}
}

// TestNamespacePSATransientErrorStillAborts pins the other half of the
// classification: anything that is NOT a permanent 403 keeps the
// established behavior — the pass fails with the PSA message and
// retries early (Start's RetryInterval), because in OUR namespace the
// privileged pods really are admission-rejected until the labels
// stick, and marching on would hide that.
func TestNamespacePSATransientErrorStillAborts(t *testing.T) {
	ctx := context.Background()
	rec := record.NewFakeRecorder(32)
	daemonSetsCreated := 0
	transient := errors.New("connection reset")
	cl := fake.NewClientBuilder().
		WithScheme(sccScheme(t)).
		WithObjects(&namespaceObject).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if isNamespaceGet(obj) {
					return transient
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if isDaemonSet(obj) {
					daemonSetsCreated++
				}
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
	r := &operands.Reconciler{
		Client: cl, APIPresence: sccStub(), Namespace: testNamespace, Recorder: rec,
	}

	err := r.Reconcile(ctx)
	if err == nil {
		t.Fatal("a transient PSA error must still fail the pass (early retry), not degrade")
	}
	if !strings.Contains(err.Error(), "ensuring namespace") || !strings.Contains(err.Error(), transient.Error()) {
		t.Errorf("error = %v, want the PSA-label wrap of the transient cause", err)
	}
	if strings.Contains(err.Error(), "foreign") {
		t.Errorf("a transient error must not be classified foreign: %v", err)
	}
	if daemonSetsCreated != 0 {
		t.Errorf("the pass must abort before any workload on a transient PSA error, created %d DaemonSets", daemonSetsCreated)
	}
	if events := drainEvents(rec); len(events) != 0 {
		t.Errorf("a transient error must not raise the foreign-namespace event: %v", events)
	}
}
