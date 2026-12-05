// SPDX-License-Identifier: Apache-2.0

// Package lockd supervises the containerized lock-manager stack: the
// sanlock daemon and lvmlockd, run as the dedicated kubusan-lockd
// DaemonSet so a KubuSAN node needs NO host packages (docs/1's
// "dnf install lvmlockd sanlock" / RHCOS coreos-layering step).
//
// Why one container for both daemons: their lifecycles are one unit.
// lvmlockd registers lockspaces through sanlock's daemon socket; a lone
// restart of either would strand the other's view (leases without a
// leader, or a leader talking to a dead lease owner).  Starting them
// inside one process supervision keeps the start-order guarantee
// (sanlock socket up before lvmlockd touches it) and makes a failure of
// either one restart BOTH - after which the lease keeper (leases.go)
// re-takes the leases of everything still active on this node and the
// node controller's LockspaceStarter re-establishes the lockspaces.
//
// Why a DEDICATED DaemonSet instead of a sidecar of the node pod:
// a sidecar dies with every operator upgrade, rollout
// restart, OOM and eviction of the node pod, and each such death
// releases this node's LV leases while the activated volumes keep
// running - an unguarded window until something takes the leases back.
// The lockd DaemonSet updates OnDelete (planned restarts only, driven
// by the operand reconciler) and the keeper closes the residual window:
// after any (re-)start the supervisor re-acquires the lock of every
// still-active LV ("lvchange --activate ey", activation is a no-op for
// an active one and the lock comes back) so the
// volumes that survived the restart are guarded again within seconds.
//
// A host that already runs its own lvmlockd (docs/1 style, layered or
// MCO-managed) is honoured, not fought: if a live daemon already
// answers on /run/lvm/lvmlockd.socket and is NOT one of KubuSAN's own,
// this supervisor stands by - but no longer blindly: it validates that
// the daemon actually answers the lvmlockctl dump before trusting it
// (a socket that only accepts connections proves nothing), and it
// takes over - deterministically, by terminating the daemons it
// recognises as its own spawn signature - when the socket is held by a
// KubuSAN-managed daemon from another container (the sidecar form this
// layout migrates away from; foreign.go).  The pod runs hostNetwork so
// its network namespace IS the host's: AF_UNIX filesystem sockets reach
// across namespaces anyway, but lvmlockctl's dump answer travels over
// an ABSTRACT socket, and only in the daemon's own namespace are the
// standby validation, the docs' lvmlockctl diagnostics and a
// host-provided daemon's dump view unambiguous (the structural probe
// blindness this closes; see deploy/kubernetes/manager/lockd.yaml).
//
// Watchdog honesty: sanlock's strongest failure mode protection -
// firing the hardware watchdog when lease renewal stalls - needs
// /dev/watchdog via wdmd and a real fencing story.  docs/1 itself runs
// with use_watchdog = 0 ("TODO enable watchdog and consider host reset
// scenarios"); the containerized stack keeps exactly that documented
// posture: sanlock runs with -w 0 (command-line for use_watchdog=0).
// The consequence is unchanged and documented there: a partitioned node
// is not hard-fenced; lvm/sanlock lease timeouts are the safety net.
package lockd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
)

