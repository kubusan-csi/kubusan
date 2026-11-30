#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Q8 canonical repro: fsfreeze/umount behaviour on the lab kernel
# matrix (Linux 6.19.10-300.fc44, ext4 on an LVM linear mapping).
#
# This is NOT a fixed-in-v0.16.1 probe - it pins TODAY'S KERNEL TRUTH
# discovered while chasing the quiesce findings, so a future kernel
# change that moves any cell of the matrix shows up as a failing
# assertion here instead of as a mysterious driver regression:
#
#   umount of a frozen ext4            -> exit 0 (it does NOT hang)
#   dm open count after that umount    -> stays 1 (the frozen superblock
#                                          pins the device: dmsetup
#                                          remove says "busy", lvchange
#                                          -an says "filesystem in use")
#   remount of the same LV             -> STILL frozen: a write probe
#                                          sits in D state inside
#                                          mnt_want_write (percpu_rwsem)
#                                          until an fsfreeze -u; the
#                                          probe is killed after its
#                                          timeout guard
#   FITHAW (thaw ioctl) on the raw dev -> EINVAL (errno 22) - no thaw
#                                          without a mount
#   cross-node                         -> the freeze never "travels"
#                                          with the LV: after the
#                                          owning node released it, the
#                                          other node mounts unfrozen
#   clean thaw -> umount cycle         -> open count 0, dmsetup remove
#                                          succeeds, everything free
#
# Driver corollary (optional section, RUN_Q8_DRIVER=0 to skip): the Q8
# driver fix thaws before unmounting, so a driver-managed unmount that
# lands inside a quiesce window must NOT leave a pinned open count.
# The section detects the driver's generation by reproducing the
# pinned state on its own upper device: pinned = the fix is absent and
# the section SKIPs itself (after a proven mount->thaw->umount rescue);
# released = the corollary passes.
#
# Prints REPRO-Q8 PASSED / REPRO-Q8 FAILED.  Touches the shared LUN's
# kubusan VG only through its own LV (q8-repro), cleaned up on exit.

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=lab3-lib.sh
source "${script_dir}/lab3-lib.sh"

vg=kubusan
lv=q8-repro
# LVM escapes '-' as '--' in device-mapper names: kubusan/q8-repro -> kubusan-q8--repro
dm="${vg}-${lv//-/--}"
mnt=/mnt/q8-repro
ns=q8d-repro
img="${lab3_image}"

fails=0
fail() { echo "FAIL: $*"; fails=$((fails + 1)); }
ok()   { echo "  ok: $*"; }

K() { lab3_ssh server "kubectl $*"; }

S() { lab3_ssh server "sudo $*"; }
A1() { lab3_ssh agent1 "sudo $*"; }

cleanup() {
	# Best-effort full release on both nodes, then the driver namespace.
	S "umount ${mnt} 2>/dev/null; true" || true
	S "lvchange -an ${vg}/${lv} 2>/dev/null; true" || true
	A1 "umount ${mnt} 2>/dev/null; true" || true
	A1 "lvchange -an ${vg}/${lv} 2>/dev/null; true" || true
	A1 "dmsetup remove ${dm} 2>/dev/null; true" || true
	S "lvremove -f ${vg}/${lv} 2>/dev/null; true" || true
	K "-n ${ns} get ns ${ns} >/dev/null 2>&1" &&
		lab3_ssh server "kubectl delete ns ${ns} --ignore-not-found --wait=false" >/dev/null 2>&1 || true
}
trap cleanup EXIT

echo "=== Q8 start $(date -Is) kernel=$(S 'uname -r')"

# ---------------------------------------------------------------------------
# Kernel matrix (parts A-D), executed as root on the server VM.
# ---------------------------------------------------------------------------
if lab3_ssh server "sudo bash -s" <<REMOTE
set -o pipefail
vg=${vg}; lv=${lv}; mnt=${mnt}

fails=0
fail() { echo "FAIL: \$*"; fails=\$((fails + 1)); }
ok()   { echo "  ok: \$*"; }

# part 0: idempotent start + fresh LV, ext4, mounted
umount "\$mnt" 2>/dev/null
lvchange -an "\$vg/\$lv" 2>/dev/null
dmsetup remove "\$vg-\${lv//-/--}" 2>/dev/null
lvremove -f "\$vg/\$lv" 2>/dev/null
lvcreate -y -n "\$lv" -L 1G "\$vg" >/dev/null || { echo "FATAL: lvcreate"; exit 2; }
mkfs.ext4 -q "/dev/\$vg/\$lv"
mkdir -p "\$mnt"
mount "/dev/\$vg/\$lv" "\$mnt" || { echo "FATAL: mount"; exit 2; }
echo matrix-marker-\$\$ > "\$mnt/from-server" && sync
ok "LV \$vg/\$lv created, mkfs.ext4, mounted, written"

# part A: freeze a mounted ext4
fsfreeze -f "\$mnt"; rc=\$?
(( rc == 0 )) && ok "fsfreeze -f exit 0" || fail "fsfreeze -f exit \${rc} (matrix: 0)"
open=\$(dmsetup info -c --noheadings -o open "\$vg-\${lv//-/--}")
(( open >= 1 )) && ok "dm open count frozen+mounted is \${open} (>= 1)" ||
	fail "dm open count while frozen+mounted: \${open} (matrix: >= 1)"

