#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Forced takeover scenario (issue #65) against an EXTERNAL cluster reached
# via kubectl (hard-crash machinery shared with tests/power-fail-external.sh:
# privileged sysrq pod + bootID proof).
#
# Scenario: writer pod (fsync counter loop) on a plain RWO filesystem PVC
# runs on node V.  V is hard-crashed and stays down.  The writer pod is
# force-deleted and the Kubusan Volume CR is annotated with
# kubusan.io/force-activate=<survivor>.  The survivor node must
# take over activation (event ActivationForcedTakeover), the writer must
# reach Running on the survivor with the data intact, and after V reboots
# its node controllers must stand down (no deactivation of the volume, no
# fight with the new owner).
#
# Usage: KUBECONFIG=... tests/takeover-external.sh <takeover|cleanup>
# Prints 'TAKEOVER RESULT: PASS|FAIL' as the final line of the scenario.

set -o errexit -o pipefail -o nounset

NS=kubusan-system
K="${KUBECONFIG:-}"
[[ -n "$K" ]] || { echo "KUBECONFIG required" >&2; exit 1; }

k() { kubectl --kubeconfig "$K" "$@"; }
log() { echo "[$(date +%H:%M:%S)] $*" >&2; }

CRASH_IMAGE="${CRASH_IMAGE:-quay.io/fedora/fedora-minimal:44}"
OLD_BOOTID=""
PVC=to-data

node_of() { k get "$1" -n "${2:-default}" -o jsonpath='{.spec.nodeName}' 2>/dev/null; }
node_bootid() { k get node "$1" -o jsonpath='{.status.nodeInfo.bootID}' 2>/dev/null; }

# --- hard-crash machinery (same pattern as tests/power-fail-external.sh) --

ensure_priv_scc() {
    k create serviceaccount pfe-crash --dry-run=client -o yaml | k apply -f - >/dev/null 2>&1 || true
    k adm policy add-scc-to-user privileged -z pfe-crash >/dev/null 2>&1 || true
}

crash_node() { # <node> — hard reboot via sysrq, executor pod dies with the node
    OLD_BOOTID=$(node_bootid "$1")
    log "crashing node $1 (sysrq-b, bootID $OLD_BOOTID)"
    ensure_priv_scc
    k apply -f - <<EOF >/dev/null
apiVersion: v1
kind: Pod
metadata: { name: pfe-crash, labels: { app: pfe-crash } }
spec:
  serviceAccountName: pfe-crash
  nodeName: $1
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
  - name: crash
    image: $CRASH_IMAGE
    command: [chroot, /host, sh, -c,
      "echo 1 > /proc/sys/kernel/sysrq; sync; sleep 3; echo b > /proc/sysrq-trigger"]
    securityContext: { privileged: true }
    volumeMounts: [{ name: host, mountPath: /host }]
  volumes: [{ name: host, hostPath: { path: / } }]
EOF
}

wait_crash_evidence() { # <node> [timeout] — power-fail-external.sh pattern:
    # the crash counts as proven by a bootID change OR an observed
    # NotReady/Unknown; fast bare-metal reboots may never show NotReady.
    local n="$1" t="${2:-300}" deadline cond b
    deadline=$(( SECONDS + t ))
    log "waiting for crash evidence on $n: bootID change (was $OLD_BOOTID) or NotReady (<=${t}s)"
    while (( SECONDS < deadline )); do
        cond=$(k get node "$n" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true)
        if [[ "$cond" == "False" || "$cond" == "Unknown" ]]; then
            log "crash proven: node observed $cond"
            return 0
        fi
        b=$(node_bootid "$n")
        if [[ -n "$OLD_BOOTID" && -n "$b" && "$b" != "$OLD_BOOTID" ]]; then
            log "crash proven: bootID changed $OLD_BOOTID -> $b (node rebooted fast)"
            return 0
        fi
        sleep 3
    done
    echo "node $n showed NO crash evidence (NotReady or bootID change) within ${t}s" >&2
    return 1
}

