# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash

# Linear cannot resize an online image unless we add a dm-linear wrapper.
ksan-supported-modes Thin

ksan-stage 'Provisioning volume...'

ksan-create-rwo-volume test-pvc 64Mi

ksan-stage 'Using pvc in a pod...'
# Nothing in this pod writes, so the entire block should read as all zeroes.
# This tests that expansion works without exposing uninitialized data.
ksan-create-device-pod test-pod --grace 0 --claim test-pvc -- \
    bash -cex "while :; do
    if [[ \$(blockdev --getsize64 /var/pvc) == $((128*1024*1024)) ]]; then
        break
    fi
    sleep 1
done
cmp --bytes $((128*1024*1024)) /dev/zero /var/pvc"

ksan-wait-for-pod-to-start-running 60 "test-pod"
ksan-pod-is-running "test-pod"

ksan-stage 'Performing online resize...'
kubectl patch pvc test-pvc --type json --patch '[{"op": "replace", "path": "/spec/resources/requests/storage", "value": "128Mi"}]'
ksan-poll 1 30 '[[ "$(kubectl get pvc test-pvc --no-headers --output custom-columns=CAP:.status.capacity.storage)" == 128Mi ]]'

ksan-wait-for-pod-to-succeed 60 "test-pod"

ksan-stage 'Unmounting volumes...'
kubectl delete pod test-pod
ksan-delete-volume test-pvc
