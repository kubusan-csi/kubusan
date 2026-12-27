# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# shellcheck disable=SC2154  # NODES and TEST_IMAGE are provided by tests/run.sh
#
# KubuSanNodeMaintenance Rebalance live test (issue #629,
# docs/14-day2-operations.md "Rebalance" + "MVP boundary"): the
# cluster-side relocation initiator.  The reconciler
# (internal/manager/cluster/nodemaintenance_controller.go) never
# writes ThinPoolLv.spec.activeOnNode (rejected variant D1(b)) and
# never fabricates attach entries; it initiates the drain handshake
# through the node-side election's own input - the ORDER of
# Volume.spec.attachToNodes, the claim queue whose first interested
# node claims activation.  Every assertion below reads the CR status
# and events, the Volume's queue order, the pool's activation, and
# the readers' I/O (the handoff must be as gentle as the one
# rwx-handoff.sh proves for the election-driven case):
#
#   Case 1 (Blocked + armed): an RWX block volume with readers on
#     three nodes, staged source-first so the source owns activation.
#     A Rebalance away from that in-use source parks phase Blocked
#     (condition Blocked=True reason VolumesInUse, blocker report
#     naming the Volume with reason Attached, Warning event
#     MaintenanceBlockedVolumesInUse) AND simultaneously arms the
#     claim queue: the Volume's spec.attachToNodes becomes
#     [target source other] (Normal event
#     MaintenanceRelocationInitiated).  The reorder is inert while
#     the attached owner keeps the election's pin: activation,
#     attachments and every reader are untouched.
#
#   Case 2 (drain -> Done on the CHOSEN target): deleting the pod on
#     the source unstages it; the election that hands the claim on
#     reads the armed queue and claims the target, and the drain
#     handshake (docs/2 "Activation handoff") moves activation from
#     the source to the target while the two remaining readers keep
#     reading error-free (bounded pause, never EIO).  The CR
#     converges: phase Done, Complete=True, Blocked=False reason
#     Relocating, target state Done activeOnNode=<target>, pool
#     status.activeOnNode=<target>, events MaintenanceResumed,
#     MaintenancePoolRelocated, MaintenanceComplete.
#
# Needs >= 3 nodes and >= 3 distinct ones for source, witness and
# target (one reader each).  Sequential pod creation pins the attach
# order (and thus the initial owner) deterministically.  Every wait
# is bounded.

ksan-supported-modes Thin
ksan-requires-nodes 3

node_a="${NODES[0]}" # first attacher: activation owner, rebalance SOURCE
node_b="${NODES[1]}" # remote NBD consumer: handoff witness, never the target
node_c="${NODES[2]}" # chosen rebalance TARGET (also a consumer)
run_id="$( date +%s )"
cr="rbal-${run_id}"
pv=''

fail() {
    echo "FAIL: $*" >&2
    exit 1
}

cleanup() {
    kubectl delete --namespace kubusan-system kmaint "$cr" \
        --ignore-not-found --wait=false > /dev/null 2>&1 || true
    kubectl delete pod test-pod-a test-pod-b test-pod-c \
        --ignore-not-found --wait=false > /dev/null 2>&1 || true
    kubectl delete pvc test-pvc --ignore-not-found --wait=false > /dev/null 2>&1 || true
}
trap cleanup EXIT

assert_eq() { # <what> <expected> <actual>
    [[ "$2" == "$3" ]] || fail "$1: expected \"$2\", got \"$3\""
}

# Usage: kmaint_get <cr> <jsonpath>
kmaint_get() {
    kubectl get --namespace kubusan-system kmaint "$1" \
        -o "jsonpath=$2" --request-timeout=20s
}

kmaint_phase() { kmaint_get "$1" '{.status.phase}'; }

# Usage: kmaint_cond_field <cr> <condition-type> <field>
kmaint_cond_field() {
    kmaint_get "$1" "{.status.conditions[?(@.type==\"$2\")].$3}"
}

# Usage: kmaint_target_field <cr> <field>   (the test's own pool)
kmaint_target_field() {
    kmaint_get "$1" "{.status.targets[?(@.pool==\"$pv\")].$2}"
}

# Usage: wait_kmaint_phase <cr> <phase> <timeout_s>
wait_kmaint_phase() {
    ksan-poll 2 "$3" "[[ \"\$( kmaint_get \"$1\" '{.status.phase}' 2> /dev/null )\" == \"$2\" ]]" ||
        fail "kmaint $1 did not reach phase $2 within $3 s (phase now: $( kmaint_phase "$1" 2> /dev/null || echo unreadable))"
}

