// SPDX-License-Identifier: Apache-2.0

package nbd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

const (
	QmpSockPath = "/run/qsd/qmp.sock"

	// duplicateNodeGuard is the substring QEMU reports when a
	// blockdev-add collides with an already-existing node name.  Such a
	// collision is no longer silently treated as success; BlockdevAdd
	// verifies through query-named-block-nodes that the existing node
	// points at the intended backing file.
	duplicateNodeGuard = "Duplicate nodes with node-name"

	// qmpNodeNamePrefix and qmpNodeHashLen fix the QMP node name
	// layout: "nbd-" + 16 hex characters = 20 bytes, well under
	// QEMU's 32-byte node-name limit (see qmpNodeName).
	qmpNodeNamePrefix = "nbd-"
	qmpNodeHashLen    = 16
)

// A QEMU Monitor Protocol (QMP) connection to a qemu-storage-daemon instance
// that is running an NBD server.  The monitor is a qmpRunner (in
// production a boundedMonitor, see qmp_bounded.go), so every command
// this lifecycle sends carries a deadline derived from the caller's
// context and a wedged daemon can no longer block the flow.
type qemuStorageDaemonMonitor struct {
	monitor qmpRunner
}

// Closes the monitor connection and frees resources.
func (q *qemuStorageDaemonMonitor) Close() {
	_ = q.monitor.Disconnect()
}

