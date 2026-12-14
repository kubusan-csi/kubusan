# Architecture

About KubuSAN's design, its components, and how it works (at the level of
abstraction that admins would care about).

## Big picture

KubuSAN turns one large shared block device (typically a single LUN on a
SAN, visible under the same name on every node) into a pool of
Kubernetes-managed volumes:

```
                ┌──────────────┐   CreateVolume    ┌───────────────────┐
 PVC ──► external-provisioner ─┼──────────────────►│  Volume CR (per   │
                └──────────────┘                   │  persistentvolume)│
                                                   └─────────┬─────────┘
                                                             │ reconciles
                              ┌──────────────────────────────┴───────────────┐
                              │ cluster controller: creates ThinPoolLv /     │
                              │ edits ThinLvSpec entries (name, size, state, │
                              │ contents), tracks Conditions + Status sizes  │
                              └──────────────────────────────┬───────────────┘
                                                             │ ThinPoolLv.Spec.ActiveOnNode
                              ┌──────────────────────────────┴─────────────────────────────┐
                              │ node controller (on the active node): pool lvcreate/       │
                              │ lvremove, lvchange, thin LV work, NBDExport via QMP        │
                              └────────────────────────────────────────────────────────────┘

   shared LUN ──► LVM VG (lvmlockd + sanlock) ──► thin pool ──► thin LVs
```

All components are the same container image; the mode is selected by the
first command-line argument (`cmd/main.go`):

| Mode | Deployed as | Responsibility |
|---|---|---|
| `csi-controller-plugin` | Deployment, with external-provisioner/attacher/snapshotter/resizer sidecars | Implements the CSI controller service; translates CSI calls into `Volume`/`Snapshot` CR create/update and waits for status |
| `csi-node-plugin` | DaemonSet, with node-driver-registrar | Implements CSI stage/publish; resolves a volume to a local device (or NBD connection), formats and mounts filesystems |
| `cluster-controller-manager` | Deployment | Reconciles `Volume` and `Snapshot` specs against cluster intent and bootstraps the OLM operands; runs restricted, with no host access at all (`internal/manager/cluster`) |
| `node-controller-manager` | DaemonSet, with a `qemu-storage-daemon` sidecar | Does the actual LVM work on its node — pool LV create/remove included (`ThinPoolLv` reconcile) — keeps `ThinPoolLv.Status` current, serves `NBDExport` objects via QMP (`internal/manager/node`) |
| `lvmlockd` | DaemonSet `kubusan-lockd` (container `lockd`) | Supervises `sanlock` + `lvmlockd` as one unit on every node, publishes their sockets under the host's `/run`, honors an admin-provided host daemon instead of fighting it, and re-takes the node's leases (lockspace + active LVs) after a pod restart (`internal/lockd`) |

## Lifecycles in sequence

The table above answers *what runs where*; this section answers
*what happens when*. Three shapes cover the daily reality: attaching a
thin volume to its first consumer, a second consumer turning it into a
served (shared) volume, and a KubeVirt live migration handing the
volume's activation to a new node. The prose below each diagram names
the guarantees and failure branches; each mechanism links to its own
deep-dive section. All three are exercised end-to-end by the lab VM
tests (`tests/t/vm-live-migration.sh`, `vm-migration-trio-integrity.sh`,
`vm-migration-zero-eio.sh`; verdicts in docs/10).

### Attach: first consumer (Thin)

Provisioning and first attach — note that **no NBD export is created**;
a single interested node activates the LV directly:

```mermaid
sequenceDiagram
    autonumber
    participant USR as admin/workload
    participant API as API server (CRs)
    participant PRO as external-provisioner
    participant CTR as csi-controller-plugin
    participant CCM as cluster-controller
    participant KLT as kubelet (node A)
    participant NPD as csi-node-plugin (A)
    participant NCA as node-controller (A)
    participant LVM as LVM/lvmlockd on A

    USR->>API: create PVC
    PRO->>CTR: CreateVolume
    CTR->>API: create Volume CR, wait for status
    CCM->>API: ThinPoolLv gains a ThinLvSpec (size, contents)
    Note over CCM,API: pending pool work claims ThinPoolLv.Spec.ActiveOnNode<br/>(level-triggered, never steals an owner)
    NCA->>LVM: lvcreate thin LV + pool (pool-activation gates)
    NCA->>API: ThinLv status, ActiveOnNode cleared when work is pending nothing
    Note over KLT: pod using the PVC is scheduled to node A
    API->>KLT: VolumeAttachment appears
    KLT->>NPD: NodeStageVolume
    NPD->>API: append A to Volume.spec.attachToNodes
    NCA->>LVM: A claims activation, activates pool + thin LV (exclusive lease via sanlock)
    NCA->>NCA: build dm stack kubusan-lower/upper, upper = linear-on-LV
    NPD-->>KLT: stage success (device resolved locally)
    KLT->>NPD: NodePublishVolume (symlink for Block, format+mount for Filesystem)
    Note over NCA,API: exactly one interested node -> no NBDExport is created.<br/>kubectl get nbdexports empty is the expected shape.
```

