#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# Functions below are called by run.sh (which sources this file); the
# run.sh globals they consume and the quoted ksan-poll commands are
# intentional.
# shellcheck disable=SC2034,SC2154,SC2016

# Unattended e2e suite mode ('run.sh ... suite'):
#
#   1. deploy the driver once on the existing cluster (idempotent),
#   2. run the selected t/* tests sequentially, continuing after
#      failures (unless --fail-fast),
#   3. write a JUnit XML report (one testcase per test, with duration,
#      failure details and skip reasons) after every test so that an
#      interrupted run still leaves a usable report,
#   4. collect a diagnostics log archive (cluster state and workload
#      logs via kubectl only; node-level LVM state only when the
#      deployer provides node SSH access),
#   5. print a human-readable summary and end with the shared release
#      verdict (tests/lib/eligibility.sh, issue #562): 0 only for a
#      completed, passing run; 1 on failures; 78 when nothing completed
#      (all-skipped / unmet KSAN_ACCEPT_MIN_COMPLETED); 80 on an
#      infrastructure failure (deploy phase); 130 when canceled.
#      Storage leaks and a failed uninstall are recorded as dedicated
#      '<leak-check>' / '<teardown>' JUnit failures and count as
#      failures for that verdict (issue #565).
#
# The whole run is designed for stdin-free unattended execution.

# Result tables, one entry per test, filled by __suite_record.
suite_names=()
suite_statuses=() # pass | fail | skip
suite_seconds=()  # duration in seconds, 3 decimal places
suite_details=()  # skip reason or failure message (incl. log tail)

# Usage: __suite_xml_escape <string>
# Remove ANSI sequences and control characters that are invalid in XML,
# then escape the XML metacharacters. Done with sed on purpose: in bash
# parameter substitution the special meaning of '&' in the replacement
# text depends on the bash version.
__suite_xml_escape() {
    printf '%s' "$1" |
        sed -e 's/\x1b\[[0-9;?]*[a-zA-Z]//g' \
            -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g' \
            -e 's/"/\&quot;/g' |
        tr -d '\000-\010\013\014\016-\037'
}

# Usage: __suite_ns_to_seconds <nanoseconds>
__suite_ns_to_seconds() {
    printf '%d.%03d' "$(( $1 / 10**9 ))" "$(( ( $1 % 10**9 ) / 10**6 ))"
}

# Usage: __suite_write_junit
# Render the aggregated JUnit report atomically. Called after every
# recorded test so an interrupted or killed run still leaves a report
# covering everything that finished.
__suite_write_junit() {
    local __i __n="${#suite_names[@]}" __failures=0 __skipped=0

    for (( __i = 0; __i < __n; ++__i )); do
        case "${suite_statuses[__i]}" in
        fail) : $(( ++__failures )) ;;
        skip) : $(( ++__skipped )) ;;
        esac
    done

    {
        printf '<?xml version="1.0" encoding="UTF-8"?>\n'
        printf '<testsuites name="kubusan-e2e-%s" tests="%d" failures="%d" skipped="%d" timestamp="%s">\n' \
            "$( __suite_xml_escape "${deploy_tool}" )" "${__n}" "${__failures}" "${__skipped}" "${suite_timestamp}"
        printf '  <testsuite name="tests/t" tests="%d" failures="%d" skipped="%d">\n' \
            "${__n}" "${__failures}" "${__skipped}"
        for (( __i = 0; __i < __n; ++__i )); do
            printf '    <testcase name="%s" classname="kubusan.tests.t" time="%s"' \
                "$( __suite_xml_escape "${suite_names[__i]}" )" "${suite_seconds[__i]}"
            case "${suite_statuses[__i]}" in
            skip)
                printf '>\n      <skipped message="%s"/>\n    </testcase>\n' \
                    "$( __suite_xml_escape "${suite_details[__i]}" )"
                ;;
            fail)
                printf '>\n      <failure message="%s">%s</failure>\n    </testcase>\n' \
                    "$( __suite_xml_escape "${suite_details[__i]%%$'\n'*}" )" \
                    "$( __suite_xml_escape "${suite_details[__i]}" )"
                ;;
            *)
                printf '/>\n'
                ;;
            esac
        done
        printf '  </testsuite>\n</testsuites>\n'
    } > "${junit_file}.tmp" && mv -f "${junit_file}.tmp" "${junit_file}"
}

