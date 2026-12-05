# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash

# This test checks that RWX connections survive pod restarts.  This
# works for both the secondary node (the NBD client connection is
# independent of the pod once started; and the new pod sees the
# existing client), and the primary node (the NBD server has a
# graceful shutdown that waits for all clients to first disconnect
# before the new pod starts a new server that clients can connect to).
ksan-supported-modes Linear Thin
ksan-requires-nodes 2 # restarts node managers on two different nodes

ksan-stage 'Provisioning volume...'
ksan-create-rwx-volume test-pvc 64Mi

ksan-stage 'Mounting volume read-write on all nodes...'

start_pod() {
    kubectl create -f - <<EOF
    apiVersion: v1
    kind: Pod
    metadata:
      name: test-pod-$i
    spec:
      nodeName: ${NODES[i]}
      terminationGracePeriodSeconds: 0
      restartPolicy: Never
      containers:
        - name: test
          image: $TEST_IMAGE
          command:
            - sh
            - -c
            - "while :; do dd if=/dev/urandom of=/var/pvc count=1 bs=64k status=none || exit; sleep 1; done"
          volumeDevices:
            - name: pvc
              devicePath: /var/pvc
      volumes:
        - name: pvc
          persistentVolumeClaim:
            claimName: test-pvc
EOF
}

# Stagger the starts, to ensure only node 0 is running an NBD server
for i in "${!NODES[@]}"; do
    start_pod $i
    ksan-wait-for-pod-to-start-running 60 "test-pod-$i"
done

# find_manager <idx>: return the name of the node manager pod on node idx
find_manager() {
    kubectl --namespace kubusan-system get pods --output name \
            --field-selector spec.nodeName=${NODES[$1]} \
            --selector app.kubernetes.io/component=node-controller-manager
}

ksan-stage 'Forcing restart of secondary node manager...'
# Kill the node manager...
victim=$(find_manager 1)
kubectl delete --namespace kubusan-system ${victim} --timeout=30s

# ...then wait for the DaemonSet to respawn its replacement
ksan-poll 1 30 "[[ \$(find_manager 1 | wc -l) == 1 && \$(find_manager 1) != ${victim} ]]"

ksan-stage 'Ensuring pods survived...'
sleep 2
for i in "${!NODES[@]}"; do
    ksan-pod-is-running "test-pod-$i"
done

ksan-stage 'Forcing restart of primary node manager...'
# Kill the node manager...
victim=$(find_manager 0)
kubectl delete --namespace kubusan-system ${victim} --timeout=30s

# ...then wait for the DaemonSet to respawn its replacement
ksan-poll 1 30 "[[ \$(find_manager 0 | wc -l) == 1 && \$(find_manager 0) != ${victim} ]]"

ksan-stage 'Ensuring pods survived...'
sleep 2
for i in "${!NODES[@]}"; do
    ksan-pod-is-running "test-pod-$i"
done

ksan-stage 'Unmounting volume from all nodes...'

# Issue #72: the test pods ask for terminationGracePeriodSeconds: 0 (see
# start_pod above), and a zero-grace deletion lets kubelet drop the pods
# without ever calling NodeUnstageVolume -- the same failure mode as force
# deletion (see the NF-16 live-run finding in
# internal/manager/node/volume_node_controller.go).  The Volume CR then keeps
# a stale spec.attachToNodes entry, DeleteVolume answers FailedPrecondition
# "volume is still staged", and the PV stays Released until the stale-attach
# sweeper (issue #44) reclaims the entry at its ~10 min grace.  That
# self-healing is fine in principle but far slower than the 30 s PV wait of
# ksan-delete-volume, which made this test intermittently FAIL on the
# 3-node OCP cluster (seen 3x on lab A (OpenShift bare metal), exact
# reproduction 2026-11-25).
#
# Fix (cleanup path only; the test itself never deletes these pods, so the
# pod spec stays untouched): delete with an explicit positive grace period.
# Nothing traps SIGTERM, so the pods still die just as fast, but kubelet now
# runs the normal teardown path and NodeUnstageVolume reaches the driver
# before the volume is deleted.
kubectl delete pod "${NODE_INDICES[@]/#/test-pod-}" --grace-period=30 --timeout=120s

# Safety net for the same issue: the missed-NodeUnstageVolume race lives in
# kubelet, so this test cannot rule it out.  If the wedge signature appears
# (PV stuck Released while the Volume CR still lists spec.attachToNodes),
# do not fail like the generic 30 s wait of ksan-delete-volume would --
# wait the stale-attach sweep out instead.  Timing (measured live on
# lab A 2026-11-25): the sweep first marks the volume stale up to ~5 min
# after the pod is gone (it piggybacks on Volume reconciles 5 min apart),
# reclaims only once the stale observation is older than the 10 min grace
# AND survives a second pass, and the provisioner then needs one more
# DeleteVolume retry -- so allow ~25 min of patience.  Any other kind of
# wedge still fails fast with the same 30 s bound as before; the test's
# assertions are unchanged.
pv=$(kubectl get pvc test-pvc -o jsonpath='{.spec.volumeName}')
ksan-stage 'Deleting volumes...'
kubectl delete pvc test-pvc --timeout=30s
if ! ksan-poll 1 30 "[[ -z \"\$(kubectl get --no-headers pv $pv --ignore-not-found)\" ]]"; then
    if [[ -n "$(kubectl get --no-headers pv "$pv" --ignore-not-found)" ]]; then
        stale_nodes=$(kubectl get --namespace kubusan-system volumes.kubusan.io "$pv" -o jsonpath='{.spec.attachToNodes}' 2>/dev/null)
        { [[ "$(kubectl get pv "$pv" -o jsonpath='{.status.phase}')" == Released ]] && [[ -n "$stale_nodes" ]]; } || {
            echo "PV $pv was not deleted after 30 s without the issue #72 stale-attach signature"
            exit 1
        }
        echo "issue #72: stale attachToNodes [$stale_nodes] on volume $pv; waiting for the stale-attach sweep (issue #44) to reclaim it (up to ~25 min)..."
        ksan-poll 15 100 "[[ -z \"\$(kubectl get --no-headers pv $pv --ignore-not-found)\" ]]" || {
            echo "the stale attach on volume $pv was not reclaimed within ~25 min"
            exit 1
        }
        kubectl get events --namespace kubusan-system --field-selector reason=ReclaimedStaleAttach --sort-by=.lastTimestamp | tail -n 3
    fi
fi