const (
	// LvmlockdSocket is the lock-manager control socket every lvm client
	// (the host's, reached via nsenter, and the container's own
	// lvmlockctl) connects to.  The container path is identical to the
	// host path: the mount is /run/lvm.
	LvmlockdSocket = "/run/lvm/lvmlockd.socket"

	// SanlockSocket is the daemon socket lvmlockd uses; it lives under
	// /run/sanlock so a host sanlock daemon (rare, but respected) is
	// found - or replaced, see takeover - at the canonical path.
	SanlockSocket = "/run/sanlock/sanlock.sock"

	// LvmlockdPidFile is the pid file the lvm client builds compile in
	// as LVMLOCKD_PIDFILE (Fedora verified) - the client treats the
	// daemon as dead when that exact file is absent, regardless of the
	// socket.  The lockd pod therefore mounts the whole host /run, and
	// foreign.go reads the same file to classify a live daemon.
	LvmlockdPidFile = "/run/lvmlockd.pid"

	// spawnLockdBinary is argv[0] of the lock manager this supervisor
	// spawns (and the comm name it inspects for).
	spawnLockdBinary = "lvmlockd"

	// spawnLockdctlBinary is the lock-manager query client the image
	// ships; used to validate a foreign daemon before standing by.
	spawnLockdctlBinary = "lvmlockctl"

	// spawnSanlockBinary is argv[0] of the lease daemon this supervisor
	// spawns (and the comm name it inspects for).
	spawnSanlockBinary = "sanlock"

	// socketDialTimeout bounds a probe; a unix socket connect is a
	// local syscall, so anything slower is already pathological.
	socketDialTimeout = 2 * time.Second

	// sanlockSocketTimeout bounds the wait for sanlock to bind its
	// socket after we started it.  sanlock creates it in milliseconds;
	// a minute covers a hostile I/O path to /run.
	sanlockSocketTimeout = 60 * time.Second

	// standbyPollInterval: how often the standby supervisor checks that
	// the foreign lvmlockd it deferred to is still alive.
	standbyPollInterval = 10 * time.Second

	// takeoverTermGrace bounds the wait for a terminated foreign
	// KubuSAN daemon pair to release the socket before SIGKILL; lvmlockd
	// exits on TERM within milliseconds under normal conditions.
	takeoverTermGrace = 10 * time.Second

	// lockdDumpTimeout bounds the lvmlockctl --info validation of a
	// foreign daemon.  A live local daemon answers in milliseconds;
	// lvm2's own client would hang for 30 s on a stuck one, which is
	// exactly the state this check exists to detect.
	lockdDumpTimeout = 10 * time.Second
)

// signalProcess is the single signal entry point (seam for foreign.go's
// liveness probe; production is kill(2)).
var signalProcess = syscall.Kill

// process is the slice of a spawned daemon the supervisor needs (a seam
// for unit tests).  *cmdProcess below adapts *exec.Cmd.
type process interface {
	Wait() error
	Signal(sig syscall.Signal) error
	Kill() error
}

// cmdProcess adapts a started *exec.Cmd to process (exec.Cmd.Signal
// does not exist; the child's os.Process carries it).
type cmdProcess struct{ *exec.Cmd }

func (c *cmdProcess) Signal(sig syscall.Signal) error {
	if c.Process == nil {
		return os.ErrProcessDone
	}
	return c.Process.Signal(sig)
}

// exec.Cmd has no Kill either; the child's os.Process does.
func (c *cmdProcess) Kill() error {
	if c.Process == nil {
		return os.ErrProcessDone
	}
	return c.Process.Kill()
}

// Supervisor wires sanlock and lvmlockd for one container lifetime.
// Zero-value fields select production behavior.
type Supervisor struct {
	// LvmlockdSocketPath/SanlockSocketPath default to the canonical
	// paths.
	LvmlockdSocketPath string
	SanlockSocketPath  string

	// SanlockName is reported in sanlock leases (host identification in
	// `sanlock client status`); callers pass the Kubernetes node name.
	SanlockName string

	// standbyInterval overrides the foreign-lockd watch period (test
	// seam).
	standbyInterval time.Duration

	// PidFile is where a live lvmlockd records its pid (default
	// LvmlockdPidFile); the classification of a foreign daemon starts
	// here.
	PidFile string

	// Leases, when set, runs the lease re-acquisition walk (leases.go)
	// in the background after this supervisor owns the daemons.
	// RunDefault wires the production keeper; unit tests inject their
	// own or leave it nil.
	Leases *leaseKeeper

	// Seams.
	probe func(path string) bool
	spawn func(argv0 string, args ...string) (process, error)
	sleep func(d time.Duration)
	// inspect classifies the daemon answering on the lock socket
	// (production: inspectProduction).
	inspect func() foreignDaemon
	// daemonAnswers validates a foreign host daemon before standing by
	// (production: lvmlockctl --info dump).
	daemonAnswers func() bool
	// signalPid delivers takeover signals (production: kill(2)).
	signalPid func(pid int, sig syscall.Signal) error
}

func (s *Supervisor) lockdPath() string {
	if s.LvmlockdSocketPath != "" {
		return s.LvmlockdSocketPath
	}
	return LvmlockdSocket
}

func (s *Supervisor) sanlockPath() string {
	if s.SanlockSocketPath != "" {
		return s.SanlockSocketPath
	}
	return SanlockSocket
}

func (s *Supervisor) pidFilePath() string {
	if s.PidFile != "" {
		return s.PidFile
	}
	return LvmlockdPidFile
}

