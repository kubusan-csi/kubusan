#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Offline selftest of the release matrix gate of issue #566 ("release
# approval can outpace the recorded compatibility matrix"), implemented
# in release.sh as matrix_gate() and reached through the standalone
# `release.sh --check-matrix VERS PREV_VERS` verdict mode (no worktree
# requirement, no git history, no cluster: the gate is doc-and-version
# arithmetic over docs/1 + docs/12 only).
#
# Cases:
#   a) consistent fake pair, stamp == cut version        -> pass (rule a)
#   b) stamp == predecessor version (< cut)              -> pass (rule b)
#   c) stamp older than the predecessor (the classic v0.17.1-style
#      lag the issue describes)                          -> block, rc 1
#   d) lagging stamp under --dry-run                     -> rc 0, warns
#      "would block" (the CI dry guard stays usable)
#   e) lagging stamp under --matrix-override             -> rc 0, loud WARNING
#   f) prerelease cut (vX.Y.Z-rc1) against the stamp of the same core
#      triple                                            -> pass
#   g) missing stamp line                                -> block, rc 1,
#      hard even under --dry-run (a broken record is no future-date issue)
#   h) docs/12 contradicts docs/1 (snapshots row flipped to supported)
#      -> block rc 1 naming the row, hard even under --dry-run
#   i) docs/1 contradicts docs/12 (Thin Filesystem snapshot cell
#      flipped) -> block rc 1 naming the row
#   j) docs/1 column reorder (Online/Offline header swapped) -> block
#      with the "anchors need updating" report instead of junk compare
#   k) docs/12 header reorder (Thin/Linear columns swapped) -> block
#   l) the REAL repo docs: --check-matrix with stamp-derived versions
#      -> pass (proves docs/1 and docs/12 are consistent today);
#      absurdly high predecessor -> block naming the real stamp.
#
# Locale note (#580 lesson): the gate matches the multi-byte table
# glyphs byte-wise; this selftest pins LC_ALL=C so a comma-decimal or
# otherwise odd runner locale cannot bend any parsing under test, and
# no printf float format is used anywhere on the gate's paths.

[[ "${BASH_SOURCE[0]}" == "${0}" ]] || return 0  # inert when sourced

set -o errexit -o pipefail -o nounset
export LC_ALL=C

script_dir="$(dirname "$(realpath -e "$0")")"
release_sh="$(realpath "${script_dir}/../../release.sh")"
repo_root="$(realpath "${script_dir}/../..")"

workdir="$(mktemp -d "${TMPDIR:-/tmp}/kubusan-release-matrix-test.XXXXXX")"
trap 'rm -rf "${workdir}"' EXIT

pass_count=0
fail_count=0
ok() { : $(( ++pass_count )); printf 'PASS: %s\n' "$1"; }
nok() { : $(( ++fail_count )); printf 'FAIL: %s\n' "$1"; }

# --- fake matrix pair ------------------------------------------------------
# The minimal docs/1 + docs/12 pair that satisfies the gate's anchors
# (header names at the anchored columns) and all sixteen cross-checked
# cells.  The stamp is the caller-supplied STAMP line content.  The
# table rows mirror the real docs, cells and all.
make_pair() { # make_pair DIR STAMP_VERSION_OR_EMPTY
    local dir=$1 stamp=$2
    mkdir -p "${dir}/docs"
    cat > "${dir}/docs/1-getting-started.md" <<'EOF'
Some prose.

| Description         | RWO  | RWX  | ROX     | Online Expand  | Offline Expand | Snapshots/Clonable | Creation by Contents |
| :------------------ | :--- | :--- | :------ | :------ | :------ | :--------- | :---------- |
| LinearLV Block      | Yes  | Yes  | Yes (per-node, since v0.17.0-beta) | No      | Yes     | No         | Yes         |
| LinearLV Filesystem | Yes  | No   | Yes (per-node, since v0.17.0-beta) | No      | Yes     | No         | Planned     |
| ThinLV Block        | Yes  | Yes  | Yes (per-node, since v0.17.0-beta) | Yes     | Yes     | Yes        | Yes         |
| ThinLV Filesystem   | Yes  | No   | Yes (per-node, since v0.17.0-beta) | Yes (ext4/xfs) | Yes (ext4/xfs, completes on next mount) | Yes        | Yes         |
EOF
    {
        printf '## Mode matrix\n\n'
        if test -n "$stamp"; then
            printf 'Today'"'"'s behavior (released %s). "Block" / "Filesystem"\n' "$stamp"
        fi
        printf '\n| Feature | Thin | Linear |\n|---|---|---|\n'
        printf '| `volumeMode: Block` | ✅ | ✅ |\n'
        printf '| VolumeSnapshot | ✅ instant; crash-consistent | ❌ `Unimplemented` |\n'
        printf '| Expansion, online | ✅ while attached | ❌ only while detached |\n'
        printf '| Expansion, offline | ✅ | ✅ (FS grows on next mount) |\n'
        printf '| Read-only access (ROX / `readonly` publish) | ✅ per-node | ✅ per-node |\n'
    } > "${dir}/docs/12-storage-modes.md"
}

