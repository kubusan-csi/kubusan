# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# shellcheck disable=SC2154  # mode and the ksan-vm-* helpers come from run.sh / tests/kubevirt/lib.sh

# VM consumer test: Block-mode VolumeSnapshot of a VM root DataVolume's
# PVC -> restore DataVolume from the snapshot -> clone VM boots from the
# restore and sees the exact raw-device marker (T3 semantics through
# Block mode).
#
# This is the Block-mode twin of tests/t/vm-snapshot-restore.sh
# (Filesystem mode; both ship since v0.17.0-beta): LVM snapshots of
# Block volumes are instant (lab: ready in ~3s,
# restore ~14s, bit-exact), and the restore additionally covers the
# CDI DV-from-snapshot path (NOTE: this CDI rejects
# spec.source.snapshot.volumeSnapshotKind and requires the namespace --
# handled in tests/kubevirt/lib.sh).
#
# Requirements: KubeVirt + CDI, virtctl, python3-pexpect
# (ksan-requires-kubevirt).

ksan-supported-modes Linear Thin
ksan-requires-kubevirt

region_mib=200
count_mib=8
marker="KUBUSAN-VMTEST-T3B $( date -Is )"
echo "marker: ${marker} (raw region at ${region_mib} MiB)"

ksan-stage "Preparing VM namespace \"%s\"..." "${KUBUSAN_VM_NAMESPACE}"
ksan-vm-prepare

ksan-stage 'Importing containerdisk into an RWO Block DataVolume...'
# The snapshot source must live on a Thin class (Linear answers
# Unimplemented to CreateSnapshot, docs/12); the restore DV below stays
# on the suite class -- restoring a thin snapshot into a Linear volume
# is a supported full copy (docs/12), which a Linear run exercises.
mode=thin ksan-vm-dv root-blk ReadWriteOnce Block "${KUBUSAN_VM_SIZE}" import
ksan-vm-wait-dv root-blk 600

ksan-stage 'Booting the source VM and writing the raw marker...'
ksan-vm-create vm-src root-blk
ksan-vm-start vm-src
ksan-vm-guest vm-src 300 \
    "D=\$( lsblk -dn -o NAME | head -n 1 ); echo '${marker}' | sudo dd of=/dev/\$D bs=1M count=${count_mib} seek=${region_mib} conv=notrunc; sync"
sha_before="$( ksan-vm-guest-sha256 vm-src 300 \
    "D=\$( lsblk -dn -o NAME | head -n 1 ); sudo dd if=/dev/\$D bs=1M count=${count_mib} skip=${region_mib} 2> /dev/null | sha256sum" )"

ksan-stage 'Stopping the source VM (volume quiesced)...'
ksan-vm-stop vm-src

ksan-stage 'Snapshotting the Block root PVC...'
ksan-vm-snapshot root-blk root-snap
ksan-wait-for-vs-to-be-bound 600 --namespace "${KUBUSAN_VM_NAMESPACE}" root-snap

ksan-stage 'Restoring a Block DataVolume from the snapshot...'
ksan-vm-dv root-restore ReadWriteOnce Block "${KUBUSAN_VM_SIZE}" snapshot:root-snap
ksan-vm-wait-dv root-restore 900

ksan-stage 'Booting a clone VM from the restored Block volume...'
ksan-vm-create vm-clone root-restore
ksan-vm-start vm-clone

ksan-stage 'Verifying the raw marker and digest in the clone VM...'
marker_out="$( ksan-vm-guest-out vm-clone 300 \
    "D=\$( lsblk -dn -o NAME | head -n 1 ); sudo dd if=/dev/\$D bs=1M count=1 skip=${region_mib} 2> /dev/null | head -c 80" )"
if [[ "${marker_out}" != *"${marker}"* ]]; then
    echo "marker not found in the clone VM raw region (got: '${marker_out}')" >&2
    exit 1
fi
sha_after="$( ksan-vm-guest-sha256 vm-clone 300 \
    "D=\$( lsblk -dn -o NAME | head -n 1 ); sudo dd if=/dev/\$D bs=1M count=${count_mib} skip=${region_mib} 2> /dev/null | sha256sum" )"
if [[ "${sha_before}" != "${sha_after}" ]]; then
    echo "clone raw region digest differs from snapshot source: ${sha_before} != ${sha_after}" >&2
    exit 1
fi
echo "snapshot -> restore -> clone (Block) verified: sha256 ${sha_after} identical"

ksan-vm-stop vm-clone
ksan-vm-cleanup
