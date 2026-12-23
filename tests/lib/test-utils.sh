# SPDX-License-Identifier: Apache-2.0

# Source of the assert_differ helper for in-pod data-isolation checks
# (issue #559).  The previous `! cmp` pattern was inert: bash exempts
# negated commands from `set -o errexit` and `!` normalizes the exit
# status to 0, so a test pod continued (and succeeded) even when the
# data stayed identical or cmp hit an I/O error - both read as
# "different".  assert_differ accepts only cmp's differ verdict
# (exit 1); exit 0 (identical) and >=2 (I/O or usage error) return
# non-zero from the function, and errexit then ends the pod script.
# The value is deliberately ONE line: it is expanded into the
# unquoted heredocs of the test pod specs, where a continuation line
# at column 0 would break the YAML block scalar.  Bash does not
# re-scan expansion results, so the literal "$@" survives injection.
# Usage inside a pod script: assert_differ [<cmp options>] A B
# shellcheck disable=SC2089,SC2090  # quoted source is the point here
ksan_pod_assert_differ='assert_differ() { local rc=0; cmp "$@" || rc=$?; if (( rc != 1 )); then echo "ASSERTION FAILED: cmp exited $rc, expected 1 (the data must differ)" >&2; return 1; fi; }'
export ksan_pod_assert_differ

# Usage: ksan-supported-modes [<mode1> ...]
# Declarative attribute, evaluated by the shared eligibility engine
# (tests/lib/eligibility.sh, issue #562). SKIP means RETURN code 77,
# never `exit`: the classic runner evaluates this line inside run.sh
# itself, and the old bare `exit 77` aborted the whole catalog before
# its skip accounting. Inside a test body sourced under errexit the
# return still aborts the (sub)shell that sources it, so the classic
# per-test verdict is unchanged.
ksan-supported-modes() {
    local allowed
    for allowed in "$@"; do
        # test does not require mode
        if [[ "${allowed,,}" == "any" ]]; then
            return 0
        fi
        if [[ "${mode:-}" == "${allowed,,}" ]]; then
            return 0
        fi
    done

    echo "SKIP: test does not support StorageClass mode \"${mode:-unset}\"" >&2
    return 77
}