# Usage: __suite_record <name> <pass|fail|skip> <seconds> <detail>
__suite_record() {
    suite_names+=( "$1" )
    suite_statuses+=( "$2" )
    suite_seconds+=( "$3" )
    suite_details+=( "$4" )
    __suite_write_junit
}

# The test-eligibility check lives in the shared engine
# ksan_test_eligible (tests/lib/eligibility.sh, issue #562) -- the
# classic per-test runner uses the very same function. Exit code 0:
# the test can run; 77: skip (reason on stderr); any other code:
# broken attribute line (a harness error worth failing on rather than
# silently running or skipping an unintended test).

# Usage: __suite_dump <name> <kubectl args...>
# Dump the output of one kubectl command to the state directory of the
# diagnostics collection; never abort the collection on failures (many
# resources are optional and may simply not exist).
__suite_dump() {
    local __name="$1"
    shift
    kubectl --request-timeout=60s "$@" > "${diagnostics_dir}/state/${__name}.txt" 2>&1 || true
}

# Usage: __suite_pod_logs <namespace> <pod-name>
__suite_pod_logs() {
    local __ns="$1" __pod="$2"
    kubectl --request-timeout=60s --namespace "${__ns}" logs "${__pod}" \
        --all-containers --prefix > "${diagnostics_dir}/logs/${__ns}.${__pod}.log" 2>&1 || true
    # Previous container instances catch crash loops during the run.
    kubectl --request-timeout=60s --namespace "${__ns}" logs "${__pod}" \
        --all-containers --previous --prefix > "${diagnostics_dir}/logs/${__ns}.${__pod}.previous.log" 2>&1 || true
}

