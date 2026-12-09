#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# OLM upgrade story (issue #226): prove the released upgrade chain on
# a live OpenShift cluster.  Installs the FROM release from a
# single-version catalog (the docs/1 Step 1A flow), rebuilds the index
# so it carries FROM and TO, repoints the CatalogSource and lets OLM
# step across via the released spec.replaces edge (release.sh
# --replaces, PR #240).  Asserts the CSV flip, the operator + operand
# image convergence and a provisioning smoke on the way.  Prints
# UPGRADE-VN PASSED on success.
#
# Usage:
#   upgrade-vn-external.sh --from v0.17.2 --to v0.17.3 [options]
#     --registry HOST[/NS]  pushable registry for the catalog index
#                           (default: the cluster's internal registry
#                           default-route, namespace kubusan-catalog)
#     --namespace NS        driver namespace (default kubusan-system)
#     --container-cli "CMD" container CLI prefix (default "podman";
#                           pass "sudo podman" where rootless is broken)
#     --push-opts "OPTS"    extra flags for index pushes (e.g.
#                           "--tls-verify=false" for an internal registry
#                           without a trusted cert)
#     --vg VG               volume group for the script-owned smoke
#                           storage class (default kubusan-vg, the
#                           docs/1 worked example)
#     --predecessors A,B    bundle versions completing the replaces
#                           chain in both indexes (required when FROM
#                           or its ancestors carry spec.replaces:
#                           releases from v0.17.3 up do)
#
# Prerequisites: logged-in oc (cluster-admin), opm in PATH (the
# docs/1 pin v1.74.0), both bundle tags live on quay.io, and the VG
# behind the storage classes already shared per docs/1.  The push
# registry must be logged in for the container CLI - for the
# cluster-internal registry: <cli> login -u kube -p "$(oc whoami -t)"
# <route>; where the CLI runs under sudo (rootless broken), pass its
# --authfile through --push-opts as well, because sudo drops the
# REGISTRY_AUTH_FILE environment.  The script
# TEARS DOWN any existing KubuSAN operator/operand workloads in the
# namespace (volumes, PVCs and the VG itself are never touched) and
# leaves the cluster on the TO release.

set -o errexit -o pipefail -o nounset

from="" to="" registry="" namespace="kubusan-system" vg="kubusan-vg"
predecessors=""
read -r -a container_cli <<< "${CONTAINER_CLI:-podman}"
push_opts="${PUSH_OPTS:-}"
catalog_ns="${CATALOG_NS:-openshift-marketplace}"
catalog_name="kubusan-catalog"

fail() { echo "UPGRADE-VN FAILED: $*" >&2; exit 1; }
note() { echo "=== $*"; }

while test $# -gt 0; do
	case "$1" in
	--from) test $# -ge 2 || fail "--from needs a value"; from="$2"; shift 2 ;;
	--to) test $# -ge 2 || fail "--to needs a value"; to="$2"; shift 2 ;;
	--registry) test $# -ge 2 || fail "--registry needs a value"; registry="$2"; shift 2 ;;
	--namespace) test $# -ge 2 || fail "--namespace needs a value"; namespace="$2"; shift 2 ;;
	--vg) test $# -ge 2 || fail "--vg needs a value"; vg="$2"; shift 2 ;;
	--predecessors) test $# -ge 2 || fail "--predecessors needs a value"; predecessors="$2"; shift 2 ;;
	--container-cli) test $# -ge 2 || fail "--container-cli needs a value"; read -r -a container_cli <<< "$2"; shift 2 ;;
	--push-opts) test $# -ge 2 || fail "--push-opts needs a value"; push_opts="$2"; shift 2 ;;
	*) fail "unknown argument: $1 (see the header)" ;;
	esac
done

test -n "${from}" && test -n "${to}" ||
	fail "both --from vX.Y.Z and --to vX.Y.Z are required"

command -v oc >/dev/null || fail "oc not in PATH"
command -v opm >/dev/null || fail "opm not in PATH (docs/1 Step 1A installs v1.74.0)"
command -v python3 >/dev/null || fail "python3 not in PATH"
oc whoami >/dev/null 2>&1 || fail "not logged in (oc login first)"
"${container_cli[@]}" version >/dev/null 2>&1 || fail "container CLI '${container_cli[*]}' not usable"

