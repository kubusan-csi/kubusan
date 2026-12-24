#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Offline unit tests for the deployment readiness gates of issue #397,
# following the fake-kubectl stub pattern of tests/preflight/quorum_test.sh
# (no cluster access).  Covered:
#
#   ksan-poll-manager-stable (tests/lib/cluster-helpers.sh):
#     a) readiness passes, restart counts flat                      -> 0
#     b) manager restartCount grows during the wait                 -> 1 early,
#        red "crash loop" line naming pod and counts
#     c) restartCount already > 0 at gate start and stays flat      -> 0
#     d) never ready, restarts flat                                 -> 2 (timeout)
#     e) readiness passes but a restart grew during the same pass   -> 1
#     f) manager pods absent (no baseline)                          -> plain
#        ksan-poll behaviour (no crash detection, ready wins)
#
#   __external_ensure_crd (tests/deployers/external_iface.sh):
#     g) CRD missing   -> applied, Established observed             -> 0
#     h) CRD present, Established already                           -> 0 without apply
#     i) CRD carries a metadata.deletionTimestamp                   -> 1, loud, no apply
#     j) CRD never establishes                                      -> 1, mentions the timeout
#
#   ksan-poll-manager-stable API glitch handling (issue #562 -- the
#   guard must never trade a failed read for "no restarts"):
#     k) restart-count reads never succeed   -> 3 (infra error), loud,
#        even though the readiness command itself says "ready"
#     l) baseline readable after one glitch   -> guard works normally (ready -> 0)
#     m) every audit read after the baseline fails, readiness "true" -> 3, not 0
#     n) one glitched mid-loop snapshot, then a clean pass            -> 0
#
#   StorageClass fixture matrix of issue #560
#   (__external_fixture_classes / __external_storage_class_manifest /
#   __external_ensure_fixture_class):
#     o) the matrix declares kubusan-<mode> plus kubusan-thin on a
#        Linear run (the imperative thin snapshot/clone sources), only
#        kubusan-thin on a Thin run
#     p) the render carries every matrix class with the external volume
#        group substituted (no leftover test-vg1); a single-class
#        request renders exactly that document
#     q) clean cluster -> fixture created with the manifest identity and
#        the run-ownership marker
#     r) exact pre-existing fixture with the marker -> reused untouched
#     s) matching fixture WITHOUT the marker -> reused but reported as
#        not run-owned (undeploy must preserve it)
#     t) stale class (wrong volume group) / wrong mode -> loud replace
#     u) foreign provisioner occupying the fixture name -> refused, the
#        class is neither applied over nor deleted
#     v) unreadable StorageClass -> failure, no blind create

set -o errexit -o nounset -o pipefail

# run.sh's environment contract: '.' as decimal separator in the log
# timestamps, and the fake kubectl stub resolves the scenario files.
export LC_ALL=C
# Glitch-retry waits of the crash guard (issue #562): instant here.
export KSAN_GUARD_RETRY_DELAY=0

script_dir="$(dirname "$(realpath -e "$0")")"
tests_dir="${script_dir}/.."

workdir="$(mktemp -d "${TMPDIR:-/tmp}/kubusan-readiness-test.XXXXXX")"
export workdir
trap 'rm -rf "${workdir}"' EXIT

# Sources the libraries under test.  Both are sourced fragment files that
# only define functions and defaults, so this is side-effect-free; the
# ksan-poll command strings resolve against the exported helpers.
# start_time is a run.sh global the logging helpers use.
# shellcheck disable=SC2034
start_time="$( date +%s%N )"
# shellcheck disable=SC1091
source "${tests_dir}/lib/logs.sh"
# shellcheck disable=SC1091
source "${tests_dir}/lib/cluster-helpers.sh"
# __external_ensure_crd consumes repo_root only through its <crd_file>
# argument; the rest of the external deployer stays inert when sourced.
# shellcheck disable=SC2034
repo_root="${tests_dir}/.."
# shellcheck disable=SC1091
source "${script_dir}/external_iface.sh"

