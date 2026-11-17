#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Mini-lab smoke test (tier T1): full thin-volume lifecycle inside the
# lab VM — provision, RWO mount, write, snapshot, clone, block
# expansion. Prints SMOKE PASSED on success.
#
# Note: snapshots and expansion of *filesystem* volumes are not
# implemented upstream yet, so those legs run against block volumes
# (same as tests/t/snapshot.sh and friends).

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
vm_ssh="${script_dir}/vm-ctl.sh"

"${vm_ssh}" ssh 'set -e
for r in pod/smoke pod/blk-pod pod/clone-pod pvc/smoke-thin pvc/smoke-block pvc/smoke-clone volumesnapshot/smoke-snap; do
  # --wait can hang forever on blocked CSI teardowns (killed pods whose
  # NodeUnpublish never completed); fall back to force-deletion.
  kubectl delete "$r" --wait=true --timeout=90s --ignore-not-found ||
    kubectl delete "$r" --force --grace-period=0 --wait=false --ignore-not-found || true
done

# --- filesystem volume: provision, mount, write -------------------------
kubectl apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: smoke-thin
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
  name: smoke
spec:
  containers:
    - name: t
      image: localhost/kubesan:lab
      command: ["sleep", "3600"]
      volumeMounts: [{name: d, mountPath: /data}]
  volumes:
    - name: d
      persistentVolumeClaim: {claimName: smoke-thin}
EOF
for i in $(seq 90); do
  [[ "$(kubectl get pvc smoke-thin -o jsonpath={.status.phase})" == Bound ]] && \
  [[ "$(kubectl get pod smoke -o jsonpath={.status.phase})" == Running ]] && break
  sleep 5
done
[[ "$(kubectl get pod smoke -o jsonpath={.status.phase})" == Running ]] || \
  { echo "filesystem volume not up"; kubectl get events | tail; exit 1; }

marker="smoke-$RANDOM-$RANDOM"
kubectl exec smoke -- sh -c "echo ${marker} > /data/hello; sync; cat /data/hello" | grep -q "${marker}"

# --- block volume: raw write --------------------------------------------
kubectl apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: smoke-block
spec:
  accessModes: [ReadWriteOnce]
  volumeMode: Block
  storageClassName: kubesan-thin
  resources:
    requests:
      storage: 2Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: blk-pod
spec:
  containers:
    - name: t
      image: localhost/kubesan:lab
      command: ["sleep", "3600"]
      volumeDevices: [{name: d, devicePath: /dev/xblk}]
  volumes:
    - name: d
      persistentVolumeClaim: {claimName: smoke-block}
EOF
for i in $(seq 90); do
  [[ "$(kubectl get pod blk-pod -o jsonpath={.status.phase})" == Running ]] && break
  sleep 5
done
[[ "$(kubectl get pod blk-pod -o jsonpath={.status.phase})" == Running ]] || \
  { echo "block volume not attached"; exit 1; }
kubectl exec blk-pod -- sh -c \
  "echo ${marker} | dd of=/dev/xblk bs=1k count=1 2>/dev/null; sync; dd if=/dev/xblk bs=1k count=1 2>/dev/null" \
  | grep -q "${marker}"

# --- snapshot -------------------------------------------------------------
kubectl apply -f - <<EOF
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: smoke-snap
spec:
  source:
    persistentVolumeClaimName: smoke-block
EOF
for i in $(seq 60); do
  [[ "$(kubectl get volumesnapshot smoke-snap -o jsonpath={.status.readyToUse} 2>/dev/null)" == true ]] && break
  sleep 5
done
[[ "$(kubectl get volumesnapshot smoke-snap -o jsonpath={.status.readyToUse})" == true ]] || \
  { echo "snapshot not ready"; kubectl get volumesnapshotcontents -o yaml | grep -A3 error; exit 1; }

# --- clone from snapshot --------------------------------------------------
# apiGroup must be spelled out in dataSource: without it the object silently
# refers to the core group and the provisioner creates an empty volume.
kubectl apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: smoke-clone
spec:
  accessModes: [ReadWriteOnce]
  volumeMode: Block
  storageClassName: kubesan-thin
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
  containers:
    - name: t
      image: localhost/kubesan:lab
      command: ["sleep", "3600"]
      volumeDevices: [{name: d, devicePath: /dev/xblk}]
  volumes:
    - name: d
      persistentVolumeClaim: {claimName: smoke-clone}
EOF
for i in $(seq 90); do
  [[ "$(kubectl get pod clone-pod -o jsonpath={.status.phase})" == Running ]] && break
  sleep 5
done
[[ "$(kubectl get pod clone-pod -o jsonpath={.status.phase})" == Running ]] || \
  { echo "clone volume not attached"; exit 1; }
kubectl exec clone-pod -- dd if=/dev/xblk bs=1k count=1 2>/dev/null | grep -q "${marker}" \
  || { echo "clone does not contain snapshot data"; exit 1; }

# --- expansion (block; filesystem expansion lands in Phase 3) -----------
kubectl patch pvc smoke-block -p "{\"spec\":{\"resources\":{\"requests\":{\"storage\":\"3Gi\"}}}}"
for i in $(seq 60); do
  [[ "$(kubectl get pvc smoke-block -o jsonpath={.status.capacity.storage})" == 3Gi ]] && break
  sleep 5
done
[[ "$(kubectl get pvc smoke-block -o jsonpath={.status.capacity.storage})" == 3Gi ]] || \
  { echo "block volume did not grow to 3Gi"; exit 1; }

# --- cleanup ---------------------------------------------------------------
kubectl delete pod blk-pod clone-pod --wait=true
kubectl delete pvc smoke-block smoke-clone --wait=true
kubectl delete volumesnapshot smoke-snap --wait=true

echo "SMOKE PASSED"'
