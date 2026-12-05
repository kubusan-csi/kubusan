# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# shellcheck disable=SC2154  # K (kubeconfig path) is set by the sourcing runner before the first call
#
# crash.sh — shared hard-crash machinery for the T3 external runners
# (tests/power-fail-external.sh, tests/takeover-external.sh): the
# privileged sysrq crash pod, the bootID/NotReady reboot proofs and the
# small workload helpers those runners had duplicated verbatim.
#
# Sourcing contract: the caller sets K to a kubeconfig path (both runners
# hard-require KUBECONFIG for their own CLI); namespaces and PVC names stay
# with the callers. Only definitions run at source time — nothing here
# touches a cluster on its own.
#
# Why this lives in tests/t/lib/ next to the suite libraries instead of
# tests/lib/: everything in tests/lib/ is sourced unconditionally into
# run.sh's environment and follows the ksan-/__ksan- naming convention for
# exactly that reason. The crash machinery uses short private names (k,
# log, make_pvc — the latter would collide with tests/t/two-sc.sh's own
# helper in that environment), so a non-auto-sourced location keeps this
# deduplication a pure move without renames.
#
# Divergence notes (the two originals differed; which variant won):
#   * node_of: the takeover variant won (${2:-default} fallback; the
#     power-fail runner always passed the namespace explicitly, so its
#     calls are unaffected).
#   * node_bootid, wait_pvc_bound: identical behavior; the k()-based
#     takeover form won (the power-fail form spelled out
#     `kubectl --kubeconfig "$K"`, which is exactly k()).
#   * wait_node_ready: the takeover variant won — it also counts an
#     Unknown Ready condition as reboot evidence, which is what a dead
#     kubelet actually reports; the power-fail variant only accepted
#     False and could wait past a node that had already crashed.
#   * wait_crash_evidence existed only in the takeover runner; included
#     for both (the power-fail scenarios keep using the stronger
#     wait_node_ready, whose proof subsumes it).
#   * make_pvc: the power-fail variant won (superset: optional access
#     mode; the takeover calls keep the ReadWriteOnce default).
#   * start_writer, checksum_of/counter_via_reader stay per-runner:
#     power-fail drives a bare pod while takeover drives a Deployment
#     (automatic rescheduling is part of its scenario), and their
#     counter readers deliberately use different mount paths.

k() { kubectl --kubeconfig "$K" "$@"; }

log() { echo "[$(date +%H:%M:%S)] $*" >&2; }

CRASH_IMAGE="${CRASH_IMAGE:-quay.io/fedora/fedora-minimal:44}"
OLD_BOOTID=""

node_of() { # <kind/name> <ns>
    k get "$1" -n "${2:-default}" -o jsonpath='{.spec.nodeName}' 2>/dev/null
}

node_bootid() { k get node "$1" -o jsonpath='{.status.nodeInfo.bootID}' 2>/dev/null; }

ensure_priv_scc() {
    k create serviceaccount pfe-crash --dry-run=client -o yaml | k apply -f - >/dev/null 2>&1 || true
    k adm policy add-scc-to-user privileged -z pfe-crash >/dev/null 2>&1 || true
}

crash_node() { # <node> — hard reboot via sysrq, executor pod dies with the node
    OLD_BOOTID=$(node_bootid "$1")
    log "crashing node $1 (sysrq-b, bootID $OLD_BOOTID)"
    ensure_priv_scc
    # A plain privileged pod (oc debug / kubectl debug do not differ here:
    # kubectl lacks the privileged + /host plumbing oc's plugin injects).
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
    # The pod object survives the node death (orphaned on the gone node);
    # clean_crash() removes leftovers once the node is back.
}

clean_crash() {
    k delete pod -l app=pfe-crash --ignore-not-found --wait=false >/dev/null 2>&1 || true
}

wait_crash_evidence() { # <node> [timeout] — the crash counts as proven by a
    # bootID change OR an observed NotReady/Unknown; fast bare-metal reboots
    # may never show NotReady.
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

wait_node_ready() { # <node> [timeout] — requires OBSERVED reboot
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

wait_pvc_bound() { # <pvc> [ns]
    local deadline=$(( SECONDS + ${PVC_WAIT:-180} ))
    until k get pvc "$1" -n "${2:-default}" -o jsonpath='{.status.phase}' 2>/dev/null | grep -q Bound; do
        (( SECONDS < deadline )) || { echo "pvc $1 never bound" >&2; return 1; }
        sleep 2
    done
}

make_pvc() { # <name> [size] [accessmode]
    k apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: { name: $1 }
spec:
  accessModes: ["${3:-ReadWriteOnce}"]
  storageClassName: kubusan-thin
  resources: { requests: { storage: "${2:-2Gi}" } }
EOF
}
