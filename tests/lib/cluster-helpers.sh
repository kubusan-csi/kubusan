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
# statuses (yet) yield no line. Cheap one-shot jsonpath query.
# Checked read (issue #562): "no manager containers observed" (empty
# stdout, exit 0) and "the API did not answer" (exit != 0) are
# different answers, and only the first may stand the crash guard
# down -- a failing kubectl call must never read as "no restarts".
ksan-manager-restart-counts() {
    local __out
    __out="$( kubectl get --namespace kubusan-system pod --no-headers --ignore-not-found \
        --output 'jsonpath={range .items[*]}{.metadata.name}{" "}{.status.containerStatuses[?(@.name=="manager")].restartCount}{"\n"}{end}' )" ||
        return 1
    awk '$2 != ""' <<< "${__out}"
}
export -f ksan-manager-restart-counts

# Usage: __ksan-manager-restarts-stable <baseline>
# Compares the current ksan-manager-restart-counts snapshot against
# <baseline> (a snapshot taken when the readiness wait started). Returns
# 0 while every tracked container's restartCount is unchanged; prints
# one red line per manager container whose count grew and returns 1.
# Containers that disappeared with their pod (rollout) are skipped,
# never counted as growth. A failing (checked) snapshot read is not
# "stable" but an infra error: return 3 (issue #562 -- the old '|| true'
# made a glitched read indistinguishable from a healthy flat snapshot,
# disabling the guard exactly when it mattered).
__ksan-manager-restarts-stable() {
    local __current __pod __before __after __grew=0
    if ! __current="$( ksan-manager-restart-counts 2> /dev/null )"; then
        return 3
    fi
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
# the signal. Re-deploys that legitimately restart the managers do so
# before the gate starts, hence the baseline comparison instead of
# demanding zero.
#
# Exit codes (issue #562 tightened the glitch handling):
#   0 ready
#   1 crash loop (already reported in red)
#   2 timed out
#   3 infra error: the restart-count snapshots were unreadable. The
#       baseline is a CHECKED read retried KSAN_GUARD_BASELINE_TRIES
#       times (sleeping KSAN_GUARD_RETRY_DELAY between tries); when all
#       reads fail, the guard reports an infra error instead of the old
#       silent stand-down, which let an API glitch masquerade as
#       "no restarts". Likewise the audit at the passing moment must
#       succeed: an unreadable audit keeps the gate polling, and a wait
#       that ends on unreadable snapshots exits 3, not 0 and not a
#       misleading timeout. An empty but SUCCESSFUL baseline (no manager
#       pods yet) keeps plain ksan-poll semantics: no crash detection,
#       the readiness command decides.
ksan-poll-manager-stable() {
    (
        set -o errexit -o pipefail -o nounset +o xtrace

        local __delay="$1" __tries="$2"
        shift 2
        local __command="$*"

        local __baseline_tries="${KSAN_GUARD_BASELINE_TRIES:-3}"
        local __baseline="" __baseline_ok=0 __i __rc=0 __last_glitch=0
        for (( __i = 1; __i <= __baseline_tries; ++__i )); do
            if __baseline="$( ksan-manager-restart-counts 2> /dev/null )"; then
                __baseline_ok=1
                break
            fi
            if (( __i < __baseline_tries )); then
                sleep "${KSAN_GUARD_RETRY_DELAY:-1}"
            fi
        done
        if (( ! __baseline_ok )); then
            __log_red "Cannot read the manager restart-count baseline: the cluster API failed %s checked reads in a row; the crash guard cannot work (infra error, NOT \"no restarts\")." "${__baseline_tries}"
            exit 3
        fi

        for (( __i = 1; __tries == 0 || __i <= __tries; ++__i )); do
            __rc=0
            if [[ -n "${__baseline}" ]]; then
                __ksan-manager-restarts-stable "${__baseline}" || __rc="$?"
            fi
            if (( __rc == 1 )); then
                exit 1
            fi
            if (( __rc == 0 )); then
                __last_glitch=0
            else
                # rc 3: this iteration's snapshot is unreadable; the
                # state cannot be confirmed right now -- keep polling.
                __last_glitch=1
            fi

            if eval "${__command}"; then
                if [[ -z "${__baseline}" ]]; then
                    exit 0
                fi
                # The moment of passing counts: restarts that grew
                # during this very iteration still invalidate "ready",
                # and only a READABLE audit snapshot may confirm it
                # (issue #562: the glitched audit used to stand the
                # guard down exactly when readiness was declared).
                __rc=0
                __ksan-manager-restarts-stable "${__baseline}" || __rc="$?"
                if (( __rc == 1 )); then
                    exit 1
                fi
                if (( __rc == 0 )); then
                    exit 0
                fi
                __last_glitch=1
            fi
            sleep "${__delay}"
        done

        if (( __last_glitch )); then
            __log_red "The readiness wait ended while the manager restart-count snapshots were unreadable (infra error, NOT \"no restarts\")."
            exit 3
        fi
        exit 2
    )
}
export -f ksan-poll-manager-stable

# --- identity-checked readiness predicate (issue #562) -------------------
#
# One readiness predicate for all gates. Contract: every API read is
# CHECKED (a failed call means "not ready", never an empty output that
# reads as ready), every expected component is named by IDENTITY, ready
# means the controller observed its current spec (observedGeneration >=
# generation) and the actual Ready counts meet the desired ones, plus
# the kubusan.io CSI registration where node identity is known. All
# predicates print one line per problem and stay silent on success; the
# poll loops call them with output redirected and re-run them once on
# failure to report why.

# Usage: ksan_expected_workloads
# Prints one "<kind>/<name>" line per KubuSAN operand workload that the
# install trees create in kubusan-system: the base deploy/kubernetes
# (csi/controller-plugin.yaml, csi/node-plugin.yaml,
# manager/cluster.yaml, manager/node.yaml, manager/lockd.yaml) -- and
# every overlay including it (deploy/snapshots, deploy/openshift, the
# operator render) ships the same identities. Gates enumerate this list
# instead of counting whatever DaemonSets/Deployments happen to exist
# (issue #562). Keep in sync with the manifests.
ksan_expected_workloads() {
    printf '%s\n' \
        deployment/cluster-controller-manager \
        deployment/csi-controller-plugin \
        daemonset/csi-node-plugin \
        daemonset/node-controller-manager \
        daemonset/kubusan-lockd
}
export -f ksan_expected_workloads

# Usage: ksan_workload_ready <namespace> <kind/name>
# Checked one-shot readiness of one DaemonSet or Deployment: the object
# must exist (missing object or failing API call => not ready), all
# status fields must be present numbers, observedGeneration >=
# generation, and the actual Ready count must equal the desired one
# (DaemonSet: numberReady == desiredNumberScheduled; Deployment:
# readyReplicas == updatedReplicas == spec.replicas). A rollout still
# updating, a stale Ready replica set that the controller never
# reconciled, or a half-written status therefore never passes as ready.
ksan_workload_ready() {
    local __ns="$1" __ident="$2"
    local __kind="${__ident%%/*}" __name="${__ident#*/}"
    local __fields __out __gen __obs __want __ready __updated __spill __f

    case "${__kind}" in
    daemonset)
        __fields='{.metadata.generation}{"|"}{.status.observedGeneration}{"|"}{.status.desiredNumberScheduled}{"|"}{.status.numberReady}'
        ;;
    deployment)
        __fields='{.metadata.generation}{"|"}{.status.observedGeneration}{"|"}{.spec.replicas}{"|"}{.status.readyReplicas}{"|"}{.status.updatedReplicas}'
        ;;
    *)
        printf 'not ready: %s: unsupported workload kind (want daemonset or deployment)\n' "${__ident}"
        return 1
        ;;
    esac

    if ! __out="$( kubectl --namespace "${__ns}" get "${__kind}" "${__name}" \
            --output "jsonpath=${__fields}" 2> /dev/null )"; then
        printf 'not ready: %s: checked API read failed (missing or unreachable)\n' "${__ident}"
        return 1
    fi

    # Unwritten fields survive the jsonpath as empty segments and parse
    # as "not a number" below; extra segments betray an unexpected
    # answer shape. Both fail closed.
    __updated='' __spill=''
    if [[ "${__kind}" = daemonset ]]; then
        IFS='|' read -r __gen __obs __want __ready __spill <<< "${__out}"
    else
        IFS='|' read -r __gen __obs __want __ready __updated __spill <<< "${__out}"
    fi
    if [[ -n "${__spill}" ]]; then
        printf 'not ready: %s: unexpected API output "%s"\n' "${__ident}" "${__out}"
        return 1
    fi

    for __f in __gen __obs __want __ready; do
        case "${!__f}" in
        '' | *[!0-9]*)
            printf 'not ready: %s: status incomplete (read "%s")\n' "${__ident}" "${__out}"
            return 1
            ;;
        esac
    done
    if [[ "${__kind}" = deployment ]]; then
        case "${__updated}" in
        '' | *[!0-9]*)
            printf 'not ready: %s: status incomplete (read "%s")\n' "${__ident}" "${__out}"
            return 1
            ;;
        esac
    fi

    if (( __obs < __gen )); then
        printf 'not ready: %s: observedGeneration %s < generation %s (controller has not reconciled the current spec)\n' \
            "${__ident}" "${__obs}" "${__gen}"
        return 1
    fi

    if [[ "${__kind}" = daemonset ]]; then
        if (( __ready != __want )); then
            printf 'not ready: %s: %s of %s pods Ready\n' "${__ident}" "${__ready}" "${__want}"
            return 1
        fi
    elif (( __ready != __want || __updated != __want )); then
        printf 'not ready: %s: %s Ready / %s updated of %s replicas\n' \
            "${__ident}" "${__ready}" "${__updated}" "${__want}"
        return 1
    fi
}
export -f ksan_workload_ready

