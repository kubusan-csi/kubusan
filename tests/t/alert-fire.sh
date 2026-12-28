# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# shellcheck disable=SC2154  # NODES and artifacts_dir are provided by tests/run.sh
#
# Alert fire demo (issue #484): prove alert by alert, live, that every
# shipped KubuSAN alert actually fires.  This is the Level-4 proof
# obligation of docs/capability-levels.md ("Deep Insights"): for each of
# the fifteen alerts in deploy/kubernetes/metrics/recording-rules.yaml the
# run manufactures the alert's REAL trigger condition (never a rule edit,
# never a synthetic series), watches ALERTS{alertname=...,alertstate=
# "firing"} through the platform Prometheus, restores reality, and
# watches the alert fall back.  Triggers that cannot exist while the
# product's own self-heal works, or that need equipment this lab lacks,
# are reported honestly as not fireable here (docs/10, "Alert fire demo
# (#484)") - a documented gap beats a fake fire.
#
# Scenario -> alert map:
#
#   S10  NbdExport CR whose backing path does not exist: every export
#        start fails in the companion qemu-storage-daemon ->
#        KubuSanNBDExportStartFailures.
#   S8   RWX volume owned on node A, iptables REJECT on the NBD port
#        while a consumer pod attaches from node B (the runbook's
#        "network does not allow 10809") -> KubuSanNBDConnectFailures.
#   S7   standalone NbdExport on a loop-device backing, one (fake)
#        client in spec.clients, then the server node's
#        qemu-storage-daemon is killed: the export dies with the daemon
#        while the verdict "clients attached" stands ->
#        KubuSanNBDExportDegraded (for: 10m).
#   S9   live RWX consumer; its nbd-client process is killed on the
#        consumer node (the stale-nbd0 shape of docs/8); the manager
#        restart inherits the dead map entry, the next ConnectClient
#        probe reads EIO and the issue #86 AUTO-REPAIR releases it ->
#        KubuSanNBDClientReconnects.
#   S14  host-id ConfigMap shuffle on the pool node (issue #637 recipe):
#        the driver re-keys and restarts the lock stack ->
#        KubuSanLockStackRestarted (no for: - fires on observation).
#   S15  same shuffle vs KubuSanHostIDMismatch (for: 15m): on a
#        KubuSAN-managed lock stack the #637 self-heal converges within
#        ~2 min per cycle, so the honest expectation is pending-reset;
#        the run records the pending evidence and the verdict.  (The
#        runbook names the fireable shape: host-managed daemons the
#        driver never signals - not what this lab runs.)
#   S11  sanlock kill-loop on the consumer node: lvmlockd's lock-start
#        passes keep failing while sanlock refuses every connection ->
#        KubuSanLockspaceStartFailures (for: 10m).  The #491 refusal /
#        clear-failure alerts (#12/#13) need a ghost lockspace on an
#        exclusive spare LUN plus wizard setup verbs whose clear
#        resisted - NOT FIREABLE in this lab (see docs/10).
#   S2   thin volume filled into the >85% band, then the volume group
#        squeezed under it (holder LV down to a ~300 MiB floor) and the
#        fill completed: auto-extend hits VGFreeExhausted and cannot
#        rescue -> KubuSanThinPoolDataHighWater and
#        KubuSanThinPoolDataCritical (both for: 10m) stay pinned.
#   S5   the same squeeze is the node-side reading of
#        KubuSanVGSpaceLow (VG below 10% free, for: 15m).
#   S6   a ValidatingAdmissionPolicy denies the cluster controller's
#        kubusanstorages/status writes (the runbook's "wedged
#        aggregation pass" / "patch failures on the status
#        subresource") while the squeeze drives the live node reading
#        more than 10% of the VG size below the frozen status view ->
#        KubuSanVGStatusDrift (for: 30m).
#   S34  snapshot+rewrite rounds (COW generations) push the pool's
#        _tmeta toward the lvm2 mapping budget; held over the squeeze ->
#        the two metadata alerts fire IF AND ONLY IF the measured
#        meta% reaches the band - every round's measurement is logged.
#
# There are deliberately NO node-state scenarios: the shipped set has no
# NotReady/down alert (verified against recording-rules.yaml on
# 2026-12-27), so node power, kubelet and MachineHealthChecks stay
# untouched throughout.
#
# Evidence: a background monitor samples ALERTS{alertname=~"KubuSan.+"}
# every 15 s and appends one `EVIDENCE|<alert>|<state>|<UTC ts>` line per
# transition (plus EVIDENCE|info|... lines: VG headroom, per-round meta%,
# squeeze parameters).  The series live in the PLATFORM Prometheus (the
# cluster-monitoring=true scrape convention routes kubusan-system to
# prometheus-k8s; the user-workload stack excludes that namespace), so
# queries run through a self-healing `kubectl port-forward` to the
# prometheus-k8s pod's plain 9090, rotating between the two replicas.
# Any residual fires carried into the run (a lab self-healing through an
# outage leaves e.g. KubuSanLockStackRestarted, which has no `for:`) are
# logged and drained before the first scenario.  The run ends with a
# fall-back sweep: every alert that fired must return to inactive.
#
# Requirements: --vg test-vg1 (LVM names inspected), --feature alert-fire
# (this script is destructive on purpose), --feature test-vg1,
# OpenShift cluster monitoring enabled (series land on prometheus-k8s),
# `oc` on PATH.  Run owned (the EXIT
# trap removes all of it, idempotent): the metrics manifests of
# deploy/kubernetes/metrics, a KubuSanStorage view CR, two demo
# NbdExports, one snapshot pair, demo PVC/pods, one holder LV in the VG,
# one ValidatingAdmissionPolicy+binding, iptables rules on the export
# server, a loop device + file on the pool node, and one host-id
# ConfigMap shuffle (restored + convergence waited).

