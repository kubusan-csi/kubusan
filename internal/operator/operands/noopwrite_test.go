// SPDX-License-Identifier: Apache-2.0

package operands_test

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"kubusan.io/kubusan/internal/operator/operands"
)

// --- issue #326: a pass writes the operands it changed, and nothing else

// countingClient counts the Create and Update calls that go through it.
// Counting calls is the only way to see a no-op write: the API server
// detects one itself and leaves the resourceVersion alone, so a
// resourceVersion assertion cannot tell "did not write" from "wrote
// nothing" — and the write is exactly the API and admission load this
// issue is about.
type countingClient struct {
	client.Client
	creates map[string]int
	updates map[string]int
}

func writeCounter(base client.Client) (counted client.Client, creates, updates map[string]int) {
	creates, updates = map[string]int{}, map[string]int{}
	return &countingClient{Client: base, creates: creates, updates: updates}, creates, updates
}

func objectKey(obj client.Object) string {
	return obj.GetObjectKind().GroupVersionKind().Kind + "/" + obj.GetName()
}

func (c *countingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	c.creates[objectKey(obj)]++
	return c.Client.Create(ctx, obj, opts...)
}

func (c *countingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	c.updates[objectKey(obj)]++
	return c.Client.Update(ctx, obj, opts...)
}

// operandFixtures is a small operand set in the shape the reconciler
// works on: a namespaced workload with nested content and numbers, a
// cluster-scoped RBAC object with a list, a service account.  They are
// parsed the way the embedded set is parsed, so the numbers arrive as
// the float64s a YAML parse produces while the client hands the stored
// objects back with the API server's number types — bridging that is
// part of what the comparison must do (see equality.go).
const operandFixtures = `apiVersion: v1
kind: ServiceAccount
metadata:
  name: fixture-workload
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: kubusan-node
rules:
- apiGroups: [""]
  resources: ["persistentvolumes"]
  verbs: ["get", "list"]
---
apiVersion: apps/v1
kind: DaemonSet
metadata:
  # Deliberately not node-controller-manager: that name is under the
  # lockd migration gate (see Reconcile), which is not what these tests
  # are about.
  name: fixture-workload
spec:
  selector:
    matchLabels:
      app.kubernetes.io/component: node-controller-manager
  template:
    metadata:
      labels:
        app.kubernetes.io/component: node-controller-manager
    spec:
      terminationGracePeriodSeconds: 30
      containers:
      - name: manager
        image: quay.io/kubusan/kubusan:v0.22.1
`

func wantOperands(t *testing.T) []*unstructured.Unstructured {
	t.Helper()
	docs := strings.Split(operandFixtures, "\n---\n")
	objs := make([]*unstructured.Unstructured, 0, len(docs))
	for _, doc := range docs {
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal([]byte(doc), obj); err != nil {
			t.Fatalf("parse operand fixture: %v", err)
		}
		objs = append(objs, obj)
	}
	if len(objs) != 3 {
		t.Fatalf("fixture holds %d operands, want 3", len(objs))
	}
	return objs
}

func reconcilerWith(cl client.Client, objs []*unstructured.Unstructured) *operands.Reconciler {
	return &operands.Reconciler{
		Client:      cl,
		APIPresence: stubPresence{byGroupVersion: map[string][]string{}},
		Namespace:   testNamespace,
		Manifests:   objs,
	}
}

var daemonSetGVK = schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "DaemonSet"}

// operand reads an object back the way the reconciler sees it: an
// unstructured map as the client hands it over, from the driver
// namespace every operand of these tests lives in.
func operand(t *testing.T, cl client.Client, gvk schema.GroupVersionKind, name string) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	if err := cl.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: name}, obj); err != nil {
		t.Fatalf("get %s %s/%s: %v", gvk.Kind, testNamespace, name, err)
	}
	return obj
}

// driftImage rewrites the first container image of a DaemonSet through
// cl, the way an administrator's hand or a stale object would.
func driftImage(t *testing.T, cl client.Client, name, image string) {
	t.Helper()
	ds := operand(t, cl, daemonSetGVK, name)
	containers, found, err := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "containers")
	if err != nil || !found || len(containers) == 0 {
		t.Fatalf("%s carries no containers (found=%v err=%v)", name, found, err)
	}
	containers[0].(map[string]any)["image"] = image
	if err := unstructured.SetNestedSlice(ds.Object, containers, "spec", "template", "spec", "containers"); err != nil {
		t.Fatal(err)
	}
	if err := cl.Update(context.Background(), ds); err != nil {
		t.Fatalf("drifting %s: %v", name, err)
	}
}

// liveImage reports the first container image of a DaemonSet.
func liveImage(t *testing.T, cl client.Client, name string) string {
	t.Helper()
	containers, _, _ := unstructured.NestedSlice(
		operand(t, cl, daemonSetGVK, name).Object,
		"spec", "template", "spec", "containers")
	if len(containers) == 0 {
		t.Fatalf("%s carries no containers", name)
	}
	img, _ := containers[0].(map[string]any)["image"].(string)
	return img
}

