#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Reproducibility gate for the checked-in console plugin dist
# (issue #385).  Run from the repository root after building
# consoleplugin/web (npm run build); CI's console-plugin job and
# `make console-plugin-check` use it.
#
# Comparison model: the build must produce the committed dist's
# CONTENT byte for byte, with one normalisation — webpack's
# [fullhash]-based federation-entry file name (and the manifest's
# loadScripts/buildHash fields built from it) depends on the absolute
# build directory, so those exact hash strings are normalised away
# and compared semantically instead (the entry exists, the manifest
# references it, and the normalised entry CONTENT must match byte for
# byte).  Every other file — all contenthash-named chunks, LICENSE
# files — must match byte for byte.  A tampered or stale dist fails.
set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$REPO_ROOT"

DIST=consoleplugin/web/dist
if [ ! -f "$DIST/plugin-manifest.json" ]; then
    echo "error: $DIST has no plugin-manifest.json; build first (make console-plugin)" >&2
    exit 1
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
git archive HEAD "$DIST" | tar -x -C "$tmp"
committed="$tmp/$DIST"
# Never normalise the real build tree — the comparison works on copies.
built="$tmp/built"
cp -r "$DIST" "$built"

fail() { echo "::error::$1" >&2; exit 1; }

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

# Normalise each tree: entry files folded to plugin-entry.norm.js with
# 20/40-char hex strings replaced; manifest without buildHash /
# loadScripts (kept as structural fields, both self-consistent above).
normalise() {
    local d=$1
    local entries=("$d"/plugin-entry.*.min.js)
    [ -e "${entries[0]}" ] || fail "$d: no plugin-entry.*.min.js"
    for f in "${entries[@]}"; do
        sed -E 's/[0-9a-f]{20,}/HASH/g; s/[0-9A-Za-z_]{21,}/HASHB64/g' "$f" \
            > "$d/plugin-entry.norm.js"
        rm "$f"
    done
    jq 'del(.buildHash, .loadScripts)' "$d/plugin-manifest.json" > "$d/manifest.norm.json"
    rm "$d/plugin-manifest.json"
}
normalise "$committed"
normalise "$built"

if ! diff -r "$committed" "$built"; then
    echo "::error::the built console plugin dist differs from the checked-in one" >&2
    echo "fix: run 'make console-plugin' and commit the result" >&2
    exit 1
fi
echo "console plugin dist matches the build (content-normalised; entry fullhash excluded)"
