#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# OLM upgrade test (issue #482, the "Seamless Upgrades" capability
# level): install the PREVIOUS release through OLM from a catalog
# index, write data through a provisioned volume, upgrade the
# subscription to the HEAD bundle (the repo's committed bundle/), and
# verify the upgrade lands with the volume data intact and the
# operands on the new image.
#
# Standalone by design - NOT part of tests/run.sh's suite: OLM
# installs must never coexist with the suite's direct manifest
# deployment (CSIDriver object and lockd leases are cluster-wide; see
# the never-double-install rule).  Lab-only: needs an OpenShift with
# OLM, an LVM volume group (--vg, pre-created per docs/1), podman and
# opm on the control host, and push access to an internal image
# registry (default: the cluster's own, via `oc registry login`).
#
# Usage:
#   tests/olm-upgrade.sh [--kubeconfig PATH] [--vg test-vg1]
#       [--prev quay.io/kubusan-csi/kubusan-operator-bundle:v0.24.1]
#       [--teardown]
#
# Prerequisites asserted (not created): clean cluster (no kubusan
# CSIDriver, no kubusan CSVs), oc + kubectl context, rootful podman
# where required (set KSAN_PODMAN), ~/bin/opm (docs/1).  The VG itself
# is CREATED when missing (--device, default /dev/sdd), through the
# installed operand's own lockd pod - the docs/1 "VG via the driver's
# lockd" canon, which also side-steps the host_id trap (the operand
# has reserved its ids and written lvmlocal.conf by then).
#
# Exit 0 = PASS (strict, issue #563): prev CSV Succeeded, data written,
# upgrade approved and new CSV Succeeded AND the deployed artifact verified
# against the CANDIDATE bundle BEFORE any data is read (PHASE 1): the
# subscription installed the head CSV from our catalog, the deployed CSV
# matches the candidate (name/version/replaces + RELATED_IMAGE_KUBUSAN),
# every controller/operand container is on the intended resolved image, the
# operand inventory is reconciled and fully ready, and operand Pod imageIDs
# resolve to the intended digest.  Only then PHASE 2 reads data: the old
# volume still Bound and readable with the same checksum, and a NEW volume
# provisioned/attached/written/deleted ON the post-upgrade operands (the
# serving operand image is pinned before the write).  An opt-in PHASE 3
# (KSAN_OLM_NEGATIVE_CONTROL=1) forces one node DaemonSet back to the previous
# image and asserts the verifier REJECTS it.  Verdict goes into
# docs/10-test-status.md like any other lab test.  The verification logic
# lives in tests/lib/olm-verify.sh and is unit-tested offline by
# tests/lib/olm_verify_test.sh (CI Shell selftests job).

set -euo pipefail

kubeconfig="${KUBECONFIG:-}"
vg="test-vg1"
vgdevice="${KSAN_DEVICE:-/dev/sdd}"
prev_bundle="quay.io/kubusan-csi/kubusan-operator-bundle:v0.24.1"
teardown=0
podman="${KSAN_PODMAN:-sudo podman}"
opm="${KSAN_OPM:-$HOME/bin/opm}"
ns="${KSAN_NS:-kubusan-system}"
catalog_ns="openshift-marketplace"
catalog_name="kubusan-olm-upgrade"
log_dir="${KSAN_ARTIFACTS:-$PWD/artifacts}/olm-upgrade"

while [ $# -gt 0 ]; do
  case "$1" in
    --kubeconfig) kubeconfig="$2"; shift 2 ;;
    --vg) vg="$2"; shift 2 ;;
    --device) vgdevice="$2"; shift 2 ;;
    --prev) prev_bundle="$2"; shift 2 ;;
    --teardown) teardown=1; shift ;;
    # KSAN_HEAD_REF (env): bundle ref opm should index for HEAD, when the
    # internal registry rejects opm's anonymous resolver
    # KSAN_OLM_BUNDLE_DIGEST (env): exact candidate bundle digest; the catalog
    #   source is pinned to it and the pushed head bundle's digest is asserted
    #   equal (issue #563 - provable artifact, not a mutable tag).  Combined
    #   with KSAN_HEAD_REF the pin applies to the EXTERNAL artifact instead
    #   (issue #582: the internal registry 401s anonymous digest pulls, and
    #   push re-serializes manifests per transport, so a digest is only the
    #   digest of the transport that served it).
    #   The digest must be the one the containers/image resolver sees: take it
    #   from `podman inspect <ref> --format '{{.Digest}}'` right after a pull
    #   of that ref.
    # KSAN_OLM_NEGATIVE_CONTROL=1 (env): after a PASS, pin one node DaemonSet to
    #   the previous image (KSAN_OLM_OLD_IMAGE, default prev tag) and assert the
    #   verifier REJECTS it - the live negative-control (issue #563)
    # KSAN_OPERAND_IMAGE (env): pre-#551 shim only; refused if the candidate CSV
    #   already ships RELATED_IMAGE_KUBUSAN (issue #551/#563)
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
done
[ -n "$kubeconfig" ] && export KUBECONFIG="$kubeconfig"

log() { echo "[olm-upgrade] $*"; }
fail() { log "FAIL: $*"; exit 1; }

