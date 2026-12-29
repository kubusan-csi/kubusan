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
	k8serror "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/conditions"
	"kubusan.io/kubusan/internal/common/config"
)

// HostProvisioner is a manager Runnable that automates the three
// per-node setup steps docs/1-getting-started.md used to demand from
// every admin before the driver was installed:
//
//  1. Kernel modules nbd and dm-thin-pool ("modules-load.d" step).  The
//     driver cannot write a modules-load.d drop-in (that is a
//     MachineConfig decision on OpenShift), but it can - and must - make
//     sure the modules are loaded before it relies on them, every time
//     the node pod starts.
//  2. The sanlock host_id reservation (hostid.go) and
//  3. the host's /etc/lvm/lvmlocal.conf generated from it.
//
// It additionally waits for the containerized lvmlockd (the pod's
// lvmlockd sidecar, see internal/lockd) to bind its socket in the host's
// /run/lvm, so the LockspaceStarter - which consumes WaitReady - does
// not spend its first passes failing "lvmlockd is not running" on a node
// whose daemons are still booting.  That wait is bounded: after a few
// passes without a socket the provisioner reports Ready anyway (with a
// Warning event), because a permanently missing lockd is better
// diagnosed through the lockspace starter's per-VG events than by
// silence here, and plain-VG volume work must proceed regardless.
//
// Every step is idempotent; failures never crash the manager, they are
// logged and mirrored as Warning events on this pod (the natural object
// for "this node is not provisioned") and retried on the next pass.
type HostProvisioner struct {
	// Client reads and writes the host-id ConfigMap.
	Client client.Client

	// Recorder emits the warning events; nil is tolerated like the
	// other node Runnables.
	Recorder record.EventRecorder

	// Interval between passes while steps are still missing.  Zero
	// selects hostProvisionInterval.
	Interval time.Duration

	// lockdSocketGracePasses bounds the wait for the lvmlockd socket
	// before reporting Ready anyway.  Zero selects
	// defaultLockdSocketGracePasses.
	lockdSocketGracePasses int

	// Seams for unit tests (production defaults in NewHostProvisioner).
	moduleLoaded  func(modName string) (bool, error)
	loadModule    func(modName string) error
	assignHostID  func(ctx context.Context, nodeName string) (int, error)
	readLvmLocal  func() (string, error)
	writeLvmLocal func(contents string) error
	pathExists    func(hostPath string) (bool, error)

	// daemonHostIDs reads the EFFECTIVE host_id of the running sanlock
	// daemon per registered lockspace (production:
	// sanlockDaemonHostIDs).  Empty map: the daemon (if any) holds no
	// registrations - the safe state.
	daemonHostIDs func() (map[string]int, error)

	// restartLockStack terminates the KubuSAN-managed lock-manager
	// pair so the lockd container restarts it fresh (production:
	// restartKubusanLockStack); it reports whether it acted.
	restartLockStack func() (bool, error)

	// deleteLockdPod deletes THIS node's kubusan-lockd pod so the
	// DaemonSet re-runs the lock stack and re-registers under the
	// reserved id (production: deleteOwnLockdPod; lockdpod.go,
	// issue #637).  It reports ("", nil) when nothing is deletable.
	deleteLockdPod func(ctx context.Context) (string, error)

	// reportHostIDMismatch mirrors the mismatch verdict into the
	// KubuSanStorage CRs' status conditions (production:
	// applyHostIDMismatchCondition); "" clears (sets False - the
	// cluster controller PRESERVES foreign conditions in its own
	// server-side-apply, so removal is not possible and flipping the
	// status is the convention that survives every writer).
	reportHostIDMismatch func(ctx context.Context, message string) error

	// now is the clock seam for the restart backoff.
	now func() time.Time

	// step state
	modulesDone  bool
	hostIDDone   bool
	hostID       int
	lvmLocalDone bool
	socketSeen   bool
	socketPasses int
	socketGaveUp bool
	done         bool

	// host-id effectiveness state (issue #351)
	// effectiveCheckedID is the host_id whose daemon view was last
	// confirmed (0: never, or invalidated by a re-key).
	effectiveCheckedID int
	// verifyFails counts consecutive daemon-query failures against the
	// bounded grace (mirrors socketPasses).
	verifyFails int
	// mismatchReported remembers whether the last reported condition
	// said "mismatch" (drives the event/condition transition edges).
	mismatchReported bool
	// nextRestartAt bounds the next restart attempt; mismatchStreak
	// doubles the wait per attempt (backoff), reset on verification.
	nextRestartAt  time.Time
	mismatchStreak int

	// issue #637 escalation state
	// sawStackRestart: a lock-stack restart in this mismatch episode
	// ACTED (reported restarted=true) - the proof the pair is
	// KubuSAN-managed and the escalation ladder applies (a
	// host-managed stack is reported, never churned, docs/1).
	sawStackRestart bool
	// lastStaleSig is the mismatching-registration signature of the
	// pass that last ran an ACTED restart; the same signature again
	// means the restart changed nothing (the #637 phantom trigger,
	// lockdpod.go).
	lastStaleSig string
	// nextLockdDeleteAt is the earliest next lockd-pod deletion
	// (lockdPodDeleteBackoff); a successful escalation also paces
	// nextRestartAt to it, so the replacement pod settles first.
	nextLockdDeleteAt time.Time

	ready       chan struct{}
	readyClosed bool
}

