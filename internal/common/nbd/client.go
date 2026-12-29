// SPDX-License-Identifier: Apache-2.0

package nbd

import (
	"context"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
	kubusanslices "kubusan.io/kubusan/internal/common/slices"
	"kubusan.io/kubusan/internal/manager/common/util"
)

// nbd-client is not idempotent (it allocates a new device each time
// it is called with the same export destination), so we have to track
// things to avoid duplication, via a map of export URIs to their
// matching /dev/nbdN devices.  Access may be from parallel
// goroutines, hence we also need to use a mutex.
var clients = struct {
	sync.Mutex
	m map[string]string
}{m: make(map[string]string)}

// Populate the map with all NBD devices currently connected to an export,
// useful for rebuilding state when restarting the manager pod.
func Startup() {
	clients.Lock()
	defer clients.Unlock()

	log := log.FromContext(context.Background())

	// Ignore NBD devices that have a backend we don't recognize,
	// as they were probably not created by KubuSAN.
	devices, _ := filepath.Glob("/sys/block/nbd*/backend")

	for _, path := range devices {
		dev, _ := strings.CutPrefix(path, "/sys/block/")
		dev, _ = strings.CutSuffix(dev, "/backend")
		uri, err := commands.NBDClientBackend(dev)
		if err == nil && (strings.HasPrefix(uri, "nbd://") || strings.HasPrefix(uri, "nbdtls://")) {
			// Normalize the TLS-indicating spelling back onto the
			// canonical URI (issue #374): the connection map is keyed by
			// NBDExport.Status.URI, which never carries the indicator.
			uri = commands.NBDCanonicalURI(uri)
			log.Info("Inheriting device", "device", "/dev/"+dev, "uri", uri)
			clients.m[uri] = dev
		}
	}
	log.Info("Found pre-existing NBD clients", "count", len(clients.m))

	// Server side: rebuild the export -> QMP-node map from the
	// companion daemon's actual state instead of assuming this
	// process starts with no exports.  While q-s-d shares the
	// pod this is normally empty (lockstep restart); a daemon that
	// outlives us, or survives us in a future decoupled design, is
	// adopted here so the shutdown handshake counts its clients.
	if err := syncServerState(context.Background()); err != nil {
		log.Info("Could not rebuild NBD server state from qemu-storage-daemon; continuing with an empty export map", "error", err)
	}
}

// Connect to the given NBDExport and return the device path.
// Fail with WatchPending if the export is not serving.
func ConnectClient(ctx context.Context, c client.Client, export *v1alpha1.NBDExport) (string, error) {
	if export == nil || export.Status.URI == "" || ExportDegraded(export) || ExportDraining(export) {
		// Draining (issue #60): the export keeps serving its old clients
		// for a moment, but it is about to lose its backing device; a
		// fresh connection here would be orphaned mid-flight.
		return "", util.NewWatchPending("waiting for NBD server to become available")
	}

	// Issue #86: a cached connection whose transport has died must never be
	// handed to the attach flow as a healthy path -- that is exactly the
	// stale-nbd0 state this issue is about. Probe reality first (outside
	// the clients mutex: a hung transport answers the probe slowly, and the
	// mutex is shared with every other volume on this node), and release a
	// definitively-dead connection so the lookup below reconnects fresh.
	clients.Lock()
	cached, cachedOK := clients.m[export.Status.URI]
	clients.Unlock()
	if cachedOK && connectionGone(ctx, export.Status.URI, cached) {
		log.FromContext(ctx).Info("AUTO-REPAIR: releasing dead NBD client connection for a fresh reconnect",
			"device", "/dev/"+cached, "uri", export.Status.URI)
		clients.Lock()
		// Re-check under the mutex: whoever won the race between the
		// probe and this lock knows best -- and only the winner counts
		// the release (issue #645: a physical reconnect may equally be
		// released by the reconcile health-check route, so the increment
		// belongs to whoever actually performed the disconnect, exactly
		// once per dead connection).
		if clients.m[export.Status.URI] == cached {
			if err := disconnectLocked(export.Status.URI, cached); err != nil {
				clients.Unlock()
				return "", err
			}
			RecordClientReconnect()
		}
		clients.Unlock()
	}

	clients.Lock()
	defer clients.Unlock()

	if !slices.Contains(export.Spec.Clients, config.LocalNodeName) {
		export.Spec.Clients = append(export.Spec.Clients, config.LocalNodeName)
		if err := c.Update(ctx, export); err != nil {
			return "", err
		}
	}
	dev, ok := clients.m[export.Status.URI]
	if !ok {
		var err error
		dev, err = commands.NBDClientConnect(export.Status.URI)
		if err != nil {
			recordClientConnectFailure()
			// If we failed to connect, make a best effort to
			// undo the Spec change; but the design works even
			// if the spec claim lives on.
			export.Spec.Clients = kubusanslices.RemoveAll(export.Spec.Clients, config.LocalNodeName)
			_ = c.Update(ctx, export)
			return "", err
		}
		clients.m[export.Status.URI] = dev
	}
	return "/dev/" + dev, nil
}

