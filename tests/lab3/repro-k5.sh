#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# K5 canonical repro: RWX activation hand-off with ZERO EIO (v0.16.1 gate).
#
# The original finding (lab3, m0-2930586, k5-1 evidence run): an RWX
# volume's LV is active on exactly one node; the other nodes consume it through the
# NBD export served there.  Deleting the owner pod migrates activation
# to a surviving node - but the old sequence was a race, not a
# handshake: claim flip -> deactivation -> the surviving consumer's dm
# stack sat "zero-table" while reality-sync AUTO-REPAIR force-removed
# the upper device the consumer pod still held open.  The consumer's
# continuous O_DIRECT writer logged ~34 EIO writes over a ~17 s window
# while the hand-off completed.
#
# The fix (activation-handoff.go drain handshake, issue #60, PR #109,
# ships with v0.16.1): the export host must not deactivate the backing
# device (or stop serving) while another node has a live mapped I/O
# path; clients suspend + disconnect FIRST.  Verdict tested here:
# ZERO EIO writes on the surviving consumer between the trigger
# (deleting the owner pod) and activation landing there.
#
# Expectation: PASS on v0.16.1+, FAIL on m0-2930586 (~17 s EIO window).
# Prints REPRO-K5 PASSED / REPRO-K5 FAILED.

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=lab3-lib.sh
source "${script_dir}/lab3-lib.sh"

ns=k5-repro
img="${lab3_image}"
evidence="${KUBUSAN_LAB3_EVIDENCE_DIR:-/tmp/lab3-repro-evidence}"
mkdir -p "${evidence}"
owner_node=agent1
consumer_node=agent2

fails=0
fail() { echo "FAIL: $*"; fails=$((fails + 1)); }
ok()   { echo "  ok: $*"; }

K() { lab3_ssh server "kubectl $*"; }
apply() { sed "s|@IMG@|${img}|" | lab3_ssh server "kubectl -n ${ns} apply -f -"; }

sampler_pid=""
cleanup() {
	[[ -n "${sampler_pid}" ]] && kill "${sampler_pid}" 2>/dev/null || true
	lab3_ssh server \
		"kubectl delete ns ${ns} --ignore-not-found --wait=false" >/dev/null 2>&1 || true
}
trap cleanup EXIT

active_on() { K "-n kubusan-system get thinpoollvs $1 -o jsonpath={.status.activeOnNode} 2>/dev/null" || true; }
err_count() { K "-n ${ns} logs k5-consumer 2>/dev/null | grep -c EIO-ERR || true"; }

echo "=== K5 start $(date -Is) (image ${img}, evidence ${evidence})"
lab3_ssh server \
	"kubectl delete ns ${ns} --wait=true --timeout=240s 2>/dev/null || true
	 kubectl create ns ${ns}"

# --- owner pod first: agent1 becomes the activation owner -------------------
apply <<'EOF'
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: k5-rwx}
spec: {accessModes: [ReadWriteMany], volumeMode: Block, storageClassName: kubusan-thin, resources: {requests: {storage: 2Gi}}}
---
apiVersion: v1
kind: Pod
metadata: {name: k5-owner}
spec:
  nodeSelector: {kubernetes.io/hostname: agent1}
  containers:
    - {name: t, image: @IMG@, imagePullPolicy: IfNotPresent, command: ["sleep","3600"],
       volumeDevices: [{name: d, devicePath: /dev/xblk}]}
  volumes: [{name: d, persistentVolumeClaim: {claimName: k5-rwx}}]
EOF

# --- continuous O_DIRECT writer on the NON-owner consumer node --------------
apply <<'EOF'
apiVersion: v1
kind: Pod
metadata: {name: k5-consumer}
spec:
  nodeSelector: {kubernetes.io/hostname: agent2}
  containers:
    - name: w
      image: @IMG@
      imagePullPolicy: IfNotPresent
      command:
        - /bin/sh
        - -c
        - |
          i=0
          while true; do
            i=$((i+1))
            s=$(date +%s.%N)
            if dd if=/dev/zero of=/dev/xblk bs=64k count=1 seek=$((i % 32)) oflag=direct conv=notrunc 2>/tmp/k5err; then
              echo "w$i ok  t=$s"
            else
              echo "w$i EIO-ERR t=$s end=$(date +%s.%N) err=$(cat /tmp/k5err)"
            fi
            sleep 0.5
          done
      volumeDevices: [{name: d, devicePath: /dev/xblk}]
  volumes: [{name: d, persistentVolumeClaim: {claimName: k5-rwx}}]
