#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Power-failure scenarios (docs/4-power-failure-spike.md) against an
# EXTERNAL cluster reached via kubectl/oc (node crashes through
# `oc debug node/... -- chroot /host` + sysrq).  T3 acceptance runner
# for P4c; the single-node QEMU variant is tests/lab/power-fail.sh.
#
# Usage: KUBECONFIG=... tests/power-fail-external.sh <scenario> [node]
#   scenarios: s1 s2 s4 s6 s7
#   node: optional node name override for the victim (default: the node
#         hosting the target pod / controller leader)
#
# Each scenario prints 'S? RESULT: PASS|FAIL' as its final line.

set -o errexit -o pipefail -o nounset

NS=kubesan-system
K="${KUBECONFIG:-}"
[[ -n "$K" ]] || { echo "KUBECONFIG required" >&2; exit 1; }

k() { kubectl --kubeconfig "$K" "$@"; }

log() { echo "[$(date +%H:%M:%S)] $*" >&2; }

node_of() { # <kind/name> <ns>
    k get "$1" -n "$2" -o jsonpath='{.spec.nodeName}' 2>/dev/null
}

crash_node() { # <node> — hard reboot via sysrq, debug pod dies with the node
    log "crashing node $1 (sysrq-b)"
    k debug "node/$1" -- chroot /host sh -c \
        'echo 1 > /proc/sys/kernel/sysrq; sync; echo b > /proc/sysrq-trigger' \
        >/dev/null 2>&1 || true
}

wait_node_ready() { # <node> [timeout]
    local t="${2:-600}"
    log "waiting for node $1 Ready (<=${t}s)"
    timeout "$t" kubectl --kubeconfig "$K" wait --for=condition=Ready "node/$1" >/dev/null
}

wait_pvc_bound() { # <pvc> [ns]
    local deadline=$(( SECONDS + ${PVC_WAIT:-180} ))
    until kubectl --kubeconfig "$K" get pvc "$1" -n "${2:-default}" \
            -o jsonpath='{.status.phase}' 2>/dev/null | grep -q Bound; do
        (( SECONDS < deadline )) || { echo "pvc $1 never bound" >&2; return 1; }
        sleep 2
    done
}

start_writer() { # <pvc> — pod with fsync loop, prints writes; returns pod name
    k apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: pfi-writer
  labels: { app: pfi-writer }
spec:
  containers:
  - name: w
    image: quay.io/fedora/fedora-minimal:44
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
    securityContext:
      runAsUser: 0
  volumes:
  - name: data
    persistentVolumeClaim: { claimName: $1 }
EOF
}

checksum_of() { # <pvc> — read counter via a fresh reader pod on any node
    local out
    k delete pod pfi-reader --ignore-not-found --wait=true >/dev/null 2>&1 || true
    k run pfi-reader --image=quay.io/fedora/fedora-minimal:44 \
        --restart=Never --overrides="{\"spec\":{\"containers\":[{\"name\":\"pfi-reader\",\"image\":\"quay.io/fedora/fedora-minimal:44\",\"command\":[\"cat\",\"/data/counter.txt\"],\"volumeMounts\":[{\"name\":\"d\",\"mountPath\":\"/data\"}]}],\"volumes\":[{\"name\":\"d\",\"persistentVolumeClaim\":{\"claimName\":\"$1\"}}]}}" \
        >/dev/null 2>&1 || true
    timeout 180 kubectl --kubeconfig "$K" wait --for=jsonpath='{.status.phase}'=Succeeded pod/pfi-reader >/dev/null 2>&1 || true
    out=$(k logs pfi-reader 2>/dev/null || true)
    k delete pod pfi-reader --ignore-not-found --wait=true >/dev/null 2>&1 || true
    echo "$out"
}

make_pvc() { # <name> [size] [accessmode]
    k apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: { name: $1 }
spec:
  accessModes: ["${3:-ReadWriteOnce}"]
  storageClassName: kubesan-thin
  resources: { requests: { storage: "${2:-2Gi}" } }
EOF
}

