// SPDX-License-Identifier: Apache-2.0

package operands_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"kubusan.io/kubusan/internal/operator/operands"
)

const testNamespace = "kubusan-system"

// qsdEnvValue returns the plain-string value of an environment
// variable on an unstructured container map, or "" when absent.
func qsdEnvValue(container map[string]any, name string) string {
	env, _, _ := unstructured.NestedSlice(container, "env")
	for _, e := range env {
		m, ok := e.(map[string]any)
		if !ok {
			continue
		}
		if m["name"] == name {
			v, _ := m["value"].(string)
			return v
		}
	}
	return ""
}

// checkNBDContainment pins the containment policy of the embedded set
// (issue #317): it must select the node workloads and its ingress
// must keep the host-network allow, so a kustomize label drift or an
// accidental rewrite of the rules fails here, not on an enforcing CNI.
func checkNBDContainment(t *testing.T, objs []*unstructured.Unstructured) {
	t.Helper()
	for _, o := range objs {
		if o.GetKind() != "NetworkPolicy" {
			continue
		}
		sel, _, err := unstructured.NestedStringMap(o.Object, "spec", "podSelector", "matchLabels")
		if err != nil || sel["app.kubernetes.io/component"] != "node-controller-manager" {
			t.Errorf("%s: podSelector = %v, want it to select node-controller-manager",
				o.GetName(), sel)
		}
		raw, found, err := unstructured.NestedSlice(o.Object, "spec", "ingress")
		if err != nil || !found || len(raw) == 0 {
			t.Fatalf("%s: spec.ingress missing; the default must allow host-origin traffic", o.GetName())
		}
		if !strings.Contains(fmt.Sprint(raw), "policy-group.network.openshift.io/host-network") {
			t.Errorf("%s: ingress rules lost the host-network namespace selector: %v",
				o.GetName(), raw)
		}
	}
}

// checkNBDConnectionBound pins that the qemu-storage-daemon sidecar
// never listens with max-connections=0 again (issue #317): the
// shipped operand routes the bound through the KUBUSAN_NBD_MAX_CONNECTIONS
// knob and the knob carries the bounded default.
func checkNBDConnectionBound(t *testing.T, objs []*unstructured.Unstructured) {
	t.Helper()
	for _, o := range objs {
		if o.GetKind() != "DaemonSet" || o.GetName() != "node-controller-manager" {
			continue
		}
		initContainers, _, err := unstructured.NestedSlice(
			o.Object, "spec", "template", "spec", "initContainers")
		if err != nil {
			t.Fatalf("%s: initContainers: %v", o.GetName(), err)
		}
		var found bool
		for _, ic := range initContainers {
			c, ok := ic.(map[string]any)
			if !ok || c["name"] != "qemu-storage-daemon" {
				continue
			}
			found = true
			if !strings.Contains(fmt.Sprint(c["command"]), "max-connections=$(KUBUSAN_NBD_MAX_CONNECTIONS)") {
				t.Errorf("qemu-storage-daemon: --nbd-server must route max-connections through the knob, got %v",
					c["command"])
			}
			if got := qsdEnvValue(c, "KUBUSAN_NBD_MAX_CONNECTIONS"); got != "1024" {
				t.Errorf("qemu-storage-daemon: KUBUSAN_NBD_MAX_CONNECTIONS = %q, want the bounded default 1024", got)
			}
		}
		if !found {
			t.Errorf("node-controller-manager lost its qemu-storage-daemon sidecar")
		}
	}
}

var namespaceObject = corev1.Namespace{
	ObjectMeta: metav1.ObjectMeta{Name: testNamespace},
}

