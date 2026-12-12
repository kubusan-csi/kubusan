// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/internal/common/config"
)

// The provisioner is tested through its seams (the host-touching
// functions): what matters here is the step choreography, the event
// trail, and the readiness contract the LockspaceStarter consumes - the
// real modprobe/ConfigMap/file paths have their own tests (commands,
// reserveHostID) and run in the labs.

type provisionerFixture struct {
	p       *HostProvisioner
	rec     *lockspaceEventRecorder
	loaded  map[string]bool // host module state
	probed  []string        // modprobe calls
	written []string        // lvmlocal.conf contents written
	reads   int
	socket  bool
	hostID  int
	hostErr error

	// issue #351 seams: the live daemon's registered host_ids per
	// lockspace, and the restart behavior.
	daemonIDs   map[string]int
	daemonErr   error
	restartActs bool     // true: the fake pair is KubuSAN's and restarts take effect
	restartErr  error    // surfaced by the restart seam
	restarts    int      // restart seam calls
	rekeyFixes  bool     // when true, a restart makes the daemon report the wanted id
	mismatches  []string // reportHostIDMismatch calls ("" = clear)
	fakeNow     time.Time
}

func newProvisionerFixture(t *testing.T) *provisionerFixture {
	t.Helper()
	f := &provisionerFixture{loaded: map[string]bool{}, hostID: 3}
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).Build()
	f.rec = &lockspaceEventRecorder{}
	f.p = &HostProvisioner{
		Client:   c,
		Recorder: f.rec,
		moduleLoaded: func(mod string) (bool, error) {
			return f.loaded[mod], nil
		},
		loadModule: func(mod string) error {
			f.probed = append(f.probed, mod)
			f.loaded[mod] = true
			return nil
		},
		assignHostID: func(ctx context.Context, node string) (int, error) {
			if f.hostErr != nil {
				return 0, f.hostErr
			}
			return f.hostID, nil
		},
		readLvmLocal: func() (string, error) {
			f.reads++
			if len(f.written) > 0 {
				return f.written[len(f.written)-1], nil
			}
			return "", nil
		},
		writeLvmLocal: func(contents string) error {
			f.written = append(f.written, contents)
			return nil
		},
		pathExists: func(hostPath string) (bool, error) {
			return hostPath == LvmlockdSocketPath && f.socket, nil
		},
		daemonHostIDs: func() (map[string]int, error) {
			if f.daemonErr != nil {
				return nil, f.daemonErr
			}
			if f.daemonIDs == nil {
				return map[string]int{}, nil
			}
			snapshot := map[string]int{}
			for k, v := range f.daemonIDs {
				snapshot[k] = v
			}
			return snapshot, nil
		},
		restartLockStack: func() (bool, error) {
			f.restarts++
			if f.restartErr != nil {
				return false, f.restartErr
			}
			if f.rekeyFixes && f.daemonIDs != nil {
				// The fresh pair carries no registrations; the next
				// lock-start (done elsewhere) re-reads lvmlocal.conf,
				// so the daemon reports the wanted id from here on.
				for k := range f.daemonIDs {
					f.daemonIDs[k] = f.p.hostID
				}
			}
			return f.restartActs, nil
		},
		reportHostIDMismatch: func(ctx context.Context, message string) error {
			f.mismatches = append(f.mismatches, message)
			return nil
		},
		now: func() time.Time {
			if f.fakeNow.IsZero() {
				return time.Now()
			}
			return f.fakeNow
		},
		ready: make(chan struct{}),
	}
	return f
}

func (f *provisionerFixture) pass(t *testing.T) bool {
	t.Helper()
	return f.p.pass(context.Background(), logr.Discard())
}

