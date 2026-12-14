// SPDX-License-Identifier: Apache-2.0

package nbd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Tests for the issue #321 (KSA-32) deadline wrapper.  Unlike the
// in-process fakeQmp, these run against a stub qemu-storage-daemon on
// a REAL unix socket so the vendored qmp.SocketMonitor -- banner read,
// stream read, Disconnect semantics -- is exercised exactly as
// production uses it, including the wedges (accept, greet, then never
// answer) that motivated the fix.  Every test runs on a short clock
// (see withQmpCommandTimeout) and asserts a wall-clock bound, so a
// regression that re-introduces the unbounded block turns the test
// red instead of hanging CI until the package timeout.

// stubBehavior scripts one deviation from "answer normally": match is
// a substring of the raw command.
type stubBehavior struct {
	match      string
	delay      time.Duration // answer this late
	silent     bool          // apply state changes, then NEVER answer
	closeAfter bool          // hang up right after the reply
	noOp       bool          // apply NOTHING (the command is lost)
	once       bool
	fired      bool
}

// stubQmp is a stand-in qemu-storage-daemon: it greets, handshakes,
// mutates scripted backend state (surviving across connections, like
// a real daemon does) and can be scripted to wedge, answer late or
// hang up -- the exact failure modes of issue #321.
type stubQmp struct {
	path string
	done chan struct{}

	mu         sync.Mutex
	nodes      map[string]string
	exports    []blockExportInfo
	adds       []string // node names of every blockdev-add received
	exportAdds []string // ids of every block-export-add received
	conns      int      // accepted connections
	behaviors  []*stubBehavior
	noGreeting bool // accept, then wedge before the banner
}

func startStubQmp(t *testing.T) *stubQmp {
	t.Helper()
	s := &stubQmp{
		path:  filepath.Join(t.TempDir(), "qmp.sock"),
		nodes: map[string]string{},
		done:  make(chan struct{}),
	}
	l, err := net.Listen("unix", s.path)
	if err != nil {
		t.Fatalf("stub q-s-d listen: %v", err)
	}
	t.Cleanup(func() {
		_ = l.Close()
		close(s.done)
	})
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return // listener closed at test end
			}
			go s.serve(c)
		}
	}()
	return s
}

func (s *stubQmp) behavior(b *stubBehavior) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.behaviors = append(s.behaviors, b)
}

