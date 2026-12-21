# shellcheck shell=bash
# SPDX-License-Identifier: Apache-2.0
#
# Strict post-upgrade OLM verification helpers (issue #563, TEST-06).
#
# Background: tests/olm-upgrade.sh verified an OLM upgrade only by
# LOGGING the operator image (never asserting it equalled the intended
# target), never checking operand DaemonSet/Pod revisions, and reading a
# data checksum that can succeed while OLD operands still serve the
# volume.  This library turns "log it" into "assert it": the deployed
# CSV, the controller image, the complete operand inventory, pod
# generations and runtime image IDs are compared against the intended
# CANDIDATE artifact (the bundle CSV on disk) BEFORE any data is read.
#
# The logic is deliberately split from tests/olm-upgrade.sh and kept
# source-safe (function definitions and idempotent default assignments
# ONLY - no top-level side effects), because tests/run.sh sources every
# tests/lib/*.sh.  That makes the comparison logic offline-testable
# against a fake `kubectl` on PATH and small JSON/YAML fixtures
# (tests/lib/olm_verify_test.sh) - no cluster needed.
#
# All functions shell out to `kubectl ... -o json` and parse with the
# python3 standard library (json); no third-party module and no PyYAML.
# Return-code contract for the olm_verify_* functions:
#   0  the deployed state matches the intended artifact
#   1  a mismatch (the run MUST fail; this is the negative-control path)
#   2  structural error: a fixture/object was missing or the check was
#      vacuous (e.g. no operand container was found to compare)
# On failure the offending objects are printed to stdout so the live log
# shows exactly which workload was stale.

# ---------------------------------------------------------------------------
# Canonical operand inventory.
#
# The intended post-upgrade workload set, derived from the embedded operand
# manifests (internal/operator/operands/manifests.yaml: the three node
# DaemonSets) plus the two controller Deployments that the candidate CSV's
# install strategy ships.  A new operand shipped by a future release must be
# added here (or via KSAN_OLM_OPERAND_WORKLOADS) or the inventory check will
# not cover it - the list is an explicit contract, not a discovery guess.
# Overridable so the selftest and unusual lab layouts can pin a subset.
: "${KSAN_OLM_OPERAND_WORKLOADS:=deployment/cluster-controller-manager deployment/csi-controller-plugin daemonset/node-controller-manager daemonset/csi-node-plugin daemonset/kubusan-lockd}"

# ---------------------------------------------------------------------------
# olm__bundle_field <bundle_csv_yaml> <field>
#
# Extract one intended value from the candidate bundle's ClusterServiceVersion
# YAML using awk (no YAML parser dependency).  Fields:
#   csv_name        metadata.name (kubusan-operator.vX)
#   version         spec.version
#   replaces        spec.replaces (empty if absent)
#   related_image   relatedImages[] entry named "kubusan" -> image
#   related_env     the RELATED_IMAGE_KUBUSAN env value on the
#                   cluster-controller-manager manager container (empty if the
#                   bundle predates #551 and omits it)
# The bundle is generated with a stable layout (see hack/generate_bundle.py),
# so the targeted awk anchors match; the selftest exercises this against both
# small fixtures and the real committed bundle.
olm__bundle_field() {
  local f="$1" field="$2"
  [ -f "$f" ] || return 2
  case "$field" in
    csv_name)
      awk '/^  name: kubusan-operator\./{print $2; exit}' "$f"
      ;;
    version)
      awk '/^  version: /{print $2; exit}' "$f"
      ;;
    replaces)
      awk '/^  replaces: /{print $2; exit}' "$f"
      ;;
    related_image)
      awk '
        /^  relatedImages:/{g=1; next}
        g && /^  - name: kubusan$/{h=1; next}
        h && /^    image: /{print $2; exit}' "$f"
      ;;
    related_env)
      awk '
        /^[[:space:]]*- name: RELATED_IMAGE_KUBUSAN$/{h=1; next}
        h && /^[[:space:]]*value: /{print $2; exit}' "$f"
      ;;
    *)
      return 2
      ;;
  esac
}

