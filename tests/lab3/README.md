# KubuSAN mini-lab, multi-node (Tier T2)

Three-VM k3s cluster on plain qemu (no libvirt) with a **shared block
LUN under the same WWID on every node** — the topology the driver
expects from a real shared-LUN SAN. Runs the driver from this worktree
unmodified; `smoke.sh` proves the cross-node features that the
single-node T1 lab (`tests/lab`) cannot, `power-fail.sh` crashes a node
under I/O and verifies cluster + data recovery.

## Layout

| node     | RAM  | vCPU | cluster IP | ssh (host)      |
|----------|------|------|------------|-----------------|
| server   | 4 GiB| 4    | 10.88.0.1  | 127.0.0.1:2322  |
| agent1   | 2 GiB| 3    | 10.88.0.2  | 127.0.0.1:2323  |
| agent2   | 2 GiB| 3    | 10.88.0.3  | 127.0.0.1:2324  |

State dir `~/.local/share/kubusan-lab3` — strictly separate from the
T1 lab (`~/.local/share/kubusan-lab`); both can run side by side
(host budget for lab3: ~8 GiB RAM, 10 vCPU,
`df` cost = base image 584 MB + per-VM overlays + 20 GiB *sparse* LUN).

## Design decisions (and why)

* **Shared LUN: qemu-nbd server on the host, `wwn=` pinned.**
  The preferred route (LIO/targetcli iSCSI) is **not available in this
  dev container**: `modprobe target_core_mod/iscsi_target_mod` fails with
  "Function not implemented" and `/sys/kernel/config/target` cannot be
  created inside the LXC. Fallback per plan: a 20 GiB sparse raw file
  exported by `qemu-nbd --fork --persistent --shared=8` on
  `127.0.0.1:10888`, attached to every VM as
  `-blockdev driver=nbd,... -device virtio-scsi-pci -device scsi-hd,wwn=0x6001405f30000001`.
  The pinned `wwn` makes all three guests report the same NAA id
  (`naa.6001405f30000001`, `/dev/disk/by-id/scsi-36001405f30000001`) —
  verified in `build-cluster.sh`, and `smoke.sh` proves coherent
  cross-node access. Single path per VM (no multipath), like the driver's
  assumption. The NBD server never dies during the power-fail scenario
  (only agent VMs are killed), which is exactly how a real SAN survives
  a host crash.
