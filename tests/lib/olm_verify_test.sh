#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Offline unit tests for tests/lib/olm-verify.sh (issue #563, TEST-06).
#
# No cluster: a fake `kubectl` on PATH serves small JSON fixtures and the
# comparison logic of the strict OLM verifier is exercised directly, exactly
# like tests/deployers/readiness_test.sh and tests/preflight/quorum_test.sh.
# This is the offline proof that the verifier is strict - it must REJECT a
# mismatched inventory (the negative-control comparison), not merely log it.
#
# Cases:
#   olm__bundle_field       : intended-value extraction from a fixture CSV and
#                             from the REAL committed bundle (no parser dep)
#   olm_verify_csv_target   : deployed CSV == candidate (0) / RELATED_IMAGE
#                             drift or old controller image (1)
#   olm_verify_operand_images: operands all on target (0) / one node DaemonSet
#                             on the previous image -> REJECTED (1, negative
#                             control) / no kubuSAN container -> vacuous (2)
#   olm_verify_operand_inventory: fully rolled out (0) / missing operand (1) /
#                             lagging observedGeneration (1)
#   olm_verify_operand_imageids: imageID digest resolved & equal (0) / one pod
#                             on the previous digest -> REJECTED (1)
#   olm_verify_subscription_source: installed from catalog (0) / wrong
#                             installedCSV (1) / wrong catalog ref (1)

set -o errexit -o nounset -o pipefail

# tests/run.sh sources every tests/lib/*.sh; stay inert when sourced.
[[ "${BASH_SOURCE[0]}" == "${0}" ]] || return 0

script_dir="$(dirname "$(realpath -e "$0")")"
tests_dir="${script_dir}/.."
repo_root="${tests_dir}/.."

# shellcheck source=/dev/null
source "${script_dir}/olm-verify.sh"

workdir="$(mktemp -d "${TMPDIR:-/tmp}/kubusan-olm-verify-test.XXXXXX")"
trap 'rm -rf "${workdir}"' EXIT
export FIXDIR="${workdir}/fixtures"
mkdir -p "${FIXDIR}" "${workdir}/bin"

# --- fake kubectl ---------------------------------------------------------
# Serves the fixture matching the resource being queried.  The scenario each
# case wants is selected by copying a fixture into the canonical name first.
fake_kubectl() {
    local a="$*"
    case "${a}" in
        *"get csv"*) cat "${FIXDIR}/csv.json" ;;
        *"get deployment,daemonset"*) cat "${FIXDIR}/inv.json" ;;
        *"get pods"*) cat "${FIXDIR}/pods.json" ;;
        *"subscription"*"jsonpath"*|*"subscription"*) cat "${FIXDIR}/installed_csv" ;;
        *)
            echo "fake kubectl: unexpected call: ${a}" >&2
            return 1
            ;;
    esac
}
printf '#!/bin/bash\nsource "%s/fake_lib.sh"\nfake_kubectl "$@"\n' "${workdir}" > "${workdir}/bin/kubectl"
chmod +x "${workdir}/bin/kubectl"
declare -f fake_kubectl > "${workdir}/fake_lib.sh"
export PATH="${workdir}/bin:${PATH}"

# --- bookkeeping ----------------------------------------------------------
pass_count=0
fail_count=0

expect_rc() { # <name> <want_rc> <cmd...>
    local name="$1" want="$2"
    shift 2
    local rc=0 out=""
    out="$("$@" 2>&1)" || rc=$?
    if [[ "${rc}" == "${want}" ]]; then
        pass_count=$(( pass_count + 1 ))
        printf 'PASS: %s (rc=%s)\n' "${name}" "${rc}"
    else
        fail_count=$(( fail_count + 1 ))
        printf 'FAIL: %s: got rc=%s want rc=%s\n  %s\n' "${name}" "${rc}" "${want}" "${out}"
    fi
}

# --- fixtures -------------------------------------------------------------
NEW="quay.io/x/kubusan:v0.9.9"
OLD="quay.io/x/kubusan:v0.9.8"
DIG_NEW="sha256:1111111111111111111111111111111111111111111111111111111111111111"
DIG_OLD="sha256:2222222222222222222222222222222222222222222222222222222222222222"

# candidate bundle (intended artifact), layout mirrors hack/generate_bundle.py
cat > "${FIXDIR}/bundle_good.yaml" <<EOF
apiVersion: operators.coreos.com/v1alpha1
kind: ClusterServiceVersion
metadata:
  name: kubusan-operator.v0.9.9
  namespace: placeholder
