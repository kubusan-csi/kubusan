#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Offline selftest of the replaces-edge handling of issue #653 ("the
# replaces edge drifts"), implemented in release.sh as
# resolves_replaces_edge()/replaces_decision_report()/
# replaces_drift_report() and reached through the standalone
# `release.sh --check-replaces VERS PREV_VERS` verdict mode (no
# worktree requirement, no git history, no cluster, no network: the
# hub probe is injected through RELEASE_HUB_LISTING_CMD, so no case
# ever touches the real hub repositories).
#
# Cases:
#   a) no --replaces, committed CSV carries the edge -> the edge is
#      inherited (decision line names it verbatim, the flagless-cut
#      strip failure of #653 cannot recur); edge at both heads -> no
#      warning.
#   b) --replaces -> the explicit predecessor edge wins over the
#      committed CSV (override preserved).
#   c) hub channel heads past the edge (the v0.25.13 shape: edge
#      v0.25.10, operatorhub.io at v0.25.12, prod at v0.25.13) ->
#      warning naming the edge, both hub repos and both heads; rc
#      stays 0 (the cut proceeds, the hub PR re-points the edge).
#   d) hub listing unreachable -> "channel head unknown - verify
#      replaces edge manually", rc 0, no abort (the cut runs offline).
#   e) partially reachable (operatorhub.io answers, prod fails) ->
#      the known head is still reported and the unknown one warned;
#      drift of the known hub is still flagged.
#   f) committed CSV without an edge, no --replaces -> no chain, no
#      drift report at all (fresh-install default, no hub probe noise).
#   g) the REAL repo: --check-replaces inherits exactly the value the
#      CI bundle-sync job pins from the committed CSV (proves the
#      awk parse against the real bundle).

[[ "${BASH_SOURCE[0]}" == "${0}" ]] || return 0  # inert when sourced

set -o errexit -o pipefail -o nounset
export LC_ALL=C

script_dir="$(dirname "$(realpath -e "$0")")"
release_sh="$(realpath "${script_dir}/../../release.sh")"
repo_root="$(realpath "${script_dir}/../..")"

workdir="$(mktemp -d "${TMPDIR:-/tmp}/kubusan-release-replaces-test.XXXXXX")"
trap 'rm -rf "${workdir}"' EXIT

pass_count=0
fail_count=0
ok() { : $(( ++pass_count )); printf 'PASS: %s\n' "$1"; }
nok() { : $(( ++fail_count )); printf 'FAIL: %s\n' "$1"; }

# --- fake bundle tree ------------------------------------------------------
# The minimal CSV the checker parses: the gate only reads the
# two-space-indented `replaces:` key under spec (same pattern as
# tests/lib/olm-verify.sh), the rest is realistic filler.
make_tree() { # make_tree DIR EDGE_OR_EMPTY
    local dir=$1 edge=$2
    mkdir -p "${dir}/bundle/manifests"
    {
        printf 'apiVersion: operators.coreos.com/v1alpha1\n'
        printf 'kind: ClusterServiceVersion\n'
        printf 'metadata:\n  name: kubusan-operator.v0.25.12\n'
        printf 'spec:\n'
        test -z "$edge" || printf '  replaces: %s\n' "$edge"
        printf '  displayName: KubuSAN CSI Operator\n  version: 0.25.12\n'
    } > "${dir}/bundle/manifests/kubusan-operator.clusterserviceversion.yaml"
}

# --- injectable hub source --------------------------------------------------
# Stub contract (RELEASE_HUB_LISTING_CMD): receives the repo slug, prints
# the package directory entries one per line.  HUB_STUB_OH / HUB_STUB_PROD
# set the version directory of each hub; HUB_STUB_MODE=fail simulates a
# dead listing for both, partial only lets prod fail while operatorhub.io
# answers.  Nothing here reaches the network.
stub="${workdir}/hub-stub.sh"
cat > "${stub}" <<'EOF'
#!/bin/bash
case "${HUB_STUB_MODE:-ok}" in
    fail) exit 1 ;;
    partial) case $1 in *operators-prod) exit 1 ;; esac ;;
esac
printf 'ci.yaml\n0.25.9\n'
case $1 in
    *operators-prod) printf '%s\n' "${HUB_STUB_PROD:-}" ;;
    *)               printf '%s\n' "${HUB_STUB_OH:-}" ;;
esac
EOF
chmod +x "${stub}"
export RELEASE_HUB_LISTING_CMD="$stub"

# check_run DIR ARGS...: run the verdict mode with DIR as working
# directory; sets check_rc and captures stdout+stderr in check_out.
check_run() {
    local dir=$1
    shift
    check_rc=0
    check_out=$( cd "$dir" && bash "$release_sh" "$@" 2>&1 ) || check_rc=$?
}

# --- a) flagless cut inherits the committed edge -----------------------------
d="${workdir}/a"
make_tree "$d" kubusan-operator.v0.25.10
HUB_STUB_MODE=ok HUB_STUB_OH=0.25.10 HUB_STUB_PROD=0.25.10 \
    check_run "$d" --check-replaces v0.25.13 v0.25.12
if test "$check_rc" = 0 \
        && printf '%s' "$check_out" | grep -q \
            'inheriting replaces=kubusan-operator.v0.25.10 from committed CSV (pass --replaces to override)' \
        && printf '%s' "$check_out" | grep -q 'operatorhub.io (k8s-operatorhub/community-operators): channel head v0.25.10' \
        && printf '%s' "$check_out" | grep -q "edge sits at both hubs' channel heads" \
        && ! printf '%s' "$check_out" | grep -q WARNING; then
    ok "a) flagless cut inherits the committed edge, no warning at the heads"
