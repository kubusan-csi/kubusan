# Storage modes: Thin and Linear

There is **one CSI driver — `kubusan.io`** — with **two volume modes**.
Thin and Linear are not two plugins, two deployments or two feature
sets bolted together: each `StorageClass` picks one mode with its
`mode` parameter (default `Thin`), and every volume created by that
class is provisioned accordingly — a `Thin` volume lives in an LVM thin
pool, a `Linear` volume is a fully allocated linear LV. Everything else
(volume groups, snapshots, NBD sharing, controllers) is shared
machinery. The mode matters in exactly two places in the driver: what
operations the volume can serve (table below), and how data is moved
when a volume is populated or grown.

## Mode matrix

Today's behavior (released v0.25.15). "Block" / "Filesystem"
refer to the PVC's `volumeMode`.

### Matrix stamp and release gate (issue #566)

The stamp in the line above records the version these rows were last
validated against. `release.sh` checks it at every cut (the *release
matrix gate*, issue #566): it refuses to release when the stamp names
neither the cut version nor its predecessor — a release must not be
approved ahead of the recorded matrix — and it fails whenever this
table and the install-guide view in
[docs/1](1-getting-started.md) contradict each other on their shared
cells (snapshots, online/offline expansion, per-node read-only).
Re-stamping deliberately is *not* one of `release.sh`'s version bumps:
the stamp only moves with a full acceptance round recorded in
[docs/10](10-test-status.md) that re-validates the rows. The
v0.25.15 stamp rides the full acceptance of v0.25.15 on the
OCP 5.0.5 trio (2026-12-29, 36/0/8 + green Level-3 proof round) in
docs/10; the row set itself is
current since the XFS-parity (2026-11-27), quiescing (PR #98) and
cross-mode (#611/#616/#617) rounds.
The earlier stamp (v0.17.1) had lagged eight releases — the defect
issue #566 describes.

| Feature | Thin | Linear |
|---|---|---|
| `volumeMode: Block` | ✅ | ✅ |
| `volumeMode: Filesystem` (RWO) | ✅ ext4/xfs | ✅ ext4/xfs |
| VolumeSnapshot | ✅ instant; crash-consistent, `kubusan.io/quiesce` opt-in (Filesystem) | ❌ `Unimplemented` |
| CSI clone (volume as *source*) | ✅ `csi-clone` strategy | ❌ rejected at creation |
| Created from snapshot/clone source (*destination*) | ✅ sparse copy | ⚠️ Block only, full copy |
| Expansion, online | ✅ while attached | ❌ only while detached |
| Expansion, offline | ✅ | ✅ (FS grows on next mount) |
| Read-only access (ROX / `readonly` publish) | ✅ per-node | ✅ per-node |
| RWX (multi-node Block) | ✅ short-window tuned (NBD) | ✅ native, no overhead |
| Overcommit | ✅ sparse + auto-extend | ❌ fully allocated |
| Capacity planability | ⚠️ needs quotas | ✅ hard guarantee |
| Performance characteristics | local on owner; NBD remote; COW | native everywhere; thick zeroing (Block-only tail pass) |
| Power-failure recovery evidence | ✅ scenario runs | ⚠️ shared machinery, untested specifically |

Notes per row:

- **VolumeSnapshot** — a snapshot is a read-only LVM thin snapshot
  inside the source volume's pool: creation is instant (~3 s
  `readyToUse` measured, [docs/10](10-test-status.md)) for both
  `Block` and `Filesystem` volumes. Without further action the capture
  is crash-consistent; the VolumeSnapshotClass parameter
  `kubusan.io/quiesce: "true"` adds a bounded freeze window on the
  mounting node — Filesystem sources only (a Block volume has no file
  system for the driver to freeze). See
  [docs/1, "Snapshots of Filesystem volumes"](1-getting-started.md#snapshots-of-filesystem-volumes).
  On a Linear volume `CreateSnapshot` fails with
  `Unimplemented: snapshots are only supported on thin volumes`
  (`internal/csi/controller/snapshot.go`).
- **CSI clone** — cloning a Thin volume (`dataSource` pointing at
  another PVC, KubeVirt `csi-clone`) is supported and *efficient*, but
  it is **not** an O(1) pointer copy: because each volume owns its
  thin pool, the driver takes a temporary LVM snapshot of the source
  and populates the destination with `dd conv=sparse` — cost scales
  with written data, not volume size, and zero/unwritten regions are
  skipped ([docs/2, "Snapshots and restores"](2-architecture.md#snapshots-and-restores)).
  A Linear volume cannot serve as clone source at all
  (`InvalidArgument: cannot clone from a linear volume`,
  `internal/csi/controller/volume.go`) — which is exactly why
  KubeVirt/CDI must use the `copy` clone strategy against a Linear
  StorageClass.
- **Created from a source (restore)** — a Linear *destination* is
  allowed (the source snapshot must be of a Thin volume): the driver
  copies the bytes in and pre-wipes the thick target. Filesystem-mode
  Linear volumes created by contents are not covered by the support
  matrix in [docs/1](1-getting-started.md) ("Planned").
- **Expansion** — Thin volumes grow while attached: the controllers
  extend the LV and swap the device-mapper wrapper live
  ([docs/2, "Volume expansion"](2-architecture.md#volume-expansion));
  Block consumers see the grown device directly, Filesystem volumes
  are grown online with `resize2fs`/`xfs_growfs`. An expansion request
  for an *attached* Linear volume is rejected with
  `FailedPrecondition: linear volume can only be expanded offline`
  (`internal/csi/controller/volume.go`); offline it extends normally,
  and a Filesystem volume grows on the next mount.
- **Read-only access** — since v0.17.0-beta `NodePublishVolume`
  honours the CSI `readonly` flag on both modes instead of silently
  downgrading: Filesystem gets a read-only bind mount, Block sets the
  node's device read-only (`BLKROSET`). Enforcement is per consuming
  node; remote NBD consumers of a shared Block volume are not covered,
  and shared multi-node *Filesystem* volumes do not exist yet (see
  [docs/1, "Read-only mounts"](1-getting-started.md#read-only-mounts)
  and the support matrix there).
  The kernel flag belongs to the device, not to its device-mapper
  table, so a table reload — the size convergence of an attached
  volume, the rebuild after a crash or an activation hand-off —
  clears it: since issue #300 the node controller re-applies and
  verifies read-only after every such reload of a volume declared
  read-only, and raises a `ReadOnlyEnforceFailed` warning instead of
  reporting the volume attached when that fails.  The one window the
  kernel cannot close belongs to a consumer that already holds the
  device open.
- **RWX** — multi-node works for `Block` volumes in both modes; any
  multi-node `Filesystem` claim is rejected already at `CreateVolume`.
  Thin RWX means the pool is active on exactly one owner node and
  every other node reaches the data over NBD, with a drain handshake
  when activation migrates; it works best when the window of shared
  access stays short — this is tuned for how KubeVirt migrates a VM's
  storage during live migration
  ([docs/1, mode parameter](1-getting-started.md#storage-classes-and-claims)).
  A Linear Block volume is activated directly on every consuming node
  with no NBD in the data path and no sharing overhead — at the price
  of full allocation.
- **Overcommit / capacity planability** — Linear volumes consume their
  full size from the volume group immediately; a Linear class gives a
  hard capacity guarantee and is inherently bounded by the VG. Thin
  volumes are sparse and *can* be overcommitted; the driver extends
  thin pools by itself (data and metadata, without dmeventd), but
  overcommit should be governed by
  [resource quotas](https://kubernetes.io/docs/concepts/policy/resource-quotas/)
  as noted in [docs/1](1-getting-started.md#storage-classes-and-claims).
  A `Thin` pool is created automatically on first use — one pool per
  volume, named after the volume's `ThinPoolLv`, starting at ≤1 GiB
  and auto-extended (probe every 30 s, grow at 95 % usage; with
  `KUBUSAN_FORECAST_WINDOW` set, the observed write rate extends
  earlier — the 95 % stays the always-on backstop; see the Tuning
  section in docs/1).
- **Performance characteristics** — Thin: full-speed local I/O on the
  node that owns the pool; remote nodes pay an NBD hop (plaintext TCP
  unless the `KUBUSAN_NBD_TLS` gate is enabled — see
  [SECURITY.md](../SECURITY.md) and
  [docs/2](2-architecture.md#nbd-data-path)); copy-on-write onto the
  shared pool adds occasional write amplification. Linear: native LVM
  activation everywhere and no thin metadata in the I/O path; the
  price is up front — thick creation and extension zero the allocation
  by default (the `wipePolicy` parameter, `Full` default vs
  `UnsafeFast`, only affects Linear volumes; new Thin space always
  reads back zero for free).  What the Linear wipe actually
  guarantees, and what it does not:

  - It is *inbound* protection — the wipe guards the **next** tenant
    of the same volume group against the previous one's bytes, because
    LVM recycles extents inside the VG. It happens on creation and on
    extension, runs as a Block-only tail pass with a safe-offset
    counter so expansion neither re-zeroes already-written data nor
    exposes un-zeroed space; a Filesystem volume deliberately skips the
    wipe ("Filesystems, or an explicit UnsafeFast wipe policy, can skip
    this wipe" — `internal/manager/node/volume_node_controller.go`)
    because the file-system API does not let its consumer see those
    bytes in the first place. A clone or restore into a Linear volume
    gets a full-LV pre-wipe *before* the copy, on top of the tail pass.
    Both passes run the same zeroing primitive — `blkdiscard --zeroout`
    with a ranged `dd` zero-fill fallback — so the guarantee holds
    identically on devices without discard/write-zeroes support.
  - It is **not** a sanitizer. Deleting a volume frees the extents and
    stops the data being reachable; it does not scrub the physical
    medium, which keeps the old content until the volume group
    allocates those extents to a new volume. Retiring, donating or
    selling drives therefore calls for wiping them outside the driver —
    `wipefs`/`dd` against the block devices, or hardware sanitize —
    see [docs/1, "Keeping a Retain volume"](1-getting-started.md#keeping-a-retain-volume).
  - Thin needs no wipe at all: freshly allocated pool space reads back
    zero by design (see the bullet above).
- **Power-failure recovery** — the crash scenario matrix
  (S1/S2/S4/S6/S7, [docs/10](10-test-status.md#current-state--power-failure-scenarios-on-lab-a)
  and [docs/4](4-power-failure-spike.md)) passed on real hardware
  against **Thin** volumes. Linear volumes use the same
  reality-sync/self-healing machinery, but no Linear-specific crash
  runs are documented — we say so instead of promising what we have
  not measured.

## Thin — pros and cons

Pros:

- snapshots and clones supported (both `Block` and `Filesystem`) —
  instant capture, sparse-optimized copy on restore/clone
- online expansion while the consumer is attached
- sparse: unused space costs nothing; overcommit possible
- thin pools are auto-created and auto-extended by the driver itself
  (no dmeventd — works on RHCOS)

Cons:

- capacity is only soft unless you add quotas; a full pool must be
  extended (the driver does this automatically toward VG free space)
- multi-node access runs through NBD from a single owner node; long
  shared-access windows pay the extra hop
- one more layer (thin metadata, COW) in the I/O path

## Linear — pros and cons

> **Availability.**  Creating NEW Linear volumes works: StorageClasses
> with `mode: Linear` provision again (issue [#304](https://github.com/kubusan-csi/kubusan/issues/304)
> fixed).  The LV lifetime runs on the nodes — the cluster controller
> routes create, grow and remove through generation-aware `LinearLv`
> requests with first-writer election and safe-to-publish, see the
> architecture note below and
> [docs/2, Volume modes](2-architecture.md#volume-modes-and-the-blob-abstraction).
> Linear volumes that already existed are unaffected either way
> (attach, expand, snapshot rules, delete).  Validated on a three-node
> OpenShift 4.22 cluster with real SAN LUNs (2026-12-13), including a
> live lease failover of an in-flight request between nodes; the lab
> verdicts for Linear runs are recorded in
> [docs/10](10-test-status.md).

> **Architecture (issue #304).**  The Linear LV lifecycle runs where
> the host rights are: the cluster controller writes a
> generation-aware `LinearLv` request CR, a storage-eligible
> node-controller-manager claims it (first-writer election with a
> lease, same pattern as `ThinPoolLv`), executes
> `lvcreate`/`lvextend`/`lvremove` idempotently and reports
> `LVMComplete`; only then does the cluster controller publish the
> Volume (safe-to-publish), and population is directed to the LV's
> executor node instead of the cluster pod's node.

Pros:

- hard capacity guarantee: what the PVC asks for is reserved from the
  VG at creation — capacity planability is simple
- shared multi-node `Block` access natively: no NBD, no owner node,
  no sharing overhead
- no thin metadata or COW in the I/O path

Cons:

- no snapshots — therefore no clones, no snapshot-based backup at all
- expansion only while the volume is detached (`FailedPrecondition`
  otherwise)
- full allocation up front; creation/extension zeroes the data by
  default (`wipePolicy: UnsafeFast` exists for trusted clusters; the
  zeroing tail pass is Block-only — Filesystem-mode volumes skip it,
  see the performance note in the Mode matrix above)
- restores into a Linear volume (from a Thin snapshot) are full copies

## VM workloads (the common case)

**Default recommendation: `Thin` + `volumeMode: Block`.** That is the
combination the KubeVirt/OVirt-style workflow is built around, and the
one with the most validation behind it (the VM canon in
[docs/10](10-test-status.md#current-state--kubevirt-vm-tests-on-lab-a-official-canon-pr-90)
— boot, re-attach, clone, snapshot/restore, live migration, hotplug,
crash tests — runs against it):

- **Backups and clones work.** `VolumeSnapshot` of a running VM is
  instant and crash-consistent; CDI `csi-clone` for VM templates and
  `DataVolume`-from-snapshot restore both map onto supported driver
  operations. None of this exists on Linear.
- **Live migration fits Thin's shared-access model.** KubeVirt's
  storage live-migration briefly runs two nodes against the volume,
  then detaches the old one — exactly the short shared window Thin's
  owner-node + NBD design is tuned for (vm-live-migration: PASS).
  The full timed flow — export setup, drain handshake, activation
  handover — is sequenced in
  [docs/2, Live migration](2-architecture.md#live-migration-activation-follows-the-vm).
- **Resizing a VM disk works while the VM runs.** Expand the
  PVC/DataVolume; the driver grows the block device online and the
  guest sees the larger disk (the guest grows its own partition
  table/file system). On Linear you must stop the VM first.
- **Block mode is the natural fit for VM root disks:** no
  file-system layer in the hypervisor host, snapshots/restore of raw
  bytes, and the FS->FS conversion guards cannot bite.

**Choose Linear instead when:** you need a hard "this space is mine"
capacity guarantee (chargeback, strict multi-tenancy); your workloads
write every byte anyway and you want predictable thick performance;
you want long-lived *shared* Block access across several VMs/nodes
without the NBD hop; or you have a policy against thin provisioning /
dedup-style space sharing. Accept up front: no snapshots, no clones,
offline resize only.

### StorageClass examples

Thin (the default; `mode` shown explicitly for clarity):

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: kubusan-thin
  annotations:
    cdi.kubevirt.io/clone-strategy: csi-clone
provisioner: kubusan.io
parameters:
  lvmVolumeGroup: kubusan-vg
  mode: Thin
allowVolumeExpansion: true
```

Linear — because snapshots (and therefore CSI-side cloning) do not
exist on Linear, CDI must be told to copy data itself:

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: kubusan-linear
  annotations:
    cdi.kubevirt.io/clone-strategy: copy
provisioner: kubusan.io
parameters:
  lvmVolumeGroup: kubusan-vg
  mode: Linear
allowVolumeExpansion: true
```

With OpenShift Virtualization, also patch the matching
`StorageProfile` (same guidance as
[docs/1](1-getting-started.md#storage-classes-and-claims)):

```console
kubectl patch storageprofile kubusan-thin --type=merge -p '{"spec": {"claimPropertySets": [{"accessModes": ["ReadWriteMany"], "volumeMode": "Block"}, {"accessModes": ["ReadWriteOnce"], "volumeMode": "Block"}, {"accessModes": ["ReadWriteOnce"], "volumeMode": "Filesystem"}], "cloneStrategy": "csi-clone"}}'
```

### Snapshots of running VMs and backup automation

- Without extra options a snapshot of a *running* VM is
  **crash-consistent** — like pulling the plug: the file systems
  recover via journal replay after restore, but applications inside
  the guest may need to. This is generally fine for VM backups; it is
  not application-atomic.
- For deeper consistency, a VM with `qemu-guest-agent` should keep
  using the guest's own quiescing (`virt-freeze`, KubeVirt's snapshot
  mechanisms). The driver's `kubusan.io/quiesce` class parameter
  freezes the *host-visible* file system and exists for
  Filesystem-mode data PVCs; it cannot reach inside a VM's raw Block
  disk — there, guest-agent quiescing is the only option, and
  combining both gives the deepest guarantee
  ([docs/1](1-getting-started.md#snapshots-of-filesystem-volumes)).
- Facts that matter to backup schedulers:
  - the operator creates the default `VolumeSnapshotClass`
    `kubusan.io`; snapshot creation is synchronous from the caller's
    point of view and lands in seconds (measured `readyToUse` ~3 s).
  - Snapshot data lives in the **source volume's** thin pool:
    copy-on-write from a busy VM consumes pool space, which the
    driver's auto-extend keeps up with toward VG free space.
  - **Restore cost is O(written data), not O(volume size)**: restores
    sparse-copy, skipping regions that read as zero. Enabling discards
    (guest `fstrim` in VMs, `discard`/periodic `fstrim` in pods)
    shrinks both the pool footprint and the restore copies.
  - A snapshot request against a Linear volume fails — backup
    automation must target Thin classes.

## Quo vadis

Only what the repository's own docs and issues actually promise — no
release commitments:

- **Instant volume cloning via background copy** — open roadmap item
  in the [README](../README.md); would decouple clone availability
  from the copy's wall-clock time.
- **Shared (multi-node) Filesystem volumes** — refused at creation
  today, explicitly a "planned future feature" in
  `internal/csi/controller/volume.go`; the quiesce protocol already
  addresses every mounting node so it extends to that mode when it
  lands.
- **Topology constraints for volume groups** (VGs visible to only a
  subset of nodes) — noted as a future parameter in
  [docs/1](1-getting-started.md#storage-classes-and-claims).
- **Storage onboarding wizard** for VG discovery/setup/growth —
  [issue #131](https://github.com/kubusan-csi/kubusan/issues/131).
- **NBD data-path TLS** — tracked in
  [SECURITY.md](../SECURITY.md) / [docs/2](2-architecture.md#nbd-data-path);
  until it lands. The reachability side is contained by default since
  issue #317: the `deploy/kubernetes/csi/nbd-restrict.yaml`
  NetworkPolicy ships in both install paths (default-deny for pods,
  host-origin traffic allowed; `nbd-allow.yaml` relaxes it) and the
  listener caps its connection count (`KUBUSAN_NBD_MAX_CONNECTIONS`,
  default 1024). TLS/authentication is what remains; until it lands,
  run trusted clusters.
- **Watchdog/external fencing** — deliberately off today; evaluated
  as future work in [docs/1](1-getting-started.md#what-stays-manual--the-honest-list).
- Coexisting with **external freeze agents** (backup hooks running
  `fsfreeze`) needs a persisted ownership marker, tracked as future
  work (docs/1, "Freeze ownership").

## See also

- [docs/1-getting-started.md](1-getting-started.md) — install, full
  parameter reference, support matrix, tuning
- [docs/2-architecture.md](2-architecture.md) — why the modes behave
  the way they do (pools, NBD, expansion machinery)
- [docs/10-test-status.md](10-test-status.md) — what has been run
  against real clusters and KubeVirt VMs