spec:
  version: 0.9.9
  replaces: kubusan-operator.v0.9.8
  relatedImages:
  - name: kubusan
    image: ${NEW}
  install:
    strategy: deployment
    spec:
      deployments:
      - name: cluster-controller-manager
        spec:
          template:
            spec:
              containers:
              - name: manager
                env:
                - name: KUBUSAN_GROUP
                  value: kubusan.io
                - name: RELATED_IMAGE_KUBUSAN
                  value: ${NEW}
                image: ${NEW}
      - name: csi-controller-plugin
        spec:
          template:
            spec:
              containers:
              - name: manager
                image: ${NEW}
EOF
# a pre-#551 bundle: no RELATED_IMAGE_KUBUSAN env on the manager container
awk '/- name: RELATED_IMAGE_KUBUSAN/{skip=1; next}
     skip && /value:/{skip=0; next}
     {print}' "${FIXDIR}/bundle_good.yaml" > "${FIXDIR}/bundle_noenv.yaml"

# deployed CSVs
csv_field() { # <related_env> <controller_image> -> emits csv json with status.catalog
    python3 -c '
import json, sys
env, img = sys.argv[1], sys.argv[2]
d = {
    "metadata": {"name": "kubusan-operator.v0.9.9"},
    "spec": {
        "version": "0.9.9",
        "replaces": "kubusan-operator.v0.9.8",
        "install": {"spec": {"deployments": [{
            "name": "cluster-controller-manager",
            "spec": {"template": {"spec": {"containers": [{
                "name": "manager",
                "image": img,
                "env": [{"name": "RELATED_IMAGE_KUBUSAN", "value": env}],
            }]}}},
        }]}},
    },
    "status": {
        "catalog": "kubusan-olm-upgrade",
        "catalogRef": {"name": "kubusan-olm-upgrade", "namespace": "openshift-marketplace"},
    },
}
print(json.dumps(d))
' "$1" "$2"
}

# inventory list fixtures. arg2 = image for csi-node-plugin's kubusan container
inv_fixture() { # <csi_node_image> <drop(name)|-> <lag(kind/name)|->
    local csi="$1" drop="$2" lag="$3"
    {
        echo '{"items":['
        # deployment cluster-controller-manager (good)
        echo '{"kind":"Deployment","metadata":{"name":"cluster-controller-manager","generation":3},"spec":{"replicas":2},"status":{"observedGeneration":3,"updatedReplicas":2,"readyReplicas":2,"availableReplicas":2}}'
        echo ','
        # deployment csi-controller-plugin (good)
        echo '{"kind":"Deployment","metadata":{"name":"csi-controller-plugin","generation":2},"spec":{"replicas":2},"status":{"observedGeneration":2,"updatedReplicas":2,"readyReplicas":2,"availableReplicas":2}}'
        echo ','
        # daemonset node-controller-manager (two kubusan containers, good)
        echo '{"kind":"DaemonSet","metadata":{"name":"node-controller-manager","generation":4},"spec":{"template":{"spec":{"containers":[{"name":"manager","image":"'"${NEW}"'"}]}}},"status":{"observedGeneration":4,"desiredNumberScheduled":2,"updatedNumberScheduled":2,"numberReady":2,"numberAvailable":2}}'
        echo ','
        # daemonset csi-node-plugin (image = $csi)
        echo '{"kind":"DaemonSet","metadata":{"name":"csi-node-plugin","generation":4},"spec":{"template":{"spec":{"containers":[{"name":"kubusan","image":"'"${csi}"'"},{"name":"node-driver-registrar","image":"registry.k8s.io/sig-storage/csi-node-driver-registrar:v2.8.0"}]}}},"status":{"observedGeneration":4,"desiredNumberScheduled":2,"updatedNumberScheduled":2,"numberReady":2,"numberAvailable":2}}'
        if [[ "${drop}" != "kubusan-lockd" ]]; then
            echo ','
            echo '{"kind":"DaemonSet","metadata":{"name":"kubusan-lockd","generation":1},"spec":{"template":{"spec":{"containers":[{"name":"lockd","image":"'"${NEW}"'"}]}}},"status":{"observedGeneration":1,"desiredNumberScheduled":2,"updatedNumberScheduled":2,"numberReady":2,"numberAvailable":2}}'
        fi
        # lag override: append a lagging replica of node-controller-manager
        if [[ -n "${lag}" && "${lag}" != "-" ]]; then
            echo ','
            echo '{"kind":"DaemonSet","metadata":{"name":"node-controller-manager","generation":9},"spec":{"template":{"spec":{"containers":[{"name":"manager","image":"'"${NEW}"'"}]}}},"status":{"observedGeneration":4,"desiredNumberScheduled":2,"updatedNumberScheduled":2,"numberReady":2,"numberAvailable":2}}'
        fi
        echo ']}'
    }
}

