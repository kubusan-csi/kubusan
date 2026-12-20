#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Stale-lockspace self-heal scenario (issue #491) against an EXTERNAL
# cluster reached via kubectl/oc — the live twin of the unit fixtures in
# internal/manager/node/stalelock_test.go.  Manufactures the GHOST
# lockspace a re-used LUN brings into a fresh KubuSAN install (the
# ocp4bm incident that wedged the storage wizard with
# "vgcreate ... failed with exit code 5: Global lock failed: error -218")
# and proves the setup executor heals it WITHOUT manual intervention:
# the KubuSanStorage CR reaches Setup=True and names the ghost in a
# StaleLockspaceCleared event (internal/manager/node/stalelock.go).
#
# Ghost mechanics (issue #491, internal/lockd/leases.go, stalelock.go):
#   1. Create a shared VG $KSAN_GHOST_VG on a spare, test-exclusive LUN
#      with the docs/1 canon — `lvm vgcreate --config
#      'global { use_lvmlockd = 1 }' --devicesfile <vg> --shared <vg>`
#      run on the host through `oc debug node/... -- nsenter -a -t 1`
#      (the same VG-via-the-driver's-lockd mechanism olm-upgrade.sh
#      uses, which also side-steps the host_id trap) — then
#      vgimportdevices on EVERY node so each node's lockd lease keeper
#      (devices files are its only VG discovery, leases.go) re-locks
#      the VG forever.  That is exactly the incident's "teardown left
#      /etc/lvm/devices/<vg> files behind" state.
#   2. Destroy only the on-disk reality: dd-zero the LUN's first 16 MiB
#      (LVM label area + metadata area + the lease extents of the
#      <vg>-lvmlock LV) WITHOUT vgremove and WITHOUT lvmlockctl --kill.
#      The registrations, the devices files and the lease dm devices
#      survive over dead backing store: a ghost.  The incident wiped
#      the header inside the setup's own pvcreate, i.e. while the lease
#      was live; wiping under the running lease keeper reaches the same
#      reality from outside.
#   3. The poison: the ghost's lease LV is the sanlock GLOBAL lock's
#      carrier (the ghost is the first sanlock VG the lock stack ever
#      served on the cluster).  Carrier dead-but-registered makes every
#      global-lock operation answer "Global lock failed: error -218"
#      forever (upstream pattern RH#1271299/#1271291).
#
# HONESTY RULE (pre-fix provability): this test verifies the FIX.
# Whether the ghost really blocks the canonical vgcreate WITHOUT the
# fix is decided at run time by a probe (scenario step 1): the
# UNTOUCHED canonical bootstrap vgcreate for the target VG is attempted
# directly on the host.  A "-218 / Global lock failed" answer proves
# the pre-fix wedge for this cluster (proven-block=yes; the probe
# creates nothing, so the wizard still has the full job to do).  If the
# probe SUCCEEDS the poison did not reproduce here (e.g. another live
# shared VG still carries the global lock, or this kernel/lvm2 pair
# tolerates the dead carrier) — the run then verifies the fix-present
# behaviour only (ghost cleared, Setup=True, event) and says
# proven-block=no; a PASS always requires the heal evidence, the
# proven-block line only qualifies what the run proves about the OLD
# behaviour.  Note the ghost VG is deliberately NAMED DIFFERENTLY from
# the target VG, replicating the incident: the -218 stems from the
# LOCKSPACE of the old name blocking lvmlockd's global lock, so ANY
# new vgName fails.
#
# Usage: KUBECONFIG=... tests/stale-lockspace-external.sh <prepare|scenario|cleanup>
#   prepare   manufacture the ghost state and verify it (no CR yet)
#   scenario  prepare-if-needed + pre-fix probe + create the
#             KubuSanStorage CR + verify the self-heal + cleanup
#   cleanup   delete the CR, clear ghost/target lockspaces on every
#             node (the issue's cure verbs), wipe the spare LUN clean
# Prints 'STALE-LOCKSPACE RESULT: PASS|FAIL' as the final line of the
# scenario.  KSAN_KEEP=1 keeps the scenario's resources for inspection.
#
# Environment:
#   KSAN_GHOST_DEVICE  spare WHOLE block device, exclusive to this
#                      test, visible on every driver node (default /dev/sdf)
#   KSAN_GHOST_VG      ghost VG name (default ghostsrc-vg)
#   KSAN_TARGET_VG     wizard-managed VG name (default livetgt-vg)
#   KSAN_NS            driver namespace (default kubusan-system)
#
# NEVER point KSAN_GHOST_DEVICE at a disk KubuSAN or the nodes use: the
# script refuses mounted disks, disks with mounted partitions and PVs of
# foreign volume groups, but the spare-LUN contract is the operator's
# responsibility.  Run it AFTER the e2e suite: a poisoned global lock
# affects every storage setup on the cluster while it lasts.

