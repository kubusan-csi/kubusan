#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Offline unit tests for the identity-checked readiness predicates of
# issue #562 (tests/lib/cluster-helpers.sh) against a fake-kubectl PATH
# stub (quorum_test.sh / readiness_test.sh pattern -- no cluster).
#
# Cases (per the issue's offline acceptance list):
#   a) full Ready + registered            ksan_kubusan_ready      -> 0, silent
#   b) API errors                         checked reads           -> not ready (never "ready")
#   c) no workloads                       expected identity gone  -> not ready (counting survivors is not enough)
#   d) stale generation                   observedGeneration < generation with full Ready -> not ready
#   e) stale Ready replicas               numbers short / rollout not converged           -> not ready
#   f) incomplete status                  empty jsonpath fields                           -> not ready
#   g) CSI registration                   missing driver / unreadable CSINode             -> not ready
#   h) no node identity                   NODES unset/empty -> registration check skipped, workloads still required
#   i) expected identity set              ksan_expected_workloads enumerates the five operand workloads
#   j) mixed good/bad                     aggregate reports exactly the offending identities

[[ "${BASH_SOURCE[0]}" == "${0}" ]] || return 0  # inert when sourced by run.sh

set -o errexit -o pipefail -o nounset
export LC_ALL=C

script_dir="$(dirname "$(realpath -e "$0")")"

# start_time is a run.sh global consumed by the logging helpers.
# shellcheck disable=SC2034
start_time="$( date +%s%N )"
# shellcheck source=/dev/null
source "${script_dir}/logs.sh"
# shellcheck source=/dev/null
source "${script_dir}/cluster-helpers.sh"

workdir="$(mktemp -d "${TMPDIR:-/tmp}/kubusan-workload-ready-test.XXXXXX")"
export workdir
trap 'rm -rf "${workdir}"' EXIT

# --- fake kubectl ---------------------------------------------------------
# Fixture state in ${workdir}:
#   obj.<kind>.<name>   content echoed as the answer of
#                       'kubectl get <kind> <name> -o jsonpath=...'
#   fail.<kind>.<name>  makes that read fail (API error)
# No fixture => NotFound error.
mkdir -p "${workdir}/bin"
cat > "${workdir}/bin/kubectl" <<'STUB'
#!/bin/bash
args=" $* "
workdir="${workdir:?}"
if [[ "${args}" =~ [\ ]get[\ ]+([a-z]+)[\ ]+([A-Za-z0-9._-]+)[\ ] ]]; then
    kind="${BASH_REMATCH[1]}"
    name="${BASH_REMATCH[2]}"
else
    echo "fake kubectl: unexpected call:${args}" >&2
    exit 64
fi
if [[ -e "${workdir}/fail.${kind}.${name}" ]]; then
    echo "The connection to the server was refused - did you specify the right host or port?" >&2
    exit 1
fi
if [[ -e "${workdir}/obj.${kind}.${name}" ]]; then
    printf '%s' "$( cat "${workdir}/obj.${kind}.${name}" )"
    exit 0
fi
echo "Error from server (NotFound): ${kind}ses \"${name}\" not found" >&2
exit 1
STUB
chmod +x "${workdir}/bin/kubectl"
export PATH="${workdir}/bin:${PATH}"

pass_count=0
fail_count=0
ok() { : $(( ++pass_count )); printf 'PASS: %s\n' "$1"; }
nok() { : $(( ++fail_count )); printf 'FAIL: %s\n' "$1"; }

set_obj() { # <kind> <name> <generation|observed|desired|ready[|updated]>
    printf '%s' "$3" > "${workdir}/obj.${1}.${2}"
}
clear_state() { rm -f "${workdir}"/obj.* "${workdir}"/fail.*; }

# Healthy picture for the five expected identities.
healthy() {
    clear_state
    set_obj deployment cluster-controller-manager '1|1|2|2|2'
    set_obj deployment csi-controller-plugin '1|1|2|2|2'
    set_obj daemonset csi-node-plugin '1|1|2|2'
    set_obj daemonset node-controller-manager '1|1|2|2'
    set_obj daemonset kubusan-lockd '1|1|2|2'
    set_obj csinode node-a 'kubusan.io'
    set_obj csinode node-b 'kubusan.io'
}

# --- a) everything ready -----------------------------------------------------
healthy
NODES=(node-a node-b)
out="$( ksan_kubusan_ready )" && rc=0 || rc="$?"
if (( rc == 0 )) && [[ -z "${out}" ]]; then
    ok 'a) all expected workloads Ready + registered -> 0, silent'
else
    nok "a) healthy cluster must be ready and silent (rc=${rc} out=${out})"
fi

# --- b) API errors fail closed -------------------------------------------------
# The pre-fix predicate was [[ -z "$(kubectl ... )" ]]: any failing
# kubectl call yielded empty stdout and read as READY.
healthy
: > "${workdir}/fail.deployment.csi-controller-plugin"
out="$( ksan_kubusan_ready )" && rc=0 || rc="$?"
if (( rc != 0 )) && [[ "${out}" == *"csi-controller-plugin: checked API read failed"* ]]; then
    ok 'b) failing API read -> not ready (fail closed)'
else
    nok "b) API error must never read as ready (rc=${rc} out=${out})"
fi

# --- c) no workloads -------------------------------------------------------------
clear_state
out="$( ksan_kubusan_ready )" && rc=0 || rc="$?"
if (( rc != 0 )) && [[ "${out}" == *"cluster-controller-manager"* &&
        "${out}" == *"kubusan-lockd"* ]]; then
    ok 'c) missing operand identities -> not ready (no empty success)'
else
    nok "c) absent workloads must not pass (rc=${rc} out=${out})"
fi

