// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
)

// lvmlockd's lockspace must be started on every node before that node can
// use a shared VG, and lvm2 does not do it during boot (docs/1-getting-
// started.md: "This operation must be performed every time a node
// boots").  On MCO-managed OpenShift nodes the driver cannot install the
// packages or the host_id for the operator, but starting the lockspace IS
// something the driver can automate: this Runnable runs
// `vgchange --devicesfile <vg> --lock-start <vg>` on the local node
// whenever a lockspace is known to be needed and not yet confirmed up.
//
// The lockspace concerns only lvmlockd, never LV activation, so this
// stays out of the way of the reconcilers' activation and handoff logic.

const (
	// lockspacePollInterval bounds how long a failing lockspace start
	// takes to be retried.  30 s keeps boot-time races (lvmlockd or
	// sanlock still coming up after a node boot) short-lived without
	// hammering a node whose storage is genuinely broken.
	lockspacePollInterval = 30 * time.Second

	// Event reasons emitted on the VG's ThinPoolLv (or Volume) object.
	// They are the observable trail an admin greps for when provisioning
	// stalls on a node whose lockspace never came up.
	EventReasonLockspaceStarted     = "LockspaceStarted"
	EventReasonLockspaceStartFailed = "LockspaceStartFailed"

	// lockspaceEventMsgMax truncates the command output echoed into
	// events and logs (an LVM failure dump can be long).
	lockspaceEventMsgMax = 512
)

// LockspaceStarter is a manager Runnable that keeps the lvmlockd lockspace
// of every shared VG used on this node started.  It learns the VG names
// exactly like the rest of the node controller does - from the
// `Spec.VgName` of the driver's objects in the watched namespace, the
// same string the reconcilers pass as `--devicesfile` - and runs
// commands.LvmLockStart on the local host for every VG whose start has
// not yet succeeded.  A successful VG is not poked again ("Ruhe" after
// success); the periodic pass only watches for NEW VGs appearing.
//
// Failures never crash the manager and never block the CSI path: each VG
// is attempted independently, errors are logged with root-cause hints and
// mirrored as Warning events, and the next pass retries.
type LockspaceStarter struct {
	// Client lists the driver's objects to discover the shared VGs.
	Client client.Client

	// Recorder emits the LockspaceStarted / LockspaceStartFailed events.
	// Nil is tolerated (unit-constructed starters), matching the nil
	// recorder convention of the node reconcilers.
	Recorder record.EventRecorder

	// Interval between passes.  Zero selects lockspacePollInterval.
	// Tests drive pass() directly; only the Start loop reads this.
	Interval time.Duration

	// lockStart runs the command on the host; nil selects
	// commands.LvmLockStart (tests inject a stub).
	lockStart func(vgName string) (commands.Output, error)

	// WaitFor gates the first pass on node provisioning (kernel modules,
	// host_id, lvmlocal.conf, and a bounded wait for the lvmlockd
	// socket - see HostProvisioner).  SetUpLockspaceStarter wires it to
	// the provisioner singleton; unit tests leave it nil to run cold.
	WaitFor func(ctx context.Context) error

	// started remembers the VGs whose lockspace start succeeded.
	started map[string]bool
}

// SetUpLockspaceStarter registers the lockspace starter with the node
// controller manager.  It is a plain Runnable (no reconciler, no leader
// election): every node runs it for its own host, which is exactly the
// per-node semantics of vgchange --lock-start.
func SetUpLockspaceStarter(mgr ctrl.Manager) error {
	return mgr.Add(&LockspaceStarter{
		Client:   mgr.GetClient(),
		Recorder: mgr.GetEventRecorderFor("kubusan-lockspace-node"),
		// Host provisioning (and its bounded lockd-socket wait) must
		// have had its chance before the first lock-start attempt;
		// SetUpHostProvisioner registers before this in the manager
		// wiring, so the singleton is set.
		WaitFor: hostProvisionerSingleton.WaitReady,
	})
}

