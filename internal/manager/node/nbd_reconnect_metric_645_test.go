// SPDX-License-Identifier: Apache-2.0

// Issue #645: KubuSanNBDClientReconnects must count the recovery route
// itself.  Before the fix the counter incremented only inside
// nbd.ConnectClient's attach probe of a dead-but-still-cached
// connection, while the product's actual self-heal runs through
// reconcileThinNBDCleanup: the reconcile health check (CheckClient)
// proves the transport dead, releases the device, and the attach flow
// reconnects fresh within the same pass -- without the probe ever
// seeing the cache entry (live evidence: alert-fire demo, R2 counter
// MISSING across five provocations).  These tests pin the release-time
// increment on that route, exactly once per dead connection, and pin
// that transition disconnects (drain) are NOT counted.

package node

import (
	"context"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/nbd"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// nbdMetricRows reads every NBD metric series through a private
// registry (the collectors are package globals; the counters only
// exist after their first increment, so a missing row means "never
// counted").  Keys are "<metric>|<label>=<value>,..." (labels sorted),
// mirroring the other metrics self-tests.
func nbdMetricRows(t *testing.T) map[string]float64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	for _, c := range nbd.MetricsCollectors() {
		if err := reg.Register(c); err != nil {
			t.Fatal(err)
		}
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			lb := make([]string, 0, len(m.GetLabel()))
			for _, l := range m.GetLabel() {
				lb = append(lb, l.GetName()+"="+l.GetValue())
			}
			sort.Strings(lb)
			key := f.GetName() + "|" + strings.Join(lb, ",")
			if g := m.GetGauge(); g != nil {
				got[key] = g.GetValue()
				continue
			}
			got[key] = m.GetCounter().GetValue()
		}
	}
	return got
}

// TestDeadSocketRecoveryCountsReconnectMetric walks the full recovery
// route on a pure NBD client node: a live connection whose transport
// died (server dropped it; sysfs still reports the backend identity)
// is proven dead by the reconcile health check, released, and
// re-attached in the same pass.  That physical reconnect must raise
// kubusan_nbd_client_reconnects_total (node label, the series the
// shipped alert aggregates) by exactly 1 -- the release counts, the
// fresh connect that follows adds nothing.
func TestDeadSocketRecoveryCountsReconnectMetric(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "")
	fake.Add("lvm", 0, "")
	fake.Add("nbd-client", 0, "Connected /dev/nbd7")
	fake.Add("blockdev", 0, "104857600") // matches the exported size
	// The dead device still answers its backend identity (the docs/8
	// shape) but every read through it is EIO: definitively dead.
	fake.Add("cat", 0, "nbd://10.0.0.9/vol645-dead")
	fake.AddWithStderr("dd", 1, "", "dd: error reading '/dev/nbd7': Input/output error")

	rec := record.NewFakeRecorder(32)
	exportName := hNodeC + "-thin-vol645-dead"
	c := handoffClient(
		// node-b holds activation; this node (node-a) is a pure
		// NBD client of the export served by node-c.
		newHandoffVolume("vol645-dead", exportName, []string{hNodeB, hNodeA}, []string{hNodeA}),
		newHandoffPool("vol645-dead", hNodeC),
		newHandoffExport(exportName, "vol645-dead", hNodeC, []string{hNodeA}),
	)

	// Establish the connection the way the attach flow does; the
	// transport dies afterwards (the persistent EIO dd above models
	// the server having dropped it).
	export := getHandoffExport(t, c, exportName)
	if _, err := nbd.ConnectClient(context.Background(), c, export); err != nil {
		t.Fatalf("seed connection: %v", err)
	}

	const row = `kubusan_nbd_client_reconnects_total|node=node-a`
	before := nbdMetricRows(t)[row] // missing row reads as 0

	if err := reconcileVolumeNode(t, c, rec, "vol645-dead"); err != nil {
		t.Fatalf("reconcile over a dead transport: %v", err)
	}

	got := nbdMetricRows(t)
	if got[row] != before+1 {
		t.Errorf("reconnect counter = %v, want exactly %v (one increment per physical reconnect; all rows: %v)",
			got[row], before+1, got)
	}

	// The increment must reflect a completed self-heal, not just a
	// release: the dead device was disconnected AND a fresh connection
	// to the same export stands again, registered as its client.
	calls := joinHandoffCalls(fake, "nbd-client")
	if !strings.Contains(calls, "--disconnect /dev/nbd7") {
		t.Errorf("the dead device was never released, nbd-client calls:\n%s", calls)
	}
	if conns := reconnectConnects(calls); len(conns) == 0 {
		t.Errorf("no fresh connect onto the export after the release, nbd-client calls:\n%s", calls)
	}
	if export := getHandoffExport(t, c, exportName); !slices.Contains(export.Spec.Clients, hNodeA) {
		t.Errorf("reconnected client not registered on the export: %v", export.Spec.Clients)
	}
	if dm := joinHandoffCalls(fake, "dmsetup"); !strings.Contains(dm, "resume") {
		t.Errorf("the consumer stack was never resumed onto the reconnected device:\n%s", dm)
	}
}