# Strict post-upgrade verification helpers (issue #563): source-safe function
# library shared with the offline selftest tests/lib/olm_verify_test.sh.
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib/olm-verify.sh
# shellcheck disable=SC1091
. "${script_dir}/lib/olm-verify.sh"

mkdir -p "$log_dir"
cleanup_resources() {
  kubectl -n "$ns" delete subscription,installplan,csv --ignore-not-found --all >/dev/null 2>&1 || true
  kubectl -n "$ns" delete operatorgroup,psm --ignore-not-found --all >/dev/null 2>&1 || true
  kubectl -n "$catalog_ns" delete catalogsource "$catalog_name" --ignore-not-found >/dev/null 2>&1 || true
}
if [ "$teardown" = 1 ]; then
  cleanup_resources
  # A writer pod stuck at the kubelet (Error phase once its CSI mount's
  # driver is gone) keeps the namespace GC hanging forever -
  # "unexpected items still remain ... Resource=pods" (issue #591, live
  # in the v0.25.10 round).  Force-delete pods; teardown is destructive
  # by design.
  kubectl -n "$ns" delete pods --all --force --grace-period=0 --wait=false >/dev/null 2>&1 || true
  # --teardown must leave the cluster exactly as the clean-cluster guard
  # below demands (issue #586, hit twice live in the v0.25.10 round): OLM
  # keeps CRDs when the CSV goes, kubusan.io CR finalizers block the
  # namespace once the operator is dead (and a stuck customresourcecleanup
  # finalizer can block a CRD itself), and Released PVs outlive their
  # driver.  Node-level state (VG, LVM metadata) is deliberately NOT
  # touched: runs reuse the VG; full disk wipes stay manual per docs/1.
  kubectl delete sc kubusan-olm-test --ignore-not-found --timeout=60s >/dev/null 2>&1 || true
  kubectl delete volumesnapshotclass kubusan.io --ignore-not-found --timeout=60s >/dev/null 2>&1 || true
  kubectl delete priorityclass kubusan-node-critical --ignore-not-found --timeout=60s >/dev/null 2>&1 || true
  crds="$(kubectl get crd --no-headers 2>/dev/null | awk '$1 ~ /\.kubusan\.io$/ {print $1}')"
  if [ -n "$crds" ]; then
    # Deleting the CRD takes its CRs with it - that is what unblocks the
    # namespace finalizer.  A CRD stuck Terminating on the apiextensions
    # cleanup finalizer gets its finalizer dropped explicitly.
    # shellcheck disable=SC2086
    kubectl delete crd $crds --ignore-not-found --wait=false >/dev/null 2>&1 || true
    for _ in $(seq 1 12); do
      stuck="$(kubectl get crd --no-headers 2>/dev/null | awk '$1 ~ /\.kubusan\.io$/ {print $1}')"
      [ -z "$stuck" ] && break
      for c in $stuck; do
        kubectl patch crd "$c" -p '{"metadata":{"finalizers":null}}' --type=merge >/dev/null 2>&1 || true
      done
      sleep 5
    done
  fi
  kubectl delete csidriver kubusan.io --ignore-not-found --timeout=60s >/dev/null 2>&1 || true
  # VolumeAttachments of the dead driver never release their finalizer
  # (issue #591): drop it, then remove the object.
  kubectl get volumeattachments.storage.k8s.io \
    -o 'jsonpath={range .items[?(@.spec.attacherName=="kubusan.io")]}{.metadata.name}{"\n"}{end}' 2>/dev/null |
  while read -r vaname; do
    kubectl patch "volumeattachment.storage.k8s.io/$vaname" -p '{"metadata":{"finalizers":null}}' --type=merge >/dev/null 2>&1 || true
    kubectl delete "volumeattachment.storage.k8s.io/$vaname" --wait=false >/dev/null 2>&1 || true
  done
  kubectl delete ns "$ns" --ignore-not-found --wait=false
  for _ in $(seq 1 60); do
    kubectl get ns "$ns" >/dev/null 2>&1 || break
    sleep 5
  done
  if kubectl get ns "$ns" >/dev/null 2>&1; then
    log "WARN: namespace $ns still terminating: $(kubectl get ns "$ns" -o jsonpath='{.status.conditions[*].type}' 2>/dev/null)"
  fi
  # Released PVs whose deleter died with the operator would pollute the
  # next acceptance run.
  kubectl get pv -o 'jsonpath={range .items[?(@.spec.csi.driver=="kubusan.io")]}{.metadata.name}{"\n"}{end}' 2>/dev/null |
  while read -r pvname; do
    [ -n "$pvname" ] && kubectl delete pv "$pvname" --force --grace-period=0 >/dev/null 2>&1 || true
  done
  log "teardown done"
  exit 0
fi
# ---------------------------------------------------------------- guards
# Cluster-state and tooling guards run for the UPGRADE run only: --teardown
# above is unconditional cleanup and needs neither a clean cluster nor
# opm/podman (the live v0.25.0 round hit exactly this: --teardown after a
# run died on "cluster already runs a KubuSAN CSIDriver").
kubectl get csidriver kubusan.io >/dev/null 2>&1 && \
  fail "cluster already runs a KubuSAN CSIDriver - this test must run on a clean cluster (never double-install)"
