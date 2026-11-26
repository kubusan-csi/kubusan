// SPDX-License-Identifier: Apache-2.0

// Tests for issue #86 on the volume-node side: when the NbdExport CR
// disappears while this node still holds a client connection to that
// export (the server tore it down under us), reconcileThinNBDCleanup must
// actively release the dead device instead of just forgetting the name.
// Reuses the handoff test helpers (same package).

package node

import (
	"context"
	"strings"
	"testing"

	"k8s.io/client-go/tools/record"

	"kubusan.io/kubusan/internal/common/nbd"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// TestGoneExportReleasesStaleClientConnection: node-a is an NBD client of
// an export whose CR gets deleted out from under it (drain-timeout /
// owner-churn teardown).  The reconcile that observes NotFound must
// disconnect the still-bound device (nbd-client --disconnect) and clear
// status.NBDExport -- before the fix it just cleared the name and the
// kernel device stayed bound to the dead export forever.
func TestGoneExportReleasesStaleClientConnection(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "")
	fake.Add("lvm", 0, "")
	fake.Add("cat", 0, "nbd://10.0.0.9/vol86-gone") // backend identity
	fake.Add("nbd-client", 0, "Connected /dev/nbd0")

	exportName := hNodeB + "-thin-vol86-gone"
	c := handoffClient(
		newHandoffVolume("vol86-gone", exportName, []string{hNodeA}, []string{hNodeA}),
		newHandoffPool("vol86-gone", hNodeB),
		newHandoffExport(exportName, "vol86-gone", hNodeB, []string{hNodeA}),
	)

	// Establish the client connection the way the attach flow does.
	export := getHandoffExport(t, c, exportName)
	if _, err := nbd.ConnectClient(context.Background(), c, export); err != nil {
		t.Fatalf("seed connection: %v", err)
	}

	// The export host tears the export (and CR) down under us.
	if err := c.Delete(context.Background(), export); err != nil {
		t.Fatal(err)
	}

	rec := record.NewFakeRecorder(32)
	if err := reconcileVolumeNode(t, c, rec, "vol86-gone"); err != nil {
		t.Fatalf("reconcile after export vanished: %v", err)
	}

	calls := joinHandoffCalls(fake, "nbd-client")
	if !strings.Contains(calls, "--disconnect /dev/nbd0") {
		t.Errorf("stale connection to the deleted export must be disconnected, nbd-client calls:\n%s", calls)
	}
	if v := getHandoffVolume(t, c, "vol86-gone"); v.Status.NBDExport != "" {
		t.Errorf("status.NBDExport = %q, want cleared", v.Status.NBDExport)
	}
}

// TestGoneExportWithoutConnectionIsQuiet: the same NotFound reconcile on a
// node that never connected (or already released) must not touch any host
// device or disconnect anything -- no connection, no teardown (issue #59:
// reality-driven, never tear down what is not there).
func TestGoneExportWithoutConnectionIsQuiet(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "")
	fake.Add("lvm", 0, "")
	fake.Add("cat", 0, "")
	fake.Add("nbd-client", 0, "")

	exportName := hNodeB + "-thin-vol86-clean"
	c := handoffClient(
		newHandoffVolume("vol86-clean", exportName, []string{hNodeA}, []string{hNodeA}),
		newHandoffPool("vol86-clean", hNodeB),
	)

	rec := record.NewFakeRecorder(32)
	if err := reconcileVolumeNode(t, c, rec, "vol86-clean"); err != nil {
		t.Fatalf("reconcile with missing export: %v", err)
	}
	if calls := joinHandoffCalls(fake, "nbd-client"); calls != "" {
		t.Errorf("no connection was held; nbd-client must not run:\n%s", calls)
	}
	if v := getHandoffVolume(t, c, "vol86-clean"); v.Status.NBDExport != "" {
		t.Errorf("status.NBDExport = %q, want cleared", v.Status.NBDExport)
	}
}