# ---------------------------------------------------------------------------
# olm_verify_csv_target <ns> <deployed_csv_name> <bundle_csv_file>
#
# Assert the DEPLOYED CSV equals the intended CANDIDATE artifact:
#   * metadata.name, spec.version and spec.replaces match the bundle
#   * the cluster-controller-manager manager container carries a
#     RELATED_IMAGE_KUBUSAN env equal to the bundle's RELATED_IMAGE_KUBUSAN
#     (and, when the bundle ships relatedImages, the manager image equals the
#     relatedImages kubusan entry - so what OLM runs is what the catalog
#     advertised, the #551/#506 lesson).
# Emits the deployed RELATED_IMAGE_KUBUSAN value on stdout when the check
# passes (the caller uses it as the intended operand reference).  This is the
# FIRST strict assertion after the upgrade lands and before any data read.
olm_verify_csv_target() {
  local ns="$1" csv="$2" bundle="$3"
  local exp_name exp_ver exp_repl exp_related exp_env
  exp_name="$(olm__bundle_field "$bundle" csv_name)"
  exp_ver="$(olm__bundle_field "$bundle" version)"
  exp_repl="$(olm__bundle_field "$bundle" replaces)"
  exp_related="$(olm__bundle_field "$bundle" related_image)"
  exp_env="$(olm__bundle_field "$bundle" related_env)"
  if [ -z "$exp_name" ]; then
    echo "olm-verify csv: cannot parse expected csv_name from $bundle" >&2
    return 2
  fi
  kubectl -n "$ns" get csv "$csv" -o json |
    OLMS_CSV_NAME="$exp_name" \
    OLMS_CSV_VERSION="$exp_ver" \
    OLMS_CSV_REPLACES="$exp_repl" \
    OLMS_CSV_RELATED="$exp_related" \
    OLMS_CSV_ENV="$exp_env" \
    python3 -c '
import json, os, sys
d = json.load(sys.stdin)
name = os.environ["OLMS_CSV_NAME"]
ver = os.environ["OLMS_CSV_VERSION"]
repl = os.environ["OLMS_CSV_REPLACES"]
related = os.environ["OLMS_CSV_RELATED"]
env = os.environ["OLMS_CSV_ENV"]
md = d.get("metadata", {})
spec = d.get("spec", {})
errs = []
if md.get("name") != name:
    errs.append("csv name %r != expected %r" % (md.get("name"), name))
if str(spec.get("version")) != ver:
    errs.append("csv version %r != expected %r" % (spec.get("version"), ver))
if (spec.get("replaces") or "") != repl:
    errs.append("csv replaces %r != expected %r" % (spec.get("replaces"), repl))
dep_val = None
mgr_img = None
for dep in spec.get("install", {}).get("spec", {}).get("deployments", []):
    if dep.get("name") != "cluster-controller-manager":
        continue
    for c in dep.get("spec", {}).get("template", {}).get("spec", {}).get("containers", []):
        if c.get("name") != "manager":
            continue
        mgr_img = c.get("image")
        for e in c.get("env", []):
            if e.get("name") == "RELATED_IMAGE_KUBUSAN":
                dep_val = e.get("value")
if env and dep_val is None:
    errs.append("deployed CSV manager container is missing the RELATED_IMAGE_KUBUSAN env")
if env and dep_val != env:
    errs.append("deployed RELATED_IMAGE_KUBUSAN %r != bundle %r" % (dep_val, env))
if mgr_img and related and mgr_img != related:
    errs.append("controller image %r != relatedImages kubusan %r" % (mgr_img, related))
if errs:
    sys.stderr.write("olm-verify csv: FAIL\n")
    for e in errs:
        sys.stderr.write("  - %s\n" % e)
    sys.exit(1)
# success: echo the intended operand reference (deployed == bundle) on stdout
print(dep_val or related or "")
sys.exit(0)
'
}

