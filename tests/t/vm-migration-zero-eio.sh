# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# shellcheck disable=SC2154  # mode, temp_dir and the ksan-vm-* helpers come from run.sh / tests/kubevirt/lib.sh

# VM consumer test: live migration of a VM whose root volume is a KubuSAN
# RWX Block DataVolume must be a ZERO-EIO activation hand-off. This pins
# the v0.16.1 activation-handoff fix (issue #60, PRs #109 and
# #111): the export host must not deactivate the backing device (or stop
# serving) while another node still has a live mapped I/O path -- clients
# suspend and disconnect FIRST.
#
# Why RWX Block (and Thin mode): live migration of a pod-network VM needs
# shared storage, and the KubuSAN live-migratable shape is the NBD-backed
# RWX Block DataVolume -- exactly the shape tests/t/vm-live-migration.sh
# establishes, reused here verbatim. The behaviour under test is the
# exclusive Thin-LV
# activation hand-off, so the test is Thin-only (Linear has no activation
# ownership to hand over).
#
# Method (tests/lab3/repro-k5.sh is the pod-level twin of this probe):
# a continuous direct-I/O writer INSIDE the guest logs every write as
# "w<seq> ok t=<epoch>" (or "w<seq> ERR ...") to ~/writer.log while the
# VM is live-migrated to the other node with virtctl migrate. Background
# samplers record the volume's activation owner (thinpoollv
# .status.activeOnNode) and, on the involved nodes, the host device-mapper
# state (via nsenter on the node-controller-manager pod, the same host
# dm view the driver acts on). Assertions over the whole window:
#   * zero failed writes: no ERR lines, no EIO / "Input/output error"
#   * gap-free, strictly increasing writer sequence -- a dm stack left
#     zero-table/suspended wedges the writer instead of erroring (the
#     the lab3 evidence run lost no writes but logged ~34 EIO over ~17 s;
#     a wedged stack shows as a sequence stall, detected by the
#     writes-continued-past-the-window check)
#   * exactly one activation handover old-node -> new-node: the sampled
#     owner sequence compresses to exactly [before, after] -- no
#     detach/re-attach churn beyond the documented drain handshake
#   * guest was not rebooted (uptime keeps advancing) and the launcher
#     Runs on the target for >= 30 s with the VMI reporting
#     migrationState.completed and the VMIM Succeeded
#   * after the migration: the Volume CR's attachedToNodes lists only the
#     target, the NbdExport leaves no host/client entry for the source,
#     and the source node holds no device-mapper device for the volume
#     with a non-zero open count (gone, or open 0).
#
# Expectation: PASS on v0.16.1+, FAIL on v0.16.0 (EIO window at the
# handover -- guest writes fail while the old export host races its
# deactivation against the target's live NBD path).
#
# Writer directness: cirros' busybox dd is probed at setup; if it supports
# oflag=direct the loop writes O_DIRECT (scenario-accurate: I/O mapped
# through the dm/NBD path, no page cache absorbing errors). If not, the
# loop falls back to conv=fsync -- weaker (errors could linger in
# writeback), but a device-layer failure still surfaces on the fsync, and
# the fallback actually in use is reported with the stats.
#
# Requirements: KubeVirt + CDI, virtctl, python3-pexpect, >= 2 nodes.

ksan-supported-modes Thin
ksan-requires-kubevirt
ksan-requires-nodes 2

vm="vm-zio"
writer_started=no
samplers=()
apm_log="${temp_dir}/zio-activeon-$( date +%s ).log"
dm_logs=()

# list_has, volume_attached_nodes, export_clean and dm_source_closed come
# from the shared lib (previously an inline copy here, diverged against
# the trio test's fixed variants -- see tests/t/lib/vm-hygiene.sh).
# shellcheck disable=SC1090  # intentional: repo_root is the run.sh-provided path to the checkout
source "${repo_root}/tests/t/lib/vm-hygiene.sh"

# Usage: node_dm_lines <node_name>
# The volume's host device-mapper lines on a node — thin wrapper over the
# shared ksan-node-dm-lines helper (tests/kubevirt/lib.sh), bound to this
# test's volume: device-mapper renders LVM "-" as "--", so every dm device
# of the volume contains ${dm_sub}.
node_dm_lines() {
    ksan-node-dm-lines "$1" "${dm_sub}"
}

