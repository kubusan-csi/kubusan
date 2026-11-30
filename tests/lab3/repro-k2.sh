#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# K2 canonical repro: manager-crash lockstep, deterministic QMP node
# names, and correct-data re-export (v0.16.1 gate).
#
# Finding K2: the manager kept an in-memory counter that named each
# blockdev-add node "blockdev-N", while the swallowed "Duplicate nodes
# with node-name" answer made a colliding add a silent SUCCESS.  A
# manager restart that did NOT restart qemu-storage-daemon could thus
# re-bind a fresh export id onto a stale node -> export for volume B
# serving volume A's LV (the m0-2930586 probe read MARKER-VOLUME-A
# through volume B's device).
#
# Honest scope per PR #109 (8793ec9 "fix(nbd): deterministic node names
# and duplicate-node verification"): today's architecture restarts the
# daemon in lockstep with the manager (q-s-d is a native sidecar, so
# killing the manager process takes the whole pod's containers down
# together) - the race is latent.  This script pins the trio:
#   1) lockstep restart: killing the manager process increments the
#      restartCount of BOTH the manager container and the
#      qemu-storage-daemon sidecar;
#   2) the restarted manager runs its Startup state rebuild (log line
#      "Found pre-existing NBD clients");
#   3) after re-establishing the export, the daemon's node name is the
#      deterministic "nbd-<16 hex>" form bound to the right LV - never
#      blockdev-N - and the export still serves the marker written
#      before the crash through the other node's NBD client.
#
# Expectation on m0-2930586: assertions 1, 2 and the marker pass; the
# node-name assertion FAILS (blockdev-<N>).  Prints REPRO-K2 PASSED /
# REPRO-K2 FAILED.

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=lab3-lib.sh
source "${script_dir}/lab3-lib.sh"

ns=k2-repro
img="${lab3_image}"
evidence="${KUBUSAN_LAB3_EVIDENCE_DIR:-/tmp/lab3-repro-evidence}"
mkdir -p "${evidence}"
# The export host is chosen by the controllers (observed on either
# agent), so it is DISCOVERED from status.nbdExport, not assumed.
export_node=""
writer_pod=""    # pod on the NON-export node (writes through the export)
reader_pod=""    # pod on the export host

fails=0
fail() { echo "FAIL: $*"; fails=$((fails + 1)); }
ok()   { echo "  ok: $*"; }

K() { lab3_ssh server "kubectl $*"; }

# QMP access without shipping a binary: qemu-storage-daemon is
# reachable from the VM host through its /proc root at the pod's
# shared emptyDir socket (hostPID: true makes the pid findable).
qmp_py="$(mktemp)"
cat >"${qmp_py}" <<'PYEOF'
import glob, socket, sys
pid = None
for c in glob.glob("/proc/[0-9]*/cmdline"):
    try:
        data = open(c, "rb").read().decode("utf-8", "replace")
    except OSError:
        continue
    if "qemu-storage-daemon" in data and "qmp.sock" in data:
        pid = c.split("/")[2]
        break
if pid is None:
    sys.exit("qemu-storage-daemon not found")
s = socket.socket(socket.AF_UNIX)
s.connect("/proc/%s/root/run/qsd/qmp.sock" % pid)
f = s.makefile("rwb")
f.readline()  # greeting

def cmd(c):
    f.write((c + "\n").encode())
    f.flush()
    return f.readline().decode()

cmd('{"execute": "qmp_capabilities"}')
for c in sys.argv[1:]:
    print(cmd(c))
PYEOF

qmp() { # <json-command>
	# /home/lab, NOT /tmp: sudo sessions here run with PrivateTmp, so a
	# file scp'd to /tmp is invisible to the privileged helper.
	lab3_ssh "${export_node}" "sudo python3 /home/lab/k2-qmp.py '$1'"
}

cleanup() {
	if [[ -n "${export_node}" ]]; then
		lab3_ssh "${export_node}" "rm -f /home/lab/k2-qmp.py" >/dev/null 2>&1 || true
	fi
	lab3_ssh server \
		"kubectl delete ns ${ns} --ignore-not-found --wait=false" >/dev/null 2>&1 || true
}
trap cleanup EXIT

echo "=== K2 start $(date -Is) (image ${img}, evidence ${evidence})"
lab3_ssh server \
	"kubectl delete ns ${ns} --wait=true --timeout=240s 2>/dev/null || true
	 kubectl create ns ${ns}"