// TestManifestSetSanity pins the embedded set on top of the generated
// file: the kinds an OLM install needs must be in there, with the release
// image and — the ocp4bm regression this whole wave guards against — the
// dedicated kubusan-lockd DaemonSet (OnDelete, its own pod,
// no sidecar left in node-controller-manager).
func TestManifestSetSanity(t *testing.T) {
	objs, err := operands.Manifests()
	if err != nil {
		t.Fatalf("Manifests(): %v", err)
	}
	kinds := map[string]int{}
	for _, o := range objs {
		kinds[o.GetKind()]++
		if ns := o.GetNamespace(); ns != "" {
			t.Errorf("%s/%s carries namespace %q; the reconciler assigns it",
				o.GetKind(), o.GetName(), ns)
		}
	}
	for kind, want := range map[string]int{
		"DaemonSet":           3,
		"CSIDriver":           1,
		"VolumeSnapshotClass": 1,
		"ClusterRole":         1,
		"PriorityClass":       1,
		// NBD containment default (issue #317): shipped as an operand
		// so the OLM path installs it exactly like the kustomize path.
		"NetworkPolicy": 1,
	} {
		if kinds[kind] != want {
			t.Errorf("embedded set has %d %s, want %d", kinds[kind], kind, want)
		}
	}

	// The containment policy and the bounded NBD listener (issue #317),
	// extracted so the test's own pinning stays readable.
	t.Run("nbd-containment", func(t *testing.T) {
		checkNBDContainment(t, objs)
	})
	t.Run("nbd-connection-bound", func(t *testing.T) {
		checkNBDConnectionBound(t, objs)
	})

	for _, o := range objs {
		if o.GetKind() != "DaemonSet" {
			continue
		}
		podSpec, _, err := unstructured.NestedMap(o.Object, "spec", "template", "spec")
		if err != nil {
			t.Fatalf("%s: spec.template.spec: %v", o.GetName(), err)
		}
		// Every node workload must ride the dedicated PriorityClass
		// (system-node-critical is kube-system-only).
		if pc, _, _ := unstructured.NestedString(podSpec, "priorityClassName"); pc != "kubusan-node-critical" {
			t.Errorf("%s: priorityClassName = %q, want kubusan-node-critical",
				o.GetName(), pc)
		}
		containers, _, _ := unstructured.NestedSlice(podSpec, "containers")
		var images, names []string
		for _, c := range containers {
			cm := c.(map[string]any)
			images = append(images, cm["image"].(string))
			names = append(names, cm["name"].(string))
		}
		hasDriver := slices.ContainsFunc(images,
			func(i string) bool { return strings.HasPrefix(i, "ghcr.io/kubusan-csi/kubusan:") })
		if !hasDriver {
			t.Errorf("%s: no kubusan driver image in %v", o.GetName(), images)
		}
		switch o.GetName() {
		case "node-controller-manager":
			if slices.Contains(names, "lvmlockd") {
				t.Errorf("node-controller-manager still carries the lvmlockd sidecar: containers %v", names)
			}
		case "kubusan-lockd":
			if !slices.Contains(names, "lockd") {
				t.Errorf("kubusan-lockd lost its lockd container: containers %v", names)
			}
			if strategy, _, _ := unstructured.NestedString(o.Object, "spec", "updateStrategy", "type"); strategy != "OnDelete" {
				t.Errorf("kubusan-lockd updateStrategy = %q, want OnDelete (planned lock-stack restarts only)", strategy)
			}
			if hn, _, _ := unstructured.NestedBool(podSpec, "hostNetwork"); !hn {
				t.Error("kubusan-lockd must run hostNetwork (the lock daemon must live in the host's network namespace)")
			}
			if hp, _, _ := unstructured.NestedBool(podSpec, "hostPID"); !hp {
				t.Error("kubusan-lockd must run hostPID (foreign-daemon classification, nsenter lease re-acquisition)")
			}
			// An OOM limit on the lock stack is a chain
			// the node falls down - requests only, NO limits.
			for _, c := range containers {
				cm := c.(map[string]any)
				if resources, ok := cm["resources"].(map[string]any); ok {
					if _, hasLimits := resources["limits"]; hasLimits {
						t.Errorf("kubusan-lockd container %v carries resource limits; the lock stack must not be OOM-killable by its own limit", cm["name"])
					}
				}
			}
		}
	}
}

