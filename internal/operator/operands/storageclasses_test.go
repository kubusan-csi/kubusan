// SPDX-License-Identifier: Apache-2.0

package operands_test

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/internal/operator/operands"
)

// fakeBuilder wires the fake client the operand tests share: the SCC
// scheme (client-go types plus unstructured SCCs, see sccScheme), the
// driver namespace (Reconcile's first step patches its PSA labels) and
// the given seed objects.
func fakeBuilder(t *testing.T, objs ...client.Object) *fake.ClientBuilder {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(sccScheme(t)).
		WithObjects(append([]client.Object{&namespaceObject}, objs...)...)
}

// scDecl is one ConfigMap entry in the shape an administrator writes
// (the provisioner is the driver's by definition; the interesting
// per-declaration knobs are name and volume group).
func scDecl(name, vg string) string {
	return `apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: ` + name + `
provisioner: kubusan.io
parameters:
  lvmVolumeGroup: ` + vg + `
allowVolumeExpansion: true
`
}

func declConfigMap(data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNamespace,
			Name:      operands.StorageClassConfigMapName,
		},
		Data: data,
	}
}

func getStorageClass(t *testing.T, cl client.Client, name string) *unstructured.Unstructured {
	t.Helper()
	sc := &unstructured.Unstructured{}
	sc.SetGroupVersionKind(storagev1.SchemeGroupVersion.WithKind("StorageClass"))
	if err := cl.Get(context.Background(), client.ObjectKey{Name: name}, sc); err != nil {
		t.Fatalf("get StorageClass %s: %v", name, err)
	}
	return sc
}

// A fresh pass creates declared classes with the managed marker — the
// restore-on-upgrade promise: whatever a released operator finds
// missing gets re-created from the declaration.
func TestDeclaredStorageClassesCreate(t *testing.T) {
	ctx := context.Background()
	cl := fakeBuilder(t, declConfigMap(map[string]string{
		"kubusan-csi": scDecl("kubusan-csi", "kubusan-vg"),
		"extra-class": scDecl("extra-class", "other-vg"),
	})).Build()
	r := &operands.Reconciler{
		Client:      cl,
		APIPresence: sccStub(),
		Namespace:   testNamespace,
		Manifests:   []*unstructured.Unstructured{},
	}
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("pass: %v", err)
	}

	for name, vg := range map[string]string{"kubusan-csi": "kubusan-vg", "extra-class": "other-vg"} {
		sc := getStorageClass(t, cl, name)
		if sc.GetLabels()[operands.ManagedLabel] != operands.ManagedValue {
			t.Errorf("%s: missing %s=%s marker", name, operands.ManagedLabel, operands.ManagedValue)
		}
		if p, _, _ := unstructured.NestedString(sc.Object, "provisioner"); p != "kubusan.io" {
			t.Errorf("%s: provisioner = %q", name, p)
		}
		params, _, _ := unstructured.NestedStringMap(sc.Object, "parameters")
		if params["lvmVolumeGroup"] != vg {
			t.Errorf("%s: lvmVolumeGroup = %q, want %q", name, params["lvmVolumeGroup"], vg)
		}
		if exp, _, _ := unstructured.NestedBool(sc.Object, "allowVolumeExpansion"); !exp {
			t.Errorf("%s: allowVolumeExpansion not carried over", name)
		}
	}

	// Idempotent: a second pass converges without error and keeps the
	// marker.
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("second pass: %v", err)
	}
}

// Unmarked classes belong to their creator (docs/1 handwork, kustomize
// era): the declaration must not steamroll them (adoption matrix).
func TestDeclaredStorageClassesLeaveUnmarked(t *testing.T) {
	ctx := context.Background()
	existing := &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: "kubusan-csi"},
		Provisioner: "legacy.csi",
	}
	cl := fakeBuilder(t, existing, declConfigMap(map[string]string{
		"01": scDecl("kubusan-csi", "kubusan-vg"),
	})).Build()
	r := &operands.Reconciler{
		Client: cl, APIPresence: sccStub(), Namespace: testNamespace,
		Manifests: []*unstructured.Unstructured{},
	}
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("pass: %v", err)
	}

	sc := getStorageClass(t, cl, "kubusan-csi")
	if p, _, _ := unstructured.NestedString(sc.Object, "provisioner"); p != "legacy.csi" {
		t.Errorf("unmarked class was rewritten to provisioner %q", p)
	}
	if sc.GetLabels()[operands.ManagedLabel] != "" {
		t.Error("unmarked class was claimed without adoption")
	}
}

