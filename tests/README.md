# KubuSAN e2e tests

`run.sh` runs the tests in `t/` against a fresh kcli VM cluster or an
existing cluster (`--use external`); see `run.sh --help` and
`docs/3-development.md`.

```console
$ tests/run.sh [<options...>] <test...>          # single test(s), temporary kcli cluster by default
$ tests/run.sh [<options...>] all                # every t/*.sh as individual runs
$ tests/run.sh … suite [<tests...>]              # suite: deploy once, sequential, JUnit + logs, SKIP reasons; requires --use external
$ tests/run.sh … deploy | undeploy               # (un)install the driver on an external cluster (--use external)
$ tests/run.sh … sandbox | sandbox-no-install    # a cluster to play with by hand

# examples
$ tests/run.sh --use external --kubeconfig <path> --vg <vg> --image <ref> \
      suite tests/t/vm-boot-reattach.sh
$ tests/run.sh --use external --kubeconfig <path> --vg <vg> \
      --test-image <ref> --vm-image <containerdisk> suite
$ KUBUSAN_FSTYPE=xfs tests/run.sh … suite tests/t/fs-resize-rwo.sh tests/t/snapshot-fs.sh
$ tests/run.sh --mode Thin --use external --kubeconfig <path> --vg <vg> all
$ python3 -m unittest discover -s tests/kubevirt   # offline UT of the console harness
```

## How a test declares what it needs

