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
#      (this script already regenerated bundle/,
#      deploy/operator/extras/ and the operator's embedded operand
#      manifests; the push itself stays manual):
#      build bundle/ as quay.io/kubusan-csi/kubusan-operator-bundle:vX.Y.Z,
#      push it and verify with operator-sdk bundle validate
#      --select-optional name=operatorhub.
#   5. OLM upgrade path (issue #226): the first listed version ships
#      without replaces/skipRange.  Pass --replaces to this script to
#      cut the release with spec.replaces: kubusan-operator.vPREV baked
#      into the CSV - what self-hosted catalogs (docs/1 flow) and the
#      community-operators copy (docs/6-public-migration.md Step 4)
#      both need to resolve vN -> vN+1.  Without the flag the CSV
#      carries no chain, which is correct for fresh installs from
#      single-version catalogs.
#
# --dry-run performs every step of a real release - all edits, make
# generate, make bundle, every verification - but commits nothing: it
# restores the worktree on exit (trap, also on failure) and exits 1 on
# the first finding.  The CI "release.sh dry-run" job uses it as a
# guard; nothing it does pushes, tags or touches a registry.
#
# Acceptance gate (KSA-22, issue #324): the regular cut refuses to
# proceed unless docs/10-test-status.md records a full-suite lab
# acceptance for exactly the cut image (or an acceptance run dated
# on/after the previous release's commit) - see acceptance_gate().
# --acceptance-override approves an exception with a loud warning;
# --dry-run evaluates the gate and reports its verdict, but never
# fails on it (the CI dry guard runs for versions whose acceptance
# round necessarily lies in the future).
#
# Version references the script bumps: the image pins in
# deploy/kubernetes and deploy/kubernetes/preflight, the Makefile's
# BUNDLE_VERSION, the install URLs and the current-version prose in
# README.md ("current line" banner) and in docs/1-getting-started.md
# (install URLs, tag pins, CSV name) and docs/5-operator.md.  What it does NOT
# touch: historical statements (CHANGELOG, "since v..." sentences) and
# docs/6-public-migration.md (its pins document the one-time public
# flip); review those two kinds of mentions manually in the release
# PR, together with the beta wording around the README banner.
#
# The release tag must point at a commit whose manifests already pin
# the release image (newTag: vX.Y.Z), so kubectl apply -k ...?ref=vX.Y.Z
# installs exactly that release.  The tree KEEPS the pin - the next
# release bumps it again.  (An earlier flow reverted the manifests to
# ':latest' before tagging, which made the release manifests pull a
# rolling tag; don't reintroduce that.)

set -euo pipefail

GREEN='\033[0;32m'
YELLOW='\033[0;33m'
RED='\033[0;31m'
RESET='\033[0m'

DRY_RUN=0
REPLACES=0
ACCEPTANCE_OVERRIDE=0
while test $# -gt 0; do
    case "$1" in
        --dry-run) DRY_RUN=1; shift ;;
        --replaces) REPLACES=1; shift ;;
        --acceptance-override) ACCEPTANCE_OVERRIDE=1; shift ;;
        *) break ;;
    esac
done

if test $# != 2; then
    echo "Usage: $0 [--dry-run] [--replaces] [--acceptance-override] VERS PREV_VERS" >&2
    exit 1
fi
VERSION=$1
PREV_VERSION=$2

# --replaces writes spec.replaces: kubusan-operator.PREV_VERSION into the
# CSV (the OLM upgrade chain, issue #226).  Opt-in by design: the default
# empty chain keeps fresh installs from single-version catalogs working
# (a replaces target the catalog lacks fails resolution).  Cut with
# --replaces when the release must be upgradeable from PREV_VERSION in
# catalogs that carry both (self-hosted index, community-operators).

