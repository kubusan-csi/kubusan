# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash

ksan-supported-modes Thin
ksan-requires-nodes 3            # one activation owner plus two NBD client nodes
ksan-requires-feature test-image # needs a shell with dd in the test image

# Issue #60: when the last consumer on the node that activates an RWX
# volume's thin LV goes away, the activation (and with it the NBD export)
# must migrate WITHOUT interrupting the I/O of the remaining client nodes:
# the drain handshake asks clients to quiesce and disconnect before the
# backing device is deactivated.  The readers below fail the pod on the
# first dd error (EIO window), and their per-iteration log heartbeat must
# keep advancing (a stack left suspended would hang silently in D state).

ksan-stage 'Provisioning an RWX block volume...'

ksan-create-rwx-volume test-pvc 64Mi

ksan-stage 'Attaching the volume on all nodes with continuous readers...'

# One pod per node; each reads the whole (block) volume in a loop forever
# and exits 1 on the first read error.  Whichever node ends up activating
# the thin LV is discovered from the ThinPoolLv below, and its pod is the
# one deleted to trigger the handoff.
for i in "${!NODES[@]}"; do
    kubectl create -f - <<EOF
    apiVersion: v1
    kind: Pod
    metadata:
      name: test-pod-$i
    spec:
      nodeName: ${NODES[i]}
      restartPolicy: Never
      # The test image's /bin/sh does not exit the loop on SIGTERM (measured
      # ~32 s CRI floor for this loop shape even without any volume on this
      # cluster), which races the cleanup's 30 s delete timeout.  A 2 s grace
      # makes kubelet SIGKILL the loop promptly; it does not affect the
      # heartbeat or EIO assertions below.
      terminationGracePeriodSeconds: 2
      containers:
        - name: reader
          image: $TEST_IMAGE
          command:
            - /bin/sh
            - -c
            - |
              while true; do
                  dd if=/var/pvc of=/dev/null bs=1M count=64 || exit 1
                  echo "iteration done"
                  sleep 1
              done
          volumeDevices:
            - name: pvc
              devicePath: /var/pvc
      volumes:
        - name: pvc
          persistentVolumeClaim:
            claimName: test-pvc
EOF
done

for i in "${!NODES[@]}"; do
    ksan-wait-for-pod-to-start-running 60 "test-pod-$i"
done

# Give every reader a few successful passes (this is also the pre-fix
# steady state: all three read fine while the export serves from the
# activation node).
sleep 10
for i in "${!NODES[@]}"; do
    # a failed reader exits 1, so phase Running == the dd loop survived;
    # (state.running is an object, never the string "true")
    [[ "$(kubectl get pod "test-pod-$i" -o jsonpath='{.status.phase}')" == "Running" ]] || {
        echo "reader test-pod-$i died in the steady state"
        exit 1
    }
    progress=$(kubectl logs --since=15s "test-pod-$i" 2>/dev/null | grep -c '^iteration ' || true)
    [[ "$progress" -ge 3 ]] || {
        echo "reader test-pod-$i is not making progress in the steady state ($progress iterations)"
        exit 1
    }
done

ksan-stage 'Identifying the activation owner...'

pv=$(kubectl get pvc test-pvc -o jsonpath='{.spec.volumeName}')
owner=$(kubectl get --namespace kubusan-system "thinpoollv" "$pv" -o jsonpath='{.status.activeOnNode}')
[[ -n "$owner" ]] || { echo "no activation owner found on thinpoollv $pv"; exit 1; }
echo "thin LV is activated on $owner"

owner_index=-1
for i in "${!NODES[@]}"; do
    [[ "${NODES[i]}" == "$owner" ]] && owner_index=$i
done
[[ $owner_index != -1 ]] || { echo "activation node $owner has no test pod"; exit 1; }

ksan-stage 'Deleting the pod on the activation node (triggers the handoff)...'

kubectl delete pod "test-pod-$owner_index" --wait=true

ksan-stage 'Readers must keep reading, error-free and making progress, for 60 seconds...'

# The drain handshake pauses client I/O only briefly (dm-suspend, export
# teardown, activation on the new owner, reconnect, dm-resume); 60 s of
# continuous error-free reads covers it with wide margins.  A reader that
# saw EIO would have exited 1 and show Terminated/Failed here.  That alone
# is not enough: the issue #60 live failure left the reader's dm stack
# permanently SUSPENDED, which hangs dd uninterruptibly (D state) while the
# pod keeps reporting Running.  So the reader also prints one "iteration"
# log line per completed read, and we require a healthy iteration rate over
# a 40 s window -- a wedged stack produces zero lines.
sleep 60
for i in "${!NODES[@]}"; do
    [[ $i == "$owner_index" ]] && continue
    state=$(kubectl get pod "test-pod-$i" -o jsonpath='{.status.containerStatuses[0].state}')
    [[ "$state" == *"running"* ]] || {
        echo "reader test-pod-$i did not survive the handoff: $state"; exit 1;
    }
    progress=$(kubectl logs --since=40s "test-pod-$i" 2>/dev/null | grep -c '^iteration ' || true)
    [[ "$progress" -ge 10 ]] || {
        echo "reader test-pod-$i made no progress after the handoff ($progress iterations in the last 40 s)"
        exit 1
    }
done

ksan-stage 'Activation must have migrated to a remaining node...'

new_owner=$(kubectl get --namespace kubusan-system "thinpoollv" "$pv" -o jsonpath='{.status.activeOnNode}')
[[ -n "$new_owner" && "$new_owner" != "$owner" ]] || {
    echo "activeOnNode = '$new_owner', expected migration away from '$owner'"; exit 1;
}
echo "activation migrated from $owner to $new_owner"

ksan-stage 'Cleaning up...'

# The remaining readers loop forever by design; tear them down now.
for i in "${!NODES[@]}"; do
    kubectl delete pod "test-pod-$i" --ignore-not-found --timeout=30s
done
