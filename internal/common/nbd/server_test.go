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

// The duplicate-guard hardening pins.  Today q-s-d is restarted in lockstep
// with the
// manager pod (verified on lab3: process kills take the daemon with
// it), so the in-memory export map starting empty is correct on the
// deployed architecture.  These tests pin the defensive trio that
// keeps the code safe even if the daemon is ever decoupled from the
// pod: startup rebuild from query-named-block-nodes/query-block-exports,
// the duplicate-node filename verification, and deterministic node
// names.
//
// A lesson, encoded in the fake below: the original fake answered
// query-block with a fabricated shape (top-level node-name plus
// inserted.filename).  The real qemu-storage-daemon answers
// query-block with an EMPTY list -- it has no block backends at all,
// only named nodes -- so the fake kept the code green while
// production idempotent replays failed forever.  The fake now only
// speaks captured real replies.

// qsd10NamedNodesEntry is the VERBATIM reply of a real
// qemu-storage-daemon 10.2.2 (qemu-10.2.2-1.fc44) inside
// {"return": [...]} to {"execute": "query-named-block-nodes"} with one
// node added via blockdev-add (cache.direct, aio native) and exported
// over NBD.  Captured live on the dev host with:
//
//	qemu-storage-daemon --chardev socket,id=ch0,path=...,server=on,wait=off \
//	  --monitor chardev=ch0,mode=control --nbd-server addr.type=unix,...
//
// __NODE__ / __FILE__ are substituted per node.  The capture used the
// "file" driver because the CI container offers no block device
// (/dev/loop-control is absent); the entry shape is the QAPI
// BlockDeviceInfo struct and independent of the driver -- the only
// host_device difference is "drv":"host_device".
const qsd10NamedNodesEntry = `{"iops_rd": 0, "detect_zeroes": "off", "active": true, "image": {"limits": {"request-alignment": 4096, "min-mem-alignment": 4096, "opt-mem-alignment": 4096, "max-iov": 1024}, "virtual-size": 1048576, "filename": "__FILE__", "format": "file", "actual-size": 1048576, "format-specific": {"type": "file", "data": {}}, "dirty-flag": false}, "iops_wr": 0, "ro": false, "children": [], "node-name": "__NODE__", "backing_file_depth": 0, "drv": "file", "iops": 0, "bps_wr": 0, "write_threshold": 0, "encrypted": false, "bps": 0, "bps_rd": 0, "cache": {"no-flush": false, "direct": true, "writeback": true}, "file": "__FILE__"}`

// fakeQmp is a scripted stand-in for the qemu-storage-daemon QMP
// socket: it answers the read commands with the real wire format above
// and records what the export lifecycle sends.
type fakeQmp struct {
	nodes   map[string]string // node name -> backing filename (query-named-block-nodes)
	exports []blockExportInfo // query-block-exports

	// blockdevAddErr, when set, is returned by every blockdev-add.
	blockdevAddErr error

	// recorded mutations and traffic
	blockdevAdds   int
	addedExports   []string // ids passed to block-export-add
	queryBlockReqs int      // query-block requests seen; a real q-s-d answers []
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
		return []byte(`{"return": [` + joinExports(f.exports) + `]}`), nil
	case strings.Contains(s, "query-named-block-nodes"):
		entries := make([]string, 0, len(f.nodes))
		for name, file := range f.nodes {
			entries = append(entries, strings.NewReplacer(
				"__NODE__", name, "__FILE__", file,
			).Replace(qsd10NamedNodesEntry))
		}
		return []byte(`{"return": [` + strings.Join(entries, ", ") + `]}`), nil
	case strings.Contains(s, "query-block"):
		// Exactly what a real qemu-storage-daemon answers: no block
		// backends exist, even with live blockdev-add nodes.
		f.queryBlockReqs++
		return []byte(`{"return": []}`), nil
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
		for _, e := range f.exports {
			if e.Id == req.Arguments.Id {
				// Real q-s-d error text, e.g. after a manager
				// restart replaying a surviving export.
				return nil, fmt.Errorf("Export id '%s' is already in use", req.Arguments.Id)
			}
		}
		f.addedExports = append(f.addedExports, req.Arguments.Id)
		return []byte(`{"return": {}}`), nil
	}
	return nil, fmt.Errorf("unexpected QMP command: %s", s)
}