* **Modes.** `run.sh --mode Thin` (default `Thin`) picks the LV type
  through the `mode` parameter of the StorageClasses `kubusan-thin` /
  `kubusan-linear`. **Both modes run the catalog:** since issue
  [#304](https://github.com/kubusan-csi/kubusan/issues/304) was fixed
  (the Linear LV lifecycle is routed through `LinearLv` requests
  executed on the nodes), `run.sh --mode Linear` provisions against
  `kubusan-linear` the way a Thin run does against `kubusan-thin`.
  Each test declares support with a
  `ksan-supported-modes <modes...>` line (`Any` = mode-independent);
  an imperatively set value (`mode=thin ksan-create-…`) creates a
  volume deviating from the suite mode. Unsupported ⇒ SKIP via return
  code **77**. Since issue
  [#562](https://github.com/kubusan-csi/kubusan/issues/562) ONE
  eligibility engine (`ksan_test_eligible`, `lib/eligibility.sh`)
  evaluates all `ksan-supported-modes`/`ksan-requires-*` attributes
  for BOTH runners (it replaced the classic runner's modes-line grep +
  eval, whose bare `exit 77` could abort the catalog mid-run); the
  suite additionally reports the SKIP reason in the JUnit report.
  Prefer `suite`.
* **Gates.** `ksan-requires-nodes <n>`,
  `ksan-requires-feature <test-image|second-vg|test-vg1|spare-block-device>`,
  `ksan-requires-kubevirt` (KubeVirt + CDI + virtctl + python3-pexpect,
  otherwise a clean SKIP).
* **Storage classes.** Block PVCs are created through
  `ksan-create-volume`/`ksan-create-rwo-volume`/`ksan-create-rwx-volume`
  (`lib/test-utils.sh`) with `storageClassName: kubusan-$mode` and
  `volumeMode: Block`. Filesystem PVCs go through
  `ksan-create-fs-volume` → `ksan-fs-sc` (see next section). VM tests
  create DataVolumes through `ksan-vm-dv`, also on `kubusan-$mode`.
  The external deployer installs the fixture classes from ONE declared
  matrix (`__external_fixture_classes`, issue #560): the suite class
  `kubusan-<mode>` plus `kubusan-thin` on Linear runs — the imperative
  `mode=thin` snapshot/clone sources of §4 — each ensured only after a
  checked read of provisioner, volume group, mode and ownership label
  (foreign classes refused, stale ones replaced); undeploy releases
  only run-owned classes.

## Release verdicts (exit codes, issue #562)

Multi-test runs (`all`, `suite`, or several named tests) end with a
release verdict computed by ONE shared function (`ksan_release_verdict`,
`lib/eligibility.sh`) used by both runners:

| Exit | Meaning |
|---|---|
| 0 | all executed tests passed and, in acceptance mode (`KSAN_ACCEPT_MIN_COMPLETED=<n>`), at least `n` completed |
| 1 | at least one test failed, or run-owned storage leaked, or the uninstall failed (suite: the dedicated `<leak-check>` / `<teardown>` results count as failures, issue #565) |
| 2 | usage error |
| 77 | a single test skipped itself (classic per-test invocation; unchanged) |
| 78 | release verdict error: every selected test was skipped, or fewer than the `KSAN_ACCEPT_MIN_COMPLETED=<n>` tests completed. `KSAN_ALLOW_ALL_SKIPPED=1` accepts a deliberately all-skipped selection; it does not waive an acceptance minimum |
| 80 | infrastructure error: the deploy/readiness phase failed or the cluster API was unreadable (e.g. the suite could not deploy; the crash guard `ksan-poll-manager-stable` reports the API case internally with its own code 3) |
| 130 | the run was canceled (`SIGINT`/`SIGTERM`/`ksan-cancel`) |

Rationale: the old runners exited 0 when everything was skipped and
even recorded cancellation as a plain skip — "nothing ran" looked like
a pass. A release verdict is green only when tests actually completed.
`KSAN_ACCEPT_MIN_COMPLETED` marks a release run (sane floor: the
all-skipped rule already requires ≥ 1 completed test even without it).

Related hardening (same issue): the deploy readiness gates use the
identity-checked predicate `ksan_kubusan_ready` (`lib/cluster-helpers.sh`)
— checked API reads of the five expected operand workloads
(`ksan_expected_workloads`: `deployment/cluster-controller-manager`,
`deployment/csi-controller-plugin`, `daemonset/csi-node-plugin`,
`daemonset/node-controller-manager`, `daemonset/kubusan-lockd`) with
`observedGeneration >= generation` and actual Ready counts meeting the
desired ones, plus the `kubusan.io` registration on each known node's
CSINode (optional without node identity). Any API error, missing
identity or incomplete status means *not ready* — never the old
empty-output-reads-as-ready behaviour. Keep `ksan_expected_workloads`
in sync when the install trees gain or drop a workload.

Related hardening (issue #565): storage teardown is strict for BOTH
runners now. `ksan_inventory` / `ksan_leaks` (`lib/cluster-helpers.sh`)
answer with checked reads over the run-relevant objects — Volume,
`kubusan.io` PersistentVolumes, Snapshot, ThinPoolLv, LinearLv,
NbdExport — and distinguish *clean*, *leaked* and *unreadable API*
(the old per-kind copies read API errors as "no leaks" and omitted
LinearLv entirely). The suite captures a post-deploy baseline and
reports only objects the run added; leaks become a failing
`<leak-check>` and a failed uninstall a failing `<teardown>` JUnit
result — both fail the release verdict even when every test passed.
The suite's pre-test cleanup only deletes; the destructive recovery
(force-delete past stuck finalizers, which destroys leak evidence) is
opt-in via `KSAN_SUITE_FORCE_CLEANUP=1`.

## File system types (ext4 / xfs)

Filesystem-mode tests create their PVCs through `ksan-create-fs-volume`
(`lib/test-utils.sh`), which picks the StorageClass like this:

| Environment | StorageClass used |
|---|---|
| (nothing) | `kubusan-$mode` — ext4 (the driver default) |
| `KUBUSAN_FSTYPE=xfs` | `kubusan-$mode-xfs` (per mode: `kubusan-thin-xfs` / `kubusan-linear-xfs`), created on demand with the suite's mode and `csi.storage.k8s.io/fstype: xfs` on the same volume group as `kubusan-$mode`; a pre-existing class is reused only when mode, fstype AND volume group all match, otherwise it is recreated (issue #561) |
| `KUBUSAN_FS_SC=<name>` | the named class verbatim (escape hatch) |

So the whole Filesystem area — `fs-mount-rwo`, `fs-consecutive-nodes`,
`fs-fsgroup`, `fs-resize-rwo`, `fs-resize-offline`, `snapshot-fs` — can
be replayed for any file system type without duplicating tests.

Constraints to know:

* `mkfs.xfs` refuses to format volumes below 300 MiB; the fs tests use
  512Mi+ under `KUBUSAN_FSTYPE=xfs` for that reason.
* `snapshot-fs.sh` restores while the source volume is still mounted,
  which on xfs only works because the driver regenerates the file
  system UUID of clone/restore copies on first staging.
* RWX is a block-volume feature; there are no Filesystem RWX tests
  because mounting one non-clustered file system from several nodes at
  once is not a supported configuration (see the support matrix in
  `docs/1-getting-started.md`).

A documented StorageClass example for xfs lives in
`deploy/kubernetes/examples/storage-class-xfs.yaml`.

## Reading the catalog

* *Modes* lists the `ksan-supported-modes` declaration — what a test
  can run against: a test declaring `Linear Thin` runs in both the
  Thin and the Linear run (`run.sh --mode Thin` / `--mode Linear`).
  A few tests (`snapshot`, `clone`, `vm-failure-controller`,
  `vm-snapshot-restore-block`) declare `Linear Thin` but create their
  snapshot/clone **source** on `kubusan-thin` imperatively — Linear
  answers `CreateSnapshot` with Unimplemented (docs/12) — so in a
  Linear run these exercise their target/restore side there.
* *StorageClass(es)* names the class(es) a test actually uses;
  “xfs: yes” marks tests whose FS PVCs go through `ksan-fs-sc` and
  therefore honour `KUBUSAN_FSTYPE=xfs`.
* *Runner*: `Suite` = `run.sh` t-suite; `Suite · VM` additionally needs
  the KubeVirt gate; `manual` runs outside `run.sh`; `offline selftest`
  needs neither cluster nor build.
* Validation verdicts live in `docs/10-test-status.md`; the Thin/Linear
  feature matrix in `docs/12-storage-modes.md`; the power-failure
  scenario families (S1–S7) in `docs/4-power-failure-spike.md`. The
  pod ↔ lab ↔ VM double coverage of some scenarios (e.g.
  `t/vm-migration-zero-eio.sh` ↔ `lab3/repro-k5.sh`,
  `t/snapshot-fs.sh` ↔ `t/vm-snapshot-restore.sh`) is deliberate —
  different consumers of the same volume behaviour.

## 1. Basics — provisioning & attach (block RWO)

| Test (path relative tests/) | Purpose | Modes | StorageClass(es) | Runner |
|---|---|---|---|---|
| t/consecutive-nodes.sh | Write the same block RWO volume successively from every node; proves node switches leave no LV activation leaks (≥ 2 nodes). | Linear, Thin | kubusan-\<mode\> | Suite |
| t/mount-rwo.sh | Mount one block RWO volume per node in parallel and write directly to each. | Linear, Thin | kubusan-\<mode\> | Suite |
| t/storage-quota.sh | A ResourceQuota `requests.storage` bounds PVC provisioning: 1Gi succeeds, the following 512Mi fails with “exceeded quota”. | Linear, Thin | kubusan-\<mode\> | Suite |
| t/storage-reuse.sh | After delete/recreate: old data does not block the new LV (`lvcreate -Zy -Wn`); the block volume starts zeroed and an in-device file system is not auto-mounted. | Linear, Thin | kubusan-\<mode\> | Suite |
| t/two-sc.sh | Two StorageClasses side by side (suite class + `second` with `lvmVolumeGroup: test-vg2`, needs feature `second-vg`): one PVC binds per class, one pod reads/writes both at once. | Linear, Thin | kubusan-\<mode\> + `second` (explicit, test-vg2) | Suite |
| olm-upgrade.sh | OLM upgrade proof for the capability ladder (issue #482): prev release via catalog index -> HEAD bundle, data survives; strict verification (issue #563) asserts the deployed CSV, controller image, full operand inventory + pod generations and Pod imageID digests match the candidate artifact (and pin an exact `KSAN_OLM_BUNDLE_DIGEST`) BEFORE reading any data, then checks old-volume integrity AND a new-volume provision/attach/write/delete ON the post-upgrade operands, with an opt-in negative control (`KSAN_OLM_NEGATIVE_CONTROL=1`); standalone, needs OLM + internal registry, creates the VG via the operand lockd when missing (--device), NOT part of the run.sh suite | Thin | own class on `lvmVolumeGroup: test-vg1` | manual (lab, release acceptance) |

## 2. Filesystem & mounts

| Test | Purpose | Modes | StorageClass(es) | Runner |
|---|---|---|---|---|
| t/fs-consecutive-nodes.sh | Mount one FS volume in turn from every node (activation-leak check for filesystem mode); counts the per-node marker file at each mount. | Linear, Thin | kubusan-\<mode\>; xfs: yes → kubusan-\<mode\>-xfs | Suite |
| t/fs-fsgroup.sh | Root-created files on an FS volume keep the right group after re-mounting with `fsGroup: 107` (unprivileged pod). | Linear, Thin | kubusan-\<mode\>; xfs: yes → kubusan-\<mode\>-xfs | Suite |
| t/fs-mount-rwo.sh | One FS volume per node, mounted in parallel; one container writes Direct-IO while a second (`mkdir-container`) continuously creates and removes a directory + file on the same mount — metadata stress against the Direct-IO path. | Linear, Thin | kubusan-\<mode\>; xfs: yes → kubusan-\<mode\>-xfs | Suite |

## 3. Expansion

| Test | Purpose | Modes | StorageClass(es) | Runner |
|---|---|---|---|---|
| t/fs-resize-offline.sh | Offline expansion of an unattached FS volume; kubelet defers the file-system growth to the next mount (FileSystemResizePending) — a fresh pod sees the grown FS with all data. | Thin | kubusan-\<mode\>; xfs: yes → kubusan-\<mode\>-xfs | Suite |
| t/fs-resize-rwo.sh | Online expansion of a mounted FS volume; the FS grows with the device, data stays bit-exact, `findmnt` reports the requested fstype. | Thin | kubusan-\<mode\>; xfs: yes → kubusan-\<mode\>-xfs | Suite |
| t/resize-offline.sh | Offline resize of an unused block volume (32→64Mi); the pod sees the new size and the extension stays zero-initialised (no data leak after a later mkfs). | Linear, Thin | kubusan-\<mode\> | Suite |
| t/resize-rwo.sh | Online resize of a mounted block volume (64→128Mi) without exposing uninitialised data. | Thin | kubusan-\<mode\> | Suite |
| t/resize-rwx.sh | Online resize of an RWX block volume mounted from several nodes; after a pod exits, the activation (plus NBD export) migrates cleanly to a remaining node (≥ 2 nodes). | Thin | kubusan-\<mode\> | Suite |

## 4. Snapshots & clones

| Test | Purpose | Modes | StorageClass(es) | Runner |
|---|---|---|---|---|
| t/clone.sh | CSI clone of a filled thin volume via PVC dataSource into a PVC of the suite class; data bit-exact, source and target independent (isolation via assert_differ, issue #559). | Linear, Thin | source kubusan-thin (imperative `mode=thin`); target kubusan-\<mode\> | Suite |
| t/snapshot.sh | Create/delete/re-create a snapshot and clone volume 2 from volume 1's snapshot; the target keeps the data, independent check (isolation via assert_differ, issue #559). | Linear, Thin | source kubusan-thin (imperative `mode=thin`); target kubusan-\<mode\> | Suite |
| t/snapshot-cross-node.sh | Consume a snapshot taken on node A on node B; sparse restore leaves never-written regions unprovisioned (read as zeros), source and target independent. | Thin | kubusan-thin (hardcoded) | Suite |
| t/snapshot-fs.sh | Snapshot of a mounted FS volume (crash-consistent, issue #85) and restore while the source keeps running — on xfs thanks to the regenerated FS UUID of the copy at first staging. | Thin | kubusan-\<mode\> (source) + `ksan-fs-sc` (restore); xfs: yes → kubusan-\<mode\>-xfs | Suite |

## 5. RWX & NBD

| Test | Purpose | Modes | StorageClass(es) | Runner |
|---|---|---|---|---|
| t/consecutive-nodes-rwx.sh | Access one RWX volume in turn from every node (activation-leak check for the RWX/NBD path, ≥ 2 nodes). | Linear, Thin | kubusan-\<mode\> | Suite |
| t/mount-rwx.sh | Mount two RWX block volumes simultaneously from all nodes (via `mount-rwx-helper.sh` of the test image); proves parallel cross-node NBD devices. | Linear, Thin | kubusan-\<mode\> | Suite |
| t/nbdexport.sh | The NBDExport CRD directly (no volumes/StorageClasses): export a spare block device (`${KSAN_SPARE_DEVICE:-/dev/vdc}`, feature `spare-block-device`), admit a client, demote via `spec.path: ""`, tear down cleanly (≥ 2 nodes). | Any | n.a. (no SC; uses the test-vg1 device) | Suite |
| t/nbd-pod-restart.sh | RWX connections survive pod restarts: secondary (the NBD client is independent of the pod) and primary (graceful server shutdown waits for client disconnects, ≥ 2 nodes). | Linear, Thin | kubusan-\<mode\> | Suite |
| t/rwx-handoff.sh | Issue #60: when the last consumer on the activation owner of an RWX volume goes away, activation + NBD export move without an EIO window and without D-state hangs of the remaining readers (drain handshake; ≥ 3 nodes). | Thin | kubusan-\<mode\> | Suite |

## 6. Takeover / handoff (pod migration)

| Test | Purpose | Modes | StorageClass(es) | Runner |
|---|---|---|---|---|
| t/migrate.sh | RWX volume with continuous fio writers on two nodes; deleting the first pod moves the LV activation (dm status on test-vg1) to the other node while the second writer keeps going undisturbed (features `test-image`, `test-vg1`). | Linear, Thin | kubusan-\<mode\> | Suite |
| t/node-maintenance.sh | Live proof of the KubuSanNodeMaintenance (kmaint) MVP (issue #483, docs/14 "MVP boundary"): Evacuate with `Refuse` while an RWO thin volume is in use parks the CR Blocked (blocker report naming the Volume + Warning event MaintenanceBlockedVolumesInUse; deleting the CR is an abort that leaves the live volume untouched — the writer pod keeps running error-free on the same PV, pool still active on the node), clearing the blocker (deleting the pod) resumes it (Normal event MaintenanceResumed) and converges through the node-side election to Done (pool deactivates; target Done + MaintenancePoolRelocated + MaintenanceComplete), and an Evacuate of a ghost node fails validation terminally (Failed/NodeNotFound + Warning event MaintenanceValidationFailed). | Thin | kubusan-\<mode\> | Suite |
| t/node-rebalance.sh | Live proof of the cluster-side relocation initiator (issue #629, docs/14 "Rebalance"): a Rebalance with explicit `targetNode` away from the in-use source parks Blocked/VolumesInUse AND arms the claim queue — the Volume's `spec.attachToNodes` order moves the target to the head without adding or removing entries (Normal event MaintenanceRelocationInitiated; inert while the attached owner holds the election's pin: readers, attachments and activation untouched). Draining the source lets the election read the armed queue and the drain handshake moves pool activation onto the chosen target (remaining NBD readers keep reading error-free); the CR converges to Done on `status.activeOnNode == targetNode` (MaintenanceResumed, MaintenancePoolRelocated, MaintenanceComplete). | Thin | kubusan-\<mode\> | Suite |

## 7. Pool & thin metadata

| Test | Purpose | Modes | StorageClass(es) | Runner |
|---|---|---|---|---|
| t/autoextend.sh | The thin pool grows automatically (autoextend every 30 s by 20 %) when snapshots pin old blocks and the volume is rewritten completely — worst-case pool consumption without EIO. | Thin | kubusan-\<mode\> | Suite |
| t/thinpoollv.sh | The ThinPoolLv CRD directly (no volumes/SC): create/delete thin LVs + a snapshot in VG test-vg1, let pool activation migrate between two nodes via `spec.activeOnNode` (feature `test-vg1`). | Any | n.a. (no SC; VG test-vg1) | Suite |

## 8. Conformance (csi-sanity)

| Test | Purpose | Modes | StorageClass(es) | Runner |
|---|---|---|---|---|
| t/csi-sanity.sh | The csi-sanity conformance suite against the controller gRPC (via the controller plugin's pod-local socket) and the node socket; volume parameters mirror the suite StorageClass; on Linear every snapshot/clone spec that would succeed is excluded via `--ginkgo.skip` (feature `test-image`). | Linear, Thin | no PVCs; parameter mirror of kubusan-\<mode\> | Suite |

## 9. VM / KubeVirt (tests/t/vm-\*.sh)

VM-consumer tests run through the same t-suite but need
KubeVirt + CDI + virtctl + python3-pexpect (`ksan-requires-kubevirt`,
otherwise SKIP); DataVolumes are created via `ksan-vm-dv` on
`kubusan-$mode`; in-guest verification uses the serial console
(`kubevirt/guest_console.py`).

| Test | Purpose | Modes | StorageClass(es) | Runner |
|---|---|---|---|---|
| t/vm-block.sh | VM with a block DataVolume root: write a marker into a raw region (200Mi offset), stop/start the VM, the region digest is identical across detach/re-attach (T2). | Linear, Thin | kubusan-\<mode\> (block DV) | Suite · VM |
| t/vm-boot-reattach.sh | Boot a VM from an FS DataVolume, write marker + 32Mi, stop, boot again: clean detach/re-attach with bit-identical data, including CSI re-attach onto a fresh virt-launcher pod (T1). | Linear, Thin | kubusan-\<mode\> (FS DV) | Suite · VM |
| t/vm-clone.sh | Clone the root volume without a snapshot (PVC dataSource = source PVC, CSI cloning) and boot a clone VM with the exact guest data (CDI clone flow; Linear cannot be clone source/FS target → Thin only). | Thin | kubusan-\<mode\> (source + target) | Suite · VM |
| t/vm-clone-meta-extend.sh | Regression #224: grow the source pool's thin metadata out-of-band (`lvextend --poolmetadatasize`, the golden-image auto-extend operation) until one `_tmeta` segment spans ≥ 2 PEs, then CSI-clone the root volume and boot the clone with exact data; fails if the clone hangs (REFUSING ACTIVATION) or the multi-PE layout was not reproduced. | Thin | kubusan-\<mode\> (source + target) | Suite · VM |
| t/vm-failure-consumer-flap.sh | RWX consumer convergence: two VMs take the volume from each other across nodes in stop/start cycles; every attach sees the old data, every detach leaves no consumers (no teardown wedge; ≥ 2 nodes; #73/#86 family). | Linear, Thin | kubusan-\<mode\> (RWX block DV) | Suite · VM |
| t/vm-failure-controller.sh | Kill controller pods mid-snapshot: the operation completes after the pod restart (no wedged VolumeSnapshot/Content) and the restore DV reaches Succeeded afterwards; snapshot source forced thin, restore on the suite class. | Linear, Thin | source kubusan-thin (imperative `mode=thin`); restore kubusan-\<mode\> | Suite · VM |
| t/vm-failure-node-agent.sh | Kill the node plugin pod on the VM's attach node: the mount stays untouched (VMI Running, guest I/O continues), then a clean stop/start cycle with a fresh NodePublish. | Linear, Thin | kubusan-\<mode\> (FS DV) | Suite · VM |
| t/vm-hotplug.sh | Hotplug a second volume (blank block DV) into a running VM: tries `virtctl addvolume` (legacy `HotplugVolumes` gate) and falls back to declarative VM hotplug (`hotpluggable` DV volume + virtio disk) when KubeVirt ≥ v1.9 (OCP-Virt 5.x) rejects it with "VMI ... is owned by a VM"; in-guest lsblk diff, mkfs, mount, write test; visible within KUBUSAN_VM_BOOT_MAX_SECONDS (T5). | Linear, Thin | kubusan-\<mode\> (root FS DV + hotplug block DV) | Suite · VM |
| t/vm-live-migration.sh | Live-migrate a VM whose root is an RWX block DV (the only live-migratable KubuSAN shape): LiveMigratable/StorageLiveMigratable conditions, node change, no guest reboot, marker readable. | Linear, Thin | kubusan-\<mode\> (RWX block DV) | Suite · VM |
| t/vm-migration-trio-integrity.sh | Three VMs on three nodes migrated in waves (converge onto one, spread back), with a hash-chained per-guest writer ledger (`tests/t/lib/vm-trio-ledger.sh`) and an integrity scrub after every wave; no reboot or ownerless windows, correct export topology. | Thin | kubusan-\<mode\>, 3× RWX block DV | Suite · VM |
| t/vm-migration-zero-eio.sh | Live migration of the RWX block root as a zero-EIO activation handoff (issue #60, PRs #109/#111): a continuous O_DIRECT writer in the guest sees no ERR/EIO, gapless sequence, exactly one owner change; pod-level twin: `tests/lab3/repro-k5.sh`. | Thin | kubusan-\<mode\> (RWX block DV) | Suite · VM |
| t/vm-snapshot-restore.sh | Filesystem-mode VolumeSnapshot of the VM root DV → restore DV from the snapshot → clone VM boots with the exact marker/data (VM semantics of `t/snapshot-fs.sh`; FS snapshots since v0.17.0-beta; Linear unsupported on both sides → Thin only). | Thin | kubusan-\<mode\> (FS DV source + restore) | Suite · VM |
| t/vm-snapshot-restore-block.sh | Block-mode twin: VolumeSnapshot of the block root DV → restore DV (CDI DV-from-snapshot path) → clone VM sees the exact raw device marker (T3 block; snapshot source forced thin, restore on the suite class = supported full-copy). | Linear, Thin | source kubusan-thin (imperative `mode=thin`); restore kubusan-\<mode\> | Suite · VM |

## 10. Preflight & self-service

| Script | Purpose | Modes | StorageClass(es) | Runner |
|---|---|---|---|---|
| preflight/preflight.sh | Cross-node quorum through the preflight DaemonSet from `deploy/kubernetes/preflight`: collect one completed report per planned node and evaluate the VG/PV/LV/WWID views as a quorum table (planned node without report = FAIL; shared VGs must be visible and agree). | n.a. | n.a. | manual (cluster; `apply\|collect\|all`) |
| preflight/quorum_test.sh | Offline unit tests of the quorum evaluation of `preflight.sh collect` with fake-kubectl stubs and JSON fixtures (a–f incl. regressions): no false PASS through silent nodes, no empty tables. | n.a. | n.a. | offline selftest |

## 11. Failure, takeover & OLM lifecycle — external clusters (manual)

| Script | Purpose | Modes | StorageClass(es) | Runner |
|---|---|---|---|---|
| power-fail-external.sh | Power-loss scenarios S1/S2/S4/S6/S7 (docs/4) against an external cluster: hard-crash a node via `oc debug node/…` + sysrq with bootID proof; one “S? RESULT: PASS\|FAIL” line each (T3 acceptance runner). Uses the shared crash machinery `t/lib/crash.sh`. | n.a. | `kubusan-thin` + `kubusan-thin-large` (script-owned PVCs) | manual (KUBECONFIG) |
| takeover-external.sh | Forced takeover (issue #65): writer pod on an RWO FS PVC, node V hard-crashed and down; force-delete the pod + annotation `kubusan.io/force-activate=<survivor>` → the survivor takes over the activation (event ActivationForcedTakeover), data intact, V stays quiet after reboot. Uses `t/lib/crash.sh`. | n.a. | `kubusan-thin` (script-owned PVC) | manual (KUBECONFIG) |
| upgrade-vn-external.sh | OLM upgrade story (issue #226): install FROM from an index carrying its complete replaces chain (`--predecessors`, docs/1 Step 1A flow), rebuild the catalog with FROM+TO, and let OLM step across via the released `spec.replaces` chain (release.sh --replaces, #240); asserts the CSV flip, operator + operand image convergence and a provisioning smoke on a script-owned storage class — administrator classes are never touched (“UPGRADE-VN PASSED”). | n.a. | `kubusan-upgradetest` (script-owned SC + smoke PVC) | manual (KUBECONFIG) |
| stale-lockspace-external.sh | Live proof of issue #491 (stale sanlock lockspace self-heal): manufactures a GHOST lockspace on a spare LUN (`vgcreate --shared` + `vgimportdevices` on every node, then dd-zero the label area without `vgremove`/`lvmlockctl --kill`), probes the canonical vgcreate for the pre-fix -218 block, then lets the wizard create `KSAN_TARGET_VG` via a `KubuSanStorage` CR with `enableSetup: true` — PASS = Setup=True plus the `StaleLockspaceCleared` trail (the probe line reports `proven-block=yes|no`). Subcommands `prepare\|scenario\|cleanup`; host verbs via `oc debug node/… nsenter`; never touches non-spare devices (`KSAN_GHOST_DEVICE`). | n.a. | n.a. (script-owned CR + spare LUN only) | manual (KUBECONFIG, after the suite) |
| foreign-namespace-external.sh | Live proof of issue #497 (foreign install namespace degrades): OLM-installs the operator from an existing CatalogSource (`KUBUSAN_CATALOG`/`KUBUSAN_CHANNEL`, asserted not created) into a fresh third namespace; PASS = operator Available, Warning event `ForeignInstallNamespace`, no 10 s retry loop over a 3-min log window while the operand DaemonSets + SCC `kubusan-node` converge, and the namespace's PSA labels untouched. Requires a cluster clean of other KubuSAN installs; `cleanup` removes namespace, OLM/operand remnants and (guarded) the cluster-scoped ones; CRDs kept. | n.a. | n.a. | manual (KUBECONFIG, after the suite) |

## 12. Lab acceptance (local QEMU labs, manual)

**Tier T1 — tests/lab/ (single-node k3s in a QEMU VM, loop LUN; lab SC on VG `kubusan`):**

| Script | Purpose | Modes | StorageClass(es) | Runner |
|---|---|---|---|---|
| lab/smoke.sh | Full thin life cycle in the lab: provisioning, RWO mount, writes, snapshot, clone, block and FS expansion (“SMOKE PASSED”). | Thin | kubusan-thin (lab) | manual (Lab T1) |
| lab/power-fail.sh | Power-failure spike phase 4a: pull the VM's plug at defined operation points (`vm-ctl.sh kill`) and check the self-healing expectations after boot (“S\<n\> PASS/FAIL”; scenario S6 without reboot). | Thin | kubusan-thin (lab) | manual (Lab T1) |
| lab/deploy.sh · lab/vm-create.sh · lab/vm-ctl.sh | Test infrastructure (not tests): driver build+deploy in the lab VM / QEMU guest creation / VM lifecycle start\|stop\|kill\|ssh\|console. | — | — | infrastructure |

**Tier T2 — tests/lab3/ (three-node k3s on a shared NBD LUN; deploys kubusan-thin on VG `kubusan`, plus script-created shared-VG classes):**

| Script | Purpose | Modes | StorageClass(es) | Runner |
|---|---|---|---|---|
| lab3/smoke.sh | Multi-node smoke: RWO volume through all three nodes, RWX block on two nodes simultaneously (NBD export, cross-checked), snapshot on node A → clone on node B, mounted FS expansion. | Thin | kubusan-thin | manual (Lab T2) |
| lab3/power-fail.sh | Multi-node power loss (T2 twin of `lab/power-fail.sh` S1): informative cross-node takeover probe on the dead victim + crash-recovery verdict (fresh bootID, re-attach with marker + 400Mi checksum). | Thin | kubusan-thin | manual (Lab T2) |
| lab3/t2-matrix.sh | T2 scenario matrix by docs/4 IDs (subcommands s2 s4 s6 s7 takeover) with SIGKILL VM crashes and mandatory bootID checks; S1 = `lab3/power-fail.sh` itself (“\<S\> RESULT: PASS\|FAIL”). | Thin | kubusan-thin | manual (Lab T2) |
| lab3/lockd-takeover.sh | Lock-manager lifecycle proofs (dedicated kubusan-lockd DaemonSet): (ii) lease re-take after pod deletion on the activation holder without LV deactivation; (iii) migration from the old sidecar format to the lockd form without lock incidence (upgrade shape, `fixtures/`). | Thin | kubusan-shared-thin (script-created shared VG) | manual (Lab T2) |
| lab3/pool-full-snapshot.sh | Regression issue #92: a full, refusing thin pool must heal itself (pool controller extends instead of livelocking) and must not leak the internal snapshot CR when external-snapshotter gives up an unbound Create (LVM refusal wrapper, torn back down). | Thin | kubusan-thin | manual (Lab T2) |
| lab3/quiesce-verify.sh | Live re-verification of the application-consistent snapshot fixes (PR #98): freeze/thaw event sequence on the volume, write hang during freeze as probe, quiesce fast path on a never-mounted volume (“VERDICT”). | Thin | kubusan-thin | manual (Lab T2) |
| lab3/repro-f5.sh | Regression: snapshot livelock on a full, deactivated per-PVC pool (issue #92 family): a snapshot after deactivation must converge because the fix activates the pool on demand for creation work. | Thin | kubusan-thin | manual (Lab T2) |
| lab3/repro-k1.sh | Canonical repro (v0.16.1 gate): RWO cross-node enforcement — a second pod with the same RWO claim on another node must not stage (fix 0d74b69; earlier: two rw globalmounts of one ext4). | Thin | kubusan-thin | manual (Lab T2) |
| lab3/repro-k2.sh | Canonical repro (v0.16.1 gate): a manager restart must not swallow blockdev node-name collisions — deterministic QMP naming and verification that an export never serves another volume's LV (fix PR #109/8793ec9). | Thin | kubusan-thin | manual (Lab T2) |
| lab3/repro-k3.sh | Canonical repro (v0.16.1 gate): clone/snapshot-restore from an in-use RWX source volume; InterestedNodes must not dismantle the source's attachToNodes (EIO for the live writer; fix cd37410, PR #109). | Thin | kubusan-thin | manual (Lab T2) |
| lab3/repro-k5.sh | Canonical repro (v0.16.1 gate): RWX activation handoff with zero EIO — pod-level twin of `t/vm-migration-zero-eio.sh`; drain handshake instead of a deactivation race (issue #60, PR #109). | Thin | kubusan-thin | manual (Lab T2) |
| lab3/repro-q8.sh | Not a fix-repro but a kernel-truth pin: fsfreeze/umount matrix on the lab kernel (umount of a frozen ext4 → exit 0, open dm count stays 1, remount still frozen); future kernel drift trips here instead of surfacing as a mysterious driver regression. | Thin | kubusan-thin | manual (Lab T2) |
| lab3/shared-lockd.sh | Shared-VG scenario (issue #138): create a `--shared` VG on a second lab LUN like a SAN admin would; the containerised lock stack (sanlock + lvmlockd in the lockd DaemonSet) proves provisioning, IO, node handoff with lease migration, snapshot and clone. | Thin | kubusan-shared-thin (created in-script) | manual (Lab T2) |
| lab3/thinlock-repro.sh | Regression: thin-pool metadata loss across a lockd restart on the holder of a live RWX volume (TransId-rewind signature); a sha256 ledger per pod as proof that mappings must not disappear. | Thin | kubusan-shared-thin (created in-script) | manual (Lab T2) |
| lab3/thinmeta-e4-acceptance.sh | E4 acceptance of the pre-activation gate (issue #165): a thin pool with a destroyed dm-thin superblock (TransId=1 shape, 2KiB `_tmeta` zeroed) must NEVER be (re-)activated — end-to-end refusal proof. | Thin | kubusan-shared-thin (created in-script) | manual (Lab T2) |
| lab3/build-cluster.sh · lab3/deploy.sh · lab3/teardown.sh · lab3/vm3-create.sh · lab3/vm3-ctl.sh · lab3/lab3-lib.sh · lab3/fixtures/ | Test infrastructure (not tests): build the lab cluster / deploy driver+SCs / teardown / create node VMs / drive the VMs / shared helper library / manifest fixtures for lockd-takeover. | — | — | infrastructure |

## 13. Test harness & offline selftests

| Entry | Purpose | Runner |
|---|---|---|
| kubevirt/test_guest_console.py | Offline unit tests of the console output parsers of `guest_console.py` (regression F7: begin-marker boundary + 80-column wrap; no cluster access). | offline selftest (`python3 -m unittest discover -s tests/kubevirt`) |
| kubevirt/lib.sh — relay selftest | Offline proof of the console relay chunker (>3KiB payloads, base64, sha256) without a cluster; the relay delivers long commands into the guest as chunk files. | offline selftest (`bash tests/kubevirt/lib.sh selftest-relay <log>`) |
| t/lib/vm-trio-ledger.sh | Hash-chained guest ledger library with its own offline selftest (writer/scrub semantics + e2fsck proofs). | offline selftest (`bash tests/t/lib/vm-trio-ledger.sh selftest <workdir> <log>`) |
| deployers/readiness_test.sh | Offline unit tests of the deploy readiness gates of issue #397 with a fake-kubectl stub (quorum_test.sh pattern, a–n): `ksan-poll-manager-stable` distinguishes crash loops (manager `restartCount` growth, incl. the passing moment) from plain timeouts, and (issue #562) reports an unreadable restart-count baseline or unreadable pass-moment audits as infra error 3 instead of silently disabling the guard; `__external_ensure_crd` creates missing CRDs, waits for Established and reports stuck deletions loudly. Cases o–v cover the external fixture matrix of issue #560: the Linear run declares `kubusan-linear` + `kubusan-thin` (cross-mode sources), the render substitutes the external volume group, and `__external_ensure_fixture_class` verifies provisioner/VG/mode/ownership before reuse — exact run-owned match reused, matching-but-unmarked class reused and reported as preserved, stale (wrong VG) or wrong-mode class replaced, foreign provisioner refused untouched, unreadable class fails closed. Cases w–hh cover the shipped-admission parity and teardown symmetry of issue #564: a diverging existing CRD schema is refused with fingerprint + normalised-schema-diff evidence (declared upgrade test via `KSAN_EXTERNAL_CRD_UPGRADE=1` proceeds with that evidence), missing `kubusan-node` applies the shipped `deploy/kubernetes/scc` object marked run-owned (never the built-in privileged SCC; a pre-existing operator-owned one is kept), per-pod SCC admission is verified against the shipped model (controllers under privileged trip KSA-15), and uninstall releases only run-owned resources symmetrically through the installed trees. | offline selftest (`bash tests/deployers/readiness_test.sh`; needs python3) |
| lib/eligibility_test.sh | Offline unit tests of the shared eligibility engine and the release verdicts of issue #562: one engine for both runners, SKIP as return code 77 (the old `exit 77` killed the classic runner mid-catalog), mixed eligible/ineligible selections, broken attribute lines as harness errors, deferral while cluster state is unknowable, and the verdict table — all-skipped ⇒ 78 (with the `KSAN_ALLOW_ALL_SKIPPED` opt-in), cancellation ⇒ 130, failures ⇒ 1, `KSAN_ACCEPT_MIN_COMPLETED` acceptance minimum. | offline selftest (`bash tests/lib/eligibility_test.sh`) |
| lib/workload-ready_test.sh | Offline unit tests of the identity-checked readiness predicates of issue #562 with a fake-kubectl stub: the five expected operand identities must each exist and pass checked reads — API errors, missing/partial workloads, stale `observedGeneration`, insufficient Ready counts, incomplete status, missing `kubusan.io` CSINode registration all fail closed; the registration check is optional without node identity (unset/empty `NODES`). | offline selftest (`bash tests/lib/workload-ready_test.sh`) |
| lib/logs_test.sh | Offline unit tests of the log stamping helpers of issue #580: every `__log*` helper must return 0 with a dot-decimal stamp — on comma-decimal locales the unpinned `printf '%6.1f'` returned 1 and, under the runner's `errexit`, aborted every failure/cancel/verdict path with rc 1 (the #562 verdicts 78/80/130 and the guard's infra verdict 3 could never fire); comma-locale cases self-skip when no `de_DE` locale is installed. | offline selftest (`bash tests/lib/logs_test.sh`) |
| lib/fs_sc_test.sh | Offline matrix selftests of the `ksan-fs-sc` StorageClass selector of issue #561 with a fake-kubectl stub: the xfs fixture is per mode (`kubusan-$mode-xfs`) and carries the suite's mode (a Linear run must never exercise a Thin fixture); a pre-existing class is reused only on an exact mode+fstype+volume-group match and replaced otherwise; stdout is exactly the one-line class name (the old `ksan-stage`/`kubectl create` output leaked into `$(ksan-fs-sc)` and produced invalid PVC YAML — rendered PVC/StorageClass YAML is validated with PyYAML). | offline selftest (`bash tests/lib/fs_sc_test.sh`; needs python3+PyYAML) |
| lib/suite_teardown_test.sh | Offline unit tests of the strict suite teardown of issue #565 with a fake-kubectl stub: the shared inventory (`ksan_inventory`/`ksan_leaks`) covers Volume, `kubusan.io` PV, Snapshot, ThinPoolLv, LinearLv and NbdExport and distinguishes clean / leaked / unreadable-API (the old checks read API errors as "no leaks" and omitted LinearLv); a leaked LinearLv, an unavailable API and a failed uninstall become dedicated `<leak-check>`/`<teardown>` JUnit failures that fail the release verdict; normal pre-test cleanup never force-deletes or strips finalizers — that destructive recovery is opt-in via `KSAN_SUITE_FORCE_CLEANUP=1`. | offline selftest (`bash tests/lib/suite_teardown_test.sh`) |
| lib/release_matrix_test.sh | Offline selftest of `release.sh`'s release matrix gate of issue #566 (release approval must not outpace the recorded compatibility matrix), driven through its standalone `--check-matrix VERS PREV` verdict mode against fake docs trees: stamp currency rules (stamp == cut passes; stamp >= predecessor passes; older blocks rc 1, with the `--dry-run` warn and `--matrix-override` policies), prerelease cuts compared on the X.Y.Z core, a missing stamp line as a hard failure, cross-doc cell consistency (a flipped snapshot cell in either docs/1 or docs/12 blocks rc 1 even under `--dry-run`) and the header-name column anchors; the final case asserts the committed real docs/1 + docs/12 pair passes. | offline selftest (`bash tests/lib/release_matrix_test.sh`) |
| lib/release_replaces_test.sh | Offline selftest of `release.sh`'s replaces-edge handling of issue #653 (a flagless cut silently dropped the committed CSV edge; a stale edge failed the hub `orange` job), driven through its standalone `--check-replaces VERS PREV` verdict mode against fake CSV trees with the hub probe injected via `RELEASE_HUB_LISTING_CMD` (never touches the real hub repos): a flagless cut inherits the committed `spec.replaces` (matching the CI bundle-sync pin), `--replaces` overrides it, channel heads past the edge warn naming both hub repos and both heads with rc 0 (the v0.25.13 shape), an unreachable or partially reachable hub only warns "channel head unknown - verify replaces edge manually" (the cut proceeds offline), a chainless tree probes no heads, and the real committed CSV inherits to exactly its own value. | offline selftest (`bash tests/lib/release_replaces_test.sh`) |
| deployers/render_test.sh | Offline render assertions over the kustomize install trees (issue #323): volume-only base without any VolumeSnapshotClass or csi-snapshotter sidecar; deploy/snapshots, deploy/openshift, deploy/devel and config/operator all carry the class (and the first and last the sidecar). | offline selftest (`bash tests/deployers/render_test.sh`; needs kubectl for `kubectl kustomize`) |
| kubevirt/guest_console.py · kubevirt/lib.sh | Infrastructure: pexpect serial-console runner (the canonical in-guest verifier), VM test helpers (`ksan-vm-*`, incl. `ksan-vm-migrate-to`). | — |
| t/lib/ — crash.sh · vm-hygiene.sh · consecutive-nodes-common.sh | Shared test bodies: the hard-crash machinery (used by both external failure tests), the VM migration hygiene probes, and the shared consecutive-nodes body. | — |
| tests/lib/ — incl. device-pods.sh | Harness helpers sourced by `run.sh` (PVC/pod creation incl. `ksan-create-device-pod`, cluster queries, suite support). | — |
| t-data/ (Containerfile, scripts/) | Source of the test image (fio, csi-sanity, `mount-rwx-helper.sh`, `nbdexport-helper.sh` …); consumed via `--test-image`, not a test itself. | infrastructure |

Four CI jobs keep the harness itself honest (`shell-selftests`,
`shellcheck` over `tests/t`, `deploy overlays parse`, plus the normal
Go gates) — see `.github/workflows/ci.yml`.

## Maintenance notes

* Prefer one purpose sentence in each test's header comment (the
  catalog above is derived from the test bodies where a header was
  thin); keep `ksan-supported-modes` and any `ksan-requires-*` lines
  accurate — `run.sh` and the suite gate skip on them.
* Shared machinery belongs in `tests/t/lib/` or `tests/lib/` (both
  outside / inside the suite glob respectively) rather than in another
  copy; where two copies had drifted, keep the better one and say so
  in the commit.