# Usage: ksan_workloads_ready <namespace> <kind/name>...
# Aggregates ksan_workload_ready: ready only when EVERY expected
# identity is ready -- not when "some positive number of workloads
# looks fine" (issue #562).
ksan_workloads_ready() {
    local __ns="$1"
    shift
    local __rc=0 __ident
    for __ident in "$@"; do
        ksan_workload_ready "${__ns}" "${__ident}" || __rc=1
    done
    return "${__rc}"
}
export -f ksan_workloads_ready

# Usage: ksan_csi_registration_ready [node...]
# Every listed node's CSINode object must carry the kubusan.io driver:
# a Ready csi-node-plugin that never registered is NOT ready. Called
# without node identity (fixtures or gates that do not know the nodes)
# it is vacuously ready -- the callers decide whether they have it.
ksan_csi_registration_ready() {
    local __rc=0 __node __driver
    for __node in "$@"; do
        if ! __driver="$( kubectl get csinode "${__node}" \
                --output 'jsonpath={.spec.drivers[?(@.name=="kubusan.io")].name}' 2> /dev/null )"; then
            printf 'not ready: CSINode %s: checked API read failed (missing or unreachable)\n' "${__node}"
            __rc=1
            continue
        fi
        if [[ "${__driver}" != kubusan.io ]]; then
            printf 'not ready: CSINode %s: kubusan.io driver not registered\n' "${__node}"
            __rc=1
        fi
    done
    return "${__rc}"
}
export -f ksan_csi_registration_ready