// Check if this node is currently connected as a client to the named export.
// Returns three bools: the first says whether there is a connection, the
// second is set if disconnection is required, the third says whether the
// disconnect demand comes from the transport probe PROVING the connection
// dead (issue #645) rather than from a transition (draining, degraded,
// backend moved): only a probed-dead release is the issue #86
// AUTO-REPAIR shape the reconnect metric counts.
func CheckClient(ctx context.Context, c client.Client, export *v1alpha1.NBDExport) (connected, disconnect, transportDead bool) {
	if export == nil || export.Status.URI == "" {
		return false, false, false
	}

	clients.Lock()
	dev, ok := clients.m[export.Status.URI]
	clients.Unlock()
	if !ok {
		return false, slices.Contains(export.Spec.Clients, config.LocalNodeName), false
	}
	// The identity checks and the liveness probe run outside the clients
	// mutex: they are host commands, and any concurrent change they race
	// against is re-validated under the mutex inside DisconnectClient's
	// disconnectLocked.
	uri, err := commands.NBDClientBackend(dev)
	if err != nil || !commands.NBDBackendMatches(export.Status.URI, uri) || ExportDegraded(export) || ExportDraining(export) {
		// A backend carrying the other scheme spelling (post/preflip)
		// is still our connection (issue #374); only a different host
		// or export demands disconnection.
		return true, true, false
	}
	// Issue #86: the sysfs identity of an nbd device survives a dead
	// socket -- the kernel keeps the device configured while our dm stack
	// references it, so backend+URI matching says "connected" even when
	// every data connection to the export has been torn down.  Probe the
	// transport and demand disconnection of a definitively-dead
	// connection, instead of letting consumers wait on a dead device
	// until the next forced reconnect.
	disconnect = connectionGone(ctx, export.Status.URI, dev)
	return true, disconnect, disconnect
}

// Disconnect from the named NBDExport.
func DisconnectClient(ctx context.Context, c client.Client, export *v1alpha1.NBDExport) error {
	if export == nil || !slices.Contains(export.Spec.Clients, config.LocalNodeName) {
		return nil
	}

	clients.Lock()
	defer clients.Unlock()

	dev, ok := clients.m[export.Status.URI]
	if ok {
		if err := disconnectLocked(export.Status.URI, dev); err != nil {
			return err
		}
	}

	delete(clients.m, export.Status.URI)
	export.Spec.Clients = kubusanslices.RemoveAll(export.Spec.Clients, config.LocalNodeName)
	return c.Update(ctx, export)
}