// One pass over a bare (but reachable) host: modules get modprobed and
// verified, the host_id step runs, lvmlocal.conf is written with the
// reserved id, and the lockd socket wait holds readiness back.
func TestProvisionerHappyPathWaitsForLockdSocket(t *testing.T) {
	f := newProvisionerFixture(t)

	if f.pass(t) {
		t.Fatal("missing lockd socket must hold readiness back on pass 1")
	}
	if len(f.probed) != len(kernelModules) {
		t.Fatalf("probed %v, want every kernel module %v", f.probed, kernelModules)
	}
	if len(f.written) != 1 || !strings.Contains(f.written[0], "host_id = 3") {
		t.Fatalf("lvmlocal.conf not written from the reservation: %v", f.written)
	}
	if n := len(f.rec.events); n != 0 {
		t.Fatalf("healthy provisioning must not event, got %v", f.rec.events)
	}
	if f.p.hostID != 3 {
		t.Fatalf("hostID = %d, want 3", f.p.hostID)
	}

	// The sidecar binds its socket; the next pass is done (Start()
	// would now close the ready channel; the direct-pass test checks the
	// completion flag itself).
	f.socket = true
	if !f.pass(t) {
		t.Fatal("expected done once the lockd socket is present")
	}
	if !f.p.done {
		t.Fatal("provisioner must mark itself done")
	}
}

// Start() closes ready exactly once even though passes keep running.
func TestProvisionerStartClosesReadyOnce(t *testing.T) {
	f := newProvisionerFixture(t)
	f.socket = true
	f.p.Interval = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.p.Start(ctx) }()

	ready := make(chan struct{})
	go func() {
		if err := f.p.WaitReady(ctx); err == nil {
			close(ready)
		}
	}()
	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("WaitReady never fired")
	}

	// Give Start a few more passes, then shut down: no double-close
	// panic, Start returns nil.
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not return after ctx cancel")
	}
}

// A module that will not load degrades to a Warning event naming the
// docs/1 step, holds readiness back, and converges on a later pass
// without re-emitting the success-side events.
func TestProvisionerModuleFailureEventsAndRetries(t *testing.T) {
	f := newProvisionerFixture(t)
	loadErr := errors.New("modprobe: FATAL: Module nbd not found")
	first := true
	f.p.loadModule = func(mod string) error {
		f.probed = append(f.probed, mod)
		if mod == "nbd" && first {
			return loadErr
		}
		f.loaded[mod] = true
		return nil
	}

	if f.pass(t) {
		t.Fatal("module failure must hold readiness back")
	}
	warns := f.rec.find(EventReasonKernelModuleFailed)
	if len(warns) != 1 || !strings.Contains(warns[0].message, "nbd") ||
		!strings.Contains(warns[0].message, "modules-load.d") {
		t.Fatalf("expected one nbd/module-load warning, got %v", f.rec.events)
	}
	// The steps behind the failed one did not run (no id reservation).
	if len(f.written) != 0 || f.p.hostID != 0 {
		t.Fatalf("later steps must wait for modules: %v id=%d", f.written, f.p.hostID)
	}

	// Retry converges; the provisioner moves through the remaining steps.
	first = false
	f.socket = true
	if !f.pass(t) {
		t.Fatal("expected done on the retry pass")
	}
	if n := len(f.rec.find(EventReasonKernelModuleFailed)); n != 1 {
		t.Fatalf("converged module must not re-event, got %d", n)
	}
}

// API trouble in the reservation step events and retries; the host file
// is never written from an unconfirmed id.
func TestProvisionerHostIDFailureBlocksFileWrite(t *testing.T) {
	f := newProvisionerFixture(t)
	f.hostErr = errors.New("configmaps is forbidden")

	if f.pass(t) {
		t.Fatal("reservation failure must hold readiness back")
	}
	if len(f.written) != 0 {
		t.Fatalf("must not write lvmlocal.conf without a reservation: %v", f.written)
	}
	warns := f.rec.find(EventReasonHostIDFailed)
	if len(warns) != 1 || !strings.Contains(warns[0].message, "host_id") {
		t.Fatalf("expected one HostIDReservationFailed warning, got %v", f.rec.events)
	}

	f.hostErr = nil
	f.socket = true
	if !f.pass(t) {
		t.Fatal("retry must converge")
	}
	if len(f.written) != 1 || !strings.Contains(f.written[0], "host_id = 3") {
		t.Fatalf("expected the write after convergence, got %v", f.written)
	}
}