// TestReconcileSkipsNoOpWrites is the steady-state contract: after the
// pass that created everything, the next pass writes nothing at all —
// not even for the operand carrying an administrator's extra label,
// which the metadata merge keeps in the object the pass would send.
func TestReconcileSkipsNoOpWrites(t *testing.T) {
	ctx := context.Background()
	wanted := wantOperands(t)
	cl, creates, updates := writeCounter(fakeBuilder(t).Build())
	r := reconcilerWith(cl, wanted)

	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	if len(creates) != len(wanted) {
		t.Fatalf("first pass created %v, want one per operand", creates)
	}
	if len(updates) != 0 {
		t.Fatalf("first pass updated %v, want nothing", updates)
	}

	// An administrator labels one operand.  The merge keeps the label,
	// so the object the next pass would send equals the stored one:
	// nothing to write.
	ds := operand(t, cl, daemonSetGVK, "fixture-workload")
	labels := ds.GetLabels()
	labels["team"] = "storage"
	ds.SetLabels(labels)
	if err := cl.Update(ctx, ds); err != nil {
		t.Fatal(err)
	}
	clear(updates) // the administrator's write above is not the reconciler's

	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("steady-state pass: %v", err)
	}
	if len(updates) != 0 {
		t.Errorf("steady-state pass still wrote: %v", updates)
	}
	if got := operand(t, cl, daemonSetGVK, "fixture-workload"); got.GetLabels()["team"] != "storage" {
		t.Error("administrator label lost")
	}
}

// TestReconcileWritesDriftedOperand pins the other half of the same
// rule: the skip must never hide real drift, and it must leave the
// current operands alone while reverting it.
func TestReconcileWritesDriftedOperand(t *testing.T) {
	ctx := context.Background()
	wanted := wantOperands(t)
	cl, _, updates := writeCounter(fakeBuilder(t).Build())
	r := reconcilerWith(cl, wanted)
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("first pass: %v", err)
	}

	driftImage(t, cl, "fixture-workload", "example.com/admins-choice:v1")

	clear(updates)
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("pass after drift: %v", err)
	}
	for key, n := range updates {
		if key != "DaemonSet/fixture-workload" {
			t.Errorf("undrifted operand %s was written %d times", key, n)
		}
	}
	if got := updates["DaemonSet/fixture-workload"]; got != 1 {
		t.Errorf("drifted operand written %d times, want exactly 1", got)
	}
	if got := liveImage(t, cl, "fixture-workload"); got != "quay.io/kubusan/kubusan:v0.22.1" {
		t.Errorf("drift not reverted: image = %q", got)
	}

	// And it stays quiet afterwards.
	clear(updates)
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("pass after the revert: %v", err)
	}
	if len(updates) != 0 {
		t.Errorf("pass after the revert wrote: %v", updates)
	}
}

// --- the same contract against a real API server
//
// The fake client defaults nothing, so it cannot show the failure mode
// that matters: a stored operand carries the API server's defaulting
// (Service clusterIP and ipFamilies, DaemonSet updateStrategy and pod
// defaults, PriorityClass preemptionPolicy, CSIDriver fsGroupPolicy),
// none of it declared in the manifest.  A literal comparison would see
// a difference in every operand and write the whole set every pass —
// which is what happened before issue #326.
func TestReconcileWritesOnlyOnChangeAgainstAPIServer(t *testing.T) {
	ctx := context.Background()
	// Warm-up: whatever earlier tests of this shared API server left
	// behind converges here, outside the counted window.
	if err := newReconciler().Reconcile(ctx); err != nil {
		t.Fatalf("warm-up pass: %v", err)
	}
	markLockdCovered(t)
	if err := newReconciler().Reconcile(ctx); err != nil {
		t.Fatalf("converging pass: %v", err)
	}

	counted, _, updates := writeCounter(apiClient)
	// The live discovery client, so the API-gated operands (snapshot
	// class, NetworkPolicy) take part exactly as they do in production.
	r := &operands.Reconciler{Client: counted, APIPresence: apiPresence, Namespace: testNamespace}
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("steady-state pass: %v", err)
	}
	if len(updates) != 0 {
		t.Errorf("steady-state pass wrote %d operands: %v", len(updates), updates)
	}

	// The counter is not blind: drift one operand's image and exactly
	// that operand must be written, and reverted.
	driftImage(t, apiClient, "csi-node-plugin", "example.com/admins-choice:v1")
	clear(updates)
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("pass after drift: %v", err)
	}
	if got := updates["DaemonSet/csi-node-plugin"]; got != 1 {
		t.Errorf("drifted operand written %d times, want 1 (all writes: %v)", got, updates)
	}
	if got := liveImage(t, apiClient, "csi-node-plugin"); got == "example.com/admins-choice:v1" {
		t.Error("drift not reverted")
	}
}
