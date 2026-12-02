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
	// Keep unix socket paths well under the 108-byte sun_len limit.
	short := filepath.Join("/tmp", "kubusan-lockd-test")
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
	}
	s.spawn = func(argv0 string, args ...string) (process, error) {
		f.spawns = append(f.spawns, spawnCall{argv0: argv0, args: append([]string{}, args...)})
		switch argv0 {
		case "sanlock":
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
	if f.spawns[0].argv0 != "sanlock" || f.spawns[1].argv0 != spawnLockd {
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
	<-done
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
