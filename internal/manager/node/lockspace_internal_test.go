// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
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

	return &LockspaceStarter{Client: c, Recorder: rec, started: map[string]bool{}}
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

func runLockspacePass(t *testing.T, s *LockspaceStarter) {
	t.Helper()
	if err := s.pass(context.Background(), logr.Discard()); err != nil {
		t.Fatalf("pass: %v", err)
	}
}

// A first pass starts the lockspace of every distinct VG on this node -
// via the production invocation path, with exactly the VG name and
// devices file the reconcilers use - and reports success as an event.
// Already-started VGs are not poked again.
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
	// ahead of the sub-command.
	calls := fake.Calls("lvm")
	if len(calls) != 3 {
		t.Fatalf("expected 3 lvm calls, got %d: %v", len(calls), calls)
	}
	cfg := []string{"--config", config.LvmLockdConfig}
	want := append(append([]string{}, cfg...), "vgchange", "--devicesfile", "vg0", "--lock-start", "vg0")
	want2 := append(append([]string{}, cfg...), "vgchange", "--devicesfile", "vg1", "--lock-start", "vg1")
	want3 := append(append([]string{}, cfg...), "vgchange", "--devicesfile", "vg2", "--lock-start", "vg2")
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

	// "Ruhe": a second pass issues no further commands and re-events
	// nothing.
	before := len(fake.Calls("lvm"))
	runLockspacePass(t, s)
	if after := len(fake.Calls("lvm")); after != before {
		t.Fatalf("second pass must not re-run lock-start, calls went %d -> %d", before, after)
	}
	if n := len(rec.find(EventReasonLockspaceStarted)); n != 3 {
		t.Fatalf("second pass must not re-emit success events, got %d", n)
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

	// Pass 3: quiet.
	runLockspacePass(t, s)
	if n := len(fake.Calls("lvm")); n != 2 {
		t.Fatalf("converged VG must not be poked again, got %d attempts", n)
	}
}

// The warning must point at the specific missing setup step for the
// canonical lvm2 diagnostics (lockd_start_vg failure texts).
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