# Usage: start_samplers <node-before>
# Continuous activation-owner sampling on all nodes plus a dm sampler on
# the (current) source node, both timestamped, into ${temp_dir} files.
start_samplers() {
    local src=$1
    (
        set +o errexit +o xtrace
        while :; do
            printf '%s %s\n' "$( date +%s )" \
                "$( kubectl get --namespace kubusan-system "thinpoollv" "${pv}" -o jsonpath='{.status.activeOnNode}' 2> /dev/null )"
            sleep 2
        done
    ) > "${apm_log}" 2> /dev/null &
    samplers+=( "$!" )
    (
        set +o errexit +o xtrace
        while :; do
            printf '%s %s\n' "$( date +%s )" "$( node_dm_lines "${src}" | tr '\n' ';' )"
            sleep 4
        done
    ) > "${dm_src_log}" 2> /dev/null &
    samplers+=( "$!" )
    dm_logs+=( "${dm_src_log}" )
}

# Usage: stop_samplers
stop_samplers() {
    local pid
    for pid in "${samplers[@]:-}"; do
        [[ -n "${pid}" ]] && kill "${pid}" 2> /dev/null || true
    done
    samplers=()
}

# Best-effort: make the guest writer loop exit (its guard file is checked
# once per iteration) so a failed run does not leave I/O going in a VM
# that survives in the kept-back namespace.  Best-effort LITERALLY -- the
# console outcome is ignored; where a subsequent guest read must see the
# loop actually halted, follow up with wait_writer_stopped.
stop_writer() {
    [[ "${writer_started}" == yes ]] || return 0
    ksan-vm-guest "${vm}" 40 "touch \$HOME/writer.stop" > /dev/null 2>&1 || true
    writer_started=no
}

# Usage: writer_ledger_lines
# Current writer-ledger line count as a bare number; exit 1 when the
# guest is not readable right now.
writer_ledger_lines() {
    local n
    n="$( ksan-vm-guest-out "${vm}" 60 "wc -l < \$HOME/writer.log" 2> /dev/null )" || return 1
    printf '%s\n' "${n//[[:space:]]/}"
}

# Usage: wait_writer_stopped
# Growth-silence check after stop_writer (issue #648): the guard touch is
# best-effort and checked only once per iteration, so stats taken right
# after stop_writer could still catch the writer appending -- separate
# wc/grep passes then describe DIFFERENT ledger states (2026-12-28 round:
# "OK=29 of C=28" with ERR=0).  Re-touch the guard until two reads 3 s
# apart (one guard check plus one iteration at healthy writer speed) show
# an identical line count: between such a pair nothing was appended.
# A wedged writer (dd hung in a suspended stack) freezes the ledger and
# reads as stopped here -- rightly so: the wedge itself is caught by the
# writes-continued-past-the-window assertion, not by this plumbing.
wait_writer_stopped() {
    local attempt prev cur
    for (( attempt = 1; attempt <= 4; attempt++ )); do
        prev="$( writer_ledger_lines 2> /dev/null || true )"
        sleep 3
        cur="$( writer_ledger_lines 2> /dev/null || true )"
        [[ -n "${prev}" && "${prev}" == "${cur}" ]] && return 0
        # Still growing (or the guest was unreadable): the guard touch
        # may never have arrived.  Re-touch directly -- stop_writer's
        # bookkeeping has already flagged the loop as stopped by then.
        ksan-vm-guest "${vm}" 40 "touch \$HOME/writer.stop" > /dev/null 2>&1 || true
    done
    echo "warning: writer ledger still growing after 4 quiet checks (line counts ${prev:-?}/${cur:-?})" >&2
}

cleanup() {
    stop_samplers
    stop_writer
}
trap cleanup EXIT

# Usage: dump_evidence
# Everything a failed verdict needs, into the (suite-captured) test log.
dump_evidence() {
    echo "--- evidence: activation-owner samples (${apm_log}, $( wc -l < "${apm_log}" 2> /dev/null || echo 0 ) lines)"
    head -n 5 "${apm_log}" 2> /dev/null || true
    echo '    ...'
    tail -n 10 "${apm_log}" 2> /dev/null || true
    local log
    for log in "${dm_logs[@]:-}"; do
        [[ -n "${log}" ]] || continue
        echo "--- evidence: dm samples (${log}, $( wc -l < "${log}" 2> /dev/null || echo 0 ) lines)"
        tail -n 15 "${log}" 2> /dev/null || true
    done
    echo '--- evidence: writer log tail'
    ksan-vm-guest-out "${vm}" 90 "tail -n 40 \$HOME/writer.log" 2> /dev/null || true
    echo '--- evidence: node-controller-manager logs (activation/NBD lines)'
    local node pod
    for node in "${node_before:-}" "${node_after:-}"; do
        [[ -n "${node}" ]] || continue
        pod="$( ksan-node-controller-manager-pod "${node}" )"
        [[ -n "${pod}" ]] || continue
        echo "  [${node} ${pod}]"
        kubectl logs --namespace kubusan-system "${pod}" --all-containers --prefix --since=15m 2> /dev/null |
            grep -iE 'handoff|hand-over|deactivat|nbd|export|error' | tail -n 40 || true
    done
}

