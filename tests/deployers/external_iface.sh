#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# Attributes and variables below are consumed by (or provided to) run.sh,
# which sources this file; ksan-poll commands are intentionally quoted.
# shellcheck disable=SC2034,SC2154,SC2016

# 'external' deployment method: run the test harness against an existing,
# already-prepared cluster reached through a kubeconfig given on the command
# line (--kubeconfig). The cluster itself (nodes, shared LVM volume group,
# etc.) is the user's responsibility; this deployer only installs the
# KubuSAN driver, the external-snapshotter and the StorageClasses, waits
# for the driver pods to become ready, and can tear that down again.
#
# There is no node/SSH access in this mode, so image builds/uploads and
# node-level preparation (volume groups, ...) do not happen here.

# external attributes
requires_local_deploy=0
requires_external_tool=0
requires_image_pull_policy_always=0
support_sandbox=0
support_snapshots=0
# The image is expected to be available in a registry reachable by the
# cluster (--image or --registry); do not build it locally.
skip_local_build=1
# There is no node SSH access in this mode.
support_node_access=0
# Nothing beyond a plain CSI cluster is advertised; in particular the
# dedicated test image only when --registry is given (see
# __check_options_external). Real clusters that provide more can extend
# this list in the future.
ksan_features=""

# external-snapshotter version (CRDs + snapshot-controller) installed by
# __external_install; keep in sync with kcli-post-ctl0.sh.
external_snapshotter_version=v8.2.0

# Ownership marker for every cluster object this harness creates itself
# (issue #564): teardown releases run-owned resources by this label
# instead of assuming everything matching a name belongs to the run --
# pre-existing (admin- or operator-owned) objects with the same names
# are preserved.
external_ownership_key="app.kubernetes.io/managed-by"
external_ownership_value="kubusan-test-harness"

# Usage: __external_fixture_classes
# Echo the StorageClass fixture matrix: every class a suite run
# provisions against, one per line (issue #560). This is the ONE
# declaration __external_install renders from -- previously it emitted
# only kubusan-${mode}, while several Linear-declared cases create
# their snapshot/clone/restore SOURCE on kubusan-thin imperatively
# (`mode=thin`, docs/12: Linear answers CreateSnapshot with
# Unimplemented; see the 'Reading the catalog' note in
# tests/README.md) -- on a clean cluster those tests then depended on a
# class the runner had never installed. Extend this function (and the
# offline cases in tests/deployers/readiness_test.sh) whenever a test
# adds a fixture class.
__external_fixture_classes() {
    # shellcheck disable=SC2154  # mode is exported by run.sh
    echo "kubusan-${mode}"
    # Cross-mode source fixture: a Linear run needs the Thin class for
    # the thin sources; a Thin run already IS that class (no duplicate).
    if [[ "${mode}" != thin ]]; then
        echo "kubusan-thin"
    fi
}
export -f __external_fixture_classes

# Usage: __check_options_external
# Validate external-mode specific command line options. Called by run.sh
# right after the helper libraries have been sourced.
__check_options_external() {
    # Variables set by run.sh from the command line.
    # shellcheck disable=SC2154
    if [[ -z "${external_kubeconfig}" ]]; then
        >&2 echo "--use external requires --kubeconfig <path>."
        exit 1
    fi
    if [[ ! -f "${external_kubeconfig}" ]]; then
        >&2 echo "Kubeconfig file does not exist: ${external_kubeconfig}"
        exit 1
    fi
    if [[ -z "${external_vg}" ]]; then
        >&2 echo "--use external requires --vg <volume-group-name>: the" \
            "pre-created LVM volume group the StorageClasses should use." \
            "It must exist (and be shared/activated) on all cluster nodes."
        exit 1
    fi
    external_kubeconfig="$( realpath -e "${external_kubeconfig}" )"

    # Export KUBECONFIG so every kubectl call in the harness targets the
    # external cluster.
    export KUBECONFIG="${external_kubeconfig}"

    if ! command -v kubectl >/dev/null; then
        >&2 echo "kubectl not found in PATH (required for --use external)."
        exit 1
    fi
    if ! kubectl get nodes >/dev/null; then
        >&2 echo "Cannot reach the cluster through '${external_kubeconfig}'."
        exit 1
    fi

    # No node access in external mode, so the volume group cannot be
    # verified directly here. It is checked implicitly as soon as the
    # first volume is provisioned; a wrong VG then shows up as a
    # provisioning failure with the driver's message.
    if [[ -n "${external_test_image}" ]]; then
        # An explicit --test-image reference publishes the KubuSAN test
        # image at a cluster-reachable path of our choosing (e.g. an
        # OpenShift image stream tag, which cannot spell the
        # <registry>/kubusan/test:test path).
        ksan_features+="test-image "
    elif [[ -n "${ksanregistry}" ]]; then
        # With --registry, the test image built alongside the driver
        # image is assumed to be published there too (as
        # <registry>/kubusan/test:test), like on kcli clusters.
        ksan_features+="test-image "
    fi
    # The driver addresses the volume group through an LVM devices file
    # named after it (/etc/lvm/devices/<vg> on every node, holding the
    # group's PVs); provisioning fails with "Devices file not found"
    # otherwise. Say so in the assumptions line.
    if [[ "${external_vg}" = test-vg1 ]]; then
        # Tests that create resources directly in volume group test-vg1
        # (thinpoollv) can run against the configured group itself.
        ksan_features+="test-vg1 "
    fi
    # Declarative capability flags (e.g. second-vg when a volume group
    # literally named test-vg2 exists on all nodes).
    if [[ -n "${external_features}" ]]; then
        # shellcheck disable=SC2206
        local f
        for f in ${external_features}; do
            ksan_features+="${f} "
        done
    fi
    __log_cyan "Using external cluster via '%s' (VG '%s' is assumed to exist on all nodes together with LVM devices file /etc/lvm/devices/%s; a wrong VG will show up as provisioning failure). Features:%s" \
        "${external_kubeconfig}" "${external_vg}" "${external_vg}" "${ksan_features:+ ${ksan_features}}"
}
export -f __check_options_external