// Run supervises sanlock and lvmlockd until the context is cancelled
// (graceful shutdown via SIGTERM to both) or either daemon exits (the
// error causes the container to restart, bringing up a consistent
// pair).  A foreign lvmlockd on the host socket splits two ways:
// a HOST-managed daemon that passes the dump validation
// puts the supervisor in standby (it exits when that daemon dies, so
// the restart takes over); a daemon carrying KubuSAN's own spawn
// signature - a leftover from the sidecar form or a previous lockd
// pod - is taken over deterministically so the new pod never stands
// by behind a daemon its own operator is about to delete.
func (s *Supervisor) Run(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("lvmlockd")
	if s.probe == nil {
		s.probe = socketAlive
	}
	if s.spawn == nil {
		s.spawn = spawn
	}
	if s.sleep == nil {
		s.sleep = func(d time.Duration) { time.Sleep(d) }
	}

	if s.probe(s.lockdPath()) {
		if s.inspect == nil {
			s.inspect = func() foreignDaemon { return inspectProduction(s.pidFilePath()) }
		}
		foreign := s.inspect()
		if foreign.kubusanOwned {
			if err := s.takeoverForeign(ctx, foreign, logger); err != nil {
				return err
			}
			// fall through: start our own consistent pair
		} else {
			if s.daemonAnswers == nil {
				s.daemonAnswers = externalLockdAnswers
			}
			if !s.daemonAnswers() {
				// Connections are accepted but the daemon does not
				// answer its dump: refusing to stand by (the socket
				// would stay claimed either way) - exit, restart, and
				// re-evaluate; a genuinely stuck host daemon is a loud
				// crash loop, not a silent standby.
				return fmt.Errorf("the external lvmlockd on %s accepts connections but does not answer lvmlockctl --info; refusing to stand by on a daemon that cannot be verified (retrying on restart)", s.lockdPath())
			}
			logger.Info("another lvmlockd already answers on the host socket; standing by",
				"socket", s.lockdPath(),
				"note", "host-managed lvmlockd (docs/1 style): KubuSAN will take over when it stops")
			return s.runStandby(ctx)
		}
	}

	// sanlock first: reuse a live host sanlock, else own one.
	var sanlock process
	if s.probe(s.sanlockPath()) {
		logger.Info("a sanlock daemon already answers; using it", "socket", s.sanlockPath())
	} else {
		if err := os.MkdirAll(filepath.Dir(s.sanlockPath()), 0o750); err != nil {
			return fmt.Errorf("could not create the sanlock socket directory: %w", err)
		}
		args := []string{"daemon", "-D", "-w", "0"}
		if name := sanitizeSanlockName(s.SanlockName); name != "" {
			args = append(args, "-e", name)
		}
		var err error
		sanlock, err = s.spawn(spawnSanlockBinary, args...)
		if err != nil {
			return fmt.Errorf("could not start sanlock: %w", err)
		}
		if err := s.waitSocket(ctx, s.sanlockPath()); err != nil {
			return fmt.Errorf("sanlock did not bind %s: %w", s.sanlockPath(), err)
		}
		logger.Info("sanlock daemon up", "args", args)
	}

	if err := os.MkdirAll(filepath.Dir(s.lockdPath()), 0o750); err != nil {
		return fmt.Errorf("could not create the lvmlockd socket directory: %w", err)
	}
	// Pid file at /run/lvmlockd.pid: that is the path the lvm client
	// builds compile in as LVMLOCKD_PIDFILE (Fedora verified) - the
	// client treats the daemon as dead when that exact file is absent,
	// regardless of the socket.  The lockd pod therefore mounts the
	// whole host /run (see deploy/kubernetes/manager/lockd.yaml).  The
	// exact argv doubles as the KubuSAN-daemon signature foreign.go
	// classifies by - change one, change the other.
	lvmlockd, err := s.spawn("lvmlockd", "--foreground", "--pid-file", LvmlockdPidFile)
	if err != nil {
		return fmt.Errorf("could not start lvmlockd: %w", err)
	}
	logger.Info("lvmlockd started", "socket", s.lockdPath())

	// This container now OWNS the lock stack - and whatever survived of
	// its lease set is gone.  Re-take the locks of the still-active LVs
	// in the background (leases.go); the pair supervision below stays
	// the sole lifecycle owner.
	if s.Leases != nil {
		go s.Leases.run(ctx, logger)
	}

	return s.runPair(ctx, sanlock, lvmlockd, logger)
}

