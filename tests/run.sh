#!/bin/bash
# SPDX-License-Identifier: Apache-2.0

export LC_ALL=C

set -o errexit -o pipefail -o nounset

if [[ -n "${kubusan_tests_run_sh_path:-}" ]]; then
    >&2 echo "You're already running $0"
    exit 1
fi

start_time="$( date +%s%N )" # Does not overflow 63 bits until 2262
script_dir="$( dirname "$(realpath -e "$0")")"
repo_root="$( realpath -e "${script_dir}/.." )"
initial_working_dir="${PWD}"

usage() {
    echo -n "\
Usage: $0 [<options...>] <tests...>
       $0 [<options...>] all
       $0 [<options...>] create-cache
       $0 [<options...>] delete-cache
       $0 [<options...>] deploy
       $0 [<options...>] sandbox
       $0 [<options...>] sandbox-no-install
       $0 [<options...>] suite [<tests...>]
       $0 [<options...>] undeploy

Run each given test against a temporary cluster.

If invoked with a single \`all\` argument, all .sh files under t/ are run as
tests.

If invoked with a single \`deploy\` or \`undeploy\` argument, the KubuSAN
driver (plus external-snapshotter and StorageClasses) is respectively only
installed or only removed on the existing cluster; no tests are run.
This requires --use external.

If invoked with a \`suite\` argument, the driver is installed once on the
existing cluster and all .sh files under t/ are run sequentially in one
unattended (non-interactive) run that continues after failures: each test's
declarative attributes (ksan-supported-modes, ksan-requires-*) decide
whether it runs or is skipped (with reason); KubeVirt VM tests
(tests/t/vm-*.sh) therefore skip cleanly on clusters without CNV.
A JUnit XML report, per-test logs and a diagnostics log archive are written
under the --artifacts directory, a PASS/FAIL/SKIP summary is printed, and
the release verdict (see the exit-code table below) is 0 only for a
completed, passing run -- an all-skipped or canceled selection is NOT a
pass. Storage objects the run created and left behind (Volume/PV, Snapshot,
ThinPoolLv, LinearLv, NbdExport; diffed against the post-deploy baseline)
are reported as a failing '<leak-check>' result (issue #565). Test files
may also be listed explicitly after \`suite\`. Requires --use external.

If invoked with a single \`sandbox\` argument, no tests are actually run but a
cluster is set up and an interactive shell is launched so you can play around
with it.

Options:
   --artifacts <dir>       Directory for suite reports and log archives (default: ./artifacts).
   --fail-fast             Cancel remaining tests after a test fails.
   --image <ref>           Image reference to deploy (default: ghcr.io/kubusan-csi/kubusan:latest) (only supported for external).
   --kubeconfig <path>     Kubeconfig of the existing cluster to use (required for external).
   --mode Thin             Select LVM LV type via StorageClass \"mode\" parameter (default: Thin; accepts Thin or Linear).
   --nodes <n>             Number of nodes in the cluster (default: 2).
   --repeat <n>            Run each test n times (default: 1).
   --pause-on-failure      Launch an interactive shell after a test fails.
   --pause-on-stage        Launch an interactive shell before each stage in a test.
   --registry <registry>   Registry to pull the kubusan image from, i.e. <registry>/kubusan/kubusan:latest (only supported for external; may also be set via the ksanregistry environment variable).
   --teardown              Suite only: uninstall KubuSAN again after the run (default: leave it deployed). A failed uninstall is a '<teardown>' JUnit failure and fails the release verdict (issue #565); the strict storage leak check runs even without this flag. Set KSAN_SUITE_FORCE_CLEANUP=1 to let the pre-test cleanup additionally force-delete stuck objects and strip their finalizers (destructive recovery, default off -- the normal pass never destroys leak evidence).
   --use <x>               Backend provider for k8s/openshift deployment (kcli|external|..., default: kcli).
   --use-cache             Use local cache when available (only supported for kcli).
   --refresh-cache         Refresh/create local cache when running tests directly (only supported for kcli).
   --vg <name>             Pre-created LVM volume group the StorageClasses use (required for external).
   --feature <name>        Declare a cluster capability so feature-gated tests run (repeatable; e.g. second-vg when a volume group literally named test-vg2 exists on all nodes; spare-block-device uses ${KSAN_SPARE_DEVICE:-/dev/vdc}).
   --test-image <ref>      Reference of the KubuSAN test image (tests/t-data/test-image) published to a registry the cluster can pull; enables the test-image-gated tests. Requires --use external.
   --vm-image <ref>        Containerdisk image the KubeVirt VM tests (tests/t/vm-*.sh) boot from (default: quay.io/kubevirt/cirros-container-disk-demo:latest; see tests/kubevirt/README.md).
   --external-registry     Use a dedicated registry to deploy kcli clusters (only supported for kcli).

Exit codes for multi-test runs (\`all\`, \`suite\`, or several tests; a
single classic run propagates its test's own code; issue #562):
     0   all executed tests passed and, in acceptance mode
         (KSAN_ACCEPT_MIN_COMPLETED=<n>), at least <n> completed
     1   at least one test failed, or the run leaked run-owned
         storage, or the uninstall failed (suite: '<leak-check>' and
         '<teardown>' results count as failures, issue #565)
     2   usage error
    77   a single test skipped itself (classic per-test invocation)
    78   release verdict error: every selected test was skipped, or
         fewer than the KSAN_ACCEPT_MIN_COMPLETED tests completed.
         KSAN_ALLOW_ALL_SKIPPED=1 accepts a deliberately all-skipped
         selection; it does not waive an acceptance minimum.
    80   infrastructure error: the deploy/readiness phase failed or the
         cluster API was unreadable (the crash guard reports the API
         case internally with its own code 3)
   130   the run was canceled (SIGINT/SIGTERM or ksan-cancel)

"
}

deploy_tool=kcli
external_kubeconfig=""
external_vg=""
external_features=""
external_test_image=""
image_override=""
vm_image=""
ksanregistry="${ksanregistry:-}"
extregistry=""
fail_fast=0
mode=Thin
num_nodes=2
repeat=1
pause_on_failure=0
pause_on_stage=0
use_cache=0
refresh_cache=0
suite=0
teardown=0
artifacts_dir=""
tests_arg=()

while (( $# > 0 )); do
    case "$1" in
        -h|--help)
            usage
            exit 0
            ;;
        --artifacts)
            shift
            artifacts_dir=$1
            ;;
        --fail-fast)
            fail_fast=1
            ;;
        --image)
            shift
            image_override=$1
            ;;
        --vm-image)
            shift
            vm_image=$1
            ;;
        --kubeconfig)
            shift
            external_kubeconfig=$1
            ;;
        --mode)
            shift
            mode=$1
            ;;
        --nodes)
            shift
            num_nodes=$1
            ;;
        --repeat)
            shift
            repeat=$1
            ;;
        --pause-on-failure)
            pause_on_failure=1
            ;;
        --pause-on-stage)
            # shellcheck disable=SC2034
            pause_on_stage=1
            ;;
        --registry)
            shift
            ksanregistry=$1
            ;;
        --use)
            shift
            deploy_tool=$1
            ;;
        --teardown)
            teardown=1
            ;;
        --use-cache)
            use_cache=1
            ;;
        --refresh-cache)
            refresh_cache=1
            use_cache=1
            ;;
        --vg)
            shift
            external_vg=$1
            ;;
        --feature)
            shift
            external_features+=" $1"
            ;;
        --test-image)
            shift
            external_test_image=$1
            ;;
        --external-registry)
            shift
            extregistry=$1
            ;;
        *)
            tests_arg+=( "$1" )
            ;;
    esac
    shift
done

case $mode in
    [tT]hin) export mode=thin ;;
    [lL]inear) export mode=linear ;;
    *) >&2 echo "Invalid mode \"$mode\", must be \"Thin\" or \"Linear\""
       exit 1;;
esac

# Containerdisk image the KubeVirt VM tests (tests/t/vm-*.sh) import via
# CDI; defaults live in tests/kubevirt/lib.sh (see --vm-image and
# tests/kubevirt/README.md, in particular why cirros and not a fedora
# containerdisk fits the small test DataVolumes).
export VM_CONTAINERDISK="${vm_image:-quay.io/kubevirt/cirros-container-disk-demo:latest}"

if [[ -f "${script_dir}/deployers/${deploy_tool}_iface.sh" ]]; then
    source "${script_dir}/deployers/${deploy_tool}_iface.sh"
    if (( requires_external_tool )); then
        # quick sanity check
        ( ${deploy_tool} --help ) >/dev/null 2>&1 ||
            { echo "skipping: ${deploy_tool} not installed" >&2; exit 77; }
    fi
else
    echo "Unknown deployment tool / method"
    exit 1
fi

if (( "${#tests_arg[@]}" == 0 )); then
    usage >&2
    exit 2
fi

create_cache=0
delete_cache=0
sandbox=0
deploy_only=0
undeploy_only=0
install_kubusan=0
uninstall_kubusan=0

if (( "${#tests_arg[@]}" == 1 )) && [[ "${tests_arg[0]}" = create-cache ]]; then
    use_cache=1
    create_cache=1
elif (( "${#tests_arg[@]}" == 1 )) && [[ "${tests_arg[0]}" = delete-cache ]]; then
    use_cache=1
    delete_cache=1
elif (( "${#tests_arg[@]}" == 1 )) && [[ "${tests_arg[0]}" = deploy ]]; then
    deploy_only=1
    install_kubusan=1
elif (( "${#tests_arg[@]}" == 1 )) && [[ "${tests_arg[0]}" = undeploy ]]; then
    undeploy_only=1
elif (( "${#tests_arg[@]}" == 1 )) && [[ "${tests_arg[0]}" = sandbox ]]; then
    sandbox=1
    install_kubusan=1
elif (( "${#tests_arg[@]}" == 1 )) && [[ "${tests_arg[0]}" = sandbox-no-install ]]; then
    sandbox=1
elif (( "${#tests_arg[@]}" >= 1 )) && [[ "${tests_arg[0]}" = suite ]]; then
    suite=1
    install_kubusan=1
    uninstall_kubusan="${teardown}"
    tests_arg=( "${tests_arg[@]:1}" )
    if (( "${#tests_arg[@]}" == 0 )); then
        tests_arg=()
        for f in "${script_dir}"/t/*.sh; do
            tests_arg+=( "$f" )
        done
    fi

    for test in "${tests_arg[@]}"; do
        if [[ ! -e "${test}" ]]; then
            >&2 echo "Test file does not exist: ${test}"
            exit 1
        fi
    done
else
    install_kubusan=1
    uninstall_kubusan=1

    if (( "${#tests_arg[@]}" == 1 )) && [[ "${tests_arg[0]}" = all ]]; then
        tests_arg=()
        for f in "${script_dir}"/t/*.sh; do
            tests_arg+=( "$f" )
        done
    fi

    for test in "${tests_arg[@]}"; do
        if [[ ! -e "${test}" ]]; then
            >&2 echo "Test file does not exist: ${test}"
            exit 1
        fi
    done
fi

# sandbox support might not be available for all providers
if (( sandbox )) && ! (( support_sandbox )); then
    >&2 echo "${deploy_tool} does not support sandbox mode!"
    exit 1
fi

# cache support might not be available for all providers
if (( use_cache )) && ! (( requires_local_deploy && support_snapshots )); then
    >&2 echo "${deploy_tool} does not support cache mode!"
    exit 1
fi

# deploy/undeploy only make sense against a pre-existing cluster
if (( deploy_only || undeploy_only )) && (( requires_local_deploy )); then
    >&2 echo "'deploy'/'undeploy' require --use external (an existing cluster)!"
    exit 1
fi

# 'suite' keeps one cluster up for the whole run; deployers that create
# and delete a cluster per test (kcli) should keep using 'all'.
if (( suite )) && (( requires_local_deploy )); then
    >&2 echo "'suite' requires --use external (an existing cluster)!"
    exit 1
fi

if (( suite )); then
    artifacts_dir="$( realpath -m "${artifacts_dir:-${initial_working_dir}/artifacts}" )"
fi

tests=()
for test in "${tests_arg[@]}"; do
    for (( i = 0; i < repeat; ++i )); do
        tests+=( "$test" )
    done
done

# definitions shared with test scripts
export repo_root
export current_cluster
export deploy_tool

# source all helpers
for f in ${script_dir}/lib/*.sh; do
    # shellcheck disable=SC1090
    source "$f"
done

# shared KubeVirt VM test helpers (tests/t/vm-*.sh); functions and
# defaults only, so sourcing is harmless without KubeVirt -- the VM tests
# skip themselves via ksan-requires-kubevirt. Sourced here (and not only
# by the VM tests) because the suite eligibility check evaluates the
# ksan-requires-* attribute lines before the test file is sourced.
if [[ -f "${script_dir}/kubevirt/lib.sh" ]]; then
    # shellcheck disable=SC1090,SC1091
    source "${script_dir}/kubevirt/lib.sh"
fi

# deployer-specific validation of command line options
if declare -F "__check_options_${deploy_tool}" >/dev/null; then
    __check_options_"${deploy_tool}"
fi

# 'undeploy': remove the driver from the existing cluster and exit
if (( undeploy_only )); then
    __get_${deploy_tool}_current_cluster
    __get_${deploy_tool}_kubeconf "${current_cluster}"
    if declare -F "__${deploy_tool}_uninstall" >/dev/null; then
        __${deploy_tool}_uninstall
    else
        __log_cyan "Uninstalling KubuSAN..."
        kubectl delete --ignore-not-found --timeout=180s \
            -k "${repo_root}/deploy/kubernetes"
    fi
    exit 0
fi

# this is only really required by CI to separate
# creation time vs testing time. does not support
# multiple clusters yet and pretty much works only
# with kcli

if (( use_cache )); then
    if (( create_cache )) || (( delete_cache )) || (( refresh_cache )); then
        __log_cyan "Deleting ${deploy_tool} cluster '%s'..." "${cluster_base_name}"
        __delete_${deploy_tool}_cluster "${cluster_base_name}"
        if (( delete_cache )); then
            exit 0
        fi
        __get_a_current_cluster
        __snapshot_${deploy_tool}_cluster "${cluster_base_name}"
        if ! (( refresh_cache )); then
            exit 0
        fi
    fi
fi

if (( ${skip_local_build:-0} )); then
    __log_cyan "Skipping local image build (deployer expects images to be available in a registry)..."
else
    __build_images
fi

# create temporary directory

temp_dir="$( mktemp -d )"
export temp_dir
trap 'rm -fr "${temp_dir}"' EXIT

# run tests

num_succeeded=0
num_failed=0
num_skipped=0

canceled=0
trap 'canceled=1' SIGINT SIGTERM

__run() {

    if [[ -e "${temp_dir}/retry" ]]; then
        rm -f "${temp_dir}/retry"
        if ! (( ${skip_local_build:-0} )); then
            __build_images
        fi
    fi

    # for external clusters, this function needs to be
    # ${deploy_tool} specific, and needs to set
    # current_cluster env var.
    #
    # for locally supported deployments, __get_a_current_cluster
    # will take care of wrapping call to deploy_tool to create
    # manage etc the cluster.
    #
    # from now on, each call to __<something> should understand
    # <current_cluster> to determine the target of operations.
    if (( requires_local_deploy )); then
        __get_a_current_cluster
    else
        __get_${deploy_tool}_current_cluster
    fi

    export NODES=()
    export KUBECONFIG=""

    # set KUBECONFIG=...
    __get_${deploy_tool}_kubeconf "${current_cluster}"
    # set NODES=()
    # tests/lib/cluster-helpers.sh's __ksan-get-node-name resolves node
    # indices against this array, and replicates this rule (worker label
    # first, all nodes otherwise) for standalone use -- keep both in sync.
    export NODES=()
    for node in $(kubectl get node -l node-role.kubernetes.io/worker --output=name); do
        NODES+=( "${node#node/}" )
    done
    if (( ${#NODES[@]} == 0 )); then
        # Clusters without the legacy "worker" role label (k3s, kubeadm,
        # OpenShift, ...): all nodes are expected to run workloads.
        for node in $(kubectl get node --output=name); do
            NODES+=( "${node#node/}" )
        done
    fi
    export NODE_INDICES=( "${!NODES[@]}" )

    # set current_cluster registry required to install kubusan and test image
    __get_${deploy_tool}_registry "${current_cluster}"

    if [[ -n "${external_test_image}" ]]; then
        # An explicit --test-image wins (registries whose image naming
        # cannot express <registry>/kubusan/test:test, e.g. OpenShift
        # image streams, can point at any suitable test image).  The
        # deployer declares the 'test-image' feature for it.
        export TEST_IMAGE=${external_test_image}
    elif [[ -n "${ksanregistry}" ]]; then
        export TEST_IMAGE=${ksanregistry}/kubusan/test:test
    elif declare -F "__${deploy_tool}_image" > /dev/null; then
        # Deployers without a registry can still name the image they
        # deploy (external with --image); use it as the test image.
        # Tests that need the dedicated test image declare it via
        # 'ksan-requires-feature test-image' and are skipped.
        TEST_IMAGE="$( "__${deploy_tool}_image" )"
        export TEST_IMAGE
    else
        export TEST_IMAGE=${ksanregistry}/kubusan/test:test
    fi

    # deployers that skip the local build have no locally built image to
    # upload either (they pull from a registry reachable by the cluster).
    if ! (( ${skip_local_build:-0} )); then
        __log_cyan "Importing KubuSAN images into ${deploy_tool} cluster '%s'..." "${current_cluster}"
        for image in kubusan test; do
            # copy locally built image to remote registry
            __${deploy_tool}_image_upload "${current_cluster}" "${image}"
        done
    fi

    set +o errexit
    (
        set -o errexit -o pipefail -o nounset +o xtrace

        if (( install_kubusan )); then
            if declare -F "__${deploy_tool}_install" >/dev/null; then
                __${deploy_tool}_install
            else
                __log_cyan "Installing KubuSAN..."
                cat >${temp_dir}/kustomization.yaml <<EOF
resources:
  - $(realpath --relative-to=${temp_dir} ${repo_root})/deploy/kubernetes
images:
  - name: ghcr.io/kubusan-csi/kubusan
    newName: ${ksanregistry}/kubusan/kubusan
    newTag: test
patches:
  # Slow down liveness probe to once a minute, instead of every 2 seconds
  - target:
      kind: Deployment
      name: csi-controller-plugin
    patch: |-
      - op: replace
        path: /spec/template/spec/containers/0/livenessProbe/periodSeconds
        value: 60
  - target:
      kind: DaemonSet
      name: csi-node-plugin
    patch: |-
      - op: replace
        path: /spec/template/spec/containers/0/livenessProbe/periodSeconds
        value: 60
EOF
                if (( requires_image_pull_policy_always )); then
                    cat >>${temp_dir}/kustomization.yaml <<EOF
  - target:
      kind: Deployment
    patch: |-
      - op: add
        path: /spec/template/spec/containers/0/imagePullPolicy
        value: Always
  - target:
      kind: DaemonSet
    patch: |-
      - op: add
        path: /spec/template/spec/containers/0/imagePullPolicy
        value: Always
EOF
                fi
                kubectl apply -k ${temp_dir}
                kubectl apply -f "${script_dir}/t-data/storage-class.yaml"
            fi
        fi

        # If pods aren't healthy quickly, dump some logs before failing to
        # aid in debugging CI
        __log_cyan "Waiting for KubuSAN pods to be created..."
        if ksan-poll 1 240 '[[ -n "$(kubectl get --namespace kubusan-system pod --no-headers --ignore-not-found)" ]]'; then
            :
        else
            __log_red "KubuSAN pods not created!"
            if (( ! sandbox )); then
                exit 1
            fi
        fi

        __log_cyan "Waiting for KubuSAN pods to be healthy..."
        # Single identity-checked readiness predicate (issue #562): the
        # old predicate was `kubectl get pod --field-selector
        # status.phase!=Running` wrapped in [[ -z ... ]], so a FAILED
        # kubectl call returned empty and read as "ready".
        # ksan_kubusan_ready performs checked reads of the expected
        # operand identities (existence, observedGeneration, actual
        # Ready vs desired, kubusan.io CSI registration on the known
        # nodes) and stays crash-loop aware via the guard
        # ksan-poll-manager-stable (issue #397), which now exits 3 for
        # an unreadable API instead of disabling itself.
        gate_rc=0
        ksan-poll-manager-stable 1 240 'ksan_kubusan_ready >/dev/null 2>&1' || gate_rc="$?"
        if (( gate_rc != 0 )); then
            case "${gate_rc}" in
            1) __log_red "KubuSAN manager containers crash-looped while waiting!" ;;
            3) __log_red "KubuSAN readiness cannot be verified: the cluster API did not answer the checked reads!" ;;
            *) __log_red "KubuSAN pods not healthy within the deadline!" ;;
            esac
            ksan_kubusan_ready || true
            if (( ! sandbox )); then
                kubectl describe --namespace kubusan-system pod
                exit 1
            fi
        fi

        if (( deploy_only )); then
            __log_cyan "KubuSAN is deployed and ready on the external cluster."
        elif (( sandbox )); then
            __log_cyan "Entering sandbox..."
            __shell 32 true
        else
            __log_cyan "Starting test $( basename "${test_resolved}" )..."
            set -o xtrace
            cd "$( dirname "${test_resolved}" )"
            # shellcheck disable=SC1090
            source "${test_resolved}"
            ksan-stage 'Finishing test...'
        fi
    )
    exit_code="$?"
    set -o errexit

    if [[ -e "${temp_dir}/retry" || -e "${temp_dir}/cancel" ]]; then

        # ksan-retry/ksan-cancel was run from a --pause-on-stage debug shell
        true

    elif (( exit_code == 0 )); then

        if (( uninstall_kubusan )); then
            # One shared storage inventory for both runners (issue
            # #565): the same kind list as the suite check -- incl.
            # LinearLv and the kubusan PVs, which this per-kind copy
            # omitted -- and checked reads: the old `[[ -n "$(kubectl
            # get ...)" ]]` copies read an API error as "no leaks".
            # Exit codes decide: leaks found vs. unverifiable, both
            # fail; only a clean inventory passes.
            __log_cyan "Waiting for KubuSAN storage to quiesce..."
            local __leak_rc=0 __leaks=''
            ksan-poll 1 30 'ksan_leaks > "${temp_dir}/leaks.txt" 2> "${temp_dir}/leaks.err"' ||
                __leak_rc="$?"
            if (( __leak_rc != 0 )); then
                __leaks="$( cat "${temp_dir}/leaks.txt" 2> /dev/null || true )"
                if [[ -n "${__leaks}" ]]; then
                    __log_red 'Storage leaked after test (objects from this run are still present):'
                else
                    __log_red 'Storage leak check failed: the cluster API did not answer the inventory reads.'
                    cat "${temp_dir}/leaks.err" 2> /dev/null || true
                fi
                ksan_describe_leaks <<< "${__leaks}"
                exit 1
            fi

            # __clean_cluster after test TBD for all deployers
            __log_cyan "Uninstalling KubuSAN..."
            if declare -F "__${deploy_tool}_uninstall" >/dev/null; then
                __${deploy_tool}_uninstall || exit_code="$?"
            else
                kubectl delete --ignore-not-found --timeout=120s \
                    -k "${repo_root}/deploy/kubernetes" \
                    || exit_code="$?"
            fi

            if (( exit_code != 0 )); then
                __failure 'Failed to uninstall KubuSAN.'
            fi
        fi

    else

        if (( canceled )); then
            echo
            __canceled 'Test %s was canceled.' "${test_name}"
        else
            __failure 'Test %s failed.' "${test_name}"
        fi

    fi

    if (( requires_local_deploy )); then
        if (( use_cache )); then
            __log_cyan "Stopping ${deploy_tool} cluster '%s'..." "${current_cluster}"
            __stop_${deploy_tool}_cluster "${current_cluster}"
        else
            __log_cyan "Deleting ${deploy_tool} cluster '%s'..." "${current_cluster}"
            __delete_${deploy_tool}_cluster "${current_cluster}"
        fi
    fi
}

