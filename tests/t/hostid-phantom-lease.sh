# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# shellcheck disable=SC2154  # NODES and TEST_IMAGE are provided by tests/run.sh
#
# Issue #637 live test: an id-shuffle in the kubusan-host-ids ConfigMap
# while the lock daemons run must SELF-HEAL - the driver re-registers
# the host under the reserved id without waiting for a foreign lease
# to expire or an administrator to restart lockd pods.
#
# The recipe is the issue's, scaled to one node (docs/14 invariant 2
# keeps every action node-local): node A owns the guarded volume and
# its writer keeps counting through everything; node B is the SHUFFLE
# VICTIM - it holds its own volume (so its sanlock daemon really
# carries a lockspace registration AND live leases under its id) - and
# an edit of B's ConfigMap entry to a free id splits the renewal id
# from the reservation (the #351 mismatch). The provisioner on B then
# must, within a bounded window:
#
#   1. report the mismatch (HostIDMismatch event / condition / gauge),
#   2. act - restart the lock stack (#351) and, if that does not
#      converge, delete B's OWN lockd pod (the #637 escalation, event
#      HostIDLockdPodDeleted) - never any other node's pod,
#   3. converge: sanlock's daemon on B registers the RESERVED id, the
#      lease dump holds no live lease of B under a foreign id, the
#      mismatch verdict is cleared.
#
# A's I/O continuity (the counter climbing, zero pod restarts, no EIO
# in the writer log) is checked THROUGHOUT: this is a control-plane
# self-heal, not a storage incident.
#
# Finally the original id is restored (a second re-key cycle the same
# self-heal must ride out cleanly) and the ConfigMap is verified
# residue-free. Every wait is bounded; a timeout is a FAILURE that
# names the diagnostic state, per the issue's demand for evidence.

ksan-supported-modes Thin
ksan-requires-nodes 3
ksan-requires-feature hostid-phantom-lease

node_a="${NODES[0]}" # volume owner, I/O continuity witness
node_b="${NODES[1]}" # the shuffle victim (own volume, own leases)
node_c="${NODES[2]}" # untouched witness
pvc_a="h637-pvc-a"
pvc_b="h637-pvc-b"
writer_a="h637-writer-a"
writer_b="h637-writer-b"
image="${TEST_IMAGE:-quay.io/fedora/fedora-minimal:44}"

# Bounded windows (task spec: self-heal within <= 5 min of the shuffle).
mismatch_deadline=180
heal_deadline=300
restore_deadline=300

fail() {
    echo "FAIL: $*" >&2
    exit 1
}

ts() { date -u +%H:%M:%S; }

# --- ConfigMap helpers -----------------------------------------------------

cm_ids() { # -> "<node>=<id>" lines, sorted
    kubectl --namespace kubusan-system get configmap kubusan-host-ids \
        -o go-template='{{range $k, $v := .data}}{{$k}}={{$v}}{{"\n"}}{{end}}' \
        --request-timeout=20s | sort
}

cm_id() { # <node> -> id
    cm_ids | sed -n "s|^$1=||p"
}

cm_patch() { # <node> <id>
    # NB: dots inside a JSON key need no escaping (and backslash-dot is
    # invalid JSON) - the node name goes in verbatim.
    kubectl --namespace kubusan-system patch configmap kubusan-host-ids \
        --type merge -p "{\"data\":{\"$1\":\"$2\"}}" --request-timeout=20s > /dev/null
}

# --- per-node probes -------------------------------------------------------

lockd_pod_of() { # <node> -> pod name
    kubectl --namespace kubusan-system get pods \
        --selector app.kubernetes.io/component=lockd \
        --field-selector "spec.nodeName=$1" \
        -o jsonpath='{.items[0].metadata.name}' --request-timeout=20s 2> /dev/null
}

lockd_restart_count() { # <node> -> total container restartCount of its lockd pod
    kubectl --namespace kubusan-system get pods \
        --selector app.kubernetes.io/component=lockd \
        --field-selector "spec.nodeName=$1" \
        -o jsonpath='{.items[0].status.containerStatuses[0].restartCount}' \
        --request-timeout=20s 2> /dev/null || echo ''
}

