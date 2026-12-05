# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# shellcheck disable=SC2153,SC2154  # mode, NODES, temp_dir and the ksan-vm-*/ksan-node-* helpers come from run.sh / tests/kubevirt/lib.sh

# VM consumer test: three VMs on three nodes, live-migrated in waves until
# all three share ONE node and then spread out again, with a data-
# integrity cycle AFTER EVERY WAVE. The scenario is the normal-operation
# counterpart of vm-migration-zero-eio.sh (which pins the zero-EIO
# hand-off of a single migration): a migration can corrupt the data below
# a guest that never reboots and never fscks, and the guest itself does
# not notice until someone reads the bytes back. That reader is built
# into this test as a hash-chained write ledger (tests/t/lib/
# vm-trio-ledger.sh; the mechanism is proven offline with
# `bash tests/t/lib/vm-trio-ledger.sh selftest`):
#
#   * one RWX Block DataVolume per VM (cirros containerdisk import, the
#     vm-live-migration.sh shape) -- NO shared plate, so corruption is
#     always attributable to one volume's activation hand-off path
#   * a continuous background writer IN EACH GUEST appends self-
#     describing, hash-chained records (seq|utc|payload(seed=seq)|
#     sha256(record + predecessor hash)) to a fixed-slot ledger file and
#     every 10th iteration re-reads the Round-0 marker block, so stale
#     early reads surface in flight ("r0 ERR" lines); O_DIRECT when the
#     guest dd speaks it, conv=fsync fallback otherwise (same probe as
#     vm-migration-zero-eio.sh)
#   * W0 proves the spread: three writer logs advancing CONCURRENTLY,
#     three Volume CRs attached on three distinct nodes, and the serving
#     shape the v0.17 driver owes them: a single-consumer volume is
#     activated locally WITHOUT an NbdExport (the driver creates one only
#     when more than one node is involved); whatever exports do exist
#     serve from distinct hosts.
#   * W1 rotates a->n2, b->n3, c->n1; W2 converges all three on n1; W3
#     spreads back to three nodes. Target placement is steered by a VMI
#     nodeSelector patch where the cluster allows it (affinity mode),
#     with a counted re-migrate-until-desired fallback (retry mode);
#     the mode actually used and the per-VM migration attempts are
#     reported
#   * after EVERY wave, while the writers keep running: guest uptime
#     never went backwards (no reboot); per moved volume exactly the
#     path of activation owners (no ownerless window longer than the
#     driver's release->activate hand-off of <= 6 s, never a revisited
#     node -- the detach/re-attach churn signature),
#     attachedToNodes == the new node only, the NbdExport left the
#     source, the source holds no dm device with open count > 0, and no
#     LockspaceStartFailed events; then the in-guest SCRUBBER verifies
#     the whole ledger up to the last stable record (chained hash,
#     payload recomputed from the slot position, gap-free, Round-0
#     marker) -- a SCRUB FAIL is a test FAIL with ledger dumps as
#     evidence
#   * final hardening against "the VM never notices": all writers stop
#     (final sequence noted), guests shut down CLEANLY via in-guest
#     poweroff (cirros has no guest agent; virtctl stop alone would
#     force-kill after the grace period and leave a dirty journal), and
#     once the driver has detached each volume, the LAST OWNING NODE
#     runs e2fsck -fn READ-ONLY on the volume's data LV (the thin-<volume>
#     device, temporarily activated for the check) at the offset of the
#     GPT partition the containerdisk import left on it -- corruption the
#     guest wrote past unnoticed must surface here. A still-open LV on
#     the host is reported as a blocker instead of fscking under a lock.
#     The VMs then restart (scheduler choice), the FULL ledger scrubs
#     clean, and writer.log shows ERR==0 across the WHOLE run;
#     per-wave sequence stalls are measured and tabulated (documented,
#     not asserted -- the continuity assertion is ERR==0 plus advancing
#     sequences)
#   * environment watch after the final phase: vgck + vgcfgbackup on the
#     volume group, on all three nodes
#
# Requirements: KubeVirt + CDI, virtctl, python3-pexpect, >= 3 nodes.
# Typical duration: ~20-25 min (3 DV imports, 3 boots, >= 7 migrations,
# 4 scrub passes x 3 VMs, stop/fsck/restart cycle). Knobs:
# KUBUSAN_TRIO_INTERVAL (writer period in s, default 1),
# KUBUSAN_TRIO_MAX_TRIES (re-migrate budget per VM move, default 8).
#
# Expectation: PASS on correct activation hand-offs (v0.16.1+); FAIL at
# the wave whose data was damaged -- the scrub line names the exact
# record and the fsck verdict names the volume, pinning a
# stale-generation or bit-rot regression to one volume and one
# hand-over. Thin mode only: the behaviour under test is the exclusive
# Thin-LV activation ownership (as in vm-migration-zero-eio.sh); Linear
# has no activation hand-over to corrupt through.

ksan-supported-modes Thin
ksan-requires-kubevirt
ksan-requires-nodes 3

# shellcheck disable=SC1090  # intentional: repo_root is the run.sh-provided path to the checkout
source "${repo_root}/tests/t/lib/vm-trio-ledger.sh"

trio_writer_interval="${KUBUSAN_TRIO_INTERVAL:-1}"
trio_max_tries="${KUBUSAN_TRIO_MAX_TRIES:-8}"
nodes=("${NODES[0]}" "${NODES[1]}" "${NODES[2]}")
letters=(a b c)
trio_stopped=no
samplers=()
apm_log=""
dm_logs=()
declare -A pv_of dm_sub_of want_of node_at_start_of uptime_of wave_start_seq_of
declare -A last_seq_of tries_of r0_of token_of stall_max_of stall_writes_of
trio_mode=affinity        # placement steering actually in use
trio_total_tries=0
current_wave=""

# Usage: list_has <needle> <space-separated-haystack>
# Element-wise membership (never substring semantics).
list_has() {
    local needle=$1 word
    for word in ${2}; do
        [[ "${word}" == "${needle}" ]] && return 0
    done
    return 1
}

