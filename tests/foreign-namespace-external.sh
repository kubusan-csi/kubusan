#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Foreign-install-namespace degradation scenario (issue #497) against an
# EXTERNAL OpenShift cluster reached via kubectl — the live acceptance
# of the fix ("install via OLM into a fresh third namespace -> operand
# converges with the event", internal/operator/operands/reconciler.go
# ensureNamespace/Reconcile's degrade branch).
#
# Scenario: install the operator through OLM into a namespace that is
# neither of the two RBAC-pinned names (kubusan-system/kubusan-storage).
# The operand's namespace PSA-label step gets a permanent Forbidden
# there — BEFORE the fix that deadlocked every pass in a 10 s retry loop
# ("ensuring namespace ... PSA labels: ... forbidden") and no DaemonSet
# ever appeared.  WITH the fix the pass degrades: one Warning event
# ForeignInstallNamespace on the operator Deployment and the rest of the
# operand set converges.
#
# PASS criteria (all four):
#   (a) the operator Deployment cluster-controller-manager is Available
#       in the foreign namespace (CSV Succeeded);
#   (b) a Warning event reason=ForeignInstallNamespace exists in that
#       namespace (warnForeignNamespace, recorder-aggregated);
#   (c) the operand does NOT loop: over a KSAN_FOREIGN_WINDOW (default
#       180 s) log sample there is no "ensuring namespace .* PSA labels"
#       error and at most KSAN_FOREIGN_MAX_EARLY (default 2) "operand
#       pass incomplete, retrying early" lines (the pre-fix signature
#       is one every ~10 s, i.e. ~18 in this window), while the
#       degraded-pass log line proves the 60 s passes keep running —
#       and the other operands DID converge: SCC kubusan-node grants
#       the foreign namespace's service accounts, the operand
#       DaemonSets kubusan-lockd and node-controller-manager are Ready;
#   (d) the namespace's PSA labels are untouched: the operand did NOT
#       set pod-security.kubernetes.io/enforce (KSA-14: a foreign
#       namespace's label policy is the administrator's — the whole
#       namespace object stays unpatched).
#
# Usage: KUBECONFIG=... tests/foreign-namespace-external.sh <foreign|cleanup>
# Prints 'FOREIGN-NS RESULT: PASS|FAIL' as the final line of the run.
# KSAN_KEEP=1 keeps the install for inspection (cleanup stays available).
#
# Environment:
#   KUBUSAN_CATALOG      CatalogSource name carrying the package
#                        (default kubusan-catalog, docs/1 Step 1A flow;
#                        asserted, NEVER created here)
#   KUBUSAN_CHANNEL      subscription channel (default stable)
#   KSAN_FOREIGN_NS      the foreign install namespace
#                        (default kubusan-foreign)
#   KSAN_CATALOG_NS      CatalogSource namespace
#                        (default openshift-marketplace)
#
# Prerequisites asserted (NOT created): OLM (subscriptions CRD), the
# CatalogSource READY and serving package kubusan-operator on the
# channel, and a cluster CLEAN of other KubuSAN installs — the
# never-double-install rule (a live CSIDriver/CSV/driver pod means the
# manifest driver or another OLM install owns this cluster; concurrent
# operators fight over CSIDriver and the lockd leases).  Run it AFTER
# the e2e suite and its undeploy.

set -o errexit -o pipefail -o nounset

K="${KUBECONFIG:-}"
[[ -n "$K" ]] || { echo "KUBECONFIG required" >&2; exit 1; }

# Shared helpers (k, log) — same lib as tests/takeover-external.sh and
# tests/power-fail-external.sh; the crash machinery itself stays unused
# here (this scenario never touches node uptime).
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=t/lib/crash.sh
source "${script_dir}/t/lib/crash.sh"

CATALOG="${KUBUSAN_CATALOG:-kubusan-catalog}"
CHANNEL="${KUBUSAN_CHANNEL:-stable}"
FNS="${KSAN_FOREIGN_NS:-kubusan-foreign}"
CATALOG_NS="${KSAN_CATALOG_NS:-openshift-marketplace}"
WINDOW="${KSAN_FOREIGN_WINDOW:-180}"
MAX_EARLY="${KSAN_FOREIGN_MAX_EARLY:-2}"
OPERATOR_DEPLOY=cluster-controller-manager   # deploy/kubernetes/manager/cluster.yaml
NODE_SCC=kubusan-node                        # internal/operator/operands nodeSCCName
OPERATOR_PKG=kubusan-operator                # the package name in the catalog

RUNNING_SCENARIO=0

die() { # <one-line reason> — loud; inside a scenario this IS the verdict
    echo "FOREIGN-NS: FAILED: $*" >&2
    if (( RUNNING_SCENARIO )); then
        echo "FOREIGN-NS RESULT: FAIL ($1)"
    fi
    exit 1
}