# Usage: fail <message...>
fail() {
    echo "FAIL: $*" >&2
    dump_evidence || true
    exit 1
}

ksan-stage "Preparing VM namespace \"%s\"..." "${KUBUSAN_VM_NAMESPACE}"
ksan-vm-prepare

ksan-stage 'Importing containerdisk into an RWX Block DataVolume...'
ksan-vm-dv root-rwx ReadWriteMany Block "${KUBUSAN_VM_SIZE}" import
ksan-vm-wait-dv root-rwx 600

ksan-stage 'Booting the VM...'
ksan-vm-create "${vm}" root-rwx LiveMigrate
ksan-vm-start "${vm}"
node_before="$( ksan-vm-node "${vm}" )"
echo "running on ${node_before}"

ksan-stage 'Asserting the VMI is live-migratable (RWX consumer)...'
for condition in LiveMigratable StorageLiveMigratable; do
    if ! ksan-poll 2 61 \
        "[[ \"\$( ksan-vm-condition \"${vm}\" '${condition}' )\" == True ]]"; then
        fail "VMI condition ${condition} is not True: '$( ksan-vm-condition "${vm}" "${condition}" )'"
    fi
done

ksan-stage 'Starting the continuous direct-I/O writer in the guest...'
# Scratch file (all loop writes stay inside real, pre-allocated blocks so
# O_DIRECT never grows the file), then probe whether the guest dd speaks
# oflag=direct; the chosen mode lands in ~/writer.mode and is reported
# with the final stats.
ksan-vm-guest "${vm}" 300 \
    "dd if=/dev/zero of=\$HOME/writer.bin bs=1M count=32 2> /dev/null" \
    "if dd if=/dev/zero of=\$HOME/writer.bin bs=4k count=1 seek=2048 oflag=direct 2> /dev/null; then echo 'oflag=direct conv=notrunc' > \$HOME/writer.mode; else echo 'conv=notrunc,fsync' > \$HOME/writer.mode; fi" \
    "rm -f \$HOME/writer.log \$HOME/writer.stop \$HOME/dd.err"
# One writer iteration per second: timestamped result line per dd, the
# dd stderr captured into the ERR line (busybox has no %N in date, the
# sequence number carries the ordering). nohup keeps the loop alive past
# the console session; the guard file stops it.
# shellcheck disable=SC2016  # $-expansions belong to the guest shell, not to this file
writer_loop='i=0; o=$( cat $HOME/writer.mode ); while [ ! -e $HOME/writer.stop ]; do i=$(( i + 1 )); s=$( date +%s ); if dd if=/dev/zero of=$HOME/writer.bin bs=64k count=1 seek=$(( i % 512 )) $o 2> $HOME/dd.err; then echo "w$i ok t=$s"; else echo "w$i ERR t=$s $( cat $HOME/dd.err )"; fi; sleep 1; done'
# The pkill makes the launch idempotent against a console-session retry
# (a re-run would otherwise leave two loops appending into one log).
ksan-vm-guest "${vm}" 120 \
    "pkill -f writer.mode 2> /dev/null; nohup sh -c '${writer_loop}' > \$HOME/writer.log 2>&1 & echo writer-launched"
writer_started=yes
sleep 8

# Usage: guest_writer_field <field> <stats-text>
# Fields are "<NAME>=<value>" tokens over (up to) two lines; the s/^/ /
# prefix makes the first token of each line parseable, and [[:space:]]
# keeps ERR= from matching inside IOERR=.
guest_writer_field() {
    printf '%s\n' "$2" | sed -n -e 's/^/ /' -e "s/.*[[:space:]]$1=\([^ ]*\).*/\1/p" | head -n 1
}

seq_before="$( ksan-vm-guest-out "${vm}" 120 "tail -n 1 \$HOME/writer.log | cut -d' ' -f1" )" \
    || fail "writer produced no log lines before the migration"
