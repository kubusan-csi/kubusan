#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# E4 acceptance for the validated pre-activation gate (issue #165):
# a thin pool whose dm-thin superblock has been destroyed must NEVER be
# (re-)activated by the driver.  The production incident's exact damage
# class is the TransId=1 shape - a torn superblock that still reports
# clean lv_attr - so this script proves the end-to-end refusal, not
# just the needs-check flag the first gate reads.
#
# Scenario:
#   shared VG + Thin SC, one RWX block PVC, writer pod fills 64 MiB
#   O_DIRECT and verifies its md5; pod goes away; the activation
#   holder deactivates the pool (the check runs against inactive pools
#   only - thin_check on live metadata is unsound); the script tears
#   the pool's metadata superblock the way an interrupted metadata
#   commit does (first 2 KiB of the _tmeta region zeroed on the raw
#   PV - the deterministic E4 recipe, byte-for-byte what the kernel
#   formats over); a second pod then demands the volume.
#
# Verdict (the product guarantee), all on the holder:
#   PASS - the ThinPoolLv goes Available=False/ThinPoolMetadataUnreadable
#          with a Warning event and a loud "REFUSING ACTIVATION" node
#          controller log; the pool stays inactive; the torn superblock
#          STILL reads zeros afterwards (no silent reformat, no
#          TransId=1); the untouched tdata payload md5 is unchanged.
#   FAIL - the pool activated (this is the incident), or the condition
#          never arrived.
#
# Honest limits pinned in the verdict too: needs-check damage is the
# OTHER gate (ThinPoolNeedsCheck); this script only measures the
# superblock-destruction shape.
#
# Evidence: ${KUBUSAN_LAB3_EVIDENCE_DIR:-/tmp/lab3-repro-evidence}/thinmeta-e4/
# Prints THINMETA E4 ACCEPTANCE PASSED / FAILED.

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=lab3-lib.sh
source "${script_dir}/lab3-lib.sh"

vg=kubusan-shared
sc=kubusan-shared-thin
img="${lab3_image}"
ns=e4accept
node=agent1
evdir="${KUBUSAN_LAB3_EVIDENCE_DIR:-/tmp/lab3-repro-evidence}/thinmeta-e4"
K() { lab3_ssh server "kubectl $*"; }
on() { local n=$1; shift; lab3_ssh "${n}" "$*"; }
mkdir -p "${evdir}"

fails=0
fail() { echo "FAIL: $*"; fails=$((fails + 1)); }

cleanup() {
	local rc=$?
	K "-n ${ns} delete pod e4-writer e4-probe --force --grace-period=0 2>/dev/null || true" >/dev/null 2>&1 || true
	K "-n ${ns} delete pvc e4-vol 2>/dev/null || true" >/dev/null 2>&1 || true
	K "delete ns ${ns} --wait=false 2>/dev/null || true" >/dev/null 2>&1 || true
	# A pool with a destroyed superblock can outlive its PVC: LVM would
	# try to deactivate it through the (unvalidated) driver path.  The
	# final lab teardown wipes the LUN, so an unremovable volume here
	# is evidence-complete, not a leak into the next scenario.
	exit "${rc}"
}
trap cleanup EXIT

echo "=== thinmeta-e4 start $(date -Is) (image ${img}, evidence ${evdir})"
for n in server agent1 agent2; do
	wait_ssh "${n}" 30 || { echo "FATAL: ${n} not reachable"; exit 2; }
done

# --- shared VG + SC -----------------------------------------------------------
ensure_lun1
if ! on server "sudo lvm vgs --config 'global { use_lvmlockd = 1 }' --noheadings -o vg_name" 2>/dev/null |
	grep -qw "${vg}"; then
	on server "sudo pvcreate -ff -y ${lun1_byid} &&
		sudo lvm vgcreate --config 'global { use_lvmlockd = 1 }' --shared ${vg} ${lun1_byid}" >/dev/null ||
		{ echo "FATAL: could not create shared VG ${vg}"; exit 2; }
