# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
#
# This test verifies that the volume can be accessed consecutively from each
# node. This ensures that there are no LV activation leaks after a node
# finishes accessing the volume.

ksan-supported-modes Linear Thin
ksan-requires-nodes 2 # consecutive cross-node access needs more than one node

ksan-stage 'Creating volume...'
ksan-create-rwx-volume test-pvc 64Mi

for i in "${!NODES[@]}"; do
    ksan-stage "Accessing volume from node ${NODES[i]}..."
    ksan-create-device-pod test-pod --node-selector "${NODES[i]}" \
        --claim test-pvc -- \
        bash -c "set -o errexit -o pipefail -o nounset -o xtrace
dd if=/dev/zero of=/var/pvc bs=1M count=64"

    ksan-wait-for-pod-to-succeed 60 test-pod
    kubectl delete pod test-pod --timeout=60s
done

ksan-delete-volume test-pvc