wait_node_ready() { # <node> [timeout] — requires OBSERVED reboot (bootID proof)
    local n="$1" t saw_down=0 deadline cond b
    t="${2:-600}"
    deadline=$(( SECONDS + t ))
    log "waiting for node $n to reboot and return Ready (<=${t}s)"
    while (( SECONDS < deadline )); do
        cond=$(k get node "$n" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true)
        [[ "$cond" == False || "$cond" == Unknown ]] && saw_down=1
        b=$(node_bootid "$n")
        if [[ -n "$OLD_BOOTID" && -n "$b" && "$b" != "$OLD_BOOTID" ]]; then
            log "node $n rebooted (bootID $b)"
            saw_down=1
        fi
        if (( saw_down )) && [[ "$cond" == True ]]; then
            sleep 10
            return 0
        fi
        sleep 3
    done
    echo "node $n showed NO reboot evidence (NotReady or bootID change) within ${t}s" >&2
    return 1
}

# --- workload ----------------------------------------------------------------

wait_pvc_bound() { # <pvc> [ns]
    local deadline=$(( SECONDS + ${PVC_WAIT:-180} ))
    until k get pvc "$1" -n "${2:-default}" -o jsonpath='{.status.phase}' 2>/dev/null | grep -q Bound; do
        (( SECONDS < deadline )) || { echo "pvc $1 never bound" >&2; return 1; }
        sleep 2
    done
}

make_pvc() { # <name> [size]
    k apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: { name: $1 }
spec:
  accessModes: ["ReadWriteOnce"]
  storageClassName: kubusan-thin
  resources: { requests: { storage: "${2:-2Gi}" } }
EOF
}

start_writer() { # <pvc> — Deployment so the pod is rescheduled automatically
    k apply -f - <<EOF
apiVersion: apps/v1
kind: Deployment
metadata: { name: to-writer, labels: { app: to-writer } }
spec:
  replicas: 1
  selector: { matchLabels: { app: to-writer } }
  template:
    metadata: { labels: { app: to-writer } }
    spec:
      containers:
      - name: w
        image: $CRASH_IMAGE
        command: [sh, -c]
        args:
        - |
          i=0
          while true; do
            i=\$((i+1))
            echo "cycle \$i \$RANDOM" > /data/counter.txt
            sync /data/counter.txt 2>/dev/null || sync
            sleep 1
          done
        volumeMounts: [{ name: data, mountPath: /data }]
        securityContext: { runAsUser: 0 }
      volumes:
      - name: data
        persistentVolumeClaim: { claimName: $1 }
EOF
}

writer_pod() { k get pods -l app=to-writer -o jsonpath='{.items[0].metadata.name}' 2>/dev/null; }
writer_node() { node_of "pod/$(writer_pod)" default; }
writer_phase() { k get pod "$(writer_pod)" -o jsonpath='{.status.phase}' 2>/dev/null; }

wait_writer_running_off() { # <banned-node> [timeout]
    local ban="$1" t="${2:-180}" deadline phase node
    deadline=$(( SECONDS + t ))
    while (( SECONDS < deadline )); do
        local p; p=$(writer_pod)
        if [[ -n "$p" ]]; then
            node=$(node_of "pod/$p" default)
            phase=$(k get pod "$p" -o jsonpath='{.status.phase}' 2>/dev/null || true)
            if [[ "$node" == "$ban" ]]; then
                # scheduler raced the unreachable taint: bounce it again
                log "writer $p landed on banned node $node again; force-deleting"
                k delete pod "$p" --force --grace-period=0 --ignore-not-found >/dev/null 2>&1 || true
            elif [[ "$phase" == Running ]]; then
                log "writer $p Running on $node"
                return 0
            fi
        fi
        sleep 5
    done
    echo "no writer Running off node $ban within ${t}s (pod=${p:-none} phase=${phase:-?} node=${node:-?})" >&2
    return 1
}

