# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# shellcheck disable=SC2154  # mode and the ksan-vm-* helpers come from run.sh / tests/kubevirt/lib.sh

# VM consumer test: Filesystem-mode VolumeSnapshot of a VM root
# DataVolume's PVC -> restore DataVolume from the snapshot -> clone VM
# boots from the restore and sees the exact marker and data (VM
# semantics of the pod-level t/snapshot.sh flow).
#
# Filesystem-mode volume snapshots shipped with v0.17.0-beta (validated
# live for issue #85, see docs/10 and the docs/12 storage-mode matrix):
# the driver captures them like Block ones -- instant LVM thin snapshots,
# quiesce opt-in through the VolumeSnapshotClass.  The pod-level flow is
# covered ungated by tests/t/snapshot-fs.sh; this test adds the VM and
# DataVolume semantics on top.
#
# Requirements: KubeVirt + CDI, virtctl, python3-pexpect
# (ksan-requires-kubevirt). Lab timings: snapshot ready in ~3s, restore
# ~14s.

# Thin only: on a Linear class CreateSnapshot answers Unimplemented
# (docs/12), and the restore target here is a Filesystem DataVolume --
# Linear volumes from a snapshot source are Block-only.  Both ends of
# this flow are Thin by design, so a Linear suite run skips cleanly.
ksan-supported-modes Thin
ksan-requires-kubevirt

marker="KUBUSAN-VMTEST-T3 $( date -Is )"
echo "marker: ${marker}"

ksan-stage "Preparing VM namespace \"%s\"..." "${KUBUSAN_VM_NAMESPACE}"
ksan-vm-prepare

ksan-stage 'Importing containerdisk into an RWO Filesystem DataVolume...'
ksan-vm-dv root-fs ReadWriteOnce Filesystem "${KUBUSAN_VM_SIZE}" import
ksan-vm-wait-dv root-fs 600

ksan-stage 'Booting the source VM and writing marker and data...'
ksan-vm-create vm-src root-fs
ksan-vm-start vm-src
ksan-vm-guest vm-src 300 \
    "echo '${marker}' > ~/marker.txt" \
    "dd if=/dev/urandom of=\$HOME/data.bin bs=1M count=32" \
    "sync"
sha_before="$( ksan-vm-guest-sha256 vm-src 300 "sha256sum ~/data.bin" )"

ksan-stage 'Stopping the source VM (volume quiesced)...'
ksan-vm-stop vm-src

ksan-stage 'Snapshotting the root PVC...'
ksan-vm-snapshot root-fs root-snap
ksan-wait-for-vs-to-be-bound 600 --namespace "${KUBUSAN_VM_NAMESPACE}" root-snap

ksan-stage 'Restoring a DataVolume from the snapshot...'
ksan-vm-dv root-restore ReadWriteOnce Filesystem "${KUBUSAN_VM_SIZE}" snapshot:root-snap
ksan-vm-wait-dv root-restore 900

ksan-stage 'Booting a clone VM from the restored volume...'
ksan-vm-create vm-clone root-restore
ksan-vm-start vm-clone

ksan-stage 'Verifying marker and data in the clone VM...'
marker_out="$( ksan-vm-guest-out vm-clone 300 "cat ~/marker.txt" )"
if [[ "${marker_out}" != *"${marker}"* ]]; then
    echo "marker not found in the clone VM (got: '${marker_out}')" >&2
    exit 1
fi
sha_after="$( ksan-vm-guest-sha256 vm-clone 300 "sha256sum ~/data.bin" )"
if [[ "${sha_before}" != "${sha_after}" ]]; then
    echo "clone data digest differs from snapshot source: ${sha_before} != ${sha_after}" >&2
    exit 1
fi
echo "snapshot -> restore -> clone verified: sha256 ${sha_after} identical"

ksan-vm-stop vm-clone
ksan-vm-cleanup
