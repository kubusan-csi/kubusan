// SPDX-License-Identifier: Apache-2.0

// Tests for explicit field retirement (issue #556): a field an earlier
// release declared and the current release annotates away with
// kubusan.io/retired-fields must be pruned by the next pass — not
// left on the live object until some unrelated drift forces a write.

package operands_test

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/internal/operator/operands"
)

// widgetGVK is a deliberately minimal cluster-scoped operand kind,
// served by the fake client through the same unstructured-type
// registration trick as the SCC tests: retirement is a property of
// the generic apply path, so pinning it needs no real CRD.
var widgetGVK = schema.GroupVersionKind{
	Group: "test.kubusan.io", Version: "v1", Kind: "Widget",
}

func widgetScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	scheme.AddKnownTypeWithName(widgetGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{
		Group: widgetGVK.Group, Version: widgetGVK.Version, Kind: widgetGVK.Kind + "List",
	}, &unstructured.UnstructuredList{})
	return scheme
}

// widget builds one operand of the given shape; release2 removes
// spec.legacyField and declares it retired.
func widget(release2 bool) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(widgetGVK)
	obj.SetName("fieldownership-widget")
	spec := map[string]any{
		"size":        int64(3),
		"legacyField": map[string]any{"from": "an earlier release"},
	}
	if release2 {
		delete(spec, "legacyField")
		obj.SetAnnotations(map[string]string{
			"kubusan.io/retired-fields": "spec.legacyField",
		})
	}
	if err := unstructured.SetNestedField(obj.Object, spec, "spec"); err != nil {
		panic(err)
	}
	return obj
}

func TestRetiredFieldPrunedDeterministically(t *testing.T) {
	ctx := context.Background()
	cl := fake.NewClientBuilder().
		WithScheme(widgetScheme(t)).
		WithObjects(&namespaceObject).
		Build()
	r1 := &operands.Reconciler{Client: cl, APIPresence: stubPresence{}, Namespace: testNamespace, Manifests: []*unstructured.Unstructured{widget(false)}}
	if err := r1.Reconcile(ctx); err != nil {
		t.Fatalf("pass on the old release's manifest: %v", err)
	}

	get := func() *unstructured.Unstructured {
		t.Helper()
		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(widgetGVK)
		if err := cl.Get(ctx, client.ObjectKey{Name: "fieldownership-widget"}, got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(get().Object, "spec", "legacyField"); !found {
		t.Fatal("the first pass did not create the operand as declared")
	}

	// The release boundary: the manifest drops spec.legacyField and
	// retires it explicitly. Without the retirement mechanism the
	// comparator cannot see the stale field (undeclared live data is
	// not drift), and it would survive until an unrelated write
	// replaced the whole object — non-deterministically per cluster.
	r2 := &operands.Reconciler{Client: cl, APIPresence: stubPresence{}, Namespace: testNamespace, Manifests: []*unstructured.Unstructured{widget(true)}}
	if err := r2.Reconcile(ctx); err != nil {
		t.Fatalf("pass on the retiring release: %v", err)
	}
	got := get()
	if _, found, _ := unstructured.NestedFieldNoCopy(got.Object, "spec", "legacyField"); found {
		t.Error("spec.legacyField survived the pass that retired it")
	}
	if size, found, _ := unstructured.NestedInt64(got.Object, "spec", "size"); !found || size != 3 {
		t.Errorf("spec.size = %d (found=%v), want the declared 3", size, found)
	}

	// Idempotent: the retired field stays absent without further
	// writes — and with no write, whatever an administrator adds
	// stays too (equality.go's untouched semantics).
	if err := unstructured.SetNestedField(got.Object, "admin edit", "spec", "adminField"); err != nil {
		t.Fatal(err)
	}
	if err := cl.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	rvBefore := get().GetResourceVersion()
	if err := r2.Reconcile(ctx); err != nil {
		t.Fatalf("third pass: %v", err)
	}
	after := get()
	if after.GetResourceVersion() != rvBefore {
		t.Errorf("the converged operand was rewritten again: resourceVersion %s -> %s", rvBefore, after.GetResourceVersion())
	}
	if v, _, _ := unstructured.NestedString(after.Object, "spec", "adminField"); v != "admin edit" {
		t.Errorf("a pass with nothing to do dropped the administrator's field (got %q)", v)
	}
}

// TestRetiredFieldMalformedAnnotationFails pins that a malformed
// retirement path is a loud pass error, not a silent skip: the
// manifests are generated content, so a typo must surface on every
// pass (and against a fixture in CI), never become an invisible
// absence of the retirement.
func TestRetiredFieldMalformedAnnotationFails(t *testing.T) {
	ctx := context.Background()
	bad := widget(true)
	bad.SetAnnotations(map[string]string{"kubusan.io/retired-fields": "spec..legacyField"})
	cl := fake.NewClientBuilder().
		WithScheme(widgetScheme(t)).
		WithObjects(&namespaceObject).
		Build()
	r := &operands.Reconciler{Client: cl, APIPresence: stubPresence{}, Namespace: testNamespace, Manifests: []*unstructured.Unstructured{bad}}
	err := r.Reconcile(ctx)
	if err == nil {
		t.Fatal("a malformed retired-fields annotation must fail the pass")
	}
	for _, want := range []string{"retired", "fieldownership-widget"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q must mention %q", err, want)
		}
	}
	// The operand must NOT have been created at all: the retirement
	// annotation is parsed before any write, so the failing pass
	// leaves the cluster exactly as it found it — a documented
	// contract, so a future reorder does not silently change what
	// "fails the pass" covers.
	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(widgetGVK)
	if err := cl.Get(ctx, client.ObjectKey{Name: "fieldownership-widget"}, got); !apierrors.IsNotFound(err) {
		t.Errorf("a failing retirement check must not leave a half-applied operand (get: %v)", err)
	}
}
