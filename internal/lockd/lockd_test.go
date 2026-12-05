// SPDX-License-Identifier: Apache-2.0

package lockd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The supervisor is tested against real unix sockets in a temp dir (the
// probe must prove that it distinguishes live listeners from stale
// socket files) and fake processes for the daemons.

type fakeProcess struct {
	mu       sync.Mutex
	sigs     []syscall.Signal
	killed   bool
	exitErr  error
	exitChan chan struct{} // if non-nil, Wait blocks until closed
}

// spawnLockd is the spawn name the supervisor uses for the lock manager.
const spawnLockd = "lvmlockd"

func (p *fakeProcess) Wait() error {
	if p.exitChan != nil {
		<-p.exitChan
	}
	return p.exitErr
}

func (p *fakeProcess) Signal(sig syscall.Signal) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sigs = append(p.sigs, sig)
	return nil
}

func (p *fakeProcess) Kill() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.killed = true
	return nil
}

func (p *fakeProcess) signals() []syscall.Signal {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]syscall.Signal{}, p.sigs...)
}

type spawnCall struct {
	argv0 string
	args  []string
}

type fixture struct {
	t           *testing.T
	lockdPath   string
	sanlockPath string
	spawns      []spawnCall
	sanlock     *fakeProcess
	lvmlockd    *fakeProcess
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	// Keep unix socket paths well under the 108-byte sun_len limit -
	// and unique per test, so a listener left behind by an interrupted
	// run (SIGKILL skips the cleanup) cannot collide with the next one.
	short := filepath.Join("/tmp", "klt-"+t.Name())
	if len(short) > 60 {
		short = short[:60]
	}
	_ = os.RemoveAll(short)
	_ = os.MkdirAll(short, 0o750)
	t.Cleanup(func() { _ = os.RemoveAll(short) })
	f := &fixture{
		t:           t,
		lockdPath:   filepath.Join(short, "lvmlockd.socket"),
		sanlockPath: filepath.Join(short, "sanlock.sock"),
	}
	return f
}

func (f *fixture) supervisor() *Supervisor {
	s := &Supervisor{
		LvmlockdSocketPath: f.lockdPath,
		SanlockSocketPath:  f.sanlockPath,
		SanlockName:        "node-a",
		probe:              socketAlive,
		sleep:              func(time.Duration) {},
		standbyInterval:    20 * time.Millisecond,
		// The tests classify foreign daemons explicitly (takeover
		// tests overwrite this); the dump validation of a host
		// daemon answers "healthy" unless a test says otherwise.
		inspect:       func() foreignDaemon { return foreignDaemon{} },
		daemonAnswers: func() bool { return true },
	}
	s.spawn = func(argv0 string, args ...string) (process, error) {
		f.spawns = append(f.spawns, spawnCall{argv0: argv0, args: append([]string{}, args...)})
		switch argv0 {
		case spawnSanlockBinary:
			p := &fakeProcess{exitChan: make(chan struct{})}
			f.sanlock = p
			// Emulate the daemon binding its socket shortly after.
			go func() {
				time.Sleep(10 * time.Millisecond)
				l, err := net.Listen("unix", f.sanlockPath)
				if err == nil {
					go func() {
						<-p.exitChan
						_ = l.Close()
					}()
				}
			}()
			return p, nil
		case spawnLockd:
			p := &fakeProcess{exitChan: make(chan struct{})}
			f.lvmlockd = p
			return p, nil
		}
		f.t.Fatalf("unexpected spawn %q", argv0)
		return nil, fmt.Errorf("unexpected spawn %q", argv0)
	}
	return s
}

func (f *fixture) listen(path string) net.Listener {
	l, err := net.Listen("unix", path)
	if err != nil {
		f.t.Fatalf("listen %s: %v", path, err)
	}
	f.t.Cleanup(func() { _ = l.Close() })
	return l
}

// A live foreign lvmlockd on the host socket: stand by, spawn nothing,
// exit cleanly on shutdown (host-managed docs/1 installs are honoured).
func TestStandbyWhenForeignLockdAlive(t *testing.T) {
	f := newFixture(t)
	f.listen(f.lockdPath)

	s := f.supervisor()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	time.Sleep(100 * time.Millisecond)
	if len(f.spawns) != 0 {
		t.Fatalf("must not spawn beside a live lvmlockd, spawns: %v", f.spawns)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("standby shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("standby did not return on ctx cancel")
	}
}

// The foreign daemon going away is the takeover signal: Run exits with
// an error so the container restart binds our own lvmlockd.
func TestStandbyTakeoverWhenForeignLockdDies(t *testing.T) {
	f := newFixture(t)
	l := f.listen(f.lockdPath)

	s := f.supervisor()
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = l.Close()
	}()

	err := s.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "take over") {
		t.Fatalf("expected takeover error, got %v", err)
	}
}