kubectl get csv -A --no-headers 2>/dev/null | awk '{print $2}' | grep -q '^kubusan-operator\.' && \
  fail "kubusan CSVs already installed - tear them down first"
command -v "$opm" >/dev/null || fail "opm not found ($opm); install per docs/1"
$podman version >/dev/null 2>&1 || fail "podman ('$podman') not usable; set KSAN_PODMAN"
repo_root="$(git rev-parse --show-toplevel 2>/dev/null)" || fail "run from within the repo"
[ -f "$repo_root/bundle/manifests/kubusan-operator.clusterserviceversion.yaml" ] || \
  fail "no committed bundle in $repo_root (release branch must carry it)"

head_csv="$(awk '/^  name: kubusan-operator\./{print $2; exit}' \
  "$repo_root/bundle/manifests/kubusan-operator.clusterserviceversion.yaml")"
head_ver="${head_csv#kubusan-operator.}"
prev_csv="kubusan-operator.${prev_bundle##*:}"
log "upgrading $prev_csv -> $head_csv (vg=$vg)"

cleanup_resources  # start from a clean slate for our own resources

# ------------------------------------------------- registry + images
route="$(oc get route default-route -n openshift-image-registry -o jsonpath='{.spec.host}' 2>/dev/null)" || \
  fail "no internal registry route (oc get route default-route -n openshift-image-registry)"
reg="$route/kubusan-catalog"
oc registry login --to "$log_dir/dockerconfig.json" >/dev/null || fail "oc registry login failed"
kubectl get ns kubusan-catalog >/dev/null 2>&1 || oc new-project kubusan-catalog >/dev/null
oc policy add-role-to-group system:image-puller "system:serviceaccounts:$catalog_ns" \
  -n kubusan-catalog >/dev/null || fail "image-puller grant failed"
# opm (v1.74) has no --auth flag: it resolves the head bundle with the
# anonymous registry client.  Grant unauthenticated image-puller on the
# (lab-only) catalog namespace so the resolve works without plumbing a
# credentials file through opm.
oc policy add-role-to-group system:image-puller system:unauthenticated \
  -n kubusan-catalog >/dev/null || fail "anonymous image-puller grant failed"

# head bundle from the repo, into the internal registry
$podman build -t "$reg/kubusan-operator-bundle:head-$head_ver" \
  -f "$repo_root/bundle.Dockerfile" "$repo_root" >/dev/null
$podman push --tls-verify=false --authfile "$log_dir/dockerconfig.json" \
  "$reg/kubusan-operator-bundle:head-$head_ver" >/dev/null || fail "push head bundle failed"
# prev bundle: resolve to digest from quay (pinning beats tags here)
$podman pull "$prev_bundle" >/dev/null || fail "pull $prev_bundle failed"
prev_ref="$prev_bundle@$($podman inspect "$prev_bundle" --format '{{.Digest}}')"
head_ref="${KSAN_HEAD_REF:-$reg/kubusan-operator-bundle:head-$head_ver}"
# Exact-bundle digest pinning (issue #563): when KSAN_OLM_BUNDLE_DIGEST is set
# the catalog graph must reference that exact digest, and the pushed head
# bundle must BE it.  This is what lets the run tie the running operator to a
# specific artifact instead of a mutable tag (the lab catalog is semver-mode
# with a two-bundle chain and cannot by itself prove the OperatorHub graph).
if [ -n "${KSAN_OLM_BUNDLE_DIGEST:-}" ]; then
  if [ -n "${KSAN_HEAD_REF:-}" ]; then
    # External head (issue #582): the internal registry rejects the anonymous
    # DIGEST pulls opm performs, and `podman push` re-serializes the manifest
    # per transport -- a digest is only THE DIGEST of the transport that served
    # it.  Pin the external artifact instead: pull it, take the digest of the
    # pulled manifest (the form the containers/image resolvers see) and index
    # the pinned digest of the external ref.  A divergence between the external
    # head and the repo bundle stays loudly caught by the PHASE 1b CSV-target
    # check (deployed CSV vs the candidate bundle on disk).
    $podman pull "$KSAN_HEAD_REF" >/dev/null || fail "pull KSAN_HEAD_REF ($KSAN_HEAD_REF) failed"
    head_digest="$($podman inspect "$KSAN_HEAD_REF" --format '{{.Digest}}')"
    [ "$head_digest" = "$KSAN_OLM_BUNDLE_DIGEST" ] || \
      fail "KSAN_HEAD_REF digest ($head_digest) != KSAN_OLM_BUNDLE_DIGEST ($KSAN_OLM_BUNDLE_DIGEST)"
    head_ref="${KSAN_HEAD_REF}@${KSAN_OLM_BUNDLE_DIGEST}"
    log "head bundle pinned to exact digest $KSAN_OLM_BUNDLE_DIGEST (external $KSAN_HEAD_REF)"
  else
    head_digest="$($podman inspect "$reg/kubusan-operator-bundle:head-$head_ver" --format '{{.Digest}}')"
    [ "$head_digest" = "$KSAN_OLM_BUNDLE_DIGEST" ] || \
      fail "pushed head bundle digest ($head_digest) != KSAN_OLM_BUNDLE_DIGEST ($KSAN_OLM_BUNDLE_DIGEST)"
    head_ref="$reg/kubusan-operator-bundle@${KSAN_OLM_BUNDLE_DIGEST}"
    log "head bundle pinned to exact digest $KSAN_OLM_BUNDLE_DIGEST"
  fi