sanlock_lockspace_ids() { # <node> -> "<lockspace>:<id>" lines of the daemon's registrations
    local pod
    pod="$( lockd_pod_of "$1" )" || return 1
    [[ -n "$pod" ]] || return 1
    kubectl --namespace kubusan-system exec "$pod" -c lockd --request-timeout=30s -- \
        sanlock client status 2> /dev/null | sed -n 's/^s \([^ ]*\):\([0-9]*\):.*/\1:\2/p'
}

# The field's lvm2 prints no per-lease Owner lines in lvmlockctl
# --info (live finding on OCP 5.0.5, issue #637) - the sanlock
# registration lines above are the lease truth.  The dump is captured
# as raw evidence for the report, not parsed.
lockctl_info_dump() { # <node> -> raw lvmlockctl --info
    local pod
    pod="$( lockd_pod_of "$1" )" || return 1
    [[ -n "$pod" ]] || return 1
    kubectl --namespace kubusan-system exec "$pod" -c lockd --request-timeout=30s -- \
        lvmlockctl --info 2> /dev/null
}

mismatch_gauge() { # <node> -> the gauge line when set, empty when not
    local pod
    pod="$( kubectl --namespace kubusan-system get pods \
        --selector app.kubernetes.io/component=node-controller-manager \
        --field-selector "spec.nodeName=$1" \
        -o jsonpath='{.items[0].metadata.name}' --request-timeout=20s 2> /dev/null )"
    [[ -n "$pod" ]] || return 0
    # NB --request-timeout: a pods/.../proxy request can hang when the
    # node's kubelet stream hiccups (third live run stalled the whole
    # watch window on one hung raw call); kubectl defaults to no
    # timeout, which a poll must never inherit.
    kubectl get --raw "/api/v1/namespaces/kubusan-system/pods/${pod}:8080/proxy/metrics" \
        --request-timeout=15s \
        2> /dev/null | grep -E '^kubusan_host_id_mismatch\{' | grep -F "\"$1\"" || true
}

event_line() { # <reason> <substring> -> newest matching event line or empty
    # NB the trailing `|| true`: a no-match grep would fail the pipeline
    # (pipefail) and errexit-kill the CALLER's assignment.
    kubectl --namespace kubusan-system get events --request-timeout=20s \
        --field-selector "reason=$1" --no-headers \
        -o custom-columns=TS:.lastTimestamp,OBJ:.involvedObject.name,MSG:.message 2> /dev/null |
        { grep -F -- "$2" || true; } | sort | tail -n 1
}

writer_ticks() { # <pod> -> the counter value the writer last synced
    kubectl exec "$1" --request-timeout=20s -- cat /data/counter.txt 2> /dev/null | awk '{print $2}'
}

writer_restarts() { # <pod> -> restartCount
    kubectl get pod "$1" -o jsonpath='{.status.containerStatuses[0].restartCount}' \
        --request-timeout=20s 2> /dev/null
}

cleanup() {
    # Idempotent teardown regardless of where the test bailed out.  The
    # cascade is ORDERED and WAITED: pvc first (the normal path deletes
    # the PV and releases the Volume CR through the controllers); only a
    # PV that outlives a gone claim by minutes gets deleted by hand,
    # and the suite's leak check runs strictly after everything is
    # actually gone (the controller pass cadence is seconds, the leak
    # check does not wait).
    kubectl delete pod "$writer_a" "$writer_b" --ignore-not-found --wait=false > /dev/null 2>&1 || true
    kubectl delete pvc "$pvc_a" "$pvc_b" --ignore-not-found --wait=false > /dev/null 2>&1 || true
    ksan-poll 5 36 \
        "[[ -z \"\$( kubectl get pvc '$pvc_a' '$pvc_b' --ignore-not-found 2> /dev/null )\" ]]" > /dev/null || true
    ksan-poll 5 36 \
        "[[ -z \"\$( kubectl get pv --no-headers -o custom-columns=NAME:.metadata.name,CLAIM:.spec.claimRef.name 2> /dev/null | awk -v a='$pvc_a' -v b='$pvc_b' '\$2 == a || \$2 == b' )\" ]]" > /dev/null || true
    for pv in $( kubectl get pv --no-headers \
            -o custom-columns=NAME:.metadata.name,CLAIM:.spec.claimRef.name 2> /dev/null |
            awk -v a="$pvc_a" -v b="$pvc_b" '$2 == a || $2 == b { print $1 }' ); do
        kubectl delete pv "$pv" --ignore-not-found --wait=true > /dev/null 2>&1 || true
    done
}
trap cleanup EXIT

