# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# shellcheck disable=SC2154  # NODES and TEST_IMAGE are provided by tests/run.sh
#
# KubuSanNodeMaintenance fenced-node FORCE path live test (issue #630,
# docs/14 invariants 1 "No fencing-by-assumption" and 2 "No lease
# violence").  This test KILLS a node: it is feature-gated on
# `ksan-requires-feature node-force-takeover` and never runs in an
# ordinary suite pass; run it deliberately against a throwaway lab.
#
# The reconciler (internal/manager/cluster/nodemaintenance_controller.go)
# must sequence the takeover of issue #65 (kubusan.io/force-activate)
# honestly: validation accepts assumptions.nodeFenced=true only
# against evidence (heartbeat gone, explicit targetNode), the CR then
# takes phase WaitingLeaseExpiry documenting status.leaseExpiresAt,
# and only after that documented moment it arms the one-shot takeover
# annotation - never before, never touching sanlock itself.  Every
# assertion reads the CR status/events, the Volume annotation, the
# pool activation and real I/O on the surviving node:
#
#   Case 1 (regression, live node): Evacuate WITHOUT nodeFenced while
#     the volume is in use parks Blocked/VolumesInUse - the unchanged
#     live-path behavior of main (and it must NOT arm anything).
#
#   Case 2 (regression, dead node, no assumption): after the kill, an
#     Evacuate without nodeFenced still parks Blocked (VolumesInUse on
#     the stale attachment); no leaseExpiresAt, no WaitingLeaseExpiry
#     phase, no annotation - the force path never runs by accident.
#
#   Case 3 (the honest force path): Evacuate with nodeFenced=true and
#     targetNode=<survivor> validates (the heartbeat evidence holds),
#     takes WaitingLeaseExpiry with the expiry documented and the
#     Warning event MaintenanceWaitingLeaseExpiry, stays un-armed
#     inside the window, and arms the force-activate annotation only
#     at/after the documented expiry (event
#     MaintenanceForcedTakeoverArmed timestamp >= leaseExpiresAt -
#     the lease-sequencing evidence for the report).  A consumer pod
#     then starts on the target through the real issue #65 takeover
#     (event ActivationForcedTakeover, pool status.activeOnNode moves
#     there, data readable and writable), and the CR converges to
#     terminal Done (target Done on the target node,
#     MaintenancePoolRelocated, MaintenanceComplete).
#
#   Case 4 (return of the fenced node): the node powers back on and
#     must return Ready; a HostIDMismatch trail (issue #351) after the
#     reboot is DOCUMENTED (reported, waited out), never "fixed" from
#     here.
#
# Exactly ONE node down at a time, target node chosen among the
# survivors; API/etcd quorum watched after the kill.  Every wait is
# bounded.  Requires >= 3 nodes (a third survives alongside the
# takeover target).

ksan-supported-modes Thin
ksan-requires-nodes 3
ksan-requires-feature node-force-takeover

node_a="${NODES[0]}" # the node that will be fenced (volume owner)
node_b="${NODES[1]}" # takeover target (survivor)
node_c="${NODES[2]}" # untouched witness / quorum anchor
run_id="$( date +%s )"
cr_force="force-${run_id}"
cr_reg_live="reglive-${run_id}"
cr_reg_dead="regdead-${run_id}"
pv=''
writer_pod=force630-writer
power_method=''
bmh_ns=openshift-machine-api

# The controller's lease window (internal/manager/cluster/
# nodemaintenance_controller.go leaseExpiryWindow = lvm2's documented
# "a few seconds to 3 min" takeover bound).  The script treats it as
# the expected arm delay; the hard honesty assertion is arm-time >=
# status.leaseExpiresAt, not this constant.
lease_window_s=180

# The image for writer/killer pods: the suite's test image when the
# runner has one, else the crash-lib fallback (POSIX sh only below).
image="${TEST_IMAGE:-${FORCE630_IMAGE:-quay.io/fedora/fedora-minimal:44}}"
marker="KUBUSAN-FORCE630-${run_id}"

fail() {
    echo "FAIL: $*" >&2
    exit 1
}

