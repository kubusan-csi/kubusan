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
# KubeSAN driver, the external-snapshotter and the StorageClasses, waits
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
    if [[ -n "${ksanregistry}" ]]; then
        # With --registry, the test image built alongside the driver
        # image is assumed to be published there too (as
        # <registry>/kubesan/test:test), like on kcli clusters.
        ksan_features+="test-image "
    fi
    __log_cyan "Using external cluster via '%s' (VG '%s' is assumed to exist on all nodes; a wrong VG will show up as provisioning failure)." \
        "${external_kubeconfig}" "${external_vg}"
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
        echo "${ksanregistry}/kubesan/kubesan:latest"
    else
        echo "quay.io/kubesan/kubesan:latest"
    fi
}
export -f __external_image

# Usage: __external_storage_class_manifest
# Echo the StorageClass manifest(s) from tests/t-data/storage-class.yaml
# matching the selected ${mode}, with the kcli test volume group replaced
# by ${external_vg}.
__external_storage_class_manifest() {
    # shellcheck disable=SC2154
    sed "s/test-vg1/${external_vg}/g" "${script_dir}/t-data/storage-class.yaml" |
        awk -v wanted="kubesan-${mode}" '
            function flush_doc() {
                if (keep) docs[++n] = buf
                keep = 0
                buf = ""
            }
            /^---$/ { flush_doc(); next }
            {
                buf = buf $0 "\n"
                if ($0 ~ ("^  name: " wanted "$")) keep = 1
            }
            END {
                flush_doc()
                for (i = 1; i <= n; i++) {
                    if (i > 1) print "---"
                    printf "%s", docs[i]
                }
            }
        '
}
export -f __external_storage_class_manifest

# Usage: __external_install
# Install the external-snapshotter (CRDs + snapshot-controller), the
# KubeSAN driver (deploy/kubernetes, image overridable via --image or
# --registry) and the StorageClass for ${mode} on the external cluster.
# Idempotent: everything is applied, so re-running is safe.
__external_install() {
    local image
    image="$( __external_image )"

    __log_cyan "Installing external-snapshotter %s (CRDs + snapshot-controller)..." \
        "${external_snapshotter_version}"
    local snapshotter_crds="https://github.com/kubernetes-csi/external-snapshotter/client/config/crd?ref=${external_snapshotter_version}"
    # Re-applying unchanged CRDs with client-side apply may rewrite their
    # last-applied annotation without changing the objects; compare the
    # relevant content before and after to tell real updates from no-ops.
    local snapshotter_crd_before snapshotter_crd_after
    snapshotter_crd_before="$(
        kubectl get customresourcedefinition --ignore-not-found \
            volumesnapshotclasses.snapshot.storage.k8s.io \
            volumesnapshotcontents.snapshot.storage.k8s.io \
            volumesnapshots.snapshot.storage.k8s.io \
            volumegroupsnapshotclasses.groupsnapshot.storage.k8s.io \
            volumegroupsnapshotcontents.groupsnapshot.storage.k8s.io \
            volumegroupsnapshots.groupsnapshot.storage.k8s.io \
            -o 'jsonpath={.items[*].spec}{"\n"}{.items[*].metadata.annotations.controller-gen\.kubebuilder\.io/version}{"\n"}' \
            2>/dev/null
    )" || snapshotter_crd_before=""
    kubectl apply -k "${snapshotter_crds}"
    snapshotter_crd_after="$(
        kubectl get customresourcedefinition --ignore-not-found \
            volumesnapshotclasses.snapshot.storage.k8s.io \
            volumesnapshotcontents.snapshot.storage.k8s.io \
            volumesnapshots.snapshot.storage.k8s.io \
            volumegroupsnapshotclasses.groupsnapshot.storage.k8s.io \
            volumegroupsnapshotcontents.groupsnapshot.storage.k8s.io \
            volumegroupsnapshots.groupsnapshot.storage.k8s.io \
            -o 'jsonpath={.items[*].spec}{"\n"}{.items[*].metadata.annotations.controller-gen\.kubebuilder\.io/version}{"\n"}'
    )"

    kubectl apply \
        -k "https://github.com/kubernetes-csi/external-snapshotter/deploy/kubernetes/snapshot-controller?ref=${external_snapshotter_version}"

    if [[ "${snapshotter_crd_before}" != "${snapshotter_crd_after}" ]] &&
        kubectl --namespace kube-system get deployment snapshot-controller >/dev/null 2>&1; then
        # Updated CRD schemas disconnect the watches of an already-running
        # snapshot-controller; its informer caches have then been observed
        # to go stale (e.g. it stops finding the default VolumeSnapshotClass).
        # Restart it so it starts from clean caches.
        __log_cyan "Snapshotter CRDs were updated, restarting snapshot-controller..."
        kubectl --namespace kube-system rollout restart deployment/snapshot-controller
        kubectl --namespace kube-system rollout status deployment/snapshot-controller --timeout=180s
    fi

    __log_cyan "Deploying KubeSAN driver (image '%s')..." "${image}"
    # A previous teardown may still be in progress; applying into a
    # terminating namespace fails with Forbidden errors.
    if [[ "$( kubectl get namespace kubesan-system -o jsonpath='{.status.phase}' --ignore-not-found )" = Terminating ]]; then
        __log_cyan "Namespace kubesan-system is terminating, waiting for it to be gone..."
        kubectl wait --for=delete namespace/kubesan-system --timeout=180s
    fi
    # deploy/kubernetes/kustomization.yaml rewrites 'image: kubesan' to the
    # upstream quay.io image; replace that reference with the requested one.
    kubectl kustomize "${repo_root}/deploy/kubernetes" |
        sed "s#^\([[:space:]]*image: \)quay\.io/kubesan/kubesan.*#\1${image}#" |
        kubectl apply -f -

    # The controller deployments default to 2 replicas for HA. A cluster
    # with a single node cannot place the second replica (and HA across
    # one node is pointless anyway), so scale down like tests/lab does.
    local nodes
    nodes="$( kubectl get nodes --no-headers --ignore-not-found | wc -l )"
    if (( nodes < 2 )); then
        __log_cyan "Single-node cluster detected, scaling controller deployments to 1 replica..."
        kubectl --namespace kubesan-system scale \
            deployment/cluster-controller-manager \
            deployment/csi-controller-plugin \
            --replicas=1
    fi

    __log_cyan "Applying StorageClass kubesan-%s (volume group '%s')..." \
        "${mode}" "${external_vg}"
    __external_storage_class_manifest | kubectl apply -f -

    __log_cyan "Waiting for KubeSAN pods to be created..."
    if ! ksan-poll 1 240 '[[ -n "$(kubectl get --namespace kubesan-system pod --no-headers --ignore-not-found)" ]]'; then
        __log_red "KubeSAN pods not created!"
        kubectl get pods --namespace kubesan-system --output wide || true
        return 1
    fi

    __log_cyan "Waiting for KubeSAN pods to be ready..."
    if ! kubectl wait --namespace kubesan-system --for=condition=Ready pod --all --timeout=300s; then
        __log_red "KubeSAN pods not ready after timeout; current state:"
        kubectl get pods --namespace kubesan-system --output wide || true
        return 1
    fi
    __log_green "KubeSAN pods are ready."
}
export -f __external_install

