// SPDX-License-Identifier: Apache-2.0

// Package conditions correlates CR status conditions with the Prometheus
// series that explain them (issue #484, "Deep Insights" gap 3).
//
// An operator who reads a pain condition with `kubectl describe` should
// not have to guess which metric to chart next.  Controllers therefore
// compose their condition messages through Message(), which prefixes the
// documented series selector for exactly that condition ("see metric
// kubusan_vg_free_bytes{node="w1",vg="fast"}: ...") - the label values
// come from the object the condition speaks about, so the selector is
// copy-paste ready for PromQL.  The alerts over these series carry the
// runbook_url annotation (deploy/kubernetes/metrics/recording-rules.yaml),
// so the chain condition -> series -> alert -> runbook never requires
// inventing a query.
//
// This map is the code-side single source of truth; the table in
// docs/15-alert-runbooks.md ("From conditions to metrics") mirrors it
// together with the alerts and runbook anchors.  The unit test pins both
// directions, so a new reason either gets a row (map + docs) or is
// explicitly documented as having no explanatory series - never silence.
package conditions

import (
	"strconv"
	"strings"
)

// MessagePrefix opens every annotated condition message.  It is part of
// the observable contract (docs/15): operators and tests grep for it.
const MessagePrefix = "see metric "

// The selector label names, pinned to the series labels of
// docs/5 "Metrics" (node, vg, pool on the thin-pool gauges; storage, vg
// on the KubuSanStorage trio; node alone on the node disk records).
const (
	labelNode    = "node"
	labelVG      = "vg"
	labelStorage = "storage"
)

// seriesVGExists backs both terminal VolumeGroupMissing verdicts and
// the setup-failure abnormality - one name, one truth (invmetrics.go).
const seriesVGExists = "kubusan_storage_vg_exists"

// binding is one documented mapping row: the series to chart and the
// labels the selector pins from the condition's object, in canonical
// (declaration) order so the rendered selector is deterministic.
type binding struct {
	series string
	labels []string
}

// correlations maps "<kind>/<conditionType>/<reason>" onto its
// explanatory series.  Call sites pass the API constants (the conditions
// package test builds the keys from api/v1alpha1 and autoextend so the
// literals cannot drift); reasons deliberately absent here have no
// metric that explains them and their message stays as written - see
// the docs/15 table for the reasoning per row.
var correlations = map[string]binding{
	// ThinPoolLv: autoextend declared the VG exhausted from exactly this
	// gauge; KubuSanVGSpaceLow alerts on the same ratio (docs/15).
	"ThinPoolLv/Expandable/VGFreeExhausted": {
		series: "kubusan_vg_free_bytes",
		labels: []string{labelNode, labelVG},
	},

	// KubuSanStorage coverage: the per-node inventory rows are the
	// reports the verdict counts - a silent node is precisely the node
	// whose rows are gone; the device rows show which wwid fewer nodes
	// see.
	"KubuSanStorage/Covered/MissingNodeReports": {
		series: "kubusan_inventory_node_device_size_bytes",
		labels: []string{labelVG},
	},
	"KubuSanStorage/Covered/DevicesNotVisible": {
		series: "kubusan_inventory_device_seen_on_nodes",
		labels: []string{labelVG},
	},

	// KubuSanStorage abnormal: the distilled trio is what the probes
	// aggregate onto the CR; KubuSanVGStatusDrift alerts when it
	// diverges from the nodes' own reading (docs/15).
	"KubuSanStorage/Abnormal/ProbeErrors": {
		series: "kubusan_storage_vg_free_bytes",
		labels: []string{labelStorage, labelVG},
	},
	"KubuSanStorage/Abnormal/SetupFailures": {
		series: seriesVGExists,
		labels: []string{labelStorage, labelVG},
	},

	// Terminal Volume/Snapshot verdicts: VolumeGroupMissing is decided
	// from exactly this gauge (internal/manager/cluster/
	// terminal_failure.go - the fleet inventory says the VG is absent).
	// InvalidSpec has no row on purpose: no series explains a spec
	// rejection, the message is the whole story there.
	"Volume/Failed/VolumeGroupMissing": {
		series: seriesVGExists,
		labels: []string{labelVG},
	},
	"Snapshot/Failed/VolumeGroupMissing": {
		series: seriesVGExists,
		labels: []string{labelVG},
	},

	// Maintenance waits: a blocker is a volume STILL DOING WORK on the
	// node; the per-node throughput record tells the operator whether
	// the wait has any I/O left to drain (docs/14 runbook).
	"KubuSanNodeMaintenance/Blocked/VolumesInUse": {
		series: "kubusan:node_disk_megabytes_per_second",
		labels: []string{labelNode},
	},
	"KubuSanNodeMaintenance/Blocked/DisruptionBudget": {
		series: "kubusan:node_disk_megabytes_per_second",
		labels: []string{labelNode},
	},
}

// Key builds the correlation key for one condition.  Exported so tests
// (and only they) can rebuild the documented table from the API
// constants instead of retyping literals.
func Key(kind, conditionType, reason string) string {
	return kind + "/" + conditionType + "/" + reason
}

// Reference returns the documented selector for the condition -
// `kubusan_vg_free_bytes{node="w1",vg="fast"}` - or "" when the triple
// has no correlation or any required label value is missing or cannot
// be quoted into a selector (a selector with an empty or escaped value
// would lie, so the reference is dropped and the message stands alone).
func Reference(kind, conditionType, reason string, labels map[string]string) string {
	b, ok := correlations[Key(kind, conditionType, reason)]
	if !ok {
		return ""
	}
	pairs := make([]string, 0, len(b.labels))
	for _, name := range b.labels {
		value := labels[name]
		if value == "" || strings.ContainsAny(value, "\"\\\n\r") {
			return ""
		}
		pairs = append(pairs, name+"="+strconv.Quote(value))
	}
	return b.series + "{" + strings.Join(pairs, ",") + "}"
}

// Message composes a condition message: the documented metric reference
// first (the task's contract: `kubectl describe` shows the Prometheus
// path before the prose), then the human explanation.  Conditions whose
// triple is not in the map - or whose labels are incomplete - keep
// exactly the explanation unchanged, so unmapped conditions never see a
// format change.
func Message(kind, conditionType, reason string, labels map[string]string, explanation string) string {
	ref := Reference(kind, conditionType, reason, labels)
	if ref == "" {
		return explanation
	}
	if explanation == "" {
		return MessagePrefix + ref
	}
	return MessagePrefix + ref + ": " + explanation
}
