#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# K3 canonical repro: clone / snapshot-restore from an IN-USE RWX source
# (v0.16.1 gate).
#
# The original K3 sweep only snapshotted idle sources - that was the
# blind spot hiding finding K3: while a clone exists, the source pool
# carries an active "clone-" LV, and every source-Volume reconcile in
# that window ran InterestedNodes over the source's (2-entry) attach
# list and clobbered it (unit-proven [agent1 agent2] -> [agent2 ""];
# live on m0-2930586: the owner vanished from spec.attachToNodes, its
# node-manager started force-removing the source's dm upper device
# under a live writer, and the writer logged tens of EIO writes).
#
# The fix (cd37410 "fix(manager): stop InterestedNodes from clobbering
# the caller's attach list", PR #109, ships with v0.16.1):
#   * the owner node stays in spec.attachToNodes for the whole copy;
#   * zero dmsetup-remove events for the source upper device in the
#     node-manager log window;
#   * the live O_DIRECT writer logs zero failed writes.
#
# Lesson baked in: the writer's pod log is saved to the evidence dir
# BEFORE any namespace deletion (m0 run lost evidence that way).
#
# Expectation: PASS on v0.16.1+, FAIL on m0-2930586.
# Prints REPRO-K3 PASSED / REPRO-K3 FAILED.

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=lab3-lib.sh
source "${script_dir}/lab3-lib.sh"

ns=k3-repro
img="${lab3_image}"
evidence="${KUBUSAN_LAB3_EVIDENCE_DIR:-/tmp/lab3-repro-evidence}"
mkdir -p "${evidence}"

fails=0
fail() { echo "FAIL: $*"; fails=$((fails + 1)); }
ok()   { echo "  ok: $*"; }

K() { lab3_ssh server "kubectl $*"; }
apply() { sed "s|@IMG@|${img}|" | lab3_ssh server "kubectl -n ${ns} apply -f -"; }

err_count() { # <pod> -> number of ERR lines in its writer log
	K "-n ${ns} logs $1 2>/dev/null | grep -c ERR || true"
}
save_logs() { # pod logs must hit disk BEFORE namespace deletion (host!)
	lab3_ssh server "kubectl -n ${ns} logs k3-writer" >"${evidence}/k3-writer-$(date +%s).log" || true
}
cleanup() {
	lab3_ssh server \
		"kubectl delete ns ${ns} --ignore-not-found --wait=false" >/dev/null 2>&1 || true
}
trap cleanup EXIT

echo "=== K3 start $(date -Is) (image ${img}, evidence ${evidence})"
lab3_ssh server \
	"kubectl delete ns ${ns} --wait=true --timeout=240s 2>/dev/null || true
	 kubectl create ns ${ns}"

# --- source: RWX block volume, consumers on agent1 + agent2 ----------------
# Two entries in spec.attachToNodes are what triggers the clobbering
# reconcile, so the source carries two consumer pods before the writer
# starts.  The writer then runs on whichever node OWNS the activation -
# the export host is decided by the controllers, so it is discovered,
# not assumed.
apply <<'EOF'
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: k3-src}
spec: {accessModes: [ReadWriteMany], volumeMode: Block, storageClassName: kubusan-thin, resources: {requests: {storage: 2Gi}}}
---
apiVersion: v1
kind: Pod
metadata: {name: k3-consumer-a1}
spec:
  nodeSelector: {kubernetes.io/hostname: agent1}
  containers:
    - {name: t, image: @IMG@, imagePullPolicy: IfNotPresent, command: ["sleep","3600"],
       volumeDevices: [{name: d, devicePath: /dev/xblk}]}
  volumes: [{name: d, persistentVolumeClaim: {claimName: k3-src}}]
---
apiVersion: v1
kind: Pod
metadata: {name: k3-consumer-a2}
spec:
  nodeSelector: {kubernetes.io/hostname: agent2}
  containers:
    - {name: t, image: @IMG@, imagePullPolicy: IfNotPresent, command: ["sleep","3600"],
       volumeDevices: [{name: d, devicePath: /dev/xblk}]}
  volumes: [{name: d, persistentVolumeClaim: {claimName: k3-src}}]
EOF
for _ in $(seq 96); do
	[[ "$(K "-n ${ns} get pod k3-consumer-a2 -o jsonpath={.status.phase} 2>/dev/null")" == Running ]] && break
	sleep 5
done

pvs=$(K "-n ${ns} get pvc k3-src -o jsonpath={.spec.volumeName}")
export_cr=$(K "-n kubusan-system get volume ${pvs} -o jsonpath={.status.nbdExport}")
owner=${export_cr%%-thin-*}
echo "--- source ${pvs} export=${export_cr} owner=${owner}"
[[ -n "${owner}" ]] || { echo "FATAL: source has no NBD export yet"; exit 2; }

# --- continuous O_DIRECT writer ON THE OWNER node --------------------------
apply <<EOF
apiVersion: v1
kind: Pod
metadata: {name: k3-writer}
spec:
  nodeSelector: {kubernetes.io/hostname: ${owner}}
  containers:
    - name: w
      image: ${img}
      imagePullPolicy: IfNotPresent
      command:
        - /bin/sh
        - -c
        - |
          dd if=/dev/urandom of=/dev/xblk bs=1M count=200 oflag=direct 2>/dev/null
          i=0
          while true; do
            i=\$((i+1)); s=\$(date +%s.%N)
            if dd if=/dev/zero of=/dev/xblk bs=64k count=1 seek=\$((i % 64)) oflag=direct conv=notrunc 2>/tmp/e; then
              echo "w\$i ok t=\$s"
            else
              echo "w\$i ERR t=\$s end=\$(date +%s.%N) err=\$(cat /tmp/e)"
            fi
            sleep 0.3
          done
      volumeDevices: [{name: d, devicePath: /dev/xblk}]
  volumes: [{name: d, persistentVolumeClaim: {claimName: k3-src}}]