fi
log "prev=$prev_ref head=$head_ref"

# one index carrying BOTH bundles (replaces edges resolve inside it)
idx_dir="$log_dir/index-build"
rm -rf "$idx_dir" && mkdir -p "$idx_dir"
# --mode=semver: the bundles' own replaces edges reach further back
# (v0.24.1 -> v0.24.0) than the two bundles we put in the index; the
# replaces mode would demand their targets too (docs/1 Step 1A).
(cd "$idx_dir" && "$opm" index add --skip-tls-verify --mode semver \
  --bundles "$prev_ref,$head_ref" --generate 2>>"$log_dir/opm.log") || \
  fail "opm index add failed (see $log_dir/opm.log)"
sed -i 's|^FROM .*|FROM quay.io/operator-framework/opm:v1.74.0|' "$idx_dir/index.Dockerfile"
$podman build -t "$reg/kubusan-catalog-index:olmupgrade" -f "$idx_dir/index.Dockerfile" "$idx_dir" >/dev/null
$podman push --tls-verify=false --authfile "$log_dir/dockerconfig.json" \
  "$reg/kubusan-catalog-index:olmupgrade" >/dev/null || fail "push index failed"

# ------------------------------------------------------ OLM install
kubectl create ns "$ns" >/dev/null
kubectl apply -f - <<EOF
apiVersion: operators.coreos.com/v1
kind: OperatorGroup
metadata: {name: kubusan-olm-test, namespace: $ns}
spec: {targetNamespaces: [$ns]}
---
apiVersion: operators.coreos.com/v1alpha1
kind: CatalogSource
metadata: {name: $catalog_name, namespace: $catalog_ns}
spec:
  displayName: KubuSAN OLM-upgrade test
  publisher: kubusan-csi
  sourceType: grpc
  image: $reg/kubusan-catalog-index:olmupgrade
  updateStrategy: {registryPoll: {interval: 10m}}
---
apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata: {name: kubusan, namespace: $ns}
spec:
  channel: stable
  name: kubusan-operator
  source: $catalog_name
  sourceNamespace: $catalog_ns
  startingCSV: $prev_csv
  installPlanApproval: Manual
EOF

wait_csv() { # $1 csv name, $2 budget-seconds
  local budget="$2" waited=0 phase reason
  while [ "$waited" -lt "$budget" ]; do
    phase="$(kubectl -n "$ns" get csv "$1" -o jsonpath='{.status.phase}' 2>/dev/null || true)"
    case "$phase" in
      Succeeded) log "CSV $1 Succeeded"; return 0 ;;
      Failed)    reason="$(kubectl -n "$ns" get csv "$1" -o jsonpath='{.status.reason} {.status.message}' 2>/dev/null || true)"
                 fail "CSV $1 Failed: $reason" ;;
    esac
    sleep 10; waited=$((waited + 10))
  done
  fail "CSV $1 not Succeeded after ${budget}s (phase=${phase:-absent})"
}
wait_for() { # $1 description, $2 budget, rest kubectl args -> stdout when non-empty
  local desc="$1" budget="$2" waited=0 out; shift 2
  while [ "$waited" -lt "$budget" ]; do
    out="$(kubectl "$@" 2>/dev/null || true)"
    [ -n "$out" ] && { printf '%s' "$out"; return 0; }
    sleep 5; waited=$((waited + 5))
  done
  fail "timeout waiting for $desc"
}

kubectl -n "$ns" wait catalogsource/"$catalog_name" --for=jsonpath='{.status.connectionState.lastObservedState}'=READY --timeout=180s \
  -n "$catalog_ns" 2>/dev/null || kubectl -n "$catalog_ns" wait catalogsource/"$catalog_name" --for=jsonpath='{.status.connectionState.lastObservedState}'=READY --timeout=10s
ip="$(wait_for "installplan for $prev_csv" 120 -n "$ns" get installplan -o jsonpath="{.items[?(@.spec.clusterServiceVersionNames[0]=='$prev_csv')].metadata.name}")"
kubectl -n "$ns" patch installplan "$ip" --type merge -p '{"spec":{"approved":true}}'
wait_csv "$prev_csv" 420

