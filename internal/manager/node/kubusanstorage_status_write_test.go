// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

// KSA-23 measurement log (API writes / host commands, before vs after;
// the counters below are the ones these tests assert against, taken
// against the fake client with a real status-apply pipeline - the
// live-fleet measurement is the main session's, not part of this
// commit):
//
//	before: every Reconcile pass stamped ObservedAt and applied
//	  status unconditionally while the watch had no predicate, so
//	  every own write re-fired the watch.  5 passes over an unchanged
//	  probe = 5 API writes, and each write produced one self-caused
//	  watch event whose handling ran another full nsenter host probe:
//	  >= 10 probes per window, self-sustaining at event-loop rate.
//	after (measured by the tests in this file):
//	  TestStorageProbeSteadyStateWritesNothing:  5 passes, unchanged
//	      probe  ->  API writes = 1 (initial publish only),
//	                    host probes = 5 (one per 60 s requeue pass),
//	                    self-fired watch events = 0 (filtered: see
//	      TestStorageProbeWatchPredicateIsGenerationGated).
//	  TestStorageProbeHeartbeatOnlyAfterThreshold:  unchanged content
//	      at entry age 90 s -> API writes = 0; age >= heartbeat ->
//	      API writes = 1 with a renewed timestamp.  Stable state
//	      therefore costs 1 write per storageStatusHeartbeat window
//	      (2 probe intervals) instead of 1 write per pass.

// statusCountingClient counts the patches issued against the status
// subresource - the API-write counter of the KSA-23 measurement.
type statusCountingClient struct {
	client.Client
	statusPatches int
}

func (c *statusCountingClient) Status() client.SubResourceWriter {
	return &countingSubResourceWriter{SubResourceWriter: c.Client.Status(), owner: c}
}

type countingSubResourceWriter struct {
	client.SubResourceWriter
	owner *statusCountingClient
}

func (w *countingSubResourceWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	w.owner.statusPatches++
	return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
}

// probeHarness wires KubuSanStorageNodeReconciler against a fake
// client (status subresource, SSA applies) with a canned, mutable
// probe answer and counters for both measured quantities: status
// patches (API writes) and probe invocations (the production probe is
// the nsenter host pass, so its counter is the host-command counter).
type probeHarness struct {
	r       *KubuSanStorageNodeReconciler
	api     client.Client // uncounted reader for assertions
	counted *statusCountingClient
	cr      *v1alpha1.KubuSanStorage
	probes  int
	// facts/err are the canned probe result; tests mutate them between
	// passes to simulate the storage view changing (or failing).
	facts v1alpha1.NodeStorageState
	err   error
}

func newProbeHarness(t *testing.T, seeds ...v1alpha1.NodeStorageState) *probeHarness {
	t.Helper()
	cr := &v1alpha1.KubuSanStorage{}
	cr.Name = "wizard"
	cr.Namespace = config.Namespace
	cr.Spec.VgName = "kubusan-vg"
	if len(seeds) > 0 {
		cr.Status.Nodes = seeds
	}
	base := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithStatusSubresource(&v1alpha1.KubuSanStorage{}).
		WithObjects(cr).Build()
	counted := &statusCountingClient{Client: base}
	h := &probeHarness{api: base, counted: counted, cr: cr}
	h.facts = v1alpha1.NodeStorageState{
		VgVisible:   true,
		DeviceWWIDs: []string{"ww-a"},
		PVWWIDs:     []string{"ww-a"},
	}
	h.r = &KubuSanStorageNodeReconciler{
		Client:   counted,
		nodeName: "node-a",
		probe: func(string) (v1alpha1.NodeStorageState, error) {
			h.probes++
			if h.err != nil {
				return v1alpha1.NodeStorageState{}, h.err
			}
			s := *h.facts.DeepCopy()
			s.ObservedAt = metav1.Now()
			return s, nil
		},
	}
	return h
}

func (h *probeHarness) reconcile(t *testing.T) ctrl.Result {
	t.Helper()
	res, err := h.r.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(h.cr)})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	return res
}

func (h *probeHarness) self(t *testing.T) *v1alpha1.NodeStorageState {
	t.Helper()
	var got v1alpha1.KubuSanStorage
	if err := h.api.Get(context.Background(), client.ObjectKeyFromObject(h.cr), &got); err != nil {
		t.Fatal(err)
	}
	return selfEntry(got.Status.Nodes, "node-a")
}

