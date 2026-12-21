#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Offline unit tests for the shared eligibility engine and the release
# verdicts of issue #562 (no cluster, no build; a PATH-stub kubectl
# only where a gate queries the API, per the assert_differ_test.sh /
# quorum_test.sh precedent).
#
# Engine (tests/lib/eligibility.sh):
#   a) eligible test (supported mode, advertised feature)          -> 0
#   b) mode mismatch                                               -> 77 with "SKIP:" reason
#   c) mixed eligible/ineligible selection                          -> decided per file
#   d) broken attribute line (usage error)                          -> the harness code, not 0/77
#   e) regression: a mode mismatch must NOT kill the caller -- the
#      old `exit 77` inside the classic loop aborted run.sh before its
#      skip accounting; a simulated classic loop must tally
#      skipped=1 succeeded=1 and keep running.
#
# Attribute functions return 77 (never exit) and defer while their
# input is unknowable:
#   f) ksan-requires-nodes with NODES unset -> defer (0); with a
#      smaller cluster -> 77; big enough -> 0
#   g) ksan-requires-kubevirt with no reachable cluster -> defer (0);
#      reachable cluster without the CRD -> 77
#
# Verdicts (ksan_release_verdict):
#   h) all-skipped -> 78; KSAN_ALLOW_ALL_SKIPPED=1 -> 0
#   i) cancellation -> 130 (over failures too)
#   j) failures -> 1; passes -> 0
#   k) KSAN_ACCEPT_MIN_COMPLETED minimum, its precedence over the
#      all-skips opt-in, and the non-numeric fallback

[[ "${BASH_SOURCE[0]}" == "${0}" ]] || return 0  # inert when sourced by run.sh

set -o errexit -o pipefail -o nounset
export LC_ALL=C

script_dir="$(dirname "$(realpath -e "$0")")"

# The libraries under test are definitions-only sourced fragments.
# shellcheck source=/dev/null
source "${script_dir}/test-utils.sh"
# shellcheck source=/dev/null
source "${script_dir}/eligibility.sh"
# ksan-requires-kubevirt lives in the KubeVirt helper library (run.sh
# sources it the same way; function and default definitions only).
# repo_root is a run.sh global the defaults in lib.sh derive from.
# shellcheck disable=SC2034
repo_root="$( realpath "${script_dir}/../.." )"
# shellcheck source=/dev/null
source "${script_dir}/../kubevirt/lib.sh"

workdir="$(mktemp -d "${TMPDIR:-/tmp}/kubusan-eligibility-test.XXXXXX")"
trap 'rm -rf "${workdir}"' EXIT

pass_count=0
fail_count=0
ok() { : $(( ++pass_count )); printf 'PASS: %s\n' "$1"; }
nok() { : $(( ++fail_count )); printf 'FAIL: %s\n' "$1"; }

# --- fake cluster environment -------------------------------------------
# The engine evaluates the attribute lines in subshells of THIS shell,
# so the run.sh-provided globals are set here. mode=thin, an advertised
# feature, a two-node cluster; tests below vary the individual inputs.
export mode=thin
export ksan_features="test-image test-vg1 "
export NODES=(node-a node-b)
# shellcheck disable=SC2034  # consumed by ksan-requires-feature's message
deploy_tool=external

t_ok="${workdir}/t_ok.sh"
printf '# a test comment mentioning ksan-supported-modes must not count\nksan-supported-modes Thin Linear\nksan-requires-feature test-image\n' > "${t_ok}"
t_skip="${workdir}/t_skip.sh"
printf 'ksan-supported-modes Linear\n' > "${t_skip}"
t_broken="${workdir}/t_broken.sh"
printf 'ksan-requires-nodes\n' > "${t_broken}"  # missing argument -> usage error

# --- a) eligible ----------------------------------------------------------
rc=0
reason="$( ksan_test_eligible "${t_ok}" 2>&1 )" || rc="$?"
if (( rc == 0 )); then
    ok 'a) eligible test runs'
else
    nok "a) eligible test must run (rc=${rc} reason=${reason})"
fi

# --- b) mode mismatch -> 77 with reason ------------------------------------
rc=0
reason="$( ksan_test_eligible "${t_skip}" 2>&1 )" || rc="$?"
if (( rc == 77 )) && [[ "${reason}" == SKIP:* ]]; then
    ok 'b) mode mismatch -> 77 with SKIP reason'
else
    nok "b) mode mismatch must give 77 + SKIP reason (rc=${rc} reason=${reason})"
fi

# --- c) mixed selection decided per file -----------------------------------
mixed=''
for f in "${t_ok}" "${t_skip}" "${t_ok}"; do
    rc=0
    ksan_test_eligible "${f}" > /dev/null 2>&1 || rc="$?"
    mixed+="${rc},"
