#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Thin-pool metadata-loss regression across a lockd restart on the
# holder node of a live RWX-block volume (the production signature:
# thin mappings gone from the pool metadata while the data blocks are
# still physically in the pool; every reader sees zeros; the pool's
# TransId rewinds; a per-volume pool created minutes earlier dies
# where an older, repeatedly-committed pool survives the same restart
# bit-exactly).
#
# Scenario (mirrors the incident):
#   shared VG + Thin storage class, one RWX block PVC, app pods on
#   BOTH nodes from the start; a continuous O_DIRECT writer with a
#   per-record sha256 ledger runs in EACH pod (disjoint record
#   regions); after the ledgers verify, the kubusan-lockd pod on the
#   ACTIVATION HOLDER is deleted; a sampler records on the holder
#   every second: the dm tree, every dm table, the pool's trans_id /
#   data_percent and the thin_dump mapping count; after the dust
#   settles the writers stop and every ledger record is read back
#   O_DIRECT and compared against its recorded sha256 on both nodes
#   (mismatches classified: all-zero vs wrong data).
#
# Verdict (the product guarantee):
#   PASS - every ledger record (written before AND after the restart)
#          reads back identical, and the pool's trans_id / mapping
#          count never collapse.
#   FAIL - the signature happened: records read back as zeros (or
#          wrong data) or the mapping count collapsed while the pool
#          data still holds the blocks.
#
# Honest-measurement extra, not part of the verdict: with
# KUBUSAN_HANDOFF_PROBE=1 a sequential RWX hand-off (writer pod
# alone, then a pod on the other node) is probed afterwards for the
# first node's post-handoff view.
#
# Evidence: ${KUBUSAN_LAB3_EVIDENCE_DIR:-/tmp/lab3-repro-evidence}/thinlock-repro/
# Prints THINLOCK REPRO PASSED / THINLOCK REPRO FAILED.

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=lab3-lib.sh
source "${script_dir}/lab3-lib.sh"

vg=kubusan-shared
sc=kubusan-shared-thin
img="${lab3_image}"
ns=thinloss
nodeA=agent1
nodeB=agent2
evdir="${KUBUSAN_LAB3_EVIDENCE_DIR:-/tmp/lab3-repro-evidence}/thinlock-repro"
# Seconds the writers run (pool metadata commits tick every 60 s)
# before the lockd pod is deleted; the incident ran ~6 minutes.
pre_window="${KUBUSAN_THINLOCK_PRE_WINDOW:-150}"
post_settle="${KUBUSAN_THINLOCK_POST_SETTLE:-90}"
mkdir -p "${evdir}"

fails=0
fail() { echo "FAIL: $*"; fails=$((fails + 1)); }
ok()   { echo "  ok: $*"; }
K() { lab3_ssh server "kubectl $*"; }
# the shared lockd_pod/active_on helpers (lab3-lib.sh) drive kubectl
# through K:
lab3_kubectl() { K "$*"; }
on() { local n=$1; shift; lab3_ssh "${n}" "$*"; }

nodectl_pod() {
	K "-n kubusan-system get pods -l app.kubernetes.io/component=node-controller-manager \
		--field-selector spec.nodeName=${1} -o jsonpath='{.items[0].metadata.name}'" 2>/dev/null || true
}
csinode_pod() {
	K "-n kubusan-system get pods -l app.kubernetes.io/component=csi-node-plugin \
		--field-selector spec.nodeName=${1} -o jsonpath='{.items[0].metadata.name}'" 2>/dev/null || true
}

cleanup() {
	local rc=$?
	K "-n ${ns} delete pod thinloss-a thinloss-b thinloss-b2 --ignore-not-found --wait=true --timeout=180s" >/dev/null 2>&1 || true
	K "-n ${ns} delete pvc thinloss-rwx --ignore-not-found --wait=true --timeout=300s" >/dev/null 2>&1 || true
	K "delete ns ${ns} --ignore-not-found --wait=false" >/dev/null 2>&1 || true
	return "${rc}"
}
trap cleanup EXIT

