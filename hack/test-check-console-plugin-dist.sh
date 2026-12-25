#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Selftest for hack/check-console-plugin-dist.sh (issue #558): the
# reproducibility gate must distinguish
#
#   * a harmless BUILD-LOCATION change (webpack's compilation hash
#     covers absolute module paths) -> must PASS,
#   * a MEANINGFUL module change (source edit -> different chunk
#     names/content) -> must FAIL,
#   * a tampered chunk file -> must FAIL,
#   * a change hidden behind the old broad hex/base64 regex (an
#     injected long opaque token in the federation entry) -> must
#     FAIL under the exact-value normalisation,
#   * the release VERSION stamp (PLUGIN_VERSION, issue #383) -> is
#     kept, visible in the manifest, and must not be normalised away:
#     a stamped dist differs from an unstamped one -> must FAIL.
#
# Reproduction method (issue #558 acceptance): same commit, same
# lockfile-resolved node_modules (linked, not re-installed - npm ci
# determinism is CI's job), independently located clean copies at two
# path depths, production build per copy.
#
# Run: bash hack/test-check-console-plugin-dist.sh
# Needs: node >= 22.18, and consoleplugin/web/node_modules already
# installed (make console-plugin or npm ci did that).
set -uo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
SRC="$REPO_ROOT/consoleplugin/web"
CHECK="$REPO_ROOT/hack/check-console-plugin-dist.sh"

[ -d "$SRC/node_modules" ] || {
    echo "SKIP: $SRC/node_modules is absent; run 'npm ci' in consoleplugin/web first" >&2
    exit 0
}

TMP=$(mktemp -d -p "$SRC" -t .selftest-XXXXXX)   # same filesystem as
# node_modules, so the hardlinked copies below work; the directory is
# untracked and removed on exit (nothing here scans untracked trees:
# go:embed names web/dist explicitly, the checker compares given dirs
# or git HEAD).
trap 'rm -rf "$TMP"' EXIT

command -v jq >/dev/null || { echo "SKIP: jq is required" >&2; exit 0; }

pass=0 fail=0
ok()   { echo "ok   - $1"; pass=$((pass + 1)); }
bad()  { echo "FAIL - $1"; fail=$((fail + 1)); }

# expect_check PASS|FAIL <case label> -- left right
expect_check() {
    local want=$1 label=$2; shift 3   # drop want/label, and the -- separator
    if "$CHECK" --left "$1" --right "$2" >/dev/null 2>&1; then
        if [ "$want" = PASS ]; then ok "$label"; else bad "$label (expected FAIL, checker passed)"; fi
    else
        if [ "$want" = FAIL ]; then ok "$label"; else bad "$label (expected PASS, checker failed)"; fi
    fi
}

# A pristine build tree: sources copied, node_modules HARDLINKED -
# a real checkout's byte-equal twin without the 400 MB copy.  (A
# SYMLINKED node_modules is NOT equivalent: webpack resolves through
# links and the build then behaves differently, which is exactly the
# kind of build-context sensitivity issue #558 is about.  Falls back
# to a full copy if the filesystem refuses hardlinks.)
fresh_copy() {
    local dest=$1
    mkdir -p "$dest"
    local f
    for f in package.json package-lock.json tsconfig.json webpack.config.ts \
             console-extensions.json src; do
        cp -r "$SRC/$f" "$dest/"
    done
    cp -al "$SRC/node_modules" "$dest/node_modules" 2>/dev/null \
        || cp -a "$SRC/node_modules" "$dest/node_modules"
}

