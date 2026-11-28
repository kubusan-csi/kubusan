# Power-failure spike (Phase 4a) — observed crash behaviour of the KubeSAN driver

This document records the systematic hard-crash experiments run against
the mini-lab to turn the ten [crash assumptions](2-architecture.md)
into *observed* verdicts, and to ground the upcoming automatic-recovery
feature in reproducible facts. Everything below was executed 2026-11-18
on the lab described here; every scenario is re-runnable via
[`tests/lab/power-fail.sh`](../tests/lab/power-fail.sh).

> **Note:** this spike predates the November 2026 rename to KubuSAN
> ([docs/7](7-kubusan-rename.md)); device, namespace and storage-class
> names below have been swept to the current `kubusan-*` forms so the
> commands stay copy-pasteable, but narrative references (including the
> API group in the T3 heading) may still show the old names.

**Reading the verdicts** — per scenario we distinguish:

* **PASS** — after the crash the cluster self-healed with zero manual
  steps and the expected end state.
* **FAIL** — convergence needed operator intervention or silently ended
  in a wrong state.
* **note/obs** — recorded deviation or side observation that does not
  fail the scenario's core question.

## Methodology

1. Drive the cluster into an operation-specific *trigger state*
   (volume mounted, CreateVolume in flight, …).
2. `tests/lab/vm-ctl.sh kill` — SIGKILL of the qemu process: no ACPI,
   no unmount, no k3s shutdown. The closest we get to yanking the power
   cable on a single machine.
3. `vm-ctl.sh start` and wait for: ssh → *fresh* kubelet registration
   → driver pods Ready. The wait uses `status.nodeInfo.bootID` matched
   against the VM's live `/proc/sys/kernel/random/boot_id`, because the
   Ready condition stored in the datastore is stale-True after a crash
   (`kubectl wait --for=condition=Ready` happily matches it — a
   measurement trap worth remembering).
4. Verify the scenario's invariant (data, size, dm tables, LV↔PV
   correspondence) and time each recovery step.
5. Crash windows are verified *after the fact* (PVC events, LV
   creation timestamps vs. boot time) — no verdict is claimed for a
   window that was not demonstrably hit.

Single-node limitations, stated up front:

* **Assumptions 1 and 2 (intent pins, sanlock leases)** can only be
  observed in their degenerate same-node form. The node that "died" is
  the node that comes back; nothing has to be re-homed and no lease
  contends. `lvmlockd`/`sanlock` are **not installed** in the lab VM,
  so lease behaviour (assumption 2) is entirely untested here.
* **Assumptions 4/5 (qemu-storage-daemon, NBD clients)**: on a single
  node volumes are consumed through local device-mapper —
  `lsblk | grep nbd` is empty in every scenario. The
  `qemu-storage-daemon` runs with an NBD server even in the lab but is
  (re)spawned with the node plugin, so after a full host crash it is
  rebuilt from CRs — precisely what assumption 4 describes as the only
  rebuild path. The scenarios where qsd *outlives* the plugin (S6
  deletes the plugin pod; qsd restarts with it here) did not produce
  stale exports. Multi-node NBD dangling remains untested.
* k3s is single-server; the control plane and the driver die together,
  so every scenario is simultaneously a control-plane crash test.

## Lab environment changes made during the spike

These were required to make the measurements truthful; details in
`tests/lab/README.md`.

