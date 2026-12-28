// SPDX-License-Identifier: Apache-2.0

package node

import (
	"math"

	"github.com/prometheus/client_golang/prometheus"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/node/autoextend"
)

// Thin pool usage as Prometheus gauges (issue #484): the alert set is
// supposed to catch a thin pool approaching its data or metadata
// high-water mark, but until now the only process that ever looked at
// those numbers was the autoextend poller.  Rather than inventing a
// second lvm probe on the scrape path, the poller's own readings
// (`lvs` via ReadPoolUsage, `vgs` via ReadVGSpace) are recorded into
// these gauges; a pool active on the node therefore refreshes its
// series once per poll interval (default 30 s).
//
// The series exist only while the poller sees the pool active: an
// absent or inactive pool reports no usage counters in lvm, so the
// recorder deletes the pool's series instead of pinning stale values
// (same "stale nodes export nothing" rule as the inventory gauges).
//
// Issue #641 added the two *_free_bytes pool gauges from lvm's direct
// `data_free`/`metadata_free` fields: absolute headroom for alerting
// and dashboards, precise next to the full mark where a 2-decimal
// percent quantizes gigabytes on a big pool.
//
// kubusan_vg_* complements the cluster-side kubusan_storage_vg_*
// trio: those distill KubuSanStorage status across fresh reporters,
// these are the node's own `vgs` reading of any VG hosting one of its
// active pools - including VGs no KubuSanStorage manages.

const (
	thinPoolLabelNode = "node"
	thinPoolLabelVG   = "vg"
	thinPoolLabelPool = "pool"
)

// thinPoolUsageRecorder holds the fixed gauge set; Describe/registration
// and recording share exactly these collectors.  The zero NodeName
// resolves to config.LocalNodeName at record time (live default);
// tests inject their own.
type thinPoolUsageRecorder struct {
	NodeName string

	dataUsageBytes   *prometheus.GaugeVec
	dataUsagePercent *prometheus.GaugeVec
	dataFreeBytes    *prometheus.GaugeVec
	metaUsageBytes   *prometheus.GaugeVec
	metaUsagePercent *prometheus.GaugeVec
	metaFreeBytes    *prometheus.GaugeVec
	vgFreeBytes      *prometheus.GaugeVec
	vgTotalBytes     *prometheus.GaugeVec
}

func newThinPoolUsageRecorder() *thinPoolUsageRecorder {
	poolLabels := []string{thinPoolLabelNode, thinPoolLabelVG, thinPoolLabelPool}
	vgLabels := []string{thinPoolLabelNode, thinPoolLabelVG}
	pool := func(name, help string) *prometheus.GaugeVec {
		return prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: "kubusan", Subsystem: "thinpool", Name: name, Help: help,
		}, poolLabels)
	}
	vg := func(name, help string) *prometheus.GaugeVec {
		return prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: "kubusan", Subsystem: "vg", Name: name, Help: help,
		}, vgLabels)
	}
	return &thinPoolUsageRecorder{
		dataUsageBytes: pool("data_usage_bytes",
			"Bytes allocated in the thin pool's data LV; recorded by the autoextend usage poll, so the series exist only while the pool is active on this node."),
		dataUsagePercent: pool("data_usage_percent",
			"lvs data_percent of the thin pool's data LV; recorded by the autoextend usage poll, so the series exist only while the pool is active on this node."),
		dataFreeBytes: pool("data_free_bytes",
			"lvs data_free of the thin pool's data LV (absolute headroom, issue #641); recorded by the autoextend usage poll, so the series exist only while the pool is active on this node."),
		metaUsageBytes: pool("metadata_usage_bytes",
			"Bytes allocated in the thin pool's metadata LV (_tmeta); recorded by the autoextend usage poll, so the series exist only while the pool is active on this node."),
		metaUsagePercent: pool("metadata_usage_percent",
			"lvs metadata_percent of the thin pool's metadata LV; recorded by the autoextend usage poll, so the series exist only while the pool is active on this node."),
		metaFreeBytes: pool("metadata_free_bytes",
			"lvs metadata_free of the thin pool's metadata LV (_tmeta; absolute headroom, issue #641); recorded by the autoextend usage poll, so the series exist only while the pool is active on this node."),
		vgFreeBytes: vg("free_bytes",
			"Free (unallocated) volume group space in bytes as this node's autoextend poll read it; one row per node and volume group hosting one of the node's active thin pools."),
		vgTotalBytes: vg("size_bytes",
			"Total volume group size in bytes as this node's autoextend poll read it; one row per node and volume group hosting one of the node's active thin pools."),
	}
}

var poolUsageRecorder = newThinPoolUsageRecorder()

