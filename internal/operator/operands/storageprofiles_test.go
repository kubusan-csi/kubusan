// SPDX-License-Identifier: Apache-2.0

package operands_test

import (
	"context"
	"reflect"
	"testing"

	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CDI StorageProfile convergence (issue #570).  The envtest suite
// installs the minimal storageprofiles CRD fixture from testdata, so
// the gated pass runs for real (the CRD-absent case stubs discovery
// like TestVolumeSnapshotClassDeferred does — envtest cannot
// un-install a CRD mid-suite).
//
// These passes set r.Manifests to the empty set: the embedded operand
// workloads are not what this feature touches, and skipping them
// keeps the writes under examination to exactly the profile step.

var storageProfileGVKTest = schema.GroupVersionKind{
	Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "StorageProfile",
}

// newTestProfile is an empty StorageProfile object for Get/Create.
func newTestProfile() *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(storageProfileGVKTest)
	return obj
}

// createStorageClass seeds a class of the given provisioner and
// cleans it (and its profile) up behind the test.
func createStorageClass(t *testing.T, name, provisioner string) {
	t.Helper()
	ctx := context.Background()
	sc := &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: name},
		Provisioner: provisioner,
	}
	if err := apiClient.Create(ctx, sc); err != nil {
		t.Fatalf("creating StorageClass %s: %v", name, err)
	}
	t.Cleanup(func() {
		_ = apiClient.Delete(context.Background(), sc)
		deleteProfile(context.Background(), name)
	})
}

func deleteProfile(ctx context.Context, name string) {
	p := newTestProfile()
	p.SetName(name)
	_ = apiClient.Delete(ctx, p)
}

func createProfile(t *testing.T, p *unstructured.Unstructured) {
	t.Helper()
	if err := apiClient.Create(context.Background(), p); err != nil {
		t.Fatalf("creating StorageProfile %s: %v", p.GetName(), err)
	}
	t.Cleanup(func() { deleteProfile(context.Background(), p.GetName()) })
}

// setProfileStatus writes the status subresource the way CDI stamps
// its auto-created profiles (spec merges must never disturb it).
func setProfileStatus(t *testing.T, p *unstructured.Unstructured, status map[string]any) {
	t.Helper()
	ctx := context.Background()
	if err := unstructured.SetNestedMap(p.Object, status, "status"); err != nil {
		t.Fatal(err)
	}
	if err := apiClient.Status().Update(ctx, p); err != nil {
		t.Fatalf("stamping status on %s: %v", p.GetName(), err)
	}
}

func getProfile(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	p := newTestProfile()
	if err := apiClient.Get(context.Background(), client.ObjectKey{Name: name}, p); err != nil {
		t.Fatalf("get StorageProfile %s: %v", name, err)
	}
	return p
}

func profileClaimSets(t *testing.T, p *unstructured.Unstructured) []any {
	t.Helper()
	sets, found, err := unstructured.NestedSlice(p.Object, "spec", "claimPropertySets")
	if err != nil || !found {
		t.Fatalf("profile %s has no spec.claimPropertySets: found=%v err=%v", p.GetName(), found, err)
	}
	return sets
}

// claimSet builds one claimPropertySets entry.
func claimSet(volumeMode string, accessModes ...string) map[string]any {
	modes := make([]any, 0, len(accessModes))
	for _, m := range accessModes {
		modes = append(modes, m)
	}
	return map[string]any{"accessModes": modes, "volumeMode": volumeMode}
}

// claimSetMatches reports whether entry e declares exactly the given
// combination (extra fields on the entry are tolerated — reordered
// admin entries keep them).
func claimSetMatches(t *testing.T, e any, volumeMode string, accessMode string) {
	t.Helper()
	m, ok := e.(map[string]any)
	if !ok {
		t.Fatalf("claim property set entry is %T, want a map", e)
	}
	if vm, _, _ := unstructured.NestedString(m, "volumeMode"); vm != volumeMode {
		t.Errorf("entry volumeMode = %q, want %q", vm, volumeMode)
	}
	modes, _, _ := unstructured.NestedStringSlice(m, "accessModes")
	if len(modes) != 1 || modes[0] != accessMode {
		t.Errorf("entry accessModes = %v, want [%s]", modes, accessMode)
	}
}