# Usage: volume_attached_nodes <volume-name>
# The Volume CR's status.attachedToNodes as space-separated names
# (jsonpath renders the JSON array without spaces -- strip and split,
# see the same lesson in vm-migration-zero-eio.sh).
volume_attached_nodes() {
    kubectl get --namespace kubusan-system volume "$1" -o jsonpath='{.status.attachedToNodes}' 2> /dev/null |
        tr -d '[]"' | tr ',' ' '
    # jsonpath and tr emit no trailing newline: the W0 spread check pipes
    # this helper for all three volumes through sort -u, and the
    # unterminated outputs concatenated into ONE line (always "1
    # distinct") -- a perfectly spread trio failed. Terminate each call
    # (same newline-record contract as the ksan-vm-* helpers in
    # tests/kubevirt/lib.sh).
    echo
}

# Usage: export_clean <volume> <old-node> <new-node>
# The NbdExport must leave the source: gone, or serving from the new node
# without the old one as client.
export_clean() {
    local name host clients
    name="$( kubectl get --namespace kubusan-system volume "$1" -o jsonpath='{.status.nbdExport}' 2> /dev/null || true )"
    [[ -z "${name}" ]] && return 0
    host="$( kubectl get --namespace kubusan-system nbdexport "${name}" -o jsonpath='{.spec.host}' 2> /dev/null )" || return 0
    clients="$( kubectl get --namespace kubusan-system nbdexport "${name}" -o jsonpath='{.spec.clients}' 2> /dev/null | tr -d '[]"' | tr ',' ' ' )"
    [[ "${host}" == "$3" ]] && ! list_has "$2" "${clients}"
}

# Usage: dm_source_closed <dm substring> <node>
dm_source_closed() {
    local lines
    lines="$( ksan-node-dm-lines "$2" "$1" )" || return 1
    [[ -z "${lines}" ]] && return 0
    ! awk -F: '$2+0 > 0 { found=1 } END { exit !found }' <<< "${lines}"
}

# Usage: start_wave_samplers <label>
# Continuous activation-owner sampling for all three volumes plus
# device-mapper sampling on all three nodes, timestamped into temp_dir
# files (evidence for the per-wave history assertions and for failures).
start_wave_samplers() {
    local label=$1 node
    apm_log="${temp_dir}/trio-apm-${label}-$( date +%s ).log"
    (
        set +o errexit +o xtrace
        while :; do
            for v in a b c; do
                printf '%s %s %s\n' "$( date +%s )" "vm-trio-${v}" \
                    "$( kubectl get --namespace kubusan-system "thinpoollv" "${pv_of[$v]}" -o jsonpath='{.status.activeOnNode}' 2> /dev/null )"
            done
            sleep 2
        done
    ) > "${apm_log}" 2> /dev/null &
    samplers+=( "$!" )
    for node in "${nodes[@]}"; do
        local dmlog
        dmlog="${temp_dir}/trio-dm-${label}-${node}-$( date +%s ).log"
        (
            set +o errexit +o xtrace
            while :; do
                printf '%s\n' "$( date +%s )"
                for v in a b c; do
                    printf '  %s %s\n' "vm-trio-${v}" "$( ksan-node-dm-lines "${node}" "${dm_sub_of[$v]}" | tr '\n' ';' )"
                done
                sleep 5
            done
        ) > "${dmlog}" 2> /dev/null &
        samplers+=( "$!" )
        dm_logs+=( "${dmlog}" )
    done
}

# Usage: stop_samplers
stop_samplers() {
    local pid
    for pid in "${samplers[@]:-}"; do
        [[ -n "${pid}" ]] && kill "${pid}" 2> /dev/null || true
    done
    samplers=()
}

# Usage: stop_all_writers
# Best effort: ask every writer loop to exit (its guard file is checked
# once per iteration) so a failed run leaves no I/O going in a VM that
# survives in the kept-back namespace.
stop_all_writers() {
    [[ "${trio_stopped}" == yes ]] || return 0
    local v
    for v in "${letters[@]}"; do
        ksan-vm-guest "vm-trio-${v}" 30 "touch \$HOME/writer.stop" > /dev/null 2>&1 || true
    done
    trio_stopped=no
}

cleanup() {
    stop_samplers
    stop_all_writers || true
}
trap cleanup EXIT

# Usage: dump_evidence
# Everything a failed verdict needs, into the (suite-captured) test log.
dump_evidence() {
    local v log node pod name
    for v in "${letters[@]}"; do
        echo "--- evidence: vm-trio-${v} writer log tail"
        ksan-vm-guest-out "vm-trio-${v}" 60 "tail -n 25 \$HOME/writer.log" 2> /dev/null || true
    done
    for v in "${letters[@]}"; do
        echo "--- evidence: vm-trio-${v} ledger head and around the tip (512-byte slots)"
        ksan-vm-guest-out "vm-trio-${v}" 180 \
            "for i in \$( seq 0 12 ); do dd if=\$HOME/ledger.bin bs=512 skip=\$i count=1 2> /dev/null | head -n 1; echo; done" 2> /dev/null || true
    done
    [[ -n "${apm_log}" ]] && {
        echo "--- evidence: activation-owner samples (${apm_log})"
        tail -n 18 "${apm_log}" 2> /dev/null || true
    }
    for log in "${dm_logs[@]:-}"; do
        [[ -n "${log}" ]] || continue
        echo "--- evidence: dm samples (${log})"
        tail -n 15 "${log}" 2> /dev/null || true
    done
    echo '--- evidence: volumes / exports / migrations'
    kubectl get --namespace kubusan-system volume thinpoollv nbdexport -o wide 2> /dev/null || true
    kubectl get virtualmachineinstancemigration --namespace "${KUBUSAN_VM_NAMESPACE}" 2> /dev/null || true
    echo '--- evidence: node-controller-manager logs (handoff/error lines, last 12m)'
    for node in "${nodes[@]}"; do
        pod="$( ksan-node-controller-manager-pod "${node}" )"
        [[ -n "${pod}" ]] || continue
        echo "  [${node} ${pod}]"
        kubectl logs --namespace kubusan-system "${pod}" --all-containers --prefix --since=12m 2> /dev/null |
            grep -iE 'handoff|hand-over|deactivat|nbd|export|error' | tail -n 25 || true
    done
}

# Usage: fail <message...>
fail() {
    echo "FAIL: $*" >&2
    dump_evidence || true
    exit 1
}