done
if [[ "${mixed}" = "0,77,0," ]]; then
    ok 'c) mixed eligible/ineligible decided per file'
else
    nok "c) mixed selection misclassified (${mixed})"
fi

# --- d) broken attribute line -> harness error -----------------------------
rc=0
ksan_test_eligible "${t_broken}" > /dev/null 2>&1 || rc="$?"
if (( rc != 0 && rc != 77 )); then
    ok "d) broken attribute line -> harness error (rc=${rc})"
else
    nok "d) broken attribute line must surface as harness error (rc=${rc})"
fi

# --- e) regression: mismatch must not kill the classic loop ----------------

# Simulates the run.sh classic loop over [skip, ok, skip, ok] with the
# real engine and the real attribute functions, errexit included: the
# pre-fix `exit 77` aborted such a loop at the first mismatch.
loop_script="${workdir}/classic_loop.sh"
cat > "${loop_script}" <<EOF
set -o errexit -o pipefail -o nounset
source "${script_dir}/test-utils.sh"
source "${script_dir}/eligibility.sh"
export mode=thin
export ksan_features="test-image "
export deploy_tool=external
unset NODES
skipped=0; succeeded=0; failed=0
for f in "${t_skip}" "${t_ok}" "${t_skip}" "${t_ok}"; do
    rc=0
    r="\$( ksan_test_eligible "\$f" 2>&1 )" || rc=\$?
    if (( rc == 77 )); then : \$(( skipped++ ))
    elif (( rc == 0 )); then : \$(( succeeded++ ))
    else : \$(( failed++ )); fi
done
echo "skipped=\${skipped} succeeded=\${succeeded} failed=\${failed}"
EOF
out="$( bash "${loop_script}" )" || {
    out="LOOP DIED (rc=$?)"
}
if [[ "${out}" == "skipped=2 succeeded=2 failed=0" ]]; then
    ok 'e) mode mismatch records a skip instead of killing the runner'
else
    nok "e) classic loop must survive mismatches (${out})"
fi

# --- f) ksan-requires-nodes defer and decide --------------------------------
t_nodes="${workdir}/t_nodes.sh"
printf 'ksan-requires-nodes 2\n' > "${t_nodes}"

rc=0
( unset NODES; ksan_test_eligible "${t_nodes}" > /dev/null 2>&1 ) || rc="$?"
if (( rc == 0 )); then
    ok 'f1) requires-nodes defers while the node inventory is unknown'
else
    nok "f1) unknown node inventory must defer, not skip (rc=${rc})"
fi

rc=0
( NODES=(node-a); ksan_test_eligible "${t_nodes}" > /dev/null 2>&1 ) || rc="$?"
if (( rc == 77 )); then
    ok 'f2) requires-nodes skips on a too-small cluster'
else
    nok "f2) too-small cluster must skip (rc=${rc})"
fi

rc=0
( NODES=(node-a node-b); ksan_test_eligible "${t_nodes}" > /dev/null 2>&1 ) || rc="$?"
if (( rc == 0 )); then
    ok 'f3) requires-nodes passes with enough nodes'
else
    nok "f3) enough nodes must run (rc=${rc})"
fi

# --- g) ksan-requires-kubevirt defer vs real "no KubeVirt" -------------------
mkdir -p "${workdir}/bin"
cat > "${workdir}/bin/kubectl" <<'STUB'
#!/bin/bash
# fake kubectl for ksan-requires-kubevirt (issue #562): scenario files
# under $KSAN_FAKE_KUBECTL_DIR select the answer; with no scenario the
# cluster is unreachable (every call errors).
state="${KSAN_FAKE_KUBECTL_DIR:?}"
if [[ -e "${state}/cluster_up" ]]; then
    # reachable cluster: the CRDs are absent unless kubevirt_ok exists
    if [[ -e "${state}/kubevirt_ok" && "$*" = *"get crd virtualmachines.kubevirt.io"* ]]; then
        exit 0
    fi
    if [[ "$*" = *"get namespace default"* ]]; then
        exit 0
    fi
    exit 1
fi
exit 1
STUB
chmod +x "${workdir}/bin/kubectl"

t_kv="${workdir}/t_kv.sh"
printf 'ksan-requires-kubevirt\n' > "${t_kv}"
export KSAN_FAKE_KUBECTL_DIR="${workdir}"

# g1) no reachable cluster at all (classic pre-run): DEFER, never skip.
rc=0
( PATH="${workdir}/bin:${PATH}" ksan_test_eligible "${t_kv}" > /dev/null 2>&1 ) || rc="$?"
if (( rc == 0 )); then
    ok 'g1) requires-kubevirt defers while no cluster is reachable'
else
    nok "g1) unreachable cluster must defer, not skip (rc=${rc})"
fi