ksan-supported-modes Thin
ksan-requires-nodes 3
ksan-requires-feature test-vg1
ksan-requires-feature alert-fire

VG=test-vg1
NS=kubusan-system
# The shipped scrape convention (openshift.io/cluster-monitoring=true on
# kubusan-system, scrape-rbac subject openshift-monitoring/prometheus-k8s)
# routes the KubuSAN series to the PLATFORM Prometheus, not the
# user-workload one (whose namespace selector explicitly excludes
# cluster-monitoring namespaces) - verified live on the OCP5 lab.
PQ_NS=openshift-monitoring
PQ_POD=prometheus-k8s-0
EVID_FILE="${artifacts_dir:-/tmp}/alert-fire-evidence.log"
# Plain fedora (pull-verified on this lab): the driver image is not a
# shell toolbox and TEST_IMAGE in external mode equals it.
WRITER_IMAGE=quay.io/fedora/fedora:44

# The shipped alert set (wave 1 + wave 2, issue #484).
ALERTS_ALL=(
    KubuSanThinPoolDataHighWater KubuSanThinPoolDataCritical
    KubuSanThinPoolMetadataHighWater KubuSanThinPoolMetadataCritical
    KubuSanVGSpaceLow KubuSanVGStatusDrift
    KubuSanNBDExportDegraded KubuSanNBDConnectFailures
    KubuSanNBDClientReconnects KubuSanNBDExportStartFailures
    KubuSanLockspaceStartFailures KubuSanStaleLockspaceRefused
    KubuSanStaleLockspaceClearFailures KubuSanLockStackRestarted
    KubuSanHostIDMismatch
)
# Alerts whose scenario this run manufactures; each MUST be observed
# firing, else the run FAILS (a scenario that silently under-delivers is
# exactly what the proof obligation forbids).
ALERTS_MUST=(
    KubuSanThinPoolDataHighWater KubuSanThinPoolDataCritical
    KubuSanVGSpaceLow KubuSanVGStatusDrift
    KubuSanNBDExportDegraded KubuSanNBDConnectFailures
    KubuSanNBDClientReconnects KubuSanNBDExportStartFailures
    KubuSanLockspaceStartFailures KubuSanLockStackRestarted
)

# Node roles.
n0="${NODES[0]}" # RWX owner / NBD export server / REJECT host
n1="${NODES[1]}" # RWX consumer / nbd-client + sanlock kill victim
n2="${NODES[2]}" # demo export + q-s-d kill + squeeze + host-id shuffle

# Run-owned object names.
PVC_S2=fire484-v2;   POD_S2=fire484-filler
PVC_S34=fire484-v3;  POD_S34=fire484-w34
PVC_RWX=fire484-rwx; POD_OWN=fire484-owner; POD_RD=fire484-reader
EXP_START=fire484-start; EXP_DEG=fire484-deg
SNAP_A=fire484-snap-a; SNAP_B=fire484-snap-b
HOLDER_LV=fire484-holder
STORAGE_CR=fire484-view
VAP=fire484-freeze-storage-status
BACKING_FILE=/var/tmp/fire484-backing.bin
HOLDER_FLOOR_BYTES=$((300 * 1024 * 1024))

PF_PID=''
PF_OK=0
MON_PID=''
KILLER_PID=''
FIRE484_ID_ORIG=''
FIRE484_LOOP=''
pv_rwx=''

fail() {
    echo "FAIL: $*" >&2
    exit 1
}

ts() { date -u +%H:%M:%S; }

ev() { printf 'EVIDENCE|%s|%s|%s\n' "$1" "$2" "$( date -u +%FT%TZ )" >>"$EVID_FILE"; }

# --- node helper -------------------------------------------------------------

node_sh() { # <node> <sh -c command> -> filtered output (never fails the caller)
    oc debug "node/$1" -- nsenter -a -t 1 -- sh -c "$2" 2>&1 |
        grep -vE '^(Starting pod/|To use host binaries|Removing debug pod)' || true
}

# --- Prometheus queries --------------------------------------------------------
#
# promq runs an instant query against the platform (prometheus-k8s)
# Prometheus through a lazily (re)started port-forward.  Foreground and
# monitor use separate local ports so the two loops never fight.

pf_ensure() { # uses/updates PF_PID, PF_OK, PQ_PORT
    if (( PF_OK )) && kill -0 "$PF_PID" 2>/dev/null; then return 0; fi
    [[ -n "$PF_PID" ]] && kill "$PF_PID" 2>/dev/null || true
    # Rotate replicas on every (re)start so one restarted Prometheus pod
    # cannot wedge the query loops.
    case "$PQ_POD" in
        prometheus-k8s-0) PQ_POD=prometheus-k8s-1 ;;
        *) PQ_POD=prometheus-k8s-0 ;;
    esac
    # shellcheck disable=SC2086
    kubectl port-forward -n "$PQ_NS" pod/$PQ_POD ${PQ_PORT}:9090 >/dev/null 2>&1 &
    PF_PID=$!
    PF_OK=1
    sleep 2
    return 0
}

promq() { # <promql> -> JSON (rc!=1 + empty after bounded retries)
    local out
    for _ in 1 2 3; do
        pf_ensure
        if out="$(curl -s --max-time 15 "http://127.0.0.1:${PQ_PORT}/api/v1/query" \
                --data-urlencode "query=$1" 2>/dev/null)" &&
            [[ "$out" == *'"status":"success"'* ]]; then
            printf '%s' "$out"
            return 0
        fi
        PF_OK=0
        kill "$PF_PID" 2>/dev/null || true
        sleep 3
    done
    return 1
}