// TestDrainDisconnectDoesNotCountReconnect: a drain demands
// disconnection WITHOUT a transport probe (issue #60 semantics).  That
// is a planned transition, not the docs/8 dead-socket state the
// KubuSanNBDClientReconnects alert describes, so the release must not
// touch the counter.
func TestDrainDisconnectDoesNotCountReconnect(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "")
	fake.Add("lvm", 0, "")
	fake.Add("nbd-client", 0, "Connected /dev/nbd7")
	fake.Add("blockdev", 0, "104857600")
	fake.Add("cat", 0, "nbd://10.0.0.9/vol645-drain")
	fake.Add("dd", 0, "4096 bytes copied") // transport alive

	rec := record.NewFakeRecorder(32)
	exportName := hNodeC + "-thin-vol645-drain"
	c := handoffClient(
		newHandoffVolume("vol645-drain", exportName, []string{hNodeB, hNodeA}, []string{hNodeA}),
		newHandoffPool("vol645-drain", hNodeC),
		newHandoffExport(exportName, "vol645-drain", hNodeC, []string{hNodeA}),
	)
	export := getHandoffExport(t, c, exportName)
	if _, err := nbd.ConnectClient(context.Background(), c, export); err != nil {
		t.Fatalf("seed connection: %v", err)
	}

	// The export host requests the activation-handoff drain.
	export = getHandoffExport(t, c, exportName)
	meta.SetStatusCondition(&export.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.NBDExportConditionDraining,
		Status:             metav1.ConditionTrue,
		Reason:             "ActivationHandoff",
		LastTransitionTime: metav1.Now(),
	})
	if err := c.Status().Update(context.Background(), export); err != nil {
		t.Fatal(err)
	}

	const row = `kubusan_nbd_client_reconnects_total|node=node-a`
	before := nbdMetricRows(t)[row]

	if err := reconcileVolumeNode(t, c, rec, "vol645-drain"); err != nil {
		t.Fatalf("reconcile over a draining export: %v", err)
	}

	if got := nbdMetricRows(t)[row]; got != before {
		t.Errorf("a drain disconnect must not count as a reconnect, counter went %v -> %v", before, got)
	}
	if calls := joinHandoffCalls(fake, "nbd-client"); !strings.Contains(calls, "--disconnect") {
		t.Errorf("the drain disconnect itself must still happen, nbd-client calls:\n%s", calls)
	}
}

// reconnectConnects returns the nbd-client invocations that are fresh
// connects (no --disconnect flag), i.e. the re-attach itself.
func reconnectConnects(calls string) []string {
	var conns []string
	for _, line := range strings.Split(calls, "\n") {
		if line != "" && !strings.Contains(line, "--disconnect") {
			conns = append(conns, line)
		}
	}
	return conns
}
