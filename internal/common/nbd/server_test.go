// SPDX-License-Identifier: Apache-2.0

package nbd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/digitalocean/go-qemu/qmp"
)

// K2 hardening pins.  Today q-s-d is restarted in lockstep with the
// manager pod (verified on lab3: process kills take the daemon with
// it), so the in-memory export map starting empty is correct on the
// deployed architecture.  These tests pin the defensive trio that
// keeps the code safe even if the daemon is ever decoupled from the
// pod: startup rebuild from query-block/query-block-exports, the
// duplicate-node filename verification, and deterministic node names.

// fakeQmp is a scripted stand-in for the qemu-storage-daemon QMP
// socket: it answers the read commands from in-memory state and
// records what the export lifecycle sends.
type fakeQmp struct {
	nodes   map[string]string // node name -> backing filename (query-block)
	exports []blockExportInfo // query-block-exports

	// blockdevAddErr, when set, is returned by every blockdev-add.
	blockdevAddErr error

	// recorded mutations
	blockdevAdds int
	addedExports []string // ids passed to block-export-add
}

var _ qmp.Monitor = (*fakeQmp)(nil)

func (f *fakeQmp) Connect() error    { return nil }
func (f *fakeQmp) Disconnect() error { return nil }

func (f *fakeQmp) Events(context.Context) (<-chan qmp.Event, error) {
	return nil, errors.New("fake QMP does not stream events")
}

func (f *fakeQmp) Run(cmd []byte) ([]byte, error) {
	s := string(cmd)
	switch {
	case strings.Contains(s, "query-block-exports"):
		return json.Marshal(map[string]any{"return": f.exports})
	case strings.Contains(s, "query-block"):
		nodes := make([]blockNodeInfo, 0, len(f.nodes))
		for name, file := range f.nodes {
			n := blockNodeInfo{NodeName: name}
			n.Inserted.Filename = file
			nodes = append(nodes, n)
		}
		return json.Marshal(map[string]any{"return": nodes})
	case strings.Contains(s, "blockdev-add"):
		f.blockdevAdds++
		if f.blockdevAddErr != nil {
			return nil, f.blockdevAddErr
		}
		var req struct {
			Arguments struct {
				NodeName string `json:"node-name"`
				Filename string `json:"filename"`
			} `json:"arguments"`
		}
		if err := json.Unmarshal(cmd, &req); err != nil {
			return nil, err
		}
		f.nodes[req.Arguments.NodeName] = req.Arguments.Filename
		return []byte(`{"return": {}}`), nil
	case strings.Contains(s, "block-export-add"):
		var req struct {
			Arguments struct {
				Id string `json:"id"`
			} `json:"arguments"`
		}
		if err := json.Unmarshal(cmd, &req); err != nil {
			return nil, err
		}
		f.addedExports = append(f.addedExports, req.Arguments.Id)
		return []byte(`{"return": {}}`), nil
	}
	return nil, fmt.Errorf("unexpected QMP command: %s", s)
}

// useFakeQmp routes all QMP connections in the package to f.
func useFakeQmp(t *testing.T, f *fakeQmp) {
	t.Helper()
	old := connectQmp
	connectQmp = func() (*qemuStorageDaemonMonitor, error) {
		return &qemuStorageDaemonMonitor{monitor: f}, nil
	}
	t.Cleanup(func() { connectQmp = old })
}

// resetBlockdevs gives the test an empty export map and restores the
// real one afterwards.
func resetBlockdevs(t *testing.T) {
	t.Helper()
	blockdevs.Lock()
	old := blockdevs.m
	blockdevs.m = map[string]string{}
	blockdevs.Unlock()
	t.Cleanup(func() {
		blockdevs.Lock()
		blockdevs.m = old
		blockdevs.Unlock()
	})
}

func TestQmpNodeNameDeterministic(t *testing.T) {
	const longPvc = "pvc-0123456789abcdef0123456789abcdef0123456789abcdef-extra"

	name := qmpNodeName(longPvc)
	if got := qmpNodeName(longPvc); got != name {
		t.Fatalf("qmpNodeName is not deterministic: %q vs %q", name, got)
	}
	if !strings.HasPrefix(name, qmpNodeNamePrefix) {
		t.Errorf("name %q lacks prefix %q", name, qmpNodeNamePrefix)
	}
	// QEMU's node-name limit is 32 bytes; even a 40+-char pvc- export
	// name must map well below it.
	if len(name) > 32 {
		t.Errorf("name %q (%d bytes) exceeds QEMU's 32-byte node-name limit", name, len(name))
	}
	if qmpNodeName("pvc-a") == qmpNodeName("pvc-b") {
		t.Error("distinct exports must not share a node name")
	}
}

