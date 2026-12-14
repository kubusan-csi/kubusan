// SPDX-License-Identifier: Apache-2.0

package operands

import (
	"encoding/json"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// mustObj parses a manifest the way the operand set is parsed (sigs yaml
// into an unstructured map), so the numbers in these fixtures are the
// float64s a parsed manifest really carries.
func mustObj(t *testing.T, doc string) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{}
	if err := yaml.Unmarshal([]byte(doc), obj); err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	return obj
}

// The comparison behind the no-op write skip (issue #326): a stored
// object that carries everything the manifest declares — plus what the
// API server adds to it — must not be written again, and the drift the
// operator owns must still be.
func TestOperandUpToDate(t *testing.T) {
	const declared = `apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: node-controller-manager
  namespace: kubusan-system
  labels:
    kubusan.io/managed: "true"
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
        env:
        - name: KUBUSAN_LOCK_DIR
          value: /var/lib/kubusan
`
	// The same object as the API server hands it back: the declared
	// content, the defaulting nobody declared (updateStrategy, DNS
	// policy, scheduler, pull policy), server metadata and a status —
	// plus one label an administrator added, which apply() merges and
	// therefore keeps in the object it would write.
	const converged = declared + `  updateStrategy:
    type: RollingUpdate
    rollingUpdate:
      maxUnavailable: 1
`

	// drift replaces a needle in the converged fixture and fails when
	// the needle is missing: a fixture that quietly stopped matching
	// would test nothing at all.
	drift := func(from, to string) string {
		out := strings.Replace(converged, from, to, 1)
		if out == converged {
			t.Fatalf("stored fixture does not contain %q", from)
		}
		return out
	}

	for _, tc := range []struct {
		name   string
		stored string
		want   bool
	}{
		{
			name:   "identical content",
			stored: converged,
			want:   true,
		},
		{
			// The point of the skip: defaulting the manifest does
			// not mention is not drift — an Update would only add
			// the same fields back.
			name: "server defaulting inside and outside declared maps",
			stored: drift(
				"      terminationGracePeriodSeconds: 30",
				`      dnsPolicy: ClusterFirst
      schedulerName: default-scheduler
      terminationGracePeriodSeconds: 30`),
			want: true,
		},
		{
			name: "server metadata and status",
			stored: drift(
				"  name: node-controller-manager",
				`  uid: 9b2a1c
  resourceVersion: "1234"
  generation: 2
  creationTimestamp: "2026-12-14T10:00:00Z"
  name: node-controller-manager`),
			want: true,
		},
		{
			name: "drifted image is written back",
			stored: drift(
				"image: quay.io/kubusan/kubusan:v0.22.1",
				"image: example.com/admins-choice:v1"),
			want: false,
		},
		{
			name: "drifted number is written back",
			stored: drift(
				"terminationGracePeriodSeconds: 30",
				"terminationGracePeriodSeconds: 10"),
			want: false,
		},
		{
			// The documented tolerance (see equality.go): a field
			// nobody declared — an administrator's hostNetwork or
			// the API server's own — is not drift; deleting the
			// object is the rewrite path.
			name: "undeclared field is tolerated",
			stored: drift(
				"      terminationGracePeriodSeconds: 30",
				`      terminationGracePeriodSeconds: 30
      hostNetwork: true`),
			want: true,
		},
		{
			// An Update replaces a list whole, so an element added
			// behind the operator IS a difference — even though
			// every declared element still matches.
			name: "added list element is written back",
			stored: drift(
				`        - name: KUBUSAN_LOCK_DIR
          value: /var/lib/kubusan`,
				`        - name: KUBUSAN_LOCK_DIR
          value: /var/lib/kubusan
        - name: KUBUSAN_ADMIN_ADDED
          value: "1"`),
			want: false,
		},
		{
			name: "removed declared value is written back",
			stored: drift(
				`  labels:
    kubusan.io/managed: "true"
`, ""),
			want: false,
		},
		{
			name: "changed selector is written back",
			stored: drift(
				"      app.kubernetes.io/component: node-controller-manager\n  template:",
				"      app.kubernetes.io/component: something-else\n  template:"),
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := operandUpToDate(mustObj(t, tc.stored), mustObj(t, declared)); got != tc.want {
				t.Errorf("operandUpToDate = %v, want %v", got, tc.want)
			}
		})
	}
}