// markLockdCovered writes a healthy DaemonSet status onto the embedded
// kubusan-lockd operand (envtest runs no DaemonSet controller, so
// nobody else would): the migration gate and the rollout step read
// exactly these fields. A no-op when the operand is not in the cluster
// (the fresh-install path the gate deliberately exempts).
func markLockdCovered(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	ds := &appsv1.DaemonSet{}
	if err := apiClient.Get(ctx,
		client.ObjectKey{Namespace: testNamespace, Name: "kubusan-lockd"}, ds); err != nil {
		if apierrors.IsNotFound(err) {
			return
		}
		t.Fatal(err)
	}
	ds.Status = appsv1.DaemonSetStatus{
		ObservedGeneration:     ds.Generation,
		DesiredNumberScheduled: 1,
		NumberReady:            1,
		NumberAvailable:        1,
		UpdatedNumberScheduled: 1,
	}
	if err := apiClient.Status().Update(ctx, ds); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileCreatesOperands(t *testing.T) {
	ctx := context.Background()
	if err := newReconciler().Reconcile(ctx); err != nil {
		t.Fatalf("first pass: %v", err)
	}

	ns := &corev1.Namespace{}
	if err := apiClient.Get(ctx, client.ObjectKey{Name: testNamespace}, ns); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"enforce", "audit", "warn"} {
		if got := ns.Labels["pod-security.kubernetes.io/"+mode]; got != "privileged" {
			t.Errorf("namespace label pod-security.kubernetes.io/%s = %q, want privileged", mode, got)
		}
	}

	csiDriver := &storagev1.CSIDriver{}
	if err := apiClient.Get(ctx, client.ObjectKey{Name: "kubusan.io"}, csiDriver); err != nil {
		t.Errorf("CSIDriver: %v", err)
	}
	if csiDriver.Labels[operands.ManagedLabel] != operands.ManagedValue {
		t.Error("CSIDriver lacks the managed marker")
	}

	cr := &rbacv1.ClusterRole{}
	if err := apiClient.Get(ctx, client.ObjectKey{Name: "aggregate-kubusan-view"}, cr); err != nil {
		t.Errorf("aggregate ClusterRole: %v", err)
	}
	if cr.Labels["rbac.authorization.k8s.io/aggregate-to-view"] != operands.ManagedValue {
		t.Error("aggregate ClusterRole lost its aggregation label")
	}
	if cr.Labels[operands.ManagedLabel] != operands.ManagedValue {
		t.Error("aggregate ClusterRole lacks the managed marker")
	}

	for _, name := range []string{"csi-node-plugin", "kubusan-lockd", "node-controller-manager"} {
		ds := &appsv1.DaemonSet{}
		if err := apiClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: name}, ds); err != nil {
			t.Errorf("DaemonSet %s: %v", name, err)
		}
		if ds.Labels[operands.ManagedLabel] != operands.ManagedValue {
			t.Errorf("DaemonSet %s lacks the managed marker", name)
		}
	}
	// Report the lockd DaemonSet covered (envtest has no DaemonSet
	// controller), so the migration gate lets the node-side operands
	// through in every later pass of every later test too.
	markLockdCovered(t)

	// envtest serves volumesnapshotclasses (testdata CRD), so the class
	// must have been created for real.
	vsc := &unstructured.Unstructured{}
	vsc.SetGroupVersionKind(schema.GroupVersionKind{
		Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotClass",
	})
	if err := apiClient.Get(ctx, client.ObjectKey{Name: "kubusan.io"}, vsc); err != nil {
		t.Errorf("VolumeSnapshotClass: %v", err)
	}

	// No OpenShift SCC API here: the pass must simply skip that step.
	if _, err := apiPresence.ServerResourcesForGroupVersion("security.openshift.io/v1"); err == nil {
		t.Skip("cluster unexpectedly serves security.openshift.io/v1")
	}
}

func TestReconcileIdempotent(t *testing.T) {
	ctx := context.Background()
	r := newReconciler()
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	markLockdCovered(t)
	dsBefore := &appsv1.DaemonSet{}
	if err := apiClient.Get(ctx,
		client.ObjectKey{Namespace: testNamespace, Name: "csi-node-plugin"}, dsBefore); err != nil {
		t.Fatal(err)
	}
	nsBefore := &corev1.Namespace{}
	if err := apiClient.Get(ctx, client.ObjectKey{Name: testNamespace}, nsBefore); err != nil {
		t.Fatal(err)
	}

	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("second pass: %v", err)
	}

	dsAfter := &appsv1.DaemonSet{}
	if err := apiClient.Get(ctx,
		client.ObjectKey{Namespace: testNamespace, Name: "csi-node-plugin"}, dsAfter); err != nil {
		t.Fatal(err)
	}
	if dsAfter.ResourceVersion != dsBefore.ResourceVersion {
		t.Errorf("second pass rewrote the DaemonSet: resourceVersion %s -> %s",
			dsBefore.ResourceVersion, dsAfter.ResourceVersion)
	}
	nsAfter := &corev1.Namespace{}
	if err := apiClient.Get(ctx, client.ObjectKey{Name: testNamespace}, nsAfter); err != nil {
		t.Fatal(err)
	}
	if nsAfter.ResourceVersion != nsBefore.ResourceVersion {
		t.Errorf("second pass rewrote the namespace: resourceVersion %s -> %s",
			nsBefore.ResourceVersion, nsAfter.ResourceVersion)
	}
}

