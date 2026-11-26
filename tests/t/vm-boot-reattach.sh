# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# shellcheck disable=SC2154  # mode and the ksan-vm-* helpers come from run.sh / tests/kubevirt/lib.sh

# VM consumer test (T1): boot a VM from a Filesystem-mode KubuSAN
# DataVolume, write verifiable data, stop it, and boot it again from the
# same volume: the volume must detach cleanly on stop and re-attach on the
# next start with the data bit-identical (including after a CSI
# re-attach on a fresh virt-launcher pod).
#
# Requirements: KubeVirt + CDI on the cluster; virtctl + python3-pexpect
# on the test host (ksan-requires-kubevirt skips cleanly otherwise).
# Root disk: containerdisk import via CDI (VM_CONTAINERDISK, --vm-image).
# Timings observed on bare metal: import ~15s, first boot ~10.5s, stop
# ~6s, re-attach boot ~9s; ksan-vm-start enforces the
# KUBUSAN_VM_BOOT_MAX_SECONDS budget (default 60) per start->Running
# transition.

ksan-supported-modes Linear Thin
ksan-requires-kubevirt

marker="KUBUSAN-VMTEST-T1 $( date -Is )"
echo "marker: ${marker}"

ksan-stage "Preparing VM namespace \"%s\"..." "${KUBUSAN_VM_NAMESPACE}"
ksan-vm-prepare

ksan-stage 'Importing containerdisk into an RWO Filesystem DataVolume...'
ksan-vm-dv root-fs ReadWriteOnce Filesystem "${KUBUSAN_VM_SIZE}" import
ksan-vm-wait-dv root-fs 600

ksan-stage 'Booting the VM (first attach)...'
ksan-vm-create vm-fs root-fs
ksan-vm-start vm-fs

ksan-stage 'Writing marker and 32 MiB of random data in the guest...'
ksan-vm-guest vm-fs 300 \
    "echo '${marker}' > ~/marker.txt" \
    "dd if=/dev/urandom of=\$HOME/data.bin bs=1M count=32" \
    "sync"
sha_before="$( ksan-vm-guest-sha256 vm-fs 300 "sha256sum ~/data.bin" )"
echo "digest before stop: ${sha_before}"

ksan-stage 'Stopping the VM (detach)...'
ksan-vm-stop vm-fs
ksan-wait-for-pvc-to-be-bound 60 --namespace "${KUBUSAN_VM_NAMESPACE}" root-fs

ksan-stage 'Starting again from the same volume (re-attach)...'
ksan-vm-start vm-fs

ksan-stage 'Verifying marker and data through the detach/re-attach cycle...'
marker_out="$( ksan-vm-guest-out vm-fs 300 "cat ~/marker.txt" )"
if [[ "${marker_out}" != *"${marker}"* ]]; then
    echo "marker not found in the guest after re-attach (got: '${marker_out}')" >&2
    exit 1
fi
sha_after="$( ksan-vm-guest-sha256 vm-fs 300 "sha256sum ~/data.bin" )"
if [[ "${sha_before}" != "${sha_after}" ]]; then
    echo "data digest changed across re-attach: ${sha_before} != ${sha_after}" >&2
    exit 1
fi
echo "re-attach verified: marker present, sha256 ${sha_after} identical"

# The guest booted fresh (not resumed): a stopped VM has no process state,
# and the console session above is a new login; uptime is printed for the
# record.
ksan-vm-guest-out vm-fs 120 "uptime" || true

ksan-vm-stop vm-fs
ksan-vm-cleanup
