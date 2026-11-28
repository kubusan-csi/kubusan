# Issue #86: stale nbd0 connections to gone/dead exports

## Symptom (reproduced on lab cluster B — local qemu —, a pre-fix test build)

An RWX thin volume with activation on agent1 (NbdExport
`agent1-thin-pvc-e55b51eb...`, URI `nbd://10.42.1.17/...`) and an NBD
client on agent2.  About a minute after the client attached, the export
host dropped the data connections (transport churn during pod-start,
dmesg on the client):

```
block nbd0: Receive control failed (result -32)   (x8 = every socket)
block nbd0: Dead connection, failed to find a fallback
block nbd0: shutting down sockets
```

After that the node sat in the issue's signature **indefinitely**:

* consumer I/O fails: `dd: error reading '/dev/xblk'... Input/output error`,
  dmesg fills with `I/O error, dev nbd0, sector 0`;
* `/sys/block/nbd0/backend` still reports the export URI and the CR is
  still `Available=True` with `spec.clients: [agent2]` — the export
  itself was fine (a fresh `nbd-client` from a third node connected and
  read the same export successfully);
* every subsequent volume reconcile logged
  `Device ready to attach ... device: /dev/nbd0` and re-resumed the dm
  linear table **onto the dead device**.  Nothing ever ran
  `nbd-client --disconnect`; that is what "until something forces a
  reconnect" means in practice.

## Root cause

All three client-side lookup paths equate *"the kernel device is
configured"* with *"the connection is alive"*.  They are not the same:
the kernel keeps an nbd device configured (backend identifier, pid
attribute, size) **while anything references it** — and our own
`kubusan-lower-*` dm-linear target does exactly that.  When the export
host closes the sockets, only the transport dies; sysfs keeps lying:

1. `nbd.CheckClient` (used by `reconcileThinNBDCleanup`) consults the
   CR conditions and `cat /sys/block/nbdX/backend`.  Both keep saying
   "healthy" for a dead socket, so the verdict is
   `(connected=true, disconnect=false)` forever.
2. `nbd.ConnectClient` (used by `attachClientDevice`) hits its
   URI→device map and returns the dead `/dev/nbd0` to the attach flow
   without any liveness check — every recreate just re-attached the
   corpse (observed in the agent2 logs).
3. Export-gone case: when the `NbdExport` CR is deleted under a client
   (drain-timeout / final-teardown after owner-pod churn),
   `reconcileThinNBDCleanup` cleared `volume.Status.NBDExport` and
   returned.  The early return at the top of that function keys off
   exactly that field, so from that moment **no reconcile ever looks
   at the bound device again** — it leaks for the life of the node.
   A manager restart does not help: `nbd.Startup()` re-ingests it from
   `/sys/block/nbd*/backend` into the map and nothing consumes it.

## Fix (fix/86-stale-nbd0, commit 061e985)

Reality-driven export-gone detection, at every decision point:

* `commands.NBDClientReachable(device)` — one direct (`iflag=direct`)
  4 KiB read through the device is the only truth about the transport:
  success = alive, `EIO` = definitively dead, anything else (open
  error, `timeout -s KILL` firing against a hung transport) is
  inconclusive and NEVER triggers a teardown.
* `nbd.ConnectClient` probes a cached connection before handing it out;
  definitively dead → `nbd-client -d` + map release + fresh connect in
  the same call.  Probing happens outside the `clients` mutex so a hung
  transport cannot block other volumes.
* `nbd.CheckClient` probes a live-LOOKING connection; dead → returns
  `disconnect=true`, so the existing suspend-then-disconnect cleanup
  releases it and the attach flow reconnects onto reality.
* `nbd.DisconnectExport(name)` releases every local connection whose
  URI belongs to that export (URI path == export == volume name) and
  tolerates devices the kernel already unconfigured.
  `reconcileThinNBDCleanup`'s NotFound branch now suspends the consumer
  stack and calls it *before* forgetting the export name.
* `nbd.SweepGone` runs at manager startup right after `Startup()`:
  inherited kernel connections whose `NbdExport` CR is gone (direct,
  uncached list) are released immediately; any list error skips the
  sweep.

Semantics preserved:

* #60: draining/degraded exports keep demanding disconnect **without**
  probing (condition check precedes the probe); the drain handshake is
  untouched.
* #59: no live consumer of a healthy export is ever torn down — only
  definitively-dead transports and exports whose CR is gone.
* #73: every new wait path lands in the bounded-wake attach parking
  (`parkedAttach`); no new timers or polling were introduced.

## Live validation (lab B, the fixed test build)

* Same natural stale state as the repro (manager restart re-inherited
  the dead nbd0 while the CR still existed):
  `nbd-client --disconnect /dev/nbd0` within seconds, fresh connection
  to the recreated export 25 s later, pod I/O verified OK — the state
  that had persisted for 3 h under the pre-fix build.
* Owner-churn teardown with the client manager frozen (drain times out,
  export CR deleted while the client still holds nbd0): at the next
  manager start, `Inheriting device ... nbd0` at 16:37:20 is followed
  within one second by the disconnect; `dmesg` shows
  `NBD_DISCONNECT ... shutting down sockets`, no stale backend remains
  anywhere, and the remaining consumer converges onto its local LV
  path with verified I/O.  Under the pre-fix build the identical sequence leaves
  nbd0 bound to the deleted export forever.
* `tests/lab3/smoke.sh` green on the fixed build (RWO migration, RWX
  cross-node block with NBD exports, snapshot→clone, online expansion).

Unit gates: `go test ./internal/...` (envtest + fakeexec, incl. new
`internal/common/nbd/client_test.go` and
`internal/manager/node/stale_nbd86_test.go`), `golangci-lint`,
`gofmt` — all green.