// (a) The steady state: after the initial publish, passes whose probe
// says the same thing must write NOTHING - that is what stops the
// self-retrigger loop (KSA-23).
func TestStorageProbeSteadyStateWritesNothing(t *testing.T) {
	h := newProbeHarness(t)

	res := h.reconcile(t)
	if h.counted.statusPatches != 1 {
		t.Fatalf("first pass wrote %d status patches, want 1 (initial publish)", h.counted.statusPatches)
	}
	if res.RequeueAfter != storageProbeInterval {
		t.Errorf("requeue = %v, want %v", res.RequeueAfter, storageProbeInterval)
	}
	entry := h.self(t)
	if entry == nil || !entry.VgVisible || entry.ObservedAt.IsZero() {
		t.Fatalf("initial publish did not land: %+v", entry)
	}

	for i := 2; i <= 5; i++ {
		if res := h.reconcile(t); res.RequeueAfter != storageProbeInterval {
			t.Errorf("pass %d: requeue = %v, want %v", i, res.RequeueAfter, storageProbeInterval)
		}
	}
	if h.counted.statusPatches != 1 {
		t.Errorf("steady state wrote %d status patches, want 1 (KSA-23: unchanged content must not write)",
			h.counted.statusPatches)
	}
	if h.probes != 5 {
		t.Errorf("probes = %d, want 5 (one per pass)", h.probes)
	}
	t.Logf("KSA-23 counters: 5 passes over an unchanged probe -> API writes=%d, host probes=%d",
		h.counted.statusPatches, h.probes)
}

// (b) Content changes must still get published - including a probe
// turning to error and back - and the pass after a change settles
// back to zero writes.
func TestStorageProbeWritesOnContentChange(t *testing.T) {
	h := newProbeHarness(t)
	h.reconcile(t)

	h.facts.VgSizeBytes = 1 << 30
	h.facts.DeviceVGs = []v1alpha1.DeviceVG{{WWID: "ww-a", VgName: "kubusan-vg"}}
	h.reconcile(t)
	if h.counted.statusPatches != 2 {
		t.Fatalf("content change wrote %d patches, want 2", h.counted.statusPatches)
	}
	entry := h.self(t)
	if entry.VgSizeBytes != 1<<30 || len(entry.DeviceVGs) != 1 || entry.DeviceVGs[0].VgName != "kubusan-vg" {
		t.Errorf("changed content did not land: %+v", entry)
	}
	h.reconcile(t)
	if h.counted.statusPatches != 2 {
		t.Errorf("after settling, pass wrote %d patches, want 2 (no more)", h.counted.statusPatches)
	}

	// A probe failure is content: it must reach status despite the
	// suppression, and recovering from it as well.
	h.err = errors.New("lvm daemon not answering")
	h.reconcile(t)
	if h.counted.statusPatches != 3 {
		t.Fatalf("probe failure wrote %d patches, want 3", h.counted.statusPatches)
	}
	if entry := h.self(t); entry.Error == "" {
		t.Errorf("probe failure did not land in Error: %+v", entry)
	}
	h.err = nil
	h.reconcile(t)
	if h.counted.statusPatches != 4 {
		t.Fatalf("probe recovery wrote %d patches, want 4", h.counted.statusPatches)
	}
	if entry := h.self(t); entry.Error != "" {
		t.Errorf("recovered probe must clear Error, got %+v", entry)
	}
}

// (c) The heartbeat: unchanged content renews the timestamp EARLIEST
// after storageStatusHeartbeat - before the threshold the entry is
// left alone (that is the write suppression), once past it the entry
// is re-published so the cluster controller's freshness window keeps
// counting this node.
func TestStorageProbeHeartbeatOnlyAfterThreshold(t *testing.T) {
	seedAt := func(age time.Duration) []v1alpha1.NodeStorageState {
		seed := newProbeHarness(t).facts // same content the harness probe answers
		seed.Name = "node-a"
		seed.ObservedAt = metav1.NewTime(time.Now().Add(-age))
		return []v1alpha1.NodeStorageState{seed}
	}

	// Age 90 s < heartbeat (120 s): nothing to publish, nothing to
	// refresh yet.
	h := newProbeHarness(t, seedAt(90*time.Second)...)
	if res := h.reconcile(t); res.RequeueAfter != storageProbeInterval {
		t.Errorf("requeue = %v, want %v", res.RequeueAfter, storageProbeInterval)
	}
	if h.counted.statusPatches != 0 {
		t.Errorf("entry aged 90s with unchanged content: %d writes, want 0", h.counted.statusPatches)
	}

	// Past the heartbeat threshold: timestamp-only refresh, content
	// preserved.
	seeded := seedAt(storageStatusHeartbeat + 10*time.Second)
	h = newProbeHarness(t, seeded...)
	h.reconcile(t)
	if h.counted.statusPatches != 1 {
		t.Fatalf("entry past the heartbeat threshold: %d writes, want 1", h.counted.statusPatches)
	}
	entry := h.self(t)
	if !entry.ObservedAt.After(seeded[0].ObservedAt.Time) {
		t.Errorf("heartbeat must renew ObservedAt: got %v, seed was %v",
			entry.ObservedAt, seeded[0].ObservedAt)
	}
	if !entry.VgVisible || entry.VgSizeBytes != 0 || len(entry.DeviceWWIDs) != 1 {
		t.Errorf("heartbeat must preserve the probed content: %+v", entry)
	}
}

