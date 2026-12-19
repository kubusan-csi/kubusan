#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Single-source-of-truth gate for the operator's embedded console
# dashboard copy (issue #495).  internal/manager/cluster/
# console_dashboard.yaml is what the console dashboard enabler ships
# (go:embed cannot reach ../deploy); it must carry the dashboard
# ConfigMap exactly as the canonical deploy/kubernetes/metrics/
# dashboard.yaml defines it.  Comparison model: the object body - both
# files from their first `apiVersion:` line to EOF - must match byte
# for byte; everything above that line is provenance commentary.
# CI's console-plugin job runs this; `make console-dashboard-check`
# reproduces it locally.
set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$REPO_ROOT"

canonical=deploy/kubernetes/metrics/dashboard.yaml
embedded=internal/manager/cluster/console_dashboard.yaml

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
awk '/^apiVersion:/{f=1} f' "$canonical" > "$tmp/canonical"
awk '/^apiVersion:/{f=1} f' "$embedded" > "$tmp/embedded"

fail() { echo "::error::$1" >&2; exit 1; }

[ -s "$tmp/canonical" ] || fail "$canonical contains no apiVersion: line"
[ -s "$tmp/embedded" ] || fail "$embedded contains no apiVersion: line"

if ! diff -u "$tmp/canonical" "$tmp/embedded"; then
    fail "the operator's embedded console dashboard differs from $canonical"
fi

echo "embedded console dashboard matches $canonical (object body, byte for byte)"