# Usage: ksan_kubusan_ready
# THE KubuSAN readiness predicate for the deploy gates (run.sh's
# install wait and the external installer): every expected operand
# identity plus the kubusan.io CSI registration on every known node
# (${NODES[@]} as discovered by run.sh; skipped when unset or empty,
# keeping node-identity-free callers working). Silent on success, one
# line per problem otherwise.
ksan_kubusan_ready() {
    local __rc=0 __ident
    while read -r __ident; do
        ksan_workload_ready kubusan-system "${__ident}" || __rc=1
    done < <( ksan_expected_workloads )
    if [[ -n "${NODES[*]:-}" ]]; then
        ksan_csi_registration_ready "${NODES[@]}" || __rc=1
    fi
    return "${__rc}"
}
export -f ksan_kubusan_ready

# Usage: ksan_inventory
# One "<kind> <name>" line per run-relevant KubuSAN storage object on
# the cluster: the kubusan-system CRs (Volume, Snapshot, ThinPoolLv,
# LinearLv, NbdExport) plus the cluster-scoped PersistentVolumes
# provisioned by the kubusan.io driver. Checked read (issue #565): a
# failing kubectl call exits non-zero instead of reading as "nothing
# exists" -- the old per-kind leak checks did exactly that.
ksan_inventory() {
    local __kind __out
    for __kind in volume snapshot thinpoollv linearlv nbdexport; do
        __out="$( kubectl get --namespace kubusan-system "${__kind}" \
            --no-headers --ignore-not-found \
            -o custom-columns=NAME:.metadata.name 2> /dev/null )" || return 1
        [[ -n "${__out}" ]] && printf '%s\n' "${__out}" | sed "s|^|${__kind} |"
    done
    __out="$( kubectl get persistentvolume --no-headers --ignore-not-found \
        -o custom-columns=NAME:.metadata.name,DRV:.spec.csi.driver \
        2> /dev/null )" || return 1
    [[ -n "${__out}" ]] &&
        awk -v d=kubusan.io '$2 == d { print "persistentvolume " $1 }' <<< "${__out}"
    return 0
}
export -f ksan_inventory

# Usage: ksan_leaks [<baseline-file>]
# Echo the "<kind> <name>" lines of storage objects beyond the baseline
# (default baseline: none). Exit codes: 0 clean, 1 leaks found (list on
# stdout), 2 the inventory could not be read -- so callers distinguish
# "leaked", "clean" and "unverifiable" (issue #565).
ksan_leaks() {
    local __baseline="${1:-}" __current __leaked
    __current="$( ksan_inventory | sort )" || return 2
    if [[ -n "${__baseline}" ]] && [[ -n "${__current}" ]]; then
        __leaked="$( comm -13 <( sort "${__baseline}" ) <( printf '%s\n' "${__current}" ) )"
    else
        __leaked="${__current}"
    fi
    if [[ -n "${__leaked}" ]]; then
        printf '%s\n' "${__leaked}"
        return 1
    fi
    return 0
}
export -f ksan_leaks

# Usage: ksan_describe_leaks [< leaks-text]
# Best-effort `kubectl describe` for every "<kind> <name>" line on
# stdin (objects may vanish between inventory and describe; that is
# not an error). Cluster-scoped kinds are described without a
# namespace. Output goes to stdout for the console and failure details.
ksan_describe_leaks() {
    local __kind __name
    while read -r __kind __name; do
        [[ -n "${__name}" ]] || continue
        if [[ "${__kind}" = persistentvolume ]]; then
            kubectl describe "${__kind}" "${__name}" 2>&1 || true
        else
            kubectl describe --namespace kubusan-system "${__kind}" "${__name}" 2>&1 || true
        fi
    done
    return 0
}
export -f ksan_describe_leaks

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
