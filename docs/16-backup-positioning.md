# Backup positioning: what KubuSAN does, and what your backup tool does

This is the user-facing answer to a question the README's last line
raises (*"use at your own risk and keep backups"*): what does "keep
backups" mean when the storage is KubuSAN? The design-side rationale
lives in [docs/14, the position paper](14-day2-operations.md#position-paper-backup-is-veleros-or-restics-not-kubusans);
this page is the operational home — the boundary, the docking points,
and a concrete recipe. It describes the **released** driver, and it is
written the way [docs/15](15-alert-runbooks.md) writes alerts: state
what the driver proves, hand over the rest by name.

## The line, in one table

| Job | Owner | Ship state |
|---|---|---|
| Produce a consistent point in time | **KubuSAN** — `VolumeSnapshot` via the CSI snapshot API, class `kubusan.io` | shipped; lab-proved in [docs/10](10-test-status.md) |
| Re-materialise a volume from that point | **KubuSAN** — PVC `dataSource` (restore), PVC-as-source (clone) | shipped; lab-proved |
| Scheduling, retention, verification, restore orchestration | **your backup tool** (Velero; restic/Kopia-based operators) | KubuSAN deliberately does not build this |
| Off-cluster / off-host copies | **your backup tool's data plane** | KubuSAN deliberately does not build this |

In one sentence: KubuSAN covers *backup* in the sense of
"create a consistent point and get a volume back out of it", and
stops exactly there. Everything that turns points-in-time into a
backup *service* is a product layer above the driver — and the
project's stance is to integrate with that layer through the standard
APIs, not to re-implement it.

## What the driver provides today

**Snapshots.** A `VolumeSnapshot` against the driver's default
`VolumeSnapshotClass` `kubusan.io` (created by the operator once the
external-snapshotter CRDs exist, [docs/5](5-operator.md); part of the
kustomize snapshot tree, [docs/1 Step 1C](1-getting-started.md#step-1c--install-without-an-operator-kustomize))
is a read-only LVM thin snapshot inside the source volume's pool:
instant creation (`readyToUse` ~3 s measured,
[docs/10](10-test-status.md)), bytes on the shared storage, independent of whether the source is
attached ([docs/2, "Snapshots and restores"](2-architecture.md#snapshots-and-restores)).
Consistency semantics: crash-consistent by default; the beta
`kubusan.io/quiesce` class parameter adds a bounded freeze window for
Filesystem-mode sources
([docs/1, "Snapshots of Filesystem volumes"](1-getting-started.md#snapshots-of-filesystem-volumes)).
Both facts a backup scheduler needs — synchronous creation and
copy-on-write consuming the source pool (which auto-extend follows) —
are in [docs/12, "Snapshots of running VMs and backup automation"](12-storage-modes.md#snapshots-of-running-vms-and-backup-automation).
On a Linear volume `CreateSnapshot` answers `Unimplemented` — Linear
has no snapshot capability at all, and no workaround in the driver.

**Restore.** A PVC created with `dataSource` pointing at a
`VolumeSnapshot` produces a new volume carrying the captured bytes;
the destination's StorageClass selects the mode it lands in. For Thin
destinations the copy is sparse — restore cost is **O(written data),
not O(volume size)**, and zero/unwritten regions are skipped
([docs/12](12-storage-modes.md#snapshots-of-running-vms-and-backup-automation);
[docs/2](2-architecture.md#snapshots-and-restores)). This is not a
paper promise: the flow runs in the lab canon (`tests/t/snapshot.sh`,
`vm-snapshot-restore`, `vm-snapshot-restore-block`) and its verdicts
are on record in [docs/10](10-test-status.md).

**Clones.** The same machinery in the other direction: a Thin volume
(or KubeVirt `csi-clone`) can use a live PVC as source; because each
volume owns its thin pool this is a `dd conv=sparse` population from a
temporary LVM snapshot, not an O(1) pointer copy
([docs/12, "CSI clone"](12-storage-modes.md#mode-matrix)).

Taken together: "produce a consistent point in time, and turn it back
into a volume" — the *primitive* every backup product is built on —
is shipped, documented, and lab-proved. What follows is what it
deliberately is not.

## What the driver does not do — and will not

1. **No delta/incremental transport over the thin-pool boundary.**
   `thin_delta`/`thin-send-recv` (LVM's thin-delta tool) is
   **explicitly not pursued** as a replication or backup transport.
   The feature-options analysis parked it — Variant D, verbatim:

   > **Variante D (Async-DR aus Thin-Deltas, `thin_delta`/`thin-send-recv`
   > über NBD/ssh):** parken — Backup-Terrain (Velero/restic),
   > RPO-Risiko bei Eigenbau.
   > — `ai-workspace/kubusan-feature-options-replikation-dedup-kompression.md`

   (issue [#483](https://github.com/kubusan-csi/kubusan/issues/483)
   records the same verdict as *"nicht verfolgt"*). The reasoning, in
   full in
   [docs/14](14-day2-operations.md#position-paper-backup-is-veleros-or-restics-not-kubusans):
   shipping delta replication over NBD/ssh would make KubuSAN a
   backup product by accident — transfer scheduling, integrity
   verification, retention and an ssh-transport security story would
   all become ours, while this project's differentiator is
   *correctness on shared SAN storage*, not dm-thin feature breadth.
2. **No backup/restore orchestration.** No schedules, no retention
   policies, no verification runs, no application hooks, no
   cross-cluster restore workflows. Those are the product layer; the
   driver exposes the primitives through the standard CSI APIs and
   lets that layer consume them.
3. **No off-host copies.** A snapshot's bytes live in the source
   volume's thin pool — on the shared LUN, in the cluster. Getting
   snapshot *content* to another site is a data-mover job, and the
   driver neither performs it nor claims to.

## Where the ecosystem docks

**Velero (CSI-native).** Velero's CSI integration schedules
`VolumeSnapshot` objects and owns restore workflows, retention and
scheduling; its data mover is what ships snapshot *content* to object
storage. The docking point is the standard CSI snapshot API itself —
and the `VolumeSnapshotClass` `kubusan.io` is exactly what Velero
picks up. KubuSAN contributes what it is good at: sub-second
`readyToUse` thin snapshots, documented consistency semantics, and
the `kubusan.io/quiesce` opt-in for Filesystem volumes. Which drivers
a given Velero version's data mover supports is Velero's matrix to
state, not ours — verify it against your version before relying on
it; this project's lab (docs/10) proves the driver-side primitives,
not third-party tools.

**restic / Kopia / K8up / Kanister (file-level).** These tools back
up *files* out of a mounted Filesystem-mode volume. They work above
the file system and are untouched by what the driver does underneath:
they need nothing from KubuSAN beyond a mounted volume, and they are
the **only** backup option for Linear volumes, which have no
snapshots at all ([docs/12, "Linear — pros and cons"](12-storage-modes.md#linear--pros-and-cons)).

Both paths fail the same honest way on Linear — no `VolumeSnapshot`
exists to schedule — which is a reason to choose the mode with
backup in mind ([docs/12](12-storage-modes.md#vm-workloads-the-common-case)),
not a gap the driver papers over.

## The recipe (verified primitives only)

Everything here is the flow the lab canon runs; the names are yours.

1. **Snapshot** (same object as
   [docs/1, Step 4](1-getting-started.md#step-4--first-volume)):

   ```yaml
   apiVersion: snapshot.storage.k8s.io/v1
   kind: VolumeSnapshot
   metadata:
     name: my-snapshot
   spec:
     volumeSnapshotClassName: kubusan.io
     source:
       persistentVolumeClaimName: my-pvc
   ```

2. **Wait for `readyToUse`** — seconds for a Thin source:

   ```console
   kubectl get volumesnapshot my-snapshot
   ```

3. **Restore** — a new PVC naming the snapshot as its source, on a
   Thin StorageClass:

   ```yaml
   apiVersion: v1
   kind: PersistentVolumeClaim
   metadata:
     name: restored-pvc
   spec:
     storageClassName: <your-thin-class>
     accessModes: ["ReadWriteOnce"]
     resources:
       requests:
         storage: <size ≥ snapshot>
     dataSource:
       kind: VolumeSnapshot
       apiGroup: snapshot.storage.k8s.io
       name: my-snapshot
   ```

   The destination comes up with the captured bytes (a Filesystem
   volume's captured file system is detected, not reformatted, and
   grows to a larger destination on first mount,
   [docs/2](2-architecture.md#snapshots-and-restores)).

4. **Off-cluster:** that is your backup tool's job — a Velero
   schedule over these snapshots, or a file-level agent over
   Filesystem volumes. KubuSAN adds nothing at this step, by design;
   the primitive in step 1 is the hand-off.

## See also

- [docs/14, "Position paper"](14-day2-operations.md#position-paper-backup-is-veleros-or-restics-not-kubusans) —
  the design-side rationale and the `thin_delta` decision's full
  context (issue
  [#483](https://github.com/kubusan-csi/kubusan/issues/483) gap 3)
- [docs/12, "Snapshots of running VMs and backup automation"](12-storage-modes.md#snapshots-of-running-vms-and-backup-automation) —
  the facts backup schedulers need per mode
- [docs/1, "Snapshots of Filesystem volumes"](1-getting-started.md#snapshots-of-filesystem-volumes) —
  crash-consistency and the quiesce opt-in in detail
- [docs/capability-levels.md](capability-levels.md) — where the
  Full Lifecycle level (and this page's place in it) is defined