# --- fake kubectl ------------------------------------------------------
# Scenario state lives in files under the workdir:
#   restarts_seq   one snapshot per kubectl pod query, snapshots
#                  separated by '---' lines (a snapshot holds one
#                  "<pod> <count>" line per manager pod); the last
#                  snapshot repeats once exhausted
#   pod_query_n    invocation counter for the pod queries
#   crd_exists     "yes" | "no"
#   crd_deletion   deletionTimestamp string or empty
#   crd_established Established condition status string ("True"/"False"/"Unknown")
#   crd_applied    log of files passed to 'kubectl apply -f'
stub_kubectl() {
    local args="$*"
    case "${args}" in
        *pod*restartCount*)
            local n
            n="$( cat "${workdir}/pod_query_n" 2>/dev/null || echo 0 )"
            n=$(( n + 1 ))
            echo "${n}" > "${workdir}/pod_query_n"
            # Glitch scenario knobs (issue #562): pod_query_fail fails
            # every read, pod_query_fail_first <N> the first N reads,
            # pod_query_fail_after <N> all reads after the Nth,
            # pod_query_fail_at <N> exactly the Nth.
            local knob
            for knob in fail fail_first fail_after fail_at; do
                [[ -e "${workdir}/pod_query_${knob}" ]] || continue
                case "${knob}" in
                fail) ;;
                fail_first)
                    (( n <= $( cat "${workdir}/pod_query_fail_first" ) )) || continue ;;
                fail_after)
                    (( n > $( cat "${workdir}/pod_query_fail_after" ) )) || continue ;;
                fail_at)
                    (( n == $( cat "${workdir}/pod_query_fail_at" ) )) || continue ;;
                esac
                echo "fake kubectl: the connection to the server was refused" >&2
                return 1
            done
            awk -v want="$(( n ))" \
                'BEGIN { RS = "---\n"; ORS = "" } { rec[NR] = $0 }
                 END { printf "%s", (want <= NR ? rec[want] : rec[NR]) }' \
                "${workdir}/restarts_seq"
            ;;
        *"get crd"*deletionTimestamp*"|"*)
            # the combined poll query: "<deletionTimestamp>|<Established>"
            printf '%s|%s' \
                "$( cat "${workdir}/crd_deletion" 2>/dev/null )" \
                "$( cat "${workdir}/crd_established" 2>/dev/null )"
            ;;
        *"get crd"*deletionTimestamp*)
            # the pre-flight deletionTimestamp check
            printf '%s' "$( cat "${workdir}/crd_deletion" 2>/dev/null )"
            ;;
        *"get crd"*)
            # the existence check (stdout redirected by the caller)
            echo "get crd" >> "${workdir}/crd_query_log"
            [[ "$( cat "${workdir}/crd_exists" 2>/dev/null )" = yes ]]
            ;;
        *"apply -f -"*)
            # fixture-class creation (issue #560): capture the piped
            # manifest and materialise the StorageClass state from it.
            cat > "${workdir}/last_apply.yaml"
            echo "apply -f -" >> "${workdir}/apply_log"
            local name
            name="$( sed -n 's/^  name: //p' "${workdir}/last_apply.yaml" | head -1 )"
            {
                printf 'provisioner='; sed -n 's/^provisioner: //p' "${workdir}/last_apply.yaml"
                printf 'mode='; sed -n 's/^  mode: //p' "${workdir}/last_apply.yaml"
                printf 'vg='; sed -n 's/^  lvmVolumeGroup: //p' "${workdir}/last_apply.yaml"
                printf 'owner='; sed -n 's/^    app\.kubernetes\.io\/managed-by: //p' "${workdir}/last_apply.yaml"
            } > "${workdir}/sc.${name}"
            ;;
        *"get storageclass"*)
            local name
            name="${args#*get storageclass }"
            name="${name%% *}"
            if [[ -e "${workdir}/sc_api_fail" ]]; then
                echo "fake kubectl: storageclasses.storage.k8s.io: connection refused" >&2
                return 1
            fi
            if [[ -e "${workdir}/sc.${name}" ]] && [[ "${args}" == *jsonpath=* ]]; then
                # the combined identity query:
                # "<provisioner> <vg> <mode> <managed-by>"
                awk '
                    /^provisioner=/ { p = substr($0, 13) }
                    /^vg=/ { v = substr($0, 4) }
                    /^mode=/ { m = substr($0, 6) }
                    /^owner=/ { o = substr($0, 7) }
                    END { printf "%s %s %s %s", p, v, m, o }
                ' "${workdir}/sc.${name}"
            fi
            # absent + --ignore-not-found: empty output, exit 0
            ;;
        "delete"*storageclass*)
            echo "${args}" >> "${workdir}/delete_log"
            if [[ "${args}" == *--selector* ]]; then
                # ownership-scoped release: only run-owned classes die
                local f
                for f in "${workdir}"/sc.*; do
                    [[ -e "${f}" ]] || continue
                    grep -q '^owner=kubusan-test-harness$' "${f}" && rm -f "${f}"
                done
            else
                local seen=0 w name=""
                for w in "$@"; do
                    if (( seen )); then name="${w}"; break; fi
                    [[ "${w}" == storageclass ]] && seen=1
                done
                rm -f "${workdir}/sc.${name}"
            fi
            ;;
        "label storageclass "*)
            # 'label storageclass <name> key=value --overwrite'
            echo "${args}" >> "${workdir}/label_log"
            local f="${workdir}/sc.${3}"
            if [[ -e "${f}" ]]; then
                sed -i "s/^owner=.*/owner=${4#*=}/" "${f}"
            fi
            ;;
        *"apply -f"*)
            echo "${args##*apply -f }" >> "${workdir}/crd_applied"
            ;;
        *)
            echo "fake kubectl: unexpected call: ${args}" >&2
            return 1
            ;;
    esac
}
mkdir -p "${workdir}/bin"
printf '#!/bin/bash\nsource "%s/stub_lib.sh"\nstub_kubectl "$@"\n' "${workdir}" > "${workdir}/bin/kubectl"
chmod +x "${workdir}/bin/kubectl"
declare -f stub_kubectl > "${workdir}/stub_lib.sh"
export PATH="${workdir}/bin:${PATH}"