const (
	// hostProvisionInterval: retries for host-local work; cheap enough
	// to keep hammering a broken node (like the lockspace starter).
	hostProvisionInterval = 30 * time.Second

	// Event reasons of the provisioning steps.
	EventReasonKernelModuleFailed = "KernelModuleLoadFailed"
	EventReasonHostIDFailed       = "HostIDReservationFailed"
	EventReasonLvmLocalConfFailed = "LvmLocalConfWriteFailed"
	// EventReasonHostIDMismatch fires while the RUNNING sanlock daemon
	// disagrees with the reserved host_id (issue #351): the write to
	// lvmlocal.conf only reaches daemons started afterwards, so a
	// re-key without a lock-stack restart silently splits lease
	// ownership on the shared VG.  The provisioner restarts its own
	// lock stack and retries until the daemon's view agrees.
	EventReasonHostIDMismatch = "HostIDMismatch"
	// EventReasonHostIDMismatchResolved is the Normal recovery event of
	// EventReasonHostIDMismatch (issue #484): the daemon's view agrees
	// with the reserved id again and the condition on the
	// KubuSanStorage CRs is cleared.
	EventReasonHostIDMismatchResolved = "HostIDMismatchResolved"
	// EventReasonLockdNotReady keeps its historical name (dashboards
	// and runbooks grep for it); "Sidecar" in the reason predates the
	// dedicated kubusan-lockd DaemonSet.
	EventReasonLockdNotReady = "LvmlockdSidecarNotReady"

	// LvmlockdSocketPath is where the lock-manager DaemonSet binds its
	// host socket (lvm's locking/lockd_socket default; the kubusan-lockd
	// pod publishes it through its hostPath /run mount); a host lvm
	// command reaching that socket is the proof the whole lockd stack
	// is up.
	LvmlockdSocketPath = "/run/lvm/lvmlockd.socket"

	// defaultLockdSocketGracePasses bounds the socket wait: 10 passes at
	// the 30 s interval cover slow image pulls and sanlock startup; past
	// that the provisioner defers to the lockspace starter's reporting.
	defaultLockdSocketGracePasses = 10

	// hostIDVerifyGracePasses bounds the wait for the sanlock daemon
	// to become queryable for the host-id cross-check (issue #351).
	// The check runs after the socket step, so a still-booting lockd
	// usually passes the socket by then; the grace only absorbs the
	// short windows where the daemon answers its socket but the
	// nsenter query fails (restarts, exec failures).  Past it the
	// provisioner reports the inability to verify (one Warning) and
	// proceeds - the same bounded posture as the socket wait, chosen
	// over blocking forever because a permanently missing lockd shows
	// up loudly in the lockspace starter's per-VG events.
	hostIDVerifyGracePasses = 5

	// hostIDRestartBaseBackoff is the first wait between restart
	// attempts against a daemon that keeps reporting the old id; each
	// attempt doubles it (up to hostIDRestartMaxBackoff).  Restarting
	// more often than the supervisor's container restart can complete
	// would only stack restarts on restarts.
	hostIDRestartBaseBackoff = 30 * time.Second
	hostIDRestartMaxBackoff  = 10 * time.Minute

	// hostProvisionerFieldOwnerPrefix is the server-side-apply field
	// manager of the HostProvisioner's own status writes (the
	// HostIDMismatch condition on KubuSanStorage).  Per-node like the
	// storage probe's, so several nodes' mismatches coexist.
	hostProvisionerFieldOwnerPrefix = "kubusan-host-provisioner/"
)