* **Second LUN (lun1, 1 GiB, wwn 0x6001405f30000002, port 10889).**
  Carries only the shared-VG scenario (`shared-lockd.sh`): a
  `vgcreate --shared` VG with sanlock leases. Kept strictly separate
  from lun0 so the shared experiments can never damage the plain
  kubusan VG that every other script depends on — and a shared VG on a
  single qemu-nbd target is sound (all initiators' IO serializes at the
  one server; docs/1's caution is about host-based replication).
* **Firmware: OVMF (UEFI), not SeaBIOS.** On this nested-KVM host
  (dev machine is an LXC container on an AMD-KVM host) SeaBIOS hangs in
  POST at the moment a VM has any second disk beyond root+cdrom —
  reproduced with virtio-blk, virtio-scsi and AHCI alike, i440fx and
  q35, with local and NBD-backed files; the vCPU sits HLTed at
  `0xf000:b78c` with zero console output. OVMF boots multi-device VMs
  fine; each VM gets its own `*-vars.fd` copy of `OVMF_VARS.fd`
  (package `edk2-ovmf`).
* **Networking: qemu socket-mcast hub + user-net.** The cluster NIC is
  a `-netdev socket,mcast=230.0.0.1:1243,localaddr=127.0.0.1` shared
  medium (needs no privileges; behaves like a hub, handles VM
  kill/rejoin gracefully — unlike listen/connect topologies). Static
  IPs 10.88.0.0/24 via cloud-init network-config, matched **by MAC**
  (`.link` files name the NICs `wan0`/`lan0` from the second boot on;
  a k3s `ExecStartPre` drop-in resolves the cluster NIC by MAC and
  rewrites `flannel-iface` on every start, so the first boot works too).
  A second `-netdev user` NIC per VM provides outbound internet (k3s
  install, snapshotter manifests, registry pulls) and the SSH
  port-forwards. k3s registers `node-ip` 10.88.0.x; flannel overlay
  runs over the mcast link.
* **VG lifecycle.** The server provisions the shared VG once
  (`pvcreate/vgcreate --devicesfile kubusan`, same convention as
  `tests/lab`). Agents never touch the metadata: a boot unit runs
  `lvm vgimportdevices --devicesfile kubusan kubusan` to import the PV
  (found by its pinned wwid) into their own `/etc/lvm/devices/kubusan`
  (`build-cluster.sh` falls back to copying the server's devices file
  if that ever fails).
* **Image once, distributed.** `deploy.sh` builds `localhost/kubusan:lab3`
  on the host (rootful podman — rootless userns is blocked here), saves
  a docker-archive, `scp`s it to all three VMs and imports via
  `k3s ctr images import`. Same external-snapshotter + manifests +
  StorageClass flow as `tests/lab/deploy.sh`, minus the single-node
  replica scaling: both controller replicas run (on different nodes).

## Workflow

```console
$ tests/lab3/build-cluster.sh    # LUN + server + 2 agents, waits for 3x Ready
$ tests/lab3/deploy.sh           # build once on host, import everywhere, deploy
$ tests/lab3/smoke.sh            # RWO 3-node handoff, RWX cross-node, snapshot
                                 # A->clone B, expand while mounted -> SMOKE PASSED
$ tests/lab3/power-fail.sh       # kill agent1 under fsync I/O; probe (informative)
                                 # cross-node takeover while it stays dead; reboot,
                                 # verify rejoin + checksum intact -> POWER-FAIL PASSED
$ tests/lab3/pool-full-snapshot.sh  # issue #92: snapshot at a full thin pool
                                 # self-heals via pool extension; deleting a
                                 # VolumeSnapshot whose create never bound
                                 # reclaims the orphaned CR -> PASSED
$ tests/lab3/shared-lockd.sh     # issue #138: containerized sanlock+lvmlockd
                                 # in the dedicated kubusan-lockd DaemonSet;
                                 # a --shared VG on the second LUN
                                 # (lun1) provisioned, written, handed across
                                 # nodes, snapshotted and cloned; the plain
                                 # kubusan VG on lun0 must stay untouched ->
                                 # SHARED LOCKD PASSED
$ tests/lab3/lockd-takeover.sh   # the lockd pod lifecycle: kill the lock pod
                                 # under an active Thin-LV and watch the lease
                                 # re-take (data + device stay put); then walk
                                 # a live cluster back into the pre-migration
                                 # sidecar form and migrate it forward again
                                 # (takeover + re-take + cross-node handoff),
                                 # printing the exact lock-gap windows ->
                                 # LOCKD TAKEOVER PASSED
$ tests/lab3/quiesce-verify.sh   # live re-verification of the PR #98 quiesce
                                 # handshake: freeze condition order, writer
                                 # probe hangs while frozen, fast path for
                                 # never-mounted volumes, persistent freeze
                                 # failure handling -> VERDICT
$ tests/lab3/thinmeta-e4-acceptance.sh
                                 # issue #165 acceptance: a torn thin-pool
                                 # dm-thin superblock (the production E4
                                 # shape) must be refused by the
                                 # pre-activation gate -- never reformatted,
                                 # tdata intact -> THINMETA E4 ACCEPTANCE
                                 # PASSED
$ tests/lab3/t2-matrix.sh s2|s4|s6|s7|takeover
                                 # the docs/4 T2 crash scenarios in lab3
                                 # flavor (S1 is power-fail.sh); hard-kills
                                 # VMs and verifies boot-id-proof rejoin with
                                 # after-the-fact crash evidence ->
                                 # "<S> RESULT: PASS|FAIL"
$ tests/lab3/vm3-ctl.sh all status|start|stop|kill
$ tests/lab3/vm3-ctl.sh server ssh
$ tests/lab3/teardown.sh         # ACPI shutdown + NBD server; --kill; --all = rm state
```

Idempotent where it matters: `build-cluster.sh` boots what is down and
waits; `deploy.sh` re-imports the image (containerd refuses in-place
replacement, so it removes first); `smoke.sh`/`power-fail.sh` clean
their own resources first. `vm3-create.sh --reset` discards guest disks
but keeps base image, seeds and LUN.

## Live regression repros (`repro-*.sh`)

Canonical regression scripts for the findings of the v0.16.0 assessment
(lab3 evidence runs).  Each one is self-contained, idempotent (own
namespace + teardown trap), prints `REPRO-<X> PASSED` /
`REPRO-<X> FAILED` with a mirroring exit code like `smoke.sh`, and
writes evidence (writer logs, QMP dumps, dm timelines) to
`${KUBUSAN_LAB3_EVIDENCE_DIR:-/tmp/lab3-repro-evidence}` BEFORE any
namespace deletion.  They pin the FIXED behaviour, so on the assessed
pre-fix build (`m0-2930586`) the scripted verdicts fail by design -
that is the gate, not a test bug.

| script | what it pins | fixed by | pre-v0.16.1 (m0) | v0.16.1+ |
|--------|--------------|----------|------------------|----------|
| `repro-k1.sh` | a second node's `NodeStageVolume` of an in-use RWO volume fails `FailedPrecondition` naming the holding node and `kubusan.io/force-activate`; attach lists stay one-entry; the owner's mount stays usable | 0d74b69 (PR #109, v0.16.1) | FAILED (dual rw globalmounts) | PASSED |
| `repro-k3.sh` | snapshot-restore from an IN-USE RWX source (the blind spot): the owner stays in `spec.attachToNodes` through the copy, zero `dmsetup remove` events for the source upper device, zero failed writes of the live O_DIRECT writer | cd37410 (PR #109, v0.16.1) | FAILED (~51 EIO writes mid-copy) | PASSED |
| `repro-k5.sh` | RWX activation hand-off is an EIO-free handshake: delete the owner pod under a continuous writer on the surviving consumer node, zero `EIO` writes from trigger until activation lands.  **Open gate:** the v0.16.0 drain handshake (#60) shrinks but does not close the window - reality-sync on the surviving consumer still reloads the dm table under a live writer (measured ~13 s EIO, deterministic, on `m1-5c0704f`).  The zero-EIO rework is a v0.17.0-beta acceptance item | drain protocol #60; zero-EIO rework planned v0.17.0-beta | FAILED (~17 s EIO window) | FAILED (~13 s) - tracks the v0.17.0-beta fix |
| `repro-k2.sh` | killing the manager restarts qemu-storage-daemon in lockstep (both restartCounts increment), the Startup state-rebuild log runs, the re-established export uses the deterministic `nbd-<16 hex>` QMP node name bound to the right LV (never `blockdev-N`), and still serves the pre-crash marker to the other node's client | 8793ec9 (PR #109, v0.16.1) | FAILED (node name is `blockdev-N`; the other three assertions pass) | PASSED |
| `repro-q8.sh` | today's kernel truth (Linux 6.19.10-300.fc44, ext4): umount of a frozen fs exits 0 yet pins the dm open count at 1; the frozen superblock survives remount (write probe hangs in `mnt_want_write` until `fsfreeze -u`); `FITHAW` on the raw device is `EINVAL`; the freeze never travels with the LV to another node; a clean thaw→umount cycle releases everything.  Optional driver corollary (skip with `RUN_Q8_DRIVER=0`): a driver-managed unmount inside a quiesce window leaves no pinned open count - auto-SKIPs (after the mount→thaw→umount rescue) when the installed build lacks the thaw-before-unmount fix | kernel matrix documents current behaviour (must stay green across versions); corollary = the Q8 driver fix | PASSED matrix, corollary SKIP | PASSED both |

v0.17.0-beta UAT follow-up (snapshot livelock) is pinned by
`repro-f5.sh`: snapshot against a >95 % full, DEACTIVATED per-PVC pool
must converge (on-demand pool activation → extend → create), clone
from it, and the source volume must stay healthy. It emulates the
RHCOS-side `lvcreate` refusal with an lvm wrapper (like
`pool-full-snapshot.sh` does for #92) and briefly silences the lab's
host dmeventd - the finding's premise is a pool nobody heals from the
outside, which is how RHCOS ships lvm2. On the pre-fix build
(`p-6da7951`) it FAILS with the livelock by design; on the fixed
build it must print `REPRO-F5 PASSED`.

## Environment requirements

* `/dev/kvm`, qemu-system ≥ 10 (tested 10.2.2), qemu-storage-daemon /
  qemu-nbd, xorriso, podman (rootful), ssh/scp, python3 (monitor
  console helper).
* Host `sudo` works without a password for the podman/NBD bits.
* iSCSI/LIO is *optional* and unused (see design); nothing in the lab
  needs libvirt.

## Known caveats (relevant for future P4c matrix runs)

* **RWX fresh-attach convergence.** O_DIRECT cross-node reads are
  coherent once the volume controllers have wired the consumer's dm
  layers onto the NBD export.  Measured on the current driver: **1 s**
  on an otherwise idle cluster, **~300 s** (216–344 s) when scheduled
  right after the previous test volume tore down — the controllers are
  busy then.  `smoke.sh` therefore allows 15 min and prints wall time.
  An apparent "never converges" during bring-up was a test bug:
  `dd | head -c | grep -q` under `set -o pipefail` reports failure on
  a *match* because `grep -q` SIGPIPEs `dd`.  When writing convergence
  loops, let grep drain the pipe (no `head -c`), or capture first.
* **k3s kine flake.** SQLite/kine occasionally dies with
  `Transaction commit failed: sql: transaction has already been
  committed or rolled back` (fatal, auto-restart, ~30 s API outage)
  under heavy CRUD churn. Observed once during smoke. If it recurs,
  switch the server to embedded etcd (`--cluster-init`) like the T1
  power-fail notes recommend.
* **qcow2 lock leak on SIGKILL.** After `vm3-ctl.sh kill`, the kernel
  may hold the qcow2 write lock briefly; `vm_start` retries 15×3 s
  (same accommodation as `tests/lab/power-fail.sh`).
* **Cross-node raw block data movement needs O_DIRECT** (page caches
  are not coherent over the shared LUN) — same contract as
  `tests/t-data/test-image/scripts/mount-rwx-helper.sh`; smoke.sh
  follows it.
* **No takeover from a dead node (yet).** With the victim's VM stayed
  dead, the volume refused to attach on the surviving agent for the
  whole probe window (240 s measured on driver b1237eb; an earlier
  480 s attempt on the pre-rename build likewise) — the cluster
  controller keeps the LV pinned until the dead node's own
  node-controller releases it (consistent with docs/4 T3, where
  recovery happens by remount after the victim rejoins).
  `power-fail.sh` measures and reports this window but passes on the
  rejoin+integrity verdict. Revisit when fencing/takeover lands.
* k3s is pinned to the same channel as the T1 lab
  (`KUBUSAN_LAB3_K3S_VERSION`, default `v1.37.2+k3s1`).

## Teardown (complete)

```console
$ tests/lab3/teardown.sh --all
```

stops/kills the three VMs, stops the NBD server and deletes
`~/.local/share/kubusan-lab3`. Nothing else is left behind (the base
image copy lives inside that directory too; the T1 lab's copy is
untouched). `pgrep qemu-system-x86` should then list at most the T1
lab's VM.