// TestSkipsUnmanagedExisting implements the adoption matrix: an existing
// DaemonSet without the marker (kustomize install or manual extras apply)
// keeps running untouched; the operator only fills what is missing.
func TestSkipsUnmanagedExisting(t *testing.T) {
	ctx := context.Background()
	markLockdCovered(t)
	// Tear down operands an earlier test may have created (shared envtest
	// API server), then plant an unmanaged DaemonSet.
	key := client.ObjectKey{Namespace: testNamespace, Name: "csi-node-plugin"}
	_ = apiClient.Delete(ctx, &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{
		Namespace: key.Namespace, Name: key.Name,
	}})
	for i := 0; i < 100; i++ {
		err := apiClient.Get(ctx, key, &appsv1.DaemonSet{})
		if apierrors.IsNotFound(err) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	ds := &appsv1.DaemonSet{}
	ds.SetNamespace(testNamespace)
	ds.SetName("csi-node-plugin")
	ds.Spec = appsv1.DaemonSetSpec{
		Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/component": "csi-node-plugin"}},
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app.kubernetes.io/component": "csi-node-plugin"}},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "csi-plugin", Image: "example.com/admins-choice:v1"}},
			},
		},
	}
	if err := apiClient.Create(ctx, ds); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = apiClient.Delete(context.Background(), ds)
	})

	if err := newReconciler().Reconcile(ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	got := &appsv1.DaemonSet{}
	if err := apiClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: "csi-node-plugin"}, got); err != nil {
		t.Fatal(err)
	}
	if img := got.Spec.Template.Spec.Containers[0].Image; img != "example.com/admins-choice:v1" {
		t.Errorf("operator overwrote an unmanaged DaemonSet (image %q)", img)
	}
	if _, stamped := got.Labels[operands.ManagedLabel]; stamped {
		t.Error("operator stamped the marker onto an object it does not own")
	}

	// The other operands must still have been created (missing → create).
	other := &appsv1.DaemonSet{}
	if err := apiClient.Get(ctx,
		client.ObjectKey{Namespace: testNamespace, Name: "node-controller-manager"}, other); err != nil {
		t.Errorf("node-controller-manager should have been created: %v", err)
	}
}

func TestVolumeSnapshotClassDeferred(t *testing.T) {
	ctx := context.Background()
	markLockdCovered(t)
	vsc := &unstructured.Unstructured{}
	vsc.SetGroupVersionKind(schema.GroupVersionKind{
		Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotClass",
	})
	vsc.SetName("kubusan.io")
	if err := apiClient.Delete(ctx, vsc); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	stub := stubPresence{byGroupVersion: map[string][]string{
		"apps/v1": {"daemonsets"},
	}}
	r := newReconciler()
	r.APIPresence = stub
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("reconcile with absent snapshot CRDs: %v", err)
	}
	err := apiClient.Get(ctx, client.ObjectKey{Name: "kubusan.io"}, vsc)
	if !apierrors.IsNotFound(err) {
		t.Errorf("VolumeSnapshotClass was created despite the absent CRD (err=%v)", err)
	}
	// The DaemonSets must still have converged — one absent optional API
	// must not block the rest of the pass.
	ds := &appsv1.DaemonSet{}
	if err := apiClient.Get(ctx,
		client.ObjectKey{Namespace: testNamespace, Name: "node-controller-manager"}, ds); err != nil {
		t.Errorf("DaemonSets should converge despite deferred VolumeSnapshotClass: %v", err)
	}
}

// --- OpenShift SCC path (fake client: envtest has no security.openshift.io)

func sccObject(users ...string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{
		Group: "security.openshift.io", Version: "v1", Kind: "SecurityContextConstraints",
	})
	obj.SetName("kubusan-node")
	if err := unstructured.SetNestedStringSlice(obj.Object, users, "users"); err != nil {
		panic(err)
	}
	return obj
}

func sccScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	// Register the unstructured SCC types so the fake client can serve
	// them without a vendored openshift/api dependency.
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{
		Group: "security.openshift.io", Version: "v1", Kind: "SecurityContextConstraints",
	}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{
		Group: "security.openshift.io", Version: "v1", Kind: "SecurityContextConstraintsList",
	}, &unstructured.UnstructuredList{})
	return scheme
}

func sccStub() stubPresence {
	return stubPresence{byGroupVersion: map[string][]string{
		"apps/v1":                  {"daemonsets"},
		"security.openshift.io/v1": {"securitycontextconstraints"},
	}}
}

