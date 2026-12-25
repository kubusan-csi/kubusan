#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Reproducibility gate for the checked-in console plugin dist
# (issue #385).  Run from the repository root after building
# consoleplugin/web (npm run build); CI's console-plugin job and
# `make console-plugin-check` use it.
#
# Comparison model (tightened for issue #558): the build must produce
# the committed dist's CONTENT byte for byte.  Exactly one input of
# webpack's output is environment-dependent: the [fullhash]-based
# federation-entry NAME.  Webpack's compilation hash covers module
# identifiers, which carry the absolute build path, so the buildHash
# (and the 20-char short hash it derives: the entry file name
# `plugin-entry.<short>.min.js` and the manifest's loadScripts /
# buildHash fields) differs per checkout location while the emitted
# CONTENT is path-independent (verified by building the same commit
# and lockfile at two independently located clean checkouts - see the
# selftest, hack/test-check-console-plugin-dist.sh).
#
# The normalisation therefore removes ONLY those known generated
# references, by their exact values read from the compared tree's own
# manifest:
#   * the entry file must be named exactly plugin-entry.<buildHash[:20]>.min.js
#     (manifest <-> file coupling, then folded to plugin-entry.norm.js);
#   * the entry's CONTENT has the exact buildHash and short-hash
#     strings replaced (they may be echoed into the container by the
#     webpack runtime) - nothing else;
#   * the manifest keeps every field - version stamp included (the
#     release build stamps it via PLUGIN_VERSION, issue #383 - the
#     gate must see it) - and only drops buildHash and canonicalises
#     the loadScripts file names.
# The previous normalisation was a broad regex (folded EVERY 20+ hex
# or 21+ base64-ish token in the entry), which could mask meaningful
# module changes; the selftest pins both directions: a harmless
# build-location change passes, a meaningful module change, a tampered
# chunk, an injected long token and a version-stamp difference all
# fail.  A manifest whose loadScripts reference is not served fails
# regardless - the normalisation must not hide that.
#
# Usage:
#   check-console-plugin-dist.sh                       # working tree vs git HEAD
#   check-console-plugin-dist.sh --left A --right B    # two built dist dirs (selftest)
set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
DIST=consoleplugin/web/dist

LEFT=""
RIGHT=""
while [ $# -gt 0 ]; do
    case "$1" in
        --left)  LEFT=$2; shift 2 ;;
        --right) RIGHT=$2; shift 2 ;;
        -h|--help) sed -n '2,40p' "${BASH_SOURCE[0]}"; exit 0 ;;
        *) echo "unknown argument: $1" >&2; exit 2 ;;
    esac
done

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

if [ -n "$LEFT" ] || [ -n "$RIGHT" ]; then
    [ -n "$LEFT" ] && [ -n "$RIGHT" ] || {
        echo "error: --left and --right must be given together" >&2; exit 2; }
    committed=$LEFT
    built=$RIGHT
else
    cd "$REPO_ROOT"
    if [ ! -f "$DIST/plugin-manifest.json" ]; then
        echo "error: $DIST has no plugin-manifest.json; build first (make console-plugin)" >&2
        exit 1
    fi
    git archive HEAD "$DIST" | tar -x -C "$tmp"
    committed="$tmp/$DIST"
    # Never normalise the real build tree — the comparison works on copies.
    built="$tmp/built"
    cp -r "$DIST" "$built"
fi

fail() { echo "::error::$1" >&2; exit 1; }

for d in "$committed" "$built"; do
    [ -f "$d/plugin-manifest.json" ] || fail "$d: no plugin-manifest.json"
done

# Self-consistency: in BOTH trees the manifest's loadScripts entries
# must be existing files (this catches a manifest whose entry script
# was swapped out or removed — normalisation must not hide that).
for d in "$committed" "$built"; do
    script=$(jq -r '.loadScripts[]' "$d/plugin-manifest.json")
    [ -n "$script" ] || fail "$d: manifest has no loadScripts"
    for s in $script; do
        [ -f "$d/$s" ] || fail "$d: loadScripts entry $s is not served from dist"
    done
done

# Normalise one tree: derive the known hash references from its own
# manifest, verify the manifest <-> entry-file coupling, fold only
# those.  A manifest without a 40-hex buildHash or an entry file not
# named after it is NOT normalisable and fails.
normalise() {
    local d=$1
    local hash short entries
    hash=$(jq -r '.buildHash' "$d/plugin-manifest.json")
    [[ $hash =~ ^[0-9a-f]{20,}$ ]] || fail "$d: manifest buildHash '$hash' is not a lowercase-hex compilation hash"
    short=${hash:0:20}
    entries=("$d"/plugin-entry.*.min.js)
    [ -e "${entries[0]}" ] || fail "$d: no plugin-entry.*.min.js"
    [ "${#entries[@]}" -eq 1 ] || fail "$d: ${#entries[@]} plugin-entry files, want exactly 1"
    [ "$(basename "${entries[0]}")" = "plugin-entry.$short.min.js" ] || fail \
        "$d: entry file $(basename "${entries[0]}") is not named after the manifest buildHash (plugin-entry.$short.min.js)"
    # Replace only the exact known hash strings; everything else in
    # the entry is compared byte for byte.
    sed -e "s/$hash/HASHFULL/g" -e "s/$short/HASHSHORT/g" "${entries[0]}" \
        > "$d/plugin-entry.norm.js"
    rm "${entries[0]}"
    jq 'del(.buildHash)
        | .loadScripts |= map(sub("^plugin-entry\\.[0-9a-f]{20}\\.min\\.js$"; "plugin-entry.norm.js"))' \
        "$d/plugin-manifest.json" > "$d/manifest.norm.json"
    rm "$d/plugin-manifest.json"
}
normalise "$committed"
normalise "$built"

if ! diff -r "$committed" "$built"; then
    echo "::error::the built console plugin dist differs from the checked-in one" >&2
    echo "fix: run 'make console-plugin' and commit the result" >&2
    exit 1
fi
echo "console plugin dist matches the build (content byte-exact; only the manifest-derived entry hash references normalised)"
