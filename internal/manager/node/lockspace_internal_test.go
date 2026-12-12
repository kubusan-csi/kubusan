// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	clog "sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// The lvm2 failure text for a node whose lvmlockd is missing (the exact
// diagnostic of lockd_start_vg, lib/locking/lvmlockd.c).
const lockdMissingErr = "  VG vg0 lockstart failed: lvmlockd not available"

// recordedEvent is one Eventf capture.
type recordedEvent struct {
	object    string
	eventType string
	reason    string
	message   string
}

// lockspaceEventRecorder collects events; like the other node tests we keep
// the capture local to this file.
type lockspaceEventRecorder struct {
	events []recordedEvent
}

func (r *lockspaceEventRecorder) Event(object runtime.Object, eventType, reason, message string) {
	events := r.capture(object, eventType, reason, message)
	r.events = append(r.events, events)
}

func (r *lockspaceEventRecorder) Eventf(object runtime.Object, eventType, reason, messageFmt string, args ...interface{}) {
	events := r.capture(object, eventType, reason, fmt.Sprintf(messageFmt, args...))
	r.events = append(r.events, events)
}

func (r *lockspaceEventRecorder) AnnotatedEventf(object runtime.Object, _ map[string]string, eventType, reason, messageFmt string, args ...interface{}) {
	r.Eventf(object, eventType, reason, messageFmt, args...)
}

func (r *lockspaceEventRecorder) capture(object runtime.Object, eventType, reason, message string) recordedEvent {
	name := ""
	if obj, ok := object.(metav1.Object); ok {
		name = obj.GetName()
	}
	return recordedEvent{object: name, eventType: eventType, reason: reason, message: message}
}

func (r *lockspaceEventRecorder) find(reason string) []recordedEvent {
	var found []recordedEvent
	for _, e := range r.events {
		if e.reason == reason {
			found = append(found, e)
		}
	}
	return found
}

// newTestLockspaceStarter wires a starter against a fake API client and
// the production command path (fakeexec stubs for lvm + the nsenter and
// timeout wrappers RunOnHost adds).
func newTestLockspaceStarter(t *testing.T, rec record.EventRecorder, objects ...runtime.Object) *LockspaceStarter {
	t.Helper()

	c := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithRuntimeObjects(objects...).
		Build()

	// The production default for sharedCheck hits the host via lvm;
	// these tests default to "everything is a shared VG" and assert the
	// plain-VG skip separately.  devicesFilePresent defaults to "file is
	// there" (the operator-created VGs of the other scenarios always
	// have it).  importDevices defaults to a SILENT SUCCESS - every
	// pass refreshes the file now (issue #267), but only the import's
	// own tests observe it; the other scenarios keep counting exactly
	// the commands they are about.
	return &LockspaceStarter{
		Client:      c,
		Recorder:    rec,
		started:     map[string]bool{},
		skipped:     map[string]bool{},
		sharedCheck: func(string) (bool, error) { return true, nil },
		devicesFilePresent: func(string) (bool, error) {
			return true, nil
		},
		importDevices: func(string) (commands.Output, error) {
			return commands.Output{}, nil
		},
		// The issue #354 relic sweep is its own test subject; here it
		// stays inert so every scenario keeps counting exactly the
		// commands it is about (and no test reaches for the real host
		// losetup through the fake PATH fallback).
		releaseLoops: func() []string { return nil },
	}
}

func testPool(name, vg string) *v1alpha1.ThinPoolLv {
	return &v1alpha1.ThinPoolLv{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec:       v1alpha1.ThinPoolLvSpec{VgName: vg},
	}
}

func testVolume(name, vg string) *v1alpha1.Volume {
	return &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec:       v1alpha1.VolumeSpec{VgName: vg},
	}
}

func testStorageCR(name, vg string) *v1alpha1.KubuSanStorage {
	cr := &v1alpha1.KubuSanStorage{}
	cr.Name = name
	cr.Namespace = config.Namespace
	cr.Spec.VgName = vg
	return cr
}