# A writer pod: sequential 64 KiB O_DIRECT records; the sha256 of each
# EXACTLY-64 KiB record file goes to /tmp/ledger.txt after a
# successful write.  Tags/regions are disjoint so both pods can hammer
# one RWX volume; touching /tmp/stop ends the loop.
writer_spec() { # <pod> <node> <tag> <seek_base>
	local pod=$1 node=$2 tag=$3 base=$4
	cat <<EOF
apiVersion: v1
kind: Pod
metadata: {name: ${pod}}
spec:
  nodeSelector: {kubernetes.io/hostname: ${node}}
  containers:
    - name: w
      image: ${img}
      imagePullPolicy: IfNotPresent
      command:
        - /bin/sh
        - -c
        - |
          i=0
          while [ ! -e /tmp/stop ]; do
            i=\$((i+1)); s=\$(( ${base} + i ))
            rec=/tmp/rec
            { echo "${tag} \$s \$(date +%s.%N)"; head -c 65536 /dev/urandom; } > "\$rec"
            truncate -s 65536 "\$rec"
            if dd if="\$rec" of=/dev/xblk bs=64k seek=\$s oflag=direct conv=notrunc 2>/tmp/werr; then
              echo "\$s \$(sha256sum "\$rec" | cut -d' ' -f1) \$(date +%s.%N)" >> /tmp/ledger.txt
            else
              echo "WRITE-ERR \$s \$(cat /tmp/werr)" >> /tmp/ledger.txt
            fi
            sleep 1
          done
          sleep 3600
      volumeDevices: [{name: d, devicePath: /dev/xblk}]
  volumes: [{name: d, persistentVolumeClaim: {claimName: thinloss-rwx}}]
EOF
}

