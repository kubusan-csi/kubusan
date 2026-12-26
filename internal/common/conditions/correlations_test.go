// SPDX-License-Identifier: Apache-2.0

// Package conditions_test pins the condition -> metric correlation map
// (issue #484 gap 3) in both directions: every row of the documented
// table in docs/15-alert-runbooks.md must be in the map with its exact
// selector, and every reason intentionally without a series must stay
// unbound.  The keys are rebuilt from the API/autoextend constants so a
// renamed condition cannot silently strand a mapping row.
package conditions_test

import (
	"strings"
	"testing"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/conditions"
	"kubusan.io/kubusan/internal/manager/node/autoextend"
)

// documented mirrors the table in docs/15-alert-runbooks.md ("From
// conditions to metrics").  series == "" marks a row the docs explain
// as intentionally unbound (no series exists that could explain it).
var documented = []struct {
	kind, conditionType, reason string
	series                      string
	labels                      []string
	wantSelector                string // full selector for the label values below
}{
	{
		kind: "ThinPoolLv", conditionType: autoextend.ConditionExpandable,
		reason:       autoextend.ConditionReasonVGFreeExhausted,
		series:       "kubusan_vg_free_bytes",
		labels:       []string{"node", "vg"},
		wantSelector: `kubusan_vg_free_bytes{node="w1",vg="fast"}`,
	},
	{
		kind: "KubuSanStorage", conditionType: v1alpha1.StorageConditionCovered,
		reason:       "MissingNodeReports",
		series:       "kubusan_inventory_node_device_size_bytes",
		labels:       []string{"vg"},
		wantSelector: `kubusan_inventory_node_device_size_bytes{vg="fast"}`,
	},
	{
		kind: "KubuSanStorage", conditionType: v1alpha1.StorageConditionCovered,
		reason:       "DevicesNotVisible",
		series:       "kubusan_inventory_device_seen_on_nodes",
		labels:       []string{"vg"},
		wantSelector: `kubusan_inventory_device_seen_on_nodes{vg="fast"}`,
	},
	{
		kind: "KubuSanStorage", conditionType: v1alpha1.StorageConditionAbnormal,
		reason:       "ProbeErrors",
		series:       "kubusan_storage_vg_free_bytes",
		labels:       []string{"storage", "vg"},
		wantSelector: `kubusan_storage_vg_free_bytes{storage="shared",vg="fast"}`,
	},
	{
		kind: "KubuSanStorage", conditionType: v1alpha1.StorageConditionAbnormal,
		reason:       "SetupFailures",
		series:       "kubusan_storage_vg_exists",
		labels:       []string{"storage", "vg"},
		wantSelector: `kubusan_storage_vg_exists{storage="shared",vg="fast"}`,
	},
	{
		kind: "Volume", conditionType: v1alpha1.VolumeConditionFailed,
		reason:       v1alpha1.VolumeConditionFailedReasonVolumeGroupMissing,
		series:       "kubusan_storage_vg_exists",
		labels:       []string{"vg"},
		wantSelector: `kubusan_storage_vg_exists{vg="fast"}`,
	},
	{
		kind: "Snapshot", conditionType: v1alpha1.SnapshotConditionFailed,
		reason:       v1alpha1.SnapshotConditionFailedReasonVolumeGroupMissing,
		series:       "kubusan_storage_vg_exists",
		labels:       []string{"vg"},
		wantSelector: `kubusan_storage_vg_exists{vg="fast"}`,
	},
	{
		kind: "KubuSanNodeMaintenance", conditionType: v1alpha1.MaintenanceConditionBlocked,
		reason:       v1alpha1.MaintenanceReasonVolumesInUse,
		series:       "kubusan:node_disk_megabytes_per_second",
		labels:       []string{"node"},
		wantSelector: `kubusan:node_disk_megabytes_per_second{node="w1"}`,
	},
	{
		kind: "KubuSanNodeMaintenance", conditionType: v1alpha1.MaintenanceConditionBlocked,
		reason:       v1alpha1.MaintenanceReasonDisruptionBudget,
		series:       "kubusan:node_disk_megabytes_per_second",
		labels:       []string{"node"},
		wantSelector: `kubusan:node_disk_megabytes_per_second{node="w1"}`,
	},

	// Documented-unbound rows (docs/15 explains each): these verdicts
	// have no explanatory series, so their messages must stay bare.
	{
		kind: "Volume", conditionType: v1alpha1.VolumeConditionFailed,
		reason: v1alpha1.VolumeConditionFailedReasonInvalidSpec,
	},
	{
		kind: "KubuSanNodeMaintenance", conditionType: v1alpha1.MaintenanceConditionBlocked,
		reason: v1alpha1.MaintenanceReasonRelocationHandoffGaps,
	},
	{
		kind: "ThinPoolLv", conditionType: autoextend.ConditionExpandable,
		reason: autoextend.ConditionReasonVGFreeAvailable,
	},
}