# Usage: __suite_collect_artifacts
# Collect cluster state, driver and snapshotter logs (through kubectl
# only), node-level LVM state where the deployer provides node access,
# the per-test logs and the JUnit report into a tar.gz archive.
__suite_collect_artifacts() {
    diagnostics_dir="${artifacts_dir}/diagnostics"
    rm -rf "${diagnostics_dir}"
    mkdir -p "${diagnostics_dir}/state" "${diagnostics_dir}/logs"

    __log_cyan 'Collecting diagnostics (this may take a moment)...'

    __suite_dump nodes get nodes -o wide --show-labels
    __suite_dump pods get pods --all-namespaces -o wide --show-labels
    __suite_dump pvcs get persistentvolumeclaims --all-namespaces -o wide
    __suite_dump pvs get persistentvolumes -o wide
    __suite_dump volumes get volumes.kubusan.io --namespace kubusan-system -o wide
    __suite_dump snapshots get snapshots.kubusan.io --namespace kubusan-system -o wide
    __suite_dump thinpoollvs get thinpoollvs.kubusan.io --namespace kubusan-system -o wide
    __suite_dump linearlvs get linearlvs.kubusan.io --namespace kubusan-system -o wide
    __suite_dump nbdexports get nbdexports.kubusan.io --namespace kubusan-system -o wide
    __suite_dump volumesnapshotclasses get volumesnapshotclasses.snapshot.storage.k8s.io -o wide
    __suite_dump volumesnapshotcontents get volumesnapshotcontents.snapshot.storage.k8s.io -o wide
    __suite_dump volumesnapshots get volumesnapshots.snapshot.storage.k8s.io --all-namespaces -o wide
    __suite_dump storageclasses get storageclasses -o wide
    __suite_dump events get events --all-namespaces --sort-by=.lastTimestamp

    # KubuSAN driver workloads (incl. the external-snapshotter sidecars
    # in csi-controller-plugin) and the snapshot-controller.
    local __pod
    while read -r __pod; do
        [[ -n "${__pod}" ]] || continue
        __suite_pod_logs kubusan-system "${__pod}"
    done < <(
        kubectl --request-timeout=60s --namespace kubusan-system get pods \
            --output name 2> /dev/null | sed 's|^pod/||' || true
    )
    while read -r __pod; do
        [[ -n "${__pod}" ]] || continue
        __suite_pod_logs kube-system "${__pod}"
    done < <(
        kubectl --request-timeout=60s --namespace kube-system get pods \
            --output name 2> /dev/null | sed 's|^pod/||' |
            grep snapshot-controller || true
    )

    # Node-level state requires node access, which no deployer gives in
    # external mode; omit cleanly in that case.
    if (( ${support_node_access:-0} )) &&
        declare -F "ksan-${deploy_tool}-ssh-into-node" > /dev/null; then
        local __node
        for __node in "${NODES[@]}"; do
            "ksan-${deploy_tool}-ssh-into-node" "${__node}" \
                'pvs; vgs; lvs -a -o+lv_tags,segtype,origin; dmsetup info; dmsetup ls; ls /sys/block; dmesg | tail -n 200' \
                > "${diagnostics_dir}/state/node.${__node}.txt" 2>&1 || true
        done
    else
        printf 'Node access is not available for deployer "%s"; node-level LVM state was not collected.\n' \
            "${deploy_tool}" > "${diagnostics_dir}/state/lvm.NOTE.txt"
    fi

    [[ -d "${suite_logs_dir}" ]] &&
        cp -a "${suite_logs_dir}" "${diagnostics_dir}/suite-logs" || true
    cp -f "${junit_file}" "${diagnostics_dir}/junit.xml" 2> /dev/null || true

    rm -f "${archive_file}"
    if tar -czf "${archive_file}" -C "${artifacts_dir}" diagnostics; then
        __log_cyan "Diagnostics archive written to '%s'." "${archive_file}"
    else
        __log_yellow 'Failed to write the diagnostics archive!'
    fi
    rm -rf "${diagnostics_dir}"
}

# Usage: __suite_leak_check
# Strict storage-leak check (issue #565). Diffs the current
# run-relevant inventory (Volume, kubusan PV, Snapshot, ThinPoolLv,
# LinearLv, NbdExport -- the old list omitted LinearLv) against the
# post-deploy baseline and records anything the run added and left
# behind as a dedicated '<leak-check>' JUnit outcome, which FAILS the
# release verdict. The old check ran only with --teardown, merely
# warned, and read an API error as "no leaks". A canceled run skips it:
# an interrupted deletion is not leak evidence, and the verdict is 130
# anyway.
__suite_leak_check() {
    if (( "${canceled:-0}" )); then
        __log_yellow 'Skipping the storage leak check: the run was canceled.'
        return 0
    fi
    if [[ ! -f "${baseline_file}" ]]; then
        # No baseline (the read after the deploy phase failed): the
        # run-owned inventory cannot be established, which must not
        # silently pass (issue #565).
        __suite_record '<leak-check>' 'fail' '0.000' \
            'storage leak check has no baseline: the inventory read after the deploy phase failed (the cluster API was unreadable)'
        __log_red 'Leak check FAILED: no inventory baseline (the API was unreadable).'
        return 0
    fi

    local __current="${artifacts_dir}/inventory-end.txt" __leaked __describe
    if ! ksan_inventory | sort > "${__current}"; then
        __suite_record '<leak-check>' 'fail' '0.000' \
            'storage leak check failed: the cluster API did not answer the final inventory reads'
        __log_red 'Leak check FAILED: the cluster API did not answer the inventory reads.'
        return 0
    fi

    __leaked="$( comm -13 "${baseline_file}" "${__current}" )"
    if [[ -z "${__leaked}" ]]; then
        __log_cyan 'Leak check: no run-owned storage objects leaked.'
        return 0
    fi

    # Evidence: describe the leaked objects (best effort, they may
    # vanish in between) and note where the host-level state lives.
    __describe="$( ksan_describe_leaks <<< "${__leaked}" )"
    __log_red 'Storage leaked after the suite (created by this run, still present):'
    printf '%s\n' "${__leaked}"
    printf '%s\n' "${__describe}"
    __log_yellow 'Host-level dm/nbd evidence: the diagnostics archive adds dmsetup/nbd state per node when the deployer provides node access.'
    __suite_record '<leak-check>' 'fail' '0.000' \
        "$( printf 'run-owned storage leaked: %s\n%s' "${__leaked}" "${__describe}" )"
    return 0
}