// assertCanonicalPrefix checks that the slice opens with the four
// canonical sets in pinned order (issue #570: ReadWriteMany/Block
// FIRST, because CDI defaults a DataVolume that omits accessModes to
// entry 0) and returns whatever follows them.
func assertCanonicalPrefix(t *testing.T, sets []any) []any {
	t.Helper()
	want := []struct {
		mode  string
		amode string
	}{
		{"Block", "ReadWriteMany"},
		{"Block", "ReadWriteOnce"},
		{"Filesystem", "ReadWriteMany"},
		{"Filesystem", "ReadWriteOnce"},
	}
	if len(sets) < len(want) {
		t.Fatalf("claimPropertySets has %d entries, want at least the canonical 4: %v", len(sets), sets)
	}
	for i, w := range want {
		claimSetMatches(t, sets[i], w.mode, w.amode)
	}
	return sets[len(want):]
}

// profilePass runs one operand pass with the real envtest discovery
// (the CDI CRD is installed in the suite) over no operand manifests.
func profilePass(t *testing.T) {
	t.Helper()
	r := newReconciler()
	r.Manifests = []*unstructured.Unstructured{}
	if err := r.Reconcile(context.Background()); err != nil {
		t.Fatalf("operand pass: %v", err)
	}
}

// (a) Without the cdi.kubevirt.io API the step must skip silently:
// clean pass, nothing created, even with KubuSAN classes present.
// Discovery is stubbed (envtest cannot un-install a CRD); the stub
// serves neither the CDI nor the SCC group, so only the plain-
// Kubernetes half of the pass runs — the same idiom as
// TestVolumeSnapshotClassDeferred.
func TestCdiStorageProfilesSkippedWithoutCRD(t *testing.T) {
	ctx := context.Background()
	createStorageClass(t, "sp-gate-thin", "kubusan.io")

	r := newReconciler()
	r.Manifests = []*unstructured.Unstructured{}
	r.APIPresence = stubPresence{byGroupVersion: map[string][]string{
		"apps/v1": {"daemonsets"},
	}}
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("pass with the CDI CRD absent: %v", err)
	}

	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{
		Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "StorageProfileList",
	})
	if err := apiClient.List(ctx, list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 0 {
		t.Errorf("profiles created without the storageprofiles CRD: %d", len(list.Items))
	}
}

// (b) CRD present, profile absent: every KubuSAN class gets a profile
// with the four claim property sets — foreign classes get none (the
// provisioner bound).  The first entry is the DataVolume default and
// must be ReadWriteMany/Block (product decision on #570: VM creation
// defaults to RWX block, the live-migration data path).
func TestCdiStorageProfilesCreatedForOurClasses(t *testing.T) {
	ctx := context.Background()
	createStorageClass(t, "kubusan-storage-thin", "kubusan.io")
	createStorageClass(t, "kubusan-storage-linear", "kubusan.io")
	createStorageClass(t, "aws-ebs", "ebs.csi.aws.com")

	profilePass(t)

	for _, name := range []string{"kubusan-storage-thin", "kubusan-storage-linear"} {
		p := getProfile(t, name)
		if scName, _, _ := unstructured.NestedString(p.Object, "spec", "storageClassName"); scName != name {
			t.Errorf("%s: spec.storageClassName = %q, want %q", name, scName, name)
		}
		sets := profileClaimSets(t, p)
		if len(sets) != 4 {
			t.Errorf("%s: %d claim property sets, want exactly 4: %v", name, len(sets), sets)
		}
		rest := assertCanonicalPrefix(t, sets)
		if len(rest) != 0 {
			t.Errorf("%s: unexpected entries after the canonical four: %v", name, rest)
		}
		// CDI owns the profile lifecycle: no ownerReferences, no
		// managed marker, so uninstall leaves them (docs/5).
		if len(p.GetOwnerReferences()) != 0 {
			t.Errorf("%s: created profile carries ownerReferences %v", name, p.GetOwnerReferences())
		}
		if len(p.GetLabels()) != 0 {
			t.Errorf("%s: created profile carries labels %v; the merge does not own this object", name, p.GetLabels())
		}
	}

	foreign := newTestProfile()
	err := apiClient.Get(ctx, client.ObjectKey{Name: "aws-ebs"}, foreign)
	if !apierrors.IsNotFound(err) {
		t.Errorf("a profile was created for a foreign-provisioner class (err=%v): %v", err, foreign.Object)
	}
}