counter_via_reader() { # <pvc> [nodename] — read the counter through the
    # node's CSI globalmount via a privileged hostPath sampler pod pinned
    # to the takeover node (never via a second CSI-mounted pod).
    #
    # Issue #65 live-run root cause: with SELinux enforcing and no
    # SELinuxMount context= mount option on this kubelet/CRI, staging a
    # SECOND ordinary -- or even privileged -- pod of the same RWO volume
    # on the same node recursively relabels the whole filesystem to that
    # new pod's SELinux label (verified: counter.txt flipped to the
    # reader's s0:cX,cY and the live writer then failed every open() with
    # EACCES while its loop kept running).  That produced the exact
    # "frozen counter, live container, clean ext4 log, stable dm stack"
    # signature of runs #2-#4b: the gate's own reader pod was the freezer;
    # the takeover data path itself was healthy (the first sample always
    # matched the new writer's live uptime).  Crash-free steady-state
    # repros confirmed both the freeze (any second CSI pod) and the cure
    # (hostPath reads of the globalmount leave the writer untouched).
    # Worth a product follow-up issue: two pods, one RWO volume, one node.
    local pvc="$1" node="${2:-}" attempt out="" phase created deadline
    local vol; vol=$(k get pvc "$pvc" -o jsonpath='{.spec.volumeName}' 2>/dev/null || true)
    if [[ -z "$vol" ]]; then
        log "counter reader: cannot resolve the PV for $pvc"
        return
    fi
    if [[ -z "$node" ]]; then
        log "counter reader: no node given"
        return
    fi
    ensure_priv_scc
    for attempt in 1 2; do
        k delete pod to-reader --ignore-not-found --wait=true >/dev/null 2>&1 || true
        k apply -f - >/dev/null 2>&1 <<EOF
apiVersion: v1
kind: Pod
metadata: { name: to-reader, labels: { app: to-reader } }
spec:
  serviceAccountName: pfe-crash
  nodeName: $node
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
  - name: r
    image: quay.io/centos/centos:stream9
    command: [chroot, /host, sh, -c]
    args:
    - |
      GM=\$(findmnt -n -o TARGET --source /dev/mapper/kubusan-upper-$vol | head -1)
      [[ -n "\$GM" ]] && cat "\$GM/counter.txt" 2>/dev/null
    securityContext: { privileged: true }
    volumeMounts: [{ name: host, mountPath: /host }]
  volumes: [{ name: host, hostPath: { path: / } }]
EOF
        deadline=$(( SECONDS + 150 )); created=0; phase=""
        while (( SECONDS < deadline )); do
            phase=$(k get pod to-reader -o jsonpath='{.status.phase}' 2>/dev/null || true)
            [[ -n "$phase" ]] && created=1
            [[ "$phase" == Succeeded || "$phase" == Failed ]] && break
            sleep 3
        done
        if [[ "$phase" == Succeeded ]]; then
            out=$(k logs to-reader 2>/dev/null || true)
            [[ "$out" == cycle* ]] && break
        fi
        log "counter reader attempt $attempt failed (created=$created phase=${phase:-?})"
        k describe pod to-reader 2>/dev/null | tail -8 >&2 || true
        sleep 10
    done
    k delete pod to-reader --ignore-not-found --wait=true >/dev/null 2>&1 || true
    echo "$out"
}

# --- Kubusan CR helpers --------------------------------------------------------

counter_live() { # <pvc> <node> — the writer must be ALIVE, not just readable:
    # two samples a few seconds apart must DIFFER.  Identical samples mean the
    # filesystem froze (run #3: the stale-owner flip made the takeover node
    # deactivate under its own mount; ext4 remounted read-only and the last
    # value survived — a "readable" counter is not liveness).
    local pvc="$1" node="$2" first second t=0
    first=$(counter_via_reader "$pvc" "$node")
    log "counter sample 1 on $node: '$first'"
    [[ "$first" == cycle* ]] || { echo "counter unreadable on $node" >&2; return 1; }
    while (( t < 40 )); do
        sleep 8; t=$((t + 8))
        second=$(counter_via_reader "$pvc" "$node")
        if [[ "$second" == cycle* && "$second" != "$first" ]]; then
            log "counter sample 2 on $node: '$second' — writer is alive"
            echo "$second"
            return 0
        fi
    done
    echo "counter STUCK on $node: '$first' == '${second:-?}' (writer not writing)" >&2
    return 1
}

volume_cr_of() { # <pvc> — the driver's Volume CR name behind the claim
    local pv; pv=$(k get pvc "$1" -o jsonpath='{.spec.volumeName}')
    [[ -n "$pv" ]] || { echo "pvc $1 not bound to a PV" >&2; return 1; }
    k get pv "$pv" -o jsonpath='{.spec.csi.volumeHandle}'
}