# Usage: kmaint_event <cr> <reason>
# One "<name> <type>" line when the event exists, empty otherwise.  The
# CR name carries this run's epoch, so an old run's identically-named
# events can never match.
kmaint_event() {
    kubectl get events --namespace kubusan-system --request-timeout=20s \
        --field-selector "involvedObject.kind=KubuSanNodeMaintenance,involvedObject.name=$1,reason=$2" \
        --no-headers -o custom-columns=NAME:.metadata.name,TYPE:.type 2> /dev/null | head -n 1
}

# Usage: wait_kmaint_event <cr> <reason> <type> <timeout_s>
wait_kmaint_event() {
    local line
    ksan-poll 2 "$4" "kmaint_event \"$1\" \"$2\"" ||
        fail "kmaint $1 did not record event $2 within $4 s"
    line="$( kmaint_event "$1" "$2" )"
    [[ "$line" == *" $3" ]] ||
        fail "event $2 on kmaint $1 has type ${line##* }, expected $3"
}

# Usage: volume_field <jsonpath>   (the test's own Volume CR)
volume_field() {
    kubectl get --namespace kubusan-system "volumes.kubusan.io" "$pv" \
        -o "jsonpath=$1" --request-timeout=20s
}

# The raw claim-queue order (space-separated, exactly as stored).
attach_queue() { volume_field '{.spec.attachToNodes}'; }

pool_active_on() {
    kubectl get --namespace kubusan-system thinpoollv "$pv" \
        -o jsonpath='{.status.activeOnNode}' --request-timeout=20s 2> /dev/null
}

# A reader pod: reads the whole (block) volume in a loop forever,
# prints one "iteration done" line per completed read and exits 1 on
# the first read error (the rwx-handoff.sh EIO witness, on $TEST_IMAGE
# bash like the node-maintenance writer pod - no test-image feature
# gate needed).
create_reader_pod() { # <name> <node>
    kubectl create -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: $1
spec:
  nodeName: $2
  restartPolicy: Never
  containers:
    - name: reader
      image: $TEST_IMAGE
      command:
        - bash
        - -c
        - |
          while true; do
              dd if=/var/pvc of=/dev/null bs=1M count=64 2> /dev/null || exit 1
              echo "iteration done"
              sleep 1
          done
      volumeDevices:
        - name: pvc
          devicePath: /var/pvc
  volumes:
    - name: pvc
      persistentVolumeClaim:
        claimName: test-pvc
EOF
}

# Usage: assert_reader_progressing <pod> <window_s>
# A failed reader exits 1 (phase would be Terminated/Failed); a
# permanently suspended dm stack keeps the pod Running while dd hangs
# in D state, so the per-iteration heartbeat is the real witness
# (issue #60 live failure).
assert_reader_progressing() {
    local progress
    ksan-pod-is-running "$1" || fail "reader $1 is not Running"
    progress=$(kubectl logs --since="$2s" "$1" 2> /dev/null | grep -c '^iteration done' || true)
    [[ "$progress" -ge 3 ]] ||
        fail "reader $1 made no progress in the last $2 s ($progress iterations)"
}

# ACTUAL TEST

ksan-stage 'Provisioning an RWX block volume...'
ksan-create-rwx-volume test-pvc 64Mi
pv="$( kubectl get pvc test-pvc -o jsonpath='{.spec.volumeName}' --request-timeout=20s )"
[[ -n "$pv" ]] || fail 'PVC test-pvc did not bind to a PV'

ksan-stage 'Attaching readers source-first (staging order pins the initial owner)...'
# Sequential creation: node A stages first and therefore holds the
# activation head of the claim queue; B and C become NBD clients.
create_reader_pod test-pod-a "$node_a"
ksan-wait-for-pod-to-start-running 120 test-pod-a
create_reader_pod test-pod-b "$node_b"
ksan-wait-for-pod-to-start-running 120 test-pod-b
create_reader_pod test-pod-c "$node_c"
ksan-wait-for-pod-to-start-running 120 test-pod-c

ksan-stage 'Steady state: activation on the source, all three readers reading...'
ksan-poll 2 150 "[[ \"\$( pool_active_on 2> /dev/null )\" == \"$node_a\" ]]" ||
    fail "thin pool $pv never activated on the first-attaching node $node_a (found: $( pool_active_on 2> /dev/null || echo unreadable))"
ksan-poll 2 60 "[ \"\$( attach_queue 2> /dev/null | awk '{print \$1}' )\" == \"$node_a\" ]" ||
    fail "claim queue does not start with the source: [$( attach_queue 2> /dev/null )]"
sleep 10
for p in test-pod-a test-pod-b test-pod-c; do
    assert_reader_progressing "$p" 15
done

ksan-stage 'Case 1: Rebalance away from the in-use source blocks...'
kubectl create -f - <<EOF
apiVersion: kubusan.io/v1alpha1
kind: KubuSanNodeMaintenance
metadata:
  name: $cr
  namespace: kubusan-system