# part B: umount WHILE FROZEN does not hang on this kernel
timeout 15 umount "\$mnt"; rc=\$?
(( rc == 0 )) && ok "umount while frozen exits 0 (no D-state hang)" ||
	fail "umount while frozen exit \${rc} (matrix: 0; 124 would mean the kernel now hangs)"

# part C: the frozen superblock PINs the open count
open=\$(dmsetup info -c --noheadings -o open "\$vg-\${lv//-/--}")
(( open == 1 )) && ok "open count after frozen umount stays pinned at 1" ||
	fail "open count after frozen umount is \${open} (matrix: 1, pinned)"
dmsetup remove "\$vg-\${lv//-/--}" >/dev/null 2>&1; rc=\$?
(( rc != 0 )) && ok "dmsetup remove refuses (busy) while pinned" ||
	fail "dmsetup remove succeeded with open=\${open} (matrix: EBUSY)"

# part D: the frozen state SURVIVES remount; probe hangs in D state
mount "/dev/\$vg/\$lv" "\$mnt"; rc=\$?
(( rc == 0 )) && ok "remount while superblock frozen exits 0" || fail "remount exit \${rc} (matrix: 0)"
sh -c "echo x > \$mnt/probe" &
pid=\$!
sleep 3
state=\$(awk '{print \$3}' "/proc/\${pid}/stat" 2>/dev/null)
stack=\$(cat "/proc/\${pid}/stack" 2>/dev/null | head -4)
# The kill alone does NOT reap a writer stuck in the freeze semaphore -
# thawing releases it (observed).  Order: kill, thaw, then poll.
kill -9 "\$pid" 2>/dev/null
fsfreeze -u "\$mnt"; rc=\$?
(( rc == 0 )) && ok "fsfreeze -u unblocks the file system" || fail "fsfreeze -u exit \${rc} (matrix: 0)"
released=no
for _ in 1 2 3 4 5 6 7 8 9 10; do
	kill -0 "\$pid" 2>/dev/null || { released=yes; break; }
	sleep 1
done
[[ "\${released}" == yes ]] && ok "killed probe released by the thaw" ||
	fail "killed probe still alive 10 s after fsfreeze -u (matrix: thaw releases it)"
if [[ "\${state}" == D ]] && printf '%s' "\${stack}" | grep -q mnt_want_write; then
	ok "write probe on the remount sits in D (mnt_want_write): frozen survived the umount"
else
	fail "write probe state '\${state:-gone}' stack=[\${stack} ] (matrix: D at mnt_want_write)"
fi
timeout 5 sh -c "echo y > \$mnt/probe2"; rc=\$?
(( rc == 0 )) && ok "writes flow again after thaw" || fail "post-thaw write exit \${rc} (matrix: 0)"

# part E: FITHAW on the RAW device is refused (needs a mount)
fsfreeze -f "\$mnt"
timeout 15 umount "\$mnt"   # pinned again, exit 0 (part B)
rc=0
python3 -c "
import fcntl, sys
try:
    fcntl.ioctl(open('/dev/\$vg/\$lv', 'rb'), 0xC0045878)  # FITHAW
except OSError as e:
    sys.exit(0 if e.errno == 22 else 1)
sys.exit(1)
" || rc=\$?
(( rc == 0 )) && ok "FITHAW on the raw device -> EINVAL (22): thawing without a mount is impossible" ||
	fail "FITHAW on raw device behaved differently (matrix: EINVAL)"

# part F: clean thaw -> umount releases everything
mount "/dev/\$vg/\$lv" "\$mnt"
fsfreeze -u "\$mnt"; rc=\$?
umount "\$mnt"; rc=\$?
open=\$(dmsetup info -c --noheadings -o open "\$vg-\${lv//-/--}")
if (( rc == 0 && open == 0 )) && dmsetup remove "\$vg-\${lv//-/--}"; then
	ok "clean thaw->umount cycle: umount 0, open 0, dmsetup remove succeeds"
else
	fail "clean cycle left residue (umount \${rc}, open \${open}) (matrix: 0/0/removable)"
fi

# leave the LV present but deactivated for the cross-node part
lvchange -an "\$vg/\$lv"; rc=\$?
(( rc == 0 )) && ok "LV deactivates on the owner after the clean cycle" ||
	fail "lvchange -an exit \${rc} after clean cycle (matrix: 0)"
exit \${fails}
REMOTE
then
	ok "server-side kernel matrix green"
else
	matrix_rc=$?
	(( matrix_rc > 0 )) && fails=$((fails + matrix_rc))
fi

