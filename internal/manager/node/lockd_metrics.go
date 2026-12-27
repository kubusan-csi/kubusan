// SPDX-License-Identifier: Apache-2.0

package node

import (
	"github.com/prometheus/client_golang/prometheus"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"kubusan.io/kubusan/internal/common/config"
)

// Lock-manager (lvmlockd/sanlock) pain as Prometheus counters and one
// state gauge (issue #484, alert wave 2).  The lockd DaemonSet itself
// deliberately opens no TCP port (deploy/kubernetes/manager/lockd.yaml
// — no Service, no scrape), so everything alertable here is recorded
// where the node manager already observes the lock stack: the
// LockspaceStarter's start/loss failures (lockspace.go), the issue
// #491 stale-lockspace self-heal (stalelock.go), the host_id
// verification of the HostProvisioner (hostsetup.go) and the lock
// stack restarts those two drive.  Every recording sits on a line
// that already logs or events - the metrics mirror the event trail,
// they do not invent a second opinion.
//
// Deliberately NOT here: anything observed only inside the lockd
// container (the lease keeper's REFUSING lines, the takeover of a
// foreign daemon).  Exporting those would need a metrics endpoint on
// that pod - an architecture addition this wave stays out of.

const (
	// lockStackRestartHostIDMismatch labels a lock-stack restart driven
	// by the HostProvisioner's effective-host_id verification
	// (issue #351 re-key path, hostsetup.go).
	lockStackRestartHostIDMismatch = "hostid-mismatch"
	// lockStackRestartStaleLockspace labels the issue #491 escalation:
	// the stale-lockspace sweep healed the registrations but the global
	// lock still refused verbs, so a fresh daemon pair became the cure
	// (stalelock.go).
	lockStackRestartStaleLockspace = "stale-lockspace"
	// lockStackRestartLockdPod labels the issue #637 escalation: the
	// host_id mismatch survived the pair restarts, so this node's
	// kubusan-lockd pod was deleted and the DaemonSet re-ran the
	// whole stack - a fresh pair is a lock-stack restart seen from
	// the API side, which is why it counts here (lockdpod.go).
	lockStackRestartLockdPod = "lockd-pod"
)

// lockdMetricsRecorder holds the fixed lock-stack metric set;
// registration and recording share exactly these collectors (the
// thinPoolUsageRecorder pattern).  The zero NodeName resolves to
// config.LocalNodeName at record time (live default); tests inject
// their own.
type lockdMetricsRecorder struct {
	NodeName string

	lockspaceStartFailures   *prometheus.CounterVec
	staleLockspaceClears     *prometheus.CounterVec
	staleLockspaceClearFails *prometheus.CounterVec
	staleLockspaceRefusals   *prometheus.CounterVec
	lockStackRestarts        *prometheus.CounterVec
	hostIDMismatch           *prometheus.GaugeVec
}

func newLockdMetricsRecorder() *lockdMetricsRecorder {
	// Namespace and label keys reuse the node package's existing
	// constants (blockio.go, thinpool_metrics.go) - one spelling per
	// name across every kubusan_* collector.
	nodeOnly := []string{thinPoolLabelNode}
	return &lockdMetricsRecorder{
		lockspaceStartFailures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: blockIONamespace, Name: "lockspace_start_failures_total",
			Help: "Failed or lost lvmlockd lockspace operations on this node as the LockspaceStarter retried them (start refusal, takeover-window timeout, a previously started lockspace no longer confirmed); one increment per failing pass entry for the volume group.",
		}, []string{thinPoolLabelNode, thinPoolLabelVG}),
		staleLockspaceClears: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: blockIONamespace, Name: "stale_lockspace_clears_total",
			Help: "Stale sanlock lockspace registrations this node self-healed away (issue #491 ghost VGs whose dead lease carrier poisoned lvmlockd's global lock); one increment per cleared volume group. Each increment is a recovery, but also proof the install carried ghost state - worth a look at what left it behind.",
		}, nodeOnly),
		staleLockspaceClearFails: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: blockIONamespace, Name: "stale_lockspace_clear_failures_total",
			Help: "Attempts to clear a stale sanlock lockspace on this node that failed or could not be verified (issue #491); the ghost resists the automatic cure and needs the manual one named in the StaleLockspaceClearFailed event.",
		}, nodeOnly),
		staleLockspaceRefusals: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: blockIONamespace, Name: "stale_lockspace_refusals_total",
			Help: "Times this node's triggered stale-lockspace heal (a setup verb failed on lvmlockd's poisoned global lock) refused to clear a registration it could not prove dead (issue #491) - the poison stays and only the manual cure named in the StaleLockspaceRefused event resolves it.",
		}, nodeOnly),
		lockStackRestarts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: blockIONamespace, Name: "lock_stack_restarts_total",
			Help: "Times this node's KubuSAN-managed lvmlockd/sanlock pair was restarted by the driver (reason: hostid-mismatch after a host_id re-key, stale-lockspace after the issue #491 global-lock escalation, lockd-pod after the issue #637 escalation that deleted this node's lockd pod to force re-registration under the reserved id). Every restart briefly releases this node's leases until the lockd keeper re-takes them.",
		}, []string{thinPoolLabelNode, "reason"}),
		hostIDMismatch: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: blockIONamespace, Name: "host_id_mismatch",
			Help: "1 while the running sanlock daemon on this node holds lockspace registrations under a host_id other than the one reserved for the node (split renewal/claim ids, issue #351); the row exists only while a mismatch verdict stands. On KubuSAN-managed daemons the driver self-heals by restarting the lock stack and, when that does not converge, by deleting this node's lockd pod (issue #637); a persistent row means a host-managed stack the driver never signals.",
		}, nodeOnly),
	}
}

