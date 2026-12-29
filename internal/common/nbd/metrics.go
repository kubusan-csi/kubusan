// SPDX-License-Identifier: Apache-2.0

package nbd

import (
	"github.com/prometheus/client_golang/prometheus"

	"kubusan.io/kubusan/internal/common/config"
)

// NBD transport and export-server pain as Prometheus series (issue
// #484, alert wave 2).  The docs/8 lesson runs through all of them:
// the kernel keeps an nbd device configured after its transport died,
// so "sysfs says connected" is not "reading works" - these counters
// record the moments the driver PROVES reality differs from the
// bookkeeping (dead-transport detection, failed connects, failed or
// degraded exports), not the bookkeeping itself.
//
// The collectors are plain package vars, registered by the node
// manager (SetUpNBDMetrics); recording into an unregistered collector
// is legal and invisible, so importing processes that never register
// (unit tests, tooling) cannot pollute or break anything.  The
// degraded gauge follows the thin-pool gauges' honesty rule: rows
// exist only while the verdict stands - a restarted manager
// re-derives them from its first reconcile pass, and nothing pins a
// stale zero of an export nobody checked.
// Names and label keys of the NBD metric family, spelled once.
const (
	nbdNamespace   = "kubusan"
	nbdLabelNode   = "node"
	nbdLabelExport = "export"
)

var (
	clientConnectFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: nbdNamespace, Name: "nbd_client_connect_failures_total",
		Help: "Failed nbd-client connects from this node to NBD exports (transport-level; a server not ready yet is handled as WatchPending before this point and never counted here).",
	}, []string{nbdLabelNode})

	clientReconnects = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: nbdNamespace, Name: "nbd_client_reconnects_total",
		Help: "Times this node detected one of its NBD client connections as definitively dead and released it for a fresh reconnect (issue #86 AUTO-REPAIR path, counted on both the reconcile health check and the attach probe, issue #645); every increment means the transport to the export server died while the kernel still showed the device configured.",
	}, []string{nbdLabelNode})

	exportStartFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: nbdNamespace, Name: "nbd_export_start_failures_total",
		Help: "Failed attempts to start an NBD export on this node's server (qemu-storage-daemon block-export-add or its verification); volumes waiting on the export stay unattached while these accumulate.",
	}, []string{nbdLabelNode})

	exportDegraded = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: nbdNamespace, Name: "nbd_export_degraded",
		Help: "1 for each NBDExport served by this node whose health check failed while clients are attached (the DeviceError condition's metric face); the row exists only while the degradation stands, so alerting on it cannot misread an export that was never serving.",
	}, []string{nbdLabelNode, nbdLabelExport})
)

// MetricsCollectors lists the NBD metric set for registration by the
// node manager's metrics surface.
func MetricsCollectors() []prometheus.Collector {
	return []prometheus.Collector{
		clientConnectFailures, clientReconnects,
		exportStartFailures, exportDegraded,
	}
}

func recordClientConnectFailure() {
	clientConnectFailures.WithLabelValues(config.LocalNodeName).Inc()
}

// RecordClientReconnect counts one driver-proved dead NBD client
// connection released for a fresh reconnect (issue #86 AUTO-REPAIR).
// Exported because the two routes that release a probed-dead
// connection live in different packages: the attach probe here
// (ConnectClient) and the reconcile health check in the node volume
// controller (issue #645).  Each route counts only the release it
// actually performed, so one dead connection increments exactly once.
func RecordClientReconnect() {
	clientReconnects.WithLabelValues(config.LocalNodeName).Inc()
}

// RecordExportStartFailure counts one failed StartExport attempt;
// exported because the wrap below is the only in-package call site
// today and the naming says so at the reader.
func RecordExportStartFailure() {
	exportStartFailures.WithLabelValues(config.LocalNodeName).Inc()
}

// RecordExportDegraded pins/unpins the node's row for one export;
// callers pass the NbdExport CR name (the alert's label identity,
// mirroring how the thin-pool alerts name the ThinPoolLv).
func RecordExportDegraded(exportName string, degraded bool) {
	if degraded {
		exportDegraded.With(prometheus.Labels{
			nbdLabelNode: config.LocalNodeName, nbdLabelExport: exportName,
		}).Set(1)
		return
	}
	exportDegraded.Delete(prometheus.Labels{
		nbdLabelNode: config.LocalNodeName, nbdLabelExport: exportName,
	})
}
