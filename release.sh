#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Prepare the release commit for a version.  Run it on a release
# branch cut from main (e.g. release/0.17.0), then open a PR and
# merge it.  Publishing itself is CI's job: pushing a v* tag runs
# .github/workflows/release.yml, which builds the driver image for
# ghcr.io and creates the GitHub release.
#
# Full release flow:
#   1. git switch -c release/X.Y.Z origin/main
#      ./release.sh v0.17.0 v0.16.0        # this script
#   2. Open a PR for the release branch; CI must be green; merge it.
#   3. Tag the merge commit on main and push the tag; release.yml
#      publishes the image and the GitHub release:
#        git tag vX.Y.Z && git push <github-remote> vX.Y.Z
#   4. Regenerate and push the operator bundle for the new version
#      (make bundle && make bundle-validate), then push
#      quay.io/kubusan-csi/kubusan-operator-bundle:vX.Y.Z and verify
#      with operator-sdk bundle validate --select-optional
#      name=operatorhub.
#
# The release tag must point at a commit whose manifests already pin
# the release image (newTag: vX.Y.Z), so kubectl apply -k ...?ref=vX.Y.Z
# installs exactly that release.  The tree KEEPS the pin - the next
# release bumps it again.  (An earlier flow reverted the manifests to
# ':latest' before tagging, which made the release manifests pull a
# rolling tag; don't reintroduce that.)

set -euo pipefail

GREEN='\033[0;32m'
RED='\033[0;31m'
RESET='\033[0m'

if test $# != 2; then
    echo "Usage: $0 VERS PREV_VERS" >&2
    exit 1
fi
VERSION=$1
PREV_VERSION=$2

if ! [[ $VERSION =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    echo "${RED}${VERSION} is not a vX.Y.Z version${RESET}" >&2
    exit 1
fi

# sed -i never complains about a pattern that did not match, so every
# edit below is verified after the fact.  require PATTERN FILE fails
# the release when the expected result is absent.
require() {
    local pattern=$1 file=$2
    if ! grep -qE -- "$pattern" "$file"; then
        echo "${RED}release edit failed: '${pattern}' not found in ${file}${RESET}" >&2
        exit 1
    fi
}

printf "${GREEN}Pinning the version in source, manifests and docs${RESET}\n"

# Version the driver reports itself with (CSI GetPluginInfo.VendorVersion).
sed -i "s/Version         = \"[^\"]*\"/Version         = \"${VERSION}\"/" \
    internal/common/config/config.go
require "Version         = \"${VERSION}\"" internal/common/config/config.go

# Default kustomize install: pin the released image, not a rolling tag.
sed -i "s/newTag: .*/newTag: ${VERSION}/" deploy/kubernetes/kustomization.yaml
require "newTag: ${VERSION}\$" deploy/kubernetes/kustomization.yaml
sed -i "s/app.kubernetes.io\/version: .*/app.kubernetes.io\/version: ${VERSION}/" \
    deploy/kubernetes/kustomization.yaml
require "app.kubernetes.io/version: ${VERSION}\$" deploy/kubernetes/kustomization.yaml

# Getting-started install commands must reference the new tag.  The
# URLs look like github.com/kubusan-csi/kubusan//deploy/<dir>?ref=vX.Y.Z
# - keep this pattern in sync with docs/1-getting-started.md.
sed -i -E "s|(kubusan-csi/kubusan//deploy/(openshift\|kubernetes)\?ref=)v[0-9][^ )]*|\1${VERSION}|g" \
    docs/1-getting-started.md
require "deploy/openshift\?ref=${VERSION}" docs/1-getting-started.md
require "deploy/kubernetes\?ref=${VERSION}" docs/1-getting-started.md

git add internal/common/config/config.go \
    deploy/kubernetes/kustomization.yaml \
    docs/1-getting-started.md
git commit -s -m "release: ${VERSION}"

printf "${GREEN}Release commit prepared.${RESET}\n"
echo "Next: PR this branch, merge it, then on main:"
echo "  git tag ${VERSION} && git push <github-remote> ${VERSION}"
echo "and rebuild/push the operator bundle for ${VERSION} (see the flow header)."