# Usage: __get_external_current_cluster
__get_external_current_cluster() {
    current_cluster=external
    export current_cluster
}
export -f __get_external_current_cluster

# Usage: __get_external_kubeconf <cluster>
__get_external_kubeconf() {
    export KUBECONFIG="${external_kubeconfig}"
}
export -f __get_external_kubeconf

# Usage: __get_external_registry <cluster>
# The registry is whatever was passed via --registry / the ksanregistry
# environment variable; there is nothing to discover.
__get_external_registry() {
    :
}
export -f __get_external_registry

# Usage: __external_image_upload <cluster> <image>
# External clusters pull images from a registry reachable by the cluster
# itself; there is nothing to upload.
__external_image_upload() {
    :
}
export -f __external_image_upload

# Usage: __external_image
# Echo the image reference to deploy: --image wins, then --registry
# (${ksanregistry}), then the upstream default.
__external_image() {
    if [[ -n "${image_override}" ]]; then
        echo "${image_override}"
    elif [[ -n "${ksanregistry}" ]]; then
        echo "${ksanregistry}/kubusan/kubusan:latest"
    else
        echo "ghcr.io/kubusan-csi/kubusan:latest"
    fi
}
export -f __external_image

# Usage: __external_storage_class_manifest [<class>]
# Echo the StorageClass manifest(s) from tests/t-data/storage-class.yaml
# matching the fixture matrix (see __external_fixture_classes), or just
# <class> when given, with the kcli test volume group replaced by
# ${external_vg}.
__external_storage_class_manifest() {
    # shellcheck disable=SC2154
    local wanted_csv
    if [[ $# == 1 ]]; then
        wanted_csv="$1"
    else
        wanted_csv="$( __external_fixture_classes | paste -sd, - )"
    fi
    sed "s/test-vg1/${external_vg}/g" "${script_dir}/t-data/storage-class.yaml" |
        awk -v wanted="${wanted_csv}" '
            BEGIN {
                nw = split(wanted, w, ",")
                for (i = 1; i <= nw; i++) want[w[i]] = 1
            }
            function flush_doc() {
                if (keep) docs[++nd] = buf
                keep = 0
                buf = ""
            }
            /^---$/ { flush_doc(); next }
            {
                buf = buf $0 "\n"
                # metadata.name sits at two-space indent in this file;
                # the StorageClass documents carry no other two-space
                # "name:" key.
                if ($1 == "name:" && $2 in want) keep = 1
            }
            END {
                flush_doc()
                for (i = 1; i <= nd; i++) {
                    if (i > 1) print "---"
                    printf "%s", docs[i]
                }
            }
        '
}
export -f __external_storage_class_manifest

# Usage: __external_ensure_fixture_class <class>
# Ensure one fixture class of the matrix exists with the EXACT identity
# of its rendered manifest (issue #560). An existing class is reused
# only after a checked read of provisioner, volume group, mode and
# ownership proves it:
#   * foreign provisioner          -> refuse (a KubuSAN fixture name is
#     reserved for the driver; silently exercising -- or deleting --
#     another driver's class is never right);
#   * matching provisioner but a mismatched VG or mode (the stale class
#     of an earlier run against another --vg, or a hand-made class) ->
#     loud replace; deleting a StorageClass does not touch existing
#     volumes, and the run cannot proceed on the wrong VG;
#   * exact match                  -> reuse; ownership label decides
#     whether __external_uninstall releases it again.
# Returns non-zero when the class cannot be read or a foreign class
# occupies the name.
__external_ensure_fixture_class() {
    local class="$1"
    local doc want_prov want_vg want_mode
    doc="$( __external_storage_class_manifest "${class}" )"
    if [[ -z "${doc}" ]]; then
        __log_red "No StorageClass document for fixture '%s' in t-data/storage-class.yaml." "${class}"
        return 1
    fi
    want_prov="$( sed -n 's/^provisioner: //p' <<<"${doc}" )"
    want_vg="$( sed -n 's/^  lvmVolumeGroup: //p' <<<"${doc}" )"
    want_mode="$( sed -n 's/^  mode: //p' <<<"${doc}" )"

    # One checked read answers existence and identity:
    # "<provisioner> <vg> <mode> <managed-by>".
    local state have_prov have_vg have_mode have_owner
    if ! state="$( kubectl get storageclass "${class}" --ignore-not-found \
            --output 'jsonpath={.provisioner}{" "}{.parameters.lvmVolumeGroup}{" "}{.parameters.mode}{" "}{.metadata.labels.app\.kubernetes\.io/managed-by}' 2>/dev/null )"; then
        __log_red "Cannot read StorageClass '%s' from the cluster." "${class}"
        return 1
    fi
    read -r have_prov have_vg have_mode have_owner <<<"${state}"

    if [[ -n "${have_prov}" ]]; then
        if [[ "${have_prov}" != "${want_prov}" ]]; then
            __log_red "StorageClass '%s' belongs to another driver (provisioner '%s', want '%s'). The name is reserved for the KubuSAN fixture matrix -- remove the foreign class or use a cluster that leaves it free; the suite must neither exercise nor delete it." \
                "${class}" "${have_prov}" "${want_prov}"
            return 1
        fi
        if [[ "${have_vg}" != "${want_vg}" || "${have_mode}" != "${want_mode}" ]]; then
            __log_yellow "Replacing pre-existing StorageClass '%s' (mode '%s', volume group '%s') -- does not match the fixture (mode '%s', volume group '%s'). Existing volumes keep their bound PersistentVolumes; only the class is re-created." \
                "${class}" "${have_mode}" "${have_vg}" "${want_mode}" "${want_vg}"
            kubectl delete --ignore-not-found --timeout=60s storageclass "${class}"
        elif [[ "${have_owner}" != "${external_ownership_value}" ]]; then
            __log_yellow "StorageClass '%s' pre-exists, matches the fixture and is REUSED; it carries no '%s' marker, so it is not run-owned and undeploy will leave it in place." \
                "${class}" "${external_ownership_value}"
            return 0
        else
            __log_cyan "StorageClass '%s' already run-owned and matching, reusing it." "${class}"
            return 0
        fi
    else
        __log_cyan "Creating StorageClass '%s' (mode '%s', volume group '%s')..." \
            "${class}" "${want_mode}" "${want_vg}"
    fi

    kubectl apply -f - <<<"${doc}"
    # Belt and braces: the ownership marker rides the t-data manifest,
    # but label explicitly so teardown release never depends on the
    # YAML having stayed in sync (issue #564).
    kubectl label storageclass "${class}" \
        "${external_ownership_key}=${external_ownership_value}" --overwrite >/dev/null
}
export -f __external_ensure_fixture_class

# Usage: __external_crd_schema_fingerprint
# stdin: a KubuSAN CRD as JSON.  Echoes the sha256 over the normalised
# served-version schemas (name + structural schema per version) so the
# candidate and the live representation of the SAME schema hash equally
# regardless of key order or surrounding metadata.
__external_crd_schema_fingerprint() {
    python3 -c '
import hashlib
import json
import sys

doc = json.load(sys.stdin)
versions = [
    {"name": v.get("name"), "schema": v.get("schema")}
    for v in doc.get("spec", {}).get("versions", [])
]
print(hashlib.sha256(json.dumps(versions, sort_keys=True).encode()).hexdigest())
'
}
export -f __external_crd_schema_fingerprint

# Usage: __external_crd_schema_pretty
# Same stdin contract as __external_crd_schema_fingerprint, but the
# normalised schema JSON pretty-printed -- the input/output evidence of
# a declared upgrade test (issue #564).
__external_crd_schema_pretty() {
    python3 -c '
import json
import sys

doc = json.load(sys.stdin)
versions = [
    {"name": v.get("name"), "schema": v.get("schema")}
    for v in doc.get("spec", {}).get("versions", [])
]
print(json.dumps(versions, sort_keys=True, indent=2))
'
}
export -f __external_crd_schema_pretty

# Usage: __external_verify_crd_schema <crd_file> <crd_name>
# An EXISTING CRD must serve the candidate's schema before the operand
# overlay is certified against it (issue #564).  The create-only rule
# (#85) must not mean "any served schema passes": re-testing against a
# diverging schema proves nothing about the candidate.  A mismatch fails the
# run with both fingerprints and the normalised schema diff as
# evidence; an upgrade test may be declared explicitly with
# KSAN_EXTERNAL_CRD_UPGRADE=1, which keeps the same evidence in the
# log and proceeds (input schema = live, output schema = candidate).
__external_verify_crd_schema() {
    local crd_file="$1" crd_name="$2"
    local candidate live fp_candidate fp_live
    if ! candidate="$( kubectl create --dry-run=client --validate=false \
            --output json -f "${crd_file}" 2>/dev/null )"; then
        __log_red "Cannot parse the candidate CRD file %s." "${crd_file}"
        return 1
    fi
    if ! live="$( kubectl get crd "${crd_name}" --output json 2>/dev/null )"; then
        __log_red "Cannot read the live CRD %s for the schema comparison." "${crd_name}"
        return 1
    fi
    if ! fp_candidate="$( printf '%s' "${candidate}" | __external_crd_schema_fingerprint )"; then
        __log_red "Schema normalisation of the candidate CRD of %s failed (is python3 available?)." "${crd_name}"
        return 1
    fi
    if ! fp_live="$( printf '%s' "${live}" | __external_crd_schema_fingerprint )"; then
        __log_red "Schema normalisation of the live CRD %s failed (is python3 available?)." "${crd_name}"
        return 1
    fi
    if [[ "${fp_candidate}" == "${fp_live}" ]]; then
        return 0
    fi
    if [[ -z "${KSAN_EXTERNAL_CRD_UPGRADE:-}" ]]; then
        __log_red "CRD %s serves a DIFFERENT schema than the candidate (live %s, candidate %s). Testing the candidate requires a cluster without diverging KubuSAN CRDs. To declare an UPGRADE test (input schema = live, output schema = candidate), re-run with KSAN_EXTERNAL_CRD_UPGRADE=1; the normalised schema diff (live vs candidate) follows as evidence." \
            "${crd_name}" "${fp_live}" "${fp_candidate}"
        diff -u --label "live/${crd_name}" --label "candidate/${crd_name}" \
            <( printf '%s' "${live}" | __external_crd_schema_pretty ) \
            <( printf '%s' "${candidate}" | __external_crd_schema_pretty ) || true
        return 1
    fi
    __log_yellow "Declared upgrade test (KSAN_EXTERNAL_CRD_UPGRADE=1): CRD %s goes from live input schema %s to candidate output schema %s; the normalised diff follows as evidence." \
        "${crd_name}" "${fp_live}" "${fp_candidate}"
    diff -u --label "live/${crd_name}" --label "candidate/${crd_name}" \
        <( printf '%s' "${live}" | __external_crd_schema_pretty ) \
        <( printf '%s' "${candidate}" | __external_crd_schema_pretty ) || true
}
export -f __external_verify_crd_schema

# Usage: __external_ensure_crd <crd_file> <crd_name> [<establish_timeout>]
# Create one KubuSAN CRD when missing (idempotent -- an existing CRD is
# never re-applied, see the create-only rationale in __external_install)
# and wait until it reports Established=True. The wait is bounded
# polling instead of 'kubectl wait --for=condition' like everywhere in
# this suite (some clusters' http2 watches glitch). A CRD carrying a
# metadata.deletionTimestamp is stuck terminating (finalizers) and can
# neither be established nor re-created, so it is reported loudly
# instead of timing out with a misleading message. Regression #397: a
# teardown deleted the CRDs, the re-install raced the CRD creation and
# the operand overlay was applied against a not-yet-served LinearLv
# type -- the crash-looping manager then passed the readiness gate.
__external_ensure_crd() {
    local crd_file="$1" crd_name="$2"
    local establish_timeout="${3:-120}"
    local i state deletion established

    deletion="$( kubectl get crd "${crd_name}" --ignore-not-found \
        --output 'jsonpath={.metadata.deletionTimestamp}' 2>/dev/null || true )"
    if [[ -n "${deletion}" ]]; then
        __log_red "CRD %s is stuck terminating (metadata.deletionTimestamp '%s'); delete it for good or clear its finalizers before re-deploying." \
            "${crd_name}" "${deletion}"
        return 1
    fi

    if ! kubectl get crd "${crd_name}" >/dev/null 2>&1; then
        __log_cyan "Creating missing CRD %s..." "${crd_name}"
        kubectl apply -f "${crd_file}"
        # Run-ownership (issue #564): only CRDs THIS run created are
        # released again by __external_uninstall; pre-existing ones --
        # e.g. an operator-managed install sharing the cluster -- survive
        # the test teardown.
        kubectl label customresourcedefinitions "${crd_name}" \
            "${external_ownership_key}=${external_ownership_value}" --overwrite >/dev/null
    else
        # Reusing the served schema is only sound when it IS the
        # candidate's schema (issue #564).
        __external_verify_crd_schema "${crd_file}" "${crd_name}" || return 1
    fi

    # One query answers both states: "<deletionTimestamp>|<Established>".
    # The deletion timestamp wins over Established -- a terminating CRD
    # is about to disappear with its custom resources whatever its last
    # reported condition says.
    for (( i = 0; i < establish_timeout; ++i )); do
        state="$( kubectl get crd "${crd_name}" --ignore-not-found \
            --output 'jsonpath={.metadata.deletionTimestamp}{"|"}{range .status.conditions[?(@.type=="Established")]}{.status}{end}' 2>/dev/null || true )"
        deletion="${state%%|*}"
        if [[ -n "${deletion}" ]]; then
            __log_red "CRD %s became stuck terminating while waiting (metadata.deletionTimestamp '%s')." \
                "${crd_name}" "${deletion}"
            return 1
        fi
        established="${state#*|}"
        [[ "${established}" = True ]] && return 0
        sleep 1
    done

    __log_red "CRD %s did not reach Established=True within %ds; current conditions:" \
        "${crd_name}" "${establish_timeout}"
    kubectl get crd "${crd_name}" --ignore-not-found \
        --output 'jsonpath={.status.conditions}' 2>/dev/null || true
    printf '\n'
    return 1
}
export -f __external_ensure_crd

# Usage: __external_ensure_shipped_scc
# Ensure KubuSAN's own privileged SecurityContextConstraint on SCC
# clusters (issue #564).  Missing -> apply the shipped object and mark
# it run-owned; present -> never re-apply it (on the OLM path the
# operator owns this object and fills in the service accounts, and a
# client-side apply could clobber those) -- only verify that it can
# still admit the node workloads.  The built-in 'privileged' SCC is
# never touched: membership rides the shipped RBAC 'use' binding.
__external_ensure_shipped_scc() {
    local flags
    if ! kubectl get securitycontextconstraints kubusan-node >/dev/null 2>&1; then
        __log_cyan "Applying KubuSAN's shipped SecurityContextConstraint (deploy/kubernetes/scc)..."
        kubectl apply -f "${repo_root}/deploy/kubernetes/scc/scc.yaml"
        kubectl label securitycontextconstraints kubusan-node \
            "${external_ownership_key}=${external_ownership_value}" --overwrite >/dev/null
    else
        __log_cyan "SecurityContextConstraint kubusan-node already exists (operator- or earlier-run-owned); keeping it as is..."
    fi
    # A crippled kubusan-node (hand-edited or pruned) must fail here
    # loudly instead of surfacing as mysterious admission rejections of
    # the node DaemonSets.
    flags="$( kubectl get securitycontextconstraints kubusan-node \
        --output 'jsonpath={.allowPrivilegedContainer}{" "}{.allowHostPID}{" "}{.allowHostNetwork}' 2>/dev/null )" || {
        __log_red "Cannot read SecurityContextConstraint kubusan-node."
        return 1
    }
    if [[ "${flags}" != "true true true" ]]; then
        __log_red "SecurityContextConstraint kubusan-node cannot admit the node workloads (allowPrivilegedContainer allowHostPID allowHostNetwork = '%s', want 'true true true'); restore the shipped deploy/kubernetes/scc object." "${flags}"
        return 1
    fi
}
export -f __external_ensure_shipped_scc

# Usage: __external_verify_scc_admission
# Prove the run actually exercised the SHIPPED admission (issue #564):
# check the SCC every driver pod was ADMITTED under (the
# 'openshift.io/scc' annotation the admission plugin leaves behind),
# not just what the manifests request.  Shipped model: the node
# workloads (service accounts node-controller-manager -- including the
# lockd DaemonSet -- and csi-node-plugin) ride KubuSAN's own
# kubusan-node; the two controller service accounts ride the cluster
# default and must never appear under privileged or kubusan-node
# (KSA-15).  No-op on clusters without SCCs.
__external_verify_scc_admission() {
    local report sa scc bad=0
    if ! report="$( kubectl get pods --namespace kubusan-system \
            --output 'jsonpath={range .items[*]}{.spec.serviceAccountName}{" "}{.metadata.annotations.openshift\.io/scc}{"\n"}{end}' 2>/dev/null )"; then
        __log_red "Cannot read the driver pods to verify SCC admission."
        return 1
    fi
    __log_cyan "SCC admission of the driver pods:"
    while read -r sa scc; do
        [[ -n "${sa}" ]] || continue
        printf '    %s -> %s\n' "${sa}" "${scc:-<none>}"
        case "${sa}" in
        node-controller-manager|csi-node-plugin)
            if [[ "${scc}" != kubusan-node ]]; then
                __log_red "Node workload service account '%s' was admitted under '%s' instead of the shipped 'kubusan-node' -- weaker or broken admission." \
                    "${sa}" "${scc:-<none>}"
                bad=1
            fi ;;
        cluster-controller-manager|csi-controller-plugin)
            if [[ "${scc}" == privileged || "${scc}" == kubusan-node ]]; then
                __log_red "Controller service account '%s' was admitted under '%s' -- KSA-15 forbids privileged admission for the controllers; a test that passed this way exercised weaker admission than shipped." \
                    "${sa}" "${scc}"
                bad=1
            fi ;;
        esac
    done <<<"${report}"
    if (( bad != 0 )); then
        return 1
    fi
    __log_green "All driver pods admitted under the shipped SCC policy."
}
export -f __external_verify_scc_admission