[[ "${seq_before}" =~ ^w[0-9]+$ ]] || fail "writer log malformed before the migration: '${seq_before}'"
seq_n="${seq_before#w}"
(( seq_n >= 5 )) || fail "writer only completed ${seq_n} writes before the migration (steady-state check)"
echo "writer steady state: ${seq_n} writes before the migration"

ksan-stage 'Locating the volume and its activation owner...'
pv="$( kubectl get pvc root-rwx --namespace "${KUBUSAN_VM_NAMESPACE}" -o jsonpath='{.spec.volumeName}' )"
# device-mapper renders LVM "-" as "--": the volume's dm devices all
# contain this substring on whichever node they exist.
dm_sub="${pv//-/--}"
if ! ksan-poll 2 31 \
    "[[ \"\$( kubectl get --namespace kubusan-system thinpoollv \"${pv}\" -o jsonpath='{.status.activeOnNode}' 2> /dev/null )\" == \"${node_before}\" ]]"; then
    fail "activation of ${pv} did not land on the VM's node ${node_before} (setup issue, not a K5 verdict): got '$( kubectl get --namespace kubusan-system thinpoollv "${pv}" -o jsonpath='{.status.activeOnNode}' 2> /dev/null )'"
fi
dm_src_log="${temp_dir}/zio-dm-src-$( date +%s ).log"
start_samplers "${node_before}"
uptime_before="$( ksan-vm-guest-out "${vm}" 120 "cut -d. -f1 /proc/uptime" )"
echo "uptime before migration: ${uptime_before}s"

