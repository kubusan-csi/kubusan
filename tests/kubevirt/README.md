# KubuSAN KubeVirt VM tests — the VM consumer canon

These tests validate KubuSAN the way an OpenShift/CNV (KubeVirt + CDI)
workload consumes it: VirtualMachines booting KubuSAN DataVolumes. They
are the canonical home of everything a VM consumer relies on — boot and
re-attach, Block and Filesystem volumes, snapshots and restore, cloning,
**live migration**, hotplug, and **infrastructure failures** (node agent
and controller kills, RWX consumer handoff convergence).

The VM tests are ordinary `tests/t` tests: one command runs pods AND VM
suites, and on clusters without KubeVirt every VM test skips cleanly
(SKIP with a reason, never FAIL).

## Running

Against an existing cluster with the driver already reachable through
`tests/run.sh --use external` (same options as the pod suite; add
`--vm-image` to pick another containerdisk):

```console
$ tests/run.sh --use external --kubeconfig <path> --vg <vg-name> \
      --image <kubusan-image> \
      suite tests/t/vm-*.sh
```

`suite` without an explicit test list picks the VM tests up
automatically (`all t/*.sh`), so the full combined run is just the
regular suite command. A single VM test also runs through `suite` (clean
SKIP semantics):

```console
$ tests/run.sh --use external --kubeconfig <path> --vg <vg-name> \
      --image <kubusan-image> suite tests/t/vm-boot-reattach.sh
```

(The classic per-test invocation `run.sh <testfile>` works for running
one VM test while developing against a CNV cluster; its gate handling is
the pre-existing one for `ksan-requires-*` attributes: counted as a skip
but announced with a red "failed" banner — `suite` mode evaluates the
attributes up front and records SKIP with the reason in the report.)

### Prerequisites for VM tests to RUN (else they SKIP)

* Cluster: KubeVirt (`virtualmachines.kubevirt.io` CRD) **and** CDI
  (`datavolumes.cdi.kubevirt.io` CRD) — e.g. OpenShift CNV.
