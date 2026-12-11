// SPDX-License-Identifier: Apache-2.0

// Tests for the lockd migration operand mechanics: the kubusan-lockd
// DaemonSet must cover the nodes BEFORE the node-controller-manager is
// created or updated toward its sidecar-free form (no lease-less
// window mid-migration), and the OnDelete lockd DaemonSet still gets
// its image bumps - rolled by the reconciler, one pod per pass.

package operands_test

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/internal/operator/operands"
)

// TestMigrationOrderLockdBeforeNode is the upgrade path from the
// sidecar form: a node-controller-manager already runs (with its
// lvmlockd sidecar and, in real life, activated volumes).  A pass must
// create the lockd operand and then DEFER touching the node DaemonSet
// until the lockd status reports coverage - otherwise the node pod
// rollout would drop the node's lease stack before its replacement
// answers.
func TestMigrationOrderLockdBeforeNode(t *testing.T) {
	ctx := context.Background()

	// Wipe anything a previous test left, then plant the OLD form: a
	// managed node DaemonSet whose template still carries the sidecar.
	for _, name := range []string{"kubusan-lockd", "node-controller-manager"} {
		_ = apiClient.Delete(ctx, &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{
			Namespace: testNamespace, Name: name,
		}})
	}
	for i := 0; i < 100; i++ {
		errLockd := apiClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: "kubusan-lockd"}, &appsv1.DaemonSet{})
		errNode := apiClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: "node-controller-manager"}, &appsv1.DaemonSet{})
		if apierrors.IsNotFound(errLockd) && apierrors.IsNotFound(errNode) {
			break
		}
	}
	old := &appsv1.DaemonSet{}
	old.SetNamespace(testNamespace)
	old.SetName("node-controller-manager")
	old.SetLabels(map[string]string{operands.ManagedLabel: operands.ManagedValue})
	old.Spec = appsv1.DaemonSetSpec{
		Selector: &metav1.LabelSelector{MatchLabels: map[string]string{
			"app.kubernetes.io/component": "node-controller-manager",
			"app.kubernetes.io/name":      "kubusan",
		}},
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
				"app.kubernetes.io/component": "node-controller-manager",
				"app.kubernetes.io/name":      "kubusan",
			}},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "manager", Image: "ghcr.io/kubusan-csi/kubusan:v0.17.0-beta"},
					{Name: "lvmlockd", Image: "ghcr.io/kubusan-csi/kubusan:v0.17.0-beta"},
				},
			},
		},
	}
	if err := apiClient.Create(ctx, old); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_ = apiClient.Delete(c, old)
		_ = apiClient.Delete(c, &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{
			Namespace: testNamespace, Name: "kubusan-lockd",
		}})
		// Wait them out: the next test's first pass must not see a
		// half-terminated old-form node DaemonSet and defer on it.
		for i := 0; i < 200; i++ {
			errLockd := apiClient.Get(c, client.ObjectKey{Namespace: testNamespace, Name: "kubusan-lockd"}, &appsv1.DaemonSet{})
			errNode := apiClient.Get(c, client.ObjectKey{Namespace: testNamespace, Name: "node-controller-manager"}, &appsv1.DaemonSet{})
			if apierrors.IsNotFound(errLockd) && apierrors.IsNotFound(errNode) {
				return
			}
		}
	})

	r := newReconciler()
	err := r.Reconcile(ctx)
	if err == nil || !strings.Contains(err.Error(), "kubusan-lockd") {
		t.Fatalf("expected the node DaemonSet to defer on the un-covered lockd, got %v", err)
	}

	// The lockd operand itself must exist (created before the gate is
	// reached), and the node DaemonSet must still be the old sidecar
	// form - untouched until coverage is proven.
	lockd := &appsv1.DaemonSet{}
	if err := apiClient.Get(ctx,
		client.ObjectKey{Namespace: testNamespace, Name: "kubusan-lockd"}, lockd); err != nil {
		t.Fatalf("kubusan-lockd was not created: %v", err)
	}
	if lockd.Spec.UpdateStrategy.Type != appsv1.OnDeleteDaemonSetStrategyType {
		t.Errorf("kubusan-lockd updateStrategy = %v, want OnDelete", lockd.Spec.UpdateStrategy.Type)
	}
	got := &appsv1.DaemonSet{}
	if err := apiClient.Get(ctx,
		client.ObjectKey{Namespace: testNamespace, Name: "node-controller-manager"}, got); err != nil {
		t.Fatal(err)
	}
	if !hasContainer(got, "lvmlockd") {
		t.Error("the node DaemonSet was updated despite the un-covered lockd")
	}

	// Now report coverage (envtest runs no DaemonSet controller) and
	// re-run: the migration completes - the sidecar is gone from the
	// node DaemonSet.
	markLockdCovered(t)
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("second pass with covered lockd: %v", err)
	}
	if err := apiClient.Get(ctx,
		client.ObjectKey{Namespace: testNamespace, Name: "node-controller-manager"}, got); err != nil {
		t.Fatal(err)
	}
	if hasContainer(got, "lvmlockd") {
		t.Error("migration completed but the node DaemonSet kept its sidecar")
	}
}

