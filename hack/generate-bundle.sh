#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Regenerates the OperatorHub bundle (bundle/), the cluster-scoped extras
# (deploy/operator/extras/) and the operator's embedded operand manifests
# (internal/operator/operands/manifests.yaml) from deploy/kubernetes,
# rendered through the config/operator overlay. See docs/5-operator.md.

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
repo_root="$(realpath -e "${script_dir}/..")"

# No silent defaults for version and image: a bundle built as 0.11.0 or
# :latest because someone forgot to pass them would be published under
# a wrong name.  The Makefile's bundle target always supplies both as
# flags; direct invocations must pass --version/--image or set the
# environment variables below.
version="${BUNDLE_VERSION:-}"
image="${BUNDLE_IMAGE:-}"
min_kube_version="${MIN_KUBE_VERSION:-1.31.0}"
replaces="${BUNDLE_REPLACES:-}"
created_at="${BUNDLE_CREATED_AT:-}"
kubectl="${KUBECTL:-kubectl}"

usage() {
	cat <<EOF
Usage: $(basename "$0") [--version X.Y.Z] [--image REF] [--min-kube-version V] [--replaces CSV-NAME]

--version/--image (or BUNDLE_VERSION/BUNDLE_IMAGE) are required.
Other environment variables: MIN_KUBE_VERSION, BUNDLE_CREATED_AT
(else the current UTC time is used), KUBECTL.
EOF
}

rendered="$(mktemp)"
trap 'rm -f "${rendered}"' EXIT

while [[ $# -gt 0 ]]; do
	case "$1" in
		--version) version="$2"; shift 2 ;;
		--image) image="$2"; shift 2 ;;
		--min-kube-version) min_kube_version="$2"; shift 2 ;;
		--replaces) replaces="$2"; shift 2 ;;
		-h|--help) usage; exit 0 ;;
		*) echo "unknown argument: $1" >&2; usage >&2; exit 2 ;;
	esac
done

if [[ -z "${version}" ]]; then
	echo "ERROR: no version: pass --version or set BUNDLE_VERSION" >&2
	usage >&2
	exit 2
fi
# Prerelease suffixes are valid semver and valid OCI tags (v0.17.0-beta);
# the flip release is a beta, so the tooling must accept them.
if [[ ! "${version}" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
	echo "ERROR: --version must look like X.Y.Z[-prerelease], got '${version}'" >&2
	exit 2
fi
if [[ -z "${image}" ]]; then
	echo "ERROR: no image: pass --image or set BUNDLE_IMAGE" >&2
	usage >&2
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
if [[ -n "${replaces}" ]]; then
	args+=(--replaces "${replaces}")
fi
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

# The operator embeds the operand set (DaemonSets, CSIDriver,
# VolumeSnapshotClass, aggregated view ClusterRole) and reconciles it
# itself, so an OLM install needs no manual extras application
# (internal/operator/operands).  Same render, no image pinning: the
# embedded copy carries the reference pinned in deploy/kubernetes.
python3 "${script_dir}/generate_operands.py" \
	--rendered "${rendered}" \
	--out "${repo_root}/internal/operator/operands/manifests.yaml"
