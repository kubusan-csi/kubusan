# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# shellcheck disable=SC2154  # NODES and TEST_IMAGE are provided by tests/run.sh
#
# KubuSanNodeMaintenance (kmaint) MVP live test (issue #483,
# docs/14-day2-operations.md "MVP boundary").  The reconciler
# (internal/manager/cluster/nodemaintenance_controller.go) is a pure
# observer that gates and sequences existing mechanisms and never
# touches storage itself - so every assertion below reads its status
# (phase, conditions, blockers, targets), the events it records, and
# the untouched-ness of the volume it must not disturb:
#
#   Case 1 (Blocked, abort): Evacuate with evictionPolicy Refuse while
#     a pod keeps a thin RWO volume in use on node A parks the CR in
#     phase Blocked with condition Blocked=True reason VolumesInUse, a
#     blocker report naming the Volume CR (reason Attached, node set
#     containing A) and the Warning event MaintenanceBlockedVolumesInUse
#     (blockForBlockers + maintenanceBlockEventReason).  Deleting the CR
#     mid-flight is abort, not destruction (docs/14 "Abort", no
#     finalizer): the writer pod keeps running error-free on the same
#     PV and the pool stays active on node A.
#
#   Case 2 (resume -> Done): with the blocker report in place, deleting
#     the consuming pod detaches the volume; the CR resumes (Normal
#     event MaintenanceResumed, Blocked=False reason Relocating) and
#     converges: the node-side election retires the claim of the now
#     ownerless pool (volume_node_controller clears spec.activeOnNode),
#     the pool controller deactivates it (status.activeOnNode ""),
#     observePool reports the target Done (Normal event
#     MaintenancePoolRelocated, activeOnNode "" = deactivated) and the
#     CR reaches terminal Done with Complete=True and the Normal event
#     MaintenanceComplete.  Rebalance is deliberately NOT exercised:
#     per docs/14 "MVP boundary" it parks Blocked with reason
#     RelocationHandoffUnavailable (no cluster-side relocation hook),
#     only Evacuate converges through the election.
#
#   Case 3 (validation): an Evacuate of a nonexistent node is the
#     terminal validation verdict: phase Failed, condition Failed=True
#     reason NodeNotFound, Warning event MaintenanceValidationFailed -
#     the Validated condition never turns True (validate()).
#
# Thin-only by nature: kmaint's targets are ThinPoolLvs; Linear volumes
# have no owner node to evacuate (validate answers PoolNotActiveOnNode,
# docs/14).  Needs >= 2 nodes; no test-image helpers (plain dd writer).
# Every wait is bounded (ksan-poll windows, --timeout / --request-timeout
# on kubectl).

ksan-supported-modes Thin
ksan-requires-nodes 2

node_a="${NODES[0]}"
run_id="$( date +%s )"
cr_blocked="mtest-blocked-${run_id}"
cr_resume="mtest-resume-${run_id}"
cr_ghost="mtest-ghost-${run_id}"
ghost_node="mtest-ghost-node-${run_id}"
pv=''

fail() {
    echo "FAIL: $*" >&2
    exit 1
}