`spec.attachToNodes` is the cross-node guard: it records which nodes
consume the volume, and activation follows its order (pinned to the
node actually holding `Status.ActiveOnNode` while it is interested).
Every step is idempotent; a retried stage re-reads reality instead of
tripping over half-built state.  Re-reading is verification, not a
blanket ack: a retried stage completes the step it previously left
pending (a mount whose resize never ran), and a retried publish only
acknowledges an existing mount once its source is the staged device and
its effective mode is the one the request asked for - anything else is
reported, and a foreign mount is left untouched.

### Share: the second consumer turns on NBD

The moment a second node stages the same thin volume, the owner-node +
NBD design engages — this is also the setup a live migration builds on:

```mermaid
sequenceDiagram
    autonumber
    participant API as API server (CRs)
    participant KLTB as kubelet (node B)
    participant NPDB as csi-node-plugin (B)
    participant NCB as node-controller (B)
    participant NCA as node-controller (A, activation owner)
    participant QSD as qemu-storage-daemon (A, sidecar)
    participant KER as kernel nbd (B)

    KLTB->>NPDB: NodeStageVolume (same volume, node B)
    NPDB->>API: append B to Volume.spec.attachToNodes
    NCA->>API: sees len(interested) >= 2, activation local -> create NBDExport "{A}-thin-{volume}"
    NCA->>QSD: QMP blockdev-add (the LV) + block-export-add (export name = volume)
    NCA->>API: export Status: URI nbd://A:10809/{volume}, condition Available
    NCB->>API: watch sees the export (status may be read directly from the API if the cache is stale)
    NCB->>KER: nbd-client --identifier {uri} --connections 8
    Note over KER: netlink connect allocates /dev/nbdN on demand<br/>(nbds_max does not cap this - kernel >= 5.14 records the URI<br/>as the device's backend identifier)
    NCB->>NCB: dm upper table -> linear-on-/dev/nbdN
    NPDB-->>KLTB: stage success - B's I/O is served by A's LV over TCP 10809
    KLTB->>NPDB: NodePublishVolume
```