# ----------------------------------------- ensure the target VG exists
# The VG is created the way the product creates it (docs/1, the
# storage-setup executor): inside a node-controller-manager pod,
# nsenter'd into the HOST namespaces - that is the only context with
# the reserved sanlock host_id (the node daemon writes the host's
# /etc/lvm/lvmlocal.conf from the kubusan-host-ids ConfigMap) and the
# host's lvmlockd client path.  The lockd container's own /etc/lvm
# carries no host_id (template only), so exec'ing lvm there fails the
# lockspace stamp with "Invalid host_id 0" - found live in the v0.25.0
# acceptance round.
exec_on_host() { # $1 pod, rest: command
  local pod="$1"; shift
  kubectl -n "$ns" exec "$pod" -c manager -- nsenter -a -t 1 -- "$@"
}
# Wait for the node executor the same way (status counters, empty-
# status tolerant, OnDelete-safe).
waited=0
while [ "$waited" -lt 300 ]; do
  vals="$(kubectl -n "$ns" get ds node-controller-manager \
    -o jsonpath='{.status.numberReady} {.status.desiredNumberScheduled}' 2>/dev/null || true)"
  ready="${vals%% *}"; desired="${vals##* }"
  case "$ready" in ""|*[!0-9]*) ready=0 ;; esac
  case "$desired" in ""|*[!0-9]*) desired=0 ;; esac
  [ "$desired" -gt 0 ] && [ "$ready" -ge "$desired" ] && break
  sleep 10; waited=$((waited + 10))
done
[ "$desired" -gt 0 ] && [ "$ready" -ge "$desired" ] \
  || fail "operand node executor never became ready ($ready/$desired)"
ncm_pod="$(kubectl -n "$ns" get pods --no-headers \
  -o custom-columns=:metadata.name | grep node-controller-manager | head -1)"
[ -n "$ncm_pod" ] || fail "no node-controller-manager pod to drive the VG"
# The driver canon (docs/1) registers the VG through a VG-scoped devices
# file (--devicesfile <vg> on every LVM command) - a plain vgs consults
# only system.devices and is BLIND to such a VG (issue #587: run D saw
# "not found" while the VG was alive and its LVs active, then vgcreate
# re-wrote the PV header under it).  Check both views.
vg_present() {
  exec_on_host "$ncm_pod" lvm vgs "$vg" >>"$log_dir/vgcreate.log" 2>&1 ||
    exec_on_host "$ncm_pod" lvm vgs --devicesfile "$vg" "$vg" >>"$log_dir/vgcreate.log" 2>&1
}
if ! vg_present; then
  log "VG $vg missing - creating it on $vgdevice through the operand's node executor"
  # vgcreate's sanlock lockspace start needs lvmlockd on THIS node -
  # CSV Succeeded and executor-ready do not prove that (issue #587 race:
  # "Cannot access VG ... requires lvmlockd").
  ncm_node="$(kubectl -n "$ns" get pod "$ncm_pod" -o jsonpath='{.spec.nodeName}')"
  lockd_pod="$(kubectl -n "$ns" get pods --no-headers \
    -o custom-columns=:metadata.name,:spec.nodeName | awk -v n="$ncm_node" '$2==n {print $1}' \
    | grep kubusan-lockd | head -1)"
  [ -n "$lockd_pod" ] || fail "no kubusan-lockd pod on node $ncm_node to start the VG lockspace"
  kubectl -n "$ns" wait "pod/$lockd_pod" --for=condition=Ready --timeout=180s \
    >>"$log_dir/vgcreate.log" 2>&1 \
    || fail "kubusan-lockd pod $lockd_pod not ready (lvmlockd needed for the VG lockspace)"
  # a stale /dev/<vg> node from a removed VG makes vgcreate refuse with
  # "already exists in filesystem" (issue #587); only drop it while no VG
  # is visible by either view.
  exec_on_host "$ncm_pod" sh -c "lvm vgs \"$vg\" >/dev/null 2>&1 || rm -rf \"/dev/$vg\"" \
    >>"$log_dir/vgcreate.log" 2>&1 || true
  # use_lvmlockd=1 mirrors the storage-setup executor's canonical
  # vgcreate config (docs/1, docs/5).  A failed lockspace start can leave
  # a FULLY CREATED VG behind - re-check and treat that as success rather
  # than creating over it (issue #587).
  vgcreate_ok=0
  for _attempt in 1 2 3; do
    if exec_on_host "$ncm_pod" lvm vgcreate --config "global { use_lvmlockd = 1 }" \
        --devicesfile "$vg" --shared "$vg" "$vgdevice" \
        >>"$log_dir/vgcreate.log" 2>&1; then
      vgcreate_ok=1; break
    fi
    if vg_present; then
      vgcreate_ok=1
      log "vgcreate exited non-zero but the VG is registered (lockspace start lag)"
      break
    fi
    sleep 15
  done
  [ "$vgcreate_ok" = 1 ] || fail "vgcreate $vg on $vgdevice failed (see $log_dir/vgcreate.log)"
  # start the lockspace deterministically (the driver repeats this on its
  # own; --lock-start on a running lockspace is a no-op).
  exec_on_host "$ncm_pod" lvm vgchange --devicesfile "$vg" --lock-start "$vg" \
    >>"$log_dir/vgcreate.log" 2>&1 || true
  log "VG $vg created"
fi

# --------------------------------------------------- write the data
kubectl apply -f - <<EOF
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata: {name: kubusan-olm-test}
provisioner: kubusan.io
parameters: {lvmVolumeGroup: $vg, mode: Thin}
allowVolumeExpansion: true
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: olmu, namespace: $ns}
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: kubusan-olm-test
  resources: {requests: {storage: 1Gi}}