# ---------------------------------------------------------------------------
# olm_verify_operand_images <ns> <expected_operand_image> [workload ...]
#
# Every kubuSAN container (containers AND initContainers) of the operand
# deployments/daemonsets must run EXACTLY the intended resolved reference.
# Sidecar images (csi-provisioner, registrar, livenessprobe, ...) carry a
# different repository and are intentionally ignored; the repo of the
# expected reference is used to select the kubuSAN containers, so an operand
# stuck on a PREVIOUS tag (same repo, different tag/digest) is a mismatch.
# A run where NO kubuSAN container was found is a structural error (2), not
# a silent pass - that guards against an empty/renamed operand set.
olm_verify_operand_images() {
  local ns="$1" expected="$2"
  shift 2
  local workloads="${*:-$KSAN_OLM_OPERAND_WORKLOADS}"
  [ -n "$expected" ] || { echo "olm-verify images: no expected operand image" >&2; return 2; }
  kubectl -n "$ns" get deployment,daemonset -o json |
    OLMS_EXPECT="$expected" \
    OLMS_WORKLOADS="$workloads" \
    python3 -c '
import json, os, sys
expected = os.environ["OLMS_EXPECT"]
selected = set(os.environ["OLMS_WORKLOADS"].split())
def repo(img):
    base = img.split("@", 1)[0]
    tail = base.rsplit(":", 1)[-1]
    return base if "/" in tail else base.rsplit(":", 1)[0]
er = repo(expected)
d = json.load(sys.stdin)
found = 0
stale = []
for it in d.get("items", []):
    kind = (it.get("kind") or "").lower()
    key = "%s/%s" % (kind, it.get("metadata", {}).get("name"))
    if selected and key not in selected:
        continue
    pspec = it.get("spec", {}).get("template", {}).get("spec", {})
    cs = pspec.get("containers", []) + pspec.get("initContainers", [])
    for c in cs:
        im = c.get("image", "")
        if repo(im) != er:
            continue
        found += 1
        if im != expected:
            stale.append("%s/%s=%s" % (key, c.get("name"), im))
if found == 0:
    sys.stderr.write("olm-verify images: NO kubuSAN container found to compare (vacuous)\n")
    sys.exit(2)
if stale:
    sys.stderr.write("olm-verify images: operands NOT on %s:\n" % expected)
    for s in stale:
        sys.stderr.write("  - %s\n" % s)
    sys.exit(1)
print("olm-verify images: OK (%d kubuSAN containers on %s)" % (found, expected))
'
}

# ---------------------------------------------------------------------------
# olm_verify_operand_inventory <ns> [workload ...]
#
# The expected identity list (default KSAN_OLM_OPERAND_WORKLOADS) must each
# EXIST with status.observedGeneration >= metadata.generation and full
# readiness: Deployments fully rolled out (updated==ready==available==
# replicas, none unavailable); DaemonSets with desiredNumberScheduled>0 fully
# rolled out (updated==ready==available==desired, none unavailable).  This is
# the "pod generations / revisions" check the issue demands: an operand the
# operator has not reconciled, or a DaemonSet with a lagging node, fails.
olm_verify_operand_inventory() {
  local ns="$1"
  shift
  local workloads="${*:-$KSAN_OLM_OPERAND_WORKLOADS}"
  kubectl -n "$ns" get deployment,daemonset -o json |
    OLMS_WORKLOADS="$workloads" \
    python3 -c '
import json, os, sys
selected = os.environ["OLMS_WORKLOADS"].split()
d = json.load(sys.stdin)
by = {}
for it in d.get("items", []):
    kind = (it.get("kind") or "").lower()
    by["%s/%s" % (kind, it.get("metadata", {}).get("name"))] = it
errs = []
for key in selected:
    it = by.get(key)
    if it is None:
        errs.append("missing %s" % key)
        continue
    md = it.get("metadata", {})
    gen = md.get("generation", 0) or 0
    st = it.get("status", {})
    og = st.get("observedGeneration", 0) or 0
    if og < gen:
        errs.append("%s: observedGeneration %s < generation %s (operator not reconciled)" % (key, og, gen))
    kind = (it.get("kind") or "").lower()
    if kind == "deployment":
        want = it.get("spec", {}).get("replicas", 1) or 0
        upd = st.get("updatedReplicas", 0) or 0
        rdy = st.get("readyReplicas", 0) or 0
        av = st.get("availableReplicas", 0) or 0
        una = st.get("unavailableReplicas", 0) or 0
        if upd != want or rdy != want or av < want or una > 0:
            errs.append("%s: not fully rolled out (replicas=%s updated=%s ready=%s available=%s unavailable=%s)" % (key, want, upd, rdy, av, una))
    elif kind == "daemonset":
        des = st.get("desiredNumberScheduled", 0) or 0
        if des <= 0:
            errs.append("%s: desiredNumberScheduled %s (expected > 0)" % (key, des))
            continue
        upd = st.get("updatedNumberScheduled", 0) or 0
        rdy = st.get("numberReady", 0) or 0
        av = st.get("numberAvailable", 0) or 0
        una = st.get("numberUnavailable", 0) or 0
        if upd != des or rdy != des or av < des or una > 0:
            errs.append("%s: not fully rolled out (desired=%s updated=%s ready=%s available=%s unavailable=%s)" % (key, des, upd, rdy, av, una))
if errs:
    sys.stderr.write("olm-verify inventory: FAIL\n")
    for e in errs:
        sys.stderr.write("  - %s\n" % e)
    sys.exit(1)
print("olm-verify inventory: OK (%d workloads reconciled and ready)" % len(selected))
'
}

