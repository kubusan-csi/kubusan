# KubuSAN mini-lab (Tier T1)

Tiny KVM guest for full-stack smoke E2E on a development machine:
single-node **k3s** whose "SAN LUN" is a loop-device image (loop → PV →
VG `kubusan` with per-VG devices file). No libvirt required — plain
`qemu-system` + cloud-init seed.

Memory footprint: **2 GiB RAM / 2 vCPU** by default
(`KUBUSAN_LAB_MEM` / `KUBUSAN_LAB_SMP` override). The guest needs KVM;
inside a container make sure `/dev/kvm` is passed through and
accessible.

## Workflow

```console
$ tests/lab/vm-create.sh          # downloads base image once, builds disk + seed
$ tests/lab/vm-ctl.sh start       # first boot provisions k3s (~1 min)
$ tests/lab/vm-ctl.sh ssh         # lab@127.0.0.1:2222
$ tests/lab/deploy.sh             # build image in VM, deploy driver + storage classes
$ tests/lab/smoke.sh              # provision / mount / write / snapshot / clone / block+fs expand
$ tests/lab/vm-ctl.sh stop        # ACPI shutdown
$ tests/lab/vm-ctl.sh kill        # simulated power loss (see Phase 4 recovery work)
$ tests/lab/vm-create.sh --reset  # discard guest disk, keep base image
```

kubeconfig inside the VM: `/etc/rancher/k3s/k3s.yaml` (mode 644); from
the host: `tests/lab/vm-ctl.sh ssh cat /etc/rancher/k3s/k3s.yaml` and
point `server:` at `https://127.0.0.1:6443` after adding
`ssh -L 6443:127.0.0.1:6443 -p 2222 lab@127.0.0.1 -N`.

## Unattended e2e suite (all `tests/t` against the lab)

With the tunnel from above up and running, fetch the kubeconfig and run
the full `tests/t` suite against the lab in one unattended pass (it
continues after failures and exits non-zero iff a test failed):

```console
$ tests/lab/vm-ctl.sh ssh cat /etc/rancher/k3s/k3s.yaml > /tmp/lab-kubeconfig.yaml
$ tests/run.sh --use external --kubeconfig /tmp/lab-kubeconfig.yaml \
      --vg kubusan --image localhost/kubusan:lab suite
```

The `--image` re-deploy is idempotent (same image tag already imported
by `deploy.sh`, and `__external_install` scales the controller
deployments to 1 replica on this single-node cluster). Multi-node and
feature-specific tests skip themselves via their `ksan-requires-*`
attributes; expect roughly 10 PASS and the rest SKIP. After every test
the driver stays installed (add `--teardown` to uninstall it again).
Reports: `artifacts/junit.xml` (also rewritten after each test, so an
interrupted run leaves a usable report) and the
`artifacts/kubusan-suite-diagnostics.tar.gz` log archive; see
`tests/run.sh --help` for `--artifacts` and more.

## Lab facts

* Base: Fedora Cloud Base 44 qcow2 (checksum-pinned in `vm-create.sh`),
  guest disk is a qcow2 overlay — `--reset` reverts everything.
* cloud-init user `lab` (wheel, NOPASSWD sudo, key
  `~/.local/share/kubusan-lab/id_ed25519`), SELinux permissive,
  firewalld off, host SSH port 2222 via qemu user-net.
* systemd unit `kubusan-lun.service` recreates the 16 GiB loop LUN and
  VG `kubusan` at every boot. **Important:** the VG must be created
  with `vgcreate --devicesfile kubusan` — the driver runs every lvm
  command with `--devicesfile <vg>` and fails if that file is missing.
* StorageClasses `kubusan-thin` / `kubusan-linear` on VG `kubusan`
  (from `tests/t-data/storage-class.yaml` with `test-vg1` replaced).
* The k3s single node cannot place the driver's second replicas;
  `deploy.sh` scales `cluster-controller-manager` and
  `csi-controller-plugin` to 1.
* Snapshot support additionally needs the external snapshotter
  (`external-snapshotter v8.2.0` CRDs + snapshot-controller) — installed
  by `deploy.sh`. `kubectl kustomize` needs `git` in the guest
  (cloud-init package list).

## Operator bundle checks

The OLM/operator bundle (`bundle/`, `docs/5-operator.md`) was live-checked
against this lab on 2026-11-18: CSV-carried workloads + extras came up
Ready and `smoke.sh` passed in a scratch namespace. Cutover gotchas
(CSINode re-registration, finalizer-locked namespace deletion) are
documented in `docs/5-operator.md`, not here.

## Gotchas found while writing the smoke test

* **Clone needs `apiGroup` in `dataSource`.** Omitting it silently refers
  to the core group; the provisioner then creates an *empty* volume
  instead of cloning (no error). Always spell
  `apiGroup: snapshot.storage.k8s.io`.
* **Clone size >= snapshot size.** A 2 Gi source expanded to 3 Gi makes a
  3 Gi snapshot; restoring it into a 2 Gi claim fails with
  "requested volume size … is less than … the source snapshot".
* **Sync before snapshot.** A `dd` that succeeded and read back fine in
  the pod was still missing from the on-disk LV right after an expansion —
  dirty page cache lost when the dm layers are reloaded mid-grow (see
  `internal/common/dm/dm.go` "noflush" suspend comment). The smoke test
  snapshots **before** expansion and issues `sync` after writes; this is a
  real recovery-safety concern tracked for the power-loss/recovery work.
* **Filesystem snapshots are implemented (issue #85)**: like block
  ones they snapshot the whole thin LV, so they are crash-consistent
  (no guest/fs freeze) and restore only into a matching volume mode.
  The Tier-T1 snapshot/clone smoke still exercises **block** volumes
  (matching `tests/t/`); the filesystem cycle is pinned by unit/envtest
  gates and awaits a live pass.  Filesystem *expansion* has been
  implemented since (ext4/xfs online resize via `NodeExpandVolume`) and
  the smoke test exercises it.

## Not covered here (goes to Tier T2/T3)

Multi-node NBD paths and iSCSI/lockd semantics need ≥2 nodes with a
shared block device — see `tests/lab3/` for the multi-node qemu lab
(shared NBD LUN, 3-node k3s, cross-node smoke + power-fail) — or the
kcli harness. Filesystem volume expansion is
covered for the online thin case (ext4); the smoke test grows both a
**block** and a mounted **filesystem** volume.

## Power-failure spike (Tier T1, Phase 4)

`tests/lab/power-fail.sh <s1..s7>` hard-kills the VM (`vm-ctl.sh kill`)
at defined operation points and checks post-boot self-healing; findings
in `docs/4-power-failure-spike.md`. Two environment requirements make
the measurements truthful — both are already applied to the current
`kubusan-lab` VM, but a **fresh `vm-create.sh` VM needs them again**:

* `vm-ctl.sh` boots qemu with `cache=none`; the default writeback cache
  loses writes that the guest already acknowledged (etcd WAL fsync
  included), so a hard kill would be a lying experiment.
* k3s defaults to the SQLite/Kine datastore whose `_synchronous=NORMAL`
  setting loses acknowledged API writes on power loss. Power-failure
  tests need embedded etcd:

  ```console
  $ vm-ctl.sh ssh 'sudo systemctl stop k3s && sudo rm -f /var/lib/rancher/k3s/server/db/state.db* \
      && printf "cluster-init: true\n" | sudo tee /etc/rancher/k3s/config.yaml \
      && sudo systemctl start k3s'
  $ tests/lab/deploy.sh          # rebuilds driver + storage classes on the fresh cluster
  ```

