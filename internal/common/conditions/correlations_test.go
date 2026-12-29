// SPDX-License-Identifier: Apache-2.0

// Package conditions_test pins the condition -> metric correlation map
// (issue #484 gap 3) in both directions: every row of the documented
// table in docs/15-alert-runbooks.md must be in the map with its exact
// selector, and every reason intentionally without a series must stay
// unbound.  The keys are rebuilt from the API/autoextend constants so a
// renamed condition cannot silently strand a mapping row.
package conditions_test

import (
	"os"
	"strings"
	"testing"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/conditions"
	"kubusan.io/kubusan/internal/manager/node/autoextend"
)

// documented mirrors the table in docs/15-alert-runbooks.md ("From
// conditions to metrics").  series == "" marks a row the docs explain
// as intentionally unbound (no series exists that could explain it).
// runbook names the docs/15 anchor of the alert that rules over the
// series - Message() appends its URL, so the test also pins that the
// anchor is a real docs/15 section and a real runbook_url annotation.
var documented = []struct {
	kind, conditionType, reason string
	series                      string
	labels                      []string
	wantSelector                string // full selector for the label values below
	runbook                     string // docs/15 anchor of the alerting rule, "" if none
}{
	{
		kind: "ThinPoolLv", conditionType: autoextend.ConditionExpandable,
		reason:       autoextend.ConditionReasonVGFreeExhausted,
		series:       "kubusan_vg_free_bytes",
		labels:       []string{"node", "vg"},
		wantSelector: `kubusan_vg_free_bytes{node="w1",vg="fast"}`,
		runbook:      "kubusanvgspacelow",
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
		kind: "KubuSanStorage", conditionType: v1alpha1.StorageConditionConfigured,
		reason:       "VGNotFound",
		series:       "kubusan_storage_vg_exists",
		labels:       []string{"storage", "vg"},
		wantSelector: `kubusan_storage_vg_exists{storage="shared",vg="fast"}`,
	},
	{
		kind: "KubuSanStorage", conditionType: v1alpha1.StorageConditionConfigured,
		reason:       "PVSetMismatch",
		series:       "kubusan_inventory_device_pv_on_nodes",
		labels:       []string{"vg"},
		wantSelector: `kubusan_inventory_device_pv_on_nodes{vg="fast"}`,
	},
	{
		kind: "KubuSanStorage", conditionType: v1alpha1.StorageConditionSetup,
		reason:       "Failed",
		series:       "kubusan_storage_vg_exists",
		labels:       []string{"storage", "vg"},
		wantSelector: `kubusan_storage_vg_exists{storage="shared",vg="fast"}`,
	},
	{
		kind: "KubuSanStorage", conditionType: v1alpha1.StorageConditionAbnormal,
		reason:       "ProbeErrors",
		series:       "kubusan_storage_vg_free_bytes",
		labels:       []string{"storage", "vg"},
		wantSelector: `kubusan_storage_vg_free_bytes{storage="shared",vg="fast"}`,
		runbook:      "kubusanvgstatusdrift",
	},
	{
		kind: "KubuSanStorage", conditionType: v1alpha1.StorageConditionAbnormal,
		reason:       "SetupFailures",
		series:       "kubusan_storage_vg_exists",
		labels:       []string{"storage", "vg"},
		wantSelector: `kubusan_storage_vg_exists{storage="shared",vg="fast"}`,
	},
	{
		kind: "KubuSanStorage", conditionType: v1alpha1.StorageConditionHostIDMismatch,
		reason:       "SanlockDaemonStaleHostID",
		series:       "kubusan_host_id_mismatch",
		labels:       []string{"node"},
		wantSelector: `kubusan_host_id_mismatch{node="w1"}`,
		runbook:      "kubusanhostidmismatch",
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
		kind: "NBDExport", conditionType: v1alpha1.NBDExportConditionAvailable,
		reason:       "DeviceError",
		series:       "kubusan_nbd_export_degraded",
		labels:       []string{"node", "export"},
		wantSelector: `kubusan_nbd_export_degraded{node="w1",export="vol-x"}`,
		runbook:      "kubusannbdexportdegraded",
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
	{
		kind: "KubuSanStorage", conditionType: v1alpha1.StorageConditionConfigured,
		reason: "VGNotVisibleEverywhere",
	},
	{
		kind: "KubuSanStorage", conditionType: v1alpha1.StorageConditionSetup,
		reason: "NotAuthorized",
	},
	{
		kind: "KubuSanStorage", conditionType: v1alpha1.StorageConditionSetup,
		reason: "BlockedCoverage",
	},
	{
		kind: "KubuSanStorage", conditionType: v1alpha1.StorageConditionHostIDMismatch,
		reason: "DaemonHostIDAgrees",
	},
	{
		kind: "NBDExport", conditionType: v1alpha1.NBDExportConditionAvailable,
		reason: "Deleting",
	},
}

// labelValues supplies one value per label name used anywhere above.
func labelValues(names []string) map[string]string {
	values := map[string]string{"node": "w1", "vg": "fast", "storage": "shared", "export": "vol-x"}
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
		wantRunbook := ""
		if row.runbook != "" {
			wantRunbook = conditions.RunbookBase + "#" + row.runbook
		}
		if rb := conditions.Runbook(row.kind, row.conditionType, row.reason); rb != wantRunbook {
			t.Errorf("%s: Runbook = %q, want %q", key, rb, wantRunbook)
		}
	}
}