EOF
for _ in $(seq 96); do
	[[ "$(K "-n ${ns} get pod k5-consumer -o jsonpath={.status.phase} 2>/dev/null")" == Running ]] && break
	sleep 5
done

pv=$(K "-n ${ns} get pvc k5-rwx -o jsonpath={.spec.volumeName}")
for _ in $(seq 60); do
	act=$(active_on "${pv}")
	[[ "${act}" == "${owner_node}" ]] && break
	sleep 2
done
export_cr=$(K "-n kubusan-system get volume ${pv} -o jsonpath={.status.nbdExport} 2>/dev/null") || true
echo "--- volume ${pv}: activeOn=${act:-?} export=${export_cr:-?}"
[[ "${act}" == "${owner_node}" ]] ||
	{ echo "FATAL: activation never landed on ${owner_node} (setup issue, not a K5 verdict)"; exit 2; }
sleep 10

err_baseline=$(err_count)
echo "--- trigger: delete owner pod $(date +%s.%N) (writer ERR baseline ${err_baseline})"

# background dm-state sampler on the surviving consumer node (evidence)
dmsample="${evidence}/k5-dm-$(date +%s).log"
(
	for _ in $(seq 300); do
		echo "$(date +%s.%N) $(lab3_ssh "${consumer_node}" 'sudo dmsetup status 2>/dev/null | grep kubusan | tr "\n" ";"')" >>"${dmsample}"
		sleep 1
	done
) &
sampler_pid=$!

K "-n ${ns} delete pod k5-owner --wait=false" >/dev/null

landed=no
for i in $(seq 120); do
	act=$(active_on "${pv}")
	if [[ "${act}" == "${consumer_node}" ]]; then
		echo "t+$((i * 2)): activation landed on ${consumer_node}"
		landed=yes
		break
	fi
	(( i % 10 == 0 )) && echo "t+$((i * 2)): activeOn=${act:-released}"
	sleep 2
done
sleep 10   # let a few more writer iterations pass through the settled stack

# --- evidence out BEFORE teardown -------------------------------------------
writer_log="${evidence}/k5-writer-$(date +%s).log"
lab3_ssh server "kubectl -n ${ns} logs k5-consumer" >"${writer_log}" || true
nm2=$(K "-n kubusan-system get pods -o wide --no-headers -l app.kubernetes.io/component=node-controller-manager --field-selector spec.nodeName=${consumer_node} | awk '{print \$1}'")
lab3_ssh server "kubectl -n kubusan-system logs ${nm2} --all-containers --prefix --since=5m" >"${evidence}/k5-nodemanager-$(date +%s).log" || true

# --- verdict: zero EIO from trigger until activation lands -------------------
err_now=$(err_count)
eio_delta=$((err_now - err_baseline))
if [[ "${landed}" == yes ]] && (( eio_delta == 0 )); then
	ok "activation hand-off completed with ZERO EIO writes"
elif [[ "${landed}" != yes ]]; then
	fail "activation never migrated to ${consumer_node} within 240 s"
else
	fail "${eio_delta} EIO writes during the hand-off (m0 baseline: ~34 over ~17 s)"
	grep -n EIO-ERR "${writer_log}" | head -5 || true
fi
# The writer must be healthy again after the hand-off, not just "no new
# errors": the last lines have to be successes.
if tail -5 "${writer_log}" | grep -q " ok " && ! tail -5 "${writer_log}" | grep -q EIO-ERR; then
	ok "writer producing successful writes after the hand-off"
else
	fail "writer not writing successfully after the hand-off (tail):"
	tail -5 "${writer_log}" || true
fi
echo "--- dm sampler captured $(wc -l < "${dmsample}") rounds in ${dmsample}"

echo "--- teardown $(date -Is)"
kill "${sampler_pid}" 2>/dev/null || true
sampler_pid=""
cleanup
trap - EXIT

echo
if (( fails )); then
	echo "REPRO-K5: FAILED (${fails} failures - K5 bug present, fixed by PR #109 / v0.16.1)"
	exit 1
fi
echo "REPRO-K5: PASSED"
