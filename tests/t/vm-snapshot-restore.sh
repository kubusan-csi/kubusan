# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# shellcheck disable=SC2154  # mode and the ksan-vm-* helpers come from run.sh / tests/kubevirt/lib.sh

# VM consumer test: Filesystem-mode VolumeSnapshot of a VM root
# DataVolume's PVC -> restore DataVolume from the snapshot -> clone VM
# boots from the restore and sees the exact marker and data (VM
# semantics of the pod-level t/snapshot.sh flow).
#
# FEATURE GATE: filesystem-mode volume snapshots are NOT implemented by
# KubuSAN (the CSI driver answers "Unimplemented: filesystem snapshots
# not implemented yet", issue #85), while FS mode is the default for OpenShift
# VM disks -- so this is the test that starts failing meaningfully the
# moment the feature ships. Declare it available with
# KUBUSAN_FEATURE_FS_SNAPSHOTS=1 (or --feature fs-snapshots); until then
# this test SKIPs and tests/t/vm-snapshot-restore-block.sh covers the
# snapshot -> restore -> clone VM flow through Block mode.
#
# Requirements: KubeVirt + CDI, virtctl, python3-pexpect
# (ksan-requires-kubevirt). Lab timings for the block-mode equivalent:
# snapshot ready in ~3s, restore ~14s.

ksan-supported-modes Linear Thin
ksan-requires-kubevirt
ksan-requires-fs-snapshots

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