// A marked class moves toward the declaration, and administrator-added
// metadata survives (same metadata merge as the embedded operands).
func TestDeclaredStorageClassesUpdateMarked(t *testing.T) {
	ctx := context.Background()
	existing := &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "kubusan-csi",
			Labels: map[string]string{operands.ManagedLabel: operands.ManagedValue, "team": "storage"},
		},
		Provisioner: "kubusan.io",
		Parameters:  map[string]string{"lvmVolumeGroup": "old-vg"},
	}
	cl := fakeBuilder(t, existing, declConfigMap(map[string]string{
		"01": scDecl("kubusan-csi", "new-vg"),
	})).Build()
	r := &operands.Reconciler{
		Client: cl, APIPresence: sccStub(), Namespace: testNamespace,
		Manifests: []*unstructured.Unstructured{},
	}
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("pass: %v", err)
	}

	sc := getStorageClass(t, cl, "kubusan-csi")
	params, _, _ := unstructured.NestedStringMap(sc.Object, "parameters")
	if params["lvmVolumeGroup"] != "new-vg" {
		t.Errorf("marked class not moved toward declaration: %v", params)
	}
	if sc.GetLabels()["team"] != "storage" {
		t.Error("administrator label lost on update")
	}
}

// The provisioner pin (KSA-14) in both directions: the driver's own
// provisioner (config.Domain, i.e. the name GetPluginInfo registers)
// is accepted, anything else names the offending value in the error.
func TestDeclaredStorageClassesProvisionerPin(t *testing.T) {
	for _, tc := range []struct {
		name        string
		provisioner string
		wantErr     bool
	}{
		{"kubusan", "kubusan.io", false},
		{"kubernetes in-tree", "kubernetes.io/aws-ebs", true},
		{"other csi driver", "ebs.csi.aws.com", true},
		{"near miss", "kubusan.io.evil", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			decl := "apiVersion: storage.k8s.io/v1\nkind: StorageClass\n" +
				"metadata:\n  name: pinned\nprovisioner: " + tc.provisioner + "\n"
			cl := fakeBuilder(t, declConfigMap(map[string]string{"01": decl})).Build()
			r := &operands.Reconciler{
				Client: cl, APIPresence: sccStub(), Namespace: testNamespace,
				Manifests: []*unstructured.Unstructured{},
			}
			err := r.Reconcile(ctx)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("foreign provisioner %q accepted", tc.provisioner)
				}
				if !strings.Contains(err.Error(), tc.provisioner) ||
					!strings.Contains(err.Error(), "kubusan.io") {
					t.Errorf("error must name both the foreign provisioner and the driver, got: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("the driver's own provisioner must be accepted: %v", err)
			}
			getStorageClass(t, cl, "pinned")
		})
	}
}