# --- prerequisites -------------------------------------------------------------

other_kubusan_install() { # another KubuSAN driver/OLM install outside $FNS
    k get pods -A -l app.kubernetes.io/component=csi-node-plugin \
        -o jsonpath='{range .items[*]}{.metadata.namespace}{"\n"}{end}' 2>/dev/null \
        | grep -v "^${FNS}$" | grep -q .
}

# Aggregated count of the degraded-pass Warning event (the recorder
# bumps .count per identical repeat; see warnForeignNamespace).
foreign_event_count() {
    k -n "$FNS" get events --field-selector reason=ForeignInstallNamespace \
        -o jsonpath='{.items[*].count}' 2>/dev/null \
        | awk '{ for (i = 1; i <= NF; i++) s += $i } END { print s + 0 }'
}

require_prereqs() {
    command -v kubectl >/dev/null || die "kubectl not in PATH"
    k get nodes >/dev/null 2>&1 || die "cluster unreachable with KUBECONFIG=$K"
    k get crd subscriptions.operators.coreos.com >/dev/null 2>&1 \
        || die "OLM not installed (no subscriptions.operators.coreos.com CRD)"

    # The catalog: asserted, never created (docs/1 Step 1A builds it).
    k -n "$CATALOG_NS" get catalogsource "$CATALOG" >/dev/null 2>&1 \
        || die "CatalogSource $CATALOG not found in $CATALOG_NS (build it per docs/1 Step 1A; this test never creates it)"
    local st
    st=$(k -n "$CATALOG_NS" get catalogsource "$CATALOG" \
        -o jsonpath='{.status.connectionState.lastObservedState}' 2>/dev/null || true)
    [[ "$st" == READY ]] \
        || die "CatalogSource $CATALOG is not READY (state=${st:-?})"
    local cat
    cat=$(k -n "$CATALOG_NS" get packagemanifest "$OPERATOR_PKG" \
        -o jsonpath='{.status.catalogSource}' 2>/dev/null || true)
    [[ "$cat" == "$CATALOG" ]] \
        || die "packagemanifest $OPERATOR_PKG does not come from $CATALOG (got '${cat:-absent}')"
    local ch
    ch=$(k -n "$CATALOG_NS" get packagemanifest "$OPERATOR_PKG" \
        -o jsonpath="{.status.channels[?(@.name==\"$CHANNEL\")].name}" 2>/dev/null || true)
    [[ -n "$ch" ]] || die "package $OPERATOR_PKG has no channel $CHANNEL"

    # Never double-install: no KubuSAN may own this cluster besides the
    # one this script is about to create.
    # NOTE: plain `A && die` would leave this function returning 1 in the
    # GOOD case (A false) and errexit would kill the caller silently.
    if k get csidriver kubusan.io >/dev/null 2>&1; then
        die "cluster already runs a KubuSAN CSIDriver — undeploy the existing install first (never double-install)"
    fi
    if k get csv -A --no-headers 2>/dev/null | grep -q 'kubusan-operator'; then
        die "kubusan CSVs already installed — tear them down first (cleanup subcommand)"
    fi
    if other_kubusan_install; then
        die "KubuSAN driver pods run outside $FNS — the manifest driver (or another install) owns this cluster"
    fi
    return 0
}

# --- helpers ----------------------------------------------------------------------

wait_csv() { # the CSV OLM creates for our subscription, Succeeded
    local deadline name phase
    deadline=$(( SECONDS + ${1:-420} ))
    while (( SECONDS < deadline )); do
        name=$(k -n "$FNS" get clusterserviceversions.operators.coreos.com \
            --no-headers -o custom-columns=:.metadata.name 2>/dev/null \
            | grep '^kubusan-operator\.' | head -1 || true)
        if [[ -n "$name" ]]; then
            phase=$(k -n "$FNS" get clusterserviceversions.operators.coreos.com "$name" \
                -o jsonpath='{.status.phase}' 2>/dev/null || true)
            case "$phase" in
                Succeeded) log "CSV $name Succeeded"; CSV_NAME="$name"; return 0 ;;
                Failed)    die "CSV $name entered Failed: $(k -n "$FNS" get clusterserviceversions.operators.coreos.com "$name" -o jsonpath='{.status.message}' 2>/dev/null || true)" ;;
            esac
        fi
        sleep 10
    done
    die "no Succeeded kubusan CSV in $FNS within ${1:-420}s (name=${CSV_NAME:-none})"
}

