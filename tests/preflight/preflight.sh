#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Cross-node wrapper around deploy/kubernetes/preflight: apply the
# preflight DaemonSet, wait for one completed pass per node, collect the
# per-node JSON reports from the pod logs and print the QUORUM TABLE.
#
# The quorum baseline is the DaemonSet's PLANNED nodes, not the ones that
# happen to report: a planned node that never produces a report is a
# FAIL naming it (an unchecked node never passes by silence), and nodes
# the DaemonSet cannot plan onto at all (taints, NotReady) surface as a
# desiredNumberScheduled gap.  The table has one column per planned node;
# its rows carry per-row expectations:
#
#   vg NAME / vg-visible NAME     expected on EVERY planned node (docs/1
#                                 requires the requested shared VG on all
#                                 of them; nowhere-visible is the error)
#   pv VG wwid ID / lv VG POOL    expected consistently on the nodes that
#                                 SEE that VG - a shared VG's views must
#                                 agree exactly among its seeing nodes
#   wwid ID                       shown everywhere, never failed for
#                                 absence: a node-local disk is a fact,
#                                 not a quorum failure; same-id devices
#                                 ARE compared for conflicting sizes
#
# That asymmetric-visibility-of-SHARED-resources failure class is what
# would otherwise surface much later, painfully, on the first volume
# that lands on the blind node.
#
# Usage:
#   tests/preflight/preflight.sh [all|apply|collect]
#
# Environment:
#   PREFLIGHT_KUBECTL          kubectl command (may be a multi-word
#                              prefix, e.g. an ssh wrapper into a lab
#                              control node).  Default: kubectl.
#                              "apply" additionally needs it to accept
#                              "kustomize <local dir>"; on remote-only
#                              setups apply the built manifests your
#                              own way and use "collect".
#   KUBUSAN_PREFLIGHT_IMAGE    image override for the DaemonSet
#   KUBUSAN_PREFLIGHT_NS       namespace, default kubusan-system
#   KUBUSAN_PREFLIGHT_TIMEOUT  seconds to wait per node pass, default 180
#   KUBUSAN_PREFLIGHT_OUT      report directory (default: a fresh
#                              ./preflight-report-<YYYYmmdd-HHMMSS>/ in
#                              the current directory, printed).  Per
#                              reporting node it holds <node>.json with
#                              the machine-readable report - exactly
#                              one JSON line - and <node>.txt with the
#                              pod's human summary; a node whose log
#                              carried no JSON line keeps the raw log
#                              in its .txt and is named in the FAIL
#                              lines.
#
# Needs python3 and (kubectl access of the human running this; the
# preflight pods themselves get no API access at all).
#
# The verdict semantics of 'collect' are unit-tested offline against a
# stub kubectl: tests/preflight/quorum_test.sh.

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
manifest_dir="$(realpath -e "${script_dir}/../../deploy/kubernetes/preflight")"
ns="${KUBUSAN_PREFLIGHT_NS:-kubusan-system}"
wait_secs="${KUBUSAN_PREFLIGHT_TIMEOUT:-180}"
action="${1:-all}"

# shellcheck disable=SC2206 # deliberate word splitting into argv
kubectl_cmd=(${PREFLIGHT_KUBECTL:-kubectl})

outdir="${KUBUSAN_PREFLIGHT_OUT:-preflight-report-$(date +%Y%m%d-%H%M%S)}"
mkdir -p "${outdir}"

apply() {
	echo "==> applying ${manifest_dir} (namespace ${ns})"
	if ! "${kubectl_cmd[@]}" kustomize "${manifest_dir}" |
		{
			if [[ -n "${KUBUSAN_PREFLIGHT_IMAGE:-}" ]]; then
				sed -E \
					"s#image: ghcr.io/kubusan-csi/kubusan:.*#image: ${KUBUSAN_PREFLIGHT_IMAGE}#"
			else
				cat
			fi
		} | "${kubectl_cmd[@]}" apply -f -; then
		echo "NOTE: 'apply' runs 'kubectl kustomize <local dir>'; on a" \
			"remote-only cluster build the manifests yourself (same" \
			"pipeline) and re-run this script as 'collect'." >&2
		exit 1
	fi
}