# ---------------------------------------------------------------------------
# olm_verify_operand_imageids <ns> <expected_operand_image> [expected_digest]
#
# The runtime proof: every RUNNING operand Pod container whose image is in
# the kubuSAN repo must have a containerStatuses[].imageID resolved to a
# @sha256 digest, and (when expected_digest is given) to that exact digest.
# imageID - not image - is what the node actually pulled, so a tag that still
# points at a cached OLD image is caught here.  Run once the roll-out has
# completed; a pod still terminating is ignored, a pod with no kubuSAN
# container found is a vacuous structural error (2).
olm_verify_operand_imageids() {
  local ns="$1" expected="$2" digest="${3:-}"
  [ -n "$expected" ] || { echo "olm-verify imageids: no expected operand image" >&2; return 2; }
  kubectl -n "$ns" get pods -o json |
    OLMS_EXPECT="$expected" \
    OLMS_DIGEST="$digest" \
    python3 -c '
import json, os, sys
expected = os.environ["OLMS_EXPECT"]
digest = os.environ["OLMS_DIGEST"]
def repo(img):
    base = img.split("@", 1)[0]
    tail = base.rsplit(":", 1)[-1]
    return base if "/" in tail else base.rsplit(":", 1)[0]
er = repo(expected)
d = json.load(sys.stdin)
errs = []
seen = set()
n = 0
for p in d.get("items", []):
    md = p.get("metadata", {})
    labels = md.get("labels", {})
    if labels.get("app.kubernetes.io/name") != "kubusan":
        continue
    if p.get("status", {}).get("phase") != "Running":
        continue
    for cs in p.get("status", {}).get("containerStatuses", []):
        im = cs.get("image", "")
        iid = cs.get("imageID", "")
        if repo(im) != er:
            continue
        n += 1
        if "@sha256:" not in iid:
            errs.append("%s/%s: imageID not digest-resolved: %s" % (md.get("name"), cs.get("name"), iid))
            continue
        rid = iid.split("@", 1)[-1]
        seen.add(rid)
        if digest and rid != digest:
            errs.append("%s/%s: imageID digest %s != expected %s" % (md.get("name"), cs.get("name"), rid, digest))
if n == 0:
    sys.stderr.write("olm-verify imageids: NO running kubuSAN container found (vacuous)\n")
    sys.exit(2)
if errs:
    sys.stderr.write("olm-verify imageids: FAIL\n")
    for e in errs:
        sys.stderr.write("  - %s\n" % e)
    sys.exit(1)
print("olm-verify imageids: OK (%d containers, %d distinct digest(s))" % (n, len(seen)))
'
}