wait_ds_ready() { # <daemonset> [timeout] — desired>0 and numberReady>=desired
    local ds="$1" t="${2:-300}" vals ready desired deadline
    deadline=$(( SECONDS + t ))
    while (( SECONDS < deadline )); do
        vals=$(k -n "$FNS" get daemonset "$ds" \
            -o jsonpath='{.status.numberReady} {.status.desiredNumberScheduled}' 2>/dev/null || true)
        ready="${vals%% *}"; desired="${vals##* }"
        case "$ready" in ""|*[!0-9]*) ready=0 ;; esac
        case "$desired" in ""|*[!0-9]*) desired=0 ;; esac
        if (( desired > 0 && ready >= desired )); then
            log "daemonset $ds ready ($ready/$desired)"
            return 0
        fi
        sleep 10
    done
    return 1
}

wait_event() { # <reason> [timeout] — Warning event of that reason in $FNS
    local reason="$1" t="${2:-180}" deadline
    deadline=$(( SECONDS + t ))
    while (( SECONDS < deadline )); do
        if k -n "$FNS" get events --field-selector "reason=$reason" --no-headers 2>/dev/null | grep -q .; then
            k -n "$FNS" get events --field-selector "reason=$reason" 2>/dev/null | tail -2 >&2
            return 0
        fi
        sleep 5
    done
    return 1
}

# --- scenario ---------------------------------------------------------------------

CSV_NAME=""

scenario_foreign() {
    RUNNING_SCENARIO=1
    # Idempotent re-run shape: tear down OUR namespace's remnants from
    # an earlier (possibly failed) run BEFORE asserting the clean
    # cluster — leftovers inside $FNS must not trip the guards.
    cleanup_owned_resources || true
    k delete ns "$FNS" --ignore-not-found --wait=true --timeout=240s >/dev/null 2>&1 || true
    require_prereqs

    log "installing kubusan-operator ($CATALOG/$CHANNEL) into the FOREIGN namespace $FNS"
    k create ns "$FNS" >/dev/null
    # Bare namespace on purpose (no PSA labels at all): criterion (d)
    # asserts the operand never adds pod-security.kubernetes.io/enforce.
    k apply -f - <<EOF || die "could not create the OperatorGroup/Subscription"
apiVersion: operators.coreos.com/v1
kind: OperatorGroup
metadata:
  name: kubusan-foreign-test
  namespace: $FNS
spec:
  targetNamespaces: [$FNS]
---
apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: kubusan
  namespace: $FNS
spec:
  channel: $CHANNEL
  name: $OPERATOR_PKG
  source: $CATALOG
  sourceNamespace: $CATALOG_NS
  installPlanApproval: Automatic
EOF

    wait_csv 420

    # (a) operator deployment Available in the foreign namespace.
    k -n "$FNS" wait "deploy/$OPERATOR_DEPLOY" --for=condition=Available --timeout=240s >/dev/null \
        || die "(a) operator Deployment $OPERATOR_DEPLOY never Available in $FNS"
    log "(a) operator Deployment $OPERATOR_DEPLOY Available in $FNS"

    # (b) the degrade-branch Warning event (warnForeignNamespace records
    # it on the operator Deployment, in the install namespace).
    wait_event ForeignInstallNamespace 180 \
        || die "(b) no Warning event ForeignInstallNamespace in $FNS — the operand took the PSA labels or kept failing hard"

    # Operand convergence (the point of the fix): the pass continues
    # past the denied PSA step.
    wait_ds_ready kubusan-lockd 300 \
        || die "(c) operand DaemonSet kubusan-lockd never became Ready in $FNS"
    wait_ds_ready node-controller-manager 300 \
        || die "(c) operand DaemonSet node-controller-manager never became Ready in $FNS"
    local deadline=$(( SECONDS + 180 )) users=0
    while (( users == 0 && SECONDS < deadline )); do
        users=$(k get scc "$NODE_SCC" -o jsonpath='{.users[*]}' 2>/dev/null \
            | tr ' ' '\n' | grep -c "^system:serviceaccount:${FNS}:" || true)
        (( users > 0 )) && break
        sleep 10
    done
    [[ "${users:-0}" -gt 0 ]] \
        || die "(c) SCC $NODE_SCC never granted a $FNS service account — other operands did not converge"
    log "(c) SCC $NODE_SCC grants the $FNS principals; operand DaemonSets Ready"

    # (c) cadence check over a quiet window: the pre-fix signature is
    # the early-retry error loop (~10 s) with the PSA-labels message.
    # Positive proof of the healthy 60 s cadence: the recorder
    # aggregates the identical ForeignInstallNamespace warning per pass
    # (warnForeignNamespace), so its COUNT must grow across the window
    # (there is deliberately no per-pass log line).
    log "(c) sampling the operator log for ${WINDOW}s (no 10 s retry loop, 60 s cadence)"
    local logs early c0 c1 restarts total=0 r
    c0=$(foreign_event_count)
    sleep "$WINDOW"
    c1=$(foreign_event_count)
    logs=$(k -n "$FNS" logs "deploy/$OPERATOR_DEPLOY" --all-containers --since="${WINDOW}s" 2>/dev/null || true)
    grep -E "ensuring namespace .* PSA labels" <<<"$logs" >/dev/null \
        && die "(c) hard PSA-labels failure still in the log — the operand is stuck on the foreign namespace"
    early=$(grep -c "operand pass incomplete, retrying early" <<<"$logs" || true)
    (( early <= MAX_EARLY )) \
        || die "(c) $early 'operand pass incomplete, retrying early' lines in ${WINDOW}s — retry-loop signature of issue #497"
    (( c1 > c0 )) \
        || die "(c) ForeignInstallNamespace event count stuck at $c0 over ${WINDOW}s — the reconciler is not running its 60 s degraded passes"
    log "(c) ForeignInstallNamespace count $c0 -> $c1 over ${WINDOW}s (60 s cadence, no retry storm)"
    restarts=$(k -n "$FNS" get pods -l "app.kubernetes.io/name=kubusan" \
        -o jsonpath='{.items[*].status.containerStatuses[*].restartCount}' 2>/dev/null || true)
    for r in $restarts; do total=$((total + r)); done
    (( total <= 2 )) \
        || die "(c) the operator pods restarted $total times during the window — crash loop, not a degraded pass"
    log "(c) cadence clean: $early early-retries, event count $c0 -> $c1, $total restarts in ${WINDOW}s"

    # (d) the operand did not touch the namespace's PSA labels.
    local enforce
    enforce=$(k get ns "$FNS" -o jsonpath='{.metadata.labels.pod-security\.kubernetes\.io/enforce}' 2>/dev/null || true)
    [[ -z "$enforce" ]] \
        || die "(d) the operand patched PSA labels onto the foreign namespace (enforce=$enforce) — KSA-14 boundary violated"
    log "(d) namespace $FNS carries no operand-set PSA enforce label"

    echo "FOREIGN-NS RESULT: PASS ($CSV_NAME into $FNS: operator Available, ForeignInstallNamespace event, no retry loop, PSA labels untouched)"
}