# Usage: __external_install
# Install the external-snapshotter (CRDs + snapshot-controller), the
# KubuSAN driver (deploy/snapshots — the snapshot-capable install
# tree, issue #323; image overridable via --image or --registry) and
# the StorageClass for ${mode} on the external cluster.
# Idempotent: everything is applied, so re-running is safe.
__external_install() {
    local image
    image="$( __external_image )"

    # Clusters that already ship the CSI snapshot API (OpenShift's Cluster
    # Storage operator installs the VolumeSnapshot CRDs and runs the
    # snapshot controller) must not get the upstream external-snapshotter
    # layered on top: applying foreign copies of operator-owned CRDs at
    # best causes churn, at worst breaks the managing operator.
    if kubectl get crd volumesnapshots.snapshot.storage.k8s.io >/dev/null 2>&1; then
        __log_cyan "VolumeSnapshot CRDs already exist (managed snapshot controller assumed), skipping external-snapshotter..."
    else
        __log_cyan "Installing external-snapshotter %s (CRDs + snapshot-controller)..." \
            "${external_snapshotter_version}"
        local snapshotter_crds="https://github.com/kubernetes-csi/external-snapshotter/client/config/crd?ref=${external_snapshotter_version}"
        kubectl apply -k "${snapshotter_crds}"

        kubectl apply \
            -k "https://github.com/kubernetes-csi/external-snapshotter/deploy/kubernetes/snapshot-controller?ref=${external_snapshotter_version}"

        # Always restart an already-running snapshot-controller: updated CRD
        # schemas disconnect its watches, and its informer caches have been
        # observed to go stale (e.g. it stops finding the default
        # VolumeSnapshotClass when that one is deleted and recreated along
        # with the driver during an undeploy/redeploy cycle). Restarting
        # makes it start from clean caches; a stateless leader-elected
        # controller, so this is harmless when nothing changed.
        if kubectl --namespace kube-system get deployment snapshot-controller >/dev/null 2>&1; then
            __log_cyan "Restarting snapshot-controller for clean informer caches..."
            kubectl --namespace kube-system rollout restart deployment/snapshot-controller
            kubectl --namespace kube-system rollout status deployment/snapshot-controller --timeout=180s
        fi
    fi

    # SecurityContextConstraint clusters (OpenShift and derivatives)
    # reject the privileged driver containers outright -- but the run
    # must exercise the SHIPPED admission, never a weaker one
    # (issue #564).  The old code patched the four driver service
    # accounts into the BUILT-IN privileged SCC: that granted more than
    # any shipped path (KSA-15: the two controller service accounts are
    # never granted privileged admission anywhere), edited the
    # cluster-shared object every other privileged workload depends on,
    # and left the teardown guessing whether matching entries were
    # created by this run.  The shipped policy is scoped to KubuSAN
    # itself:
    #   * the privileged pod-security labels on KubuSAN's OWN namespace
    #     -- exactly what deploy/openshift/namespace.yaml ships and the
    #     operator patches in its first reconcile pass (docs/5); and
    #   * KubuSAN's own SecurityContextConstraint 'kubusan-node'
    #     (deploy/kubernetes/scc, KSA-14) on SCC clusters.  Membership
    #     rides the shipped RBAC 'use' binding (ClusterRole
    #     kubusan-privileged-scc -> the two node service accounts), so
    #     the harness grants nothing itself and the built-ins stay
    #     untouched.
    if [[ "$( kubectl get namespace kubusan-system -o jsonpath='{.status.phase}' --ignore-not-found )" = Terminating ]]; then
        __log_cyan "Namespace kubusan-system is terminating, waiting for it to be gone..."
        kubectl wait --for=delete namespace/kubusan-system --timeout=180s
    fi
    kubectl apply -f "${repo_root}/deploy/namespace/namespace.yaml"
    kubectl label namespace kubusan-system \
        pod-security.kubernetes.io/enforce=privileged \
        pod-security.kubernetes.io/audit=privileged \
        pod-security.kubernetes.io/warn=privileged --overwrite >/dev/null
    if kubectl api-resources --api-group=security.openshift.io 2>/dev/null |
            grep -q '^securitycontextconstraints '; then
        __external_ensure_shipped_scc || return 1
    fi

    # CRDs: create them when missing, but never re-apply an existing
    # CRD from this checkout. Client-side applying an older copy of a
    # CRD silently PRUNES newer stored fields (found on the first live
    # lab run: a suite re-install from a branch without the issue #85
    # Snapshot schema reverted the live CRD, the driver-recorded
    # spec.filesystem got pruned from stored Snapshots, and every FS
    # mode restore failed with "cannot create filesystem volume from a
    # block device source"). Upgrading CRDs of an existing install is
    # the operator's job -- like the VolumeSnapshot CRDs above.  The
    # create-only rule does NOT mean any served schema is good enough
    # to certify the candidate against, though: an existing CRD whose
    # schema diverges from the candidate's is refused
    # (__external_verify_crd_schema, issue #564) unless the run is
    # explicitly declared an upgrade test.  Each CRD is additionally
    # waited for until it reports Established=True before the operand
    # overlay goes out (regression #397: after a teardown had deleted
    # the CRDs, the overlay raced the just-created LinearLv type and
    # the crash-looping cluster-controller-manager passed as ready).
    local crd_file crd_name
    for crd_file in "${repo_root}"/deploy/kubernetes/crd/kubusan.io_*.yaml; do
        crd_name="$( basename "${crd_file%.yaml}" )"
        crd_name="${crd_name#kubusan.io_}.kubusan.io"
        __external_ensure_crd "${crd_file}" "${crd_name}" || return 1
    done

    __log_cyan "Deploying KubuSAN driver (image '%s')..." "${image}"
    # A previous teardown may still be in progress; applying into a
    # terminating namespace fails with Forbidden errors.
    if [[ "$( kubectl get namespace kubusan-system -o jsonpath='{.status.phase}' --ignore-not-found )" = Terminating ]]; then
        __log_cyan "Namespace kubusan-system is terminating, waiting for it to be gone..."
        kubectl wait --for=delete namespace/kubusan-system --timeout=180s
    fi
    # deploy/kubernetes/kustomization.yaml rewrites 'image: kubusan' to the
    # upstream quay.io image; replace that reference with the requested
    # one. CRD documents are filtered out of the stream: they were dealt
    # with just above, create-only (see the comment there).  The suite
    # renders deploy/snapshots, not the volume-only base: the suite
    # canon has KUBUSAN_FEATURE_FS_SNAPSHOTS=1 (the CRDs it needs are
    # installed above).
    kubectl kustomize "${repo_root}/deploy/snapshots" |
        sed "s#^\([[:space:]]*image:[[:space:]]*\)[^[:space:]]*kubusan[^[:space:]]*#\1${image}#" |
        awk 'BEGIN { RS = "\n---\n"; ORS = "\n---\n" }
             $0 !~ /(^|\n)kind: CustomResourceDefinition\n/ { print }' |
        kubectl apply -f -

    # The controller deployments default to 2 replicas for HA. A cluster
    # with a single node cannot place the second replica (and HA across
    # one node is pointless anyway), so scale down like tests/lab does.
    local nodes
    nodes="$( kubectl get nodes --no-headers --ignore-not-found | wc -l )"
    if (( nodes < 2 )); then
        __log_cyan "Single-node cluster detected, scaling controller deployments to 1 replica..."
        kubectl --namespace kubusan-system scale \
            deployment/cluster-controller-manager \
            deployment/csi-controller-plugin \
            --replicas=1
    fi

    __log_cyan "Ensuring StorageClass fixtures (%s) on volume group '%s'..." \
        "$( __external_fixture_classes | paste -sd' ' - )" "${external_vg}"
    local fixture
    while read -r fixture; do
        [[ -n "${fixture}" ]] || continue
        __external_ensure_fixture_class "${fixture}" || return 1
    done < <( __external_fixture_classes )

    __log_cyan "Waiting for KubuSAN pods to be created..."
    if ! ksan-poll 1 240 '[[ -n "$(kubectl get --namespace kubusan-system pod --no-headers --ignore-not-found)" ]]'; then
        __log_red "KubuSAN pods not created!"
        kubectl get pods --namespace kubusan-system --output wide || true
        return 1
    fi

    __log_cyan "Waiting for KubuSAN workloads to be ready..."
    # Identity-checked readiness gate (issue #562): instead of counting
    # positive status numbers of whatever DaemonSets/Deployments exist
    # (any stray or partial workload mix satisfied that, and it said
    # nothing about the controllers having observed their specs), the
    # single predicate ksan_kubusan_ready enumerates the operand
    # identities this install tree creates and requires each of them:
    # existence through checked API reads, observedGeneration >=
    # generation, and actual Ready counts meeting the desired ones --
    # plus the kubusan.io registration on every node's CSINode. Still
    # crash-loop aware via ksan-poll-manager-stable (regression #397);
    # an unreadable API is now an infra error (exit 3), never "ready".
    local gate_rc=0
    ksan-poll-manager-stable 5 60 'ksan_kubusan_ready >/dev/null 2>&1' || gate_rc="$?"
    if (( gate_rc != 0 )); then
        case "${gate_rc}" in
        1) __log_red "KubuSAN manager containers crash-looped while waiting!" ;;
        3) __log_red "KubuSAN readiness cannot be verified: the cluster API did not answer the checked reads!" ;;
        *) __log_red "KubuSAN workloads not ready within the deadline!" ;;
        esac
        __log_red "Current readiness verdicts and pod state:"
        ksan_kubusan_ready || true
        kubectl get pods --namespace kubusan-system --output wide || true
        return 1
    fi
    __log_green "KubuSAN pods are ready."

    # Verify the admitted reality, not the requested policy (issue
    # #564): every driver pod's SCC must match the shipped model before
    # the suite is allowed to call this a green install.
    if kubectl api-resources --api-group=security.openshift.io 2>/dev/null |
            grep -q '^securitycontextconstraints '; then
        __external_verify_scc_admission || return 1
    fi
}
export -f __external_install