# --- test bookkeeping ---------------------------------------------------
pass_count=0
fail_count=0

# run_case <name> <expect_rc> <output_file> <command...>
# Runs the command, capturing rc and combined output, and compares.
run_case() {
    local name="$1" expect="$2" out="$3"
    shift 3
    local rc=0
    "$@" > "${out}" 2>&1 || rc=$?
    if (( rc != expect )); then
        echo "FAIL: ${name}: exit ${rc}, expected ${expect}"
        cat "${out}"
        : $(( ++fail_count ))
        return
    fi
    : $(( ++pass_count ))
    echo "ok: ${name}"
}

# --- ksan-poll-manager-stable -------------------------------------------
# a) readiness command succeeds immediately, restart counts flat (both
#    manager pods in one stable snapshot).
printf 'cluster-controller-manager-aaa 0\nnode-controller-manager-node1 0\n' > "${workdir}/restarts_seq"
run_case "a ready and stable -> 0" 0 "${workdir}/out" \
    ksan-poll-manager-stable 0 5 true

# b) crash loop: counts grow on the third pod query (iteration 2), the
#    gate must fail with 1 (not the timeout code 2) and name the pod.
printf 'cluster-controller-manager-aaa 0\n---\ncluster-controller-manager-aaa 0\n---\ncluster-controller-manager-aaa 1\n' > "${workdir}/restarts_seq"
rm -f "${workdir}/pod_query_n"
run_case "b growing restarts -> 1" 1 "${workdir}/out" \
    ksan-poll-manager-stable 0 9 false
grep -q 'cluster-controller-manager-aaa.*0 -> 1' "${workdir}/out" &&
    echo "ok: b names the pod and the counts" ||
    { echo "FAIL: b: no '0 -> 1' line"; cat "${workdir}/out"; : $(( ++fail_count )); }