// TestEveryBoundSeriesIsADocumentedMetric: the selectors the map renders
// must name series the metrics surface actually exports (docs/5
// "Metrics" / docs/15 intro table).  Guard against typos that would
// send the operator to an empty query.
func TestEveryBoundSeriesIsADocumentedMetric(t *testing.T) {
	exported := map[string]bool{
		"kubusan_vg_free_bytes":                  true, // vg_metrics.go (storage probe + autoextend poll)
		"kubusan:node_disk_megabytes_per_second": true, // recording-rules.yaml
	}
	// The cluster inventory gauges (invmetrics.go) build their names
	// from the "kubusan" namespace + gauge table; spell them here.
	for _, name := range []string{
		"kubusan_inventory_node_device_size_bytes",
		"kubusan_inventory_device_seen_on_nodes",
		"kubusan_inventory_device_pv_on_nodes",
		"kubusan_storage_vg_exists",
		"kubusan_storage_vg_free_bytes",
	} {
		exported[name] = true
	}
	// The wave-2 node-side gauges (nbd/metrics.go, lockd_metrics.go).
	for _, name := range []string{
		"kubusan_nbd_export_degraded",
		"kubusan_host_id_mismatch",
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

// TestMessageRunbookTail pins the runbook suffix for rows whose
// referenced series has an alerting rule with a docs/15 runbook: the
// URL rides at the end of the message, and only on those rows - the
// runbook-less bindings (VolumeGroupMissing above) keep the plain form.
func TestMessageRunbookTail(t *testing.T) {
	got := conditions.Message("NBDExport", v1alpha1.NBDExportConditionAvailable, "DeviceError",
		map[string]string{"node": "w1", "export": "vol-x"}, "unexpected NBD server error")
	want := `see metric kubusan_nbd_export_degraded{node="w1",export="vol-x"}` +
		`: unexpected NBD server error (runbook ` + conditions.RunbookBase + `#kubusannbdexportdegraded)`
	if got != want {
		t.Errorf("Message = %q, want %q", got, want)
	}

	// Degraded reference (no usable labels): no runbook tail either -
	// the bare explanation is the whole message, as always.
	if got := conditions.Message("NBDExport", v1alpha1.NBDExportConditionAvailable, "DeviceError",
		nil, "unexpected NBD server error"); got != "unexpected NBD server error" {
		t.Errorf("degraded Message = %q, want the bare explanation", got)
	}
}

// TestRunbookTailsPointAtShippedAlerts closes the chain across files:
// every runbook anchor in the documented table must be (a) a real
// section of docs/15-alert-runbooks.md and (b) the exact target of a
// runbook_url annotation of a shipped alert rule
// (deploy/kubernetes/metrics/recording-rules.yaml).  A condition may
// only promise a runbook the deployment actually ships.
func TestRunbookTailsPointAtShippedAlerts(t *testing.T) {
	docs, err := os.ReadFile("../../../docs/15-alert-runbooks.md")
	if err != nil {
		t.Fatalf("reading docs/15: %v", err)
	}
	rules, err := os.ReadFile("../../../deploy/kubernetes/metrics/recording-rules.yaml")
	if err != nil {
		t.Fatalf("reading recording-rules.yaml: %v", err)
	}

	// The GitHub anchor slug of every "## <heading>" in docs/15: lower
	// case, spaces to hyphens - the alerts' runbook_url convention.
	anchors := map[string]bool{}
	for _, line := range strings.Split(string(docs), "\n") {
		if !strings.HasPrefix(line, "## ") {
			continue
		}
		heading := strings.TrimSpace(strings.TrimPrefix(line, "## "))
		anchors[strings.ToLower(strings.ReplaceAll(heading, " ", "-"))] = true
	}

	for _, row := range documented {
		if row.runbook == "" {
			continue
		}
		if !anchors[row.runbook] {
			t.Errorf("%s/%s/%s: runbook anchor %q is not a docs/15 section heading",
				row.kind, row.conditionType, row.reason, row.runbook)
		}
		url := conditions.RunbookBase + "#" + row.runbook
		if !strings.Contains(string(rules), url) {
			t.Errorf("%s/%s/%s: %s is not the runbook_url of a shipped alert",
				row.kind, row.conditionType, row.reason, url)
		}
	}
}