set -o errexit -o pipefail -o nounset

NS="${KSAN_NS:-kubusan-system}"
GHOST="${KSAN_GHOST_VG:-ghostsrc-vg}"
TARGET="${KSAN_TARGET_VG:-livetgt-vg}"
DEV="${KSAN_GHOST_DEVICE:-/dev/sdf}"
K="${KUBECONFIG:-}"
[[ -n "$K" ]] || { echo "KUBECONFIG required" >&2; exit 1; }

# Shared helpers (k, log) — same lib as tests/takeover-external.sh and
# tests/power-fail-external.sh; the crash machinery itself stays unused
# here (this scenario never touches node uptime).
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=t/lib/crash.sh
source "${script_dir}/t/lib/crash.sh"

# The canonical manual lvm config mirror (olm-upgrade.sh VG-creation
# canon; the driver's own Lvm wrapper injects the superset,
# config.LvmLockdConfig).
LVMCFG='global { use_lvmlockd = 1 }'

RUNNING_SCENARIO=0
PROVEN_BLOCK="unknown"   # yes | no | unknown — set by scenario's probe

die() { # <one-line reason> — loud; inside a scenario this IS the verdict
    echo "STALE-LOCKSPACE: FAILED: $*" >&2
    if (( RUNNING_SCENARIO )); then
        echo "STALE-LOCKSPACE RESULT: FAIL ($1)"
    fi
    exit 1
}

# --- cluster access ---------------------------------------------------------

o() { oc --kubeconfig "$K" "$@"; }

host_exec() { # <node> <sh-command-string> — host execution through
    # `oc debug node/... -- nsenter -a -t 1 -- sh -c '...'` (the docs/13
    # pattern; plain `chroot /host -- ...` argument passing mangles on
    # this toolchain).  Single attempt; callers classify the exit.
    o debug "node/$1" --quiet -- nsenter -a -t 1 -- sh -c "$2"
}

on_host() { # <node> <sh-command-string> — host_exec for MUTATIONS,
    # retrying transient debug-pod scheduling failures.  Read-only
    # probes must use host_exec directly: a deliberate non-zero answer
    # (VG not found, no signature) is data, not a scheduling blip, and
    # must not pay three debug pods for it.
    local n="$1" cmd="$2" _i
    for _i in 1 2 3; do
        if host_exec "$n" "$cmd"; then
            return 0
        fi
        sleep 10
    done
    return 1
}

ready_nodes() {
    k get nodes --no-headers 2>/dev/null \
        | awk '$2 == "Ready" || $2 == "Ready,SchedulingDisabled" {print $1}'
}

lockd_pod() { # <node> — the KubuSAN lock stack pod on that node
    k -n "$NS" get pods -l app.kubernetes.io/component=lockd \
        --field-selector "spec.nodeName=$1" -o jsonpath='{.items[0].metadata.name}' 2>/dev/null
}

