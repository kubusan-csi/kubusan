#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# Shared test-eligibility engine and release verdicts (issue #562).
# Sourced by tests/run.sh with every other tests/lib file: definitions
# only, no side effects.

# Usage: ksan_test_eligible <test-file>
# THE eligibility engine for both runners (the 'suite' driver and the
# classic per-test/all loop): evaluates the declarative attribute lines
# of a test file -- ksan-supported-modes and ksan-requires-* -- each in
# its own subshell, stopping at the first non-zero verdict.
#
# Exit codes:
#   0   the test can run
#   77  the test must be skipped; the attribute function printed its
#       "SKIP: ..." reason on stderr (capture with 2>&1 like both
#       runners do)
#   *   broken attribute line or attribute usage error -- a harness
#       failure both runners report as a failed test rather than
#       silently running or skipping an unintended one.
#
# The attribute functions SKIP by RETURNING 77 (issue #562): the old
# bare `exit 77` killed run.sh itself when the classic loop evaluated a
# mode line, aborting the catalog before its skip accounting. Only the
# subshell per attribute dies here, so even a helper that still exits
# takes the same recorded-skip path instead of the whole run. Checks
# whose input the caller cannot know yet (node inventory, KubeVirt CRDs
# on a cluster that the classic runner only starts inside __run) defer
# to the authoritative re-evaluation when __run sources the test body:
# the attribute lines are part of the test, so every context ends up
# evaluating them once with full state.
ksan_test_eligible() {
    local __attrs __line __rc
    __attrs="$( grep -E '^(ksan-supported-modes|ksan-requires-[a-z0-9-]+)( |$)' "$1" || true )"
    while IFS= read -r __line; do
        [[ -n "${__line}" ]] || continue
        ( eval "${__line}" ) || { __rc="$?"; return "${__rc}"; }
    done <<< "${__attrs}"
}
export -f ksan_test_eligible

# Release verdicts -- the run.sh exit codes both runners end with
# (issue #562; the table is documented in tests/README.md and
# run.sh --help):
KSAN_VERDICT_OK=0                  # all executed tests passed
KSAN_VERDICT_FAILED=1              # at least one test failed
KSAN_VERDICT_USAGE=2               # usage error (run.sh argument parsing)
KSAN_VERDICT_NOTHING_COMPLETED=78  # every selected test was skipped, or
                                   # fewer than the
                                   # KSAN_ACCEPT_MIN_COMPLETED tests
                                   # completed
KSAN_VERDICT_INFRA_ERROR=80        # infrastructure failure: the
                                   # deploy/readiness phase failed or the
                                   # cluster API was unreadable
KSAN_VERDICT_CANCELED=130          # canceled run (SIGINT/SIGTERM or
                                   # ksan-cancel), 128+SIGINT
export KSAN_VERDICT_OK KSAN_VERDICT_FAILED KSAN_VERDICT_USAGE \
    KSAN_VERDICT_NOTHING_COMPLETED KSAN_VERDICT_INFRA_ERROR KSAN_VERDICT_CANCELED

# Usage: ksan_release_verdict <passed> <failed> <skipped> <canceled>
# Echoes the release verdict for the per-result tallies. Precedence:
# cancellation > failure > acceptance minimum > all-skipped.
#
# An all-skipped selection is NOT success (issue #562: the old runners
# exited 0 when everything skipped, and even a canceled run could end
# green): "everything skipped" makes no statement about the product.
# KSAN_ALLOW_ALL_SKIPPED=1 accepts such runs for job types that
# deliberately select nothing; it does not waive an acceptance minimum.
# KSAN_ACCEPT_MIN_COMPLETED=<n> marks a release run and requires at
# least n completed (passed, i.e. non-skipped) tests.
ksan_release_verdict() {
    local __passed="$1" __failed="$2" __skipped="$3" __canceled="$4"
    local __min="${KSAN_ACCEPT_MIN_COMPLETED:-}"

    if (( __canceled > 0 )); then
        echo "${KSAN_VERDICT_CANCELED}"
        return
    fi
    if (( __failed > 0 )); then
        echo "${KSAN_VERDICT_FAILED}"
        return
    fi
    if [[ -n "${__min}" ]]; then
        if [[ ! "${__min}" =~ ^[0-9]+$ ]]; then
            >&2 echo "WARNING: KSAN_ACCEPT_MIN_COMPLETED='${__min}' is not a number; falling back to the minimum 1."
            __min=1
        fi
        if (( __passed < __min )); then
            echo "${KSAN_VERDICT_NOTHING_COMPLETED}"
            return
        fi
    elif (( __passed == 0 )) && [[ -z "${KSAN_ALLOW_ALL_SKIPPED:-}" ]]; then
        echo "${KSAN_VERDICT_NOTHING_COMPLETED}"
        return
    fi
    echo "${KSAN_VERDICT_OK}"
}
export -f ksan_release_verdict