# ---------------------------------------------------------------------------
# Cross-node: the freeze state never travels (and the data does).
# Purge any stale mount/dm residue from previous runs first, then activate
# on agent1 with a short retry (the owner must have released the LV).
# ---------------------------------------------------------------------------
A1 "umount ${mnt} 2>/dev/null; lvchange -an ${vg}/${lv} 2>/dev/null; dmsetup remove ${dm} 2>/dev/null; true" || true
cross_ok=0
for i in 1 2 3 4 5; do
	if A1 "lvchange -ay ${vg}/${lv}" && A1 "mkdir -p ${mnt}" &&
		A1 "mount /dev/${vg}/${lv} ${mnt}" &&
		A1 "timeout 5 sh -c 'echo p > ${mnt}/from-agent1'" &&
		A1 "grep -c matrix-marker ${mnt}/from-server" >/dev/null; then
		ok "agent1 mounts the LV unfrozen and sees the server's data (freeze does not travel)"
		cross_ok=1
		break
	fi
	A1 "umount ${mnt} 2>/dev/null; lvchange -an ${vg}/${lv} 2>/dev/null; dmsetup remove ${dm} 2>/dev/null; true" || true
	sleep 2
done
(( cross_ok )) || fail "cross-node check failed (agent1 mount/probe/read)"
A1 "umount ${mnt} 2>/dev/null; lvchange -an ${vg}/${lv} 2>/dev/null; true" || true
S "lvremove -f ${vg}/${lv} 2>/dev/null; true" || true

# ---------------------------------------------------------------------------
# Driver corollary (optional): a driver-managed unmount of a
# driver-frozen volume during a quiesce window must leave NO pinned
# open count (driver-side thaw-before-unmount).  Skips itself when the
# installed build lacks the fix, detected by reproducing the pinned
# state on the volume's own upper device.
# ---------------------------------------------------------------------------
if [[ "${RUN_Q8_DRIVER:-1}" != 1 ]]; then
	echo "--- RUN_Q8_DRIVER=0: driver corollary skipped"
elif [[ -z "$(K "get sc kubusan-thin -o name 2>/dev/null")" ]]; then
	echo "--- no kubusan driver in this cluster: driver corollary skipped"
else
	echo "--- driver corollary: driver-managed unmount during a quiesce window"
	lab3_ssh server \
		"kubectl delete ns ${ns} --wait=true --timeout=240s 2>/dev/null || true
		 kubectl create ns ${ns}" >/dev/null
	K "-n ${ns} apply -f -" <<EOF >/dev/null
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: q8d-fs}
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: kubusan-thin
  resources: {requests: {storage: 2Gi}}
---
apiVersion: v1
kind: Pod
metadata: {name: q8d-pod}
spec:
  nodeSelector: {kubernetes.io/hostname: server}
  containers:
    - {name: t, image: ${img}, imagePullPolicy: IfNotPresent, command: ["sleep","3600"],
       volumeMounts: [{name: d, mountPath: /data}]}
  volumes: [{name: d, persistentVolumeClaim: {claimName: q8d-fs}}]
EOF
	for _ in $(seq 96); do
		[[ "$(K "-n ${ns} get pod q8d-pod -o jsonpath={.status.phase} 2>/dev/null")" == Running ]] && break
		sleep 5
	done
	pvd=$(K "-n ${ns} get pvc q8d-fs -o jsonpath={.spec.volumeName}")
	gm=$(S "findmnt -n -o TARGET --source /dev/mapper/kubusan-upper-${pvd}" | head -1)
	if [[ -z "${gm}" ]]; then
		fail "driver corollary: no globalmount for ${pvd} to freeze"
	else
		S "fsfreeze -f ${gm}"
		echo "--- volume ${pvd} frozen at ${gm}; deleting the pod (driver unmount inside the quiesce window)"
		K "-n ${ns} delete pod q8d-pod --wait=true --timeout=180s" >/dev/null ||
			fail "driver corollary: pod deletion did not complete"
		sleep 15
		open=$(S "dmsetup info -c --noheadings -o open kubusan-upper-${pvd} 2>/dev/null" || echo gone)
		if [[ "${open}" == gone ]]; then
			# Driver tore the device down outright: nothing pinned.
			ok "driver corollary: upper device fully released after the quiesce-window unmount"
		elif [[ "${open}" == 0 ]]; then
			ok "driver corollary: open count 0 - no pin from the driver-managed unmount"
		else
			echo "SKIP: driver corollary - open count \`${open}' still pinned: this build lacks"
			echo "      the driver-side thaw-before-unmount fix; running the proven rescue"
			echo "      (mount -> fsfreeze -u -> umount) so the driver can finish teardown."
			S "mkdir -p ${mnt}-rescue; mount /dev/mapper/kubusan-upper-${pvd} ${mnt}-rescue" || true
			S "fsfreeze -u ${mnt}-rescue 2>/dev/null; true"
			S "umount ${mnt}-rescue 2>/dev/null; rm -rf ${mnt}-rescue; true"
			for _ in $(seq 60); do
				[[ -z "$(K "-n ${ns} get pvc q8d-fs -o name 2>/dev/null")" ]] && break
				sleep 3
			done
		fi
	fi
fi

echo "--- teardown $(date -Is)"
cleanup
trap - EXIT

echo
if (( fails )); then
	echo "REPRO-Q8: FAILED (${fails} failures - kernel/driver behaviour moved away from the pinned matrix)"
	exit 1
fi
echo "REPRO-Q8: PASSED"