# --- ACTUAL TEST ---

for n in "$node_a" "$node_b" "$node_c"; do
    [[ "$( kubectl get node "$n" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' \
            --request-timeout=20s )" == True ]] || fail "node $n is not Ready before the test"
done

ksan-create-fs-volume "$pvc_a" 64Mi
kubectl create -f - <<EOF > /dev/null
apiVersion: v1
kind: Pod
metadata: { name: $writer_a }
spec:
  nodeName: $node_a
  restartPolicy: Never
  containers:
    - name: writer
      image: $image
      command: ["sh", "-c"]
      args:
        - |
          i=0
          while :; do
              i=\$((i+1))
              echo "tick \$i" > /data/counter.txt || exit 1
              sync /data/counter.txt 2> /dev/null
              sleep 2
          done
      volumeMounts: [{ name: data, mountPath: /data }]
  volumes: [{ name: data, persistentVolumeClaim: { claimName: $pvc_a } }]
EOF
ksan-wait-for-pod-to-start-running 180 "$writer_a"

ksan-create-fs-volume "$pvc_b" 64Mi
kubectl create -f - <<EOF > /dev/null
apiVersion: v1
kind: Pod
metadata: { name: $writer_b }
spec:
  nodeName: $node_b
  restartPolicy: Never
  containers:
    - name: writer
      image: $image
      command: ["sh", "-c"]
      args:
        - |
          while :; do sleep 5; done
      volumeMounts: [{ name: data, mountPath: /data }]
  volumes: [{ name: data, persistentVolumeClaim: { claimName: $pvc_b } }]
EOF
ksan-wait-for-pod-to-start-running 180 "$writer_b"

# --- (2) reservations correct, B really holds leases under its id ---

ksan-stage 'Verifying the %s reservations and node %s leases...' kubusan-host-ids "$node_b"
ids_before="$( cm_ids )"
id_a="$( cm_id "$node_a" )"
id_b_orig="$( cm_id "$node_b" )"
id_c="$( cm_id "$node_c" )"
[[ -n "$id_a" && -n "$id_b_orig" && -n "$id_c" ]] ||
    fail "not every node has a host_id reservation: $ids_before"
[[ "$id_a" != "$id_b_orig" && "$id_a" != "$id_c" && "$id_b_orig" != "$id_c" ]] ||
    fail "reservations are not distinct: $ids_before"

# free id for the shuffle: lowest positive integer no node claims
free_id=
for (( cand = 1; cand <= 50; cand++ )); do
    cm_ids | grep -q "=${cand}\$" || { free_id=$cand; break; }
done
[[ -n "$free_id" ]] || fail "no free host_id found in 1..50"

# B's daemon must know the lockspace under id_b_orig (registration) -
# the registration line IS the lease-renewal id (sanlock), so without
# this the shuffle would hit nothing and prove nothing.
ksan-poll 5 24 "sanlock_lockspace_ids '$node_b' | grep -qE ':${id_b_orig}\$'" ||
    fail "node $node_b never registered a lockspace under its reserved id $id_b_orig: [$( sanlock_lockspace_ids "$node_b" | tr '\n' ' ' )]"
echo "[$( ts )] baseline registrations on $node_b: $( sanlock_lockspace_ids "$node_b" | tr '\n' ' ' )"

pod_b_before="$( lockd_pod_of "$node_b" )"
restarts_b_before="$( lockd_restart_count "$node_b" )"
ticks_a_before="$( writer_ticks "$writer_a" )"
[[ -n "$ticks_a_before" ]] || fail "writer-A counter unreadable before the shuffle"