ksan-stage 'Migrating the VM (virtctl migrate) with the writer running...'
# Migration bookkeeping lives in ksan-vm-migrate-to (tests/kubevirt/lib.sh):
# VMIM cleanup, virtctl migrate, and a phase poll that aborts immediately on
# a Failed VMIM (a Failed VMIM is terminal -- waiting for Succeeded anyway
# burned the whole 300 s budget before reporting what the first sample
# already knew) and dumps the VMIM state on every failure path.  The lib is
# written for "migrate onto <expected node>"; this test only requires the VM
# to have LEFT node_before, so node_before is passed as the expected node
# and the lib's exit-3 ("landed on another node, name on stdout") is the
# success case here, while exit 0 would be the old inline check's failure
# ("VM did not move").  Beyond the replaced lines the lib also re-asserts
# the VMI is Running again after the migration before returning (the hold
# below still checks node constancy on top of that).
t0="$( date +%s )"
rc=0
node_after="$( ksan-vm-migrate-to "${vm}" "${node_before}" )" || rc=$?
case "${rc}" in
0)   fail "VM did not move to another node after live migration (still on ${node_before})" ;;
3)   : ;; # landed elsewhere: the only outcome this test accepts
*)   fail "live migration of ${vm} failed (ksan-vm-migrate-to rc ${rc}, see its output above)" ;;
esac
echo "migration succeeded in $(( $( date +%s ) - t0 ))s"
echo "running on ${node_after} (was ${node_before})"
# The post-hold check below pins the VMIM by name; the lib keeps its own
# local, so re-read the name here (the VMIM object still exists).
vmim="$( kubectl get virtualmachineinstancemigration --namespace "${KUBUSAN_VM_NAMESPACE}" \
    -o "jsonpath={.items[?(@.spec.vmiName==\"${vm}\")].metadata.name}" | tr ' ' '\n' | tail -n 1 )"
start_dm_target() {
    (
        set +o errexit +o xtrace
        while :; do
            printf '%s %s\n' "$( date +%s )" "$( node_dm_lines "${node_after}" | tr '\n' ';' )"
            sleep 4
        done
    ) > "${dm_tgt_log}" 2> /dev/null &
    samplers+=( "$!" )
    dm_logs+=( "${dm_tgt_log}" )
}
dm_tgt_log="${temp_dir}/zio-dm-tgt-$( date +%s ).log"
start_dm_target

# Hold phase: VMI reports migrated+succeeded AND the launcher keeps
# Running on the target for >= 30 s (samplers keep spinning meanwhile).
if ! ksan-poll 2 31 \
    "[[ \"\$( kubectl get virtualmachineinstance \"${vm}\" --namespace '${KUBUSAN_VM_NAMESPACE}' -o jsonpath='{.status.phase}' 2> /dev/null )\" == Running && \"\$( ksan-vm-node \"${vm}\" )\" == \"${node_after}\" ]]"; then
    fail "VMI left the Running phase or the target node ${node_after} during the 60s hold"
fi
completed="$( kubectl get virtualmachineinstance "${vm}" --namespace "${KUBUSAN_VM_NAMESPACE}" \
    -o jsonpath='{.status.migrationState.completed}' 2> /dev/null || true )"
[[ "${completed}" == true ]] || fail "VMI migrationState.completed is '${completed:-unset}', expected true"
vmim_phase="$( kubectl get virtualmachineinstancemigration "${vmim}" --namespace "${KUBUSAN_VM_NAMESPACE}" \
    -o jsonpath='{.status.phase}' 2> /dev/null || true )"
[[ "${vmim_phase}" == Succeeded ]] || fail "migration ${vmim} is no longer Succeeded after the hold (phase: ${vmim_phase:-gone})"

uptime_after="$( ksan-vm-guest-out "${vm}" 120 "cut -d. -f1 /proc/uptime" )"
echo "uptime after migration: ${uptime_after}s (was ${uptime_before}s)"
if (( uptime_after < uptime_before )); then
    fail "guest uptime went backwards: the VM rebooted instead of migrating live"
fi

ksan-stage 'Reading the writer results...'
stop_writer
wait_writer_stopped
# One awk pass over the ledger, one console round trip: every counter
# AND the first/last sequence numbers derive from the SAME read of the
# file, so C, OK, ERR, IOERR, FIRST and LAST can no longer describe
# different ledger states (issue #648: separate wc/grep/head/tail passes
# let a still-running writer append between them; the growth-silence
# check in wait_writer_stopped is the belt, the single pass the
# suspenders).  Classification: "ok"/"ERR" in field 2, EIO text anywhere
# in the line (tolower match replaces grep -i); a line that is neither
# is counted by C only, so corrupt, truncated or duplicated lines still
# break the C==OK assertion below.
# Three output lines, each far below the 80-column console width (the
# pexpect session hard-wraps longer lines into the captured output).
stats="$( ksan-vm-guest-out "${vm}" 300 \
    "awk '{ n++; if (\$2 == \"ok\") ok++; else if (\$2 == \"ERR\") err++; l = tolower(\$0); if (l ~ /input\\/output error|eio/) ioerr++; if (n == 1) first = \$1; last = \$1 } END { printf \"C=%d OK=%d ERR=%d IOERR=%d\nFIRST=%s LAST=%s\n\", n, ok, err, ioerr, first, last }' \$HOME/writer.log; echo MODE=\$( tr \" \" , < \$HOME/writer.mode )" )" \
    || fail "could not read the writer stats from the guest"
c="$( guest_writer_field C "${stats}" )"
ok_n="$( guest_writer_field OK "${stats}" )"
err_n="$( guest_writer_field ERR "${stats}" )"
ioerr_n="$( guest_writer_field IOERR "${stats}" )"
first="$( guest_writer_field FIRST "${stats}" )"
last="$( guest_writer_field LAST "${stats}" )"
mode="$( guest_writer_field MODE "${stats}" )"
echo "writer stats (mode=${mode}): ${stats}"
[[ "${c}" =~ ^[0-9]+$ ]] || fail "writer stats not numeric: '${stats}'"

# Zero failed writes, no EIO anywhere in the guest log.  C, OK and ERR
# come from the same awk pass above, so a mismatch here can no longer be
# a sampling race -- it now strictly means result lines that are neither
# clean successes (OK) nor flagged failures (ERR): malformed or
# duplicated ledger lines.
[[ "${err_n}" == 0 ]] || fail "${err_n} failed guest writes during/around the migration (m0/lab3 baseline: ~34 EIO over ~17 s on the unfixed sequence)"
[[ "${ioerr_n}" == 0 ]] || fail "${ioerr_n} guest log lines mention EIO/Input/output error"
[[ "${ok_n}" == "${c}" ]] || fail "writer result lines are not all successes (OK=${ok_n} of C=${c})"
# Gap-free, strictly increasing sequence: the loop labels lines w1..wN in
# order, so first==w1 and last==w<C> prove nothing was lost or rewound.
[[ "${first}" == w1 ]] || fail "writer log does not start at w1 (starts at '${first}')"
[[ "${last}" == "w${c}" ]] || fail "writer sequence has a gap or reset: ${c} lines but last is '${last}'"
# The writer kept advancing through and past the whole migration+hold
# window (a wedged/suspended dm stack stalls the sequence instead of
# erroring): at least 10 writes after the VMIM reached Succeeded.
(( c >= seq_n + 10 )) || fail "writer made only $(( c - seq_n )) writes from the pre-migration sample (${seq_n}) through migration and the 30s hold (wedged stack?)"

ksan-stage 'Verifying exactly one activation handover...'
if ! ksan-poll 2 31 \
    "[[ \"\$( kubectl get --namespace kubusan-system thinpoollv \"${pv}\" -o jsonpath='{.status.activeOnNode}' 2> /dev/null )\" == \"${node_after}\" ]]"; then
    fail "activation of ${pv} never landed on ${node_after}: '$( kubectl get --namespace kubusan-system thinpoollv "${pv}" -o jsonpath='{.status.activeOnNode}' 2> /dev/null )'"
fi
# Beware: the verdict below compresses the SAMPLER's history, but the poll
# above read the CR directly - the 2 s sampler may not have recorded
# the target node by the time stop_samplers kills it, and the history
# then compresses to the source node alone (second verify run:
# migration and [acm3] were correct, only "got: acm1" was sampled).
# Wait for the sample to exist instead of racing a single stop.
if ! ksan-poll 2 31 "awk -v n='${node_after}' '\$2 == n { found = 1 } END { exit !found }' '${apm_log}'"; then
    stop_samplers
    fail "the activation-owner sampler never recorded ${node_after} although the CR reports it (sampling race, F9): last samples: $( tail -n 3 "${apm_log}" 2> /dev/null | tr '\n' ';' )"
fi
stop_samplers
sleep 1   # let a sampler tick that was mid-printf finish its line
handoff="$( awk '$2 != "" && $2 != prev { print $2; prev=$2 }' "${apm_log}" )"
# shellcheck disable=SC2086  # deliberate word splitting: node names, one per line
if [[ "$( printf '%s\n' ${handoff} )" != "$( printf '%s\n' "${node_before}" "${node_after}" )" ]]; then
    fail "activation history is not a single ${node_before} -> ${node_after} handover (got: $( printf '%s ' ${handoff} ); samples: ${apm_log})"
fi
echo "activation handed over exactly once: ${node_before} -> ${node_after}"

ksan-stage 'Verifying the volume consumer bookkeeping after the migration...'
if ! ksan-poll 2 31 "
    nodes=\$( volume_attached_nodes '${pv}' )
    list_has \"${node_after}\" \"\${nodes}\" && ! list_has \"${node_before}\" \"\${nodes}\"
"; then
    fail "volume ${pv} is not attached only on ${node_after}: attachedToNodes='$( volume_attached_nodes "${pv}" | tr ' ' ',' )'"
fi

# The NbdExport must leave nothing on the source node: either the export
# CR is gone (single consumer, no remote client needed) or it now serves
# from the target without the source as client (shared export_clean,
# tests/t/lib/vm-hygiene.sh).
if ! ksan-poll 2 31 "export_clean '${pv}' '${node_before}' '${node_after}'"; then
    export_name="$( kubectl get --namespace kubusan-system volume "${pv}" -o jsonpath='{.status.nbdExport}' 2> /dev/null || true )"
    fail "NbdExport ${export_name:-<none>} still references ${node_before} after the migration: host='$( kubectl get --namespace kubusan-system nbdexport "${export_name}" -o jsonpath='{.spec.host}' 2> /dev/null || true )' clients='$( kubectl get --namespace kubusan-system nbdexport "${export_name}" -o jsonpath='{.spec.clients}' 2> /dev/null || true )'"
fi

ksan-stage 'Verifying the source node holds no open dm device for the volume...'
# The check itself is the shared dm_source_closed (tests/t/lib/vm-hygiene.sh):
# a leftover NBD client or half-torn-down dm stack on the source keeps a
# device with open count > 0 (the #60/#73 family signature); device gone
# entirely is the normal healthy end state.
if ! ksan-poll 2 31 "dm_source_closed '${dm_sub}' '${node_before}'"; then
    fail "source node ${node_before} still holds an open device-mapper device for ${pv}: $( node_dm_lines "${node_before}" || true )"
fi

ksan-stage 'Tearing down...'
ksan-vm-stop "${vm}"
ksan-vm-cleanup
trap - EXIT

echo "PASS: zero-EIO live migration: ${node_before} -> ${node_after}, ${c} guest writes (mode=${mode}, OK=${ok_n}, ERR=0, EIO=0, sequence w1..w${c} gap-free), single activation handover, no leftover export or open dm device on ${node_before}"
