#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# K1 canonical repro: RWO cross-node enforcement probe (v0.16.1 gate).
#
# The original finding (lab3, m0-2930586): a second pod carrying the SAME
# ReadWriteOnce claim scheduled onto another node while the volume was
# mounted rw there, and NodeStageVolume happily staged it - two rw
# globalmounts of one ext4, concurrent writers, fsck "corrections"
# afterwards (see the k1c evidence run).  Nothing guards the attach:
# the CSIDriver sets attachRequired=false, so no VolumeAttachment
# object ever exists and the attach/detach controller (and with it the
# scheduler) cannot see the driver's own attach list - NodeStageVolume
# was the only layer that could say no, and it appended the node
# unchecked.  Scheduling path used here: a plain nodeSelector pod with
# the same claim - the transcript needed no bypass, which IS the point.
#
# The fix (0d74b69 "fix(csi/node): refuse to stage a single-node volume
# another node holds", PR #109, ships with v0.16.1) must make the
# second node's NodeStageVolume fail FailedPrecondition naming the
# holding node and the kubusan.io/force-activate takeover annotation;
# the Volume CR attach lists must stay one-entry, and the first node's
# mount must stay fully operational.
#
# Expectation: PASS on v0.16.1+, FAIL on m0-2930586 (that failure is
# the bug, not a test bug).  Prints REPRO-K1 PASSED / REPRO-K1 FAILED.

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=lab3-lib.sh
source "${script_dir}/lab3-lib.sh"

ns=k1-repro
img="${lab3_image}"
owner_node=agent1
foreign_node=agent2

fails=0
fail() { echo "FAIL: $*"; fails=$((fails + 1)); }
ok()   { echo "  ok: $*"; }

K() { lab3_ssh server "kubectl $*"; }

cleanup() {
	lab3_ssh server \
		"kubectl delete ns ${ns} --ignore-not-found --wait=false" >/dev/null 2>&1 || true
}
trap cleanup EXIT

echo "=== K1 start $(date -Is) (image ${img})"

# --- fresh namespace ------------------------------------------------------
lab3_ssh server \
	"kubectl delete ns ${ns} --wait=true --timeout=240s 2>/dev/null || true
	 kubectl create ns ${ns}"

# --- RWO volume, active writer on ${owner_node} ----------------------------
lab3_ssh server "kubectl -n ${ns} apply -f -" <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: k1-rwo}
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: kubusan-thin
  resources: {requests: {storage: 2Gi}}
---
apiVersion: v1
kind: Pod
metadata: {name: k1-owner}
spec:
  nodeSelector: {kubernetes.io/hostname: ${owner_node}}
  containers:
    - name: t
      image: ${img}
      imagePullPolicy: IfNotPresent
      command: ["sleep", "3600"]
      volumeMounts: [{name: d, mountPath: /data}]
  volumes: [{name: d, persistentVolumeClaim: {claimName: k1-rwo}}]
EOF
for _ in $(seq 96); do
	[[ "$(K "-n ${ns} get pod k1-owner -o jsonpath={.status.phase} 2>/dev/null")" == Running ]] && break
	sleep 5
done
[[ "$(K "-n ${ns} get pod k1-owner -o jsonpath={.status.phase} 2>/dev/null")" == Running ]] ||
	{ echo "FATAL: owner pod never reached Running"; K "-n ${ns} get events --sort-by=.lastTimestamp" | tail -12; exit 2; }

pv=$(K "-n ${ns} get pvc k1-rwo -o jsonpath={.spec.volumeName}")
echo "--- volume ${pv}"
marker_owner="k1-owner-$RANDOM$RANDOM"
if K "-n ${ns} exec k1-owner -- sh -c 'echo ${marker_owner} > /data/owner.txt; sync; cat /data/owner.txt'" |
	grep -c "${marker_owner}" >/dev/null; then
	ok "owner pod writes/reads ${owner_node}"
else
	fail "owner pod cannot write on ${owner_node}"
fi

attach=$(K "-n kubusan-system get volume ${pv} -o jsonpath={.spec.attachToNodes}")
if [[ "${attach}" == *"${owner_node}"* ]]; then
	ok "attachToNodes=${attach}"
else
	fail "owner node missing from attachToNodes: ${attach}"
fi

# Evidence for the K1 premise: no VolumeAttachment -> the attach layer
# gives the scheduler zero visibility.
va=$(K "get volumeattachment -o name 2>/dev/null | grep ${pv} || true")
[[ -z "${va}" ]] && ok "no VolumeAttachment for ${pv} (attachRequired=false - NodeStageVolume is the only gate)" ||
	echo "  note: unexpected VolumeAttachment ${va}"

