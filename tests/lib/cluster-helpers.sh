# SPDX-License-Identifier: Apache-2.0

# Usage: __ksan-get-pod-name <component> [<node>]
__ksan-get-pod-name() {
    kubectl get pod \
        --namespace kubusan-system \
        --selector "app.kubernetes.io/component==$1" \
        ${2+"--field-selector=spec.nodeName==$( __ksan-get-node-name "$2" )"} \
        --output jsonpath="{.items[0].metadata.name}"
}
export -f __ksan-get-pod-name

# Usage: __ksan-get-node-name <node_name>|<node_index>
# A <node_index> must resolve to the same node the tests see, so it is
# looked up in the NODES array that tests/run.sh exports (see its node
# selection).  Without run.sh (standalone use) the fallback replicates
# that rule: worker-labeled nodes first, and all nodes when the legacy
# "worker" role label is absent, in the same kubectl ordering.
__ksan-get-node-name() {
    if [[ ! "$1" =~ ^[0-9]+$ ]]; then
        echo "$1"
    else
        local -a __nodes
        if [[ -n "${NODES[*]:-}" ]]; then
            __nodes=( "${NODES[@]}" )
        else
            # shellcheck disable=SC2207  # node names contain no whitespace
            __nodes=( $( kubectl get node -l node-role.kubernetes.io/worker --output=name ) )
            __nodes=( "${__nodes[@]#node/}" )
            if (( ${#__nodes[@]} == 0 )); then
                # shellcheck disable=SC2207
                __nodes=( $( kubectl get node --output=name ) )
                __nodes=( "${__nodes[@]#node/}" )
            fi
        fi
        (( $1 < ${#__nodes[@]} )) &&
        echo "${__nodes[$1]}"
    fi
}
export -f __ksan-get-node-name

# Usage: __ksan-per-node-component <caller> <component> <node_name>|<node_index> describe|exec|logs [<args...>]
__ksan-per-node-component() {
    if (( $# < 4 )); then
        >&2 echo "Usage: $1 <node_name>|<node_index> describe|exec|logs [<args...>]"
        return 2
    fi

    local __kubectl_cmd __kubectl_args
    __kubectl_cmd=( "$4" )
    __kubectl_args=( "${@:5}" )

    case "$4" in
    describe)
        __kubectl_cmd+=( pod )
        ;;
    exec)
        if (( ${#__kubectl_args[@]} == 0 )); then
            __kubectl_args=( -it -- bash )
        fi
        ;;
    logs)
        ;;
    *)
        >&2 echo "Usage: $1 <node_name>|<node_index> describe|exec|logs [<args...>]"
        return 2
        ;;
    esac

    kubectl \
        --namespace kubusan-system \
        "${__kubectl_cmd[@]}" \
        "$( __ksan-get-pod-name "$2" "$3" )" \
        "${__kubectl_args[@]}"
}
export -f __ksan-per-node-component

# Usage: ksan-csi-controller-plugin describe|exec|logs [<args...>]
ksan-csi-controller-plugin() {
    if (( $# < 1 )); then
        >&2 echo "Usage: ksan-csi-controller-plugin describe|exec|logs [<args...>]"
        return 2
    fi

    local __kubectl_cmd __kubectl_args
    __kubectl_cmd=( "$1" )
    __kubectl_args=( "${@:2}" )

    case "$1" in
    describe)
        __kubectl_cmd+=( pod )
        ;;
    exec)
        if (( ${#__kubectl_args[@]} == 0 )); then
            __kubectl_args=( -it -- bash )
        fi
        ;;
    logs)
        ;;
    *)
        >&2 echo "Usage: ksan-csi-controller-plugin describe|exec|logs [<args...>]"
        return 2
        ;;
    esac

    kubectl \
        --namespace kubusan-system \
        "${__kubectl_cmd[@]}" \
        "$( __ksan-get-pod-name csi-controller-plugin )" \
        "${__kubectl_args[@]}"
}
export -f ksan-csi-controller-plugin

# Usage: ksan-csi-node-plugin <node_name>|<node_index> describe|exec|logs [<args...>]
ksan-csi-node-plugin() {
    __ksan-per-node-component ksan-csi-node-plugin csi-node-plugin "$@"
}
export -f ksan-csi-node-plugin

# Usage: ksan-poll <retry_delay> <max_tries> <command>
ksan-poll() {
    (
        set -o errexit -o pipefail -o nounset +o xtrace

        for (( i = 1; $2 == 0 || i < $2; ++i )); do
            if eval "${*:3}"; then return 0; fi
            sleep "$1"
        done

        if eval "${*:3}"; then return 0; fi

        return 1
    )
}
export -f ksan-poll

# Usage: ksan-manager-restart-counts
# Prints one "<pod> <restartCount>" line per container named "manager"
# in kubusan-system (the cluster- and node-controller-manager pods;
# lockd and the CSI sidecars are not managers). Pods without container
# statuses (yet) yield no line. Cheap one-shot jsonpath query; a failing
# API call is the caller's problem (use it with '|| true' in poll loops).
ksan-manager-restart-counts() {
    kubectl get --namespace kubusan-system pod --no-headers --ignore-not-found \
        --output 'jsonpath={range .items[*]}{.metadata.name}{" "}{.status.containerStatuses[?(@.name=="manager")].restartCount}{"\n"}{end}' |
        awk '$2 != ""'
}
export -f ksan-manager-restart-counts

# Usage: __ksan-manager-restarts-stable <baseline>
# Compares the current ksan-manager-restart-counts snapshot against
# <baseline> (a snapshot taken when the readiness wait started). Returns
# 0 while every tracked container's restartCount is unchanged; prints
# one red line per manager container whose count grew and returns 1.
# Containers that disappeared with their pod (rollout) and snapshots the
# API could not serve are skipped, never counted as growth.
__ksan-manager-restarts-stable() {
    local __current __pod __before __after __grew=0
    __current="$( ksan-manager-restart-counts || true )"
    while read -r __pod __before; do
        [[ -n "${__pod:-}" ]] || continue
        [[ "${__before}" =~ ^[0-9]+$ ]] || continue
        __after="$( awk -v want="${__pod}" '$1 == want { print $2; exit }' <<<"${__current}" )"
        [[ "${__after}" =~ ^[0-9]+$ ]] || continue
        if (( __after > __before )); then
            __log_red "Manager container in pod '%s' restarted while waiting (%s -> %s): crash loop, not ready!" \
                "${__pod}" "${__before}" "${__after}"
            __grew=1
        fi
    done <<<"$1"
    return "${__grew}"
}
export -f __ksan-manager-restarts-stable

# Usage: ksan-poll-manager-stable <retry_delay> <max_tries> <command>
# ksan-poll for the deployment readiness gates with a crash-loop guard:
# runs <command> until it succeeds, but fails immediately (not just on
# timeout) when some manager container's restartCount grows beyond its
# value at the start of the wait. Rationale (issue #397): a pod in
# CrashLoopBackOff has phase Running and can also flap through Ready
# between crashes, so phase/replica checks alone let a crash-looping
# cluster-controller-manager pass as ready -- the restartCount delta is
# the signal. Exit codes: 0 ready; 1 crash loop (already reported in
# red); 2 timed out. Re-deploys that legitimately restart the managers
# do so before the gate starts, hence the baseline comparison instead
# of demanding zero.
ksan-poll-manager-stable() {
    (
        set -o errexit -o pipefail -o nounset +o xtrace

        local __delay="$1" __tries="$2"
        shift 2
        local __command="$*"

        # An API glitch at this point yields an empty baseline and
        # disables the guard for this gate run; the plain polling below
        # still works, matching ksan-poll's glitch tolerance.
        local __baseline __i
        __baseline="$( ksan-manager-restart-counts || true )"

        for (( __i = 1; __tries == 0 || __i <= __tries; ++__i )); do
            if [[ -n "${__baseline}" ]] &&
                    ! __ksan-manager-restarts-stable "${__baseline}"; then
                exit 1
            fi
            if eval "${__command}"; then
                # The moment of passing counts: restarts that grew
                # during this very iteration still invalidate "ready".
                if [[ -n "${__baseline}" ]] &&
                        ! __ksan-manager-restarts-stable "${__baseline}"; then
                    exit 1
                fi
                exit 0
            fi
            sleep "${__delay}"
        done

        exit 2
    )
}
export -f ksan-poll-manager-stable

# Usage: ksan-pod-is-running [-n=<pod_namespace>] <pod_name>
ksan-pod-is-running() {
    [[ "$( kubectl get pod "$@" -o=jsonpath='{.status.phase}' )" = Running ]]
}
export -f ksan-pod-is-running

# Usage: ksan-wait-for-pod-to-succeed <timeout_seconds> [-n=<pod_namespace>] <pod_name>
ksan-wait-for-pod-to-succeed() {
    ksan-poll 1 "$1" "[[ \"\$( kubectl get pod ${*:2} -o=jsonpath='{.status.phase}' )\" =~ ^Succeeded|Failed$ ]]"
    # shellcheck disable=SC2048,SC2086
    [[ "$( kubectl get pod ${*:2} -o=jsonpath='{.status.phase}' )" = Succeeded ]]
}
export -f ksan-wait-for-pod-to-succeed

# Usage: ksan-wait-for-pod-to-start-running <timeout_seconds> [-n=<pod_namespace>] <pod_name>
ksan-wait-for-pod-to-start-running() {
    ksan-poll 1 "$1" "[[ \"\$( kubectl get pod ${*:2} -o=jsonpath='{.status.phase}' )\" =~ ^Running|Succeeded|Failed$ ]]"
}
export -f ksan-wait-for-pod-to-start-running

# Usage: ksan-wait-for-pvc-to-be-bound <timeout_seconds> [-n=<pvc_namespace>] <pvc_name>
ksan-wait-for-pvc-to-be-bound() {
    ksan-poll 1 "$1" "[[ \"\$( kubectl get pvc ${*:2} -o=jsonpath='{.status.phase}' )\" = Bound ]]"
}
export -f ksan-wait-for-pvc-to-be-bound

# Usage: ksan-wait-for-vs-to-be-bound <timeout_seconds> [-n=<vs_namespace>] <vs_name>
ksan-wait-for-vs-to-be-bound() {
    ksan-poll 1 "$1" "[[ \"\$( kubectl get vs ${*:2} -o=jsonpath='{.status.readyToUse}' )\" = true ]]"
}
export -f ksan-wait-for-vs-to-be-bound

if (( ${sandbox:-1} )); then

    # Usage: ksan-pull <images...>
    ksan-pull() {
        if (( $# == 0 )); then
            >&2 echo "Usage: ksan-pull <images...>"
            return 2
        fi

        local __containers="" __i __name="kubusan-pre-pull-images" __desired

        for (( __i = 1; __i <= $#; ++__i )); do
            __containers+=", { name: c$__i, image: \"${!__i}\", command: [ \"true\" ] }"
        done

        kubectl create -f - <<-EOF || return 1
        apiVersion: apps/v1
        kind: DaemonSet
        metadata:
          name: $__name
        spec:
          selector:
            matchLabels: &labels
              app.kubernetes.io/component: $__name
          template:
            metadata:
              labels: *labels
            spec:
              initContainers: [ ${__containers:2} ]
              containers:
                - name: pause
                  image: gcr.io/google_containers/pause:3.2
EOF

        __desired=$( kubectl get daemonset "$__name" -o=jsonpath='{.status.desiredNumberScheduled}' )

        echo "Waiting for image(s) to be pulled in $__desired nodes..."

        ksan-poll 1 0 \
            "(( \$( kubectl get daemonset \"$__name\" -o=jsonpath='{.status.numberReady}' )
            == $__desired )) " \
        || {
            kubectl delete daemonset "$__name"
            return 1
        }

        echo "Done."

        kubectl delete daemonset "$__name"
    }
    export -f ksan-pull

fi
