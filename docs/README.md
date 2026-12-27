# Documentation

Numbered in reading order. The current guides (1, 2, 3, 5, 10, 12, 15,
16) describe the released driver; the dated records (4, 6, 7, 8, 9,
11, 13) capture investigations and the release runbook at the time
they were written — kept for their evidence, not as living
documentation; the design draft (14) is accepted (owner sign-off
2026-12-26) but deliberately *not* implemented yet.
[capability-levels.md](capability-levels.md) is the ladder those
claims live on.

## Guides

| Doc | What it covers |
|---|---|
| [1-getting-started.md](1-getting-started.md) | **The install guide, end to end in execution order**: prerequisites, Step 1 install (operator/OLM including the self-served catalog recipe, or kustomize), Step 2 shared volume group, Step 3 StorageClass, Step 4 first volume, Step 5 per-node preflight — plus the reference material (StorageClass parameters, support matrix, snapshot quiescing, tuning knobs, and the runbooks for keeping a Retain volume and forced takeover from a dead node). |
| [2-architecture.md](2-architecture.md) | How the driver works and why: volume modes and the blob abstraction, device-mapper plumbing, snapshot/restore mechanics, expansion, the NBD data path, distributed locking (lvmlockd/sanlock, the lock DaemonSet), reconciliation idioms, and the crash-assumption inventory. |
| [3-development.md](3-development.md) | For contributors: where the code lives, the day-to-day build/test loop, envtest setup, CI jobs and the release flow, and how to run the end-to-end suite. (Mechanics and DCO: [CONTRIBUTING.md](../CONTRIBUTING.md); the test catalogue: [tests/README.md](../tests/README.md).) |
| [5-operator.md](5-operator.md) | The OLM operator: what is generated and embedded, how the operand reconciler works, Subscription semantics (the step-by-step install, including the self-served CatalogSource, is docs/1 Steps 1A/1B), upgrading, adoption from a kustomize install, clean uninstall ordering, and troubleshooting. |
| [capability-levels.md](capability-levels.md) | The capability ladder: one level per rung (Basic Install → Seamless Upgrades → Full Lifecycle → Deep Insights → Autonomous Operations), what evidentially fulfils each, which level the CSV `capabilities` annotation claims today, and the flip rule (validation round in docs/10 + the flip at the release cut) with its flip register. |
| [10-test-status.md](10-test-status.md) | The project's test memory: validation environments, current verdicts per test area, the latest full acceptance run, known non-product issues, and the validation history. A test result that is not in this file did not happen. |
| [12-storage-modes.md](12-storage-modes.md) | Thin vs Linear in depth: the feature matrix, the pros and cons of each mode for plain and VM workloads, and where each is headed. |
| [15-alert-runbooks.md](15-alert-runbooks.md) | The shipped Prometheus alert set (issue #484): what each alert means, the concrete kubectl/LVM checks behind its labels, and the fix runbook its `runbook_url` points to. |
| [16-backup-positioning.md](16-backup-positioning.md) | Where backups end and the driver begins (issue #483 gap 3): what KubuSAN's snapshots and restores cover, what they deliberately do not (`thin_delta` not pursued), where Velero and restic-class tools dock, and the concrete snapshot→restore recipe. |

## Design drafts

| Doc | What it proposes |
|---|---|
| [14-day2-operations.md](14-day2-operations.md) | Issue #483 design draft, **accepted 2026-12-26 (D1–D7), not implemented**: declarative node maintenance/evacuation and thin-pool rebalance as a `KubuSanNodeMaintenance` CR (state machine, in-use refusal mirroring the uninstall guard, drain-handshake reuse), plus the backup position paper (Velero/restic; `thin_delta` not pursued). |

## Dated records

| Doc | What it records |
|---|---|
| [4-power-failure-spike.md](4-power-failure-spike.md) | Phase 4a spike (November 2026): observed crash behaviour under power loss on the pre-rename driver — the S1–S7 matrix whose verdicts became the crash assumptions cross-checked in docs/2. |
| [6-public-migration.md](6-public-migration.md) | The public-migration runbook: history purge, repository flip sequence, Quay bundle publication, and the OperatorHub submission path; individual steps carry DONE/OPEN status stamps. |
| [7-kubusan-rename.md](7-kubusan-rename.md) | Where the name *KubuSAN* comes from and how the one-sweep rename (API group, images, docs) was planned and executed. |
| [8-stale-nbd0-connection-lifecycle.md](8-stale-nbd0-connection-lifecycle.md) | Issue #86: a stale `nbd0` connection to a gone export wedged reattachment — symptom, root cause, fix, live validation. |
| [9-orphaned-snapshot-create-wedge.md](9-orphaned-snapshot-create-wedge.md) | Issue #93: an orphaned `Snapshot` CR stuck in creation blocked deletion of its origin volume — reproduction, root cause, fix, validation. |
| [11-xfs-clone-duplicate-uuid.md](11-xfs-clone-duplicate-uuid.md) | PR #99: why XFS clone UUID regeneration silently never fired on the bare-metal lab, and what fixed it. |
| [13-nbd-tls.md](13-nbd-tls.md) | Issue #374 step 1: the NBD transport-security capability matrix — measured qemu/kernel/nbd-client TLS capabilities with sources, the x509-over-userspace-proxy decision, and the implementation outline. |

## See also

- [README.md](../README.md) — project overview and the pointer into the install guide
- [SECURITY.md](../SECURITY.md) — reporting a vulnerability, the known
  NBD exposure and the containment default shipped since issue #317
- [CHANGELOG.md](../CHANGELOG.md) — release notes
- [tests/README.md](../tests/README.md) — the test catalogue
