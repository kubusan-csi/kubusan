// SPDX-License-Identifier: Apache-2.0

package node

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/node/autoextend"
)

// gatherPoolMetrics registers the recorder with a private registry,
// runs the given recording steps, and returns every emitted series as
// "<metric>|<node>|<vg>|<pool>" -> value (VG rows use "" for pool).
func gatherPoolMetrics(t *testing.T, rec *thinPoolUsageRecorder, record func()) map[string]float64 {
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
			key := f.GetName() + "|" + labels["node"] + "|" + labels["vg"] + "|" + labels["pool"]
			got[key] = m.GetGauge().GetValue()
		}
	}
	return got
}

// Local units: `metricsGiB` already exists in package node (ensure_thin_lv_size_test.go).
const (
	metricsMiB = int64(1 << 20)
	metricsGiB = int64(1 << 30)
)

func TestRecordPoolUsageActive(t *testing.T) {
	rec := newThinPoolUsageRecorder()
	rec.NodeName = "node-a"
	usage := &autoextend.PoolUsage{
		SizeBytes:         10 * metricsGiB,
		DataPercent:       42.5,
		MetadataPercent:   75.0,
		MetadataSizeBytes: 4 * metricsMiB,
		DataFreeBytes:     5 * metricsGiB,
		MetadataFreeBytes: metricsMiB,
		HasData:           true,
		HasMetadata:       true,
		HasDataFree:       true,
		HasMetadataFree:   true,
	}
	got := gatherPoolMetrics(t, rec, func() {
		rec.recordPoolUsage("vg0", "pool0", usage)
	})

	const prefix = "kubusan_thinpool_"
	want := map[string]float64{
		prefix + "data_usage_bytes|node-a|vg0|pool0":   float64(10*metricsGiB) * 42.5 / 100,
		prefix + "data_usage_percent|node-a|vg0|pool0": 42.5,
		// Issue #641: the absolute headroom comes from lvm's direct
		// data_free/metadata_free readings, unrounded.
		prefix + "data_free_bytes|node-a|vg0|pool0":        5 * float64(metricsGiB),
		prefix + "metadata_usage_bytes|node-a|vg0|pool0":   float64(4*metricsMiB) * 75.0 / 100,
		prefix + "metadata_usage_percent|node-a|vg0|pool0": 75.0,
		prefix + "metadata_free_bytes|node-a|vg0|pool0":    float64(metricsMiB),
	}
	for key, v := range want {
		if got[key] != v {
			t.Errorf("%s = %v, want %v", key, got[key], v)
		}
	}
	// Plausibility of the byte derivations: usage bytes never exceed the
	// respective LV size, and the percent matches the bytes ratio.
	dataBytes := got[prefix+"data_usage_bytes|node-a|vg0|pool0"]
	if dataBytes > float64(usage.SizeBytes) || dataBytes < 0 {
		t.Errorf("data_usage_bytes %v outside [0, %d]", dataBytes, usage.SizeBytes)
	}
	if ratio := dataBytes / float64(usage.SizeBytes) * 100; ratio != 42.5 {
		t.Errorf("data bytes imply %.4f%%, want 42.5%%", ratio)
	}
}

func TestRecordPoolUsageInactiveDropsSeries(t *testing.T) {
	rec := newThinPoolUsageRecorder()
	rec.NodeName = "node-a"
	active := &autoextend.PoolUsage{
		SizeBytes: metricsGiB, DataPercent: 10, MetadataPercent: 20,
		DataFreeBytes: metricsGiB / 2, MetadataFreeBytes: metricsMiB,
		HasData: true, HasMetadata: true, HasDataFree: true, HasMetadataFree: true,
	}
	// Deactivate after recording: an absent pool (nil) and a fully
	// inactive probe must both drop the pool's series rather than pin
	// the stale values.
	for name, usage := range map[string]*autoextend.PoolUsage{
		"absent":   nil,
		"inactive": {},
	} {
		got := gatherPoolMetrics(t, rec, func() {
			rec.recordPoolUsage("vg0", "pool0", active)
			rec.recordPoolUsage("vg0", "pool0", usage)
		})
		for _, metric := range []string{
			"data_usage_bytes", "data_usage_percent", "data_free_bytes",
			"metadata_usage_bytes", "metadata_usage_percent", "metadata_free_bytes",
		} {
			key := "kubusan_thinpool_" + metric + "|node-a|vg0|pool0"
			if _, ok := got[key]; ok {
				t.Errorf("%s case: stale %s still exported: %v", name, metric, got)
			}
		}
	}
}

