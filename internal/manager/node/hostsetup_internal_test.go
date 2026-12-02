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
	if f.p.HostID() != 3 {
		t.Fatalf("HostID() = %d, want 3", f.p.HostID())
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
	if len(f.written) != 0 || f.p.HostID() != 0 {
		t.Fatalf("later steps must wait for modules: %v id=%d", f.written, f.p.HostID())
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