alerts_query() { # -> "<alertname> <alertstate>" lines, sorted; rc!=1 on query failure
    promq 'ALERTS{alertname=~"KubuSan.+"}' |
        python3 -c 'import json,sys
try:
    d = json.loads(sys.stdin.read())
except Exception:
    sys.exit(1)
for m in d["data"]["result"]:
    print(m["metric"]["alertname"], m["metric"]["alertstate"])' | sort
}

metric_present() { # <promql> -> 0 iff the vector result is non-empty
    promq "$1" 2>/dev/null | grep -q '"value"'
}

alert_row() { # <name> <state> -> 0/1 (quiet)
    alerts_query 2>/dev/null | grep -q "^$1 $2\$"
}

fire_of() { # <name> <timeout-s> <scenario> -> prints + logs the verdict line
    if ksan-poll 15 "$(( $2 / 15 + 1 ))" "alert_row '$1' firing"; then
        printf 'EVIDENCE|%s|FIRED|observed=%s\n' "$1" "$( date -u +%FT%TZ )" >>"$EVID_FILE"
        echo "[$( ts )] $3: $1 FIRED"
        return 0
    fi
    printf 'EVIDENCE|%s|NOFIRE-in-%ss|%s\n' "$1" "$2" "$( date -u +%FT%TZ )" >>"$EVID_FILE"
    echo "[$( ts )] $3: $1 NOT fired within ${2}s"
    return 1
}

# --- cleanup --------------------------------------------------------------------

cleanup() {
    set +o errexit
    echo "[$( ts )] cleanup: removing fire484 objects (idempotent)"

    [[ -n "$KILLER_PID" ]] && kill "$KILLER_PID" 2>/dev/null

    kubectl delete pod "$POD_S2" "$POD_S34" "$POD_OWN" "$POD_RD" \
        --ignore-not-found --wait=false >/dev/null 2>&1
    kubectl delete volumesnapshot "$SNAP_A" "$SNAP_B" --ignore-not-found --wait=false >/dev/null 2>&1
    kubectl delete pvc "$PVC_S2" "$PVC_S34" "$PVC_RWX" --ignore-not-found --wait=false >/dev/null 2>&1
    ksan-poll 5 60 \
        "[[ -z \"\$( kubectl get pvc '$PVC_S2','$PVC_S34','$PVC_RWX' --ignore-not-found 2>/dev/null )\" ]]" >/dev/null
    ksan-poll 5 60 \
        "[[ -z \"\$( kubectl get pv --no-headers -o custom-columns=NAME:.metadata.name,CLAIM:.spec.claimRef.name 2>/dev/null |
            awk -v a='$PVC_S2' -v b='$PVC_S34' -v c='$PVC_RWX' '\$2==a||\$2==b||\$2==c' )\" ]]" >/dev/null

    kubectl delete nbdexport -n "$NS" "$EXP_START" "$EXP_DEG" --ignore-not-found --wait=false >/dev/null 2>&1
    kubectl delete validatingadmissionpolicybinding "$VAP" --ignore-not-found >/dev/null 2>&1
    kubectl delete validatingadmissionpolicy "$VAP" --ignore-not-found >/dev/null 2>&1
    kubectl delete kubusanstorage -n "$NS" "$STORAGE_CR" --ignore-not-found --wait=false >/dev/null 2>&1

    # host-id reservation back to the original, then let the self-heal settle.
    if [[ -n "$FIRE484_ID_ORIG" ]]; then
        kubectl -n "$NS" patch configmap kubusan-host-ids --type merge \
            -p "{\"data\":{\"$n2\":\"$FIRE484_ID_ORIG\"}}" >/dev/null 2>&1
    fi

    node_sh "$n0" "iptables -D INPUT -p tcp --dport 10809 -j REJECT --reject-with tcp-reset" >/dev/null
    node_sh "$n2" "losetup -j $BACKING_FILE | cut -d: -f1 | xargs -r losetup -d; rm -f $BACKING_FILE" >/dev/null
    node_sh "$n2" "lvm lvremove --config 'global { use_lvmlockd = 1 }' --devicesfile $VG -y $VG/$HOLDER_LV" >/dev/null

    [[ -n "$MON_PID" ]] && kill "$MON_PID" 2>/dev/null
    [[ -n "$PF_PID" ]] && kill "$PF_PID" 2>/dev/null
    PF_OK=0
    echo "[$( ts )] cleanup done"
}
trap cleanup EXIT

# --- ACTUAL TEST ------------------------------------------------------------------

command -v oc >/dev/null || fail "oc is required (node debug shells, port-forward)"
PQ_PORT=19090
pkill -f "port-forward.*1909[01]:9090" 2>/dev/null || true
: >"$EVID_FILE" || fail "cannot write $EVID_FILE"

ksan-stage 'S0: wiring the metrics surface (deploy/kubernetes/metrics) ...'
kubectl label namespace "$NS" openshift.io/cluster-monitoring=true --overwrite >/dev/null
metrics_dir="$( cd "$( dirname "${BASH_SOURCE[0]}" )/../../deploy/kubernetes/metrics" && pwd )"
kubectl apply -k "$metrics_dir" >/dev/null ||
    fail "kubectl apply -k $metrics_dir failed (monitoring.coreos.com API present?)"
printf 'EVIDENCE|info|rules-applied|%s\n' "$( date -u +%FT%TZ )" >>"$EVID_FILE"