---
apiVersion: v1
kind: Pod
metadata: {name: olmu-writer, namespace: $ns}
spec:
  containers:
  - name: w
    image: quay.io/fedora/fedora-minimal:43
    command: ["/bin/sh", "-c", "dd if=/dev/urandom of=/data/blob bs=1M count=32 2>/dev/null; sha256sum /data/blob > /data/blob.sha; sleep 3600"]
    volumeMounts: [{name: d, mountPath: /data}]
  volumes: [{name: d, persistentVolumeClaim: {claimName: olmu}}]
EOF
kubectl -n "$ns" wait pvc/olmu --for=jsonpath='{.status.phase}'=Bound --timeout=180s
kubectl -n "$ns" wait pod/olmu-writer --for=condition=Ready --timeout=300s
sha_before="$(kubectl -n "$ns" exec olmu-writer -- cat /data/blob.sha | awk '{print $1}')"
log "data written (sha256 $sha_before)"

# --------------------------------------------------------- upgrade
# group-qualified: on an ACM hub "subscription" alone resolves to
# apps.open-cluster-management.io (NotFound for OUR subscription -
# killed a v0.25.0 acceptance run dead on the upgrade step).
kubectl -n "$ns" patch subscription.operators.coreos.com kubusan --type merge -p '{"spec":{"installPlanApproval":"Automatic"}}'
new_ip="$(wait_for "installplan for $head_csv" 600 -n "$ns" get installplan -o jsonpath="{.items[?(@.spec.clusterServiceVersionNames[0]=='$head_csv')].metadata.name}")"
log "upgrade InstallPlan $new_ip appeared"
# approve explicitly: the InstallPlan inherits the approval policy from
# BEFORE the Automatic flip and OLM does not re-approve a pending
# Manual plan afterwards (found live: the v0.25.0 round sat on
# approved=false with the subscription already Automatic).  The patch
# is a no-op on auto-approved plans.
kubectl -n "$ns" patch installplan "$new_ip" --type merge -p '{"spec":{"approved":true}}' \
  >/dev/null || fail "approving the upgrade InstallPlan failed"
# rc-bundles (KSAN_OPERAND_IMAGE) shim POLICY (issue #551/#563): the operand
# pins its node DaemonSets to the tag EMBEDDED in its image, overridden only
# by an explicit RELATED_IMAGE_KUBUSAN env on the CSV's manager container
# (OLM never injects it from relatedImages - catalog metadata only; issue
# #551, #506).  Since PR #575 the generator writes that env onto the CSV, so
# a candidate that ALREADY carries RELATED_IMAGE_KUBUSAN must NOT be shimmed:
# stamping a second value next to the CSV's own entry would mask exactly the
# mismatch #563 must catch (last env entry wins).  Refuse the shim then; keep
# it only for genuinely pre-#551 candidate bundles.
bundle_related_env="$(olm__bundle_field \
  "$repo_root/bundle/manifests/kubusan-operator.clusterserviceversion.yaml" related_env)"
if [ -n "${KSAN_OPERAND_IMAGE:-}" ]; then
  if [ -n "$bundle_related_env" ]; then
    log "NOTE: candidate CSV already ships RELATED_IMAGE_KUBUSAN=$bundle_related_env"
    fail "refusing to apply the KSAN_OPERAND_IMAGE shim onto a CSV that already carries RELATED_IMAGE_KUBUSAN (issue #551/#563); unset KSAN_OPERAND_IMAGE"
  fi
  log "candidate carries no RELATED_IMAGE_KUBUSAN (pre-#551 bundle) - shim: stamping $KSAN_OPERAND_IMAGE onto $head_csv"
  kubectl -n "$ns" wait csv "$head_csv" --for=jsonpath='{.status.phase}'=Installing --timeout=300s >/dev/null 2>&1 \
    || true  # Installing or already past; the patch works in either
  kubectl -n "$ns" patch csv "$head_csv" --type=json -p \
    "[{\"op\":\"add\",\"path\":\"/spec/install/spec/deployments/0/spec/template/spec/containers/0/env/-\",\"value\":{\"name\":\"RELATED_IMAGE_KUBUSAN\",\"value\":\"$KSAN_OPERAND_IMAGE\"}}]" \
    >/dev/null || fail "stamping RELATED_IMAGE_KUBUSAN onto $head_csv failed"
fi
wait_csv "$head_csv" 900

# ================================================================ PHASE 1
# Strict artifact verification - ORDER ENFORCEMENT (issue #563): every image /
# inventory / generation / provenance assertion runs HERE, BEFORE any data
# checksum.  Reading old data is meaningless while OLD operands still serve
# the volume, so a failure in this phase aborts before the data checks can
# report a false PASS.
log "PHASE 1: verifying the deployed artifact matches the candidate (pre-data)"

# 1a. provenance: the installed CSV came from OUR catalog graph edge (the
#     lab catalog is a semver two-bundle chain and cannot prove the
#     OperatorHub graph on its own).
olm_verify_subscription_source "$ns" "$catalog_name" "$catalog_ns" "$head_csv" \
  || fail "subscription did not install $head_csv from the $catalog_ns/$catalog_name catalog"