# Usage: __suite_teardown_phase
# Uninstall KubuSAN (--teardown) and record the result as a dedicated
# '<teardown>' JUnit outcome: a failed uninstall FAILS the release
# verdict (issue #565) instead of degrading to a warning line while the
# exit code depended solely on the test-failure counter. A successful
# uninstall records nothing -- it is not a test and must not pad the
# KSAN_ACCEPT_MIN_COMPLETED tally.
__suite_teardown_phase() {
    __big_log 33 'Suite: tearing KubuSAN down (--teardown)...'
    local __uninstall_rc=0
    set +o errexit
    if declare -F "__${deploy_tool}_uninstall" > /dev/null; then
        "__${deploy_tool}_uninstall"
    else
        kubectl delete --ignore-not-found --timeout=180s \
            -k "${repo_root}/deploy/kubernetes"
    fi
    __uninstall_rc="$?"
    set -o errexit
    if (( __uninstall_rc != 0 )); then
        __log_red 'Uninstalling KubuSAN failed (exit code %d); recorded as a failed teardown.' "${__uninstall_rc}"
        __suite_record '<teardown>' 'fail' '0.000' \
            "uninstalling KubuSAN failed (exit code ${__uninstall_rc})"
    fi
    return 0
}

# Usage: __suite_print_summary
__suite_print_summary() {
    local __i __num_passed=0 __num_failed=0 __num_skipped=0 __status
    printf '\n'
    printf '=== KubuSAN e2e suite summary (%s) ===\n' "${deploy_tool}"
    printf '%-4s %-36s %10s  %s\n' 'RESULT' 'TEST' 'TIME' 'DETAIL'
    for (( __i = 0; __i < ${#suite_names[@]}; ++__i )); do
        case "${suite_statuses[__i]}" in
        pass) : $(( ++__num_passed )) ;;
        fail) : $(( ++__num_failed )) ;;
        skip) : $(( ++__num_skipped )) ;;
        esac
        __status="${suite_statuses[__i]^^}"
        printf '%-4s %-36s %10s  %s\n' "${__status}" "${suite_names[__i]}" \
            "${suite_seconds[__i]}s" "${suite_details[__i]%%$'\n'*}"
    done
    printf '%-4s %-36s %10s  %s\n' 'TOTAL' \
        "${__num_passed} passed, ${__num_failed} failed, ${__num_skipped} skipped" \
        '' "${#suite_names[@]} total"
    printf 'JUnit report:  %s\n' "${junit_file}"
    printf 'Log archive:   %s\n' "${archive_file}"
    printf '\n'
}

# Usage: __suite_delete_leftovers <kind> <name>...
# Normal cleanup deletion whose --wait cannot hang: blocked CSI
# teardowns must not stall an unattended run. Destructive recovery
# (force-delete past a stuck finalizer) is NOT part of it -- see
# __suite_clean_leftovers and issue #565.
__suite_delete_leftovers() {
    local __kind="$1"
    shift
    kubectl delete "${__kind}" "$@" --wait=true --timeout=90s || true
}

