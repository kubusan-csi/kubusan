// SPDX-License-Identifier: Apache-2.0

package node

import (
	"sort"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"kubusan.io/kubusan/internal/common/config"
)

// gatherLockdMetrics registers the recorder with a private registry,
// runs the given recording steps, and returns every emitted series as
// "<metric>|<label>=<value>,..." (labels sorted; values bare).
func gatherLockdMetrics(t *testing.T, rec *lockdMetricsRecorder, record func()) map[string]float64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	for _, c := range rec.collectors() {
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
			sort.Strings(lb)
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

func TestLockdMetricsLockspaceStartFailures(t *testing.T) {
	rec := newLockdMetricsRecorder()
	rec.NodeName = "node-a"
	got := gatherLockdMetrics(t, rec, func() {
		rec.recordLockspaceStartFailure("vg0")
		rec.recordLockspaceStartFailure("vg0")
		rec.recordLockspaceStartFailure("vg1")
	})
	if got["kubusan_lockspace_start_failures_total|node=node-a,vg=vg0"] != 2 {
		t.Errorf("vg0 failures = %v, want 2 (%v)",
			got["kubusan_lockspace_start_failures_total|node=node-a,vg=vg0"], got)
	}
	if got["kubusan_lockspace_start_failures_total|node=node-a,vg=vg1"] != 1 {
		t.Errorf("vg1 failures = %v, want 1 (%v)",
			got["kubusan_lockspace_start_failures_total|node=node-a,vg=vg1"], got)
	}
}

func TestLockdMetricsStaleLockspaceCounters(t *testing.T) {
	rec := newLockdMetricsRecorder()
	rec.NodeName = "node-b"
	got := gatherLockdMetrics(t, rec, func() {
		rec.recordStaleLockspaceClear()
		rec.recordStaleLockspaceClearFailure()
		rec.recordStaleLockspaceClearFailure()
		rec.recordStaleLockspaceRefusal()
	})
	const n = `node=node-b`
	if got["kubusan_stale_lockspace_clears_total|"+n] != 1 {
		t.Errorf("clears = %v, want 1 (%v)", got["kubusan_stale_lockspace_clears_total|"+n], got)
	}
	if got["kubusan_stale_lockspace_clear_failures_total|"+n] != 2 {
		t.Errorf("clear failures = %v, want 2 (%v)", got["kubusan_stale_lockspace_clear_failures_total|"+n], got)
	}
	if got["kubusan_stale_lockspace_refusals_total|"+n] != 1 {
		t.Errorf("refusals = %v, want 1 (%v)", got["kubusan_stale_lockspace_refusals_total|"+n], got)
	}
}

func TestLockdMetricsLockStackRestartReasons(t *testing.T) {
	rec := newLockdMetricsRecorder()
	rec.NodeName = "node-c"
	got := gatherLockdMetrics(t, rec, func() {
		rec.recordLockStackRestart(lockStackRestartHostIDMismatch)
		rec.recordLockStackRestart(lockStackRestartStaleLockspace)
		rec.recordLockStackRestart(lockStackRestartStaleLockspace)
	})
	if got["kubusan_lock_stack_restarts_total|node=node-c,reason=hostid-mismatch"] != 1 {
		t.Errorf("hostid-mismatch restarts = %v, want 1 (%v)",
			got["kubusan_lock_stack_restarts_total|node=node-c,reason=hostid-mismatch"], got)
	}
	if got["kubusan_lock_stack_restarts_total|node=node-c,reason=stale-lockspace"] != 2 {
		t.Errorf("stale-lockspace restarts = %v, want 2 (%v)",
			got["kubusan_lock_stack_restarts_total|node=node-c,reason=stale-lockspace"], got)
	}
}

func TestLockdMetricsHostIDMismatchSetAndDelete(t *testing.T) {
	rec := newLockdMetricsRecorder()
	rec.NodeName = "node-d"

	got := gatherLockdMetrics(t, rec, func() {
		rec.recordHostIDMismatch(true)
	})
	if got["kubusan_host_id_mismatch|node=node-d"] != 1 {
		t.Errorf("mismatch gauge = %v, want 1 (%v)", got["kubusan_host_id_mismatch|node=node-d"], got)
	}

	// Recovery removes the row instead of pinning a stale zero (the
	// inventory gauges' staleness rule): an absent row is the honest
	// "no mismatch verdict stands" signal.
	got = gatherLockdMetrics(t, rec, func() {
		rec.recordHostIDMismatch(true)
		rec.recordHostIDMismatch(false)
	})
	if _, ok := got["kubusan_host_id_mismatch|node=node-d"]; ok {
		t.Errorf("cleared mismatch must drop the row, got %v", got)
	}
	// Clearing without a standing row is a no-op (every clean
	// HostProvisioner pass runs it).
	got = gatherLockdMetrics(t, rec, func() {
		rec.recordHostIDMismatch(false)
	})
	if len(got) != 0 {
		t.Errorf("clean pass must emit nothing, got %v", got)
	}
}

func TestLockdMetricsNodeLabelDefaultsToLocalNode(t *testing.T) {
	old := config.LocalNodeName
	config.LocalNodeName = "node-env"
	t.Cleanup(func() { config.LocalNodeName = old })

	rec := newLockdMetricsRecorder() // zero NodeName = live default
	got := gatherLockdMetrics(t, rec, func() {
		rec.recordLockspaceStartFailure("vg0")
	})
	if got["kubusan_lockspace_start_failures_total|node=node-env,vg=vg0"] != 1 {
		t.Errorf("node label must default to config.LocalNodeName: %v", got)
	}
}