// TestLockdRolloutOnePodPerPass covers the planned-rollout step: the
// DaemonSet template carries a kubusan.io/lockd-template-hash stamp the
// operator derives from the template itself, DaemonSet pods inherit it,
// and the reconciler deletes exactly one pod that lacks the stamp per
// pass (deterministic order), never more, and none at all while more
// than one CURRENT-template pod is down (issue #278 narrowed the
// budget to exactly the replacements the rollout itself waits on -
// wedged old-template pods must not hold it).
func TestLockdRolloutOnePodPerPass(t *testing.T) {
	ctx := context.Background()

	cl := fake.NewClientBuilder().
		WithScheme(sccScheme(t)).
		WithStatusSubresource(&appsv1.DaemonSet{}).
		WithObjects(&namespaceObject).
		Build()
	r := &operands.Reconciler{
		Client:      cl,
		APIPresence: stubPresence{byGroupVersion: map[string][]string{"apps/v1": {"daemonsets"}}},
		Namespace:   testNamespace,
	}

	// Pass one: the node DaemonSet does not exist, so the migration gate
	// is exempt (fresh install) and the lockd operand lands - stamped
	// with its template hash.  Read the stamp and the selector back from
	// the object the operator actually wrote.
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("create pass: %v", err)
	}
	lockd := &unstructured.Unstructured{}
	lockd.SetGroupVersionKind(appsv1.SchemeGroupVersion.WithKind("DaemonSet"))
	if err := cl.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: "kubusan-lockd"}, lockd); err != nil {
		t.Fatal(err)
	}
	wanted, found, err := unstructured.NestedString(lockd.Object,
		"spec", "template", "metadata", "annotations", "kubusan.io/lockd-template-hash")
	if err != nil || !found || wanted == "" {
		t.Fatalf("operator did not stamp the lockd template hash: %q found=%v err=%v", wanted, found, err)
	}
	selectorLabels, _, err := unstructured.NestedStringMap(lockd.Object,
		"spec", "selector", "matchLabels")
	if err != nil {
		t.Fatal(err)
	}

	mustStatus := func(unavailable int32) {
		t.Helper()
		fresh := &appsv1.DaemonSet{}
		if err := cl.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: "kubusan-lockd"}, fresh); err != nil {
			t.Fatal(err)
		}
		fresh.Status = appsv1.DaemonSetStatus{
			ObservedGeneration:     fresh.Generation,
			DesiredNumberScheduled: 3,
			NumberReady:            3 - unavailable,
			NumberUnavailable:      unavailable,
		}
		if err := cl.Status().Update(ctx, fresh); err != nil {
			t.Fatal(err)
		}
	}
	// A DaemonSet controller copies template annotations onto its pods;
	// envtest/fake runs none, so plant them the way one would:
	//   x1, x2  built from an older template (stale or absent stamp)
	//   x3      built from the current one
	// The regular rollout shape has the old pods still READY (image
	// bump on a live fleet), so the budget (issue #278) starts free.
	plant := func(name, hash string, ready bool) {
		pod := &corev1.Pod{}
		pod.SetNamespace(testNamespace)
		pod.SetName(name)
		pod.SetLabels(selectorLabels)
		if hash != "" {
			pod.SetAnnotations(map[string]string{"kubusan.io/lockd-template-hash": hash})
		}
		pod.Spec = corev1.PodSpec{Containers: []corev1.Container{{Name: "lockd", Image: "x"}}}
		if ready {
			pod.Status.Conditions = []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			}
		}
		if err := cl.Create(ctx, pod); err != nil {
			t.Fatal(err)
		}
	}
	plant("kubusan-lockd-x1", "0123456789abcdef", true)
	plant("kubusan-lockd-x2", "", true)
	plant("kubusan-lockd-x3", wanted, true)
	mustStatus(0)

	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("rollout pass: %v", err)
	}
	if podExists(t, cl, "kubusan-lockd-x1") {
		t.Error("the oldest un-stamped pod must be deleted first")
	}
	if !podExists(t, cl, "kubusan-lockd-x2") {
		t.Error("the rollout must delete at most ONE pod per pass")
	}
	if !podExists(t, cl, "kubusan-lockd-x3") {
		t.Error("current-template pods must never be deleted")
	}

	// Budget exhausted on CURRENT-template pods: two replacements that
	// carry the wanted stamp are down - stand down without touching
	// anything (issue #278 counts exactly these).  Plant them, pause,
	// remove them.  Wedged old pods (x2) are still present and the
	// DaemonSet status still reports them, yet the pause here is the
	// current-template count doing its work.
	unready := func(name string) {
		pod := &corev1.Pod{}
		pod.SetNamespace(testNamespace)
		pod.SetName(name)
		pod.SetLabels(selectorLabels)
		pod.SetAnnotations(map[string]string{"kubusan.io/lockd-template-hash": wanted})
		pod.Spec = corev1.PodSpec{Containers: []corev1.Container{{Name: "lockd", Image: "x"}}}
		if err := cl.Create(ctx, pod); err != nil {
			t.Fatal(err)
		}
	}
	unready("kubusan-lockd-y1")
	unready("kubusan-lockd-y2")
	mustStatus(2)
	if err := r.Reconcile(ctx); err != nil && !strings.Contains(err.Error(), "kubusan-lockd") {
		t.Fatalf("paused rollout pass: %v", err)
	}
	if !podExists(t, cl, "kubusan-lockd-x2") {
		t.Error("the rollout must not delete while current-template pods fill the budget")
	}
	for _, name := range []string{"kubusan-lockd-y1", "kubusan-lockd-y2"} {
		pod := &corev1.Pod{}
		pod.SetNamespace(testNamespace)
		pod.SetName(name)
		if err := cl.Delete(ctx, pod); err != nil {
			t.Fatal(err)
		}
	}

	// Stamp converges (the replacement pod came up from the current
	// template): nothing left to delete, stable pass.
	x2 := &corev1.Pod{}
	if err := cl.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: "kubusan-lockd-x2"}, x2); err != nil {
		t.Fatal(err)
	}
	x2.SetAnnotations(map[string]string{"kubusan.io/lockd-template-hash": wanted})
	if err := cl.Update(ctx, x2); err != nil {
		t.Fatal(err)
	}
	mustStatus(0)
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("converged rollout pass: %v", err)
	}
	if !podExists(t, cl, "kubusan-lockd-x2") {
		t.Error("no deletion allowed once every pod carries the current stamp")
	}
}