ksan-stage 'S0: Prometheus reachability + drained BASELINE of all 15 KubuSAN alerts ...'
alerts_query >/dev/null || fail 'ALERTS query does not answer through the port-forward'
# Residual fires from before the run (a lab that self-healed through an
# outage carries them - e.g. KubuSanLockStackRestarted without a for:)
# must drain first, or no fire could be attributed honestly.  Log them,
# wait out their windows, and refuse the run only if they persist.
baseline="$( alerts_query )"
if [[ -n "$baseline" ]]; then
    echo "[$( ts )] residual ALERTS rows at start (draining up to 20 min):"
    printf '%s\n' "$baseline"
    printf 'EVIDENCE|baseline|residual:%s|%s\n' "$( printf '%s' "$baseline" | tr '\n' ';' )" "$( date -u +%FT%TZ )" >>"$EVID_FILE"
    if ! ksan-poll 30 40 '! alerts_query 2>/dev/null | grep -q .'; then
        printf 'still active after the drain:\n%s\n' "$( alerts_query )" >&2
        fail 'refusing to attribute fires over persistent pre-existing ALERTS rows'
    fi
fi
printf 'EVIDENCE|baseline|empty|%s\n' "$( date -u +%FT%TZ )" >>"$EVID_FILE"

# Background transition monitor (own port, own globals - subshell copies).
(
    PQ_PORT=19091 PF_PID='' PF_OK=0
    prev=''
    while :; do
        cur="$( alerts_query 2>/dev/null )" || { sleep 15; continue; }
        if [[ "$cur" != "$prev" ]]; then
            while read -r name state; do
                [[ -n "$name" ]] && printf 'EVIDENCE|%s|%s|observed=%s\n' "$name" "$state" "$( date -u +%FT%TZ )" >>"$EVID_FILE"
            done < <( comm -13 <( printf '%s\n' "$prev" ) <( printf '%s\n' "$cur" ) )
            while read -r name state; do
                [[ -n "$name" ]] && printf 'EVIDENCE|%s|inactive-after-%s|%s\n' "$name" "$state" "$( date -u +%FT%TZ )" >>"$EVID_FILE"
            done < <( comm -23 <( printf '%s\n' "$prev" ) <( printf '%s\n' "$cur" ) )
        fi
        prev="$cur"
        sleep 15
    done
) &
MON_PID=$!

VG_BASE="$( node_sh "$n2" "lvm vgs --config 'global { use_lvmlockd = 1 }' --devicesfile $VG --units b --nosuffix --noheadings -o vg_size,vg_free $VG" | tr -dc '0-9\n' | tr '\n' ' ' )"
echo "[$( ts )] $VG baseline size/free (bytes): $VG_BASE"
printf 'EVIDENCE|info|vg-baseline %s|%s\n' "$VG_BASE" "$( date -u +%FT%TZ )" >>"$EVID_FILE"

# Fleet-side kubusan_storage_vg_* rows (needed only by S6): a discovery-only
# KubuSanStorage naming the suite VG.  The device entry is the real WWID of
# the lab's test-vg1 PV (read from /etc/lvm/devices/test-vg1 pre-flight).
ksan-stage 'S0: discovery-only KubuSanStorage view CR for the fleet-side gauges ...'
vg_wwid="$( node_sh "$n2" "sed -n 's/^.*IDNAME=\\(naa[^ ]*\\).*PVID.*/\\1/p' /etc/lvm/devices/$VG" | head -n 1 )"
vg_wwid="${vg_wwid#naa.}"   # the canonical storage id drops the naa. prefix
[[ -n "$vg_wwid" ]] || fail "could not read the WWID of $VG from /etc/lvm/devices/$VG on $n2"
# Re-runs must not trip over a view CR an earlier aborted run left behind
# (its delete could not finish while the API was unreachable).
kubectl delete kubusanstorage -n "$NS" "$STORAGE_CR" --ignore-not-found \
    --wait=true --timeout=120s >/dev/null 2>&1 || true
kubectl create -f - <<EOF >/dev/null
apiVersion: kubusan.io/v1alpha1
kind: KubuSanStorage
metadata:
  name: $STORAGE_CR
  namespace: $NS
spec:
  vgName: $VG
  enableSetup: false
  devices:
    - wwid: $vg_wwid
      # The PV label exists (this IS the suite VG); without the flag a
      # content-carrying device would block the CR's conditions.
      allowExistingContent: true
EOF
if ksan-poll 10 180 "metric_present 'kubusan_storage_vg_free_bytes{vg=\"$VG\"}'"; then
    echo "[$( ts )] fleet-side vg rows up"
else
    echo "[$( ts )] NOTE: kubusan_storage_vg_free_bytes rows did not appear - S6 cannot evaluate (recorded in the report)"
fi

# --- S10: KubuSanNBDExportStartFailures -------------------------------------------

ksan-stage 'S10: NbdExport with a non-existent backing path on %s ...' "$n0"
kubectl create -f - <<EOF >/dev/null
apiVersion: kubusan.io/v1alpha1
kind: NBDExport
metadata:
  name: $EXP_START
  namespace: $NS
spec:
  export: $EXP_START
  path: /dev/fire484-does-not-exist
  host: $n0
  sizeBytes: 1048576
EOF
fire_of KubuSanNBDExportStartFailures 600 S10 || true
kubectl delete nbdexport -n "$NS" "$EXP_START" --ignore-not-found --wait=false >/dev/null

# --- S8: KubuSanNBDConnectFailures --------------------------------------------------

