# Day-2 operations: maintenance, evacuation, rebalance (design draft)

> **Status: accepted (owner sign-off 2026-12-26, decisions D1–D7 as
> proposed); not implemented.** This document is the
> proposal stage of issue [#483](https://github.com/kubusan-csi/kubusan/issues/483)
> (capability level *Full Lifecycle*). No CRD, controller or CLI
> described here ships today. It exists so that triage and future
> implementation plans argue against a written design instead of
> inventing one mid-PR. When something lands, this doc gets a
> "shipped in v…" stamp per section, like the mode matrix in
> [docs/12](12-storage-modes.md) does.

## What this is about

Day-2 operations of the storage service expressed as CR operations
instead of runbooks. A large part of KubuSAN is already declarative;
what follows is the honest boundary line.

**Already declarative today** (CR or StorageClass-driven, no human
steps):

- snapshots and restores (`VolumeSnapshot`, [docs/12](12-storage-modes.md))
- volume expansion (online on Thin, offline on Linear)
- grow-only volume groups and thin-pool auto-extend tuning
  ([docs/1, Tuning](1-getting-started.md#storage-classes-and-claims))
- device inventory (`DeviceInventory`)
- operand rollouts: the operator drains the node workloads node-by-node
  through the drain handshake ([docs/5](5-operator.md#upgrade-contract-issue-482))

**Still a runbook today** — the gaps issue #483 names:

1. **Maintenance / evacuation of a node.** Cordon the node, get every
   KubuSAN workload off it, and move thin-pool activation to a
   surviving node. Today that is a human following
   [docs/1, "forced takeover"](1-getting-started.md#recovering-a-volume-pinned-to-a-dead-node-forced-takeover)
   per volume — and that runbook is for the *dead node* case; the
   planned-maintenance case has no tooling beyond `kubectl drain` plus
   hope that detach happens cleanly.
2. **Rebalance.** Move thin-pool activation between two *live* nodes
   (e.g. to spread load off a hot owner node) has no declarative path
   at all.
3. **Backup story.** Position vs Velero/restic is implicit. The
   positioning section below makes it explicit — including what we
   deliberately do *not* build.

The issue itself gates the whole level: *"Only pursue when there is
real community demand; the level is then a byproduct."*

## The activation reality (this constrains everything)

The design work would be trivial if activation were a routing
decision. It is not — it is an exclusive storage-layer lease. From
[docs/2, "Distributed locking"](2-architecture.md#distributed-locking)
and [docs/12](12-storage-modes.md):

- Each Thin volume lives in **its own thin pool**, and a thin pool is
  **active on exactly one owner node**. All other nodes reach the data
  over NBD. Activation exclusivity is enforced by `lvmlockd` with the
  `sanlock` backend — leases on the shared LUN itself, not API-server
  opinions.
- Moving activation between two *live* nodes is the **drain
  handshake** ([docs/2, "Activation handoff"](2-architecture.md#activation-handoff-drain-handshake)):
  the serving node marks the `NBDExport` `Draining`, remote consumers
  suspend their dm stacks, the target claims `Spec.ActiveOnNode`,
  activates, and export serving flips over. This machinery is proven —
  it is what KubeVirt storage live-migration rides on
  ([docs/2, "Live migration"](2-architecture.md#live-migration-activation-follows-the-vm)).
- Moving activation away from a *dead* node is **not** a handshake.
  sanlock leases expire only by timeout (crash assumption #2 in
  [docs/2](2-architecture.md#crash-assumptions-historic-inventory-with-status)
  is still open — no `lvmlockctl --kill/--release` automation), and
  forcing activation elsewhere while the old owner might still hold the
  device writable risks on-storage corruption. That is why the forced
  takeover runbook opens with *"Precondition — verify, do not assume:
  the node MUST be confirmed powered off or otherwise fenced."*
- A node that holds a **local mount** of a volume keeps the pool
  pinned: `lvchange -an` is refused while the `Volume` lists it in
  `spec.attachToNodes`. Activation only ever follows actual detach.
- **Linear volumes have no relocation concept**: they activate on every
  consuming node natively (no owner node, no NBD). Node maintenance
  for Linear workloads is therefore plain Kubernetes workload eviction
  — nothing storage-specific to orchestrate.

Two consequences for the design:

1. The declarative layer must **sequence and gate** existing
   mechanisms (detach → drain handshake → claim), never bypass them.
2. A dead node is a fundamentally different operation from a live one
   (fencing judgment is operator knowledge, not driver knowledge) — the
   design must keep that boundary loud, exactly as the annotation
   command `kubusan.io/force-activate` does today.

## CR proposal: `KubuSanNodeMaintenance`

A new kind in `kubusan.io/v1alpha1`, namespaced in the driver's
namespace like `Volume`/`ThinPoolLv` (it operates on those objects),
categories `kubusan`, shortName `kmaint`. One CR = one node operation
with an audit trail.

```yaml
apiVersion: kubusan.io/v1alpha1
kind: KubuSanNodeMaintenance
metadata:
  name: worker-3-2026-12-27        # operator-chosen; name is the audit handle
  namespace: kubusan-system
spec:
  nodeName: worker-3               # the node to evacuate / clear
  action: Evacuate                 # Evacuate | Rebalance (see below)
  targetNode: worker-5             # Rebalance: explicit destination;
                                   # Evacuate: optional preference only,
                                   # activation lands wherever the workload re-attaches
  pools:                           # optional restriction; default = every
    - pvc-0f2a…                    # ThinPoolLv of this VG active on nodeName
  assumptions:
    nodeFenced: false              # must be set true, with the force
                                   # field below, for the dead-node path
  force: ""                        # "" | "node-dead"; see Safety
  evictionPolicy: Refuse           # Refuse | Evict (PDB-respecting); see Safety
status:
  phase: Relocating                # see state machine
  conditions: [...]                # terminal-conditions style (issue #316 lineage)
  targets:                         # per-pool sub-state
    - pool: pvc-0f2a…
      state: Drained               # Pending | LocalDrain | Handoff | Done | Blocked
      activeOnNode: worker-5
  blockers:                        # in-use refusal report, uninstall-guard style
    - kind: Volume
      name: pvc-77bd…
      nodes: [worker-3]
      reason: LocalMount
```

Alternatives considered are in the open decisions (D1); the CR wins on
audit trail, multi-object state, and the `kubectl describe` story.

### State machine

```
            ┌──────────── validation fails ────────────┐
            ▼                                          │
Requested ──► Validating ──► Draining ──► Relocating ──► Done
            │       │            │             │
            │       │            │             ▼
            │       ▼            ▼         PartialDone   (some pools Done,
            │    Blocked      Blocked     (terminal,     others Blocked —
            │  (in-use)     (lease/pdb)                  operator decides)
            │       │
            └───────┴──► (condition True, re-check loop; NOT Failed:
                          clearing a blocker is a normal follow-up,
                          the CR resumes when it is gone)
```

- **Requested → Validating.** Admission-shaped checks run as the first
  reconcile pass: node exists; no other `KubuSanNodeMaintenance`
  targets the same node or claims an overlapping pool set (one owner
  per pool at a time); for `action: Rebalance`, target node is
  storage-eligible and its lockspace answers `lvlockstart`; the
  named `pools` actually report `spec/status.activeOnNode == nodeName`.
  Validation failure sets a terminal `Failed` condition — the user
  edits or deletes, the driver never guesses.
- **Validating → Draining.** The CR watches the node's KubuSAN
  attachments: every `Volume` with `status.attachedToNodes` (or
  pending `spec.attachToNodes`) on the node, every `ThinPoolLv` active
  there. In default `Refuse` mode nothing here is *done* to workloads —
  this is the in-use guard expressed per-node (see next section). With
  `evictionPolicy: Evict` the controller issues **Eviction API**
  evictions (PDB-respecting) for pods on the node that back those
  attachments, and waits. A workload rescheduled to another node will
  re-attach there — which *is* the relocation for that pool: the
  claim follows attach, per the level-triggered `ActiveOnNode` idiom
  ([docs/2](2-architecture.md#reconciliation-idioms)).
- **Draining → Relocating.** For pools whose consumers are all remote
  (no local mount left on the source node) but whose activation is
  still on the source: run the existing **drain handshake** toward the
  claimed target. For pools already relocated by re-attach: nothing to
  do — activation follows. Per-pool sub-state in `status.targets`.
- **Relocating → Done.** Every claimed pool reports
  `status.activeOnNode != nodeName` and no Volume of the node reports
  attachments. The CR is terminal; like the force-takeover annotation,
  completion must be **one-shot irreversible** — a finished
  maintenance CR never re-homes anything, so a stale CR cannot flip a
  future owner.
- **Abort.** Deleting the CR mid-flight is safe: nothing below the
  reconcile layer has destructive state — detach and the drain
  handshake are each independently safe to stop at a phase boundary.
  Aborted sets phase `Aborted`; already-relocated pools stay where
  they are (moving them back is a new operation, not a rollback).
- **Dead-node variant** (`force: "node-dead"`): skips Draining/
  Relocating-as-handshake and drives the per-pool **forced takeover**
  (the machinery behind `kubusan.io/force-activate`) instead — see
  Safety.

### Events and conditions

Terminal failures and recoveries fire Events on the maintenance CR
(mirrors the terminal-conditions work of issue #316 and the
uninstall guard's once-per-blocker-set Warning events), so
`kubectl describe kmaint <name>` tells the story end-to-end:
`MaintenanceValidationFailed`, `MaintenanceBlockedVolumesInUse`,
`MaintenancePoolRelocated`, `MaintenanceForcedTakeover`,
`MaintenanceComplete`.

## Refusal while in use — the uninstall guard, per node

The uninstall in-use guard (issue #347,
[docs/5](5-operator.md)) is the explicit model: *"refuse while in-use
volumes demand otherwise"*. It already collects exactly the right
blockers — every `Volume` with live or pending attachments of the CR's
VG, every `ThinPoolLv` active on a node
(`collectUninstallBlockers`, `internal/manager/cluster/kubusanstorage_uninstall.go`)
— and refuses with a named, bounded, evented condition.
`KubuSanNodeMaintenance` reuses that shape with the scope narrowed to
one node.

**But** the guard's security boundary needs an honest re-read for this
use case. The uninstall guard refuses *forever* because the driver must
not stop user pods on teardown: *"destructive orchestration on
teardown is a security boundary"*. Maintenance is different in one
material way: evicting a pod so its controller recreates it elsewhere
is **non-destructive and reversible** — it is exactly what `kubectl
drain` does, and it is the only way the operation can ever *complete*
without a human. Three stances:

- **`Refuse` (default).** The CR blocks with
  `MaintenanceBlockedVolumesInUse` naming each blocker and its node;
  the operator (or a node-life controller like the Cluster
  Autoscaler's drain flow) evacuates workloads; the CR resumes
  automatically. Zero new privilege; models today's runbook faithfully.
- **`Evict` (explicit opt-in).** The controller deletes the pods
  backing the node's attachments via the **Eviction API** — which
  honors **PodDisruptionBudgets** by construction: an unsatisfiable
  PDB keeps the eviction pending, and the CR reports it as
  `BlockedByDisruptionBudget` rather than forcing. Never evicts pods
  unrelated to KubuSAN volumes. This is the stance recommended for
  the implementation phase: it keeps the *ownership* line (the driver
  still doesn't own workloads — Eviction asks the API for permission
  and can be denied) while removing the runbook.
- **KubeVirt VMIs.** A VMI is not a plain pod: eviction of a
  `VMI`-backed pod loses guest state unless the VMI's eviction
  strategy is `LiveMigrate`. `Evict` mode must therefore consult the
  owner chain: VMI with `LiveMigrate` → trigger/pending on the VMI's
  own migration (storage activation follows via the drain handshake
  already); VMI with `Stop`/`Halt` → report as blocker, never force.
  (Open decision D2 keeps this in or out of v1.)

PodDrain/interruption semantics and node condition tainting
(`node.kubernetes.io/unschedulable` cordon) are *not* the driver's
job — the CR assumes the operator cordons (or a node lifecycle
controller did), matching the fact that cordon is a cluster-operator
concern with its own ecosystem (Cluster Machine API, NFD, etc.).
Open decision D3.

## Rebalance: the same CR, one action narrower

Rebalance = move activation of (a set of) pools from node A to a named
node B while both are **alive**, without waiting for workloads to
happen to reschedule. It is not a new mechanism — it is the drain
handshake with a *chosen* destination instead of a re-attach-driven
one:

- `action: Rebalance`, `targetNode` required, `pools` effectively
  required (an open-ended rebalance is a scheduler, not an operation —
  explicitly a non-goal).
- Pools with **local mounts on the source** still refuse (same in-use
  guard): you cannot hand off activation out from under a mounting
  node. The consumer must detach (or, for Block RWX consumers reachable
  over NBD, nothing refuses — the handshake covers remote consumers
  by design).
- The target passes the ordinary pool-activation gates (lockspace up,
  pool metadata checkable —
  [docs/2, "Pool activation gates"](2-architecture.md#pool-activation-gates));
  a target that fails a gate blocks the operation with the gate's
  condition, same as any activation would.
- **Linear is excluded**: no owner node, nothing to rebalance; the CR
  rejects Linear targets at validation with a clear message.
- Load *sensing* (which pools to move because a node is hot) stays out
  of the driver forever; the console plugin or an external scheduler
  may one day file such CRs. The driver executes declared moves, it
  does not decide them.

## Safety invariants

Non-negotiables carried over from the existing design, spelled out
because a "declarative maintenance" layer is exactly where such
invariants get quietly eroded:

1. **No fencing-by-assumption.** The forced path (`force:
   "node-dead"`) requires `assumptions.nodeFenced: true` and only
   drives per-pool forced takeover against a node the *operator* has
   confirmed powered off / fenced — the same loud precondition as the
   docs/1 runbook and the `ForceActivated` audit condition. A CR that
   names a *live* node with `force: "node-dead"` fails validation
   (the kubelet heartbeat is the best cheap signal; when even that is
   gone, ambiguity refuses).
2. **No lease violence.** Nothing in v1 automates `lvmlockctl
   --kill/--release`; sanlock lease timeout remains the only release
   path for a dead node's activation (crash assumption #2). A dead
   node's `Evacuate` therefore shows honest intermediate `WaitingLeaseExpiry`
   per-pool states on the way to takeover — slower than runbook
   folklore claims, and truthful about it.
3. **The handshake is the only live path.** `Evacuate`/`Rebalance` on
   live nodes reuse the drain handshake end-to-end, including its
   protections (refusing a claim while a `Draining` export still holds
   clients; never stealing `ActiveOnNode` from a live owner except
   through the handshake itself).
4. **One owner per pool.** Validation refuses overlapping maintenance
   CRs; a pool is claimed by at most one non-terminal maintenance CR,
   enforced the way the claim queue already orders activation claims.
5. **Completion is terminal and one-shot.** Like the force-takeover
   annotation being consumed on establishment, a `Done` maintenance CR
   never re-homes anything; re-running an operation means a new CR
   (deterministic naming suggestions in the docs, e.g.
   `k create kmaint --node worker-3 --action evacuate`).
6. **RBAC is a real gate.** `Evict` mode needs eviction rights on the
   workload namespaces — a deliberately separate, operator-granted
   permission (aggregated ClusterRole), so an unprivileged tenant with
   `kmaint` write access still only gets the `Refuse` behavior.
7. **Timeouts bound, they don't resolve.** `spec.timeoutSeconds`
   moves the CR to `TimedOut` (a terminal *attention* state, not a
   rollback) so automation waiting on the CR stops hanging forever.

## Non-goals (and the backup position paper)

**Not planned for this level:**

- **Automatic rebalancing / storage scheduler** (load sensing,
  placement scoring) — the driver executes declared moves only.
- **Node cordon/uncordon and cluster-autoscaler integration** —
  node-lifecycle concern, owned elsewhere.
- **Workload deletion beyond PDB-gated Eviction** — no force-delete,
  no scale-down annotation games, no VMI stop.
- **Multi-node / rolling-maintenance orchestration** — one CR, one
  node; sequencing across nodes (or against quorums of VG-visible
  nodes) belongs to whatever files these CRs.
- **Backup delta transport.** See below.

### Position paper: backup is Velero's (or restic's), not KubuSAN's

KubuSAN's promise is *instant, crash-consistent, on-cluster snapshots*
with sparse-copy restore (docs/12 has the numbers and the quiescing
semantics). "Backup" in the operator sense — off-cluster copies,
retention, verification, restore orchestration, scheduling — is a
product layer, not a driver layer:

- **Velero** with its CSI snapshot plugin is the canonical fit: it
  schedules `VolumeSnapshot` objects, ships snapshot *content* to
  object storage through the provider's data mover (or integrates
  with array plugins), and owns restore workflows and retention.
  KubuSAN contributes what it is good at: sub-second `readyToUse`
  thin snapshots, documented consistency semantics, and the
  `kubusan.io/quiesce` opt-in for Filesystem volumes.
- **restic / Kopia-based operators (K8up, Kanister, …)** cover the
  complementary case: application-aware, file-level backups *inside*
  Filesystem-mode volumes. They need nothing from the driver beyond a
  mounted volume.
- Both paths fail the same honest way on Linear volumes (no snapshots
  — file-level agents are the only option), which is documentation
  work, not feature work.

**`thin_delta` / `thin-send-recv` delta transport is explicitly NOT
pursued.** The feature-options analysis in
`ai-workspace/kubusan-feature-options-replikation-dedup-kompression.md`
parked it as "Variant D: Backup-Terrain (Velero/restic), RPO-Risiko bei
Eigenbau" — building delta replication over NBD/ssh would make KubuSAN
a backup product by accident: transfer scheduling, integrity
verification, retention, partial-failure recovery, and an
ssh-transport security story would all become ours, while the actual
differentiator of this project is *correctness on shared SAN storage*
(crash-resilience, exclusive activation, proven upgrades), not
dm-thin feature breadth. Nothing in this design (including maintenance
and rebalance) opens a door back to that decision: activation moves
change *who serves* a pool, never *where bytes are copied* — data
stays exactly once on the shared LUN.

If real demand emerges for cross-cluster copies, the honest answer is
the Velero data mover against our VolumeSnapshots, and this document
gets an amendment, not a feature.

## Relation to "Seamless Upgrades" and the capability ladder

Issue #483 gates itself with *"Depends on the same ladder doc as
Seamless Upgrades."* That dependency is **editorial/process, not
technical**, and today it dangles — which this section records:

- The capability ladder has no dedicated document yet. It exists
  implicitly in [docs/5, "Upgrade contract (issue #482)"](5-operator.md#upgrade-contract-issue-482):
  level names ("Seamless Upgrades"), the rule that the CI annotation
  flip `capabilities: Seamless Upgrades` happens **in the release PR
  that carries a green proof run** (`tests/olm-upgrade.sh`, verdict in
  docs/10), and the proof-not-promise discipline behind it.
- The dependency therefore means: before *Full Lifecycle* can be
  claimed the way *Seamless Upgrades* is claimed, the ladder needs a
  home document (levels, claims, proof requirement per level), and
  day-2 operations needs its own `tests/`-grade proof (see below).
  Claiming the level without those is exactly the defect issue #566
  fixed for the mode matrix — a capability stamp running ahead of its
  evidence.
- Until that ladder document exists, this design draft and the
  README capability list are the only places the level is written
  down, and they say *draft* for a reason. (Open decision D6.)

## Open decisions

| # | Decision | Options | Consequences |
|---|---|---|---|
| D1 | Operation surface | **(a)** new CR `KubuSanNodeMaintenance` *(proposed)*; **(b)** mutate `ThinPoolLv.Spec.ActiveOnNode` directly + validation; **(c)** annotation command à la `force-activate` | (a) audit trail, conditions, events, multi-pool state, RBAC — at the cost of a new CRD and one more reconciler. (b) zero new surface, but `ActiveOnNode` is deliberately an internal claim field ("never stolen from a live owner") — making it a public API invites the exact race the claim queue prevents. (c) proven one-shot UX for single volumes, but annotations cannot carry per-pool progress for a 40-pool node. |
| D2 | Eviction ownership | **(a)** `Refuse`-only; **(b)** `Refuse` + opt-in PDB-gated Eviction *(proposed)*; (c) additionally VMI-aware (`LiveMigrate` hook) | (a) keeps the uninstall-guard purity but the runbook never disappears — the issue's core promise fails. (b) adds an RBAC surface and owner-chain reading; rejected only if maintainers judge *any* pod-touch by the driver a no-go. (c) is the KubeVirt-complete story; can ship as a follow-up increment of (b) without schema churn (`evictionPolicy: EvictVMILiveMigrate` reserved value). |
| D3 | Cordon | **(a)** not the driver's job *(proposed)*; **(b)** CR cordons on start, uncordons on Done/Abort | (b) is convenience and a footgun (who owns the cordon when two CRs or a node controller raced?); (a) keeps one writer per concern and matches that no existing KubuSAN code touches `spec.unschedulable`. |
| D4 | Rebalance target | **(a)** explicit `targetNode` only *(proposed)*; **(b)** allow "any eligible node" | (b) turns the CR into a scheduler (placement policy, scoring, anti-affinity) — out of scope per the Non-goals; (a) keeps the decision with the filer (console, external tool). |
| D5 | Dead-node path placement | **(a)** same CR, `force: node-dead` + fenced assertion *(proposed)*; **(b)** keep dead-node strictly annotation/runbook, CR covers live nodes only | (a) one story per node incident (`kubectl describe` shows everything) and reuses validation (live-node force refuses); (b) smaller first increment and keeps the takeover surface annotation-only — acceptable if D1(b)-style minimalism wins overall. |
| D6 | Ladder doc | **(a)** fold levels into docs/5 *(status quo)*; **(b)** dedicated capability-levels doc, referenced by README, CI annotations, and this doc *(proposed, prerequisite for claiming the level)* | Without (b), "Full Lifecycle" claims have no proof-gate home and the issue #566 failure mode recurs per capability. Cost: one small doc + a CI-annotation convention section. |
| D7 | Kind name | **(a)** `KubuSanNodeMaintenance` *(proposed)*; **(b)** `KubuSanNodeOperation`; **(c)** `MaintenancePlan` | (a) states the use case (the issue's word); (b) is more future-proof if operations grow (e.g. wipe-on-retire) but vaguer UX; (c) collides conceptually with plans-that-are-not-executed — this CR *executes*. Names are cheap before first CRD, expensive after. |

## What acceptance would look like (proof, not promise)

Following the `tests/olm-upgrade.sh` pattern, a future
`tests/node-maintenance.sh` on the lab trio would have to prove,
end-to-end, before any capability flip:

1. **Evacuate (live node, Refuse):** block is named per blocker; after
   external drain, activation relocates with zero data-path loss
   (checksum before/after, as the upgrade test does).
2. **Evacuate (Evict):** PDB honored (an unsatisfiable PDB blocks with
   the named condition, then completes when released); VMI with
   `LiveMigrate` migrates with its storage; VMI with `Stop` refuses.
3. **Rebalance:** Block RWX volume keeps serving over the handoff
   (drain handshake), `status.activeOnNode` flips, no consumer sees an
   error; local-mount pool refuses with the named blocker.
4. **Dead node:** power-remove a node with active pools;
   `force: node-dead` completes via takeover in bounded time; live
   node with `force: node-dead` refuses at validation.
5. **Abort:** delete mid-flight; no wedge, no orphaned dm devices,
   already-moved pools stay put.

Verdicts land in [docs/10](10-test-status.md) like every other test.

## See also

- [docs/1, "Recovering a volume pinned to a dead node"](1-getting-started.md#recovering-a-volume-pinned-to-a-dead-node-forced-takeover) — today's manual forced-takeover runbook this design would wrap
- [docs/2, "Activation handoff (drain handshake)"](2-architecture.md#activation-handoff-drain-handshake) and [docs/2, "Distributed locking"](2-architecture.md#distributed-locking) — the mechanisms being made declarative
- [docs/5, "Upgrade contract (issue #482)"](5-operator.md#upgrade-contract-issue-482) — the Seamless Upgrades level and its proof discipline; the template for the ladder doc
- [docs/12-storage-modes.md](12-storage-modes.md) — Thin vs Linear activation semantics; the backup-automation facts for Velero/restic sizing
- [docs/10-test-status.md](10-test-status.md) — where the acceptance verdicts above would be recorded
- Issue [#483](https://github.com/kubusan-csi/kubusan/issues/483) — the driving issue; issue [#347](https://github.com/kubusan-csi/kubusan/issues/347) — the uninstall in-use guard this design mirrors
