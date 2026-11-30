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
#   4. Build and push the operator bundle image for the new version
#      (this script already regenerated bundle/ and
#      deploy/operator/extras/; the push itself stays manual):
#      build bundle/ as quay.io/kubusan-csi/kubusan-operator-bundle:vX.Y.Z,
#      push it and verify with operator-sdk bundle validate
#      --select-optional name=operatorhub.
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

# Prerelease suffixes (v0.17.0-beta) are valid semver and valid OCI tags.
if ! [[ $VERSION =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
    printf '%b\n' "${RED}${VERSION} is not a vX.Y.Z[-prerelease] version${RESET}" >&2
    exit 1
fi

# sed -i never complains about a pattern that did not match, so every
# edit below is verified after the fact.  require PATTERN FILE fails
# the release when the expected result is absent.
require() {
    local pattern=$1 file=$2
    if ! grep -qE -- "$pattern" "$file"; then
        printf '%b\n' "${RED}release edit failed: '${pattern}' not found in ${file}${RESET}" >&2
        exit 1
    fi
}

printf '%b\n' "${GREEN}Pinning the version in source, manifests and docs${RESET}"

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

# The operator bundle must carry the same version: pin BUNDLE_VERSION
# in the Makefile (it wants the bare X.Y.Z) and regenerate bundle/ and
# deploy/operator/extras/ from the just-pinned manifests.  Pushing the
# built bundle image to quay.io stays a manual step (see the flow
# header).
NUMERIC_VERSION=${VERSION#v}
sed -i "s/^BUNDLE_VERSION ?= .*/BUNDLE_VERSION ?= ${NUMERIC_VERSION}/" Makefile
require "^BUNDLE_VERSION ?[?]= ${NUMERIC_VERSION}$" Makefile

printf '%b\n' "${GREEN}Regenerating the operator bundle for ${VERSION}${RESET}"
make bundle

# The CSV is named for the version; a bundle that did not pick up the
# new version must fail the release right here.
require "name: kubusan-operator.${VERSION}" \
    bundle/manifests/kubusan-operator.clusterserviceversion.yaml

git add internal/common/config/config.go \
    deploy/kubernetes/kustomization.yaml \
    docs/1-getting-started.md \
    Makefile \
    bundle/ \
    deploy/operator/extras/
git commit -s -m "release: ${VERSION}"

printf '%b\n' "${GREEN}Release commit prepared.${RESET}"
echo "Next: PR this branch, merge it, then on main:"
echo "  git tag ${VERSION} && git push <github-remote> ${VERSION}"
echo "and push the operator bundle image for ${VERSION} (see the flow header)."