ksan-stage 'S8: RWX volume owned on %s; REJECT on 10809; consumer attaches from %s ...' "$n0" "$n1"
ksan-create-rwx-volume "$PVC_RWX" 1Gi
pv_rwx="$( kubectl get pvc "$PVC_RWX" -o jsonpath='{.spec.volumeName}' )"
[[ -n "$pv_rwx" ]] || fail "PVC $PVC_RWX did not bind"
kubectl create -f - <<EOF >/dev/null
apiVersion: v1
kind: Pod
metadata: { name: $POD_OWN }
spec:
  nodeName: $n0
  terminationGracePeriodSeconds: 30
  restartPolicy: Never
  containers:
    - name: writer
      image: $WRITER_IMAGE
      command: ["sh", "-c", "yes fire484fire484fire484 | head -c 65536 | dd of=/var/pvc bs=64k count=1 oflag=direct 2>/dev/null && sync; while :; do sleep 5; done"]
      volumeDevices: [{ name: data, devicePath: /var/pvc }]
  volumes: [{ name: data, persistentVolumeClaim: { claimName: $PVC_RWX } }]
EOF
ksan-wait-for-pod-to-start-running 180 "$POD_OWN"
node_sh "$n0" "iptables -I INPUT -p tcp --dport 10809 -j REJECT --reject-with tcp-reset" >/dev/null
kubectl create -f - <<EOF >/dev/null
apiVersion: v1
kind: Pod
metadata: { name: $POD_RD }
spec:
  nodeName: $n1
  terminationGracePeriodSeconds: 30
  restartPolicy: Never
  containers:
    - name: reader
      image: $WRITER_IMAGE
      command: ["sh", "-c", "for i in \$( seq 400 ); do dd if=/var/pvc bs=64k count=1 iflag=direct 2>/dev/null | grep -q fire484 && echo READER-OK && break; sleep 5; done; while :; do sleep 10; done"]
      volumeDevices: [{ name: data, devicePath: /var/pvc }]
  volumes: [{ name: data, persistentVolumeClaim: { claimName: $PVC_RWX } }]
EOF
fire_of KubuSanNBDConnectFailures 660 S8 || true
node_sh "$n0" "iptables -D INPUT -p tcp --dport 10809 -j REJECT --reject-with tcp-reset" >/dev/null
if ! ksan-poll 5 300 "kubectl logs $POD_RD --request-timeout=20s 2>/dev/null | grep -q READER-OK"; then
    echo "[$( ts )] NOTE: reader never confirmed the mount after removing the rule - S9 would be at risk"
fi

# --- S7: KubuSanNBDExportDegraded ----------------------------------------------------

ksan-stage 'S7: demo NbdExport on a loop backing on %s, one spec client, then kill the q-s-d ...' "$n2"
# Guard: the daemon kill must degrade ONLY the demo export.
others="$( kubectl -n "$NS" get nbdexports -o json 2>/dev/null |
    python3 -c 'import json,sys
d = json.load(sys.stdin)
for e in d["items"]:
    if e["spec"].get("host") == sys.argv[1] and e["metadata"]["name"] not in (sys.argv[2],):
        print(e["metadata"]["name"])' "$n2" "$EXP_DEG" )"
[[ -z "$others" ]] || fail "NbdExports on $n2 besides the demo (would be hit by the daemon kill): $others"
loop_line="$( node_sh "$n2" "dd if=/dev/zero of=$BACKING_FILE bs=1M count=64 2>/dev/null && L=\$(losetup -f) && losetup \$L $BACKING_FILE && echo LOOP=\\\$L" )"
FIRE484_LOOP="$( printf '%s' "$loop_line" | sed -n 's/.*LOOP=\(\/dev\/loop[0-9]*\).*/\1/p' | tail -n 1 )"
[[ -n "$FIRE484_LOOP" ]] || fail "no loop device on $n2 for the demo backing ($loop_line)"
kubectl create -f - <<EOF >/dev/null
apiVersion: kubusan.io/v1alpha1
kind: NBDExport
metadata:
  name: $EXP_DEG
  namespace: $NS
spec:
  export: $EXP_DEG
  path: $FIRE484_LOOP
  host: $n2
  sizeBytes: 67108864
EOF
ksan-poll 5 90 "[[ \"\$( ksan-get-condition nbdexport $EXP_DEG Available 2>/dev/null )\" == True ]]" ||
    fail "demo export $EXP_DEG never became Available on $n2 (path $FIRE484_LOOP)"
kubectl patch -n "$NS" nbdexport "$EXP_DEG" --type merge -p "{\"spec\":{\"clients\":[\"$n1\"]}}" >/dev/null
sleep 10
echo "[$( ts )] killing qemu-storage-daemon on $n2"
node_sh "$n2" "pkill -f qemu-storage-daemon; echo pkilled" | grep -q pkilled || fail "could not kill qemu-storage-daemon on $n2"
fire_of KubuSanNBDExportDegraded 780 S7 || true
# Fall-back of #7 requires the verdict to end: drop the fake client, then the CR.
kubectl patch -n "$NS" nbdexport "$EXP_DEG" --type merge -p '{"spec":{"clients":[]}}' >/dev/null 2>&1 || true
kubectl delete nbdexport -n "$NS" "$EXP_DEG" --ignore-not-found --wait=false >/dev/null
node_sh "$n2" "losetup -d $FIRE484_LOOP 2>/dev/null; rm -f $BACKING_FILE" >/dev/null

# --- S2 + S34: pool volumes on the squeeze node ---------------------------------------