# c) already-restarted before the gate starts, then flat: the baseline
#    is the start value, not zero -- must pass.
printf 'cluster-controller-manager-aaa 3\n' > "${workdir}/restarts_seq"
rm -f "${workdir}/pod_query_n"
run_case "c flat non-zero baseline -> 0" 0 "${workdir}/out" \
    ksan-poll-manager-stable 0 5 true

# d) never ready, restarts flat -> plain timeout.
printf 'cluster-controller-manager-aaa 0\n' > "${workdir}/restarts_seq"
rm -f "${workdir}/pod_query_n"
run_case "d never ready stable -> 2 (timeout)" 2 "${workdir}/out" \
    ksan-poll-manager-stable 0 3 false

# e) readiness succeeds but a restart grew between the growth check and
#    the passing iteration: the passing moment must still be audited.
#    Queries: 1 baseline 0, 2 in-iteration check 0, 3 final audit 1.
printf 'cluster-controller-manager-aaa 0\n---\ncluster-controller-manager-aaa 0\n---\ncluster-controller-manager-aaa 1\n' > "${workdir}/restarts_seq"
rm -f "${workdir}/pod_query_n"
run_case "e grew during the passing pass -> 1" 1 "${workdir}/out" \
    ksan-poll-manager-stable 0 5 true

# f) no manager pods at the start of the gate (empty baseline): the
#    crash guard stands down and ksan-poll semantics hold.
: > "${workdir}/restarts_seq"
rm -f "${workdir}/pod_query_n"
run_case "f empty baseline -> plain polling" 0 "${workdir}/out" \
    ksan-poll-manager-stable 0 5 true

# --- ksan-poll-manager-stable API glitches (issue #562) ------------------
# The pre-fix code took a glitched read as an empty-but-healthy
# snapshot and DISABLED the guard -- "no restarts" was reported for a
# state nobody had actually read.

# k) the API never answers: infra error (3), loudly, even though the
#    readiness command itself reports "ready" -- readiness without a
#    readable crash guard is not a verdict.
printf 'cluster-controller-manager-aaa 0\n' > "${workdir}/restarts_seq"
rm -f "${workdir}/pod_query_n"
: > "${workdir}/pod_query_fail"
run_case "k unreadable baseline -> 3 (infra error)" 3 "${workdir}/out" \
    ksan-poll-manager-stable 0 5 true
grep -qi 'baseline' "${workdir}/out" && grep -qi 'infra error' "${workdir}/out" &&
    echo "ok: k reports the unreadable baseline as an infra error" ||
    { echo "FAIL: k: no infra-error baseline message"; cat "${workdir}/out"; : $(( ++fail_count )); }

# l) transient glitch: the baseline read recovers within the retry
#    bound -> the guard works, a ready command passes.
printf 'cluster-controller-manager-aaa 0\n' > "${workdir}/restarts_seq"
rm -f "${workdir}/pod_query_n" "${workdir}/pod_query_fail"
printf '1\n' > "${workdir}/pod_query_fail_first"
run_case "l baseline glitch recovers -> 0" 0 "${workdir}/out" \
    ksan-poll-manager-stable 0 5 true

# m) baseline readable, every later audit read fails while the
#    readiness command claims "ready": passing must not be confirmed on
#    an unreadable audit -> the wait ends as infra error (3), not 0.
printf 'cluster-controller-manager-aaa 0\n' > "${workdir}/restarts_seq"
rm -f "${workdir}/pod_query_n" "${workdir}/pod_query_fail" "${workdir}/pod_query_fail_first"
printf '1\n' > "${workdir}/pod_query_fail_after"
run_case "m unreadable pass-moment audit -> 3, never 0" 3 "${workdir}/out" \
    ksan-poll-manager-stable 0 4 true
grep -qi 'unreadable' "${workdir}/out" &&
    echo "ok: m names the unreadable snapshots" ||
    { echo "FAIL: m: no unreadable message"; cat "${workdir}/out"; : $(( ++fail_count )); }

