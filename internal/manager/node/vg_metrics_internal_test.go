// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/node/autoextend"
)

// gatherVGMetrics registers the recorder with a private registry, runs
// the given recording steps, and returns every emitted series as
// "<metric>|<node>|<vg>" -> value (the vgSpaceRecorder pattern of
// gatherPoolMetrics).
func gatherVGMetrics(t *testing.T, rec *vgSpaceRecorder, record func()) map[string]float64 {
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
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			got[f.GetName()+"|"+labels["node"]+"|"+labels["vg"]] = m.GetGauge().GetValue()
		}
	}
	return got
}

// The core of issue #646: a node WITHOUT any pool must export the VG
// row as soon as its storage probe sees the VG (acm2 in the lab had no
// series at all).
func TestVGSpaceProbeFeederEmitsRowWithoutPool(t *testing.T) {
	rec := newVGSpaceRecorder()
	rec.NodeName = "acm2"
	got := gatherVGMetrics(t, rec, func() {
		rec.recordProbe("wizard", "kubusan-vg", v1alpha1.NodeStorageState{
			VgVisible:   true,
			VgFreeBytes: 3 * metricsGiB,
			VgSizeBytes: 10 * metricsGiB,
		})
	})
	if got["kubusan_vg_free_bytes|acm2|kubusan-vg"] != 3*float64(metricsGiB) {
		t.Errorf("vg free bytes = %v, want %v",
			got["kubusan_vg_free_bytes|acm2|kubusan-vg"], 3*metricsGiB)
	}
	if got["kubusan_vg_size_bytes|acm2|kubusan-vg"] != 10*float64(metricsGiB) {
		t.Errorf("vg size bytes = %v, want %v",
			got["kubusan_vg_size_bytes|acm2|kubusan-vg"], 10*metricsGiB)
	}
}

// Staleness, probe side: the VG going invisible (or a failing probe)
// releases the row - no birth value left behind; the next sighting
// recreates it.
func TestVGSpaceInvisibleVGReleasesRow(t *testing.T) {
	rec := newVGSpaceRecorder()
	rec.NodeName = "node-a"
	visible := v1alpha1.NodeStorageState{VgVisible: true, VgFreeBytes: 7, VgSizeBytes: 10}
	invisible := v1alpha1.NodeStorageState{VgVisible: false}

	// Invisible from the start: nothing is exported (the wizard's
	// documented starting state must not produce a zero row).
	got := gatherVGMetrics(t, rec, func() { rec.recordProbe("wizard", "vg0", invisible) })
	if len(got) != 0 {
		t.Fatalf("an invisible VG must export nothing, got %v", got)
	}

	got = gatherVGMetrics(t, rec, func() {
		rec.recordProbe("wizard", "vg0", visible)
		rec.recordProbe("wizard", "vg0", invisible)
	})
	if _, ok := got["kubusan_vg_free_bytes|node-a|vg0"]; ok {
		t.Errorf("stale vg free bytes row after the VG went invisible: %v", got)
	}
	if _, ok := got["kubusan_vg_size_bytes|node-a|vg0"]; ok {
		t.Errorf("stale vg size bytes row after the VG went invisible: %v", got)
	}

	got = gatherVGMetrics(t, rec, func() { rec.recordProbe("wizard", "vg0", visible) })
	if got["kubusan_vg_free_bytes|node-a|vg0"] != 7 {
		t.Errorf("a re-visible VG must export its fresh reading again: %v", got)
	}
}

// A CR's VG re-point (spec.vgName edit) moves the source's view: the
// old VG's row goes with it (nobody else holds it), the new VG gets a
// row.
func TestVGSpaceProbeRepointMovesView(t *testing.T) {
	rec := newVGSpaceRecorder()
	rec.NodeName = "node-a"
	vis := func(free int64) v1alpha1.NodeStorageState {
		return v1alpha1.NodeStorageState{VgVisible: true, VgFreeBytes: free, VgSizeBytes: 10}
	}
	got := gatherVGMetrics(t, rec, func() {
		rec.recordProbe("wizard", "vg-old", vis(5))
		rec.recordProbe("wizard", "vg-new", vis(6))
	})
	if _, ok := got["kubusan_vg_free_bytes|node-a|vg-old"]; ok {
		t.Errorf("the old VG must lose the row when the CR re-points: %v", got)
	}
	if got["kubusan_vg_free_bytes|node-a|vg-new"] != 6 {
		t.Errorf("new VG row = %v, want 6: %v", got["kubusan_vg_free_bytes|node-a|vg-new"], got)
	}
}

