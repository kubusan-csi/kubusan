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
| `kubusan_vg_free_bytes` / `kubusan_vg_size_bytes` | same poll (`vgs`) | the node hosts an active pool in that VG |
| `kubusan_storage_vg_free_bytes` / `..._size_bytes` (and the rest of the trio) | the cluster controller, distilled from `KubuSanStorage status.vg` | a `KubuSanStorage` names that VG (issue #286) |

Two deliberate scope decisions:

- **No `absent()` alerts on the thin-pool series.** They exist only
  while a pool is active on a node - an absent or inactive pool drops
  its rows instead of pinning stale values (the inventory gauges'
  staleness rule) - so "series gone" is the normal state for every
  node that hosts no active pool, and an absence alert would fire on
  day one of every linear-only cluster. A stopped poller shows up as
  the *last known value going stale*, which the high-water alerts
  never mistake for pressure.
- **NBD and lvmlockd are out of scope**: neither exports metrics yet
  (issue #484 tracks that gap), so there is nothing to alert on
  truthfully. Until that lands, use the records in
  [docs/8](8-stale-nbd0-connection-lifecycle.md) and the lock DaemonSet
  material in [docs/2](2-architecture.md) for those paths.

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
free. This is the node-local reading from the autoextend poll - it
covers volume groups no `KubuSanStorage` resource manages as well.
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
stopped tracking reality. No user data is at risk - but capacity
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
into the sections above.

The mapping lives in `internal/common/conditions/correlations.go` -
one map, code-side single source of truth, pinned by its unit test in
both directions.  The table is its documented mirror:

| Condition | Reason | Reference (`see metric ...`) | Alerting on it | Runbook |
|---|---|---|---|---|
| `ThinPoolLv` `Expandable=False` | `VGFreeExhausted` | `kubusan_vg_free_bytes{node,vg}` | `KubuSanVGSpaceLow` | [#kubusanvgspacelow](#kubusanvgspacelow) |
| `KubuSanStorage` `Covered=False` | `MissingNodeReports` | `kubusan_inventory_node_device_size_bytes{vg}` | — | — |
| `KubuSanStorage` `Covered=False` | `DevicesNotVisible` | `kubusan_inventory_device_seen_on_nodes{vg}` | — | — |
| `KubuSanStorage` `Abnormal=True` | `ProbeErrors` | `kubusan_storage_vg_free_bytes{storage,vg}` | `KubuSanVGStatusDrift` | [#kubusanvgstatusdrift](#kubusanvgstatusdrift) |
| `KubuSanStorage` `Abnormal=True` | `SetupFailures` | `kubusan_storage_vg_exists{storage,vg}` | — | — |
| `Volume`/`Snapshot` `Failed=True` | `VolumeGroupMissing` | `kubusan_storage_vg_exists{vg}` | — | — |
| `KubuSanNodeMaintenance` `Blocked=True` | `VolumesInUse` | `kubusan:node_disk_megabytes_per_second{node}` | — | — |
| `KubuSanNodeMaintenance` `Blocked=True` | `DisruptionBudget` | `kubusan:node_disk_megabytes_per_second{node}` | — | — |

Each reference names the series the verdict itself reads, not a
thematically adjacent dashboard: `VGFreeExhausted` is decided from
this node's `vgs` free-space row, `VolumeGroupMissing` from the fleet
inventory gauge, `MissingNodeReports` from the per-node inventory rows
(a silent node is exactly a node whose rows stop refreshing), and a
maintenance blocker is a volume still doing I/O - the per-node
throughput record shows whether the wait has anything left to drain.

**Reasons deliberately without a reference** (their message stays
bare):

- `Volume`/`Snapshot` `Failed` `InvalidSpec`: no series explains a
  spec rejection; the message is the whole story.
- `KubuSanNodeMaintenance` `Blocked` `RelocationHandoffUnavailable`:
  the handoff is NBD-export territory and NBD exports no metrics yet
  (out-of-scope note at the top of this page).
- healthy-side verdicts (`AllNodesCovered`, `VGFreeAvailable`, ...):
  an "everything is fine" condition needs no pointer.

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