# Usage: __suite_clean_leftovers
# Delete resources left behind by a previous (possibly failed) test so
# that tests stay isolated although they share one cluster (the classic
# per-test mode gets a fresh cluster instead).
#
# Normal cleanup only deletes; it never destroys evidence (issue #565):
# the old path force-deleted objects and stripped finalizers by NAME
# PREFIX, which hid exactly the stuck teardowns the suite is meant to
# report and risked state outside the run's ownership. A leftover that
# survives this pass is picked up by the end-of-run '<leak-check>' (and
# by __suite_clean_leftovers of the next run). Set
# KSAN_SUITE_FORCE_CLEANUP=1 to additionally run the destructive
# recovery: force-deletes past finalizers, on top of the normal pass.
__suite_clean_leftovers() {
    local __kind __names __name

    for __kind in pod persistentvolumeclaim volumesnapshot; do
        __names="$( kubectl get "${__kind}" --no-headers --ignore-not-found \
            -o custom-columns=NAME:.metadata.name 2> /dev/null |
            grep -E '^test-' || true )"
        [[ -n "${__names}" ]] || continue
        # shellcheck disable=SC2086  # deliberate word splitting
        __log_yellow "Deleting leftover %s from a previous run: %s" \
            "${__kind}" "${__names}"
        # shellcheck disable=SC2086  # deliberate word splitting
        __suite_delete_leftovers "${__kind}" ${__names}
        if [[ -n "${KSAN_SUITE_FORCE_CLEANUP:-}" ]]; then
            # Destructive recovery, explicitly opted in: objects stuck
            # terminating would block same-named re-creation; dropping
            # their finalizers may orphan the underlying volume.
            while read -r __name; do
                [[ -n "${__name}" ]] || continue
                __log_yellow "WARNING: '%s' is stuck terminating; force-deleting it and dropping its finalizers (its underlying volume may need manual cleanup)." "${__name}"
                # shellcheck disable=SC2086  # deliberate word splitting
                kubectl delete "${__kind}" ${__names} \
                    --force --grace-period=0 --wait=false || true
                kubectl patch "${__kind}" "${__name}" \
                    --type=merge -p '{"metadata":{"finalizers":null}}' || true
            done < <(
                # shellcheck disable=SC2086  # deliberate word splitting
                kubectl get "${__kind}" ${__names} --no-headers --ignore-not-found \
                    -o custom-columns=NAME:.metadata.name 2> /dev/null || true
            )
        fi
    done

    # Single objects with fixed names that tests may leave behind when
    # they fail halfway.
    kubectl delete --ignore-not-found --timeout=60s \
        configmap csi-parameters pod csi-sanity || true
    kubectl delete --ignore-not-found --timeout=60s quota storage-quota || true
    kubectl delete --ignore-not-found --timeout=60s storageclass second || true
    kubectl delete --ignore-not-found --wait=false --timeout=60s \
        --namespace kubusan-system thinpoollv thinpoollv nbdexport export || true
}

# Issue #565: the failure tally comes from the RECORDED results, not
# from the test-phase --fail-fast counter, so the dedicated
# '<leak-check>' and '<teardown>' failures fail strict acceptance too.
# Assigns suite_verdict plus the tallies (dynamic scope: callers read
# them without a command substitution, which would hide the writes).
__suite_verdict() {
    local __j
    suite_num_passed=0
    suite_num_failed=0
    suite_num_skipped=0
    suite_num_canceled=0
    for (( __j = 0; __j < ${#suite_names[@]}; ++__j )); do
        case "${suite_statuses[__j]}" in
        pass) : $(( ++suite_num_passed )) ;;
        fail) : $(( ++suite_num_failed )) ;;
        skip)
            : $(( ++suite_num_skipped ))
            if [[ "${suite_details[__j]}" = canceled ]]; then
                : $(( ++suite_num_canceled ))
            fi
            ;;
        esac
    done
    suite_verdict="$( ksan_release_verdict "${suite_num_passed}" \
        "${suite_num_failed}" "${suite_num_skipped}" "${suite_num_canceled}" )"
}