func runLockspacePass(t *testing.T, s *LockspaceStarter) {
	t.Helper()
	if err := s.pass(context.Background(), logr.Discard()); err != nil {
		t.Fatalf("pass: %v", err)
	}
}

// A first pass starts the lockspace of every distinct VG on this node -
// via the production invocation path, with exactly the VG name and
// devices file the reconcilers use - and reports success as an event.
// Later passes keep re-verification (the idempotent lock-start doubling
// as the liveness probe) but stay silent on success: one vgchange per VG
// and pass, no repeated events.
func TestLockspaceStarterStartsEachVGOnce(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "  Global lock for VG vg0 started for node node-a (1)")

	rec := &lockspaceEventRecorder{}
	s := newTestLockspaceStarter(t, rec,
		testPool("pool-a", "vg0"),
		testPool("pool-b", "vg0"), // same VG: must collapse to one command
		testPool("pool-c", "vg1"),
		testVolume("vol-d", "vg2"), // VG known only from a Volume still gets started
	)

	runLockspacePass(t, s)

	var started []string
	for _, vg := range []string{"vg0", "vg1", "vg2"} {
		if s.started[vg] {
			started = append(started, vg)
		}
	}
	if len(started) != 3 {
		t.Fatalf("expected all VGs started, got %v (started=%v)", started, s.started)
	}

	// Exact command shape through RunOnHost (nsenter + timeout stripped
	// by the fakes): one call per VG, never one per pool.  Every call
	// carries the driver's injected --config (config.LvmLockdConfig)
	// directly after the sub-command.
	calls := fake.Calls("lvm")
	if len(calls) != 3 {
		t.Fatalf("expected 3 lvm calls, got %d: %v", len(calls), calls)
	}
	cfg := []string{"--config", config.LvmLockdConfig}
	want := append(append([]string{"vgchange"}, cfg...), "--devicesfile", "vg0", "--lock-start", "vg0")
	want2 := append(append([]string{"vgchange"}, cfg...), "--devicesfile", "vg1", "--lock-start", "vg1")
	want3 := append(append([]string{"vgchange"}, cfg...), "--devicesfile", "vg2", "--lock-start", "vg2")
	if strings.Join(calls[0], " ") != strings.Join(want, " ") ||
		strings.Join(calls[1], " ") != strings.Join(want2, " ") ||
		strings.Join(calls[2], " ") != strings.Join(want3, " ") {
		t.Fatalf("unexpected lvm invocations: %v", calls)
	}

	ok := rec.find(EventReasonLockspaceStarted)
	if len(ok) != 3 {
		t.Fatalf("expected 3 %s events, got %d", EventReasonLockspaceStarted, len(ok))
	}
	// The ThinPoolLv of the VG is preferred as the event target; a VG
	// only known from a Volume events on that Volume.
	if ok[0].object != "pool-a" || ok[1].object != "pool-c" || ok[2].object != "vol-d" {
		t.Fatalf("unexpected event targets: %s, %s, %s", ok[0].object, ok[1].object, ok[2].object)
	}
	if ok[0].eventType != corev1.EventTypeNormal {
		t.Fatalf("success event should be Normal, got %s", ok[0].eventType)
	}

	// Re-verification, "Ruhe" in the observable sense: a second pass
	// re-pokes exactly the started VGs (no fresh shared-checks, no new
	// VGs invented) and re-events nothing.
	before := len(fake.Calls("lvm"))
	runLockspacePass(t, s)
	after := fake.Calls("lvm")
	if len(after) != before+3 {
		t.Fatalf("second pass must re-verify the 3 started VGs once each, calls went %d -> %d", before, len(after))
	}
	for _, call := range after[before:] {
		if !strings.Contains(strings.Join(call, " "), "--lock-start") {
			t.Fatalf("re-verification must use the idempotent lock-start: %v", call)
		}
	}
	if n := len(rec.find(EventReasonLockspaceStarted)); n != 3 {
		t.Fatalf("second pass must not re-emit success events, got %d", n)
	}
	if n := len(rec.find(EventReasonLockspaceStartFailed)); n != 0 {
		t.Fatalf("silent re-verification must not warn, got %d", n)
	}
}