// (c) The CDI auto-created shape (issue #570 verbatim): profile
// exists, claimPropertySets missing, spec carries other fields, status
// carries the UnrecognizedProvisioner stamp.  After one pass the four
// canonical sets are in place — everything else untouched, status
// included.
func TestCdiStorageProfileEmptySpecConverges(t *testing.T) {
	createStorageClass(t, "kubusan-csi-seeded", "kubusan.io")

	seed := newTestProfile()
	seed.SetName("kubusan-csi-seeded")
	if err := unstructured.SetNestedField(seed.Object, "kubusan-csi-seeded", "spec", "storageClassName"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(seed.Object, "kubernetes", "spec", "vendor"); err != nil {
		t.Fatal(err)
	}
	createProfile(t, seed)
	setProfileStatus(t, seed, map[string]any{
		"provisioner": "kubusan.io",
		"reason":      "UnrecognizedProvisioner",
	})

	profilePass(t)

	p := getProfile(t, "kubusan-csi-seeded")
	sets := profileClaimSets(t, p)
	if len(sets) != 4 {
		t.Fatalf("%d claim property sets after the pass, want exactly 4: %v", len(sets), sets)
	}
	assertCanonicalPrefix(t, sets)
	if vendor, _, _ := unstructured.NestedString(p.Object, "spec", "vendor"); vendor != "kubernetes" {
		t.Errorf("spec.vendor lost or changed: %q", vendor)
	}
	if prov, _, _ := unstructured.NestedString(p.Object, "status", "provisioner"); prov != "kubusan.io" {
		t.Errorf("status.provisioner lost: %q", prov)
	}
	if reason, _, _ := unstructured.NestedString(p.Object, "status", "reason"); reason != "UnrecognizedProvisioner" {
		t.Errorf("status.reason lost: %q", reason)
	}
}

// (d1) The field's today shape: our four sets manually patched in a
// NON-canonical order (docs/1 and the #570 workaround both shipped
// orders with RWO/Block first).  One pass must re-pin the order
// without duplicates or content rewrites — entry 0 is the DataVolume
// default and must become RWX/Block — and preserve per-entry extras
// (the RWO/Block entry's own cloneStrategy rides the entry verbatim).
func TestCdiStorageProfileReordersCanonicalSets(t *testing.T) {
	createStorageClass(t, "kubusan-wrong-order", "kubusan.io")

	seed := newTestProfile()
	seed.SetName("kubusan-wrong-order")
	wrongOrder := []any{
		// the issue #570 workaround patch order, with an
		// administrator per-entry addition on the first one.
		withExtraField(claimSet("Block", "ReadWriteOnce"), "cloneStrategy", "snapshot"),
		claimSet("Block", "ReadWriteMany"),
		claimSet("Filesystem", "ReadWriteOnce"),
		claimSet("Filesystem", "ReadWriteMany"),
	}
	if err := unstructured.SetNestedSlice(seed.Object, wrongOrder, "spec", "claimPropertySets"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(seed.Object, "copy", "spec", "cloneStrategy"); err != nil {
		t.Fatal(err)
	}
	createProfile(t, seed)

	profilePass(t)

	p := getProfile(t, "kubusan-wrong-order")
	sets := profileClaimSets(t, p)
	if len(sets) != 4 {
		t.Fatalf("%d entries after the pass, want the canonical 4 exactly (no duplicates): %v", len(sets), sets)
	}
	rest := assertCanonicalPrefix(t, sets)
	if len(rest) != 0 {
		t.Errorf("unexpected entries after the canonical four: %v", rest)
	}
	// The reordered entry kept its verbatim content — merging
	// reorders OUR entries, it never rewrites them.
	rwoBlock := sets[1].(map[string]any)
	if cs, _, _ := unstructured.NestedString(rwoBlock, "cloneStrategy"); cs != "snapshot" {
		t.Errorf("per-entry cloneStrategy lost while reordering: %v", rwoBlock)
	}
	if specCS, _, _ := unstructured.NestedString(p.Object, "spec", "cloneStrategy"); specCS != "copy" {
		t.Errorf("spec.cloneStrategy lost or changed: %q", specCS)
	}
}

// (d2) Administrator preservation against something genuinely not
// ours: an exotic combination (the conjunction RWX+ROX on Filesystem)
// seeded FIRST.  After the pass the canonical four lead and the
// exotic entry survives behind them, byte-for-byte, even though the
// merge moved it.
func TestCdiStorageProfilePreservesAdminEntries(t *testing.T) {
	createStorageClass(t, "kubusan-exotic", "kubusan.io")

	exotic := withExtraField(
		claimSet("Filesystem", "ReadWriteMany", "ReadOnlyMany"),
		"vendors", []any{"vendorA"})
	seed := newTestProfile()
	seed.SetName("kubusan-exotic")
	if err := unstructured.SetNestedSlice(seed.Object, []any{
		exotic,
		claimSet("Block", "ReadWriteOnce"),
	}, "spec", "claimPropertySets"); err != nil {
		t.Fatal(err)
	}
	createProfile(t, seed)

	profilePass(t)

	p := getProfile(t, "kubusan-exotic")
	sets := profileClaimSets(t, p)
	if len(sets) != 5 {
		t.Fatalf("%d entries after the pass, want the canonical 4 plus the admin entry: %v", len(sets), sets)
	}
	rest := assertCanonicalPrefix(t, sets)
	if len(rest) != 1 {
		t.Fatalf("admin entry lost or duplicated: %v", rest)
	}
	got, ok := rest[0].(map[string]any)
	if !ok || !reflect.DeepEqual(got, exotic) {
		t.Errorf("admin entry changed content: %v, want %v", rest[0], exotic)
	}
}

// (e) Idempotency.  A second pass over a converged profile must not
// write at all (no resourceVersion change) — and the reorder of the
// wrong-order shape must converge in ONE pass, so the third pass
// writes nothing either (a profile oscillating between passes would
// bump the resourceVersion every 60 s forever).
func TestCdiStorageProfilesIdempotent(t *testing.T) {
	ctx := context.Background()
	createStorageClass(t, "kubusan-idempotent", "kubusan.io")

	// Fresh create path: converged right after the first pass.
	profilePass(t)
	rvAfterCreate := getProfile(t, "kubusan-idempotent").GetResourceVersion()
	profilePass(t)
	if rv := getProfile(t, "kubusan-idempotent").GetResourceVersion(); rv != rvAfterCreate {
		t.Errorf("second pass rewrote a converged profile: resourceVersion %s -> %s", rvAfterCreate, rv)
	}
	profilePass(t)
	if rv := getProfile(t, "kubusan-idempotent").GetResourceVersion(); rv != rvAfterCreate {
		t.Errorf("third pass rewrote a converged profile: resourceVersion %s -> %s", rvAfterCreate, rv)
	}

	// Wrong-order shape: exactly one write (the reorder), then nothing.
	p := getProfile(t, "kubusan-idempotent")
	shuffled := []any{
		claimSet("Filesystem", "ReadWriteOnce"),
		claimSet("Block", "ReadWriteMany"),
		claimSet("Block", "ReadWriteOnce"),
		claimSet("Filesystem", "ReadWriteMany"),
	}
	if err := unstructured.SetNestedSlice(p.Object, shuffled, "spec", "claimPropertySets"); err != nil {
		t.Fatal(err)
	}
	if err := apiClient.Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	profilePass(t)
	reordered := getProfile(t, "kubusan-idempotent")
	assertCanonicalPrefix(t, profileClaimSets(t, reordered))
	rvAfterReorder := reordered.GetResourceVersion()
	if rvAfterReorder == rvAfterCreate {
		t.Fatal("the reorder pass did not write at all")
	}
	profilePass(t)
	if rv := getProfile(t, "kubusan-idempotent").GetResourceVersion(); rv != rvAfterReorder {
		t.Errorf("the reordered profile was rewritten by the next pass (oscillation?): %s -> %s", rvAfterReorder, rv)
	}
}

// withExtraField returns a copy of entry with one more field, the way
// administrators (and CDI's own defaulting) extend entries.
func withExtraField(entry map[string]any, key string, value any) map[string]any {
	out := map[string]any{}
	for k, v := range entry {
		out[k] = v
	}
	out[key] = value
	return out
}
