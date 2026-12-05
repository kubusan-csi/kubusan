# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash

ksan-supported-modes Linear Thin

# Prove that data left behind on a previous LV does not prevent use
# for a new LV.  lvcreate should use -Zy -Wn (forcefully wipe first 4k
# to zero without interactively asking if wiping is okay).  This also
# proves that storage starts life as all zeros when first created, but
# then persists even across unstage; and that kubusan does not try to
# mount any filesystem that a pod may have placed in a block device.

ksan-stage 'Provisioning initial volume...'
ksan-create-rwo-volume test-pvc-1 64Mi

ksan-stage 'Checking volume initial contents and populating it...'

ksan-create-device-pod test-pod-1a --grace 0 --claim test-pvc-1 -- \
    bash -cxe "[[ \$(blockdev --getsize64 /var/pvc) == $((64*1024*1024)) ]] &&
cmp --bytes $((64*1024*1024)) /dev/zero /var/pvc &&
mkfs.ext4 /var/pvc"

ksan-wait-for-pod-to-start-running 60 "test-pod-1a"
ksan-wait-for-pod-to-succeed 60 "test-pod-1a"

ksan-stage 'Checking data persistence...'

kubectl delete pod "test-pod-1a" --timeout=30s
ksan-create-device-pod test-pod-1b --grace 0 --claim test-pvc-1 -- \
    bash -cxe "[[ \$(blockdev --getsize64 /var/pvc) == $((64*1024*1024)) ]] &&
[[ \$(dumpe2fs -h /var/pvc | sed -n '/^Block count: */ s///p') == $((64*1024)) ]]"

ksan-wait-for-pod-to-start-running 60 "test-pod-1b"
ksan-wait-for-pod-to-succeed 60 "test-pod-1b"

ksan-stage 'Removing volume...'

kubectl delete pod "test-pod-1b" --timeout=30s
ksan-delete-volume "test-pvc-1"

ksan-stage 'Provisioning second volume...'
ksan-create-rwo-volume test-pvc-2 64Mi

ksan-stage 'Checking volume initial contents...'

ksan-create-device-pod test-pod-2 --grace 0 --claim test-pvc-2 -- \
    bash -cxe "[[ \$(blockdev --getsize64 /var/pvc) == $((64*1024*1024)) ]] &&
cmp --bytes $((64*1024*1024)) /dev/zero /var/pvc"

ksan-wait-for-pod-to-start-running 60 "test-pod-2"
ksan-wait-for-pod-to-succeed 60 "test-pod-2"

ksan-stage 'Removing volume...'

kubectl delete pod "test-pod-2" --timeout=30s
ksan-delete-volume "test-pvc-2"
