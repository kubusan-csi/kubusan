# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
#
# This test verifies that the volume can be accessed consecutively from each
# node. This ensures that there are no LV activation leaks after a node
# finishes accessing the volume.

ksan-supported-modes Linear Thin
ksan-requires-nodes 2 # consecutive cross-node access needs more than one node

# mkfs.xfs refuses to format volumes below 300 MiB.
size=64Mi
[[ "${KUBUSAN_FSTYPE:-ext4}" == ext4 ]] || size=512Mi

ksan-create-fs-volume test-pvc "$size"

for i in "${!NODES[@]}"; do
    ksan-stage "Accessing volume from node ${NODES[i]}..."
    kubectl create -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: test-pod
spec:
  restartPolicy: Never
  nodeSelector:
    kubernetes.io/hostname: ${NODES[i]}
  containers:
    - name: container
      image: $TEST_IMAGE
      command:
        - bash
        - -c
        - |
          set -o errexit -o pipefail -o nounset -o xtrace
          [[ \$(wc -l /mnt/node-name | cut -d' ' -f1) -eq $i ]]
          echo "${NODES[i]}" >>/mnt/node-name
      volumeMounts:
        - name: test-pvc
          mountPath: /mnt
  volumes:
    - name: test-pvc
      persistentVolumeClaim:
        claimName: test-pvc
EOF

    ksan-wait-for-pod-to-succeed 60 test-pod
    kubectl delete pod test-pod --timeout=60s
done

ksan-delete-volume test-pvc
