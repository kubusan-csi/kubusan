# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# shellcheck disable=SC2154  # mode and the ksan-vm-* helpers come from run.sh / tests/kubevirt/lib.sh

# VM consumer test, regression for issue #224: clone a VM root volume
# whose SOURCE thin pool carries a contiguous multi-PE `_tmeta` segment
# -- the layout the pool's auto-extend produces when a golden image is
# imported -- and verify the CSI clone completes and boots with exact
# data.  The pre-activation check used to derive the metadata-image
# length from a "(peStart-peEnd)" range in `lvs --segments -o devices`,
# which LVM 2.03.33-RHEL9 only prints for the FIRST PE of a segment:
# an 8 MiB `_tmeta` was read as 4 MiB, thin_check then failed on its
# own truncated image ("mapping top-level: node error") and the node
# controller looped in REFUSING ACTIVATION -- the clone blob was never
# created and the DataVolume hung in CSICloneInProgress forever.
#
# Deterministic reproduction instead of gambling on auto-extend timing:
# grow the source volume's POOL metadata out-of-band with `lvextend
# --poolmetadatasize` (same operation the auto-extend performs; the
# driver names each volume's thin pool after its PV, pvc-<uid>, and
# the thin volume inside it thin-pvc-<uid>) and
# assert the `_tmeta` really spans at least two physical extents in one
# segment before cloning.
#
# Requirements: KubeVirt + CDI, virtctl, python3-pexpect
# (ksan-requires-kubevirt).

ksan-supported-modes Thin
ksan-requires-kubevirt

marker="KUBUSAN-VMTEST-METAEXT $( date -Is )"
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

ksan-stage 'Growing the source pool metadata across several PEs (issue #224 layout)...'
vg="$( kubectl get storageclass "kubusan-${mode}" -o jsonpath='{.parameters.lvmVolumeGroup}' )"
pv_name="$( kubectl get persistentvolumeclaim root-fs \
    --namespace "${KUBUSAN_VM_NAMESPACE}" -o jsonpath='{.spec.volumeName}' )"
[[ -n "${vg}" && -n "${pv_name}" ]] || {
    echo "could not resolve source pool (vg='${vg}' pv='${pv_name}')" >&2
    exit 1
}
# One host LVM access point is enough: the shared VG's metadata (and the
# thin pool LV) are visible from every node through lvmlockd.
node="$( kubectl get nodes -o name | sed 's|^node/||' | sed -n 1p )"
pod="$( ksan-node-controller-manager-pod "${node}" )"
[[ -n "${pod}" ]] || {
    echo "no node-controller pod on node ${node} for host LVM access" >&2
    exit 1
}
# Same out-of-band access recipe as t/vm-migration-trio-integrity.sh:
# the nsenter perspective has use_lvmlockd = 0 in lvm.conf and needs
# both the explicit config and the devices file of the shared VG.
layout="$( kubectl exec --namespace kubusan-system "${pod}" -- \
    nsenter --target 1 --all sh -c "
lvm lvextend --config 'global { use_lvmlockd = 1 }' --devicesfile ${vg} \
    --poolmetadatasize +16M ${vg}/${pv_name} 2>&1
echo \"EXTEND-RC=\$?\"
lvm lvs -a --segments -o segtype,seg_size --nosuffix --units b --noheadings \
    ${vg}/${pv_name}_tmeta 2>&1 | awk '{print \"SEG\", \$2}'
lvm vgs -o extent_size --nosuffix --units b --noheadings ${vg} 2>&1 | awk '{print \"EXT\", \$1}'
" 2>&1 )"
echo "${layout}"
[[ "${layout}" == *"EXTEND-RC=0"* ]] || {
    echo "lvextend --poolmetadatasize on ${vg}/${pv_name} failed" >&2
    exit 1
}
extent="$( printf '%s\n' "${layout}" | awk '$1 == "EXT" { print $2; exit }' )"
# The regression precondition: at least one _tmeta segment must span
# 2+ PEs in one allocation. If the allocator fragmented the extension
# into single-PE segments (old parser: correct length per segment,
# bug not exercised), the test says so instead of passing vacuously.
span="$( printf '%s\n' "${layout}" \
    | awk -v ext="${extent:-0}" '$1 == "SEG" && ext > 0 && $2 + 0 >= 2 * ext { n++ } END { print n + 0 }' )"
if [[ "${span}" -lt 1 ]]; then
    echo "no _tmeta segment spans >= 2 PEs (extent ${extent}); #224 layout not reproduced" >&2
    exit 1
fi
echo "_tmeta now spans >= 2 PEs in at least one segment (${span} segment(s))"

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
# With the #224 regression this never binds: the node controller keeps
# refusing to activate the source pool, the clone blob is never created
# and the external provisioner retries CreateVolume until its deadline.
ksan-wait-for-pvc-to-be-bound 300 --namespace "${KUBUSAN_VM_NAMESPACE}" root-clone

ksan-stage 'Checking node-controller logs stayed free of REFUSING ACTIVATION...'
for node in $( kubectl get nodes -o name | sed 's|^node/||' ); do
    pod="$( ksan-node-controller-manager-pod "${node}" )"
    [[ -n "${pod}" ]] || continue
    n="$( kubectl logs --namespace kubusan-system "${pod}" --container manager \
        --since=600s 2> /dev/null | grep -c 'REFUSING ACTIVATION' || true )"
    if [[ "${n}" != "0" ]]; then
        echo "node-controller on ${node} logged ${n} REFUSING ACTIVATION lines" >&2
        exit 1
    fi
done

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
echo "multi-PE _tmeta clone verified: sha256 ${sha_after} identical"

ksan-vm-stop vm-clone
ksan-vm-cleanup
