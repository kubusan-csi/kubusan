# PR #99: why xfs UUID regeneration never fired on lab cluster A (OpenShift bare metal), and what fixed it

## Symptom (live rounds of the xfs suite on lab A, first-cut driver build)

`tests/t/snapshot-fs.sh` with `KUBUSAN_FSTYPE=xfs` failed deterministically
(twice): snapshot a live-mounted xfs volume, restore it to a new PVC bound
to the **same** node, and the consumer pod sits in `ContainerCreating`
forever.  The node plugin retried `NodeStageVolume` with

```
format and mount failed source=/dev/mapper/kubusan-upper-pvc-e9c5f0ea-... fstype=xfs:
mount failed: exit status 32 ... wrong fs type, bad option, bad superblock ...
```

while the kernel said the real thing: `XFS (dm-13): Filesystem has
duplicate UUID ... can't mount` - the restore copy still carried the
source file system's UUID, i.e. neither the pre-mount guard nor the
post-mount-failure fallback of the UUID-regeneration code did anything.

## Root cause

Two separate problems compounded; the code deployed at the time was
the first cut of the feature (commit `af5816d`, "give restored file
systems a fresh UUID on first staging"):

1. **The conflict lookup used an interface that does not exist on this
   kernel.**  `af5816d` detected "this UUID is already mounted here" with
   the sysfs glob `/sys/fs/xfs/<fs>/uuid`.  That attribute only exists on
   newer kernels; on lab A's RHEL 9.8 kernel (5.14.0-687.60.1.el9_8) the
   per-file-system xfs kobj contains only `error`, `log` and `stats`
   (verified live inside the csi-plugin container:
   `ls /sys/fs/xfs/sda4/` -> `error log stats`).  The glob therefore
   always returned an empty list, the guard concluded "no conflict", and
   staging proceeded straight into the doomed mount.

2. **The mount-failure fallback was not in that build.**  The
   robustness rework - enumerate mounted file systems through the kernel
   mounts table instead of sysfs, and regenerate + retry once when the
   mount fails although blkid calls the superblock valid xfs - landed in
   the *next* commit (`451f875` upstream `c69f997`).  Its image
   was never built or deployed (the finishing script
   aborted while waiting for cluster credentials), so every failing
   round ran old code.

The reworked detection works in the node plugin because its
`/var/lib/kubelet` hostPath mount is `Bidirectional`: all host volume
mounts (including the source volume's `globalmount`) propagate into the
container's mount table, and `/dev` is the host's, so `blkid` resolves
the same `/dev/mapper/...` names the mount table lists.  No marker in
the CSI volume context is needed - the node already learns "contents
came from a snapshot/clone" from the Volume CR (`spec.contents`, written
by `CreateVolume` from the provisioner's `volume_content_source`).

## Fix and evidence (live, on lab A, the hardened build)

`tests/t/snapshot-fs.sh` with `KUBUSAN_FSTYPE=xfs` passes; the node
plugin log shows the guard firing on exactly the scenario above (source
`pvc-c505ac19` mounted, restore `pvc-85c2a7d6` carrying its UUID):

```
INFO Found mounted xfs file system with the same UUID as a clone/restore copy
     {"uuid": "8470f2a5-...", "mountedDevice": "/dev/mapper/kubusan-upper-pvc-c505ac19-..."}
INFO Regenerating file system UUID: a clone/restore copy of a file system
     mounted on this node would fail to mount {"volumeId": "pvc-85c2a7d6-...", ...}
INFO gRPC success {"method": "/csi.v1.Node/NodeStageVolume"}      # ~2 s, no retry
```

Test timings: snapshot-fs xfs 52.6 s PASS, snapshot-fs ext4 49.3 s PASS,
fs-mount-rwo xfs 52.2 s PASS (before the fix the xfs case always timed
out on the pod-mount wait).

This round additionally extracts the fallback decision into
`mountFailureSuggestsUUIDRegen` (unit-tested) and logs regeneration or
retry failures instead of swallowing them - silent swallowing is what
made the old build look inert.