// TestSCCLegacyGrantsRetired pins the single membership lifecycle of
// issue #556: the reconciler no longer ADDS principals to the SCC's
// users list (admission rides the scoped RBAC `use` rule, bound by
// both install paths before any workload pod), and RETIRES the
// entries earlier releases wrote — the two driver service accounts
// of the current install namespace AND of any older namespace (the
// old reconciler always wrote its then-current one, so a moved
// install's stale entries must retire too).  Every other principal is
// somebody else's record and survives.
func TestSCCLegacyGrantsRetired(t *testing.T) {
	ctx := context.Background()
	legacy := []string{
		"system:serviceaccount:" + testNamespace + ":node-controller-manager",
		"system:serviceaccount:" + testNamespace + ":csi-node-plugin",
		// the moved install: the SAME driver shape under the old
		// namespace name must not survive either.
		"system:serviceaccount:kubusan-storage:csi-node-plugin",
	}
	keep := []string{"system:serviceaccount:other:admin-added", "some-admin-user"}
	seed := append(append([]string{}, keep...), legacy...)
	scc := sccObject(seed...)
	scc.SetLabels(map[string]string{operands.ManagedLabel: operands.ManagedValue})
	cl := fake.NewClientBuilder().
		WithScheme(sccScheme(t)).
		WithObjects(&namespaceObject, scc).
		Build()
	r := &operands.Reconciler{
		Client:      cl,
		APIPresence: sccStub(),
		Namespace:   testNamespace,
	}
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("first pass: %v", err)
	}

	got := sccObject()
	if err := cl.Get(ctx, client.ObjectKey{Name: "kubusan-node"}, got); err != nil {
		t.Fatal(err)
	}
	users, _, err := unstructured.NestedStringSlice(got.Object, "users")
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range legacy {
		if slices.Contains(users, gone) {
			t.Errorf("legacy grant %q survived the retirement pass (have %v)", gone, users)
		}
	}
	for _, want := range keep {
		if !slices.Contains(users, want) {
			t.Errorf("retirement dropped a foreign principal %q (have %v)", want, users)
		}
	}

	// Idempotent: the converged object must not be written again.
	rv := got.GetResourceVersion()
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	again := sccObject()
	if err := cl.Get(ctx, client.ObjectKey{Name: "kubusan-node"}, again); err != nil {
		t.Fatal(err)
	}
	if again.GetResourceVersion() != rv {
		t.Errorf("second pass rewrote the SCC: resourceVersion %s -> %s", rv, again.GetResourceVersion())
	}
}

// TestSCCLegacyGrantsRetiredConflictRetry pins the retry contract: the
// node SCC is edited concurrently by cluster administrators, and a
// plain merge patch would silently overwrite whatever they added in
// the read-modify-write gap.  The interceptor writes an
// administrator-style change right between the reconciler's Get and
// Patch (and reports the resulting Conflict): the retry must re-read
// and merge the admin's principal, not lose it — and the retirement
// must still come out clean.
func TestSCCLegacyGrantsRetiredConflictRetry(t *testing.T) {
	ctx := context.Background()
	adminUser := "system:serviceaccount:other:admin-added"
	legacy := "system:serviceaccount:" + testNamespace + ":csi-node-plugin"
	patchCalls := 0
	scc := sccObject("system:serviceaccount:other:existing", legacy)
	scc.SetLabels(map[string]string{operands.ManagedLabel: operands.ManagedValue})
	cl := fake.NewClientBuilder().
		WithScheme(sccScheme(t)).
		WithObjects(&namespaceObject, scc).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object,
				patch client.Patch, opts ...client.PatchOption) error {
				u, ok := obj.(*unstructured.Unstructured)
				if !ok || u.GetKind() != "SecurityContextConstraints" {
					return c.Patch(ctx, obj, patch, opts...)
				}
				patchCalls++
				if patchCalls == 1 {
					// The convergence must ride on the
					// resourceVersion precondition — without it there
					// is no race to lose and no conflict to merge
					// around.
					data, err := patch.Data(obj)
					if err != nil {
						return err
					}
					if !strings.Contains(string(data), "resourceVersion") {
						t.Error("SCC convergence patch lacks the resourceVersion " +
							"precondition (MergeFromWithOptimisticLock)")
					}
					// The administrator grants someone else first; our
					// preconditioned patch loses the race.
					fresh := sccObject()
					if err := c.Get(ctx, client.ObjectKey{Name: "kubusan-node"}, fresh); err != nil {
						return err
					}
					users, _, err := unstructured.NestedStringSlice(fresh.Object, "users")
					if err != nil {
						return err
					}
					users = append(users, adminUser)
					if err := unstructured.SetNestedStringSlice(fresh.Object, users, "users"); err != nil {
						return err
					}
					if err := c.Update(ctx, fresh); err != nil {
						return err
					}
					return apierrors.NewConflict(
						schema.GroupResource{Group: "security.openshift.io",
							Resource: "securitycontextconstraints"},
						"kubusan-node", errors.New("admin updated the SCC first"))
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
	r := &operands.Reconciler{Client: cl, APIPresence: sccStub(), Namespace: testNamespace}
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("reconcile with a conflicted SCC convergence: %v", err)
	}
	if patchCalls < 2 {
		t.Errorf("expected the convergence to retry after the Conflict, saw %d patch attempts", patchCalls)
	}
	got := sccObject()
	if err := cl.Get(ctx, client.ObjectKey{Name: "kubusan-node"}, got); err != nil {
		t.Fatal(err)
	}
	users, _, err := unstructured.NestedStringSlice(got.Object, "users")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"system:serviceaccount:other:existing", adminUser} {
		if !slices.Contains(users, want) {
			t.Errorf("users after the conflict retry: missing %q (have %v)", want, users)
		}
	}
	if slices.Contains(users, legacy) {
		t.Errorf("legacy grant %q survived the retried retirement (have %v)", legacy, users)
	}
}

