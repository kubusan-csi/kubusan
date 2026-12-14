#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Offline render test for the kustomize install trees (issue #323):
# the volume-only base must carry no trace of the external-snapshotter
# API, and every snapshot-capable tree must carry the feature.  Needs
# no cluster; needs kubectl (CI runs it with the same pinned version
# as the bundle job, or set KUBECTL).
#
#   a) deploy/kubernetes        -> no VolumeSnapshotClass object and no
#      csi-snapshotter container anywhere in the render, so
#      "kubectl apply -k" succeeds on a cluster without the
#      snapshot.storage.k8s.io CRDs
#   b) deploy/snapshots         -> base + default VolumeSnapshotClass
#      kubusan.io + the csi-snapshotter sidecar, the class carrying
#      the release version label like every base object
#   c) deploy/openshift         -> the feature still rides the
#      OpenShift overlay (the Cluster Storage operator ships the CRDs)
#   d) deploy/devel             -> the class rides the devel tree too,
#      rewritten to the devel group
#   e) config/operator          -> the OLM operand render keeps class
#      and sidecar (its reconciler gates the class on the CRDs at
#      runtime; the render itself must stay complete)

set -o errexit -o nounset -o pipefail

kubectl_cmd="${KUBECTL:-kubectl}"
if ! command -v "${kubectl_cmd}" >/dev/null 2>&1; then
    echo "ERROR: need kubectl for 'kubectl kustomize' (or set KUBECTL)" >&2
    exit 1
fi

script_dir="$(dirname "$(realpath -e "$0")")"
repo_root="$(realpath -e "${script_dir}/../..")"
render="${repo_root}/.render-test.yaml"
trap 'rm -f "${render}"' EXIT

failures=0

check() {
    # Usage: check <description> <check-command...>
    local desc="$1"
    shift
    if "$@"; then
        echo "ok - ${desc}"
    else
        echo "NOT OK - ${desc}"
        failures=$((failures + 1))
    fi
}

build() {
    # Usage: build <tree-dir> — render it, or count a build failure.
    if ! "${kubectl_cmd}" kustomize "${repo_root}/${1}" > "${render}"; then
        echo "NOT OK - kubectl kustomize ${1} fails to build"
        failures=$((failures + 1))
        return 1
    fi
}

has() {
    grep -qF -- "${1}" "${render}"
}

hasnt() {
    ! grep -qF -- "${1}" "${render}"
}

count_kind() {
    # Usage: count_kind <Kind> — rendered documents of that kind.  The
    # kustomize render writes top-level fields at column zero, so the
    # anchored "^kind:" line cannot match nested text (CRD schemas
    # mention VolumeSnapshotClass in descriptions; those do not count).
    local count
    count="$(grep -c "^kind: ${1}$" "${render}" || true)"
    echo "${count:-0}"
}

kinds_are() {
    [[ "$(count_kind "${1}")" = "${2}" ]]
}

vsc_docs() {
    # The rendered VolumeSnapshotClass documents, one record each.
    # Records start at their own document boundary but kustomize
    # sorts keys alphabetically, so the kind line sits mid-record —
    # match it at any line boundary ("$" must not anchor solely to
    # the record end).
    awk 'BEGIN { RS = "\n---\n" } $0 ~ /(^|\n)kind: VolumeSnapshotClass(\n|$)/ { print }' "${render}"
}

vsc_is_default_kubusan() {
    # The one VolumeSnapshotClass document declares kubusan.io as the
    # default class and carries the release version label (it comes
    # from outside the base, so the labels transformer reaching it is
    # exactly what the kustomization replacement guarantees).
    local doc
    doc="$(vsc_docs)"
    grep -q "^  name: kubusan.io$" <<< "${doc}" &&
        grep -q "^driver: kubusan.io$" <<< "${doc}" &&
        grep -q 'is-default-class: "true"' <<< "${doc}" &&
        grep -q "app.kubernetes.io/version: v" <<< "${doc}"
}

vsc_driver_is() {
    grep -q "^driver: ${1}$" <<< "$(vsc_docs)"
}

# a) the plain base is volume-only.
if build deploy/kubernetes; then
    check "base: no snapshot.storage.k8s.io object" \
        hasnt "apiVersion: snapshot.storage.k8s.io"
    check "base: no VolumeSnapshotClass object" kinds_are VolumeSnapshotClass 0
    check "base: no csi-snapshotter sidecar container" \
        hasnt "image: registry.k8s.io/sig-storage/csi-snapshotter:"
fi

# b) the snapshots tree is the base plus the full feature.
if build deploy/snapshots; then
    check "snapshots: exactly one VolumeSnapshotClass" kinds_are VolumeSnapshotClass 1
    check "snapshots: the class is the default kubusan.io class with its version label" \
        vsc_is_default_kubusan
    check "snapshots: the csi-snapshotter sidecar is back" \
        has "image: registry.k8s.io/sig-storage/csi-snapshotter:"
fi

# c) OpenShift keeps the feature (issue #318/#319 overlay).
if build deploy/openshift; then
    check "openshift: the VolumeSnapshotClass still rides the overlay" \
        kinds_are VolumeSnapshotClass 1
fi

# d) devel rewrites it to its own group.
if build deploy/devel; then
    check "devel: the class rides the tree, rewritten to the devel group" \
        vsc_driver_is "devel\.kubusan\.io"
fi

# e) the OLM operand render keeps class and sidecar untouched.
if build config/operator; then
    check "operator: the embedded render keeps the VolumeSnapshotClass" \
        kinds_are VolumeSnapshotClass 1
    check "operator: the embedded render keeps the csi-snapshotter sidecar" \
        has "image: registry.k8s.io/sig-storage/csi-snapshotter:"
fi

if (( failures > 0 )); then
    echo "RENDER TEST FAILED: ${failures} assertion(s)"
    exit 1
fi
echo "RENDER TEST PASSED"
