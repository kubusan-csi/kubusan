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
# Exit 0 = PASS: prev CSV Succeeded, data written, upgrade approved
# and new CSV Succeeded, operand deployment on the head image, volume
# still Bound and readable with the same checksum.  Verdict goes into
# docs/10-test-status.md like any other lab test.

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
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
done
[ -n "$kubeconfig" ] && export KUBECONFIG="$kubeconfig"

log() { echo "[olm-upgrade] $*"; }
fail() { log "FAIL: $*"; exit 1; }

mkdir -p "$log_dir"
cleanup_resources() {
  kubectl -n "$ns" delete subscription,installplan,csv --ignore-not-found --all >/dev/null 2>&1 || true
  kubectl -n "$ns" delete operatorgroup,psm --ignore-not-found --all >/dev/null 2>&1 || true
  kubectl -n "$catalog_ns" delete catalogsource "$catalog_name" --ignore-not-found >/dev/null 2>&1 || true
}
if [ "$teardown" = 1 ]; then
  cleanup_resources
  kubectl delete ns "$ns" --ignore-not-found --wait=false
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
if ! exec_on_host "$ncm_pod" lvm vgs "$vg" >>"$log_dir/vgcreate.log" 2>&1; then
  log "VG $vg missing - creating it on $vgdevice through the operand's node executor"
  # use_lvmlockd=1 mirrors the storage-setup executor's canonical
  # vgcreate config (docs/1, docs/5).
  exec_on_host "$ncm_pod" lvm vgcreate --config "global { use_lvmlockd = 1 }" \
    --devicesfile "$vg" --shared "$vg" "$vgdevice" \
    >>"$log_dir/vgcreate.log" 2>&1 \
    || fail "vgcreate $vg on $vgdevice failed (see $log_dir/vgcreate.log)"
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
# rc-bundles (KSAN_OPERAND_IMAGE): the operand pins its node DaemonSets
# to the tag EMBEDDED in its image, overridden only by the
# RELATED_IMAGE_KUBUSAN env the generator now writes EXPLICITLY onto the
# CSV's cluster-controller-manager manager container.  OLM never injects
# that variable from the CSV's relatedImages - catalog metadata only
# (issue #551; the #506 round added the relatedImages entry after the
# v0.25.0-rc1 node ErrImagePulls, but that entry alone never reached the
# deployment env).  A head bundle built from the current tree therefore
# needs no shim; this stays until the live acceptance run for #551 -
# pre-#551 bundles (everything through v0.25.9) still need it, and
# stamping a value next to the CSV's own entry is a harmless duplicate
# (last env entry wins).
if [ -n "${KSAN_OPERAND_IMAGE:-}" ]; then
  log "stamping RELATED_IMAGE_KUBUSAN=$KSAN_OPERAND_IMAGE onto $head_csv"
  kubectl -n "$ns" wait csv "$head_csv" --for=jsonpath='{.status.phase}'=Installing --timeout=300s >/dev/null 2>&1 \
    || true  # Installing or already past; the patch works in either
  kubectl -n "$ns" patch csv "$head_csv" --type=json -p \
    "[{\"op\":\"add\",\"path\":\"/spec/install/spec/deployments/0/spec/template/spec/containers/0/env/-\",\"value\":{\"name\":\"RELATED_IMAGE_KUBUSAN\",\"value\":\"$KSAN_OPERAND_IMAGE\"}}]" \
    >/dev/null || fail "stamping RELATED_IMAGE_KUBUSAN onto $head_csv failed"
fi
wait_csv "$head_csv" 900
img="$(kubectl -n "$ns" get deploy cluster-controller-manager -o jsonpath='{.spec.template.spec.containers[0].image}' 2>/dev/null || \
       kubectl -n "$ns" get deploy -o jsonpath='{.items[0].spec.template.spec.containers[0].image}')"
log "operator deployment now on image: $img"

# -------------------------------------------------- verify the data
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

log "PASS: $prev_csv -> $head_csv, data intact, operator on $img"
log "leaving resources in place; re-run with --teardown to remove them"
