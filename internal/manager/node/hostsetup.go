// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/internal/common/commands"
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

	// step state
	modulesDone  bool
	hostIDDone   bool
	hostID       int
	lvmLocalDone bool
	socketSeen   bool
	socketPasses int
	socketGaveUp bool
	done         bool

	ready chan struct{}
}

const (
	// hostProvisionInterval: retries for host-local work; cheap enough
	// to keep hammering a broken node (like the lockspace starter).
	hostProvisionInterval = 30 * time.Second

	// Event reasons of the provisioning steps.
	EventReasonKernelModuleFailed = "KernelModuleLoadFailed"
	EventReasonHostIDFailed       = "HostIDReservationFailed"
	EventReasonLvmLocalConfFailed = "LvmLocalConfWriteFailed"
	// EventReasonLockdNotReady keeps its historical name (dashboards
	// and runbooks grep for it); "Sidecar" in the reason predates the
	// dedicated kubusan-lockd DaemonSet of finding N2.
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
	return &HostProvisioner{
		Client:        c,
		Recorder:      rec,
		moduleLoaded:  commands.KernelModuleLoaded,
		loadModule:    commands.LoadKernelModule,
		assignHostID:  func(ctx context.Context, node string) (int, error) { return reserveHostID(ctx, c, node) },
		readLvmLocal:  commands.ReadLvmLocalConf,
		writeLvmLocal: commands.WriteLvmLocalConf,
		pathExists:    commands.PathExistsOnHost,
		ready:         make(chan struct{}),
	}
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

// HostID returns the reserved id once known (0 before).  Used in logs
// and by the lockspace starter's messages.
func (p *HostProvisioner) HostID() int {
	if p == nil {
		return 0
	}
	return p.hostID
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
		if !p.done && p.pass(ctx, logger) {
			logger.Info("host provisioning complete",
				"hostID", p.hostID, "lvmlockdSocketSeen", p.socketSeen)
			close(p.ready)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
}

// pass runs one provisioning sweep and reports whether the provisioner
// is done (all steps complete, or the bounded lockd wait expired).
func (p *HostProvisioner) pass(ctx context.Context, logger logr.Logger) bool {
	if p.passModules(logger) &&
		p.passHostID(ctx, logger) &&
		p.passLvmLocalConf(logger) &&
		p.passLockdSocket(logger) {
		p.done = true
		return true
	}
	return false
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

// passHostID reserves/reads this node's sanlock host_id.
func (p *HostProvisioner) passHostID(ctx context.Context, logger logr.Logger) bool {
	if p.hostIDDone {
		return true
	}
	id, err := p.assignHostID(ctx, config.LocalNodeName)
	if err != nil {
		p.eventf(EventReasonHostIDFailed,
			"could not reserve the sanlock host_id for node %s: %s", config.LocalNodeName, err)
		logger.Error(err, "host_id reservation failed; will retry")
		return false
	}
	if p.hostID == 0 {
		logger.Info("reserved sanlock host_id for this node", "hostID", id)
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