# gate_run DIR ARGS...: run the gate verdict mode with DIR as working
# directory; sets gate_rc and captures stdout+stderr in gate_out.
gate_run() {
    local dir=$1
    shift
    gate_rc=0
    gate_out=$( cd "$dir" && bash "$release_sh" "$@" 2>&1 ) || gate_rc=$?
}

# --- a) stamp == cut -> pass -----------------------------------------------
d="${workdir}/a"
make_pair "$d" v0.25.10
gate_run "$d" --check-matrix v0.25.10 v0.25.9
if test "$gate_rc" = 0 && printf '%s' "$gate_out" | grep -q "exactly this release"; then
    ok "a) stamp == cut version passes (rule a)"
else
    nok "a) stamp == cut version must pass: rc=${gate_rc} out=${gate_out}"
fi

# --- b) stamp == predecessor -> pass ----------------------------------------
gate_run "$d" --check-matrix v0.26.0 v0.25.10
if test "$gate_rc" = 0 && printf '%s' "$gate_out" | grep -q "on or after the v0.25.10 release"; then
    ok "b) stamp == predecessor passes (rule b)"
else
    nok "b) stamp == predecessor must pass: rc=${gate_rc} out=${gate_out}"
fi

# --- c) stamp older than predecessor -> block --------------------------------
# The exact shape of issue #566: an eight-releases-old stamp under an
# acceptance-green release.
gate_run "$d" --check-matrix v0.26.0 v0.25.20
if test "$gate_rc" = 1 \
        && printf '%s' "$gate_out" | grep -q "stamped 'released v0.25.10'" \
        && printf '%s' "$gate_out" | grep -q -- "--matrix-override"; then
    ok "c) lagging stamp blocks the regular cut (rc 1, names stamp and the override)"
else
    nok "c) lagging stamp must block: rc=${gate_rc} out=${gate_out}"
fi

# --- d) lagging stamp under --dry-run -> warn, rc 0 --------------------------
gate_run "$d" --dry-run --check-matrix v0.26.0 v0.25.20
if test "$gate_rc" = 0 \
        && printf '%s' "$gate_out" | grep -q "dry run: the release matrix gate would block"; then
    ok "d) lagging stamp warns (rc 0) under --dry-run"
else
    nok "d) lagging stamp must warn without failing under --dry-run: rc=${gate_rc} out=${gate_out}"
fi

# --- e) lagging stamp under --matrix-override -> warn, rc 0 ------------------
gate_run "$d" --matrix-override --check-matrix v0.26.0 v0.25.20
if test "$gate_rc" = 0 \
        && printf '%s' "$gate_out" | grep -q "WARNING — release-matrix override granted"; then
    ok "e) lagging stamp passes loudly under --matrix-override"
else
    nok "e) --matrix-override must pass loudly: rc=${gate_rc} out=${gate_out}"
fi

# --- f) prerelease cut, stamp of the same core triple -> pass ----------------
gate_run "$d" --check-matrix v0.25.10-rc3 v0.25.9
if test "$gate_rc" = 0 && printf '%s' "$gate_out" | grep -q "exactly this release"; then
    ok "f) prerelease cut compares on the X.Y.Z core (v0.25.10-rc3 vs stamp v0.25.10 passes)"
else
    nok "f) prerelease cut must pass on the core triple: rc=${gate_rc} out=${gate_out}"
fi

# --- g) missing stamp -> hard block even under --dry-run ----------------------
d="${workdir}/g"
make_pair "$d" ''
gate_run "$d" --dry-run --check-matrix v0.25.10 v0.25.9
if test "$gate_rc" = 1 && printf '%s' "$gate_out" | grep -q "no parsable"; then
    ok "g) missing stamp blocks with rc 1 even under --dry-run (broken record, not a future date)"
else
    nok "g) missing stamp must hard-block: rc=${gate_rc} out=${gate_out}"
fi

# --- h) docs/12 contradicts docs/1: snapshots row flipped --------------------
d="${workdir}/h"
make_pair "$d" v0.25.10
sed -i 's/^| VolumeSnapshot | .* | ❌ `Unimplemented` |$/| VolumeSnapshot | ✅ instant | ✅ supported |/' \
    "${d}/docs/12-storage-modes.md"