// JSON encodes a value. Useful for avoiding escaping issues when expanding
// values into JSON snippets.
func jsonify(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// Run a QMP command ignoring error strings containing idempotencyGuard.
// Report whether the guard actually fired, so callers that must verify
// idempotent replays (BlockdevAdd) can tell "already there" apart from
// "definitely fresh".
func (q *qemuStorageDaemonMonitor) runGuarded(ctx context.Context, cmd string, idempotencyGuard string) (guardHit bool, err error) {
	log := log.FromContext(ctx)

	log.Info("sending QMP to q-s-d", "command", cmd)
	_, err = q.monitor.Run(ctx, []byte(cmd))
	if err != nil {
		if !strings.Contains(err.Error(), idempotencyGuard) {
			log.Info("q-s-d returned failure", "error", err.Error())
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// Run a QMP command ignoring error strings containing idempotencyGuard.
func (q *qemuStorageDaemonMonitor) run(ctx context.Context, cmd string, idempotencyGuard string) error {
	_, err := q.runGuarded(ctx, cmd, idempotencyGuard)
	return err
}

func (q *qemuStorageDaemonMonitor) BlockdevAdd(ctx context.Context, nodeName string, devicePathOnHost string) error {
	cmd := fmt.Sprintf(`
{
    "execute": "blockdev-add",
    "arguments": {
        "driver": "host_device",
        "node-name": %s,
        "cache": {
            "direct": true
        },
        "filename": %s,
        "aio": "native"
    }
}
`, jsonify(nodeName), jsonify(devicePathOnHost))

	guardHit, err := q.runGuarded(ctx, cmd, duplicateNodeGuard)
	if err != nil {
		if isQmpStalled(err) {
			// Issue #321: the command was cut off at its
			// deadline, so it MAY still have landed in
			// q-s-d -- a wedged reply is not a refused
			// command.  Query the backend through a fresh
			// connection before concluding anything, so a
			// landed add is adopted instead of being
			// double-applied and a lost one is reported
			// with the original failure attached.
			return q.verifyBlockdevLanded(ctx, nodeName, devicePathOnHost, err)
		}
		return err
	}
	if !guardHit {
		return nil
	}

	// The duplicate guard fired, so a node with this name is
	// live in q-s-d.  It used to be swallowed as success, which is
	// only safe while this process is the only one naming nodes AND
	// that node really is the one we created.  If a daemon ever
	// outlives the manager (or vice versa), a fresh counter-based
	// name can collide with a stale node backing a different LV, and
	// BlockExportAdd below would then serve that wrong device.
	// Verify through query-named-block-nodes that the existing node
	// points at exactly the file we intended to add: match means this
	// is our own idempotent re-add; anything else is a hard error and
	// the export is NOT started.  (This check used to ask query-block,
	// but qemu-storage-daemon has no block backends at all, so
	// query-block returns [] even with live blockdev-add nodes and
	// every idempotent replay failed forever.  Verified on q-s-d
	// 10.2.2: the node only shows up in query-named-block-nodes.)
	nodes, queryErr := q.QueryNamedBlockNodes(ctx)
	if queryErr != nil {
		return fmt.Errorf("blockdev-add for node %q hit the duplicate guard and its backing file could not be verified via query-named-block-nodes: %w", nodeName, queryErr)
	}
	filename, present := nodes[nodeName]
	if !present {
		return fmt.Errorf("blockdev-add for node %q hit the duplicate guard but query-named-block-nodes does not list the node; refusing to export an unverifiable device %q", nodeName, devicePathOnHost)
	}
	if filename != devicePathOnHost {
		return fmt.Errorf("blockdev-add for node %q hit the duplicate guard: the live node points at %q, not the intended %q; refusing to export a stale device over it", nodeName, filename, devicePathOnHost)
	}
	return nil
}

// verifyBlockdevLanded resolves an ambiguous blockdev-add (issue #321):
// a command cut off at its deadline may have landed in q-s-d before
// the monitor was closed, so the backend is asked -- through the
// wrapper's automatic reconnect -- before the failure is reported.
// The node being present AND pointing at exactly the intended file
// proves the lost add was our own and counts as success; anything
// else keeps the original failure (so a later reconcile replays it
// safely through the duplicate guard), with the verification result
// joined in for the full story.
func (q *qemuStorageDaemonMonitor) verifyBlockdevLanded(ctx context.Context, nodeName, devicePathOnHost string, ambiguous error) error {
	nodes, err := q.QueryNamedBlockNodes(ctx)
	if err != nil {
		return errors.Join(ambiguous, fmt.Errorf("blockdev-add ended ambiguously and its backend state could not be verified: %w", err))
	}
	filename, present := nodes[nodeName]
	switch {
	case !present:
		return errors.Join(ambiguous, fmt.Errorf("blockdev-add ended ambiguously and query-named-block-nodes does not list node %q; the command is treated as failed and a later replay is safe", nodeName))
	case filename != devicePathOnHost:
		return fmt.Errorf("blockdev-add ended ambiguously: the live node %q points at %q, not the intended %q; refusing to export a stale device over it", nodeName, filename, devicePathOnHost)
	}
	// The live node is exactly what the lost blockdev-add was
	// supposed to create: our own idempotent landing, not a
	// stranger's node.
	return nil
}

func (q *qemuStorageDaemonMonitor) BlockdevDel(ctx context.Context, nodeName string) error {
	cmd := fmt.Sprintf(`
{
    "execute": "blockdev-del",
    "arguments": { "node-name": %s }
}`, jsonify(nodeName))

	return q.run(ctx, cmd, "Failed to find node with node-name")
}

func (q *qemuStorageDaemonMonitor) BlockExportAdd(ctx context.Context, id string, nodeName string, export string) error {
	cmd := fmt.Sprintf(`
{
    "execute": "block-export-add",
    "arguments": {
        "type": "nbd",
        "id": %s,
        "node-name": %s,
        "writable": true,
        "name": %s
    }
}
`, jsonify(id), jsonify(nodeName), jsonify(export))

	err := q.run(ctx, cmd, " is already in use")
	if err == nil {
		return nil
	}
	if !isQmpStalled(err) {
		return err
	}

	// Issue #321: same ambiguity as blockdev-add -- the export may
	// well have been created before the monitor was cut off.  Ask
	// query-block-exports (on a fresh connection) whether our exact
	// export id is live on our node before reporting failure, so a
	// landed export-add is never double-applied by a blind replay.
	exports, queryErr := q.QueryBlockExports(ctx)
	if queryErr != nil {
		return errors.Join(err, fmt.Errorf("block-export-add ended ambiguously and its backend state could not be verified: %w", queryErr))
	}
	for _, e := range exports {
		if e.Id == id && e.NodeName == nodeName && !e.ShuttingDown {
			// The lost command landed exactly as intended:
			// idempotent success, do not re-add.
			return nil
		}
	}
	return errors.Join(err, fmt.Errorf("block-export-add ended ambiguously and query-block-exports does not list export id %q on node %q; the command is treated as failed and a later replay is safe", id, nodeName))
}

func (q *qemuStorageDaemonMonitor) BlockExportDel(ctx context.Context, id string) error {
	cmd := fmt.Sprintf(`
{
    "execute": "block-export-del",
    "arguments": {
        "id": %s,
        "mode": "hard"
    }
}
`, jsonify(id))

	return q.run(ctx, cmd, " is not found")
}

// The response to the query-block-exports QMP command
type blockExportInfo struct {
	Id           string `json:"id"`
	Type         string `json:"type"`
	NodeName     string `json:"node-name"`
	ShuttingDown bool   `json:"shutting-down"`
}

func (q *qemuStorageDaemonMonitor) QueryBlockExports(ctx context.Context) ([]blockExportInfo, error) {
	log := log.FromContext(ctx)
	cmd := `{"execute": "query-block-exports"}`
	log.Info("sending QMP to q-s-d", "command", cmd)
	raw, err := q.monitor.Run(ctx, []byte(cmd))
	if err != nil {
		return nil, err
	}

	response := struct {
		Return []blockExportInfo `json:"return"`
	}{}
	err = json.Unmarshal(raw, &response)
	if err != nil {
		return nil, err
	}

	return response.Return, nil
}

// The part of a query-named-block-nodes response entry that identifies
// a backend node: its name and the filename of the file it backs.
//
// Real shape, captured verbatim from qemu-storage-daemon 10.2.2 (the
// fixture in server_test.go): "node-name" and "file" are TOP-LEVEL
// fields of the BlockDeviceInfo entry; the older code expected
// "inserted.filename", a query-block shape (BlockInfo.inserted) that
// q-s-d never sends.  Fallback order for the backing file: the
// top-level "file" field (QAPI BlockDeviceInfo.file, the contract)
// first, then the nested ImageInfo "image.filename", which q-s-d also
// emits for protocol nodes and which is populated identically.
type blockNodeInfo struct {
	NodeName string `json:"node-name"`
	File     string `json:"file"`
	Image    struct {
		Filename string `json:"filename"`
	} `json:"image"`
}

// backingFile returns the file a node entry points at, honouring the
// documented fallback order: BlockDeviceInfo.file, then
// ImageInfo.filename.  Empty for nodes without a backing file (e.g.
// format nodes without an image).
func (n blockNodeInfo) backingFile() string {
	if n.File != "" {
		return n.File
	}
	return n.Image.Filename
}

// QueryNamedBlockNodes returns the backing filename of every named
// block node currently defined in q-s-d, keyed by node name.  This is
// the ONLY query that lists blockdev-add nodes in qemu-storage-daemon;
// query-block answers [] there because the daemon has no block
// backends.  Nodes without a backing file report an empty filename.
func (q *qemuStorageDaemonMonitor) QueryNamedBlockNodes(ctx context.Context) (map[string]string, error) {
	log := log.FromContext(ctx)
	cmd := `{"execute": "query-named-block-nodes"}`
	log.Info("sending QMP to q-s-d", "command", cmd)
	raw, err := q.monitor.Run(ctx, []byte(cmd))
	if err != nil {
		return nil, err
	}

	response := struct {
		Return []blockNodeInfo `json:"return"`
	}{}
	err = json.Unmarshal(raw, &response)
	if err != nil {
		return nil, err
	}

	nodes := make(map[string]string, len(response.Return))
	for _, n := range response.Return {
		if n.NodeName != "" {
			nodes[n.NodeName] = n.backingFile()
		}
	}
	return nodes, nil
}

// Qemu has a tiny 32-byte limit on node names, even though it is okay
// with longer NBD export names.  We need to map incoming export names
// (k8s likes 40-byte pvc-UUID naming) to a shorter string.  The map
// lives in local memory because q-s-d is in the same pod as our
// reconciler code; there is no safe way for a DaemonSet to restart our
// pod while the NBD server is active, so as long as we block upgrades
// until the node is drained of PVC clients, a replacement process is
// always okay to start with fresh numbers and a fresh q-s-d instance
// (verified on lab3: killing the manager restarts q-s-d in lockstep and
// the invariant holds).  The mapping is nevertheless DETERMINISTIC --
// see qmpNodeName -- and the map is REBUILT from the daemon's actual
// state at startup (syncBlockdevState), so the code can never silently
// bind a fresh export to a stale LV even if the pod coupling that
// protects us today is ever lifted.  Concurrent gothreads access,
// hence the mutex.
var blockdevs = struct {
	sync.Mutex
	m map[string]string
}{m: make(map[string]string)}

// qmpNodeName returns the QMP node name for an NBD export name:
// "nbd-" + the first 16 hex characters of the export name's SHA-256.
// It is deterministic across processes (20 bytes, under QEMU's 32-byte
// node-name limit), so a restarted manager computes exactly the names
// a surviving daemon would still carry, and the duplicate-guard check
// in BlockdevAdd can then prove a reused node backs the intended LV.
func qmpNodeName(export string) string {
	sum := sha256.Sum256([]byte(export))
	return qmpNodeNamePrefix + hex.EncodeToString(sum[:])[:qmpNodeHashLen]
}

// Returns the QMP block export id given an NBD export name.
func blockExportId(export string) string {
	return "export-" + export
}

// stateQuerier is the read side of the QMP monitor, so the startup
// rebuild can be tested against a fake daemon.
type stateQuerier interface {
	QueryNamedBlockNodes(ctx context.Context) (map[string]string, error)
	QueryBlockExports(ctx context.Context) ([]blockExportInfo, error)
}

// syncBlockdevState rebuilds the in-memory export -> node mapping from
// the daemon's actual state: every serving block export whose id has
// our "export-" prefix and whose node exists in query-named-block-nodes
// is adopted (the filename was verified, or will be on the next
// BlockdevAdd).  Existing entries are only added to, never dropped, so
// exports this process started while the daemon lost nothing are still
// tracked for the shutdown handshake.
func syncBlockdevState(ctx context.Context, q stateQuerier) error {
	exports, err := q.QueryBlockExports(ctx)
	if err != nil {
		return err
	}
	nodes, err := q.QueryNamedBlockNodes(ctx)
	if err != nil {
		return err
	}

	blockdevs.Lock()
	defer blockdevs.Unlock()
	for _, e := range exports {
		export, ok := strings.CutPrefix(e.Id, "export-")
		if !ok || export == "" || e.ShuttingDown {
			continue
		}
		if _, live := nodes[e.NodeName]; live {
			blockdevs.m[export] = e.NodeName
		}
	}
	return nil
}

// connectQmp dials the companion daemon under a per-connection
// deadline budget taken from ctx (see boundedMonitor and
// boundedHandshake); a variable so tests can inject a fake q-s-d for
// the export lifecycle.
var connectQmp = func(ctx context.Context) (*qemuStorageDaemonMonitor, error) {
	b := &boundedMonitor{dial: socketDialer(QmpSockPath)}
	if err := b.ensureConnected(ctx); err != nil {
		return nil, err
	}
	return &qemuStorageDaemonMonitor{monitor: b}, nil
}

// Rebuild the export map from the companion daemon's current state.
// Called at manager startup (Startup in client.go), where "startup"
// and "reconnect" are the same event while q-s-d shares the pod.
func syncServerState(ctx context.Context) error {
	qsd, err := connectQmp(ctx)
	if err != nil {
		return err
	}
	defer qsd.Close()
	return syncBlockdevState(ctx, qsd)
}

// Returns success only once the server is serving the export.  Every
// failed attempt is counted on kubusan_nbd_export_start_failures_total
// (issue #484 alert wave 2) - volumes waiting on the export stay
// unattached while these accumulate.
func StartExport(ctx context.Context, export string, devicePathOnHost string) (uri string, err error) {
	defer func() {
		if err != nil {
			RecordExportStartFailure()
		}
	}()
	qsd, err := connectQmp(ctx)
	if err != nil {
		return "", err
	}
	defer qsd.Close()

	// Re-adopt whatever the daemon already serves before naming or
	// adding anything (cheap, and it makes the shutdown handshake's
	// "no clients left" accounting true even for exports a previous
	// incarnation left behind; see syncBlockdevState).
	if err := syncBlockdevState(ctx, qsd); err != nil {
		// Not fatal: worst case the map is incomplete and shutdown
		// waits one client too long; BlockdevAdd's duplicate
		// verification below is the correctness guard.
		log.FromContext(ctx).Info("could not rebuild export state from q-s-d before starting an export", "error", err)
	}

	nodeName := qmpNodeName(export)
	err = qsd.BlockdevAdd(ctx, nodeName, devicePathOnHost)
	if err != nil {
		// Including the duplicate-guard hard errors: a same-named node backing a
		// different file means we must NOT BlockExportAdd over it.
		return "", err
	}

	blockExportId := blockExportId(export)
	err = qsd.BlockExportAdd(ctx, blockExportId, nodeName, export)
	if err != nil {
		return "", err
	}

	blockdevs.Lock()
	blockdevs.m[export] = nodeName
	blockdevs.Unlock()

	// Build NBD URI
	url := url.URL{
		Scheme: "nbd",
		Host:   config.PodIP,
		Path:   export,
	}
	return url.String(), nil
}

// Check that export is still being served.
func CheckExportHealth(ctx context.Context, export string) error {
	qsd, err := connectQmp(ctx)
	if err != nil {
		return err
	}
	defer qsd.Close()

	exports, err := qsd.QueryBlockExports(ctx)
	if err != nil {
		return err
	}

	blockExportId := blockExportId(export)
	for i := range exports {
		if exports[i].Id == blockExportId {
			return nil // success
		}
	}

	return k8serrors.NewServiceUnavailable("NBD server unexpectedly gone")
}

// Stop serving the given export.
func StopExport(ctx context.Context, export string) error {
	qsd, err := connectQmp(ctx)
	if err != nil {
		return err
	}
	defer qsd.Close()

	err = qsd.BlockExportDel(ctx, blockExportId(export))
	if err != nil {
		return err
	}

	err = qsd.BlockdevDel(ctx, qmpNodeName(export))
	if err != nil {
		return err
	}

	blockdevs.Lock()
	delete(blockdevs.m, export)
	if Shutdown && len(blockdevs.m) == 0 {
		log := log.FromContext(ctx)
		log.Info("last client closed")
		close(shutdownChannel)
	}
	blockdevs.Unlock()

	return nil
}

// Return true if no new clients should connect to this export
func ExportDegraded(export *v1alpha1.NBDExport) bool {
	return export.Status.URI != "" && !meta.IsStatusConditionTrue(export.Status.Conditions, v1alpha1.NBDExportConditionAvailable)
}

// Return true if the activation handoff protocol (issue #60) has asked this
// export's clients to quiesce and disconnect because its backing device is
// about to move to another node.  While draining, no new clients may connect
// and every connected client must suspend its dm stack and disconnect before
// the old activation owner deactivates the backing LVM logical volume.
func ExportDraining(export *v1alpha1.NBDExport) bool {
	return meta.IsStatusConditionTrue(export.Status.Conditions, v1alpha1.NBDExportConditionDraining)
}

// Return true if this node should stop serving the given export.
func ShouldStopExport(export *v1alpha1.NBDExport, nodes []string, sizeBytes int64) bool {
	if export == nil || export.Spec.Host != config.LocalNodeName {
		return false
	}
	if ExportDegraded(export) {
		return true
	}
	if sizeBytes > export.Spec.SizeBytes {
		return true
	}
	return !slices.Contains(nodes, config.LocalNodeName) || len(nodes) == 1
}

var (
	// Set to true when the NBD server is no longer accepting new clients.
	Shutdown bool

	// Close this channel to indicate when StopServer reacted.
	shutdownChannel = make(chan struct{})
)

// End the server as part of the pod shutdown sequence, via best effort.
// Return a channel that will unblock when NBD has no clients left.
func StopServer(ctx context.Context) <-chan struct{} {
	log := log.FromContext(ctx)
	log.Info("preparing to shut down q-s-d")

	// If there are no clients, we close the channel now; otherwise,
	// it will be closed when the last client stops.
	blockdevs.Lock()
	Shutdown = true
	if len(blockdevs.m) == 0 {
		log.Info("no clients")
		close(shutdownChannel)
	}
	blockdevs.Unlock()

	go func() {
		<-shutdownChannel
		qsd, err := connectQmp(ctx)
		if err != nil {
			log.Error(err, "qemu-storage-daemon shutdown connection failed")
			return
		}
		defer qsd.Close()

		cmd := `{"execute": "quit"}`
		log.Info("sending QMP to q-s-d", "command", cmd)
		if _, err = qsd.monitor.Run(ctx, []byte(cmd)); err != nil {
			// This error is likely but harmless, since the monitor
			// may have closed before it got a chance to respond.
			log.Info("ignoring QMP error", "error", err)
		}
	}()

	return shutdownChannel
}