One device per (node, export URI) — connections are deduplicated, not
re-allocated per mount. The export serves **only while ≥ 2 nodes are
interested**, and it is plaintext unless the `KUBUSAN_NBD_TLS` gate is
enabled (TCP 10809, eight connections per consumer; the gate and its
TLS-x509 wiring are the subject of
[docs/13-nbd-tls.md](13-nbd-tls.md)): the shipped NBD containment default
(`deploy/kubernetes/csi/nbd-restrict.yaml`, part of both install paths
since issue #317) denies the pod source class while the data path
stays allowed, but with the gate disabled run in trusted clusters anyway — see the
[NBD data path](#nbd-data-path) exposure note.

### Live migration: activation follows the VM

A KubeVirt live migration on shared storage keeps the PVC attached to
both nodes during the copy — that window is exactly the shape of the
diagram above, and the handover at its end is the
[activation handoff](#activation-handoff-drain-handshake):

```mermaid
sequenceDiagram
    autonumber
    participant KV as KubeVirt
    participant API as API server (CRs)
    participant A as node A (source)
    participant B as node B (target)
    participant EXP as NBDExport CR

    Note over A,B: phase 1 - prepare (mirrors the share diagram):<br/>B stages the volume, A serves it, B writes over NBD
    KV->>API: migration target pod on B, volume attached on A and B
    Note over KV: memory + dirty-page copy, B's guest disk I/O takes the NBD hop
    KV->>A: phase 2 - switchover: pause domain on A
    KV->>B: resume domain on B (guest never rebooted, uptime keeps running)
    KV->>A: detach: unpublish + unstage on A
    A->>API: remove A from Volume.spec.attachToNodes
    A->>EXP: phase 3 - A is the serving activation host, no local consumer left,<br/>set condition Draining (event ActivationDrainStarted), export keeps serving
    B->>B: observe Draining: suspend dm stack<br/>(in-flight I/O completes against the healthy export, rest queues)
    B->>EXP: disconnect nbd-client, remove B from spec.clients
    Note over EXP: spec.clients empty == every consumer's I/O path is gone (ack log)
    A->>A: stop export (block-export-del, blockdev-del), deactivate LV/pool
    A->>API: delete NBDExport CR
    B->>API: claim Spec.ActiveOnNode (refused while a Draining export still held clients)
    B->>B: activate pool + LV locally
    B->>B: swap dm lower nbd -> local LV (atomic load + resume --noflush):<br/>queued I/O completes, guest sees a bounded pause, never EIO
    Note over B,API: steady state: no export, no NBD device on either node,<br/>B serves the volume natively (see vm-live-migration + trio ledger, PASS)
```

Failure branches on this path:

- **Target never acks the drain.** `Draining`'s `lastTransitionTime` is
  a 30 s deadline; then event `ActivationHandoffTimeout` is recorded
  and the abrupt (pre-handshake) teardown proceeds. Clients on provably
  dead nodes are pruned from `spec.clients` meanwhile
  (`ActivationDrainPrunedClients`); clients on Ready nodes are never
  pruned.
- **Source node died before detaching.** Nothing to handshake with —
  the volume stays pinned to the dead node until an operator asserts a
  [forced takeover](#forced-takeover) (`kubusan.io/force-activate`);
  precondition is confirmed fencing, not driver knowledge.
- **Mid-drain crash anywhere.** Every step is level-triggered and
  observable in the CRs; whichever controller restarts, the next
  reconcile continues the handshake from the recorded state.
- **Linear mode has none of this.** Linear LVs are active natively on
  every node (docs/12), so a migration simply stops I/O on the old
  node and continues on the new one — no export, no drain, no handoff.

## Volume modes and the blob abstraction

`internal/manager/common/blobs.BlobManager` abstracts the two volume
modes:

- **Thin** (default): one `ThinPoolLv` CR per storage pool containing one
  `ThinLvSpec` per volume. Thin LVs are snapshots/clones natively, are
  expandable online, and can only be active on the node where the thin
  pool is active. Multi-node access is provided via NBD (below).
- **Linear**: one plain linear LV per volume (`/dev/<vg>/<name>`),
  directly mountable ReadWriteMany from every node, but snapshots are
  not supported and expansion requires the LV to be offline on all
  nodes.

## Device paths and the device-mapper wrapper

Node-visible volumes do not point at `/dev/<vg>/<lv>` directly; they go
through a two-stage device-mapper stack (`internal/common/dm`):

- `kubusan-lower-<name>` maps 1:1 onto the LV device.
- `kubusan-upper-<name>` is the device handed to CSI. Its table starts
  as all-`zero` and is switched to linear-on-lower only when the LV is
  actually activated.

This gives two properties: uninitialized regions always read back as
zero (relevant after expansion — a test in `tests/t/resize-rwo.sh`
depends on it), and the size visible to the upper layers can be updated
atomically via `dmsetup suspend/loadtable/resume`.

## Snapshots and restores

A snapshot of a thin volume is a read-only LVM thin snapshot LV inside
the source volume's pool — i.e. its bits live on the shared storage,
not on any node, and it exists independently of whether the source is
attached.  Like any thin LV it can only be *active* where its pool is
active (dm-thin metadata does not support concurrent activation; this
is also why multi-node access uses NBD).

Filesystem-mode volumes take exactly this path (issue #85): the thin
snapshot captures the raw volume, file system included, and on restore
the file system is simply already there when the destination is first
staged — `NodeStageVolume` formats only blank volumes (`blkid` detects
the captured file system, which is also grown onto a larger destination
on first mount).  Nothing below the CSI controller layer knows about
file systems; volume mode matters in exactly two places:
`CreateSnapshot` records the source's file system in
`Snapshot.spec.filesystem`, and `CreateVolume` rejects restore or clone
requests whose volume mode (or file system type, when both sides name
one) cannot consume the captured bytes.  Without further action a
Filesystem snapshot is crash-consistent — equivalent to the state after
an unclean shutdown (user-facing explanation:
docs/1-getting-started.md, "Snapshots of Filesystem volumes").

Opt-in *quiescing* (issue #97) adds a freeze phase around snapshot
creation, triggered by the `kubusan.io/quiesce` parameter on the
`VolumeSnapshotClass` and recorded on `Snapshot.spec.quiesce`.  The
orchestration follows the driver's division of labour: the cluster
manager never touches a file system — it requests the freeze on
`Volume.status.freeze` (requested-by, deadline, one slot per node) and
holds the request until the thin snapshot capture proves the LV
exists — the cluster manager records that success on `Snapshot.status`
(the `Available` condition, `sizeBytes`, `observedGeneration`) and
only then releases the request.  The node
daemon owns its own mounts: it freezes with the `FIFREEZE`/`FITHAW`
ioctls (found by device number in its mount table, never by a stale
path), reports per-node results back onto the request, and runs a
watchdog that guarantees release — a request whose deadline passed or
whose snapshot vanished is thawed, confirmed or not, and a freeze that
survives a crash of the node agent itself is caught by the startup
sweep, because a FITHAW against an unfrozen superblock - which the
kernel answers with EINVAL ("nothing frozen"), translated by the driver
into a clean no-op - needs no memory and no ownership check.  The
request window is 30 seconds: a snapshot that
does not make it inside a window thaws on its own (the nodes release
at the deadline) and the manager aborts the attempt - withdrawing any
capture that had not landed - with a `KubusanFreezeTimeout` event, so
a hung participant cannot stretch the freeze, and a retried attempt
freezes fresh - but a retry that keeps failing backs off (10 s,
doubling to a 60 s cap, reset only by a capture that lands) so a dead
data path cannot storm the volume with requests and events.  A file system nobody
mounts on this node skips its slot: the node agent finds no mount of
it in the node's mount table — there is nothing to freeze — and a
partitioned node must not be able to hold the snapshot hostage.  (Scope today: staging rejects multi-node
mounts of a Filesystem volume, so "one slot per node" is exercised by
exactly one node; the protocol is written for the multi-node case of
the day Filesystem RWX lands.)
Guest-level quiescing (qemu-guest-agent) stays a complementary feature
the driver cannot perform from outside the VM.

Restoring (`Volume.spec.contents.cloneSnapshot` / `cloneVolume`) does
not pin the new volume to the snapshot's node: the controller creates a
temporary snapshot of the snapshot, activates the destination pool
transiently on the source pool's node, and populates the destination
with `dd conv=sparse` (`tests/t/snapshot-cross-node.sh` proves the
end-to-end cross-node flow).  Afterwards the destination activates
wherever its consumer runs.

Copy efficiency follows from thin provisioning: `dd conv=sparse` seeks
past all-zero blocks, so regions the source never wrote (they read as
zero) are neither copied nor provisioned in the destination pool.
Data of *deleted* files, however, is still "written" and is copied;
issuing discards before snapshotting (mount option `discard` or
periodic `fstrim`, in a VM also its guest fstrim) unmaps those blocks
in the pool so they read as zero and are skipped as well.  A true
O(1) clone would require volumes to share one thin pool (snapshot LV
instead of copy); KubuSAN's pools are per volume for isolation and
quota accounting, so the copy remains O(written data) with
O(source size) sequential reads.

## Volume expansion

`ControllerExpandVolume` grows the `Volume` spec; the cluster and node
controllers then extend the LV and (for attached thin volumes) swap the
`kubusan-lower/upper` tables to the new size, exactly the same machinery
for both volume types.  What differs is the last step:

- **Block** volumes are done there — consumers see the grown device
  directly, so the controller answers `NodeExpansionRequired=false`.
  Note that the table swap re-derives the device's kernel read-only
  state from the new table and thereby clears a `BLKROSET` a read-only
  publish had set; the node controller re-applies and verifies
  read-only immediately after the resume for volumes whose access modes
  declare read-only (issue #300, see [docs/1, "Read-only
  mounts"](1-getting-started.md#read-only-mounts)).
- **Filesystem** volumes additionally need the file system grown to the
  device.  The controller answers `NodeExpansionRequired=true` and
  kubelet calls `NodeExpandVolume` on the consuming node
  (`internal/csi/node/expand.go`), which runs `resize2fs` on the
  (mounted) device for ext2/3/4 or `xfs_growfs -d` against the staging
  target for xfs.  The call is idempotent; while the node-side device
  growth has not converged yet it fails so kubelet retries.  When a
  filesystem volume is mounted *after* an offline expansion
  (`resize-offline`), `NodeStageVolume`'s resize-on-mount covers it.

## NBD data path

Thin volumes are active on exactly one node (where the pool is
activated). All other nodes access them via NBD:

- The NBD *server* is the `qemu-storage-daemon` sidecar of the
  node-controller-manager, driven over QMP on a Unix socket
  (`internal/common/nbd/server.go`): `blockdev-add` for the LV path,
  `nbd-server-add` per export. Exports are coordinated cluster-wide via
  `NBDExport` CRs (spec: export name, host, size, set of clients;
  status: `Available` condition and the URI).
- The NBD *client* is the `nbd-client` binary invoked on the consuming
  node (`internal/common/nbd/client.go` via
  `commands.NBDClientConnect`). The URI is stored as the client device's
  `/sys/block/nbdX/backend` identifier so a later disconnect can verify
  it still belongs to the same export (TOCTTOU-guarded in
  `commands.NBDClientDisconnect`). With the TLS gate on, that forensic
  identifier carries the `nbdtls://` scheme — the API URIs keep their
  `nbd://` shape, and disconnects accept both spellings across a gate
  flip.

An export exists only while it actually serves someone: when exactly
one node is interested in a thin volume, that node activates the LV
locally and the node controller creates **no** `NBDExport` — the
export-setup pass returns early unless at least two nodes are
interested (`reconcileThinNBDSetup`, `internal/manager/node/volume_node_controller.go`).
`kubectl get nbdexports` coming back empty is therefore the *expected*
serving shape for single-consumer volumes, including RWX volumes with
only one active consumer, which are deliberately served from the local
LV without the network hop. The export appears with the second
interested node; the exposure described below likewise only exists
while an export is served.

This data path is **unauthenticated by default**: the daemon listens
on TCP 10809 of the node-controller-manager pod with no TLS and no
auth, so any workload that can reach that port can read and write
every export while it is served. TLS-x509 has shipped (issue #374)
behind the `KUBUSAN_NBD_TLS` feature gate — while the gate is
`disabled`, the shipped default until its minor-version flip, the
plaintext posture above holds. Enabling it puts TLS on both ends:
`tls-creds-x509` with a cluster-internal CA the operator generates
(Secret `kubusan-nbd-tls`) plus a default-deny `authz-list` on the
qemu server, and nbd-client's embedded userspace proxy on the client
(no kernel TLS support needed); the decision record is
[docs/13-nbd-tls.md](13-nbd-tls.md). Since issue #317 the reachability side is
contained **by default** regardless of the gate, in both install paths: the
`deploy/kubernetes/csi/nbd-restrict.yaml` NetworkPolicy is part of the
base install (and an operator operand), default-denying the pod source
class while host-originated traffic — the only legitimate source,
since node controllers run `nbd-client` in the host network namespace
— stays allowed; `nbd-allow.yaml` is the documented relaxation
companion, and the listener bounds its connection count
(`KUBUSAN_NBD_MAX_CONNECTIONS`, default 1024). Containment narrows
*who* can connect; until the gate is enabled it is all there is on the
wire. With the gate disabled run KubuSAN in trusted clusters; see
"Known exposure" in
[SECURITY.md](../SECURITY.md).

### Activation handoff (drain handshake)

When the last consumer of a thin volume unstages from the node that
currently activates it (`ThinPoolLv.Spec.ActiveOnNode`) while other nodes
still consume the volume over NBD, activation must migrate. Deactivating
the LV (`lvchange -an`) under live clients interrupts their in-flight
reads with EIO, so the migration runs as a handshake instead of a race
(`internal/manager/node/activation_handoff.go`):

1. The side that wants the export to stop sets status condition
   `Draining` on the `NBDExport` (event `ActivationDrainStarted`). The
   export keeps serving.
2. Clients observing `Draining` on their export first suspend their dm
   stack — completing in-flight I/O against the healthy export — then
   disconnect and leave `spec.clients`. An empty `spec.clients` is the
   ack log: a client only disappears from it once its I/O path is gone.
3. Only then does the old owner stop the export and deactivate; the new
   owner claims `ActiveOnNode` (the node controllers refuse to flip the
   claim while a `Draining` export still holds clients), activates and
   re-exports, and clients reconnect through the normal attach flow.
   Clients experienced a bounded I/O pause, never EIO.  A node that has
   claimed the activation but not yet activated the LV locally leaves the
   transitional dm stack (suspended, zero placeholder lower) alone:
   reality-sync AUTO-REPAIR treats that window as designed rather than as
   a crash wedge, and it never tears down a device with openers —
   `dmsetup remove --force` on an open device takes it away from its
   holder, whose I/O would then fail with EIO.  The attach flow swaps the
   lower device with a single atomic `dmsetup load` +
   `dmsetup resume --noflush` pair once the local LV is active, which
   completes queued I/O instead of failing it.
4. A client that never acks must not wedge the migration: the condition's
   `lastTransitionTime` is a 30 s deadline, after which a Warning event
   `ActivationHandoffTimeout` is recorded and the abrupt teardown
   proceeds (the pre-#60 behavior as deliberate fallback).  The wait for
   `spec.clients` to empty is bounded too: past the deadline, clients
   whose node is provably unhealthy (Node object gone from the cluster, or
   its `Ready` condition not `True`) are pruned from `spec.clients` with a
   Warning event `ActivationDrainPrunedClients` naming them, because a
   dead node can never send the `DisconnectClient` that the release waits
   for.  Clients on `Ready` nodes are never pruned, an unreadable Node is
   kept, and `Volume.spec.attachToNodes` is left alone - that list is the
   cross-node single-writer guard, changed only by the forced takeover
   below.

The protocol is watch-driven and crash-safe (every step is idempotent and
observable in the API), and a drain request that becomes unnecessary is
retracted so clients may reconnect.

### Forced takeover

If the node that activates a volume (`ThinPoolLv.Spec.ActiveOnNode`)
dies, the drain handshake has nothing to handshake with: the volume
stays pinned to the dead node until it rejoins, and consumers cannot
restart anywhere else in the meantime. The escape hatch is an explicit
operator command (`internal/manager/node/force_takeover.go`): the annotation
`kubusan.io/force-activate` on the `Volume` CR, with the
takeover node's name as its value. The named node then, on its next
reconcile of the volume:

1. claims `Spec.ActiveOnNode` for itself, skipping the drain gate (the
   export died with its host; its registered clients have no server to
   ack and are hung anyway);
2. activates the thin pool and thin LV locally and stamps
   `Status.ActiveOnNode`, overriding the "wait for the other node to
   deactivate" hold; the dm stack and a fresh `NBDExport` come up
   through the unchanged attach flow, and surviving NBD clients
   reconnect through the normal watch-driven attach path.

Every takeover emits event `ActivationForcedTakeover` on the `Volume`
and the `ThinPoolLv` and latches status condition `ForceActivated=True`
on the `ThinPoolLv`. The annotation is a **one-shot command** (v0.16
review): it arms the takeover and keeps its effect — through
idempotent, watch-driven retries — until activation is established on
the named node, and the driver then CONSUMES it, removing the
annotation (`consumeForceTakeover`, `internal/manager/node/force_takeover.go`;
the CSI staging path runs the same consumption in
`internal/csi/node/stage.go`). Consumption is itself level-triggered:
a crash between the owner stamp and the annotation removal is
completed by the next reconcile, and a manager restart mid-takeover
converges through the same watches. The `ForceActivated` latch
deliberately releases only when the pool deactivates on the takeover
node — never merely because the annotation went away: consumption
removes the annotation itself, and the stand-down guard for the fenced
owner needs the truthful latch while the takeover result stands.
Annotating the SAME node name again re-arms a fresh takeover (docs/1
runbook). A
stale owner that rejoins later sees `ActiveOnNode` naming another node
and stands down: it neither deactivates the pool nor touches the new
owner's status bookkeeping. Between the rejoin and its kubelet's
`NodeUnstageVolume` (the issue #44 sweep cannot be relied on as a timer)
its stale `spec.attachToNodes` entry would win the raw claim order, so
the node recorded in `Status.ActiveOnNode` — the one actually holding
the activation — is pinned to the head of the claim queue while it is
still interested; the rejoined node simply consumes the volume through
the takeover node's export instead of flipping the claim back. As a
last line, a node whose claim moved without its own unstage refuses
`lvchange -an` while the `Volume` still lists it in `spec.attachToNodes`
(a live mount may still consume the device).

**The precondition is operator judgment, not driver knowledge**: the
previous owner MUST be confirmed powered off or otherwise fenced. LVM
activation is exclusive in practice, and activating a thin LV while its
old owner still holds it writable risks on-storage corruption. This is
why there is no automatic takeover and why the command, the events and
the log lines name the asserted node loudly. See the operator runbook in
docs/1-getting-started.md.

## Distributed locking

All nodes manipulate the same VG, so LVM-level coordination is required
at all times:

- `lvmlockd` with the `sanlock` backend runs on every node — as the
  dedicated `kubusan-lockd` DaemonSet (a Go supervisor that starts
  sanlock and lvmlockd together and restarts the pair as one unit), so
  the hosts need no lock-stack installation; if an administrator does
  run lvmlockd natively on a node, the lock pod stands down there and
  takes over if the host daemon disappears.  The pod has its own
  lifecycle (update strategy `OnDelete`, rolled node-by-node by the
  operand reconciler), and after any restart its supervisor re-takes
  this node's sanlock leases — lockspace plus every active LV — before
  settling into supervision, so a killed lock pod never leaves
  activated volumes lockless for long.  The VG is a
  shared lockspace on the LUN itself. Every `lvm` invocation uses a
  per-VG `--devicesfile` (`commands.Lvm*` helpers) plus the shared-VG
  `--config` block so KubuSAN only ever
  touches its own VGs.
- Volume ownership tags are stored in LVM itself (`lvcreate --addtag
  <domain>/binding=<munge(namespace/name)>`); a tag-based monotonic
  counter emulation on top of LV tags is used for population bookkeeping
  (`commands.LvmLvUpdateCounterIfLower`).

### Pool activation gates

A node refuses to activate a thin pool until three preconditions pass
(`gatePoolActivation`, `internal/manager/node/thinpoollv_node_controller.go`):

1. the VG's lockspace answers `lvlockstart` — while it does not, the
   pass defers without an error, because a lockspace that is down
   would leave every LVM command racing for its leases;
2. the pool's `lv_attr` reports no needs-check flag
   (`commands.LvmThinPoolNeedsCheck`) — a flagged pool is refused with
   status condition `ThinPoolNeedsCheck` and a Warning event of the
   same name, because activating damaged thin-pool metadata can wedge
   every mapping in the pool;
3. a pre-activation validation of the pool's `_tmeta` answers
   checkable — a zeroed or damaged superblock is refused with status
   condition `ThinPoolMetadataUnreadable`, a flagged one with
   `ThinPoolNeedsCheck`.

A deferral that no external event would otherwise wake re-arms a 20 s
timer (`poolActivationDeferralRequeue`, same file): a lockspace that
comes up late, or a takeover owner that died before releasing its
claim, then never stalls the pool's first activation until some
unrelated API event arrives. Repair guidance for flagged pools is in
the operator guide
([docs/5-operator.md](5-operator.md#when-a-pool-reports-thinpoolneedscheck)).

## Reconciliation idioms

- **Level-triggered node assignment.** `ThinPoolLv.Spec.ActiveOnNode`
  encodes "pool work is pending" (`thinpoollv.recalcActiveOnNode`): set
  to the local node when work appears, cleared when the pool is idle. A
  pool is never stolen from a node that already owns it.
- **`WatchPending` instead of blocking.** Blob/NBD helpers never sleep
  waiting for Kubernetes state; they return `util.WatchPending` so the
  reconciler returns and re-runs when the watched object changes
  (`internal/manager/common/util/watch.go`).
- **Message-matched idempotency.** External commands are wrapped so
  "already done" outcomes are suppressed by matching the tool's error
  text (`LvmLvCreateIdempotent` matching "already exists",
  `DmsetupCreateIdempotent` matching "resource busy", etc.).
- **Monotonic sizes.** `Volume.Spec.SizeBytes` may only grow, and
  `Status.SizeBytes` records what was achieved; the CSI
  `ControllerExpandVolume` waits for status to catch up.

## Crash assumptions (historic inventory, with status)

This section was the working inventory *behind* the recovery wave:
upstream roadmap item "Recovery after power failure", whose motivation
was hardened into reproducible verdicts by the spike in
[docs/4-power-failure-spike.md](4-power-failure-spike.md). It dates
from before v0.16/v0.17, when KubuSAN had been developed and tested
against API-server failures but not against power loss. Each item now
carries its status against the code of this branch; where a mechanism
closes an item, its file is named.

1. **Intent pins survive node death.** `ThinPoolLv.Spec.ActiveOnNode`
   and `Volume.Status.AttachedToNodes` describe intent of a specific
   node. If that node dies, nothing re-homes or releases them
   (`recalcActiveOnNode` deliberately never steals an assigned node).
   — **Still open** as an automatic behavior; the only release path
   is the manual [forced takeover](#forced-takeover) (issue #65).
2. **sanlock leases expire only by timeout.** Activation on another node
   blocks while a dead node's leases persist; there is no
   `lvmlockctl --kill/--release` automation.
   — **Still open.** The `lockd` supervisor re-takes *this* node's
   leases after its own restarts (`internal/lockd`) but never releases
   a foreign node's; forced takeover skips the drain handshake, not
   the lease timeout.
3. **Idempotency guards match expected messages only.** The wrappers in
   `internal/common/commands` suppress a fixed set of "already done"
   strings; a *partial* execution (LV created but tag not added, thin
   pool activated but status not written) is retried, but nothing ever
   garbage-collects what a crashed process left behind.
   — **Closed for orphans with proof of ownership:** the orphan-LV
   reclaim (`internal/manager/node/orphan_reclaim.go`) deletes LVs in
   KubuSAN volume groups whose owning CR is gone, under the narrow
   predicate documented there (KubuSAN ownership tag present, CR
   absence re-checked immediately before deletion, LV older than this
   process). Untagged leftovers are still only reported, never
   deleted.
4. **qemu-storage-daemon state is rebuilt only from CRs at connect
   time.** After a crash, orphaned QMP block devices, stale exports, or
   leftover `nbd-client` devices on consuming nodes are not reconciled
   against reality; there is no periodic "world vs. CR" comparison.
   — **Closed for the client side.** `nbd.SweepGone`
   (`internal/common/nbd/client.go`) releases inherited `nbd-client`
   connections whose `NBDExport` CR no longer exists (issue #86,
   recorded in `docs/8-stale-nbd0-connection-lifecycle.md`), and the
   volume reconcile AUTO-REPAIRs a connection whose export vanished
   mid-life (`reconcileThinNBDCleanup`,
   `internal/manager/node/volume_node_controller.go`).
5. **NBD client devices may dangle.** `NBDClientConnect` allocates
   `/dev/nbdX` devices; nothing scans for devices whose backend URI
   points at an export that no longer exists.
   — **Closed:** that exact scan is `nbd.SweepGone` (item 4); the URI
   is recorded as the device's backend identifier precisely to make
   the check possible.
6. **Device-mapper tables are assumed consistent after reboot.**
   `kubusan-lower/upper` devices are created on demand by the node
   controllers; nothing validates existing dm state against CR status
   after an unclean restart.
   — **Closed:** the reality-sync pass
   (`internal/manager/node/reality_sync.go`) runs inside the attach
   flow, grows the backing LV before any table is loaded and rebuilds
   a SUSPENDED or zero-table device from LVM reality (docs/4 finding
   NF-11, scenario S4).
7. **Mid-create population is all-or-nothing.** Copying a data source
   (`DataSourceCompleted`) is restarted from scratch after a crash; a
   half-written destination is not detected as such.
   — **Still open** (no resume/checkpoint logic exists).
8. **Dirty page cache is assumed to survive dm table reloads.** Growing
    an attached volume swaps the `kubusan-lower/upper` linear tables
    (`internal/common/dm/dm.go` suspends with `--noflush`). Observed in
    the mini-lab: buffered writes that were still cached (visible to the
    consumer pod) never reached the thin LV after an online expansion —
    an LVM snapshot of the volume saw zeros. Whether `--noflush`, the
    thin-pool resize ordering, or a crash window is to blame is open;
    the mini-lab smoke test works around it (`sync` after writes,
    snapshot before expansion) and the spike must isolate it.
   — **Still open:** the root-cause question was not closed by the
   spike, and the workaround stands.

9. **Pod lifecycle survives node-plugin restarts cleanly.** Observed in
   the mini-lab: when the node (or the driver pods) is killed while a pod
   has a mounted volume, `NodeUnpublish`/`NodeUnstage` never complete and
   the API-server object stays in Terminating/Failed for ever — every
   later `kubectl delete pod --wait` blocks on that zombie until it is
   force-deleted (and a stale `VolumeAttachment` may need removal too).
   — **Partially closed.** The permanent variant had a concrete root
   cause (docs/4 NF-12): `NodeUnpublishVolume` answered `NotFound` for
   a deleted volume, which poisons kubelet's teardown loop forever;
   the driver now answers success ("already unpublished") for unknown
   volume ids (`internal/csi/node/publish.go`). The transient zombie
   while the node plugin is down remains, as observed in the spike's
   S6 run — teardown completes when the plugin returns.
10. **Volume finalizers progress after the referencing snapshot is
    gone.** Observed in the mini-lab: deleting a PVC while a
    VolumeSnapshot still references its volume leaves the internal
    Volume stuck with a `deletionTimestamp` even after the snapshot is
    removed — the finalizer never resumes, so the LV is leaked until an
    operator strips the finalizer by hand.
     — **Closed:** the snapshot controller reclaims never-bound
     Snapshot CRs stranded by a gone source volume and detects the
     external side abandoning them (issues #92/#93,
     `reclaimStrandedSnapshot` and neighbors in
     `internal/manager/cluster/snapshot_controller.go`, recorded in
     `docs/9-orphaned-snapshot-create-wedge.md`); deleting the
     stranded CR lets the origin Volume's deletion cascade finish.

11. **Block-mode staging paths survive device rebuilds.** The node
    plugin replaces kubelet's staging directory with a symlink to the
    volatile `kubusan-upper` dm device; after a crash the device is gone
    but the symlink persists, and kubelet's `MkdirAll` fails with "not a
    directory" *before* `NodeStageVolume` is ever called, so the driver
    cannot heal it (mini-lab finding NF-16; fixed by clearing the stale
    symlink when the controller rebuilds that exact device).  The clear
    is gated on a local pod still consuming the volume (issue #65
    live-run): with no local pod, kubelet is running the volume's
    teardown instead, and a device swap racing `UnmountDevice` can make
    it skip `NodeUnstageVolume` entirely — `spec.attachToNodes` keeps a
    stale entry no kubelet will ever remove, `DeleteVolume` answers
    "volume is still staged", and only the issue #44 sweep can unwind
    the wedge.
     — **Closed** (NF-16, fixed as described; the gating on a local
     consuming pod is the issue #65 live-run refinement).

The recovery wave did attack these one at a time, and roughly where
this inventory pointed: the reality-sync it asked for is built
(`internal/manager/node/reality_sync.go`), and items 3-6 and 9
(partly)-10-11 are closed by the mechanisms named above — validated
against real node crashes in the lab (docs/10, scenarios S1/S2/S4/
S6/S7). Items 1, 2, 7 and 8 remain the open frontier: they need
answers beyond reconcile-time repair (automatic intent re-homing,
foreign lease release, resumable population, and the `--noflush`
page-cache question). Findings from the systematic power-loss spike
remain tracked in `docs/4-power-failure-spike.md`.

## Thin pool auto-expansion

KubuSAN-managed thin pools must grow before they run out of data or
metadata space; a fully allocated metadata LV (`_tmeta`) wedges the
entire pool, and a full data LV blocks all new allocations and
snapshots.  Upstream LVM solves this with the dmeventd `thin` plugin,
which watches monitored pools and runs `lvextend --use-policies` when
the `activation/thin_pool_autoextend_*` policy in the `kubusan`
metadataprofile (threshold 95%, percent 20) is crossed.  **We cannot
rely on dmeventd:** RHCOS — the base image of OpenShift nodes — ships
lvm2 *without any event-processing plugins*, so even a correctly
configured and monitored pool can never auto-extend there
([issue #22](https://github.com/kubusan-csi/kubusan/issues/22)).

Therefore the node controller performs the expansion itself
(`internal/manager/node/autoextend`).  After the ThinPoolLv node
reconciler has confirmed that the pool exists and is active on this
node, it probes usage with a single read-only call:

```
lvs --devicesfile <vg> --reportformat json --nosuffix --units b \
    -o lv_name,lv_size,data_percent,metadata_percent <vg>/<pool>
```

When `data_percent` or `metadata_percent` reaches the threshold, the
driver performs the equivalent of `lvextend --use-policies` with
explicit math, capped by the volume group's free space
(`vgs ... -o vg_free`):

* **data** — new total size `ceil(current * (1 + percent/100))`,
  via `lvextend --devicesfile <vg> --autobackup y --size <new>b`.
* **metadata** — preferred when both exceed (metadata exhaustion is
  fatal), `lvextend --devicesfile <vg> -L +max(4 MiB,
  current_tmeta * percent/100)b <vg>/<pool>_tmeta`.

Polling continues via `ctrl.Result{RequeueAfter: <interval>}` only
while the pool is active on this node; inactive pools generate no
periodic work.  Because usage can only be measured (and extended) on
an active pool, work that is pinned to a node through
`Spec.ActiveOnNode` and needs a live pool — thin LV creation
(snapshots included) and extension — *activates the pool on demand*
on the assigned node: a snapshot taken against a quiet, deactivated
volume briefly activates its pool, lets this pass measure and extend
it if needed, creates the snapshot LV, and the pool deactivates again
when the requesting controller clears `Spec.ActiveOnNode`.  This is
pool activation only — no Volume attach, staging or NBD export — so
taking a snapshot never starts data services on the snapshotting
node.
The `kubusan` metadataprofile is *not* changed: on
hosts that do run dmeventd with the thin plugin, both mechanisms apply
the same policy and running them concurrently is harmless (`lvextend`
errors about an already-matching size are suppressed, so the operation
is effectively idempotent).

The usage-probe pattern (JSON report; usage fields reported as empty
strings when the pool is inactive → skip) mirrors the proven approach
in [openshift/topolvm](https://github.com/openshift/topolvm),
`internal/lvmd/command` (Apache-2.0 licensed).

### Configuration knobs (node pod environment)

The in-driver auto-extender is configured through the
`KUBUSAN_AUTOEXTEND_*` variables. The user-facing reference —
defaults, owning workload, meanings, and the remaining `KUBUSAN_*`
knobs — lives in
[docs/1-getting-started.md](1-getting-started.md#tuning); the
auto-extend defaults mirror the `kubusan` metadataprofile so in-driver
and dmeventd behaviour agree.

### Operator-visible contract when the VG runs dry

If usage crosses the threshold but the volume group has **no free
space left**, lvextend cannot help; the pool is genuinely full.  The
node controller then:

* logs at error level naming the pool and volume group,
* emits a Warning event `ThinPoolFull` on the ThinPoolLv object,
  rate-limited to one per hour per pool, and
* sets the ThinPoolLv status condition `Expandable` to
  `False` (reason `VGFreeExhausted`) until capacity is added, after
  which it returns to `True` (reason `VGFreeAvailable`).

Successful expansions emit a Normal event `ThinPoolExtended` including
the old and new size.  Operators should alert on `ThinPoolFull` /
`Expandable=False` and grow the underlying volume group (e.g. by
adding PVs) well before that point.
