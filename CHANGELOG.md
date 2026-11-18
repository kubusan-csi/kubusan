# Changelog

All notable changes to this project are documented in this file.
The format is based on [Keep a Changelog](https://keepachangelog.com/).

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