# Usage: guest_writer_seq <letter> -- last completed writer sequence
guest_writer_seq() {
    local line
    line="$( ksan-vm-guest-out "vm-trio-$1" 120 "grep ^w[0-9] \$HOME/writer.log | tail -n 1 | cut -d' ' -f1" )" || return 1
    [[ "${line}" =~ ^w[0-9]+$ ]] || return 1
    printf '%s\n' "${line#w}"
}

# Usage: guest_uptime <letter>
guest_uptime() {
    ksan-vm-guest-out "vm-trio-$1" 120 "cut -d. -f1 /proc/uptime"
}

# Usage: scrub_wave <label> -- in-guest full-ledger scrub of every VM,
# with the writers still running. Verifies up to the last STABLE seq:
# the latest logged write minus a 2-record window, so a record whose
# completion line was just emitted while the console session was being
# established can never produce a torn false positive.
scrub_wave() {
    local label=$1 v seq upto scrub out times maxgap
    for v in "${letters[@]}"; do
        seq="$( guest_writer_seq "${v}" )" || fail "writer of vm-trio-${v} produced no log lines (${label})"
        (( seq >= 5 )) || fail "writer of vm-trio-${v} only at ${seq} records (${label})"
        upto=$(( seq - 2 ))
        # shellcheck disable=SC2016  # $HOME belongs to the guest shell
        scrub="$( ksan-trio-scrub-cmd '$HOME/ledger.bin' "${upto}" "${r0_of[$v]}" "${token_of[$v]}" sha256sum '$HOME/ledger.rmode' )"
        # the scrubber command exceeds ~1 KiB -- console lines stop at
        # that length -- so it is relayed as a file and run from there
        # (the ledger mechanism itself is byte-identical).
        # the "; true" keeps a genuine SCRUB FAIL out of the console-
        # session retry loop: one pass, verdict from the output.
        # shellcheck disable=SC2016  # $HOME belongs to the guest shell
        ksan-vm-script-put "vm-trio-${v}" 180 "\$HOME/ksan-scrub.sh" "${scrub}"
        # shellcheck disable=SC2016  # $HOME belongs to the guest shell
        out="$( ksan-vm-guest-out "vm-trio-${v}" 300 "sh \$HOME/ksan-scrub.sh; true" )"
        [[ "${out}" == *"SCRUB seq=${upto} OK"* ]] || fail "SCRUB FAIL for vm-trio-${v} after ${label}: ${out}"
        echo "scrub ${label} vm-trio-${v}: OK through ${upto} (writer tip ${seq})"
        # per-wave stall (measured and tabulated, NOT asserted): largest
        # inter-write gap over the last records of the ledger log
        # shellcheck disable=SC2016  # $HOME belongs to the guest shell
        times="$( ksan-vm-guest-out "vm-trio-${v}" 120 "grep ^w[0-9] \$HOME/writer.log | tail -n 800 | cut -d= -f2" )"
        # shellcheck disable=SC2086  # deliberate word splitting: one epoch second per line
        maxgap="$( printf '%s\n' ${times} | awk 'NR > 1 { d = $1 - prev; if (d > m) m = d } { prev = $1 } END { print m + 0 }' )"
        stall_max_of[${v}-${label}]=${maxgap:-0}
        stall_writes_of[${v}-${label}]=$(( seq - wave_start_seq_of[$v] ))
    done
}

# Usage: move_vm <letter> <target-node> -- migrate until on target,
# counting attempts (the count and the steering mode end up in the
# final report line).
move_vm() {
    local v=$1 target=$2 vm="vm-trio-$1" tries=0 landed rc out
    # Idempotency short-circuit: ksan-vm-migrate-to always issues
    # virtctl migrate. With affinity steering (nodeSelector patched to
    # the target, which clusters may accept) a VM that is ALREADY on the
    # target has no valid migration destination -- the VMIM never
    # schedules and the call burns the full 300 s budget. Wave
    # convergence only requires "all VMs on the node", so a VM already
    # there has nothing to migrate; log it as zero migrations. Real
    # hand-offs are still exercised by the other VMs of every wave (and
    # by the apm/dm guards around this one). The steering path below is
    # untouched for VMs that actually have to move.
    if [[ "$( ksan-vm-node "${vm}" )" == "${target}" ]]; then
        echo "${vm} already on ${target} (0 migrations)"
        return 0
    fi
    while :; do
        if [[ "${trio_mode}" == affinity ]]; then
            # Steering via the running VMI: KubeVirt schedules the
            # migration target from the VMI's scheduling constraints, so
            # a nodeSelector patch on the VMI directs the landing node.
            # A stricter webhook that rejects the patch switches this run
            # to the counted re-migrate-until-desired fallback.
            rc=0
            kubectl patch virtualmachineinstance "${vm}" --namespace "${KUBUSAN_VM_NAMESPACE}" \
                --type=merge -p "{\"spec\":{\"nodeSelector\":{\"kubernetes.io/hostname\":\"${target}\"}}}" > /dev/null 2>&1 || rc=$?
            if (( rc != 0 )); then
                echo "VMI nodeSelector patch rejected by the cluster; switching to counted re-migrate-until-desired mode"
                trio_mode=retry
            fi
        fi
        # keep the VM template pinned too (fresh placements and restarts)
        ksan-vm-patch-node-selector "${vm}" "${target}"
        rc=0
        out="$( ksan-vm-migrate-to "${vm}" "${target}" )" || rc=$?
        case "${rc}" in
        0)
            tries_of[$v]=$(( tries_of[$v] + tries ))
            trio_total_tries=$(( trio_total_tries + tries ))
            echo "${vm} on ${target} after $(( tries + 1 )) migration(s)"
            return 0
            ;;
        3)
            landed="$( printf '%s' "${out}" | tail -n 1 )"
            : $(( tries += 1 ))
            if (( tries >= trio_max_tries )); then
                fail "${vm} did not land on ${target} within ${trio_max_tries} migrations (last: ${landed:-unknown}); steering mode: ${trio_mode}"
            fi
            echo "${vm} landed on ${landed:-unknown} (wanted ${target}); re-migrating (try $(( tries + 1 ))/${trio_max_tries})"
            ;;
        *)
            fail "migration of ${vm} to ${target} failed (rc ${rc})"
            ;;
        esac
    done
}

