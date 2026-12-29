// SPDX-License-Identifier: Apache-2.0

package node

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/node/autoextend"
)

// Volume group capacity as Prometheus gauges (issue #646 moves them out
// of the thin-pool recorder): this recorder is the SINGLE owner of
// kubusan_vg_free_bytes / kubusan_vg_size_bytes.  Two feeders write the
// rows through it:
//
//   - the KubuSanStorage storage probe (kubusanstorage_node_controller,
//     every 60 s): every node whose probe sees the CR's volume group
//     exports its own reading - independent of where thin pools happen
//     to be placed.  This is the fix for issue #646: before, only pool
//     hosts had rows, so KubuSanVGStatusDrift's cross-view comparison
//     was masked and KubuSanVGSpaceLow coverage depended on pool
//     placement.
//   - the autoextend poll (thinpool_autoextend, every 30 s): a node
//     with an active pool additionally mirrors the fresher `vgs`
//     reading it already runs for the extend decision, which also
//     covers VGs no KubuSanStorage resource manages.
//
// One row per (node, vg), so the two feeders of a node write the SAME
// series - the last fresh reading wins, never a second conflicting
// series (that duplicate-ownership risk is exactly why one recorder
// owns the GaugeVecs and both feeders call into it).
//
// Row lifetime is a view count, not a best-effort "VGs don't vanish":
// every feeder hold names the VG it last reported (per source object),
// and the row goes when its LAST view is released - a VG the probe
// stops seeing, a pool whose usage probe went blind, a deleted CR.
// That deletes the failure mode the issue measured (acm1 pinned its
// birth value for 58 minutes while the VG drained: the pool moved
// away and nothing ever dropped the row).  A node without a view
// exports nothing - the "stale nodes export nothing" rule of the
// inventory and thin-pool gauges.

const (
	// vgViewSourceProbe prefixes the view key of a KubuSanStorage
	// probe pass; the key is per CR so several CRs naming the same VG
	// hold independent views and deleting one keeps the row (the other
	// probe still reports it).
	vgViewSourceProbe = "storage/"
	// vgViewSourcePool prefixes the view key of an active thin pool;
	// keyed by the ThinPoolLv name, which is unique in the namespace.
	// The prefixes keep CR kinds from colliding: a KubuSanStorage and
	// a ThinPoolLv may share a name.
	vgViewSourcePool = "pool/"
)

// vgSpaceRecorder holds the VG gauge pair; Describe/registration and
// recording share exactly these collectors (the thinPoolUsageRecorder
// pattern).  The zero NodeName resolves to config.LocalNodeName at
// record time (live default); tests inject their own.  All methods are
// nil-receiver-safe so reconciler unit tests that do not care about
// gauges can leave the injected field nil.
type vgSpaceRecorder struct {
	NodeName string

	freeBytes *prometheus.GaugeVec
	sizeBytes *prometheus.GaugeVec

	// views maps a feeder source key to the VG its last report named.
	// Small and short-lived by construction (one entry per CR/pool
	// this node reports); the mutex makes the hold/release refcount -
	// and the delete-when-last-view decision - atomic across the
	// concurrent reconciles feeding it.
	mu    sync.Mutex
	views map[string]string
}

func newVGSpaceRecorder() *vgSpaceRecorder {
	labels := []string{thinPoolLabelNode, thinPoolLabelVG}
	vg := func(name, help string) *prometheus.GaugeVec {
		return prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: "kubusan", Subsystem: "vg", Name: name, Help: help,
		}, labels)
	}
	return &vgSpaceRecorder{
		freeBytes: vg("free_bytes",
			"Free (unallocated) volume group space in bytes as this node last read it - every 60 s from its storage probe, and every 30 s from the autoextend poll where a thin pool is active; one row per node and volume group this node's storage probe sees or that hosts one of its active thin pools (issue #646)."),
		sizeBytes: vg("size_bytes",
			"Total volume group size in bytes as this node last read it - every 60 s from its storage probe, and every 30 s from the autoextend poll where a thin pool is active; one row per node and volume group this node's storage probe sees or that hosts one of its active thin pools (issue #646)."),
		views: map[string]string{},
	}
}

var vgSpace = newVGSpaceRecorder()

// collectors lists the fixed gauge pair: registration (SetUp and unit
// tests' private registries) and recording share exactly these.
func (r *vgSpaceRecorder) collectors() []prometheus.Collector {
	return []prometheus.Collector{r.freeBytes, r.sizeBytes}
}

// SetUpVGSpaceMetrics registers the volume group gauges on the
// manager's metrics endpoint (:8080, same surface as the thin-pool
// usage gauges they came out of); the existing node ServiceMonitor
// picks them up without any manifest change.
func SetUpVGSpaceMetrics(_ ctrl.Manager) error {
	for _, c := range vgSpace.collectors() {
		metrics.Registry.MustRegister(c)
	}
	return nil
}