1. **qemu cache=none** (`vm-ctl.sh`, commit "tests: lab disk must honour
   flush semantics"). With the default writeback cache, writes
   *acknowledged* by the guest vanished across `kill -9` — crash
   experiments measured a non-durable disk, not a crashed machine.
2. **k3s datastore: SQLite/Kine → embedded etcd.** The lab's default
   datastore is Kine/SQLite, whose connection string contains
   `_synchronous=NORMAL` (kine `DefaultParams`): in WAL mode SQLite does
   *not* fsync per commit. Probe: `kubectl create configmap X` →
   acknowledged (rv observed) → immediate power kill → X gone, 3/3 runs,
   with observable torn state (PVC object rolled back while a related
   PV had already lost its claim ref, orphan LV on disk). That is a
   *plausible real-world property of default single-node k3s*, but for
   KubeSAN recovery experiments it is pure noise: the control plane
   itself must be a durable baseline. The VM was migrated to
   `cluster-init: true` (embedded etcd) and re-deployed; after that,
   acknowledged writes survived power kills 2/2.
   **New VMs from `vm-create.sh` still get the SQLite default** — see
   the README for the migration one-liner (tracked as finding **NF-15**).

## Recovery time baseline (measured, boot → healthy)

| milestone | observed range (7 crash boots) |
| --- | --- |
| VM ssh reachable | 16–19 s |
| kubelet freshly registered (node Really Ready) | 17–30 s |
| kubusan-system driver pods all Ready | 34–56 s |
| app pod remounted after crash (S1) | within the 34–56 s window |

The driver is Ready within ~1 minute on a 2 GiB VM; recovery features
that re-check reality "some seconds after boot" will land inside that
window.

## T3 matrix results (lab cluster A — OpenShift bare metal —, 2026-11-23, driver 7e8cab0 incl. #58 fix, kubesan.io)

Executed with `tests/power-fail-external.sh` on the 3-node bare-metal
OCP cluster with real shared-LUN SAN storage; data integrity through
reader pods. Node crashes run sysrq-b from a privileged executor pod
(kubectl debug has no privileged//host plumbing) and every crash
scenario is only accepted with **observed reboot evidence** (node
`bootID` change and/or a NotReady phase before the Ready rejoin):

| scenario | result | note |
|---|---|---|
| S1  crash node with mounted, fsync-writing volume | **PASS** | rejoined, pod remounted, counter survived |
| S2  crash controller node mid CreateVolume (150 Gi) | **PASS** | PVC converged to Bound after rejoin |
| S4  crash node mid expansion of a mounted volume | **PASS** | expansion converged (cap 4Gi) and the writer remounted after the crash; first crash-mid-resize proof for the fork (T1 had failed S4 deterministically pre-#37) |
| S6  driver pod kill under load (no reboot) | **PASS** | fsync loop continued after plugin restart |
| S7  double crash before drivers Ready | **PASS** | healed after second crash |

Honesty note: an earlier run the same day reported S1/S2/S7 PASS while
the crashes had in fact never fired — `kubectl debug node/...` failed
`chroot /host` (`Operation not permitted`) and the error was swallowed;
the "Ready" wait then trivially passed. S6 (no crash needed) was valid.
The executor-pod crash mechanism and the bootID proof requirement above
close that fake-PASS channel.

(The single-node T1 runs above remain the reference for S3/S5.)

## S1 — crash with a mounted, actively (fsync-)written volume — PASS

Setup: 2 Gi thin volume mounted in a pod; a durable marker written +
`sync`; a background loop writing `/data/counter` + `sync` every second;
`kill` 8 s later.

Observed after boot:

* k3s restarted the pod; `NodeStage`/`NodePublish` succeeded without
  manual input; `findmnt` source `/dev/mapper/kubusan-upper-pvc-…`.
* marker intact, `counter` contained its last synced value, new writes +
  sync worked immediately.
* LVM: all thin LVs came back **active** (`twi-aotz--`) via ordinary LVM
  auto-activation at boot; `dmsetup` shows the full lower/upper set
  rebuilt by the node controllers.
* `sudo dmesg | grep ext4` showed no errors and no journal recovery
  lines — the volume's journal was clean (everything was synced), which
  is the expected best case.
* No VolumeAttachment objects exist at all: the CSIDriver disables kubelet
  attach (`attachRequired: false`), attach is the driver's own
  `Volume.Status.AttachedToNodes` bookkeeping — which recovered correctly
  on the same node (degenerate form of assumption 1: **not reproduced**
  single-node).

Manual intervention: none. **PASS**.

## S2 — crash while CreateVolume is in flight — PASS

Setup: `kubectl apply` PVC, `kill` after 2 s. Verified mid-flight: the
`Provisioning` event predates the kill and no PV existed; no LV existed
yet either.

After boot the external-provisioner retried and converged:

```
s2-thin   Bound   pvc-76022238-…   2Gi   RWO   kubusan-thin
48s  Normal  ProvisioningSucceeded  persistentvolumeclaim/s2-thin  Successfully provisioned volume pvc-76022238-…
```

* Orphan check compares LV UUIDs (`pvc-…`, `thin-pvc-…`) against PV +
  Volume-CR names — **no orphan LVs** (a count-based check is useless:
  every thin volume owns 4 LVs).
* The volume mounted and took writes right away.

Assumption 3 (partial execution is retried, but never garbage
collected): the retry converged in this window. The nastier window —
crash *between* `lvcreate` and PV creation — was not reliably hit in a
durable-control-plane run; in one run during the SQLite phase an orphan
LV `pvc-2ae58760-…` was observed with no PV behind it (manual
`lvremove` needed), but that run predates the datastore fix and is
listed as **NF-14 / unconfirmed** rather than a clean verdict.

**PASS** for the tested window. **Assumption 3 stays open** for the
post-lvcreate window and motivates the reality-sync GC regardless.

## S3 — crash during continuous unsynced I/O — PASS

Setup: fs volume mounted; file A written + `sync`; then a 400 MiB
urandom `dd` with **no** sync started, `kill` 4 s into the write.

After boot:

* pod remounted; `durable.txt` (file A) intact.
* `dirty.bin` did not exist at all — not even a truncated file or
  inode; `dd-done` marker absent. The 400 MiB never reached the block
  device in a journaled transaction (ext4 commit interval ≈ 5 s > the
  4 s window): the filesystem on the thin LV was simply *clean*.
* `dumpe2fs -h` on the mount source: no error counters; no
  `ext4 … error/recover` lines in dmesg.

Verdict: journalling did its job; un-synced data was lost entirely,
which is POSIX-correct behaviour, **not** corruption. Assumption 8 is
about dirty cache being lost *specifically across dm table reloads
while expansion is running* — a plain crash cannot reproduce it (there
is no table swap here), and S4 (§ below) shows the expansion crash
fails long before data-level questions. The smoke test's `sync`
workaround remains necessary; the S3/S4 combination narrows assumption
8 to the expand path and *away from* the plain power-loss path.

## S4 — crash mid expansion of a mounted block volume — **FAIL (2/2, deterministic)**

The headline finding. Setup: 2 Gi **block** volume mounted in a pod
(raw marker written with `conv=fsync`), PVC patched to 3 Gi, `kill` 3 s
later. Run identically twice; both runs ended in the same wedge.

After boot the control-plane view looks healthy and is *wrong*:

```
NAME       STATUS  VOLUME                                     CAPACITY
s4-block   Bound   pvc-6a6ee852-e071-4548-80b7-4e709e6d91af   3Gi
45s  Normal  VolumeResizeSuccessful  persistentvolumeclaim/s4-block  Resize volume succeeded
```

Reality:

* backing thin LV **still 2 Gi** — `lvs`:
  `thin-pvc-6a6…  2.00g` (the post-boot retry never performed the LVM resize);
* the node controller rebuilt `kubusan-lower-pvc-6a6…` with a
  **`0 6291456 zero` placeholder table** and left it **SUSPENDED**:
  `State: SUSPENDED / table: 0 6291456 zero`;
* every reconcile *does* try to fix it and fails — the correct 3 Gi
  linear table is rejected because the backing LV is too small:
  `dmsetup resume --noflush … failed: Invalid argument` (repeated every cycle);
* consumer I/O on the block device **hangs forever** — `dd` from the
  pod and from the host never return (the upper device maps onto the
  suspended lower); `blockdev --getsize64` does return 3 Gi, so even
  the size probe lies;
* `Volume` CR says `status.sizeBytes=3221225472` == spec: the driver
  recorded success **before the backing store was resized**.

Manual intervention that heals it (verified):

```
sudo lvresize --devicesfile kubusan -y -L 3G kubusan/thin-pvc-6a6ee852-…
```

The next reconcile's `load`+`resume` then succeeds; `kubusan-lower`
goes ACTIVE with `0 6291456 linear …`, the pod's device reads the
pre-crash marker, size 3 Gi. (Second reproduction healed the same way
and then deleted cleanly.)

Verdicts: **assumption 6 CONFIRMED — and worse than assumed**: after an
unclean reboot the dm state is not merely "unvalidated" but actively
broken (SUSPENDED + placeholder table), and the controller's self-repair
loop cannot converge because the size reality lags the recorded status.
**New finding NF-11**: expansion success is recorded before the LVM
resize is durable, and the crash window leaves a permanently wedged,
I/O-hanging device with a falsely-successful PVC/status.

## S5 — crash during snapshot→clone copy — PASS

Setup: source block volume with a 1 KiB marker + **400 MiB of random
data** (deliberately not zeros — a half-written clone would be
undetectable otherwise) + its full `md5`; VolumeSnapshot ready; clone
PVC + pod applied; `kill` 3 s later. Verified mid-copy: the clone's LV
was created 10:23:03, boot was 10:23:11 — the copy was in flight at the
kill.

After boot: clone PVC converged to Bound, pod ran, and the full payload
checksum on the clone matched the source md5. The snapshot LV was
cleaned up, no orphans.

Assumption 7 **CONFIRMED as documented**: the copy is restarted from
scratch (the destination LV is reused — no re-`lvcreate` — and the
half-written content is simply overwritten); nothing *detects* the
half-written state, and in this test that was harmless because the full
re-copy guarantees the final state. With slow large copies the redo
cost is real, but correctness held.

## S6 — driver-pod-only kill (no reboot) — recorded, two findings

Setup: fs volume mounted with a synced 1 Hz writer; `delete pod
csi-node-plugin-…` (DaemonSet respawns it).

* **I/O through the existing mount continues** across the deletion
  (counter kept incrementing: 4 → 8 while the plugin was gone) —
  kernel mounts and dm devices are independent of the plugin process.
* **New attaches succeed while the node plugin is restarting** — a fresh
  PVC+pod became Running during the restart window.
* **Assumption 9 — reproduced, with an important nuance**: `kubectl
  delete pod` of a pod whose node plugin was just deleted **blocks**
  (stuck `Terminating`, `--timeout` exceeded, 2/2 runs). But a focused
  follow-up probe showed the zombie **completes on its own ~30–60 s
  after the new plugin instance comes Ready** (NodeUnpublish +
  NodeUnstage then succeed, log-verified). So for the *driver-pod-kill*
  variant on a live node the damage is transient — every scripted
  `kubectl delete --wait` inside a ~1 min window after a driver restart
  still needs the `--timeout`+force pattern, but the cluster does not
  need manual rescue.
* **NF-12 (new finding): `NodeUnpublishVolume` returning gRPC
  `NotFound` poisons kubelet forever.** Observed on a volume deleted
  underneath a Terminating pod: kubelet retries
  `UnmountVolume.TearDown … rpc error: code = NotFound desc = volume
  not found` every ~2 min **indefinitely**; the loop survives even a
  full k3s datastore rebuild (it lives in kubelet's on-disk desired
  state under `/var/lib/kubelet/pods/<uid>/`), and only stopped after
  the pod's kubelet directory was removed manually. The CSI spec
  requires COs to treat `NOT_FOUND` from `NodeUnpublishVolume` as
  success; since kubelet demonstrably does not (v1.37), the practical
  fix is on the driver side: return success for unknown volume ids in
  `NodeUnpublishVolume`/`NodeUnstageVolume`.

## S7 — double crash (kill again before drivers are Ready) — PASS

Setup: mounted + synced volume; kill; boot; kill again the moment ssh
came up (k3s definitely not Ready); boot.

* etcd (embedded, single member) recovered both boots; no corruption,
  `/readyz` green; app pod restarted; synced data intact and writable.
* No worse wedge than a single crash. The k3s journal accumulates
  thousands of noisy "error" lines around boot (leader election,
  cache-sync races) — cosmetic in this experiment.

## Assumption verdict summary

| # | assumption (short) | scenario | verdict |
|---|--------------------|----------|---------|
| 1 | intent pins survive node death | S1, S7 | NOT REPRODUCED (degenerate same-node form heals; cross-node case untestable) |
| 2 | sanlock leases expire only by timeout | — | NOT TESTED (no lvmlockd/sanlock in lab) |
| 3 | idempotency retries, nothing GCs | S2 | PARTIAL — retry converged pre-LV-creation; post-lvcreate window unconfirmed (NF-14); GC still missing |
| 4 | qsd state rebuilt only at connect | S6, S7 | NOT REPRODUCED single-node (qsd restarts with plugin; rebuilt from CRs) |
| 5 | NBD clients may dangle | all | NOT REPRODUCED single-node (no NBD on the local path at all) |
| 6 | dm tables assumed consistent after reboot | S4 | **CONFIRMED (worse)** — SUSPENDED + `zero` placeholder table, self-repair loop cannot converge, I/O hangs forever |
| 7 | mid-create copy restarted from scratch | S5 | CONFIRMED (and final state correct) |
| 8 | dirty cache lost across expansion table swap | S3, S4 | NOT REPRODUCED by plain crash (S3 clean); S4 fails earlier at the dm/size layer; open question narrowed to the expand table-swap path |
| 9 | pod lifecycle survives node-plugin restarts | S6 | CONFIRMED — deletes block ~15–20 s+; transient zombie (self-heals once plugin returns); permanent variant only via NF-12 |
| 10 | Volume finalizers progress after snapshot gone | S5 not reproducible; **observed otherwise** | CONFIRMED via different trigger: a Volume CR whose LV was removed externally stays stuck at `deletionTimestamp` with its finalizer forever, silently (no reconcile error) — operator must strip it |

## New findings proposed for the inventory (#11 ff.)

* **NF-11 — expansion records success before reality**: `Volume` status
  size reaches the new size without the LVM thin LV ever being resized;
  post-crash the node controller loops `dmsetup resume → EINVAL` against
  a SUSPENDED `kubusan-lower` with a `zero` table, the PVC shows
  `VolumeResizeSuccessful`, and consumer I/O hangs in D state forever.
  Manual `lvresize` to `spec.sizeBytes` is the only escape. (S4)
* **NF-12 — `NotFound` from NodeUnpublish poisons kubelet**: infinite
  kubelet teardown retries that even survive a control-plane rebuild;
  driver should return success for unknown volume ids. (S6)
* **NF-13 — externally-removed LV wedges Volume deletion**: with the LV
  gone underneath it, the Volume CR never completes deletion and logs
  nothing; finalizer strip is manual. (side-observation during S4/S2
  cleanup — same finalizer-progress family as assumption 10)
* **NF-14 — orphan LV window in provisioning (unconfirmed)**: one
  acknowledged-PVC-crash produced `pvc-2ae58760-…` on disk with no PV
  (observed during the pre-etcd phase; needs re-confirmation with the
  durable control plane).
* **NF-15 — lab/control-plane durability (platform, not driver)**:
  qemu writeback caching and default k3s Kine/SQLite
  (`_synchronous=NORMAL`) both lose *acknowledged* writes across a hard
  kill; power-loss testing requires `cache=none` + embedded etcd (fixed
  in the lab; new VMs need the migration — see lab README).
* **NF-16 — force-deleted RWX block pod leaves a zombie bind mount**:
  `kubectl delete pod --force --grace-period=0` for a pod that had a
  raw-block RWX volume skips `NodeUnpublishVolume`, so kubelet's bind
  mount of `/var/lib/kubelet/.../volume-device` onto the
  `kubusan-upper-*` device survives; the driver's cleanup then cannot
  remove the dm device (device busy) and re-attaching the volume to
  another node stalls until the stale mount is removed — only a node
  reboot or hand-patching the pod object away clears it.  Recovery
  should reconcile kubelet's device/bind-mount state (or detect
  force-deletion via the `node.kubernetes.io/out-of-service` taint).
  (observed on a 3-node OpenShift cluster)

## Recommendations for the recovery implementation

Grounded only in what was observed above:

1. **Reality-sync at boot (node controllers)** — on startup and
   periodically, diff the world against CRs for:
   * `kubusan-lower/upper-*` devices: a device that is `SUSPENDED` or
     carries a `zero` placeholder table must be torn down and rebuilt
     from LVM reality, not waited on (S4's loop never self-heals).
   * size reality: ensure the thin LV is at `Volume.Spec.SizeBytes`
     *before* loading/resuming linear tables (resize first, then
     table) — this single ordering makes S4 self-healing (the manual
     `lvresize` proved the rest of the machinery works).
   * orphan LVs: UUIDs on disk (`pvc-…`/`thin-pvc-…`) without a Volume
     CR or PV (beyond a grace period) → report (and later, GC).
2. **Never record success before it is on disk**: expansion must set
   `Status.SizeBytes` (and surface CSI success) only after the LVM
   resize is durable; the S4 wedge is a status-lies problem as much as
   a dm problem.
3. **NodeUnpublish/NodeUnstage must return success for unknown
   volumes** (NF-12) so kubelet teardown completes instead of looping
   forever against deleted state.
4. **Deletion robustness**: a Volume CR being deleted with its LV
   already gone must complete and drop the finalizer (NF-13) — "already
   gone" *is* success, mirroring idempotency-create.
5. **Lease/intent pins and NBD reconciliation (assumptions 1, 2, 4,
   5)**: unchanged by these runs — single-node cannot validate them;
   keep them on the recovery backlog for the multi-node (T2) harness.
6. **Recovery timing**: driver Ready ≈ 40 s after boot in the lab; a
   reality-sync pass should trigger right after controller start-up and
   not assume the app pods wait politely — S1 showed kubelet remounts
   within the same window (a good thing: correct mounts are rebuilt,
   nothing races the sync in a harmful way, but the sync must not be
   late relative to first I/O).

## Draft acceptance criteria for automated power-failure tests

Derived from the observed behaviours; each maps to a `power-fail.sh`
scenario:

* **AC-S1**: after `kill`+`start`, within 120 s the app pod is Running,
  the last synced marker is readable, new synced writes succeed, and no
  manual step was taken.
* **AC-S2**: after a mid-provisioning crash, within 180 s the PVC is
  Bound and mountable; `comm` of LV UUIDs vs PV+Volume names is empty
  (no orphans).
* **AC-S4**: after a mid-expansion crash, within 240 s: PVC capacity ==
  requested AND `lvs` size == requested AND no kubusan dm device is
  SUSPENDED AND a bounded read of the block device returns the
  pre-crash marker (currently FAILS — acceptance means this goes green
  without manual `lvresize`).
* **AC-S5**: after a mid-copy crash of a *random-data* clone, the
  clone's payload md5 equals the source's within 300 s.
* **AC-S6**: deleting the csi-node-plugin pod (a) does not interrupt I/O
  through existing mounts, (b) allows a new PVC+pod to attach during the
  restart, (c) an app-pod delete issued during the restart completes
  within 120 s after the new plugin is Ready without force-deletion.
* **AC-S7**: two crashes with no healthy boot between them leave the
  cluster fully functional (`/readyz`, driver Ready, data intact) — no
  state is worse than after a single crash.
* **Global**: `tests/lab/smoke.sh` passes after any scenario sequence.

## Reproducing

```console
$ tests/lab/power-fail.sh s1   # or s2 … s7; exit code = PASS/FAIL
```

Each scenario is self-cleaning and starts from a running VM (it boots
one if a previous scenario left it off). Remember NF-15: the VM must
run `cluster-init: true` with `cache=none` for these results to hold.