# 1b. deployed CSV == candidate artifact (name/version/replaces + the
#     RELATED_IMAGE_KUBUSAN the operand will actually run); echoes the ref.
operand_image="$(olm_verify_csv_target "$ns" "$head_csv" \
  "$repo_root/bundle/manifests/kubusan-operator.clusterserviceversion.yaml")" \
  || fail "deployed CSV does not match the candidate bundle"
# A pre-#551 candidate without the env resolves its operand ref through the
# shim applied above; fall back to it when the CSV carried nothing.
[ -n "$operand_image" ] || operand_image="${KSAN_OPERAND_IMAGE:-}"
[ -n "$operand_image" ] || \
  fail "no resolvable operand reference (candidate CSV carries neither RELATED_IMAGE_KUBUSAN nor relatedImages, and no KSAN_OPERAND_IMAGE)"
log "intended operand reference: $operand_image"

# 1c. every controller/operand container (containers AND initContainers) is on
#     the intended resolved reference.  Same roll-out window as 1d/1e: the
#     operator rewrites its operand templates right after its own startup,
#     so a snapshot here can catch a DS still carrying the previous image
#     (issue #590, live in run F: node-controller-manager template read
#     v0.25.9 seconds before the operator flipped it).  Poll to a deadline;
#     operands that never converge still fail at the deadline.
waited=0
until olm_verify_operand_images "$ns" "$operand_image" >"$log_dir/images-check.log" 2>&1; do
  [ "$waited" -lt 420 ] || \
    fail "operand containers still not on the intended image $operand_image after ${waited}s: $(tr '\n' ';' <"$log_dir/images-check.log")"
  sleep 10; waited=$(( waited + 10 ))
done

# 1d. the canonical operand inventory exists, is reconciled (observedGeneration
#     >= generation) and fully ready.  CSV Succeeded does NOT mean the operand
#     roll-out finished -- the operator rewrites its operand DaemonSet
#     templates right after its own startup -- so poll to a deadline instead
#     of racing it (live in the v0.25.10-rc1 round: this snapshot saw
#     updated=1/3 mid-rollout and failed a correct artifact).
waited=0
until olm_verify_operand_inventory "$ns" >"$log_dir/inventory-check.log" 2>&1; do
  [ "$waited" -lt 420 ] || \
    fail "operand inventory still not fully rolled out after ${waited}s: $(tr '\n' ';' <"$log_dir/inventory-check.log")"
  sleep 10; waited=$(( waited + 10 ))
done
[ "$waited" -gt 0 ] && log "operand inventory reconciled after ${waited}s of roll-out"

# 1e. runtime proof: operand Pod imageIDs resolve to the INTENDED digest.
#     The expectation comes from the REGISTRY, never from sampling the
#     fleet: kubusan-labelled Pods also carry the CSI sidecar containers,
#     and their imageIDs mixed into `sort -u | head -1` can make a sidecar
#     digest the "expected" one (issue #589, live: every one of the 14
#     operand containers ran the pinned rc1 digest while the expectation
#     was csi-node-driver-registrar's).  podman's pull digest IS what CRI-O
#     records as imageID (both containers/image, verified live: pull digest
#     == every Pod imageID, while the tag's INDEX digest differs), so the
#     registry derivation is exactly comparable.  Same deadline-poll as 1d:
#     pods still cycling keep old imageIDs in their status.
$podman pull "$operand_image" >/dev/null \
  || fail "pulling $operand_image for the digest derivation failed"
operand_digest="$($podman inspect "$operand_image" --format '{{.Digest}}')"
[ -n "$operand_digest" ] || fail "no digest for $operand_image"
log "intended operand digest: $operand_digest (registry-derived)"
waited=0
until olm_verify_operand_imageids "$ns" "$operand_image" "$operand_digest" \
    >"$log_dir/imageids-check.log" 2>&1; do
  [ "$waited" -lt 420 ] || \
    fail "operand Pod imageIDs still not resolved to the intended digest after ${waited}s: $(tr '\n' ';' <"$log_dir/imageids-check.log")"
  sleep 10; waited=$(( waited + 10 ))
done
log "operand imageIDs resolved to digest ${operand_digest:-<none>}"

# ================================================================ PHASE 2
# Data, ON THE NEW operands.  2a: the pre-upgrade volume is re-read through a
# fresh attach (served by the now-verified operands) and must be identical.
log "PHASE 2a: old-volume integrity across the upgrade"
kubectl -n "$ns" delete pod olmu-writer --grace-period=0 --force >/dev/null 2>&1 || true
kubectl apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata: {name: olmu-reader, namespace: $ns}
spec:
  containers:
  - name: r
    image: quay.io/fedora/fedora-minimal:43
    command: ["/bin/sh", "-c", "sleep 3600"]
    volumeMounts: [{name: d, mountPath: /data}]
  volumes: [{name: d, persistentVolumeClaim: {claimName: olmu}}]
EOF
kubectl -n "$ns" wait pod/olmu-reader --for=condition=Ready --timeout=300s
sha_after="$(kubectl -n "$ns" exec olmu-reader -- sha256sum /data/blob | awk '{print $1}')"
kubectl -n "$ns" delete pod olmu-reader >/dev/null 2>&1 || true
[ "$sha_before" = "$sha_after" ] || fail "checksum changed across the upgrade ($sha_before -> $sha_after)"
log "old volume intact ($sha_after)"