func TestRecordPoolUsagePartial(t *testing.T) {
	rec := newThinPoolUsageRecorder()
	rec.NodeName = "node-a"
	dataOnly := &autoextend.PoolUsage{SizeBytes: metricsGiB, DataPercent: 50, HasData: true}

	// data-only first: the blind metadata side exports nothing.
	got := gatherPoolMetrics(t, rec, func() {
		rec.recordPoolUsage("vg0", "pool1", dataOnly)
	})
	if got["kubusan_thinpool_data_usage_percent|node-a|vg0|pool1"] != 50 {
		t.Errorf("data percent missing: %v", got)
	}
	// data-only WITHOUT lvm reporting data_free (older lvm): the free
	// series stays absent rather than exporting a derived guess.
	if _, ok := got["kubusan_thinpool_data_free_bytes|node-a|vg0|pool1"]; ok {
		t.Errorf("data_free_bytes must be absent when lvm reports no data_free: %v", got)
	}
	for _, metric := range []string{"metadata_usage_bytes", "metadata_usage_percent", "metadata_free_bytes"} {
		if _, ok := got["kubusan_thinpool_"+metric+"|node-a|vg0|pool1"]; ok {
			t.Errorf("metadata %s must be absent when lvm reports no metadata_percent: %v", metric, got)
		}
	}

	// A pool that flaps into metadata-blindness loses previously
	// recorded metadata series (no stale values).
	full := &autoextend.PoolUsage{
		SizeBytes: metricsGiB, DataPercent: 50, MetadataPercent: 10, MetadataSizeBytes: 4 * metricsMiB,
		MetadataFreeBytes: metricsMiB,
		HasData:           true, HasMetadata: true, HasMetadataFree: true,
	}
	got = gatherPoolMetrics(t, rec, func() {
		rec.recordPoolUsage("vg0", "pool2", full)
		rec.recordPoolUsage("vg0", "pool2", dataOnly)
	})
	if _, ok := got["kubusan_thinpool_metadata_usage_percent|node-a|vg0|pool2"]; ok {
		t.Errorf("metadata series must be dropped when metadata goes blind: %v", got)
	}
	if _, ok := got["kubusan_thinpool_metadata_usage_bytes|node-a|vg0|pool2"]; ok {
		t.Errorf("metadata bytes series must be dropped when metadata goes blind: %v", got)
	}
	if _, ok := got["kubusan_thinpool_metadata_free_bytes|node-a|vg0|pool2"]; ok {
		t.Errorf("metadata free series must be dropped when metadata goes blind: %v", got)
	}
	if got["kubusan_thinpool_data_usage_bytes|node-a|vg0|pool2"] != float64(metricsGiB)/2 {
		t.Errorf("data bytes = %v, want %v",
			got["kubusan_thinpool_data_usage_bytes|node-a|vg0|pool2"], float64(metricsGiB)/2)
	}
}

func TestRecordPoolUsageMetadataSizeUnknown(t *testing.T) {
	rec := newThinPoolUsageRecorder()
	rec.NodeName = "node-a"
	usage := &autoextend.PoolUsage{
		SizeBytes: metricsGiB, MetadataPercent: 30, HasMetadata: true,
		// MetadataSizeBytes == 0: lvm did not report lv_metadata_size.
	}
	got := gatherPoolMetrics(t, rec, func() {
		rec.recordPoolUsage("vg0", "pool3", usage)
	})
	// The percent (the alerting signal) survives; the byte derivation
	// is skipped instead of exporting a bogus 0.
	if got["kubusan_thinpool_metadata_usage_percent|node-a|vg0|pool3"] != 30 {
		t.Errorf("metadata percent missing: %v", got)
	}
	if _, ok := got["kubusan_thinpool_metadata_usage_bytes|node-a|vg0|pool3"]; ok {
		t.Errorf("metadata_usage_bytes must be absent without lv_metadata_size: %v", got)
	}
	if _, ok := got["kubusan_thinpool_data_usage_percent|node-a|vg0|pool3"]; ok {
		t.Errorf("data series must be absent without data_percent: %v", got)
	}
}

func TestRecordVGSpace(t *testing.T) {
	rec := newThinPoolUsageRecorder()
	rec.NodeName = "node-b"
	got := gatherPoolMetrics(t, rec, func() {
		rec.recordVGSpace("vg0", autoextend.VGSpace{FreeBytes: 3 * metricsGiB, TotalBytes: 10 * metricsGiB})
	})
	if got["kubusan_vg_free_bytes|node-b|vg0|"] != 3*float64(metricsGiB) {
		t.Errorf("vg free bytes = %v, want %v", got["kubusan_vg_free_bytes|node-b|vg0|"], 3*metricsGiB)
	}
	if got["kubusan_vg_size_bytes|node-b|vg0|"] != 10*float64(metricsGiB) {
		t.Errorf("vg size bytes = %v, want %v", got["kubusan_vg_size_bytes|node-b|vg0|"], 10*metricsGiB)
	}
	// Same pool label set semantics as the pool gauges: the recorder is
	// per node+vg, so a second VG adds rows without touching the first.
	rec.recordVGSpace("vg1", autoextend.VGSpace{FreeBytes: 0, TotalBytes: metricsGiB})
}

func TestRecorderNodeLabelDefaultsToLocalNode(t *testing.T) {
	old := config.LocalNodeName
	config.LocalNodeName = "node-env"
	t.Cleanup(func() { config.LocalNodeName = old })

	rec := newThinPoolUsageRecorder() // zero NodeName = live default
	got := gatherPoolMetrics(t, rec, func() {
		rec.recordVGSpace("vg0", autoextend.VGSpace{FreeBytes: 1, TotalBytes: 2})
	})
	if got["kubusan_vg_free_bytes|node-env|vg0|"] != 1 {
		t.Errorf("node label must default to config.LocalNodeName: %v", got)
	}
}
