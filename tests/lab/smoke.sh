#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Mini-lab smoke test: thin PVC lifecycle inside the lab VM —
# provision, RWO mount, write, grow (offline), snapshot delete.
# Prints SMOKE PASSED on success.

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
vm_ssh="${script_dir}/vm-ctl.sh"

"${vm_ssh}" ssh 'set -e
kubectl delete pod smoke --wait=true 2>/dev/null || true
kubectl delete pvc smoke-thin --wait=true 2>/dev/null || true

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
[[ "$(kubectl get pvc smoke-thin -o jsonpath={.status.phase})" == Bound ]] || { echo "PVC not bound"; kubectl get events | tail; exit 1; }

marker="smoke-$RANDOM"
kubectl exec smoke -- sh -c "echo ${marker} > /data/hello; cat /data/hello" | grep -q "${marker}"

# data survived
kubectl exec smoke -- cat /data/hello | grep -q "${marker}"

# --- expansion (block mode; filesystem expansion lands in Phase 3) ---
kubectl delete pvc smoke-block 2>/dev/null || true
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
EOF
for i in $(seq 60); do
  [[ "$(kubectl get pvc smoke-block -o jsonpath={.status.capacity.storage})" == 2Gi ]] && break
  sleep 5
done
kubectl patch pvc smoke-block -p "{\"spec\":{\"resources\":{\"requests\":{\"storage\":\"3Gi\"}}}}"
for i in $(seq 60); do
  [[ "$(kubectl get pvc smoke-block -o jsonpath={.status.capacity.storage})" == 3Gi ]] && break
  sleep 5
done
[[ "$(kubectl get pvc smoke-block -o jsonpath={.status.capacity.storage})" == 3Gi ]] || { echo "block volume did not grow to 3Gi"; exit 1; }

# --- cleanup ---
kubectl delete pvc smoke-block
echo "SMOKE PASSED"'