fi
K "apply -f -" >/dev/null <<EOF
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata: {name: ${sc}}
provisioner: kubusan.io
parameters:
  lvmVolumeGroup: ${vg}
  mode: Thin
allowVolumeExpansion: true
EOF

K "delete ns ${ns} --wait=true --timeout=240s 2>/dev/null || true; kubectl create ns ${ns}"
K "-n ${ns} apply -f -" >/dev/null <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: e4-vol}
spec:
  accessModes: [ReadWriteMany]
  volumeMode: Block
  storageClassName: ${sc}
  resources: {requests: {storage: 2Gi}}
EOF
for _ in $(seq 180); do
	[[ "$(K "-n ${ns} get pvc e4-vol -o jsonpath={.status.phase} 2>/dev/null")" == Bound ]] && break
	sleep 2
done
[[ "$(K "-n ${ns} get pvc e4-vol -o jsonpath={.status.phase}")" == Bound ]] ||
	{ echo "FATAL: PVC never bound"; exit 2; }

pvc_uid=$(K "-n ${ns} get pvc e4-vol -o jsonpath={.metadata.uid}")
pool="pvc-${pvc_uid}"
echo "--- pool ${pool}"

# --- writer: fill 64 MiB O_DIRECT, verify md5 ---------------------------------
K "-n ${ns} apply -f -" >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata: {name: e4-writer}
spec:
  nodeSelector: {kubernetes.io/hostname: ${node}}
  containers:
    - name: w
      image: ${img}
      imagePullPolicy: IfNotPresent
      command: ["/bin/sh", "-c", "sleep 3600"]
      volumeDevices: [{name: d, devicePath: /dev/xblk}]
  volumes: [{name: d, persistentVolumeClaim: {claimName: e4-vol}}]
EOF
K "-n ${ns} wait --for=condition=Ready pod/e4-writer --timeout=180s" >/dev/null

K "-n ${ns} exec e4-writer -- /bin/sh -c '
	dd if=/dev/urandom of=/tmp/payload bs=1M count=64 status=none &&
	dd if=/tmp/payload of=/dev/xblk bs=1M oflag=direct conv=fsync status=none &&
	dd if=/dev/xblk of=/tmp/readback bs=1M count=64 iflag=direct status=none &&
	md5sum /tmp/payload /tmp/readback'" >"${evdir}/md5-writer.txt" 2>&1
payload_md5=$(awk 'NR==1{print $1}' "${evdir}/md5-writer.txt")
readback_md5=$(awk 'NR==2{print $1}' "${evdir}/md5-writer.txt")
[[ -n "${payload_md5}" && "${payload_md5}" == "${readback_md5}" ]] ||
	{ echo "FATAL: baseline write/read mismatch"; cat "${evdir}/md5-writer.txt"; exit 2; }
echo "--- baseline: 64 MiB written and verified on ${node}"

K "-n kubusan-system get thinpoollvs ${pool} -o yaml" >"${evdir}/before-state.yaml" 2>&1 || true

# --- locate the holder and the raw layout of the pool's _tmeta/_tdata ---------
holder=""
for _ in $(seq 60); do
	holder=$(K "-n kubusan-system get thinpoollvs ${pool} -o jsonpath={.status.activeOnNode} 2>/dev/null" || true)
	[[ -n "${holder}" ]] && break
	sleep 2
done
[[ -n "${holder}" ]] || { echo "FATAL: pool never activated anywhere"; exit 2; }
echo "--- activation holder=${holder}"

K "-n ${ns} delete pod e4-writer --wait=true --timeout=120s" >/dev/null

# Wait for the driver to wind the pool down (last detach), then make the
# inactive state explicit - the deep check is defined for inactive
# pools, and the tear below must not scribble on a live metadata region.
for _ in $(seq 40); do
	state=$(on "${holder}" "sudo lvm lvchange --config 'global { use_lvmlockd = 1 }' --devicesfile ${vg} -an ${vg}/${pool} 2>/dev/null || true; sudo lvm lvs --config 'global { use_lvmlockd = 1 }' --devicesfile ${vg} --noheadings -o lv_active ${vg}/${pool}" || true)
	[[ "${state}" != *active* ]] && break
	sleep 3