# Usage: wave_hygiene -- all assertions on the settled wave, per volume
# that moved: activation path, consumer bookkeeping, source dm state,
# lockspace events.
wave_hygiene() {
    local v old new up history hop seen events empties
    for v in "${letters[@]}"; do
        old="${node_at_start_of[$v]}"
        new="$( ksan-vm-node "vm-trio-${v}" )"
        up="$( guest_uptime "${v}" )"
        [[ "${up}" =~ ^[0-9]+$ ]] || fail "vm-trio-${v}: unreadable uptime '${up}'"
        (( up >= uptime_of[$v] )) ||
            fail "vm-trio-${v}: uptime went backwards (${uptime_of[$v]} -> ${up}) during wave ${current_wave} -- guest rebooted instead of migrating"
        uptime_of[$v]=$up
        [[ "${old}" == "${new}" ]] && continue
        # activation-owner history from this wave's samples: no revisited
        # node, and it must end on the running node. Beware the sampling
        # race the zero-eio run hit (F9): wait for the target sample to
        # exist before reading history, and scope it to this VM's lines.
        if ! ksan-poll 2 31 \
            "awk -v vm='vm-trio-${v}' -v n='${new}' '\$2 == vm && \$3 == n { found = 1 } END { exit !found }' '${apm_log}'"; then
            fail "activation-owner sampler never recorded ${new} for vm-trio-${v} although the VMI runs there (sampling race; last: $( tail -n 3 "${apm_log}" | tr '\n' ';' ))"
        fi
        history="$( awk -v vm="vm-trio-${v}" '$2 == vm && $3 != "" && $3 != last3 { print $3; last3 = $3 }' "${apm_log}" )"
        # The standalone driver hands a volume over by RELEASE-then-
        # ACTIVATE: the old node deactivates first, the new one activates
        # afterwards; guest I/O in between is bridged by the suspended/
        # zero-table dm device that blocks instead of failing (the driver
        # log says so verbatim: "leaving suspended/zero dm device in
        # place ... hand-off in flight"). ThinPoolLv.status.activeOnNode
        # therefore legitimately passes through a brief empty window
        # during every wave. Zero tolerance was written for the old
        # always-on-export architecture with overlapping owners. A
        # BOUNDED ownerless window (<= 3 consecutive 2 s samples = 6 s)
        # is ok; longer ones still fail, and data integrity is asserted
        # independently by the ledger scrubs, ERR==0 and host-side e2fsck.
        empties="$( awk -v vm="vm-trio-${v}" '$2 == vm { if ($3 == "") { run++; if (run > max) max = run } else run = 0 } END { print max + 0 }' "${apm_log}" )"
        (( empties <= 3 )) || fail "vm-trio-${v}: activation had NO owner for ${empties} consecutive samples (>6 s) mid-wave in ${apm_log}"
        seen=''
        # shellcheck disable=SC2086  # deliberate word splitting: node names, one per line
        for hop in ${history}; do
            list_has "${hop}" "${seen}" && fail "vm-trio-${v}: activation history revisits ${hop} (detach/re-attach churn): $( printf '%s ' ${history} )"
            seen="${seen} ${hop}"
        done
        # shellcheck disable=SC2086  # deliberate word splitting
        [[ "$( printf '%s\n' ${history} | tail -n 1 )" == "${new}" ]] ||
            fail "vm-trio-${v}: activation history does not end on ${new}: $( printf '%s ' ${history} )"
        if ! ksan-poll 2 31 "
            nodes_now=\$( volume_attached_nodes '${pv_of[$v]}' )
            list_has '${new}' \"\${nodes_now}\" && ! list_has '${old}' \"\${nodes_now}\"
        "; then
            fail "volume ${pv_of[$v]} not attached only on ${new} after wave ${current_wave}: attachedToNodes='$( volume_attached_nodes "${pv_of[$v]}" | tr ' ' ',' )'"
        fi
        if ! ksan-poll 2 31 "export_clean '${pv_of[$v]}' '${old}' '${new}'"; then
            name="$( kubectl get --namespace kubusan-system volume "${pv_of[$v]}" -o jsonpath='{.status.nbdExport}' 2> /dev/null || true )"
            fail "NbdExport ${name:-<none>} of ${pv_of[$v]} still references ${old} after wave ${current_wave}"
        fi
        if ! ksan-poll 2 31 "dm_source_closed '${dm_sub_of[$v]}' '${old}'"; then
            fail "source ${old} still holds an open dm device for ${pv_of[$v]}: $( ksan-node-dm-lines "${old}" "${dm_sub_of[$v]}" || true )"
        fi
    done
    # lockspace start failures around this wave (#73/#86 family wedge
    # signature) must not appear anywhere on the cluster
    events="$( kubectl get events --all-namespaces --field-selector reason=LockspaceStartFailed --no-headers 2> /dev/null || true )"
    [[ -z "${events}" ]] || fail "LockspaceStartFailed events during wave ${current_wave}: ${events}"
}

ksan-stage "Preparing VM namespace \"%s\"..." "${KUBUSAN_VM_NAMESPACE}"
ksan-vm-prepare

ksan-stage 'Importing containerdisk into three RWX Block DataVolumes...'
for v in "${letters[@]}"; do
    ksan-vm-dv "root-${v}" ReadWriteMany Block "${KUBUSAN_VM_SIZE}" import
done
for v in "${letters[@]}"; do
    ksan-vm-wait-dv "root-${v}" 600
done

ksan-stage 'Booting the three VMs pinned one per node...'
for i in "${!letters[@]}"; do
    v=${letters[i]}
    ksan-vm-create "vm-trio-${v}" "root-${v}" LiveMigrate
    ksan-vm-patch-node-selector "vm-trio-${v}" "${nodes[i]}"
done
for v in "${letters[@]}"; do
    ksan-vm-start "vm-trio-${v}"
done
for v in "${letters[@]}"; do
    pv_of[$v]="$( kubectl get pvc "root-${v}" --namespace "${KUBUSAN_VM_NAMESPACE}" -o jsonpath='{.spec.volumeName}' )"
    dm_sub_of[$v]="${pv_of[$v]//-/--}"
    tries_of[$v]=0