if (( sandbox )); then
    __big_log 33 'Starting sandbox cluster...'
    __run
    while [[ -e "${temp_dir}/retry" ]]; do
        __run
    done
    exit "${KSAN_VERDICT_OK}"
elif (( deploy_only )); then
    test_name='<deploy>'
    __big_log 33 'Deploying KubuSAN on external cluster...'
    __run
    # A failed readiness gate must fail 'deploy' too (issue #562): the
    # old tail of this script exited 0 whenever deploy_only was set,
    # no matter what __run reported.
    if (( "${exit_code:-1}" != 0 )); then
        __log_red 'Deployment readiness failed (exit code %s).' "${exit_code:-1}"
        exit "${KSAN_VERDICT_INFRA_ERROR}"
    fi
    exit "${KSAN_VERDICT_OK}"
elif (( suite )); then
    __suite_run
else
    for (( test_i = 0; test_i < ${#tests[@]}; ++test_i )); do

        test="${tests[test_i]}"
        test_name="$( realpath --relative-to=. "${test}" )"
        test_resolved="$( realpath -e "${test}" )"

        __big_log 33 'Running test %s (%d of %d)...' \
            "${test_name}" "$(( test_i+1 ))" "${#tests[@]}"

        # Eligibility engine (tests/lib/eligibility.sh, issue #562) --
        # the same declarative ksan-supported-modes / ksan-requires-*
        # check the suite runner performs, so ONE engine decides for
        # both. The skip signal is the RETURN code 77: the old hack
        # grep'd the modes line and evaluated it here, where the bare
        # `exit 77` inside ksan-supported-modes killed run.sh itself
        # before the skip accounting below could record anything.
        # Attributes whose cluster state a classic pre-check cannot
        # know yet (node inventory, KubeVirt CRDs -- the temporary
        # cluster only exists inside __run) defer inside their functions
        # to the authoritative re-evaluation when __run sources the test.
        set +o errexit
        skip_reason="$( ksan_test_eligible "${test_resolved}" 2>&1 )"
        exit_code="$?"
        set -o errexit
        if (( exit_code == 77 )); then
            printf '%s\n' "${skip_reason:-skipped by test attribute}"
        elif (( exit_code != 0 )); then
            __log_red 'Eligibility check of %s failed (exit code %d): %s' \
                "${test_name}" "${exit_code}" "${skip_reason}"
        else
            __run
        fi

        if [[ -e "${temp_dir}/retry" ]]; then
            canceled=0
            : $(( --test_i ))
        elif (( canceled )) || [[ -e "${temp_dir}/cancel" ]]; then
            break
        elif (( exit_code == 0 )); then
            : $(( num_succeeded++ ))
        elif (( exit_code == 77 )); then
            : $(( num_skipped++ ))
        else
            : $(( num_failed++ ))
            if (( fail_fast )); then
                break
            fi
        fi

    done

    # print summary

    num_canceled="$(( ${#tests[@]} - num_succeeded - num_failed - num_skipped ))"
    # A trapped INT/TERM arriving after the last test, or a ksan-cancel
    # from a debug shell, still makes this a canceled run (issue #562).
    if (( canceled )) || [[ -e "${temp_dir}/cancel" ]]; then
        (( num_canceled > 0 )) || num_canceled=1
    fi

    if (( num_failed > 0 )); then
        color=31 # red
    elif (( num_canceled > 0 )); then
        color=33 # yellow
    elif (( num_skipped > 0 )); then
        color=34 # blue
    else
        color=32 # green
    fi

    __big_log "${color}" '%d succeeded, %d failed, %d skipped, %d canceled' \
        "${num_succeeded}" "${num_failed}" "${num_skipped}" "${num_canceled}"

    # Release verdict (issue #562; table in --help and tests/README.md):
    # a canceled run and an all-skipped selection no longer exit 0.
    verdict="$( ksan_release_verdict "${num_succeeded}" "${num_failed}" \
        "${num_skipped}" "${num_canceled}" )"
    case "${verdict}" in
    "${KSAN_VERDICT_NOTHING_COMPLETED}")
        if (( num_succeeded == 0 )); then
            __log_red 'Release verdict: every selected test was skipped (nothing completed). This is not a pass; set KSAN_ALLOW_ALL_SKIPPED=1 for deliberately empty selections.'
        else
            __log_red 'Release verdict: only %d tests completed, below the KSAN_ACCEPT_MIN_COMPLETED=%s acceptance minimum.' \
                "${num_succeeded}" "${KSAN_ACCEPT_MIN_COMPLETED}"
        fi
        ;;
    "${KSAN_VERDICT_CANCELED}")
        __log_yellow 'Release verdict: the run was canceled (%d test(s) did not reach a verdict).' "${num_canceled}"
        ;;
    esac
    exit "${verdict}"
fi
