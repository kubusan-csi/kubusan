# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# shellcheck disable=SC2154  # mode and the ksan-vm-* helpers come from run.sh / tests/kubevirt/lib.sh

# VM consumer test, infrastructure failure: kill the KubuSAN controller
# pods WHILE a snapshot operation is in flight and assert the operation
# completes once the controller pods are back (no wedged VolumeSnapshot /
# VolumeSnapshotContent), then that the restored controller still serves
# the dependent flow (restore DataVolume reaches Succeeded).
#
# Uses a Block-mode VolumeSnapshot of a VM root volume; the filesystem
# mode capture path is covered by t/vm-snapshot-restore.sh (FS snapshots
# shipped with v0.17.0-beta), so this test keeps the controller-kill
# choreography on Block.
# The controller deployment hosts the external sidecars
# (csi-snapshotter, csi-provisioner): killing it hits whichever phase the
# snapshot is in (content creation, CSI CreateSnapshot or readyToUse
# publication) - the new pods must pick the operation up from the API
# objects alone.
#
# Requirements: KubeVirt + CDI, virtctl, python3-pexpect
# (ksan-requires-kubevirt).

ksan-supported-modes Linear Thin
ksan-requires-kubevirt

marker="KUBUSAN-VMTEST-CTL $( date -Is )"
echo "marker: ${marker}"

ksan-stage "Preparing VM namespace \"%s\"..." "${KUBUSAN_VM_NAMESPACE}"
ksan-vm-prepare

ksan-stage 'Importing containerdisk, writing a raw marker, stopping the VM...'
# Thin source class regardless of the suite mode: the test snapshots
# this volume, and Linear answers Unimplemented to CreateSnapshot
# (docs/12).  The restore DV below stays on the suite class (Linear
# restores are supported full copies), so a Linear run still exercises
# the controller recovery against its own storage class.
mode=thin ksan-vm-dv root-blk ReadWriteOnce Block "${KUBUSAN_VM_SIZE}" import
ksan-vm-wait-dv root-blk 600
ksan-vm-create vm-ctl root-blk
ksan-vm-start vm-ctl
ksan-vm-guest vm-ctl 300 \
    "D=\$( lsblk -dn -o NAME | head -n 1 ); echo '${marker}' | sudo dd of=/dev/\$D bs=1M count=1 seek=200 conv=notrunc; sync"
ksan-vm-stop vm-ctl

ksan-stage 'Creating the snapshot and killing the controller mid-operation...'
ksan-vm-snapshot root-blk root-snap
sleep 2
if [[ -n "$( kubectl get volumesnapshotcontent --no-headers --ignore-not-found )" ]]; then
    echo "VolumeSnapshotContent already exists at kill time (fast snapshot path)"
else
    echo "no VolumeSnapshotContent yet at kill time (content creation is the window hit)"
fi
kubectl delete pod --namespace kubusan-system \
    --selector 'app.kubernetes.io/component=csi-controller-plugin' \
    --wait=false

ksan-stage 'Waiting for the controller deployment to be back...'
kubectl rollout status --namespace kubusan-system \
    deployment/csi-controller-plugin --timeout=300s

ksan-stage 'The snapshot must complete after the controller restart (no wedge)...'
if ! ksan-wait-for-vs-to-be-bound 600 --namespace "${KUBUSAN_VM_NAMESPACE}" root-snap; then
    echo "VolumeSnapshot root-snap never became readyToUse after the controller kill" >&2
    kubectl get volumesnapshot root-snap --namespace "${KUBUSAN_VM_NAMESPACE}" \
        -o yaml 2> /dev/null | sed -n '/^status:/,$p' >&2 || true
    kubectl get volumesnapshotcontent --no-headers --ignore-not-found >&2 || true
    exit 1
fi
echo "VolumeSnapshotContent reached readyToUse after the controller restart"

ksan-stage 'Restored controller must still serve the dependent restore flow...'
ksan-vm-dv root-restore ReadWriteOnce Block "${KUBUSAN_VM_SIZE}" snapshot:root-snap
ksan-vm-wait-dv root-restore 900

ksan-stage 'Spot-checking the restored volume data through a VM boot...'
# Distinct name: the source VM vm-ctl (on root-blk) still exists in the
# namespace (stopped); virtctl/VM objects are only removed with it.
ksan-vm-create vm-restore root-restore
ksan-vm-start vm-restore
marker_out="$( ksan-vm-guest-out vm-restore 300 \
    "D=\$( lsblk -dn -o NAME | head -n 1 ); sudo dd if=/dev/\$D bs=1M count=1 skip=200 2> /dev/null | head -c 80" )"
if [[ "${marker_out}" != *"${marker}"* ]]; then
    echo "restored volume lost the marker (got: '${marker_out}')" >&2
    exit 1
fi
echo "controller failure test verified: snapshot completed, restore works, marker intact"

ksan-vm-stop vm-restore
ksan-vm-cleanup