// The row survives as long as ANY view holds it: the probe releasing
// (CR deleted, probe error) must not drop a row an active pool still
// reports, and vice versa.
func TestVGSpaceRowSurvivesUntilLastView(t *testing.T) {
	rec := newVGSpaceRecorder()
	rec.NodeName = "node-c"
	got := gatherVGMetrics(t, rec, func() {
		rec.recordProbe("wizard", "vg0", v1alpha1.NodeStorageState{
			VgVisible: true, VgFreeBytes: 4, VgSizeBytes: 10,
		})
		rec.recordPoolProbe("vg0", "pool0", &autoextend.PoolUsage{HasData: true})
		rec.set("vg0", autoextend.VGSpace{FreeBytes: 4, TotalBytes: 10})
		// Probe side goes away; the pool view holds the row.
		rec.release(vgViewSourceProbe + "wizard")
	})
	if got["kubusan_vg_free_bytes|node-c|vg0"] != 4 {
		t.Errorf("the pool view must keep the row: %v", got)
	}

	got = gatherVGMetrics(t, rec, func() {
		rec.recordPoolProbe("vg0", "pool0", nil) // absent pool releases
	})
	if _, ok := got["kubusan_vg_free_bytes|node-c|vg0"]; ok {
		t.Errorf("the row must go with its last view: %v", got)
	}
}

// The acm1 regression from the issue: a pool that moved away (usage
// probe going blind/absent) used to leave the VG row pinned at its
// birth value forever.  With the view refcount the row disappears the
// moment the last feeder loses sight.
func TestVGSpacePoolGoingBlindDropsFrozenRow(t *testing.T) {
	rec := newVGSpaceRecorder()
	rec.NodeName = "acm1"
	active := &autoextend.PoolUsage{HasData: true}
	for name, blind := range map[string]*autoextend.PoolUsage{
		"absent":   nil,
		"inactive": {},
	} {
		got := gatherVGMetrics(t, rec, func() {
			rec.recordPoolProbe("vg0", "pool-mine", active)
			rec.set("vg0", autoextend.VGSpace{FreeBytes: 9, TotalBytes: 10})
			rec.recordPoolProbe("vg0", "pool-mine", blind)
		})
		if _, ok := got["kubusan_vg_free_bytes|acm1|vg0"]; ok {
			t.Errorf("%s case: the pool-side row must not pin its last value: %v", name, got)
		}
	}
}

// Both feeders of one node write the SAME (node,vg) series - the
// freshest reading wins and no second series appears (the duplicate-
// owner conflict the single recorder prevents).
func TestVGSpaceFeedersShareOneRow(t *testing.T) {
	rec := newVGSpaceRecorder()
	rec.NodeName = "acm3"
	got := gatherVGMetrics(t, rec, func() {
		rec.recordPoolProbe("vg0", "pool0", &autoextend.PoolUsage{HasData: true})
		rec.set("vg0", autoextend.VGSpace{FreeBytes: 3 * metricsGiB, TotalBytes: 10 * metricsGiB})
		// The 60 s storage probe answers with a fresher reading.
		rec.recordProbe("wizard", "vg0", v1alpha1.NodeStorageState{
			VgVisible: true, VgFreeBytes: 5 * metricsGiB, VgSizeBytes: 12 * metricsGiB,
		})
	})
	if got["kubusan_vg_free_bytes|acm3|vg0"] != 5*float64(metricsGiB) {
		t.Errorf("probe reading must overwrite the poller's: %v", got)
	}
	if got["kubusan_vg_size_bytes|acm3|vg0"] != 12*float64(metricsGiB) {
		t.Errorf("probe size must overwrite the poller's: %v", got)
	}
	// Exactly one row per metric for this VG: the private-registry
	// gather would have listed every duplicate separately anyway.
	count := 0
	for key := range got {
		if key == "kubusan_vg_free_bytes|acm3|vg0" || key == "kubusan_vg_size_bytes|acm3|vg0" {
			count++
		}
	}
	if count != 2 {
		t.Errorf("want exactly the two vg rows, got %v", got)
	}
}

// A KubuSanStorage and a ThinPoolLv may share a name; the view sources
// must not collide.
func TestVGSpaceSourcePrefixesIsolateKinds(t *testing.T) {
	rec := newVGSpaceRecorder()
	rec.NodeName = "node-a"
	got := gatherVGMetrics(t, rec, func() {
		rec.report(vgViewSourceProbe+"shared", "vg-a", autoextend.VGSpace{FreeBytes: 1, TotalBytes: 2})
		rec.report(vgViewSourcePool+"shared", "vg-b", autoextend.VGSpace{FreeBytes: 3, TotalBytes: 4})
		rec.release(vgViewSourceProbe + "shared")
	})
	if _, ok := got["kubusan_vg_free_bytes|node-a|vg-a"]; ok {
		t.Errorf("releasing the probe source must not keep vg-a: %v", got)
	}
	if got["kubusan_vg_free_bytes|node-a|vg-b"] != 3 {
		t.Errorf("the pool source's row must be untouched: %v", got)
	}
}

func TestVGSpaceNodeLabelDefaultsToLocalNode(t *testing.T) {
	old := config.LocalNodeName
	config.LocalNodeName = "node-env"
	t.Cleanup(func() { config.LocalNodeName = old })

	rec := newVGSpaceRecorder() // zero NodeName = live default
	got := gatherVGMetrics(t, rec, func() {
		rec.report(vgViewSourceProbe+"wizard", "vg0", autoextend.VGSpace{FreeBytes: 1, TotalBytes: 2})
	})
	if got["kubusan_vg_free_bytes|node-env|vg0"] != 1 {
		t.Errorf("node label must default to config.LocalNodeName: %v", got)
	}
}