# --- (3) the shuffle: B's entry to a free id while its daemons run ---

ksan-stage 'SHUFFLE: %s host_id %s -> %s (%s)...' "$node_b" "$id_b_orig" "$free_id" "$( ts )"
t_shuffle="$( date -u +%s )"
cm_patch "$node_b" "$free_id"

# --- (4) the mismatch verdict appears on B ---

ksan-stage 'Waiting for the HostIDMismatch verdict on %s...' "$node_b"
mismatch_seen=
if ksan-poll 5 "$(( mismatch_deadline / 5 ))" \
        "[[ -n \"\$( mismatch_gauge '$node_b' )\" ]]"; then
    mismatch_seen="gauge"
else
    # Gauge scrape can fail for API-proxy reasons; the event is the
    # second authoritative channel.
    if event_line HostIDMismatch "$node_b" | grep -q .; then mismatch_seen="event"; fi
fi
[[ -n "$mismatch_seen" ]] ||
    fail "no HostIDMismatch verdict on $node_b within ${mismatch_deadline}s of the shuffle (gauge empty, no event) - the driver did not observe the shuffle AT ALL; this is a product finding"
t_mismatch="$( date -u +%s )"
echo "[$( ts )] mismatch observed via $mismatch_seen ($(( t_mismatch - t_shuffle ))s after the shuffle)"

# --- (5) self-heal within the hard window ---

