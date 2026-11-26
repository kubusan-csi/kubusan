# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# shellcheck disable=SC2154  # mode and the ksan-vm-* helpers come from run.sh / tests/kubevirt/lib.sh

# VM consumer test (T2): Block-mode KubuSAN DataVolume as the VM root
# disk. The volumeMode: Block PVC is exposed raw to the guest (the legacy
# block device field no longer exists in the kubevirt.io/v1 API -- a plain
# disk device on a Block PVC works, including dd-level writes), so the
# test writes a marker into a fixed region of the raw device, stops and
# starts the VM, and verifies the whole region digest across the
# detach/re-attach.
#
# Requirements: KubeVirt + CDI, virtctl, python3-pexpect
# (ksan-requires-kubevirt). Timings observed on bare metal: import ~21s,
# boot ~10s, stop ~6s, re-attach ~9s; the KUBUSAN_VM_BOOT_MAX_SECONDS
# budget is enforced per boot by ksan-vm-start.

ksan-supported-modes Linear Thin
ksan-requires-kubevirt

# Raw-region marker: 8 MiB block at a 200 MiB offset of the 2 Gi root
# disk (first block device in the guest); the leading bytes carry the
# marker, the digest covers the whole region.
region_mib=200
count_mib=8
marker="KUBUSAN-VMTEST-T2 $( date -Is )"
echo "marker: ${marker} (raw region at ${region_mib} MiB)"

ksan-stage "Preparing VM namespace \"%s\"..." "${KUBUSAN_VM_NAMESPACE}"
ksan-vm-prepare

ksan-stage 'Importing containerdisk into an RWO Block DataVolume...'
ksan-vm-dv root-blk ReadWriteOnce Block "${KUBUSAN_VM_SIZE}" import
ksan-vm-wait-dv root-blk 600

ksan-stage 'Booting the VM from the Block root disk...'
ksan-vm-create vm-blk root-blk
ksan-vm-start vm-blk

ksan-stage 'Writing the marker into the raw device in the guest...'
ksan-vm-guest vm-blk 300 \
    "D=\$( lsblk -dn -o NAME | head -n 1 ); echo \"raw root disk: /dev/\$D\"; echo '${marker}' | sudo dd of=/dev/\$D bs=1M count=${count_mib} seek=${region_mib} conv=notrunc; sync"
sha_before="$( ksan-vm-guest-sha256 vm-blk 300 \
    "D=\$( lsblk -dn -o NAME | head -n 1 ); sudo dd if=/dev/\$D bs=1M count=${count_mib} skip=${region_mib} 2> /dev/null | sha256sum" )"
echo "region digest before stop: ${sha_before}"

ksan-stage 'Stopping and starting the VM (detach/re-attach of the Block volume)...'
ksan-vm-stop vm-blk
ksan-wait-for-pvc-to-be-bound 60 --namespace "${KUBUSAN_VM_NAMESPACE}" root-blk
ksan-vm-start vm-blk

ksan-stage 'Verifying the raw region marker and digest after re-attach...'
marker_out="$( ksan-vm-guest-out vm-blk 300 \
    "D=\$( lsblk -dn -o NAME | head -n 1 ); sudo dd if=/dev/\$D bs=1M count=1 skip=${region_mib} 2> /dev/null | head -c 80" )"
if [[ "${marker_out}" != *"${marker}"* ]]; then
    echo "marker not found in the raw region after re-attach (got: '${marker_out}')" >&2
    exit 1
fi
sha_after="$( ksan-vm-guest-sha256 vm-blk 300 \
    "D=\$( lsblk -dn -o NAME | head -n 1 ); sudo dd if=/dev/\$D bs=1M count=${count_mib} skip=${region_mib} 2> /dev/null | sha256sum" )"
if [[ "${sha_before}" != "${sha_after}" ]]; then
    echo "raw region digest changed across re-attach: ${sha_before} != ${sha_after}" >&2
    exit 1
fi
echo "Block mode verified: marker present, sha256 ${sha_after} identical"

ksan-vm-guest-out vm-blk 120 "uptime" || true

ksan-vm-stop vm-blk
ksan-vm-cleanup
