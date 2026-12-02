# Getting started

## Setting up the cluster

This guide assumes you already have a working cluster for Kubernetes;
if you still need to set that up, you might try [CRI-O on
Fedora](https://fedoramagazine.org/kubernetes-with-cri-o-on-fedora-linux-39/)
for bare-metal.

In addition, by "every node," this guide refers to nodes sharing the SAN. This
includes worker nodes and potentially control-plane nodes.

[//]: # (Comment - this would be a good place to add information on
how to set up a Kubevirt or minikube setup)

Starting with v0.18, KubuSAN runs the shared-VG lock stack
(`sanlock` supervised by `lvmlockd`) as a sidecar container in its own
node DaemonSet, and provisions everything else the hosts need
(kernel modules, the per-node `host_id`, the LVM options) itself.
The cluster's nodes need no package installation, no LVM configuration
and no systemd units for that stack; the sections below describe what
the operator does and where the remaining manual steps are.  An
administrator who prefers to run `lvmlockd`/`sanlock` natively on the
hosts can still do so — see "Running the lock daemons natively" — and
the sidecar then stands down on that node automatically.

Additionally, before you deploy KubuSAN, you need to make sure
every node in your cluster provides the global resources that
KubuSAN will be using.

KubuSAN depends on the kernel modules `nbd` and `dm-thin-pool` being
loaded on all nodes (modern `sanlock` needs no kernel module of its
own: lease renewal is plain disk I/O from the daemon, and the optional
watchdog reset goes through `/dev/watchdog`).  The node controller
loads any that are missing at startup (`modprobe` in the host's mount
namespace); to also have them loaded
from boot — e.g. so that they are present before KubuSAN's pods ever
run — you may still place this on each node:

```console
$ sudo cat <<EOF | sudo tee /etc/modules-load.d/kubusan.conf
nbd
dm-thin-pool
EOF
$ systemctl restart systemd-modules-load.service
```

On OpenShift RHCOS no custom base image is needed for the lock stack:
`lvm2-lockd` and `sanlock` are *not* layered onto the node image any
more; they live in the KubuSAN container image.

The NBD module requires Linux kernel 5.14 or later on all nodes of the
cluster; this is so that KubuSAN can utilize NBD netlink configuration
for as many NBD devices as needed, rather than having to worry about
setting the nbds_max module parameter.

Note that the cross-node NBD data port (TCP 10809 on the
node-controller-manager pods) serves exports without TLS or
authentication until the v0.17 work lands; read "Known exposure" in
[SECURITY.md](../SECURITY.md) and consider applying the
`deploy/kubernetes/csi/nbd-restrict.yaml` NetworkPolicy template.

Your Kubernetes cluster must have the external-snapshotter sidecar and
its CRDs defined. Some Kubernetes distributions ship with them already
available (including OpenShift), while others (including plain
Kubernetes) do not.

If you need to create them, use these commands to do so:

```console
$ kubectl apply -k "https://github.com/kubernetes-csi/external-snapshotter/client/config/crd?ref=v8.2.0"
$ kubectl apply -k "https://github.com/kubernetes-csi/external-snapshotter/deploy/kubernetes/snapshot-controller?ref=v8.2.0"
```

## LVM configuration

KubuSAN has been tested with lvm 2.03.25 and 2.03.28; older versions
are not guaranteed to work.  **No LVM configuration on the hosts is
required for KubuSAN itself**: every LVM command the driver runs — in
its containers and on the host via `nsenter` — carries the tuned
options inline through `--config`, including `use_lvmlockd = 1`.  The
options currently injected:

```
config {
  # Only available in 2.03.28 or later; on older lvm the (unknown) key
  # is ignored with a warning on stderr.
  validate_metadata = "none"
}
devices {
  # Recommended, to better interact with shared storage
  multipath_component_detection = 0
  md_component_detection = 0
}
backup {
  # Avoids filling the host disk
  backup = 0
  archive = 0
}
global {
  # Mandatory for a shared VG
  use_lvmlockd = 1
  # Optional; only -q and --clear-needs-check-flag are default, but adding
  # --skip-mappings speeds up use of thin volumes
  thin_check_options = [ "-q", "--clear-needs-check-flag", "--skip-mappings" ]
  # Recommended to support a larger number of volumes (vgcreate should provide
  # a --metadatasize of at least twice this)
  io_memory_size = 32768
}
activation {
  # Recommended, to support a larger number of volumes
  reserved_memory = 0
}
```

Administrators who run `lvm` against the KubuSAN volume groups by hand
can copy the same settings into `/etc/lvm/lvm.conf` for convenience;
`global/sanlock_align_size = 2` (faster sanlock leases on 4k-native
SANs, lvm 2.03.28+) is a host-side-only tuning that the driver does
not inject because it is storage-dependent.

### The sanlock `host_id`

Sanlock identifies each host by a `host_id` between 1 and 2000 that
must be unique among all hosts sharing a volume group — its leases on
the shared disk are keyed by it, so two hosts using one id corrupt
each other's locking.  KubuSAN assigns the ids for you: the node
controller reserves one per node in the `kubusan-host-ids` ConfigMap in
the driver's namespace (lowest free id, created on demand) and writes
the node's `/etc/lvm/lvmlocal.conf` from it:

```
local {
	# The lvmlockd sanlock host_id, assigned by the KubuSAN node
	# controller; unique among all hosts, between 1 and 2000.
	host_id = ...
}
```

Two consequences to know about.  First, **the assignment is stable but
not disposable**: entries for deleted nodes remain in the ConfigMap,
because a sanlock identity stays recorded on the shared disk even
while its host is down, and reusing that host_id for a new machine can
stale-lock against the old one (lvmlockd's own `vg_lock_hosts` check
refuses such reuse for `vgcreate`).  Prune a stale entry only when you
are sure the old host is gone for good (`lvmlockctl --kill` / host
reset aside).  Second, the ids live in one ConfigMap and the
controller writes it with optimistic concurrency; a brand-new node
takes over the id of a node that was removed since the last pass —
that only happens after the old node is gone from the API, which is
the safe ordering.

If you want to fix a node's id by hand, pre-fill the `kubusan-host-ids`
ConfigMap with a `node-name: id` entry before that node's controller
first runs — it adopts the entry instead of picking a number.  Do not
try to manage `/etc/lvm/lvmlocal.conf` itself: the node controller
treats it as its own file and replaces foreign content (logging what
it replaced).

### Running the lock daemons natively (optional)

The default is the containerized stack; nothing here is needed.  Run
this section only if local policy requires the daemons on the host —
e.g. other workloads on the nodes use the same shared VGs.  Install
`lvm2-lockd` and `sanlock` (`dnf` on RHEL/CentOS/Fedora; on RHCOS via
supported coreos layering — never a direct `rpm-ostree install`, which
the next pool update discards), set `use_lvmlockd = 1` in
`/etc/lvm/lvm.conf`, use the following settings in
`/etc/sanlock/sanlock.conf` and enable the services:

```
# TODO enable watchdog and consider host reset scenarios
use_watchdog = 0
```

```
# systemctl enable sanlock lvmlockd
# systemctl restart sanlock lvmlockd
```

On OpenShift, do not make these `/etc` edits by hand: ship them as a
`MachineConfig` so every node — including ones added later — gets them
reconciled.  For example, to enable the services and provide the
sanlock configuration on workers:

```yaml
apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  labels:
    machineconfiguration.openshift.io/role: worker
  name: 99-kubusan-lvm
spec:
  config:
    ignition:
      version: 3.4.0
    storage:
      files:
        - path: /etc/sanlock/sanlock.conf
          mode: 0644
          contents:
            source: data:use_watchdog%20%3D%200%0A
    systemd:
      units:
        - name: sanlock.service
          enabled: true
        - name: lvmlockd.service
          enabled: true
```

`local/host_id` (previous section) stays the operator's job; the
container's takeover check is per-node, so mixing native daemons with
the sidecar works node by node.

**About `use_watchdog = 0`:** sanlock's watchdog is the last-resort
fence — if the daemon cannot renew leases, the host resets itself
through `/dev/watchdog` so its disk leases stop being honored.  With
`0` that self-protection is off: a wedged host can keep stale leases
longer, and lvmlockd only notices through its sanlock I/O timeout.
The containerized stack likewise runs sanlock with `-w 0` (no wdmd,
no host watchdog device), so this choice is honest about the current
state on both paths: fencing hardening (watchdog or external fencing
for lease expiry) is not yet part of KubuSAN's story; enabling it
interacts with host reset policy and is tracked as future work.

## Shared VG configuration

Finally, KubuSAN assumes that you have shared storage visible
as a shared LVM Volume Group accessible via one or more block devices
shared to each node of the cluster, such as atop a LUN from a SAN.
This is the one genuinely manual part of the setup, and it is
deliberately operator-independent: an administrator who owns the SAN
creates the VG, the driver consumes it.  The VG and lockspace can be
created on any node with access to the LUN *after KubuSAN is
deployed* — `vgcreate --shared` needs a running lvmlockd, and on a
KubuSAN node the sidecar container already provides one that the
host's own `lvm` binary talks to through `/run/lvm/lvmlockd.socket`.
Here is how to create a VG named `my-vg` with sufficient room to
carve out well over 10,000 simultaneous PersistentVolumeClaims and
VolumeSnapshots:

```console
$ sudo lvm vgcreate --config 'global { use_lvmlockd = 1 }' \
    --devicesfile my-vg --metadatasize 64M --shared my-vg /dev/my-san-lun
```

(The one-off `--config` flag covers this single administrative command;
you do not need to put `use_lvmlockd` into the host's `lvm.conf` —
every KubuSAN command injects the same setting itself.)

KubuSAN assumes that it will be the sole owner of the shared volume
group; you should not assume that any pre-existing data will be
preserved.  KubuSAN also insists that the volume group name be no
longer than 63 bytes.

Other shared storage solutions, such as an NFS file mounted through
loopback, or even /dev/nbdX pointing to a common NBD server, will
likely work for hosting a shared VG, although they are less tested
(the lab's shared-VG scenario runs on a single qemu-nbd target, which
is sound for the same reason: all initiators' IO serializes on the
one server).  However, shared storage based on host-based mirroring or
replication is not likely to work correctly, since lvm documents that
when lvmlockd uses sanlock for maintaining shared VG consistency, it
works best when all io is ultimately directed to the same physical
location.

About the devices file: KubuSAN restricts its LVM commands to the
devices listed in `/etc/lvm/devices/my-vg`, reducing the chance of
interference with other users of LVM.  You do not need to create that
file — while it is missing, LVM would reject every `--devicesfile`
command for the VG, so the node controllers run `vgimportdevices
--devicesfile my-vg my-vg` themselves when they first see the VG,
creating it and registering the VG's devices.  Pre-create it only if
other tooling on the host should also see exactly the VG's devices
from the start:

```console
# the "--lock-opt skipgl" works around a bug fixed in lvm 2.03.25
$ sudo vgimportdevices --lock-opt skipgl my-vg --devicesfile my-vg
```

(The legacy `dmeventd.devices` recipe from earlier documentation is
not needed: KubuSAN extends thin pools with its own auto-extend
controller, not the host's dmeventd.)

The lockspace must be started on every node that will use the
shared LVM Volume Group.  KubuSAN's node controller automates this: each
time it starts on a node (node boot, driver upgrade or pod restart), it
runs the lockspace start

```console
$ sudo vgchange --devicesfile my-vg --lock-start
```

on its own node and retries until the lockspace is up, so no manual step
and no extra systemd unit are required.  While the VG is referenced by
driver objects, every pass re-verifies the lock-start, so a lockspace
that died in the middle (killed daemon, lease loss) recovers without a
pod restart too.  The command remains useful as a
diagnostic and manual fallback: if a node cannot start the lockspace
(the sidecar's lvmlockd not up, no `host_id` in lvmlocal.conf, VG not
visible), the node controller records a
`LockspaceStartFailed` event on the ThinPoolLv naming the cause and
keeps retrying — fix the cause and the node recovers without a restart.

## Verifying every node: the storage preflight

The steps above must have happened on **every** node, identically — a
node that missed one (a devices file that did not survive a reinstall,
a LUN that is zoned to only some hosts, a forgotten `--lock-start`
after a reboot) stays healthy-looking until the first volume lands on
it.  One read-only command checks exactly that on every node:

```console
$ kubectl apply -k deploy/kubernetes/preflight   # edit --vg first
$ tests/preflight/preflight.sh collect
```

Per node, the pod (`kubusan preflight-storage --vg my-vg`) prints one
JSON report on stdout and a compact summary on stderr, using no more
privilege than the driver's own node pods and changing nothing:

```
preflight node=server ok
  devices: 1 disk(s)
  vgs visible without devices file: 1
  vg my-vg: visible=true devices-file=/etc/lvm/devices/my-vg shared=true lockspace=started free=21470642176/21470642176 pools=0
```

and one line of JSON:

```json
{"node":"server","generatedAt":"2026-12-02T10:00:00Z","ok":true,
 "devices":[{"name":"sda","wwn":"0x6001405f30000001",
             "canonical":"6001405f30000001","sizeBytes":21474836480}],
 "volumeGroups":[{"name":"my-vg","visible":true,"shared":true,
   "lockType":"sanlock","lockSpace":"started",
   "devicesFile":"/etc/lvm/devices/my-vg",
   "pvs":[{"device":"/dev/sda","idType":"sys_wwid",
           "id":"naa.6001405f30000001",
           "canonical":"6001405f30000001"}],"thinPools":[]}]}
```

Exit codes: `0` everything checked out on this node, `1` a named
problem (each problem string names the cause, e.g.
`devices-file-missing:my-vg`, `vg-not-visible:my-vg`,
`vg-lockspace-not-started:my-vg`, `vg-missing-pvs:my-vg:1`), `2` usage
error.  A plain (non-`--shared`) volume group, as labs run, is
reported as a warning, not a failure.

`tests/preflight/preflight.sh` then aggregates the per-node reports
into a QUORUM table — one row per shared-LUN WWID and per requested
volume group, one column per node — so a half-configured node is
named, not guessed at:

```
resource                   agent1      agent2      server
vg-visible my-vg              yes         yes          no
wwid 6001405f30000001         yes         yes          no
FAIL: node server does NOT see vg-visible my-vg
FAIL: node server: devices-file-missing:my-vg
```

The preflight is read-only by design: creating the PVs and the shared
VG remains the administrator's explicit action above (a wizard for it
is planned for v0.18); see `deploy/kubernetes/preflight/README.md`.

## Installing KubuSAN

**CAUTION: While KubuSAN is in alpha (ie. a version string
  v0._minor_._patch_), there will be breaking changes between minor
  releases.  There are no guarantees that any PVCs or VolumeSnapshots
  you create under one minor version will still work if you upgrade a
  KubuSAN deployment in-place to another minor version.  The only safe
  approach to using a new minor version is to completely uninstall the
  old KubuSAN version, then create a fresh volume group before
  installing the new version.** However, patch-level releases (if any
  are made) should be safe to use with an in-place upgrade.  We do
  have plans in place to ensure that once KubuSAN v1.0.0 is released,
  all future updates will maintain the typical cross-version
  compatibility matrix recommended by Kubernetes.

**BREAKING in v0.14.0: the Kubernetes API group and the CSI driver
name changed from `kubesan.gitlab.io` (the old GitLab-hosted name) to
`kubusan.io`** (the maintainer now owns the kubusan.io domain).  This
covers the CRDs (`volumes.kubusan.io` etc.), the CSIDriver,
StorageClass and VolumeSnapshotClass objects, and every metadata key
derived from the old group — finalizer, `managed` and `binding` LVM
tags, `claimRef` and `staleAttachSince` annotations.  Existing clusters
installed under `kubesan.gitlab.io` **cannot be upgraded in place**:
the CSI driver name is recorded immutably in every provisioned
PersistentVolume (`.spec.csi.driver`), and a driver registering as
`kubusan.io` can neither see nor manage the old group's CRs, finalizers
or LVM tags.  Stay on v0.13.x on such clusters; use v0.14.0 or newer
for all new installations.  (Releases before v0.14.0, and their example
kustomization URLs, install the old identity.)

Moving existing data to a cluster running the renamed driver is manual
and **not automated**: the two practical routes are a volume
snapshot/restore across the installations (create a VolumeSnapshot on
the old cluster, transfer the snapshot content, and restore it into a
StorageClass served by the new `kubusan.io` driver), or a raw copy of
the volume contents (`dd` for block volumes, `rsync` for mounted
filesystems) into freshly provisioned PVCs.  Either way, plan a
maintenance window and verify the copies before decommissioning the
old cluster's volumes.

Reinstalling on a cluster that previously ran any KubuSAN driver
(cutover, lab reuse, or a failed attempt) requires removing the old
installation's cluster-scoped objects **first**.  A `StorageClass`
rejects any change to its `provisioner` (immutable) and a
`VolumeSnapshotClass` to its `driver`, so applying the new manifests
over old ones fails with `field is immutable`; a stale `CSIDriver`
object can also block registration.  Delete the old `StorageClass`es,
`VolumeSnapshotClass`es and `CSIDriver` object, and for pre-v0.14.0
leftovers also the old-group CRDs (`*.kubesan.gitlab.io`).  Check for
`VolumeSnapshotContent` objects stuck in `Terminating` — their
finalizer is removed by the old driver's controller, so they need the
old controller running once more, or manual finalizer removal.  Leftover
LVM volumes tagged by the old driver are invisible to the new one;
remove them explicitly (`lvs`/`lvremove` in the shared VG) if the VG is
meant to start clean.

If you are using OpenShift:

```console
$ kubectl apply -k https://github.com/kubusan-csi/kubusan//deploy/openshift?ref=v0.17.0-beta
```

Otherwise use the vanilla Kubernetes kustomization:

```console
$ kubectl apply -k https://github.com/kubusan-csi/kubusan//deploy/kubernetes?ref=v0.17.0-beta
```

Next, create a `StorageClass` that uses the KubuSAN CSI plugin and
specifies the name of the shared volume group that you previously
created (here, `my-vg`):

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  annotations:
    cdi.kubevirt.io/clone-strategy: csi-clone
  name: my-san
provisioner: kubusan.io
parameters:
  lvmVolumeGroup: my-vg
allowVolumeExpansion: true
```

If you are setting the `mode` parameter to `Linear`, set the StorageClass
`cdi.kubevirt.io/clone-strategy` annotation to `copy`.

If you are using OpenShift Virtualization, you must also patch the corresponding
`StorageProfile` as follows:

```console
$ kubectl patch storageprofile my-san --type=merge -p '{"spec": {"claimPropertySets": [{"accessModes": ["ReadWriteOnce", "ReadOnlyMany", "ReadWriteMany"], "volumeMode": "Block"}, {"accessModes": ["ReadWriteOnce"], "volumeMode": "Filesystem"}], "cloneStrategy": "csi-clone"}}'
```

Now you can create volumes and snapshots like so:

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: my-pvc
spec:
  storageClassName: my-san
  volumeMode: Block
  resources:
    requests:
      storage: 100Gi
  accessModes:
    - ReadWriteOnce
---
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: my-snapshot
spec:
  volumeSnapshotClassName: kubusan.io
  source:
    persistentVolumeClaimName: my-pvc
```

When creating your StorageClass objects, KubuSAN understands the
following parameters:
- lvmVolumeGroup: Mandatory, must be the name of an LVM Volume Group
  already visible to all nodes in the cluster.  (In the future, we
  plan to add a way to inform KubuSAN about topological constraints,
  such as a volume group visible to only a subset of the cluster)
- mode: Optional. At present, this defaults to "Thin". Specifies the mode to
  use for each volume created by this storage class, can be:
  - "Thin": Volumes are backed by a thin pool LV, and can be sparse
    (unused portions of the volume do not consume storage from the
    VG).  Snapshots, cloning, and online resize are quick, however,
    only one node at a time has efficient access to the volume.  While
    it is possible to have shared access to the volume across nodes,
    such access works best if the window of time where more than one
    node is accessing the volume is short-lived (this is tuned for how
    KubeVirt does live-migration of storage between nodes).  Snapshots,
    cloning and online resize are supported in this mode, for both
    `Block` and `Filesystem` volumes.
  - "Linear": Volumes are fully allocated by a linear LV, and can be
    shared across multiple nodes with no overhead.  It is not
    possible to take snapshots of these volumes, and therefore not
    possible to clone from; and volume expansion is only possible
    offline.
- wipePolicy: Optional, can be 'Full' (default) or 'UnsafeFast'.  This
  parameter controls whether KubuSAN will guarantee that a new empty
  Linear volume, as well as any new bytes added when extending that
  volume, will already be wiped, or whether it is permitted to leave
  the prior contents of the volume group visible.  Setting this
  parameter to 'UnsafeFast' should only be done in a cluster where
  there are no security risks from a prior use of the storage being made
  visible to the new use.  Other modes may be added in the future.
  For Thin volumes and filesystem, new contents always read as zero
  without speed penalty, and regardless of the setting of this parameter.
- csi.storage.k8s.io/fstype: Optional, supported values are "ext4"
  (default) and "xfs".  This is a standard CSI-provisioner parameter:
  the provisioner sidecar records it on the PersistentVolume and
  kubelet passes it to the driver, which formats Filesystem volumes
  accordingly and grows them online with `resize2fs` / `xfs_growfs`.
  Note that `mkfs.xfs` refuses to format devices smaller than 300 MB,
  so Filesystem claims against an xfs StorageClass should request at
  least 300Mi.  An example class (also shipped as
  `deploy/kubernetes/examples/storage-class-xfs.yaml`):

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: my-san-xfs
provisioner: kubusan.io
parameters:
  lvmVolumeGroup: my-vg
  csi.storage.k8s.io/fstype: xfs
allowVolumeExpansion: true
```

You can have several KubuSAN `StorageClass`es on the same cluster that
are backed by different shared volume groups, or even multiple classes
that target the same volume group but differ in the other parameters
affecting volume creation.  If you use more than one StorageClass, you
may want to [set the default
StorageClass](https://kubernetes.io/docs/tasks/administer-cluster/change-default-storage-class/)
for use by Persistent Volume Claims that don't explicitly request a
storageclass.

Linear volumes are inherently limited by the size of the volume group,
but Thin volumes can be overcommitted.  You may wish to set up
[resource
quotas](https://kubernetes.io/docs/concepts/policy/resource-quotas/#viewing-and-setting-quotas)
on your cluster to ensure that persistent volume claims do not request
unreasonably large amounts of storage.

The following matrix documents setups that KubuSAN supports or plans to
support in a future release:

| Description         | RWO  | RWX  | ROX     | Online Expand  | Offline Expand | Snapshots/Clonable | Creation by Contents    |
| :------------------ | :--- | :--- | :------ | :------ | :------ | :--------- | :---------- |
| LinearLV Block      | Yes  | Yes  | Planned | No      | Yes     | No         | Yes         |
| LinearLV Filesystem | Yes  | No   | Planned | No      | Yes     | No         | Planned     |
| ThinLV Block        | Yes  | Yes  | Planned | Yes     | Yes     | Yes        | Yes         |
| ThinLV Filesystem   | Yes  | No   | Planned | Yes (ext4/xfs) | Yes (ext4/xfs, completes on next mount) | Yes        | Yes         |

There are two parts to volume cloning: Clonable represents whether a
volume can serve as the source of another volume at creation time,
while Creation by Contents represents whether a volume can be created
by specifying contents from a snapshot or a clonable volume.

### Read-only mounts

A publish with the CSI `readonly` flag is honoured, never silently
downgraded to writable: Filesystem volumes are bind-mounted read-only,
and Block volumes are published on a device set read-only at the kernel
level, so writes fail with `EROFS` on that node.  If the read-only
mechanism fails, the publish fails.  Block semantics: once a Block
volume has been published read-only on a node it stays read-only until
detach (a takeover rebuilds the local device, and later publishes
re-enforce); the flag is deliberately not cleared for a later writable
publish, so mixed RW + ROX consumers of one Block volume on the same
node are not supported.  Enforcement is per consuming node on that
node's device - remote NBD consumers of an RWX volume are unaffected
(out of scope).

### Snapshots of Filesystem volumes

A `VolumeSnapshot` of a Filesystem-mode thin volume is captured at the
LVM layer, exactly like a Block-mode one: the snapshot covers the whole
logical volume, so the file system travels with its data and comes back
intact on any restore.

Taken while writes are in flight, such a snapshot is
**crash-consistent**: after a restore the file system recovers the way
it would after an unclean shutdown (ext4 replays its journal, xfs
likewise).  This is the consistency level you get when snapshotting a
running VM without guest-agent support — safe for the file system
itself, but not application-consistent.

For a quieter moment, opt in with a `VolumeSnapshotClass` parameter and
snapshot through that class:

```yaml
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshotClass
metadata:
  name: kubusan-io-quiesced
driver: kubusan.io
deletionPolicy: Delete
parameters:
  kubusan.io/quiesce: "true"
```

The driver then freezes the volume's file system on the node that
mounts it, takes the LVM snapshot inside that window, and thaws again.
Today a Filesystem volume is mounted by exactly one node — the
multi-node MOUNT capability is rejected already at NodeStage, and
since v0.16.1 a single-node (RWO) volume is additionally enforced
across nodes there — so the single mounting node of an RWO volume is
all quiescing needs to
cover; the freeze protocol itself already addresses *every* node
mounting the volume, so it extends to shared Filesystem RWX without a
change the day that mode lands.  Writes during the freeze
block briefly instead of failing — the same mechanism as `fsfreeze`,
built into the driver; nothing extra to deploy.  The freeze and thaw
appear as `KubusanFreezeRequested`, `KubusanFrozen` and `KubusanThawed`
events on the volume's `Volume` object.

What quiescing guarantees — and what it does not:

- The node mounting the volume flushes its cached data to storage
  and nothing new lands on the volume while the snapshot is taken, so
  the snapshot is a coherent image of the file system as its writers
  saw it.
- It is *file-system* consistency, not application atomicity: a
  program that commits several related changes may have flushed one
  before the freeze while holding another in its own buffers.  For
  application-consistent snapshots, combine quiescing with
  application-level pausing.
- A VM guest layers its own caches on top of the volume: the freeze
  covers what the host sees, not what the guest has buffered.  KubeVirt
  VMs with qemu-guest-agent installed should keep using the guest's
  own quiescing (`virt-freeze`, or KubeVirt's snapshot mechanisms);
  combining both gives the deepest consistency.
- The freeze is bounded: when the 30-second deadline passes, every
  mounting node unfreezes its mount on its own — whether or not it ever
  confirmed the freeze, and even if the controller or the API server
  never comes back.  A capture that did not land inside the window is
  withdrawn rather than delivered, so no snapshot is ever announced as
  taken under freeze after the thaw.  A node that reports it cannot
  freeze aborts the attempt at once; either way a
  `KubusanFreezeTimeout` event appears on the volume, and the snapshot
  is retried automatically with a fresh window (repeated failures back
  off from 10 s to a minute between attempts).  A partitioned node can
  delay a snapshot, but never freeze anything indefinitely.  In the
  happy path the freeze lasts only seconds — creating an LVM snapshot
  is instantaneous even on a busy volume.
- A frozen file system cannot serve writes *or* an unmount, so
  deleting a pod on the mounting node while the volume is frozen makes
  that pod's teardown wait for the thaw — bounded by the 30-second
  auto-thaw deadline, worst case.
- Quiescing applies to Filesystem volumes only: a snapshot of a
  Block-mode PVC through a quiescing class is rejected with a clear
  error, because there is no file system for the driver to freeze —
  the consumer of a raw block volume must quiesce itself.

**Freeze ownership.**  KubuSAN assumes it is the only freeze agent on
the file systems it mounts.  Its watchdog reverts *any* freeze of its
mounts when a window ends - a thaw that finds nothing frozen is a
harmless no-op, and that blindness is exactly what makes "never frozen
indefinitely" hold across crashes and partitions.  The flip side: an
external freeze of a KubuSAN mount - e.g. a backup hook running
`fsfreeze` - is undone by these thaw paths and is not supported.
Coexisting with other freezers needs a persisted "we froze it" marker;
tracked for v0.17.  One kernel caveat behind the thaw-before-unmount
rule (measured on 6.19): unmounting a frozen file system *succeeds* but
pins its block device until something thaws it, so the driver never
unmounts without thawing first and a detached device that still carries
an outsider's freeze is recovered automatically - an outsider that
freezes *and unmounts* by hand, though, must also `fsfreeze -u` by
hand, because at that point no mount and no memory of the freeze is
left for anyone else to act on.

Restores must match what the snapshot captured: filesystem snapshots
restore into Filesystem-mode claims (the captured file system is mounted
as-is - volumes are only formatted when they are blank - and is grown
onto a larger claim on first mount), block snapshots into Block-mode
claims.  When both the snapshot and the restore name a file system
type, they must be the same.  The driver records what a snapshot
captured in the internal `Snapshot` object's `spec.filesystem`.

## Tuning

A few operational knobs are environment variables on the driver
workloads.  All of them have safe defaults and are meant to be left
alone unless the architecture notes in
[docs/2-architecture.md](2-architecture.md) tell you otherwise; an
invalid value is logged at startup and the default is kept.

| Variable | Default | Workload | Meaning |
|---|---|---|---|
| `KUBUSAN_AUTOEXTEND_INTERVAL` | `30s` (Go duration) | `node-controller-manager` | How often each node re-probes thin-pool usage (data and metadata counters). |
| `KUBUSAN_AUTOEXTEND_THRESHOLD` | `95.0` (percent) | `node-controller-manager` | Usage percentage at which a thin pool is grown. |
| `KUBUSAN_AUTOEXTEND_PERCENT` | `20.0` (percent) | `node-controller-manager` | Geometric growth step per pass, capped by the free space in the volume group. |
| `KUBUSAN_AUTOEXTEND_DISABLED` | unset | `node-controller-manager` | `true`/`1`/`yes`/`on` turns in-driver auto-extension off (for hosts where `dmeventd` runs the LVM policy itself). |
| `KUBUSAN_HOST_CMD_TIMEOUT` | `300` (whole seconds) | all workloads running LVM commands | Hard bound on every host command (issue K12: one hung `lvs` must not wedge a volume's reconciles forever). `0` removes the bound; commands that legitimately run for hours (large `dd` clone population, `blkdiscard`) are exempt. |
| `KUBUSAN_DEV_LOGS` | unset | all workloads | `true` selects development-mode logging (stack traces on warnings); intended for debugging, not for production. |

Auto-extension is a safety valve, not a capacity mechanism: without
snapshots a pool can never outrun its volumes, and the realistic
trigger is rewriting a volume whose old blocks a snapshot pins
(copy-on-write demand can roughly double the pool's needs).  Growth
then heals the pressure on the interval/percent pace above; steady
capacity planning stays PVC expansion or growing the volume group.

For a raw-manifests install, set the variables directly in
`deploy/kubernetes/manager/node.yaml` (and the other workload
manifests you tune) before applying.  For an OLM install, note that
these knobs live on the **node DaemonSets**, which OLM does not manage
(they ship in `deploy/operator/extras/daemonsets.yaml`, applied by
hand — see [docs/5-operator.md](5-operator.md)); the `Subscription`'s
`spec.config.env` reaches only the operator Deployments and is *not* a
path to these variables.  Either edit the extras before applying, or
patch the live DaemonSets:

```console
$ kubectl set env daemonset/node-controller-manager --namespace kubusan-system \
    KUBUSAN_AUTOEXTEND_INTERVAL=10s
```

Re-applying the extras on an upgrade restores the shipped defaults and
will overwrite such live edits, so keep your tuning in a patch or a
GitOps overlay.  A configuration CR that promotes these knobs to
first-class fields (with OLM form descriptors) is planned for v0.18
([issue #131](https://github.com/kubusan-csi/kubusan/issues/131)).

## Keeping a Retain volume

With `reclaimPolicy: Retain`, deleting the PVC releases the
PersistentVolume (`Released`) and the driver keeps the underlying
volume.  To clean up the Kubernetes objects as well, delete the `PV`
object itself; the data survives and a later PVC bound to it by
`spec.volumeName` comes back with everything on it.

Since v0.16.1 this is safe against the driver's own housekeeping: the
sweep that garbage-collects `Volume` CRs left behind by crashed
provisioning remembers (annotation `kubusan.io/pv-observed`, warning
event `RetainedByPvObservation`) every CR it ever saw a bound PV for
and never reclaims those.  Before that version, deleting the `PV`
object removed the last evidence that the volume was real and the
sweep deleted the CR - and with it the logical volumes - within about
five minutes.  A volume keeps only two ways to lose its data: a
Delete-policy reclaim, or an explicit `kubectl delete volume` on the
CR.

## Recovering a volume pinned to a dead node (forced takeover)

When the node that activates a volume's LVM thin LV dies, the volume
stays pinned to it and pods cannot start elsewhere until that node
rejoins. If it is not coming back (or not soon), you can command the
driver to activate the volume on a surviving node (upstream issue #65).

**Precondition — verify, do not assume**: the node that last activated
the volume MUST be confirmed powered off or otherwise fenced from the
shared storage (power-removed, STONITHed, iDRAC/iLO powered off). If it
is still running and holds the volume writable, forcing activation
elsewhere risks **on-storage corruption**. Also delete (or make sure
Kubernetes has deleted) the pods of this volume from the dead node so
nothing races for the device.

Runbook (annotation prefix follows your deployment's API group, e.g.
`volumes.kubusan.io`):

1. Find the volume CR behind the PVC:
   `kubectl get pv <pv> -o jsonpath='{.spec.csi.volumeHandle}'` — that is
   the `Volume` CR name in the driver namespace.
2. Command the takeover onto the node where the pod should run:
   `kubectl -n kubusan-system annotate volume <volume> kubusan.io/force-activate=<surviving-node>`
3. Watch it happen: `kubectl get events -w` should show
   `ActivationForcedTakeover` on the `Volume` and the `ThinPoolLv`, and
   `kubectl -n kubusan-system get thinpoollv <volume> -o jsonpath='{.status.activeOnNode}'`
   should report the new node. Consumers of a crashed NBD export
   reconnect automatically; the rescheduled pod mounts shortly after.
4. No cleanup needed: the takeover is a **one-shot command**. Once it is
   established, the driver consumes the annotation (removes it itself),
   so a leftover command can never flip activation back from a future,
   live owner. The `ForceActivated` condition stays `True` on the
   `ThinPoolLv` as the audit trail until that node deactivates the
   volume again.
5. If you ever need to force a takeover again (for example the new
   owner later crashed too), annotate the volume with the SAME
   annotation and value again —
   `kubectl -n kubusan-system annotate volume <volume> kubusan.io/force-activate=<surviving-node>`
   — which arms a fresh takeover exactly like the first one.

A dead owner that rejoins the cluster later does not fight the new
activation owner: it recognizes that `ActiveOnNode` names another node
and stands down for that volume.