done

ksan-stage 'Asserting every VMI is live-migratable...'
for v in "${letters[@]}"; do
    for condition in LiveMigratable StorageLiveMigratable; do
        if ! ksan-poll 2 61 \
            "[[ \"\$( ksan-vm-condition \"vm-trio-${v}\" '${condition}' )\" == True ]]"; then
            fail "VMI vm-trio-${v} condition ${condition} is not True: '$( ksan-vm-condition "vm-trio-${v}" "${condition}" )'"
        fi
    done
done

ksan-stage 'Starting the chained-ledger writer in every guest...'
for v in "${letters[@]}"; do
    # directness probe for writes and reads in the exact shapes the
    # writer loop uses, sha tool presence, clean slate
    # shellcheck disable=SC2016  # $-expansions belong to the guest shell, not to this file
    ksan-vm-guest "vm-trio-${v}" 300 \
        "command -v sha256sum > /dev/null" \
        "dd if=/dev/zero of=\$HOME/ledger.bin bs=1M count=4 2> /dev/null" \
        "if printf probe | dd of=\$HOME/ledger.bin bs=512 count=1 seek=2048 oflag=direct 2> /dev/null; then echo oflag=direct > \$HOME/ledger.wmode; else echo conv=fsync > \$HOME/ledger.wmode; fi" \
        "if dd if=\$HOME/ledger.bin bs=512 count=1 iflag=direct 2> /dev/null > /dev/null; then echo iflag=direct > \$HOME/ledger.rmode; else : > \$HOME/ledger.rmode; fi" \
        "rm -f \$HOME/writer.log \$HOME/writer.stop \$HOME/dd.err"
    token_of[$v]="$( ksan-trio-gen-token )"
    # shellcheck disable=SC2016  # $HOME belongs to the guest shell
    r0_out="$( ksan-vm-guest-out "vm-trio-${v}" 120 "$( ksan-trio-r0-cmd '$HOME/ledger.bin' "$( date +%s )" "${token_of[$v]}" conv=fsync sha256sum '$HOME/dd.err' )" )"
    r0_of[$v]="$( printf '%s' "${r0_out}" | sed -n -e 's/.*R0HASH=\([0-9a-f]\{64\}\).*/\1/p' )"
    [[ "${r0_of[$v]}" =~ ^[0-9a-f]{64}$ ]] || fail "no R0HASH from guest vm-trio-${v}: '${r0_out}'"
    # shellcheck disable=SC2016  # $HOME belongs to the guest shell
    writer_cmd="$( ksan-trio-writer-cmd '$HOME/ledger.bin' '$HOME/ledger.wmode' '$HOME/ledger.rmode' '$HOME/writer.stop' "${r0_of[$v]}" sha256sum '$HOME/dd.err' "${trio_writer_interval}" )"
    # the pkill makes the launch idempotent against a console-session
    # retry (a re-run would otherwise leave two loops appending).
    # The launch line exceeds ~1 KiB and the serial console does not
    # deliver single lines beyond that (sharply observed at ~1024 B on
    # CNV 4.22), so it goes through the chunked file relay: uploaded in
    # short base64 lines, sha256-verified IN THE GUEST, only then run.
    # shellcheck disable=SC2016  # $HOME belongs to the guest shell
    launch_script="pkill -f ledger.bin 2> /dev/null; nohup sh -c '${writer_cmd}' > \$HOME/writer.log 2>&1 & echo writer-launched"
    # shellcheck disable=SC2016  # $HOME belongs to the guest shell
    ksan-vm-script-put "vm-trio-${v}" 180 "\$HOME/ksan-writer-launch.sh" "${launch_script}"
    # shellcheck disable=SC2016  # $HOME belongs to the guest shell
    ksan-vm-guest "vm-trio-${v}" 120 "sh \$HOME/ksan-writer-launch.sh" > /dev/null
done
trio_stopped=yes
sleep 8
for v in "${letters[@]}"; do
    last_seq_of[$v]="$( guest_writer_seq "${v}" )" || fail "writer of vm-trio-${v} produced no log lines"
    (( last_seq_of[$v] >= 5 )) || fail "writer of vm-trio-${v} only ${last_seq_of[$v]} writes before W0"
done
echo "writers running on all three VMs (interval ${trio_writer_interval}s)"

# ---------------------------------------------------------------- W0 ----
ksan-stage 'W0: asserting the spread and CONCURRENT writer activity...'
current_wave=W0
start_wave_samplers W0
want_of[a]=${nodes[0]}; want_of[b]=${nodes[1]}; want_of[c]=${nodes[2]}
declare -A w0_seq1
for v in "${letters[@]}"; do
    w0_seq1[$v]="$( guest_writer_seq "${v}" )"
done
sleep 6
for v in "${letters[@]}"; do
    node_at_start_of[$v]="$( ksan-vm-node "vm-trio-${v}" )"
    uptime_of[$v]="$( guest_uptime "${v}" )"
    seq="$( guest_writer_seq "${v}" )"
    wave_start_seq_of[$v]=0
    [[ "${node_at_start_of[$v]}" == "${want_of[$v]}" ]] ||
        fail "vm-trio-${v} started on ${node_at_start_of[$v]}, expected placement ${want_of[$v]}"
    (( seq > w0_seq1[$v] )) ||
        fail "writer of vm-trio-${v} not advancing (stale at ${seq}) while the other VMs run"