* Test host: `virtctl` in `PATH` (from the CNV tooling or
  <https://kubevirt.io> releases) and `python3` with `pexpect`
  (`pip install pexpect`) for the serial-console harness.
* A containerdisk image the cluster can pull (default
  `quay.io/kubevirt/cirros-container-disk-demo:latest`).

The gate `ksan-requires-kubevirt` reports each missing piece as the SKIP
reason (JUnit `<skipped message=...>`).

### Parameters (environment / run.sh)

| Parameter | Default | Meaning |
|---|---|---|
| `--vm-image <ref>` / `VM_CONTAINERDISK` | `quay.io/kubevirt/cirros-container-disk-demo:latest` | containerdisk the VMs boot from |
| `VM_IMPORT_SOURCE` | `registry` | CDI DV source: `registry` (`source.registry.url=docker://...`, any OCI image) or `container-disk` (`source.containerDisk.image`) |
| `KUBUSAN_VM_NAMESPACE` | `kubusan-vm-test` | per-suite namespace (created per test, deleted with it) |
| `KUBUSAN_VM_SIZE` | `2Gi` | root disk size |
| `KUBUSAN_VM_MEMORY` | `1Gi` | guest memory |
| `KUBUSAN_VM_BOOT_MAX_SECONDS` | `60` | performance gate per start→Running and per hotplug visibility (lab: ~9–10.5s boot incl. CSI attach, ~11s hotplug) |
| `KUBUSAN_FEATURE_FS_SNAPSHOTS=1` / `--feature fs-snapshots` | off | declare filesystem-mode snapshots available (see issue #85) |
| `KSAN_VM_CONSOLE_USER`/`_PASSWORD` | `cirros`/`gocubsgo` | serial console credentials |

**Why cirros and not a fedora containerdisk** (documented finding): a 2Gi
Filesystem DV offers ~2.02 GB, while `quay.io/containerdisks/fedora` has
a 5 GiB virtual image (ubuntu 2.2 GiB, debian 3 GiB, centos-stream
10 GiB) — CDI rejects them all with `virtual image size ... is larger
than the reported available storage`. Cirros (112 MiB virtual) is the
only realistic boot image at test volume sizes; raise `KUBUSAN_VM_SIZE`
together with `--vm-image` if you want a bigger guest. The cirros image
has NOPASSWD sudo; guest commands needing root are passed as
`sudo ...`, and in-guest verification goes through the serial console
(guest_console.py) because cirros images have neither SSH key injection
nor the qemu-guest-agent.

## The tests

| Test | Consumer scenario |
|---|---|
| `t/vm-boot-reattach.sh` | FS DataVolume → VM boot (gate: <60s incl. CSI attach) → marker + 32 MiB hash → stop → re-attach → identical data |
| `t/vm-block.sh` | Block DataVolume as virtio disk → dd marker into a raw region + sha256 → stop/start → region digest identical |
| `t/vm-snapshot-restore.sh` | FS VolumeSnapshot → DV-from-snapshot → clone VM boots with exact marker. **Gated on issue #85** (`KUBUSAN_FEATURE_FS_SNAPSHOTS=1`) |
| `t/vm-snapshot-restore-block.sh` | Same flow through Block mode (works today; also exercises CDI DV-from-snapshot) |
| `t/vm-clone.sh` | FS→FS clone via plain PVC `dataSource` (VolumeContentSource, no snapshot) → fresh VM boots with the data |
| `t/vm-live-migration.sh` | RWX Block DV → LiveMigratable + StorageLiveMigratable asserted → `virtctl migrate` → node changed, marker intact, guest uptime proves no reboot. Uses the cluster's configured migration network (no NAD assumptions); needs ≥2 nodes |
| `t/vm-migration-zero-eio.sh` | RWX Block DV + a continuous O_DIRECT writer **inside** the guest → `virtctl migrate` → **zero failed writes** (no ERR/EIO lines), gap-free write sequence through the whole window, exactly one `thinpoollv` activation handover old-node → new-node, no leftover NbdExport host/client and no open dm device on the source. Pins the zero-EIO activation hand-off incl. NBD live migration fixed in v0.16.1 (issue #60, PRs #109/#111); **expected FAIL on v0.16.0**. Thin mode, needs ≥2 nodes |
| `t/vm-migration-trio-integrity.sh` | Three VMs on three nodes, each with its own RWX Block DV and a **hash-chained write ledger** writer running inside the guest → migration waves: rotate, **converge all three onto one node**, spread back → after **every wave**: in-guest scrub of the whole ledger (payload, chain hash, gap-free positions, Round-0 stale-read marker) plus the zero-eio hygiene set, then after a clean guest poweroff the **host-side `e2fsck -fn`** on each detached LV (the check the never-rebooting guest cannot do) and `vgck`/`vgcfgbackup` on the VG. Catches migration data corruption the guest would never notice; placement steering via VMI nodeSelector with a counted re-migrate fallback (mode + attempts reported). Thin mode, needs ≥3 nodes, ~20–25 min |
| `t/vm-hotplug.sh` | blank Block DV hotplugged into a running VMI (`virtctl addvolume`, gate: visible ≤60s) → mkfs + mount + write/read |
| `t/vm-failure-node-agent.sh` | VM running on a volume → kill the KubuSAN node DaemonSet pod **on the VM's node** → VMI stays Running, guest I/O keeps working → stop/start re-attaches cleanly through the restarted agent |
| `t/vm-failure-controller.sh` | snapshot in flight → kill the csi-controller-plugin pods → rollout back → VolumeSnapshotContent reaches readyToUse (no wedge), restore DV still works |
| `t/vm-failure-consumer-flap.sh` | RWX two-VM stop/start handoff, 4 generations — every holder sees the predecessor's data, teardown converges with no stale consumers (#73/#86 family); needs ≥2 nodes |

## Layout

* `lib.sh` — sourced by `tests/run.sh` for every run (functions only):
  the `ksan-requires-kubevirt`/`ksan-requires-fs-snapshots` gates,
  namespace create/purge/teardown, DataVolume/VM/snapshot helpers, the
  console wrappers (`ksan-vm-guest`, `ksan-vm-guest-out`,
  `ksan-vm-guest-sha256`), the serial-console command relay
  (`ksan-vm-script-put`, staging commands beyond the ~1 KiB serial-line
  limit as sha256-verified files) and the boot-budget enforcement.
  Offline proofs: `bash tests/kubevirt/lib.sh selftest-relay`.
* `guest_console.py` — vendored serial-console harness (pexpect over
  `virtctl console`); runs N commands, returns each exit code, `--out`
  prints just the last command's stdout. Exit codes: 0 ok, 1 a command
  failed (`--strict`/`--out`), 2 session failure.
* `tests/t/lib/vm-trio-ledger.sh` (one directory up, test-local) — emits
  the POSIX-sh chained-ledger writer/scrubber that
  `t/vm-migration-trio-integrity.sh` runs inside the guests, and proves
  the mechanism offline: `bash tests/t/lib/vm-trio-ledger.sh selftest`
  (loop/raw ext4 image, bit-flip/replay/hole/zeroed-round-0 injections
  must all be caught — under busybox ash when available).

Each VM test owns the namespace lifecycle: `ksan-vm-prepare` at the
start (idempotent, purges a previous failed run's leftovers) and
`ksan-vm-cleanup` at the end; a test that fails mid-way leaves its
namespace for the next VM test's `ksan-vm-prepare` (or delete
`${KUBUSAN_VM_NAMESPACE}` by hand while debugging). The suite's JUnit
report, per-test logs and diagnostics archive cover VM tests exactly
like pod tests.

## CI notes

There is no CI cluster with CNV yet; the external-suite workflow is the
integration point: any CNV cluster reachable via `--use external` runs
the combined pod+VM suite with one command (see Running above), VM tests
self-skip where CNV is absent, and self-gate on unreleased features
(#85) so a future product change flips them from SKIP to a meaningful
PASS/FAIL without touching the harness.