wait_event() { # <reason> <object-name-substring> [timeout]
    local reason="$1" needle="$2" t="${3:-120}" deadline
    deadline=$(( SECONDS + t ))
    while (( SECONDS < deadline )); do
        if k -n "$NS" get events --field-selector "reason=$reason" -o wide 2>/dev/null \
                | grep -q "$needle"; then
            return 0
        fi
        sleep 3
    done
    echo "event $reason for $needle not seen within ${t}s" >&2
    return 1
}

writer_scheduled_off() { # <exclude-node> <timeout> — node of the recreated
    # writer pod once it is scheduled somewhere other than the exclude node.
    # Scheduling is enough: the pod will sit in ContainerCreating (mount
    # retries) until the takeover annotation opens the path, which is
    # exactly the protocol we want to drive.
    local exclude="$1" t=0 node
    while (( t < $2 )); do
        node=$(writer_node 2>/dev/null || true)
        if [[ -n "$node" && "$node" != "$exclude" ]]; then echo "$node"; return 0; fi
        sleep 3; t=$((t + 3))
    done
    return 1
}

# start_dm_watch <volume-cr> <node> — privileged 2 s sampler of the driver's
# dm identity (uuid/minor/table/open count) on the takeover target node.
# Runs #1-3 froze the writer with a live container, no ext4 errors, no hung
# tasks: the signature of the ZERO table or a swapped device instance ending
# up under the live mount while forced-takeover reconciles rebuild the stack.
# The dump decides WHEN and WHAT the identity flip was, if any.
start_dm_watch() {
    local vol="$1" node="$2"
    k delete pod to-dmwatch --ignore-not-found --wait=true >/dev/null 2>&1
    k apply -f - >/dev/null 2>&1 <<EOF
apiVersion: v1
kind: Pod
metadata: { name: to-dmwatch, labels: { app: to-dmwatch } }
spec:
  nodeName: $node
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
  - name: w
    image: quay.io/centos/centos:stream9
    command: [chroot, /host, sh, -c]
    args:
    - |
      while true; do
        echo "T \$(date -u +%H:%M:%S)"
        dmsetup info -c --noheadings --separator , -o name,uuid,open,major,minor 2>/dev/null | grep -E "kubusan-(upper|lower)-$vol"
        dmsetup table 2>/dev/null | grep -E "kubusan-(upper|lower)-$vol" | cut -c1-120
        sleep 2
      done
    securityContext: { privileged: true }
    volumeMounts: [{ name: host, mountPath: /host }]
  volumes: [{ name: host, hostPath: { path: / } }]
EOF
    log "dm identity watcher started on $node"
}

dump_dm_watch() { # writes the samples to the artifacts dir (caller's log too)
    k logs to-dmwatch --tail=400 2>/dev/null > /tmp/opencode/takeover65-dmwatch.log || true
    log "dm watcher dump: /tmp/opencode/takeover65-dmwatch.log ($(wc -l < /tmp/opencode/takeover65-dmwatch.log 2>/dev/null || echo 0) lines)"
}

# --- scenario ------------------------------------------------------------------