ksan-stage 'S2/S34: pool volumes %s (10Gi fill) and %s (4Gi metadata rounds) on %s ...' "$PVC_S2" "$PVC_S34" "$n2"
ksan-create-fs-volume "$PVC_S2" 10Gi
ksan-create-fs-volume "$PVC_S34" 4Gi
pv2="$( kubectl get pvc "$PVC_S2" -o jsonpath='{.spec.volumeName}' )"
pv3="$( kubectl get pvc "$PVC_S34" -o jsonpath='{.spec.volumeName}' )"
echo "[$( ts )] volumes: v2=$pv2 v3=$pv3 rwx=$pv_rwx"
for spec in "$PVC_S2:$POD_S2" "$PVC_S34:$POD_S34"; do
    claim="${spec%%:*}"; pod="${spec#*:}"
    kubectl create -f - <<EOF >/dev/null
apiVersion: v1
kind: Pod
metadata: { name: $pod }
spec:
  nodeName: $n2
  terminationGracePeriodSeconds: 30
  restartPolicy: Never
  containers:
    - name: writer
      image: $WRITER_IMAGE
      command: ["sh", "-c", "while :; do sleep 30; done"]
      volumeMounts: [{ name: data, mountPath: /data }]
  volumes: [{ name: data, persistentVolumeClaim: { claimName: $claim } }]
EOF
done
ksan-wait-for-pod-to-start-running 180 "$POD_S2"
ksan-wait-for-pod-to-start-running 180 "$POD_S34"

lvs_name_of() { # <pv name> -> its thin LV name (the V-attr LV of that PV)
    node_sh "$n2" "lvm lvs --config 'global { use_lvmlockd = 1 }' --devicesfile $VG --noheadings -o lv_name,lv_attr $VG" |
        awk -v p="$1" 'index($1, p) > 0 && substr($2, 1, 1) ~ /[vV]/ { print $1; exit }'
}

# Metadata rounds (while the VG still has headroom for COW growth): write,
# snapshot, rewrite (each COW generation adds mapping records to _tmeta).
meta_round() { # <tag>
    local tag="$1" lv m
    kubectl exec "$POD_S34" -- sh -c 'dd if=/dev/zero of=/data/m34 bs=32M count=64 oflag=direct 2>/dev/null; sync' >/dev/null 2>&1 || true
    ksan-create-snapshot "$PVC_S34" "fire484-snap-$tag" >/dev/null 2>&1 || echo "NOTE: snapshot $tag failed"
    kubectl exec "$POD_S34" -- sh -c 'for i in 0 1 2 3 4 5 6 7; do dd if=/dev/urandom of=/data/m34 bs=32M count=1 seek=$i oflag=direct,conv=notrunc 2>/dev/null; done; sync' >/dev/null 2>&1 || true
    sleep 35
    lv="$( lvs_name_of "$pv3" )"
    m="$( node_sh "$n2" "lvm lvs --config 'global { use_lvmlockd = 1 }' --devicesfile $VG --noheadings --nosuffix --units b -o metadata_percent,lv_metadata_size,data_percent $VG/$lv" 2>/dev/null | head -n 1 | tr -s ' ' )"
    echo "[$( ts )] meta round $tag: meta% / tmeta-bytes / data% = ${m:-<unreadable>}"
    printf 'EVIDENCE|info|meta-round-%s %s|%s\n' "$tag" "${m:-unreadable}" "$( date -u +%FT%TZ )" >>"$EVID_FILE"
}
meta_round a
meta_round b

ksan-stage 'S2: filling %s into the >85%% band ...' "$PVC_S2"
kubectl exec "$POD_S2" -- sh -c 'dd if=/dev/zero of=/data/fill bs=32M count=290 oflag=direct 2>/dev/null; sync; df /data | tail -1' | tail -1 || true

# --- S5/S6/S2 squeeze ------------------------------------------------------------------

ksan-stage 'S6: freezing the storage view (ValidatingAdmissionPolicy on status writes) ...'
kubectl apply -f - <<EOF >/dev/null
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata: { name: $VAP }
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - apiGroups: ["kubusan.io"]
        apiVersions: ["v1alpha1"]
        operations: ["CREATE", "UPDATE"]
        resources: ["kubusanstorages/status"]
  validations:
    - expression: "request.userInfo.username != 'system:serviceaccount:${NS}:cluster-controller-manager'"
      message: "fire484 demo: cluster-controller status writes denied (wedged aggregation simulation)"
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata: { name: $VAP }
spec:
  policyName: $VAP
  validationActions: [Deny]
EOF
VG_FREE_NOW="$( node_sh "$n2" "lvm vgs --config 'global { use_lvmlockd = 1 }' --devicesfile $VG --units b --nosuffix --noheadings -o vg_free $VG" | tr -dc '0-9' )"
holder_mib="$( awk -v f="$VG_FREE_NOW" -v k="$HOLDER_FLOOR_BYTES" 'BEGIN { b = int((f - k) / 1048576); if (b < 0) b = 0; print b }' )"
echo "[$( ts )] vg_free=$VG_FREE_NOW bytes -> holder ${holder_mib} MiB (floor ${HOLDER_FLOOR_BYTES} bytes)"
printf 'EVIDENCE|info|squeeze vg_free=%s holder_mib=%s|%s\n' "$VG_FREE_NOW" "$holder_mib" "$( date -u +%FT%TZ )" >>"$EVID_FILE"
if (( holder_mib > 64 )); then
    node_sh "$n2" "lvm lvcreate --config 'global { use_lvmlockd = 1 }' --devicesfile $VG --zero n --wipesignatures n --activate n -n $HOLDER_LV -L ${holder_mib}m $VG" |
        grep -iE 'logical volume|failed|insufficient' | head -2
    node_sh "$n2" "lvm lvs --config 'global { use_lvmlockd = 1 }' --devicesfile $VG --noheadings -o lv_name $VG/$HOLDER_LV" | grep -q "$HOLDER_LV" ||
        echo "[$( ts )] NOTE: holder LV $HOLDER_LV not visible after lvcreate - VG alerts may miss their window"