# 2b. post-upgrade provision / attach / write / delete on the NEW operands.
#     The serving operand image is PINNED (asserted) BEFORE the write, so a
#     write "succeeding" on an old operand cannot pass.
log "PHASE 2b: new-volume provision/attach/write/delete on the post-upgrade operands"
kubectl apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: olmu-new, namespace: $ns}
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: kubusan-olm-test
  resources: {requests: {storage: 1Gi}}
EOF
kubectl -n "$ns" wait pvc/olmu-new --for=jsonpath='{.status.phase}'=Bound --timeout=180s \
  || fail "post-upgrade provision failed (olmu-new never Bound)"
kubectl apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata: {name: olmu-new-writer, namespace: $ns}
spec:
  containers:
  - name: w
    image: quay.io/fedora/fedora-minimal:43
    command: ["/bin/sh", "-c", "echo kubusan-olm-verify > /data/probe; sha256sum /data/probe > /data/probe.sha; sleep 3600"]
    volumeMounts: [{name: d, mountPath: /data}]
  volumes: [{name: d, persistentVolumeClaim: {claimName: olmu-new}}]
EOF
kubectl -n "$ns" wait pod/olmu-new-writer --for=condition=Ready --timeout=300s \
  || fail "post-upgrade attach failed (olmu-new-writer never Ready)"
# Pin the SERVING operand before trusting the write: the node the writer landed
# on must serve the volume through a csi-node-plugin running the post-upgrade
# image AND digest.
writer_node="$(kubectl -n "$ns" get pod olmu-new-writer -o jsonpath='{.spec.nodeName}')"
serving_plugin="$(kubectl -n "$ns" get pods -l app.kubernetes.io/name=kubusan \
  --field-selector "spec.nodeName=$writer_node" \
  -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.spec.containers[0].image}{"\n"}{end}' 2>/dev/null \
  | awk '/csi-node-plugin/{print $2; exit}')"
[ "$serving_plugin" = "$operand_image" ] || \
  fail "serving csi-node-plugin on $writer_node runs '$serving_plugin', not the post-upgrade '$operand_image'"
# #589 lesson, applied here too (issue #593): sample ONLY the serving pod's
# kubuSAN container - match containerStatuses by the operand image
# reference.  The pod-wide digest pool also contains the CSI sidecars, and
# alphabetically node-driver-registrar's digest came first, rejecting a
# correct post-upgrade fleet (live in run I).  An empty result no longer
# passes vacuously.
serving_digest="$(kubectl -n "$ns" get pods -l app.kubernetes.io/name=kubusan \
  --field-selector "spec.nodeName=$writer_node" \
  -o "jsonpath={range .items[*]}{range .status.containerStatuses[?(@.image=='$operand_image')]}{@.imageID}{\"\\n\"}{end}{end}" 2>/dev/null \
  | { grep -o 'sha256:[0-9a-f]*' || true; } | sort -u)"
if [ "$serving_digest" != "$operand_digest" ]; then
  fail "serving operand digest '${serving_digest:-<none>}' != post-upgrade digest $operand_digest"
fi
kubectl -n "$ns" exec olmu-new-writer -- cat /data/probe | grep -q 'kubusan-olm-verify' \
  || fail "post-upgrade write did not land on the new volume"
new_sha="$(kubectl -n "$ns" exec olmu-new-writer -- cat /data/probe.sha | awk '{print $1}')"
log "new volume written on the post-upgrade operand ($new_sha) - deleting"
kubectl -n "$ns" delete pod olmu-new-writer --wait=true >/dev/null 2>&1 || true
kubectl -n "$ns" delete pvc olmu-new --wait=true >/dev/null 2>&1 \
  || fail "post-upgrade delete failed (pvc olmu-new stuck)"
log "new volume provision/attach/write/delete OK"

# ================================================================ PHASE 3
# Negative control (opt-in, KSAN_OLM_NEGATIVE_CONTROL=1): prove the verifier
# FAILS when the CSV reports Succeeded but one node DaemonSet is pinned back to
# the previous image.  The comparison logic is proven offline in
# tests/lib/olm_verify_test.sh; this is the live execution.  It runs LAST so it
# can never disturb the data results above.
if [ "${KSAN_OLM_NEGATIVE_CONTROL:-0}" = 1 ]; then
  log "PHASE 3: negative control - pin a node DaemonSet to the previous image; verifier MUST fail"
  old_operand="${KSAN_OLM_OLD_IMAGE:-ghcr.io/kubusan-csi/kubusan:${prev_bundle##*:}}"
  log "forcing daemonset csi-node-plugin onto $old_operand"
  if olm_negative_control_stale_daemonset "$ns" csi-node-plugin "$old_operand" "$operand_image"; then
    log "negative control OK: the verifier rejected the stale DaemonSet"
  else
    fail "negative control FAILED: the verifier PASSED a DaemonSet stuck on $old_operand (verification not strict)"
  fi
fi

log "PASS: $prev_csv -> $head_csv"
log "  operand=$operand_image digest=${operand_digest:-<none>}; old volume intact; new volume OK on post-upgrade operands"
log "leaving resources in place; re-run with --teardown to remove them"
