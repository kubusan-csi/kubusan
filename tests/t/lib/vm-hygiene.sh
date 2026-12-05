# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
#
# vm-hygiene.sh — shared v0.17 bookkeeping probes for the RWX migration
# tests. Sourced by vm-migration-zero-eio.sh and
# vm-migration-trio-integrity.sh, which used to carry these four helpers
# as pairwise copies. The copies had already diverged:
#
#   * volume_attached_nodes: the newline-terminator fix (unterminated
#     jsonpath outputs concatenate into one line when the caller pipes
#     several calls through sort -u) existed only in the trio copy.
#   * export_clean: identical logic; the zero-eio twin was bound to that
#     test's globals (pv, node_before, node_after), the trio twin took
#     parameters.
#
# Resolution: the trio variants win throughout -- they carry the fixed
# newline contract and stay free of per-test globals. Success semantics
# are unchanged in both tests. Callers need tests/kubevirt/lib.sh
# (ksan-node-dm-lines), which tests/run.sh sources for every run.

# Usage: list_has <needle> <space-separated-haystack>
# Element-wise membership (never substring semantics).
list_has() {
    local needle=$1 word
    for word in ${2}; do
        [[ "${word}" == "${needle}" ]] && return 0
    done
    return 1
}
export -f list_has

# Usage: volume_attached_nodes <volume-name>
# The Volume CR's status.attachedToNodes as space-separated names
# (jsonpath renders the JSON array without spaces -- strip and split;
# a raw substring match like ' <node> ' can never hit because the
# single-element case renders as '["node"]').
volume_attached_nodes() {
    kubectl get --namespace kubusan-system volume "$1" -o jsonpath='{.status.attachedToNodes}' 2> /dev/null |
        tr -d '[]"' | tr ',' ' '
    # jsonpath and tr emit no trailing newline: callers spread this helper
    # over several volumes through sort -u, and the unterminated outputs
    # concatenated into ONE line (always "1 distinct") -- a perfectly
    # spread trio failed. Terminate each call (same newline-record
    # contract as the ksan-vm-* helpers in tests/kubevirt/lib.sh).
    echo
}
export -f volume_attached_nodes

# Usage: export_clean <volume> <old-node> <new-node>
# The NbdExport must leave the source: gone (single consumer, no remote
# client needed), or serving from the new node without the old one as
# client.
export_clean() {
    local name host clients
    name="$( kubectl get --namespace kubusan-system volume "$1" -o jsonpath='{.status.nbdExport}' 2> /dev/null || true )"
    [[ -z "${name}" ]] && return 0
    host="$( kubectl get --namespace kubusan-system nbdexport "${name}" -o jsonpath='{.spec.host}' 2> /dev/null )" || return 0
    # .spec.clients renders as a JSON array ('["node"]') too -- element-
    # wise check, a substring test against it would be vacuous.
    clients="$( kubectl get --namespace kubusan-system nbdexport "${name}" -o jsonpath='{.spec.clients}' 2> /dev/null | tr -d '[]"' | tr ',' ' ' )"
    [[ "${host}" == "$3" ]] && ! list_has "$2" "${clients}"
}
export -f export_clean

# Usage: dm_source_closed <dm substring> <node>
# A leftover NBD client or half-torn-down dm stack on the source keeps a
# device with open count > 0 (the #60/#73 family signature). Device gone
# entirely is the normal healthy end state.
dm_source_closed() {
    local lines
    lines="$( ksan-node-dm-lines "$2" "$1" )" || return 1
    [[ -z "${lines}" ]] && return 0
    ! awk -F: '$2+0 > 0 { found=1 } END { exit !found }' <<< "${lines}"
}
export -f dm_source_closed