# --- one RWX volume with consumers on both agents ---------------------------
K "-n ${ns} apply -f -" <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: k2-a}
spec: {accessModes: [ReadWriteMany], volumeMode: Block, storageClassName: kubusan-thin, resources: {requests: {storage: 2Gi}}}
---
apiVersion: v1
kind: Pod
metadata: {name: k2-a1}
spec:
  nodeSelector: {kubernetes.io/hostname: agent1}
  containers:
    - {name: t, image: ${img}, imagePullPolicy: IfNotPresent, command: ["sleep","3600"],
       volumeDevices: [{name: d, devicePath: /dev/xblk}]}
  volumes: [{name: d, persistentVolumeClaim: {claimName: k2-a}}]
---
apiVersion: v1
kind: Pod
metadata: {name: k2-a2}
spec:
  nodeSelector: {kubernetes.io/hostname: agent2}
  containers:
    - {name: t, image: ${img}, imagePullPolicy: IfNotPresent, command: ["sleep","3600"],
       volumeDevices: [{name: d, devicePath: /dev/xblk}]}
  volumes: [{name: d, persistentVolumeClaim: {claimName: k2-a}}]
EOF
for _ in $(seq 96); do
	[[ "$(K "-n ${ns} get pod k2-a2 -o jsonpath={.status.phase} 2>/dev/null")" == Running ]] && break
	sleep 5
done
pva=$(K "-n ${ns} get pvc k2-a -o jsonpath={.spec.volumeName}")
export_cr=$(K "-n kubusan-system get volume ${pva} -o jsonpath={.status.nbdExport} 2>/dev/null") || true
export_node=${export_cr%%-thin-*}
echo "--- volume ${pva} export=${export_cr:-?} export_node=${export_node:-?}"
case "${export_node}" in
	agent1) writer_pod=k2-a2; reader_pod=k2-a1; client_node=agent2 ;;
	agent2) writer_pod=k2-a1; reader_pod=k2-a2; client_node=agent1 ;;
	*) echo "FATAL: no NBD export for ${pva} - scenario not armed"; exit 2 ;;
esac
lab3_scp "${export_node}" "${qmp_py}" "lab@127.0.0.1:/home/lab/k2-qmp.py"
rm -f "${qmp_py}"

# --- marker written through the LIVE export from the other node -------------
# O_DIRECT on both sides: page caches are not coherent across the shared
# LUN (house rule, see README "Known caveats").
marker="K2MARK-$RANDOM$RANDOM"
K "-n ${ns} exec ${writer_pod} -- sh -c 'echo ${marker} | dd of=/dev/xblk bs=512 count=1 oflag=direct 2>/dev/null'"
if K "-n ${ns} exec ${reader_pod} -- dd if=/dev/xblk bs=512 count=1 iflag=direct 2>/dev/null" | grep -c "${marker}" >/dev/null; then
	ok "marker written via ${client_node} (NBD client) visible on ${export_node}"
else
	echo "FATAL: marker not readable through the export before the crash - scenario not armed"; exit 2
fi

nm=$(K "-n kubusan-system get pods -o wide --no-headers -l app.kubernetes.io/component=node-controller-manager --field-selector spec.nodeName=${export_node} | awk '{print \$1}'")
restart_mgr_before=$(K "get pod ${nm} -n kubusan-system -o jsonpath={.status.containerStatuses[0].restartCount}")
restart_qsd_before=$(K "get pod ${nm} -n kubusan-system -o jsonpath={.status.initContainerStatuses[0].restartCount}")
qsd_pid_before=$(lab3_ssh "${export_node}" 'pgrep -f "[q]emu-storage-daemon" | head -1')
qmp '{"execute": "query-block-exports"}' >"${evidence}/k2-qmp-exports-before-$(date +%s).json" || true
echo "--- ${nm}: manager restarts=${restart_mgr_before} qsd restarts=${restart_qsd_before} qsd pid=${qsd_pid_before}"

# --- kill the manager process ------------------------------------------------
echo "--- killing the manager process on ${export_node} $(date -Is)"
# The bracket trick keeps the pattern from matching the very ssh/bash
# command line that carries it - a plain pattern makes pkill kill its own
# parent shell mid-run.
lab3_ssh "${export_node}" "sudo pkill -f '[k]ubusan/bin/[k]ubusan node-controller-manager' || true"

lockstep=no
for _ in $(seq 60); do
	restart_mgr=$(K "-n kubusan-system get pod ${nm} -o jsonpath={.status.containerStatuses[0].restartCount} 2>/dev/null") || true
	restart_qsd=$(K "-n kubusan-system get pod ${nm} -o jsonpath={.status.initContainerStatuses[0].restartCount} 2>/dev/null") || true
	if [[ -n "${restart_mgr:-}" && -n "${restart_qsd:-}" ]] &&
	   (( restart_mgr > restart_mgr_before && restart_qsd > restart_qsd_before )); then
		lockstep=yes
		break
	fi
	sleep 3
