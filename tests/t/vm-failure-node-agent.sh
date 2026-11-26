# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# shellcheck disable=SC2154  # mode and the ksan-vm-* helpers come from run.sh / tests/kubevirt/lib.sh

# VM consumer test, infrastructure failure: kill the KubuSAN node plugin
# (DaemonSet pod) ON THE NODE where a running VM's volume is attached,
# while the VM keeps using the volume.
#
# Asserts the already-established mount is unaffected by the agent
# restart: the VMI must stay Running throughout, guest I/O (file write +
# sync) must keep working while the pod is gone and right after it is
# Ready again, and a full stop -> start cycle afterwards must re-attach
# cleanly (the restarted node agent handles a fresh NodePublish for the
# same volume without leftovers).
#
# Requirements: KubeVirt + CDI, virtctl, python3-pexpect
# (ksan-requires-kubevirt).

ksan-supported-modes Linear Thin
ksan-requires-kubevirt

marker="KUBUSAN-VMTEST-NA $( date -Is )"
echo "marker: ${marker}"

ksan-stage "Preparing VM namespace \"%s\"..." "${KUBUSAN_VM_NAMESPACE}"
ksan-vm-prepare

ksan-stage 'Importing containerdisk and booting the VM...'
ksan-vm-dv root-fs ReadWriteOnce Filesystem "${KUBUSAN_VM_SIZE}" import
ksan-vm-wait-dv root-fs 600
ksan-vm-create vm-na root-fs
ksan-vm-start vm-na
vm_node="$( ksan-vm-node vm-na )"
echo "VM runs on ${vm_node}"

ksan-stage 'Writing the reference marker...'
ksan-vm-guest vm-na 300 \
    "echo '${marker}' > ~/marker.txt" \
    "sync"

agent="$( kubectl get pod --namespace kubusan-system \
    --selector 'app.kubernetes.io/component=csi-node-plugin' \
    --field-selector "spec.nodeName=${vm_node}" \
    --output jsonpath='{.items[0].metadata.name}' )"
if [[ -z "${agent}" ]]; then
    echo "no KubuSAN node plugin pod found on ${vm_node}" >&2
    exit 1
fi

ksan-stage "Killing the KubuSAN node plugin pod \"%s\" on the VM node..." "${agent}"
kubectl delete pod --namespace kubusan-system "${agent}" --wait=false

ksan-stage 'VMI must stay Running for 30s while the node agent is gone...'
for _ in 1 2 3 4 5 6; do
    sleep 5
    phase="$( ksan-vm-phase vm-na )"
    if [[ "${phase}" != Running ]]; then
        echo "VMI left the Running phase (phase: ${phase:-gone}) while the node plugin was killed" >&2
        exit 1
    fi
done
echo "VMI still Running after 30s without the node plugin"

ksan-stage 'Guest I/O must keep working (volume already attached)...'
io_out="$( ksan-vm-guest-out vm-na 120 \
    "echo io-during-agent-restart > ~/io1.txt; sync; cat ~/io1.txt" )"
if [[ "${io_out}" != *"io-during-agent-restart"* ]]; then
    echo "guest write/read failed while the node plugin was down (got: '${io_out}')" >&2
    exit 1
fi

ksan-vm-wait-node-agent-ready "${vm_node}" 180 "${agent}"

ksan-stage 'Guest I/O must also work right after the node agent is Ready again...'
ksan-vm-guest vm-na 300 \
    "echo io-after-agent-ready > ~/io2.txt" \
    "sync"
io_out="$( ksan-vm-guest-out vm-na 120 "cat ~/marker.txt" )"
if [[ "${io_out}" != *"${marker}"* ]]; then
    echo "reference marker lost after the node plugin restart (got: '${io_out}')" >&2
    exit 1
fi

ksan-stage 'Stop and start again: re-attach through the restarted node agent...'
ksan-vm-stop vm-na
ksan-vm-start vm-na
io_out="$( ksan-vm-guest-out vm-na 300 "cat ~/marker.txt ~/io1.txt ~/io2.txt" )"
if [[ "${io_out}" != *"${marker}"* || "${io_out}" != *"io-during-agent-restart"* ||
      "${io_out}" != *"io-after-agent-ready"* ]]; then
    echo "data incomplete after re-attach (got: '${io_out}')" >&2
    exit 1
fi
echo "node-agent failure test verified: I/O survived, re-attach clean"

ksan-vm-stop vm-na
ksan-vm-cleanup
