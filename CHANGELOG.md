# Changelog

All notable changes to this project are documented in this file.
The format is based on [Keep a Changelog](https://keepachangelog.com/).

## v0.13.0 — 2026-11-22

Crash recovery and storage-leak reclamation: node-level reclamation of
orphaned logical volumes, cluster-level GC of abandoned `Volume` CRs,
rebuild of crash-wedged device-mapper targets, startup robustness and a
refreshed OLM bundle.  Validated end-to-end in the single-node qemu/k3s
mini-lab with power-failure scenarios (S1/S2/S4, including reproduction
of the pre-fix wedge) and both reclamation events observed live.

### Added

- Orphaned-LV reclamation (PR #37, node controller): logical volumes
  left behind by a provisioning that crashed before the `Volume` CR
  (or `PersistentVolume`) existed used to survive forever.  A
  throttled sweep deletes volume LVs that carry the
  `kubesan.gitlab.io/managed` LVM tag, whose UUID matches no `Volume`
  CR and no PV, that are older than a boot-anchored grace period, and
  whose absence is re-checked immediately before deletion; it emits
  the Warning event `ReclaimedOrphanLv`.  Untagged LVs are only
  reported, never deleted.
- Abandoned-`Volume`-CR reclamation (PR #42, issue #39, cluster
  controller): when external-provisioner dies between a successful
  `CreateVolume` and writing the `PersistentVolume`, the CR — named
  after the intended PV — becomes unreachable garbage and pins its
  storage forever.  `CreateVolume` now stamps a
  `kubesan.gitlab.io/claimRef: ns/name` annotation; a throttled sweep
  reclaims a CR only when it has a provisioned `pvc-<uuid>` name, the
  annotation parses, its claiming PVC is gone, and no PV references
  the volume or the claim (all re-checked right before `Delete`, a
  15-minute grace period applies, and any API error means "keep").
  Deletion rides the existing finalizer flow; the sweep emits
  `ReclaimedAbandonedVolumeCr` and composes idempotently with the
  LV sweep.
- Reality sync (PR #37, node): at startup the node controller
  rebuilds crash-wedged device-mapper targets (suspended or
  zero-length devices whose LV exists) so re-attach converges instead
  of hanging until the next reboot.
- Tests: cross-node snapshot restore proof with copy-efficiency
  measurements (PR #32); CSI server unit coverage raised to 84–100 %
  per server (PR #35).

### Fixed

- The driver no longer panics at startup when its namespace cannot be
  determined (PR #36); it exits with an explicit configuration error.
- The mini-lab S2 orphan check now compares against `Volume` CRs at
  all (PR #40, issue #38 — the combined query silently returned
  nothing for the namespaced half).

### Changed

- All sidecar references migrated off the retired `k8s.gcr.io`
  (PR #33, completing T0.5).
- OLM bundle regenerated from current main (PR #41): picks up the
  resizer `--timeout` (v0.12.1), the node-controller events RBAC and
  the nbdExport CRD name pattern; `BUNDLE_IMAGE` is now pinned to the
  release tag (`ghcr.io/kubesan-csi/kubesan:v$(BUNDLE_VERSION)`).
  `make bundle-validate` is green (operator-sdk v1.42.3, operatorhub
  validator, k8s 1.31).

### Known limitations

- `Volume` CRs leaked **before** this release have no claimRef
  annotation and are not reclaimed automatically: verify no PVC/PV
  refers to each leftover, then `kubectl -n kubesan-system delete
  volume <pvc-…>` once.
- LVs created **before** PR #37 lack the `kubesan.gitlab.io/managed`
  tag; the node sweep reports them but deliberately never deletes
  them.
- Force-deleting a pod using an RWX block volume can leave a zombie
  kubelet bind-mount until the kubelet restarts (NF-16, documented in
  `docs/4-power-failure-spike.md`).

## v0.12.1 — 2026-11-22

Patch release focused on CSI-spec conformance of volume expansion and
asynchronous (deadline-free) online expansion of RWX volumes.
Validated end-to-end on a 3-node OpenShift 4.22 cluster with a real
shared disk: csi-sanity **66 passed / 0 failed**, resize-rwo/rwx/
offline all green.

### Fixed

- `NodeExpandVolume` CSI conformance (PR #28, found by live csi-sanity):
  an unknown volume ID now returns NOT_FOUND before any other request
  validation; the request's optional staging target path and optional
  volume capability are accepted — kubelet omits both when expanding
  a volume it already published.  xfs falls back to
  `xfs_growfs -d <device>` without a staging path; without a
  capability the file system type is learned from the device (blkid),
  undetectable file systems stay a retriable FailedPrecondition.
- Online expansion of RWX volumes no longer waits for NBD clients to
  detach from the stale-size export before publishing the expanded
  size (PR #29, issue #26): `ControllerExpandVolume` returns as soon
  as the thin-LV growth is durable on the primary node (measured
  < 1 s on a 3-node cluster, previously repeated external-resizer
  deadline failures); the export teardown, its recreation and the
  per-node device reloads converge asynchronously and idempotently.

### Changed

- Test harness for external clusters (PR #30): new `--test-image <ref>`
  option enables the test-image-gated tests on registries that cannot
  express the conventional `<registry>/kubesan/test:test` path (e.g.
  OpenShift image streams); deployment readiness now polls the
  numeric DaemonSet/Deployment status instead of `kubectl wait` on
  pods (which raced rollouts) or on DaemonSet conditions (which
  OpenShift does not populate).

## v0.12.0 — 2026-11-22

Focus: in-driver thin-pool auto-expansion (required on platforms whose
LVM ships no dmeventd event plugins — RHEL CoreOS / OpenShift), plus fixes
that made RWX volumes and online resize work on real OpenShift clusters.
Validated end-to-end on a 3-node OpenShift 4.22 cluster with a real
shared disk: full e2e suite **17 passed / 0 failed / 4 skipped**.

### Added

- Thin-pool usage monitor and automatic expansion in the driver's node
  controller (`internal/manager/node/autoextend`): probes active pools via
  `lvs --reportformat json` and grows the data LV — metadata LV first —
  with dmeventd-equivalent `lvextend --use-policies` semantics (threshold
  95 %, growth 20 %, capped at volume-group free space), emitting
  `ThinPoolExtended`/`ThinPoolFull` events and an `Expandable` status
  condition; tunable via `KUBESAN_AUTOEXTEND_*` environment variables.
  Replaces reliance on the host dmeventd thin plugin, which RHEL CoreOS
  does not ship (issue #22, PR #23; usage-probe pattern credited to
  openshift/topolvm, Apache-2.0).
- Test harness support for external OpenShift-style clusters: reuse of
  pre-installed VolumeSnapshot CRDs, privileged SCC grants for all four
  driver service accounts, cluster-internal registry images, and
  repeatable `--feature` capability gating (PR #21).

### Fixed

- RWX volumes failed to attach on clusters with dotted (FQDN) node
  names — i.e. every OpenShift cluster: `Volume.Status.NBDExport` CRD
  validation rejected the export name, leaving secondary nodes waiting
  for an NBD server forever (PR #24).
- The autoextend loop could plan `lvextend` sizes that are not multiples
  of the 512-byte sector size, which LVM rejects (PR #23).
- The `node-controller-manager` service account lacked RBAC to create
  Events, silently degrading the operator-facing event contract (PR #23).
- Online expansion of RWX volumes regularly exceeded the external
  resizer's default 10 s timeout (multi-node dm reloads); the resizer
  now gets 60 s (PR #25, design follow-up tracked as issue #26).

## v0.11.0 — 2026-11-18

First community release. Focus: filesystem expansion, crash recovery,
and making the test suite runnable against any cluster.

### Added

- Filesystem volume expansion for **ext4 and xfs** online (RWO):
  `NodeExpandVolume` implemented, controller and reconciler gates for
  filesystem volumes removed; linear volumes expand offline.
- Unattended end-to-end suite against an existing cluster:
  `tests/run.sh --use external --kubeconfig … --vg … suite` with
  JUnit XML report, diagnostics log archive, declarative test
  eligibility and continue-on-failure (PR #11, #14).
- Mini-lab: single-node KVM VM with cloud-init, smoke suite and
  reproducible power-failure scenarios (`tests/lab/`,
  `tests/lab/power-fail.sh`, PR #8, #9, #13).
- Release container images published to
  `ghcr.io/kubesan-csi/kubesan` on every version tag.
- CI: lint + unit tests with a coverage floor, container build
  validation, generated-files drift check.

### Fixed

- Expansion crash wedge: a power loss during expansion of an attached
  volume left the device-mapper device suspended with an invalid table
  while the API objects claimed the resize had succeeded; the node
  controller now reality-checks the backing LV size and grows it
  (grow-only) before loading tables (NF-11).
- `NodeUnstageVolume`/`NodeUnpublishVolume` return success for unknown
  volumes as the CSI spec requires; kubelet previously retried
  `NOT_FOUND` forever (NF-12).
- Volume deletion converges when the backing LV was removed
  out-of-band instead of hanging silently (NF-13).
- A stale block-mode staging symlink left behind by a crash no longer
  prevents the volume from being re-staged after reboot (NF-16).
- The mini-lab deployer actually applies the locally built image
  (the previous override never matched the kustomize output).

### Documentation

- Architecture notes with a catalog of crash assumptions (#1–#11) and
  the power-failure spike findings (`docs/4-power-failure-spike.md`).

### Known limitations

- Release images are published linux/amd64 only (multi-arch tracked
  as follow-up).
- Multi-node NBD paths, RWX expansion and `--registry` dependent
  tests require a multi-node cluster and are validated there.

## v0.10.3 and earlier

Upstream history of the original project (gitlab.com/kubesan/kubesan);
see its git log.