scenario_takeover() {
    cleanup
    make_pvc "$PVC" 2Gi
    wait_pvc_bound "$PVC"
    start_writer "$PVC" >/dev/null
    local deadline=$(( SECONDS + 240 ))
    until [[ "$(writer_phase 2>/dev/null || true)" == Running ]]; do
        (( SECONDS < deadline )) || { echo "TAKEOVER RESULT: FAIL (writer never ran)"; return 1; }
        sleep 5
    done
    local victim; victim=$(writer_node)
    log "writer running on $victim"
    sleep 6

    # The takeover target is where the writer RESCHEDULES (see below): only
    # a node whose kubelet stages the volume joins spec.attachToNodes, and
    # only a node in that list can claim activation through the normal
    # controller flow.  A node with no pod there has no consumer and must
    # not be annotated: the pool would activate without ever serving, and
    # the claim would stay with the dead owner's stale entry.
    local vol; vol=$(volume_cr_of "$PVC")
    local annotated_utc=""
    log "Volume CR: $vol"

    crash_node "$victim"
    echo "$victim" > /tmp/opencode/takeover65-victim
    wait_crash_evidence "$victim" || { echo "TAKEOVER RESULT: FAIL (no crash evidence)"; return 1; }

    # Keep the (possibly already rebooted) victim from stealing the writer
    # back — the whole point is activation on a SURVIVOR.  Retry through
    # the etcd hiccup the control-plane crash causes.
    local cordon_deadline=$(( SECONDS + 120 ))
    until k cordon "$victim" >/dev/null 2>&1; do
        (( SECONDS < cordon_deadline )) || { log "WARNING: could not cordon $victim"; break; }
        sleep 5
    done

    # Drop the orphaned writer, watch where the replacement lands, and
    # command the takeover ON THAT NODE.  Annotating before the victim's
    # controllers reboot back in is also what keeps the dead owner from
    # re-claiming through its stale attachToNodes entry.
    local wp; wp=$(writer_pod)
    [[ -n "$wp" ]] && k delete pod "$wp" --force --grace-period=0 --ignore-not-found >/dev/null 2>&1
    local survivors
    survivors=$(writer_scheduled_off "$victim" 120) \
        || { echo "TAKEOVER RESULT: FAIL (writer not rescheduled off the victim)"; return 1; }
    log "writer rescheduled to $survivors — takeover target"

    local ann_deadline=$(( SECONDS + 120 ))
    until k -n "$NS" annotate "volume/$vol" "kubusan.io/force-activate=$survivors" --overwrite >/dev/null 2>&1; do
        (( SECONDS < ann_deadline )) || { echo "TAKEOVER RESULT: FAIL (could not annotate)"; return 1; }
        sleep 5
    done
    log "annotated volume/$vol for takeover on $survivors"
    annotated_utc=$(date -u +%Y-%m-%dT%H:%M:%SZ)
    start_dm_watch "$vol" "$survivors"

    if ! wait_writer_running_off "$victim" 180; then
        echo "TAKEOVER RESULT: FAIL (no takeover reschedule)"
        return 1
    fi

    # Data survived the takeover AND the writer keeps writing: sample the
    # counter twice through a fresh mount pinned to the takeover node.
    local sum; sum=$(counter_live "$PVC" "$(writer_node)")
    dump_dm_watch
    [[ -n "$sum" ]] || { echo "TAKEOVER RESULT: FAIL (no live writer after takeover)"; return 1; }

    # The takeover must be visible as events on BOTH CRs.
    wait_event ActivationForcedTakeover "$vol" 30 \
        || { echo "TAKEOVER RESULT: FAIL (no ActivationForcedTakeover event)"; return 1; }
    local owner; owner=$(k -n "$NS" get "thinpoollv/$vol" -o jsonpath='{.status.activeOnNode}' 2>/dev/null)
    [[ "$owner" == "$survivors" ]] \
        || { echo "TAKEOVER RESULT: FAIL (activeOnNode=$owner, want $survivors)"; return 1; }
    log "takeover established on $survivors"

    # Bring the dead owner back and make sure it stands down, not fights.
    if ! wait_node_ready "$victim" 600; then
        echo "TAKEOVER RESULT: FAIL (victim did not rejoin)"
        return 1
    fi
    log "victim $victim rejoined; giving its controllers a minute to (not) act"
    sleep 60

    local node_logs="" p
    for p in $(k -n "$NS" get pods \
            -l 'app.kubernetes.io/component in (csi-node-plugin,node-controller-manager)' \
            --field-selector "spec.nodeName=$victim" -o jsonpath='{.items[*].metadata.name}' 2>/dev/null); do
        # Generous window: run #3's 90 s slice missed the controller burst
        # that followed the rejoin.
        node_logs+=$(k -n "$NS" logs "$p" --all-containers --since=15m 2>/dev/null || true)
        node_logs+=$'\n'
    done
    # The rejoined node must NOT deactivate the taken-over volume, nor
    # flip the activation claim back to itself (issue #65 flip race).
    # Only judge activity from the annotation onward: before the command
    # landed, the victim legitimately still held the claim.
    if [[ -n "$annotated_utc" ]]; then
        node_logs=$(awk -v lim="$annotated_utc" 'lim == "" || $1 >= lim' <<<"$node_logs")
    fi
    if grep -Eq -- "--activate n[^|]*thin-$vol|thin-$vol[^|]*--activate n" <<<"$node_logs"; then
        echo "TAKEOVER RESULT: FAIL (rejoined node deactivated the taken-over LV)"
        return 1
    fi
    if grep -Eq "Updating ThinPoolLv.*\"preferred\": \"$victim\"" <<<"$node_logs"; then
        echo "TAKEOVER RESULT: FAIL (rejoined node flipped the activation claim to itself)"
        return 1
    fi
    if grep -q "standing down" <<<"$node_logs"; then
        log "rejoined node logged the issue #65 stand-down"
    else
        log "no stand-down line (pool was not even locally active — also fine)"
    fi

    # Still established on the survivor after the rejoin: claim + owner
    # bookkeeping and a writer that is provably still writing.
    local spec_owner status_owner
    spec_owner=$(k -n "$NS" get "thinpoollv/$vol" -o jsonpath='{.spec.activeOnNode}' 2>/dev/null)
    status_owner=$(k -n "$NS" get "thinpoollv/$vol" -o jsonpath='{.status.activeOnNode}' 2>/dev/null)
    [[ "$spec_owner" == "$survivors" && "$status_owner" == "$survivors" ]] \
        || { echo "TAKEOVER RESULT: FAIL (after rejoin spec=$spec_owner status=$status_owner, want $survivors)"; return 1; }
    [[ "$(writer_phase 2>/dev/null || true)" == Running ]] \
        || { echo "TAKEOVER RESULT: FAIL (writer not Running after rejoin)"; return 1; }
    local sum2; sum2=$(counter_live "$PVC" "$survivors") \
        || { echo "TAKEOVER RESULT: FAIL (no live writer after rejoin)"; return 1; }
    [[ "$sum2" != "$sum" ]] \
        || { echo "TAKEOVER RESULT: FAIL (counter identical across the rejoin: '$sum')"; return 1; }

    # Operator cleanup: remove the annotation, latch releases quietly.
    k -n "$NS" annotate "volume/$vol" "kubusan.io/force-activate-" >/dev/null
    sleep 15
    if k -n "$NS" get "thinpoollv/$vol" -o json \
            | grep -q '"reason": "TakeoverReleased"'; then
        log "annotation cleanup released the ForceActivated latch"
    fi
    if [[ "$(writer_phase 2>/dev/null || true)" != Running ]]; then
        echo "TAKEOVER RESULT: FAIL (writer died after annotation cleanup)"
        return 1
    fi
    dump_dm_watch
    echo "TAKEOVER RESULT: PASS"
}