// Without the ConfigMap the pass must not touch StorageClasses at all
// — installs following docs/1 Step 3 keep their manual contract.
func TestNoDeclarationConfigMapNoClasses(t *testing.T) {
	ctx := context.Background()
	cl := fakeBuilder(t).Build()
	r := &operands.Reconciler{
		Client: cl, APIPresence: sccStub(), Namespace: testNamespace,
		Manifests: []*unstructured.Unstructured{},
	}
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("pass: %v", err)
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(storagev1.SchemeGroupVersion.WithKind("StorageClassList"))
	if err := cl.List(ctx, list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 0 {
		t.Errorf("storage classes created without a declaration: %d", len(list.Items))
	}
}

// A declaration entry that is not a canonical, kubusan-provisioned
// StorageClass, or lacks a name, fails loudly: silently skipping it
// would recreate the silent-loss failure the feature closes, and a
// foreign provisioner must be rejected outright (KSA-14: the operator's
// storageclasses RBAC is not name-pinned, so the parser is the guard
// that keeps it from writing classes for other drivers).
func TestDeclaredStorageClassesRejectBadEntries(t *testing.T) {
	for name, data := range map[string]string{
		"wrong kind":     "apiVersion: apps/v1\nkind: DaemonSet\nmetadata:\n  name: x\n",
		"no name":        "apiVersion: storage.k8s.io/v1\nkind: StorageClass\nprovisioner: kubusan.io\n",
		"broken yaml":    "\t-not: yaml\n",
		"foreign prov":   "apiVersion: storage.k8s.io/v1\nkind: StorageClass\nmetadata:\n  name: x\nprovisioner: kubernetes.io/aws-ebs\n",
		"no provisioner": "apiVersion: storage.k8s.io/v1\nkind: StorageClass\nmetadata:\n  name: x\n",
		"foreign gvk":    "apiVersion: storage.k8s.io/v1beta1\nkind: StorageClass\nmetadata:\n  name: x\nprovisioner: kubusan.io\n",
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			cl := fakeBuilder(t, declConfigMap(map[string]string{"01": data})).Build()
			r := &operands.Reconciler{
				Client: cl, APIPresence: sccStub(), Namespace: testNamespace,
				Manifests: []*unstructured.Unstructured{},
			}
			err := r.Reconcile(ctx)
			if err == nil {
				t.Fatal("bad declaration accepted")
			}
			if !strings.Contains(err.Error(), "kubusan-storageclasses") ||
				!strings.Contains(err.Error(), `"01"`) {
				t.Errorf("error must name the ConfigMap and key, got: %v", err)
			}
		})
	}
}

// Two keys declaring the same class used to be resolved by sorted-key
// order: the alphabetically last entry won and the other declaration was
// ignored without a word (issue #326). Determinism is not intent, so an
// ambiguous name is not applied at all — and the error names every key
// involved, so the administrator knows which two entries to reconcile.
func TestDeclaredStorageClassesDuplicateNames(t *testing.T) {
	ctx := context.Background()
	cl := fakeBuilder(t, declConfigMap(map[string]string{
		"01-first":  scDecl("kubusan-csi", "vg-one"),
		"02-second": scDecl("kubusan-csi", "vg-two"),
		"03-unique": scDecl("extra-class", "vg-three"),
	})).Build()
	r := &operands.Reconciler{
		Client: cl, APIPresence: sccStub(), Namespace: testNamespace,
		Manifests: []*unstructured.Unstructured{},
	}
	err := r.Reconcile(ctx)
	if err == nil {
		t.Fatal("duplicate declaration accepted")
	}
	for _, want := range []string{"kubusan-storageclasses", `"01-first"`, `"02-second"`, "kubusan-csi"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error must name %s, got: %v", want, err)
		}
	}
	// Neither of the two ambiguous declarations was applied: guessing
	// one of them is exactly the silent half-loss this feature closes.
	sc := &unstructured.Unstructured{}
	sc.SetGroupVersionKind(storagev1.SchemeGroupVersion.WithKind("StorageClass"))
	if err := cl.Get(ctx, client.ObjectKey{Name: "kubusan-csi"}, sc); !apierrors.IsNotFound(err) {
		t.Errorf("ambiguous class was applied (%v): %v", err, sc.Object)
	}
	// The unambiguous declaration converged regardless.
	other := getStorageClass(t, cl, "extra-class")
	params, _, _ := unstructured.NestedStringMap(other.Object, "parameters")
	if params["lvmVolumeGroup"] != "vg-three" {
		t.Errorf("valid entry lost next to a duplicate: %v", params)
	}

	// Resolving the clash converges the class on the next pass.
	resolved := &corev1.ConfigMap{}
	if err := cl.Get(ctx, client.ObjectKey{Namespace: testNamespace,
		Name: operands.StorageClassConfigMapName}, resolved); err != nil {
		t.Fatal(err)
	}
	delete(resolved.Data, "02-second")
	if err := cl.Update(ctx, resolved); err != nil {
		t.Fatal(err)
	}
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("pass after resolving the clash: %v", err)
	}
	fixed := getStorageClass(t, cl, "kubusan-csi")
	params, _, _ = unstructured.NestedStringMap(fixed.Object, "parameters")
	if params["lvmVolumeGroup"] != "vg-one" {
		t.Errorf("class not applied after the clash was resolved: %v", params)
	}
}