// TestSCCPolicyDriftConvergesInPlace pins the SCC policy semantics of
// issue #556: a marked SCC drifts toward the embedded manifest within
// one pass — the pre-issue #319 shape (no host network) is what a
// cluster upgraded across those releases actually carries — WITHOUT
// deleting the object and WITHOUT touching what the operator does not
// own: the administrator's priority (a null declaration carries no
// intent), annotations, and users.  Delete/recreate, the documented
// mechanism through v0.25.x, opened an admission gap for every pod
// created in between and destroyed shared membership.
func TestSCCPolicyDriftConvergesInPlace(t *testing.T) {
	ctx := context.Background()
	scc := sccObject("system:serviceaccount:other:admin-added")
	scc.SetLabels(map[string]string{operands.ManagedLabel: operands.ManagedValue})
	scc.SetAnnotations(map[string]string{"admin.example/keep": "yes"})
	for _, stale := range []struct {
		field string
		value any
	}{
		{"allowHostNetwork", false}, // pre-#319 shape: lockd pods would fall through
		{"allowHostPorts", true},    // wider than the manifest ever declared
		{"priority", int64(100)},    // the administrator's, NOT the manifest's
		{"seLinuxContext", map[string]any{"type": "RunAsAny"}},
	} {
		if err := unstructured.SetNestedField(scc.Object, stale.value, stale.field); err != nil {
			t.Fatal(err)
		}
	}
	cl := fake.NewClientBuilder().
		WithScheme(sccScheme(t)).
		WithObjects(&namespaceObject, scc).
		Build()
	r := &operands.Reconciler{Client: cl, APIPresence: sccStub(), Namespace: testNamespace}
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("first pass: %v", err)
	}

	got := sccObject()
	if err := cl.Get(ctx, client.ObjectKey{Name: "kubusan-node"}, got); err != nil {
		t.Fatal(err)
	}
	if hostNet, _, _ := unstructured.NestedBool(got.Object, "allowHostNetwork"); !hostNet {
		t.Error("allowHostNetwork did not converge to the embedded manifest (issue #319 shape)")
	}
	if ports, found, _ := unstructured.NestedBool(got.Object, "allowHostPorts"); found && ports {
		t.Error("allowHostPorts = true survived; the declared false must converge")
	}
	if sel, _, _ := unstructured.NestedString(got.Object, "seLinuxContext", "type"); sel != "MustRunAs" {
		t.Errorf("seLinuxContext.type = %q, want the declared MustRunAs", sel)
	}
	if prio, found, _ := unstructured.NestedInt64(got.Object, "priority"); !found || prio != 100 {
		t.Errorf("priority = %d (found=%v); the manifest's null declaration carries no intent — "+
			"the administrator's value must survive", prio, found)
	}
	if got.GetAnnotations()["admin.example/keep"] != "yes" {
		t.Error("the convergence dropped an administrator annotation")
	}
	if users, _, _ := unstructured.NestedStringSlice(got.Object, "users"); !slices.Contains(users, "system:serviceaccount:other:admin-added") {
		t.Errorf("the convergence dropped an administrator's user grant (have %v)", users)
	}
	rv := got.GetResourceVersion()

	// Idempotent: one write per drift, none for the converged shape.
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	again := sccObject()
	if err := cl.Get(ctx, client.ObjectKey{Name: "kubusan-node"}, again); err != nil {
		t.Fatal(err)
	}
	if again.GetResourceVersion() != rv {
		t.Errorf("second pass rewrote the converged SCC: resourceVersion %s -> %s", rv, again.GetResourceVersion())
	}
}

