#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
# shellcheck disable=SC2154  # ksan_pod_assert_differ is assigned by the sourced test-utils.sh
#
# Offline unit tests for ksan_pod_assert_differ, the in-pod
# data-isolation assertion helper (issue #559).
#
# Background: the clone/snapshot tests used `! cmp` as their
# "the data must differ" assertion.  Bash exempts negated commands
# from `set -o errexit` and `!` normalizes the exit status to 0, so
# the test pod kept running - and reported success - both when the
# data stayed identical and when cmp hit an I/O error.  assert_differ
# accepts only cmp's differ verdict (exit 1).
#
# Case classes (per the issue's acceptance criteria):
#   a) data differs       -> success, pod script continues
#   b) data identical     -> failure, pod script aborts (errexit)
#   c) cmp I/O error      -> failure, pod script aborts (not "differs")
# plus the YAML-safety invariant (single-line source), an -n options
# pass-through pair, and a regression demonstration that documents
# the pre-fix `! cmp` behaviour the helper replaces.

set -o errexit -o nounset -o pipefail

# tests/run.sh sources every tests/lib/*.sh unconditionally; stay inert
# when sourced and only run the cases when invoked directly.
[[ "${BASH_SOURCE[0]}" == "${0}" ]] || return 0

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=/dev/null
source "${script_dir}/test-utils.sh"

workdir="$(mktemp -d "${TMPDIR:-/tmp}/kubusan-assert-differ-test.XXXXXX")"
trap 'rm -rf "${workdir}"' EXIT

pass_count=0
fail_count=0

ok() {
    pass_count=$(( pass_count + 1 ))
    printf 'PASS: %s\n' "$1"
}

nok() {
    fail_count=$(( fail_count + 1 ))
    printf 'FAIL: %s\n' "$1"
}

# Runs body as the top-level commands of a fresh bash with the exact
# shell options the test pod scripts use, with the helper source
# injected the same way the pod-spec heredocs expand it.
run_pod_fragment() {
    # shellcheck disable=SC2154  # assigned by the sourced test-utils.sh above
    bash -c "set -o errexit -o pipefail -o nounset -o xtrace
${ksan_pod_assert_differ}
$1" 2>/dev/null
}

# --- invariants -----------------------------------------------------------

if [[ "${ksan_pod_assert_differ}" != *$'\n'* ]]; then
    ok 'helper source is one line (heredoc/YAML-block-scalar safe)'
else
    nok 'helper source contains a newline: injection would break the pod-spec YAML'
fi

if printf '%s\n' "${ksan_pod_assert_differ}" | bash -n /dev/stdin; then
    ok 'helper source parses as bash'
else
    nok 'helper source does not parse as bash'
fi

# --- case a: data differs ---------------------------------------------------

printf 'AAAA' > "${workdir}/left"
printf 'BBBB' > "${workdir}/right"
if run_pod_fragment "assert_differ '${workdir}/left' '${workdir}/right'"; then
    ok 'differing data: assert_differ succeeds'
else
    nok 'differing data: assert_differ must succeed'
fi

# --- case b: identical data must ABORT the pod script -----------------------

out="$( run_pod_fragment "assert_differ '${workdir}/left' '${workdir}/left'
echo SURVIVED" )" && rc=0 || rc=$?
if (( rc != 0 )) && [[ "${out}" != *SURVIVED* ]]; then
    ok 'identical data: pod script fails and stops at the assertion'
else
    nok "identical data: pod script must fail before the next command (rc=${rc} out=${out})"
fi

# --- case c: cmp I/O error must NOT read as "differs" -----------------------

out="$( run_pod_fragment "assert_differ '${workdir}/no-such-file' '${workdir}/left'
echo SURVIVED" )" && rc=0 || rc=$?
if (( rc != 0 )) && [[ "${out}" != *SURVIVED* ]]; then
    ok 'cmp I/O error: pod script fails and stops at the assertion'
else
    nok "cmp I/O error: pod script must fail before the next command (rc=${rc} out=${out})"
fi

# --- options pass-through (the -n prefix form used by the tests) ------------

# Differ only BEYOND the compared prefix: with -n the prefix is equal,
# so the assertion (data must differ within -n bytes) must fail.
printf 'CCCCtail1' > "${workdir}/pre1"
printf 'CCCCtail2' > "${workdir}/pre2"
if run_pod_fragment "assert_differ -n 4 '${workdir}/pre1' '${workdir}/pre2'"; then
    nok '-n pass-through: equal prefixes must fail the must-differ assertion'
else
    ok '-n pass-through: equal prefix fails'
fi
if run_pod_fragment "assert_differ -n 9 '${workdir}/pre1' '${workdir}/pre2'"; then
    ok '-n pass-through: differing prefix succeeds'
else
    nok '-n pass-through: differing prefix must succeed'
fi

# --- regression demonstration: the replaced `! cmp` was inert ---------------

out="$( bash -c "set -o errexit -o pipefail -o nounset -o xtrace
! cmp '${workdir}/left' '${workdir}/left'
echo SURVIVED" 2>/dev/null )" && rc=0 || rc=$?
if (( rc == 0 )) && [[ "${out}" == *SURVIVED* ]]; then
    ok "documented pre-fix behaviour: '! cmp' passed on identical data (issue #559)"
else
    nok "bash errexit semantics changed: '! cmp' no longer demonstrates the bug (rc=${rc})"
fi

# --- summary -----------------------------------------------------------------

printf '\n%d passed, %d failed\n' "${pass_count}" "${fail_count}"
(( fail_count == 0 ))