# n) a single glitched mid-loop snapshot with a clean audit at the
#    passing moment: polling continues and readiness wins.
#    Queries: 1 baseline ok, 2 mid-loop glitch, 3 passing audit ok.
printf 'cluster-controller-manager-aaa 0\n' > "${workdir}/restarts_seq"
rm -f "${workdir}/pod_query_n" "${workdir}/pod_query_fail_after"
printf '2\n' > "${workdir}/pod_query_fail_at"
run_case "n transient mid-loop glitch -> 0" 0 "${workdir}/out" \
    ksan-poll-manager-stable 0 5 true
rm -f "${workdir}/pod_query_fail_at"

# --- __external_ensure_crd -----------------------------------------------
crd_file="${workdir}/kubusan.io_linearlvs.yaml"
: > "${crd_file}"

# g) missing CRD: applied, then Established -> 0.
printf 'no' > "${workdir}/crd_exists"
printf '' > "${workdir}/crd_deletion"
printf 'True' > "${workdir}/crd_established"
rm -f "${workdir}/crd_applied"
run_case "g missing CRD applied and established -> 0" 0 "${workdir}/out" \
    __external_ensure_crd "${crd_file}" linearlvs.kubusan.io 3
grep -q "${crd_file}" "${workdir}/crd_applied" &&
    echo "ok: g the CRD file was applied" ||
    { echo "FAIL: g: no apply seen"; : $(( ++fail_count )); }

# h) existing established CRD: success without another apply (the
#    create-only rule of #85 must survive this fix).
printf 'yes' > "${workdir}/crd_exists"
rm -f "${workdir}/crd_applied"
run_case "h established CRD untouched -> 0, no apply" 0 "${workdir}/out" \
    __external_ensure_crd "${crd_file}" linearlvs.kubusan.io 3
[[ ! -e "${workdir}/crd_applied" ]] &&
    echo "ok: h no apply for an existing CRD" ||
    { echo "FAIL: h: existing CRD was applied"; : $(( ++fail_count )); }

# i) CRD stuck terminating: loud failure, no apply, no establishing wait.
echo '2026-12-14T00:00:00Z' > "${workdir}/crd_deletion"
run_case "i deletionTimestamp -> 1" 1 "${workdir}/out" \
    __external_ensure_crd "${crd_file}" linearlvs.kubusan.io 3
grep -qi 'stuck terminating' "${workdir}/out" &&
    echo "ok: i reports the stuck deletion" ||
    { echo "FAIL: i: no 'stuck terminating' line"; cat "${workdir}/out"; : $(( ++fail_count )); }
[[ ! -e "${workdir}/crd_applied" ]] &&
    echo "ok: i nothing applied over a terminating CRD" ||
    { echo "FAIL: i applied over a terminating CRD"; : $(( ++fail_count )); }

# j) CRD exists but never reports Established -> bounded timeout failure.
printf 'yes' > "${workdir}/crd_exists"
printf '' > "${workdir}/crd_deletion"
printf 'False' > "${workdir}/crd_established"
run_case "j never establishes -> 1 within the bound" 1 "${workdir}/out" \
    __external_ensure_crd "${crd_file}" linearlvs.kubusan.io 2
grep -q 'Established' "${workdir}/out" &&
    echo "ok: j reports the Established timeout" ||
    { echo "FAIL: j: no Established timeout line"; cat "${workdir}/out"; : $(( ++fail_count )); }

# --- StorageClass fixture matrix (issue #560) -----------------------------
# __external_storage_class_manifest resolves t-data through run.sh's
# script_dir; in this harness that is tests/ (not this file's directory).
script_dir="${tests_dir}"
# consumed by __external_storage_class_manifest / __external_ensure_fixture_class
# shellcheck disable=SC2034
external_vg=shared-vg