// TestSCCUnmarkedPolicyBelongsToInstaller is the SCC half of the
// adoption matrix: an SCC without the managed marker came from
// kustomize (or an administrator's apply), so its POLICY stays the
// installer's — the operator never overwrites it.  The membership
// retirement still runs: the entries it removes are the operator's
// OWN older writes (it patched users into whatever SCC was there),
// not the installer's.
func TestSCCUnmarkedPolicyBelongsToInstaller(t *testing.T) {
	ctx := context.Background()
	legacy := "system:serviceaccount:" + testNamespace + ":node-controller-manager"
	scc := sccObject(legacy, "system:serviceaccount:other:admin-added")
	if err := unstructured.SetNestedField(scc.Object, false, "allowHostNetwork"); err != nil {
		t.Fatal(err)
	}
	cl := fake.NewClientBuilder().
		WithScheme(sccScheme(t)).
		WithObjects(&namespaceObject, scc).
		Build()
	r := &operands.Reconciler{Client: cl, APIPresence: sccStub(), Namespace: testNamespace}
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("pass: %v", err)
	}

	got := sccObject()
	if err := cl.Get(ctx, client.ObjectKey{Name: "kubusan-node"}, got); err != nil {
		t.Fatal(err)
	}
	if hostNet, found, _ := unstructured.NestedBool(got.Object, "allowHostNetwork"); !found || hostNet {
		t.Errorf("the operator rewrote the policy of an unmarked SCC (allowHostNetwork=%v, found=%v)",
			hostNet, found)
	}
	if _, stamped := got.GetLabels()[operands.ManagedLabel]; stamped {
		t.Error("the operator stamped the marker onto an SCC it does not own")
	}
	users, _, _ := unstructured.NestedStringSlice(got.Object, "users")
	if slices.Contains(users, legacy) {
		t.Errorf("legacy grant %q survived the retirement on an unmarked SCC (have %v)", legacy, users)
	}
	if !slices.Contains(users, "system:serviceaccount:other:admin-added") {
		t.Errorf("retirement dropped a foreign principal (have %v)", users)
	}
}

// TestNodeSCCRightsPinned closes the KSA-15 (issue #319) gap the old
// shipped spec had: the kubusan-node SCC must admit what the node
// workloads ACTUALLY run — including the lock stack's host network —
// while membership stays the security boundary: the shipped manifest
// grants nobody (empty users list), and a created-from-scratch SCC
// grants nobody either — admission rides the RBAC `use` rule alone
// (issue #556) — never the controller service accounts, never direct
// users-list entries.
func TestNodeSCCRightsPinned(t *testing.T) {
	objs, err := operands.Manifests()
	if err != nil {
		t.Fatal(err)
	}
	var scc, lockd *unstructured.Unstructured
	for _, o := range objs {
		switch {
		case o.GetKind() == "SecurityContextConstraints" && o.GetName() == "kubusan-node":
			scc = o
		case o.GetKind() == "DaemonSet" && o.GetName() == "kubusan-lockd":
			lockd = o
		}
	}
	if scc == nil {
		t.Fatal("the embedded operand set does not carry the kubusan-node SCC")
	}
	if lockd == nil {
		t.Fatal("the embedded operand set does not carry the kubusan-lockd DaemonSet")
	}

	for _, pin := range []struct {
		field string
		want  bool
	}{
		{"allowPrivilegedContainer", true}, // device/LVM plumbing
		{"allowHostPID", true},             // lock daemons' peer checks
		{"allowHostPorts", false},
		{"allowHostIPC", false},
	} {
		got, found, err := unstructured.NestedBool(scc.Object, pin.field)
		if err != nil || !found {
			t.Fatalf("kubusan-node %s: %v (found=%v)", pin.field, err, found)
		}
		if got != pin.want {
			t.Errorf("kubusan-node %s = %v, want %v", pin.field, got, pin.want)
		}
	}

	// The hostNetwork cross-pin: the constraint must admit the lockd
	// pod's network shape, because a lockd failing validation falls
	// through to the built-in privileged SCC — the grant issue #318
	// removed for good.  lockd runs hostNetwork for the abstract-
	// socket standby validation (deploy/kubernetes/manager/lockd.yaml,
	// internal/lockd); if that ever changes, the SCC must change with
	// it, so the assertion is an equality and the flag stays true as
	// long as the lock stack needs it.
	lockdHostNet, _, err := unstructured.NestedBool(lockd.Object,
		"spec", "template", "spec", "hostNetwork")
	if err != nil {
		t.Fatal(err)
	}
	allowHostNet, found, err := unstructured.NestedBool(scc.Object, "allowHostNetwork")
	if err != nil || !found {
		t.Fatalf("kubusan-node allowHostNetwork: %v (found=%v)", err, found)
	}
	if allowHostNet != lockdHostNet {
		t.Errorf("kubusan-node allowHostNetwork = %v but the lockd DaemonSet runs hostNetwork = %v: the SCC must admit exactly the lock stack's needs (issue #319)",
			allowHostNet, lockdHostNet)
	}
	if !lockdHostNet {
		t.Error("the lockd operand lost hostNetwork:true — the standby validation and docs/1 adoption mode depend on it")
	}

	// The shipped manifest grants nobody: membership rides the RBAC
	// `use` rules (issue #556), and the deploy/kubernetes/scc copy
	// must not carry baked membership for anyone — controllers least
	// of all.
	if users, _, err := unstructured.NestedStringSlice(scc.Object, "users"); err != nil || len(users) != 0 {
		t.Errorf("the shipped kubusan-node SCC must carry an empty users list, got %v (err %v)", users, err)
	}

	// Creation path on a fresh cluster: NO direct users-list
	// membership at all — the RBAC `use` rules are the one membership
	// mechanism (issue #556).  (TestCSVServiceAccountsNotGrantedNodeSCC
	// pins the same absence on an existing SCC.)
	ctx := context.Background()
	cl := fakeBuilder(t).Build()
	r := &operands.Reconciler{Client: cl, APIPresence: sccStub(), Namespace: testNamespace}
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("pass on a cluster without the operator SCC: %v", err)
	}
	created := sccObject()
	if err := cl.Get(ctx, client.ObjectKey{Name: "kubusan-node"}, created); err != nil {
		t.Fatalf("the pass must create the operator's own SCC: %v", err)
	}
	gotUsers, _, err := unstructured.NestedStringSlice(created.Object, "users")
	if err != nil {
		t.Fatal(err)
	}
	if len(gotUsers) != 0 {
		t.Errorf("created SCC users = %v, want empty: membership is granted by the RBAC `use` rules, not by direct entries (issue #556)", gotUsers)
	}
}