# --- 0) registry for the catalog index ---------------------------------
if test -z "${registry}"; then
	route_host="$( oc get route default-route -n openshift-image-registry \
		-o jsonpath='{.spec.host}' 2>/dev/null || true )"
	test -n "${route_host}" ||
		fail "no default-route on openshift-image-registry; pass --registry"
	oc new-project kubusan-catalog >/dev/null 2>&1 || true
	oc policy add-role-to-group system:image-puller \
		"system:serviceaccounts:${catalog_ns}" -n kubusan-catalog >/dev/null ||
		fail "cannot grant the catalog namespace pull access on kubusan-catalog"
	registry="${route_host}/kubusan-catalog"
fi
note "catalog index registry: ${registry}"

# --- helpers -------------------------------------------------------------
resolve_bundle() { # $1 = version tag -> echoes repo@sha256:...
	local tag="quay.io/kubusan-csi/kubusan-operator-bundle:$1"
	"${container_cli[@]}" pull "${tag}" >/dev/null 2>&1 ||
		fail "cannot pull ${tag}"
	local digest
	digest="$("${container_cli[@]}" inspect "${tag}" --format '{{.Digest}}')"
	test -n "${digest}" || fail "no digest for ${tag}"
	echo "quay.io/kubusan-csi/kubusan-operator-bundle@${digest}"
}

# A release cut with 'release.sh --replaces' carries a chain edge to
# its predecessor, and an index must resolve EVERY edge completely:
# opm index add rejects a dangling replaces by default, and with
# --permissive it builds but silently drops the bundle from the
# channel - OLM then reports "no operators found" (both verified live
# on the v0.17.3 -> v0.17.4 run, 2026-12-10).  So both indexes carry
# --predecessors: every chained ancestor down to the first release
# without spec.replaces.
chain=""
if test -n "${predecessors}"; then
	IFS=',' read -r -a preds <<< "${predecessors}"
	for p in "${preds[@]}"; do
		chain="$(resolve_bundle "${p}"),${chain}"
	done
fi

build_index() { # $1 = comma-joined bundle refs, $2 = index image,
                # $3 = extra opm flags (optional, e.g. --permissive)
	# opm writes its temp dirs and index.Dockerfile into the CWD and
	# cleans up only on a normal exit: generate in a scratch directory
	# (which is also the docker build context opm's COPY expects),
	# never in the caller's tree.
	local build_dir
	build_dir="$(mktemp -d)"
	# shellcheck disable=SC2064  # expand build_dir now, not at trap time
	trap 'rm -rf "${build_dir}"' RETURN
	# shellcheck disable=SC2086  # $3 is an intentional word list
	(cd "${build_dir}" && opm index add --bundles "$1" --generate \
		${3:-} >/dev/null) ||
		fail "opm index add failed (see opm output above)"
	sed -i 's|^FROM .*|FROM quay.io/operator-framework/opm:v1.74.0|' \
		"${build_dir}/index.Dockerfile"
	(cd "${build_dir}" && "${container_cli[@]}" build -t "$2" -f index.Dockerfile . 		>/dev/null) ||
		fail "index image build failed"
	# shellcheck disable=SC2086  # push_opts is an intentional word list
	"${container_cli[@]}" push ${push_opts} "$2" >/dev/null ||
		fail "index push failed (${push_opts:-no extra opts}; try --push-opts --tls-verify=false)"
}

apply_catalog() { # $1 = index image
	oc -n "${catalog_ns}" delete catalogsource "${catalog_name}" \
		--ignore-not-found --wait=true >/dev/null
	oc apply -f - <<EOF
apiVersion: operators.coreos.com/v1alpha1
kind: CatalogSource
metadata:
  name: ${catalog_name}
  namespace: ${catalog_ns}
spec:
  displayName: KubuSAN (upgrade test)
  publisher: kubusan-csi
  sourceType: grpc
  image: $1
EOF
	oc -n "${catalog_ns}" wait catalogsource/"${catalog_name}" \
		--for=jsonpath='{.status.connectionState.lastObservedState}'=READY --timeout=300s >/dev/null ||
		fail "catalogsource never became READY: $1"
}

