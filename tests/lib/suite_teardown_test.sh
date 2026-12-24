#!/bin/bash
# shellcheck disable=SC2034,SC2154  # run.sh-provided globals consumed by the sourced library fragments
# SPDX-License-Identifier: Apache-2.0
#
# Offline unit tests for the strict suite teardown of issue #565 (no
# cluster, no build; a PATH-stub kubectl per the eligibility_test.sh
# precedent):
#
#   a) ksan_inventory/ksan_leaks: the kind list incl. LinearLv and the
#      kubusan.io PVs; 'leaks' vs 'clean' vs 'unreadable API' are
#      three distinct answers (the old checks read API errors as
#      "no leaks").
#   b) __suite_leak_check: a leaked LinearLv (beyond the baseline) and
#      an unavailable API are recorded as dedicated '<leak-check>'
#      JUnit FAILURES, not warnings; a clean inventory records nothing.
#   c) __suite_clean_leftovers: normal cleanup never force-deletes or
#      strips finalizers (that destroyed leak evidence); the destructive
#      recovery is opt-in via KSAN_SUITE_FORCE_CLEANUP=1.
#   d) __suite_teardown_phase: a failed uninstall is a '<teardown>'
#      JUnit failure.
#   e) __suite_verdict: those recorded failures fail the release
#      verdict (1), while cancellation still takes precedence (130).

[[ "${BASH_SOURCE[0]}" == "${0}" ]] || return 0  # inert when sourced by run.sh

set -o errexit -o pipefail -o nounset
export LC_ALL=C

script_dir="$(dirname "$(realpath -e "$0")")"

# The libraries under test are definitions-only sourced fragments.
# shellcheck source=/dev/null
source "${script_dir}/test-utils.sh"
# shellcheck source=/dev/null
source "${script_dir}/eligibility.sh"
# shellcheck source=/dev/null
source "${script_dir}/cluster-helpers.sh"
# shellcheck source=/dev/null
source "${script_dir}/logs.sh"
# shellcheck source=/dev/null
source "${script_dir}/suite.sh"

workdir="$(mktemp -d "${TMPDIR:-/tmp}/kubusan-suite-teardown-test.XXXXXX")"
trap 'rm -rf "${workdir}"' EXIT

# run.sh global that logs.sh stamps against (logs_test.sh precedent).
start_time="$( date +%s%N )"

pass_count=0
fail_count=0
ok() { : $(( ++pass_count )); printf 'PASS: %s\n' "$1"; }
nok() { : $(( ++fail_count )); printf 'FAIL: %s\n' "$1"; }

# --- fake kubectl ----------------------------------------------------------
# Scenario files in $KSAN_FAKE_KUBECTL_DIR select the answers:
#   api_down        every call errors (unreadable API)
#   inv.<kind>      one name per line for `get <kind>`;
#                   inv.persistentvolume holds "NAME DRIVER" lines
#   calls           every invocation is appended (one per line)
mkdir -p "${workdir}/bin"
cat > "${workdir}/bin/kubectl" <<'STUB'
#!/bin/bash
state="${KSAN_FAKE_KUBECTL_DIR:?}"
printf '%s\n' "$*" >> "${state}/calls"
[[ -e "${state}/api_down" ]] && exit 1
args="$*"
case "${args}" in
    describe\ *) printf 'DESCRIBE %s\n' "${args}"; exit 0 ;;
    delete\ *)   exit 0 ;;
    patch\ *)    exit 0 ;;
esac
if [[ "${args}" = "get persistentvolume"* ]]; then
    f="${state}/inv.persistentvolume"
elif [[ "${args}" = "get --namespace kubusan-system "* ]]; then
    # get --namespace kubusan-system <kind> ...
    read -r _ _ _ kind _ <<< "${args}"
    f="${state}/inv.${kind}"
else
    # get <kind> ... (the leftover scan of __suite_clean_leftovers)
    kind="${args#get }"
    kind="${kind%% *}"
    f="${state}/inv.${kind}"
fi
[[ -f "${f}" ]] && cat "${f}"
exit 0
STUB
chmod +x "${workdir}/bin/kubectl"
export KSAN_FAKE_KUBECTL_DIR="${workdir}"
export PATH="${workdir}/bin:${PATH}"

calls() { cat "${workdir}/calls" 2> /dev/null || true; }
reset_calls() { rm -f "${workdir}/calls"; }
clear_inv() { rm -f "${workdir}"/inv.*; }

# Globals the sourced suite functions consume (run.sh normally owns them).
deploy_tool=external
suite_timestamp='2026-12-24T00:00:00Z'
artifacts_dir="${workdir}"
junit_file="${workdir}/junit.xml"
canceled=0
baseline_file="${workdir}/baseline.txt"