func (r *vgSpaceRecorder) node() string {
	if r.NodeName != "" {
		return r.NodeName
	}
	return config.LocalNodeName
}

func (r *vgSpaceRecorder) labels(vgName string) prometheus.Labels {
	return prometheus.Labels{thinPoolLabelNode: r.node(), thinPoolLabelVG: vgName}
}

// setLocked writes one reading; callers hold r.mu (the GaugeVecs are
// themselves thread-safe, the lock is for the view refcount around it).
func (r *vgSpaceRecorder) setLocked(vgName string, space autoextend.VGSpace) {
	labels := r.labels(vgName)
	r.freeBytes.With(labels).Set(float64(space.FreeBytes))
	r.sizeBytes.With(labels).Set(float64(space.TotalBytes))
}

// report writes a reading AND holds the feeder's view on the VG
// atomically - a row must never exist without a live view holding it,
// or no release would ever take it away again.  Re-pointing a source
// at a different VG drops its previous VG's row when this source was
// the last view on it (same rule as release).
func (r *vgSpaceRecorder) report(source, vgName string, space autoextend.VGSpace) {
	if r == nil || vgName == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.views == nil {
		r.views = map[string]string{}
	}
	old, hadOld := r.views[source]
	r.views[source] = vgName
	if hadOld && old != vgName {
		r.dropIfLastLocked(old)
	}
	r.setLocked(vgName, space)
}

// set writes a reading for the VG without touching the views: the pool
// feeder pairs it with recordPoolProbe's hold, which runs in the same
// autoextend pass immediately before the vgs probe (an active pool
// holds its VG's row before the row is refreshed).
func (r *vgSpaceRecorder) set(vgName string, space autoextend.VGSpace) {
	if r == nil || vgName == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setLocked(vgName, space)
}

// hold records that a feeder sees vgName without a new reading (see
// set).  Re-pointing a source at a different VG (a CR's vgName edit)
// drops its old VG's row the same way a release would.
func (r *vgSpaceRecorder) hold(source, vgName string) {
	if r == nil || vgName == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.views == nil {
		r.views = map[string]string{}
	}
	old, hadOld := r.views[source]
	r.views[source] = vgName
	if hadOld && old != vgName {
		r.dropIfLastLocked(old)
	}
}

// release gives up a feeder's view; the VG's row goes with its LAST
// view across BOTH feeders (probe and pool), so no feeder's value can
// linger past its own view (issue #646).  An unknown source is a
// no-op: releasing after a restart, or for a CR/pool that never
// reported, must stay cheap and quiet.
func (r *vgSpaceRecorder) release(source string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	vgName, ok := r.views[source]
	if !ok {
		return
	}
	delete(r.views, source)
	r.dropIfLastLocked(vgName)
}

// dropIfLastLocked deletes the (node, vg) rows unless some other live
// view still names the VG.  Callers hold r.mu.
func (r *vgSpaceRecorder) dropIfLastLocked(vgName string) {
	for _, held := range r.views {
		if held == vgName {
			return // another live view: its reading owns the row now
		}
	}
	r.freeBytes.Delete(r.labels(vgName))
	r.sizeBytes.Delete(r.labels(vgName))
}

// recordProbe mirrors one KubuSanStorage storage-probe pass (issue
// #646): a visible VG is reported with the probe's own reading; an
// invisible target VG - the documented wizard starting state -, a
// failed probe, or a CR whose spec names no VG exports nothing and
// releases the view.  Runs on EVERY pass, independent of the status
// write suppression (KSA-23): the gauges ride the probe cadence, the
// CR update does not.
func (r *vgSpaceRecorder) recordProbe(crName, vgName string, state v1alpha1.NodeStorageState) {
	if r == nil {
		return
	}
	source := vgViewSourceProbe + crName
	if !state.VgVisible || vgName == "" {
		r.release(source)
		return
	}
	r.report(source, vgName, autoextend.VGSpace{
		FreeBytes:  state.VgFreeBytes,
		TotalBytes: state.VgSizeBytes,
	})
}

// recordPoolProbe keeps the pool feeder's view in step with pool
// activity, mirroring recordPoolUsage's activity condition: an active
// pool holds its VG's row between the usage probe and the vgs probe
// that refreshes it; an absent or fully inactive pool releases the
// view, and the row disappears unless the storage probe (or another
// active pool in the same VG) still holds it.
func (r *vgSpaceRecorder) recordPoolProbe(vgName, poolName string, usage *autoextend.PoolUsage) {
	if r == nil {
		return
	}
	source := vgViewSourcePool + poolName
	if usage != nil && (usage.HasData || usage.HasMetadata) {
		r.hold(source, vgName)
		return
	}
	r.release(source)
}
