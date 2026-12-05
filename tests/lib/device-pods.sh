# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
#
# ksan-create-device-pod -- the shared Pod skeleton for the block tests:
# one pod that consumes one or more PVCs through volumeDevices and runs a
# caller-supplied command. The same ~25-line YAML heredoc was copied into
# ten files under t/ (consecutive-nodes[-rwx], mount-rw*, nbd-pod-restart,
# resize-rw*/offline, storage-reuse, rwx-handoff), so any image, grace or
# selector change was a ten-file change.
#
# Usage: ksan-create-device-pod <name> [options] -- <command...>
#   --claim <pvc>[@<devicePath>]  attach a PVC; repeatable; the device
#                                 path defaults to /var/pvc (pass it
#                                 explicitly for multi-claim pods, whose
#                                 device names follow no default scheme)
#   --node <name>                  pin via spec.nodeName
#   --node-selector <name>         pin via the kubernetes.io/hostname selector
#   --grace <seconds>              terminationGracePeriodSeconds
#   --container <name>             main container name (default "container")
#   --sleep-sidecar                add a second "sleep" container running
#                                  "sleep infinity" (debugging aid: keeps
#                                  the pod alive after the test container
#                                  exits)
# Everything after -- is the container command (argv list; host-side
# expansions -- sizes, loop indices -- happen at the CALL site, exactly
# like they did inside the heredocs this replaces).
#
# Command arguments are rendered as JSON-style double-quoted scalars:
# kubectl parses the JSON subset of YAML, and that is the one form that
# survives arbitrary script text (quotes, backslashes, newlines) without
# block-scalar indentation traps.

# __ksan_yaml_quote <string> -- one JSON/YAML double-quoted scalar.
__ksan_yaml_quote() {
    local s=$1
    s=${s//\\/\\\\}
    s=${s//\"/\\\"}
    s=${s//$'\n'/\\n}
    s=${s//$'\t'/\\t}
    s=${s//$'\r'/\\r}
    printf '"%s"' "${s}"
}

ksan-create-device-pod() {
    local name=$1 container=container grace="" node="" selector="" sidecar=0
    local -a claims=() cmd=()
    shift
    while (( $# > 0 )); do
        case "$1" in
        --claim) claims+=("$2"); shift 2 ;;
        --container) container=$2; shift 2 ;;
        --node) node=$2; shift 2 ;;
        --node-selector) selector=$2; shift 2 ;;
        --grace) grace=$2; shift 2 ;;
        --sleep-sidecar) sidecar=1; shift ;;
        --) shift; cmd=("$@"); break ;;
        *)
            echo "ksan-create-device-pod: unknown option '${1}'" >&2
            return 2
            ;;
        esac
    done
    if (( ${#claims[@]} == 0 )); then
        echo "ksan-create-device-pod: at least one --claim is required" >&2
        return 2
    fi
    if (( ${#cmd[@]} == 0 )); then
        echo "ksan-create-device-pod: no command after --" >&2
        return 2
    fi

    local entry claim device item
    {
        echo 'apiVersion: v1'
        echo 'kind: Pod'
        echo 'metadata:'
        echo "  name: ${name}"
        echo 'spec:'
        echo '  restartPolicy: Never'
        [[ -n "${node}" ]] && echo "  nodeName: ${node}"
        if [[ -n "${selector}" ]]; then
            echo '  nodeSelector:'
            echo "    kubernetes.io/hostname: ${selector}"
        fi
        [[ -n "${grace}" ]] && echo "  terminationGracePeriodSeconds: ${grace}"
        echo '  containers:'
        echo "    - name: ${container}"
        echo "      image: ${TEST_IMAGE}"
        echo '      command:'
        for item in "${cmd[@]}"; do
            echo "        - $(__ksan_yaml_quote "${item}")"
        done
        echo '      volumeDevices:'
        for entry in "${claims[@]}"; do
            claim=${entry%%@*}
            device=${entry#*@}
            [[ "${device}" != "${entry}" ]] || device=/var/pvc
            echo "        - name: ${claim}"
            echo "          devicePath: ${device}"
        done
        if (( sidecar )); then
            echo '    - name: sleep'
            echo "      image: ${TEST_IMAGE}"
            echo '      command: [sleep, infinity]'
        fi
        echo '  volumes:'
        for entry in "${claims[@]}"; do
            claim=${entry%%@*}
            echo "    - name: ${claim}"
            echo '      persistentVolumeClaim:'
            echo "        claimName: ${claim}"
        done
    } | kubectl create -f -
}
export -f ksan-create-device-pod