# Reads every ledger record back O_DIRECT and compares sha256; prints
# "total ok zero wrong" (zero = block reads back as all NULs, wrong =
# differs but is not zero).  The zero check counts the non-NUL bytes.
verify_ledger() { # <pod>
	K "-n ${ns} exec $1 -- /bin/sh -c '
		total=0; good=0; zero=0; wrong=0
		[ -e /tmp/ledger.txt ] || { echo \"0 0 0 0\"; exit 0; }
		while read -r s h t; do
		  case \$s in WRITE-ERR*) continue ;; esac
		  total=\$((total+1))
		  got=\$(dd if=/dev/xblk bs=64k skip=\$s count=1 iflag=direct 2>/dev/null | sha256sum | cut -d\" \" -f1)
		  if [ \"\$got\" = \"\$h\" ]; then good=\$((good+1)); continue; fi
		  nz=\$(dd if=/dev/xblk bs=64k skip=\$s count=1 iflag=direct 2>/dev/null | tr -d \"\\000\" | wc -c)
		  if [ \"\$nz\" = 0 ]; then zero=\$((zero+1)); else wrong=\$((wrong+1)); fi
		done < /tmp/ledger.txt
		echo \"\$total \$good \$zero \$wrong\"'" 2>/dev/null || echo "ERR 0 0 0"
}

echo "=== thinlock-repro start $(date -Is) (image ${img}, evidence ${evdir})"
for n in server "${nodeA}" "${nodeB}"; do
	wait_ssh "${n}" 30 || { echo "FATAL: ${n} not reachable"; exit 2; }
done
K "-n kubusan-system get ds kubusan-lockd" >/dev/null ||
	{ echo "FATAL: kubusan-lockd DaemonSet absent (deploy.sh?)"; exit 2; }

# --- shared VG + SC (the lease-bearing scenario) -----------------------------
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
metadata: {name: thinloss-rwx}
spec:
  accessModes: [ReadWriteMany]
  volumeMode: Block
  storageClassName: ${sc}
  resources: {requests: {storage: 2Gi}}
EOF
for _ in $(seq 60); do
	[[ "$(K "-n ${ns} get pvc thinloss-rwx -o jsonpath={.status.phase} 2>/dev/null")" == Bound ]] && break
	sleep 5
done
pv=$(K "-n ${ns} get pvc thinloss-rwx -o jsonpath={.spec.volumeName}")
[[ -n "${pv}" ]] || { echo "FATAL: PVC did not bind"; exit 2; }
echo "--- volume ${pv}"

# Both pods attach from the start (the incident's simultaneous RWX form).
K "-n ${ns} apply -f -" >/dev/null <<EOF
$(writer_spec thinloss-a "${nodeA}" A 0)
---
$(writer_spec thinloss-b "${nodeB}" B 2048)
EOF
for _ in $(seq 96); do
	[[ "$(K "-n ${ns} get pod thinloss-a -o jsonpath={.status.phase} 2>/dev/null")" == Running ]] &&
	[[ "$(K "-n ${ns} get pod thinloss-b -o jsonpath={.status.phase} 2>/dev/null")" == Running ]] && break
	sleep 5
done
holder=""
for _ in $(seq 60); do
	holder=$(active_on "${pv}")
	[[ -n "${holder}" ]] && break
	sleep 2
done
[[ -n "${holder}" ]] || { echo "FATAL: volume never activated anywhere"; exit 2; }
client=${nodeA}; [[ ${holder} == ${nodeA} ]] && client=${nodeB}
echo "--- activation holder=${holder} nbd-client=${client}"

# --- pre-window, then baseline -------------------------------------------------
echo "--- writers running ${pre_window}s before the trigger"
sleep "${pre_window}"
base_a=$(verify_ledger thinloss-a)
base_b=$(verify_ledger thinloss-b)
echo "--- baseline ledgers: A=${base_a} B=${base_b}"
read -r ta ga za wa <<<"${base_a}"
read -r tb gb zb wb <<<"${base_b}"
(( ta >= 30 && za == 0 && wa == 0 )) || fail "baseline A not clean (${base_a})"
(( tb >= 30 && zb == 0 && wb == 0 )) || fail "baseline B not clean (${base_b})"
if (( fails )); then echo "FATAL: baseline verification failed — setup issue, not a verdict"; exit 2; fi
ok "baseline: all ${ta}+${tb} records verifiable on both nodes"

# The pool's tmeta device on the holder (pool LV name == Volume CR name).
pool_frag=${pv:4:8}
tmeta_dev=$(on "${holder}" "ls /dev/mapper | grep tmeta | grep -F '${pool_frag}' | head -1" 2>/dev/null) || true
tdata_dev=$(on "${holder}" "ls /dev/mapper | grep tdata | grep -F '${pool_frag}' | head -1" 2>/dev/null) || true
tpool_dev="${tmeta_dev%_tmeta}-tpool"
echo "--- holder pool tmeta=${tmeta_dev:-?} tdata=${tdata_dev:-?}"

# --- 1 Hz sampler on the holder -------------------------------------------------
# Probes (all of them label-prefixed for the summary below):
#   LVS      lvs report rows (lv_name transaction_id lv_attr data% meta%) -
#            transaction_id is THE pool number from the incident; the old
#            "trans_id" field name does not exist on lvm2 < 2.03.24 and
#            silently produced nothing (run 1 lesson).
#   POOLSTAT live kernel pool state: transaction id + used_data blocks -
#            the collapse signal that works even between 60 s commits.
#   MAP      committed mapping count read through the pool's metadata
#            snapshot; a plain thin_dump on the tmeta device fails on a
#            live pool and "grep -c" turned that failure into a constant
#            zero (run 1 lesson: MAP was dead weight).
sampler="${evdir}/dm-transid-sampler.log"
(
	for i in $(seq 1 600); do
		on "${holder}" "
			echo TS=\$(date +%s.%N)
			sudo dmsetup ls --tree 2>/dev/null | head -60
			sudo dmsetup table 2>/dev/null | grep -E 'kubusan|tpool|thin' | head -40
			sudo lvm lvs -a --config 'global { use_lvmlockd = 1 }' --noheadings \
				-o lv_name,transaction_id,lv_attr,data_percent,metadata_percent ${vg} 2>/dev/null | sed 's/^/LVS /'
			sudo dmsetup status ${tpool_dev} 2>/dev/null | awk '{print \"POOLSTAT\", \$4, \$6}'
			sudo thin_dump -m /dev/mapper/${tpool_dev} 2>&1 | grep -c '<mapping' | sed 's/^/MAP /'
			sudo head -c 131072 /dev/mapper/${tmeta_dev} 2>/dev/null | md5sum | sed 's/^/TMETA /'
		" || true
		sleep 1
	done
) >"${sampler}" 2>&1 &
SAMPLER=$!
sleep 5

# --- THE TRIGGER: delete the lockd pod on the holder -----------------------------
# strict here on purpose: the trigger cannot run without the holder's lockd
# pod (the shared lockd_pod fails loudly in that case).
lp_old=$(lockd_pod "${holder}")
t_del=$(date +%s)
echo "--- trigger: delete lockd pod ${lp_old} on ${holder} ($(date -Is))"
K "-n kubusan-system logs ${lp_old} --timestamps --prefix" >"${evdir}/lockd-old.log" 2>&1 || true
K "-n kubusan-system delete pod ${lp_old} --wait=false" >/dev/null

newpod=""
for _ in $(seq 90); do
	# deliberately lenient during the restart window: the pod is gone on
	# purpose here, so the absence (rc 1) is a retry, not a verdict
	p=$(lockd_pod "${holder}" || true)
	if [[ -n "${p}" ]] && [[ "${p}" != "${lp_old}" ]] &&
		K "-n kubusan-system wait --for=condition=Ready pod/${p} --timeout=10s" >/dev/null 2>&1; then
		newpod=${p}; break
	fi
	sleep 2
done
[[ -n "${newpod}" ]] || echo "WARNING: no Ready replacement lockd pod captured"
echo "--- replacement lockd: ${newpod:-none}; settling ${post_settle}s"
sleep "${post_settle}"

# --- stop writers, full verification ---------------------------------------------
K "-n ${ns} exec thinloss-a -- touch /tmp/stop" >/dev/null 2>&1 || true
K "-n ${ns} exec thinloss-b -- touch /tmp/stop" >/dev/null 2>&1 || true
sleep 3
fin_a=$(verify_ledger thinloss-a)
fin_b=$(verify_ledger thinloss-b)
echo "--- final ledgers: A=${fin_a} B=${fin_b}"
read -r ta2 ga2 za2 wa2 <<<"${fin_a}"
read -r tb2 gb2 zb2 wb2 <<<"${fin_b}"
if [[ ${ta2} == ERR ]] || [[ ${tb2} == ERR ]]; then
	fail "ledger verification could not run (pod gone? A=${fin_a} B=${fin_b})"
else
	(( za2 == 0 && wa2 == 0 )) && ok "all ${ta2} records of ${nodeA} verify after the lockd restart" ||
		fail "${nodeA} lost ${za2} zeroed + ${wa2} wrong records of ${ta2} (writer-side ledger intact => pool mapping loss)"
	(( zb2 == 0 && wb2 == 0 )) && ok "all ${tb2} records of ${nodeB} verify after the lockd restart" ||
		fail "${nodeB} lost ${zb2} zeroed + ${wb2} wrong records of ${tb2}"
fi

# trans_id / mapping collapse from the sampler
pool_lvs() { grep "^LVS ${pv} " "${sampler}"; }   # the pool LV's own rows only
echo "--- observed transaction_id series: $(pool_lvs | awk '{print $3}' | grep -E '^[0-9]+$' | sort -n | uniq | tr '\n' ' ')"
echo "--- observed used_data blocks: $(grep '^POOLSTAT ' "${sampler}" | awk '{split($3,s,"/"); print s[1]}' | sort -n | sed -n '1p;$p' | tr '\n' ' ')"
echo "--- mapping count min/max: $(grep '^MAP ' "${sampler}" | awk '{print $2}' | sort -n | sed -n '1p;$p' | tr '\n' ' ')"
tr_min=$(pool_lvs | awk '$3 ~ /^[0-9]+$/ {print $3}' | sort -n | head -1 || true)
tr_max=$(pool_lvs | awk '$3 ~ /^[0-9]+$/ {print $3}' | sort -n | tail -1 || true)
map_min=$(grep '^MAP ' "${sampler}" | awk '{print $2}' | sort -n | head -1 || true)
map_max=$(grep '^MAP ' "${sampler}" | awk '{print $2}' | sort -n | tail -1 || true)
ud_min=$(grep '^POOLSTAT ' "${sampler}" | awk '{split($3,s,"/"); print s[1]}' | sort -n | head -1 || true)
ud_max=$(grep '^POOLSTAT ' "${sampler}" | awk '{split($3,s,"/"); print s[1]}' | sort -n | tail -1 || true)
if [[ -n "${tr_max}" ]] && [[ -n "${tr_min}" ]] && (( tr_min < tr_max )); then
	fail "pool transaction_id DROPPED during the window (${tr_max} -> ${tr_min}): committed thin metadata was rewound"
fi
if [[ -n "${ud_max}" ]] && [[ -n "${ud_min}" ]] && (( ud_max > 0 && ud_min * 2 < ud_max )); then
	fail "pool used_data blocks collapsed during the window (${ud_max} -> ${ud_min})"
fi
if [[ -n "${map_max}" ]] && [[ -n "${map_min}" ]] && (( map_max > 20 && map_min * 2 < map_max )); then
	fail "thin mapping count collapsed during the window (${map_max} -> ${map_min}) while the data stays in tdata"
fi

# --- final state dump on the holder (the incident signature set) ------------------
{
	echo "### final lvm state on ${holder} $(date -u +%FT%TZ)"
	on "${holder}" "sudo lvm lvs -a -o+transaction_id,lv_attr,pool,data_percent,metadata_percent --config 'global { use_lvmlockd = 1 }' ${vg}"
	echo '### dm table + tree'
	on "${holder}" "sudo dmsetup ls --tree; sudo dmsetup table"
	echo '### thin LV head md5 (first 16 MiB)'
	on "${holder}" "sudo head -c 16777216 /dev/${vg}/thin-${pv} 2>/dev/null | md5sum"
	echo '### tdata non-zero bytes + md5 (first 128 MiB)'
	on "${holder}" "sudo cat /dev/mapper/${tdata_dev} 2>/dev/null | tr -d '\\000' | wc -c; sudo head -c 134217728 /dev/mapper/${tdata_dev} 2>/dev/null | md5sum"
	echo '### thin_dump mapping count after the restart (metadata snapshot)'
	on "${holder}" "sudo thin_dump -m /dev/mapper/${tpool_dev} 2>&1 | grep -c '<mapping'" || true
} >"${evdir}/final-lvm-state-${holder}.txt" 2>&1 || true

# --- required logs of the run ------------------------------------------------------
since=$(date -u -d "@$((t_del - 600))" +%FT%TZ)
for n in "${nodeA}" "${nodeB}"; do
	np=$(nodectl_pod "${n}"); cp=$(csinode_pod "${n}")
	[[ -n "${np}" ]] && K "-n kubusan-system logs ${np} --all-containers --timestamps --prefix --since-time=${since}" >"${evdir}/node-ctl-${n}.log" 2>&1 || true
	[[ -n "${cp}" ]] && K "-n kubusan-system logs ${cp} --all-containers --timestamps --prefix --since-time=${since}" >"${evdir}/csi-node-plugin-${n}.log" 2>&1 || true
	on "${n}" "sudo journalctl -k --no-pager --since-time=$(date -u -d "@$((t_del - 60))" +%FT%TZ)" >"${evdir}/dmesg-${n}.log" 2>&1 || true
done
[[ -n "${newpod}" ]] && K "-n kubusan-system logs ${newpod} --timestamps --prefix" >"${evdir}/lockd-new.log" 2>&1 || true
K "-n kubusan-system get volume,thinpoollvs,nbdexports -o yaml" >"${evdir}/crs-after.yaml" 2>&1 || true
K "get events -A --sort-by=.lastTimestamp" >"${evdir}/events.log" 2>&1 || true
cp "${lab3_dir}/qsd-lun1.log" "${evdir}/qsd-lun1.log" 2>/dev/null || true

kill "${SAMPLER}" 2>/dev/null || true; wait "${SAMPLER}" 2>/dev/null || true
echo "--- sampler rounds: $(grep -c '^TS=' "${sampler}")"

# --- optional honest probe: sequential RWX hand-off (informational) ----------------
if [[ "${KUBUSAN_HANDOFF_PROBE:-0}" == 1 ]]; then
	echo "--- handoff probe: writer alone on ${nodeA}, then a pod on ${nodeB}"
	K "-n ${ns} delete pod thinloss-a thinloss-b --wait=true --timeout=180s" >/dev/null 2>&1 || true
	K "-n ${ns} apply -f -" >/dev/null <<EOF
$(writer_spec thinloss-a "${nodeA}" A2 0)
EOF
	for _ in $(seq 90); do
		[[ "$(K "-n ${ns} get pod thinloss-a -o jsonpath={.status.phase} 2>/dev/null")" == Running ]] && break
		sleep 5
	done
	sleep 60
	before=$(verify_ledger thinloss-a)
	K "-n ${ns} apply -f -" >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata: {name: thinloss-b2}
spec:
  nodeSelector: {kubernetes.io/hostname: ${nodeB}}
  containers: [{name: t, image: ${img}, imagePullPolicy: IfNotPresent, command: ["sleep","3600"],
    volumeDevices: [{name: d, devicePath: /dev/xblk}]}]
  volumes: [{name: d, persistentVolumeClaim: {claimName: thinloss-rwx}}]
EOF
	sleep 120
	after=$(verify_ledger thinloss-a)
	ho=$(active_on "${pv}")
	echo "handoff probe: activeOn=${ho} before=${before} after=${after}" | tee -a "${evdir}/handoff-probe.log"
fi

echo
if (( fails )); then
	echo "THINLOCK REPRO FAILED (${fails}) — data loss signature observed across the lockd restart"
	exit 1
fi
echo "THINLOCK REPRO PASSED: ledgers intact across the lockd restart, no trans_id/mapping collapse"