# Usage: __external_release_manifest <tree-dir>
# Delete exactly what __external_install renders from that kustomize
# tree (the image rewrite is irrelevant for deletes), minus the
# CustomResourceDefinitions: those are create-only and released via
# their run-ownership marker (issue #564).
__external_release_manifest() {
    kubectl kustomize "${repo_root}/${1}" |
        awk 'BEGIN { RS = "\n---\n"; ORS = "\n---\n" }
             $0 !~ /(^|\n)kind: CustomResourceDefinition\n/ { print }' |
        kubectl delete --ignore-not-found --timeout=180s -f -
}
export -f __external_release_manifest

# Usage: __external_uninstall
# Remove everything __external_install installed (kubusan-system
# namespace including, driver, fixture StorageClasses, shipped SCC and
# run-owned CRDs) from the external cluster.  Release is ownership- and
# render-symmetric (issue #564): resources are deleted through the same
# rendered trees they were applied from -- no more SnapshotClass
# leftovers from deleting the volume-only base after a snapshot-overlay
# install -- and only objects carrying the run-ownership marker created
# by this harness are removed; pre-existing objects (operator-managed
# CRDs, admin-created classes) survive.  The external-snapshotter CRDs
# and snapshot-controller are deliberately left installed: deleting the
# CRDs would cascade-delete VolumeSnapshot objects and other CSI
# drivers on the cluster may rely on them.  Remove them manually
# (kubectl delete -k of the URLs in __external_install) if you really
# want them gone.  Idempotent.
__external_uninstall() {
    # Legacy grants from PRE-#564 deployer versions, which patched the
    # driver service accounts into the BUILT-IN privileged SCC without
    # tracking ownership.  Those 'system:serviceaccount:kubusan-system'
    # principals belong to KubuSAN operands alone -- the shipped paths
    # grant the node accounts to kubusan-node, never to privileged --
    # so removing them restores the shipped admission; entries of any
    # other principal stay, and current versions never grant there.
    # (No-op on clusters without SecurityContextConstraints.)
    local sa idx
    for sa in cluster-controller-manager node-controller-manager csi-node-plugin csi-controller-plugin; do
        local principal="system:serviceaccount:kubusan-system:${sa}"
        idx="$( kubectl get securitycontextconstraints privileged \
            -o jsonpath='{range .users[*]}{@}{"\n"}{end}' 2>/dev/null |
            grep -nF "${principal}" | head -1 | cut -d: -f1 )" || true
        if [[ -n "${idx}" ]]; then
            __log_yellow "Removing legacy privileged-SCC grant '%s' left over from a pre-#564 deployer..." "${principal}"
            kubectl patch securitycontextconstraints privileged --type=json \
                -p "[{\"op\":\"remove\",\"path\":\"/users/$(( idx - 1 ))\"}]" >/dev/null
        fi
    done

    # Release only the fixture classes THIS harness created (ownership
    # marker, issue #560/#564); a pre-existing matching class that the
    # run merely reused stays, and classes outside the marker (admin
    # xfs fixtures etc.) were never touched by undeploy before either.
    __log_cyan "Deleting run-owned KubuSAN StorageClasses..."
    kubectl delete --ignore-not-found storageclass \
        --selector "${external_ownership_key}=${external_ownership_value}"

    # Console-integration satellites live outside every manifest set the
    # deployer applies (issue #470): the cluster-scoped ConsolePlugin CR
    # the console plugin enabler creates (whose backend Service dies
    # with the namespace below), and the metrics dashboard ConfigMap a
    # cluster may carry from the docs/5 Console dashboard instructions.
    # The operator's own shutdown release (#469) races the RBAC teardown
    # of a fast delete stream, so the harness guarantees the end state.
    __log_cyan "Removing console integration satellites..."
    kubectl delete --ignore-not-found consoleplugin kubusan
    kubectl delete --ignore-not-found configmap kubusan-dashboards \
        --namespace openshift-config-managed

    # Delete the driver through the SAME rendered trees
    # __external_install applied (issue #564) -- the old code applied
    # deploy/snapshots but deleted the volume-only deploy/kubernetes,
    # so everything only the snapshot overlay adds leaked on every
    # teardown, the VolumeSnapshotClass first among them.  Both trees
    # go through the filter so a teardown also cleans up clusters a
    # previous deployer version installed from the other tree;
    # CustomResourceDefinitions are filtered out (create-only
    # ownership, released by marker below).
    __log_cyan "Deleting KubuSAN driver (install trees)..."
    local rc=0
    __external_release_manifest deploy/kubernetes || rc=1
    __external_release_manifest deploy/snapshots || rc=1
    if (( rc != 0 )); then
        # The usual reason for the above to fail is the kubusan-system
        # namespace stuck terminating because custom resources still
        # carry finalizers whose controller was deleted with it (e.g.
        # volumes left over from an interrupted test run, or a driver
        # erroring on volume deletion). Since the controllers are gone
        # by now, such finalizers would never be removed, so
        # force-remove them to let the namespace go away.
        if [[ "$( kubectl get namespace kubusan-system -o jsonpath='{.status.phase}' --ignore-not-found )" = Terminating ]]; then
            __log_yellow "Namespace kubusan-system is stuck terminating; force-removing finalizers of remaining KubuSAN resources..."
            __log_yellow "WARNING: their underlying LVM volumes are NOT removed and may need manual cleanup ('lvs' in the volume group)."
            local kind item
            for kind in volumes snapshots thinpoollvs nbdexports; do
                while read -r item; do
                    [[ -n "${item}" ]] || continue
                    kubectl patch --namespace kubusan-system "${item}" \
                        --type=merge -p '{"metadata":{"finalizers":null}}' || true
                done < <(
                    kubectl get --namespace kubusan-system \
                        "${kind}.kubusan.io" --output name 2>/dev/null
                )
            done
            kubectl wait --for=delete namespace/kubusan-system --timeout=180s || return 1
        else
            return 1
        fi
    fi

    # Run-owned cluster-scoped resources last (markers set by
    # __external_ensure_crd / __external_ensure_shipped_scc): CRDs this
    # run created -- pre-existing ones must survive, deleting them
    # would cascade VolumeSnapshots of other installs -- and the
    # shipped SCC when this run applied it.  This is what makes
    # 'undeploy leaves ZERO run-owned resources' verifiable while
    # 'preserve pre-existing' holds at the same time.
    __log_cyan "Deleting run-owned KubuSAN CRDs..."
    kubectl delete --ignore-not-found --timeout=180s customresourcedefinitions \
        --selector "${external_ownership_key}=${external_ownership_value}"
    if kubectl get securitycontextconstraints kubusan-node \
            --ignore-not-found \
            --output 'jsonpath={.metadata.labels.app\.kubernetes\.io/managed-by}' 2>/dev/null |
            grep -q "${external_ownership_value}"; then
        __log_cyan "Deleting run-owned SecurityContextConstraint kubusan-node..."
        kubectl delete --ignore-not-found securitycontextconstraints kubusan-node
    fi
}
export -f __external_uninstall