# --- a) inventory kinds and the three-way answer ---------------------------
clear_inv
printf 'vol-a\n' > "${workdir}/inv.volume"
printf 'snap-a\n' > "${workdir}/inv.snapshot"
printf 'pool-lv\n' > "${workdir}/inv.thinpoollv"
printf 'leaked-linear\n' > "${workdir}/inv.linearlv"
printf 'exp-a\n' > "${workdir}/inv.nbdexport"
printf 'pv-ours kubusan.io\npv-foreign other.csi.driver\n' > "${workdir}/inv.persistentvolume"

inv="$( ksan_inventory | sort )"
want="$( printf '%s\n' \
    'linearlv leaked-linear' \
    'nbdexport exp-a' \
    'persistentvolume pv-ours' \
    'snapshot snap-a' \
    'thinpoollv pool-lv' \
    'volume vol-a' )"
if [[ "${inv}" == "${want}" ]]; then
    ok 'a1) inventory covers Volume, kubusan PV, Snapshot, ThinPoolLv, LinearLv, NbdExport (foreign PVs excluded)'
else
    nok "a1) inventory wrong:\nGOT:\n${inv}\nWANT:\n${want}"
fi

out="$( ksan_leaks )" && rc=0 || rc="$?"
if (( rc == 1 )) && [[ "${out}" == *"linearlv leaked-linear"* ]]; then
    ok 'a2) ksan_leaks reports leaks with exit 1'
else
    nok "a2) ksan_leaks must report leaks with exit 1 (rc=${rc} out=${out})"
fi

touch "${workdir}/api_down"
rc=0
ksan_leaks > /dev/null 2>&1 || rc="$?"
if (( rc == 2 )); then
    ok 'a3) unreadable API is exit 2 -- distinct from leaks (the old checks read it as clean)'
else
    nok "a3) unreadable API must be exit 2 (got ${rc})"
fi
rm -f "${workdir}/api_down"

clear_inv
out="$( ksan_leaks )" && rc=0 || rc="$?"
if (( rc == 0 )) && [[ -z "${out}" ]]; then
    ok 'a4) empty inventory is clean (exit 0)'
else
    nok "a4) empty inventory must be clean (rc=${rc} out=${out})"
fi

# --- b) __suite_leak_check records failures, not warnings -------------------
record_reset() {
    suite_names=()
    suite_statuses=()
    suite_seconds=()
    suite_details=()
    rm -f "${junit_file}"
}

# b1) a leaked LinearLv beyond the baseline fails the check
record_reset
printf 'volume vol-old\n' > "${baseline_file}"
clear_inv
printf 'vol-old\n' > "${workdir}/inv.volume"
printf 'leaked-linear\n' > "${workdir}/inv.linearlv"
__suite_leak_check
if [[ "${#suite_names[@]}" == 1 && "${suite_names[0]}" = '<leak-check>' &&
        "${suite_statuses[0]}" = fail &&
        "${suite_details[0]}" == *linearlv\ leaked-linear* &&
        "${suite_details[0]}" == *DESCRIBE* ]]; then
    ok 'b1) leaked LinearLv (beyond baseline) -> recorded <leak-check> failure with evidence'
else
    nok "b1) leaked LinearLv must fail: names=${suite_names[*]:-} statuses=${suite_statuses[*]:-}"
fi
if grep -q '<testcase name="&lt;leak-check&gt;"' "${junit_file}" &&
        grep -q '<failure' "${junit_file}"; then
    ok 'b2) the leak failure is in the JUnit report'
else
    nok 'b2) JUnit report must carry the <leak-check> failure'
fi

# b3) an unavailable API fails the check instead of silently passing
record_reset
clear_inv
touch "${workdir}/api_down"
__suite_leak_check
rm -f "${workdir}/api_down"
if [[ "${suite_statuses[0]:-}" = fail && "${suite_details[0]:-}" == *"did not answer"* ]]; then
    ok 'b3) unreadable final inventory -> recorded failure (never "no leaks")'
else
    nok "b3) unreadable inventory must fail (statuses=${suite_statuses[*]:-} details=${suite_details[*]:-})"
fi

# b4) a missing baseline is a failure too
record_reset
rm -f "${baseline_file}"
__suite_leak_check
if [[ "${suite_statuses[0]:-}" = fail && "${suite_details[0]:-}" == *"no baseline"* ]]; then
    ok 'b4) missing inventory baseline -> recorded failure'
else
    nok "b4) missing baseline must fail (statuses=${suite_statuses[*]:-})"
fi