# Best-effort teardown on failure: neither maintenance CRs nor storage
# of this test may survive (the suite leak check counts both).
cleanup() {
    kubectl delete --namespace kubusan-system kmaint \
        "$cr_blocked" "$cr_resume" "$cr_ghost" \
        --ignore-not-found --wait=false > /dev/null 2>&1 || true
    kubectl delete pod test-pod --ignore-not-found --wait=false > /dev/null 2>&1 || true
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

# Usage: kmaint_blocker_field <cr> <field>  (the test's own Volume)
kmaint_blocker_field() {
    kmaint_get "$1" "{.status.blockers[?(@.name==\"$pv\")].$2}"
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

# Usage: create_kmaint <name> <nodeName> [<pool> ...]
# Evacuate with the explicit Refuse stance (the CRD default, spelled
# out to pin the case); the pool list is optional.
create_kmaint() {
    local name=$1 node=$2 pool line
    shift 2
    local pools_yaml=''
    for pool in "$@"; do
        pools_yaml+="    - ${pool}"$'\n'
    done

    kubectl create -f - <<EOF
apiVersion: kubusan.io/v1alpha1
kind: KubuSanNodeMaintenance
metadata:
  name: $name
  namespace: kubusan-system
spec:
  nodeName: $node
  action: Evacuate
  evictionPolicy: Refuse
$( [[ -n "$pools_yaml" ]] && printf '  pools:\n%s' "$pools_yaml" )
EOF
}

# The last completed tick number reported by the writer pod.
writer_tick() {
    kubectl logs test-pod --tail=1 --request-timeout=20s 2> /dev/null |
        sed -n 's/^tick \([0-9][0-9]*\).*/\1/p'
}

# Usage: assert_volume_undisturbed <context>
# Everything a disturbing maintenance would move: the claim stays Bound
# to the same PV, the pod keeps running, the Volume CR keeps reporting
# its attachment and the pool its activation on node A, and the writer
# has seen no I/O error.
assert_volume_undisturbed() {
    local context=$1 logs

    [[ "$( kubectl get pvc test-pvc -o jsonpath='{.status.phase}' --request-timeout=20s )" == Bound ]] ||
        fail "$context: PVC test-pvc is no longer Bound"
    [[ "$( kubectl get pvc test-pvc -o jsonpath='{.spec.volumeName}' --request-timeout=20s )" == "$pv" ]] ||
        fail "$context: PVC test-pvc is no longer bound to PV $pv"
    ksan-pod-is-running test-pod ||
        fail "$context: the writer pod was touched (Refuse must not evict)"
    [[ "$( kubectl get --namespace kubusan-system "volumes.kubusan.io" "$pv" -o jsonpath='{.status.attachedToNodes}' --request-timeout=20s )" == *"$node_a"* ]] ||
        fail "$context: volume $pv no longer reports attachment on $node_a"
    [[ "$( kubectl get --namespace kubusan-system thinpoollv "$pv" -o jsonpath='{.status.activeOnNode}' --request-timeout=20s )" == "$node_a" ]] ||
        fail "$context: thin pool $pv no longer active on $node_a"
    logs="$( kubectl logs test-pod --tail=50 --request-timeout=20s )"
    [[ "$logs" != *WRITE-ERROR* ]] ||
        fail "$context: the writer pod saw I/O errors - the maintenance disturbed the live volume"
}

# ACTUAL TEST

ksan-stage 'Creating thin volume and pinning a writing pod to node "%s"...' "${node_a}"
ksan-create-rwo-volume test-pvc 64Mi
pv="$( kubectl get pvc test-pvc -o jsonpath='{.spec.volumeName}' --request-timeout=20s )"
[[ -n "$pv" ]] || fail 'PVC test-pvc did not bind to a PV'

# The pod writes 1 MiB of fresh randomness into the raw device every
# 3 s and logs one "tick <n>" line per success ("WRITE-ERROR" on
# failure) - the live consumer whose attachment makes the volume a
# blocker, and the witness that the maintenance never touches it.
kubectl create -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: test-pod
spec:
  nodeName: $node_a
  restartPolicy: Never
  containers:
    - name: container
      image: $TEST_IMAGE
      command:
        - bash
        - -c
        - |
          i=0
          while :; do
              i=\$((i+1))
              if dd if=/dev/urandom of=/var/pvc bs=1M count=1 conv=fsync 2> /dev/null; then
                  echo "tick \$i ok"
              else
                  echo "tick \$i WRITE-ERROR"
              fi
              sleep 3
          done
      volumeDevices:
        - name: pvc
          devicePath: /var/pvc
  volumes:
    - name: pvc
      persistentVolumeClaim:
        claimName: test-pvc
EOF

ksan-wait-for-pod-to-start-running 120 test-pod

ksan-stage 'Waiting for the volume attachment and pool activation on node "%s"...' "${node_a}"
ksan-poll 2 150 "[[ \"\$( kubectl get --namespace kubusan-system \"volumes.kubusan.io\" \"$pv\" -o jsonpath='{.status.attachedToNodes}' --request-timeout=20s 2> /dev/null )\" == *\"$node_a\"* ]]" ||
    fail "volume $pv never reported its attachment on node $node_a"
ksan-poll 2 150 "[[ \"\$( kubectl get --namespace kubusan-system thinpoollv \"$pv\" -o jsonpath='{.status.activeOnNode}' --request-timeout=20s 2> /dev/null )\" == \"$node_a\" ]]" ||
    fail "thin pool $pv never activated on node $node_a"

ksan-stage 'Case 1: Evacuate with Refuse while the volume is in use parks the CR in Blocked...'
create_kmaint "$cr_blocked" "$node_a" "$pv"

wait_kmaint_phase "$cr_blocked" Blocked 120
assert_eq 'Blocked condition status' True "$( kmaint_cond_field "$cr_blocked" Blocked status )"
assert_eq 'Blocked condition reason' VolumesInUse "$( kmaint_cond_field "$cr_blocked" Blocked reason )"
assert_eq 'Validated condition' True "$( kmaint_cond_field "$cr_blocked" Validated status )"
assert_eq 'target state while blocked' Pending "$( kmaint_target_field "$cr_blocked" state )"
[[ " $( kmaint_blocker_field "$cr_blocked" name ) " == *" $pv "* ]] ||
    fail "blocker report does not name volume $pv: [$( kmaint_get "$cr_blocked" '{.status.blockers[*].name}' )]"
assert_eq 'blocker reason' Attached "$( kmaint_blocker_field "$cr_blocked" reason )"
[[ " $( kmaint_blocker_field "$cr_blocked" 'nodes[*]' ) " == *" $node_a "* ]] ||
    fail "blocker report for $pv does not name node $node_a"
wait_kmaint_event "$cr_blocked" MaintenanceBlockedVolumesInUse Warning 60

ksan-stage 'Case 1: deleting the Blocked CR is an abort - the live volume stays untouched...'
kubectl delete --namespace kubusan-system kmaint "$cr_blocked" --timeout=60s
ksan-poll 2 60 "[[ -z \"\$( kubectl get --namespace kubusan-system kmaint \"$cr_blocked\" --ignore-not-found 2> /dev/null )\" ]]" ||
    fail "kmaint $cr_blocked survived deletion"
assert_volume_undisturbed 'after aborting the Blocked maintenance'
# Progress proof beyond the snapshot: the writer is not merely Running,
# its tick counter advances (a wedged device would stall it silently).
tick_before="$( writer_tick )"
ksan-poll 2 60 "[[ \$( writer_tick ) -gt ${tick_before} ]]" ||
    fail 'the writer pod stalled - the aborted maintenance disturbed volume I/O'

ksan-stage 'Case 2: clearing the blocker resumes the maintenance and converges to Done...'
create_kmaint "$cr_resume" "$node_a" "$pv"
wait_kmaint_phase "$cr_resume" Blocked 120
wait_kmaint_event "$cr_resume" MaintenanceBlockedVolumesInUse Warning 60
assert_volume_undisturbed 'while the second maintenance is Blocked'

ksan-stage 'Case 2: removing the blocker (deleting the consuming pod)...'
kubectl delete pod test-pod --timeout=60s

ksan-stage 'Case 2: waiting for detach, node-side election and the pool leaving the node...'
ksan-poll 2 300 "[[ -z \"\$( kubectl get --namespace kubusan-system \"volumes.kubusan.io\" \"$pv\" -o jsonpath='{.status.attachedToNodes}' --request-timeout=20s 2> /dev/null )\" ]]" ||
    fail "volume $pv still reports attachments after the pod deletion"

# Evacuate converges through the node-side election: the claim retires
# and the pool deactivates (observePool then sees activeOn != node).
# Blocked -> Relocating -> Done may collapse into one reconcile pass, so
# wait for the terminal phase, not for the intermediate one.
wait_kmaint_phase "$cr_resume" Done 300
assert_eq 'Complete condition' True "$( kmaint_cond_field "$cr_resume" Complete status )"
assert_eq 'Blocked condition after resume' False "$( kmaint_cond_field "$cr_resume" Blocked status )"
assert_eq 'Blocked condition reason after resume' Relocating "$( kmaint_cond_field "$cr_resume" Blocked reason )"
assert_eq 'target state on Done' Done "$( kmaint_target_field "$cr_resume" state )"
[[ "$( kmaint_target_field "$cr_resume" activeOnNode )" != "$node_a" ]] ||
    fail "target $pv still reports activation on the evacuated node $node_a"
[[ "$( kubectl get --namespace kubusan-system thinpoollv "$pv" -o jsonpath='{.status.activeOnNode}' --request-timeout=20s )" != "$node_a" ]] ||
    fail "thin pool $pv is still active on the evacuated node $node_a"
wait_kmaint_event "$cr_resume" MaintenanceResumed Normal 60
wait_kmaint_event "$cr_resume" MaintenancePoolRelocated Normal 60
wait_kmaint_event "$cr_resume" MaintenanceComplete Normal 60
kubectl delete --namespace kubusan-system kmaint "$cr_resume" --timeout=60s

ksan-stage 'Case 3: Evacuate of a nonexistent node fails validation (terminal Failed)...'
create_kmaint "$cr_ghost" "$ghost_node"
wait_kmaint_phase "$cr_ghost" Failed 60
assert_eq 'Failed condition status' True "$( kmaint_cond_field "$cr_ghost" Failed status )"
assert_eq 'Failed condition reason' NodeNotFound "$( kmaint_cond_field "$cr_ghost" Failed reason )"
[[ -z "$( kmaint_cond_field "$cr_ghost" Validated status )" ]] ||
    fail 'a failed validation must never set Validated=True'
wait_kmaint_event "$cr_ghost" MaintenanceValidationFailed Warning 60
kubectl delete --namespace kubusan-system kmaint "$cr_ghost" --timeout=60s

ksan-stage 'Cleanup and leak checks...'
ksan-delete-volume test-pvc

# The Volume and ThinPoolLv CRs finalize through the delete cascade
# after CSI DeleteVolume; the target-VG inventory must end as empty as
# it started (the suite's ksan_leaks additionally guards the run).
ksan-poll 2 120 "[[ -z \"\$( kubectl get --namespace kubusan-system \"volume/$pv\" \"thinpoollv/$pv\" --ignore-not-found 2> /dev/null )\" ]]" ||
    fail "the CRs of volume $pv did not finalize after the PVC deletion"
# Checked read (issue #565 discipline): a failing kubectl must retry,
# never read as "no leftovers".
ksan-poll 2 60 "out=\$( kubectl get --namespace kubusan-system kmaints --no-headers -o custom-columns=NAME:.metadata.name --request-timeout=20s ); [[ \"\$out\" != *mtest-* ]]" ||
    fail 'test maintenance CRs survived the cleanup (or the API stayed unreadable)'

trap - EXIT
ksan-stage 'Node maintenance MVP live test passed.'