# A fresh V8 compile-cache directory per build: the shared default
# cache (/tmp/node-compile-cache on this distro) proved to serve
# stale bytecode across locations - reproduced as
# V8 Deserializer "unreachable code" crashes when building the same
# sources at new paths.  Fresh per-build caches make the selftest -
# and the gate's reproducibility claim - independent of that machine
# state.  One retry (fresh cache directory again) absorbs the
# residual intermittent V8 crash observed with node 22 + ts-node at
# first-touch locations: a real build failure crashes twice in a row,
# flaky bytecode deserialization does not.
build() { # build <name> <web-dir> [extra env assignments...]
    local name=$1 dir=$2; shift 2
    local attempt
    for attempt in 1 2; do
        ( cd "$dir" && rm -rf dist && env NODE_ENV=production \
            NODE_COMPILE_CACHE="$TMP/ncc-$name-$attempt" "$@" \
            node -r ts-node/register ./node_modules/webpack/bin/webpack.js ) \
            >"$TMP/build-$name-$attempt.log" 2>&1 && return 0
    done
    return 1
}

echo "== building baseline copies at two independent locations"
A="$TMP/loc-a/web"                    # shallow-ish
B="$TMP/loc-b/x/y/z/deep/web"         # three levels deeper
fresh_copy "$A"
fresh_copy "$B"
if build a "$A" && build b "$B"; then
    ok "both baseline builds succeeded"
else
    bad "baseline build failed"
    tail -5 "$TMP"/build-*.log | sed 's/^/    /'
    echo "PASS=$pass FAIL=$fail"
    exit 1
fi

# 1. Harmless build-location change: two independently located builds
#    of the same sources must match after normalisation.
expect_check PASS "build-location change normalises (independent checkouts match)" -- "$A/dist" "$B/dist"

# 2. Meaningful module change: an edited source must be detectable.
#    src/lib/inventory.ts is imported by the exposed modules, so an
#    edit there lands in a hashed chunk.
C="$TMP/edited/web"
fresh_copy "$C"
echo "export const TAMPERED_BY_SELFTEST = 'meaningful module change';" \
    >> "$C/src/lib/inventory.ts"
build edited "$C"
# Guard: a missing dist would make the expected FAIL pass for the
# wrong reason.
[ -f "$C/dist/plugin-manifest.json" ] \
    || bad "edited build produced no dist (test would prove nothing)"
expect_check FAIL "meaningful module change is detected" -- "$A/dist" "$C/dist"

# 3. Tampered chunk: byte flip in one contenthash-named chunk copy
#    must be caught (contenthash name no longer matches the content).
T="$TMP/tampered-dist"
cp -r "$B/dist" "$T"
victim=("$T/"[0-9]*-chunk-*.min.js)
printf 'X' | dd of="${victim[0]}" bs=1 seek=100 conv=notrunc status=none
expect_check FAIL "tampered chunk is caught" -- "$A/dist" "$T"

# 4. Old-regex regression: the former broad normalisation folded every
#    20+ hex / 21+ base64-ish token in the entry file, masking an
#    injected opaque token.  Under the exact-value normalisation the
#    same injection must fail.
I="$TMP/injected-dist"
cp -r "$B/dist" "$I"
inj=("$I"/plugin-entry.*.min.js)
printf '%s' 'var ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789=1;' >> "${inj[0]}"
expect_check FAIL "long opaque token in the entry is NOT folded away (old broad-regex regression)" -- "$A/dist" "$I"

# 5. Release version stamp is kept and compared (issue #383).
build stamped "$B" PLUGIN_VERSION=9.9.9-selftest
stamp=$(jq -r '.version' "$B/dist/plugin-manifest.json")
if [ "$stamp" = "9.9.9-selftest" ]; then
    ok "PLUGIN_VERSION stamp lands in the manifest"
else
    bad "PLUGIN_VERSION stamp missing (version=$stamp)"
fi
expect_check FAIL "stamped build differs from unstamped (stamp not normalised away)" -- "$A/dist" "$B/dist"

# 6. Structural self-consistency survives normalisation: renaming the
#    served entry without updating the manifest fails.
R="$TMP/broken-dist"
cp -r "$B/dist" "$R"
mv "$R/"plugin-entry.*.min.js "$R/renamed-entry.js"
expect_check FAIL "manifest loadScripts must point at a served file" -- "$A/dist" "$R"

echo
echo "PASS=$pass FAIL=$fail"
[ "$fail" -eq 0 ]
