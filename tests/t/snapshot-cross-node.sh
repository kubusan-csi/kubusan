# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
#
# This test verifies that a snapshot of a volume that was written on one
# node can be restored and consumed on a different node.  The snapshot
# itself is a read-only thin LV inside the source volume's pool (shared
# storage), and the restore migrates pool activation to the population
# node; the restored volume must then activate wherever its consumer
# runs.  It also verifies that a sparse snapshot restore leaves
# never-written regions of the destination unprovisioned (they read
# back as zero) and that source and destination stay independent.

ksan-supported-modes Thin
ksan-requires-nodes 2 # the whole point is restoring on a second node

src_node=${NODES[0]}
dst_node=${NODES[1]}

# Layout of the source volume (2 GiB):
#   offset 0 MiB      16 MiB of random data
#   offset 100 MiB    its sha256 (64 bytes, easy to re-read after restore)
#   everything else   never written (reads as zero on a thin volume)
sha_offset=$(( 100 * 1024 * 1024 ))

ksan-stage "Creating thin volume and writing to it on node $src_node..."

kubectl create -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: test-pvc-src
spec:
  storageClassName: kubusan-thin
  volumeMode: Block
  accessModes:
    - ReadWriteOnce
  resources:
    requests:
      storage: 2Gi
EOF

ksan-wait-for-pvc-to-be-bound 60 test-pvc-src

kubectl create -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: test-pod-src
spec:
  restartPolicy: Never
  nodeSelector:
    kubernetes.io/hostname: $src_node
  containers:
    - name: container
      image: $TEST_IMAGE
      command:
        - bash
        - -c
        - |
          set -o errexit -o pipefail -o nounset -o xtrace
          dd if=/dev/urandom of=/dev/pvc-src bs=1M count=16 conv=fsync
          sha=\$(dd if=/dev/pvc-src bs=1M count=16 | sha256sum | awk '{print \$1}')
          printf '%s' "\$sha" | dd of=/dev/pvc-src bs=1 seek=${sha_offset} count=64 conv=fsync
      volumeDevices:
        - { name: src, devicePath: /dev/pvc-src }
  volumes:
    - { name: src, persistentVolumeClaim: { claimName: test-pvc-src } }
EOF

ksan-wait-for-pod-to-succeed 120 test-pod-src
kubectl delete pod test-pod-src --timeout=60s

ksan-stage 'Creating snapshot...'
ksan-create-snapshot test-pvc-src test-vs

ksan-stage "Restoring the snapshot on node $dst_node..."

kubectl create -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: test-pvc-dst
spec:
  storageClassName: kubusan-thin
  volumeMode: Block
  dataSource:
    apiGroup: snapshot.storage.k8s.io
    kind: VolumeSnapshot
    name: test-vs
  accessModes:
    - ReadWriteOnce
  resources:
    requests:
      storage: 2Gi
EOF

ksan-wait-for-pvc-to-be-bound 120 test-pvc-dst

kubectl create -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: test-pod-dst
spec:
  restartPolicy: Never
  nodeSelector:
    kubernetes.io/hostname: $dst_node
  containers:
    - name: container
      image: $TEST_IMAGE
      command:
        - bash
        - -c
        - |
          set -o errexit -o pipefail -o nounset -o xtrace
          # The restored data must match its embedded checksum...
          sha=\$(dd if=/dev/pvc-dst bs=1 skip=${sha_offset} count=64)
          [[ "\$sha" == "\$(dd if=/dev/pvc-dst bs=1M count=16 | sha256sum | awk '{print \$1}')" ]]
          # ...and the never-written region must read as zero (a sparse
          # restore leaves it unprovisioned in the destination pool).
          cmp -n $(( 84 * 1024 * 1024 )) /dev/pvc-dst /dev/zero $(( 16 * 1024 * 1024 ))
          # Change the restored volume; the source must not notice (next pod).
          dd if=/dev/urandom of=/dev/pvc-dst bs=1M count=1 seek=200 conv=fsync
      volumeDevices:
        - { name: dst, devicePath: /dev/pvc-dst }
  volumes:
    - { name: dst, persistentVolumeClaim: { claimName: test-pvc-dst } }
EOF

ksan-wait-for-pod-to-succeed 120 test-pod-dst

# The consumer really ran on the second node (the population node is
# allowed — and expected — to be the source pool's node; the volume
# activation must follow the pod afterwards).
[[ "$(kubectl get pod test-pod-dst -o jsonpath='{.spec.nodeName}')" == "$dst_node" ]]
kubectl delete pod test-pod-dst --timeout=60s

ksan-stage 'Validating the source volume is unchanged on node...'

kubectl create -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: test-pod-src-check
spec:
  restartPolicy: Never
  nodeSelector:
    kubernetes.io/hostname: $src_node
  containers:
    - name: container
      image: $TEST_IMAGE
      command:
        - bash
        - -c
        - |
          set -o errexit -o pipefail -o nounset -o xtrace
          sha=\$(dd if=/dev/pvc-src bs=1 skip=${sha_offset} count=64)
          [[ "\$sha" == "\$(dd if=/dev/pvc-src bs=1M count=16 | sha256sum | awk '{print \$1}')" ]]
          # The destination's write at offset 200 MiB did not leak here.
          cmp -n 1048576 /dev/pvc-src /dev/zero $(( 200 * 1024 * 1024 ))
      volumeDevices:
        - { name: src, devicePath: /dev/pvc-src }
  volumes:
    - { name: src, persistentVolumeClaim: { claimName: test-pvc-src } }
EOF

ksan-wait-for-pod-to-succeed 120 test-pod-src-check
kubectl delete pod test-pod-src-check --timeout=60s

ksan-delete-snapshot test-vs
ksan-delete-volume test-pvc-src test-pvc-dst