spec:
  nodeName: $node_a
  action: Rebalance
  targetNode: $node_c
  evictionPolicy: Refuse
  pools:
    - $pv
EOF

wait_kmaint_phase "$cr" Blocked 120
assert_eq 'Blocked condition status' True "$( kmaint_cond_field "$cr" Blocked status )"
assert_eq 'Blocked condition reason' VolumesInUse "$( kmaint_cond_field "$cr" Blocked reason )"
assert_eq 'Validated condition' True "$( kmaint_cond_field "$cr" Validated status )"
[[ " $( kubectl get --namespace kubusan-system kmaint "$cr" -o jsonpath='{.status.blockers[*].name}' --request-timeout=20s ) " == *" $pv "* ]] ||
    fail "blocker report does not name volume $pv"
wait_kmaint_event "$cr" MaintenanceBlockedVolumesInUse Warning 60

ksan-stage 'Case 1: the initiator arms the claim queue for the target (inertly while the owner is pinned)...'
wait_kmaint_event "$cr" MaintenanceRelocationInitiated Normal 60
ksan-poll 2 60 "[ \"\$( attach_queue 2> /dev/null | awk '{print \$1}' )\" == \"$node_c\" ]" ||
    fail "the claim queue was not armed for $node_c: [$( attach_queue 2> /dev/null )]"
# The entry SET is untouched (reorder only, issue #629): all three
# consumers are still in the queue, and the activation, the source's
# attachment and every reader are undisturbed.
queue="$( attach_queue )"
for n in "$node_a" "$node_b" "$node_c"; do
    [[ " $queue " == *" $n "* ]] ||
        fail "arming must not drop queue entries: [$queue] misses $n"
done
assert_eq 'queue length' 3 "$( attach_queue | wc -w )"
assert_eq 'activation still on the pinned owner' "$node_a" "$( pool_active_on )"
[[ "$( volume_field '{.spec.attachToNodes}' )" == *"$node_a"* ]] ||
    fail "the source's own attach entry was removed during Blocked (only CSI staging may remove entries)"
for p in test-pod-a test-pod-b test-pod-c; do
    assert_reader_progressing "$p" 15
done

ksan-stage 'Case 2: deleting the pod on the source drains it; the election reads the armed queue...'
kubectl delete pod test-pod-a --grace-period=5 --timeout=90s

ksan-stage 'Case 2: the remaining readers survive the handoff error-free (docs/2 drain handshake)...'
sleep 60
for p in test-pod-b test-pod-c; do
    assert_reader_progressing "$p" 45
done

ksan-stage 'Case 2: the CR converges to Done with activation on the CHOSEN target...'
wait_kmaint_phase "$cr" Done 300
assert_eq 'Complete condition' True "$( kmaint_cond_field "$cr" Complete status )"
assert_eq 'Blocked condition after resume' False "$( kmaint_cond_field "$cr" Blocked status )"
assert_eq 'Blocked condition reason after resume' Relocating "$( kmaint_cond_field "$cr" Blocked reason )"
assert_eq 'target state on Done' Done "$( kmaint_target_field "$cr" state )"
assert_eq 'target activeOnNode' "$node_c" "$( kmaint_target_field "$cr" activeOnNode )"
# THE acceptance line (issue #629): pool activation landed on the
# explicitly chosen target, initiated from the cluster side.
assert_eq 'pool activeOnNode' "$node_c" "$( pool_active_on )"
wait_kmaint_event "$cr" MaintenanceResumed Normal 60
wait_kmaint_event "$cr" MaintenancePoolRelocated Normal 60
wait_kmaint_event "$cr" MaintenanceComplete Normal 60

ksan-stage 'Cleanup and leak checks...'
kubectl delete --namespace kubusan-system kmaint "$cr" --timeout=60s
for p in test-pod-b test-pod-c; do
    kubectl delete pod "$p" --grace-period=5 --timeout=90s
done
ksan-delete-volume test-pvc

ksan-poll 2 120 "[[ -z \"\$( kubectl get --namespace kubusan-system \"volume/$pv\" \"thinpoollv/$pv\" --ignore-not-found 2> /dev/null )\" ]]" ||
    fail "the CRs of volume $pv did not finalize after the PVC deletion"
# Checked read (issue #565 discipline): a failing kubectl must retry,
# never read as "no leftovers".
ksan-poll 2 60 "out=\$( kubectl get --namespace kubusan-system kmaints --no-headers -o custom-columns=NAME:.metadata.name --request-timeout=20s ); [[ \"\$out\" != *rbal-* ]]" ||
    fail 'test maintenance CRs survived the cleanup (or the API stayed unreadable)'

trap - EXIT
ksan-stage 'Rebalance (cluster-side relocation initiator) live test passed.'