// takeoverForeign terminates a KubuSAN-managed daemon pair that answers
// on the host socket from ANOTHER container: the sidecar form of
// releases before this one (whose node pod the operator is about to
// update away from), or an orphan of a previous lockd pod.  Standing by
// behind it instead would hand the migration a daemon doomed with its
// pod - and every lease release in this process is bounded and
// re-acquired by the keeper below, so the handoff window is seconds.
// The old supervisor notices its daemons die and exits with them; it
// never fights the new owner (its probe finds OUR live daemon and it
// stands by from then on).
func (s *Supervisor) takeoverForeign(ctx context.Context, foreign foreignDaemon, logger logr.Logger) error {
	if s.signalPid == nil {
		s.signalPid = signalProcess
	}
	pids := append([]int{foreign.pid}, foreign.sanlockPids...)
	logger.Info("the live lvmlockd on the host socket is a KubuSAN-managed daemon from another container; taking it over",
		"pid", foreign.pid, "sanlockPids", foreign.sanlockPids)
	for _, pid := range pids {
		if err := s.signalPid(pid, syscall.SIGTERM); err != nil {
			logger.Error(err, "could not TERM the foreign daemon; trying KILL", "pid", pid)
		}
	}

	// Bounded wait for the socket to go quiet, as iterations over the
	// sleep seam (so tests with an immediate sleep converge at once
	// instead of burning real time).
	for i := 0; s.probe(s.lockdPath()) && i < int(takeoverTermGrace/(50*time.Millisecond)); i++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.sleep(50 * time.Millisecond)
	}
	if s.probe(s.lockdPath()) {
		for _, pid := range pids {
			if err := s.signalPid(pid, syscall.SIGKILL); err != nil {
				logger.Error(err, "could not KILL the foreign daemon", "pid", pid)
			}
		}
		// One bounded wait after the KILL; a socket that STILL answers
		// means we do not understand this host - refuse to double-start
		// and let the restart re-evaluate.
		for i := 0; i < 50 && s.probe(s.lockdPath()); i++ {
			s.sleep(100 * time.Millisecond)
		}
		if s.probe(s.lockdPath()) {
			return fmt.Errorf("the KubuSAN lvmlockd on %s (pid %d) survived SIGKILL; refusing to double-start", s.lockdPath(), foreign.pid)
		}
	}

	// The sanlock of the pair must go quiet too: sanlock's SIGTERM path
	// (deregistering watchdogs) is slower than lvmlockd's shutdown, and
	// Run() below reuses any sanlock that still answers its socket.
	// Without this wait the reuse probe races the dying daemon, the
	// supervisor skips spawning its own sanlock, and the fresh lvmlockd
	// ends up unable to start lockspaces (lab3 measured this on a real
	// migration).
	if len(foreign.sanlockPids) > 0 {
		for i := 0; s.probe(s.sanlockPath()) && i < int(takeoverTermGrace/(50*time.Millisecond)); i++ {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.sleep(50 * time.Millisecond)
		}
		if s.probe(s.sanlockPath()) {
			for _, pid := range foreign.sanlockPids {
				if err := s.signalPid(pid, syscall.SIGKILL); err != nil {
					logger.Error(err, "could not KILL the foreign sanlock; it may hold the socket", "pid", pid)
				}
			}
			for i := 0; i < 50 && s.probe(s.sanlockPath()); i++ {
				s.sleep(100 * time.Millisecond)
			}
			if s.probe(s.sanlockPath()) {
				return fmt.Errorf("the KubuSAN sanlock on %s survived SIGKILL; refusing to double-start", s.sanlockPath())
			}
		}
	}
	logger.Info("took over the lock socket from the previous KubuSAN daemon")
	return nil
}

// externalLockdAnswers validates that the foreign daemon on the host
// socket is a functioning lvmlockd and not a wedged one: lvmlockctl
// --info is a pure daemon query, so exit 0 means the request/response
// loop works end to end.  This only makes sense in the daemon's own
// network namespace (the dump answer travels over an abstract socket) -
// which the lockd pod is in, and which is exactly
// why the preflight needed its nsenter --net detour for the same query.
func externalLockdAnswers() bool {
	ctx, cancel := context.WithTimeout(context.Background(), lockdDumpTimeout)
	defer cancel()
	_, err := commands.RunInContainerContext(ctx, spawnLockdctlBinary, "--info")
	return err == nil
}