// The type-normalization contract: a manifest parses numbers as float64
// while the API server decodes them as int64 (and json.Number inside
// objects decoded by the unstructured codec).  A comparison that missed
// this would never skip anything in production — the failure mode
// issue #326 is about, hence pinned here directly.
func TestOperandUpToDateNumberTypes(t *testing.T) {
	for _, spelling := range []any{int64(1024), float64(1024), json.Number("1024"), 1024} {
		want := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Service",
			"metadata":   map[string]any{"name": "metrics"},
			"spec":       map[string]any{"ports": []any{map[string]any{"port": float64(1024)}}},
		}}
		have := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Service",
			"metadata":   map[string]any{"name": "metrics", "uid": "abc"},
			"spec": map[string]any{"ports": []any{map[string]any{
				"port":       spelling,
				"protocol":   "TCP", // defaulted by the API server
				"targetPort": int64(1024),
			}}},
		}}
		if !operandUpToDate(have, want) {
			t.Errorf("a port spelled %T must compare equal to the declared float64", spelling)
		}
	}
	want := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]any{"name": "metrics"},
		"spec":     map[string]any{"ports": []any{map[string]any{"port": float64(1024)}}},
	}}
	have := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]any{"name": "metrics"},
		"spec":     map[string]any{"ports": []any{map[string]any{"port": int64(8080)}}},
	}}
	if operandUpToDate(have, want) {
		t.Error("a different number compared equal")
	}
}

// An explicitly-null declaration carries no intent (generated manifests
// ship `creationTimestamp: null`, a field the API server owns), and the
// spellings of "unset" — absent key, null, empty map, empty list — are
// one thing, because the API server's own encoding drops empty fields.
func TestOperandUpToDateNullAndEmpty(t *testing.T) {
	declared := mustObj(t, `apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: kubusan-csi
  creationTimestamp: null
  labels: {}
provisioner: kubusan.io
parameters: {}
`)
	stored := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "storage.k8s.io/v1",
		"kind":       "StorageClass",
		"metadata": map[string]any{
			"name":              "kubusan-csi",
			"creationTimestamp": "2026-12-14T10:00:00Z",
			"resourceVersion":   "1234",
			"uid":               "9b2a",
		},
		"provisioner":       "kubusan.io",
		"reclaimPolicy":     "Delete",
		"volumeBindingMode": "Immediate",
	}}
	if !operandUpToDate(stored, declared) {
		t.Error("null and empty declarations must not force a write")
	}
	// Clearing the value of a declared non-null field IS drift.
	cleared := stored.DeepCopy()
	cleared.Object["provisioner"] = nil
	if operandUpToDate(cleared, declared) {
		t.Error("a declared field someone cleared must force a write")
	}
	// A declared list that the stored object does not have at all is
	// drift too (the write adds it).
	withList := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "cm"},
		"data":     map[string]any{"a": "b"},
	}}
	bare := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "cm"},
	}}
	if operandUpToDate(bare, withList) {
		t.Error("a missing declared map must force a write")
	}
}

// Declared zero values: the API server omits zero-valued fields instead
// of storing them (omitempty), so `globalDefault: false` comes back as
// no field at all. Treating that as drift would put the PriorityClass —
// and every operand carrying a false/0/"" declaration — back on the
// write path forever. Found by the envtest pass of
// TestReconcileWritesOnlyOnChangeAgainstAPIServer.
func TestOperandUpToDateZeroValues(t *testing.T) {
	declared := mustObj(t, `apiVersion: scheduling.k8s.io/v1
kind: PriorityClass
metadata:
  name: kubusan-node-critical
value: 1000000000
globalDefault: false
preemptionPolicy: PreemptLowerPriority
`)
	stored := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "scheduling.k8s.io/v1",
		"kind":       "PriorityClass",
		"metadata": map[string]any{
			"name":              "kubusan-node-critical",
			"resourceVersion":   "7",
			"creationTimestamp": "2026-12-14T10:00:00Z",
		},
		"value":            int64(1000000000),
		"preemptionPolicy": "PreemptLowerPriority",
		"globalDefault":    nil, // omitted by the API server's encoding
	}}
	if !operandUpToDate(stored, declared) {
		t.Error("an omitted zero value must not be drift")
	}
	// Somebody flipped it: that IS drift, and the write must happen.
	flipped := stored.DeepCopy()
	flipped.Object["globalDefault"] = true
	if operandUpToDate(flipped, declared) {
		t.Error("a flipped declared flag must force a write")
	}
	// A declared non-zero value that went missing is drift too.
	lost := stored.DeepCopy()
	delete(lost.Object, "value")
	if operandUpToDate(lost, declared) {
		t.Error("a missing non-zero declaration must force a write")
	}
}

// A value that cannot be marshalled to JSON is never "equal": the
// comparison must fail toward writing, never toward skipping.
func TestOperandUpToDateUnmarshalable(t *testing.T) {
	unmarshalable := func() {}
	want := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "cm"},
		"data":     map[string]any{"fn": unmarshalable},
	}}
	have := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "cm"},
		"data":     map[string]any{"fn": unmarshalable},
	}}
	if operandUpToDate(have, want) {
		t.Error("a value that cannot be marshalled must not be reported as up to date")
	}
}