# Fresh cluster picture helpers for the fixture cases.
sc_seed() { # <name> <provisioner> <mode> <vg> [owner]
    printf 'provisioner=%s\nmode=%s\nvg=%s\nowner=%s\n' \
        "$2" "$3" "$4" "${5:-}" > "${workdir}/sc.$1"
}
sc_reset() {
    rm -f "${workdir}"/sc.* "${workdir}/apply_log" "${workdir}/delete_log" \
        "${workdir}/label_log" "${workdir}/sc_api_fail" "${workdir}/last_apply.yaml"
}
count_log() { # <file> -> number of recorded calls
    [[ -e "${workdir}/${1}" ]] && wc -l < "${workdir}/${1}" || echo 0
}

# o) matrix declaration: Linear runs need their own class PLUS the thin
#    cross-mode source; a Thin run is the thin class already.
got="$( mode=linear __external_fixture_classes | paste -sd' ' - )"
if [[ "${got}" == "kubusan-linear kubusan-thin" ]]; then
    echo "ok: o Linear matrix = kubusan-linear + kubusan-thin"
    : $(( ++pass_count ))
else
    echo "FAIL: o Linear matrix: got '${got}'"
    : $(( ++fail_count ))
fi
got="$( mode=thin __external_fixture_classes | paste -sd' ' - )"
if [[ "${got}" == "kubusan-thin" ]]; then
    echo "ok: o Thin matrix = kubusan-thin only (no duplicate)"
    : $(( ++pass_count ))
else
    echo "FAIL: o Thin matrix: got '${got}'"
    : $(( ++fail_count ))
fi

# p) render: the whole matrix with the external volume group
#    substituted, and single-class selection.
render="$( mode=linear __external_storage_class_manifest )"
docs="$( grep -c '^kind: StorageClass$' <<<"${render}" || true )"
if [[ "${docs}" == 2 ]] &&
        grep -q '^  name: kubusan-thin$' <<<"${render}" &&
        grep -q '^  name: kubusan-linear$' <<<"${render}" &&
        ! grep -q 'test-vg1' <<<"${render}" &&
        [[ "$( grep -c 'lvmVolumeGroup: shared-vg' <<<"${render}" )" == 2 ]]; then
    echo "ok: p Linear render carries both classes on shared-vg (no test-vg1 left)"
    : $(( ++pass_count ))
else
    echo "FAIL: p render: docs=${docs}"; cat <<<"${render}"
    : $(( ++fail_count ))
fi
render="$( mode=linear __external_storage_class_manifest kubusan-thin )"
if [[ "$( grep -c '^kind: StorageClass$' <<<"${render}" || true )" == 1 ]] &&
        grep -q '^  name: kubusan-thin$' <<<"${render}" &&
        ! grep -q 'kubusan-linear' <<<"${render}"; then
    echo "ok: p single-class render is exactly kubusan-thin"
    : $(( ++pass_count ))
else
    echo "FAIL: p single-class render"; cat <<<"${render}"
    : $(( ++fail_count ))
fi

# q) clean cluster: create with the manifest identity + ownership marker.
sc_reset
run_case "q clean cluster -> fixture created" 0 "${workdir}/out" \
    __external_ensure_fixture_class kubusan-thin
if [[ "$( count_log apply_log )" == 1 ]] && [[ "$( count_log label_log )" == 1 ]] &&
        [[ "$( count_log delete_log )" == 0 ]] &&
        grep -q '^mode=Thin$' "${workdir}/sc.kubusan-thin" &&
        grep -q '^vg=shared-vg$' "${workdir}/sc.kubusan-thin" &&
        grep -q '^owner=kubusan-test-harness$' "${workdir}/sc.kubusan-thin"; then
    echo "ok: q fixture created (mode=Thin, vg=shared-vg, ownership marker)"
    : $(( ++pass_count ))
else
    echo "FAIL: q create:"; cat "${workdir}/sc.kubusan-thin" 2>/dev/null
    : $(( ++fail_count ))
fi

# r) exact pre-existing run-owned fixture: reused, zero mutations.
sc_reset
sc_seed kubusan-thin kubusan.io Thin shared-vg kubusan-test-harness
run_case "r matching run-owned fixture reused" 0 "${workdir}/out" \
    __external_ensure_fixture_class kubusan-thin
