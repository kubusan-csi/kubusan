# Test & Validation Status

Maintained catalog of executed tests against **real clusters** —
container workloads *and* real KubeVirt virtual machines — plus their
current status.  Update this file whenever an external suite run, a
power-failure scenario, or a VM canon run completes (append-only
history, current-state table on top).

Unit/envtest coverage lives in CI (`go test ./...` via
`make test-cover`, 21 packages with test files, lint) and is not
itemized here.  `csi-sanity` is **not** a CI job: it is a suite test
(`tests/t/csi-sanity.sh`) behind the `test-image` feature gate, run
where the CSI test image is deployable (T1/T2 and the lab).

Which features exist per volume mode (Thin vs. Linear) is summarized
in [docs/12-storage-modes.md](12-storage-modes.md); note that
snapshot, clone and autoextend runs below are Thin-mode by their
nature (those features do not exist on Linear), and the power-failure
spike exercised thin volumes.

## Environments

| Env | What it is | Storage backend |
|---|---|---|
| **lab cluster A (OpenShift bare metal)** | Bare-metal OpenShift 4.22, 3 workers (+CNV/OpenShift Virtualization for VM tests) | real shared SAN LUN, an example fixture VG (ours was named `test-vg1`, ~193 GiB thin) |
| **lab cluster B (local qemu)** | Local qemu/KVM 3-node k3s cluster (cluster *nodes* are VMs) | qemu `nbd-client`/NBD LUN, VG `kubusan` |
| T1 mini-lab (historical) | single-node k3s + loopback LUN | loop file |

Reference driver builds for the state recorded below: dedicated
pre-release builds carrying #92/#93/#98/#99, run separately on lab A
and lab B.  The tagged `v0.16.0` image itself never ran a full suite;
the follow-up rounds shipped as v0.16.1 and the v0.17.0-beta
automation wave and are tracked in the CHANGELOG, not here.  Treat
this page as the v0.16-era snapshot it is.

## Current state — Linear runs on lab A (2026-12-13, enable canon, issue #304)