lockctl() { # <node> [lvmlockctl args...] — lvmlockctl is guaranteed
    # present inside the lockd container (stalelock.go's lvmlockctlInfoDump
    # reaches for the same binary the same way).
    local p
    p=$(lockd_pod "$1"); shift
    [[ -n "$p" ]] || { echo "no kubusan-lockd pod on $1" >&2; return 1; }
    k -n "$NS" exec "$p" -c lockd -- lvmlockctl "$@"
}

lockspace_registered() { # <node> <vg> — lvmlockd still knows the lockspace
    lockctl "$1" --info 2>/dev/null | grep -Eq "^VG $2( |$)"
}

vg_readable_here() { # <node> <vg> — the host's lvm reads the VG metadata
    # through the driver's own --devicesfile lens (stalelock.go vgReadGone).
    host_exec "$1" "lvm vgs --config '$LVMCFG' --devicesfile $2 $2 --noheadings -o vg_name" 2>/dev/null \
        | grep -qw "$2"
}

device_wwid() { # <node> — the canonical storage id the CR stores
    local w
    w=$(host_exec "$1" "lsblk -dno WWN $DEV" 2>/dev/null | tr -d '[:space:]' | tr '[:upper:]' '[:lower:]')
    w=${w#0x}
    if [[ -z "$w" ]]; then
        w=$(host_exec "$1" "cat /sys/block/$(basename "$DEV")/device/wwid" 2>/dev/null \
            | tr -d '[:space:]' | tr '[:upper:]' '[:lower:]')
        w=${w#0x}
    fi
    [[ -n "$w" ]] || return 1
    printf '%s\n' "$w"
}

# --- prerequisites -----------------------------------------------------------

# The owning VG of a PV on the spare device ("" = no PV label;
# "unknown" = spare PV without sysid; anything else = foreign VG).
spare_pv_vg() { # <node>
    # Unscoped scan on purpose (commands.LvmUnscoped posture): the
    # device may belong to no devices file at all.
    # pvs reports a missing PV as a "Failed to find physical volume"
    # sentence ON STDOUT; only VG-shaped words count as an owner.
    host_exec "$1" "lvm pvs --config 'global { use_lvmlockd = 0 } devices { use_devicesfile = 0 }' --noheadings --separator , -o vg_name $DEV" 2>/dev/null \
        | head -1 | tr -d ' ' | grep -E '^[A-Za-z0-9._+-]+$' || true
}

require_prereqs() {
    command -v oc >/dev/null || die "oc not in PATH (host exec goes through oc debug)"
    command -v kubectl >/dev/null || die "kubectl not in PATH"
    k get nodes >/dev/null 2>&1 || die "cluster unreachable with KUBECONFIG=$K"
    [[ "$GHOST" != "$TARGET" ]] || die "KSAN_GHOST_VG and KSAN_TARGET_VG must differ (the incident's -218 needs a ghost of a FOREIGN name)"

    # The KubuSAN driver must be deployed with its lock stack (docs/5
    # manifest install: kubusan-system or kubusan-storage).
    local n ready=0
    for n in $(ready_nodes); do
        [[ -n "$(lockd_pod "$n")" ]] && ready=$((ready + 1))
    done
    (( ready > 0 )) || die "no kubusan-lockd pod on any Ready node — deploy the driver (with lockd) first, e.g. tests/run.sh … deploy"
    if ! k -n "$NS" get pods -l app.kubernetes.io/component=csi-node-plugin --no-headers 2>/dev/null | grep -q .; then
        die "no csi-node-plugin pods in $NS — the KubuSAN driver is not deployed there (KSAN_NS?)"
    fi

    # The spare device contract: present everywhere, whole, unmounted,
    # no foreign VG on it.
    local name mnt
    for n in $(ready_nodes); do
        name=$(host_exec "$n" "lsblk -dn -o NAME $DEV" 2>/dev/null || true)
        [[ "$name" == "$(basename "$DEV")" ]] \
            || die "device $DEV not visible on node $n (KSAN_GHOST_DEVICE?)"
        mnt=$(host_exec "$n" "lsblk -npo MOUNTPOINT $DEV" 2>/dev/null || true)
        [[ -z "$mnt" ]] || die "device $DEV (or a partition of it) is mounted on $n — this is not a spare"
    done
    local vg; vg=$(spare_pv_vg "$(ready_nodes | head -1)")
    if [[ -n "$vg" && "$vg" != "unknown" && "$vg" != "$GHOST" && "$vg" != "$TARGET" ]]; then
        die "device $DEV is a PV of foreign volume group $vg — refusing to touch it"
    fi

    # Ghost/target must not already be live VGs somewhere (this test
    # never removes a live VG).
    for n in $(ready_nodes); do
        if vg_readable_here "$n" "$TARGET"; then
            die "VG $TARGET already exists on $n — pick another KSAN_TARGET_VG"
        fi
    done
}

# --- ghost machinery ----------------------------------------------------------

clear_lockspace_everywhere() { # <vg> — the issue's per-node cure verbs,
    # idempotent everywhere (mirrors clearStaleGhostVG in stalelock.go).
    # The live-verified recipe (2026-12-20): lvmlockctl --drop <vg>
    # --stderr.  NOT --kill --force: that --force TAKES an argument
    # (0|1), swallows the VG name and exits 0 while the lockspace stays
    # registered.  Then dmsetup remove of the dm-ESCAPED carrier name
    # (lvm2 turns '-' into '--': ghostsrc-vg -> ghostsrc--vg-lvmlock),
    # and only after the ghost is purged the stale devices file — wipe
    # gate last of all (the caller's wipe_spare).
    local n vg="$1" esc p
    esc=${vg//-/--}
    for n in $(ready_nodes); do
        # Drop the registration in the daemon's own namespaces (the
        # KubuSAN pair runs lvmlockd --foreground; no daemon there
        # means nothing registered, tolerate it).
        on_host "$n" "pid=\$(pgrep -f 'lvmlockd --foreground' | head -1); if [ -n \"\$pid\" ]; then nsenter -t \"\$pid\" --mount --net lvmlockctl --drop $vg --stderr; fi; true" >/dev/null 2>&1 || true
        # Same verb through the lockd container as belt-and-braces
        # (covers a host-managed daemon the pgrep pattern misses).
        p=$(lockd_pod "$n" || true)
        if [[ -n "$p" ]]; then
            k -n "$NS" exec "$p" -c lockd -- lvmlockctl --drop "$vg" --stderr >/dev/null 2>&1 || true
        fi
        # The dm carrier: escaped spelling first (the real device for
        # hyphenated VG names), raw second; both tolerate gone-by-now.
        on_host "$n" "dmsetup remove ${esc}-lvmlock 2>/dev/null; dmsetup remove ${vg}-lvmlock 2>/dev/null; true" >/dev/null 2>&1 || true
        # Food source last: never delete the devices file of a ghost
        # that is still registered or still holds its carrier.
        on_host "$n" "rm -f /etc/lvm/devices/$vg" >/dev/null 2>&1 || true
    done
}

wipe_spare() { # wipe the test-owned LUN remnants on every node — ONLY
    # ever $DEV, and only while it holds no foreign VG (the guard re-runs
    # here because cleanup can be called on interrupted runs).
    local first vg
    first=$(ready_nodes | head -1)
    vg=$(spare_pv_vg "$first" || true)
    if [[ -n "$vg" && "$vg" != "unknown" && "$vg" != "$GHOST" && "$vg" != "$TARGET" ]]; then
        log "REFUSING to wipe $DEV: it is a PV of foreign volume group $vg"
        return 1
    fi
    on_host "$first" "wipefs -a $DEV && blockdev --flushbufs $DEV" >/dev/null 2>&1 || true
    local n
    for n in $(ready_nodes); do
        on_host "$n" "blockdev --rereadpt $DEV 2>/dev/null; lvm pvscan --cache 2>/dev/null; true" >/dev/null 2>&1 || true
    done
}

ghost_state() { # 0 = prepared ghost (registered somewhere, gone from lvm
    # everywhere), 1 = absent, 2 = live VG (never ours)
    local n any_registered=0
    for n in $(ready_nodes); do
        if vg_readable_here "$n" "$GHOST"; then
            return 2
        fi
        lockspace_registered "$n" "$GHOST" && any_registered=1
    done
    (( any_registered )) && return 0
    return 1
}

prepare() {
    require_prereqs
    ghost_state && { log "ghost lockspace $GHOST already prepared — nothing to do"; return 0; }
    local st=$?
    (( st == 1 )) || die "VG $GHOST is a LIVE volume group somewhere — this test never removes live VGs; pick another KSAN_GHOST_VG"

    # Start from a clean LUN (remnants of an earlier test run).
    local fstype
    fstype=$(host_exec "$(ready_nodes | head -1)" "lsblk -dn -o FSTYPE $DEV" 2>/dev/null || true)
    [[ -z "$fstype" ]] || log "clearing test-owned remnants on $DEV (signature: $fstype)"
    clear_lockspace_everywhere "$GHOST"
    clear_lockspace_everywhere "$TARGET"
    wipe_spare || die "cannot start from a clean spare $DEV"

    local first; first=$(ready_nodes | head -1)
    log "creating ghost source VG $GHOST on $DEV (node $first, docs/1 canon via nsenter)"
    on_host "$first" "lvm vgcreate --config '$LVMCFG' --devicesfile $GHOST --shared $GHOST $DEV" >/dev/null \
        || die "vgcreate $GHOST on $DEV failed (see the oc debug output above)"

    local n
    for n in $(ready_nodes); do
        # The incident's leftover state: the per-VG devices file on
        # EVERY node — vgimportdevices is exactly what LockspaceStarter
        # would have left behind after a proper deployment; the sloppy
        # teardown then forgot to delete it again.
        on_host "$n" "lvm vgimportdevices --config '$LVMCFG' --devicesfile $GHOST $GHOST" >/dev/null \
            || die "vgimportdevices $GHOST on $n failed"
    done

    # Let the lease keepers (5 s interval, leases.go) lock-start the VG
    # so every node's lvmlockd registers it and the <ghost>-lvmlock
    # lease devices exist.
    local deadline=$(( SECONDS + 180 )) reg
    while (( SECONDS < deadline )); do
        reg=0
        for n in $(ready_nodes); do
            lockspace_registered "$n" "$GHOST" && reg=$((reg + 1))
        done
        (( reg >= 1 )) && break
        sleep 5
    done
    (( reg >= 1 )) || die "no node's lvmlockd registered $GHOST after vgcreate + vgimportdevices"
    (( reg == $(ready_nodes | wc -l) )) || log "WARNING: $GHOST registered on $reg of $(ready_nodes | wc -l) nodes (heal proof needs only the executor's node, but full coverage is the faithful incident shape)"

    # The sloppy destroy: wipe the on-disk VG under the live lease —
    # NO vgremove, NO lvmlockctl --kill, NO deactivation (the incident
    # wiped the header while the lease was live; see the header note).
    log "destroying $GHOST the sloppy way: dd-zeroing the first 16 MiB of $DEV"
    on_host "$first" "dd if=/dev/zero of=$DEV bs=1M count=16 oflag=direct 2>/dev/null || { dd if=/dev/zero of=$DEV bs=1M count=16 && sync; }; blockdev --flushbufs $DEV" >/dev/null \
        || die "could not zero the label area of $DEV"
    for n in $(ready_nodes); do
        on_host "$n" "blockdev --rereadpt $DEV 2>/dev/null; lvm pvscan --cache 2>/dev/null; true" >/dev/null 2>&1 || true
    done

    # The ghost truth: gone from LVM metadata everywhere, still
    # registered in at least the executor's reach.
    for n in $(ready_nodes); do
        if vg_readable_here "$n" "$GHOST"; then
            die "$GHOST still reads as a VG on $n after the wipe — ghost not manufactured"
        fi
    done
    reg=0
    for n in $(ready_nodes); do
        lockspace_registered "$n" "$GHOST" && reg=$((reg + 1))
    done
    (( reg >= 1 )) || die "the wipe also dropped every lvmlockd registration — no ghost to heal (registered on 0 nodes)"
    log "ghost lockspace $GHOST prepared: LVM metadata gone, registration alive on $reg node(s), devices files in place"
}

# --- scenario ------------------------------------------------------------------

probe_prefix_block() { # run the UNTOUCHED canonical bootstrap vgcreate
    # once; its failure with -218 proves the wedge the fix removes.
    local first out rc=0
    first=$(ready_nodes | head -1)
    log "probing the pre-fix block: canonical vgcreate $TARGET on $DEV (node $first)"
    out=$(host_exec "$first" "lvm vgcreate --config '$LVMCFG' --devicesfile $TARGET --shared $TARGET $DEV" 2>&1) || rc=$?
    if (( rc == 0 )); then
        # No poison on this cluster: the probe already created the VG;
        # the wizard's bootstrap then answers "already exists" (the
        # driver's alreadyDone path) while the pre-flight still clears
        # the ghost — the run keeps its heal value, loses its
        # pre-fix-block proof.
        PROVEN_BLOCK=no
        log "probe vgcreate SUCCEEDED — poison did not reproduce here; verifying fix-present behaviour only (proven-block=no)"
    elif grep -Eq "Global lock failed|error -218|invalid lockspace" <<<"$out"; then
        PROVEN_BLOCK=yes
        log "probe blocked with '$(head -1 <<<"$out")' — the pre-fix wedge is PROVEN on this cluster"
    elif grep -Eq "Can't open .* exclusively|Error opening device" <<<"$out"; then
        # Same wedge, one layer down: the ghost's -lvmlock dm carrier is
        # alive and holds the LUN exclusively, so no verb can even read
        # the device.  The fix's cure verbs (lvmlockctl --drop, dmsetup
        # remove of the dm-escaped <vg>-lvmlock carrier) target exactly
        # this state, so a ghost that blocks ANY vgcreate on the LUN is
        # faithful; only the lvm2 layer that notices first differs from
        # the incident's -218 wording.
        PROVEN_BLOCK=yes
        log "probe blocked by the ghost's live dm carrier ('$(head -1 <<<"$out")') — pre-fix wedge PROVEN (exclusive-open layer)"
    else
        die "probe vgcreate failed with an unexpected error (ghost not faithful?): $(head -3 <<<"$out" | tr '\n' ' ')"
    fi
}

wait_setup_true() { # [timeout] — the wizard's own success condition
    local t="${1:-600}" st reason deadline
    deadline=$(( SECONDS + t ))
    while (( SECONDS < deadline )); do
        st=$(k -n "$NS" get "kubusanstorage.kubusan.io/$TARGET" \
            -o jsonpath='{.status.conditions[?(@.type=="Setup")].status}' 2>/dev/null || true)
        reason=$(k -n "$NS" get "kubusanstorage.kubusan.io/$TARGET" \
            -o jsonpath='{.status.conditions[?(@.type=="Setup")].reason}' 2>/dev/null || true)
        if [[ "$st" == True ]]; then
            log "Setup=True (reason: $reason)"
            return 0
        fi
        sleep 10
    done
    return 1
}

heal_evidence() { # the StaleLockspaceCleared event on the CR (preferred)
    # or the node controller's heal log line (stalelock.go).
    if k -n "$NS" get events --field-selector "reason=StaleLockspaceCleared" -o wide 2>/dev/null \
            | grep -q "$TARGET"; then
        k -n "$NS" get events --field-selector "reason=StaleLockspaceCleared" -o wide 2>/dev/null \
            | grep "$TARGET" | tail -1 | cut -c1-200 >&2
        return 0
    fi
    local p
    for p in $(k -n "$NS" get pods \
            -l 'app.kubernetes.io/component in (csi-node-plugin,node-controller-manager)' \
            -o jsonpath='{.items[*].metadata.name}' 2>/dev/null); do
        if k -n "$NS" logs "$p" --all-containers --since=30m 2>/dev/null \
                | grep -q "cleared a stale lockspace"; then
            return 0
        fi
    done
    return 1
}

scenario() {
    RUNNING_SCENARIO=1
    # ghost_state: 0 = already prepared, 1 = absent, 2 = live VG
    # (prepare() then re-detects it and dies with its own loud verdict).
    ghost_state >/dev/null 2>&1 || prepare

    probe_prefix_block

    local wwid; wwid=$(device_wwid "$(ready_nodes | head -1)") \
        || die "no WWID for $DEV — the KubuSanStorage CR needs the canonical device id"
    log "creating KubuSanStorage $TARGET (vgName=$TARGET, device=$DEV wwid=$wwid, enableSetup=true)"
    k apply -f - <<EOF || die "could not create the KubuSanStorage CR"
apiVersion: kubusan.io/v1alpha1
kind: KubuSanStorage
metadata:
  name: $TARGET
  namespace: $NS
spec:
  vgName: $TARGET
  enableSetup: true
  devices:
  - wwid: "$wwid"
    allowExistingContent: true
EOF

    wait_setup_true 600 || {
        local errs
        errs=$(k -n "$NS" get "kubusanstorage.kubusan.io/$TARGET" \
            -o jsonpath='{range .status.nodes[*]}{.name}={.setupError}; {end}' 2>/dev/null || true)
        die "Setup never reached True (600s); setupErrors: ${errs:-none}"
    }

    if ! heal_evidence; then
        if [[ "$PROVEN_BLOCK" == yes ]]; then
            die "setup succeeded despite a PROVEN -218 block but no StaleLockspaceCleared evidence — the heal did not run as designed"
        fi
        die "setup succeeded but no StaleLockspaceCleared event/heal log line found — the self-heal left no trail"
    fi

    local vgsize
    vgsize=$(k -n "$NS" get "kubusanstorage.kubusan.io/$TARGET" -o jsonpath='{.status.vg.sizeBytes}' 2>/dev/null || true)
    log "VG $TARGET onboarded (status.vg.sizeBytes=${vgsize:-?}), ghost $GHOST self-healed, proven-block=$PROVEN_BLOCK"
    if [[ "$PROVEN_BLOCK" == yes ]]; then
        echo "STALE-LOCKSPACE RESULT: PASS (ghost lockspace cleared, Setup=True, pre-fix -218 block proven by the probe)"
    else
        echo "STALE-LOCKSPACE RESULT: PASS (ghost lockspace cleared, Setup=True; proven-block=no: this run verifies the fix-present behaviour only)"
    fi
}

# --- cleanup ---------------------------------------------------------------------

cleanup() {
    k -n "$NS" delete "kubusanstorage.kubusan.io/$TARGET" --ignore-not-found --wait=true >/dev/null 2>&1 || true
    clear_lockspace_everywhere "$GHOST"
    clear_lockspace_everywhere "$TARGET"
    wipe_spare || log "WARNING: leftover remnants on $DEV — inspect it manually"
    log "cleanup done (CR, both lockspaces and all $DEV remnants removed; CRDs and the driver install untouched)"
}

main() {
    local sc="${1:-}"
    case "$sc" in
        prepare)  prepare ;;
        scenario)
            RUNNING_SCENARIO=1
            if [[ "${KSAN_KEEP:-0}" != 1 ]]; then
                trap 'cleanup >/dev/null 2>&1 || true' EXIT
            fi
            scenario ;;
        cleanup)  cleanup ;;
        *) echo "usage: $0 <prepare|scenario|cleanup>" >&2; exit 2 ;;
    esac
}

main "$@"