// disconnectLocked disconnects the device and forgets its map entry;
// callers must hold the clients mutex.  A device the kernel has already
// unconfigured underneath us (backend attribute unreadable) has nothing
// left to disconnect: forget it instead of failing forever on a phantom.
func disconnectLocked(uri, dev string) error {
	err := commands.NBDClientDisconnect(uri, dev)
	if err != nil {
		// When the backend attribute is unreadable too, the kernel has
		// already unconfigured the device and NBDClientDisconnect only
		// reported its failed backend read: nothing is left to
		// disconnect, so fall through and forget the entry instead of
		// failing forever on a phantom device.
		if _, backendErr := commands.NBDClientBackend(dev); backendErr == nil {
			return err
		}
	}
	delete(clients.m, uri)
	return nil
}

// connectionGone probes a locally-connected device and reports whether its
// transport is DEFINITIVELY dead (issue #86).  An inconclusive probe (hung
// transport, unopenable device) keeps the connection: reality-driven, but
// never a teardown built on a guess.
func connectionGone(ctx context.Context, uri, dev string) bool {
	alive, err := commands.NBDClientReachable(dev)
	if err != nil {
		log.FromContext(ctx).Error(err, "could not probe the NBD client transport; treating the connection as alive",
			"device", "/dev/"+dev, "uri", uri)
		return false
	}
	return !alive
}

// exportOf extracts the NBD export name from a client URI
// (StartExport builds nbd://<host>/<export>, so the path IS the export).
func exportOf(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(u.Path, "/")
}

// ExportConnections lists the local devices currently connected to the
// named export.
func ExportConnections(exportName string) []string {
	clients.Lock()
	defer clients.Unlock()
	var devices []string
	for uri, dev := range clients.m {
		if exportOf(uri) == exportName {
			devices = append(devices, dev)
		}
	}
	return devices
}

// DisconnectExport releases every local client connection held to the
// named export (issue #86).  It is for the export-gone case: the NbdExport
// CR has vanished, and an export CR can only vanish after its server
// stopped serving it (the finalizer waits for clients, and
// reconcileDeleting stops the export first), so anything this node still
// holds bound to it is a dead path whose name no reconcile will ever look
// up again once volume.Status.NBDExport clears.  It deliberately touches
// nothing belonging to an export that still exists -- live consumers of a
// healthy export are never torn down (issue #59).  Returns the devices
// that were released.
func DisconnectExport(exportName string) []string {
	clients.Lock()
	defer clients.Unlock()
	released := make([]string, 0, len(clients.m))
	for uri, dev := range clients.m {
		if exportOf(uri) != exportName {
			continue
		}
		if err := disconnectLocked(uri, dev); err != nil {
			// The device is still ours and the disconnect failed:
			// keep the entry so the next reconcile retries.
			continue
		}
		released = append(released, dev)
	}
	return released
}

// SweepGone releases connections whose NbdExport CR no longer exists
// (issue #86).  Called at startup right after Startup() has inherited
// whatever the kernel still had configured: the volume reconcile forgets an
// export name the moment its CR is gone, so an inherited connection to a
// deleted export would otherwise leak for the lifetime of the node.  Uses
// a direct (uncached) listing: a successful list that says an export is
// gone is reality, while any list error skips the sweep.
func SweepGone(ctx context.Context, c client.Reader) {
	log := log.FromContext(ctx)

	exports := &v1alpha1.NBDExportList{}
	if err := c.List(ctx, exports, client.InNamespace(config.Namespace)); err != nil {
		log.Error(err, "could not list NbdExports; skipping the stale-connection sweep")
		return
	}
	live := make(map[string]bool, len(exports.Items))
	for i := range exports.Items {
		live[exports.Items[i].Spec.Export] = true
	}

	clients.Lock()
	defer clients.Unlock()
	for uri, dev := range clients.m {
		if live[exportOf(uri)] {
			continue
		}
		if err := disconnectLocked(uri, dev); err != nil {
			log.Error(err, "stale-connection sweep could not disconnect an orphaned NBD device",
				"device", "/dev/"+dev, "uri", uri)
			continue
		}
		log.Info("stale-connection sweep: released NBD device connected to a deleted export",
			"device", "/dev/"+dev, "uri", uri)
	}
}
