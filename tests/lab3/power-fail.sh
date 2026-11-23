#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Multi-node power-loss test (Tier T2): hard-kill the agent VM that has
# an actively fsync-writing consumer pod, then verify that
#   * the pod re-runs on the OTHER node with the same volume,
#   * the durable marker and a 400 MiB payload checksum survive,
# and finally that the killed VM rejoins the cluster cleanly.
#
# Prints POWER-FAIL PASSED / FAILURE; exit code mirrors the verdict.
# Adapted from tests/lab/power-fail.sh (S1) for the 3-node lab.

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=lab3-lib.sh
source "${script_dir}/lab3-lib.sh"

victim="${KUBESAN_LAB3_PF_VICTIM:-agent1}"
other="${KUBESAN_LAB3_PF_OTHER:-agent2}"
img=localhost/kubesan:lab3

v() { lab3_ssh server "$*"; }

cleanup_res() {
	local r
	for r in "$@"; do
		v "kubectl delete ${r} --wait=true --timeout=90s --ignore-not-found" 2>/dev/null ||
			v "kubectl delete ${r} --force --grace-period=0 --wait=false --ignore-not-found" 2>/dev/null || true
	done
}

wait_pod_running() { # <pod> <rounds>
	local rounds=$2 _
	for _ in $(seq "${rounds}"); do
		[[ "$(v "kubectl get pod $1 -o jsonpath={.status.phase} 2>/dev/null")" == Running ]] && return 0
		sleep 5
	done
	return 1
}

apply_pod() { # <node>
	local node=$1
	cat >"${lab3_dir}/pf-pod.yaml" <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: pf-thin
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: kubesan-thin
  resources:
    requests:
      storage: 2Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: pf-app
spec:
  nodeSelector:
    kubernetes.io/hostname: ${node}
  containers:
    - name: t
      image: ${img}
      command: ["sleep", "3600"]
      volumeMounts: [{name: d, mountPath: /data}]
  volumes:
    - name: d
      persistentVolumeClaim: {claimName: pf-thin}
EOF
	"${script_dir}/vm3-ctl.sh" server ssh "kubectl apply -f -" <"${lab3_dir}/pf-pod.yaml"
	rm -f "${lab3_dir}/pf-pod.yaml"
}

fail() {
	echo "POWER-FAIL FAILURE: $*" >&2
	exit 1
}

# ---------------------------------------------------------------------------
echo "=== preflight: 3 Ready nodes"
if ! v 'kubectl get nodes --no-headers | grep -c " Ready " | grep -qx 3'; then
	echo "--- cluster not fully up; booting all VMs"
	"${script_dir}/build-cluster.sh" >/dev/null ||
		"${script_dir}/vm3-ctl.sh" all start || true
	for _ in $(seq 60); do
		v 'kubectl get nodes --no-headers | grep -c " Ready " | grep -qx 3' && break
		sleep 5
	done
fi
v 'kubectl get nodes --no-headers'

echo "=== preparing volume + writing app on ${victim}"
cleanup_res pod/pf-app pvc/pf-thin
apply_pod "${victim}"
wait_pod_running pf-app 48 || fail "app pod never came up on ${victim}"

marker="pf-$RANDOM$RANDOM"
payload_md5=$(v "kubectl exec pf-app -- sh -c '
	echo ${marker} > /data/hello
	dd if=/dev/urandom of=/data/payload.bin bs=1M count=400 conv=fsync 2>/dev/null
	sync
	md5sum /data/payload.bin | cut -d\" \" -f1'")
[[ -n "${payload_md5}" ]] || fail "payload write failed"
echo "--- durable marker + 400 MiB payload (md5 ${payload_md5})"
# continuous fsync writer so the VM dies mid-I/O
v "kubectl exec pf-app -- sh -c 'nohup sh -c \"i=0; while true; do i=\\\$((i+1)); echo \\\$i > /data/counter; sync; sleep 1; done\" >/dev/null 2>&1 &'"
sleep 8

echo "--- pulling the plug on ${victim} (SIGKILL qemu)"
"${script_dir}/vm3-ctl.sh" "${victim}" kill

echo "--- waiting for ${victim} to fall out of Ready"
for _ in $(seq 24); do
	# capture before grepping: grep -q would SIGPIPE ssh, and a
	# SIGPIPEd stage fails the pipeline under -o pipefail.
	[[ "$(v "kubectl get node ${victim} --no-headers 2>/dev/null")" == *NotReady* ]] && break
	sleep 5
done
v "kubectl get node ${victim} --no-headers 2>/dev/null || true"

echo "--- force-deleting the pod stuck on the dead node and rescheduling on ${other}"
v "kubectl delete pod pf-app --wait=false" || true
for _ in $(seq 20); do
	[[ -z "$(v "kubectl get pod pf-app 2>/dev/null || true")" ]] && break
	v "kubectl delete pod pf-app --force --grace-period=0 --wait=false" || true
	sleep 3
done
apply_pod "${other}"
if ! wait_pod_running pf-app 96; then
	echo "--- last 15 events:"
	v 'kubectl get events --sort-by=.lastTimestamp | tail -15' || true
	fail "pod did not reschedule+attach on ${other} within 480s"
fi

echo "--- verifying data on ${other}"
got=$(v "kubectl exec pf-app -- cat /data/hello")
[[ "${got}" == "${marker}" ]] || fail "durable marker lost (got '${got}')"
got_md5=$(v "timeout 180 kubectl exec pf-app -- sh -c 'md5sum /data/payload.bin' | cut -d' ' -f1" || true)
[[ "${got_md5}" == "${payload_md5}" ]] ||
	fail "payload corrupt after crash: got ${got_md5} want ${payload_md5}"
v "kubectl exec pf-app -- sh -c 'test -s /data/counter'" ||
	echo "pf-note: counter file missing/empty after reschedule (unsynced tail, expected)"
v "kubectl exec pf-app -- sh -c 'echo survived > /data/after-crash; sync; cat /data/after-crash'" |
	grep -q survived || fail "writes fail on ${other} after reschedule"
echo "--- volume works on ${other}, checksum intact"

echo "--- restarting ${victim}; expecting a clean rejoin"
"${script_dir}/vm3-ctl.sh" "${victim}" start
# boot-id based re-registration check (stale Ready is not proof)
want=""
for _ in $(seq 30); do
	want=$(lab3_ssh "${victim}" 'cat /proc/sys/kernel/random/boot_id' 2>/dev/null) &&
		[[ -n "${want}" ]] && break
	sleep 5
done
[[ -n "${want}" ]] || fail "${victim} ssh did not come back"
now=""
for _ in $(seq 60); do
	now=$(v "kubectl get node ${victim} -o jsonpath={.status.nodeInfo.bootID} 2>/dev/null" || true)
	[[ "${now}" == "${want}" ]] && break
	sleep 5
done
[[ "${now}" == "${want}" ]] || fail "${victim} kubelet did not re-register after reboot"
echo "--- ${victim} Ready again (fresh boot id)"

echo "--- driver pods on ${victim}:"
for _ in $(seq 36); do
	if v "kubectl -n kubesan-system get pods -o wide --no-headers" |
		awk -v n="${victim}" '$7==n {split($2,a,"/"); if (a[1]==a[2] && $3=="Running") ok++; c++}
		     END {exit !(c>=2 && ok==c)}'; then
		break
	fi
	sleep 5
done
v "kubectl -n kubesan-system get pods -o wide --no-headers | awk -v n='${victim}' '$7==n'"
v 'kubectl get nodes --no-headers'

echo "POWER-FAIL PASSED"