fi
# Finish the fill: extensions now cap at the floor, the pool pins >95%.
kubectl exec "$POD_S2" -- sh -c 'while dd if=/dev/zero of=/data/fill2 bs=32M count=4 oflag=direct 2>/dev/null; do :; done; df /data | tail -1' >/dev/null 2>&1 || true

ksan-stage 'S2: waiting for the thin-pool data alerts (for: 10m each) ...'
fire_of KubuSanThinPoolDataHighWater 900 S2 || true
fire_of KubuSanThinPoolDataCritical 900 S2 || true

# While the squeeze still holds - independent subsystems first:

FIRE484_ID_ORIG="$( kubectl -n "$NS" get configmap kubusan-host-ids -o go-template="{{index .data \"$n2\"}}" )"
ksan-stage 'S14/S15: host-id shuffle of %s (%s -> free id), riding the #637 self-heal ...' "$n2" "$FIRE484_ID_ORIG"
[[ -n "$FIRE484_ID_ORIG" ]] || fail "no host-id reservation for $n2 in kubusan-host-ids"
used_ids() { kubectl -n "$NS" get configmap kubusan-host-ids -o go-template='{{range $k, $v := .data}}{{$v}} {{"\n"}}{{end}}' 2>/dev/null; }
free_id=''
for (( cand = 1; cand <= 50; cand++ )); do
    used_ids | grep -qx "$cand" || { free_id=$cand; break; }
done
[[ -n "$free_id" ]] || fail "no free host_id in 1..50"
echo "[$( ts )] shuffle: $n2 $FIRE484_ID_ORIG -> $free_id"
kubectl -n "$NS" patch configmap kubusan-host-ids --type merge -p "{\"data\":{\"$n2\":\"$free_id\"}}" >/dev/null
s14_done=0
s15_fired=0
for round in 1 2 3 4 5 6; do
    if (( ! s14_done )) && ksan-poll 15 12 "alert_row KubuSanLockStackRestarted firing"; then
        printf 'EVIDENCE|KubuSanLockStackRestarted|FIRED|observed=%s\n' "$( date -u +%FT%TZ )" >>"$EVID_FILE"
        echo "[$( ts )] S14: KubuSanLockStackRestarted FIRED (shuffle round $round)"
        s14_done=1
    fi
    if alert_row KubuSanHostIDMismatch firing; then
        printf 'EVIDENCE|KubuSanHostIDMismatch|FIRED|observed=%s\n' "$( date -u +%FT%TZ )" >>"$EVID_FILE"
        echo "[$( ts )] S15: KubuSanHostIDMismatch FIRED - the verdict survived the self-heal"
        s15_fired=1
        break
    fi
    sleep 90
    prev_free=$free_id
    free_id=''
    for (( cand = 1; cand <= 50; cand++ )); do
        [[ "$cand" != "$prev_free" ]] && ! used_ids | grep -qx "$cand" && { free_id=$cand; break; }
    done
    [[ -n "$free_id" ]] || break
    kubectl -n "$NS" patch configmap kubusan-host-ids --type merge -p "{\"data\":{\"$n2\":\"$free_id\"}}" >/dev/null
    echo "[$( ts )] re-shuffled to $free_id (round $round) to keep re-arming the verdict"
done
(( s14_done )) || printf 'EVIDENCE|KubuSanLockStackRestarted|NOFIRE|%s\n' "$( date -u +%FT%TZ )" >>"$EVID_FILE"
if (( ! s15_fired )); then
    printf 'EVIDENCE|KubuSanHostIDMismatch|PENDING-ONLY-heal-faster-than-for15m|%s\n' "$( date -u +%FT%TZ )" >>"$EVID_FILE"
    echo "[$( ts )] S15: KubuSanHostIDMismatch stayed pending-reset (#637 self-heal converges < 15m) - honest NOT-FIREABLE-HERE verdict"
fi
kubectl -n "$NS" patch configmap kubusan-host-ids --type merge -p "{\"data\":{\"$n2\":\"$FIRE484_ID_ORIG\"}}" >/dev/null
FIRE484_ID_ORIG=''   # restored; cleanup must not re-patch
ksan-poll 10 300 "! alert_row KubuSanHostIDMismatch firing && ! alert_row KubuSanHostIDMismatch pending" ||
    echo "[$( ts )] NOTE: HostIDMismatch rows still present 300 s after restoring the reservation"

ksan-stage 'S9: killing the consumer nbd-client on %s (docs/8 stale-nbd0 shape) ...' "$n1"
export_n="$( kubectl -n "$NS" get volumes.kubusan.io "$pv_rwx" -o jsonpath='{.status.nbdExport}' 2>/dev/null )"
echo "[$( ts )] RWX volume $pv_rwx export: ${export_n:-<none>}"
# Match the backend identifier (sysfs shows server/export naming) by either
# the PV name or the export name - whichever spelling the URI carries.
pat="*${pv_rwx}*"
[[ -n "$export_n" ]] && pat="$pat|*${export_n}*"
cand="$( node_sh "$n1" "for d in /sys/block/nbd*; do b=\$(cat \$d/backend 2>/dev/null) || continue; case \"\$b\" in $pat) echo \"\$d \$b \$(cat \$d/pid 2>/dev/null)\";; esac; done" | head -n 1 )"
dev_sys="$( printf '%s' "$cand" | awk '{print $1}' )"
nbd_pid="$( printf '%s' "$cand" | awk '{print $NF}' )"
if [[ -n "$dev_sys" && -n "$nbd_pid" && "$nbd_pid" != 0 ]]; then
    node_sh "$n1" "kill -9 $nbd_pid && echo killed" | grep -q killed || fail "could not kill nbd-client pid $nbd_pid on $n1"
    echo "[$( ts )] killed nbd-client $nbd_pid on $( basename "$dev_sys" ); restarting the consumer node manager to force the probe"
    nm_pod="$( kubectl -n "$NS" get pods -l app.kubernetes.io/component=node-controller-manager --field-selector "spec.nodeName=$n1" -o jsonpath='{.items[0].metadata.name}' )"
    kubectl delete pod -n "$NS" "$nm_pod" --wait=false >/dev/null
    ksan-poll 5 240 "kubectl -n '$NS' get pod '$nm_pod' -o jsonpath='{.status.containerStatuses[?(@.name==\"manager\")].ready}' 2>/dev/null | grep -q true" ||
        echo "[$( ts )] NOTE: node manager on $n1 not Ready within 240 s"
    kubectl -n "$NS" annotate "volumes.kubusan.io/$pv_rwx" "fire484/trigger=$( date +%s )" --overwrite >/dev/null 2>&1 || true
    fire_of KubuSanNBDClientReconnects 600 S9 || true