if [[ "$( count_log apply_log )" == 0 ]] && [[ "$( count_log delete_log )" == 0 ]]; then
    echo "ok: r reuse does not apply or delete"
    : $(( ++pass_count ))
else
    echo "FAIL: r reuse mutated the class"; cat "${workdir}/out"
    : $(( ++fail_count ))
fi

# s) matching but unmarked: reused, but explicitly not run-owned.
sc_reset
sc_seed kubusan-thin kubusan.io Thin shared-vg
run_case "s matching unmarked fixture reused" 0 "${workdir}/out" \
    __external_ensure_fixture_class kubusan-thin
if [[ "$( count_log apply_log )" == 0 ]] && [[ "$( count_log delete_log )" == 0 ]] &&
        grep -qi 'not run-owned' "${workdir}/out"; then
    echo "ok: s unmarked match reused and reported as preserved on undeploy"
    : $(( ++pass_count ))
else
    echo "FAIL: s unmarked match:"; cat "${workdir}/out"
    : $(( ++fail_count ))
fi

# t) stale fixture (wrong volume group) and wrong mode: loud replace.
sc_reset
sc_seed kubusan-thin kubusan.io Thin stale-vg
run_case "t stale fixture (wrong vg) -> replaced" 0 "${workdir}/out" \
    __external_ensure_fixture_class kubusan-thin
if [[ "$( count_log delete_log )" == 1 ]] && [[ "$( count_log apply_log )" == 1 ]] &&
        grep -q '^vg=shared-vg$' "${workdir}/sc.kubusan-thin" &&
        grep -qi 'replacing' "${workdir}/out"; then
    echo "ok: t wrong-vg class deleted and recreated on the right vg"
    : $(( ++pass_count ))
else
    echo "FAIL: t wrong-vg:"; cat "${workdir}/out" "${workdir}/sc.kubusan-thin" 2>/dev/null
    : $(( ++fail_count ))
fi
sc_reset
sc_seed kubusan-thin kubusan.io Linear shared-vg
run_case "t2 wrong-mode fixture -> replaced" 0 "${workdir}/out" \
    __external_ensure_fixture_class kubusan-thin
if [[ "$( count_log delete_log )" == 1 ]] && [[ "$( count_log apply_log )" == 1 ]] &&
        grep -q '^mode=Thin$' "${workdir}/sc.kubusan-thin"; then
    echo "ok: t2 Linear-mode class replaced with mode Thin"
    : $(( ++pass_count ))
else
    echo "FAIL: t2 wrong-mode:"; cat "${workdir}/out" "${workdir}/sc.kubusan-thin" 2>/dev/null
    : $(( ++fail_count ))
fi

# u) foreign provisioner occupying the fixture name: refuse, and prove
#    the foreign class is neither deleted nor applied over.
sc_reset
sc_seed kubusan-thin ebs.csi.aws.com Thin shared-vg
run_case "u foreign class -> refused with 1" 1 "${workdir}/out" \
    __external_ensure_fixture_class kubusan-thin
if [[ "$( count_log delete_log )" == 0 ]] && [[ "$( count_log apply_log )" == 0 ]] &&
        grep -qi 'reserved' "${workdir}/out" &&
        [[ -e "${workdir}/sc.kubusan-thin" ]]; then
    echo "ok: u foreign class untouched, run refuses it"
    : $(( ++pass_count ))
else
    echo "FAIL: u foreign class:"; cat "${workdir}/out"
    : $(( ++fail_count ))
fi

# v) unreadable StorageClass: fail closed, no blind create.
sc_reset
: > "${workdir}/sc_api_fail"
run_case "v unreadable StorageClass -> 1" 1 "${workdir}/out" \
    __external_ensure_fixture_class kubusan-thin
if [[ "$( count_log apply_log )" == 0 ]]; then
    echo "ok: v nothing created against an unreadable API"
    : $(( ++pass_count ))
else
    echo "FAIL: v blind create on API error"
    : $(( ++fail_count ))
fi

# --- summary -------------------------------------------------------------
printf '\n%d passed, %d failed\n' "${pass_count}" "${fail_count}"
(( fail_count == 0 ))