func TestSyncBlockdevStateRebuildsFromDaemon(t *testing.T) {
	resetBlockdevs(t)
	ctx := context.Background()

	const liveNode = "nbd-live00000000000"
	f := &fakeQmp{
		nodes: map[string]string{
			liveNode: "/dev/kubusan/upper-pvc-one",
		},
		exports: []blockExportInfo{
			{Id: "export-pvc-one", Type: "nbd", NodeName: liveNode},
			// Export whose node vanished: must not be adopted.
			{Id: "export-pvc-gone", Type: "nbd", NodeName: "nbd-gone00000000000"},
			// Foreign export with an unknown id scheme: must be left alone.
			{Id: "something-else", Type: "nbd", NodeName: liveNode},
			// Export already being torn down: must not be adopted.
			{Id: "export-pvc-shutdown", Type: "nbd", NodeName: liveNode, ShuttingDown: true},
		},
	}

	if err := syncBlockdevState(ctx, &qemuStorageDaemonMonitor{monitor: f}); err != nil {
		t.Fatalf("syncBlockdevState: %v", err)
	}
	blockdevs.Lock()
	defer blockdevs.Unlock()
	if got := blockdevs.m["pvc-one"]; got != liveNode {
		t.Errorf("blockdevs.m[pvc-one] = %q, want %q", got, liveNode)
	}
	if len(blockdevs.m) != 1 {
		t.Errorf("blockdevs.m = %v, want only the live non-foreign export", blockdevs.m)
	}
}

func TestSyncServerStateStartup(t *testing.T) {
	resetBlockdevs(t)
	useFakeQmp(t, &fakeQmp{
		nodes: map[string]string{"nbd-abc000000000000": "/dev/kubusan/upper-pvc-start"},
		exports: []blockExportInfo{
			{Id: "export-pvc-start", Type: "nbd", NodeName: "nbd-abc000000000000"},
		},
	})

	if err := syncServerState(context.Background()); err != nil {
		t.Fatalf("syncServerState: %v", err)
	}
	blockdevs.Lock()
	defer blockdevs.Unlock()
	if _, ok := blockdevs.m["pvc-start"]; !ok {
		t.Errorf("startup rebuild did not adopt pvc-start: %v", blockdevs.m)
	}
}

func TestStartExportFresh(t *testing.T) {
	resetBlockdevs(t)
	f := &fakeQmp{nodes: map[string]string{}}
	useFakeQmp(t, f)

	uri, err := StartExport(context.Background(), "pvc-fresh", "/dev/kubusan/upper-pvc-fresh")
	if err != nil {
		t.Fatalf("StartExport: %v", err)
	}
	if !strings.HasSuffix(uri, "/pvc-fresh") {
		t.Errorf("uri %q does not carry the export", uri)
	}
	if f.blockdevAdds != 1 {
		t.Errorf("blockdev-add sent %d times, want 1", f.blockdevAdds)
	}
	if len(f.addedExports) != 1 || f.addedExports[0] != "export-pvc-fresh" {
		t.Errorf("block-export-add ids = %v, want [export-pvc-fresh]", f.addedExports)
	}
	blockdevs.Lock()
	defer blockdevs.Unlock()
	if got := blockdevs.m["pvc-fresh"]; got != qmpNodeName("pvc-fresh") {
		t.Errorf("blockdevs.m[pvc-fresh] = %q, want %q", got, qmpNodeName("pvc-fresh"))
	}
}

// The duplicate guard on a node that really is ours (same intended
// backing file) is idempotent success, and the export proceeds.
func TestBlockdevAddDuplicateSameFileAccepted(t *testing.T) {
	const export = "pvc-retry"
	name := qmpNodeName(export)
	path := "/dev/kubusan/upper-" + export
	f := &fakeQmp{
		nodes:          map[string]string{name: path}, // survived from "before"
		blockdevAddErr: fmt.Errorf(`Duplicate nodes with node-name '%s'.`, name),
	}
	q := &qemuStorageDaemonMonitor{monitor: f}

	if err := q.BlockdevAdd(context.Background(), name, path); err != nil {
		t.Fatalf("duplicate pointing at the same file must succeed: %v", err)
	}
}

// The duplicate guard on a node pointing at a DIFFERENT file is a
// stale export under our deterministic name: hard error, and the
// export must never be served.
func TestBlockdevAddDuplicateOtherFileRejected(t *testing.T) {
	resetBlockdevs(t)
	const export = "pvc-stale"
	name := qmpNodeName(export)
	f := &fakeQmp{
		// A stale LV sits under the name this export would use.
		nodes:          map[string]string{name: "/dev/kubusan/upper-pvc-somebody-elses"},
		blockdevAddErr: fmt.Errorf(`Duplicate nodes with node-name '%s'.`, name),
	}
	useFakeQmp(t, f)

	_, err := StartExport(context.Background(), export, "/dev/kubusan/upper-"+export)
	if err == nil {
		t.Fatal("expected a hard error for a duplicate node with a foreign backing file")
	}
	if !strings.Contains(err.Error(), "stale") {
		t.Errorf("error %q should explain the stale-device refusal", err)
	}
	if len(f.addedExports) != 0 {
		t.Errorf("block-export-add was sent (%v) despite the mismatch; refusing to serve a stale device is the point", f.addedExports)
	}
}

// Duplicate guard fired but query-block cannot confirm the node (gone
// in a race, or a daemon that will not answer): unverifiable means
// never exported.
func TestBlockdevAddDuplicateUnverifiableRejected(t *testing.T) {
	const export = "pvc-race"
	name := qmpNodeName(export)
	f := &fakeQmp{
		nodes:          map[string]string{},
		blockdevAddErr: fmt.Errorf(`Duplicate nodes with node-name '%s'.`, name),
	}
	q := &qemuStorageDaemonMonitor{monitor: f}

	if err := q.BlockdevAdd(context.Background(), name, "/dev/kubusan/upper-"+export); err == nil {
		t.Fatal("expected a hard error when query-block cannot verify the duplicate node")
	}
}