# pods fixtures. arg = imageID digest suffix state: good|bad
pods_fixture() { # <mode good|bad>
    local dig="$DIG_NEW"
    [[ "$1" == "bad" ]] && dig="$DIG_OLD"
    cat <<EOF
{"items":[
 {"metadata":{"name":"csi-node-plugin-n1","labels":{"app.kubernetes.io/name":"kubusan"}},"status":{"phase":"Running","containerStatuses":[{"name":"kubusan","image":"${NEW}","imageID":"quay.io/x/kubusan@${dig}"}]}},
 {"metadata":{"name":"node-controller-manager-n1","labels":{"app.kubernetes.io/name":"kubusan"}},"status":{"phase":"Running","containerStatuses":[{"name":"manager","image":"${NEW}","imageID":"quay.io/x/kubusan@${DIG_NEW}"}]}},
 {"metadata":{"name":"olmu-writer","labels":{}},"status":{"phase":"Running","containerStatuses":[{"name":"w","image":"quay.io/fedora/fedora-minimal:43","imageID":"quay.io/fedora/fedora-minimal@sha256:33"}]}}
]}
EOF
}

# --- case: olm__bundle_field on the fixture -------------------------------
expect_eq() { # <name> <expected> <actual>
    if [[ "$2" == "$3" ]]; then
        pass_count=$(( pass_count + 1 )); printf 'PASS: %s\n' "$1"
    else
        fail_count=$(( fail_count + 1 )); printf 'FAIL: %s: got %q want %q\n' "$1" "$3" "$2"
    fi
}
expect_eq "bundle_field csv_name"  "kubusan-operator.v0.9.9" "$(olm__bundle_field "${FIXDIR}/bundle_good.yaml" csv_name)"
expect_eq "bundle_field version"   "0.9.9"                    "$(olm__bundle_field "${FIXDIR}/bundle_good.yaml" version)"
expect_eq "bundle_field replaces"  "kubusan-operator.v0.9.8"  "$(olm__bundle_field "${FIXDIR}/bundle_good.yaml" replaces)"
expect_eq "bundle_field related_image" "${NEW}"              "$(olm__bundle_field "${FIXDIR}/bundle_good.yaml" related_image)"
expect_eq "bundle_field related_env"   "${NEW}"              "$(olm__bundle_field "${FIXDIR}/bundle_good.yaml" related_env)"
expect_eq "bundle_field related_env (pre-#551 bundle) empty" "" "$(olm__bundle_field "${FIXDIR}/bundle_noenv.yaml" related_env)"

# --- case: olm__bundle_field against the REAL committed bundle ------------
real_bundle="${repo_root}/bundle/manifests/kubusan-operator.clusterserviceversion.yaml"
if [[ -f "${real_bundle}" ]]; then
    rn="$(olm__bundle_field "${real_bundle}" csv_name)"
    rv="$(olm__bundle_field "${real_bundle}" version)"
    rr="$(olm__bundle_field "${real_bundle}" replaces)"
    rri="$(olm__bundle_field "${real_bundle}" related_image)"
    renv="$(olm__bundle_field "${real_bundle}" related_env)"
    if [[ "${rn}" =~ ^kubusan-operator\.v[0-9]+ && "${rv}" =~ ^[0-9]+ && "${rr}" =~ ^kubusan-operator\.v[0-9]+ && -n "${rri}" && -n "${renv}" ]]; then
        pass_count=$(( pass_count + 1 )); printf 'PASS: bundle_field parses the real committed bundle (%s, replaces %s)\n' "${rn}" "${rr}"
    else
        fail_count=$(( fail_count + 1 )); printf 'FAIL: bundle_field real bundle extraction: name=%q ver=%q repl=%q rel=%q env=%q\n' "${rn}" "${rv}" "${rr}" "${rri}" "${renv}"
    fi
    # since PR #575 the committed bundle carries the RELATED_IMAGE env and it
    # must equal the relatedImages entry (the shim-refusal condition).
    if [[ "${renv}" == "${rri}" ]]; then
        pass_count=$(( pass_count + 1 )); printf 'PASS: real bundle RELATED_IMAGE env == relatedImages (%s)\n' "${rri}"
    else
        fail_count=$(( fail_count + 1 )); printf 'FAIL: real bundle env (%q) != relatedImages (%q)\n' "${renv}" "${rri}"
    fi
else
    printf 'SKIP: committed bundle not present at %s\n' "${real_bundle}"
fi

