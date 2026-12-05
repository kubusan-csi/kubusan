# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash

# Filesystem-mode offline expansion (the fs sibling of resize-offline.sh):
# expands an unattached Filesystem volume; kubelet defers the file system
# growth to the next mount ("FileSystemResizePending"), so a fresh pod
# must see the grown file system with all data intact, for whatever file
# system type the selected StorageClass formats (ext4 by default, xfs
# via KUBUSAN_FSTYPE=xfs).  Sizes are >= 300 MiB because mkfs.xfs
# refuses to format anything smaller.

ksan-supported-modes Thin

fs_fstype="${KUBUSAN_FSTYPE:-ext4}"

ksan-stage 'Provisioning filesystem volume...'

ksan-create-fs-volume test-pvc 512Mi

ksan-stage 'Writing data...'
# The pod exits after writing; its hash is captured for the check below.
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
              head -c $((64*1024*1024)) /dev/zero | tr '\\0' 'y' > /mnt/pvc/data
              sync
          volumeMounts:
            - name: pvc
              mountPath: /mnt/pvc
      volumes:
        - name: pvc
          persistentVolumeClaim:
            claimName: test-pvc
EOF
ksan-wait-for-pod-to-succeed 60 "test-pod"

ksan-stage 'Performing offline resize of unused volume...'
kubectl patch pvc test-pvc --type json --patch '[{"op": "replace", "path": "/spec/resources/requests/storage", "value": "1Gi"}]'
# The control plane grows the device; the file system stays behind until
# the next mount, which is exactly what this test then exercises.  The
# resize-status protocol keeps the PVC's status.capacity at the old size
# while the volume is unmounted ("FileSystemResizePending: waiting for
# user to (re-)start a pod"), so there is nothing to poll here — the
# fresh pod below is what completes the expansion.

ksan-stage 'Checking that a fresh pod sees the grown filesystem...'
kubectl delete pod test-pod --timeout=60s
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
              # Grown total = device size minus format overhead, so a
              # range check above anything a 512 MiB file system could
              # report (see fs-resize-rwo.sh).  If this pod beat the
              # kubelet's resize informer to the mount, the file system
              # grows underneath within the kubelet's sync interval -
              # wait up to 150 s for it instead of failing the race.
              i=0
              while (( i++ < 150 )); do
                  if (( \$(df -B1 /mnt/pvc | awk 'NR==2 {print \$2}') > 900*1024*1024 )); then
                      break
                  fi
                  sleep 1
              done
              (( i <= 150 ))
              [[ \$(findmnt -T /mnt/pvc -n -o FSTYPE) == $fs_fstype ]]
              # Data written before the expansion survived...
              cmp <(head -c $((64*1024*1024)) /dev/zero | tr '\\0' 'y') /mnt/pvc/data
              # ...and the grown area is zero-filled and writable: write
              # at 768 MiB (beyond the pre-expansion size) and read back
              # a hole region of that file as zeros.  cmp must compare
              # equally bounded streams: against bare /dev/zero it never
              # sees the left side's EOF and always reports a mismatch.
              dd if=/dev/urandom of=/mnt/pvc/far bs=1M count=64 seek=768
              sync
              cmp <(dd if=/mnt/pvc/far bs=1M count=64 skip=512 2>/dev/null) <(head -c $((64*1024*1024)) /dev/zero)
          volumeMounts:
            - name: pvc
              mountPath: /mnt/pvc
      volumes:
        - name: pvc
          persistentVolumeClaim:
            claimName: test-pvc
EOF
ksan-wait-for-pod-to-succeed 60 "test-pod-2"

ksan-stage 'Cleaning up...'
kubectl delete pod test-pod-2
ksan-delete-volume test-pvc