// The storage wizard (#131) declares a VG in a KubuSanStorage CR long
// before any ThinPoolLv or Volume exists in it.  Such a VG must still
// get its lockspace started (and later its devices file via the same
// pass), otherwise the executor's vgcreate and every provisioning
// command after it would run against an unstarted lockspace.
func TestLockspaceStartsWizardVGWithoutVolumes(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "  Global lock for VG vg9 started for node node-a (1)")

	rec := &lockspaceEventRecorder{}
	s := newTestLockspaceStarter(t, rec, testStorageCR("wizard", "vg9"))

	runLockspacePass(t, s)

	if !s.started["vg9"] {
		t.Fatalf("VG known only from a KubuSanStorage CR must be started, started=%v", s.started)
	}
	calls := fake.Calls("lvm")
	if len(calls) != 1 {
		t.Fatalf("expected 1 lvm call, got %v", calls)
	}
	want := []string{"vgchange", "--config", config.LvmLockdConfig,
		"--devicesfile", "vg9", "--lock-start", "vg9"}
	if strings.Join(calls[0], " ") != strings.Join(want, " ") {
		t.Fatalf("unexpected invocation: %v", calls[0])
	}
	ok := rec.find(EventReasonLockspaceStarted)
	if len(ok) != 1 || ok[0].object != "wizard" {
		t.Fatalf("expected one Started event on the CR, got %+v", ok)
	}
}

// An already-started lockspace is success.  Current lvm2 exits 0 for
// that (lockd_start_vg maps -EEXIST/-ESTARTING to success), but the
// "already started" text with a non-zero exit - the older shape - must
// be idempotent too, both at the command wrapper and in the pass.
func TestLockspaceStarterAlreadyStartedIsSuccess(t *testing.T) {
	// Command-wrapper level.
	fake := fakeexec.New(t)
	fake.AddWithStderr("lvm", 5, "", "  Global lock for VG vg0 already started for node node-a (1)")
	if _, err := commands.LvmLockStart("vg0"); err != nil {
		t.Fatalf("already-started must be idempotent, got error: %v", err)
	}

	// Pass level.
	rec := &lockspaceEventRecorder{}
	s := newTestLockspaceStarter(t, rec, testPool("pool-a", "vg0"))
	runLockspacePass(t, s)
	if !s.started["vg0"] {
		t.Fatal("already-started VG must count as started")
	}
	if n := len(rec.find(EventReasonLockspaceStartFailed)); n != 0 {
		t.Fatalf("already-started must not warn, got %d warnings", n)
	}
}

// A node without a running lvmlockd: the pass must not fail the
// controller, must record a Warning event carrying a root-cause hint,
// and must retry on the next pass - converging once the command
// succeeds.
func TestLockspaceStarterRetriesUntilLockdConverges(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 113, Stdout: lockdMissingErr},
		fakeexec.Result{ExitCode: 0, Stdout: "  Global lock for VG vg0 started for node node-a (1)"},
	)

	rec := &lockspaceEventRecorder{}
	s := newTestLockspaceStarter(t, rec, testPool("pool-a", "vg0"))

	// Pass 1: fails, warns with the install hint, stays un-started.
	runLockspacePass(t, s)
	if s.started["vg0"] {
		t.Fatal("failed lock-start must not mark the VG started")
	}
	warns := rec.find(EventReasonLockspaceStartFailed)
	if len(warns) != 1 {
		t.Fatalf("expected 1 %s event, got %d", EventReasonLockspaceStartFailed, len(warns))
	}
	if !strings.Contains(warns[0].message, "lvm2-lockd") ||
		!strings.Contains(warns[0].message, "lvmlockd not available") {
		t.Fatalf("warning must carry the lvmlockd root cause and hint, got: %s", warns[0].message)
	}

	// Pass 2: the retry converges.
	runLockspacePass(t, s)
	if !s.started["vg0"] {
		t.Fatal("retry must converge once lvmlockd answers")
	}
	if n := len(fake.Calls("lvm")); n != 2 {
		t.Fatalf("expected exactly 2 attempts, got %d", n)
	}
	if n := len(rec.find(EventReasonLockspaceStarted)); n != 1 {
		t.Fatalf("expected a success event after converging, got %d", n)
	}

	// Pass 3: re-verification succeeds, stays quiet.
	runLockspacePass(t, s)
	if n := len(fake.Calls("lvm")); n != 3 {
		t.Fatalf("converged VG is only re-verified, got %d attempts", n)
	}
	if n := len(rec.find(EventReasonLockspaceStarted)); n != 1 {
		t.Fatalf("re-verification must not re-emit success events, got %d", n)
	}
	if n := len(rec.find(EventReasonLockspaceStartFailed)); n != 1 {
		t.Fatalf("re-verification success must not warn, got %d", n)
	}
}