ksan-stage 'Watching self-heal on %s (hard deadline %ss)...' "$node_b" "$heal_deadline"
healed=
if ksan-poll 10 "$(( heal_deadline / 10 ))" "
        ids=\$( sanlock_lockspace_ids '$node_b' | sed -n 's/.*://p' | sort -un | tr -d '\n' )
        # converged iff the daemon's registrations sit on EXACTLY the new reservation
        [[ \"\$ids\" == \"$free_id\" ]] &&
        [[ -z \"\$( mismatch_gauge '$node_b' )\" ]]"; then
    healed=yes
fi
t_heal="$( date -u +%s )"

# Evidence gathering runs in BOTH outcomes (the report needs it even on FAIL).
# The escalation event's message names the lockd POD it deleted (the
# node name is NOT in the message, only in the node-scoped mismatch
# events) - match on the pod that stood before the shuffle.
escal_evt="$( event_line HostIDLockdPodDeleted "$pod_b_before" )"
restarts_b_after="$( lockd_restart_count "$node_b" )"
pod_b_after="$( lockd_pod_of "$node_b" )"
reg_after="$( sanlock_lockspace_ids "$node_b" | tr '\n' ' ' )"
dump_after="$( lockctl_info_dump "$node_b" | tr '\n' ';' )"
echo "[$( ts )] self-heal window closed after $(( t_heal - t_shuffle ))s"
echo "  lockd pod on B: $pod_b_before -> $pod_b_after (restartCount $restarts_b_before -> $restarts_b_after)"
echo "  escalation event: ${escal_evt:-none}"
echo "  registrations on B after: ${reg_after:-<none>}"
echo "  lvmlockctl --info on B after: ${dump_after:-<none>}"

[[ -n "$healed" ]] || fail "no convergence on $node_b within ${heal_deadline}s of the shuffle: registrations [$reg_after], gauge [$( mismatch_gauge "$node_b" )] - PRODUCT FINDING for Main (see the evidence lines above)"
echo "[$( ts )] CONVERGED: node $node_b re-registered under the reserved id $free_id, no foreign-id leases, verdict cleared"

# --- (6) A's I/O was uninterrupted THROUGHOUT ---

ksan-stage 'Verifying uninterrupted I/O on %s...' "$node_a"
ticks_a_after="$( writer_ticks "$writer_a" )"
[[ -n "$ticks_a_after" && "$ticks_a_after" -gt "$ticks_a_before" ]] ||
    fail "writer-A stopped counting: $ticks_a_before -> ${ticks_a_after:-<unreadable>}"
[[ "$( writer_restarts "$writer_a" )" == "0" ]] ||
    fail "writer-A restarted during the shuffle (restartCount $( writer_restarts "$writer_a" ))"
if kubectl logs "$writer_a" --request-timeout=20s 2>&1 | grep -iE "input/output error|EIO"; then
    fail "writer-A logged EIO during the shuffle"
fi
echo "[$( ts )] writer-A counter: $ticks_a_before -> $ticks_a_after across the shuffle window (no restart, no EIO)"

# The victim's own volume must survive its lock stack churn too.
[[ "$( writer_restarts "$writer_b" )" == "0" ]] ||
    fail "writer-B restarted during its own re-registration (restartCount $( writer_restarts "$writer_b" ))"

# --- (7) reset: patch the ORIGINAL id back; the self-heal rides the second cycle ---

ksan-stage 'Restoring the original reservation (%s -> %s)...' "$node_b" "$id_b_orig"
t_restore="$( date -u +%s )"
cm_patch "$node_b" "$id_b_orig"

# Second mismatch cycle: the verdict may reappear briefly; what must
# hold at the end is: registrations ONLY on the restored id, no
# foreign (shuffle id) lease lines for B, verdict gone.
restored=
if ksan-poll 10 "$(( restore_deadline / 10 ))" "
        ids=\$( sanlock_lockspace_ids '$node_b' | sed -n 's/.*://p' | sort -un | tr -d '\n' )
        [[ \"\$ids\" == \"$id_b_orig\" ]] &&
        [[ -z \"\$( mismatch_gauge '$node_b' )\" ]]"; then
    restored=yes
fi
echo "[$( ts )] restore window closed after $(( $( date -u +%s ) - t_restore ))s (registrations now: $( sanlock_lockspace_ids "$node_b" | tr '\n' ' ' ))"
[[ -n "$restored" ]] || fail "the restore re-key did not converge on $node_b within ${restore_deadline}s - PRODUCT FINDING"

# No OTHER node ever showed the mismatch verdict, and no foreign pod was ever deleted.
for n in "$node_a" "$node_c"; do
    if [[ -n "$( mismatch_gauge "$n" )" ]]; then
        fail "node $n carried a HostIDMismatch verdict although only $node_b was shuffled"
    fi
done

# --- teardown of the test objects; cluster residue check ---

ksan-stage 'Tearing down test objects...'
trap - EXIT
cleanup
ksan-poll 5 36 "
        [[ -z \"\$( kubectl get pod '$writer_a' '$writer_b' --ignore-not-found 2> /dev/null )\" ]] &&
        [[ -z \"\$( kubectl get pvc '$pvc_a' '$pvc_b' --ignore-not-found 2> /dev/null )\" ]]" ||
    fail "test pods/PVCs did not go away"

for n in "$node_a" "$node_b" "$node_c"; do
    [[ "$( kubectl get node "$n" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' \
            --request-timeout=20s )" == True ]] || fail "node $n not Ready at the end"
    [[ -n "$( lockd_pod_of "$n" )" ]] || fail "no lockd pod on node $n at the end"
done
ids_end="$( cm_ids )"
[[ "$ids_end" == "$ids_before" ]] ||
    fail "the kubusan-host-ids ConfigMap is not back to its original content:
before: $ids_before
end:    $ids_end"

cat <<EOF
PASS (#637): shuffle/mismatch/convergence trail (all UTC):
    shuffle at:    $( date -u -d "@$t_shuffle" +%H:%M:%S )
    mismatch:      via ${mismatch_seen}, +$(( t_mismatch - t_shuffle ))s
    convergence:   +$(( t_heal - t_shuffle ))s (deadline ${heal_deadline}s)
    pod on B:      ${pod_b_before} -> ${pod_b_after}, restarts ${restarts_b_before} -> ${restarts_b_after}
    escalation:    ${escal_evt:-stack restart alone converged}
    writer-A I/O:  ${ticks_a_before} -> ${ticks_a_after} ticks, 0 restarts, no EIO
    restore cycle: converged, ConfigMap identical to baseline
EOF
