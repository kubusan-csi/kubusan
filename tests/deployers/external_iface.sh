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

    # SecurityContextConstraint clusters (OpenShift and derivatives) reject
    # the privileged driver containers outright; grant the privileged SCC
    # to the three service accounts that run them (the controller-manager
    # deployments and the node plugin do host LVM/NBD work).
    if kubectl api-resources --api-group=security.openshift.io 2>/dev/null |
            grep -q '^securitycontextconstraints '; then
        __log_cyan "SecurityContextConstraints detected, granting privileged SCC to the driver service accounts..."
        local sa
        for sa in cluster-controller-manager node-controller-manager csi-node-plugin csi-controller-plugin; do
            local principal="system:serviceaccount:kubusan-system:${sa}"
            if ! kubectl get securitycontextconstraints privileged \
                    -o jsonpath='{.users}' | grep -qF "${principal}"; then
                kubectl patch securitycontextconstraints privileged --type=json \
                    -p "[{\"op\":\"add\",\"path\":\"/users/-\",\"value\":\"${principal}\"}]" >/dev/null
            fi
        done
    fi

    # CRDs: create them when missing, but never re-apply an existing
    # CRD from this checkout. Client-side applying an older copy of a
    # CRD silently PRUNES newer stored fields (found on the first live
    # lab run: a suite re-install from a branch without the issue #85
    # Snapshot schema reverted the live CRD, the driver-recorded
    # spec.filesystem got pruned from stored Snapshots, and every FS
    # mode restore failed with "cannot create filesystem volume from a
    # block device source"). Upgrading CRDs of an existing install is
    # the operator's job -- like the VolumeSnapshot CRDs above, the
    # live schema wins.  Each CRD is additionally waited for until it
    # reports Established=True before the operand overlay goes out
    # (regression #397: after a teardown had deleted the CRDs, the
    # overlay raced the just-created LinearLv type and the crash-looping
    # cluster-controller-manager passed as ready).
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
}
export -f __external_install

# Usage: __external_uninstall
# Remove the KubuSAN StorageClasses and the driver (everything installed
# by __external_install, including the kubusan-system namespace installed
# via deploy/kubernetes) from the external cluster. The
# external-snapshotter CRDs and snapshot-controller are deliberately left
# installed: deleting the CRDs would cascade-delete VolumeSnapshot objects
# and other CSI drivers on the cluster may rely on them. Remove them
# manually (kubectl delete -k of the URLs in __external_install) if you
# really want them gone. Idempotent.
__external_uninstall() {
    # Undo the privileged SCC grants from __external_install (no-op on
    # clusters without SecurityContextConstraints).
    local sa idx
    for sa in cluster-controller-manager node-controller-manager csi-node-plugin csi-controller-plugin; do
        local principal="system:serviceaccount:kubusan-system:${sa}"
        idx="$( kubectl get securitycontextconstraints privileged \
            -o jsonpath='{range .users[*]}{@}{"\n"}{end}' 2>/dev/null |
            grep -nF "${principal}" | head -1 | cut -d: -f1 )" || true
        if [[ -n "${idx}" ]]; then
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

    __log_cyan "Deleting KubuSAN driver (deploy/kubernetes)..."
    if kubectl delete --ignore-not-found --timeout=180s \
        -k "${repo_root}/deploy/kubernetes"; then
        return 0
    fi

    # The usual reason for the above to fail is the kubusan-system
    # namespace stuck terminating because custom resources still carry
    # finalizers whose controller was deleted with it (e.g. volumes left
    # over from an interrupted test run, or a driver erroring on volume
    # deletion). Since the controllers are gone by now, such finalizers
    # would never be removed, so force-remove them to let the namespace
    # go away.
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
        kubectl wait --for=delete namespace/kubusan-system --timeout=180s
    else
        return 1
    fi
}
export -f __external_uninstall
