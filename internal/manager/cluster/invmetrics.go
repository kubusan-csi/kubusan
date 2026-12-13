// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/common/storageplan"
)

// Device inventory and capacity as Prometheus gauges (issue #286):
// the fleet view the cluster controllers already distill onto
// KubuSanDeviceInventory and KubuSanStorage status, exported so a
// monitoring stack can chart it and - the join that motivates this
// issue - annotate the block I/O rows from issue #285 with what the
// inventory knows about each wwid.
//
// Collection reads through the manager's cached client: scrape-time
// reads are informer-memory reads, never API calls, and a read
// failure yields an empty (still valid) scrape rather than an error -
// same degradation rule as the block-I/O collector.
type InventoryMetrics struct {
	Client client.Client
	// Leader reports whether this process holds (or held, until the
	// manager shuts down on loss) leadership.  The two cluster-
	// controller-manager replicas scrape as two targets; registering
	// the gauges everywhere duplicates every series (live OCP 4.22:
	// `count(gauge)=6` for 3 devices) and breaks `group_left` joins
	// with duplicate-series errors.  nil means "always export"
	// (fixtures).
	Leader func() bool
}

var _ prometheus.Collector = &InventoryMetrics{}

// SetUpInventoryMetrics registers the gauges on the manager's metrics
// registry (docs/5 "Metrics").  Only the cluster controllers own the
// fleet-wide distillation, so only they serve these.
func SetUpInventoryMetrics(mgr ctrl.Manager) error {
	elected := mgr.Elected()
	metrics.Registry.MustRegister(&InventoryMetrics{
		Client: mgr.GetClient(),
		Leader: func() bool {
			select {
			case <-elected:
				return true
			default:
				return false
			}
		},
	})
	return nil
}

// gauge descriptors; Describe and Collect share exactly these objects.
// (Label-name constants keep goconst happy and the join keys of
// issue #285's kubusan_disk_* metrics spellable from one place.)
const (
	labelWWID    = "wwid"
	labelVG      = "vg"
	labelStorage = "storage"
	labelNode    = "node"
)

var inventoryGauges = []struct {
	name, help string
	labels     []string
}{
	{"inventory_device_size_bytes",
		"Device size in bytes, the maximum over fresh reporting nodes (KubuSanDeviceInventory status.devices): a node mid-rescan must not shrink a disk.",
		[]string{labelWWID, labelVG}},
	{"inventory_device_seen_on_nodes",
		"Fresh nodes that see this device at all; > 1 is what shared zoning looks like.",
		[]string{labelWWID, labelVG}},
	{"inventory_device_pv_on_nodes",
		"Fresh nodes that see a PV on this device.",
		[]string{labelWWID, labelVG}},
	{"inventory_node_device_size_bytes",
		"Per-node device size in bytes as that node's own scan reported it; nodes whose scan is stale (older than the freshness window) export nothing.",
		[]string{labelNode, labelWWID, labelVG}},
	{"storage_vg_exists",
		"1 while the managed volume group exists (seen by at least one fresh node).",
		[]string{labelStorage, labelVG}},
	{"storage_vg_size_bytes",
		"Total managed volume group size in bytes (max over fresh reporting nodes).",
		[]string{labelStorage, labelVG}},
	{"storage_vg_free_bytes",
		"Free (allocatable) volume group space in bytes (max over fresh reporting nodes).",
		[]string{labelStorage, labelVG}},
	{"storage_vg_used_percent",
		"Percent of the volume group's extents in use (status.vg.usedPercent).",
		[]string{labelStorage, labelVG}},
}

func (m *InventoryMetrics) Describe(ch chan<- *prometheus.Desc) {
	for _, g := range inventoryGauges {
		ch <- prometheus.NewDesc(prometheus.BuildFQName("kubusan", "", g.name),
			g.help, g.labels, nil)
	}
}

func (m *InventoryMetrics) Collect(ch chan<- prometheus.Metric) {
	// Leader-only export (see the Leader field): the standby
	// replica's scrape yields a valid-but-empty result, so the
	// series exist exactly once across the two targets.
	if m.Leader != nil && !m.Leader() {
		return
	}
	// Rebuild the descs per Collect: cheap, and keeps Describe and
	// Collect consistent without shared mutable state.
	desc := func(name string) *prometheus.Desc {
		for _, g := range inventoryGauges {
			if g.name == name {
				return prometheus.NewDesc(prometheus.BuildFQName("kubusan", "", g.name),
					g.help, g.labels, nil)
			}
		}
		return nil
	}

	ctx := context.Background()
	inv := &v1alpha1.KubuSanDeviceInventoryList{}
	if err := m.Client.List(ctx, inv, client.InNamespace(config.Namespace)); err == nil {
		for _, cr := range inv.Items {
			for _, d := range cr.Status.Devices {
				ch <- gauge(desc("inventory_device_size_bytes"), float64(d.SizeBytes), d.WWID, d.VgName)
				ch <- gauge(desc("inventory_device_seen_on_nodes"), float64(len(d.SeenOnNodes)), d.WWID, d.VgName)
				ch <- gauge(desc("inventory_device_pv_on_nodes"), float64(len(d.PvOnNodes)), d.WWID, d.VgName)
			}
			// Per-node series for FRESH nodes only (KSA-23): a stale
			// node's last scan would keep exporting as if it were
			// current truth - dashboards and the issue #285 joins
			// cannot tell the difference.  Same window as the fleet
			// distillation (deviceinventory_controller's
			// inventoryReportStaleness = storageplan.FreshWindow),
			// so the two views can never disagree about who counts.
			// Devices of a silent node stay represented by the
			// status.devices rows as long as any fresh node sees
			// them.
			now := time.Now()
			for _, n := range cr.Status.Nodes {
				if now.Sub(n.ObservedAt.Time) > storageplan.FreshWindow {
					continue
				}
				for _, d := range n.Devices {
					ch <- gauge(desc("inventory_node_device_size_bytes"), float64(d.SizeBytes), n.Name, d.WWID, d.VgName)
				}
			}
		}
	}

	storages := &v1alpha1.KubuSanStorageList{}
	if err := m.Client.List(ctx, storages, client.InNamespace(config.Namespace)); err == nil {
		for _, s := range storages.Items {
			// status.vg is absent until the wizard has looked; the
			// gauges degrade to "does not exist, size 0" rather than
			// leaving the series discontinuous.
			var vg v1alpha1.VolumeGroupState
			if s.Status.Vg != nil {
				vg = *s.Status.Vg
			}
			exists := 0.0
			if vg.Exists {
				exists = 1.0
			}
			ch <- gauge(desc("storage_vg_exists"), exists, s.Name, s.Spec.VgName)
			ch <- gauge(desc("storage_vg_size_bytes"), float64(vg.SizeBytes), s.Name, s.Spec.VgName)
			ch <- gauge(desc("storage_vg_free_bytes"), float64(vg.FreeBytes), s.Name, s.Spec.VgName)
			if vg.UsedPercent != nil {
				ch <- gauge(desc("storage_vg_used_percent"), float64(*vg.UsedPercent), s.Name, s.Spec.VgName)
			}
		}
	}
}

func gauge(d *prometheus.Desc, value float64, labels ...string) prometheus.Metric {
	return prometheus.MustNewConstMetric(d, prometheus.GaugeValue, value, labels...)
}