EOF
for _ in $(seq 96); do
	[[ "$(K "-n ${ns} get pod k3-writer -o jsonpath={.status.phase} 2>/dev/null")" == Running ]] && break
	sleep 5
done
sleep 15
ok "writer running on owner ${owner}, $(err_count k3-writer) ERR lines so far"

# --- snapshot + restore to a third PVC while the source is hot -------------
err_baseline=$(err_count k3-writer)
t0=$(date +%s)
echo "--- snapshot of the IN-USE source $(date -Is)"
K "-n ${ns} apply -f -" <<EOF
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata: {name: k3-snap}
spec: {source: {persistentVolumeClaimName: k3-src}}
EOF
for _ in $(seq 120); do
	[[ "$(K "-n ${ns} get volumesnapshot k3-snap -o jsonpath={.status.readyToUse} 2>/dev/null")" == true ]] && break
	sleep 5
done
[[ "$(K "-n ${ns} get volumesnapshot k3-snap -o jsonpath={.status.readyToUse} 2>/dev/null")" == true ]] ||
	{ echo "FATAL: snapshot never became ready"; exit 2; }

echo "--- RESTORE to a third PVC (consumer on server) $(date -Is)"
apply <<'EOF'
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: k3-clone}
spec:
  accessModes: [ReadWriteOnce]
  volumeMode: Block
  storageClassName: kubusan-thin
  resources: {requests: {storage: 2Gi}}
  dataSource: {apiGroup: snapshot.storage.k8s.io, kind: VolumeSnapshot, name: k3-snap}
---
apiVersion: v1
kind: Pod
metadata: {name: k3-clone-srv}
spec:
  nodeSelector: {kubernetes.io/hostname: server}
  containers:
    - {name: t, image: @IMG@, imagePullPolicy: IfNotPresent, command: ["sleep","3600"],
       volumeDevices: [{name: d, devicePath: /dev/xblk}]}
  volumes: [{name: d, persistentVolumeClaim: {claimName: k3-clone}}]
EOF

# --- sample the source attach list every 2 s through the copy --------------
samples="${evidence}/k3-samples-$(date +%s).log"
owner_dropped=no
consumer=""
for _ in $(seq 150); do
	consumer=$(K "-n ${ns} get pod k3-clone-srv -o jsonpath={.status.phase} 2>/dev/null") || true
	attach=$(K "-n kubusan-system get volume ${pvs} -o jsonpath={.spec.attachToNodes} 2>/dev/null") || true
	echo "t+$(( $(date +%s) - t0 ))s consumer=${consumer:-pending} srcAttach=${attach}" | tee -a "${samples}"
	if ! printf '%s' "${attach}" | tr -d '[]' | tr ',' '\n' | grep -qx "\"${owner}\""; then
		owner_dropped=yes
	fi
	[[ "${consumer}" == Running ]] && break
	sleep 2
done
# Copy done (thin snapshots materialise around the clone's first mount);
# keep sampling a little longer so a late clobber still lands in the log.
for _ in $(seq 10); do
	attach=$(K "-n kubusan-system get volume ${pvs} -o jsonpath={.spec.attachToNodes} 2>/dev/null") || true
	echo "t+$(( $(date +%s) - t0 ))s postconsumer srcAttach=${attach}" | tee -a "${samples}"
	if ! printf '%s' "${attach}" | tr -d '[]' | tr ',' '\n' | grep -qx "\"${owner}\""; then
		owner_dropped=yes
	fi
	sleep 2
done
[[ "${consumer}" == Running ]] || fail "clone consumer never reached Running"

# --- assertions (writer log saved FIRST - lesson from the m0 run) ----------
save_logs
if [[ "${owner_dropped}" == no ]]; then
	ok "owner ${owner} stayed in spec.attachToNodes through the whole copy"
else
	fail "owner ${owner} dropped from the source's spec.attachToNodes during the copy (see ${samples})"
fi

# dmsetup-remove events for the SOURCE upper device on the owner node,
# limited to the copy window.
dur=$(( $(date +%s) - t0 + 5 ))
nm=$(K "-n kubusan-system get pods -o wide --no-headers -l app.kubernetes.io/component=node-controller-manager --field-selector spec.nodeName=${owner} | awk '{print \$1}'")
dmremoves=$(K "-n kubusan-system logs ${nm} -c manager --since=${dur}s 2>/dev/null | grep \"kubusan-upper-${pvs}\" | grep -icE '\"remove\"|remove ioctl|remove failed' || true")
if [[ "${dmremoves}" == 0 ]]; then
	ok "zero dmsetup-remove events for kubusan-upper-${pvs} in the ${dur}s window"
else
	fail "${dmremoves} dmsetup-remove event(s) for the source upper device during the copy"
	K "-n kubusan-system logs ${nm} -c manager --since=${dur}s 2>/dev/null | grep \"kubusan-upper-${pvs}\" | grep -iE '\"remove\"|remove ioctl|remove failed' | head -5" || true
fi

err_final=$(err_count k3-writer)
if [[ "${err_final}" == "${err_baseline}" ]]; then
	ok "writer logged zero failed writes through snapshot + copy"
else
	fail "writer logged $((err_final - err_baseline)) ERR writes during the copy (baseline ${err_baseline}, final ${err_final})"
fi

echo "--- teardown $(date -Is)"
cleanup
trap - EXIT

echo
if (( fails )); then
	echo "REPRO-K3: FAILED (${fails} failures - K3 bug present, fixed by PR #109 / v0.16.1)"
	exit 1
fi
echo "REPRO-K3: PASSED"