// kernelModules lists the modules the driver needs loaded on every node
// (docs/1 "modules-load.d" step).  nbd carries the cross-node exports,
// dm-thin-pool backs Thin mode; both are auto-loaded on most kernels
// today, which makes the modprobe a verification, not a surprise.
var kernelModules = []string{"nbd", "dm-thin-pool"}

// hostProvisionerSingleton is set by SetUpHostProvisioner so that
// SetUpLockspaceStarter (registered right after it in the manager wiring)
// can gate its first pass on WaitReady.  Single Runnables per process,
// like the package's other manager-level state.
var hostProvisionerSingleton *HostProvisioner

// NewHostProvisioner builds the provisioner against the real host.
func NewHostProvisioner(c client.Client, rec record.EventRecorder) *HostProvisioner {
	p := &HostProvisioner{
		Client:           c,
		Recorder:         rec,
		moduleLoaded:     commands.KernelModuleLoaded,
		loadModule:       commands.LoadKernelModule,
		assignHostID:     func(ctx context.Context, node string) (int, error) { return reserveHostID(ctx, c, node) },
		readLvmLocal:     commands.ReadLvmLocalConf,
		writeLvmLocal:    commands.WriteLvmLocalConf,
		pathExists:       commands.PathExistsOnHost,
		daemonHostIDs:    sanlockDaemonHostIDs,
		restartLockStack: restartKubusanLockStack,
		reportHostIDMismatch: func(ctx context.Context, message string) error {
			return applyHostIDMismatchCondition(ctx, c, rec, message)
		},
		ready: make(chan struct{}),
	}
	// The issue #637 escalation needs the provisioner's own client,
	// so it attaches as a method value on the finished struct.
	p.deleteLockdPod = p.deleteOwnLockdPod
	return p
}

// SetUpHostProvisioner registers the host provisioner with the node
// controller manager.
func SetUpHostProvisioner(mgr ctrl.Manager) error {
	p := NewHostProvisioner(mgr.GetClient(), mgr.GetEventRecorderFor("kubusan-host-node"))
	hostProvisionerSingleton = p
	return mgr.Add(p)
}