// joinExports renders exports in the real query-block-exports reply
// shape captured from q-s-d 10.2.2:
// {"node-name": ..., "shutting-down": false, "type": "nbd", "id": ...}.
func joinExports(exports []blockExportInfo) string {
	parts := make([]string, 0, len(exports))
	for _, e := range exports {
		parts = append(parts, fmt.Sprintf(
			`{"node-name": %q, "shutting-down": %t, "type": %q, "id": %q}`,
			e.NodeName, e.ShuttingDown, e.Type, e.Id))
	}
	return strings.Join(parts, ", ")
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

// End-to-end: the manager process restarts while q-s-d survives
// with our node AND export under our deterministic names.  The
// replay must succeed: syncBlockdevState adopts the surviving export
// (only query-named-block-nodes lists the node; query-block returns
// []) and BlockdevAdd's duplicate guard verifies the backing file from
// the real reply shape.  With the old query-block code this failed
// forever -- that was the bug.
func TestStartExportReplayAfterManagerRestart(t *testing.T) {
	resetBlockdevs(t)
	const export = "pvc-replay"
	name := qmpNodeName(export)
	path := "/dev/kubusan/upper-" + export

	f := &fakeQmp{
		// Surviving daemon state from the previous manager
		// incarnation, answering in the real q-s-d 10.x shape.
		nodes: map[string]string{name: path},
		exports: []blockExportInfo{
			{Id: "export-" + export, Type: "nbd", NodeName: name},
		},
		// Real q-s-d 10.2.2 duplicate error text (transcript).
		blockdevAddErr: fmt.Errorf("Duplicate nodes with node-name='%s'", name),
	}
	useFakeQmp(t, f)

	uri, err := StartExport(context.Background(), export, path)
	if err != nil {
		t.Fatalf("replaying a surviving export must succeed, got: %v", err)
	}
	if !strings.HasSuffix(uri, "/"+export) {
		t.Errorf("uri %q does not carry the export", uri)
	}
	if f.queryBlockReqs != 0 {
		t.Errorf("lifecycle queried query-block %d times; q-s-d answers [] there, only query-named-block-nodes lists blockdev-add nodes", f.queryBlockReqs)
	}
	blockdevs.Lock()
	defer blockdevs.Unlock()
	if got := blockdevs.m[export]; got != name {
		t.Errorf("replay did not adopt the surviving node: blockdevs.m[%q] = %q, want %q", export, got, name)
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
		blockdevAddErr: fmt.Errorf("Duplicate nodes with node-name='%s'", name),
	}
	q := &qemuStorageDaemonMonitor{monitor: f}

	if err := q.BlockdevAdd(context.Background(), name, path); err != nil {
		t.Fatalf("duplicate pointing at the same file must succeed: %v", err)
	}
	if f.queryBlockReqs != 0 {
		t.Errorf("verification used query-block (%d requests), which a real q-s-d answers empty; must use query-named-block-nodes", f.queryBlockReqs)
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
		blockdevAddErr: fmt.Errorf("Duplicate nodes with node-name='%s'", name),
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

// Duplicate guard fired but query-named-block-nodes cannot confirm the
// node (gone in a race, or a daemon that will not answer):
// unverifiable means never exported.
func TestBlockdevAddDuplicateUnverifiableRejected(t *testing.T) {
	const export = "pvc-race"
	name := qmpNodeName(export)
	f := &fakeQmp{
		nodes:          map[string]string{},
		blockdevAddErr: fmt.Errorf("Duplicate nodes with node-name='%s'", name),
	}
	q := &qemuStorageDaemonMonitor{monitor: f}

	if err := q.BlockdevAdd(context.Background(), name, "/dev/kubusan/upper-"+export); err == nil {
		t.Fatal("expected a hard error when query-named-block-nodes cannot verify the duplicate node")
	}
}

// Parser pin: QueryNamedBlockNodes must read the REAL 10.x reply
// shape (top-level node-name/file) and honour the documented fallback
// order (BlockDeviceInfo.file, then ImageInfo.filename).
func TestQueryNamedBlockNodesRealShape(t *testing.T) {
	const name = "nbd-live00000000000"
	const file = "/dev/kubusan/upper-pvc-one"

	// (a) verbatim transcript entry: both file fields present.
	f := &fakeQmp{nodes: map[string]string{name: file}}
	nodes, err := (&qemuStorageDaemonMonitor{monitor: f}).QueryNamedBlockNodes(context.Background())
	if err != nil {
		t.Fatalf("QueryNamedBlockNodes: %v", err)
	}
	if got := nodes[name]; got != file {
		t.Errorf("nodes[%q] = %q, want %q", name, got, file)
	}

	// (b) node without the top-level file field: falls back to
	// image.filename.
	q := &qemuStorageDaemonMonitor{monitor: replyOnce{
		`{"return": [{"node-name": "n-x", "drv": "file", "image": {"filename": "/dev/fallback"}}]}`,
	}}
	nodes, err = q.QueryNamedBlockNodes(context.Background())
	if err != nil {
		t.Fatalf("QueryNamedBlockNodes fallback: %v", err)
	}
	if got := nodes["n-x"]; got != "/dev/fallback" {
		t.Errorf("fallback order broken: nodes[n-x] = %q, want %q", got, "/dev/fallback")
	}
}

// replyOnce answers every command with one canned reply.
type replyOnce struct{ reply string }

func (r replyOnce) Connect() error    { return nil }
func (r replyOnce) Disconnect() error { return nil }
func (r replyOnce) Events(context.Context) (<-chan qmp.Event, error) {
	return nil, errors.New("no events")
}
func (r replyOnce) Run([]byte) ([]byte, error) { return []byte(r.reply), nil }