# ---------------------------------------------------------------------------
# olm_verify_subscription_source <ns> <catalog_name> <catalog_ns> <head_csv>
#
# Assert the subscription actually installed the head CSV FROM the configured
# catalog: Subscription.status.installedCSV == head_csv AND the deployed CSV's
# status catalog/source point at catalog_name/catalog_ns.  With digest pinning
# this ties the running operator to the exact catalog graph edge (the lab
# catalog is semver-mode with a two-bundle chain and cannot by itself prove
# the documented OperatorHub graph - #563).
olm_verify_subscription_source() {
  local ns="$1" catalog="$2" catalog_ns="$3" head_csv="$4"
  local installed
  installed="$(kubectl -n "$ns" get subscription.operators.coreos.com kubusan -o jsonpath='{.status.installedCSV}' 2>/dev/null || true)"
  if [ "$installed" != "$head_csv" ]; then
    echo "olm-verify source: subscription installedCSV '${installed:-<none>}' != expected '${head_csv}'" >&2
    return 1
  fi
  kubectl -n "$ns" get csv "$head_csv" -o json |
    OLMS_CATALOG="$catalog" \
    OLMS_CATALOG_NS="$catalog_ns" \
    python3 -c '
import json, os, sys
catalog = os.environ["OLMS_CATALOG"]
catalog_ns = os.environ["OLMS_CATALOG_NS"]
d = json.load(sys.stdin)
st = d.get("status", {})
errs = []
def check(field, got):
    if got and got != catalog:
        errs.append("%s=%r != catalog %r" % (field, got, catalog))
check("status.catalog", st.get("catalog"))
ref = st.get("catalogRef") or {}
if ref.get("name") and ref.get("name") != catalog:
    errs.append("status.catalogRef.name=%r != catalog %r" % (ref.get("name"), catalog))
if ref.get("namespace") and ref.get("namespace") != catalog_ns:
    errs.append("status.catalogRef.namespace=%r != catalog ns %r" % (ref.get("namespace"), catalog_ns))
if errs:
    sys.stderr.write("olm-verify source: FAIL\n")
    for e in errs:
        sys.stderr.write("  - %s\n" % e)
    sys.exit(1)
print("olm-verify source: OK (installed from %s/%s)" % (catalog_ns, catalog))
'
}

# ---------------------------------------------------------------------------
# olm_negative_control_stale_daemonset <ns> <daemonset_name> <old_image> \
#   <expected_operand_image>
#
# LIVE-ONLY negative-control harness (issue #563 acceptance): prove the
# verifier FAILS when one node DaemonSet remains on the previous image while
# the CSV reports Succeeded.  It overrides one container of the named
# DaemonSet to old_image, runs olm_verify_operand_images and REQUIRES a
# non-zero verdict; the DaemonSet is then restored to expected_operand_image.
# Semantics (rc is the NEGATIVE-control outcome, i.e. inverted):
#   0  verifier correctly rejected the stale DaemonSet (control PASS)
#   1  verifier WRONGLY PASSED the stale DaemonSet (control FAIL -> bug)
#   2  could not apply/restore the override (structural)
# The offline selftest proves the same rejection purely on fixture JSON via
# olm_verify_operand_images (tests/lib/olm_verify_test.sh); this function is
# the live execution of that control, run last so it never disturbs data.
olm_negative_control_stale_daemonset() {
  local ns="$1" ds="$2" old_image="$3" expected="$4"
  local rc=0
  kubectl -n "$ns" patch daemonset "$ds" --type=json -p \
    "[{\"op\":\"replace\",\"path\":\"/spec/template/spec/containers/0/image\",\"value\":\"$old_image\"}]" \
    >/dev/null 2>&1 || return 2
  # The override must propagate to the DaemonSet's pod template before the
  # verifier reads it; a patch is synchronous on the object, so read now.
  if olm_verify_operand_images "$ns" "$expected" "daemonset/$ds" >/dev/null 2>&1; then
    rc=1  # verifier PASSED a stale DaemonSet -> the control failed
  else
    rc=0  # verifier rejected it -> the control passed
  fi
  # Always restore so a later live round / teardown sees the intended image.
  kubectl -n "$ns" patch daemonset "$ds" --type=json -p \
    "[{\"op\":\"replace\",\"path\":\"/spec/template/spec/containers/0/image\",\"value\":\"$expected\"}]" \
    >/dev/null 2>&1 || true
  return "$rc"
}