var lockdMetrics = newLockdMetricsRecorder()

// collectors lists the fixed set: registration (SetUp and unit tests'
// private registries) and recording share exactly these.
func (r *lockdMetricsRecorder) collectors() []prometheus.Collector {
	return []prometheus.Collector{
		r.lockspaceStartFailures, r.staleLockspaceClears,
		r.staleLockspaceClearFails, r.staleLockspaceRefusals,
		r.lockStackRestarts, r.hostIDMismatch,
	}
}

// SetUpLockdMetrics registers the lock-stack metrics on the manager's
// metrics endpoint (:8080, same surface as kubusan_disk_*); the
// existing node ServiceMonitor picks them up without manifest change.
func SetUpLockdMetrics(_ ctrl.Manager) error {
	for _, c := range lockdMetrics.collectors() {
		metrics.Registry.MustRegister(c)
	}
	return nil
}

func (r *lockdMetricsRecorder) node() string {
	if r.NodeName != "" {
		return r.NodeName
	}
	return config.LocalNodeName
}

// recordLockspaceStartFailure counts one failing LockspaceStarter
// pass entry for a VG (start refused, takeover window exhausted, or a
// started lockspace no longer confirmed).
func (r *lockdMetricsRecorder) recordLockspaceStartFailure(vgName string) {
	r.lockspaceStartFailures.WithLabelValues(r.node(), vgName).Inc()
}

// recordStaleLockspaceClear counts one ghost lockspace the issue #491
// self-heal removed.
func (r *lockdMetricsRecorder) recordStaleLockspaceClear() {
	r.staleLockspaceClears.WithLabelValues(r.node()).Inc()
}

// recordStaleLockspaceClearFailure counts one clear attempt the self-
// heal could not complete or verify.
func (r *lockdMetricsRecorder) recordStaleLockspaceClearFailure() {
	r.staleLockspaceClearFails.WithLabelValues(r.node()).Inc()
}

// recordStaleLockspaceRefusal counts one triggered heal (a setup verb
// failed on the poisoned global lock) that refused to clear anything:
// the blocker stays and only the manual cure resolves it.
func (r *lockdMetricsRecorder) recordStaleLockspaceRefusal() {
	r.staleLockspaceRefusals.WithLabelValues(r.node()).Inc()
}

// recordLockStackRestart counts one driver-initiated restart of the
// KubuSAN lock pair under its reason constant.
func (r *lockdMetricsRecorder) recordLockStackRestart(reason string) {
	r.lockStackRestarts.WithLabelValues(r.node(), reason).Inc()
}

// recordHostIDMismatch mirrors the effective-host_id verdict: true
// sets the node's row, false removes it (no stale zero).
func (r *lockdMetricsRecorder) recordHostIDMismatch(mismatch bool) {
	if mismatch {
		r.hostIDMismatch.WithLabelValues(r.node()).Set(1)
		return
	}
	r.hostIDMismatch.DeleteLabelValues(r.node())
}