# Usage: __suite_run
# The suite driver, called by run.sh for the 'suite' verb. Never
# returns: exits with the shared release verdict (see the header of
# this file and tests/lib/eligibility.sh, issue #562).
__suite_run() {
    junit_file="${artifacts_dir}/junit.xml"
    archive_file="${artifacts_dir}/kubusan-suite-diagnostics.tar.gz"
    suite_logs_dir="${artifacts_dir}/suite-logs"
    suite_timestamp="$( date -u +%Y-%m-%dT%H:%M:%SZ )"
    # run.sh sets uninstall_kubusan from --teardown; the phases below
    # must not uninstall between tests, so keep the decision apart.
    local __do_teardown="${uninstall_kubusan}"

    rm -f "${junit_file}"
    mkdir -p "${artifacts_dir}" "${suite_logs_dir}"

    # ---- deploy phase (reuses the regular deploy path) ---------------
    __big_log 33 'Suite: deploying KubuSAN...'
    test_name='<deploy>'
    deploy_only=1
    install_kubusan=1
    uninstall_kubusan=0
    # __run reports the phase result in the global exit_code; its return
    # status only reflects the last statement executed. The :- default
    # covers a run that died before assigning it.
    set +o errexit
    __run
    local __deploy_rc="${exit_code:-1}"
    set -o errexit
    deploy_only=0
    if (( __deploy_rc != 0 )); then
        __suite_record '<deploy>' 'fail' '0.000' \
            "suite deployment failed (exit code ${__deploy_rc}); see console output"
        __suite_collect_artifacts
        __suite_print_summary
        # Infrastructure failure: an explicit verdict distinct from a
        # test failure (issue #562).
        exit "${KSAN_VERDICT_INFRA_ERROR}"
    fi

    __log_cyan 'Suite: cluster ready (%d node(s)%s).' "${#NODES[@]}" \
        "${ksan_features:+, features: ${ksan_features}}"
    # The driver stays installed; tests only run against it (with the
    # per-test health re-check that __run performs).
    install_kubusan=0

    # Storage-leak baseline (issue #565): whatever exists right after
    # the deploy belongs to the driver/setup, not to the run; the
    # '<leak-check>' reports only objects the run added.
    baseline_file="${artifacts_dir}/inventory-baseline.txt"
    if ksan_inventory | sort > "${baseline_file}.tmp"; then
        mv -f "${baseline_file}.tmp" "${baseline_file}"
    else
        rm -f "${baseline_file}.tmp"
        __log_yellow 'Could not read the storage inventory baseline; the final leak check will report this as a failure.'
    fi

    # ---- test phase ---------------------------------------------------
    local __test __base __log_file __start_ns __end_ns __exit_code __reason
    local __failed=0
    for (( test_i = 0; test_i < ${#tests[@]}; ++test_i )); do
        __test="${tests[test_i]}"
        test_name="$( realpath --relative-to=. "${__test}" )"
        test_resolved="$( realpath -e "${__test}" )"
        # Test files outside the repository have silly '..' based
        # relative names; show them as absolute paths.
        if [[ "${test_name}" == ../* ]]; then
            test_name="${test_resolved}"
        fi
        __base="$( basename "${test_resolved}" .sh )"
        __log_file="${suite_logs_dir}/${__base}.$(( test_i + 1 )).log"
        rm -f "${__log_file}"

        __start_ns="$( date +%s%N )"

        if (( canceled )); then
            __suite_record "${test_name}" 'skip' '0.000' 'canceled'
            continue
        fi
        if (( fail_fast )) && (( __failed > 0 )); then
            __suite_record "${test_name}" 'skip' '0.000' 'not run (--fail-fast)'
            continue
        fi

        __big_log 33 'Suite: running test %s (%d of %d)...' \
            "${test_name}" "$(( test_i + 1 ))" "${#tests[@]}"

        set +o errexit
        __reason="$( ksan_test_eligible "${test_resolved}" 2>&1 )"
        __exit_code="$?"
        set -o errexit

        if (( __exit_code != 0 )); then
            # Skipped (77, reason from the attribute function) or broken
            # attribute line (any other code: a harness error worth
            # failing on rather than silently mis-running the test).
            if (( __exit_code == 77 )) && [[ -z "${__reason}" ]]; then
                __reason='skipped by test attribute'
            elif (( __exit_code != 77 )); then
                __reason="eligibility check of ${test_name} failed (exit code ${__exit_code}): ${__reason}"
            fi
        else
            __suite_clean_leftovers
            # Capture the test output to a file (for the JUnit failure
            # details and the log archive) and echo it afterwards. A
            # 'tee' pipe would run __run in a subshell, losing the
            # exit_code global it reports through; __run needs no stdin.
            set +o errexit
            exit_code=''
            __run > "${__log_file}" 2>&1
            __exit_code="${exit_code:-1}"
            set -o errexit
            cat "${__log_file}"
        fi
        __end_ns="$( date +%s%N )"

        case "${__exit_code}" in
        0)
            __suite_record "${test_name}" 'pass' \
                "$( __suite_ns_to_seconds "$(( __end_ns - __start_ns ))" )" ''
            ;;
        77)
            printf '%s\n' "${__reason}"
            __suite_record "${test_name}" 'skip' \
                "$( __suite_ns_to_seconds "$(( __end_ns - __start_ns ))" )" "${__reason}"
            ;;
        *)
            : $(( ++__failed ))
            local __tail=''
            [[ -f "${__log_file}" ]] && __tail="$( tail -n 120 "${__log_file}" )"
            __suite_record "${test_name}" 'fail' \
                "$( __suite_ns_to_seconds "$(( __end_ns - __start_ns ))" )" \
                "$( printf 'test %s failed (exit code %d)\n%s' "${test_name}" "${__exit_code}" "${__tail}" )"
            ;;
        esac
    done

    # ---- storage leak check + teardown (issue #565) --------------------
    # The leak check now runs for EVERY completed run (not only with
    # --teardown) and its '<leak-check>' outcome can fail the verdict;
    # the uninstall is a '<teardown>' outcome with the same standing.
    __suite_leak_check
    if (( __do_teardown )); then
        __suite_teardown_phase
    fi

    # ---- artifacts + summary ------------------------------------------
    __suite_collect_artifacts
    __suite_print_summary

    # ---- release verdict (issues #562, #565) ----------------------------
    # The shared verdict (tests/lib/eligibility.sh): a canceled run
    # exits 130 and an all-skipped selection (or an unmet
    # KSAN_ACCEPT_MIN_COMPLETED minimum) exits 78 -- both used to end
    # this suite with 0, because cancellation was recorded as a plain
    # skip and the old tail was `exit $(( __failed > 0 ))`.
    __suite_verdict
    local __verdict="${suite_verdict}"
    case "${__verdict}" in
    "${KSAN_VERDICT_NOTHING_COMPLETED}")
        if (( suite_num_passed == 0 )); then
            __log_red 'Release verdict: every selected test was skipped (nothing completed). This is not a pass; set KSAN_ALLOW_ALL_SKIPPED=1 for deliberately empty selections.'
        else
            __log_red 'Release verdict: only %d tests completed, below the KSAN_ACCEPT_MIN_COMPLETED=%s acceptance minimum.' \
                "${suite_num_passed}" "${KSAN_ACCEPT_MIN_COMPLETED}"
        fi
        ;;
    "${KSAN_VERDICT_CANCELED}")
        __log_yellow 'Release verdict: the run was canceled (SIGINT/SIGTERM); %d test(s) did not reach a verdict.' "${suite_num_canceled}"
        ;;
    esac
    exit "${__verdict}"
}