# --- second pod with the SAME RWO claim, pinned to ${foreign_node} ---------
echo "--- creating second pod on ${foreign_node} $(date -Is)"
lab3_ssh server "kubectl -n ${ns} apply -f -" <<EOF
apiVersion: v1
kind: Pod
metadata: {name: k1-foreign}
spec:
  nodeSelector: {kubernetes.io/hostname: ${foreign_node}}
  containers:
    - name: t
      image: ${img}
      imagePullPolicy: IfNotPresent
      command: ["sleep", "3600"]
      volumeMounts: [{name: d, mountPath: /data}]
  volumes: [{name: d, persistentVolumeClaim: {claimName: k1-rwo}}]
EOF

dual_rw=no
phase=""
for round in $(seq 36); do
	phase=$(K "-n ${ns} get pod k1-foreign -o jsonpath={.status.phase} 2>/dev/null") || true
	if [[ "${phase}" == Running ]]; then
		dual_rw=yes
		# Bug window confirmed - gather proof and tear down within seconds
		# (dual rw mounts corrupt the file system the longer they live).
		echo "--- t+$((round * 5)): k1-foreign Running on ${foreign_node} -> dual-rw window"
		lab3_ssh "${owner_node}" \
			"findmnt -o TARGET,SOURCE | grep 'kubusan-upper-${pv}' || echo '(no mount found)'" || true
		lab3_ssh "${foreign_node}" \
			"findmnt -o TARGET,SOURCE | grep 'kubusan-upper-${pv}' || echo '(no mount found)'" || true
		break
	fi
	sleep 5
done

if [[ "${dual_rw}" == yes ]]; then
	fail "RWO volume staged rw on ${foreign_node} while ${owner_node} holds it (the K1 bug)"
else
	ok "k1-foreign never reached Running (phase=${phase:-pending}) - staging refused"

	# The refusal must name the holder AND the takeover escape hatch.
	events=$(K "-n ${ns} get events --field-selector involvedObject.name=k1-foreign \
		-o jsonpath='{.items[*].message}' 2>/dev/null" || true)
	csi_logs=$(K "-n kubusan-system logs -l app.kubernetes.io/component=csi-node-plugin \
		--all-containers --prefix --since=5m 2>/dev/null | grep -i FailedPrecondition | tail -5" || true)
	blob="${events}
${csi_logs}"
	echo "--- refusal evidence:"
	printf '%s\n' "${csi_logs:-${events}}" | tail -5
	if [[ "${blob}" == *"FailedPrecondition"* ]] &&
	   [[ "${blob}" == *"${owner_node}"* ]] &&
	   [[ "${blob}" == *"kubusan.io/force-activate"* ]]; then
		ok "FailedPrecondition names ${owner_node} and kubusan.io/force-activate"
	else
		fail "refusal not found (or lacks node/force-activate naming) in pod events + csi-node logs"
	fi

	# Attach lists must have stayed single-node.
	attach_after=$(K "-n kubusan-system get volume ${pv} -o jsonpath={.spec.attachToNodes} 2>/dev/null" || true)
	attached_after=$(K "-n kubusan-system get volume ${pv} -o jsonpath={.status.attachedToNodes} 2>/dev/null" || true)
	n_elem() { printf '%s' "$1" | tr -d '[]" ' | tr ',' '\n' | grep -c . || true; }
	if [[ "$(n_elem "${attach_after}")" == 1 ]] && [[ "${attach_after}" == *"${owner_node}"* ]]; then
		ok "spec.attachToNodes still single-node: ${attach_after}"
	else
		fail "spec.attachToNodes grew on the foreign stage attempt: ${attach_after}"
	fi
	if [[ "$(n_elem "${attached_after}")" == 1 ]] && [[ "${attached_after}" == *"${owner_node}"* ]]; then
		ok "status.attachedToNodes still single-node: ${attached_after}"
	else
		fail "status.attachedToNodes grew on the foreign stage attempt: ${attached_after}"
	fi

	# The owner's mount must be untouched and still usable.
	if lab3_ssh "${owner_node}" "findmnt -n -o TARGET --source /dev/mapper/kubusan-upper-${pv}" |
		grep -c globalmount >/dev/null; then
		ok "${owner_node} globalmount still present"
	else
		fail "${owner_node} lost its globalmount for ${pv}"
	fi
	marker2="k1-after-$RANDOM$RANDOM"
	if K "-n ${ns} exec k1-owner -- sh -c 'echo ${marker2} >> /data/owner.txt; sync; cat /data/owner.txt'" |
		grep -c "${marker2}" >/dev/null; then
		ok "owner pod still writes after the refused foreign attach"
	else
		fail "owner pod write failed after the refused foreign attach"
	fi
fi

# --- teardown ---------------------------------------------------------------
echo "--- teardown $(date -Is)"
cleanup
trap - EXIT

echo
if (( fails )); then
	echo "REPRO-K1: FAILED (${fails} failures - K1 bug present, fixed by PR #109 / v0.16.1)"
	exit 1
fi
echo "REPRO-K1: PASSED"
