// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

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