// Start runs the first pass immediately, then repeats on the poll
// interval until the manager shuts down.  It always returns nil: a
// lockspace that cannot start (missing lvmlockd, missing host_id, ...)
// must degrade to events and log lines, never crash the node controller
// or wedge the CSI driver.
func (s *LockspaceStarter) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)
	if s.started == nil {
		s.started = make(map[string]bool)
	}
	interval := s.Interval
	if interval <= 0 {
		interval = lockspacePollInterval
	}

	// Start-dependency: sanlock and lvmlockd (the pod's lockd sidecar)
	// plus the provisioning steps must have had their bounded chance
	// first, so the early passes do not fire "lvmlockd is not running"
	// events while the stack is still booting.  WaitFor is bounded and
	// never fails the manager.
	if s.WaitFor != nil {
		logger.V(1).Info("waiting for node host provisioning before the first lockspace pass")
		if err := s.WaitFor(ctx); err != nil {
			return nil // shutdown while waiting
		}
	}

	for {
		if err := s.pass(ctx, logger); err != nil {
			// Only the object listing can fail the pass (API trouble);
			// the next pass retries.
			logger.Error(err, "lockspace pass could not list driver objects")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
}

// pass runs one level-triggered sweep: list the VGs this node must serve,
// attempt the lockspace start of every not-yet-started one, and report
// whether all known VGs are now up.  Exported behaviour is exercised via
// Start; unit tests call this directly.  The returned error is limited to
// listing failures.
func (s *LockspaceStarter) pass(ctx context.Context, logger logr.Logger) error {
	targets, err := s.listVGs(ctx)
	if err != nil {
		return err
	}

	vgs := make([]string, 0, len(targets))
	for vg := range targets {
		vgs = append(vgs, vg)
	}
	sort.Strings(vgs)

	lockStart := s.lockStart
	if lockStart == nil {
		lockStart = commands.LvmLockStart
	}

	for _, vg := range vgs {
		if s.started[vg] {
			continue
		}
		output, err := lockStart(vg)
		if err == nil {
			s.started[vg] = true
			logger.Info("lockspace started on this node",
				"vg", vg, "output", truncateOneLine(string(output.Combined), lockspaceEventMsgMax))
			s.eventf(targets[vg], corev1.EventTypeNormal, EventReasonLockspaceStarted,
				"lvmlockd lockspace for VG %s is started on node %s", vg, config.LocalNodeName)
			continue
		}

		combined := truncateOneLine(string(output.Combined), lockspaceEventMsgMax)
		hint := lockspaceFailureHint(string(output.Combined))
		logger.Error(err, "could not start lvmlockd lockspace on this node; will retry",
			"vg", vg, "output", combined, "hint", hint)
		s.eventf(targets[vg], corev1.EventTypeWarning, EventReasonLockspaceStartFailed,
			"could not start lvmlockd lockspace for VG %s on node %s: %s; %s",
			vg, config.LocalNodeName, combined, hint)
	}
	return nil
}

// listVGs collects the distinct shared VG names from the driver objects
// visible to this node, mapping each VG to an object suitable as the
// event target (a ThinPoolLv of that VG preferred, else a Volume).
func (s *LockspaceStarter) listVGs(ctx context.Context) (map[string]client.Object, error) {
	targets := make(map[string]client.Object)

	pools := &v1alpha1.ThinPoolLvList{}
	if err := s.Client.List(ctx, pools, client.InNamespace(config.Namespace)); err != nil {
		return nil, fmt.Errorf("could not list ThinPoolLvs: %w", err)
	}
	for i := range pools.Items {
		pool := &pools.Items[i]
		if pool.Spec.VgName != "" {
			if _, ok := targets[pool.Spec.VgName]; !ok {
				targets[pool.Spec.VgName] = pool
			}
		}
	}

	volumes := &v1alpha1.VolumeList{}
	if err := s.Client.List(ctx, volumes, client.InNamespace(config.Namespace)); err != nil {
		return nil, fmt.Errorf("could not list Volumes: %w", err)
	}
	for i := range volumes.Items {
		volume := &volumes.Items[i]
		if volume.Spec.VgName != "" {
			if _, ok := targets[volume.Spec.VgName]; !ok {
				targets[volume.Spec.VgName] = volume
			}
		}
	}

	return targets, nil
}

// eventf emits on a nil-safe recorder, like the other node-side helpers.
func (s *LockspaceStarter) eventf(obj client.Object, eventType, reason, messageFmt string, args ...interface{}) {
	if s.Recorder == nil || obj == nil {
		return
	}
	s.Recorder.Eventf(obj, eventType, reason, messageFmt, args...)
}

// lockspaceFailureHint maps the lvm2/lvmlockd failure text onto the
// setup step that is most likely missing on this node.  The matched
// phrases are the exact diagnostics of lockd_start_vg in lvm2's
// lib/locking/lvmlockd.c (verified against lvm2 main, v2.03.x).
func lockspaceFailureHint(combined string) string {
	switch {
	case strings.Contains(combined, "lvmlockd is not enabled"):
		return "set global/use_lvmlockd = 1 in /etc/lvm/lvm.conf on this node"
	case strings.Contains(combined, "invalid sanlock host_id"),
		strings.Contains(combined, "host_id"):
		return "set the unique local/host_id in /etc/lvm/lvmlocal.conf on this node"
	case strings.Contains(combined, "lock manager sanlock is not running"),
		strings.Contains(combined, "sanlock"):
		return "install and start sanlock on this node (systemctl enable --now sanlock)"
	case strings.Contains(combined, "lvmlockd is not running"),
		strings.Contains(combined, "lvmlockd not available"):
		return "install and start lvmlockd on this node (dnf install lvm2-lockd; systemctl enable --now lvmlockd)"
	case strings.Contains(combined, "Failed to find volume group"),
		strings.Contains(combined, "No volume group found"),
		strings.Contains(combined, "not found"):
		return "the VG is not visible on this node: check the shared LUN and /etc/lvm/devices/<vg>"
	default:
		return "check lvmlockd, sanlock and the lvmlocal.conf host_id on this node"
	}
}

// truncateOneLine collapses whitespace and clips long command output so
// it survives as a single event/log line.
func truncateOneLine(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > limit {
		return s[:limit] + "..."
	}
	return s
}
