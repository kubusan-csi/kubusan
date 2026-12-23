# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# shellcheck disable=SC2154  # mode and the ksan-vm-* helpers come from run.sh / tests/kubevirt/lib.sh

# VM consumer test (T5): hot-plug a second KubuSAN volume into a RUNNING
# VM (blank Block DataVolume), then mkfs, mount and write through it
# inside the guest.
#
# Two hotplug paths, tried in order (the supported one depends on the
# KubeVirt version):
#   1. virtctl addvolume -- the ephemeral VMI subresource. Works while
#      the legacy HotplugVolumes feature gate is enabled (as on the
#      OCP 4 CNV lab).
#   2. Declarative VM hotplug -- KubeVirt >= v1.9 (OpenShift
#      Virtualization 5.x, CDI 4.18) removed ephemeral hotplug for
#      VMIs owned by a VM ("error adding volume, VMI <ns>/<vmi> is
#      owned by a VM", virt-api pkg/virt-api/rest/volumes.go) unless
#      the legacy gate is on; OCP 5 ships only DeclarativeHotplugVolumes
#      enabled. The supported path then adds the DataVolume to the
#      running VM as a hotpluggable volume + virtio disk (what the VM
#      addvolume API does internally); virt-controller live-attaches
#      it. On a virtctl rejection matching that message the test falls
#      back to this path; any other rejection fails as before.
#
# Requirements: KubeVirt + CDI, virtctl, python3-pexpect
# (ksan-requires-kubevirt). Lab timing: ~11s from hotplug until the
# device was visible in the guest (~5s on the declarative path);
# visibility is gated by KUBUSAN_VM_BOOT_MAX_SECONDS (reuse of the
# hot-attach budget).
# The hot-plugged virtio-scsi device name is discovered by diffing
# lsblk before/after, so no assumptions about bus naming (sda vs vdb).

ksan-supported-modes Linear Thin
ksan-requires-kubevirt

ksan-stage "Preparing VM namespace \"%s\"..." "${KUBUSAN_VM_NAMESPACE}"
ksan-vm-prepare

ksan-stage 'Importing containerdisk and booting the VM...'
ksan-vm-dv root-fs ReadWriteOnce Filesystem "${KUBUSAN_VM_SIZE}" import
ksan-vm-wait-dv root-fs 600
ksan-vm-create vm-hot root-fs
ksan-vm-start vm-hot

before_devs="$( ksan-vm-guest-out vm-hot 300 "lsblk -dn -o NAME" )"
echo "block devices before hotplug: $( echo "${before_devs}" | tr '\n' ' ')"

ksan-stage 'Creating a blank Block DataVolume for hotplug...'
ksan-vm-dv hot-blk ReadWriteOnce Block 1Gi blank
ksan-vm-wait-dv hot-blk 300

ksan-stage 'Hotplugging the volume into the running VM...'
t0="$( date +%s )"
hp_err="$( mktemp )"
# Path 1: ephemeral virtctl addvolume (legacy HotplugVolumes gate).
# Path 2 (fallback): declarative VM hotplug -- see the header note;
# KubeVirt >= v1.9 rejects path 1 for VM-owned VMIs.
hp_rc=0
virtctl addvolume vm-hot --volume-name=hot-blk \
    --namespace "${KUBUSAN_VM_NAMESPACE}" > "${hp_err}" 2>&1 || hp_rc=$?
cat "${hp_err}"
if (( hp_rc != 0 )); then
    if grep -q 'is owned by a VM' "${hp_err}"; then
        echo 'virtctl addvolume rejected (KubeVirt >= v1.9: no ephemeral' \
            'hotplug for VM-owned VMIs), using the declarative VM path...'
        kubectl patch virtualmachine vm-hot \
            --namespace "${KUBUSAN_VM_NAMESPACE}" --type=json -p '[
              {"op":"add","path":"/spec/template/spec/volumes/-",
               "value":{"name":"hot-blk",
                        "dataVolume":{"name":"hot-blk","hotpluggable":true}}},
              {"op":"add","path":"/spec/template/spec/domain/devices/disks/-",
               "value":{"name":"hot-blk","disk":{"bus":"virtio"}}}
            ]'
    else
        exit 1
    fi
fi
rm -f "${hp_err}"

new_dev=''
deadline=$(( $( date +%s ) + KUBUSAN_VM_BOOT_MAX_SECONDS ))
while (( $( date +%s ) < deadline )); do
    after_devs="$( ksan-vm-guest-out vm-hot 60 "lsblk -dn -o NAME" || true )"
    new_dev="$( comm -13 <( printf '%s\n' "${before_devs}" | sort ) \
        <( printf '%s\n' "${after_devs:-}" | sort ) | head -n 1 )"
    [[ -n "${new_dev}" ]] && break
    sleep 5
done
if [[ -z "${new_dev}" ]]; then
    echo "hotplugged volume not visible in the guest within ${KUBUSAN_VM_BOOT_MAX_SECONDS}s" >&2
    ksan-vm-guest vm-hot 60 "lsblk" >&2 || true
    exit 1
fi
echo "hotplugged /dev/${new_dev} visible after $(( $( date +%s ) - t0 ))s"

ksan-stage 'Formatting, mounting and writing through the hotplugged disk...'
out="$( ksan-vm-guest-out vm-hot 300 \
    "sudo mkfs.ext4 -q /dev/${new_dev} && sudo mkdir -p /mnt/hot && sudo mount /dev/${new_dev} /mnt/hot && echo HOTPLUG-OK | sudo tee /mnt/hot/f.txt > /dev/null && sync && sudo cat /mnt/hot/f.txt" )"
if [[ "${out}" != *"HOTPLUG-OK"* ]]; then
    echo "write/read through the hotplugged disk failed (got: '${out}')" >&2
    exit 1
fi
echo "hotplug verified: mkfs.ext4 + mount + write/read on /dev/${new_dev}"

ksan-vm-stop vm-hot
ksan-vm-cleanup