# b5) clean inventory records nothing and passes
record_reset
printf 'volume vol-old\n' > "${baseline_file}"
clear_inv
printf 'vol-old\n' > "${workdir}/inv.volume"
__suite_leak_check
if (( ${#suite_names[@]} == 0 )); then
    ok 'b5) baseline-only inventory records nothing (pre-existing objects are not leaks)'
else
    nok "b5) clean check must record nothing (names=${suite_names[*]:-})"
fi
printf 'volume pre-existing\n' > "${baseline_file}"

# --- c) destructive recovery is opt-in ---------------------------------------
clear_inv
printf 'test-stuck\n' > "${workdir}/inv.pod"

# c1) normal cleanup: plain delete only -- no force, no finalizer patch
reset_calls
unset KSAN_SUITE_FORCE_CLEANUP
__suite_clean_leftovers
calls_now="$( calls )"
if [[ "${calls_now}" == *"delete pod test-stuck"* ]] &&
        ! grep -q -- '--force' <<< "${calls_now}" &&
        ! grep -q '^patch' <<< "${calls_now}"; then
    ok 'c1) normal cleanup deletes but never force-deletes or strips finalizers (evidence survives)'
else
    nok "c1) normal cleanup must stay non-destructive:\n${calls_now}"
fi

# c2) KSAN_SUITE_FORCE_CLEANUP=1 additionally runs the destructive recovery
reset_calls
KSAN_SUITE_FORCE_CLEANUP=1 __suite_clean_leftovers
calls_now="$( calls )"
if grep -q -- '--force' <<< "${calls_now}" &&
        grep -q '^patch pod test-stuck' <<< "${calls_now}"; then
    ok 'c2) KSAN_SUITE_FORCE_CLEANUP=1 opts into force-delete + finalizer stripping'
else
    nok "c2) explicit opt-in must run the destructive recovery:\n${calls_now}"
fi

# --- d) uninstall failure is a recorded teardown outcome ---------------------
record_reset
__external_uninstall() { return 7; }
__suite_teardown_phase
if [[ "${suite_names[0]:-}" = '<teardown>' && "${suite_statuses[0]:-}" = fail &&
        "${suite_details[0]:-}" == *'exit code 7'* ]]; then
    ok 'd1) failed uninstall -> recorded <teardown> failure (was: warning + exit 0)'
else
    nok "d1) failed uninstall must fail: names=${suite_names[*]:-} details=${suite_details[*]:-}"
fi

# d2) a successful uninstall records nothing (it must not pad the tally)
record_reset
__external_uninstall() { return 0; }
__suite_teardown_phase
if (( ${#suite_names[@]} == 0 )); then
    ok 'd2) successful uninstall records no testcase'
else
    nok "d2) successful uninstall must record nothing (names=${suite_names[*]:-})"
fi

# --- e) the recorded failures decide the release verdict ----------------------
# e1) all tests pass
record_reset
__suite_record 't/one.sh' 'pass' '1.000' ''
__suite_record 't/two.sh' 'pass' '2.000' ''
__suite_verdict
if [[ "${suite_verdict}" == "${KSAN_VERDICT_OK}" ]]; then
    ok 'e1) clean run -> verdict 0'
else
    nok "e1) clean run must be 0 (got ${suite_verdict})"
fi

# e2) a leaked LinearLv alone fails the run even with zero test failures
record_reset
__suite_record 't/one.sh' 'pass' '1.000' ''
__suite_record '<leak-check>' 'fail' '0.000' 'linearlv leaked-linear'
__suite_verdict
if [[ "${suite_verdict}" == "${KSAN_VERDICT_FAILED}" ]]; then
    ok 'e2) <leak-check> failure -> verdict 1 despite all tests passing'
else
    nok "e2) leak must fail strict acceptance (got ${suite_verdict})"
fi

# e3) a failed uninstall alone fails the run
record_reset
__suite_record 't/one.sh' 'pass' '1.000' ''
__suite_record '<teardown>' 'fail' '0.000' 'uninstalling KubuSAN failed (exit code 1)'
__suite_verdict
if [[ "${suite_verdict}" == "${KSAN_VERDICT_FAILED}" ]]; then
    ok 'e3) <teardown> failure -> verdict 1 despite all tests passing'
else
    nok "e3) failed uninstall must fail strict acceptance (got ${suite_verdict})"
fi

# e4) cancellation keeps precedence over teardown failures
record_reset
__suite_record 't/one.sh' 'pass' '1.000' ''
__suite_record 't/two.sh' 'skip' '0.000' 'canceled'
__suite_record '<teardown>' 'fail' '0.000' 'uninstalling KubuSAN failed (exit code 1)'
__suite_verdict
if [[ "${suite_verdict}" == "${KSAN_VERDICT_CANCELED}" ]]; then
    ok 'e4) cancellation still takes precedence (130)'
else
    nok "e4) cancellation must win (got ${suite_verdict})"
fi

# --- summary ------------------------------------------------------------------
printf '\n%d passed, %d failed\n' "${pass_count}" "${fail_count}"
(( fail_count == 0 ))
