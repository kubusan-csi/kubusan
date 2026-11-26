# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# shellcheck disable=SC2154  # mode and the ksan-vm-* helpers come from run.sh / tests/kubevirt/lib.sh

# VM consumer test: live migration of a VM whose root volume is an RWX
# Block DataVolume (KubeVirt live migration requires ReadWriteMany shared
# storage without the unsupported VolumeMigration/VolumesUpdateStrategy
# feature gates, so the KubuSAN NBD-based RWX consumer is the supported
# path). Asserts the LiveMigratable and StorageLiveMigratable conditions,
# runs virtctl migrate, verifies the VMI moved to the other node, the
# guest was NOT rebooted (its uptime keeps advancing), and the marker
# written before the migration is readable after it.
#
# Migration fabric: the test uses the migration network the CLUSTER is
# configured with (plain pod-network VM, no NAD created or assumed --
# the lab's migration network is configured cluster-wide).
#
# Requirements: KubeVirt + CDI, virtctl, python3-pexpect, >= 2 nodes.
# NOTE: unlike the first lab run (which restored the RWX volume from a
# snapshot), this test imports the containerdisk directly into the RWX
# DataVolume; a failure of that CDI step is a finding in its own right.
# Historical finding: issue #87 (migration transport reset at iteration 0
# with the old storage-management migration network; network since fixed
# to pod network).

ksan-supported-modes Linear Thin
ksan-requires-kubevirt
ksan-requires-nodes 2

marker="KUBUSAN-VMTEST-MIG $( date -Is )"
echo "marker: ${marker}"

ksan-stage "Preparing VM namespace \"%s\"..." "${KUBUSAN_VM_NAMESPACE}"
ksan-vm-prepare

ksan-stage 'Importing containerdisk into an RWX Block DataVolume...'
ksan-vm-dv root-rwx ReadWriteMany Block "${KUBUSAN_VM_SIZE}" import
ksan-vm-wait-dv root-rwx 600

ksan-stage 'Booting the VM...'
ksan-vm-create vm-mig root-rwx LiveMigrate
ksan-vm-start vm-mig
node_before="$( ksan-vm-node vm-mig )"
echo "running on ${node_before}"

ksan-stage 'Asserting the VMI is live-migratable (RWX consumer)...'
for condition in LiveMigratable StorageLiveMigratable; do
    if ! ksan-poll 2 120 \
        "[[ \"\$( ksan-vm-condition vm-mig '${condition}' )\" == True ]]"; then
        echo "VMI condition ${condition} is not True: '$( ksan-vm-condition vm-mig "${condition}" )'" >&2
        kubectl get virtualmachineinstance vm-mig --namespace "${KUBUSAN_VM_NAMESPACE}" \
            -o jsonpath='{.status.conditions}' >&2
        echo >&2
        exit 1
    fi
done

ksan-stage 'Writing marker before the migration...'
ksan-vm-guest vm-mig 300 \
    "echo '${marker}' > ~/mig.txt" \
    "sync"
sha_before="$( ksan-vm-guest-sha256 vm-mig 300 "sha256sum ~/mig.txt" )"
uptime_before="$( ksan-vm-guest-out vm-mig 120 "cut -d. -f1 /proc/uptime" )"
echo "uptime before migration: ${uptime_before}s"

ksan-stage 'Migrating the VM (virtctl migrate)...'
kubectl delete virtualmachineinstancemigration --all \
    --namespace "${KUBUSAN_VM_NAMESPACE}" --ignore-not-found --wait=true --timeout=60s
t0="$( date +%s )"
virtctl migrate vm-mig --namespace "${KUBUSAN_VM_NAMESPACE}"
vmim="$( kubectl get virtualmachineinstancemigration --namespace "${KUBUSAN_VM_NAMESPACE}" \
    -o "jsonpath={.items[?(@.spec.vmiName==\"vm-mig\")].metadata.name}" | tr ' ' '\n' | tail -n 1 )"
echo "migration object: ${vmim}"
if ! ksan-poll 2 300 \
    "[[ \"\$( kubectl get virtualmachineinstancemigration \"${vmim}\" --namespace '${KUBUSAN_VM_NAMESPACE}' -o jsonpath='{.status.phase}' 2> /dev/null )\" == Succeeded ]]"; then
    echo "migration ${vmim} did not reach Succeeded within 300s" >&2
    kubectl get virtualmachineinstancemigration "${vmim}" --namespace "${KUBUSAN_VM_NAMESPACE}" \
        -o yaml 2> /dev/null | sed -n '/^status:/,$p' | head -n 80 >&2 || true
    exit 1
fi
echo "migration succeeded in $(( $( date +%s ) - t0 ))s"

node_after="$( ksan-vm-node vm-mig )"
echo "running on ${node_after} (was ${node_before})"
if [[ "${node_after}" == "${node_before}" ]]; then
    echo "VM did not move to another node after live migration" >&2
    exit 1
fi

ksan-stage 'Verifying marker and guest continuity after the migration...'
marker_out="$( ksan-vm-guest-out vm-mig 300 "cat ~/mig.txt" )"
if [[ "${marker_out}" != *"${marker}"* ]]; then
    echo "marker not found after migration (got: '${marker_out}')" >&2
    exit 1
fi
sha_after="$( ksan-vm-guest-sha256 vm-mig 300 "sha256sum ~/mig.txt" )"
if [[ "${sha_before}" != "${sha_after}" ]]; then
    echo "marker digest changed across migration: ${sha_before} != ${sha_after}" >&2
    exit 1
fi
uptime_after="$( ksan-vm-guest-out vm-mig 120 "cut -d. -f1 /proc/uptime" )"
echo "uptime after migration: ${uptime_after}s (was ${uptime_before}s)"
if (( uptime_after < uptime_before )); then
    echo "guest uptime went backwards: the VM rebooted instead of migrating live" >&2
    exit 1
fi
echo "live migration verified: node ${node_before} -> ${node_after}, marker intact, guest not rebooted"

ksan-vm-stop vm-mig
ksan-vm-cleanup