// collectors lists the fixed gauge set: registration (SetUp and the
// unit tests' private registries) and recording share exactly these.
func (r *thinPoolUsageRecorder) collectors() []prometheus.Collector {
	return []prometheus.Collector{
		r.dataUsageBytes, r.dataUsagePercent, r.dataFreeBytes,
		r.metaUsageBytes, r.metaUsagePercent, r.metaFreeBytes,
		r.vgFreeBytes, r.vgTotalBytes,
	}
}

// SetUpThinPoolUsageMetrics registers the thin-pool usage gauges on the
// manager's metrics endpoint (:8080, same surface as kubusan_disk_*);
// the existing node ServiceMonitor picks the new series up without any
// manifest change.
func SetUpThinPoolUsageMetrics(_ ctrl.Manager) error {
	for _, c := range poolUsageRecorder.collectors() {
		metrics.Registry.MustRegister(c)
	}
	return nil
}

func (r *thinPoolUsageRecorder) node() string {
	if r.NodeName != "" {
		return r.NodeName
	}
	return config.LocalNodeName
}

func (r *thinPoolUsageRecorder) poolLabels(vgName, poolName string) prometheus.Labels {
	return prometheus.Labels{
		thinPoolLabelNode: r.node(),
		thinPoolLabelVG:   vgName,
		thinPoolLabelPool: poolName,
	}
}

// recordPoolUsage mirrors one usage probe onto the pool gauges.  A nil
// usage (pool LV absent from storage) or a fully inactive probe drops
// the pool's series; one-sided activity drops only the blind side.
func (r *thinPoolUsageRecorder) recordPoolUsage(vgName, poolName string, usage *autoextend.PoolUsage) {
	labels := r.poolLabels(vgName, poolName)
	if usage == nil || (!usage.HasData && !usage.HasMetadata) {
		r.dropPool(labels)
		return
	}

	if usage.HasData {
		r.dataUsagePercent.With(labels).Set(usage.DataPercent)
		r.dataUsageBytes.With(labels).Set(usageBytes(usage.SizeBytes, usage.DataPercent))
		// data_free is lvm's direct reading (issue #641); an lvm that
		// omits the field exports nothing rather than a percent-
		// derived approximation that rounds gigabytes away near full.
		if usage.HasDataFree {
			r.dataFreeBytes.With(labels).Set(float64(usage.DataFreeBytes))
		} else {
			r.dataFreeBytes.Delete(labels)
		}
	} else {
		r.dataUsagePercent.Delete(labels)
		r.dataUsageBytes.Delete(labels)
		r.dataFreeBytes.Delete(labels)
	}

	if usage.HasMetadata {
		r.metaUsagePercent.With(labels).Set(usage.MetadataPercent)
		// The byte derivation needs the _tmeta size; an lvm that omits
		// lv_metadata_size leaves the percent (still the alerting
		// signal) without a bogus zero-bytes companion.
		if usage.MetadataSizeBytes > 0 {
			r.metaUsageBytes.With(labels).Set(usageBytes(usage.MetadataSizeBytes, usage.MetadataPercent))
		} else {
			r.metaUsageBytes.Delete(labels)
		}
		if usage.HasMetadataFree {
			r.metaFreeBytes.With(labels).Set(float64(usage.MetadataFreeBytes))
		} else {
			r.metaFreeBytes.Delete(labels)
		}
	} else {
		r.metaUsagePercent.Delete(labels)
		r.metaUsageBytes.Delete(labels)
		r.metaFreeBytes.Delete(labels)
	}
}

// recordVGSpace mirrors one `vgs` probe onto the volume group gauges.
// Unlike pools, VGs are not expected to vanish mid-poll (and an
// inactive pool simply stops refreshing), so no deletion path here.
func (r *thinPoolUsageRecorder) recordVGSpace(vgName string, space autoextend.VGSpace) {
	labels := prometheus.Labels{thinPoolLabelNode: r.node(), thinPoolLabelVG: vgName}
	r.vgFreeBytes.With(labels).Set(float64(space.FreeBytes))
	r.vgTotalBytes.With(labels).Set(float64(space.TotalBytes))
}

func (r *thinPoolUsageRecorder) dropPool(labels prometheus.Labels) {
	r.dataUsageBytes.Delete(labels)
	r.dataUsagePercent.Delete(labels)
	r.dataFreeBytes.Delete(labels)
	r.metaUsageBytes.Delete(labels)
	r.metaUsagePercent.Delete(labels)
	r.metaFreeBytes.Delete(labels)
}

// usageBytes converts (total, percent) - the only form lvm reports
// usage in - into absolute bytes for the _bytes gauges.
func usageBytes(totalBytes int64, percent float64) float64 {
	return math.Round(float64(totalBytes) * percent / 100)
}