// Plain (non-shared) volume groups - what the labs and many mixed
// clusters run - are never touched: no lock-start, no events.  This is
// the "existing behavior on non-shared VGs" contract: before
// lvmlockd existed, nothing locked them, and nothing may spam their
// controllers now.
func TestLockspaceSkipsPlainVGsSilently(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "  Global lock for VG vg0 started for node node-a (1)")

	rec := &lockspaceEventRecorder{}
	s := newTestLockspaceStarter(t, rec, testPool("pool-a", "plain-vg"))
	s.sharedCheck = func(vg string) (bool, error) { return false, nil }

	runLockspacePass(t, s)
	runLockspacePass(t, s)

	if n := len(fake.Calls("lvm")); n != 0 {
		t.Fatalf("plain VGs must never be lock-started, got %d calls", n)
	}
	if len(rec.events) != 0 {
		t.Fatalf("plain VGs must produce no events, got %v", rec.events)
	}
	if s.started["plain-vg"] || !s.skipped["plain-vg"] {
		t.Fatalf("plain VG must be remembered as skipped: started=%v skipped=%v",
			s.started["plain-vg"], s.skipped["plain-vg"])
	}
}

// A shared check that cannot answer (VG not visible) falls through to
// the lock-start so the failure keeps its event trail (VG-not-visible
// hints) instead of going silent.
func TestLockspaceUnknownSharednessStillAttempts(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddWithStderr("lvm", 5, "", "  Failed to find volume group \"vg0\"")

	rec := &lockspaceEventRecorder{}
	s := newTestLockspaceStarter(t, rec, testPool("pool-a", "vg0"))
	s.sharedCheck = func(string) (bool, error) { return false, errors.New("VG vg0 not visible") }

	runLockspacePass(t, s)

	if n := len(fake.Calls("lvm")); n != 1 {
		t.Fatalf("unknown sharedness must still attempt lock-start, got %d calls", n)
	}
	warns := rec.find(EventReasonLockspaceStartFailed)
	if len(warns) != 1 || !strings.Contains(warns[0].message, "/etc/lvm/devices") {
		t.Fatalf("expected the VG-not-visible warning, got %v", rec.events)
	}
}

// The lockspace going away under a "started" VG - the lvmlockd sidecar
// restarting is the realistic trigger this re-verification exists
// for - must be noticed (one Warning, state cleared) and re-established
// (success event again) once lockd answers.
func TestLockspaceRegressionIsDetectedAndRecovered(t *testing.T) {
	fake := fakeexec.New(t)
	okLine := "  Global lock for VG vg0 started for node node-a (1)"
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 0, Stdout: okLine},            // pass 1: start
		fakeexec.Result{ExitCode: 0, Stdout: okLine},            // pass 2: verify ok
		fakeexec.Result{ExitCode: 113, Stdout: lockdMissingErr}, // pass 3: lockd restarted, gone
		fakeexec.Result{ExitCode: 0, Stdout: okLine},            // pass 4: re-started
	)

	rec := &lockspaceEventRecorder{}
	s := newTestLockspaceStarter(t, rec, testPool("pool-a", "vg0"))

	runLockspacePass(t, s)
	if !s.started["vg0"] {
		t.Fatal("setup: pass 1 must start the lockspace")
	}
	runLockspacePass(t, s)
	if !s.started["vg0"] {
		t.Fatal("setup: pass 2 must keep it started")
	}
	if n := len(rec.find(EventReasonLockspaceStartFailed)); n != 0 {
		t.Fatalf("quiet verification must not warn, got %d", n)
	}

	runLockspacePass(t, s)
	if s.started["vg0"] {
		t.Fatal("a failing verification must clear the started state")
	}
	regressions := rec.find(EventReasonLockspaceStartFailed)
	if len(regressions) != 1 || !strings.Contains(regressions[0].message, "no longer started") {
		t.Fatalf("expected one regression warning, got %v", regressions)
	}

	runLockspacePass(t, s)
	if !s.started["vg0"] {
		t.Fatal("the next pass must re-establish the lockspace")
	}
	if n := len(rec.find(EventReasonLockspaceStarted)); n != 2 {
		t.Fatalf("recovery must emit the success event again, got %d", n)
	}
}