# Partial install: counting "positive numbers of whatever exists" (the
# pre-fix external gate) would pass this; the identity set must not.
healthy
rm -f "${workdir}/obj.daemonset.kubusan-lockd"
out="$( ksan_kubusan_ready )" && rc=0 || rc="$?"
if (( rc != 0 )) && [[ "${out}" == *"kubusan-lockd"* ]]; then
    ok 'c2) partial install (one expected identity absent) -> not ready'
else
    nok "c2) partial install must not pass (rc=${rc} out=${out})"
fi

# --- d) stale observedGeneration ------------------------------------------------
healthy
set_obj deployment cluster-controller-manager '2|1|2|2|2'
out="$( ksan_kubusan_ready )" && rc=0 || rc="$?"
if (( rc != 0 )) && [[ "${out}" == *"observedGeneration 1 < generation 2"* ]]; then
    ok 'd) full Ready but generation unobserved -> not ready'
else
    nok "d) stale generation must fail (rc=${rc} out=${out})"
fi

# --- e) stale / insufficient Ready replicas --------------------------------------
healthy
set_obj daemonset node-controller-manager '1|1|2|1'
out="$( ksan_kubusan_ready )" && rc=0 || rc="$?"
if (( rc != 0 )) && [[ "${out}" == *"node-controller-manager: 1 of 2 pods Ready"* ]]; then
    ok 'e1) DaemonSet with stale Ready count -> not ready'
else
    nok "e1) insufficient numberReady must fail (rc=${rc} out=${out})"
fi

healthy
set_obj deployment csi-controller-plugin '1|1|2|2|1'
out="$( ksan_kubusan_ready )" && rc=0 || rc="$?"
if (( rc != 0 )) && [[ "${out}" == *"csi-controller-plugin: 2 Ready / 1 updated"* ]]; then
    ok 'e2) Deployment rollout not converged -> not ready'
else
    nok "e2) lagging updatedReplicas must fail (rc=${rc} out=${out})"
fi

# --- f) incomplete status ----------------------------------------------------------
healthy
set_obj deployment cluster-controller-manager '1||1|1|1'
out="$( ksan_kubusan_ready )" && rc=0 || rc="$?"
if (( rc != 0 )) && [[ "${out}" == *"cluster-controller-manager: status incomplete"* ]]; then
    ok 'f) empty status fields (never reconciled) -> not ready'
else
    nok "f) incomplete status must fail (rc=${rc} out=${out})"
fi

# --- g) CSI registration ------------------------------------------------------------
healthy
set_obj csinode node-b ''
out="$( ksan_kubusan_ready )" && rc=0 || rc="$?"
if (( rc != 0 )) && [[ "${out}" == *"CSINode node-b: kubusan.io driver not registered"* ]]; then
    ok 'g1) node without kubusan.io registration -> not ready'
else
    nok "g1) missing CSINode driver must fail (rc=${rc} out=${out})"
fi

healthy
: > "${workdir}/fail.csinode.node-a"
out="$( ksan_kubusan_ready )" && rc=0 || rc="$?"
if (( rc != 0 )) && [[ "${out}" == *"CSINode node-a: checked API read failed"* ]]; then
    ok 'g2) unreadable CSINode -> not ready (fail closed)'
else
    nok "g2) unreadable CSINode must fail (rc=${rc} out=${out})"
fi

# --- h) registration optional without node identity -----------------------------------
healthy
rm -f "${workdir}/obj.csinode.node-a" "${workdir}/obj.csinode.node-b"
out="$( NODES=(); ksan_kubusan_ready )" && rc=0 || rc="$?"
if (( rc == 0 )); then
    ok 'h1) empty NODES -> registration check skipped, workloads decide'
else
    nok "h1) node-identity-free callers must keep working (rc=${rc} out=${out})"
fi
out="$( env -u NODES bash -c '
    source "'"${script_dir}"'/logs.sh"; source "'"${script_dir}"'/cluster-helpers.sh"
    ksan_kubusan_ready >/dev/null 2>&1' )" && rc=0 || rc="$?"
if (( rc == 0 )); then
    ok 'h2) unset NODES -> registration check skipped (nounset-safe)'
else
    nok "h2) unset NODES must not break the predicate (rc=${rc} out=${out})"
fi
# shellcheck disable=SC2034  # consumed indirectly by ksan_kubusan_ready
NODES=(node-a node-b)

# --- i) the expected identity set -------------------------------------------------------
ids="$( ksan_expected_workloads )"
expected='deployment/cluster-controller-manager
deployment/csi-controller-plugin
daemonset/csi-node-plugin
daemonset/node-controller-manager
daemonset/kubusan-lockd'
if [[ "${ids}" == "${expected}" ]]; then
    ok 'i) ksan_expected_workloads enumerates the operand identities'
else
    nok "i) unexpected identity set:
${ids}"
fi

# --- j) mixed good/bad aggregate ----------------------------------------------------------
healthy
set_obj daemonset node-controller-manager '1|1|2|1'
mapfile -t expected_ids < <( ksan_expected_workloads )
out="$( ksan_workloads_ready kubusan-system "${expected_ids[@]}" )" && rc=0 || rc="$?"
if (( rc != 0 )) &&
        [[ "$( grep -c '^not ready:' <<< "${out}" )" == 1 ]] &&
        [[ "${out}" == *node-controller-manager* ]] &&
        [[ "${out}" != *csi-node-plugin* ]]; then
    ok 'j) mixed identities: exactly the offending one is reported'
else
    nok "j) aggregate must report only offenders (rc=${rc} out=${out})"
fi

# --- summary --------------------------------------------------------------------------------
printf '\n%d passed, %d failed\n' "${pass_count}" "${fail_count}"
(( fail_count == 0 ))
