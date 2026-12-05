#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Multi-node smoke test (Tier T2): everything the single-node smoke.sh
# covers plus the cross-node proofs —
#   * one RWO volume cycled through all three nodes (write on A, read on B)
#   * an RWX block volume mounted simultaneously on two DIFFERENT nodes
#     (driver NBD export path), each node reading the other's data
#   * snapshot taken on one node, clone consumed on another
#   * filesystem expansion while mounted on a node
# Prints SMOKE PASSED on success.

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=lab3-lib.sh
source "${script_dir}/lab3-lib.sh"

# The image tag must cross the ssh boundary: the quoted heredoc below is
# executed on the server, so pass the tag via the ssh command line.
lab3_ssh server "KUBUSAN_LAB3_IMAGE_TAG=${image_tag} bash -s" <<'REMOTE'
set -o errexit -o pipefail -o nounset
img="localhost/kubusan:${KUBUSAN_LAB3_IMAGE_TAG:-lab3}"

# Literal twin of the shared lab3-lib.sh helpers -- this whole scenario
# body executes inside the server VM (ssh heredoc), where the lib is not
# sourced. Keep in sync with tests/lab3/lab3-lib.sh (wait_pod_running /
# cleanup_res there; cleanup_res is the strict wait_pod_running's
# delete-side counterpart).
cleanup() {
  local r
  for r in "$@"; do
    # --wait can hang forever on blocked CSI teardowns; force-delete then.
    kubectl delete "$r" --wait=true --timeout=90s --ignore-not-found ||
      kubectl delete "$r" --force --grace-period=0 --wait=false --ignore-not-found || true
  done
}
cleanup pod/rwo-smoke pvc/smoke-rwo pod/rwx-1 pod/rwx-2 pvc/smoke-rwx \
        pod/snap-src pvc/smoke-src volumesnapshot/smoke-snap \
        pod/clone-pod pvc/smoke-clone pod/grow pvc/smoke-grow

wait_pod_running() { # <pod> [rounds]
  local rounds="${2:-48}"
  for _ in $(seq "${rounds}"); do
    [[ "$(kubectl get pod "$1" -o jsonpath={.status.phase} 2>/dev/null)" == Running ]] && return 0
    sleep 5
  done
  echo "pod $1 not Running:"
  kubectl get pod "$1" -o wide
  kubectl get events --sort-by=.lastTimestamp | tail -8
  return 1
}

# --- 1) RWO volume cycled through all three nodes -------------------------
echo "=== RWO handoff across server -> agent1 -> agent2"
kubectl apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: smoke-rwo
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: kubusan-thin
  resources:
    requests:
      storage: 2Gi
EOF
for n in server agent1 agent2; do
  kubectl apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: rwo-smoke
spec:
  nodeSelector:
    kubernetes.io/hostname: ${n}
  containers:
    - name: t
      image: ${img}
      command: ["sleep", "3600"]
      volumeMounts: [{name: d, mountPath: /data}]
  volumes:
    - name: d
      persistentVolumeClaim: {claimName: smoke-rwo}
EOF
  wait_pod_running rwo-smoke 96
  marker="rwo-${n}-$RANDOM$RANDOM"
  echo "${marker}" > "/tmp/mark-${n}"
  kubectl exec rwo-smoke -- sh -c "echo ${marker} > /data/mark-${n}; sync; cat /data/mark-${n}" | grep -q "${marker}"
  echo "--- wrote ${marker} on ${n}"
  # Keep the last pod (on agent2) alive for the cross-node read-back.
  [[ "${n}" == agent2 ]] || kubectl delete pod rwo-smoke --wait=true --timeout=120s
done
# The last node must read what the first two wrote (same data, shared LUN).
for n in server agent1; do
  kubectl exec rwo-smoke -- cat "/data/mark-${n}" 2>/dev/null | grep -q "$(<"/tmp/mark-${n}")" ||
    { echo "marker from ${n} not visible on agent2"; exit 1; }
done
rm -f /tmp/mark-server /tmp/mark-agent1 /tmp/mark-agent2
echo "--- all markers visible on agent2"
cleanup pod/rwo-smoke pvc/smoke-rwo

# --- 2) RWX block volume mounted on two different nodes --------------------
echo "=== RWX cross-node mounts"
kubectl apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: smoke-rwx
spec:
  accessModes: [ReadWriteMany]
  volumeMode: Block
  storageClassName: kubusan-thin
  resources:
    requests:
      storage: 2Gi