done
qsd_pid_after=$(lab3_ssh "${export_node}" 'pgrep -f "[q]emu-storage-daemon" | head -1') || true

if [[ "${lockstep}" == yes ]]; then
	ok "lockstep restart: manager ${restart_mgr_before}->${restart_mgr}, qemu-storage-daemon ${restart_qsd_before}->${restart_qsd} (qsd host pid ${qsd_pid_before}->${qsd_pid_after:-gone})"
else
	fail "no lockstep restart (manager=${restart_mgr:-?} qsd=${restart_qsd:-?}, before ${restart_mgr_before}/${restart_qsd_before})"
fi

# Startup state rebuild must have run in the fresh manager.
if K "-n kubusan-system logs ${nm} -c manager --since=4m 2>/dev/null" |
	grep -c "Found pre-existing NBD clients" >/dev/null; then
	ok "restarted manager ran the NBD Startup state rebuild"
else
	fail "no 'Found pre-existing NBD clients' Startup log after the restart"
fi

# --- re-established export: deterministic name, right LV, right data --------
# Wait for the controller to re-issue blockdev-add + block-export-add.
node_name=""
device=""
for round in $(seq 100); do
	exports=$(qmp '{"execute": "query-block-exports"}') || exports=""
	if printf '%s' "${exports}" | grep -q "export-${pva}"; then
		node_name=$(printf '%s' "${exports}" |
			python3 -c 'import json,sys; e=[x for x in json.load(sys.stdin)["return"] if x["id"]=="export-'"${pva}"'"]; print(e[0]["node-name"] if e else "")')
		block=$(qmp '{"execute": "query-named-block-nodes"}') || block=""
		# q-s-d keeps blockdev-add nodes in query-named-block-nodes
		# (query-block is empty there - no root devices); the backing
		# path is under .image.filename.
		device=$(printf '%s' "${block}" | K2_NODE="${node_name}" python3 -c 'import json, os, sys
try:
    r = json.load(sys.stdin)["return"]
except Exception:
    r = []
print(next((e.get("image", {}).get("filename", "") for e in r
            if e.get("node-name") == os.environ["K2_NODE"]), ""))')
		[[ -n "${node_name}" ]] && break
	fi
	(( round % 15 == 0 )) && echo "--- waiting for re-export (t+$((round * 3))s)"
	sleep 3
done
printf '%s\n' "${exports:-}" >"${evidence}/k2-qmp-exports-after-$(date +%s).json" || true

if [[ -z "${node_name}" ]]; then
	fail "export for ${pva} never came back on ${export_node}"
else
	echo "--- re-established export: node-name=${node_name} device=${device:-?}"
	if [[ "${node_name}" =~ ^nbd-[0-9a-f]{16}$ ]]; then
		ok "QMP node name is the deterministic nbd-<hash> form"
	else
		fail "QMP node name '${node_name}' is not nbd-<16 hex> (pre-fix blockdev-N counter)"
	fi
	if [[ "${device}" == "/dev/kubusan/thin-${pva}" ]]; then
		ok "node binds the intended LV /dev/kubusan/thin-${pva}"
	else
		fail "node binds ${device:-nothing}, expected /dev/kubusan/thin-${pva}"
	fi
fi

# The other node's NBD client must reconnect and read the SAME marker -
# proof the re-export bound the correct device (fresh qsd + fresh
# client after a lockstep restart; allow the known slow convergence).
marker_ok=no
t0=$(date +%s)
for round in $(seq 200); do
	if K "-n ${ns} exec ${writer_pod} -- dd if=/dev/xblk bs=512 count=1 iflag=direct 2>/dev/null" | grep -c "${marker}" >/dev/null; then
		marker_ok=yes
		echo "--- marker re-read on ${client_node} after $(( $(date +%s) - t0 ))s"
		break
	fi
	(( round % 20 == 0 )) && echo "--- waiting for ${client_node} reconnect (t+$((round * 3))s)"
	sleep 3
done
if [[ "${marker_ok}" == yes ]]; then
	ok "re-established export serves the pre-crash marker to the ${client_node} client"
else
	fail "marker lost through the re-exported device (wrong-LV exposure)"
fi

echo "--- teardown $(date -Is)"
cleanup
trap - EXIT

echo
if (( fails )); then
	echo "REPRO-K2: FAILED (${fails} failures - pre-fix node naming/verification present; fixed by PR #109 / v0.16.1)"
	exit 1
fi
echo "REPRO-K2: PASSED"