cleanup() {
    k delete pod pfi-writer pfi-reader --ignore-not-found --wait=true >/dev/null 2>&1 || true
    k delete pvc pfi-data pfi-big --ignore-not-found --wait=true >/dev/null 2>&1 || true
}

require_driver_ready() {
    k -n "$NS" wait --for=condition=Ready pod -l app=csi-node-plugin --timeout=300s \
        >/dev/null 2>&1 || true
    log "driver pods: $(k -n "$NS" get pods --no-headers | wc -l)"
}

scenario_s1() {
    cleanup
    make_pvc pfi-data 2Gi
    wait_pvc_bound pfi-data
    start_writer pfi-data >/dev/null
    sleep 5
    local victim; victim=$(node_of pod/pfi-writer default)
    log "writer running on $victim"
    sleep 5
    crash_node "$victim"
    wait_node_ready "$victim" || { echo "S1 RESULT: FAIL (node did not rejoin)"; return 1; }
    sleep 10
    require_driver_ready
    # force reschedule (do not wait for the 5-min eviction timer)
    k delete pod pfi-writer --ignore-not-found --wait=true >/dev/null 2>&1
    start_writer pfi-data >/dev/null
    sleep 12
    local phase; phase=$(k get pod pfi-writer -o jsonpath='{.status.phase}')
    local sum; sum=$(checksum_of pfi-data)
    log "rescheduled phase=$phase counter='$sum'"
    if [[ "$phase" == Running && "$sum" == cycle* ]]; then
        echo "S1 RESULT: PASS"
    else
        echo "S1 RESULT: FAIL (phase=$phase sum=$sum)"
    fi
}

scenario_s2() {
    cleanup
    # in-flight CreateVolume: big PVC then crash the controller leader node
    k delete sc kubesan-thin-large --ignore-not-found >/dev/null 2>&1
    k get sc kubesan-thin -o json | python3 -c '
import json,sys
sc=json.load(sys.stdin)
sc["metadata"]={"name":"kubesan-thin-large"}
sc.pop("status",None); sc.pop("spec",{}).pop("volumeBindingMode",None)
json.dump(sc,sys.stdout)' | k apply -f - >/dev/null
    k apply -f - <<EOF >/dev/null
apiVersion: v1
kind: PersistentVolumeClaim
metadata: { name: pfi-big }
spec:
  accessModes: ["ReadWriteOnce"]
  storageClassName: kubesan-thin-large
  resources: { requests: { storage: "150Gi" } }
EOF
    sleep 1
    # The csi-provisioner lease identity is random (no pod mapping), so
    # find the replica that actually handled CreateVolume in its logs.
    local victim="" p
    sleep 2
    for p in $(k -n "$NS" get pods -l app.kubernetes.io/component=csi-controller-plugin \
            -o jsonpath='{.items[*].metadata.name}'); do
        if k -n "$NS" logs "$p" -c csi-provisioner --since=15s 2>/dev/null \
                | grep -q 'pfi-big\|pvc-'; then
            victim=$(node_of "pod/$p" "$NS"); break
        fi
    done
    if [[ -z "$victim" ]]; then
        p=$(k -n "$NS" get pods -l app.kubernetes.io/component=csi-controller-plugin \
            -o jsonpath='{.items[0].metadata.name}')
        victim=$(node_of "pod/$p" "$NS")
    fi
    [[ -n "$victim" ]] || { echo "S2 RESULT: FAIL (no controller pod resolved)"; k delete pvc pfi-big --ignore-not-found >/dev/null 2>&1; k delete sc kubesan-thin-large --ignore-not-found >/dev/null 2>&1; return 1; }
    log "crashing controller-leader node $victim mid CreateVolume"
    crash_node "$victim"
    wait_node_ready "$victim" || { echo "S2 RESULT: FAIL (node did not rejoin)"; return 1; }
    sleep 30
    require_driver_ready
    local phase; phase=$(k get pvc pfi-big -o jsonpath='{.status.phase}' 2>/dev/null)
    local n; n=$(k -n "$NS" get volumes.kubesan.io --no-headers 2>/dev/null | wc -l)
    log "pfi-big phase=$phase volumeCRs=$n"
    if [[ "$phase" == Bound ]]; then
        k delete pvc pfi-big --ignore-not-found --wait=true >/dev/null 2>&1
        echo "S2 RESULT: PASS"
    else
        echo "S2 RESULT: FAIL (pvc phase=$phase)"
    fi
    k delete sc kubesan-thin-large --ignore-not-found >/dev/null 2>&1
}

