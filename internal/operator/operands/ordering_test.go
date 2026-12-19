// SPDX-License-Identifier: Apache-2.0

// Ordering tests for the self-service install guarantee (docs/5-operator.md
// Prerequisite 2): the reconciler itself runs in the operator's restricted
// pod, so the ONLY thing standing between an unlabeled namespace and
// admission-rejected privileged operand pods is the order of one pass —
// namespace PSA labels first, workloads second.

package operands_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"kubusan.io/kubusan/internal/operator/operands"
)

// isDaemonSet matches the untyped objects the reconciler applies
// through both typed and unstructured paths.
func isDaemonSet(obj client.Object) bool {
	if obj.GetObjectKind().GroupVersionKind().Kind == "DaemonSet" {
		return true
	}
	u, ok := obj.(*unstructured.Unstructured)
	return ok && u.GetKind() == "DaemonSet"
}

// TestOrderPSALabelsBeforeDaemonSets intercepts every DaemonSet create and
// reads the namespace through the same client at that instant: if the
// privileged enforce label is not on it yet, the cold-start guarantee is
// broken and an operator-created pod could be rejected by PSA admission.
func TestOrderPSALabelsBeforeDaemonSets(t *testing.T) {
	ctx := context.Background()
	ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}} // deliberately unlabeled
	daemonSetsSeen := 0
	cl := fake.NewClientBuilder().
		WithScheme(sccScheme(t)).
		WithObjects(&ns).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if isDaemonSet(obj) {
					got := &corev1.Namespace{}
					if err := c.Get(ctx, client.ObjectKey{Name: testNamespace}, got); err != nil {
						return err
					}
					daemonSetsSeen++
					if got.Labels["pod-security.kubernetes.io/enforce"] != "privileged" {
						return fmt.Errorf("DaemonSet %q created before the namespace carried the privileged PSA labels", obj.GetName())
					}
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()
	r := &operands.Reconciler{Client: cl, APIPresence: sccStub(), Namespace: testNamespace}

	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("pass: %v", err)
	}
	if daemonSetsSeen == 0 {
		t.Fatal("no DaemonSet create was intercepted; the test proved nothing")
	}
}

// TestOrderPriorityClassBeforeDaemonSets pins the PriorityClass half
// of the apply order: the node DaemonSet pod templates
// reference kubusan-node-critical, and pods rejected for a missing
// priority class would leave the node without storage until a later
// pass — so the class must be applied before any DaemonSet is.
func TestOrderPriorityClassBeforeDaemonSets(t *testing.T) {
	ctx := context.Background()
	ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}}
	daemonSetsSeen := 0
	cl := fake.NewClientBuilder().
		WithScheme(sccScheme(t)).
		WithObjects(&ns, sccObject()).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if isDaemonSet(obj) {
					pc := &schedulingv1.PriorityClass{}
					if err := c.Get(ctx, client.ObjectKey{Name: "kubusan-node-critical"}, pc); err != nil {
						return fmt.Errorf("DaemonSet %q created before the PriorityClass existed: %w",
							obj.GetName(), err)
					}
					daemonSetsSeen++
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()
	r := &operands.Reconciler{Client: cl, APIPresence: sccStub(), Namespace: testNamespace}

	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("pass: %v", err)
	}
	if daemonSetsSeen == 0 {
		t.Fatal("no DaemonSet create was intercepted; the test proved nothing")
	}
}

// TestNamespaceLabelsVetoedByPolicy simulates a cluster-policy webhook that
// lets the label patch succeed but strips the labels again (or refuses to
// show them): the pass must fail with a message that names the cluster
// policy — not march on into admission-rejected operand pods — and must
// not create a single workload.
func TestNamespaceLabelsVetoedByPolicy(t *testing.T) {
	ctx := context.Background()
	ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}}
	workloadsCreated := 0
	cl := fake.NewClientBuilder().
		WithScheme(sccScheme(t)).
		WithObjects(&ns).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := c.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if u, ok := obj.(*unstructured.Unstructured); ok && u.GetKind() == "Namespace" {
					labels := u.GetLabels()
					for k := range labels {
						if strings.HasPrefix(k, "pod-security.kubernetes.io/") {
							delete(labels, k)
						}
					}
					u.SetLabels(labels)
				}
				return nil
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if isDaemonSet(obj) {
					workloadsCreated++
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()
	r := &operands.Reconciler{Client: cl, APIPresence: sccStub(), Namespace: testNamespace}

	err := r.Reconcile(ctx)
	if err == nil {
		t.Fatal("a namespace that never shows the privileged labels must fail the pass")
	}
	for _, want := range []string{"did not accept label", "cluster policy"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q must mention %q", err, want)
		}
	}
	if workloadsCreated != 0 {
		t.Errorf("%d workloads created despite the vetoed labels", workloadsCreated)
	}
}

// TestCSVServiceAccountsNotGrantedNodeSCC pins the least-privilege
// decision of the self-service install: only the two node workloads are
// granted. Granting the operator's or the CSI controller's service
// account would make SCC admission prefer the privileged SCC for their
// pods and hollow out the restricted-boot proof.
func TestCSVServiceAccountsNotGrantedNodeSCC(t *testing.T) {
	ctx := context.Background()
	cl := fake.NewClientBuilder().
		WithScheme(sccScheme(t)).
		WithObjects(&namespaceObject, sccObject()).
		Build()
	r := &operands.Reconciler{Client: cl, APIPresence: sccStub(), Namespace: testNamespace}
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("pass: %v", err)
	}

	scc := sccObject()
	if err := cl.Get(ctx, client.ObjectKey{Name: "kubusan-node"}, scc); err != nil {
		t.Fatal(err)
	}
	users, _, err := unstructured.NestedStringSlice(scc.Object, "users")
	if err != nil {
		t.Fatal(err)
	}
	for _, sa := range []string{"cluster-controller-manager", "csi-controller-plugin"} {
		principal := "system:serviceaccount:" + testNamespace + ":" + sa
		for _, u := range users {
			if u == principal {
				t.Errorf("kubusan-node SCC users contains %q; CSV pods must not be granted", principal)
			}
		}
	}
}