// A file that already says exactly what the reservation says is not
// rewritten (no churn, no mtime noise on the host on every pass).
func TestProvisionerLvmLocalConfNotRewrittenWhenCurrent(t *testing.T) {
	f := newProvisionerFixture(t)
	f.written = []string{lvmLocalConf(3)} // pretend the host file exists verbatim

	f.socket = true
	if !f.pass(t) {
		t.Fatal("expected done")
	}
	if len(f.written) != 1 {
		t.Fatalf("current file must not be rewritten, now %d copies", len(f.written))
	}
}

// An alien host file (admin's own lvmlocal.conf) is replaced - the file
// is KubuSAN territory by documented convention - and the trail names
// the replacement in the (discarded here) log; the loop still converges.
func TestProvisionerReplacesForeignLvmLocalConf(t *testing.T) {
	f := newProvisionerFixture(t)
	foreign := "local { host_id = 17 }\n"
	f.p.readLvmLocal = func() (string, error) { return foreign, nil }

	f.socket = true
	if !f.pass(t) {
		t.Fatal("expected done")
	}
	if len(f.written) != 1 || !strings.Contains(f.written[0], "host_id = 3") {
		t.Fatalf("foreign file must be replaced by the managed content, got %v", f.written)
	}
}

// The bounded lockd-socket wait: after the grace passes without a
// socket the provisioner reports Ready anyway (the lockspace starter
// carries the detailed failure reporting from there on) - with exactly
// one Warning.
func TestProvisionerLockdSocketGrace(t *testing.T) {
	f := newProvisionerFixture(t)
	f.p.lockdSocketGracePasses = 3

	for i := 1; i < 3; i++ {
		if f.pass(t) {
			t.Fatalf("pass %d must still wait for the socket", i)
		}
	}
	if !f.pass(t) {
		t.Fatal("the grace expiry must report Ready so the manager proceeds")
	}
	warns := f.rec.find(EventReasonLockdNotReady)
	if len(warns) != 1 {
		t.Fatalf("expected exactly one LvmlockdSidecarNotReady warning, got %d", len(warns))
	}
	if len(f.rec.events) != 1 {
		t.Fatalf("the wait itself must stay quiet until it expires: %v", f.rec.events)
	}
}

// WaitReady on a nil provisioner (unit-constructed LockspaceStarter
// without host wiring) is a no-op success, keeping the gate optional.
func TestWaitReadyNilProvisioner(t *testing.T) {
	var p *HostProvisioner
	if err := p.WaitReady(context.Background()); err != nil {
		t.Fatalf("nil provisioner WaitReady: %v", err)
	}
}