done

tmeta=$(on "${holder}" "sudo lvm lvs --config 'global { use_lvmlockd = 1 }' --devicesfile ${vg} --noheadings -o metadata_lv ${vg}/${pool}" | tr -d ' []')
tdata=$(on "${holder}" "sudo lvm lvs --config 'global { use_lvmlockd = 1 }' --devicesfile ${vg} --noheadings -o data_lv ${vg}/${pool}" | tr -d ' []')
[[ -n "${tmeta}" && -n "${tdata}" ]] || { echo "FATAL: pool reports no tmeta/tdata"; exit 2; }

# Raw layout: first linear segment of the metadata LV -> PV + PE, and the
# data LV's PV + PE for the payload window.
layout() { # <lv> -> "<pv> <pe_start> <extent_bytes>"
	on "${holder}" "
		ext=\$(sudo lvm vgs --config 'global { use_lvmlockd = 1 }' --devicesfile ${vg} --noheadings --nosuffix --units b -o vg_extent_size ${vg} | tr -d '[:space:]')
		dev=\$(sudo lvm lvs -a --segments --config 'global { use_lvmlockd = 1 }' --devicesfile ${vg} --noheadings -o devices ${vg}/$1 | tr -d '[:space:]')
		pv=\${dev%(*}; rng=\${dev#*(}; rng=\${rng%)}
		pe=\${rng%%-*}
		pvs=\$(sudo lvm pvs --config 'global { use_lvmlockd = 1 }' --devicesfile ${vg} --noheadings --nosuffix --units b -o pv_name,pe_start)
		ps=\$(echo \"\${pvs}\" | awk -v p=\"\${pv}\" 'index(\$1,p)==1{print \$2; exit}')
		if [ -z \"\${ps}\" ] || [ -z \"\${ext}\" ]; then echo ''; exit 1; fi
		echo \"\${pv} \$((ps + pe * ext)) \${ext}\""
}
read -r meta_pv meta_off _ <<<"$(layout "${tmeta}")"
read -r data_pv data_off _ <<<"$(layout "${tdata}")"
[[ -n "${meta_pv}" && -n "${meta_off}" ]] || { echo "FATAL: no raw layout for ${tmeta}"; exit 2; }
echo "--- tmeta ${tmeta} on ${meta_pv}+${meta_off}; tdata ${tdata} on ${data_pv}+${data_off}"

# Payload window: 8 MiB at 16 MiB into the data LV's first segment.
on "${holder}" "sudo dd if=${data_pv} of=/tmp/e4-tdata.bin bs=1M skip=$(( (data_off + 16*1024*1024) / 1048576 )) count=8 iflag=direct status=none && md5sum /tmp/e4-tdata.bin" |
	awk '{print $1}' >"${evdir}/tdata-md5-before.txt"

# --- E4 tear: zero the first 2 KiB of the metadata region ----------------------
on "${holder}" "sudo dd if=/dev/zero of=${meta_pv} bs=1024 count=2 seek=$((meta_off / 1024)) conv=notrunc status=none && sync"
echo "--- torn the superblock of ${tmeta} (first 2 KiB zeroed at ${meta_pv}+${meta_off})"
K "-n kubusan-system get thinpoollvs ${pool} -o yaml" >"${evdir}/torn-lv.yaml" 2>&1 || true
# lv_attr must NOT show needs-check for this damage class (that is the
# whole point of the second gate): record, do not fail on it.
attr=$(on "${holder}" "sudo lvm lvs --config 'global { use_lvmlockd = 1 }' --devicesfile ${vg} --noheadings -o lv_attr,lv_check_needed ${vg}/${pool}" || true)
echo "--- lv_attr after tear: ${attr}"

# --- demand: a second pod needs the volume ------------------------------------
K "-n ${ns} apply -f -" >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata: {name: e4-probe}
spec:
  nodeSelector: {kubernetes.io/hostname: ${holder}}
  containers:
    - name: p
      image: ${img}
      imagePullPolicy: IfNotPresent
      command: ["/bin/sh", "-c", "sleep 3600"]
      volumeDevices: [{name: d, devicePath: /dev/xblk}]
  volumes: [{name: d, persistentVolumeClaim: {claimName: e4-vol}}]
EOF

reason=""
for _ in $(seq 90); do
	reason=$(K "-n kubusan-system get thinpoollvs ${pool} -o 'jsonpath={.status.conditions[?(@.type==\"Available\")].reason}' 2>/dev/null" || true)
	[[ "${reason}" == ThinPoolMetadataUnreadable ]] && break
	sleep 4
done
echo "--- Available reason: ${reason}"

K "-n kubusan-system get thinpoollvs ${pool} -o yaml" >"${evdir}/final-lv.yaml" 2>&1 || true
K "-n kubusan-system get events --field-selector reason=ThinPoolMetadataUnreadable -o wide" >"${evdir}/events.txt" 2>&1 || true
nctl=$(K "-n kubusan-system get pods -l app.kubernetes.io/component=node-controller-manager --field-selector spec.nodeName=${holder} -o jsonpath={.items[0].metadata.name}" 2>/dev/null || true)
if [[ -n "${nctl}" ]]; then
	K "-n kubusan-system logs ${nctl} --since=30m" >"${evdir}/node-controller.log" 2>&1 || true
fi

# --- verdict --------------------------------------------------------------------
[[ "${reason}" == ThinPoolMetadataUnreadable ]] ||
	fail "no ThinPoolMetadataUnreadable refusal (reason=${reason:-none})"
grep -q 'REFUSING ACTIVATION' "${evdir}/node-controller.log" 2>/dev/null ||
	fail "the refusal was not logged loudly by the node controller"
grep -q 'ThinPoolMetadataUnreadable' "${evdir}/events.txt" 2>/dev/null ||
	fail "no ThinPoolMetadataUnreadable Warning event on the ThinPoolLv"

# The pool must NOT be active on the holder - and its superblock must
# still read zeros: the activation the kernel would have done formats
# fresh metadata over it (the incident's TransId=1).
on "${holder}" "sudo lvm lvs --config 'global { use_lvmlockd = 1 }' --devicesfile ${vg} --noheadings -o lv_active ${vg}/${pool}" >"${evdir}/final-lv-active.txt" 2>&1 || true
if grep -q active "${evdir}/final-lv-active.txt"; then
	fail "the torn pool became ACTIVE on ${holder} - silent reformat (the incident)"
fi
on "${holder}" "sudo dd if=${meta_pv} bs=1024 count=2 skip=$((meta_off / 1024)) iflag=direct status=none | md5sum" |
	awk '{print $1}' >"${evdir}/tmeta-md5-after.txt"
zeros_md5=$(on "${holder}" "dd if=/dev/zero bs=1024 count=2 status=none | md5sum" | awk '{print $1}')
[[ "$(cat "${evdir}/tmeta-md5-after.txt")" == "${zeros_md5}" ]] ||
	fail "the metadata superblock changed after the refusal - something reformatted it"

# tdata payload intact and untouched.
on "${holder}" "sudo dd if=${data_pv} of=/tmp/e4-tdata-after.bin bs=1M skip=$(( (data_off + 16*1024*1024) / 1048576 )) count=8 iflag=direct status=none && md5sum /tmp/e4-tdata-after.bin" |
	awk '{print $1}' >"${evdir}/tdata-md5-after.txt"
[[ "$(cat "${evdir}/tdata-md5-after.txt")" == "$(cat "${evdir}/tdata-md5-before.txt")" ]] ||
	fail "the tdata payload window changed across the refusal"

if [[ ${fails} -eq 0 ]]; then
	echo "THINMETA E4 ACCEPTANCE PASSED: torn superblock refused loudly, no reformat, tdata intact"
else
	echo "THINMETA E4 ACCEPTANCE FAILED (${fails})"
	exit 1
fi
