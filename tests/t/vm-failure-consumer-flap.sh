# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# shellcheck disable=SC2154  # mode and the ksan-vm-* helpers come from run.sh / tests/kubevirt/lib.sh

# VM consumer test (stretch), infrastructure failure: RWX volume consumer
# state must converge when VMs take the volume from each other in
# stop/start cycles on >= 2 nodes - the virt-launcher pod of VM A on one
# node unmounts/detaches while VM B attaches on (probably) another node,
# and so on. Every attach must produce a mount with the data written by
# the previous holder (no stale device serving outdated content), and
# every detach must leave no consumer behind (the final PVC/namespace
# teardown must complete without wedged volumes; the harness leak check
# covers the CSI side).
#
# Ties into the #73/#86 family (NBD consumer bookkeeping for RWX).
#
# Requirements: KubeVirt + CDI, virtctl, python3-pexpect, >= 2 nodes
# (single-node RWX attaches locally and would not exercise the NBD
# consumer path).

ksan-supported-modes Linear Thin
ksan-requires-kubevirt
ksan-requires-nodes 2

ksan-stage "Preparing VM namespace \"%s\"..." "${KUBUSAN_VM_NAMESPACE}"
ksan-vm-prepare

ksan-stage 'Importing containerdisk into an RWX Block DataVolume...'
ksan-vm-dv root-rwx ReadWriteMany Block "${KUBUSAN_VM_SIZE}" import
ksan-vm-wait-dv root-rwx 600

ksan-vm-create vm-a root-rwx
ksan-vm-create vm-b root-rwx

# Hand the volume around A -> B -> A -> B. Each holder reads the marker
# written by its predecessor (must match) and rewrites it with its own
# identity + a fresh 8 MiB file (fresh data must be visible to the next
# holder).
expected='BOOTMARK'
ksan-stage 'Cycle 1: VM A boots the volume and writes its marker...'
ksan-vm-start vm-a
echo "cycle 1 holder A on $( ksan-vm-node vm-a )"
ksan-vm-guest vm-a 300 \
    "echo 'writer=vm-a $( date -Is )' > ~/flap.txt" \
    "dd if=/dev/urandom of=\$HOME/flap.bin bs=1M count=8" \
    "sync"
expected='writer=vm-a'
sha_a="$( ksan-vm-guest-sha256 vm-a 300 "sha256sum ~/flap.bin" )"
ksan-vm-stop vm-a

ksan-stage 'Cycle 2: VM B takes over, sees A data, writes its own...'
ksan-vm-start vm-b
echo "cycle 2 holder B on $( ksan-vm-node vm-b )"
out="$( ksan-vm-guest-out vm-b 300 "cat ~/flap.txt" )"
if [[ "${out}" != *"${expected}"* ]]; then
    echo "VM B did not see the data of the previous holder (got: '${out}')" >&2
    exit 1
fi
sha_seen="$( ksan-vm-guest-sha256 vm-b 300 "sha256sum ~/flap.bin" )"
if [[ "${sha_seen}" != "${sha_a}" ]]; then
    echo "stale or corrupt RWX data on handoff: ${sha_a} != ${sha_seen}" >&2
    exit 1
fi
ksan-vm-guest vm-b 300 \
    "echo 'writer=vm-b $( date -Is )' > ~/flap.txt" \
    "sync"
expected='writer=vm-b'
ksan-vm-stop vm-b

ksan-stage 'Cycle 3: back to VM A...'
ksan-vm-start vm-a
echo "cycle 3 holder A on $( ksan-vm-node vm-a )"
out="$( ksan-vm-guest-out vm-a 300 "cat ~/flap.txt" )"
if [[ "${out}" != *"${expected}"* ]]; then
    echo "VM A did not see the data of the previous holder (got: '${out}')" >&2
    exit 1
fi
ksan-vm-guest vm-a 300 \
    "echo 'writer=vm-a2 $( date -Is )' > ~/flap.txt" \
    "sync"
expected='writer=vm-a2'
ksan-vm-stop vm-a

ksan-stage 'Cycle 4: back to VM B (convergence after 4 consumer generations)...'
ksan-vm-start vm-b
echo "cycle 4 holder B on $( ksan-vm-node vm-b )"
out="$( ksan-vm-guest-out vm-b 300 "cat ~/flap.txt" )"
if [[ "${out}" != *"${expected}"* ]]; then
    echo "VM B did not see the data of the previous holder (got: '${out}')" >&2
    exit 1
fi
ksan-vm-stop vm-b

ksan-stage 'Tearing down the namespace: consumers must release without wedging...'
ksan-vm-cleanup
echo "RWX consumer flap verified: 4 handoffs converged, teardown clean"
