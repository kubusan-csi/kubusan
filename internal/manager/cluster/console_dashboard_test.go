// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"encoding/json"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"kubusan.io/kubusan/internal/common/config"
)

// The console dashboard enabler (issue #495) is unit-tested against
// the fake client like its plugin-enabler sibling: the envtest
// apiserver carries no console.openshift.io API and no
// openshift-config-managed namespace, and the gates under test are
// precisely "does the console API exist" and "is the ensured ConfigMap
// the canonical one".

// dashboardConfigMapObj parses the embedded canonical object through
// the enabler's own path (which also validates name, namespace and
// TypeMeta).
func dashboardConfigMapObj(t *testing.T) *corev1.ConfigMap {
	t.Helper()
	cm, err := consoleDashboardConfigMap()
	if err != nil {
		t.Fatalf("embedded console dashboard ConfigMap: %v", err)
	}
	return cm
}

func getDashboardConfigMap(t *testing.T, c client.Client) (*corev1.ConfigMap, error) {
	t.Helper()
	cm := &corev1.ConfigMap{}
	err := c.Get(context.Background(), client.ObjectKey{
		Namespace: consoleDashboardNamespace, Name: consoleDashboardConfigMapName,
	}, cm)
	return cm, err
}

func TestConsoleDashboardEnablerPassEnsuresTheCanonicalConfigMap(t *testing.T) {
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).Build()
	e := &ConsoleDashboardEnabler{
		Client:      c,
		APIPresence: fakeConsoleAPI{present: true},
	}
	ctx := context.Background()

	applied, err := e.pass(ctx)
	if err != nil {
		t.Fatalf("pass: %v", err)
	}
	if !applied {
		t.Fatal("pass reported the console API absent although it was present")
	}

	cm, err := getDashboardConfigMap(t, c)
	if err != nil {
		t.Fatalf("dashboard ConfigMap after first pass: %v", err)
	}
	canonical := dashboardConfigMapObj(t)

	if cm.Name != consoleDashboardConfigMapName || cm.Namespace != consoleDashboardNamespace {
		t.Fatalf("dashboard ConfigMap is %s/%s, want %s/%s",
			cm.Namespace, cm.Name, consoleDashboardNamespace, consoleDashboardConfigMapName)
	}
	if got := cm.Labels[consoleDashboardLabelKey]; got != "true" {
		t.Fatalf("label %s = %q, want \"true\" (the console's aggregation label)",
			consoleDashboardLabelKey, got)
	}
	// The data IS the product: it must equal the embedded canonical
	// map exactly (same keys, same bytes) - that is what keeps the
	// OLM path showing the same panels the manifest path ships.
	if len(cm.Data) != len(canonical.Data) {
		t.Fatalf("data keys = %d, want %d (the canonical set)", len(cm.Data), len(canonical.Data))
	}
	for key, want := range canonical.Data {
		got, ok := cm.Data[key]
		if !ok || got != want {
			t.Fatalf("data[%q] differs from the embedded canonical dashboard", key)
		}
	}
	if raw, ok := cm.Data["kubusan.json"]; !ok || !json.Valid([]byte(raw)) {
		t.Fatalf("data[kubusan.json] is missing or invalid JSON (ok=%v)", ok)
	}

	// Level-triggered idempotency: a second pass over the live object
	// must neither error nor mutate anything (SSA with unchanged
	// content is a server-side no-op - no resourceVersion churn per
	// pass, no log noise waiting behind a patch that changes nothing).
	before := cm.ResourceVersion
	if _, err := e.pass(ctx); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	after, err := getDashboardConfigMap(t, c)
	if err != nil {
		t.Fatalf("dashboard ConfigMap after second pass: %v", err)
	}
	if after.ResourceVersion != before {
		t.Fatalf("dashboard ConfigMap resourceVersion %s -> %s, want no mutation on an unchanged pass",
			before, after.ResourceVersion)
	}

	// Drift converges: an edit (or a partial wipe) is overwritten by
	// the next pass with the canonical content.
	drifted := after.DeepCopy()
	drifted.Data["kubusan.json"] = "{}"
	if err := c.Update(ctx, drifted); err != nil {
		t.Fatalf("drifting the dashboard ConfigMap: %v", err)
	}
	if _, err := e.pass(ctx); err != nil {
		t.Fatalf("pass after drift: %v", err)
	}
	repair, err := getDashboardConfigMap(t, c)
	if err != nil {
		t.Fatalf("dashboard ConfigMap after repair pass: %v", err)
	}
	if repair.Data["kubusan.json"] != canonical.Data["kubusan.json"] {
		t.Fatal("drifted dashboard content was not restored to the canonical embedded dashboard")
	}
}

func TestConsoleDashboardEnablerSkipsWithoutConsoleAPI(t *testing.T) {
	var touched int
	c := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				touched++
				return nil
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				touched++
				return nil
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				touched++
				return nil
			},
		}).
		Build()
	e := &ConsoleDashboardEnabler{
		Client:      c,
		APIPresence: fakeConsoleAPI{},
	}

	applied, err := e.pass(context.Background())
	if err != nil {
		t.Fatalf("pass on a cluster without the console API: %v", err)
	}
	if applied {
		t.Fatal("pass claimed to have applied objects without the console API")
	}
	if touched != 0 {
		t.Fatalf("skipped pass still made %d client calls; the gate must precede all object traffic", touched)
	}
}

// The embedded copy must at least parse into the coordinates the
// release path deletes by - a drifted or truncated copy then fails a
// test, not only the CI sync script (which owns the byte-for-byte
// comparison against deploy/kubernetes/metrics/dashboard.yaml).
func TestEmbeddedConsoleDashboardIsValidCanonicalObject(t *testing.T) {
	cm := dashboardConfigMapObj(t)
	if cm.TypeMeta.APIVersion != "v1" || cm.TypeMeta.Kind != "ConfigMap" {
		t.Fatalf("TypeMeta = %+v, want v1 ConfigMap (required for SSA)", cm.TypeMeta)
	}
	if cm.Labels[consoleDashboardLabelKey] != "true" {
		t.Fatalf("labels = %v, want %s=true", cm.Labels, consoleDashboardLabelKey)
	}
	if raw, ok := cm.Data["kubusan.json"]; !ok || !json.Valid([]byte(raw)) {
		t.Fatalf("data[kubusan.json] missing or invalid (ok=%v)", ok)
	}
}