First Linear-mode runs since provisioning was gated off (PR #337).
Driver: the un-gated enable build (branch image, LinearLv node routing
per #363); kustomize install, `run.sh --mode Linear`, VG `test-vg1`
bootstrapped `--shared` on one 200 GiB SAN LUN.

| Test | Area | Status | Note |
|---|---|---|---|
| mount-rwo | RWO mount/IO lifecycle | PASS (74 s) | Linear LV created on a node executor (`lvcreate` via the node nsenter path); cluster-controller log verified 0 LVM invocations |
| consecutive-nodes | re-attach across nodes | PASS (33 s) | |
| resize-offline | offline expansion | PASS (34 s) | Grow travels as a new `LinearLv` generation |
| storage-reuse | PV delete + reuse | PASS (46 s) | Remove request deletes the LV on a node; `LinearLv` set drains to empty |

Manual failover canon (same run, 100 GiB Linear PVCs): a Create claim
whose executor kept failing on VG capacity stayed `Claimed`; after the
lease expired a **second node stole it**, its existence probe saw no
LV, and exactly one `lvcreate` succeeded — `Published` on the new
executor with the ownership and binding tags present and precisely
one LV in the VG.  Deleting the claimant PVCs routed the Removes
through nodes (all `LinearLv` objects drained, LVs gone).  Two side
findings: capacity pressure correctly parks a claim in bounded retries
(no CSI-side timeout burn), and the `KubuSanStorage` wizard cannot
bootstrap the *first* shared VG (`pvcreate` before the sanlock global
lock exists) — filed as issue #370.

## Current state — container (Pod) tests on lab A

Latest combined suite run 2026-11-26/27
(`tests/run.sh --use external ... suite`, JUnit archived).  Four
pod-test FAILs in that single run were traced to an external actor
deleting `clusterrole/manager-role` mid-run (controller-runtime 403
backoff ~15-25 min) — they are green in clean runs; the notes keep
both facts honest.

| Test | Area | Status | Note |
|---|---|---|---|
| mount-rwo | RWO mount/IO lifecycle | PASS (48 s) | |
| fs-mount-rwo | Filesystem-mode RWO | PASS (47 s) | |
| mount-rwx | RWX multi-attach | PASS baseline | SKIP in the combined run (deployer feature gate); green in dedicated runs, incl. #73 convergence checks (0-4 s after owner move) |
| rwx-handoff | RWX owner handoff | PASS baseline | 106 s in the #72 validation run |
| consecutive-nodes | re-attach across nodes | PASS (36 s) | |
| consecutive-nodes-rwx | RWX across nodes | PASS (37 s) | |
| fs-consecutive-nodes | FS re-attach across nodes | PASS (39 s) | |
| fs-fsgroup | fsGroup handling | PASS (30 s) | |
| snapshot | snapshot create/restore | PASS baseline | issue #92 (pool-full livelock + orphaned internal Snapshot CR) fixed via PR #100 - lab B regression `tests/lab3/pool-full-snapshot.sh` proves both self-heals; lab A re-run confirmation rides the next suite pass |
| snapshot-cross-node | snapshot from second node | PASS (58 s) | |
| clone | PVC-to-PVC clone | PASS baseline | FAIL only inside the RBAC-sabotage window; green clean |
| resize-rwo | online RWO expansion | PASS (26 s) | |
| resize-rwx | online RWX expansion | PASS baseline | FAIL only inside the sabotage window (#58 regression fixed and verified) |
| resize-offline | offline expansion | PASS (38 s) | |
| autoextend | auto-extend guard | PASS baseline | FAIL only inside the sabotage window |
| storage-quota | quota accounting | PASS (113 s) | |
| storage-reuse | PV reuse | PASS (47 s) | |
| thinpoollv | pool/LV bookkeeping | PASS (25 s) | |
| nbd-pod-restart | node plugin restart under IO | PASS (74 s) | tolerates+verifies the #44 sweep self-heal (#72) |
| nbdexport | NBDExport CR semantics | PASS baseline | SKIP in combined run (feature gate) |
| two-sc | two storage classes | PASS baseline | SKIP in combined run (second-vg feature gate) |
| migrate | static PV migration path | SKIP (feature gate) | exercised via takeover-external instead |
| csi-sanity | CSI spec conformance | SKIP in external mode | suite test needing the `test-image` feature gate; runs where that image is deployable (T1/T2, lab) — no CI job covers it |

## Current state — XFS parity on lab A (2026-11-27)

Filesystem-type support is selected per StorageClass with
`csi.storage.k8s.io/fstype` (see `docs/1-getting-started.md`); the fs
test area is replayable for any type via `KUBUSAN_FSTYPE`
(`tests/README.md`).  Evidence for `kubusan-xfs` (on the test VG, a driver
test build), all with sha256-verified data files:

| Check | Status | Note |
|---|---|---|
| Provision + mkfs.xfs on stage | PASS | and: `mkfs.xfs` refuses < 300 MB → documented format minimum |
| Pod IO on xfs | PASS | dd + sha256, `findmnt`/`df -T` show xfs |
| Online RWO expand 512Mi→1Gi | PASS (19 s) | fs grew online (`xfs_growfs`), data hash intact |
| Offline expand 1Gi→2Gi | PASS | grew on next mount (kubelet `FileSystemResizePending` flow), both hashes intact, grown area writable |
| Snapshot of mounted xfs volume | PASS | `readyToUse` ~3 s |
| Restore while source mounted (same node) | **was broken → fixed** | xfs refuses two mounts of one UUID ("duplicate UUID" → mount's misleading "bad superblock"); driver now regenerates the UUID of clone/restore copies on first staging — released under CHANGELOG `v0.16.0` |
| Restore + UUID fix end-to-end (suite `snapshot-fs.sh`) | **PASS** | two test builds: 52.6 s and 92.6 s with guard log lines (`Found mounted xfs file system with the same UUID ... Regenerating ... gRPC success`); ext4 sanity `snapshot-fs` PASS 49.3 s, `fs-mount-rwo` xfs PASS 52.2 s. Root-cause note: earlier "fix inert" rounds deployed the pre-hardening build (sysfs uuid attribute absent on RHEL 9.8) - `docs/11-xfs-clone-duplicate-uuid.md` |

The pre-existing ext4 paths above are unaffected by the UUID logic
(ext4 mounts duplicate UUIDs by design); a `KUBUSAN_FSTYPE`-default
(ext4) run of `fs-resize-rwo` + `snapshot-fs` is part of the same
canon.

Runner-level external scripts (lab A): `takeover-external.sh`(force take-over, issue #65) and `power-fail-external.sh`
(crash scenarios) — see next section.

## Current state — OLM lifecycle runner on lab A

`tests/upgrade-vn-external.sh` proves the released OLM upgrade chain
on a live cluster (issue #226): fresh FROM install from an index
carrying its complete replaces chain (`--predecessors`), catalog
rebuilt with both releases, OLM steps across via the CSV's own
`spec.replaces` edge (cut by `release.sh --replaces`), operator and
marked operands converge, provisioning smoke on a script-owned class
(administrator classes and volumes are never touched).

| Run | Status |
|---|---|
| v0.17.2 → v0.17.3 (2026-12-09) | PASS — first chain resolved from a **released** CSV, no bundle surgery; CSV flip, `csi-node-plugin`/`cluster-controller-manager` on v0.17.3, smoke PVC Bound. Teardown hardening landed on the way: group-qualified Subscription sweep against the ACM CRD collision (#247), administrator StorageClasses never deleted (#248) |
| v0.17.3 → v0.17.4 (2026-12-10) | PASS — and with it the **declared-class restore proof** (feature #249): the administrator-declared `kubusan-csi` class, absent before the upgrade, was re-created by the new operator from the `kubusan-storageclasses` ConfigMap with the `kubusan.io/managed=true` marker, VG/expansion/CDI annotation intact. The run chain also pinned the index rule (an index must resolve the replaces chain completely; `--permissive` silences opm but ships an empty channel — #251 corrected by #252) |

## Current state — power-failure scenarios on lab A

`tests/power-fail-external.sh`, real node crashes (sysrq-b from a
privileged pod, reboot proven via `bootID` change):

| Scenario | Status |
|---|---|
| S1 total-outage self-heal | PASS |
| S2 owner-node crash mid-attach | PASS (was the #37 reality-sync driver) |
| S4 crash mid-resize | PASS (fork's first mid-resize crash proof) |
| S6 crash mid-create | PASS |
| S7 consumer-node crash | PASS |

## Current state — KubeVirt VM tests on lab A (official canon, PR #90)

One command covers pods + VMs; VM tests self-SKIP without CNV.
Acceptance run 2026-11-26: **10/10 PASS** on the PR #90 canon (the
ten `tests/t/vm-*.sh` it added), FS test green with its feature gate
(`KUBUSAN_FEATURE_FS_SNAPSHOTS=1`); the table has since gained the
two migration probes and the #224 metadata-extension regression
listed below.

| Test | What the VM does | Status |
|---|---|---|
| vm-boot-reattach | DataVolume FS root, boot, marker + 32 MiB hash, stop, re-attach, verify | PASS (227 s; boot ~10 s) |
| vm-block | Block-mode DV as virtio disk, dd region + sha256 across stop/start | PASS (206 s) |
| vm-clone | clone via PVC `dataSource`, VM sees identical data | PASS (235 s) |
| vm-clone-meta-extend | grow the source pool's thin metadata out-of-band until one `_tmeta` segment spans >= 2 PEs, then CSI-clone the root volume and boot the clone (regression #224) | PASS — first run 2026-12-09 on the ocp4bm trio with v0.17.2 (232 s; `_tmeta` 4 -> 20 MiB, 2 multi-PE segments, clone marker + sha256 identical; two test fixes landed on the way, #241/#242) |
| vm-snapshot-restore-block | snapshot -> CDI DV-from-snapshot -> clone VM boots, hash matches | PASS (251 s) |
| vm-snapshot-restore (FS) | same for filesystem DVs (#85), gate `KUBUSAN_FEATURE_FS_SNAPSHOTS=1` | PASS (265 s; VS readyToUse ~3 s) |
| vm-live-migration | RWX DV, `virtctl migrate`, node changes, uptime + data preserved | PASS (165 s; migration 12 s) |
| vm-migration-zero-eio | RWX Block DV + continuous O_DIRECT writer **inside** the guest → `virtctl migrate` → zero failed writes, exactly one activation hand-over, no leftover export/client or open dm device on the source | PASS (separate verification on the reference OpenShift test cluster with the patched console harness: 2/2 migrations, ERR=0/IOERR=0, every migration target attached — CHANGELOG; pins the zero-EIO hand-off fixed in v0.16.1, expected FAIL on v0.16.0) |
| vm-migration-trio-integrity | three VMs on three nodes with hash-chained in-guest ledger writers → migration waves (rotate, converge-onto-one, spread back), full ledger scrub + zero-eio hygiene after **every** wave, host-side `e2fsck -fn` after clean poweroff, `vgck` on each node | PASS — first full acceptance 2026-12-05/06 on the ocp4bm trio (659 s; see the ocp4bm section below) |
| vm-hotplug | add second KubuSAN disk to running VM, mkfs+mount+write | PASS (170 s; visible ~8 s) |
| vm-failure-node-agent | kill driver node pod on the VM's node | PASS (250 s; guest IO survived, clean re-attach) |
| vm-failure-controller | kill controller mid-snapshot | PASS (248 s; snapshot completed, restore works) |
| vm-failure-consumer-flap | RWX handoff A->B->A->B under VM churn | PASS (351 s) |

## Latest full acceptance — v0.25.15 on OpenShift 5.0.5 (2026-12-29, image acc02515)

**Verdict: GREEN — one canon full-suite run, zero failures, plus the
Level-3 proof round (all five Day-2 scenarios green).** Third full-suite
round on the OCP 5.0.5 trio (iac-acm1..3.ocponbm.infra-as-code.org,
K8s 1.36.7, thin mode, VG `test-vg1`, `second-vg` feature). Driver image
`…/kubusan-catalog/kubusan:acc02515`, built from `main` at `aae0cf83`
and pushed into the in-cluster imagestream via skopeo; deployed by
`tests/run.sh --use external`. No acceptance or matrix override was
used or needed.

Canon run (`vmrun-acc02515-attempt2`): **44 tests — 36 PASS / 0 FAIL /
8 SKIP**, leak check clean ("no run-owned storage objects leaked"),
3/3 nodes Ready afterwards. Identical skip set to v0.25.14 (the
deliberate `external`-deployer feature gates). The round was again a
declared CRD UPGRADE (`KSAN_EXTERNAL_CRD_UPGRADE=1`): the #664
`spec.tuning` schema on KubuSanStorage is exactly the kind of additive
field the drift guard exists to surface.

Attempt 1 (`vmrun-acc02515`, same image) scored 34/2/8 and was
therefore not stamped: `fs-resize-rwo` watched the PVC sit at the old
capacity for 60 s, and `vm-migration-trio-integrity` tripped only its
VM boot-budget watch (73 s vs. the 60 s budget — the migration itself
passed, zero-EIO). A targeted immediate re-run of exactly those two
tests passed both (129 s / 874 s), classifying them as load flakes of
the long VM tail; the same round's leak check however caught a genuine
defect — `DeleteVolume` retried "volume is still staged" while the
`Volume` CR reported `staged: []`, orphaning the CR and its LV behind
a `Released` PV. Recorded as [#666](https://github.com/kubusan-csi/kubusan/issues/666)
(phantom-staging family, sibling of #637); it did not reproduce in the
stamped attempt-2 full canon.

**Level-3 (Full Lifecycle) proof — the five scenarios of
[docs/14](14-day2-operations.md#what-acceptance-would-look-like-proof-not-promise),
as required by [docs/capability-levels.md](capability-levels.md):**

| Scenario | Test | Result |
|---|---|---|
| Refuse blocks maintenance | `node-maintenance.sh` (canon) | PASS 117.9 s |
| Evict honors PDB and VMI | `node-maintenance.sh` (canon) | PASS (same run) |
| Rebalance over the drain handshake | `node-rebalance.sh` (canon) | PASS 173.7 s |
| Mid-flight abort | `node-maintenance.sh` (canon) | PASS (same run) |
| Dead-node force takeover | `node-force-takeover.sh` (feature-gated) | PASS 1439.5 s |

The takeover proof ran in a dedicated round (`vmrun-acc02515-takeover`,
`--feature node-force-takeover`, same image, same day) because the
gate keeps it out of the shared canon: BMC fence evidence, honest
lease wait, arm observed after `2026-12-29T18:01:47Z`, takeover onto
`iac-acm2`, fenced node returned to Ready, leak check clean. This
completes the flip condition of issue #483; the CSV `capabilities`
annotation moves to **Full Lifecycle** with this cut.

The round exercised the v0.25.15 payload: #662 (name the VG via
`--select` in the write-rate PV query), #664 (capacity reserve knobs on
the wizard as `spec.tuning`, live-probed CR-only on 29.12. before the
cut), and #665 (capacity admission reads KubuSanStorage CRs directly —
the admission verdicts quoted above were produced against it).

Round history: 36/0/8 here <- 36/0/8 v0.25.14 <- 34/2/8 v0.25.13 <- ...

## Latest full acceptance — v0.25.14 on OpenShift 5.0.5 (2026-12-29, image acc02514)

**Verdict: GREEN — one canon full-suite run, zero failures.** Second
full-suite round on the OCP 5.0.5 trio (iac-acm1..3.ocponbm.infra-as-code.org,
K8s 1.36.7, thin mode, VG `test-vg1`, `second-vg` feature). Driver image
`…/kubusan-catalog/kubusan:acc02514`, built from `main` at `135d1024` and
pushed into the in-cluster imagestream via skopeo; deployed by
`tests/run.sh --use external`. No acceptance or matrix override was used
or needed.

Canon run (`vmrun-acc02514`): **44 tests — 36 PASS / 0 FAIL / 8 SKIP**,
leak check clean ("no run-owned storage objects leaked"), 3/3 nodes Ready
afterwards. All 8 skips are the deliberate feature-gate skips of the
`external` deployer (`alert-fire`, `node-force-takeover`,
`hostid-phantom-lease`, five `test-image`-group tests) — the identical set
of v0.25.13. Against that round's 34/2/8, the two failures it carried -
the `thinpoollv` activation race and the `vm-migration-zero-eio` ledger
count - were hardened in #648 and pass here at 35.6 s and 202.4 s
respectively: the first zero-failure full canon in the round history.

The round ran as a declared CRD UPGRADE (attempt 1 stopped after 15 s at
the suite's CRD drift guard: the #652 KubuSanStorage schema adds the
per-node `vgWriteRateBytesPerSec` and fleet `writeRateBytesPerSec` status
fields; the guard correctly refuses silent schema divergence, so attempt 2
re-ran with `KSAN_EXTERNAL_CRD_UPGRADE=1`, declaring live schema as input
and candidate as output - exactly what shipping a release onto installed
clusters means).

The round exercised the whole v0.25.14 payload: the capacity floor
(#642/#651, dedicated live rounds 29.12.), the #652 write-rate bus with
its term disabled by default (`KUBUSAN_FORECAST_WINDOW` unset - the round
proves the zero-interference default, the wired term's live probe is a
separate dedicated check), the #647 thin-finalizer wedge fix, the #655
runbook correlation, the #657/#658 metric routes (dedicated live rounds
29.12.), and the #659 release-edge tooling (CI selftests; this cut is its
first real use).

Round history: 36/0/8 here <- 34/2/8 v0.25.13 <- 33/3/8 v0.25.10 <- ...

## Latest full acceptance — v0.25.13 on OpenShift 5.0.5 (2026-12-28/29, image acc02513)

**Verdict: GREEN — one canon full-suite run, its two failures root-caused
(non-product) and re-verified green on dedicated re-runs, the v0.25.8
precedent.** First full-suite acceptance round on the OCP 5.0.5 trio
(iac-acm1..3.ocponbm.infra-as-code.org, K8s 1.36.7, thin mode, VG
`test-vg1`, `second-vg` feature). Driver image `…/kubusan-catalog/kubusan:acc02513`
(image ID `a8bc2e52`), built from `main` at `731441ce` and pushed into the
in-cluster imagestream via skopeo; deployed by
`tests/run.sh --use external`. No acceptance or matrix override was used
or needed.

Canon run (`vmrun-acc02513b`): **44 tests — 34 PASS / 2 FAIL / 8 SKIP**,
leak check clean, 3/3 nodes Ready afterwards. All 8 skips are deliberate
feature-gate skips of the `external` deployer (`alert-fire`,
`node-force-takeover`, `hostid-phantom-lease`, five `test-image`-group
tests). The round exercised the whole v0.25.13 payload live: the
`KubuSanNodeMaintenance` CRD, webhook and controller with
`tests/t/node-maintenance.sh` (#628/#632 — PASS in this very round), the
#637 phantom-lease self-heal (its own live scenario is feature-gated out
here; it fired productively during the #484 fire demo below), the fenced
force path (#630), correlated conditions / CR events / day-2 metrics /
alert wave 2 (#484) and the console status-alerts (#640). The alert-fire
demo itself (#644) is feature-separated on purpose — it is NOT part of
every acceptance round; its live evidence is the dedicated section below
(9/15 shipped alerts proven firing).

The two failures, root-caused and re-verified green:

*   `tests/t/thinpoollv.sh` — its create hit `AlreadyExists: object is
    being deleted` against a ThinPoolLv CR stuck Terminating from the
    poisoned earlier round on the shared cluster. The wedge is a genuine
    product defect, tracked as **#647**: deleting a ThinPoolLv CR while
    `spec.thinLvs` still lists entries never finalizes — the teardown
    waits for `status.thinLvs` to empty and returns without requeue, and
    only a spec change could empty it. Patching the entries to `Removed`
    proved the teardown itself healthy (CR, LVs and finalizer gone in
    ~10 s). Dedicated re-runs on a clean cluster: **PASS 33.3 s**
    (`vmrun-acc02513g`), PASS again 35.2 s (`vmrun-acc02513h`).
*   `tests/t/vm-migration-zero-eio.sh` —
    `writer result lines are not all successes (OK=29 of C=28)` with
    `ERR=0 IOERR=0`: MORE successes than the sampled command count, i.e.
    not one guest write failed — a ledger-tally race, tracked as
    **#648**. Dedicated re-runs: **PASS 204.8 s** with C==OK=29
    (`vmrun-acc02513d`) and PASS 209.0 s (28 guest writes,
    `vmrun-acc02513h`), each with exactly one activation hand-over
    acm1→acm2.

Round history (for honest reading): this was round 3 on OCP5. Round 1
aborted on cluster registry trust (fixed with the ingress-operator CA
dropped into `/etc/containers/certs.d/<default-route>/ca.crt`, pull-time,
no crio restart). Round 2 (`vmrun-acc02513`, 7 FAILs) was invalidated by
operator interference on the shared lab — a deploy against the broken
round-1 state, manual pod deletions, and finally a hung `lvremove` that
kept an EXCLUSIVE sanlock lock on `test-vg1` across lockd pod restarts,
stalling every CreateVolume cluster-wide (`lvmlockctl -i` identified the
holder; killing it instantly restored shared locking; the single-test
`clone.sh` repro PASSED in 84.6 s proving the product healthy). Every
failure of the poisoned rounds PASSED inside the canon run above.

## Latest full acceptance — v0.25.10 (2026-12-21, image v0.25.10-rc1)

**Verdict: GREEN.** Full OLM lifecycle canon on the ocp4bm trio:
`tests/olm-upgrade.sh` upgraded a from-scratch v0.25.9 install to the
digest-pinned candidate bundle
`quay.io/kubusan-csi/kubusan-operator-bundle:v0.25.10-rc1`
(`sha256:4dd49bd2…`, external pin per issue #583) and PASSed every
phase: install provenance (CSV from the test CatalogSource only),
upgrade InstallPlan and CSV Succeeded, the whole operand fleet
converged within 60 s to exactly the registry-derived operand digest
`sha256:181690d9…` (1e), old-volume integrity across the upgrade
(2a), and a fresh provision/attach/write/delete round-trip whose
serving node was digest-pinned to the post-upgrade operand (2b).
**PHASE 3 negative control**: pinning a node DaemonSet back to
v0.25.9 made the verifier fail exactly as required — the green verdict
is machine-proven fail-able. Afterwards `--teardown` removed the
install as the exact inverse of the install (CSIDriver, CRDs, SCs,
PVs, VolumeAttachments, CSVs, namespace all gone, verified API- and
node-side), down to raw LUNs.

The tested tree is byte-identical outside `tests/` to `v0.25.10-rc1`
(`git diff v0.25.10-rc1..HEAD` touches only the runner); everything
the release adds on top of the v0.25.8 full-suite image
(`v0.25.8-rc1`, PASS 2026-12-20 above) is product code with its own
live or CI evidence in this round:

* **#551 (bundle)**: the shipped `v0.25.10-rc1` bundle carries an
  explicit `RELATED_IMAGE_KUBUSAN` env entry on the operator
  container (`ghcr.io/kubusan-csi/kubusan:v0.25.10-rc1`) plus
  `relatedImages` — read directly out of the Quay bundle image.
* **#555 (NBD TLS status)**: flipping `KubuSanConfig/kubusan
  spec.nbdTLS: enabled` live produced the key-material Secret, the
  TLS-carrying `node-controller-manager` template
  (`KUBUSAN_NBD_TLS`, qemu `tls-creds`/`tls-authz`), then
  `NBDTLSApplied=True` → `NBDTLSReady=True` → `effectiveNBDTLS=enabled`
  with `observedGeneration=1` — every stamp AFTER rollout evidence,
  the exact contract the fix introduced. The preserve-the-template
  branches (Secret/injection failure) are unit-covered in CI.
* **#568 (abandoned-CR contract)**: full scenario live — deleting a
  Retain PV keeps the Volume CR and its LVs
  (`RetainedByPvObservation`); a CR whose binding intent cannot be
  proven (annotation chain removed, absence record aged) fired
  `AbandonedVolumeCrIntentUnproven` and the sweep left CR, LVs and
  data untouched (report-only); `kubusan.io/pv-observation=admin`
  re-armed reclamation and the CR was reclaimed on the next sweep.
* **#562/#563 (verdict truth)**: embodied by this very canon — the
  eligibility engine, identity-checked deploy readiness, strict
  post-upgrade verification and the negative control all ran green
  (PHASE 3 above proves the rejection path).
* **#570 (CDI StorageProfiles)**: shipped since v0.25.9, unchanged in
  this release.

The round also found and fixed nine defects **in the runner itself**
(issues #580, #582, #584, #586, #587, #589, #590, #591, #593 — PRs
#581, #583, #585, #588, #592, #594): locale-dependent log stamps,
digest/transport mismatches, immediate snapshots racing the operand
roll-out (CSV Succeeded ≠ templates rolled out), sidecar digests
poisoning expectation pools, and an incomplete teardown. Each failure
was root-caused with live evidence to the runner, never to the
product; runs through the fixed canon are what the PASS above rests
on. Unit/lint: `go build/vet`, envtest and `make lint` green on the
merged tree via CI.

## Latest full acceptance — v0.25.8 (2026-12-20, image v0.25.8-rc1)

**Verdict: GREEN with one failure root-caused and re-verified green on
re-runs.** Full canon on the ocp4bm trio — `tests/run.sh --use
external ... suite` (39 tests: pod suite + all `tests/t/vm-*.sh`; CNV
on the masters, shared-LUN VGs `test-vg1`/`test-vg2`, spare LUN
`/dev/sdf`), against image
`.../kubusan-catalog/kubusan:v0.25.8-rc1` — whose driver binary is
exactly the merged `#546` tree (only docs commits landed on main after
the build, none touch Go or manifests). First run: **38 PASS / 1 FAIL
/ 0 SKIP**.

* `csi-sanity` hung >15 min in the spec `Controller Service
  CreateVolume should create volume from an existing source volume`.
  Root cause (live evidence in the issue): a late `lvcreate` retry
  RECREATED the volume's thin pool at 18:05:06 after the spec
  cleanup's `lvremove`s at 18:05:05; the deletion flow's finalizer
  tail then removed that pool too, and the Volume CR the provisioner
  recreated at 18:05:06 waits forever for an LV neither path re-issues
  (node watcher: `lvs` exit 5 `Failed to find logical volume`,
  `reconcile waiting for Watch ... waiting for thin LV creation`).
  This is the #463 wedge family's next sub-case — #464's bounded
  requeue does not cover a create/delete interleave — filed as
  **#548**. Re-verified on the same image after clearing the wedge's
  remnants (stuck Volume CR + three orphan thin-pool LVs): ginkgo
  **66 passed / 0 failed (271 s)** standalone, then the full harness
  test **PASS (370 s, 1 succeeded)**.

Same-day live scenario rounds (the two `tests/*-external.sh` runners
merged with `#546`):

* `stale-lockspace-external.sh` (#491): ghost lockspace manufactured
  on the spare LUN (LVM label destroyed under a live sanlock lease);
  probe proved the pre-fix wedge (dead dm carrier holds the LUN
  exclusively); with this release's fixed `clearStaleGhostVG` the
  driver self-healed ~13 s after CR creation and onboarded the
  VG — **PASS**. The live run is also what FOUND the false-success
  clear bug (`lvmlockctl --force` swallowing the VG name, unescaped
  dm name, no post-verification) — fixed in `#546` with regression
  tests.
* `foreign-namespace-external.sh` (#497) against the shipped v0.25.7
  bundle: operator Available in a foreign namespace, aggregated
  `ForeignInstallNamespace` Warning growing 1→4 over 180 s (healthy
  60 s pass cadence), zero early-retries, SCC/DaemonSets converged,
  PSA labels untouched — **PASS**.

Unit/lint: `go build/vet`, `go test ./internal/...` (envtest) and
`make lint` green on the merged tree; the new heal-regression fixtures
mirror the real daemon outputs captured live (issue #541 family).

**Erratum (2026-12-21, issue #559):** the clone/snapshot cases in this
and all earlier rounds ran their isolation check as `! cmp` inside the
test pod — bash exempts negated commands from `errexit`, so that check
could not fail even if clone and source had stayed identical (the
positive `cmp` checks for data takeover were and are strict). The
assertion is fixed via the shared `assert_differ` helper (accepts only
cmp's differ verdict; offline selftest `tests/lib/assert_differ_test.sh`);
the clone and snapshot scenarios were re-run live with the hardened
assertion (see the #559 PR evidence below this record once merged).

## Latest acceptance — v0.25.0 (2026-12-18, targeted: upgrade proof + console UAT)

**Verdict: GREEN (scoped).** v0.25.0's content is operator, bundle,
console-plugin and test scope; the operand data path is a pure version
re-pin since v0.24.1 (`git diff v0.24.1..HEAD` over `cmd/`,
`internal/cli`, `internal/nbd` and the embedded manifests touches only
version labels and image pins), so the full pod/VM canon was
deliberately not re-run — the v0.24.x canon (above) still covers the
data path, and every PR of the release range ran the CI unit/lint jobs.

**OLM upgrade proof (`tests/olm-upgrade.sh`, formal run 25, PASS from
zero state).** On the wiped trio the test created the VG through the
operand node executor, installed v0.24.1 through OLM from a lab catalog
index, wrote data, upgraded to the v0.25.0 bundle (InstallPlan approved
explicitly) and re-verified: data checksum identical across the upgrade
(sha256 2544bbbf…), operand and all three node DaemonSets rolled onto
the new image, no volume disruption. The first live runs fixed five
script walls, each upstreamed as its own green PR (#499 read-EOF on the
empty DS-status window under `set -e`, #500 per-field readiness
normalisation, #501 VG creation through the node-controller-manager pod
rather than the lockd container — no `host_id` there, #502
group-qualified `subscription.operators.coreos.com` because the lab's
ACM hub resolves the bare name, #505 explicit upgrade-plan approval
plus the rc-bundle relatedImages shim). This is the evidence behind the
"Seamless Upgrades" capability claim (issue #482).

**Console UAT (OperatorHub install + setup wizard).**
- *Install (issue #485):* the install page offers OwnNamespace only —
  no forced install-mode choice. The namespace is however NOT
  pre-selected: the recommended-namespace UX of other operators needs
  the CSV annotation `operatorframework.io/suggested-namespace`, which
  the generator never emitted; fixed with #507 (generator + committed
  CSV + csvpolicy pin) and effective from the bundle generated for this
  release onward.
- *TLS in the setup form (issue #488):* full chain verified live — the
  wizard checkbox wrote `KubuSanConfig kubusan` (`nbdTLS: enabled`)
  with the same submit, the operator generated the `kubusan-nbd-tls`
  Secret on its own, the node workload gained the TLS mounts plus
  `KUBUSAN_NBD_TLS=enabled`, the host's qemu-storage-daemon runs with
  `tls-creds-x509,endpoint=server`, and the first PVC provisioned and
  mounted over the encrypted export. RWX requests are refused for
  Filesystem volumes by design (clean InvalidArgument).
- *Wizard findings filed from the session:* the released-marker of the
  console integration survives an uninstall, so a reinstall cannot
  reach the wizard until a CR is hand-bootstrapped (#508); the generic
  CRD form shows tuning parameters the wizard hides (#509); recreating
  a setup whose generated StorageClasses still exist warns
  "StorageClass creation failed" instead of adopting them (#510).

**Known caveats, stated honestly.** The rc1 bundle in the lab catalog
lacked `relatedImages` (issue #506) — reproduced live as the expected
operand ImagePullBackOff and shimmed with `RELATED_IMAGE_KUBUSAN` on
the CSV; the proper bundle this release carries them. Flipping the TLS
gate on a RUNNING cluster (drain handshake) was not exercised — that
cutover proof remains tracked on #374.

## Latest full acceptance — v0.24.0 (2026-12-16, image v0.24.0-rc4, reruns on rc5)

**Verdict: GREEN with two failures re-verified green on targeted
re-runs after their fixes.** Full canon on the ocp4bm trio —
`tests/run.sh --use external ... suite` (pod suite + all
`tests/t/vm-*.sh`; CNV on the masters, shared-LUN VG `test-vg1`),
against image `ghcr.io/kubusan-csi/kubusan:v0.24.0-rc4`, NBD TLS gate
**disabled** (the shipped default; the gate-enabled path carries its
own acceptance above for v0.23.1, and both gate flips were re-walked
end-to-end through the Console cluster-configuration widget for #442).
First suite run: **37 PASS / 2 FAIL / 0 SKIP (39)**; both failures
root-caused and re-verified:

* `csi-sanity` hung 26 minutes in the spec `Controller Service
  CreateVolume should create volume from an existing source volume`:
  a same-name delete/recreate burst swallowed the ThinPoolLv wake
  events while the volume controller's WatchPending park waited on
  the watch alone (`err = nil // wait until Watch triggers`), wedging
  the blocking CreateVolume RPC and leaving the recreated Volume CR
  without status — product bug #463, fixed by giving the park the
  snapshot controller's bounded requeue (#73/#93 lesson, #464).
  Re-run on `v0.24.0-rc5`: **PASS — 66 specs passed, 0 failed**
  (2026-12-16).
* `vm-migration-trio-integrity` failed its per-wave
  `LockspaceStartFailed` gate on four cluster-bootstrap events from
  the suite's own operand rollout (14:41Z, lvmlockd restarted on all
  three nodes — expected, self-healing churn; all waves, the
  attachment-path invariants and the in-guest ledger scrubbers ran
  clean around them): the scan had no time window (#466), fixed by
  anchoring the check at a test-start floor (#467).  Re-run on
  `v0.24.0-rc5`: **PASS (836 s)** — W0 spread → W1 rotation → W2
  all-on-one → W3 spread, ledger scrubbed clean after every wave and
  after the restart, host-side `e2fsck` CLEAN on all three detached
  LVs, `vgck` clean, writer `ERR=0`.

Environment note: the lab's ssh-tunnelled API access produced its
recurring `TLS handshake timeout` clusters during both the suite and
the first rc5 re-run window; every affected failure was root-caused
as above, and the successful re-runs coincided with measured-healthy
transport.  One rc5 re-run attempt of `vm-migration-trio-integrity`
was a genuine no-show: its install preflight landed inside a tunnel
outage (CRD apply TLS timeout) and failed before any test content;
the standalone re-run quoted above is the verdict.

Console/Overview surfaces shipped in this cycle (#442 widget, #461
popovers, plus the post-acceptance polish #465: clickable usage value
with the per-VG popover, the metrics dashboards reached by clicking
the utilization graph, per-condition icons in the health popup) were
verified live in the Console (4.22.20) on `v0.24.0-rc5` 2026-12-16.

## Latest full acceptance — v0.23.1 (2026-12-15/16, image v0.23.1-rc1)

**Verdict: GREEN with one documented exception (issue #449).** Full
canon on the ocp4bm trio with the NBD TLS gate **enabled**
(`KUBUSAN_NBD_TLS=enabled` on the operator deployment, per docs/13 —
the shipped default stays disabled), against image
`ghcr.io/kubusan-csi/kubusan:v0.23.1-rc1`.  First suite run:
**33 PASS / 6 FAIL / 0 SKIP (39)**.  All six failures — `migrate`,
`mount-rwx`, `nbd-pod-restart`, `nbdexport`, `resize-rwx`,
`rwx-handoff` — share one root cause, found in the operator log:
the operand reconciler was denied (`cannot update resource "secrets"`)
every pass, because #441's self-heal of a legacy-subject client leaf
UPDATEs `kubusan-nbd-tls` while the operand RBAC still granted only
`create` + pinned `get` (#446).  The stale leaf kept qemu's
authz-list denying every NBD connection — the #428 failure mode.
Mid-run the Secret was re-signed exactly the way `rehomeLegacyClient`
does (client key under the existing CA, pure `CN=kubusan-node`):
the denial stopped immediately and **every NBD test scheduled after
the heal passed** (`vm-live-migration`, `vm-migration-zero-eio`,
`vm-migration-trio-integrity`, ...).  The RBAC fix is #447.  The six
initial failures were then re-verified: `migrate`, `mount-rwx`,
`nbd-pod-restart` and `resize-rwx` PASS on direct re-run;
`rwx-handoff` PASSes on re-run through the suite mode (129 s) — its
first re-run tripped only the stricter per-test leak gate that
`run.sh` applies in single-test direct mode, which is outside the
suite's contract (`rwx-handoff` deliberately leaves its claim for
the suite-level cleanup).  `nbdexport` cannot pass with the gate on:
the test-image helper is still plaintext-only (its own
`# TODO Update to nbds: when TLS support added`) while the server
correctly refuses plaintext (`Option 0x7 not permitted before
TLS`) — that refusal is the gate working as specified, the harness
gap is tracked as #449 and adapted separately.  Effective tally:
**38/39 with the single documented exception.**  Along the way two
test-crash artefacts were recorded as product findings: deleting an
`NbdExport` whose client workload died before its disconnect wedges
`reconcileDeleting` forever (#448).

## Latest full acceptance — v0.23.0 (2026-12-15, image v0.22.2-rc9)

**Verdict: GREEN.** Full canon on the ocp4bm trio — `tests/run.sh
--use external ... suite` (pod suite + all `tests/t/vm-*.sh`; CNV on
the masters, shared-LUN VG `test-vg1`), against image
`ghcr.io/kubusan-csi/kubusan:v0.22.2-rc9` cut from the same lineage
as main after #425 + #427. **37 PASS / 0 FAIL / 2 SKIP (39)** —
zero driver failures. The two SKIPs are the documented
external-deployer feature gaps (`spare-block-device`: nbdexport;
`second-vg`: two-sc). Two tests initially failed inside the run and
passed their immediate single re-runs — both proven transport flakes,
not product: `vm-failure-consumer-flap` (kubectl `TLS handshake
timeout` against the API during pod-create validation; PASS 504 s on
re-run) and `vm-migration-zero-eio` (the guest-console evidence
channel dropped one writer line — the next same-channel dump showed
`w1..w26` gap-free; PASS 265 s with `OK=26, ERR=0, EIO=0,
single activation handover`). The lab's API access (ssh-tunnelled)
was measurably sick in the same window, corroborating the flake
class. `csi-sanity` PASSed (295 s), confirming #421 + #426 live.

TLS posture: the Phase-B live cutover with `KUBUSAN_NBD_TLS=enabled`
is **blocked on #428** (nbd-client/qemu handshake never establishes);
the gate ships disabled and the suite above ran the shipped default.
Mechanics proven in that session (drain-handshake rollout with zero
writer errors, Secret rotation, node-workload convergence):
docs/13 "Live cutover verification".

Run log: `~/tmp/kubusan/vmrun-v0.22.2-rc9/suite.log` ·
JUnit: `~/tmp/kubusan/vmrun-v0.22.2-rc9/artifacts/junit.xml` ·
re-run logs: `~/tmp/kubusan/vmrun-v0.22.2-rc9/retest-*.log`

| test | verdict |
|---|---|
| autoextend | PASS (144 s) |
| clone | PASS (108 s) |
| consecutive-nodes / consecutive-nodes-rwx | PASS (44 s / 43 s) |
| csi-sanity | PASS (295 s) |
| fs-consecutive-nodes | PASS (41 s) |
| fs-fsgroup | PASS (45 s) |
| fs-mount-rwo | PASS (84 s) |
| fs-resize-offline | PASS (67 s) |
| fs-resize-rwo | PASS (101 s) |
| migrate | PASS (146 s) |
| mount-rwo | PASS (82 s) |
| mount-rwx | PASS (107 s) |
| nbd-pod-restart | PASS (77 s) |
| nbdexport | SKIP (spare-block-device) |
| resize-offline / resize-rwo / resize-rwx | PASS (40 s / 61 s / 35 s) |
| rwx-handoff | PASS (128 s) |
| snapshot / snapshot-cross-node / snapshot-fs | PASS (131 s / 92 s / 50 s) |
| storage-quota | PASS (24 s) |
| storage-reuse | PASS (54 s) |
| thinpoollv | PASS (33 s) |
| two-sc | SKIP (second-vg) |
| vm-block | PASS (210 s) |
| vm-boot-reattach | PASS (207 s) |
| vm-clone | PASS (222 s) |
| vm-clone-meta-extend | PASS (233 s) |
| vm-failure-consumer-flap | PASS (56 s FAIL in-run → re-run PASS 504 s, API flake) |
| vm-failure-controller | PASS (276 s) |
| vm-failure-node-agent | PASS (226 s) |
| vm-hotplug | PASS (193 s) |
| vm-live-migration | PASS (138 s) |
| vm-migration-trio-integrity | PASS (771 s) |
| vm-migration-zero-eio | PASS (188 s FAIL in-run → re-run PASS 265 s, console-channel flake) |
| vm-snapshot-restore / vm-snapshot-restore-block | PASS (226 s / 276 s) |

### SKIP closure for the rc9 run (2026-12-15, same image, dedicated runs)

The two rc9 canonical-run SKIPs were feature gaps of the lab, both
since closed on the same image (`v0.22.2-rc9`) with the harness gaps
fixed:

* `test-vg2` bootstrapped on the lab's second 200 G LUN (`sde`,
  `vgcreate --shared` per docs/1 through the driver's lockd), giving
  feature `second-vg`: **two-sc PASS (31 s)**.
* `KSAN_SPARE_DEVICE` now parameterizes the spare (`tests/t/nbdexport.sh`,
  PR #438), so the lab's 10 G spare `sdf` replaces the kind-era
  `/dev/vdc`. The first run then exposed a harness-only bug: the
  client pod ran on the pod network, which the driver's own
  `kubusan-nbd-restrict` NetworkPolicy (port 10809, host-network group
  only — matching the real consumer, the host kernel's `nbd-client`)
  drops; stacks without NetworkPolicy enforcement (kind) never showed
  it. Fixed by running the test pod `hostNetwork: true` (PR #439):
  **nbdexport PASS (16 s)**.

Effectively the rc9 lineage stands at **39/39**. Run logs:
`~/tmp/kubusan/skipclosure.log`, `~/tmp/kubusan/nbdexport2.log`.

## Latest acceptance — v0.25.x patch line (2026-12-18 through 2026-12-19, console UAT on the lab index)

**Verdict: GREEN (scoped: console/operator surface; the data path is
byte-identical to v0.25.0, whose upgrade proof above keeps standing).**
Three maintainer click-through rounds on the ocp4bm trio against the
private lab catalog index (bundles on quay.io, operands on ghcr - the
same pull chain OperatorHub uses). The patch line changed wizard
assets/logic, the console enabler and the uninstall guard only.

Live-confirmed during the rounds (OLM install via OperatorHub with the
kubusan-catalog source):
* install page pre-selects the recommended namespace (the #507 fix);
* setup wizard: TLS lines, device classes, StorageClass adoption both
  branches - an equivalent existing generated SC adopts silently
  (#510), a diverging one is refused by the new preflight BEFORE
  anything is created (#520);
* deleting the LAST KubuSANStorage keeps the wizard (the reversed
  #517 semantics) - verified without any CLI after-help;
* the Advanced (tuning) section pre-fills every default and only
  deviations reach the CR (#509).

Findings filed from the rounds and fixed on the patch line: #518
(label emphasis, tuning at the end; spacing follow-up #521/#525),
#520 (preflight), #527 (Create is gated when a fresh volume group
would start without a single device), #528 (the confirmation link
opens the managing CSV's Instances view - the CR-list route proved
absent on OCP 4.22), #531 (console activation now waits for a Ready
plugin backend instead of listing a still-pulling pod; fix #532).

**v0.25.5 fresh-install round (2026-12-19, the #532 activation gate).**
Wiped trio, installed v0.25.5 from the lab index at 12:09:54 while
measuring the two timestamps the fix orders: the plugin Deployment
went Ready at 12:13:18 (3.5-minute cold pull of the 374 MB image),
the Console operator's spec.plugins gained `kubusan` only at 12:14:02
- 44 s later, on the enabler's next pass - where v0.25.4 had appended
immediately and logged one console connection-refused every 15 s for
the whole window. The console logged ZERO refused entries since the
install (the v0.25.4 rounds logged 25+ per round); the CSV reached
Succeeded with the wizard serving 200 from inside the pod and from
the console pod.

## Latest full acceptance — v0.22.1 (2026-12-14, image v0.22.1-rc1)

**Verdict: GREEN.** Full canon on the ocp4bm trio — `tests/run.sh
--use external ... suite` (pod suite + all `tests/t/vm-*.sh`, incl.
`vm-migration-trio-integrity` and `vm-migration-zero-eio`; CNV on the
masters, shared-LUN VG `test-vg1`, `KUBUSAN_FEATURE_FS_SNAPSHOTS=1`),
against image `ghcr.io/kubusan-csi/kubusan:v0.22.1-rc1` cut from the
release-pinned tree. **33 PASS / 0 FAIL / 6 SKIP (39)** — zero driver
failures, no re-runs needed. The six SKIPs are the documented
external-deployer coverage gaps (5× feature `test-image`: csi-sanity,
migrate, mount-rwx, nbdexport, rwx-handoff; 1× feature `second-vg`:
two-sc). No `LvmKillSuspectedWedge` events and no `suspected-P_global`
log entries across the whole run. The tested tree carries everything
merged after v0.22.0: the publish identity/mode verification (#299,
PR #380), the population quiescence and expansion-completion fixes
(#306/#305, PR #384 — deletion, resize and snapshot paths exercised by
this suite), and the advisory baseline (#331, PR #381).

Run log: `~/tmp/kubusan/vmrun-v0.22.1-rc1/suite.log` ·
JUnit: `~/tmp/kubusan/vmrun-v0.22.1-rc1/artifacts/junit.xml` ·
Diagnostics: `~/tmp/kubusan/vmrun-v0.22.1-rc1/artifacts/kubusan-suite-diagnostics.tar.gz`

| test | verdict |
|---|---|
| autoextend | PASS (142 s) |
| clone | PASS (63 s) |
| consecutive-nodes / consecutive-nodes-rwx | PASS (49 s / 40 s) |
| csi-sanity | SKIP (test-image) |
| fs-consecutive-nodes | PASS (43 s) |
| fs-fsgroup | PASS (30 s) |
| fs-mount-rwo | PASS (82 s) |
| fs-resize-offline | PASS (30 s) |
| fs-resize-rwo | PASS (102 s) |
| migrate | SKIP (test-image) |
| mount-rwo | PASS (81 s) |
| mount-rwx | SKIP (test-image) |
| nbd-pod-restart | PASS (74 s) |
| nbdexport | SKIP (test-image) |
| resize-offline / resize-rwo / resize-rwx | PASS (37 s / 25 s / 52 s) |
| rwx-handoff | SKIP (test-image) |
| snapshot / snapshot-cross-node / snapshot-fs | PASS (78 s / 61 s / 46 s) |
| storage-quota | PASS (16 s) |
| storage-reuse | PASS (45 s) |
| thinpoollv | PASS (25 s) |
| two-sc | SKIP (second-vg) |
| vm-block | PASS (185 s) |
| vm-boot-reattach | PASS (187 s) |
| vm-clone | PASS (221 s) |
| vm-clone-meta-extend | PASS (230 s) |
| vm-failure-consumer-flap | PASS (343 s) |
| vm-failure-controller | PASS (234 s) |
| vm-failure-node-agent | PASS (231 s) |
| vm-hotplug | PASS (142 s) |
| vm-live-migration | PASS (144 s) |
| vm-migration-trio-integrity | PASS (645 s) |
| vm-migration-zero-eio | PASS (225 s) |
| vm-snapshot-restore / vm-snapshot-restore-block | PASS (223 s / 232 s) |

## Latest full acceptance — v0.25.10 on OpenShift 5.0 (2026-12-23)

First full-suite acceptance on **OpenShift 5.0.5** (K8s 1.36.7, RHCOS 10.2,
kernel 6.12 el10), 3 bare-metal masters with OpenShift Virtualization (CDI
4.18), thin mode on a shared 200 GiB LUN (VG `test-vg2`), driver deployed by
the suite itself; image v0.25.10.  Result: **31 PASS / 2 FAIL / 6 SKIP** of 39.

- All container-workload tests pass (RWO/RWX mount+block lifecycles, node
  handoffs, fs variants, fsgroup, resize online/offline/rwx, snapshots incl.
  cross-node and fs, clone, quota, reuse, two-SC, autoextend).
- VM canon passes the hard paths: boot-reattach, clone (+meta-extend),
  live-migration, migration-trio-integrity, snapshot-restore (fs and block),
  node-agent and controller failure tests.
- `nbd-pod-restart` passes without any `KubuSanConfig` (default NBD path).
- SKIPs are feature-gated by design: csi-sanity (test-image gate), migrate,
  mount-rwx, nbdexport, rwx-handoff, thinpoollv.

FAILs, both tracked:

| Test | Disposition |
| --- | --- |
| vm-migration-zero-eio | silent log-line loss adjacent to a reality-sync AUTO-REPAIR table reload — product issue [#596](https://github.com/kubusan-csi/kubusan/issues/596) |
| vm-hotplug | KubeVirt v1.9 (OpenShift Virtualization 5.x) rejects ephemeral hotplug for VM-owned VMIs; the test gained a declarative-hotplug fallback (PR #598) and passes on OCP 5 (272 s) |

Install-path note for OCP 5: OLM ships without the OCP 4 OperatorGroup
shortcuts; a dedicated namespace + OperatorGroup is required, and the
operator is not yet in the OCP 5 catalog feeds (submission pending).  See
docs/5 for the OLMv0 recipe.

## Latest full acceptance — v0.21.0 (2026-12-12, image v0.21.0-rc3)

**Verdict: GREEN.** Full canon on the ocp4bm trio — `tests/run.sh ...
suite` (pod suite + all `tests/t/vm-*.sh`, incl.
`vm-migration-trio-integrity` and `vm-migration-zero-eio`; CNV on the
masters, shared-LUN VG, `KUBUSAN_FEATURE_FS_SNAPSHOTS=1`), against
image `ghcr.io/kubusan-csi/kubusan:v0.21.0-rc3` cut from the
release-pinned main tree. **31 PASS / 2 FAIL / 6 SKIP (39)** in the
canon; the only two FAILs were harness artifacts of a maintainer-side
SSH-tunnel outage mid-run and both PASS when re-run individually after
the tunnel recovered (`vmrun-v0.21.0-rc3/re-run/`) — effectively
**33 PASS / 0 FAIL / 6 SKIP, zero driver failures**. The SKIPs are the
documented coverage gap of the external deployer (5× feature
`test-image`: csi-sanity, migrate, mount-rwx, nbdexport, rwx-handoff;
1× feature `second-vg`: two-sc). No `LvmKillSuspectedWedge` events and
no `suspected-P_global` log entries occurred across the whole run —
the #354 post-migration teardown hardening held on exactly the
scenarios (live migration, trio migration integrity) that failed the
rc1 and rc2 rounds.

Run log: `~/tmp/kubusan/vmrun-v0.21.0-rc3/suite.log` ·
JUnit: `~/tmp/kubusan/vmrun-v0.21.0-rc3/junit.xml` (+ `re-run/`) ·
Diagnostics: `~/tmp/kubusan/vmrun-v0.21.0-rc3/kubusan-suite-diagnostics.tar.gz`

| test | verdict |
|---|---|
| autoextend | PASS (146 s) |
| clone | PASS (79 s) |
| consecutive-nodes / consecutive-nodes-rwx | PASS (50 s / 46 s) |
| csi-sanity | SKIP (test-image) |
| fs-consecutive-nodes | PASS (43 s) |
| fs-fsgroup | PASS (38 s) |
| fs-mount-rwo | FAIL (tunnel outage mid-test) → re-run PASS (72 s) |
| fs-resize-offline | FAIL (tunnel outage mid-test) → re-run PASS (32 s) |
| fs-resize-rwo | PASS (111 s) |
| migrate | SKIP (test-image) |
| mount-rwo | PASS (78 s) |
| mount-rwx | SKIP (test-image) |
| nbd-pod-restart | PASS (73 s) |
| nbdexport | SKIP (test-image) |
| resize-offline / resize-rwo / resize-rwx | PASS (35 s / 27 s / 35 s) |
| rwx-handoff | SKIP (test-image) |
| snapshot / snapshot-fs / snapshot-cross-node | PASS (75 s / 45 s / 63 s) |
| storage-quota / storage-reuse | PASS (17 s / 57 s) |
| thinpoollv | PASS (26 s) |
| two-sc | SKIP (second-vg) |
| vm-block | PASS (211 s) |
| vm-boot-reattach | PASS (203 s) |
| vm-clone | PASS (223 s) |
| vm-clone-meta-extend | PASS (234 s) |
| vm-failure-consumer-flap | PASS (340 s) |
| vm-failure-controller | PASS (249 s) |
| vm-failure-node-agent | PASS (233 s) |
| vm-hotplug | PASS (159 s) |
| vm-live-migration | PASS (178 s) |
| vm-migration-trio-integrity | PASS (656 s) |
| vm-migration-zero-eio | PASS (186 s) |
| vm-snapshot-restore / vm-snapshot-restore-block | PASS (231 s / 225 s) |

## Latest full acceptance — all 12 VM tests on the ocp4bm trio (2026-12-05/06, image v0.17.0-rc1)

Three-node OpenShift 4.22 (CNV on the masters), shared-LUN VG, the
release-candidate image from ghcr.  **Released v0.17.1 (2026-12-07)
differs from this acceptance image only in the version stamp and the
`kubusan-`-prefixed RBAC names — the rename's survival under the lab's
live garbage-collecting operator was separately verified (see "Known
non-product issues") — so these verdicts are the acceptance record for
v0.17.1.**  The first run scored 7/12 and every
failure was root-caused outside the driver:

* five tests hit a deletion window of the lab's ACM `hive-operator`
  garbage-collecting the bare `clusterrole/manager-role` (audit-proven;
  see "Known non-product issues" — fixed product-side by the
  `kubusan-` RBAC prefix, #183/#184);
* `vm-migration-trio-integrity` scanned stale `LockspaceStartFailed`
  events left over from the VG re-provisioning into its failure check
  (cleared, green on the rerun);
* `vm-migration-zero-eio` failed on a harness stdout leak in
  `ksan-vm-migrate-to` (informational output captured into the expected
  node name; fixed in #185).

Rerun after restoring RBAC: 7/8.  `vm-migration-zero-eio` standalone
with the harness fix: PASS.  All 12 green:

| Test | Verdict | Detail |
|---|---|---|
| vm-boot-reattach | PASS | 227 s |
| vm-block | PASS | 241 s |
| vm-clone | PASS | 301 s |
| vm-hotplug | PASS | 172 s |
| vm-live-migration | PASS | 176 s (rerun 148 s) |
| vm-migration-zero-eio | PASS | standalone 190 s — VMIM Succeeded in 10 s, 27/27 gap-free in-guest O_DIRECT writes (ERR=0, IOERR=0), single activation hand-over, no leftover export/dm device; rerun with the fix while the hive GC was active again |
| vm-migration-trio-integrity | PASS | 659 s — waves W0 spread → W1 rotation → W2 converge → W3 spread; ledger scrubbed clean after every wave (tips a/b/c = 285/243/288), host-side e2fsck CLEAN on all three detached LVs, vgck clean, writer ERR=0 throughout |
| vm-failure-consumer-flap | PASS | 355 s |
| vm-failure-controller | PASS | 243 s |
| vm-failure-node-agent | PASS | 248 s |
| vm-snapshot-restore (FS) | PASS | 226 s |
| vm-snapshot-restore-block | PASS | 219 s |

This run drove three durable fixes: the RBAC rename (#183, audit
evidence #184 — proven afterwards: with hive re-enabled it deleted the
bare `manager-role` again while `kubusan-manager-role` survived
untouched and the driver stayed 403-free), the harness stdout fix
(#185), and it supplied the trio test's first acceptance verdict.
Evidence (suite logs, junit reports, diagnostics tarballs) is archived
with the maintainer test records; the suite reruns on any cluster with
`tests/run.sh ... suite` (needs CNV and, for the trio test, ≥ 3
nodes).

## Validation history (ad-hoc, pre-canon and feature rounds)

* 2026-11-26 — #85 live validation (lab A): FS snapshot cycle,
  restore-no-mkfs, grow-on-restore, FS->FS clone, negative block
  crossing, **upgrade compat for pre-existing block snapshots**,
  KubeVirt DataVolume-from-snapshot + clone boot (the original
  blocker).  All PASS.
* 2026-11-26 — #87 triage: control live-migration on `nfs-csi`
  (without KubuSAN) failed identically -> the lab's migration VLAN not
  trunked; after switching CNV to the pod network, live migration
  passes (now covered by `vm-live-migration`).
* 2026-11-26 — first combined pods+VMs single invocation: 33 tests,
  all VM verdicts correct (see sabotage-window notes above).
* 2026-11-2x — v0.14.x era: full pod suite green on lab A (suite
  runs 1-10), lab B smoke continuously green per successive
  test builds, T1 mini-lab S1/S2/S4 green, T2/lab B matrix 6/6.

## Known non-product issues (for honest reading of results)

* **Lab network**: the lab's migration VLAN not trunked between
  lab A nodes; CNV migration runs on the pod network as workaround (issue
  #87, closed LAB-INFRA).
* **External RBAC cleanup helper in the lab**: `manager-role` was
  deleted periodically by an outside actor — identified through the
  ocp4bm audit log as an ACM hive-operator garbage-collecting that bare
  operator-sdk default name; suite runs hitting a deletion window saw
  403-backoff timeouts.  Fixed product-side since v0.17.1: the operand's
  cluster-scoped RBAC carries the `kubusan-` prefix
  (docs/5-operator.md, "Upgrading").
## Quiesced snapshots — file-system consistency (PR #98, validating 2026-11-27/28)

Quiesced snapshots (VolumeSnapshotClass parameter `kubusan.io/quiesce:
"true"`): node-side FIFREEZE window with a 30 s auto-thaw watchdog.
Live validation found and fixed a critical ioctl-encoding bug
(`_IOWR('f',…)` instead of `('X',…)` - freeze silently ENOTTY'd); with
the fix:

* lab B: freeze window real (probe writes stall, then succeed), event
  triple KubusanFreezeRequested/KubusanFrozen/KubusanThawed, auto-thaw
  after controller kill at deadline+2 s, block-mode rejected, fast path
  for never-mounted volumes, unmount-mid-freeze cannot deadlock, smoke
  green.
* lab A KubeVirt: quiesced VolumeSnapshot of a running VM under dd
  load -> freeze window ~1-2 s, restored VM boots with clean journal
  replay; baseline (unquiesced) unaffected.
* Guarantee level is filesystem-level quiescing on the single mounting
  node (FS-mode multi-node does not exist); guest-agent freeze remains
  the deeper option (docs/1).

## #596 A/B — AUTO-REPAIR flush-before-table (v0.25.10 vs v0.25.11, OCP 5.0.5, 2026-12-25)

A/B verification of issue #596 (silent write loss adjacent to a reality-sync
AUTO-REPAIR in-place table reload; fixed by #599 / commit `56ddeba1`, first
release v0.25.11) with `tests/t/vm-migration-zero-eio.sh` on the OCP 5.0.5
trio (K8s 1.36.7, RHCOS 10.2, CNV, thin mode, VG `test-vg1`, driver deployed
by the suite; images `ghcr.io/kubusan-csi/kubusan:v0.25.10` / `:v0.25.11`;
artifacts `~/tmp/kubusan/vmrun-ab596/{alt,alt2,neu,neu2}`, logs
`~/tmp/kubusan/ab596-{alt,alt2,neu,neu2}.log`).

| Run | Image | Verdict | Writer (in-guest log) | AUTO-REPAIR in-place reload fired? |
| --- | --- | --- | --- | --- |
| alt | v0.25.10 | PASS 200.9 s | C=27 OK=27 ERR=0 IOERR=0, w1..w27 gap-free | no (0 events) |
| alt2 | v0.25.10 | PASS 231.6 s (stats at [231.6]) | C=25 OK=25 ERR=0 IOERR=0, w1..w25 gap-free | **yes** — acm1 (consumer), 12:59:44Z, openCount=2 |
| neu | v0.25.11 | PASS 223.9 s | C=34 OK=34 ERR=0 IOERR=0, w1..w34 gap-free | not in first run |
| neu2 | v0.25.11 | PASS 203.8 s | C=29 OK=29 ERR=0 IOERR=0, w1..w29 gap-free | **yes** — acm1 (consumer), 12:49:49Z, openCount=2 |

Behavioural difference observed live, same branch, same node role, same test
phase (right after `stop_writer`, device still open):

* **v0.25.10 (alt2, node-controller-manager on acm1, volume pvc-b7dec80d)** —
  `reality-sync: AUTO-REPAIR leaving the wedged device in place, it is open on
  this node; reloading its tables in place instead` (12:59:44Z) is followed
  directly by the bare swap, **no flushing suspend**:
  `dmsetup load kubusan-lower-<VOL>` → `dmsetup resume --noflush --nolockfs` →
  `dmsetup load kubusan-upper-<VOL>` → `dmsetup resume --noflush --nolockfs`
  (all 12:59:45Z).  This is the sequence issue #596 caught red-handed: the
  original OCP 5 run (2026-12-23, full suite, volume pvc-36a609b5 = that run's
  VM root disk) shows the identical bare `load`+`resume --noflush` pair after
  the same AUTO-REPAIR message at 13:52:22Z (openCount=1) — and its writer
  verdict was the silent loss `C=26 OK=26 ERR=0 IOERR=0, 26 lines but last is
  'w27'`.
* **v0.25.11 (neu2, node-controller-manager on acm1, volume pvc-1c5b8878)** —
  the same AUTO-REPAIR message (12:49:49Z) routes through
  `dm.RepairReloadTables` (issue #599 flush-before-table rule), raw order:
  `dmsetup suspend kubusan-lower-<VOL> --nolockfs` → `load lower` →
  `resume --noflush lower` → `dmsetup suspend kubusan-upper-<VOL> --nolockfs` →
  `load upper` → `resume --noflush upper` (all 12:49:50Z).  Both suspends flush
  (no `--noflush` on any suspend; `--noflush` only on the resumes that follow a
  just-flushed suspend), lower fully before the upper's suspend.

Non-reproducibility note (honest reading): the #596 FAIL did **not** reproduce
on v0.25.10 today — 2/2 clean single-test runs passed.  The 2026-12-23
incident required wedge state accumulated by the full suite (loop-device
teardown relics of issue #354 wedging dm devices ahead of the repair); a clean
single test hits the repair branch only occasionally (once per image today),
and losing acknowledged buffered writes additionally requires the swap to land
inside the writeback window — timing, as the issue itself described
("several runs may be required").  Both runs' old-style bare reloads happened
to land outside the loss window.  No spec drift: `git diff v0.25.10..HEAD` on
`tests/t/vm-migration-zero-eio.sh` and `tests/kubevirt/lib.sh` is empty; all
harness fixes predate v0.25.10.

Verdict: **A/B bestanden** in the machine-observable sense — the AUTO-REPAIR
in-place reload runs with the old (bare `resume --noflush`, no flush) and the
new (flushing suspend per layer) sequence respectively, live on the same
cluster with the same test in the same phase; guest writer logs stayed clean
in all four runs.  The silent-loss window itself is closed by construction in
v0.25.11 (`RepairReloadTables`, pinned by `repair_reload_test.go` and
`reality_sync_flush_test.go`), and no EIO/writer gap appeared on v0.25.11.

## Node maintenance MVP live verification — #483 (main build `main483`, OCP 5.0.5, 2026-12-27)

Live verification of `tests/t/node-maintenance.sh` (PR #632) against the
`KubuSanNodeMaintenance` controller from PR #628 on the OCP 5.0.5 trio
(iac-acm1..3, K8s 1.36.7, thin mode, VG `test-vg1`, driver deployed by the
suite; artifacts `~/tmp/kubusan/vmrun-maintlive3/`).  Image:
`default-route-openshift-image-registry.apps.ocp4bm.ocponbm.infra-as-code.org/kubusan-catalog/kubusan:main483`,
built from `main` at `43953cd2`, config digest
`70821350f520144ef7420cd60eb34527ca4deb44bc073f1d98a7da7cdadcac07` (verified
against the local build before the skopeo push).  Node-side registry trust was
established *without* touching crio: the ingress-operator CA was dropped into
`/etc/containers/certs.d/<default-route>/ca.crt` on all three nodes
(pull-time read, no restart; removed again after the run).

| Case | Expectation | Verdict | Evidence (run.log) |
| --- | --- | --- | --- |
| 1 | Evacuate with `Refuse` while a thin pool is in use parks the CR in `Blocked` | PASS | `Blocked` condition True, reason `VolumesInUse`, Warning event `MaintenanceBlockedVolumesInUse`; deleting the Blocked CR aborts cleanly (PVC stays Bound, pod keeps Running) |
| 2 | Clearing the blocker resumes the maintenance and converges to `Done` | PASS | phase `Done`, `Complete` condition True, `Blocked` back to False, target state `Done`, event `MaintenanceResumed`; detach + node-side election moved the pool off the node |
| 3 | Evacuate of a nonexistent node fails validation terminally | PASS | phase `Failed`, `Failed` condition True, reason `NodeNotFound`, Warning event `MaintenanceValidationFailed` |

Suite summary: `TOTAL 1 passed, 0 failed, 0 skipped` (92.5 s), leak check
`no run-owned storage objects leaked`, full undeploy afterwards, 3/3 nodes
Ready at the end.

Round history (for honest reading): RUNDE1 failed with image v0.25.12 which
predates the kmaint controller - a test-side mistake, not a product bug;
RUNDE2 was blocked by a self-inflicted cluster incident (a malformed
`registries.conf.d` drop-in with `prefix` but no `location` bricked crio on
reboot); RUNDE3 retest with the corrected certs.d trust pattern passed as
tabled above.

## Alert fire demo — live firing of the shipped alert rules, #484 (build `fire484`, OCP 5.0.5, 2026-12-28)

Live proof, alert by alert, that the 15 alert rules shipped in
`deploy/kubernetes/metrics/recording-rules.yaml` actually fire on a real
cluster when their trigger condition is provoked - and that they fall back
to inactive once the provocation is removed.  Test: `tests/t/alert-fire.sh`
(new).  Cluster: OCP 5.0.5 trio iac-acm1..3, thin mode, VG `test-vg1`,
driver image `…/kubusan-catalog/kubusan:fire484`; artifacts
`~/tmp/kubusan/vmrun-fire484/` (evidence log + xtrace + diagnostics).
Alerts are evaluated by the **platform** Prometheus (`openshift-monitoring/
prometheus-k8s`) - the user-workload stack does not select KubuSAN's
`cluster-monitoring=true` namespace; queries via port-forward with replica
rotation.  Each scenario's verdict is a poll directly against
`ALERTS{alertname=…}`, cross-checked by a 15 s transition monitor
(`EVIDENCE|<alert>|<state>|<ts>`).  Scenario failures are recorded
(`…-setup-aborted rc=N`) and the run continues - NOFIRE is a finding, never
an abort; only broken harness plumbing can fail the test.

Main run (`vmrun-fire484`, PASS, 19 528 s, leak check clean, 3/3 nodes
Ready).  Table as emitted by the test (UTC, main run; follow-up rounds
spliced below):

| Alert | First firing | Fall-back | Verdict |
| --- | --- | --- | --- |
| KubuSanThinPoolDataHighWater | 15:03:25 | 16:30:21 | FIRED |
| KubuSanThinPoolDataCritical | 17:27:52 (b) | — | FIRED (follow-up) |
| KubuSanThinPoolMetadataHighWater | — | — | scenario ran, no fire (meta peaked 93.84 %) |
| KubuSanThinPoolMetadataCritical | — | — | scenario ran, no fire |
| KubuSanVGSpaceLow | 15:44:26 | cleanup | FIRED |
| KubuSanVGStatusDrift | 20:03:44 (d) | — | FIRED (follow-up) |
| KubuSanNBDExportDegraded | 18:32:16 (c) | — | FIRED (follow-up) |
| KubuSanNBDConnectFailures | 11:38:35 | 11:53:36 | FIRED |
| KubuSanNBDClientReconnects | — | — | NOT REACHABLE (finding, below) |
| KubuSanNBDExportStartFailures | 11:32:43 | 11:47:32 | FIRED |
| KubuSanLockspaceStartFailures | 15:44:19 | 15:59:17 | FIRED |
| KubuSanStaleLockspaceRefused | — | — | NOT ATTEMPTED (ghost LUN, below) |
| KubuSanStaleLockspaceClearFailures | — | — | NOT ATTEMPTED (ghost LUN, below) |
| KubuSanLockStackRestarted | 15:22:15 | 15:46:20 | FIRED |
| KubuSanHostIDMismatch | — | — | pending-only (self-heal < for:15m, below) |

**Nine of fifteen alerts observed firing** across the main run and three
follow-up rounds (letter in the First-firing column: b = `vmrun-fire484b`,
c = `vmrun-fire484c`, d = `vmrun-fire484d`), each with the honest dwell of
its `for:` duration (e.g. VGStatusDrift pending→firing in 30:04 against
`for: 30m`; DataCritical pending 17:17:55 → firing 17:27:52 against
`for: 10m`) and with fall-back to inactive proven wherever the provocation
was removed inside the run.  Follow-up rounds were lab-scratch replays of
the remainders with code-derived levers, not part of the repo.

Honest non-fireables:

- **StaleLockspaceRefused / ClearFailures** — need a *ghost* LUN (a LUN
  that passed the stale-lockspace check and then vanished mid-release);
  sanlock's lease makes a controlled ghost on a 3-node real-metal trio a
  lab engineering project of its own.  Not attempted, honestly marked.
- **HostIDMismatch** — fired live *while the test was being written*
  (`~/tmp/kubusan/fire484/hostid-mismatch-livefire.md`, bonus evidence for
  #15: ConfigMap host-id shuffle → pending → cleared by the #637 self-heal
  before `for: 15m` elapsed).  The test records it `pending-only`: the
  rule works; its dwell cannot complete because the product self-heals
  faster than the alert window - arguably the correct product behavior.
- **NBDClientReconnects** — the counter increments *only* inside
  `ConnectClient` when a fresh attach probes a dead-but-still-cached
  connection of the same node-manager process
  (`internal/common/nbd/client.go`).  Five independent provocations (kill
  nbd-client; kill + second-pod attach; node-manager restart + trigger;
  server-side q-s-d kill with a concurrent attach; server kill + status
  wake *inside* the confirmed-EIO window) all failed to produce one
  increment: the product's own recovery either re-establishes the
  transport or clears the cache before any attach probes it - dead
  transports self-heal without ever passing through the counted branch
  (server kill -> EIO confirmed in 2 s -> transport healthy again
  within minutes, counter still absent).  Verdict: not observably
  reachable in lab conditions; the recovery path should count its own
  auto-reconnects (metrics-completeness follow-up of #86 within #484).

Method notes (findings worth keeping):

- **S8 lever history**: the first three NBD levers failed for provable
  reasons - host iptables never see the traffic because the node-manager
  pod is *not* hostNetwork (qemu-storage-daemon URI = pod IP); the
  connect failures must be produced inside the q-s-d pod's netns
  (`nsenter -n -t $(pgrep -f -- '--nbd-server')` + REJECT 10809).  That
  lever fired `ConnectFailures` (684 counter increments in ~90 s) with the
  export staying Available (QMP is a unix socket).  Related: killing the
  nbd-client *process* does not kill the kernel NBD socket; only a
  server-side kill produces the dead transport (`dd` EIO, device stays
  configured while the dm stack references it).
- **Fill-rate collapse**: pushing a 10 GiB thin pool past 95 % on a VG
  squeezed to its 300 MiB floor degrades from ~3 MiB/s to ~2 MiB/min
  (auto-extend thrashing against the floor); the fill was aborted at
  99.7 % (`lvs`) once both HighWater alerts had proven firing.  The
  follow-up adopted the fix: a dedicated ~2 GiB pool crossed >95 % within
  ~4 min and DataCritical fired on schedule.
- **Degraded needs a reconcile behind the kill**: the health check that
  pins `kubusan_nbd_export_degraded` runs only inside a reconcile, and a
  bare daemon-kill is swallowed by the `GenerationChangedPredicate`.
  Toggle `spec.clients` after the restarted-empty daemon is back - the
  post-toggle health check finds the export gone, pins the gauge (1 at
  18:21:51) and the failing requeues keep it pinned through `for: 10m`.
- **VGStatusDrift needs the status to lie, not to be stale-but-true**:
  both sides of the expression carry `max by (vg)`, and freezing the
  status at the *true* value can never open the gap.  The rule watches
  for the status *overstating* free space, so the honest provocation is
  to freeze the controller's writes (ValidatingAdmissionPolicy on the
  status subresource) and then write a lying `status.vg.freeBytes`
  (+45 % of group size) past a non-controller user; the cluster gauges
  read `status.vg` verbatim (`internal/manager/cluster/invmetrics.go`),
  and the alert pending-ed 28 s later and fired after exactly its dwell.
- **Node-side VG gauges only move on pool-hosting nodes**: during the
  same experiment `kubusan_vg_free_bytes` stayed pinned at its birth
  value on a node without an active pool and did not exist on a second
  one for 58 min while the pool-hosting node tracked a 190 GiB squeeze
  precisely - a fleet without pool-hosting per node would blind every
  node-side VG alert.  Candidate follow-up issue for #484.
- Run-8 script defects fixed in `8087872b`: ERE-parens-in-BRE sed (GNU sed
  rejects `\1` in BRE), `losetup -j` prints `FILE: DEV` not `DEV`
  (teardown never detached), and S9 treated one silent `oc debug` round
  as a failed kill (now signal ×3 + sysfs proof).

Cleanup after the full experiment: undeploy, no PV/PVC/Volume-CR/LV
leftovers, `kubusan-host-ids` ConfigMap back at baseline, certs.d CA
removed on all three nodes, host-side loop devices and backing files
detached/removed, holder LVs removed (VG back at ~199 GiB free), 3/3
nodes Ready.
