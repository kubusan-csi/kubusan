// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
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
	// lockspacePollInterval is the pause BETWEEN passes.  A failing
	// lockspace start is therefore retried within ~30 s, which keeps
	// boot-time races (lvmlockd or sanlock still coming up after a node
	// boot) short-lived without hammering a node whose storage is
	// genuinely broken.  The interval never overtakes an attempt:
	// passes are sequential, so a lock-start that blocks in a sanlock
	// lease takeover (see attemptLockStart and
	// commands.LvmLockStart's takeover window) simply delays the next
	// pass instead of being re-issued underneath.
	lockspacePollInterval = 30 * time.Second

	// lockspaceTakeoverNotice is when a still-running lock-start
	// attempt becomes worth a log line: lvm2 documents the sanlock
	// lease takeover inside lock-start as "may take a few seconds to 3
	// min" (issue #350), while a healthy lock-start answers in
	// sub-second time (v0.21.0-rc1 lab logs).  Past one minute the wait
	// is almost certainly a takeover in progress, and the Info line
	// distinguishes a driver patiently letting it finish from one
	// livelocked on short retries.
	lockspaceTakeoverNotice = 60 * time.Second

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
// same string the reconcilers pass as `--devicesfile`.
//
// Per pass and VG it distinguishes three states:
//
//   - never attempted: check whether the VG is actually shared
//     (commands.LvmVGIsShared).  Plain (non-shared) VGs - what the labs
//     and mixed clusters run - are skipped silently and stay untouched:
//     locking them was never lvmlockd's job.  Unknown (VG not visible
//     yet) counts as "try", so the failure events keep naming that
//     cause like before.
//   - not started: run commands.LvmLockStart; success events the
//     transition and moves the VG to "started".
//   - started: re-run the same lock-start as the cheap, idempotent
//     liveness probe (current lvm2 treats an already-started lockspace
//     as success and exits 0, so this costs one local vgchange per VG
//     and pass).  A REAL (in-time, non-zero) failure means the lockspace
//     went away underneath us - the containerized lvmlockd restarted, or
//     someone ran --lock-stop - and the VG drops back to "not started"
//   - with a Warning event, so the next pass (once lockd answers again)
//     re-establishes it.  A probe that merely runs out of its window is
//     a takeover still waiting on sanlock, not a regression, and keeps
//     the started state (see pass; issue #350).  Success stays silent:
//     events mark transitions, not polls.
//
// Failures never crash the manager and never block the CSI path: each VG
// is attempted independently, errors are logged with root-cause hints and
// mirrored as Warning events, and the next pass retries.  A retry only
// ever follows an attempt that actually RETURNED (exit code or the
// command's own takeover-sized kill) - never a short poll window - so an
// in-progress sanlock lease takeover is never cut off by the loop (see
// attemptLockStart; issue #350).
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

	// sharedCheck answers whether a VG is lvmlockd-managed; nil selects
	// commands.LvmVGIsShared (tests inject a stub).
	sharedCheck func(vgName string) (bool, error)

	// devicesFilePresent reports whether the host has the per-VG devices
	// file that every --devicesfile command requires; nil selects
	// commands.LvmDevicesFilePresent (tests inject a stub).
	devicesFilePresent func(vgName string) (bool, error)

	// importDevices creates the devices file from the VG's devices; nil
	// selects commands.LvmImportDevices (tests inject a stub).
	importDevices func(vgName string) (commands.Output, error)

	// releaseLoops sweeps the issue #354 circular loop relics off the
	// node before its LVM commands run; nil selects
	// commands.MaybeDetachDmBackedLoops (rate-limited; tests inject a
	// stub).  The driver's scans are already filter-guarded
	// (config.LvmLockdConfig), but the sweep additionally un-pins the
	// dm targets so detach can proceed and foreign LVM users on the
	// host stop walking into the relic.
	releaseLoops func() []string

	// WaitFor gates the first pass on node provisioning (kernel modules,
	// host_id, lvmlocal.conf, and a bounded wait for the lvmlockd
	// socket - see HostProvisioner).  SetUpLockspaceStarter wires it to
	// the provisioner singleton; unit tests leave it nil to run cold.
	WaitFor func(ctx context.Context) error

	// takeoverNoticeDelay overrides lockspaceTakeoverNotice; zero
	// selects the default.  Tests shorten it to exercise the
	// takeover-suspicion logging at real-clock speed.
	takeoverNoticeDelay time.Duration

	// started remembers the VGs whose lockspace start succeeded.
	started map[string]bool

	// skipped remembers the VGs confirmed plain (not lvmlockd-managed).
	skipped map[string]bool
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
// interval until the manager shuts down.  Passes never overlap: the
// next attempt for a VG can only start once the previous one has
// returned on its own, which is what keeps a sanlock lease takeover
// (up to ~3 min, issue #350) undisturbed by this loop.  It always
// returns nil: a lockspace that cannot start (missing lvmlockd, missing
// host_id, ...) must degrade to events and log lines, never crash the
// node controller or wedge the CSI driver.
func (s *LockspaceStarter) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)
	if s.started == nil {
		s.started = make(map[string]bool)
	}
	if s.skipped == nil {
		s.skipped = make(map[string]bool)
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
		// WaitFor only ever returns the context error (bounded grace
		// on provisioning, never a failure of its own): either way the
		// manager shuts down here.
		err := s.WaitFor(ctx)
		shuttingDown := ctx.Err() != nil
		_ = err
		if shuttingDown {
			return nil //nolint:nilerr // WaitFor surfaces only ctx completion; shutting down is not a failure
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

// pass runs one level-triggered sweep over the VGs this node must
// serve: plain VGs are identified once and skipped, not-yet-started
// shared VGs get their lockspace started, and already-started ones are
// re-verified with the idempotent lock-start (see the type doc).
// Events mark transitions only.  Exported behaviour is exercised via
// Start; unit tests call this directly.  The returned error is limited
// to listing failures.
func (s *LockspaceStarter) pass(ctx context.Context, logger logr.Logger) error {
	targets, err := s.listVGs(ctx)
	if err != nil {
		return err
	}

	// Issue #354: sweep circular loop relics (loops backed by this
	// node's kubusan dm targets) before the pass' first LVM command.
	// Rate-limited inside commands; the vgimportdevices here is exactly
	// the scan class that historically walked into the relic stack.
	releaseLoops := s.releaseLoops
	if releaseLoops == nil {
		releaseLoops = commands.MaybeDetachDmBackedLoops
	}
	if released := releaseLoops(); len(released) > 0 {
		logger.Info("released circular loop relics before the lockspace pass",
			"loops", released)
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
	sharedCheck := s.sharedCheck
	if sharedCheck == nil {
		sharedCheck = commands.LvmVGIsShared
	}
	devicesFilePresent := s.devicesFilePresent
	if devicesFilePresent == nil {
		devicesFilePresent = commands.LvmDevicesFilePresent
	}
	importDevices := s.importDevices
	if importDevices == nil {
		importDevices = commands.LvmImportDevices
	}

	for _, vg := range vgs {
		// vgimportdevices (re)creates the per-VG devices file from the
		// devices the VG ACTUALLY uses; cheap and idempotent, so it
		// runs before anything else that touches the VG on this node -
		// EVERY pass, not just the first.  An externally created VG -
		// the documented shared-VG workflow - arrives without a file,
		// and a grow (pvcreate/vgextend, wizard-run or out-of-band)
		// changes the VG's device set while the file already exists:
		// refreshing only on absence left every non-executor node at
		// probe error vg-missing-pvs forever after the first live grow
		// (issue #267).  (The lockd pod's lease keeper reads exactly
		// these files to discover the VGs of this node.)
		present, err := devicesFilePresent(vg)
		if err != nil {
			logger.Error(err, "could not check the per-VG devices file; will retry", "vg", vg)
			continue
		}
		importOut, importErr := importDevices(vg)
		if importErr != nil {
			combined := truncateOneLine(string(importOut.Combined))
			logger.Error(importErr, "could not refresh the per-VG devices file; will retry",
				"vg", vg, "output", combined)
			if !present {
				// No file at all: every --devicesfile command is a hard
				// error ("Devices file not found", verified on lvm
				// 2.03.38), so this pass must not touch the VG further -
				// and the admin must hear about it.
				s.eventf(targets[vg], corev1.EventTypeWarning, EventReasonLockspaceStartFailed,
					"could not create /etc/lvm/devices/%s on node %s (vgimportdevices failed): %s",
					vg, config.LocalNodeName, combined)
				continue
			}
			// A failed REFRESH (the VG is momentarily invisible - a LUN
			// flap) must not skip the lock-start re-verification below;
			// the next pass retries.
		} else if !present {
			logger.Info("created the per-VG devices file",
				"vg", vg, "output", truncateOneLine(string(importOut.Combined)))
		}

		if s.started[vg] {
			// Re-verification.  lvmlockd lock-start is idempotent, so
			// this doubles as the liveness probe for "our lockspace is
			// still up in lvmlockd" - which the started map alone cannot
			// know once the lockd sidecar has been restarted.
			output, err := s.attemptLockStart(lockStart, vg, logger)
			if err == nil {
				continue // still up: silence
			}
			if errors.Is(err, commands.ErrTimedOut) {
				// The probe ran out of its window while waiting on the
				// lock stack - NOT evidence that the lockspace went
				// away.  On a host whose lockd restarted this very
				// probe is the takeover attempt; demoting the VG to
				// "not started" here would fire the next pass'
				// --lock-start (and a Warning event) straight into the
				// takeover still in progress - the issue #350 livelock
				// shape.  Keep the state and re-probe next pass; a real
				// regression answers with a quick non-zero exit and
				// lands in the branch below.
				logger.Info("lockspace liveness probe ran out of its window while waiting on the lock stack; assuming a sanlock lease takeover is in progress and keeping the started state; will re-probe",
					"vg", vg, "output", truncateOneLine(string(output.Combined)))
				continue
			}
			combined := truncateOneLine(string(output.Combined))
			delete(s.started, vg)
			logger.Error(err, "lockspace is no longer confirmed started on this node; will re-start it",
				"vg", vg, "output", combined)
			s.eventf(targets[vg], corev1.EventTypeWarning, EventReasonLockspaceStartFailed,
				"lvmlockd lockspace for VG %s on node %s is no longer started (lvmlockd restarted or lockspace stopped?): %s",
				vg, config.LocalNodeName, combined)
			lockdMetrics.recordLockspaceStartFailure(vg)
			continue
		}
		if s.skipped[vg] {
			continue
		}

		shared, err := sharedCheck(vg)
		if err != nil {
			// "Unknown" (VG not visible, lvm not answering): fall
			// through to the lock-start, whose failure events name this
			// cause exactly like before - and a VG that never even shows
			// up in vgs deserves the noise.
			logger.V(1).Info("cannot tell whether the VG is shared; attempting lock-start anyway",
				"vg", vg, "err", err.Error())
		} else if !shared {
			// A plain VG is nobody's lockspace: no command, no event.
			// (docs/1's lock-start step exists for shared VGs; keeping
			// plain-VG nodes silent preserves their pre-lvmlockd
			// behavior.)
			s.skipped[vg] = true
			logger.Info("VG is not shared; no lvmlockd lockspace needed", "vg", vg)
			continue
		}

		output, err := s.attemptLockStart(lockStart, vg, logger)
		if err == nil {
			s.started[vg] = true
			logger.Info("lockspace started on this node",
				"vg", vg, "output", truncateOneLine(string(output.Combined)))
			s.eventf(targets[vg], corev1.EventTypeNormal, EventReasonLockspaceStarted,
				"lvmlockd lockspace for VG %s is started on node %s", vg, config.LocalNodeName)
			continue
		}

		combined := truncateOneLine(string(output.Combined))
		if errors.Is(err, commands.ErrTimedOut) {
			// The attempt got its full takeover-sized window and sanlock
			// still had not finished (issue #350).  That is not the
			// "setup step missing" class the hint below maps; name the
			// real suspicion instead - and note that the next pass'
			// retry can only start now, after this attempt returned, so
			// it never cuts into a running takeover.
			logger.Error(err, "lvmlockd lockspace start ran out of its takeover window on this node; the sanlock lease wait did not finish; will retry with a fresh window",
				"vg", vg, "output", combined)
			s.eventf(targets[vg], corev1.EventTypeWarning, EventReasonLockspaceStartFailed,
				"lvmlockd lockspace for VG %s on node %s was still waiting on sanlock (lease takeover?) when its takeover-sized window expired: %s; check shared storage latency and LVM scan noise on this node",
				vg, config.LocalNodeName, combined)
			lockdMetrics.recordLockspaceStartFailure(vg)
			continue
		}
		hint := lockspaceFailureHint(string(output.Combined))
		logger.Error(err, "could not start lvmlockd lockspace on this node; will retry",
			"vg", vg, "output", combined, "hint", hint)
		s.eventf(targets[vg], corev1.EventTypeWarning, EventReasonLockspaceStartFailed,
			"could not start lvmlockd lockspace for VG %s on node %s: %s; %s",
			vg, config.LocalNodeName, combined, hint)
		lockdMetrics.recordLockspaceStartFailure(vg)
	}
	return nil
}

// attemptLockStart runs exactly one lock-start attempt and waits for it
// to RETURN.  When it is still running past lockspaceTakeoverNotice the
// wait gets an Info line (sanlock lease takeover suspicion - issue #350
// diagnosis), and the attempt is then simply let to finish.
//
// The waiting is the fix: the issue #350 livelock came from attempts
// being cut off - short poll windows piling new --lock-start calls onto
// one another and the generic command bound SIGKILLing the waiter - and
// every killed vgchange makes sanlock discard the lease acquisition it
// is performing, restarting the documented up-to-3-minute expiry wait
// from zero so that no takeover ever completes.  Therefore an attempt is
// never abandoned and never re-issued while in flight: retries follow
// the previous attempt's real return only (exit code, or the command's
// own takeover-sized window, see commands.LvmLockStart), which also
// paces the loop without a busy-wait.
func (s *LockspaceStarter) attemptLockStart(
	lockStart func(vgName string) (commands.Output, error),
	vg string,
	logger logr.Logger,
) (commands.Output, error) {
	notice := s.takeoverNoticeDelay
	if notice <= 0 {
		notice = lockspaceTakeoverNotice
	}

	type outcome struct {
		output commands.Output
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		output, err := lockStart(vg)
		done <- outcome{output: output, err: err}
	}()

	select {
	case o := <-done:
		return o.output, o.err
	case <-time.After(notice):
		logger.Info("lock-start attempt is still running: a sanlock lease takeover can take up to 3 minutes; letting this attempt finish instead of re-issuing it",
			"vg", vg, "runningFor", notice.String())
		o := <-done
		return o.output, o.err
	}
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

	// The storage wizard (#131) declares VGs before any volume exists:
	// a fresh KubuSanStorage CR must get its lockspace started (and its
	// devices file created, see the vgimportdevices pass) even while
	// the VG holds no ThinPoolLv or Volume yet.
	storages := &v1alpha1.KubuSanStorageList{}
	if err := s.Client.List(ctx, storages, client.InNamespace(config.Namespace)); err != nil {
		return nil, fmt.Errorf("could not list KubuSanStorages: %w", err)
	}
	for i := range storages.Items {
		storage := &storages.Items[i]
		if storage.Spec.VgName != "" {
			if _, ok := targets[storage.Spec.VgName]; !ok {
				targets[storage.Spec.VgName] = storage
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
// Since the containerized lockd stack (the pod's lvmlockd container),
// the hints point there first - the host package route of docs/1 only
// applies to non-driver-managed installs.
func lockspaceFailureHint(combined string) string {
	switch {
	case strings.Contains(combined, "lvmlockd is not enabled"):
		return "the driver injects global/use_lvmlockd = 1 via --config on every command; if this appears anyway, an ancient lvm2 rejected the injection (docs/1 documents setting it in /etc/lvm/lvm.conf)"
	case strings.Contains(combined, "invalid sanlock host_id"),
		strings.Contains(combined, "host_id"):
		return "the node controller writes local/host_id into /etc/lvm/lvmlocal.conf from the " + config.HostIDConfigMapName + " ConfigMap; look for a recent HostIDReservationFailed event"
	case strings.Contains(combined, "lock manager sanlock is not running"),
		strings.Contains(combined, "sanlock"):
		return "sanlock should run in the lockd container of this node's kubusan-lockd pod (kubectl logs -n " + config.Namespace + " -l app.kubernetes.io/component=lockd); host installs: systemctl enable --now sanlock"
	case strings.Contains(combined, "lvmlockd is not running"),
		strings.Contains(combined, "lvmlockd not available"):
		return "lvmlockd should run in the lockd container of this node's kubusan-lockd pod (kubectl logs -n " + config.Namespace + " -l app.kubernetes.io/component=lockd); host installs: dnf install lvm2-lockd && systemctl enable --now lvmlockd"
	case strings.Contains(combined, "Failed to find volume group"),
		strings.Contains(combined, "No volume group found"),
		strings.Contains(combined, "not found"):
		return "the VG is not visible on this node: check the shared LUN and /etc/lvm/devices/<vg>"
	default:
		return "check the kubusan-lockd pod on this node (kubectl -n " + config.Namespace + " get pods -l app.kubernetes.io/component=lockd), and the " + config.HostIDConfigMapName + " host_id in /etc/lvm/lvmlocal.conf"
	}
}

// truncateOneLine collapses whitespace and clips long command output so
// it survives as a single event/log line.
func truncateOneLine(s string) string {
	limit := lockspaceEventMsgMax
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > limit {
		return s[:limit] + "..."
	}
	return s
}