// The warning must point at the specific missing setup step for the
// canonical lvm2 diagnostics (lockd_start_vg failure texts).
// An externally created VG (the documented shared-VG admin workflow)
// has no /etc/lvm/devices/<vg> when this node first sees it - and every
// --devicesfile command, down to the shared check, is a hard error
// without it.  The pass must create the file with vgimportdevices
// before touching the VG and lock-start in the same pass - and keep
// importing on every later pass: the file must mirror the VG's CURRENT
// device set, not its shape at first sight (issue #267: a grow left
// every non-executor node at vg-missing-pvs forever).
func TestLockspaceCreatesMissingDevicesFile(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "  Added 1 devices to devices file.")

	rec := &lockspaceEventRecorder{}
	s := newTestLockspaceStarter(t, rec, testPool("pool-a", "vg-ext"))

	var imported []string
	present := false
	s.devicesFilePresent = func(string) (bool, error) { return present, nil }
	s.importDevices = func(vg string) (commands.Output, error) {
		imported = append(imported, vg)
		out, err := commands.LvmImportDevices(vg)
		present = true
		return out, err
	}

	runLockspacePass(t, s)

	if len(imported) != 1 || imported[0] != "vg-ext" {
		t.Fatalf("missing devices file must trigger exactly one import, got %v", imported)
	}
	calls := fake.Calls("lvm")
	// Import first, then the lock-start in the very same pass.
	if len(calls) != 2 || lvmVerb(calls[0]) != "vgimportdevices" {
		t.Fatalf("expected import then lock-start, got %v", calls)
	}
	if !strings.Contains(strings.Join(calls[0], " "), "--devicesfile vg-ext") {
		t.Fatalf("import must write the per-VG devices file: %v", calls[0])
	}
	if !s.started["vg-ext"] {
		t.Fatal("the importing pass must already have started the lockspace")
	}

	runLockspacePass(t, s)
	if len(imported) != 2 {
		t.Fatalf("every pass must refresh the devices file so a grow becomes visible, got %v", imported)
	}
}

// The refresh half of #267: while the file stands, each pass re-runs
// vgimportdevices so a PV added to the VG after the file was written
// (wizard grow or out-of-band vgextend) lands in the file and stops
// the probe's vg-missing-pvs verdict.
func TestLockspaceRefreshesDevicesFileEveryPass(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "  Added 1 devices to devices file.")

	rec := &lockspaceEventRecorder{}
	s := newTestLockspaceStarter(t, rec, testPool("pool-a", "vg-grown"))

	var imported int
	s.importDevices = func(vg string) (commands.Output, error) {
		imported++
		return commands.LvmImportDevices(vg)
	}

	runLockspacePass(t, s)
	runLockspacePass(t, s)
	if imported != 2 {
		t.Fatalf("file present from the start must still import once per pass, got %d", imported)
	}
	if !s.started["vg-grown"] {
		t.Fatal("refresh must not disturb the lockspace start")
	}
}