scenario_s6() {
    cleanup
    make_pvc pfi-data 2Gi
    wait_pvc_bound pfi-data
    start_writer pfi-data >/dev/null
    sleep 6
    local nodeds; nodeds=$(node_of pod/pfi-writer default)
    local podname; podname=$(k -n "$NS" get pods \
        -l app.kubernetes.io/component=csi-node-plugin \
        --field-selector "spec.nodeName=$nodeds" -o jsonpath='{.items[0].metadata.name}')
    log "killing csi-node-plugin $podname on $nodeds (no reboot)"
    k -n "$NS" delete pod "$podname" --wait=false
    sleep 15
    local sum; sum=$(checksum_of pfi-data)
    log "counter after plugin restart: '$sum'"
    if [[ "$sum" == cycle* ]]; then echo "S6 RESULT: PASS"; else echo "S6 RESULT: FAIL (sum=$sum)"; fi
}

scenario_s7() {
    cleanup
    make_pvc pfi-data 2Gi
    wait_pvc_bound pfi-data
    start_writer pfi-data >/dev/null
    sleep 5
    local victim; victim=$(node_of pod/pfi-writer default)
    crash_node "$victim"
    # second crash before drivers on that node are Ready
    sleep 20
    k get nodes >/dev/null 2>&1 || true
    crash_node "$victim" || true
    wait_node_ready "$victim" 900 || { echo "S7 RESULT: FAIL (node did not rejoin after 2nd crash)"; return 1; }
    sleep 20
    require_driver_ready
    k delete pod pfi-writer --ignore-not-found --wait=true >/dev/null 2>&1
    start_writer pfi-data >/dev/null
    sleep 12
    local sum; sum=$(checksum_of pfi-data)
    local phase; phase=$(k get pod pfi-writer -o jsonpath='{.status.phase}')
    if [[ "$phase" == Running && "$sum" == cycle* ]]; then
        echo "S7 RESULT: PASS"
    else
        echo "S7 RESULT: FAIL (phase=$phase sum=$sum)"
    fi
}

scenario_s4() {
    cleanup
    make_pvc pfi-data 2Gi
    wait_pvc_bound pfi-data
    start_writer pfi-data >/dev/null
    sleep 6
    local victim; victim=$(node_of pod/pfi-writer default)
    k patch pvc pfi-data -p '{"spec":{"resources":{"requests":{"storage":"4Gi"}}}}' >/dev/null
    sleep 2
    log "crashing $victim mid expansion"
    crash_node "$victim"
    wait_node_ready "$victim" || { echo "S4 RESULT: FAIL (node did not rejoin)"; return 1; }
    sleep 30
    require_driver_ready
    # the mounted writer pod may need a nudge (kubelet remount after reboot)
    k delete pod pfi-writer --ignore-not-found --wait=true >/dev/null 2>&1
    start_writer pfi-data >/dev/null
    sleep 15
    local cap phase
    cap=$(k get pvc pfi-data -o jsonpath='{.status.capacity.storage}')
    phase=$(k get pod pfi-writer -o jsonpath='{.status.phase}')
    log "cap=$cap phase=$phase"
    if [[ "$cap" == 4Gi && "$phase" == Running ]]; then
        echo "S4 RESULT: PASS"
    else
        echo "S4 RESULT: FAIL (cap=$cap phase=$phase)"
    fi
}

main() {
    local sc="${1:-}"
    case "$sc" in
        s1) scenario_s1 ;;
        s2) scenario_s2 ;;
        s4) scenario_s4 ;;
        s6) scenario_s6 ;;
        s7) scenario_s7 ;;
        cleanup) cleanup ;;
        *) echo "usage: $0 <s1|s2|s4|s6|s7|cleanup>" >&2; exit 2 ;;
    esac
    cleanup >/dev/null 2>&1 || true
}

main "$@"