// The watch half of KSA-23: status writes - this node's own applies,
// the other nodes' entries, the cluster controller's aggregation -
// keep metadata.generation unchanged and must not wake the probe,
// while spec edits (and creation, so a new CR is picked up) still
// wake it immediately instead of waiting for the 60s requeue.  Pins
// exactly the predicate production wires.
func TestStorageProbeWatchPredicateIsGenerationGated(t *testing.T) {
	p := storageProbeWatchPredicate()
	at := func(gen int64) client.Object {
		cr := &v1alpha1.KubuSanStorage{}
		cr.Name = "wizard"
		cr.Namespace = config.Namespace
		cr.Generation = gen
		return cr
	}

	if p.Update(event.UpdateEvent{ObjectOld: at(2), ObjectNew: at(2)}) {
		t.Error("status-only write (generation unchanged) must not wake the probe - that is the self-retrigger loop")
	}
	if !p.Update(event.UpdateEvent{ObjectOld: at(2), ObjectNew: at(3)}) {
		t.Error("spec change (generation bump) must wake the probe immediately")
	}
	if !p.Create(event.CreateEvent{Object: at(1)}) {
		t.Error("creation of a CR must wake the probe")
	}
	if !p.Delete(event.DeleteEvent{Object: at(3)}) {
		t.Error("deletion must wake the probe (the NotFound pass requeues on its own)")
	}
}

// Issue #652: the probe samples this node's write rate and publishes
// the quantized reading into its own status.nodes entry - the bus the
// leader's CSI admission reads.  A cold recorder (unknown rate)
// publishes nothing extra, and once the reading settles the entry
// stops changing again (the KSA-23 suppression survives the new
// field for idle nodes).
func TestStorageProbePublishesWriteRate(t *testing.T) {
	h := newProbeHarness(t)
	e := newRateEnv(t, "/dev/sdb")
	e.set(map[string]uint64{"sdb": 0})
	h.r.writeRates = e.rec

	// Pass 1: cold-start recorder -> unknown -> the field stays 0.
	h.reconcile(t)
	entry := h.self(t)
	if entry == nil || entry.VgWriteRateBytesPerSec != 0 {
		t.Fatalf("cold recorder must publish 0, entry=%+v", entry)
	}

	// Pass 2 after the window fills: 3400 MiB over 3 min = 18.9 MiB/s,
	// quantized to 19 MiB/s.
	// (Fake-client quirk to work around: the SSA status apply below also
	// owns the typed object's zero spec there, so spec.vgName is gone on
	// the pass-2 read-back - a real API server scopes status applies to
	// the status path. Re-arm the spec on the uncounted client.)
	restoreSpec(t, h)
	e.advance(3 * time.Minute)
	e.set(map[string]uint64{"sdb": 3400 * uint64(rateMiB)})
	h.reconcile(t)
	entry = h.self(t)
	if want := int64(19 << 20); entry.VgWriteRateBytesPerSec != want {
		t.Fatalf("published rate = %d, want %d", entry.VgWriteRateBytesPerSec, want)
	}

	// Pass 3 at the same pace: quantized content is byte-identical, so
	// the suppression keeps it at zero writes (heartbeat-windowed).
	restoreSpec(t, h)
	before := h.counted.statusPatches
	h.reconcile(t)
	if h.counted.statusPatches != before {
		t.Errorf("unchanged quantized rate wrote %d extra patches, want 0",
			h.counted.statusPatches-before)
	}
}

// restoreSpec re-sets spec.vgName on the probe harness CR (see
// TestStorageProbePublishesWriteRate for why the fake client needs
// this between passes).
func restoreSpec(t *testing.T, h *probeHarness) {
	t.Helper()
	var cr v1alpha1.KubuSanStorage
	if err := h.api.Get(context.Background(), client.ObjectKeyFromObject(h.cr), &cr); err != nil {
		t.Fatal(err)
	}
	cr.Spec.VgName = h.cr.Spec.VgName
	if err := h.api.Update(context.Background(), &cr); err != nil {
		t.Fatal(err)
	}
}