// RunPair supervises the (optional sanlock, required lvmlockd) pair:
// graceful TERM on ctx cancellation (with a short grace for the
// daemons' socket cleanup) and a hard error - causing a container
// restart of the whole consistent pair - if either daemon exits on its
// own.
func (s *Supervisor) runPair(ctx context.Context, sanlock, lvmlockd process, logger logr.Logger) error {
	sanlockDone := make(chan error, 1)
	if sanlock != nil {
		go func() { sanlockDone <- sanlock.Wait() }()
	}
	// Without an owned sanlock there is nothing to wait for: keep the
	// channel nil so the select never fires on it.
	var sanlockExited <-chan error
	if sanlock != nil {
		sanlockExited = sanlockDone
	}
	lvmlockdDone := make(chan error, 1)
	go func() { lvmlockdDone <- lvmlockd.Wait() }()

	term := func(p process) {
		if p == nil {
			return
		}
		if err := p.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
			_ = p.Kill() //nolint:errcheck // best effort after a failed TERM
		}
	}

	select {
	case <-ctx.Done():
		logger.Info("shutting the lock-manager stack down", "reason", "manager shutdown")
		term(lvmlockd)
		term(sanlock)
		// Brief grace for the daemons' own cleanup (socket unlink, lease
		// release handshakes); whatever remains is reaped with the
		// container.
		grace := time.After(5 * time.Second)
		for i := 0; i < 2; i++ {
			select {
			// deliberate: daemon exit errors here are tolerated, the
			// container tears the whole stack down (see comment above)
			case <-sanlockExited: //nolint:errcheck // tolerated on shutdown
			case <-lvmlockdDone: //nolint:errcheck // tolerated on shutdown
			case <-grace:
				return nil
			}
		}
		return nil

	case err := <-lvmlockdDone:
		// The lease owner must not outlive its leader either: exit so
		// the container restart brings both back consistently (the
		// LockspaceStarter's re-verification re-establishes lockspaces).
		term(sanlock)
		return fmt.Errorf("lvmlockd exited: %w", err)

	case err := <-sanlockExited:
		// Only reached when sanlock was owned by this container (the
		// channel is nil otherwise).
		term(lvmlockd)
		return fmt.Errorf("sanlock exited: %w", err)
	}
}

// runStandby watches the foreign lvmlockd; a restart of THIS container
// (exit → kubelet) is the takeover mechanism.
func (s *Supervisor) runStandby(ctx context.Context) error {
	interval := s.standbyInterval
	if interval <= 0 {
		interval = standbyPollInterval
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
			if !s.probe(s.lockdPath()) {
				return fmt.Errorf("the external lvmlockd on %s went away; restarting to take over", s.lockdPath())
			}
		}
	}
}

// waitSocket polls for path to accept connections, giving up when ctx
// is done or the timeout expires.  If the spawned helper died, its
// socket never appears, so the timeout is the backstop; the pair
// supervisor's Wait() gives the precise error once lvmlockd runs.
func (s *Supervisor) waitSocket(ctx context.Context, path string) error {
	deadline := time.Now().Add(sanlockSocketTimeout)
	for {
		if s.probe(path) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if time.Now().After(deadline) {
			return errors.New("timed out waiting for the socket")
		}
		s.sleep(50 * time.Millisecond)
	}
}

// socketAlive reports whether a unix socket at path accepts a
// connection: a live daemon answers; a stale socket file refuses the
// connect (ECONNREFUSED) and lvm/sanlock treat it as theirs to replace.
func socketAlive(path string) bool {
	conn, err := net.DialTimeout("unix", path, socketDialTimeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// spawn starts argv0 with args, wiring stdout/stderr into the
// container's log (lvmlockd -f and sanlock -D log to stderr).
func spawn(argv0 string, args ...string) (process, error) {
	path, err := exec.LookPath(argv0)
	if err != nil {
		return nil, err
	}
	cmd := exec.Cmd{
		Path:   path,
		Args:   append([]string{argv0}, args...),
		Stdout: os.Stderr, // daemons log to stderr; keep stdout out of report paths
		Stderr: os.Stderr,
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &cmdProcess{Cmd: &cmd}, nil
}

// sanitizeSanlockName trims the node name to sanlock's 48-character
// lease-name limit.
func sanitizeSanlockName(name string) string {
	const nameLimit = 48
	if len(name) > nameLimit {
		return name[:nameLimit]
	}
	return name
}

// RunDefault is the binary entrypoint for the `lvmlockd` flavor: it
// installs signal handling and runs the production supervisor - with
// the lease re-acquisition walk (leases.go) wired.
func RunDefault(ctx context.Context) error {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	s := &Supervisor{
		SanlockName: config.LocalNodeName,
		Leases:      newLeaseKeeper(),
	}
	return s.Run(ctx)
}
