#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Regenerates the OperatorHub bundle (bundle/) and the cluster-scoped
# extras (deploy/operator/extras/) from deploy/kubernetes, rendered
# through the config/operator overlay. See docs/5-operator.md.

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
repo_root="$(realpath -e "${script_dir}/..")"

version="${BUNDLE_VERSION:-0.11.0}"
image="${BUNDLE_IMAGE:-ghcr.io/kubesan-csi/kubesan:latest}"
min_kube_version="${MIN_KUBE_VERSION:-1.31.0}"
created_at="${BUNDLE_CREATED_AT:-}"
kubectl="${KUBECTL:-kubectl}"

usage() {
	cat <<EOF
Usage: $(basename "$0") [--version X.Y.Z] [--image REF] [--min-kube-version V]

Environment overrides: BUNDLE_VERSION, BUNDLE_IMAGE, MIN_KUBE_VERSION,
BUNDLE_CREATED_AT (else the current UTC time is used), KUBECTL.
EOF
}

rendered="$(mktemp)"
trap 'rm -f "${rendered}"' EXIT

while [[ $# -gt 0 ]]; do
	case "$1" in
		--version) version="$2"; shift 2 ;;
		--image) image="$2"; shift 2 ;;
		--min-kube-version) min_kube_version="$2"; shift 2 ;;
		-h|--help) usage; exit 0 ;;
		*) echo "unknown argument: $1" >&2; usage >&2; exit 2 ;;
	esac
done

if [[ ! "${version}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
	echo "ERROR: --version must look like X.Y.Z, got '${version}'" >&2
	exit 2
fi

"${kubectl}" kustomize "${repo_root}/config/operator" >"${rendered}"

args=(
	--rendered "${rendered}"
	--bundle-dir "${repo_root}/bundle"
	--extras-dir "${repo_root}/deploy/operator/extras"
	--version "${version}"
	--image "${image}"
	--min-kube-version "${min_kube_version}"
)
if [[ -z "${created_at}" ]]; then
	# Deterministic default: the committer date (releases re-run the
	# generator without producing timestamp churn in git).
	created_at="$(TZ=UTC git -C "${repo_root}" log -1 --format=%cd --date=format-local:%Y-%m-%dT%H:%M:%SZ 2>/dev/null || true)"
fi
if [[ -z "${created_at}" ]]; then
	created_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
fi
args+=(--created-at "${created_at}")

python3 "${script_dir}/generate_bundle.py" "${args[@]}"