collect() {
	echo "==> waiting for one completed preflight pass per node"
	echo "==> reports go to ${outdir}/"
	python3 - "${ns}" "${wait_secs}" "${outdir}" \
		"${kubectl_cmd[@]}" <<'PYTHON'
import json
import subprocess
import sys
import time

ns, wait_secs, outdir = sys.argv[1], int(sys.argv[2]), sys.argv[3]
kubectl = sys.argv[4:]

COMPONENT = "storage-preflight"


def kubectl_run(*args):
    return subprocess.run(
        [*kubectl, "-n", ns, *args],
        capture_output=True, text=True, check=False)


def select_pods():
    out = kubectl_run("get", "pods", "-l",
                      "app.kubernetes.io/component=" + COMPONENT,
                      "-o", "json")
    if out.returncode != 0:
        sys.exit(f"FATAL: kubectl get pods failed: {out.stderr.strip()}")
    return json.loads(out.stdout)["items"]


def daemonset_plan():
    """(names, desired) of the storage-preflight DaemonSet(s).

    The DaemonSet - not the pods that happen to answer - defines the
    PLANNED node set the quorum is computed over; the pods are matched
    to it through the selector the manifest declares.  desired is None
    when the DaemonSet exists but its status has not been filled in.
    """
    out = kubectl_run("get", "daemonsets", "-o", "json")
    if out.returncode != 0:
        sys.exit(f"FATAL: kubectl get daemonsets failed: "
                 f"{out.stderr.strip()}")
    names, total, known = [], 0, False
    for item in json.loads(out.stdout)["items"]:
        match = item.get("spec", {}).get("selector", {}) \
                    .get("matchLabels", {})
        if match.get("app.kubernetes.io/component") != COMPONENT:
            continue
        names.append(item["metadata"]["name"])
        value = item.get("status", {}).get("desiredNumberScheduled")
        if value is not None:
            total += value
            known = True
    if not names:
        return [], None
    return names, (total if known else None)


def node_of(pod):
    return (pod.get("spec") or {}).get("nodeName")


def finished(pod):
    """A pass counts once its container has terminated at least once.
    (DaemonSet pods must run with restartPolicy: Always, so even exit 0
    comes back as a restart; the completed run's report stays readable
    via --previous.)"""
    status = pod.get("status", {})
    for cs in status.get("containerStatuses", []):
        if cs["state"].get("terminated") or cs["restartCount"] > 0:
            return True
    return False


ds_names, desired = daemonset_plan()

deadline = time.time() + wait_secs
done = {}
pending = []
while True:
    pods = select_pods()
    done, pending = {}, []
    for pod in pods:
        node = node_of(pod)
        if node and finished(pod):
            done[node] = pod
        else:
            pending.append(pod)
    if time.time() >= deadline:
        break
    if not pending and (pods or not desired):
        # pods still being created for a DaemonSet that desires them is
        # worth waiting for; nothing planned means nothing to wait for.
        break
    time.sleep(3)

reports = {}
# Why a planned node produced no usable report (node -> reason).
silent = {}
# Pods the scheduler never placed on any node (no spec.nodeName).
unscheduled = []
for node, pod in sorted(done.items()):
    args = ["logs", pod["metadata"]["name"], "-c", "preflight"]
    # The newest completed pass lives in the CURRENT log whenever the
    # container is terminated right now (Always-policy pods re-run with
    # backoff; only while a fresh attempt is running is the last
    # completed report the --previous one).
    cs = next((c for c in pod["status"].get("containerStatuses", [])
               if c["name"] == "preflight"), None)
    if not (cs and cs["state"].get("terminated")):
        args.append("--previous")
    out = kubectl_run(*args)
    text = out.stdout.strip()
    if not text:
        silent[node] = ("completed pass has an empty log (pod "
                        + pod["metadata"]["name"] + ")")
        continue
    # kubectl logs merges the pod's stdout+stderr streams: the report
    # is the one JSON line, the human summary lines around it are not.
    # Keep the two apart in the report dir - <node>.json holds exactly
    # the JSON document, <node>.txt the human summary, and the raw log
    # when no JSON line exists at all (that node is a FAIL anyway).
    report = None
    report_line = ""
    for line in text.splitlines():
        candidate = line.strip()
        if not candidate.startswith("{"):
            continue
        try:
            report = json.loads(candidate)
        except json.JSONDecodeError:
            continue
        report_line = candidate
        break
    with open(f"{outdir}/{node}.txt", "w") as handle:
        for line in text.splitlines():
            if line.strip() != report_line:
                handle.write(line + "\n")
    if report is None:
        silent[node] = ("completed pass logged no JSON report (pod "
                        + pod["metadata"]["name"] + ")")
        continue
    with open(f"{outdir}/{node}.json", "w") as handle:
        handle.write(report_line + "\n")
    reports[node] = report

for pod in pending:
    node = node_of(pod)
    name = pod["metadata"]["name"]
    phase = pod.get("status", {}).get("phase", "Unknown")
    if node:
        silent[node] = (f"no completed pass within {wait_secs}s "
                        f"(pod {name} phase {phase})")
    else:
        unscheduled.append(f"{name} (phase {phase})")
# A node may hold one finished and one not-yet-finished pod (rollout);
# its report wins.
silent = {n: why for n, why in silent.items() if n not in reports}

# --- the quorum baseline: the DaemonSet's planned nodes ---------------------
scheduled = set(done) | {n for n in map(node_of, pending) if n}
planned = scheduled | set(reports)
nodes = sorted(planned)

failures = []
if not ds_names:
    failures.append(
        f"no {COMPONENT} DaemonSet found in namespace {ns}: the "
        "planned node set the quorum must be computed over is unknown")
elif desired is None:
    print(f"WARN: daemonset(s) {', '.join(ds_names)} report no "
          "desiredNumberScheduled yet; the quorum is checked against "
          f"the {len(planned)} node(s) the preflight pods run on")
elif desired != len(scheduled):
    listed = ", ".join(sorted(scheduled)) if scheduled else "none"
    failures.append(
        f"daemonset(s) {', '.join(ds_names)} desire {desired} pod(s), "
        f"but only {len(scheduled)} node(s) hold preflight pods ({listed})"
        ": nodes the DaemonSet never plans onto (taints, NotReady) "
        "must not pass the quorum by silence")
if desired == 0 and not planned:
    failures.append(
        f"daemonset(s) {', '.join(ds_names)} desire 0 pod(s): no node "
        "is planned to run the preflight at all; quorum cannot be "
        "established")
for name in unscheduled:
    failures.append(f"preflight pod {name} was never scheduled onto a "
                    "node")
for node in sorted(silent):
    failures.append(
        f"planned node {node} produced no report: {silent[node]}")
if not reports and not failures:
    failures.append("no node produced a preflight report")

# --- quorum rows, each with its own expectation -----------------------------
#   "planned"    expected on every planned node
#   a VG name    expected on the nodes that SEE that VG
#   None         informational (block devices: nodes legitimately hold
#                local disks the others cannot see)
rows = {}
expect = {}
vg_seen = {}
# Stable facts of rows shared across nodes, for conflict checks.
facts = {}


def add_row(row, node, want):
    rows.setdefault(row, set()).add(node)
    expect.setdefault(row, want)


for node, report in reports.items():
    for dev in report.get("devices", []):
        if not dev.get("canonical"):
            continue
        row = f"wwid {dev['canonical']}"
        add_row(row, node, None)
        facts.setdefault(row, {})[node] = dev.get("sizeBytes")
    for vg in report.get("volumeGroups", []):
        add_row(f"vg {vg['name']}", node, "planned")
        if not vg.get("visible"):
            continue
        add_row(f"vg-visible {vg['name']}", node, "planned")
        vg_seen.setdefault(vg["name"], set()).add(node)
        facts.setdefault(f"vg {vg['name']}", {})[node] = \
            vg.get("sizeBytes")
        for pv in vg.get("pvs", []):
            if pv.get("canonical"):
                add_row(f"pv {vg['name']} wwid {pv['canonical']}",
                        node, vg["name"])
        for pool in vg.get("thinPools", []):
            add_row(f"lv {vg['name']} {pool}", node, vg["name"])

if rows:
    width = max(len(row) for row in rows)
    header = "resource".ljust(width) + "".join(n.rjust(12) for n in nodes)
    print("\nPREFLIGHT QUORUM TABLE   (namespace %s, reports in %s)"
          % (ns, outdir))
    print(header)
    for row in sorted(rows):
        seen = rows[row]
        cells = "".join(
            ("yes".rjust(12) if n in seen else "no".rjust(12))
            for n in nodes)
        print(row.ljust(width) + cells)

for row, seen in sorted(rows.items()):
    want = expect[row]
    if want is None:
        continue
    expected = planned if want == "planned" else vg_seen.get(want, set())
    for node in sorted(expected - seen):
        failures.append(f"node {node} does NOT see {row}")
for row, per_node in sorted(facts.items()):
    sizes = {n: v for n, v in per_node.items() if v is not None}
    if len(set(sizes.values())) > 1:
        detail = ", ".join(f"{n}={sizes[n]}" for n in sorted(sizes))
        failures.append(
            f"{row} reports conflicting sizes on the nodes that see "
            f"it: {detail}")
for node, report in sorted(reports.items()):
    for problem in report.get("problems", []):
        failures.append(f"node {node}: {problem}")

for line in failures:
    print("FAIL: " + line)
if failures:
    print(f"\nPREFLIGHT FAILED ({len(failures)} finding(s))")
    sys.exit(1)
print("\nPREFLIGHT PASSED: every planned node reported, every requested "
      "VG is visible everywhere, and shared views agree on the nodes "
      "that share them")
PYTHON
}

case "${action}" in
	apply) apply ;;
	collect) collect ;;
	all) apply; collect ;;
	*)
		echo "usage: $0 [all|apply|collect]" >&2
		exit 2
		;;
esac
