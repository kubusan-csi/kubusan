#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Regenerates the operand manifests the operator embeds and applies by
# itself (internal/operator/operands/manifests.yaml) from deploy/kubernetes,
# rendered through the config/operator overlay.  Same render as
# hack/generate-bundle.sh, so a single kubectl invocation feeds both
# generators.  See docs/5-operator.md.

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
repo_root="$(realpath -e "${script_dir}/..")"

kubectl="${KUBECTL:-kubectl}"
out="${1:-${repo_root}/internal/operator/operands/manifests.yaml}"

"${kubectl}" kustomize "${repo_root}/config/operator" \
	| python3 "${script_dir}/generate_operands.py" --out "${out}"