// Bare host: sanlock first (its socket up), then lvmlockd; the exact
// documented argument shapes; graceful shutdown TERMS both.
func TestSpawnsSanlockBeforeLvmlockd(t *testing.T) {
	f := newFixture(t)
	s := f.supervisor()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(f.spawns) >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(f.spawns) != 2 {
		t.Fatalf("expected sanlock then lvmlockd spawns, got %v", f.spawns)
	}
	if f.spawns[0].argv0 != spawnSanlockBinary || f.spawns[1].argv0 != spawnLockd {
		t.Fatalf("wrong order: %v", f.spawns)
	}
	sanArgs := strings.Join(f.spawns[0].args, " ")
	if !strings.Contains(sanArgs, "daemon -D -w 0") || !strings.Contains(sanArgs, "-e node-a") {
		t.Fatalf("sanlock args must be daemon/foreground/watchdog-off/lease name: %q", sanArgs)
	}
	lockdArgs := strings.Join(f.spawns[1].args, " ")
	if !strings.Contains(lockdArgs, "--foreground") {
		t.Fatalf("lvmlockd must stay in the foreground: %q", lockdArgs)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("graceful shutdown: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("Run did not return on ctx cancel")
	}
	if got := f.sanlock.signals(); len(got) == 0 || got[0] != syscall.SIGTERM {
		t.Fatalf("sanlock must get SIGTERM, got %v", got)
	}
	if got := f.lvmlockd.signals(); len(got) == 0 || got[0] != syscall.SIGTERM {
		t.Fatalf("lvmlockd must get SIGTERM, got %v", got)
	}
}

// A host sanlock daemon that is already live is reused (no second
// daemon fighting over the socket); only lvmlockd is spawned.
func TestHostSanlockReused(t *testing.T) {
	f := newFixture(t)
	f.listen(f.sanlockPath)

	s := f.supervisor()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(f.spawns) < 1 {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done //nolint:errcheck // drain only, the goroutine's outcome is asserted below
	if len(f.spawns) != 1 || f.spawns[0].argv0 != spawnLockd {
		t.Fatalf("expected only an lvmlockd spawn, got %v", f.spawns)
	}
}

// lvmlockd exiting is a hard failure of the unit (the leases have no
// leader): Run returns the error (container restart) and sanlock is
// terminated rather than left orphaned.
func TestLvmlockdExitFailsContainerAndTerminatesSanlock(t *testing.T) {
	f := newFixture(t)
	s := f.supervisor()

	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && f.lvmlockd == nil {
		time.Sleep(10 * time.Millisecond)
	}
	if f.lvmlockd == nil {
		t.Fatal("lvmlockd never spawned")
	}
	f.lvmlockd.exitErr = errors.New("boom")
	close(f.lvmlockd.exitChan)

	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "lvmlockd exited") {
			t.Fatalf("expected lvmlockd-exited error, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not react to the lvmlockd exit")
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(f.sanlock.signals()) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(f.sanlock.signals()) == 0 {
		t.Fatal("sanlock must be terminated when lvmlockd dies")
	}
}

// Symmetric case: sanlock (the lease owner) dying must not leave
// lvmlockd granting locks into the void.
func TestSanlockExitTerminatesLvmlockd(t *testing.T) {
	f := newFixture(t)
	s := f.supervisor()

	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && f.lvmlockd == nil {
		time.Sleep(10 * time.Millisecond)
	}
	if f.sanlock == nil || f.lvmlockd == nil {
		t.Fatalf("daemons never spawned: %v", f.spawns)
	}
	f.sanlock.exitErr = errors.New("lease owner died")
	close(f.sanlock.exitChan)

	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "sanlock exited") {
			t.Fatalf("expected sanlock-exited error, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not react to the sanlock exit")
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(f.lvmlockd.signals()) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(f.lvmlockd.signals()) == 0 {
		t.Fatal("lvmlockd must be terminated when sanlock dies")
	}
}

// The socket probe distinguishes a live listener from a STALE socket
// file (dead daemon): the file exists but dials are refused - that is
// exactly the state lvmlockd must take over by unlinking, so the probe
// must say "not alive".
func TestSocketProbeStaleFile(t *testing.T) {
	stale := filepath.Join(t.TempDir(), "stale.sock")
	l, err := net.Listen("unix", stale)
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close() // leaves the socket file, no listener

	if socketAlive(stale) {
		t.Fatal("stale socket file must probe dead")
	}
	if socketAlive("/definitely/not/here.socket") {
		t.Fatal("missing path must probe dead")
	}
}

// A foreign daemon that accepts connections but does not answer the
// lvmlockctl dump is NOT trusted: Run refuses to stand by on it and
// exits (container restart re-evaluates) instead of supervising a
// daemon whose request/response loop is broken.
func TestStandbyRefusedWhenForeignDaemonDoesNotAnswer(t *testing.T) {
	f := newFixture(t)
	f.listen(f.lockdPath)

	s := f.supervisor()
	s.daemonAnswers = func() bool { return false }

	err := s.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "does not answer") {
		t.Fatalf("expected refuse-to-stand-by error, got %v", err)
	}
	if len(f.spawns) != 0 {
		t.Fatalf("must not double-start beside a live socket, spawns: %v", f.spawns)
	}
}

// The migration case: the socket answers and the pid file
// resolves to a daemon carrying KubuSAN's spawn signature - the old
// sidecar container (or a previous lockd pod).  The supervisor takes it
// over: TERM to the foreign lvmlockd and its sanlock, then its own
// consistent pair.  No standby behind a daemon the operator is about to
// delete.
func TestTakeoverKillsKubusanOwnedForeignDaemon(t *testing.T) {
	f := newFixture(t)
	l := f.listen(f.lockdPath)

	s := f.supervisor()
	s.inspect = func() foreignDaemon {
		return foreignDaemon{pid: 4242, kubusanOwned: true, sanlockPids: []int{4243}}
	}
	var signaled []string
	s.signalPid = func(pid int, sig syscall.Signal) error {
		signaled = append(signaled, fmt.Sprintf("%d/%d", pid, sig))
		if pid == 4242 && sig == syscall.SIGTERM {
			_ = l.Close() // the foreign daemon releases the socket
		}
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(f.spawns) < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	if len(f.spawns) != 2 {
		t.Fatalf("expected takeover into own sanlock+lvmlockd, spawns: %v signals: %v", f.spawns, signaled)
	}
	want := map[string]bool{"4242/15": true, "4243/15": true}
	for _, sig := range signaled {
		delete(want, sig)
	}
	if len(want) != 0 {
		t.Fatalf("foreign pair must be TERMed, missing %v (signals %v)", want, signaled)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("shutdown after takeover: %v", err)
	}
}

// sanlock's SIGTERM path (watchdog deregistration) is slower than
// lvmlockd's shutdown: its socket can keep answering for a moment after
// both daemons were TERMed.  The takeover must wait for the sanlock
// socket to go quiet as well, or Run() below mistakes the dying foreign
// sanlock for a live host one, skips spawning its own - and the fresh
// lvmlockd can never start a lockspace (measured in lab3 during the
// sidecar migration).
func TestTakeoverWaitsForSlowSanlock(t *testing.T) {
	f := newFixture(t)
	l := f.listen(f.lockdPath)
	sl := f.listen(f.sanlockPath)

	s := f.supervisor()
	s.sleep = func(d time.Duration) { time.Sleep(d) } // bound the spin waits
	s.inspect = func() foreignDaemon {
		return foreignDaemon{pid: 4242, kubusanOwned: true, sanlockPids: []int{4243}}
	}
	s.signalPid = func(pid int, sig syscall.Signal) error {
		if pid == 4242 && sig == syscall.SIGTERM {
			_ = l.Close()
		}
		if pid == 4243 && sig == syscall.SIGTERM {
			// sanlock releases its socket noticeably later than lvmlockd.
			go func() {
				time.Sleep(100 * time.Millisecond)
				_ = sl.Close()
			}()
		}
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(f.spawns) < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	if len(f.spawns) != 2 {
		t.Fatalf("slow sanlock must not be reused; own pair must be spawned, got: %v", f.spawns)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("shutdown after takeover: %v", err)
	}
}

// A foreign KubuSAN daemon that survives TERM AND KILL (or a pid file
// lying about a daemon we cannot kill) must not be double-started: the
// supervisor gives up loudly instead of racing it for the socket.
func TestTakeoverGivesUpOnUnkillableForeignDaemon(t *testing.T) {
	f := newFixture(t)
	f.listen(f.lockdPath) // never dies: probe stays true

	s := f.supervisor()
	s.inspect = func() foreignDaemon { return foreignDaemon{pid: 4242, kubusanOwned: true} }
	var sigKills int
	s.signalPid = func(pid int, sig syscall.Signal) error {
		if sig == syscall.SIGKILL {
			sigKills++
		}
		return nil
	}

	err := s.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "survived SIGKILL") {
		t.Fatalf("expected survived-SIGKILL error, got %v", err)
	}
	if sigKills == 0 {
		t.Fatal("must escalate to SIGKILL after the TERM grace")
	}
	if len(f.spawns) != 0 {
		t.Fatalf("must not double-start, spawns: %v", f.spawns)
	}
}

// With hostNetwork the lockd pod is in the daemon's
// network namespace, so the standby validation is the plain client;
// nothing here may need the preflight's nsenter --net detour: assert
// the query shape.
func TestExternalAnswersUsesPlainLvmlockctl(t *testing.T) {
	// Pure shape check: production runs the image's lvmlockctl with
	// --info and nothing else.  (The end-to-end socket/netns behavior
	// is proven in lab3; a live daemon cannot run in unit tests.)
	if got := spawnLockdctlBinary; got != "lvmlockctl" {
		t.Fatalf("unexpected client binary %q", got)
	}
}