func (s *stubQmp) serve(c net.Conn) {
	defer func() { _ = c.Close() }()

	s.mu.Lock()
	s.conns++
	noGreeting := s.noGreeting
	s.mu.Unlock()

	if noGreeting {
		// Wedge BEFORE the banner: the client's vendored Connect
		// would block reading it forever without
		// boundedHandshake.
		<-s.done
		return
	}

	if _, err := fmt.Fprintln(c,
		`{"QMP": {"version": {"qemu": {"major": 10, "minor": 2, "micro": 2}, "package": "stub"}, "capabilities": []}}`); err != nil {
		return
	}

	// Requests arrive as a JSON token stream, NOT line-delimited:
	// the lifecycle sends multi-line pretty-printed commands and
	// the vendored Run appends no newline, exactly like real
	// qemu-storage-daemon's parser accepts.
	dec := json.NewDecoder(c)
	for {
		var req struct {
			Execute   string          `json:"execute"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := dec.Decode(&req); err != nil {
			return
		}
		reply, delay, silent, closeAfter := s.handle(req.Execute, req.Arguments)
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-s.done:
				return
			}
		}
		if silent {
			// The daemon received the command (state was
			// applied) and then wedged: the socket stays
			// open, no reply will ever come.  Hold the
			// connection until the test ends.
			<-s.done
			return
		}
		if _, err := fmt.Fprintln(c, reply); err != nil {
			return
		}
		if closeAfter {
			return // daemon "restarted": clean transport teardown
		}
	}
}

// handle applies one command to the scripted backend state and
// returns the reply plus the scripted timing behaviour.
func (s *stubQmp) handle(execute string, args json.RawMessage) (reply string, delay time.Duration, silent, closeAfter bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var noOp bool
	for _, b := range s.behaviors {
		if strings.Contains(execute, b.match) && (!b.once || !b.fired) {
			b.fired = true
			delay, silent, closeAfter, noOp = b.delay, b.silent, b.closeAfter, b.noOp
			break
		}
	}

	switch execute {
	case "qmp_capabilities":
		reply = `{"return": {}}`
	case "query-block-exports":
		reply = `{"return": [` + joinExports(s.exports) + `]}`
	case "query-named-block-nodes":
		entries := make([]string, 0, len(s.nodes))
		for name, file := range s.nodes {
			entries = append(entries, strings.NewReplacer(
				"__NODE__", name, "__FILE__", file,
			).Replace(qsd10NamedNodesEntry))
		}
		reply = `{"return": [` + strings.Join(entries, ", ") + `]}`
	case "blockdev-add":
		s.adds = append(s.adds, "") // receipt is counted even when lost
		if noOp {
			break
		}
		var add struct {
			NodeName string `json:"node-name"`
			Filename string `json:"filename"`
		}
		if err := json.Unmarshal(args, &add); err != nil {
			reply = stubQmpError(err.Error())
			break
		}
		s.nodes[add.NodeName] = add.Filename
		s.adds[len(s.adds)-1] = add.NodeName
		reply = `{"return": {}}`
	case "block-export-add":
		var add struct {
			Id       string `json:"id"`
			NodeName string `json:"node-name"`
		}
		if err := json.Unmarshal(args, &add); err != nil {
			reply = stubQmpError(err.Error())
			break
		}
		s.exportAdds = append(s.exportAdds, add.Id)
		if noOp {
			break
		}
		for _, e := range s.exports {
			if e.Id == add.Id {
				reply = stubQmpError(fmt.Sprintf("Export id '%s' is already in use", add.Id))
				return reply, delay, silent, closeAfter
			}
		}
		s.exports = append(s.exports, blockExportInfo{
			Id: add.Id, Type: "nbd", NodeName: add.NodeName,
		})
		reply = `{"return": {}}`
	default:
		reply = stubQmpError("unexpected QMP command: " + execute)
	}
	return reply, delay, silent, closeAfter
}

func stubQmpError(desc string) string {
	return fmt.Sprintf(`{"error": {"class": "GenericError", "desc": %q}}`, desc)
}

// withQmpCommandTimeout shrinks the per-command floor so deadline
// tests finish fast; the wall-clock bounds asserted below prove the
// deadline (not the go-test timeout) is what unblocks each call.
func withQmpCommandTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := qmpCommandTimeout
	qmpCommandTimeout = d
	t.Cleanup(func() { qmpCommandTimeout = old })
}

// useBoundedQmp routes the package's connectQmp to the stub daemon at
// path through the REAL boundedMonitor + socketDialer, so the export
// lifecycle itself runs over deadline-bounded sockets.
func useBoundedQmp(t *testing.T, path string) {
	t.Helper()
	old := connectQmp
	connectQmp = func(ctx context.Context) (*qemuStorageDaemonMonitor, error) {
		b := &boundedMonitor{dial: socketDialer(path)}
		if err := b.ensureConnected(ctx); err != nil {
			return nil, err
		}
		return &qemuStorageDaemonMonitor{monitor: b}, nil
	}
	t.Cleanup(func() { connectQmp = old })
}

const queryBlockExports = `{"execute": "query-block-exports"}`

// (a) Unresponsive monitor: the daemon greets and handshakes, then
// accepts the command and never replies.  Run must return an error
// within its deadline instead of hanging, and the connection must be
// dropped so the next command reconnects.
func TestBoundedMonitorUnresponsiveMonitor(t *testing.T) {
	stub := startStubQmp(t)
	// One-shot wedge: the first command is swallowed; the retry
	// after the wrapper drops the connection must succeed, proving
	// the reconnect path.
	stub.behavior(&stubBehavior{match: "query-block-exports", silent: true, once: true})
	withQmpCommandTimeout(t, 120*time.Millisecond)

	b := &boundedMonitor{dial: socketDialer(stub.path)}

	start := time.Now()
	_, err := b.Run(context.Background(), []byte(queryBlockExports))
	elapsed := time.Since(start)

	if !isQmpStalled(err) {
		t.Fatalf("want errQmpStalled from an unresponsive monitor, got %v", err)
	}
	if elapsed > 5*time.Second {
		t.Errorf("Run blocked for %v; the per-command deadline did not fire", elapsed)
	}
	if b.mon != nil {
		t.Error("stalled command must drop the connection so the next one reconnects")
	}
	// The error must not be swallowed: a follow-up command
	// reconnects and gets a real reply.
	if _, err := b.Run(context.Background(), []byte(queryBlockExports)); err != nil {
		t.Errorf("next command after the wedge must reconnect and succeed, got %v", err)
	}
}

// (a2) The vendored Connect reads the banner with no deadline; the
// handshake must be bounded the same way (issue #321 names this
// exact spot).
func TestBoundedMonitorWedgeDuringHandshake(t *testing.T) {
	stub := startStubQmp(t)
	stub.mu.Lock()
	stub.noGreeting = true
	stub.mu.Unlock()
	withQmpCommandTimeout(t, 120*time.Millisecond)

	b := &boundedMonitor{dial: socketDialer(stub.path)}

	start := time.Now()
	_, err := b.Run(context.Background(), []byte(queryBlockExports))
	elapsed := time.Since(start)

	if !isQmpStalled(err) {
		t.Fatalf("want errQmpStalled from a daemon that never greets, got %v", err)
	}
	if elapsed > 5*time.Second {
		t.Errorf("handshake blocked for %v; the deadline did not fire", elapsed)
	}
	if b.mon != nil {
		t.Error("failed handshake must not leave a connection behind")
	}
}

// (b) Delayed completion: a reply that arrives after a partial delay
// but inside the budget succeeds; a reply that would arrive after the
// budget fails as stalled, drops the connection, and the next command
// reconnects cleanly.
func TestBoundedMonitorDelayedCompletion(t *testing.T) {
	stub := startStubQmp(t)
	withQmpCommandTimeout(t, 150*time.Millisecond)

	b := &boundedMonitor{dial: socketDialer(stub.path)}
	ctx := context.Background()

	// Late, but inside the deadline: success, connection kept.
	stub.behavior(&stubBehavior{match: "query-block-exports", delay: 30 * time.Millisecond, once: true})
	if _, err := b.Run(ctx, []byte(queryBlockExports)); err != nil {
		t.Fatalf("a reply inside the deadline must succeed, got %v", err)
	}
	if b.mon == nil {
		t.Error("successful command must keep the connection")
	}

	// Later than the deadline: stalled, connection dropped.
	stub.behavior(&stubBehavior{match: "query-block-exports", delay: 3 * time.Second, once: true})
	start := time.Now()
	_, err := b.Run(ctx, []byte(queryBlockExports))
	elapsed := time.Since(start)
	if !isQmpStalled(err) {
		t.Fatalf("a reply past the deadline must fail as stalled, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("stalled Run took %v; it should return at the deadline, not wait for the late reply", elapsed)
	}
	if b.mon != nil {
		t.Error("a command that overran its deadline must mark the monitor dead")
	}

	// Next command reconnects and succeeds on a fresh connection.
	if _, err := b.Run(ctx, []byte(queryBlockExports)); err != nil {
		t.Errorf("the reconnecting command must succeed, got %v", err)
	}
	stub.mu.Lock()
	conns := stub.conns
	stub.mu.Unlock()
	if conns != 2 {
		t.Errorf("stub saw %d connections, want 2 (original plus the post-wedge reconnect)", conns)
	}
}

// (c) Daemon restart: the daemon hangs up (process restart tears the
// socket down).  The command in flight or the first one after the
// hang-up fails with an ordinary transport error, and the following
// command reconnects to the restarted daemon cleanly.
func TestBoundedMonitorReconnectsAfterDaemonRestart(t *testing.T) {
	stub := startStubQmp(t)
	stub.behavior(&stubBehavior{match: "query-block-exports", closeAfter: true, once: true})

	b := &boundedMonitor{dial: socketDialer(stub.path)}
	ctx := context.Background()

	if _, err := b.Run(ctx, []byte(queryBlockExports)); err != nil {
		t.Fatalf("first command (before the restart) must succeed, got %v", err)
	}

	// First command after the hang-up: ordinary error (not a
	// deadline stall), and the wrapper drops the dead connection.
	_, err := b.Run(ctx, []byte(queryBlockExports))
	if err == nil {
		t.Fatal("a command on a socket the daemon closed must fail, not hang or fake success")
	}
	if isQmpStalled(err) {
		t.Errorf("a clean transport teardown is not an ambiguous stall: %v", err)
	}
	if b.mon != nil {
		t.Error("a monitor whose transport died must be dropped")
	}

	// And the flow recovers on a fresh connection.
	if _, err := b.Run(ctx, []byte(queryBlockExports)); err != nil {
		t.Fatalf("reconnect after daemon restart must succeed, got %v", err)
	}
	stub.mu.Lock()
	conns := stub.conns
	stub.mu.Unlock()
	if conns != 2 {
		t.Errorf("stub saw %d connections, want 2 (original + post-restart)", conns)
	}
}

// (d) Ambiguous completion, landed: StartExport's blockdev-add and
// block-export-add are both received by the daemon (backend state
// changes) but never answered -- the monitor is cut at its deadline
// while the commands have landed.  StartExport must VERIFY the
// backend through the wrapper's automatic reconnect, adopt the landed
// state, and NOT double-apply either command.
func TestStartExportStalledButLandedIsVerified(t *testing.T) {
	resetBlockdevs(t)
	stub := startStubQmp(t)
	withQmpCommandTimeout(t, 120*time.Millisecond)
	// Both mutations land in the daemon but go unanswered on the
	// connection that sent them.
	stub.behavior(&stubBehavior{match: "blockdev-add", silent: true, once: true})
	stub.behavior(&stubBehavior{match: "block-export-add", silent: true, once: true})
	useBoundedQmp(t, stub.path)

	const export = "pvc-landed"
	path := "/dev/kubusan/upper-" + export

	start := time.Now()
	uri, err := StartExport(context.Background(), export, path)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("a timed-out-but-landed add must be verified, not failed: %v", err)
	}
	if elapsed > 10*time.Second {
		t.Errorf("StartExport took %v; each stalled command must cost only one deadline", elapsed)
	}
	if !strings.HasSuffix(uri, "/"+export) {
		t.Errorf("uri %q does not carry the export", uri)
	}

	stub.mu.Lock()
	adds := append([]string(nil), stub.adds...)
	exportAdds := append([]string(nil), stub.exportAdds...)
	node := stub.nodes[qmpNodeName(export)]
	served := false
	for _, e := range stub.exports {
		if e.Id == blockExportId(export) && e.NodeName == qmpNodeName(export) {
			served = true
		}
	}
	stub.mu.Unlock()

	if len(adds) != 1 {
		t.Errorf("blockdev-add reached the daemon %d times, want exactly 1 (verification must not replay)", len(adds))
	}
	if len(exportAdds) != 1 {
		t.Errorf("block-export-add reached the daemon %d times, want exactly 1 (verification must not replay)", len(exportAdds))
	}
	if node != path {
		t.Errorf("verified node points at %q, want %q", node, path)
	}
	if !served {
		t.Error("the landed export was not adopted as serving")
	}
	blockdevs.Lock()
	defer blockdevs.Unlock()
	if got := blockdevs.m[export]; got != qmpNodeName(export) {
		t.Errorf("blockdevs.m[%q] = %q, want %q", export, got, qmpNodeName(export))
	}
}

// (d2) Ambiguous completion, NOT landed: the command is lost together
// with the connection.  The post-deadline verification finds no
// backend state, and StartExport must report the failure (wrapping
// the original stall) without ever starting the export.
func TestStartExportStalledNotLandedFails(t *testing.T) {
	resetBlockdevs(t)
	stub := startStubQmp(t)
	withQmpCommandTimeout(t, 120*time.Millisecond)
	// blockdev-add is neither answered nor applied.
	stub.behavior(&stubBehavior{match: "blockdev-add", silent: true, noOp: true, once: true})
	useBoundedQmp(t, stub.path)

	const export = "pvc-lost"
	_, err := StartExport(context.Background(), export, "/dev/kubusan/upper-"+export)
	if err == nil {
		t.Fatal("a stalled, non-landed blockdev-add must fail, not silently succeed")
	}
	if !errors.Is(err, errQmpStalled) {
		t.Errorf("error %q must wrap the original stall", err)
	}
	if !strings.Contains(err.Error(), "does not list node") {
		t.Errorf("error %q should explain that verification could not find the node", err)
	}

	stub.mu.Lock()
	exportAdds := append([]string(nil), stub.exportAdds...)
	stub.mu.Unlock()
	if len(exportAdds) != 0 {
		t.Errorf("block-export-add was sent (%v) after an unverified blockdev-add; the export must never start", exportAdds)
	}
	blockdevs.Lock()
	defer blockdevs.Unlock()
	if _, ok := blockdevs.m[export]; ok {
		t.Error("failed export must not be tracked")
	}
}
