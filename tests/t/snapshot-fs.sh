# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash

# Filesystem-mode snapshot and restore (the fs sibling of snapshot.sh):
# a snapshot of a mounted Filesystem volume (crash-consistent, issue #85)
# restored while the source is still running must come back with its
# file system and data intact — including on xfs, where the kernel
# refuses to mount the copy while it shares its UUID with the still
# mounted source ("Filesystem has duplicate UUID"), so the driver gives
# restored copies a fresh UUID on first staging.
#
# The file system type follows the selected StorageClass (ext4 by
# default, xfs via KUBUSAN_FSTYPE=xfs); sizes are >= 300 MiB because
# mkfs.xfs refuses to format anything smaller.

ksan-supported-modes Thin

fs_fstype="${KUBUSAN_FSTYPE:-ext4}"

# clean up leftovers of a previously failed run
kubectl delete volumesnapshot test-vs-1 --ignore-not-found >/dev/null 2>&1 || true
kubectl delete pod test-pod test-pod-2 --ignore-not-found >/dev/null 2>&1 || true
kubectl delete pvc test-pvc test-pvc-2 --ignore-not-found >/dev/null 2>&1 || true

ksan-stage 'Provisioning filesystem volume and writing data...'

ksan-create-fs-volume test-pvc 512Mi

kubectl create -f - <<EOF
    apiVersion: v1
    kind: Pod
    metadata:
      name: test-pod
    spec:
      terminationGracePeriodSeconds: 0
      restartPolicy: Never
      containers:
        - name: container
          image: $TEST_IMAGE
          command:
            - bash
            - -cex
            - |
              head -c $((64*1024*1024)) /dev/zero | tr '\\0' 'z' > /mnt/pvc/data
              sync
              sleep infinity
          volumeMounts:
            - name: pvc
              mountPath: /mnt/pvc
      volumes:
        - name: pvc
          persistentVolumeClaim:
            claimName: test-pvc
EOF
ksan-wait-for-pod-to-start-running 60 "test-pod"

ksan-stage 'Snapshotting the mounted volume...'
ksan-create-snapshot test-pvc test-vs-1

ksan-stage 'Restoring the snapshot while the source is still mounted...'
kubectl create -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: test-pvc-2
spec:
  storageClassName: $(ksan-fs-sc)
  accessModes:
    - ReadWriteOnce
  resources:
    requests:
      storage: 512Mi
  volumeMode: Filesystem
  dataSource:
    apiGroup: snapshot.storage.k8s.io
    kind: VolumeSnapshot
    name: test-vs-1
EOF
ksan-wait-for-pvc-to-be-bound 60 "test-pvc-2"

ksan-stage 'Checking the restored filesystem in a second pod...'
kubectl create -f - <<EOF
    apiVersion: v1
    kind: Pod
    metadata:
      name: test-pod-2
    spec:
      terminationGracePeriodSeconds: 0
      restartPolicy: Never
      containers:
        - name: container
          image: $TEST_IMAGE
          command:
            - bash
            - -cex
            - |
              [[ \$(findmnt -T /mnt/pvc -n -o FSTYPE) == $fs_fstype ]]
              cmp <(head -c $((64*1024*1024)) /dev/zero | tr '\\0' 'z') /mnt/pvc/data
          volumeMounts:
            - name: pvc
              mountPath: /mnt/pvc
      volumes:
        - name: pvc
          persistentVolumeClaim:
            claimName: test-pvc-2
EOF
ksan-wait-for-pod-to-succeed 90 "test-pod-2"

ksan-stage 'Cleaning up...'
kubectl delete pod test-pod test-pod-2
ksan-delete-snapshot test-vs-1
ksan-delete-volume test-pvc test-pvc-2