// One bad key used to abort the whole declaration set: a typo in one
// class silently held every other declared class back — including the
// restore-on-upgrade this feature exists for, because the pass returned
// before applying anything (issue #326). Errors are per entry now: the
// offending key is reported, the rest converges.
func TestDeclaredStorageClassesBadEntryDoesNotAbortRest(t *testing.T) {
	for name, bad := range map[string]string{
		"broken yaml":    "\t-not: yaml\n",
		"foreign driver": "apiVersion: storage.k8s.io/v1\nkind: StorageClass\nmetadata:\n  name: aws\nprovisioner: ebs.csi.aws.com\n",
		"wrong kind":     "apiVersion: apps/v1\nkind: DaemonSet\nmetadata:\n  name: x\n",
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			cl := fakeBuilder(t, declConfigMap(map[string]string{
				"00-bad": bad,
				"01":     scDecl("kubusan-csi", "kubusan-vg"),
				"02":     scDecl("extra-class", "other-vg"),
			})).Build()
			r := &operands.Reconciler{
				Client: cl, APIPresence: sccStub(), Namespace: testNamespace,
				Manifests: []*unstructured.Unstructured{},
			}
			err := r.Reconcile(ctx)
			if err == nil {
				t.Fatal("bad declaration accepted")
			}
			if !strings.Contains(err.Error(), `"00-bad"`) {
				t.Errorf("error must name the offending key, got: %v", err)
			}
			// Both valid classes converged despite it.
			for class, vg := range map[string]string{"kubusan-csi": "kubusan-vg", "extra-class": "other-vg"} {
				sc := getStorageClass(t, cl, class)
				params, _, _ := unstructured.NestedStringMap(sc.Object, "parameters")
				if params["lvmVolumeGroup"] != vg {
					t.Errorf("%s: lvmVolumeGroup = %q, want %q", class, params["lvmVolumeGroup"], vg)
				}
				if sc.GetLabels()[operands.ManagedLabel] != operands.ManagedValue {
					t.Errorf("%s: missing the managed marker", class)
				}
			}
		})
	}
}

// A declared class that already matches its declaration is not written
// again (issue #326 applies to the administrator-declared classes
// exactly as it does to the embedded set — they converge on the same
// code path).
func TestDeclaredStorageClassesNoOpSecondPass(t *testing.T) {
	ctx := context.Background()
	cl, _, updates := writeCounter(fakeBuilder(t, declConfigMap(map[string]string{
		"kubusan-csi": scDecl("kubusan-csi", "kubusan-vg"),
	})).Build())
	r := &operands.Reconciler{
		Client: cl, APIPresence: sccStub(), Namespace: testNamespace,
		Manifests: []*unstructured.Unstructured{},
	}
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	clear(updates)
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if len(updates) != 0 {
		t.Errorf("converged class rewritten: %v", updates)
	}

	// And drift still moves it back within one pass.
	sc := getStorageClass(t, cl, "kubusan-csi")
	if err := unstructured.SetNestedStringMap(sc.Object,
		map[string]string{"lvmVolumeGroup": "admins-choice"}, "parameters"); err != nil {
		t.Fatal(err)
	}
	if err := cl.Update(ctx, sc); err != nil {
		t.Fatal(err)
	}
	clear(updates)
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("pass after drift: %v", err)
	}
	if updates["StorageClass/kubusan-csi"] != 1 {
		t.Errorf("drifted class rewritten %d times, want 1", updates["StorageClass/kubusan-csi"])
	}
	back := getStorageClass(t, cl, "kubusan-csi")
	params, _, _ := unstructured.NestedStringMap(back.Object, "parameters")
	if params["lvmVolumeGroup"] != "kubusan-vg" {
		t.Errorf("drift not reverted: %v", params)
	}
}
