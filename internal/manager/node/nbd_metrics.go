// SPDX-License-Identifier: Apache-2.0

package node

import (
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"kubusan.io/kubusan/internal/common/nbd"
)

// SetUpNBDMetrics registers the NBD transport/export counters and the
// degraded-export gauge (internal/common/nbd/metrics.go, issue #484
// alert wave 2) on the node manager's metrics endpoint (:8080, same
// surface as kubusan_disk_*).  Only this manager runs the NBD client
// and server paths, so registration lives here rather than in the
// library package; the existing node ServiceMonitor picks the new
// series up without any manifest change.
func SetUpNBDMetrics(_ ctrl.Manager) error {
	for _, c := range nbd.MetricsCollectors() {
		metrics.Registry.MustRegister(c)
	}
	return nil
}