# --- cleanup ------------------------------------------------------------------------

cleanup_owned_resources() { # everything $FNS-scoped, idempotent
    # OLM first (a live Subscription would resurrect the CSV mid-teardown).
    k -n "$FNS" delete subscriptions.operators.coreos.com --all --ignore-not-found >/dev/null 2>&1 || true
    k -n "$FNS" delete installplans.operators.coreos.com --all --ignore-not-found >/dev/null 2>&1 || true
    k -n "$FNS" delete clusterserviceversions.operators.coreos.com --all --ignore-not-found >/dev/null 2>&1 || true
    k -n "$FNS" delete operatorgroups.operators.coreos.com --all --ignore-not-found >/dev/null 2>&1 || true
    # Operand remnants: the operand DaemonSets are applied by the
    # operator itself (not owned by the CSV), so name them explicitly.
    k -n "$FNS" delete daemonset kubusan-lockd node-controller-manager --ignore-not-found >/dev/null 2>&1 || true
    k -n "$FNS" delete deploy "$OPERATOR_DEPLOY" --ignore-not-found >/dev/null 2>&1 || true
}

cleanup() {
    cleanup_owned_resources
    k delete ns "$FNS" --ignore-not-found --wait=true --timeout=300s >/dev/null 2>&1 || true

    # Cluster-scoped remnants — ONLY while no other KubuSAN install is
    # left (SCC/CSIDriver/KubuSanConfig are singletons shared with any
    # surviving install).
    if other_kubusan_install; then
        log "another KubuSAN install is still present — leaving SCC $NODE_SCC, CSIDriver and the KubuSanConfig singleton to it"
    else
        k delete scc "$NODE_SCC" --ignore-not-found >/dev/null 2>&1 || true
        k delete csidriver kubusan.io --ignore-not-found >/dev/null 2>&1 || true
        k delete kubusanconfigs.kubusan.io kubusan --ignore-not-found >/dev/null 2>&1 || true
    fi
    # CRDs are deliberately KEPT (cluster-wide, upgrade-safe; removing
    # them would destroy other installs' CRs).  Delete
    # kubusan.io CRDs by hand only with the very last install.
    log "cleanup done ($FNS and its OLM/operand remnants removed; CRDs kept)"
}

main() {
    local sc="${1:-}"
    case "$sc" in
        foreign)
            RUNNING_SCENARIO=1
            if [[ "${KSAN_KEEP:-0}" != 1 ]]; then
                trap 'cleanup >/dev/null 2>&1 || true' EXIT
            fi
            scenario_foreign ;;
        cleanup) cleanup ;;
        *) echo "usage: $0 <foreign|cleanup>" >&2; exit 2 ;;
    esac
}

main "$@"