EOF
for i in 1 2; do
  n="agent${i}"
  kubectl apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: rwx-${i}
spec:
  nodeSelector:
    kubernetes.io/hostname: ${n}
  containers:
    - name: t
      image: ${img}
      command: ["sleep", "3600"]
      volumeDevices: [{name: d, devicePath: /dev/xblk}]
  volumes:
    - name: d
      persistentVolumeClaim: {claimName: smoke-rwx}
EOF
done
wait_pod_running rwx-1
wait_pod_running rwx-2
# Disjoint 64 KiB regions, one per node, then cross-read. Reads and
# writes MUST use O_DIRECT (same contract as tests/t-data/test-image/
# scripts/mount-rwx-helper.sh): the nodes' page caches are not coherent
# against a shared block device.
m1="rwx1-$RANDOM$RANDOM"; m2="rwx2-$RANDOM$RANDOM"
kubectl exec rwx-1 -- sh -c "printf '%s' ${m1} > /tmp/d; truncate -s 64k /tmp/d;
	dd if=/tmp/d of=/dev/xblk bs=64k seek=0 count=1 oflag=direct 2>/dev/null"
kubectl exec rwx-2 -- sh -c "printf '%s' ${m2} > /tmp/d; truncate -s 64k /tmp/d;
	dd if=/tmp/d of=/dev/xblk bs=64k seek=1 count=1 oflag=direct 2>/dev/null"
# O_DIRECT reads on the raw device are coherent once the volume
# controllers have wired the consumer's dm layers onto the NBD export.
# Measured with a clean cluster: 1 s.  Directly after tearing down the
# previous test's volume the controller path is busy and convergence
# took 3.5-9+ min in practice; on the t2-dmpatch run (2026-11-25) the
# consumer's lower device sat "suspended/zero" (reality-sync) while the
# attach flow loaded tables in place and converged only after ~12 min,
# flapping once mid-window - so loop patiently (~25 min) and report
# wall time.  grep MUST read the full 64k block: grep -q would exit
# early, SIGPIPE the pipe and - with pipefail - report failure even on
# a match.
t0=$(date +%s)
seen=0
for round in $(seq 375); do
  ok1=no ok2=no
  kubectl exec rwx-2 -- dd if=/dev/xblk bs=64k skip=0 count=1 iflag=direct 2>/dev/null |
    grep -c "${m1}" >/dev/null && ok1=yes
  kubectl exec rwx-1 -- dd if=/dev/xblk bs=64k skip=1 count=1 iflag=direct 2>/dev/null |
    grep -c "${m2}" >/dev/null && ok2=yes
  [[ "${ok1}" == yes && "${ok2}" == yes ]] &&
    { seen=1; echo "--- converged after $(( $(date +%s) - t0 ))s"; break; }
  (( round % 16 == 0 )) &&
    echo "--- rwX wait $(( $(date +%s) - t0 ))s (agent2 sees m1: ${ok1}, agent1 sees m2: ${ok2})"
  sleep 4
done
if [[ "${seen}" != 1 ]]; then
  echo "cross-node RWX read failed; diagnostics:"
  echo "--- seek0 as seen by agent2:"
  kubectl exec rwx-2 -- dd if=/dev/xblk bs=64k skip=0 count=1 iflag=direct 2>/dev/null | head -c 48 | od -c | head -3 || true
  echo "--- seek1 as seen by agent1:"
  kubectl exec rwx-1 -- dd if=/dev/xblk bs=64k skip=1 count=1 iflag=direct 2>/dev/null | head -c 48 | od -c | head -3 || true
  exit 1
fi
echo "--- both agents read each other's RWX data"
cleanup pod/rwx-1 pod/rwx-2 pvc/smoke-rwx

# --- 3) snapshot on agent1, clone consumed on agent2 ------------------------
echo "=== snapshot node A -> clone node B"
kubectl apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: smoke-src
spec:
  accessModes: [ReadWriteOnce]
  volumeMode: Block
  storageClassName: kubusan-thin
  resources:
    requests:
      storage: 2Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: snap-src
spec:
  nodeSelector:
    kubernetes.io/hostname: agent1
  containers:
    - name: t
      image: ${img}
      command: ["sleep", "3600"]
      volumeDevices: [{name: d, devicePath: /dev/xblk}]
  volumes:
    - name: d
      persistentVolumeClaim: {claimName: smoke-src}