cleanup() {
    # uncordon the victim of a previous (possibly interrupted) run
    if [[ -f /tmp/opencode/takeover65-victim ]]; then
        k uncordon "$(cat /tmp/opencode/takeover65-victim)" >/dev/null 2>&1 || true
        rm -f /tmp/opencode/takeover65-victim
    fi
    k delete deploy to-writer --ignore-not-found >/dev/null 2>&1 || true
    k delete pod to-reader to-dmwatch pfe-crash --ignore-not-found --wait=false >/dev/null 2>&1 || true
    k delete pvc "$PVC" --ignore-not-found --wait=true >/dev/null 2>&1 || true
    # Remove takeover annotations left behind from an earlier interrupted run
    local v
    for v in $(k -n "$NS" get volumes.kubusan.io -o jsonpath='{.items[*].metadata.name}' 2>/dev/null); do
        if k -n "$NS" get "volume/$v" -o json 2>/dev/null | grep -q 'force-activate'; then
            k -n "$NS" annotate "volume/$v" kubusan.io/force-activate- kubusan.io/force-activate- >/dev/null 2>&1 || true
        fi
    done
}

all_nodes_ready() {
    local n notready
    n=$(k get nodes --no-headers 2>/dev/null | wc -l)
    notready=$(k get nodes --no-headers 2>/dev/null | awk '$2 != "Ready" && $2 != "Ready,SchedulingDisabled"' | wc -l)
    [[ "$n" -gt 0 && "$notready" -eq 0 ]]
}

main() {
    local sc="${1:-}"
    case "$sc" in
        takeover)
            local rc=0
            scenario_takeover || rc=1
            cleanup >/dev/null 2>&1 || true
            if ! all_nodes_ready; then
                log "WARNING: not all nodes are Ready at exit" >&2
            fi
            exit $rc ;;
        cleanup)
            cleanup
            all_nodes_ready && log "all nodes Ready" || log "WARNING: nodes not Ready" ;;
        *) echo "usage: $0 <takeover|cleanup>" >&2; exit 2 ;;
    esac
}

main "$@"
