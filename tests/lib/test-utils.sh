# SPDX-License-Identifier: Apache-2.0

# Usage: ksan-supported-modes [<mode1> ...]
ksan-supported-modes() {
    for allowed in "$@"; do
        # test does not require mode
        if [[ "${allowed,,}" == "any" ]]; then
            return
        fi
        if [[ "$mode" == "${allowed,,}" ]]; then
            return
        fi
    done

    echo "SKIP: test does not support StorageClass mode \"$mode\"" >&2
    exit 77
}

# Usage: ksan-requires-nodes <nodes>
# Declare the minimum number of cluster nodes the test can run with.
# Tests run by tests/run.sh's suite mode are skipped (with reason) when
# the cluster is smaller; elsewhere this is a no-op assertion.
ksan-requires-nodes() {
    [[ $# == 1 ]] || { echo "usage: ksan-requires-nodes <nodes>"; return 2; }

    if (( ${#NODES[@]} < $1 )); then
        echo "SKIP: test requires ${1} nodes, cluster has ${#NODES[@]}" >&2
        exit 77
    fi
}
export -f ksan-requires-nodes

# Usage: ksan-requires-feature <feature>
# Declare a cluster/deployer capability the test needs beyond the plain
# CSI interface. The deployer advertises its capabilities in the
# ksan_features variable (see tests/deployers/*_iface.sh):
#
#   test-image            the dedicated KubeSAN test image with the
#                         test helper binaries/scripts is reachable
#   second-vg             a second volume group 'test-vg2' exists
#   test-vg1              the first volume group is named 'test-vg1'
#                         (tests inspecting LVM names directly)
#   spare-block-device    an unused second block device /dev/vdc exists
#
# Tests run by tests/run.sh's suite mode are skipped (with reason) when
# the feature is not advertised; elsewhere this is a no-op assertion.
ksan-requires-feature() {
    [[ $# == 1 ]] || { echo "usage: ksan-requires-feature <feature>"; return 2; }

    local feature
    for feature in ${ksan_features:-}; do
        if [[ "${feature}" == "$1" ]]; then
            return
        fi
    done

    # shellcheck disable=SC2154  # deploy_tool is provided by run.sh
    echo "SKIP: test requires feature \"$1\", not provided by deployer \"${deploy_tool}\"" >&2
    exit 77
}
export -f ksan-requires-feature

# Usage: ksan-stage <format> <args...>
ksan-stage() {
    (
        set -o errexit -o pipefail -o nounset +o xtrace

        # shellcheck disable=SC2059
        text="$( printf "$@" )"
        text_lower="${text,,}"

        # shellcheck disable=SC2154
        if (( pause_on_stage )); then
            __log_yellow "Pausing before ${text_lower::1}${text:1}"
            __shell 32 false
            if [[ -e "${temp_dir}/retry" || -e "${temp_dir}/cancel" ]]; then
                exit 1
            fi
        fi

        printf "\033[36m--- [%6.1f] %s\033[0m\n" "$( __elapsed )" "${text}"
    )
}

# Usage: ksan-create-volume <name> <size> <access>
ksan-create-volume() {
    [[ $# == 3 ]] || { echo "usage: $FUNCNAME name size access"; return 1; }

    name=$1
    size=$2
    access=$3

    kubectl create -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: $name
spec:
  storageClassName: kubesan-$mode
  accessModes:
    - $access
  resources:
    requests:
      storage: $size
  volumeMode: Block
EOF

    ksan-wait-for-pvc-to-be-bound 60 "$name"
}
export -f ksan-create-volume

# Usage: ksan-create-rwo-volume <name> <size>
ksan-create-rwo-volume() {
    [[ $# == 2 ]] || { echo "usage: $FUNCNAME name size"; return 1; }
    ksan-create-volume "$@" ReadWriteOnce
}
export -f ksan-create-rwo-volume

# Usage: ksan-create-rwx-volume <name> <size>
ksan-create-rwx-volume() {
    [[ $# == 2 ]] || { echo "usage: $FUNCNAME name size"; return 1; }
    ksan-create-volume "$@" ReadWriteMany
}
export -f ksan-create-rwx-volume

# Usage: ksan-create-fs-volume <name> <size>
ksan-create-fs-volume() {
    [[ $# == 2 ]] || { echo "usage: $FUNCNAME name size"; return 1; }

    name=$1
    size=$2

    ksan-stage "Creating Filesystem volume \"$name\"..."

    kubectl create -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: $name
spec:
  storageClassName: kubesan-$mode
  accessModes:
    - ReadWriteOnce
  resources:
    requests:
      storage: $size
  volumeMode: Filesystem
EOF

    ksan-wait-for-pvc-to-be-bound 60 "$name"
}
export -f ksan-create-fs-volume

# Usage: ksan-fill-volume <name> <size_mb>
ksan-fill-volume() {
    [[ $# == 2 ]] || { echo "usage: $FUNCNAME name size_mb"; return 1; }

    name=$1
    size_mb=$2

    ksan-stage "Writing random data to volume \"$name\"..."

    kubectl create -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: test-pod
spec:
  restartPolicy: Never
  containers:
    - name: container
      image: $TEST_IMAGE
      command:
        - bash
        - -c
        - |
          set -o errexit -o pipefail -o nounset -o xtrace
          dd if=/dev/urandom of=/var/pvc conv=fsync bs=1M count=$size_mb
      volumeDevices:
        - { name: $name, devicePath: /var/pvc }
  volumes:
    - { name: $name, persistentVolumeClaim: { claimName: $name } }
EOF

    ksan-wait-for-pod-to-succeed 60 test-pod
    kubectl delete pod test-pod --timeout=60s
}
export -f ksan-fill-volume

# Usage: ksan-create-snapshot <volume> <snapshot>
ksan-create-snapshot() {
    [[ $# == 2 ]] || { echo "usage: $FUNCNAME volume snapshot"; return 1; }

    volume=$1
    snapshot=$2

    kubectl create -f - <<EOF
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: $snapshot
spec:
  volumeSnapshotClassName: kubesan.gitlab.io
  source:
    persistentVolumeClaimName: $volume
EOF

    ksan-wait-for-vs-to-be-bound 60 "$snapshot"
}
export -f ksan-create-snapshot

# Usage: ksan-delete-snapshot <snapshot>
ksan-delete-snapshot() {
    [[ $# == 1 ]] || { echo "usage: $FUNCNAME snapshot"; return 1; }
    snapshot=$1

    ksan-stage "Deleting snapshot \"$snapshot\"..."
    kubectl delete --cascade=foreground --timeout=60s volumesnapshot "$snapshot"
}
export -f ksan-delete-snapshot

# Usage: ksan-delete volume <volume> [<volume2> ...]
ksan-delete-volume() {
    [[ $# > 0 ]] || { echo "usage: $FUNCNAME volume..."; return 1; }

    ksan-stage "Deleting volumes..."

    # PVCs deletion is immediate but PVs only disappear after CSI DeleteVolume
    # completes successfully. Wait for PVs so that there is no more CSI
    # activity.
    pvs=$(kubectl get pvc "$@" --no-headers -o custom-columns=PV:.spec.volumeName | tr '\n' ' ')
    kubectl delete pvc "$@" --timeout=30s
    ksan-poll 1 30 "[[ -z \"\$(kubectl get --no-headers pv $pvs --ignore-not-found)\" ]]"
}
export -f ksan-delete-volume

# Usage: ksan-get-condition <kind> <name> <condition>
ksan-get-condition() {
    local kind="$1"
    local name="$2"
    local condition="$3"

    kubectl get --namespace kubesan-system "${kind}" "${name}" --output jsonpath="{.status.conditions[?(.type==\"${condition}\")].status}"
}
export -f ksan-get-condition