EOF
wait_pod_running snap-src 96
msnap="snap-$RANDOM$RANDOM"
kubectl exec snap-src -- sh -c "echo ${msnap} | dd of=/dev/xblk bs=1k count=1 conv=fsync 2>/dev/null"
kubectl delete pod snap-src --wait=true --timeout=120s
kubectl apply -f - <<EOF
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: smoke-snap
spec:
  source:
    persistentVolumeClaimName: smoke-src
EOF
# Snapshot creation behind a busy controller queue took >5 min once;
# give it 10.
for _ in $(seq 120); do
  [[ "$(kubectl get volumesnapshot smoke-snap -o jsonpath={.status.readyToUse} 2>/dev/null)" == true ]] && break
  sleep 5
done
[[ "$(kubectl get volumesnapshot smoke-snap -o jsonpath={.status.readyToUse})" == true ]] ||
  { echo "snapshot not ready"; exit 1; }
# apiGroup must be spelled out (see tests/lab README gotchas).
kubectl apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: smoke-clone
spec:
  accessModes: [ReadWriteOnce]
  volumeMode: Block
  storageClassName: kubusan-thin
  resources:
    requests:
      storage: 2Gi
  dataSource:
    apiGroup: snapshot.storage.k8s.io
    kind: VolumeSnapshot
    name: smoke-snap
---
apiVersion: v1
kind: Pod
metadata:
  name: clone-pod
spec:
  nodeSelector:
    kubernetes.io/hostname: agent2
  containers:
    - name: t
      image: ${img}
      command: ["sleep", "3600"]
      volumeDevices: [{name: d, devicePath: /dev/xblk}]
  volumes:
    - name: d
      persistentVolumeClaim: {claimName: smoke-clone}
EOF
wait_pod_running clone-pod 96
kubectl exec clone-pod -- dd if=/dev/xblk bs=1k count=1 2>/dev/null | grep -q "${msnap}" ||
  { echo "clone on agent2 lacks the data snapshotted on agent1"; exit 1; }
echo "--- snapshot from agent1 readable in clone on agent2"
cleanup pod/clone-pod pvc/smoke-clone volumesnapshot/smoke-snap pod/snap-src pvc/smoke-src

# --- 4) filesystem expansion while mounted ----------------------------------
echo "=== expand while mounted (on agent1)"
kubectl apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: smoke-grow
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: kubusan-thin
  resources:
    requests:
      storage: 2Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: grow
spec:
  nodeSelector:
    kubernetes.io/hostname: agent1
  containers:
    - name: t
      image: ${img}
      command: ["sleep", "3600"]
      volumeMounts: [{name: d, mountPath: /data}]
  volumes:
    - name: d
      persistentVolumeClaim: {claimName: smoke-grow}
EOF
wait_pod_running grow 96
mgrow="grow-$RANDOM$RANDOM"
kubectl exec grow -- sh -c "echo ${mgrow} > /data/hello; sync"
kubectl patch pvc smoke-grow -p '{"spec":{"resources":{"requests":{"storage":"3Gi"}}}}'
for _ in $(seq 60); do
  [[ "$(kubectl get pvc smoke-grow -o jsonpath={.status.capacity.storage})" == 3Gi ]] && break
  sleep 5
done
[[ "$(kubectl get pvc smoke-grow -o jsonpath={.status.capacity.storage})" == 3Gi ]] ||
  { echo "volume did not grow to 3Gi"; kubectl get events --field-selector involvedObject.name=smoke-grow | tail; exit 1; }
fs_bytes=0
for _ in $(seq 60); do
  fs_bytes=$(kubectl exec grow -- df -B1 --output=size /data | tail -1)
  [[ "${fs_bytes}" -ge 2500000000 ]] && break
  sleep 5
done
[[ "${fs_bytes}" -ge 2500000000 ]] ||
  { echo "filesystem only ${fs_bytes} bytes inside the pod after expansion"; exit 1; }
kubectl exec grow -- cat /data/hello | grep -q "${mgrow}" ||
  { echo "marker lost after expansion"; exit 1; }
kubectl exec grow -- sh -c "echo after-growth > /data/new; sync; cat /data/new" | grep -q after-growth

cleanup pod/grow pvc/smoke-grow
echo "SMOKE PASSED"
REMOTE