# g2) reachable cluster WITHOUT the KubeVirt CRD: skip 77 with reason.
: > "${workdir}/cluster_up"
rc=0
reason="$( PATH="${workdir}/bin:${PATH}" ksan_test_eligible "${t_kv}" 2>&1 )" || rc="$?"
if (( rc == 77 )) && [[ "${reason}" == *"no VirtualMachine CRD"* ]]; then
    ok 'g2) reachable cluster without KubeVirt skips for good'
else
    nok "g2) missing CRD on a reachable cluster must skip (rc=${rc} reason=${reason})"
fi
rm -f "${workdir}/cluster_up"

# --- h) all-skipped run is NOT success --------------------------------------
rc="$( ksan_release_verdict 0 0 3 0 )"
if [[ "${rc}" == "${KSAN_VERDICT_NOTHING_COMPLETED}" ]]; then
    ok 'h1) all-skipped selection -> 78'
else
    nok "h1) all-skipped selection must be 78 (got ${rc})"
fi

rc="$( KSAN_ALLOW_ALL_SKIPPED=1 ksan_release_verdict 0 0 3 0 )"
if [[ "${rc}" == "${KSAN_VERDICT_OK}" ]]; then
    ok 'h2) KSAN_ALLOW_ALL_SKIPPED=1 accepts an all-skipped selection'
else
    nok "h2) explicit opt-in must accept all-skipped (got ${rc})"
fi

# --- i) cancellation is a distinct nonzero verdict ----------------------------
rc="$( ksan_release_verdict 1 0 1 1 )"
if [[ "${rc}" == "${KSAN_VERDICT_CANCELED}" ]]; then
    ok 'i1) canceled run -> 130 (even with passes recorded)'
else
    nok "i1) cancellation must give the distinct 130 verdict (got ${rc})"
fi
rc="$( ksan_release_verdict 1 1 0 1 )"
if [[ "${rc}" == "${KSAN_VERDICT_CANCELED}" ]]; then
    ok 'i2) cancellation takes precedence over failures'
else
    nok "i2) cancellation must win over failures (got ${rc})"
fi

# --- j) plain verdicts ---------------------------------------------------------
if [[ "$( ksan_release_verdict 2 0 1 0 )" == "${KSAN_VERDICT_OK}" ]]; then
    ok 'j1) passed tests -> 0'
else
    nok 'j1) passing run must be 0'
fi
if [[ "$( ksan_release_verdict 1 1 0 0 )" == "${KSAN_VERDICT_FAILED}" ]]; then
    ok 'j2) any failure -> 1'
else
    nok 'j2) failure must be 1'
fi
if [[ "$( ksan_release_verdict 0 0 0 0 )" == "${KSAN_VERDICT_NOTHING_COMPLETED}" ]]; then
    ok 'j3) empty selection -> 78 (nothing completed)'
else
    nok 'j3) an empty selection is not a pass'
fi

# --- k) acceptance mode ----------------------------------------------------------
rc="$( KSAN_ACCEPT_MIN_COMPLETED=3 ksan_release_verdict 2 0 1 0 )"
if [[ "${rc}" == "${KSAN_VERDICT_NOTHING_COMPLETED}" ]]; then
    ok 'k1) below KSAN_ACCEPT_MIN_COMPLETED -> 78'
else
    nok "k1) acceptance minimum unmet must be 78 (got ${rc})"
fi
rc="$( KSAN_ACCEPT_MIN_COMPLETED=3 ksan_release_verdict 3 0 1 0 )"
if [[ "${rc}" == "${KSAN_VERDICT_OK}" ]]; then
    ok 'k2) meeting KSAN_ACCEPT_MIN_COMPLETED -> 0'
else
    nok "k2) acceptance minimum met must be 0 (got ${rc})"
fi
rc="$( KSAN_ACCEPT_MIN_COMPLETED=2 KSAN_ALLOW_ALL_SKIPPED=1 ksan_release_verdict 1 0 5 0 )"
if [[ "${rc}" == "${KSAN_VERDICT_NOTHING_COMPLETED}" ]]; then
    ok 'k3) the all-skips opt-in does not waive the acceptance minimum'
else
    nok "k3) acceptance minimum must beat KSAN_ALLOW_ALL_SKIPPED (got ${rc})"
fi
rc="$( KSAN_ACCEPT_MIN_COMPLETED=x ksan_release_verdict 0 0 2 0 2> "${workdir}/warn" )"
if [[ "${rc}" == "${KSAN_VERDICT_NOTHING_COMPLETED}" ]] &&
        grep -q 'not a number' "${workdir}/warn"; then
    ok 'k4) non-numeric minimum falls back to 1 with a warning'
else
    nok "k4) non-numeric minimum must fall back with a warning (rc=${rc})"
fi

# --- summary ---------------------------------------------------------------------
printf '\n%d passed, %d failed\n' "${pass_count}" "${fail_count}"
(( fail_count == 0 ))