cleanup() {
    kubectl delete --namespace kubusan-system kmaint "$cr_force" "$cr_reg_live" "$cr_reg_dead" \
        --ignore-not-found --wait=false > /dev/null 2>&1 || true
    kubectl delete pod "$writer_pod" force630-reader pfe-crash-630 --ignore-not-found --wait=false > /dev/null 2>&1 || true
    kubectl delete pvc test-pvc --ignore-not-found --wait=false > /dev/null 2>&1 || true
    # Belt and braces: the fenced node must never be left down by this test.
    power_on_quiet
}
trap cleanup EXIT

# --- power machinery (BareMetalHost first, nsenter pod as fallback) ---

bmh_of() { # <node> -> BMH name or empty
    local short=${1%%.*}
    kubectl get baremetalhost -n "$bmh_ns" "$short" --ignore-not-found \
        -o jsonpath='{.metadata.name}' --request-timeout=20s
}

power_on_quiet() {
    [[ "$power_method" == bmh:* ]] || return 0
    local bmh=${power_method#bmh:}
    kubectl patch baremetalhost -n "$bmh_ns" "$bmh" --type merge \
        -p '{"spec":{"online":true}}' > /dev/null 2>&1 || true
}

kill_node() { # <node>
    local bmh
    bmh="$( bmh_of "$1" )"
    if [[ -n "$bmh" ]]; then
        power_method="bmh:${bmh}"
        echo "killing node $1 via BareMetalHost ${bmh} (spec.online=false, BMC power-off, no drain)"
        kubectl patch baremetalhost -n "$bmh_ns" "$bmh" --type merge \
            -p '{"spec":{"online":false}}' --request-timeout=30s ||
            fail "could not power off BareMetalHost $bmh"
        return
    fi
    echo "no BareMetalHost for $1 - falling back to the privileged nsenter power-off pod"
    power_method=pod
    kubectl create serviceaccount pfe-crash-630 --ignore-not-found >/dev/null
    kubectl adm policy add-scc-to-user privileged -z pfe-crash-630 >/dev/null 2>&1 || true
    kubectl apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata: { name: pfe-crash-630, labels: { app: pfe-crash-630 } }
spec:
  serviceAccountName: pfe-crash-630
  hostPID: true
  nodeName: $1
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
  - name: kill
    image: $image
    command: [chroot, /host, sh, -c,
      "echo 1 > /proc/sys/kernel/sysrq; sync; sleep 3; systemctl poweroff || echo o > /proc/sysrq-trigger"]
    securityContext: { privileged: true }
    volumeMounts: [{ name: host, mountPath: /host }]
  volumes: [{ name: host, hostPath: { path: / } }]
EOF
}

power_on() { # <node>
    if [[ "$power_method" == bmh:* ]]; then
        local bmh=${power_method#bmh:}
        echo "powering node $1 back on via BareMetalHost $bmh"
        kubectl patch baremetalhost -n "$bmh_ns" "$bmh" --type merge \
            -p '{"spec":{"online":true}}' --request-timeout=30s ||
            fail "could not power BareMetalHost $bmh back on"
    else
        fail "power_method=pod: this cluster offers no API power-on; node $1 must be started MANUALLY now"
    fi
}

node_ready() { [[ "$( kubectl get node "$1" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' --request-timeout=20s 2> /dev/null )" == True ]]; }

wait_not_ready() { # <node> <timeout-s>
    ksan-poll 3 "$(( $2 / 3 ))" \
        "[[ \"\$( kubectl get node \"$1\" -o jsonpath='{.status.conditions[?(@.type==\"Ready\")].status}' --request-timeout=20s 2> /dev/null )\" != True ]]"
}

# --- kmaint helpers (same shapes as tests/t/node-maintenance.sh) ---

kmaint_get() { kubectl get --namespace kubusan-system kmaint "$1" -o "jsonpath=$2" --request-timeout=20s; }
kmaint_phase() { kmaint_get "$1" '{.status.phase}'; }
kmaint_cond_field() { kmaint_get "$1" "{.status.conditions[?(@.type==\"$2\")].$3}"; }
kmaint_target_field() { kmaint_get "$1" "{.status.targets[?(@.pool==\"$pv\")].$2}"; }

wait_kmaint_phase() { # <cr> <phase> <timeout-s>
    ksan-poll 2 "$3" "[[ \"\$( kmaint_get \"$1\" '{.status.phase}' 2> /dev/null )\" == \"$2\" ]]"
}

kmaint_event() { # <cr> <reason> -> "<name> <type> <lastTimestamp>"
    kubectl get events --namespace kubusan-system --request-timeout=20s \
        --field-selector "involvedObject.kind=KubuSanNodeMaintenance,involvedObject.name=$1,reason=$2" \
        --no-headers -o custom-columns=NAME:.metadata.name,TYPE:.type,TS:.lastTimestamp 2> /dev/null | head -n 1
}

wait_kmaint_event() { # <cr> <reason> <type> <timeout-s>
    ksan-poll 2 "$4" "kmaint_event \"$1\" \"$2\" | grep -q ' $3 '"
}

volume_annotation() {
    kubectl get --namespace kubusan-system volumes.kubusan.io "$pv" \
        -o "jsonpath={.metadata.annotations.kubusan\.io/force-activate}" --request-timeout=20s 2> /dev/null
}

epoch_of() { date -d "$1" +%s 2> /dev/null || echo 0; }

# --- ACTUAL TEST ---

# Refuse to run against a cluster where a killed master would fight a
# remediation controller.
if [[ -n "$( kubectl get machinehealthchecks -n openshift-machine-api \
        -o jsonpath='{range .items[?(@.spec.enableRemediations == true)]}{.metadata.name} {end}' \
        --request-timeout=20s 2> /dev/null )" ]]; then
    fail "MachineHealthChecks with enabled remediations exist - a power-off would trigger remediation; refusing"
fi

ksan-stage 'Creating thin FILESYSTEM volume and pinning a writing pod to node "%s"...' "${node_a}"
ksan-create-fs-volume test-pvc 64Mi
pv="$( kubectl get pvc test-pvc -o jsonpath='{.spec.volumeName}' --request-timeout=20s )"
[[ -n "$pv" ]] || fail 'PVC test-pvc did not bind to a PV'

kubectl create -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: $writer_pod
spec:
  nodeName: $node_a
  restartPolicy: Never
  containers:
    - name: writer
      image: $image
      command: ["sh", "-c"]
      args:
        - |
          echo "$marker" > /data/marker.txt && sync /data/marker.txt
          i=0
          while :; do
              i=\$((i+1))
              echo "tick \$i \$RANDOM" > /data/counter.txt
              sync /data/counter.txt 2> /dev/null || sync
              sleep 2
          done
      volumeMounts:
        - name: data
          mountPath: /data
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: test-pvc
EOF
ksan-wait-for-pod-to-start-running 180 "$writer_pod"

ksan-stage 'Waiting for the attachment and pool activation on "%s"...' "${node_a}"
ksan-poll 2 150 "[[ \"\$( kubectl get --namespace kubusan-system \"volumes.kubusan.io\" \"$pv\" -o jsonpath='{.status.attachedToNodes}' --request-timeout=20s 2> /dev/null )\" == *\"$node_a\"* ]]" ||
    fail "volume $pv never reported its attachment on $node_a"
ksan-poll 2 150 "[[ \"\$( kubectl get --namespace kubusan-system thinpoollv \"$pv\" -o jsonpath='{.status.activeOnNode}' --request-timeout=20s 2> /dev/null )\" == \"$node_a\" ]]" ||
    fail "thin pool $pv never activated on $node_a"

ksan-stage 'Case 1: Evacuate WITHOUT nodeFenced on a LIVE node stays Blocked (main-parity regression)...'
kubectl create -f - <<EOF
apiVersion: kubusan.io/v1alpha1
kind: KubuSanNodeMaintenance
metadata:
  name: $cr_reg_live
  namespace: kubusan-system
spec:
  nodeName: $node_a
  action: Evacuate
  evictionPolicy: Refuse
  pools:
    - $pv
EOF
wait_kmaint_phase "$cr_reg_live" Blocked 120 || fail "regression CR $cr_reg_live did not park Blocked"
[[ "$( kmaint_cond_field "$cr_reg_live" Blocked reason )" == VolumesInUse ]] ||
    fail "regression CR Blocked reason != VolumesInUse"
[[ -z "$( kmaint_get "$cr_reg_live" '{.status.leaseExpiresAt}' )" ]] ||
    fail "no-lease path must not compute a leaseExpiresAt"
[[ -z "$( volume_annotation )" ]] || fail "regression CR armed the takeover annotation"
kubectl delete --namespace kubusan-system kmaint "$cr_reg_live" --wait=false --timeout=60s

ksan-stage 'Killing node "%s" (the volume owner; the fenced-node force path needs a truly dead holder)...' "${node_a}"
kill_node "$node_a"
wait_not_ready "$node_a" 300 || fail "node $node_a did not go NotReady within 300 s"
echo "node $node_a is NotReady (fence evidence established)"

# Quorum check while down: the API and a majority of masters stay up.
node_ready "$node_b" || fail "survivor $node_b is not Ready after the kill"
node_ready "$node_c" || fail "survivor $node_c is not Ready after the kill"
ready_masters="$( kubectl get nodes -o json | python3 -c '
import json, sys
d = json.load(sys.stdin)
print(sum(1 for n in d["items"]
          if "node-role.kubernetes.io/master" in n["metadata"].get("labels", {})
          and any(c["type"] == "Ready" and c["status"] == "True" for c in n["status"]["conditions"])))' )"
(( ready_masters >= 2 )) || fail "master quorum lost after the kill (ready masters: $ready_masters)"
echo "quorum intact: $ready_masters/3 masters Ready"

# The writer pod object cannot drain from a dead node - the runbook
# deletes it (takeover-external.sh does the same before annotating).
kubectl delete pod "$writer_pod" --force --grace-period=0 --ignore-not-found --wait=false
sleep 5

ksan-stage 'Case 2: dead node + NO nodeFenced still parks Blocked, never arms (regression)...'
kubectl create -f - <<EOF
apiVersion: kubusan.io/v1alpha1
kind: KubuSanNodeMaintenance
metadata:
  name: $cr_reg_dead
  namespace: kubusan-system
spec:
  nodeName: $node_a
  action: Evacuate
  evictionPolicy: Refuse
  pools:
    - $pv
EOF
wait_kmaint_phase "$cr_reg_dead" Blocked 180 || fail "dead-node CR without nodeFenced did not park Blocked (behavior changed!)"
sleep 30
phase_dead="$( kmaint_phase "$cr_reg_dead" )"
[[ "$phase_dead" == Blocked ]] || fail "dead-node CR without nodeFenced moved out of Blocked ($phase_dead)"
[[ -z "$( kmaint_get "$cr_reg_dead" '{.status.leaseExpiresAt}' )" ]] ||
    fail "no nodeFenced -> no lease arithmetic must run"
[[ -z "$( volume_annotation )" ]] || fail "no nodeFenced -> the takeover must not be armed"
kubectl delete --namespace kubusan-system kmaint "$cr_reg_dead" --wait=false --timeout=60s

ksan-stage 'Case 3: Evacuate WITH nodeFenced=true takes the honest WaitingLeaseExpiry on "%s"...' "${node_a}"
kubectl create -f - <<EOF
apiVersion: kubusan.io/v1alpha1
kind: KubuSanNodeMaintenance
metadata:
  name: $cr_force
  namespace: kubusan-system
spec:
  nodeName: $node_a
  action: Evacuate
  evictionPolicy: Refuse
  targetNode: $node_b
  pools:
    - $pv
  assumptions:
    nodeFenced: true
EOF
wait_kmaint_phase "$cr_force" WaitingLeaseExpiry 120 ||
    fail "force CR did not take WaitingLeaseExpiry (phase: $( kmaint_phase "$cr_force" 2> /dev/null || echo unreadable ))"
[[ "$( kmaint_cond_field "$cr_force" Validated status )" == True ]] || fail "force CR did not validate"
[[ "$( kmaint_cond_field "$cr_force" WaitingLeaseExpiry status )" == True ]] || fail "WaitingLeaseExpiry condition not True"
[[ "$( kmaint_cond_field "$cr_force" WaitingLeaseExpiry reason )" == LeaseExpiryPending ]] || fail "WaitingLeaseExpiry condition reason != LeaseExpiryPending"
lease_expires="$( kmaint_get "$cr_force" '{.status.leaseExpiresAt}' )"
[[ -n "$lease_expires" ]] || fail "status.leaseExpiresAt not documented"
echo "lease expiry documented: $lease_expires (window ${lease_window_s}s)"
wait_kmaint_event "$cr_force" MaintenanceWaitingLeaseExpiry Warning 120 ||
    fail "no MaintenanceWaitingLeaseExpiry event"

ksan-stage 'Case 3: inside the lease window nothing is armed (no lease violence, no early takeover)...'
for _ in 1 2 3; do
    [[ -z "$( volume_annotation )" ]] || fail "takeover armed INSIDE the lease window"
    [[ "$( kmaint_phase "$cr_force" )" == WaitingLeaseExpiry ]] || fail "force CR left WaitingLeaseExpiry before the window elapsed"
    sleep 15
done

ksan-stage 'Case 3: waiting for the documented arm moment (+90s tolerance)...'
arm_deadline=$(( $( epoch_of "$lease_expires" ) + 90 ))
armed=0
while (( $( date +%s ) < arm_deadline )); do
    if [[ "$( volume_annotation )" == "$node_b" ]]; then armed=1; break; fi
    sleep 5
done
(( armed )) || fail "force-activate annotation was not armed toward $node_b by $arm_deadline (phase $( kmaint_phase "$cr_force" ))"
wait_kmaint_event "$cr_force" MaintenanceForcedTakeoverArmed Warning 60 ||
    fail "no MaintenanceForcedTakeoverArmed event after arming"

# THE lease-sequencing evidence: the arming event is not earlier than
# the documented expiry (2 s slack for timestamp rounding).
arm_ts_line="$( kmaint_event "$cr_force" MaintenanceForcedTakeoverArmed )"
arm_ts="$( epoch_of "${arm_ts_line##* }" )"
exp_ts="$( epoch_of "$lease_expires" )"
echo "EVIDENCE: leaseExpiresAt=$lease_expires (epoch $exp_ts), armed event at ${arm_ts_line##* } (epoch $arm_ts)"
(( arm_ts + 2 >= exp_ts )) || fail "takeover armed BEFORE the documented lease expiry ($arm_ts < $exp_ts)"
[[ "$( kmaint_cond_field "$cr_force" WaitingLeaseExpiry reason )" == ForcedTakeoverArmed ]] ||
    fail "WaitingLeaseExpiry condition did not flip to ForcedTakeoverArmed"

ksan-stage 'Case 3: starting the consumer on "%s" - the honest takeover must establish there...' "${node_b}"
kubectl create -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: force630-reader
spec:
  nodeName: $node_b
  restartPolicy: Never
  containers:
    - name: reader
      image: $image
      command: ["sh", "-c"]
      args:
        - |
          m=\$( cat /data/marker.txt 2> /dev/null ) || m=''
          if [ "\$m" = "$marker" ] &&
              echo "written-after-takeover" > /data/post.txt && sync /data/post.txt &&
              [ "\$( cat /data/post.txt )" = written-after-takeover ]; then
              echo "DATA-OK \$m"
              echo "WRITE-OK"
          else
              echo "DATA-FAIL marker=[\$m]"
              exit 1
          fi
          # STAY MOUNTED: the pool's status.activeOnNode witness (and
          # the takeover result itself) stands only while a consumer
          # holds the volume; exiting here would let the election
          # deactivate the pool and race the assertions away.
          sleep 3600
      volumeMounts:
        - name: data
          mountPath: /data
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: test-pvc
EOF
ksan-poll 5 140 "kubectl logs force630-reader --request-timeout=20s 2> /dev/null | grep -q WRITE-OK" || {
    kubectl logs force630-reader --tail=5 --request-timeout=20s >&2 2> /dev/null || true
    fail "the consumer on $node_b never read the marker / wrote through the takeover"
}
ksan-poll 2 150 "[[ \"\$( kubectl get --namespace kubusan-system thinpoollv \"$pv\" -o jsonpath='{.status.activeOnNode}' --request-timeout=20s 2> /dev/null )\" == \"$node_b\" ]]" ||
    fail "pool $pv never reported activation on the takeover target $node_b"
ksan-poll 2 60 "kubectl get events --namespace kubusan-system --request-timeout=20s --field-selector reason=ActivationForcedTakeover 2> /dev/null | grep -q $pv" ||
    fail "no ActivationForcedTakeover event for $pv (the issue #65 audit edge)"

ksan-stage 'Case 3: the force CR converges to Done... (this may take a pass)'
wait_kmaint_phase "$cr_force" Done 300 ||
    fail "force CR did not reach Done (phase: $( kmaint_phase "$cr_force" 2> /dev/null || echo unreadable ))"
assert_eq() { [[ "$2" == "$3" ]] || fail "$1: expected \"$2\", got \"$3\""; }
assert_eq 'Complete condition' True "$( kmaint_cond_field "$cr_force" Complete status )"
assert_eq 'target state' Done "$( kmaint_target_field "$cr_force" state )"
assert_eq 'target activeOnNode' "$node_b" "$( kmaint_target_field "$cr_force" activeOnNode )"
wait_kmaint_event "$cr_force" MaintenancePoolRelocated Normal 120 || fail "no MaintenancePoolRelocated event"
wait_kmaint_event "$cr_force" MaintenanceComplete Normal 120 || fail "no MaintenanceComplete event"

ksan-stage 'Case 4: powering "%s" back on (rejoin must stand down, issue #65 semantics)...' "${node_a}"
kubectl delete pod force630-reader --ignore-not-found --wait=false
power_on "$node_a"
ksan-poll 5 240 "node_ready \"$node_a\"" ||
    fail "node $node_a did not return Ready within 1200 s after power-on"

# Issue #351 observation (document, do not touch /etc): a rejoined
# former owner may show HostIDMismatch until the lockd stack
# converges.  Report it; wait for the node's lockspace to settle.
hostid_events="$( kubectl get events -A --request-timeout=30s 2> /dev/null | grep -c HostIDMismatch || true )"
if [[ "$hostid_events" != 0 ]]; then
    echo "NOTE (issue #351): $hostid_events HostIDMismatch event(s) after the rejoin - waiting up to 300 s for the lockd stack to settle"
    kubectl get events -A --request-timeout=30s 2> /dev/null | grep HostIDMismatch | tail -n 3
    ksan-poll 10 30 "kubectl get events -A --request-timeout=30s --field-selector reason=LockspaceStarted 2> /dev/null | grep -q \"$node_a\"" ||
        echo "NOTE (issue #351): no fresh LockspaceStarted naming $node_a yet - leave convergence to the lockd stack, do not edit the node"
fi

ksan-stage 'Cleaning up: PVC and Volume teardown through the standing owner...'
kubectl delete pvc test-pvc --ignore-not-found --wait=false
ksan-poll 5 120 "[[ -z \"\$( kubectl get --namespace kubusan-system volumes.kubusan.io \"$pv\" --ignore-not-found 2> /dev/null )\" ]]" ||
    echo "NOTE: volume CR $pv still tearing down - the suite leak check will flag it if it persists"
ksan-poll 5 60 "[[ -z \"\$( kubectl get pv \"$pv\" --ignore-not-found 2> /dev/null )\" ]]" ||
    echo "NOTE: PV $pv still released at test end - the suite leak check will flag it if it persists"

echo "FORCE-TAKEOVER TEST PASSED (fence evidence, honest lease wait, arm after $lease_expires, takeover on $node_b, node back Ready)"
