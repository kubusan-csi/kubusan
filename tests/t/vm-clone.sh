# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# shellcheck disable=SC2154  # mode and the ksan-vm-* helpers come from run.sh / tests/kubevirt/lib.sh

# VM consumer test: clone a VM root volume WITHOUT a snapshot -- a plain
# PVC whose VolumeContentSource (spec.dataSource) is the source PVC
# (CSI volume cloning) -- and boot a fresh VM from the clone with the
# exact data. This is the flow CDI's "clone DataVolume" and OpenShift's
# "clone VM" features build on for the no-snapshot case.
#
# Filesystem mode from the VM consumer's perspective; the pod-level
# equivalent (volume independence byte checks) is t/clone.sh, this test
# adds that a cloned FS volume yields a bootable VM with the guest's
# marker intact.
#
# Requirements: KubeVirt + CDI, virtctl, python3-pexpect
# (ksan-requires-kubevirt).

# Thin only: a Linear volume cannot serve as clone source at all
# (InvalidArgument at creation, docs/12), and the clone target here is
# a Filesystem PVC -- Linear volumes from a clone source are Block-only
# (docs/12).  Forcing only the source (as t/clone.sh does) would still
# leave the target unsupported on Linear, so declare Thin and let a
# Linear suite run skip cleanly.
ksan-supported-modes Thin
ksan-requires-kubevirt

marker="KUBUSAN-VMTEST-CLONE $( date -Is )"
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

ksan-stage 'Cloning the root volume via PVC dataSource (no snapshot)...'
kubectl create --namespace "${KUBUSAN_VM_NAMESPACE}" -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: root-clone
spec:
  storageClassName: kubusan-$mode
  accessModes:
    - ReadWriteOnce
  volumeMode: Filesystem
  resources:
    requests:
      storage: ${KUBUSAN_VM_SIZE}
  dataSource:
    kind: PersistentVolumeClaim
    name: root-fs
EOF
ksan-wait-for-pvc-to-be-bound 300 --namespace "${KUBUSAN_VM_NAMESPACE}" root-clone

ksan-stage 'Booting a fresh VM from the cloned volume...'
ksan-vm-create vm-clone root-clone
ksan-vm-start vm-clone

ksan-stage 'Verifying marker and data in the clone VM...'
marker_out="$( ksan-vm-guest-out vm-clone 300 "cat ~/marker.txt" )"
if [[ "${marker_out}" != *"${marker}"* ]]; then
    echo "marker not found in the clone VM (got: '${marker_out}')" >&2
    exit 1
fi
sha_after="$( ksan-vm-guest-sha256 vm-clone 300 "sha256sum ~/data.bin" )"
if [[ "${sha_before}" != "${sha_after}" ]]; then
    echo "clone data digest differs from source: ${sha_before} != ${sha_after}" >&2
    exit 1
fi
echo "PVC-clone VM verified: sha256 ${sha_after} identical"

ksan-vm-stop vm-clone
ksan-vm-cleanup