wait_csv() { # $1 = CSV name, $2 = timeout seconds
	local deadline phase
	deadline=$(( $(date +%s) + $2 ))
	while true; do
		phase="$( oc -n "${namespace}" get clusterserviceversions.operators.coreos.com "$1" \
			-o jsonpath='{.status.phase}' 2>/dev/null || true )"
		test "${phase}" = "Succeeded" && return 0
		test "${phase}" = "Failed" && fail "CSV $1 entered Failed"
		test "$(date +%s)" -lt "${deadline}" ||
			fail "CSV $1 not Succeeded within $2s (phase: ${phase:-missing})"
		sleep 10
	done
}

sub_installed() {
	oc -n "${namespace}" get subscriptions.operators.coreos.com kubusan-csi \
		-o jsonpath='{.status.installedCSV}' 2>/dev/null || true
}

operand_image() { # the node plugin's driver container image
	oc -n "${namespace}" get daemonset csi-node-plugin -o \
		jsonpath='{.spec.template.spec.containers[0].image}' 2>/dev/null || true
}

# --- 1) clean slate -------------------------------------------------------
note "tearing down any existing KubuSAN install in ${namespace} (data untouched)"
# Group-qualified everywhere: ACM clusters carry a second
# subscriptions CRD (apps.open-cluster-management.io) that shadows the
# short form.  Names kubusan-csi and kubusan-operator by hand plus a
# package-label sweep, because an operator-era subscription under any
# other name would leave OLM with two subscriptions for one package
# (ambiguous resolution, CSV never created).
oc -n "${namespace}" delete subscriptions.operators.coreos.com \
	kubusan-csi kubusan-operator --ignore-not-found >/dev/null
oc -n "${namespace}" delete subscriptions.operators.coreos.com \
	-l "operators.coreos.com/kubusan-csi.${namespace}" --ignore-not-found >/dev/null
# stale InstallPlans for the package (RequiresApproval leftovers)
oc -n "${namespace}" delete installplans.operators.coreos.com \
	-l "operators.coreos.com/kubusan-csi.${namespace}" --ignore-not-found >/dev/null
csvs="$( oc -n "${namespace}" get csv -o name 2>/dev/null | grep 'kubusan-operator\.' || true )"
if test -n "${csvs}"; then
	# shellcheck disable=SC2086  # one object name per line, word-split wanted
	oc -n "${namespace}" delete ${csvs} --ignore-not-found >/dev/null
fi
# OLM-owned or kustomize-era workloads: the operator labels everything
# app.kubernetes.io/name=kubusan, so one selector covers both shapes.
# PVCs, Pods and the VG itself are deliberately never touched.
oc -n "${namespace}" delete deployment,daemonset,service,configmap,serviceaccount \
	-l app.kubernetes.io/name=kubusan --ignore-not-found >/dev/null
oc delete csidriver kubusan.io --ignore-not-found >/dev/null
vscs="$( oc get volumesnapshotclass -o name 2>/dev/null | grep 'kubusan' || true )"
if test -n "${vscs}"; then
	# shellcheck disable=SC2086
	oc delete ${vscs} --ignore-not-found >/dev/null
fi
# StorageClasses are administrator-owned (docs/1 Step 3 is handwork by
# design - the operator owns CSIDriver/VolumeSnapshotClass but never a
# StorageClass), so this teardown NEVER deletes one: an administrator's
# classes must survive a test run untouched.  The smoke below brings
# its own script-owned class instead.

# --- 2) fresh install of FROM (single-version catalog, docs/1 flow) ------
bundle_from="$( resolve_bundle "${from}" )"
note "installing ${from} from a single-version index (${bundle_from})"
index_from="${registry}/kubusan-catalog-index:${from}-upgradetest"
build_index "${chain}${bundle_from}" "${index_from}"
apply_catalog "${index_from}"