// TestLockdRolloutIgnoresWedgedOldPods is the issue-#278 regression:
// a bundle shipped an image tag that did not exist, so the OLD-revision
// pods (still on the previous template) were all wedged on image pulls
// and the DaemonSet status reported them unavailable.  The old budget
// read that status and stood down forever - yet deleting exactly those
// wedged pods IS the recovery.  The walk must advance node by node
// while the current-template replacement stays ready.
func TestLockdRolloutIgnoresWedgedOldPods(t *testing.T) {
	ctx := context.Background()

	cl := fake.NewClientBuilder().
		WithScheme(sccScheme(t)).
		WithStatusSubresource(&appsv1.DaemonSet{}).
		WithObjects(&namespaceObject).
		Build()
	r := &operands.Reconciler{
		Client:      cl,
		APIPresence: stubPresence{byGroupVersion: map[string][]string{"apps/v1": {"daemonsets"}}},
		Namespace:   testNamespace,
	}
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("fresh-install pass: %v", err)
	}

	// Read the wanted stamp back the way the walk derives it.
	lockd := &unstructured.Unstructured{}
	lockd.SetGroupVersionKind(appsv1.SchemeGroupVersion.WithKind("DaemonSet"))
	if err := cl.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: "kubusan-lockd"}, lockd); err != nil {
		t.Fatal(err)
	}
	wanted, found, err := unstructured.NestedString(lockd.Object,
		"spec", "template", "metadata", "annotations", "kubusan.io/lockd-template-hash")
	if err != nil || !found || wanted == "" {
		t.Fatalf("operator did not stamp the lockd template hash: %q found=%v err=%v", wanted, found, err)
	}
	selectorLabels, _, err := unstructured.NestedStringMap(lockd.Object,
		"spec", "selector", "matchLabels")
	if err != nil {
		t.Fatal(err)
	}

	// The ocp4bm shape: two OLD pods wedged (no Ready condition = the
	// pull never completes), one CURRENT replacement ready.
	plant := func(name, hash string, ready bool) {
		pod := &corev1.Pod{}
		pod.SetNamespace(testNamespace)
		pod.SetName(name)
		pod.SetLabels(selectorLabels)
		if hash != "" {
			pod.SetAnnotations(map[string]string{"kubusan.io/lockd-template-hash": hash})
		}
		pod.Spec = corev1.PodSpec{Containers: []corev1.Container{{Name: "lockd", Image: "x"}}}
		if ready {
			pod.Status.Conditions = []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			}
		}
		if err := cl.Create(ctx, pod); err != nil {
			t.Fatal(err)
		}
	}
	plant("kubusan-lockd-w1", "0123456789abcdef", false)
	plant("kubusan-lockd-w2", "0123456789abcdef", false)
	plant("kubusan-lockd-n3", wanted, true)

	// The DaemonSet status as a real controller would report it with
	// both wedged pods pending.
	fresh := &appsv1.DaemonSet{}
	if err := cl.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: "kubusan-lockd"}, fresh); err != nil {
		t.Fatal(err)
	}
	fresh.Status = appsv1.DaemonSetStatus{
		ObservedGeneration:     fresh.Generation,
		DesiredNumberScheduled: 3,
		NumberReady:            1,
		NumberUnavailable:      2,
	}
	if err := cl.Status().Update(ctx, fresh); err != nil {
		t.Fatal(err)
	}

	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("rollout pass with wedged old pods: %v", err)
	}
	if podExists(t, cl, "kubusan-lockd-w1") {
		t.Error("wedged old-template pods must not hold the rollout budget (issue #278)")
	}
	if !podExists(t, cl, "kubusan-lockd-w2") {
		t.Error("the rollout must still delete at most ONE pod per pass")
	}
	if !podExists(t, cl, "kubusan-lockd-n3") {
		t.Error("current-template pods must never be deleted")
	}
}

func podExists(t *testing.T, cl client.Client, name string) bool {
	t.Helper()
	err := cl.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: name}, &corev1.Pod{})
	return err == nil
}

func hasContainer(ds *appsv1.DaemonSet, name string) bool {
	for _, c := range ds.Spec.Template.Spec.Containers {
		if c.Name == name {
			return true
		}
	}
	return false
}

// stubPresence (the API-presence fixture) lives with the other shared
// fixtures in suite_test.go.