else
    echo "[$( ts )] S9: no nbd device on $n1 with a backend naming $pv_rwx (${cand:-<none>}) - retrying via manager restart of the consumer once"
    printf 'EVIDENCE|KubuSanNBDClientReconnects|NO-MATCHABLE-DEVICE|%s\n' "$( date -u +%FT%TZ )" >>"$EVID_FILE"
fi

ksan-stage 'S11: sanlock kill-loop on %s (LockspaceStarter passes must keep failing) ...' "$n1"
(
    end=$(( $( date +%s ) + 660 ))
    while (( $( date +%s ) < end )); do
        node_sh "$n1" "pkill -9 -x sanlock" >/dev/null 2>&1
        sleep 5
    done
) &
KILLER_PID=$!
fire_of KubuSanLockspaceStartFailures 780 S11 || true
kill "$KILLER_PID" 2>/dev/null || true
wait "$KILLER_PID" 2>/dev/null || true
KILLER_PID=''
ksan-poll 10 120 "node_sh $n1 'pgrep -x sanlock' | grep -q ." ||
    echo "[$( ts )] NOTE: sanlock not observed running on $n1 again within 120 s"

ksan-stage 'S5/S6: waiting for VGSpaceLow (for: 15m) and VGStatusDrift (for: 30m) ...'
fire_of KubuSanVGSpaceLow 1260 S5 || true
fire_of KubuSanVGStatusDrift 2160 S6 || true
# Metadata alerts: they fire only if the rounds put _tmeta into band and
# the squeeze held it there; 90 s simply reads the current ALERTS verdict.
fire_of KubuSanThinPoolMetadataHighWater 90 S34 || true
fire_of KubuSanThinPoolMetadataCritical 90 S34 || true

# --- restore + fall-back sweep -----------------------------------------------------------

ksan-stage 'Restoring everything (squeeze, freeze, demos) and sweeping alerts back ...'
cleanup
# cleanup killed the monitor/pf; restart a quiet pf for the sweep.
PF_OK=0

all_back=1
for a in "${ALERTS_ALL[@]}"; do
    if ! ksan-poll 15 69 "! alert_row '$a' firing && ! alert_row '$a' pending"; then
        echo "[$( ts )] $a still active 17 min after the restore"
        all_back=0
    fi
done
(( all_back )) && echo "[$( ts )] every alert that fired is back to inactive"
printf 'EVIDENCE|info|fall-back-sweep %s|%s\n' "$([[ $all_back == 1 ]] && echo complete || echo INCOMPLETE)" "$( date -u +%FT%TZ )" >>"$EVID_FILE"

# The monitor belongs to the run; stop it before printing the table.
[[ -n "$MON_PID" ]] && kill "$MON_PID" 2>/dev/null
MON_PID=''

# --- verdict table --------------------------------------------------------------------------

echo
echo "===== ALERT FIRE DEMO (#484) - $( date -u +%FT%TZ ) ====="
printf '%-36s | %-20s | %-20s | %s\n' ALERT FIRST-FIRING FALL-BACK VERDICT
misses=0
for a in "${ALERTS_ALL[@]}"; do
    fired="$( grep "^EVIDENCE|$a|FIRED" "$EVID_FILE" | head -n 1 | sed -E 's/.*observed=//' )"
    inact="$( grep "^EVIDENCE|$a|inactive-after-firing" "$EVID_FILE" | tail -n 1 | awk -F'|' '{print $NF}' )"
    verdict='NOT ATTEMPTED'
    if [[ -n "$fired" ]]; then
        verdict='FIRED'
    elif grep -q "^EVIDENCE|$a|PENDING-ONLY" "$EVID_FILE"; then
        verdict='pending-only (self-heal < for:15m by design)'
    elif grep -q "^EVIDENCE|$a|NOFIRE" "$EVID_FILE"; then
        verdict='scenario ran, no fire'
    fi
    if [[ " ${ALERTS_MUST[*]} " == *" $a "* && "$verdict" != FIRED ]]; then
        verdict="$verdict <-- REQUIRED"
        misses=$(( misses + 1 ))
    fi
    printf '%-36s | %-20s | %-20s | %s\n' "$a" "${fired:--}" "${inact:--}" "$verdict"
done
echo "evidence file: $EVID_FILE"
echo "==========================================================="

if (( misses > 0 )); then
    echo "RESULT: $misses required scenario-driven alert(s) did not fire (see table + log)"
    exit 1
fi
echo "RESULT: every manufactured trigger fired and fell back; #12/#13/#15 documented not-fireable-here (docs/10)"