// Issue #351, the fake-hostexec core case: lvmlocal.conf is written,
// the socket is there, but the RUNNING daemon still reports the old
// host_id (the lab split-brain).  The pass must not report success:
// Warning event, mismatch report, restart of the KubuSAN lock stack -
// and while the daemon keeps lying, it keeps failing.
func TestProvisionerStaleDaemonHostIDBlocksSuccess(t *testing.T) {
	f := newProvisionerFixture(t)
	f.socket = true
	f.daemonIDs = map[string]int{"lvm_acm-vg": 2} // daemon still on the old id
	f.restartActs = true                          // our own pair: restart attempted
	f.rekeyFixes = false                          // ... but the daemon keeps lying

	if f.pass(t) {
		t.Fatal("a daemon still holding the old host_id must not be reported as success")
	}
	if !f.p.lvmLocalDone {
		t.Fatal("the file write itself happened; only the EFFECTIVENESS gate failed")
	}
	warns := f.rec.find(EventReasonHostIDMismatch)
	if len(warns) != 1 {
		t.Fatalf("expected one HostIDMismatch warning, got %v", f.rec.events)
	}
	for _, want := range []string{"lvm_acm-vg=2", "host_id is 3", "#351"} {
		if !strings.Contains(warns[0].message, want) {
			t.Errorf("warning missing %q: %s", want, warns[0].message)
		}
	}
	if f.restarts != 1 {
		t.Fatalf("the KubuSAN lock stack must be restarted once, got %d", f.restarts)
	}
	if len(f.mismatches) != 1 || f.mismatches[0] == "" {
		t.Fatalf("the mismatch condition must be reported, got %v", f.mismatches)
	}

	// The retry keeps hammering the same verdict (no success while the
	// daemon disagrees), but with a backoff: no second restart inside
	// the first backoff window, no event flood per pass.
	if f.pass(t) {
		t.Fatal("second pass with a lying daemon must still fail")
	}
	if f.restarts != 1 {
		t.Fatalf("the restart backoff must hold the second attempt, got %d", f.restarts)
	}
	if n := len(f.rec.find(EventReasonHostIDMismatch)); n != 1 {
		t.Fatalf("steady-state mismatch must not flood events, got %d", n)
	}
}

// The other fake the acceptance names: the restart makes the new id
// effective (fresh pair, lockspace re-started from lvmlocal.conf) -
// the next pass succeeds and the mismatch verdict is CLEARED.
func TestProvisionerRestartMakesNewHostIDEffective(t *testing.T) {
	f := newProvisionerFixture(t)
	f.socket = true
	f.daemonIDs = map[string]int{"lvm_acm-vg": 2}
	f.restartActs = true
	f.rekeyFixes = true

	if f.pass(t) {
		t.Fatal("the first pass still sees the stale daemon")
	}
	if !f.pass(t) {
		t.Fatalf("after an effective restart the provisioner must converge, done=%v", f.p.done)
	}
	if len(f.mismatches) != 2 || f.mismatches[0] == "" || f.mismatches[1] != "" {
		t.Fatalf("expected report then clear, got %q", f.mismatches)
	}
	if f.restarts != 1 {
		t.Fatalf("expected exactly one restart, got %d", f.restarts)
	}
}

// A running daemon WITHOUT registered lockspaces cannot be split
// (the next lock-start reads the fresh file): no event, no restart.
func TestProvisionerDaemonWithoutRegistrationsSucceeds(t *testing.T) {
	f := newProvisionerFixture(t)
	f.socket = true
	f.daemonIDs = map[string]int{}

	if !f.pass(t) {
		t.Fatal("a fresh daemon with no registrations is the safe state")
	}
	if f.restarts != 0 || len(f.mismatches) != 0 {
		t.Fatalf("healthy verification must stay silent, restarts=%d mismatches=%v", f.restarts, f.mismatches)
	}
}

// A re-key while the node lives (the ConfigMap is recreated under a
// running provisioner - the exact lab scenario): the next pass
// rewrites lvmlocal.conf, re-verifies, and catches the daemon that is
// still renewing leases under the previous id.
func TestProvisionerRuntimeRekeyIsRewrittenAndReverified(t *testing.T) {
	f := newProvisionerFixture(t)
	f.socket = true
	f.daemonIDs = map[string]int{"lvm_acm-vg": 3} // agrees today

	if !f.pass(t) {
		t.Fatal("expected done before the re-key")
	}
	if f.restarts != 0 || len(f.mismatches) != 0 {
		t.Fatalf("steady state must not act, restarts=%d mismatches=%v", f.restarts, f.mismatches)
	}

	f.hostID = 7 // the ConfigMap changed under us
	if f.pass(t) {
		t.Fatal("after a re-key the stale daemon view must hold the pass back")
	}
	if len(f.written) != 2 || !strings.Contains(f.written[1], "host_id = 7") {
		t.Fatalf("lvmlocal.conf must be rewritten with the new id, got %d writes", len(f.written))
	}
	if f.restarts != 1 {
		t.Fatalf("the re-key must restart the lock stack, got %d restarts", f.restarts)
	}
	if len(f.mismatches) != 1 || !strings.Contains(f.mismatches[0], "host_id is 7") {
		t.Fatalf("the mismatch report must name the new id, got %q", f.mismatches)
	}
}