// WaitReady blocks until every provisioning step that gates the
// lockspace starter has succeeded once (or the bounded lockd wait has
// expired).  It returns ctx.Err() if the manager shuts down first.
func (p *HostProvisioner) WaitReady(ctx context.Context) error {
	if p == nil {
		return nil
	}
	select {
	case <-p.ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Start runs provisioning passes until Ready, then idles until the
// manager shuts down.  It always returns nil (a node that cannot
// provision degrades to events, never to a crash loop of the manager).
func (p *HostProvisioner) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)
	if p.ready == nil {
		p.ready = make(chan struct{})
	}
	interval := p.Interval
	if interval <= 0 {
		interval = hostProvisionInterval
	}

	for {
		if p.pass(ctx, logger) && !p.readyClosed {
			logger.Info("host provisioning complete",
				"hostID", p.hostID, "lvmlockdSocketSeen", p.socketSeen)
			p.readyClosed = true
			close(p.ready)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
}

// pass runs one provisioning sweep and reports whether everything
// agrees right now.  Passes keep running after readiness: a host-id
// re-key at runtime (issue #351 - a recreated ConfigMap under a live
// node) is exactly the case that only a continuing watch can catch,
// and every step is cheap (a ConfigMap read, a file read, a stat) or
// latched.
func (p *HostProvisioner) pass(ctx context.Context, logger logr.Logger) bool {
	ok := p.passModules(logger) &&
		p.passHostID(ctx, logger) &&
		p.passLvmLocalConf(logger) &&
		p.passLockdSocket(logger) &&
		p.passHostIDEffective(ctx, logger)
	p.done = ok
	return ok
}

// passModules loads (or verifies) every kernel module.
func (p *HostProvisioner) passModules(logger logr.Logger) bool {
	if p.modulesDone {
		return true
	}
	for _, mod := range kernelModules {
		loaded, err := p.moduleLoaded(mod)
		if err != nil {
			// Cannot even inspect (host PID namespace gone?): fall back
			// to attempting the load, which is how we notice the real
			// problem.
			logger.Error(err, "could not inspect kernel module state; attempting modprobe", "module", mod)
		} else if loaded {
			continue
		}
		logger.Info("loading kernel module on this node", "module", mod)
		if err := p.loadModule(mod); err != nil {
			p.eventf(EventReasonKernelModuleFailed,
				"could not load kernel module %s on node %s: %s (volumes needing it will fail until this works; docs/1-getting-started.md calls this the modules-load.d step)",
				mod, config.LocalNodeName, err)
			logger.Error(err, "kernel module load failed; will retry", "module", mod)
			return false
		}
		// Verify, so a modprobe that lied (module blacklisted, kernel
		// without it) surfaces instead of failing deeper down.
		loaded, err = p.moduleLoaded(mod)
		if err != nil || !loaded {
			p.eventf(EventReasonKernelModuleFailed,
				"kernel module %s still not loaded on node %s after modprobe (err %v)", mod, config.LocalNodeName, err)
			return false
		}
		logger.Info("kernel module loaded", "module", mod)
	}
	p.modulesDone = true
	return true
}

// passHostID reserves/reads this node's sanlock host_id.  It runs on
// EVERY pass (no done-latch): the reservation is one cached ConfigMap
// read, and catching a re-key while the node lives (a recreated
// kubusan-host-ids map, issue #351) is the point - a changed id
// invalidates the written file and the verified daemon view.
func (p *HostProvisioner) passHostID(ctx context.Context, logger logr.Logger) bool {
	id, err := p.assignHostID(ctx, config.LocalNodeName)
	if err != nil {
		p.eventf(EventReasonHostIDFailed,
			"could not reserve the sanlock host_id for node %s: %s", config.LocalNodeName, err)
		logger.Error(err, "host_id reservation failed; will retry")
		return false
	}
	if p.hostID == 0 {
		logger.Info("reserved sanlock host_id for this node", "hostID", id)
	} else if id != p.hostID {
		logger.Info("sanlock host_id changed for this node; rewriting lvmlocal.conf and re-verifying the lock stack",
			"previous", p.hostID, "hostID", id)
		p.lvmLocalDone = false
		p.effectiveCheckedID = 0
		p.verifyFails = 0
		p.mismatchStreak = 0
		p.nextRestartAt = time.Time{}
		// A new reservation opens a new mismatch episode: the
		// escalation ladder (issue #637) starts from scratch, the
		// previous one's backoffs describe the previous id.
		p.sawStackRestart = false
		p.lastStaleSig = ""
		p.nextLockdDeleteAt = time.Time{}
	}
	p.hostID = id
	p.hostIDDone = true
	return true
}

// passLvmLocalConf writes the host's /etc/lvm/lvmlocal.conf from the
// reservation, skipping the write when the file already says exactly
// that (no churn on every pass).
func (p *HostProvisioner) passLvmLocalConf(logger logr.Logger) bool {
	if p.lvmLocalDone {
		return true
	}
	if !p.hostIDDone {
		return false
	}
	want := lvmLocalConf(p.hostID)
	current, err := p.readLvmLocal()
	if err != nil {
		p.eventf(EventReasonLvmLocalConfFailed,
			"could not read /etc/lvm/lvmlocal.conf on node %s: %s", config.LocalNodeName, err)
		logger.Error(err, "could not read host lvmlocal.conf; will retry")
		return false
	}
	if current == want {
		p.lvmLocalDone = true
		return true
	}
	if current != "" {
		// Honest paper trail: whatever was there (an admin's own
		// host_id, or a stale id from an earlier version) is replaced.
		logger.Info("replacing host /etc/lvm/lvmlocal.conf with the KubuSAN-managed content",
			"previous", truncateOneLine(current))
	}
	if err := p.writeLvmLocal(want); err != nil {
		p.eventf(EventReasonLvmLocalConfFailed,
			"could not write /etc/lvm/lvmlocal.conf on node %s: %s", config.LocalNodeName, err)
		logger.Error(err, "could not write host lvmlocal.conf; will retry")
		return false
	}
	logger.Info("wrote host /etc/lvm/lvmlocal.conf", "hostID", p.hostID)
	p.lvmLocalDone = true
	return true
}

// passLockdSocket waits (bounded) for the lvmlockd sidecar to bind its
// host socket.
func (p *HostProvisioner) passLockdSocket(logger logr.Logger) bool {
	if p.socketSeen || p.socketGaveUp {
		return true
	}
	grace := p.lockdSocketGracePasses
	if grace <= 0 {
		grace = defaultLockdSocketGracePasses
	}
	p.socketPasses++
	exists, err := p.pathExists(LvmlockdSocketPath)
	if err != nil {
		logger.Error(err, "could not look for the lvmlockd socket on the host")
	}
	if exists {
		p.socketSeen = true
		logger.Info("lvmlockd socket present on this node", "path", LvmlockdSocketPath)
		return true
	}
	if p.socketPasses >= grace {
		p.socketGaveUp = true
		p.eventf(EventReasonLockdNotReady,
			"no lvmlockd socket at %s on node %s after %d provisioning passes; proceeding anyway - shared VGs will report lockspace failures until the kubusan-lockd pod on this node answers (plain VGs are unaffected)",
			LvmlockdSocketPath, config.LocalNodeName, p.socketPasses)
		return true
	}
	logger.Info("waiting for the lvmlockd socket on this node",
		"path", LvmlockdSocketPath, "pass", p.socketPasses)
	return false
}

// passHostIDEffective verifies that the EFFECTIVE host_id of the
// running lock stack agrees with the id just written to
// /etc/lvm/lvmlocal.conf (issue #351).
//
// The channel is sanlock's own daemon query ("sanlock client status",
// see sanlockDaemonHostIDs in hostid.go): its per-lockspace host_id
// is exactly what live lease renewals are written under, so it is the
// only answer that matters - lvmlocal.conf agreeing with the ConfigMap
// proves nothing about the daemon that registered the lockspace under
// the PREVIOUS id.  A daemon with no registered lockspaces agrees by
// construction (the next lock-start reads the fresh file).
//
// On a disagreement the KubuSAN-managed lock stack is restarted (the
// fresh pair carries no registrations; the LockspaceStarter re-starts
// the lockspaces with the new id) - while the disagreement stands the
// pass fails, a Warning event and the HostIDMismatch condition on the
// KubuSanStorage CRs name it, and the pass loop retries with a
// doubling backoff on the restart.  Host-managed lock stacks are
// never signaled: there the condition is all the driver does, plus a
// message telling the administrator to restart sanlock/lvmlockd.
//
// Issue #637 adds the rung above the restart: when the restarts stop
// converging - the SAME stale registrations stand across a restart
// that acted (the daemon kept the foreign ids; "sanlock client
// status" per-lockspace host_id is exactly the id live renewals are
// written under), or an acted-restart streak crosses the threshold
// while the mismatch stands - the pass deletes this node's kubusan-
// lockd pod so the DaemonSet re-runs the whole stack and the lease
// keeper re-registers under the reserved id.  Never a foreign node's
// pod (docs/14 invariant 2): a shuffle that hit another live node is
// healed by THAT node's own provisioner.  See lockdpod.go for the
// triggers, bounds and RBAC.
func (p *HostProvisioner) passHostIDEffective(ctx context.Context, logger logr.Logger) bool {
	if p.socketGaveUp && !p.socketSeen {
		// The bounded lockd wait expired without a daemon ever
		// answering: nothing stale can exist, and the lockspace
		// starter carries the reporting for the missing lockd.
		return true
	}
	if p.hostID != 0 && p.effectiveCheckedID == p.hostID {
		return true
	}
	if p.daemonHostIDs == nil || p.restartLockStack == nil {
		// Unit-constructed provisioner without the host seams (like
		// the nil-Recorder tolerance): no verdict to invent.
		return true
	}
	ids, err := p.daemonHostIDs()
	if err != nil {
		p.verifyFails++
		if p.verifyFails < hostIDVerifyGracePasses {
			logger.Info("could not query the lock stack's effective host_id; will retry",
				"pass", p.verifyFails, "error", err.Error())
			return false
		}
		// Grace expired: report honestly and proceed (the same bounded
		// posture as the lockd socket wait - a deeper hang here would
		// withhold readiness from the lockspace starter forever).
		p.eventf(EventReasonHostIDMismatch,
			"cannot verify that the sanlock daemon on node %s uses the reserved host_id %d: %s "+
				"(proceeding after %d attempts; a daemon still holding an older host_id will fail lockspace start - "+
				"restart the kubusan-lockd pod on this node if shared VGs misbehave)",
			config.LocalNodeName, p.hostID, err, p.verifyFails)
		p.effectiveCheckedID = p.hostID
		return true
	}
	p.verifyFails = 0

	var stale []string
	for _, lockspace := range sortedLockspaces(ids) {
		if ids[lockspace] != p.hostID {
			stale = append(stale, fmt.Sprintf("%s=%d", lockspace, ids[lockspace]))
		}
	}
	if len(stale) == 0 {
		lockdMetrics.recordHostIDMismatch(false)
		if p.mismatchReported {
			if err := p.clearHostIDMismatch(ctx); err != nil {
				logger.Error(err, "could not clear the HostIDMismatch condition; will retry")
				return false
			}
			logger.Info("the sanlock daemon agrees with the reserved host_id again", "hostID", p.hostID)
		}
		p.effectiveCheckedID = p.hostID
		p.mismatchStreak = 0
		p.nextRestartAt = time.Time{}
		p.sawStackRestart = false
		p.lastStaleSig = ""
		p.nextLockdDeleteAt = time.Time{}
		return true
	}

	message := fmt.Sprintf(
		"the sanlock daemon on node %s still holds stale registrations [%s] while the reserved host_id is %d "+
			"(ConfigMap %s written to /etc/lvm/lvmlocal.conf): leases would be renewed under one id and claimed "+
			"under another (split shared VG, issue #351)",
		config.LocalNodeName, strings.Join(stale, ", "), p.hostID, config.HostIDConfigMapName)

	// Restart with a doubling backoff; "restarted=false" means only
	// host-managed daemons were found (or none appeared between the
	// query and this call) - reported, never signaled.  Once those
	// restarts demonstrably do not converge (lockdpod.go's triggers),
	// the pass escalates: THIS node's lockd pod is deleted so the
	// DaemonSet re-runs the whole stack and re-registers under the
	// reserved id (issue #637) - still never a foreign node's pod,
	// never sanlock itself (docs/14 invariant 2).
	restarted, restartErr := false, error(nil)
	escalatedNow := false
	escalated := ""
	now := time.Now
	if p.now != nil {
		now = p.now
	}
	if !now().Before(p.nextRestartAt) {
		if reason := p.escalationWarrantsLockdDelete(stale, logger); reason != "" && !now().Before(p.nextLockdDeleteAt) {
			escalatedNow = true
			escalated = p.forceLockdReregistration(ctx, reason)
			p.nextLockdDeleteAt = now().Add(lockdPodDeleteBackoff)
			// The replacement pod IS the restart; let it settle
			// before the next action of either kind.
			p.nextRestartAt = p.nextLockdDeleteAt
		} else {
			restarted, restartErr = p.restartLockStack()
			if restarted {
				p.sawStackRestart = true
				// Remember what the daemon looked like when this
				// restart fired: the same signature again means it
				// changed nothing (the #637 phantom).
				p.lastStaleSig = staleSignature(stale)
				lockdMetrics.recordLockStackRestart(lockStackRestartHostIDMismatch)
			}
			backoff := hostIDRestartBaseBackoff << p.mismatchStreak
			if backoff > hostIDRestartMaxBackoff || backoff <= 0 {
				backoff = hostIDRestartMaxBackoff
			}
			p.mismatchStreak++
			p.nextRestartAt = now().Add(backoff)
		}
	}

	if restartErr != nil {
		message += fmt.Sprintf("; restarting the lock stack failed: %s", restartErr)
	} else if restarted {
		message += "; restarted the KubuSAN lock stack so the new id takes effect"
	} else if !escalatedNow {
		message += "; KubuSAN does not restart host-managed sanlock/lvmlockd - restart them to make the reserved id effective"
	}
	if escalated != "" {
		message += "; " + escalated
	}

	// The condition is re-APPLIED on every mismatching pass, not only
	// on the transition: all nodes share the single
	// conditions[type=HostIDMismatch] key (listType=map), so a node
	// clearing it to False could otherwise mask a different node's
	// still-standing mismatch until that one's next transition.
	// Re-applying True keeps "some node mismatches right now" honest;
	// the event below stays transition-/restart-triggered.
	if p.reportHostIDMismatch != nil {
		if err := p.reportHostIDMismatch(ctx, message); err != nil {
			logger.Error(err, "could not set the HostIDMismatch condition; will retry")
			return false
		}
	}
	lockdMetrics.recordHostIDMismatch(true)
	if p.mismatchReported && !restarted && restartErr == nil {
		// Steady-state mismatch: the condition and the log carry it;
		// no event flood per pass.
		logger.Info(message)
		return false
	}
	p.eventf(EventReasonHostIDMismatch, "%s", message)
	p.mismatchReported = true
	logger.Info(message)
	return false
}

// clearHostIDMismatch flips the HostIDMismatch condition to False.
// False rather than removal: the cluster controller's
// server-side-apply re-applies every condition it OBSERVES (its
// computed status starts from the current conditions), so a
// node-owned entry can only be neutralised, not deleted, once the
// cluster manager co-owns it.
func (p *HostProvisioner) clearHostIDMismatch(ctx context.Context) error {
	if p.reportHostIDMismatch == nil {
		p.mismatchReported = false
		return nil
	}
	if err := p.reportHostIDMismatch(ctx, ""); err != nil {
		return err
	}
	p.mismatchReported = false
	return nil
}

// sortedLockspaces / sortedKeys order maps for deterministic messages.
func sortedLockspaces(m map[string]int) []string { return sortedKeys(m) }

func sortedKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// applyHostIDMismatchCondition server-side-applies the node's verdict
// onto every KubuSanStorage CR's status.conditions under a
// per-node field owner (a shared CR carries one host-id story per
// node; the CRD's listType=map merges by condition type and the other
// owners' entries are untouched - pinned against a real API server in
// the SSA tests).  message "" clears the verdict to False.
//
// Issue #484: the verdict's condition lives on the CR, so its story
// must be told there too - one Warning event when the CR's
// HostIDMismatch condition turns True, one Normal event when it
// recovers to False.  The transition is judged per CR against the
// condition that CR currently shows (every node shares the one
// conditions[type=HostIDMismatch] key, and mismatching nodes
// re-apply True on every pass, so a steady mismatch never re-warns
// and only the visible True->False edge reads as recovered).
func applyHostIDMismatchCondition(ctx context.Context, c client.Client, rec record.EventRecorder, message string) error {
	var list v1alpha1.KubuSanStorageList
	if err := c.List(ctx, &list, client.InNamespace(config.Namespace)); err != nil {
		return fmt.Errorf("could not list KubuSanStorage resources: %w", err)
	}
	var errs []error
	for i := range list.Items {
		cr := &list.Items[i]
		wasMismatch := meta.IsStatusConditionTrue(cr.Status.Conditions, v1alpha1.StorageConditionHostIDMismatch)
		apply := &v1alpha1.KubuSanStorage{}
		apply.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("KubuSanStorage"))
		apply.Name = cr.Name
		apply.Namespace = cr.Namespace
		status := metav1.ConditionTrue
		reason := "SanlockDaemonStaleHostID"
		// Issue #484 gap 3: the pain verdict names the mismatch gauge
		// it itself pins (the row exists exactly while this condition
		// stands) and the KubuSanHostIDMismatch runbook, so `describe`
		// resolves the whole chain on the CR - and the Warning event
		// below carries the same annotated message.
		eventMessage := conditions.Message("KubuSanStorage", v1alpha1.StorageConditionHostIDMismatch,
			reason, map[string]string{thinPoolLabelNode: config.LocalNodeName}, message)
		if message == "" {
			status = metav1.ConditionFalse
			reason = "DaemonHostIDAgrees"
			eventMessage = fmt.Sprintf("the sanlock daemon on node %s uses the reserved host_id", config.LocalNodeName)
		}
		apply.Status.Conditions = []metav1.Condition{{
			Type:               v1alpha1.StorageConditionHostIDMismatch,
			Status:             status,
			Reason:             reason,
			Message:            eventMessage,
			LastTransitionTime: metav1.Now(),
		}}
		if err := c.Status().Patch(ctx, apply, client.Apply,
			client.FieldOwner(hostProvisionerFieldOwnerPrefix+config.LocalNodeName),
			client.ForceOwnership); err != nil {
			if !k8serror.IsNotFound(err) {
				errs = append(errs, err)
			}
			continue
		}
		if rec == nil {
			continue
		}
		if status == metav1.ConditionTrue && !wasMismatch {
			rec.Eventf(cr, corev1.EventTypeWarning, EventReasonHostIDMismatch, "%s", eventMessage)
		} else if status == metav1.ConditionFalse && wasMismatch {
			rec.Eventf(cr, corev1.EventTypeNormal, EventReasonHostIDMismatchResolved, "%s", eventMessage)
		}
	}
	return errors.Join(errs...)
}

// eventf emits on this pod (the node's "my storage host is not ready"
// trail lands where an operator inspects the node's driver pods).
func (p *HostProvisioner) eventf(reason, messageFmt string, args ...interface{}) {
	if p.Recorder == nil {
		return
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      config.PodName,
		Namespace: config.Namespace,
	}}
	p.Recorder.Eventf(pod, corev1.EventTypeWarning, reason, messageFmt, args...)
}