done
echo "W0 concurrent activity (seq tips): a=$( guest_writer_seq a ) b=$( guest_writer_seq b ) c=$( guest_writer_seq c )"
attached_unique="$( for v in "${letters[@]}"; do volume_attached_nodes "${pv_of[$v]}"; done | tr ' ' '\n' | grep -v '^$' | sort -u | wc -l )"
(( attached_unique == 3 )) || fail "W0: the three volumes are not attached on three distinct nodes (${attached_unique} distinct)"
export_hosts=""
export_local=0
for v in "${letters[@]}"; do
    name="$( kubectl get --namespace kubusan-system volume "${pv_of[$v]}" -o jsonpath='{.status.nbdExport}' 2> /dev/null || true )"
    if [[ -z "${name}" ]]; then
        # v0.17 architecture truth: the node driver creates an NbdExport
        # only when the volume's activation is interesting to MORE than
        # one node (reconcileThinNBDSetup returns without an export while
        # len(nodes) <= 1). A single-consumer RWX attach is served by the
        # local activation alone -- no export is the CORRECT shape here,
        # requiring one unconditionally contradicts the architecture under
        # test. It is only wrong when the volume really is attached on
        # more than one node.
        attached="$( volume_attached_nodes "${pv_of[$v]}" | wc -w )"
        (( attached == 1 )) ||
            fail "W0: volume of vm-trio-${v} has no NbdExport but ${attached} attached nodes (multi-node serving needs an export)"
        export_local=$(( export_local + 1 ))
        continue
    fi
    host="$( kubectl get --namespace kubusan-system nbdexport "${name}" -o jsonpath='{.spec.host}' )"
    list_has "${host}" "${export_hosts}" && fail "W0: two NbdExports serve from ${host}"
    export_hosts="${export_hosts} ${host}"
done
echo "W0: NbdExport hosts:${export_hosts}; ${export_local}/3 volumes served single-consumer without export (local activation)"
scrub_wave W0
stop_samplers

# ---------------------------------------------------------------- W1 ----
current_wave=W1
ksan-stage 'W1: rotating the trio one node along...'
for v in "${letters[@]}"; do
    node_at_start_of[$v]="$( ksan-vm-node "vm-trio-${v}" )"
    uptime_of[$v]="$( guest_uptime "${v}" )"
    wave_start_seq_of[$v]="$( guest_writer_seq "${v}" )"
done
start_wave_samplers W1
want_of[a]=${nodes[1]}; want_of[b]=${nodes[2]}; want_of[c]=${nodes[0]}
for v in "${letters[@]}"; do
    move_vm "${v}" "${want_of[$v]}"
done
wave_hygiene
scrub_wave W1
stop_samplers

# ---------------------------------------------------------------- W2 ----
current_wave=W2
ksan-stage 'W2: converging all three VMs onto one node...'
for v in "${letters[@]}"; do
    node_at_start_of[$v]="$( ksan-vm-node "vm-trio-${v}" )"
    uptime_of[$v]="$( guest_uptime "${v}" )"
    wave_start_seq_of[$v]="$( guest_writer_seq "${v}" )"
done
start_wave_samplers W2
want_of[a]=${nodes[0]}; want_of[b]=${nodes[0]}; want_of[c]=${nodes[0]}
for v in "${letters[@]}"; do
    move_vm "${v}" "${want_of[$v]}"
done
on_one="$( for v in "${letters[@]}"; do ksan-vm-node "vm-trio-${v}"; done | sort -u | tr '\n' ' ' )"
[[ "${on_one}" == "${nodes[0]} " ]] || fail "W2: VMs are not all on ${nodes[0]}: ${on_one}"
wave_hygiene
scrub_wave W2
stop_samplers

# ---------------------------------------------------------------- W3 ----
current_wave=W3
ksan-stage 'W3: spreading back to three nodes...'
for v in "${letters[@]}"; do
    node_at_start_of[$v]="$( ksan-vm-node "vm-trio-${v}" )"
    uptime_of[$v]="$( guest_uptime "${v}" )"
    wave_start_seq_of[$v]="$( guest_writer_seq "${v}" )"
done
start_wave_samplers W3
want_of[a]=${nodes[0]}; want_of[b]=${nodes[1]}; want_of[c]=${nodes[2]}
for v in "${letters[@]}"; do
    move_vm "${v}" "${want_of[$v]}"
done
spread_nodes="$( for v in "${letters[@]}"; do ksan-vm-node "vm-trio-${v}"; done | sort -u | wc -l )"
(( spread_nodes == 3 )) || fail "W3: VMs did not spread back to three distinct nodes"
wave_hygiene
scrub_wave W3
stop_samplers

# --------------------------------------------------- final hardening ----
ksan-stage 'Final phase: stop writers, clean guest shutdown, host-side e2fsck...'
for v in "${letters[@]}"; do
    # shellcheck disable=SC2016  # $HOME belongs to the guest shell
    ksan-vm-guest "vm-trio-${v}" 60 "touch \$HOME/writer.stop"
done
for v in "${letters[@]}"; do
    # ksan-vm-guest retries the session until the guard line appears:
    # the loop exits within one write interval
    # shellcheck disable=SC2016  # $HOME belongs to the guest shell
    ksan-vm-guest "vm-trio-${v}" 90 "grep '^writer-exit' \$HOME/writer.log > /dev/null" ||
        fail "writer of vm-trio-${v} did not exit after its guard file"
    last_seq_of[$v]="$( guest_writer_seq "${v}" )" || fail "vm-trio-${v}: no final seq after writer exit"
done
trio_stopped=no

vg="$( kubectl get storageclass "kubusan-${mode}" -o jsonpath='{.parameters.lvmVolumeGroup}' )"
declare -A last_node_of
for v in "${letters[@]}"; do
    last_node_of[$v]="$( ksan-vm-node "vm-trio-${v}" )"
done

# Clean guest shutdown: cirros has no qemu-guest-agent, so the in-guest
# poweroff IS the clean stop (ext4 unmounts); virtctl stop alone would
# force-kill after the grace period and leave a dirty journal that the
# fsck below would (rightly) flag.
for v in "${letters[@]}"; do
    python3 "${KSAN_VM_CONSOLE}" --namespace "${KUBUSAN_VM_NAMESPACE}" -- "vm-trio-${v}" "sync" "sync; sudo poweroff" > /dev/null 2>&1 || true
done
for v in "${letters[@]}"; do
    # Poll for the clean stop, accepting either terminal shape: phase
    # Succeeded, or the VMI object collected. With runStrategy Manual
    # this cluster's KubeVirt KEEPS the VMI in phase Succeeded after a
    # guest poweroff (measured: all three VMIs reached Succeeded, the
    # poweroff itself was clean), so polling only for "object gone" --
    # what older KubeVirt does -- can never succeed here. Either shape
    # proves the guest shut down; anything else must not be fscked.
    if ! ksan-poll 2 61 \
        "[[ -z \"\$( kubectl get virtualmachineinstance \"vm-trio-${v}\" --namespace '${KUBUSAN_VM_NAMESPACE}' --ignore-not-found )\" || \"\$( kubectl get virtualmachineinstance \"vm-trio-${v}\" --namespace '${KUBUSAN_VM_NAMESPACE}' --ignore-not-found -o jsonpath='{.status.phase}' 2> /dev/null )\" == 'Succeeded' ]]"; then
        fail "vm-trio-${v} did not shut down cleanly within 120s (refusing to fsck a possibly-dirty filesystem -- no forced stop here)"
    fi