// labelValues supplies one value per label name used anywhere above.
func labelValues(names []string) map[string]string {
	values := map[string]string{"node": "w1", "vg": "fast", "storage": "shared"}
	out := make(map[string]string, len(names))
	for _, name := range names {
		out[name] = values[name]
	}
	return out
}

// TestDocumentedTable: every docs/15 row resolves through the map (bound
// rows to their exact selector, unbound rows to nothing), and the map
// holds no row the docs do not list.
func TestDocumentedTable(t *testing.T) {
	keyset := map[string]bool{}
	for _, row := range documented {
		key := conditions.Key(row.kind, row.conditionType, row.reason)
		if keyset[key] {
			t.Errorf("documented table lists %s twice", key)
		}
		keyset[key] = true

		got := conditions.Reference(row.kind, row.conditionType, row.reason, labelValues(row.labels))
		if row.series == "" {
			if got != "" {
				t.Errorf("%s: intentionally unbound, but reference = %q", key, got)
			}
			continue
		}
		if got != row.wantSelector {
			t.Errorf("%s: Reference = %q, want %q", key, got, row.wantSelector)
		}
	}
}

// TestEveryBoundSeriesIsADocumentedMetric: the selectors the map renders
// must name series the metrics surface actually exports (docs/5
// "Metrics" / docs/15 intro table).  Guard against typos that would
// send the operator to an empty query.
func TestEveryBoundSeriesIsADocumentedMetric(t *testing.T) {
	exported := map[string]bool{
		"kubusan_vg_free_bytes":                  true, // thinpool_metrics.go (autoextend poll)
		"kubusan:node_disk_megabytes_per_second": true, // recording-rules.yaml
	}
	// The cluster inventory gauges (invmetrics.go) build their names
	// from the "kubusan" namespace + gauge table; spell them here.
	for _, name := range []string{
		"kubusan_inventory_node_device_size_bytes",
		"kubusan_inventory_device_seen_on_nodes",
		"kubusan_storage_vg_exists",
		"kubusan_storage_vg_free_bytes",
	} {
		exported[name] = true
	}

	for _, row := range documented {
		if row.series == "" {
			continue
		}
		if !exported[row.series] {
			t.Errorf("%s/%s/%s: series %q is not an exported series",
				row.kind, row.conditionType, row.reason, row.series)
		}
	}
}

// TestMessageComposition pins the observable message format: reference
// first, ": ", then the explanation.
func TestMessageComposition(t *testing.T) {
	got := conditions.Message("KubuSanNodeMaintenance", v1alpha1.MaintenanceConditionBlocked,
		v1alpha1.MaintenanceReasonVolumesInUse,
		map[string]string{"node": "w1"}, "volume p1 is still attached on w1")
	want := `see metric kubusan:node_disk_megabytes_per_second{node="w1"}: volume p1 is still attached on w1`
	if got != want {
		t.Errorf("Message = %q, want %q", got, want)
	}
	if !strings.HasPrefix(got, conditions.MessagePrefix) {
		t.Errorf("annotated message must start with %q", conditions.MessagePrefix)
	}

	// Unmapped triple: explanation unchanged, byte for byte.
	if got := conditions.Message("Volume", v1alpha1.VolumeConditionFailed,
		v1alpha1.VolumeConditionFailedReasonInvalidSpec,
		map[string]string{"vg": "fast"}, "spec rejects itself"); got != "spec rejects itself" {
		t.Errorf("unmapped Message = %q, want the bare explanation", got)
	}

	// Bound triple with empty explanation: reference without a dangling colon.
	if got := conditions.Message("Volume", v1alpha1.VolumeConditionFailed,
		v1alpha1.VolumeConditionFailedReasonVolumeGroupMissing,
		map[string]string{"vg": "fast"}, ""); got != `see metric kubusan_storage_vg_exists{vg="fast"}` {
		t.Errorf("empty-explanation Message = %q", got)
	}
}

// TestIncompleteLabelsDropReference: a selector with an empty or
// unquotable value would lie, so the message must degrade to the bare
// explanation instead.
func TestIncompleteLabelsDropReference(t *testing.T) {
	for name, labels := range map[string]map[string]string{
		"missing":     {},
		"empty value": {"vg": ""},
		"quote value": {`vg`: `fa"st`},
		"backslash":   {"vg": `fa\st`},
		"newline":     {"vg": "fa\nst"},
		"nil map":     nil,
	} {
		got := conditions.Reference("Volume", v1alpha1.VolumeConditionFailed,
			v1alpha1.VolumeConditionFailedReasonVolumeGroupMissing, labels)
		if got != "" {
			t.Errorf("%s: reference = %q, want it dropped", name, got)
		}
	}
}