else
    nok "a) flagless cut must inherit the committed edge: rc=${check_rc} out=${check_out}"
fi

# --- b) --replaces overrides the committed CSV -------------------------------
HUB_STUB_MODE=ok HUB_STUB_OH=0.25.12 HUB_STUB_PROD=0.25.12 \
    check_run "$d" --replaces --check-replaces v0.25.13 v0.25.12
if test "$check_rc" = 0 \
        && printf '%s' "$check_out" | grep -q \
            'with upgrade chain: replaces kubusan-operator.v0.25.12 (explicit --replaces)' \
        && ! printf '%s' "$check_out" | grep -q 'inheriting'; then
    ok "b) --replaces overrides the committed CSV edge"
else
    nok "b) --replaces must override the committed edge: rc=${check_rc} out=${check_out}"
fi

# --- c) channel-head drift (the v0.25.13 shape) ------------------------------
# Edge v0.25.10 baked while operatorhub.io already serves v0.25.12 and
# prod v0.25.13: the 'orange' job would prune the heads, so the cut
# must warn loudly — naming the edge, both hub repos and both heads —
# yet exit 0 (the hub PR re-points the edge, #10388-style).
HUB_STUB_MODE=ok HUB_STUB_OH=0.25.12 HUB_STUB_PROD=0.25.13 \
    check_run "$d" --check-replaces v0.25.13 v0.25.12
if test "$check_rc" = 0 \
        && printf '%s' "$check_out" | grep -q 'replaces edge drift' \
        && printf '%s' "$check_out" | grep -q 'replaces: kubusan-operator.v0.25.10' \
        && printf '%s' "$check_out" | grep -q 'channel head v0.25.12' \
        && printf '%s' "$check_out" | grep -q 'channel head v0.25.13' \
        && printf '%s' "$check_out" | grep -q 'openshift-ecosystem/community-operators-prod' \
        && printf '%s' "$check_out" | grep -q 'community-operators#10388'; then
    ok "c) drift warns with edge + both hub repos + both heads, rc 0"
else
    nok "c) channel-head drift must warn naming heads of both hubs: rc=${check_rc} out=${check_out}"
fi

# --- d) unreachable hubs: warn, never abort -----------------------------------
HUB_STUB_MODE=fail check_run "$d" --check-replaces v0.25.13 v0.25.12
if test "$check_rc" = 0 \
        && printf '%s' "$check_out" | grep -q 'inheriting replaces=kubusan-operator.v0.25.10' \
        && printf '%s' "$check_out" | grep -q 'channel head unknown - verify replaces edge manually'; then
    ok "d) unreachable hub listing warns 'channel head unknown', cut proceeds (rc 0)"
else
    nok "d) failed head lookup must warn without aborting: rc=${check_rc} out=${check_out}"
fi

# --- e) partially reachable: known head still judged --------------------------
HUB_STUB_MODE=partial HUB_STUB_OH=0.25.12 \
    check_run "$d" --check-replaces v0.25.13 v0.25.12
if test "$check_rc" = 0 \
        && printf '%s' "$check_out" | grep -q 'operatorhub.io (k8s-operatorhub/community-operators): channel head v0.25.12' \
        && printf '%s' "$check_out" | grep -q 'prod (redhat-openshift-ecosystem/community-operators-prod): channel head unknown' \
        && printf '%s' "$check_out" | grep -q 'replaces edge drift' \
        && printf '%s' "$check_out" | grep -q 'channel head unknown - verify replaces edge manually'; then
    ok "e) partial reachability: known head judged, unknown warned, rc 0"
else
    nok "e) partial reachability must still judge the known head: rc=${check_rc} out=${check_out}"
fi

# --- f) chainless tree: no edge, no drift report ------------------------------
d="${workdir}/f"
make_tree "$d" ''
HUB_STUB_MODE=ok HUB_STUB_OH=0.25.12 HUB_STUB_PROD=0.25.12 \
    check_run "$d" --check-replaces v0.25.13 v0.25.12
if test "$check_rc" = 0 \
        && printf '%s' "$check_out" | grep -q 'no replaces chain' \
        && printf '%s' "$check_out" | grep -q 'nothing for a hub channel head to drift against' \
        && ! printf '%s' "$check_out" | grep -q 'channel head v'; then
    ok "f) chainless cut reports no chain and probes no hub heads"
else
    nok "f) chainless cut must stay quiet about heads: rc=${check_rc} out=${check_out}"
fi

# --- g) the real committed CSV parses to the CI-pinned edge -------------------
# The CI bundle-sync job pins BUNDLE_REPLACES from the committed CSV
# with PyYAML; the cut inherits the same value through the awk parse.
# (Stub injected with the head equal to the committed edge so this case
# pins the inheritance line, not the drift verdict.)
real_edge=$(awk '/^  replaces: /{print $2; exit}' \
    "${repo_root}/bundle/manifests/kubusan-operator.clusterserviceversion.yaml")
test -n "$real_edge" || nok "g) fixture: committed CSV carries no replaces edge to test against"
real_head=${real_edge#kubusan-operator.}
HUB_STUB_MODE=ok HUB_STUB_OH="${real_head#v}" HUB_STUB_PROD="${real_head#v}" \
    check_run "$repo_root" --check-replaces v99.0.0 v0.25.13
if test "$check_rc" = 0 && printf '%s' "$check_out" | grep -q \
        "inheriting replaces=${real_edge} from committed CSV"; then
    ok "g) real repo: inherited edge equals the committed CSV (${real_edge})"
else
    nok "g) real repo must inherit ${real_edge}: rc=${check_rc} out=${check_out}"
fi

# --- verdict ------------------------------------------------------------------
printf '\n%d passed, %d failed\n' "$pass_count" "$fail_count"
test "$fail_count" = 0