// End-to-end wiring of the probe feeder: Reconcile passes over a
// KubuSanStorage CR - with NO pool anywhere - publish and refresh the
// node's VG row and drop it when the VG goes invisible.  Each tick
// runs on a fresh harness (the fake client's SSA apply does not
// preserve spec across passes - a fake artifact the real API server
// does not have; one pass per harness keeps each tick's spec clean),
// all ticks sharing ONE recorder so the rows carry the whole history.
func TestStorageProbeReconcileMirrorsVGGauges(t *testing.T) {
	rec := newVGSpaceRecorder()
	rec.NodeName = "node-a"

	// Tick 1: the VG is seen -> row appears even though this node has
	// no pool (the acm2 case of the issue).
	h := newProbeHarness(t)
	h.facts.VgVisible = true
	h.facts.VgFreeBytes = 3 * metricsGiB
	h.facts.VgSizeBytes = 10 * metricsGiB
	h.r.vgMetrics = rec
	got := gatherVGMetrics(t, rec, func() { h.reconcile(t) })
	if got["kubusan_vg_free_bytes|node-a|kubusan-vg"] != 3*float64(metricsGiB) ||
		got["kubusan_vg_size_bytes|node-a|kubusan-vg"] != 10*float64(metricsGiB) {
		t.Fatalf("first probe pass emitted %v, want the VG row", got)
	}

	// Tick 2: the VG drains -> the same source refreshes the row
	// (still exactly one row per (node,vg)).
	h2 := newProbeHarness(t)
	h2.facts.VgVisible = true
	h2.facts.VgFreeBytes = 2 * metricsGiB
	h2.facts.VgSizeBytes = 10 * metricsGiB
	h2.r.vgMetrics = rec
	got = gatherVGMetrics(t, rec, func() { h2.reconcile(t) })
	if got["kubusan_vg_free_bytes|node-a|kubusan-vg"] != 2*float64(metricsGiB) {
		t.Errorf("drained VG must refresh the gauge: %v", got)
	}

	// Tick 3: the VG goes invisible -> the row goes (no frozen value).
	h3 := newProbeHarness(t)
	h3.facts.VgVisible = false
	h3.r.vgMetrics = rec
	got = gatherVGMetrics(t, rec, func() { h3.reconcile(t) })
	if _, ok := got["kubusan_vg_free_bytes|node-a|kubusan-vg"]; ok {
		t.Errorf("invisible VG must drop the row: %v", got)
	}
}

// Deleting the CR releases its probe view: with no other view on the
// VG (no pool here), the row must be gone after the NotFound pass.
func TestStorageProbeDeletedCRReleasesRow(t *testing.T) {
	h := newProbeHarness(t)
	h.facts.VgFreeBytes = metricsGiB
	h.facts.VgSizeBytes = 4 * metricsGiB
	rec := newVGSpaceRecorder()
	rec.NodeName = "node-a"
	h.r.vgMetrics = rec

	got := gatherVGMetrics(t, rec, func() { h.reconcile(t) })
	if _, ok := got["kubusan_vg_free_bytes|node-a|kubusan-vg"]; !ok {
		t.Fatalf("initial pass must emit the row: %v", got)
	}

	if err := h.api.Delete(context.Background(), h.cr); err != nil {
		t.Fatal(err)
	}
	// The NotFound pass: no probe runs, the view is released.
	got = gatherVGMetrics(t, rec, func() {
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(h.cr)}
		if _, err := h.r.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("reconcile after delete: %v", err)
		}
	})
	if _, ok := got["kubusan_vg_free_bytes|node-a|kubusan-vg"]; ok {
		t.Errorf("deleted CR must release the row: %v", got)
	}
}

// The pool-side sibling: a ThinPoolLv that is gone from the API
// releases its pool view via the reconciler's NotFound pass, so the
// row cannot linger at the last poll value once polling stops.
func TestThinPoolLvGoneReleasesPoolVGView(t *testing.T) {
	rec := newVGSpaceRecorder()
	rec.NodeName = "node-a"
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).Build()
	r := &ThinPoolLvNodeReconciler{Client: c, vgMetrics: rec}

	got := gatherVGMetrics(t, rec, func() {
		rec.recordPoolProbe("vg0", "pool-x", &autoextend.PoolUsage{HasData: true})
		rec.set("vg0", autoextend.VGSpace{FreeBytes: 5, TotalBytes: 10})
		req := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: config.Namespace, Name: "pool-x"}}
		if _, err := r.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("reconcile gone pool: %v", err)
		}
	})
	if _, ok := got["kubusan_vg_free_bytes|node-a|vg0"]; ok {
		t.Errorf("the deleted pool's view must drop the row (no probe holds it here): %v", got)
	}
}