# Prerelease suffixes (v0.17.0-beta) are valid semver and valid OCI tags.
if ! [[ $VERSION =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
    printf '%b\n' "${RED}${VERSION} is not a vX.Y.Z[-prerelease] version${RESET}" >&2
    exit 1
fi

# fail RED_MSG prints to stderr and exits 1 (via require/require_version
# semantics: the first finding is a failed release).
fail() {
    printf '%b\n' "${RED}$1${RESET}" >&2
    exit 1
}

# sed -i never complains about a pattern that did not match, so every
# edit below is verified after the fact.  require PATTERN FILE fails
# the release when the expected result is absent.
require() {
    local pattern=$1 file=$2
    if ! grep -qE -- "$pattern" "$file"; then
        fail "release edit failed: '${pattern}' not found in ${file}"
    fi
}

# require_current VERSION CONTEXT: reads the version tokens found for
# CONTEXT (one per line, from `grep -ohP ... | require_current ...`).
# There must be at least one, and all must be exactly the release
# version.  This catches both failure directions: an edit that never
# happened, and a reference the bump missed (grep prefixes alone would
# not: "v0.17.0" is a prefix of "v0.17.0-beta").
require_current() {
    local vers=$1 context=$2 tokens stale
    tokens=$(sort -u)
    if test -z "$tokens"; then
        fail "release edit failed: no version reference found for ${context}"
    fi
    stale=$(printf '%s\n' "$tokens" | grep -vxF -- "$vers" || true)
    if test -n "$stale"; then
        fail "stale version references for ${context}: $(echo "$stale" | tr '\n' ' ')"
    fi
}

# acceptance_gate implements the KSA-22 release gate (issue #324): a
# release must be backed by lab acceptance evidence, not just the
# green unit/envtest CI.  docs/10-test-status.md is the acceptance
# record: each full-suite run appends a "Latest full acceptance"
# section whose heading names the run date(s) and the tested image,
# e.g. "## Latest full acceptance — ... (2026-12-05/06, image
# v0.17.0-rc1)".  The gate PASSES when any such entry either
#   a) names exactly the image being cut ("image ${VERSION}"), or
#   b) carries an ISO date >= the date of the last "release:
#      ${PREV_VERSION}" commit — a run that fresh provably covers
#      every commit the predecessor release already shipped.
# Headings marked PENDING are planned rounds (docs/10 keeps one open
# per upcoming release), not evidence, and are skipped.  For ranges
# like "2026-12-05/06" the last full ISO date counts (here: 12-05,
# the conservative end).
#
# Failure policy:
#   regular cut  — no passing entry fails the release, listing the
#     inspected entries.  --acceptance-override downgrades that to a
#     loud WARNING for explicitly approved exceptions (the release PR
#     carries the approval); it is never a silent pass.
#   --dry-run    — the check runs and always prints its verdict, but
#     a miss warns instead of failing: the CI "release.sh dry-run"
#     job exercises this script for versions whose acceptance round
#     necessarily lies in the future, so a hard failure there would
#     make the guard useless.  The warning is the heads-up that the
#     real cut needs evidence or --acceptance-override.
acceptance_gate() {
    local doc=docs/10-test-status.md
    local prev_cut line img date entries='' why detail

    if ! test -f "$doc"; then
        why="${doc} not found — it is the gate's input."
    else
        # Baseline for rule b: the predecessor's release commit (this
        # script writes exactly "release: vX.Y.Z").  Not in history →
        # rule b cannot pass; rule a still can.
        prev_cut=$(git log --grep="^release: ${PREV_VERSION}\$" \
            --date=short --format=%cd -1 || true)
        while IFS= read -r line; do
            case $line in
                *PENDING*) continue ;;
            esac
            entries+="    ${line#'## '}"$'\n'
            img=$(printf '%s\n' "$line" \
                | grep -oP '(?<=image )v[0-9][0-9A-Za-z.+-]*' | head -1 || true)
            date=$(printf '%s\n' "$line" \
                | grep -oE '[0-9]{4}-[0-9]{2}-[0-9]{2}' | tail -1 || true)
            if test "$img" = "$VERSION"; then
                printf '%b\n' "${GREEN}Acceptance gate: ${doc} records a full acceptance for image ${img}, exactly this release.${RESET}"
                return 0
            fi
            # ISO dates compare chronologically as strings.
            if test -n "$date" && test -n "$prev_cut" \
                    && [[ ! $date < $prev_cut ]]; then
                printf '%b\n' "${GREEN}Acceptance gate: ${doc} records an acceptance run of ${date}, on or after the ${PREV_VERSION} release commit (${prev_cut}).${RESET}"
                return 0
            fi
        done < <(grep -E '^## .*Latest full acceptance' "$doc" || true)
        why="no passing \"Latest full acceptance\" evidence for ${VERSION} in ${doc}."
    fi

    detail="acceptance gate (KSA-22, issue #324): ${why}
  The gate wants either
    - a non-PENDING 'Latest full acceptance' entry naming 'image ${VERSION}', or
    - such an entry dated on/after the ${PREV_VERSION} release commit"
    detail+=" (${prev_cut:-that release commit is not in this history}).
"
    if test -n "$entries"; then
        detail+="  Entries inspected, none passing:
${entries}"
    elif test -f "$doc"; then
        detail+='  No non-PENDING "Latest full acceptance" entry found.
'
    fi
    detail+='Record the acceptance in docs/10-test-status.md, or cut with
--acceptance-override for an explicitly approved exception.'

    if test "$ACCEPTANCE_OVERRIDE" = 1; then
        printf '%b\n' "${YELLOW}WARNING — acceptance override granted (KSA-22):${RESET}
${detail}"
    elif test "$DRY_RUN" = 1; then
        printf '%b\n' "${YELLOW}dry run: the acceptance gate would block this cut:${RESET}
${detail}"
    else
        fail "$detail"
    fi
}

# Both modes require a pristine tree: every edit is verified after the
# fact, the release commit must carry exactly the release edits, and
# --dry-run's cleanup must be able to tell generator output from
# somebody's work in progress.
if ! git diff --quiet || ! git diff --cached --quiet \
        || test -n "$(git ls-files --others --exclude-standard)"; then
    fail "worktree is not clean (modified or untracked files); commit or stash first"
fi

# The acceptance gate reads the committed tree; run it before any
# release edit (and before the dry-run trap is armed) so a blocked
# cut leaves the worktree untouched.
acceptance_gate

if test "$DRY_RUN" = 1; then
    # Leave nothing behind on any exit path, including the require
    # failures: revert tracked edits, remove generator output that did
    # not exist before.  bash keeps the original exit status.
    dry_run_cleanup() {
        git checkout -- . 2>/dev/null || true
        git clean -fdq -- api bundle config deploy internal 2>/dev/null || true
        printf '%b\n' "${YELLOW}dry run: worktree restored, nothing committed${RESET}"
    }
    trap dry_run_cleanup EXIT
fi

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

# The standalone preflight pins the same image (it runs driver binaries).
sed -i "s/newTag: .*/newTag: ${VERSION}/" deploy/kubernetes/preflight/kustomization.yaml
require "newTag: ${VERSION}\$" deploy/kubernetes/preflight/kustomization.yaml

# Getting-started install commands must reference the new tag.  The
# URLs look like github.com/kubusan-csi/kubusan//deploy/<dir>?ref=vX.Y.Z
# and live in docs/1 Step 1B (the README quick starts were folded into
# the linear guide), quoted inside the console fences (an unquoted "?"
# is a zsh glob - keep the quoting, CI's release.sh dry-run job checks
# this script against it).
sed -i -E "s#(kubusan-csi/kubusan//deploy/(openshift|kubernetes)\?ref=)v[0-9][^\"' )]*#\1${VERSION}#g" \
    docs/1-getting-started.md
require "kubusan//deploy/openshift[?]ref=${VERSION}\"" docs/1-getting-started.md
require "kubusan//deploy/kubernetes[?]ref=${VERSION}\"" docs/1-getting-started.md
grep -ohP 'kubusan//deploy/(?:openshift|kubernetes)\?ref=\K[^"[:space:]]+' docs/1-getting-started.md \
    | require_current "$VERSION" 'docs/1 Step 1B refs'

# Current-version prose and YAML in the docs: the README banner and
# quick-start note, the backticked release *tag*, the operand image
# references and the CSV names.  Historical "since v..." sentences
# carry no prefix these patterns match and stay untouched.
sed -i -E "s/^> \*\*v[0-9][^*]*\*\*/> **${VERSION}**/" README.md
require "\*\*${VERSION}\*\*" README.md
sed -i -E "s/\`v[0-9][0-9A-Za-z.+-]*\` tag/\`${VERSION}\` tag/g" \
    README.md docs/1-getting-started.md
grep -ohP '`\Kv[0-9][0-9A-Za-z.+-]*(?=` tag)' README.md docs/1-getting-started.md \
    | require_current "$VERSION" 'README/docs release-tag references'
sed -i "s|ghcr\.io/kubusan-csi/kubusan:v[^\`\"' ()<]*|ghcr.io/kubusan-csi/kubusan:${VERSION}|g" \
    README.md docs/1-getting-started.md docs/5-operator.md
grep -ohP 'ghcr\.io/kubusan-csi/kubusan:\Kv[^`"[:space:])<]+' \
    README.md docs/1-getting-started.md docs/5-operator.md \
    | require_current "$VERSION" 'operand image references'
# (docs/1 joined the file list: the Step 1A Subscription YAML carries
# startingCSV since the install flow was linearized.)
sed -i "s|kubusan-operator\.v[^\`\"' ()<]*|kubusan-operator.${VERSION}|g" \
    README.md docs/1-getting-started.md docs/5-operator.md
grep -ohP 'kubusan-operator\.\Kv[^`"[:space:])<]+' README.md docs/1-getting-started.md docs/5-operator.md \
    | require_current "$VERSION" 'CSV name references'

# Step 1A's Quay bundle pull (digest verification) and the catalog
# index tag in docs/1 are current-version references too - they
# arrived with the linearized guide and must follow each release.
# (docs/6 keeps its bundle pins: they document the one-time public
# flip and stay historical by design.)
sed -i "s|kubusan-operator-bundle:v[^\`\"' ()<]*|kubusan-operator-bundle:${VERSION}|g" \
    docs/1-getting-started.md
grep -ohP 'kubusan-operator-bundle:\Kv[^`"[:space:])<]+' docs/1-getting-started.md \
    | require_current "$VERSION" 'Step 1A bundle image references'
sed -i "s|kubusan-catalog-index:v[^\`\"' ()<]*|kubusan-catalog-index:${VERSION}|g" \
    docs/1-getting-started.md
grep -ohP 'kubusan-catalog-index:\Kv[^`"[:space:])<]+' docs/1-getting-started.md \
    | require_current "$VERSION" 'Step 1A catalog index tag references'

# The operator bundle must carry the same version: pin BUNDLE_VERSION
# in the Makefile (it wants the bare X.Y.Z) and regenerate from the
# just-pinned manifests.  Pushing the built bundle image to quay.io
# stays a manual step (see the flow header).
NUMERIC_VERSION=${VERSION#v}
sed -i "s/^BUNDLE_VERSION ?= .*/BUNDLE_VERSION ?= ${NUMERIC_VERSION}/" Makefile
require "^BUNDLE_VERSION ?[?]= ${NUMERIC_VERSION}$" Makefile

# Regenerate from markers/RBAC first (CRDs under deploy/kubernetes/crd,
# roles under deploy/kubernetes/rbac, zz_generated.deepcopy.go), then
# the bundle, the extras and the embedded operand manifests from the
# regenerated + pinned manifests.  Without make generate a marker that
# landed after the last generate run would ship one release late, and
# without these steps the CI "Bundle, extras and embedded operands in
# sync" job fails on the release merge.
printf '%b\n' "${GREEN}Regenerating derived files and the operator bundle for ${VERSION}${RESET}"
make generate
if test "$REPLACES" = 1; then
    printf '%b\n' "${GREEN}with upgrade chain: replaces kubusan-operator.${PREV_VERSION}${RESET}"
    make bundle BUNDLE_REPLACES="kubusan-operator.${PREV_VERSION}"
else
    make bundle
fi

# The CSV is named for the version; a bundle that did not pick up the
# new version must fail the release right here.
require "name: kubusan-operator.${VERSION}" \
    bundle/manifests/kubusan-operator.clusterserviceversion.yaml

if test "$REPLACES" = 1; then
    require "replaces: kubusan-operator.${PREV_VERSION}" \
        bundle/manifests/kubusan-operator.clusterserviceversion.yaml
fi

if test "$DRY_RUN" = 1; then
    printf '%b\n' "${GREEN}Dry run passed: every edit landed, every check matched, generators ran clean.${RESET}"
    git status --short
    exit 0
fi

git add internal/common/config/config.go \
    deploy/kubernetes/kustomization.yaml \
    deploy/kubernetes/preflight/kustomization.yaml \
    README.md docs/1-getting-started.md docs/5-operator.md \
    Makefile \
    api/ deploy/kubernetes/crd/ deploy/kubernetes/rbac/ \
    bundle/ deploy/operator/extras/ \
    internal/operator/operands/manifests.yaml
git commit -s -m "release: ${VERSION}"

printf '%b\n' "${GREEN}Release commit prepared.${RESET}"
echo "Next: PR this branch, merge it, then on main:"
echo "  git tag ${VERSION} && git push <github-remote> ${VERSION}"
echo "and push the operator bundle image for ${VERSION} (see the flow header)."
printf '%b\n' "${YELLOW}Manual review in the release PR:${RESET}"
echo "  - README banner: the wording around **${VERSION}** (pre-release phrasing) must fit this release."
echo "  - OLM upgrade path: ${YELLOW}if this cut did not use --replaces${RESET}, set"
echo "    spec.replaces: kubusan-operator.${PREV_VERSION} (or a skipRange) in the"
echo "    community-operators CSV copy before opening that PR"
echo "    (docs/6-public-migration.md Step 4)."
echo "  - OLM containerImage: the community-operators CSV copy must set containerImage"
echo "    to the Quay BUNDLE image (docs/6-public-migration.md Step 4). 'make bundle'"
echo "    pins the OPERAND image in this repo's CSV, so the two copies diverge by"
echo "    design — the repo copy can never carry the bundle ref."
