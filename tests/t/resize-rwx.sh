# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash

# Linear cannot resize an online image unless we add a dm-linear wrapper.
ksan-supported-modes Thin
ksan-requires-nodes 2 # multi-node RWX mounts need more than one node

ksan-stage 'Provisioning volume...'

ksan-create-rwx-volume test-pvc 64Mi

ksan-stage 'Using pvc from multiple nodes...'
# Nothing in these pods write, so the entire block should read as all zeroes.
# This tests that expansion works without exposing uninitialized data.
for i in "${!NODES[@]}"; do
    ksan-create-device-pod "test-pod-$i" --node "${NODES[i]}" --grace 0 \
        --claim test-pvc -- \
        bash -cex "while :; do
    if [[ \$(blockdev --getsize64 /var/pvc) == $((128*1024*1024)) ]]; then
        break
    fi
    sleep 1
done
# When the node that owns the LVM activation finishes first,
# its pod exit unstages the volume and the activation (plus
# NBD export) migrates to a remaining node through the drain
# handshake: client nodes see a bounded I/O pause, never EIO.
# The integrity check still retries because the fleet needs
# time to settle onto the new export path.  Two consecutive
# clean passes are required so a transient state cannot mask
# exposure of non-zero data.
ok=0
for attempt in \$(seq 45); do
    if cmp --bytes $((128*1024*1024)) /dev/zero /var/pvc; then
        ok=\$((ok + 1))
        if [[ \$ok == 2 ]]; then
            exit 0
        fi
    else
        ok=0
    fi
    sleep 1
done
exit 1"
done

for i in "${!NODES[@]}"; do
    ksan-wait-for-pod-to-start-running 60 "test-pod-$i"
done
for i in "${!NODES[@]}"; do
    ksan-pod-is-running "test-pod-$i"
done

ksan-stage 'Performing online resize...'
kubectl patch pvc test-pvc --type json --patch '[{"op": "replace", "path": "/spec/resources/requests/storage", "value": "128Mi"}]'
ksan-poll 1 30 '[[ "$(kubectl get pvc test-pvc --no-headers --output custom-columns=CAP:.status.capacity.storage)" == 128Mi ]]'

for i in "${!NODES[@]}"; do
    ksan-wait-for-pod-to-succeed 60 "test-pod-$i"
done

ksan-stage 'Unmounting volumes...'
# Issue #72: delete with an explicit positive grace period -- the pod
# spec above asks terminationGracePeriodSeconds: 0, and a zero-grace
# deletion of a running pod can let kubelet skip NodeUnstageVolume and
# wedge the PV.  The rule and its full explanation live in
# tests/t/nbd-pod-restart.sh (identical cleanup pattern).
kubectl delete pod "${NODE_INDICES[@]/#/test-pod-}" --grace-period=30 --timeout=120s
ksan-delete-volume test-pvc
