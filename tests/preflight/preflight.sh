#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Cross-node wrapper around deploy/kubernetes/preflight: apply the
# preflight DaemonSet, wait for one completed pass per node, collect the
# per-node JSON reports from the pod logs and print the QUORUM table —
# one row per shared-LUN WWID and per requested VG, one column per
# node, naming explicitly every node that does NOT see what the others
# see.  That asymmetric-visibility failure class is exactly what would
# otherwise surface much later, painfully, on the first volume that
# lands on the blind node.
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
#   KUBUSAN_PREFLIGHT_OUT      directory for the collected JSON files
#                              (default: a fresh mktemp dir, printed)
#
# Needs python3 and (kubectl access of the human running this; the
# preflight pods themselves get no API access at all).

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
manifest_dir="$(realpath -e "${script_dir}/../../deploy/kubernetes/preflight")"
ns="${KUBUSAN_PREFLIGHT_NS:-kubusan-system}"
wait_secs="${KUBUSAN_PREFLIGHT_TIMEOUT:-180}"
action="${1:-all}"

# shellcheck disable=SC2206 # deliberate word splitting into argv
kubectl_cmd=(${PREFLIGHT_KUBECTL:-kubectl})

outdir="${KUBUSAN_PREFLIGHT_OUT:-$(mktemp -d)}"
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
	python3 - "${ns}" "${wait_secs}" "${outdir}" \
		"${kubectl_cmd[@]}" <<'PYTHON'
import json
import subprocess
import sys
import time

ns, wait_secs, outdir = sys.argv[1], int(sys.argv[2]), sys.argv[3]
kubectl = sys.argv[4:]


def kubectl_run(*args):
    return subprocess.run(
        [*kubectl, "-n", ns, *args],
        capture_output=True, text=True, check=False)


def select_pods():
    out = kubectl_run("get", "pods", "-l",
                      "app.kubernetes.io/component=storage-preflight",
                      "-o", "json")
    if out.returncode != 0:
        sys.exit(f"FATAL: kubectl get pods failed: {out.stderr.strip()}")
    items = json.loads(out.stdout)["items"]
    if not items:
        sys.exit("FATAL: no storage-preflight pods; run 'apply' first")
    return items


def finished(pod):
    """A pass counts once its container has terminated at least once.
    (DaemonSet pods must run with restartPolicy: Always, so even exit 0
    comes back as a restart; the completed run's report stays readable
    via --previous.)"""
    status = pod["status"]
    for cs in status.get("containerStatuses", []):
        if cs["state"].get("terminated") or cs["restartCount"] > 0:
            return True
    return False


deadline = time.time() + wait_secs
done = {}
while True:
    pending = []
    for pod in select_pods():
        if finished(pod):
            done[pod["spec"]["nodeName"]] = pod
        else:
            pending.append(pod)
    if not pending or time.time() >= deadline:
        break
    time.sleep(3)
for pod in pending:
    node = pod["spec"]["nodeName"]
    print(f"WARN: node {node}: no completed pass within {wait_secs}s "
          f"(pod {pod['metadata']['name']} phase "
          f"{pod['status']['phase']})")

reports = {}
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
        print(f"WARN: node {node}: empty preflight log "
              f"({out.stderr.strip()[:120]})")
        continue
    with open(f"{outdir}/{node}.json", "w") as handle:
        handle.write(text + "\n")
    # kubectl logs merges the pod's stdout+stderr streams: the report
    # is the one JSON line, the human summary lines around it are not.
    report = None
    for line in text.splitlines():
        line = line.strip()
        if not line.startswith("{"):
            continue
        try:
            report = json.loads(line)
        except json.JSONDecodeError:
            pass
        if report is not None:
            break
    if report is None:
        print(f"WARN: node {node}: log is not a JSON report")
        continue
    reports[node] = report

nodes = sorted(reports)
if not nodes:
    sys.exit("FATAL: no node produced a report")

# --- quorum rows: every canonical LUN id (lsblk WWN or LVM sys_wwid)
# and every requested VG, joined across nodes by the normalized id.
rows = {}
for node, report in reports.items():
    for dev in report.get("devices", []):
        if dev.get("canonical"):
            rows.setdefault(f"wwid {dev['canonical']}",
                            set()).add(node)
    for vg in report.get("volumeGroups", []):
        rows.setdefault(f"vg {vg['name']}", set()).add(node)
        if vg.get("visible"):
            rows[f"vg-visible {vg['name']}"] = rows.get(
                f"vg-visible {vg['name']}", set()) | {node}
            for pv in vg.get("pvs", []):
                if pv.get("canonical"):
                    rows.setdefault(f"wwid {pv['canonical']}",
                                    set()).add(node)

width = max(len(row) for row in rows) if rows else 20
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

failures = []
for row, seen in sorted(rows.items()):
    for node in nodes:
        if node not in seen:
            failures.append(f"node {node} does NOT see {row}")
for node, report in sorted(reports.items()):
    for problem in report.get("problems", []):
        failures.append(f"node {node}: {problem}")

for line in failures:
    print("FAIL: " + line)
if failures:
    print(f"\nPREFLIGHT FAILED ({len(failures)} finding(s))")
    sys.exit(1)
print("\nPREFLIGHT PASSED: every node sees every shared resource")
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