// TestNodeSCCCreatedBeforeDaemonSets covers the KSA-14 SCC ownership
// plus the ocp4bm lesson: on a fresh OpenShift cluster the operator's
// own kubusan-node SCC does not exist yet, so the ownership step must
// CREATE it before the workloads are applied (the node pods' admission
// itself rides the `use` rule both install paths bind earlier, issue
// #556); pods admitted without an existing SCC would CrashLoop.
func TestNodeSCCCreatedBeforeDaemonSets(t *testing.T) {
	ctx := context.Background()
	// Fresh cluster: the SCC API is announced, no SCC object exists.
	cl := fakeBuilder(t).Build()
	r := &operands.Reconciler{Client: cl, APIPresence: sccStub(), Namespace: testNamespace}
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("pass on a cluster without the operator SCC: %v", err)
	}
	scc := sccObject()
	if err := cl.Get(ctx, client.ObjectKey{Name: "kubusan-node"}, scc); err != nil {
		t.Fatalf("the pass must create the operator's own SCC: %v", err)
	}
	if scc.GetLabels()[operands.ManagedLabel] != operands.ManagedValue {
		t.Error("the created SCC lacks the kubusan.io/managed marker")
	}
	users, _, _ := unstructured.NestedStringSlice(scc.Object, "users")
	if len(users) != 0 {
		t.Errorf("created SCC users = %v, want empty (issue #556: membership rides the RBAC `use` rules)", users)
	}
	ds := &appsv1.DaemonSet{}
	if err := cl.Get(ctx,
		client.ObjectKey{Namespace: testNamespace, Name: "node-controller-manager"}, ds); err != nil {
		t.Errorf("workloads should be created in the same pass as the SCC: %v", err)
	}
}

// The ocp4bm half: when the SCC step FAILS, the pass must abort before
// creating any privileged workload and say why — pods created without
// an admissible SCC sit in CrashLoop.
func TestSCCStepFailureBlocksWorkloads(t *testing.T) {
	ctx := context.Background()
	cl := fakeBuilder(t).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object,
			opts ...client.CreateOption) error {
			if u, ok := obj.(*unstructured.Unstructured); ok && u.GetKind() == "SecurityContextConstraints" {
				return apierrors.NewForbidden(
					schema.GroupResource{Group: "security.openshift.io",
						Resource: "securitycontextconstraints"},
					"kubusan-node", errors.New("simulated: escalate refused"))
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
	r := &operands.Reconciler{Client: cl, APIPresence: sccStub(), Namespace: testNamespace}
	err := r.Reconcile(ctx)
	if err == nil {
		t.Fatal("a refused SCC step must fail the pass")
	}
	if !strings.Contains(err.Error(), "kubusan-node") {
		t.Errorf("the error must name the SCC, got: %v", err)
	}
	ds := &appsv1.DaemonSet{}
	if err := cl.Get(ctx,
		client.ObjectKey{Namespace: testNamespace, Name: "node-controller-manager"}, ds); !apierrors.IsNotFound(err) {
		t.Errorf("no privileged workload may exist when the SCC step failed (got %v)", err)
	}
}

// TestReconcilerDefaults checks the runnable contract (leader-only,
// interval fallbacks) without starting a manager.
func TestReconcilerContract(t *testing.T) {
	r := &operands.Reconciler{}
	if !r.NeedLeaderElection() {
		t.Error("operand reconciler must run on the leader only")
	}
	// Start must terminate promptly on a cancelled context (the interval
	// wait is interruptible).
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() { done <- newReconciler().Start(ctx) }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Start on a cancelled context returned %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not honour context cancellation")
	}
}