// A failed REFRESH (VG momentarily invisible - LUN flap) is transient:
// log and let the pass continue to the lock-start re-verification;
// only a failed CREATION (no file at all) is loud and blocking.
func TestLockspaceRefreshFailureStaysQuietAndProceeds(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")

	rec := &lockspaceEventRecorder{}
	s := newTestLockspaceStarter(t, rec, testPool("pool-a", "vg-flap"))

	s.importDevices = func(string) (commands.Output, error) {
		return commands.Output{Combined: []byte("  Can't find volume group \"vg-flap\"")},
			errors.New("exit code 5")
	}

	runLockspacePass(t, s)

	if !s.started["vg-flap"] {
		t.Fatal("a failed refresh must not skip the lock-start of the VG")
	}
	if n := len(rec.find(EventReasonLockspaceStartFailed)); n != 0 {
		t.Fatalf("a failed refresh of an EXISTING file must not raise the create-warning, got %d", n)
	}
	calls := fake.Calls("lvm")
	if len(calls) == 0 || lvmVerb(calls[len(calls)-1]) != "vgchange" {
		t.Fatalf("lock-start must have run after the failed refresh, got %v", calls)
	}
}

func TestLockspaceFailureHints(t *testing.T) {
	cases := []struct {
		output string
		want   string
	}{
		{"VG vg0 lockstart failed: lvmlockd not available", "lvm2-lockd"},
		{"VG vg0 lockstart failed: lvmlockd is not running", "lvmlockd"},
		{"VG vg0 lockstart failed: lvmlockd is not enabled", "use_lvmlockd"},
		{"VG vg0 lockstart failed: invalid sanlock host_id, set in lvmlocal.conf", "lvmlocal.conf"},
		{"VG vg0 lockstart failed: lock manager sanlock is not running", "sanlock"},
		{"  Failed to find volume group \"vg0\"", "/etc/lvm/devices"},
		{"some unknown failure", "host_id"},
	}
	for _, c := range cases {
		if got := lockspaceFailureHint(c.output); !strings.Contains(got, c.want) {
			t.Errorf("hint for %q = %q, want substring %q", c.output, got, c.want)
		}
	}
}

// --- takeover tolerance (issue #350) -------------------------------------
//
// lvm2 documents a lockspace TAKEOVER (reclaiming the leases a dead node
// held) inside vgchange --lock-start as possibly taking "a few seconds to
// 3 min"; the v0.21.0-rc1 lab proved what happens when the driver does
// not grant that window: every cut-off attempt makes sanlock discard the
// lease acquisition it is performing, so the expiry wait restarts from
// zero and the retry loop livelocks.  These tests scale the clock 1000:1
// (a 100 s takeover -> 100 ms, the 3-min documented maximum -> 180 ms)
// so the package suite stays fast while keeping the issue's shape.

// takeoverSleep is the scaled stand-in for the 100 s sanlock wait the
// issue observed before the (manual) lock-start succeeded.
const takeoverSleep = 100 * time.Millisecond

// infoCapture is a minimal logr sink that records Info and Error
// messages for assertions.
type infoCapture struct {
	mu     sync.Mutex
	infos  []string
	errors []string
}

