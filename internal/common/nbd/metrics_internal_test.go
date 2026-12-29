// SPDX-License-Identifier: Apache-2.0

package nbd

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"kubusan.io/kubusan/internal/common/config"
)

// gatherNBDMetrics registers the package collectors with a private
// registry, runs the given recording steps, and returns every emitted
// series as "<metric>|<label>=<value>,..." -> value.  Tests isolate
// their rows by giving each its own node name (the collectors are
// process globals; unique labels keep tests order-independent).
func gatherNBDMetrics(t *testing.T, record func()) map[string]float64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	for _, c := range MetricsCollectors() {
		if err := reg.Register(c); err != nil {
			t.Fatal(err)
		}
	}
	record()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			lb := make([]string, 0, len(m.GetLabel()))
			for _, l := range m.GetLabel() {
				lb = append(lb, l.GetName()+"="+l.GetValue())
			}
			key := f.GetName() + "|" + strings.Join(lb, ",")
			if g := m.GetGauge(); g != nil {
				got[key] = g.GetValue()
				continue
			}
			got[key] = m.GetCounter().GetValue()
		}
	}
	return got
}

// useTestNode points the recorders' node label at a test-exclusive
// name so shared package collectors stay readable per test.
func useTestNode(t *testing.T, name string) {
	t.Helper()
	old := config.LocalNodeName
	config.LocalNodeName = name
	t.Cleanup(func() { config.LocalNodeName = old })
}

// nbdReconnectCount reads the current row of the reconnect counter for
// the test node through a private registry.  Counter rows only exist
// after their first increment, so a missing row reads as 0.
func nbdReconnectCount(t *testing.T) float64 {
	t.Helper()
	return gatherNBDMetrics(t, func() {})["kubusan_nbd_client_reconnects_total|node="+config.LocalNodeName]
}

func TestNBDMetricsConnectCounters(t *testing.T) {
	useTestNode(t, "nbd-node-a")
	got := gatherNBDMetrics(t, func() {
		recordClientConnectFailure()
		recordClientConnectFailure()
		RecordClientReconnect()
	})
	const n = `node=nbd-node-a`
	if got["kubusan_nbd_client_connect_failures_total|"+n] != 2 {
		t.Errorf("connect failures = %v, want 2 (%v)",
			got["kubusan_nbd_client_connect_failures_total|"+n], got)
	}
	if got["kubusan_nbd_client_reconnects_total|"+n] != 1 {
		t.Errorf("reconnects = %v, want 1 (%v)",
			got["kubusan_nbd_client_reconnects_total|"+n], got)
	}
}

func TestNBDMetricsExportStartFailureWrap(t *testing.T) {
	useTestNode(t, "nbd-node-b")
	// The wrap records on ANY StartExport error; a failing QMP dial
	// is the cheapest honest error this function can produce.
	orig := connectQmp
	connectQmp = func(context.Context) (*qemuStorageDaemonMonitor, error) {
		return nil, errors.New("test: no q-s-d")
	}
	t.Cleanup(func() { connectQmp = orig })

	got := gatherNBDMetrics(t, func() {
		if _, err := StartExport(context.Background(), "exp1", "/dev/null"); err == nil {
			t.Error("StartExport must fail without a QMP connection")
		}
	})
	if got["kubusan_nbd_export_start_failures_total|node=nbd-node-b"] != 1 {
		t.Errorf("export start failures = %v, want 1 (%v)",
			got["kubusan_nbd_export_start_failures_total|node=nbd-node-b"], got)
	}
}

func TestNBDMetricsDegradedGaugeSetAndForget(t *testing.T) {
	useTestNode(t, "nbd-node-c")
	const row = `kubusan_nbd_export_degraded|export=vol-7,node=nbd-node-c`

	// Degradation pins the row at 1; recovery REMOVES it instead of
	// exporting a stale zero (the thin-pool gauges' honesty rule).
	got := gatherNBDMetrics(t, func() {
		RecordExportDegraded("vol-7", true)
	})
	if got[row] != 1 {
		t.Errorf("degraded row = %v, want 1 (%v)", got[row], got)
	}

	got = gatherNBDMetrics(t, func() {
		RecordExportDegraded("vol-7", true)
		RecordExportDegraded("vol-7", false)
	})
	if _, ok := got[row]; ok {
		t.Errorf("recovered export must drop its row, got %v", got)
	}

	// Forgetting an export that never degraded is a no-op (the
	// NotFound path runs it on every deleted CR).
	got = gatherNBDMetrics(t, func() {
		RecordExportDegraded("never-seen", false)
	})
	if _, ok := got[`kubusan_nbd_export_degraded|export=never-seen,node=nbd-node-c`]; ok {
		t.Errorf("forgetting an unknown export must emit nothing: %v", got)
	}
}