# Usage: __external_uninstall
# Remove the KubeSAN StorageClasses and the driver (everything installed
# by __external_install, including the kubesan-system namespace installed
# via deploy/kubernetes) from the external cluster. The
# external-snapshotter CRDs and snapshot-controller are deliberately left
# installed: deleting the CRDs would cascade-delete VolumeSnapshot objects
# and other CSI drivers on the cluster may rely on them. Remove them
# manually (kubectl delete -k of the URLs in __external_install) if you
# really want them gone. Idempotent.
__external_uninstall() {
    __log_cyan "Deleting KubeSAN StorageClasses..."
    kubectl delete --ignore-not-found storageclass kubesan-thin kubesan-linear

    __log_cyan "Deleting KubeSAN driver (deploy/kubernetes)..."
    if kubectl delete --ignore-not-found --timeout=180s \
        -k "${repo_root}/deploy/kubernetes"; then
        return 0
    fi

    # The usual reason for the above to fail is the kubesan-system
    # namespace stuck terminating because custom resources still carry
    # finalizers whose controller was deleted with it (e.g. volumes left
    # over from an interrupted test run, or a driver erroring on volume
    # deletion). Since the controllers are gone by now, such finalizers
    # would never be removed, so force-remove them to let the namespace
    # go away.
    if [[ "$( kubectl get namespace kubesan-system -o jsonpath='{.status.phase}' --ignore-not-found )" = Terminating ]]; then
        __log_yellow "Namespace kubesan-system is stuck terminating; force-removing finalizers of remaining KubeSAN resources..."
        __log_yellow "WARNING: their underlying LVM volumes are NOT removed and may need manual cleanup ('lvs' in the volume group)."
        local kind item
        for kind in volumes snapshots thinpoollvs nbdexports; do
            while read -r item; do
                [[ -n "${item}" ]] || continue
                kubectl patch --namespace kubesan-system "${item}" \
                    --type=merge -p '{"metadata":{"finalizers":null}}' || true
            done < <(
                kubectl get --namespace kubesan-system \
                    "${kind}.kubesan.gitlab.io" --output name 2>/dev/null
            )
        done
        kubectl wait --for=delete namespace/kubesan-system --timeout=180s
    else
        return 1
    fi
}
export -f __external_uninstall