func (c *infoCapture) Init(logr.RuntimeInfo)                  {}
func (c *infoCapture) Enabled(int) bool                       { return true }
func (c *infoCapture) WithValues(...interface{}) logr.LogSink { return c }
func (c *infoCapture) WithName(string) logr.LogSink           { return c }
func (c *infoCapture) Info(_ int, msg string, _ ...interface{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.infos = append(c.infos, msg)
}
func (c *infoCapture) Error(_ error, msg string, _ ...interface{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.errors = append(c.errors, msg)
}

func (c *infoCapture) countInfo(substr string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, m := range c.infos {
		if strings.Contains(m, substr) {
			n++
		}
	}
	return n
}

// chanEventRecorder signals the first occurrence of each lockspace event
// reason on a channel, so a Start-driven test can await confirmation
// without racing a recorder slice.
type chanEventRecorder struct {
	started      chan struct{}
	startedOnce  sync.Once
	failed       chan struct{}
	failedOnce   sync.Once
	atStartEvent func() // runs on the pass goroutine at the success event
}

func (r *chanEventRecorder) record(reason string) {
	switch reason {
	case EventReasonLockspaceStarted:
		if r.atStartEvent != nil {
			r.atStartEvent()
		}
		r.startedOnce.Do(func() { close(r.started) })
	case EventReasonLockspaceStartFailed:
		r.failedOnce.Do(func() { close(r.failed) })
	}
}

func (r *chanEventRecorder) Event(_ runtime.Object, _, reason, _ string) { r.record(reason) }
func (r *chanEventRecorder) Eventf(_ runtime.Object, _, reason, _ string, _ ...interface{}) {
	r.record(reason)
}
func (r *chanEventRecorder) AnnotatedEventf(obj runtime.Object, _ map[string]string, eventType, reason, messageFmt string, args ...interface{}) {
	r.Eventf(obj, eventType, reason, messageFmt, args...)
}

// Issue #350's acceptance test, scaled: a fake vgchange that sleeps ONCE
// for a takeover-length time and then succeeds.  The starter must let
// that single attempt run to completion - never issue another lock-start
// while one is in flight (that is what livelocked the lab) - and confirm
// the lockspace from the FIRST attempt, inside one takeover window.
func TestLockspaceSurvivesSanlockTakeover(t *testing.T) {
	rec := &chanEventRecorder{
		started: make(chan struct{}),
		failed:  make(chan struct{}),
	}

	var (
		mu       sync.Mutex
		attempts int
		inFlight bool
	)
	rec.atStartEvent = func() {
		// Snapshot the attempt count at the exact moment the success
		// event fires (on the starter's goroutine): confirmation must
		// have been earned by attempt #1.
		mu.Lock()
		defer mu.Unlock()
		if attempts != 1 {
			t.Errorf("lockspace confirmed after %d attempts, want the single takeover attempt to confirm it", attempts)
		}
	}

	s := newTestLockspaceStarter(t, rec, testPool("pool-a", "vg0"))
	s.Interval = 20 * time.Millisecond
	s.takeoverNoticeDelay = 10 * time.Millisecond
	s.lockStart = func(string) (commands.Output, error) {
		mu.Lock()
		attempts++
		first := attempts == 1
		if first {
			inFlight = true
		}
		mu.Unlock()

		out := commands.Output{Combined: []byte("  Global lock for VG vg0 started for node node-a (1)")}
		if !first {
			return out, nil
		}
		// The takeover wait ("Starting locking. Waiting for sanlock
		// may take a few seconds to 3 min..."), scaled 1000:1.
		time.Sleep(takeoverSleep)
		mu.Lock()
		inFlight = false
		mu.Unlock()
		return out, nil
	}

	logs := &infoCapture{}
	ctx, cancel := context.WithCancel(clog.IntoContext(context.Background(), logr.New(logs)))
	defer cancel()
	go func() {
		if err := s.Start(ctx); err != nil {
			t.Errorf("Start: %v", err)
		}
	}()

	// Wait for the first attempt to be in flight.
	flightDeadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		inFlightNow := inFlight
		mu.Unlock()
		if inFlightNow {
			break
		}
		if time.Now().After(flightDeadline) {
			t.Fatal("no lock-start attempt got under way")
		}
		time.Sleep(time.Millisecond)
	}

	// Sample across the whole sleep: that spans ~5 poll intervals, and
	// any second attempt while the first is still waiting is exactly the
	// issue #350 livelock.
	for i := 0; i < 15; i++ {
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		n := attempts
		mu.Unlock()
		if n != 1 {
			t.Fatalf("issued a second lock-start while the takeover attempt was still running (attempts=%d); issue #350: an overlapping call cuts off the sanlock lease takeover", n)
		}
	}

	// Confirmation arrives with the first attempt finishing - within one
	// takeover window (scaled 180 ms; generous CI margin below).
	select {
	case <-rec.started:
	case <-rec.failed:
		t.Fatal("the takeover attempt succeeded; the starter must not raise a start-failure event")
	case <-time.After(2 * time.Second):
		t.Fatal("lockspace was never confirmed after the takeover attempt completed")
	}

	// The long wait was called out at Info level while it was still
	// running (issue #350: "Log-Aussage bei Takeover-Verdaacht"), so an
	// operator grepping the node pod sees patience, not silence.
	if logs.countInfo("sanlock lease takeover") == 0 {
		t.Fatal("no Info line about the sanlock lease takeover while the attempt ran long")
	}
}

// A liveness probe that runs out of its window is NOT proof that the
// lockspace went away - on a host whose lockd restarted it is the
// takeover itself.  Demoting the VG there would fire the next pass'
// lock-start into the running takeover (issue #350), so the starter
// keeps the started state; only a REAL (non-zero, in-time) failure
// demotes and warns.
func TestLockspaceTakeoverProbeTimeoutKeepsStarted(t *testing.T) {
	rec := &lockspaceEventRecorder{}
	s := newTestLockspaceStarter(t, rec, testPool("pool-a", "vg0"))
	s.started["vg0"] = true

	s.lockStart = func(string) (commands.Output, error) {
		return commands.Output{Combined: []byte("Starting locking. Waiting for sanlock may take a few seconds to 3 min...")},
			fmt.Errorf("%w (killed by the host-side timeout wrapper): command failed with exit code -1", commands.ErrTimedOut)
	}
	runLockspacePass(t, s)

	if !s.started["vg0"] {
		t.Fatal("a timed-out probe must not demote the VG: the kill cut the takeover off, it did not prove the lockspace gone")
	}
	if n := len(rec.find(EventReasonLockspaceStartFailed)); n != 0 {
		t.Fatalf("a takeover wait must not raise the regression warning, got %d", n)
	}

	// The genuine failure shape (lvmlockd answers with exit 113 inside
	// the window) still demotes and warns.
	s.lockStart = func(string) (commands.Output, error) {
		return commands.Output{Combined: []byte(lockdMissingErr)},
			errors.New("command failed with exit code 113")
	}
	runLockspacePass(t, s)
	if s.started["vg0"] {
		t.Fatal("a real failure must demote the VG")
	}
	if n := len(rec.find(EventReasonLockspaceStartFailed)); n != 1 {
		t.Fatalf("expected exactly 1 regression warning, got %d", n)
	}
}

// A fresh (not yet started) VG whose attempt exhausts the whole takeover
// window: the Warning must name the sanlock takeover as the suspicion
// (not the setup-step hint table), and the retry follows only AFTER the
// killed attempt returned - converging as soon as sanlock is through.
func TestLockspaceStartWindowExpiryNamesTakeover(t *testing.T) {
	rec := &lockspaceEventRecorder{}
	s := newTestLockspaceStarter(t, rec, testPool("pool-a", "vg0"))

	attempts := 0
	s.lockStart = func(string) (commands.Output, error) {
		attempts++
		if attempts == 1 {
			return commands.Output{Combined: []byte("Starting locking. Waiting for sanlock may take a few seconds to 3 min...")},
				fmt.Errorf("%w (killed by the host-side timeout wrapper): command failed with exit code -1", commands.ErrTimedOut)
		}
		return commands.Output{Combined: []byte("  Global lock for VG vg0 started for node node-a (1)")}, nil
	}

	runLockspacePass(t, s)
	if s.started["vg0"] {
		t.Fatal("an attempt that never returned success must not mark the VG started")
	}
	warns := rec.find(EventReasonLockspaceStartFailed)
	if len(warns) != 1 {
		t.Fatalf("expected 1 %s event, got %d", EventReasonLockspaceStartFailed, len(warns))
	}
	if !strings.Contains(warns[0].message, "sanlock") ||
		!strings.Contains(warns[0].message, "takeover") {
		t.Fatalf("window-expiry warning must name the sanlock takeover suspicion, got: %s", warns[0].message)
	}

	// Pass 2: the retry starts after the previous attempt returned and
	// converges.
	runLockspacePass(t, s)
	if !s.started["vg0"] {
		t.Fatal("the retry must converge once the sanlock wait is through")
	}
	if attempts != 2 {
		t.Fatalf("expected exactly 2 attempts, got %d", attempts)
	}
}