// Host-managed lock stacks (docs/1 adoption mode) are honoured: the
// restart seam reports "did not act", and the mismatch is still loud
// (event + condition) without ever signaling foreign daemons.
func TestProvisionerHostManagedMismatchReportedNotFought(t *testing.T) {
	f := newProvisionerFixture(t)
	f.socket = true
	f.daemonIDs = map[string]int{"lvm_acm-vg": 2}
	f.restartActs = false // only host-managed daemons exist

	if f.pass(t) {
		t.Fatal("a host-managed stale daemon must not be reported as success")
	}
	warns := f.rec.find(EventReasonHostIDMismatch)
	if len(warns) != 1 || !strings.Contains(warns[0].message, "host-managed sanlock/lvmlockd") {
		t.Fatalf("the warning must tell the admin to restart the host daemons, got %v", f.rec.events)
	}
	if len(f.mismatches) != 1 {
		t.Fatalf("the condition must be set, got %v", f.mismatches)
	}
}

// A failing restart attempt is part of the warning, and the backoff
// doubles between attempts (issue #351 "retry mit Backoff").
func TestProvisionerRestartFailureBacksOff(t *testing.T) {
	f := newProvisionerFixture(t)
	f.socket = true
	f.daemonIDs = map[string]int{"lvm_acm-vg": 2}
	f.restartActs = true
	f.restartErr = errors.New("no such process")
	f.fakeNow = time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	if f.pass(t) {
		t.Fatal("expected failure")
	}
	warns := f.rec.find(EventReasonHostIDMismatch)
	if len(warns) != 1 || !strings.Contains(warns[0].message, "restarting the lock stack failed") {
		t.Fatalf("the warning must quote the restart failure, got %v", f.rec.events)
	}
	// Inside the doubled windows no further attempt fires; stepping
	// the fake clock past each window does.
	f.pass(t)
	if f.restarts != 1 {
		t.Fatalf("no restart attempt inside the backoff window, got %d", f.restarts)
	}
	f.fakeNow = f.fakeNow.Add(hostIDRestartBaseBackoff + time.Second)
	f.pass(t)
	if f.restarts != 2 {
		t.Fatalf("the expired first window must allow a second attempt, got %d", f.restarts)
	}
	f.pass(t)
	if f.restarts != 2 {
		t.Fatalf("the second window is already doubled, got %d", f.restarts)
	}
	f.fakeNow = f.fakeNow.Add(2*hostIDRestartBaseBackoff + time.Second)
	f.pass(t)
	if f.restarts != 3 {
		t.Fatalf("the doubled window must allow the third attempt, got %d", f.restarts)
	}
}

// The daemon query failing (lockd restarting, exec trouble) is waited
// on with its own bounded grace, then reported once and not held
// against readiness forever - the lockd-socket posture (issue #351
// cross-check must never wedge the node on its own probe channel).
func TestProvisionerDaemonQueryGrace(t *testing.T) {
	f := newProvisionerFixture(t)
	f.socket = true
	f.daemonErr = errors.New("nsenter: No such file or directory")

	for i := 1; i < hostIDVerifyGracePasses; i++ {
		if f.pass(t) {
			t.Fatalf("pass %d must still retry the query", i)
		}
	}
	if !f.pass(t) {
		t.Fatal("the query grace expiry must report Ready so the manager proceeds")
	}
	warns := f.rec.find(EventReasonHostIDMismatch)
	if len(warns) != 1 || !strings.Contains(warns[0].message, "cannot verify") {
		t.Fatalf("expected exactly one honest unverifiable warning, got %v", f.rec.events)
	}
}