# --- case: olm_verify_csv_target ------------------------------------------
csv_field "${NEW}" "${NEW}" > "${FIXDIR}/csv.json"
out="$(olm_verify_csv_target ns kubusan-operator.v0.9.9 "${FIXDIR}/bundle_good.yaml" 2>&1)" && rc=0 || rc=$?
if [[ "${rc}" == 0 && "${out}" == "${NEW}" ]]; then
    pass_count=$(( pass_count + 1 )); printf 'PASS: csv_target match -> 0, echoes intended operand ref\n'
else
    fail_count=$(( fail_count + 1 )); printf 'FAIL: csv_target match: rc=%s out=%q\n' "${rc}" "${out}"
fi

csv_field "${OLD}" "${OLD}" > "${FIXDIR}/csv.json"   # RELATED_IMAGE drift + old controller image
expect_rc "csv_target drift -> 1" 1 \
    olm_verify_csv_target ns kubusan-operator.v0.9.9 "${FIXDIR}/bundle_good.yaml"

# --- case: olm_verify_operand_images (incl. negative control) -------------
inv_fixture "${NEW}" "-" "-" > "${FIXDIR}/inv.json"
expect_rc "operand_images all-on-target -> 0" 0 olm_verify_operand_images ns "${NEW}"

# NEGATIVE CONTROL (offline proof of the #563 acceptance): one node DaemonSet
# (csi-node-plugin) still on the PREVIOUS image while the CSV would report
# Succeeded -> the verifier MUST reject (non-zero).
inv_fixture "${OLD}" "-" "-" > "${FIXDIR}/inv.json"
expect_rc "operand_images one DS on previous image -> 1 (NEGATIVE CONTROL)" 1 \
    olm_verify_operand_images ns "${NEW}"

# vacuous: no kubuSAN-repo container in the inventory at all
inv_fixture "ghcr.io/other/sidecar:v1" "kubusan-lockd" "-" > "${FIXDIR}/inv.json"
# also blank out the node CM + lockd kubusan images so nothing matches the repo
sed -i "s#${NEW}#ghcr.io/other/sidecar:v1#g" "${FIXDIR}/inv.json"
expect_rc "operand_images no kubuSAN container -> 2 (vacuous)" 2 \
    olm_verify_operand_images ns "${NEW}"

# --- case: olm_verify_operand_inventory -----------------------------------
inv_fixture "${NEW}" "-" "-" > "${FIXDIR}/inv.json"
expect_rc "inventory fully rolled out -> 0" 0 olm_verify_operand_inventory ns

inv_fixture "${NEW}" "kubusan-lockd" "-" > "${FIXDIR}/inv.json"
expect_rc "inventory missing operand -> 1" 1 olm_verify_operand_inventory ns

inv_fixture "${NEW}" "-" "daemonset/node-controller-manager" > "${FIXDIR}/inv.json"
expect_rc "inventory lagging observedGeneration -> 1" 1 olm_verify_operand_inventory ns

# --- case: olm_verify_operand_imageids ------------------------------------
pods_fixture good > "${FIXDIR}/pods.json"
expect_rc "imageids digest resolved & equal -> 0" 0 olm_verify_operand_imageids ns "${NEW}" "${DIG_NEW}"

pods_fixture bad > "${FIXDIR}/pods.json"   # one pod on the previous digest
expect_rc "imageids one pod on previous digest -> 1" 1 \
    olm_verify_operand_imageids ns "${NEW}" "${DIG_NEW}"

# --- case: olm_verify_subscription_source ---------------------------------
csv_field "${NEW}" "${NEW}" > "${FIXDIR}/csv.json"
printf 'kubusan-operator.v0.9.9' > "${FIXDIR}/installed_csv"
expect_rc "subscription_source installed-from-catalog -> 0" 0 \
    olm_verify_subscription_source ns kubusan-olm-upgrade openshift-marketplace kubusan-operator.v0.9.9

printf 'kubusan-operator.v0.9.8' > "${FIXDIR}/installed_csv"   # stale installedCSV
expect_rc "subscription_source wrong installedCSV -> 1" 1 \
    olm_verify_subscription_source ns kubusan-olm-upgrade openshift-marketplace kubusan-operator.v0.9.9

printf 'kubusan-operator.v0.9.9' > "${FIXDIR}/installed_csv"
# point the CSV's catalogRef at a different catalog
sed 's/kubusan-olm-upgrade/other-catalog/g' "${FIXDIR}/csv.json" > "${FIXDIR}/csv.json.tmp" && mv "${FIXDIR}/csv.json.tmp" "${FIXDIR}/csv.json"
expect_rc "subscription_source wrong catalog -> 1" 1 \
    olm_verify_subscription_source ns kubusan-olm-upgrade openshift-marketplace kubusan-operator.v0.9.9

# --- summary --------------------------------------------------------------
printf '\n%d passed, %d failed\n' "${pass_count}" "${fail_count}"
(( fail_count == 0 ))
