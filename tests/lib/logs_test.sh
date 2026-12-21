#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Offline unit tests for the log stamping helpers (tests/lib/logs.sh),
# issue #580.
#
# Background: every stamp rendered the elapsed seconds with
# `printf '%6.1f'`, and bash parses float arguments per LC_NUMERIC.  On
# a comma-decimal machine the dot-decimal string from __elapsed is an
# "invalid number": printf printed a broken "0,0" stamp AND returned 1.
# Under the runner's `set -o errexit` a single plain __log_red /
# __canceled statement on a failure, cancel or release-verdict path then
# aborted the whole runner with rc 1 -- the issue #562 verdicts
# (78/80/130) and the crash-guard infra verdict (3) could never fire.
# CI runs the C locale and could never see this.
#
# Case classes:
#   a) every __log colour and __big_log return 0 with a dot-decimal stamp
#   b) the same under a comma-decimal locale (skipped when the machine
#      has no such locale installed)
#   c) the __elapsed format itself (integer printf, locale-safe)
#   d) mechanism pin: the raw unpinned float printf must still fail on a
#      comma locale (documents WHY the LC_NUMERIC=C prefix exists)
#   e) an errexit runner survives the verdict-style log call on a comma
#      locale (the issue's actual failure mode)
#   f) no locale leakage back to the caller

set -o errexit -o nounset -o pipefail

# tests/run.sh sources every tests/lib/*.sh unconditionally; stay inert
# when sourced and only run the cases when invoked directly.
[[ "${BASH_SOURCE[0]}" == "${0}" ]] || return 0

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=/dev/null
source "${script_dir}/logs.sh"

# logs.sh references these runner globals:
# shellcheck disable=SC2034  # consumed by the sourced logs.sh helpers
start_time=$( date +%s%N )
# shellcheck disable=SC2034  # consumed by the sourced logs.sh helpers
pause_on_failure=0

pass_count=0
fail_count=0

ok() {
    pass_count=$(( pass_count + 1 ))
    printf 'ok   %s\n' "$1"
}
ko() {
    fail_count=$(( fail_count + 1 ))
    printf 'FAIL %s\n' "$1" >&2
}

# First comma-decimal locale installed on this machine, empty if none.
comma_locale=''
for candidate in de_DE.UTF-8 de_DE.utf8 de_DE; do
    if locale -a 2> /dev/null | grep -qix "${candidate}"; then
        comma_locale="${candidate}"
        break
    fi
done

# __check_log_fns <label> -- every public helper must return 0, stamp a
# dot-decimal seconds field, and stay silent on stderr.
__check_log_fns() {
    local label="$1" fn rc
    for fn in __log_red __log_green __log_yellow __log_cyan __big_log; do
        rc=0
        if [[ "${fn}" == __big_log ]]; then
            # __big_log takes an explicit <color> first.
            "${fn}" 35 "stamp %s" check > "${tmpdir}/${fn}.out" 2> "${tmpdir}/${fn}.err" || rc=$?
        else
            "${fn}" "stamp %s" check > "${tmpdir}/${fn}.out" 2> "${tmpdir}/${fn}.err" || rc=$?
        fi
        if (( rc != 0 )); then
            ko "${label}: ${fn} returned ${rc} (must be 0)"
        elif ! grep -q -e '--- \[ *[0-9]\+\.[0-9]\]' "${tmpdir}/${fn}.out"; then
            ko "${label}: ${fn} stamp is not dot-decimal: $( tr -d '\033' < "${tmpdir}/${fn}.out" | head -1 )"
        elif grep -q '0,0' "${tmpdir}/${fn}.out"; then
            ko "${label}: ${fn} stamp carries the broken comma form"
        elif [[ -s "${tmpdir}/${fn}.err" ]]; then
            ko "${label}: ${fn} printed to stderr: $( head -1 "${tmpdir}/${fn}.err" )"
        else
            ok "${label}: ${fn} rc=0, dot stamp"
        fi
    done
}

tmpdir="$(mktemp -d "${TMPDIR:-/tmp}/kubusan-logs-test.XXXXXX")"
trap 'rm -rf "${tmpdir}"' EXIT

# a) ambient locale
__check_log_fns ambient

# b) comma-decimal locale (the issue's machine class).  Run in THIS
# shell so the counters survive; restore the locale afterwards.
if [[ -n "${comma_locale}" ]]; then
    __saved_lc="${LC_ALL:-}"
    export LC_ALL="${comma_locale}"
    __check_log_fns "LC_ALL=${comma_locale}"
    if [[ -n "${__saved_lc}" ]]; then
        export LC_ALL="${__saved_lc}"
    else
        unset LC_ALL
    fi
else
    printf 'skip comma-locale cases (no de_DE locale installed)\n'
fi

# c) __elapsed format (integer printf -> always locale-safe)
if [[ "$( __elapsed )" =~ ^[0-9]+\.[0-9]{9}$ ]]; then
    ok '__elapsed emits <int>.<9 digits>'
else
    ko '__elapsed emitted a malformed stamp'
fi

if [[ -n "${comma_locale}" ]]; then
    # d) mechanism pin: the raw float printf the fix pins away still
    #    fails on this machine -- without the prefix the bug is real.
    rc=0
    LC_ALL="${comma_locale}" printf '%6.1f' 0.5 > /dev/null 2> /dev/null || rc=$?
    if (( rc != 0 )); then
        ok "raw LC_ALL=${comma_locale} printf '%6.1f' still fails (mechanism pinned)"
    else
        ko 'expected the raw comma-locale float printf to fail; the pin is untested here'
    fi

    # e) the issue's failure mode: a plain verdict-path log statement in
    #    an errexit runner must not abort the runner.
    rc=0
    out=$( LC_ALL="${comma_locale}" bash -c '
        set -o errexit -o nounset -o pipefail
        source "$1"
        start_time=$( date +%s%N )
        pause_on_failure=0
        __canceled "verdict path"
        echo sentinel' _ "${script_dir}/logs.sh" 2> /dev/null ) || rc=$?
    if (( rc == 0 )) && grep -q sentinel <<< "${out}"; then
        ok 'errexit runner survives the comma-locale verdict log'
    else
        ko "errexit runner aborted on the verdict log (rc=${rc}) -- issue #580 regression"
    fi

    # f) no locale leakage: the pinned calls do not change the caller.
    [[ "${LC_ALL:-}" != "${comma_locale}" ]] \
        && ok 'no LC_ALL leakage from the pinned helpers' \
        || ko 'the pinned helpers leaked LC_ALL to the caller'
fi

printf '%d passed, %d failed\n' "${pass_count}" "${fail_count}"
(( fail_count == 0 ))