grep -q '✅ supported' "${d}/docs/12-storage-modes.md"  # the flip landed
gate_run "$d" --check-matrix v0.25.10 v0.25.9
if test "$gate_rc" = 1 && printf '%s' "$gate_out" | grep -q "VolumeSnapshot"; then
    ok "h) contradicting docs/12 snapshot row blocks (names the row, docs/1 not blamed)"
else
    nok "h) contradicting docs/12 row must block naming VolumeSnapshot: rc=${gate_rc} out=${gate_out}"
fi
gate_run "$d" --dry-run --check-matrix v0.25.10 v0.25.9
if test "$gate_rc" = 1 && printf '%s' "$gate_out" | grep -q "contradict"; then
    ok "h2) the same contradiction blocks --dry-run too (a doc bug is version-independent)"
else
    nok "h2) contradiction must hard-fail under --dry-run: rc=${gate_rc} out=${gate_out}"
fi

# --- i) docs/1 contradicts docs/12: Thin Filesystem snapshot cell flipped ----
d="${workdir}/i"
make_pair "$d" v0.25.10
sed -i 's/^| ThinLV Filesystem   | Yes  | No   | \(.*\) | Yes (ext4\/xfs) | \(.*\) | Yes        | Yes         |$/| ThinLV Filesystem   | Yes  | No   | \1 | Yes (ext4\/xfs) | \2 | No         | Yes         |/' \
    "${d}/docs/1-getting-started.md"
gate_run "$d" --check-matrix v0.25.10 v0.25.9
if test "$gate_rc" = 1 \
        && printf '%s' "$gate_out" | grep -q "ThinLV Filesystem (docs/1 col 8)"; then
    ok "i) contradicting docs/1 cell blocks and names the docs/1 row + column"
else
    nok "i) contradicting docs/1 cell must block: rc=${gate_rc} out=${gate_out}"
fi

# --- j) docs/1 column reorder -> anchors report, no junk compare -------------
d="${workdir}/j"
make_pair "$d" v0.25.10
sed -i 's/| ROX     | Online Expand  | Offline Expand |/| ROX     | Offline Expand | Online Expand |/' \
    "${d}/docs/1-getting-started.md"
gate_run "$d" --check-matrix v0.25.10 v0.25.9
if test "$gate_rc" = 1 \
        && printf '%s' "$gate_out" | grep -q "anchors need updating" \
        && ! printf '%s' "$gate_out" | grep -q "ThinLV"; then
    ok "j) reordered docs/1 columns fail the anchor check instead of comparing junk"
else
    nok "j) reordered columns must trip the anchors: rc=${gate_rc} out=${gate_out}"
fi

# --- k) docs/12 header reorder -> block --------------------------------------
d="${workdir}/k"
make_pair "$d" v0.25.10
sed -i 's/^| Feature | Thin | Linear |$/| Feature | Linear | Thin |/' \
    "${d}/docs/12-storage-modes.md"
gate_run "$d" --check-matrix v0.25.10 v0.25.9
if test "$gate_rc" = 1 && printf '%s' "$gate_out" | grep -q "not the Thin column"; then
    ok "k) swapped docs/12 column headers block"
else
    nok "k) swapped docs/12 headers must block: rc=${gate_rc} out=${gate_out}"
fi

# --- l) the real repo docs ----------------------------------------------------
# The committed docs/1 + docs/12 pair must be consistent (the gate runs
# from the repo root, real relative paths) and its stamp must be a
# parsable vX.Y.Z.  Deriving the versions from the stamp itself keeps
# this case true across future re-stamps; an absurdly high predecessor
# must then trip the lag report naming the real stamp.
real_stamp=$(grep -oP "Today's behavior \(released \Kv[0-9][0-9A-Za-z.+-]*" \
    "${repo_root}/docs/12-storage-modes.md" | head -1)
test -n "$real_stamp" || nok "l) real docs/12 carries the gate's stamp line (found: '${real_stamp}')"
gate_run "$repo_root" --check-matrix "$real_stamp" "$real_stamp"
if test "$gate_rc" = 0; then
    ok "l) real docs/1 + docs/12 pass the consistency gate (stamp ${real_stamp})"
else
    nok "l) real repo docs must pass the matrix gate: rc=${gate_rc} out=${gate_out}"
fi
gate_run "$repo_root" --check-matrix v99.0.0 v99.1.0
if test "$gate_rc" = 1 && printf '%s' "$gate_out" | grep -qF "stamped 'released ${real_stamp}'"; then
    ok "l2) real docs lag report names the real stamp ${real_stamp}"
else
    nok "l2) real docs lag report must name the stamp: rc=${gate_rc} out=${gate_out}"
fi

# --- verdict ------------------------------------------------------------------
printf '\n%d passed, %d failed\n' "$pass_count" "$fail_count"
test "$fail_count" = 0