done

# Host-side fsck of every detached volume on its last owning node -- the
# check the never-rebooting guest can never do itself.
for v in "${letters[@]}"; do
    node="${last_node_of[$v]}"
    if ! ksan-poll 2 46 "[[ -z \"\$( volume_attached_nodes '${pv_of[$v]}' )\" ]]"; then
        fail "volume ${pv_of[$v]} still attached on '$( volume_attached_nodes "${pv_of[$v]}" )' after VM stop"
    fi
    lines="$( ksan-node-dm-lines "${node}" "${dm_sub_of[$v]}" )" ||
        fail "cannot read host dm state on ${node} (node-controller-manager pod missing)"
    if [[ -n "${lines}" ]] && awk -F: '$2+0 > 0 { found=1 } END { exit !found }' <<< "${lines}"; then
        echo "leftover dm state on ${node}: ${lines}" >&2
        fail "BLOCKER: node ${node} still holds the LV of ${pv_of[$v]} open after detach -- refusing to fsck under a lock"
    fi
    pod="$( ksan-node-controller-manager-pod "${node}" )"
    rc=0
    # The filesystem does NOT live on the LV named like the Volume: in the
    # standalone thin driver that one is the thin POOL management device
    # (pool LV = volumeName, data LV = "thin-" + volumeName -- cf.
    # devName()/VolumeToThinLvName in the node driver). e2fsck on the pool
    # device can never report CLEAN. Resolve the data LV first and keep
    # the historical path as fallback for other layouts.
    # After detach the thin data LV is INACTIVE on every node (the device
    # node does not even exist), so activate it explicitly for the check
    # and deactivate it afterwards; nothing holds it (the dm open-count
    # gate above passed) and lvmlockd arbitrates cluster-wide anyway.
    # Every out-of-band host LVM access needs the lockd config passed
    # explicitly: the host lvm.conf in the nsenter perspective runs
    # use_lvmlockd = 0, and access without it fails with "requires
    # lvmlockd" / "Volume group not found".
    # The CDI-imported containerdisk lands a FULL DISK IMAGE (GPT
    # partition table + filesystem in a partition) on the raw block LV --
    # no superblock at offset 0, so e2fsck on the bare LV reports "Bad
    # magic number ... Found a gpt partition table". Check the largest
    # partition through a loop device at its start offset (START/SECTORS,
    # never the human-readable SIZE column, which sorts wrong and points
    # fsck at the EFI partition); without a partition table fall back to
    # offset 0 -- the original bare-filesystem semantics. Benign
    # superblock accounting lines ("Free blocks/inodes count wrong ...
    # Fix? no") were seen to leave the exit status at 0 on cleanly
    # unmounted filesystems; the verdict stays strictly rc==0-based, this
    # check must never repair.
    fsck_script="