oc create namespace "${namespace}" --dry-run=client -o yaml | oc apply -f - >/dev/null
oc apply -f - <<EOF
apiVersion: operators.coreos.com/v1
kind: OperatorGroup
metadata:
  name: kubusan-operator-group
  namespace: ${namespace}
spec:
  targetNamespaces:
    - ${namespace}
---
apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: kubusan-csi
  namespace: ${namespace}
spec:
  channel: stable
  name: kubusan-csi
  source: ${catalog_name}
  sourceNamespace: ${catalog_ns}
  startingCSV: kubusan-operator.${from}
  installPlanApproval: Automatic
EOF
wait_csv "kubusan-operator.${from}" 420
test "$( sub_installed )" = "kubusan-operator.${from}" ||
	fail "subscription did not install kubusan-operator.${from}"
oc -n "${namespace}" wait --for=condition=Ready pod \
	-l app.kubernetes.io/name=kubusan --timeout=300s >/dev/null ||
	fail "no Ready kubusan pod after installing ${from}"

# the installed operand image really is FROM before the step
case "$( operand_image )" in
*":${from}") : ;;
*) fail "node operand image before the upgrade is not ${from}: $( operand_image )" ;;
esac
note "${from} installed (CSV Succeeded, operand on ${from})"

# --- 3) upgrade: both bundles in the index, OLM steps across --------------
bundle_to="$( resolve_bundle "${to}" )"
note "rebuilding the index with ${from}+${to} and repointing the catalog"
index_to="${registry}/kubusan-catalog-index:${to}-upgradetest"
build_index "${chain}${bundle_from},${bundle_to}" "${index_to}"
apply_catalog "${index_to}"

# installPlanApproval Automatic: the upgrade plan approves itself
deadline=$(( $(date +%s) + 300 ))
while test "$( sub_installed )" != "kubusan-operator.${to}"; do
	test "$(date +%s)" -lt "${deadline}" ||
		fail "subscription stuck on $( sub_installed ), never moved to kubusan-operator.${to}"
	sleep 10
done
wait_csv "kubusan-operator.${to}" 420
note "CSV stepped to kubusan-operator.${to}"

# --- 4) convergence + smoke ----------------------------------------------
# marked operands move toward the new embedded spec within one pass
# (<= 60 s per docs/5); poll 180 s to also catch the paced lockd roll.
deadline=$(( $(date +%s) + 180 ))
while true; do
	case "$( operand_image )" in *":${to}") break ;; esac
	test "$(date +%s)" -lt "${deadline}" ||
		fail "node operand never moved to ${to} (still $( operand_image ))"
	sleep 10
done
op_image="$( oc -n "${namespace}" get deployment cluster-controller-manager -o \
	jsonpath='{.spec.template.spec.containers[0].image}' 2>/dev/null || true )"
case "${op_image}" in
*":${to}") note "operator deployment converged to ${to}" ;;
*) fail "operator deployment did not converge to ${to}: ${op_image:-missing}" ;;
esac

note "provisioning smoke on ${to}"
oc create namespace kubusan-upgrade-test >/dev/null 2>&1 || true
oc apply -f - <<EOF
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: kubusan-upgradetest
provisioner: kubusan.io
parameters:
  lvmVolumeGroup: ${vg}
allowVolumeExpansion: true
EOF
oc -n kubusan-upgrade-test apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: upg-smoke
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: kubusan-upgradetest
  resources:
    requests:
      storage: 16Mi
EOF
deadline=$(( $(date +%s) + 120 ))
while true; do
	phase="$( oc -n kubusan-upgrade-test get pvc upg-smoke \
		-o jsonpath='{.status.phase}' 2>/dev/null || true )"
	test "${phase}" = "Bound" && break
	test "$(date +%s)" -lt "${deadline}" ||
		fail "smoke PVC not Bound within 120s (phase: ${phase:-none})"
	sleep 5
done
oc delete namespace kubusan-upgrade-test --wait=false >/dev/null
oc delete storageclass kubusan-upgradetest --ignore-not-found >/dev/null

echo "UPGRADE-VN PASSED (${from} -> ${to})"
