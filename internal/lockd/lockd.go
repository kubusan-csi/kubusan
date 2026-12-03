// SPDX-License-Identifier: Apache-2.0

// Package lockd supervises the containerized lock-manager stack: the
// sanlock daemon and lvmlockd, run as one sidecar container of the node
// pods so a KubuSAN node needs NO host packages (docs/1's
// "dnf install lvmlockd sanlock" / RHCOS coreos-layering step).
//
// Why one container for both daemons: their lifecycles are one unit.
// lvmlockd registers lockspaces through sanlock's daemon socket; a lone
// restart of either would strand the other's view (leases without a
// leader, or a leader talking to a dead lease owner).  Starting them
// inside one process supervision keeps the start-order guarantee
// (sanlock socket up before lvmlockd touches it) and makes a failure of
// either one restart BOTH - after which the node controller's
// LockspaceStarter re-establishes every lockspace (its re-verification
// pass notices the regression).
//
// Why sidecar instead of "the node agent spawns them on the host": the
// driver deliberately never installs anything into the host (no
// packages, no systemd units - that is MCO territory on OpenShift).  A
// containerized stack is upgrade-safe by construction; it publishes its
// control sockets through the host's /run/lvm and /run/sanlock (hostPath
// mounts), which is exactly where the host's own lvm binaries - reached
// via nsenter, as every driver LVM command is - look for them.
// RHCOS ships lvm2 itself, so a host without the lvm2-lockd/sanlock
// rpms gains full shared-VG capability purely from this container.
//
// A host that already runs its own lvmlockd (docs/1 style, layered or
// MCO-managed) is honoured, not fought: if a live daemon already
// answers on /run/lvm/lvmlockd.socket, this supervisor stands by
// instead of failing to bind, and exits (→ restart → takeover) only if
// that foreign daemon goes away.
//
// Caveat measured while fixing finding N14: AF_UNIX connections are
// scoped to the network namespace that created the listening socket,
// and this container (no hostNetwork) lives in the pod netns.  The
// standby detection above is therefore blind to a live host-netns
// daemon — the connect is refused, the supervisor sees "no daemon"
// and attempts the takeover instead of standing by.  The same
// blindness is why the node DaemonSet carries no liveness/startup
// probe against lvmlockctl (see deploy/kubernetes/manager/node.yaml):
// from this netns a healthy foreign daemon is indistinguishable from
// a dead one.  A namespace-aware standby check (or a hostNetwork
// lockd DaemonSet) is wave-H work.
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
)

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

	// Seams.
	probe func(path string) bool
	spawn func(argv0 string, args ...string) (process, error)
	sleep func(d time.Duration)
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

// Run supervises sanlock and lvmlockd until the context is cancelled
// (graceful shutdown via SIGTERM to both) or either daemon exits (the
// error causes the container to restart, bringing up a consistent
// pair).  A foreign live lvmlockd on the host socket puts the
// supervisor in standby; it exits when that daemon dies, so the restart
// takes over.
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
		logger.Info("another lvmlockd already answers on the host socket; standing by",
			"socket", s.lockdPath(),
			"note", "host-managed lvmlockd (docs/1 style): KubuSAN will take over when it stops")
		return s.runStandby(ctx)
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
		sanlock, err = s.spawn("sanlock", args...)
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
	// regardless of the socket.  The sidecar therefore mounts the whole
	// host /run (see deploy/kubernetes/manager/node.yaml).
	lvmlockd, err := s.spawn("lvmlockd", "--foreground", "--pid-file", "/run/lvmlockd.pid")
	if err != nil {
		return fmt.Errorf("could not start lvmlockd: %w", err)
	}
	logger.Info("lvmlockd started", "socket", s.lockdPath())

	return s.runPair(ctx, sanlock, lvmlockd, logger)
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
			case <-sanlockExited:
			case <-lvmlockdDone:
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
// installs signal handling and runs the production supervisor.
func RunDefault(ctx context.Context) error {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	s := &Supervisor{SanlockName: config.LocalNodeName}
	return s.Run(ctx)
}