lv='${vg}/thin-${pv_of[$v]}'
lvm lvchange --config 'global { use_lvmlockd = 1 }' --devicesfile ${vg} --activate y \"\$lv\" 2>&1 || true
dev=\"/dev/${vg}/thin-${pv_of[$v]}\"
[ -b \"\$dev\" ] || dev=\"/dev/${vg}/${pv_of[$v]}\"
echo \"fsck-dev: \$dev\"
s=\"\$( partx -o START,SECTORS --noheadings \"\$dev\" 2> /dev/null | sort -k2 -rn | sed -n 1p | awk '{print \$1}' )\"
target=\"\$dev\"
lp=''
if [ -n \"\$s\" ] && [ \"\$s\" -gt 0 ] 2> /dev/null; then
    lp=\"\$( losetup -f --show -o \$(( s * 512 )) \"\$dev\" )\" && [ -b \"\$lp\" ] && target=\"\$lp\"
fi
echo \"fsck-target: \$target\"
e2fsck -fn \"\$target\" 2>&1
rc=\$?
[ -n \"\$lp\" ] && losetup -d \"\$lp\" 2> /dev/null
lvm lvchange --config 'global { use_lvmlockd = 1 }' --devicesfile ${vg} --activate n \"\$lv\" 2>&1 || true
exit \$rc
"
    fsck_out="$( kubectl exec --namespace kubusan-system "${pod}" -- \
        nsenter --target 1 --all sh -c "${fsck_script}" 2>&1 )" || rc=$?
    printf 'e2fsck -fn (volume %s) on %s (exit %d):\n%s\n' "${pv_of[$v]}" "${node}" "${rc}" "${fsck_out}"
    if (( rc == 0 )); then
        echo "e2fsck: ${pv_of[$v]} CLEAN"
    elif (( ( rc & 4 ) != 0 )); then
        fail "e2fsck -fn data LV of ${pv_of[$v]} on ${node} found corruption the guest wrote past unnoticed (exit ${rc})"
    else
        fail "e2fsck -fn data LV of ${pv_of[$v]} on ${node} could not run (exit ${rc}; device and lvm probe output above)"
    fi
done

ksan-stage 'Environment watch: vgck + vgcfgbackup on all three nodes...'
for node in "${nodes[@]}"; do
    pod="$( ksan-node-controller-manager-pod "${node}" )"
    [[ -n "${pod}" ]] || fail "no node-controller-manager pod on ${node} for the VG watch"
    rc=0
    # Same out-of-band lockd rule as the host fsck above: vgck/vgcfgbackup
    # from the host need use_lvmlockd = 1 and the devices file passed
    # explicitly, or the sanlock-locked shared VG reads as "Volume group
    # not found".
    vgck_out="$( kubectl exec --namespace kubusan-system "${pod}" -- \
        nsenter --target 1 --all vgck --config 'global { use_lvmlockd = 1 }' --devicesfile "${vg}" "${vg}" 2>&1 )" || rc=$?
    if (( rc != 0 )); then
        printf 'vgck %s on %s (exit %d):\n%s\n' "${vg}" "${node}" "${rc}" "${vgck_out}" >&2
        fail "vgck ${vg} on ${node} reported metadata problems"
    fi
    rc=0
    kubectl exec --namespace kubusan-system "${pod}" -- \
        nsenter --target 1 --all vgcfgbackup --config 'global { use_lvmlockd = 1 }' --devicesfile "${vg}" "${vg}" > /dev/null 2>&1 || rc=$?
    echo "vgck ${vg} on ${node}: clean; vgcfgbackup exit ${rc}"
done

ksan-stage 'Restarting the VMs (scheduler choice) and final full scrub...'
for v in "${letters[@]}"; do
    ksan-vm-patch-node-selector "vm-trio-${v}" ""
    ksan-vm-start "vm-trio-${v}"
done
# shellcheck disable=SC2016  # $HOME belongs to the guest shell
for v in "${letters[@]}"; do
    echo "vm-trio-${v} restarted on $( ksan-vm-node "vm-trio-${v}" )"
    upto="${last_seq_of[$v]}"
    scrub="$( ksan-trio-scrub-cmd '$HOME/ledger.bin' "${upto}" "${r0_of[$v]}" "${token_of[$v]}" sha256sum '$HOME/ledger.rmode' )"
    # relayed like the wave scrubs (line length, see scrub_wave)
    # shellcheck disable=SC2016  # $HOME belongs to the guest shell
    ksan-vm-script-put "vm-trio-${v}" 180 "\$HOME/ksan-scrub.sh" "${scrub}"
    # shellcheck disable=SC2016  # $HOME belongs to the guest shell
    out="$( ksan-vm-guest-out "vm-trio-${v}" 300 "sh \$HOME/ksan-scrub.sh; true" )"
    [[ "${out}" == *"SCRUB seq=${upto} OK"* ]] || fail "FINAL SCRUB FAIL for vm-trio-${v}: ${out}"
    stats="$( ksan-vm-guest-out "vm-trio-${v}" 180 \
        "echo W=\$( grep -c '^w[0-9]' \$HOME/writer.log || true ) ERR=\$( grep -c ' ERR ' \$HOME/writer.log || true ) R0ERR=\$( grep -c '^r0 ERR' \$HOME/writer.log || true ) FIRST=\$( grep ^w[0-9] \$HOME/writer.log | head -n 1 | cut -d' ' -f1 ) LAST=\$( grep ^w[0-9] \$HOME/writer.log | tail -n 1 | cut -d' ' -f1 )" )"
    # Extract by field anchor, not by position: the console stream
    # carries boot/banner noise and the command echo itself, so the
    # previous "last whitespace token of the line" sed anchors grabbed
    # garbage even when the stats line was perfectly valid
    # ("W=292 ERR=0 R0ERR=0 FIRST=w1 LAST=w292" was rejected as not
    # numeric). grep -oE finds the anchor wherever it lands; the "||
    # true" keeps a NO match a value question (the numeric guard below
    # fails with the stats as evidence) instead of letting pipefail
    # abort the run before the verdict is printed.
    nlines="$( printf '%s\n' "${stats}" | grep -oE 'W=[0-9]+' | head -n1 | cut -d= -f2 || true )"
    err="$( printf '%s\n' "${stats}" | grep -oE ' ERR=[0-9]+' | head -n1 | tr -d ' ' | cut -d= -f2 || true )"
    r0err="$( printf '%s\n' "${stats}" | grep -oE 'R0ERR=[0-9]+' | head -n1 | cut -d= -f2 || true )"
    first="$( printf '%s\n' "${stats}" | grep -oE 'FIRST=[^ ]+' | head -n1 | cut -d= -f2 || true )"
    lastw="$( printf '%s\n' "${stats}" | grep -oE 'LAST=[^ ]+' | head -n1 | cut -d= -f2 || true )"
    [[ "${nlines}" =~ ^[0-9]+$ ]] || fail "vm-trio-${v}: writer stats not numeric: ${stats}"
    [[ "${err}" == 0 ]] || fail "vm-trio-${v}: ${err} failed writes over the whole run"
    [[ "${r0err}" == 0 ]] || fail "vm-trio-${v}: ${r0err} stale early-block reads over the whole run"
    [[ "${first}" == w1 ]] || fail "vm-trio-${v}: writer log does not start at w1 ('${first}')"
    [[ "${lastw}" == "w${nlines}" ]] || fail "vm-trio-${v}: writer sequence gap/reset (${nlines} lines, last is '${lastw}')"
    (( nlines >= upto )) || fail "vm-trio-${v}: log has ${nlines} writes but the scrub verified ${upto}"
    echo "final stats vm-trio-${v}: ${nlines} writes gap-free w1..w${nlines}, ERR=0, r0 ERR=0, full scrub through ${upto} OK"
done

# per-wave write statistics (documented, not asserted)
echo 'per-wave write statistics (writes since wave start, gap = max inter-write stall in s):'
printf '%-4s %-14s %-8s %s\n' wave vm writes gap_s
for v in "${letters[@]}"; do
    for w in W0 W1 W2 W3; do
        printf '%-4s %-14s %-8s %s\n' "${w}" "vm-trio-${v}" "${stall_writes_of[${v}-${w}]:-n/a}" "${stall_max_of[${v}-${w}]:-n/a}"
    done
done
printf 'placement steering mode actually used: %s; migration attempts beyond the first per VM: a=%s b=%s c=%s (total extra: %d)\n' \
    "${trio_mode}" "${tries_of[a]}" "${tries_of[b]}" "${tries_of[c]}" "${trio_total_tries}"

ksan-stage 'Tearing down...'
ksan-vm-cleanup
trap - EXIT

echo "PASS: trio live-migration integrity: W0 spread (concurrent writers) -> W1 rotation -> W2 all-on-${nodes[0]} -> W3 spread; ledger scrubbed clean after every wave and after restart (final tips a/b/c = ${last_seq_of[a]}/${last_seq_of[b]}/${last_seq_of[c]}), host-side e2fsck CLEAN on all three detached LVs of VG ${vg}, vgck clean, writer ERR=0 over the whole run, placement via ${trio_mode} steering (${trio_total_tries} extra migration attempts)"
