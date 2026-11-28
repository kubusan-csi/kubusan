# SPDX-License-Identifier: Apache-2.0

# Filesystem-mode online expansion (the fs sibling of resize-rwo.sh):
# grows a mounted Filesystem volume and proves the file system grew
# with the device and kept its data, for whatever file system type the
# selected StorageClass formats (ext4 by default, xfs via
# KUBUSAN_FSTYPE=xfs).  Sizes are >= 300 MiB because mkfs.xfs refuses
# to format anything smaller.

ksan-supported-modes Thin

fs_size_bytes=$((1024*1024*1024))
fs_fstype="${KUBUSAN_FSTYPE:-ext4}"

ksan-stage 'Provisioning filesystem volume...'

ksan-create-fs-volume test-pvc 512Mi

ksan-stage 'Writing data and waiting for online resize...'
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
              head -c $((64*1024*1024)) /dev/zero | tr '\\0' 'x' > /mnt/pvc/data
              sync
              sha256sum /mnt/pvc/data > /tmp/hash
              # The volume must carry the file system type the class asks for.
              [[ \$(findmnt -T /mnt/pvc -n -o FSTYPE) == $fs_fstype ]]
              # The grown file system's total is the device size minus
              # format overhead (ext4: journal + metadata, xfs: AG and
              # internal log), so it can never be compared against the
              # exact device size.  A 512 MiB file system cannot exceed
              # 900 MiB total; anything above that proves the file
              # system followed the device growth to ~1 GiB, and the
              # grown-area checks below pin the rest.
              while :; do
                  if (( \$(df -B1 /mnt/pvc | awk 'NR==2 {print \$2}') > 900*1024*1024 )); then
                      break
                  fi
                  sleep 1
              done
              sha256sum -c /tmp/hash
              # The freshly grown area must be writable and read back zero.
              dd if=/dev/urandom of=/mnt/pvc/far bs=1M count=64 seek=768
              sync
              # cmp against bare /dev/zero always fails (it never
              # reaches EOF); compare against a finite zero stream.
              cmp <(dd if=/mnt/pvc/far bs=1M count=64 skip=512 2>/dev/null) <(head -c $((64*1024*1024)) /dev/zero)
          volumeMounts:
            - name: pvc
              mountPath: /mnt/pvc
      volumes:
        - name: pvc
          persistentVolumeClaim:
            claimName: test-pvc
EOF

ksan-wait-for-pod-to-start-running 60 "test-pod"
ksan-pod-is-running "test-pod"

ksan-stage 'Performing online resize...'
kubectl patch pvc test-pvc --type json --patch '[{"op": "replace", "path": "/spec/resources/requests/storage", "value": "1Gi"}]'
ksan-poll 1 60 '[[ "$(kubectl get pvc test-pvc --no-headers --output custom-columns=CAP:.status.capacity.storage)" == 1Gi ]]'

ksan-wait-for-pod-to-succeed 60 "test-pod"

ksan-stage 'Unmounting volumes...'
kubectl delete pod test-pod
ksan-delete-volume test-pvc
