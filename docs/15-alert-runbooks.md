# Alert runbooks

The shipped Prometheus alert set (issue
[#484](https://github.com/kubusan-csi/kubusan/issues/484)) lives in
`deploy/kubernetes/metrics/recording-rules.yaml` next to the recording
rules and rides both install paths exactly like the rest of the
metrics surface (Operand reconciler / `kubectl apply -k
deploy/kubernetes/metrics`; wiring and prerequisites:
[docs/5, "Metrics"](5-operator.md#metrics)). Every alert carries a
`severity` label and a `runbook_url` pointing into this page - the
section anchors are the lowercased alert names.

What the alerts read (metric reference in
[docs/5, "Metrics"](5-operator.md#metrics)):

| Series | Written by | Exists while |
|---|---|---|
| `kubusan_thinpool_data_usage_bytes` / `..._percent` | the node manager's autoextend poll (`lvs`, every 30 s) | a pool is **active** on that node |
| `kubusan_thinpool_metadata_usage_bytes` / `..._percent` | same poll | same |
| `kubusan_thinpool_data_free_bytes` / `..._metadata_free_bytes` | same poll (lvm's direct `data_free` / `metadata_free` fields, issue #641) | a pool is **active** on that node and lvm reports the fields |
| `kubusan_vg_free_bytes` / `kubusan_vg_size_bytes` | the node's storage probe (`vgs`, every 60 s) and, on pool hosts, the autoextend poll (`vgs`, every 30 s) (issue #646) | the node's storage probe sees the VG (a `KubuSanStorage` names it) **or** the node hosts an active pool in it |
| `kubusan_storage_vg_free_bytes` / `..._size_bytes` (and the rest of the trio) | the cluster controller, distilled from `KubuSanStorage status.vg` | a `KubuSanStorage` names that VG (issue #286) |
| `kubusan_nbd_client_connect_failures_total` / `..._reconnects_total` / `kubusan_nbd_export_start_failures_total` | the node manager's NBD client/server paths (failed `nbd-client` connect, issue #86 dead-transport auto-repair, failed export start) | from the first event on that node |
| `kubusan_nbd_export_degraded` | the `NbdExport` reconcile's server-side health check | the export is degraded **while clients are attached** |
| `kubusan_lockspace_start_failures_total{vg}` | the node manager's `LockspaceStarter` pass | from the first failing pass for that VG |
| `kubusan_stale_lockspace_clears_total` / `..._clear_failures_total` / `..._refusals_total` | the issue #491 stale-lockspace self-heal | from the first self-heal event on that node |
| `kubusan_lock_stack_restarts_total{reason}` | the HostProvisioner's re-key path (`reason="hostid-mismatch"`) and the #491 escalation (`reason="stale-lockspace"`) | from the first restart on that node |
| `kubusan_host_id_mismatch` | the HostProvisioner's effective-host_id verification | a mismatch verdict stands on that node |

Two deliberate scope decisions:

- **No `absent()` alerts anywhere.** The thin-pool series exist only
  while a pool is active on a node - an absent or inactive pool drops
  its rows instead of pinning stale values (the inventory gauges'
  staleness rule) - so "series gone" is the normal state for every
  node that hosts no active pool, and an absence alert would fire on
  day one of every linear-only cluster. A stopped poller shows up as
  the *last known value going stale*, which the high-water alerts
  never mistake for pressure. The wave-2 NBD and lockd series obey
  the same rule from the other side: counters exist only after their
  first event (silence is health), and the two state gauges
  (`kubusan_nbd_export_degraded`, `kubusan_host_id_mismatch`) exist
  only while the verdict stands - so alerting on them never mistakes
  a never-degraded export, or a never-mismatched node, for anything.
- **The lockd DaemonSet itself stays unscraped** (it opens no port by
  design). Everything the lockd container alone sees - the lease
  keeper's `REFUSING` lines, foreign-daemon takeover - therefore has
  Events and logs but no metric face and no alert; the lockd alerts
  below read what the *node manager* observes of the lock stack.
  Until a metrics endpoint exists on that pod, use
  `kubectl -n kubusan-system logs ds/kubusan-lockd -c lockd` for
  those paths.

Every alert fires per the labels its expression kept: the thin-pool
alerts carry `node,vg,pool` (`pool` is the `ThinPoolLv` CR name),
`KubuSanVGSpaceLow` carries `node,vg`, and `KubuSanVGStatusDrift`
aggregates down to `vg` alone. Host-side commands below run on the
alert's `node` label - any root shell works (on OpenShift e.g.
`oc debug node/<node>`); any other node that sees the shared VG gives
the same LVM answer.

## KubuSanThinPoolDataHighWater

`warning` — `kubusan_thinpool_data_usage_percent > 85` for 10m

### Symptom

The data LV of thin pool `<pool>` in volume group `<vg>` on node
`<node>` has been more than 85% full for ten minutes. The in-driver
auto-extend grows pool data at **95%** by default
(`KUBUSAN_AUTOEXTEND_THRESHOLD`, [docs/1,
Tuning](1-getting-started.md#tuning)), so this alert fires in the
band *above comfort, below the trigger*: the pool is expected to keep
climbing unless something upstream (capacity, copy-on-write demand
from snapshots pinned by rewrites, workload growth) changes.

### What to check

The live LVM reading, on the node the alert names (the gauge mirrors
`lvs` readings from the 30 s poll, so it trails at most that far):

```console
lvs -o lv_name,lv_size,data_percent,metadata_percent <vg>/<pool>
vgs -o vg_name,vg_size,vg_free <vg>
```

What the driver itself sees - the `Expandable` condition on the
matching `ThinPoolLv` is the driver's own verdict:

```console
kubectl -n kubusan-system get thinpoollv <pool> -o jsonpath='{.status.conditions}'
```

### Action

- **VG has free space**: nothing to do yet. At 95% the pool grows by
  20% of its size per pass (`KUBUSAN_AUTOEXTEND_PERCENT`, capped by
  the VG's free space); confirm with the event trail
  `kubectl -n kubusan-system get events --field-selector reason=ThinPoolExtended`
  or the `Expanded thin pool data` log lines in
  `kubectl -n kubusan-system logs ds/node-controller-manager -c manager`.
- **The climb is workload growth, not a snapshot spike**: this is a
  capacity signal. Plan the next step now - grow the volume group
  ([docs/1, Step 2](1-getting-started.md#step-2--shared-volume-group))
  - rather than riding the critical alert later.
- **You want the pool to react sooner/harder**: tune
  `KUBUSAN_AUTOEXTEND_THRESHOLD` / `..._PERCENT` / `..._INTERVAL` per
  [docs/1, Tuning](1-getting-started.md#tuning) - on operator-managed
  installs remember that a live `kubectl set env` on the DaemonSet is
  reverted within a minute; use one of the three durable routes there.

## KubuSanThinPoolDataCritical

`critical` — `kubusan_thinpool_data_usage_percent > 95` for 10m

### Symptom

Pool data has been at or past the auto-extend trigger for ten
minutes. Either the pool grew and demand immediately ate the new
space (each pass grows 20% geometrically - staying above 95% for
three polls means growth is not keeping up), or growth is
**blocked**: the volume group has no free space left, or the poller
is disabled (`KUBUSAN_AUTOEXTEND_DISABLED`). A fully exhausted pool
fails allocations, and writes through affected volumes stall.

### What to check

Whether the driver considers the pool growable - this is the exact
message it raised when it could not extend:

```console
kubectl -n kubusan-system describe thinpoollv <pool> | sed -n '/Conditions/,/Events/p'
kubectl -n kubusan-system get events --field-selector reason=ThinPoolFull
```

`Expandable=False` with reason `VGFreeExhausted` names the volume
group; confirm on the node (`vgs -o vg_name,vg_free <vg>`) and check
whether the poller was turned off:

```console
kubectl -n kubusan-system get ds node-controller-manager \
  -o jsonpath='{.spec.template.spec.containers[?(@.name=="manager")].env}'
```

### Action

- **`VGFreeExhausted`** (the usual case): the only real fix is adding
  capacity to the volume group - grow-only device list,
  [docs/1, Step 2](1-getting-started.md#step-2--shared-volume-group).
  While the VG is full, nothing else recovers it: pool growth, linear
  volume creation and snapshot allocation all draw from the same
  free extents.
- **Buy time while the LUNs arrive**: releases space inside the pool,
  in order of preference - delete `VolumeSnapshot` objects no longer
  needed (their blocks are exactly the copy-on-write demand that fills
  pools), then release volumes you
  really do not need any more (Delete reclaim policy).
- **`KUBUSAN_AUTOEXTEND_DISABLED` set on purpose** (host `dmeventd`
  runs the policy): verify the host-side policy is actually running
  and extending; if it is not, either fix it or clear the variable so
  the driver's own poller takes over.

## KubuSanThinPoolMetadataHighWater

`warning` — `kubusan_thinpool_metadata_usage_percent > 85` for 10m

### Symptom

The pool's `_tmeta` LV is above 85%. Metadata exhaustion is the
classic thin-provisioning outage and it is *worse* than data
exhaustion: a full `_tmeta` wedges the whole pool for every new
allocation and snapshot regardless of how much data space is free.
Auto-extend grows the metadata LV **ahead of** the data LV at the
same 95% trigger, so this alert is the lead time that growth happens
with headroom.

### What to check

Same pair as the data alert - the live reading and the driver's
verdict:

```console
lvs -o lv_name,lv_size,data_percent,metadata_percent <vg>/<pool> <vg>/<pool>_tmeta
vgs -o vg_name,vg_free <vg>
kubectl -n kubusan-system get thinpoollv <pool> -o jsonpath='{.status.conditions}'
```

### Action

- **VG has free space**: let the poller work; each pass grows
  `_tmeta` within the driver's plan and logs `Expanded thin pool
  metadata`. Sustained growth of *metadata* specifically usually
  means a very high thin-LV/snapshot count - worth reviewing how
  many snapshots the pool holds.
- **You need it to move now** (or the driver is disabled for this
  pool): the operator equivalent is an online metadata grow on the
  node, `lvextend --poolmetadatasize +SIZE <vg>/<pool>` - the same
  command the driver's extend path wraps; keep the VG free space in
  view when sizing it (`vgs`).

## KubuSanThinPoolMetadataCritical

`critical` — `kubusan_thinpool_metadata_usage_percent > 95` for 10m

### Symptom

`_tmeta` has been at or past the trigger for ten minutes: new
allocations and snapshots in this pool are about to start failing,
and a pool whose metadata filled *while mounted* may already have
volumes in I/O error. Act while the pool still takes writes.

### What to check

As in the warning case, plus the damage already done - events and the
driver's condition:

```console
kubectl -n kubusan-system get events --field-selector reason=ThinPoolFull
kubectl -n kubusan-system get thinpoollv <pool> -o jsonpath='{.status.conditions}'
vgs -o vg_name,vg_free <vg>
```

### Action

- **Free space in the VG**: grow the metadata now - let the poller do
  it (it runs every 30 s and prefers metadata over data) or run the
  online `lvextend --poolmetadatasize +SIZE <vg>/<pool>` yourself on
  the node when you cannot wait for the next pass.
- **VG full**: same single lever as the data-critical case - extend
  the volume group ([docs/1,
  Step 2](1-getting-started.md#step-2--shared-volume-group)); a
  metadata grow is usually small (tens of MB go far), so this can be
  unblocked by the smallest LUN you have.
- **Afterwards**: volumes that hit I/O error during the exhaustion
  window may need their pods restarted; the pool itself recovers
  allocations as soon as metadata space exists.

## KubuSanVGSpaceLow

`warning` — `kubusan_vg_free_bytes / kubusan_vg_size_bytes < 0.10` for 15m

### Symptom

Volume group `<vg>` on node `<node>` has less than 10% of its size
free. This is a node-local reading: since issue #646 EVERY node
whose storage probe sees the VG reports it (the pool-host poll adds
volume groups no `KubuSanStorage` resource manages), so on a shared
VG the alert can fire once per reporting node - that is the capacity
signal, not one failing node.
Free extents are what every growth operation draws from: thin-pool
auto-extend (both LVs), linear volume creation, metadata growth. A
VG running dry is what turns the four pool alerts above into "cannot
grow any more", and it is why this alert reads as the fleet-level
capacity signal.

### What to check

The live answer on the node, with the PV health `vgdisplay` style
views show:

```console
vgs -o vg_name,vg_size,vg_free,pv_count,vg_missing_pv_count <vg>
lvs -o lv_name,lv_size,data_percent,metadata_percent <vg>
```

And, for a managed VG, the fleet view:

```console
kubectl -n kubusan-system get kubusanstorage -o wide   # SIZE / FREE / USED% columns
```

### Action

- **Extend the group**: for a managed VG this is
  [docs/1, Step 2](1-getting-started.md#step-2--shared-volume-group)
  again - append another device entry to `spec.devices`, wait for
  `Covered=True`, and the elected node runs `vgextend` under the
  existing `enableSetup` grant. The device list is **grow-only**:
  removing an entry never shrinks the VG and a removed-but-present
  PV misreports the group forever, so there is no shortcut through
  deletion.
- **An unmanaged VG** (storage-class-only operation): `pvcreate` the
  new shared LUN and `vgextend` it on every node's view like any
  shared-LVM change (lockspace/devices-file discipline:
  [docs/1, Step 2](1-getting-started.md#step-2--shared-volume-group)).
- **Deferral is a real option** when the VG holds only thin pools and
  the growth rate is flat: `KubuSanThinPool*` pressure still needs
  the extents eventually, so treat this as plan-now, not ignore.

## KubuSanVGFreeAbsoluteLow

`warning` — `kubusan_vg_free_bytes < 10 * 1024 * 1024 * 1024` for 15m

### Symptom

Volume group `<vg>` on node `<node>` has been below the **absolute**
reserve floor - 10 GiB free by default - for 15 minutes. This is the
same floor the `CreateVolume` capacity admission of issue #641 stops
new volumes behind: the last gigabytes of a volume group are where
thin-pool auto-extend runs out of room and a pool crawls into its
performance cliff (writes slowing by orders of magnitude) long
before the group is literally full. The percent ring
([#kubusanvgspacelow](#kubusanvgspacelow)) is relative and stays
silent exactly when a small group's 10% is less than one auto-extend
step; this marker is about absolute time-to-full, not proportion.

### What to check

Whether provisioning is already refusing:

```console
kubectl get events --field-selector reason=FailedProvisioning -A   # FailedPrecondition: reserve floor
vgs -o vg_name,vg_size,vg_free <vg>                                # the same reading the alert uses
```

Then the growth pressure that consumed the floor, as in
[#kubusanvgspacelow](#kubusanvgspacelow) (`lvs` data/metadata
percentages, snapshot churn).

### Action

- **Grow the group** - the documented path of
  [#kubusanvgspacelow](#kubusanvgspacelow) (append a device to
  `spec.devices`, grow-only). This is the intended cure; the alert
  and the admission rejections end with it.
- **Retuning `KUBUSAN_RESERVE_FLOOR_GB` / `KUBUSAN_RESERVE_PCT`**
  (docs/1, "Tuning") is legitimate when 10 GiB does not fit the
  group's size - setting it to `0` turns the admission (and this
  floor's meaning) off deliberately; document why.  The same
  consideration applies to `KUBUSAN_FORECAST_WINDOW` (issue #652):
  with it set, a sustained flood raises the reserve on its own
  (`rate x window`), so a write-heavy group can reject new volumes
  even while the static floor is met - `0`/unset disables that term
  and leaves only the #642 static floor.
- **Do not** free space by deleting snapshots you have not verified
  as expendable: metadata pressure elsewhere usually means something
  still depends on them.

## KubuSanVGStatusDrift

`warning` — `(max by (vg) (kubusan_storage_vg_free_bytes) - max by (vg) (kubusan_vg_free_bytes)) / max by (vg) (kubusan_vg_size_bytes) > 0.1` for 30m

### Symptom

The **managed view** of volume group `<vg>` - what the
`KubuSanStorage` resource, the `kubectl get kubusanstorage` columns,
the wizard and the console dashboard show - claims at least 10
percentage points of the group's size **more** free space than the
nodes' live `vgs` readings, for half an hour. Both sides take the
same max-over-fresh-node-distillation, so steady-state skew sits far
below this threshold; sustained drift means the aggregated status has
stopped tracking reality. Since issue #646 the node side aggregates
EVERY node whose storage probe sees the VG (before, only pool hosts
reported, so drift invisible to the pool host's view was masked); a
row that would be stale is dropped with its node's view instead of
skewing the comparison. No user data is at risk - but capacity
decisions taken from the wizard or the dashboard are being taken on
numbers that are not true.

### What to check

The two raw series side by side - unlike the alert, each carries the
side it came from (`storage` names the `KubuSanStorage`, `node` the
reporting node):

```promql
kubusan_storage_vg_free_bytes{vg="<vg>"}
kubusan_vg_free_bytes{vg="<vg>"}
```

Then the status itself, and how fresh its node reports are:

```console
kubectl -n kubusan-system get kubusanstorage -o wide
kubectl -n kubusan-system get kubusanstorage <name> \
  -o jsonpath='{.status.vg}{"\n"}{range .status.nodes[*]}{.name}={.observedAt} {"\n"}{end}'
```

Finally, the writer - the cluster controller re-distills every 60 s
and server-side-applies the aggregate; a wedged or crash-looping
pass is the prime suspect:

```console
kubectl -n kubusan-system get pods -l app.kubernetes.io/name=kubusan
kubectl -n kubusan-system logs deploy/cluster-controller-manager --since=30m | grep -i 'storage status\|error'
```

### Action

- **Reports frozen while the nodes are fine**: check the
  `node-controller-manager` pods' ability to patch their
  `status.nodes` entries (the per-node field owner) and the cluster
  controller's status patch failures in its log; restart the
  affected workload once the underlying API/RBAC/node fault is
  addressed.
- **Cluster controller wedged**: `kubectl -n kubusan-system rollout
  restart deploy/cluster-controller-manager` - the next pass
  re-distills and the alert clears on its own.
- **One-sided readings**: if `kubusan_vg_free_bytes` carries no rows
  for `<vg>` (no node hosts an active pool there - e.g. a linear-only
  setup), the alert cannot evaluate that VG; drift detection lives
  on the pool-hosting nodes by construction.
- Do **not** "fix" the numbers by patching `status` - both fields
  are owned by their controllers; the alert exists to catch writers
  that stopped, not to be silenced.

## KubuSanNBDExportDegraded

`critical` — `kubusan_nbd_export_degraded > 0` for 10m

### Symptom

An `NbdExport` served by node `<node>` has failed its server-side
health check repeatedly for ten minutes **while clients are still
attached** - the companion `qemu-storage-daemon` no longer confirms
it serves the export. This is the metric face of the export's
`DeviceError` condition: the attached nodes' block devices hang off
a transport that lost its backing, and their I/O fails or stalls.
The row exists only while the degradation stands; a healthy or
client-less export never produces one.

### What to check

The export's own verdict and the node's companion daemon:

```console
kubectl -n kubusan-system get nbdexport <export> -o jsonpath='{.status.conditions}{"\n"}'
kubectl -n kubusan-system logs ds/node-controller-manager -c qemu-storage-daemon \
  --since=15m            # on the alert's node
kubectl -n kubusan-system logs ds/node-controller-manager -c manager \
  --since=15m | grep -i "<export>\|QMP\|error"
```

### Action

- **The backing LV is gone or inactive** (the usual root cause):
  the daemon cannot serve what does not exist. Check the volume's
  backing LV on the node (`lvs`) and why it went away - the
  volume's own conditions and events tell that story.
- **The companion container restarted or is unhealthy**: its
  exports die with it; the node manager re-adopts state on its own
  next pass (`kubectl -n kubusan-system rollout restart
  ds/node-controller-manager` only after the q-s-d crash reason is
  addressed - a wedged daemon comes back with the pod).
- **Client-side aftermath**: once the server serves again, attached
  nodes heal dead connections through the issue #86 auto-repair
  (see [KubuSanNBDClientReconnects](#kubusannbdclientreconnects));
  workloads whose filesystems saw I/O error may need their pods
  restarted.

## KubuSanNBDConnectFailures

`warning` — `sum by (node) (rate(kubusan_nbd_client_connect_failures_total[15m])) > 0` for 5m

### Symptom

This node's NBD **client** could not connect to an export server in
every 15-minute window for five minutes. Volumes waiting on those
connects cannot finish staging (their pods stay in
ContainerCreating). An export that is merely not ready yet is waited
for as `WatchPending` and never counts here - these are real
transport-level failures.

### What to check

The failing URI is in the node's log, and it names the export
server's node:

```console
kubectl -n kubusan-system logs ds/node-controller-manager -c manager \
  --since=15m | grep -i "nbd\|connect"
```

Then the server side and the path to it:

```console
kubectl -n kubusan-system get nbdexport                       # is the export Available? on which host?
kubectl -n kubusan-system get pods -o wide | grep <server-node>
kubectl -n kubusan-system get networkpolicy kubusan-nbd-restrict -o yaml
```

### Action

- **The export's node is down or its pods are restarting**: fix
  that node; the connects succeed when its `qemu-storage-daemon`
  serves again.
- **The NetworkPolicy does not allow 10809** (e.g. it was edited,
  or the cluster's namespace labels changed): restore it - the
  shipped policy admits cross-node NBD traffic only.
- **Only one export fails while others connect**: read the export's
  conditions; a `Deleting`/`Stopping` export refuses new clients by
  design, and the alert should self-clear with the deletion.

## KubuSanNBDClientReconnects

`warning` — `sum by (node) (rate(kubusan_nbd_client_reconnects_total[15m])) > 0` for 5m

### Symptom

The driver proved at least one of this node's NBD client
connections **dead** within 15 m, five minutes running: the kernel
still showed the device configured while no data connection to the
export server stood behind it - exactly the stale-`nbd0` state
[docs/8](8-stale-nbd0-connection-lifecycle.md) documents - and the
auto-repair released the device for a fresh reconnect. The volumes
themselves were reconnected without operator action; this alert
exists so a *pattern* of transport deaths is not silently healed
forever.

One increment is one released dead connection (issue #645): the
counter counts the release on whichever route performed it - the
per-reconcile client health check, which is the path live self-healing
takes, or an attach probe that catches a dead cached connection first.
Transition disconnects (a draining or degraded export, a moved
backend) are planned events, not transport deaths, and never count.

### What to check

The AUTO-REPAIR lines name the device and URI (hence the server
node):

```console
kubectl -n kubusan-system logs ds/node-controller-manager -c manager \
  --since=30m | grep "AUTO-REPAIR: releasing dead NBD"
```

Then, on the server node: did its `qemu-storage-daemon` restart,
or did the network path between the two nodes flap?

```console
kubectl -n kubusan-system get events --field-selector involvedObject.name=<server-node> --sort-by=.lastTimestamp | tail
```

### Action

- **A single event per week or less**: nothing to do - the repair
  worked; note it as the docs/8 failure shape caught in the act.
- **A sustained rate between the same pair of nodes**: the problem
  is the network path or the server node's daemon restart loop, not
  the volumes; treat it as a node/network incident.
- **The server's node was being drained or upgraded**: expected
  collateral; confirm the reconnects stopped when that work
  finished.

## KubuSanNBDExportStartFailures

`warning` — `sum by (node) (rate(kubusan_nbd_export_start_failures_total[15m])) > 0` for 5m

### Symptom

Starting an NBD export on this node's server kept failing (15 m
window, sustained 5 m): the companion `qemu-storage-daemon` refused
to add the block device or the export, so every volume whose
staging waits on that export stays unattached.

### What to check

The node manager log names the export and the QMP error; the
companion's log has the daemon's own words:

```console
kubectl -n kubusan-system logs ds/node-controller-manager -c manager \
  --since=15m | grep -i "Starting NBD export\|blockdev\|export"
kubectl -n kubusan-system logs ds/node-controller-manager -c qemu-storage-daemon --since=15m
```

Confirm the backing device the `NbdExport` spec carries exists on
the node (root shell on `<node>`):

```console
ls -l <spec.path from the NbdExport>
```

### Action

- **`No such device`/path errors**: the backing LV was removed or
  deactivated out from under the export - recover the LV (or let
  the volume's reconcile rebuild it); check what deleted it before
  starting it again.
- **`Failed to 'x-listen'`/port or socket errors, or a QMP
  connection refused**: the companion daemon is unhealthy; address
  its crash reason and let the pod restart bring the pair back.
- **Duplicate-name hard errors** ("node already backing a
  different file"): do not force it - the guard protects a
  different export's data; the node manager's log line names both
  names.

## KubuSanLockspaceStartFailures

`warning` — `sum by (node, vg) (rate(kubusan_lockspace_start_failures_total[15m])) > 0` for 10m

### Symptom

The `LockspaceStarter` pass on node `<node>` kept failing for volume
group `<vg>` for ten minutes: a refused `vgchange --lock-start`, a
takeover-sized window that expired waiting on sanlock, or a
previously confirmed lockspace that is gone (lvmlockd restarted
under it). Until the lockspace is up, this node cannot activate
shared volumes in `<vg>` - and cannot take their leases.

### What to check

The LockspaceStarter's own events and the lock stack's health on
the node:

```console
kubectl -n kubusan-system get events --field-selector reason=LockspaceStartFailed --sort-by=.lastTimestamp | tail
kubectl -n kubusan-system get pods -o wide | grep lockd        # the kubusan-lockd pod on the node?
kubectl -n kubusan-system exec ds/kubusan-lockd -c lockd -- lvmlockctl --info
```

If the VG is simply not visible on the node (`vgs` says nothing),
the problem is the shared LUN/scan, not the lock stack.

### Action

- **The lockd pod is missing or crash-looping on that node**: fix
  it first (`kubectl -n kubusan-system describe pod <lockd pod>`);
  a restarted pair re-establishes lockspaces on its own within
  about a pass (30 s).
- **"still waiting on sanlock" (takeover-window) failures**: a
  lease takeover of another node's leases takes up to ~3 minutes by
  design - a handful of these while a node joins is expected; a
  sustained rate means the *previous* lease holder is not releasing
  (check that node's lockd pod and shared-storage latency).
- **A foreign host lvmlockd exists** (docs/1 adoption mode): the
  KubuSAN supervisor stands by behind it honestly; make sure that
  daemon actually answers (`lvmlockctl --info` on the host).

## KubuSanStaleLockspaceRefused

`warning` — `sum by (node) (rate(kubusan_stale_lockspace_refusals_total[15m])) > 0` for 5m

### Symptom

A setup verb on node `<node>` failed on lvmlockd's global lock and
the issue #491 self-heal **refused to clear** any registration it
could not prove dead - the VG behind a registration is live, or its
state cannot be read. The poison stays, the setup step keeps
failing, and the automatic escalation to a lock-stack restart is
deliberately withheld (it would take a live VG's lockspace down on
this node too).

### What to check

The refusal event spells out which verdict was reached and why:

```console
kubectl -n kubusan-system get events --field-selector reason=StaleLockspaceRefused --sort-by=.lastTimestamp | tail
kubectl -n kubusan-system exec ds/kubusan-lockd -c lockd -- lvmlockctl --info
```

### Action

- **Read the event's cure and follow it** - it names the VG and
  the exact manual sequence (`lvmlockctl --drop <vg>` *in the lockd
  container*, removing the stale `/etc/lvm/devices/<vg>` and the
  `…-lvmlock` dm device, then restarting the lockd pod). Never use
  `--kill --force`: its `--force` takes an argument and swallows
  the VG name.
- **"state could not be read"**: fix the node's VG visibility
  first (shared LUN path, `lvm.conf` scan settings); a verdict on
  an unreadable VG is never permission to destroy.
- **The refused VG is a foreign cluster's live shared VG**: leave
  it alone and get the two clusters off one VG - shared LVM with
  divergent host-id spaces is the real finding.

## KubuSanStaleLockspaceClearFailures

`warning` — `sum by (node) (rate(kubusan_stale_lockspace_clear_failures_total[15m])) > 0` for 5m

### Symptom

The self-heal on node `<node>` correctly identified a ghost
lockspace (issue #491: a removed VG whose dead lease carrier
poisons lvmlockd's global lock) but **could not clear it** - the
`lvmlockctl --drop` or its verification failed repeatedly. The
automatic retries keep trying; the incident history (13 lying
"successful" clears) is exactly why a resisted ghost now alerts
instead of waiting silently.

### What to check

The event names the ghost VG and the failure:

```console
kubectl -n kubusan-system get events --field-selector reason=StaleLockspaceClearFailed --sort-by=.lastTimestamp | tail
kubectl -n kubusan-system exec ds/kubusan-lockd -c lockd -- lvmlockctl --info
```

### Action

- **Complete the manual cure on that node**, step by step,
  verifying after each (full sequence in the event message): drop
  the lockspace, remove the stale devices file and dm device,
  restart the lockd pod, then confirm `lvmlockctl --info` actually
  lost the name.
- **`sanlock` refuses the drop because the lease looks live**: that
  is the #491 poison doing its job; the cure order matters - the dm
  device removal is what finally stops the lease refresh.
- **Afterwards** the next setup pass retries the blocked verb
  automatically; `Covered`/`Ready` conditions recover without
  further intervention.

## KubuSanLockStackRestarted

`warning` — `sum by (node) (rate(kubusan_lock_stack_restarts_total[15m])) > 0` (fires on observation)

### Symptom

The driver restarted this node's KubuSAN-managed lvmlockd/sanlock
pair within the last 15 minutes. Three legitimate drivers exist,
visible on the raw series' `reason` label: **`hostid-mismatch`**
(the host_id was re-keyed and the running daemons fixed the old id,
issue #351), **`stale-lockspace`** (the #491 global-lock escalation)
and **`lockd-pod`** (the issue #637 escalation: a mismatch survived
the pair restarts, so the driver deleted this node's kubusan-lockd
pod and the DaemonSet re-ran the whole stack). Every restart briefly
releases this node's LV leases while the lockd keeper re-takes them
for the still-active volumes - a window the keeper closes in seconds,
but a restart is a symptom, not routine.

### What to check

Which reason fired, and whether the keeper completed:

```promql
increase(kubusan_lock_stack_restarts_total[30m])
```

```console
kubectl -n kubusan-system logs ds/kubusan-lockd -c lockd --since=30m \
  | grep -i "lease\|re-take\|leases again"
kubectl -n kubusan-system get events --field-selector reason=HostIDMismatch --sort-by=.lastTimestamp | tail
```

### Action

- **Look for `all active LVs on this node hold their leases again`**
  in the lockd log - if it appeared, the guarded window closed and
  only the root cause is left.
- **`hostid-mismatch` reasons repeating**: the restart is not
  converging (a host-managed sanlock the driver never signals, or
  a re-key against a VG whose lease area still carries the old id -
  that needs a lease reset of the VG); follow
  [KubuSanHostIDMismatch](#kubusanhostidmismatch).
- **`lockd-pod` reasons**: the mismatch survived the pair restarts and
  the driver escalated by deleting this node's lockd pod (issue #637,
  event `HostIDLockdPodDeleted`); a single escalation is self-heal,
  repeats every ~4 minutes mean the mismatch survives even a fresh
  stack - the lease-area case of the previous bullet.
- **`stale-lockspace` reasons**: the #491 sweep kept failing; see
  [KubuSanStaleLockspaceRefused](#kubusanstalelockspacerefused) and
  [KubuSanStaleLockspaceClearFailures](#kubusanstalelockspaceclearfailures).

## KubuSanHostIDMismatch

`critical` — `kubusan_host_id_mismatch > 0` for 15m

### Symptom

For ten-plus minutes the running sanlock daemon on node `<node>`
has held lockspace registrations under a **different host_id** than
the one reserved for the node (the `kubusan-host-ids` ConfigMap,
written out to `/etc/lvm/lvmlocal.conf`). Leases would be renewed
under one id and claimed under another - the split shared-VG shape
of issue #351 (takeover stalls, D-state cascades), which is why
this is `critical` even though the driver is fighting it. On
KubuSAN-managed daemons the driver escalates on its own: it restarts
the lock stack with a doubling backoff and, when an acted restart
changes nothing - the same lockspaces still registered under the same
foreign ids in `sanlock client status` (exactly the ids live lease
renewals are written under) - or a restart streak passes without
agreement, it deletes THIS node's kubusan-lockd pod so the DaemonSet
re-runs the stack and the lease keeper re-registers under the
reserved id (event `HostIDLockdPodDeleted`, metric reason
`lockd-pod`). A row standing
15+ minutes therefore usually means a host-managed stack the driver
never signals, or a re-key the escalation cannot reach (below).

### What to check

The verdict event, the reservation, and the node's view:

```console
kubectl -n kubusan-system get events --field-selector reason=HostIDMismatch --sort-by=.lastTimestamp | tail
kubectl -n kubusan-system get configmap kubusan-host-ids -o yaml
# on the node (root shell):
cat /etc/lvm/lvmlocal.conf
oc debug node/<node> -- chroot /host sanlock client status   # or in the lockd container
```

### Action

- **Host-managed sanlock/lvmlockd (docs/1 adoption mode)** - the
  usual reason it does not self-heal: restart the host daemons
  yourself (`systemctl restart sanlock lvmlockd`); the fresh pair
  registers with the reserved id and the row drops.
- **A recent re-key of this node** (ConfigMap edited, node
  reinstalled under a new id): the VG's on-disk lease area still
  carries the old id's slot - complete the re-key discipline
  (lease reset of the VG or stable ids across installs, docs/2's
  lock manager section) before trusting the new id.
- **Never hand the same host_id to two nodes**: the ConfigMap
  entries survive node deletion on purpose; deleting a stale entry
  and re-issuing its id onto a node whose VG leases still carry it
  is precisely the collision sanlock rejects.
- **An id edited onto a node OTHER than the alerting one** (the
  issue #637 shuffle: `lvmlockctl -i` shows live leases under an id
  no reservation matches): every node only ever heals ITSELF - the
  node whose reservation changed runs this same self-heal for its
  own lockd pod, and nobody reaches across nodes (docs/14 invariant
  2, "No lease violence"). Check `kubectl -n kubusan-system get
  events --field-selector reason=HostIDLockdPodDeleted` and the
  per-node `kubusan_host_id_mismatch` rows for WHERE the driver
  acts; if a foreign node's leases sit under an id its own row does
  not flag, that node runs a host-managed stack - restart ITS
  sanlock/lvmlockd per the first bullet, by hand, on that node.

## From conditions to metrics

Conditions answer "what does the manager see?"; this page answers
"what do I chart next?".  Issue [#484](https://github.com/kubusan-csi/kubusan/issues/484)
gap 3 closes that last step: the pain conditions below open their
`message` with the metric reference of the verdict, so `kubectl
describe` hands the operator the copy-paste-ready PromQL selector
instead of a guess:

```
Type:    Blocked
Reason:  VolumesInUse
Message: see metric kubusan:node_disk_megabytes_per_second{node="worker-1"}: volume
         p1 is still attached on worker-1 ...
```

The selector's label values come from the very object carrying the
condition, and the chain continues without inventing anything: chart
the series, and the alerts over it carry the `runbook_url` annotation
into the sections above.  Where a shipped alert already rules over the
referenced series, the condition message closes with that alert's
runbook URL in a `(runbook ...)` suffix, so one `describe` line
resolves the whole chain without waiting for the alert to fire:

```
Type:    Available
Reason:  DeviceError
Message: see metric kubusan_nbd_export_degraded{node="worker-1",export="nbd-7f2"}: unexpected
         NBD server error (runbook https://github.com/kubusan-csi/kubusan/blob/main/docs/15-alert-runbooks.md#kubusannbdexportdegraded)
```

The mapping lives in `internal/common/conditions/correlations.go` -
one map, code-side single source of truth, pinned by its unit test in
both directions (and against this page plus the shipped `runbook_url`
annotations, so a condition may only promise a runbook the deployment
actually ships).  The table is its documented mirror; the `Runbook`
column marks exactly the rows whose message carries the `(runbook ...)`
suffix:

| Condition | Reason | Reference (`see metric ...`) | Alerting on it | Runbook |
|---|---|---|---|---|
| `ThinPoolLv` `Expandable=False` | `VGFreeExhausted` | `kubusan_vg_free_bytes{node,vg}` | `KubuSanVGSpaceLow` | [#kubusanvgspacelow](#kubusanvgspacelow) |
| `KubuSanStorage` `Covered=False` | `MissingNodeReports` | `kubusan_inventory_node_device_size_bytes{vg}` | — | — |
| `KubuSanStorage` `Covered=False` | `DevicesNotVisible` | `kubusan_inventory_device_seen_on_nodes{vg}` | — | — |
| `KubuSanStorage` `Configured=False` | `VGNotFound` | `kubusan_storage_vg_exists{storage,vg}` | — | — |
| `KubuSanStorage` `Configured=False` | `PVSetMismatch` | `kubusan_inventory_device_pv_on_nodes{vg}` | — | — |
| `KubuSanStorage` `Setup=False` | `Failed` | `kubusan_storage_vg_exists{storage,vg}` | — | — |
| `KubuSanStorage` `Abnormal=True` | `ProbeErrors` | `kubusan_storage_vg_free_bytes{storage,vg}` | `KubuSanVGStatusDrift` | [#kubusanvgstatusdrift](#kubusanvgstatusdrift) |
| `KubuSanStorage` `Abnormal=True` | `SetupFailures` | `kubusan_storage_vg_exists{storage,vg}` | — | — |
| `KubuSanStorage` `HostIDMismatch=True` | `SanlockDaemonStaleHostID` | `kubusan_host_id_mismatch{node}` | `KubuSanHostIDMismatch` | [#kubusanhostidmismatch](#kubusanhostidmismatch) |
| `Volume`/`Snapshot` `Failed=True` | `VolumeGroupMissing` | `kubusan_storage_vg_exists{vg}` | — | — |
| `NBDExport` `Available=False` | `DeviceError` | `kubusan_nbd_export_degraded{node,export}` | `KubuSanNBDExportDegraded` | [#kubusannbdexportdegraded](#kubusannbdexportdegraded) |
| `KubuSanNodeMaintenance` `Blocked=True` | `VolumesInUse` | `kubusan:node_disk_megabytes_per_second{node}` | — | — |
| `KubuSanNodeMaintenance` `Blocked=True` | `DisruptionBudget` | `kubusan:node_disk_megabytes_per_second{node}` | — | — |

Each reference names the series the verdict itself reads, not a
thematically adjacent dashboard: `VGFreeExhausted` is decided from
this node's `vgs` free-space row, `VolumeGroupMissing` from the fleet
inventory gauge, `MissingNodeReports` from the per-node inventory rows
(a silent node is exactly a node whose rows stop refreshing), and a
maintenance blocker is a volume still doing I/O - the per-node
throughput record shows whether the wait has anything left to drain.
The newer rows are the same discipline: `VGNotFound` holds while the
existence gauge reads 0, `PVSetMismatch` is exactly the set the per-
device PV rows disagree on, `Setup=False`/`Failed` leaves the VG gauge
at its pre-action value, `SanlockDaemonStaleHostID` and `DeviceError`
ARE the metric rows the driver pins while the verdict stands.

**Reasons deliberately without a reference** (their message stays
bare):

- `Volume`/`Snapshot` `Failed` `InvalidSpec`: no series explains a
  spec rejection; the message is the whole story.
- `KubuSanNodeMaintenance` `Blocked` `RelocationHandoffUnavailable`:
  the handoff is NBD-export territory; its transport/export pain now
  has a metric face (the wave-2 NBD series and alerts above), but
  the verdict itself is a one-off rejection with no series a
  selector could pin - adding a map entry is a candidate for the
  "Extending the map" rule below, not a truth today.
- `KubuSanStorage` `Configured` `VGNotVisibleEverywhere`: the VG-
  visible-per-node boolean is a status fact with no metric row - the
  per-node inventory rows keep refreshing (Covered's gauge) even on a
  node that cannot see the VG, so pinning them would point the
  operator at a chart that shows nothing wrong.
- `KubuSanStorage` `Setup` gate reasons (`BlockedCoverage`,
  `NotAuthorized`): these are decisions read from the Covered
  condition and `spec.enableSetup`, not measurements; the message
  names the gate to satisfy.  The executor's `Failed` reason (bound
  above) is where the setup story becomes a measurement.
- healthy-side verdicts (`AllNodesCovered`, `VGFreeAvailable`,
  `DaemonHostIDAgrees`, `Deleting`/`Stopping`, ...): an "everything
  is fine" or "winding down" condition needs no pointer.

Degradation rule: a reference is rendered only when every label the
selector pins has a usable value - an empty or unquotable value drops
the whole reference rather than emitting a selector that would lie.

**Extending the map**: a new pain reason that a metric can genuinely
explain gets a map entry, a row here, and a row in
`internal/common/conditions/correlations_test.go` (the table test
rebuilds keys from the API constants, so a renamed condition strands
its mapping loudly).  A reason no metric explains gets a bullet above
- never silence, because "no reference" must stay as informative as
"reference".