# Usage: ksan-requires-nodes <nodes>
# Declare the minimum number of cluster nodes the test can run with.
# Skips (return 77, with reason) when the cluster is smaller. Evaluated
# by the shared eligibility engine and again when the test body runs.
# The classic runner pre-checks before its temporary cluster exists, so
# an unknown node inventory (NODES not set at all) defers to that
# authoritative in-run evaluation instead of tripping nounset or
# skipping on a phantom 0 nodes (issue #562).
ksan-requires-nodes() {
    [[ $# == 1 ]] || { echo "usage: ksan-requires-nodes <nodes>"; return 2; }

    [[ -z "${NODES+x}" ]] && return 0

    if (( ${#NODES[@]} < $1 )); then
        echo "SKIP: test requires ${1} nodes, cluster has ${#NODES[@]}" >&2
        return 77
    fi
}
export -f ksan-requires-nodes

# Usage: ksan-requires-feature <feature>
# Declare a cluster/deployer capability the test needs beyond the plain
# CSI interface. The deployer advertises its capabilities in the
# ksan_features variable (see tests/deployers/*_iface.sh):
#
#   test-image            the dedicated KubuSAN test image with the
#                         test helper binaries/scripts is reachable
#   second-vg             a second volume group 'test-vg2' exists
#   test-vg1              the first volume group is named 'test-vg1'
#                         (tests inspecting LVM names directly)
#   spare-block-device    an unused second block device exists; tests use
#                         ${KSAN_SPARE_DEVICE:-/dev/vdc}, so set that
#                         variable when the spare is elsewhere
#
# Tests run by the eligibility engine (tests/lib/eligibility.sh) are
# skipped (return 77, with reason -- issue #562) when the feature is
# not advertised; the deployer advertises from the very start, so this
# attribute needs no deferral.
ksan-requires-feature() {
    [[ $# == 1 ]] || { echo "usage: ksan-requires-feature <feature>"; return 2; }

    local feature
    for feature in ${ksan_features:-}; do
        if [[ "${feature}" == "$1" ]]; then
            return 0
        fi
    done

    # shellcheck disable=SC2154  # deploy_tool is provided by run.sh
    echo "SKIP: test requires feature \"$1\", not provided by deployer \"${deploy_tool:-unknown}\"" >&2
    return 77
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

        # Locale-pinned float stamp (issue #580, see tests/lib/logs.sh).
        LC_ALL=C printf "\033[36m--- [%6.1f] %s\033[0m\n" "$( __elapsed )" "${text}"
    )
}

# Usage: ksan-create-volume <name> <size> <access>
# The StorageClass is kubusan-$mode where $mode is the suite's volume
# mode exported by tests/run.sh (thin) -- NOT the <access> argument; a
# test-local "mode" would shadow it through bash's dynamic scoping
# (issue #348).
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
  storageClassName: kubusan-$mode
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

# Usage: ksan-fs-sc
# Echo the StorageClass used for Filesystem volumes.  Defaults to the
# mode's class (which formats ext4); set KUBUSAN_FSTYPE (currently ext4
# or xfs) to select a class created on demand with that file system
# type, or KUBUSAN_FS_SC to name a class directly.
#
# Issue #561, two failure modes this function must not repeat:
#   * The on-demand fixture is named per mode (kubusan-$mode-$fstype)
#     and carries the suite's mode, so a Linear run can never reuse a
#     Thin fixture class.  An existing same-named class is reused only
#     when its mode, fstype AND volume group all match; a conflicting
#     (stale or foreign) class is replaced, never silently exercised.
#   * Callers expand $(ksan-fs-sc) directly into PVC YAML heredocs, so
#     all progress (ksan-stage) and kubectl create/delete confirmations
#     go to stderr: stdout carries exactly the one-line class name.
# Verified offline by tests/lib/fs_sc_test.sh.
ksan-fs-sc() {
    if [[ -n "${KUBUSAN_FS_SC:-}" ]]; then
        echo "$KUBUSAN_FS_SC"
        return
    fi

    local fstype="${KUBUSAN_FSTYPE:-ext4}"
    if [[ "$fstype" == ext4 ]]; then
        echo "kubusan-$mode"
        return
    fi

    local sc="kubusan-$mode-$fstype"
    local sc_mode="${mode^}"

    # Derive the volume group from the mode's own class so this
    # works on kcli and external clusters alike.
    local vg
    vg="$(kubectl get storageclass "kubusan-$mode" -o jsonpath='{.parameters.lvmVolumeGroup}')"

    # Identity of the class as it exists (empty when absent), compared
    # as one string: mode + fstype + vg must ALL match to reuse.
    local present have want
    present="$(kubectl get storageclass "$sc" --ignore-not-found)"
    have=""
    if [[ -n "$present" ]]; then
        have="mode=$(kubectl get storageclass "$sc" -o jsonpath='{.parameters.mode}') fstype=$(kubectl get storageclass "$sc" -o jsonpath='{.parameters["csi.storage.k8s.io/fstype"]}') vg=$(kubectl get storageclass "$sc" -o jsonpath='{.parameters.lvmVolumeGroup}')"
    fi
    want="mode=$sc_mode fstype=$fstype vg=$vg"

    if [[ "$have" != "$want" ]]; then
        if [[ -n "$have" ]]; then
            ksan-stage "Recreating StorageClass \"$sc\" (found $have, want $want)..." >&2
            kubectl delete storageclass "$sc" --ignore-not-found >&2
        else
            ksan-stage "Creating StorageClass \"$sc\" ($fstype $sc_mode on volume group $vg)..." >&2
        fi
        kubectl create -f - >&2 <<EOF
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: $sc
provisioner: kubusan.io
parameters:
  lvmVolumeGroup: $vg
  mode: $sc_mode
  csi.storage.k8s.io/fstype: $fstype
allowVolumeExpansion: true
EOF
    fi
    echo "$sc"
}
export -f ksan-fs-sc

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
  storageClassName: $(ksan-fs-sc)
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

# Usage: ksan-fill-volume <name> <size_mb> [success_timeout_s]
# The success window defaults to 60 s.  Tests whose fill legitimately
# outruns that on slower clusters (COW demand behind snapshots grows
# the pool only on the autoextend pace: every 30 s by 20 %) pass a
# wider window instead of failing the write that is merely slow.
ksan-fill-volume() {
    [[ $# == 2 || $# == 3 ]] || { echo "usage: $FUNCNAME name size_mb [success_timeout_s]"; return 1; }

    name=$1
    size_mb=$2
    success_timeout=${3:-60}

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

    ksan-wait-for-pod-to-succeed "${success_timeout}" test-pod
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
  volumeSnapshotClassName: kubusan.io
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

    kubectl get --namespace kubusan-system "${kind}" "${name}" --output jsonpath="{.status.conditions[?(.type==\"${condition}\")].status}"
}
export -f ksan-get-condition
