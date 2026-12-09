#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Offline unit tests for the cross-node quorum verdict computed by
# preflight.sh 'collect'.  A fake-kubectl stub answers every query the
# collector makes (DaemonSet, pods, pod logs) from JSON fixtures, so the
# whole collect-and-judge path runs without a cluster.
#
# Mutation-tested against the pre-fix aggregation (badf91f): the cases
# marked "(red before the fix)" passed or failed with the wrong wording
# there — a planned node that never reported was ignored (false PASS), a
# DaemonSet planning nothing was a misleading "run apply first", and
# node-local disk ids failed nodes that legitimately cannot see them.
#
#   a) a planned node never reports            -> FAIL naming the node
#   b) the DaemonSet plans 0 of 0 nodes        -> FAIL, never vacuous
#   c) node-local disk ids, shared VG views
#      consistent on every seeing node         -> PASS
#   c2) a shared PV missing on a node that
#      sees the VG ("truly missing device")    -> FAIL naming the node
#   d) requested VG invisible on one node      -> FAIL (documented shape)
#   e) same canonical device id with two
#      different sizes                         -> FAIL (red before fix)
#   f) one shared VG, two VG sizes             -> FAIL (red before fix)

set -o errexit -o nounset -o pipefail

script_dir="$(dirname "$(realpath -e "$0")")"
preflight_sh="${script_dir}/preflight.sh"
workdir="$(mktemp -d "${TMPDIR:-/tmp}/kubusan-quorum-test.XXXXXX")"
trap 'rm -rf "${workdir}"' EXIT

pass_count=0
fail_count=0

# --- fixture builders -----------------------------------------------------
# Every piece of JSON mirrors the real shapes: DaemonSet as the apps/v1
# status reports them, reports exactly one compact JSON line plus the
# human summary lines 'kubectl logs' interleaves (internal/preflight
# writes JSON to stdout, the summary to stderr, and kubectl merges the
# two streams).

# daemonsets DESIRED — "" builds the no-DaemonSet answer.
daemonsets() {
	if [[ -z "${1:-}" ]]; then
		printf '{"items":[]}'
		return
	fi
	printf '{"items":[{"metadata":{"name":"storage-preflight"},"spec":{"selector":{"matchLabels":{"app.kubernetes.io/name":"kubusan","app.kubernetes.io/component":"storage-preflight"}}},"status":{"desiredNumberScheduled":%s,"currentNumberScheduled":%s,"numberReady":%s}}]}' \
		"$1" "$1" "$1"
}

# pod_done NODE — a preflight pod on NODE whose pass completed (the
# Always-policy restart shape the collector reads --previous for).
pod_done() {
	printf '{"metadata":{"name":"storage-preflight-%s"},"spec":{"nodeName":"%s"},"status":{"phase":"Running","containerStatuses":[{"name":"preflight","restartCount":1,"state":{"terminated":{"exitCode":0}}}]}}' \
		"$1" "$1"
}

# pod_pending NODE — scheduled onto NODE but the container never ran
# (the NotReady-node shape: containerStatuses still empty).
pod_pending() {
	printf '{"metadata":{"name":"storage-preflight-%s"},"spec":{"nodeName":"%s"},"status":{"phase":"Pending","containerStatuses":[]}}' \
		"$1" "$1"
}

# device NAME HEXID SIZE — one lsblk disk with a canonical-able WWN.
device() {
	printf '{"name":"%s","wwn":"0x%s","canonical":"%s","sizeBytes":%s}' \
		"$1" "$2" "$2" "$3"
}

# pv_entry HEXID — one PV of a VG, joined across nodes by canonical.
pv_entry() {
	printf '{"device":"/dev/sdb","idType":"sys_wwid","id":"naa.%s","canonical":"%s","sizeBytes":100000,"freeBytes":90000}' \
		"$1" "$1"
}

# vg_visible VGSIZE PVS — the shared VG as a seeing node reports it.
vg_visible() {
	printf '{"name":"my-vg","visible":true,"shared":true,"lockType":"sanlock","lockSpace":"started","sizeBytes":%s,"pvs":[%s],"thinPools":["[my-vg-tpool]"]}' \
		"$1" "$2"
}

vg_invisible() {
	printf '{"name":"my-vg","visible":false,"shared":false,"lockSpace":"unknown","sizeBytes":0,"pvs":[],"thinPools":[]}'
}

# report NODE DEVICES VGS [PROBLEMS] — one node's full JSON report line.
report() {
	local node="$1" devices="$2" vgs="$3" problems="${4:-}"
	local ok=true problems_json=""
	if [[ -n "${problems}" ]]; then
		ok=false
		problems_json="\"problems\":[${problems}],"
	fi
	printf '{"node":"%s","generatedAt":"2026-12-03T00:00:00Z","ok":%s,%s"devices":[%s],"allVgs":[],"volumeGroups":[%s]}' \
		"${node}" "${ok}" "${problems_json}" "${devices}" "${vgs}"
}

# write_case FIXTURES_DIR DESIRED PODS_JSON — daemonsets.json + pods.json.
write_case() {
	mkdir -p "${1}/logs"
	daemonsets "${2}" >"${1}/daemonsets.json"
	printf '{"items":[%s]}' "${3}" >"${1}/pods.json"
}

# write_log FIXTURES_DIR NODE — the merged stdout+stderr log of one pod.
write_log() {
	printf 'preflight node=%s ...\n%s\n' "${2}" \
		"$(report "${2}" "${3}" "${4}" "${5:-}")" \
		>"${1}/logs/storage-preflight-${2}.log"
}

# --- the fake kubectl ------------------------------------------------------
cat >"${workdir}/fake-kubectl" <<'FAKE'
#!/bin/bash
# Stub for the handful of queries preflight.sh 'collect' asks kubectl;
# answers come from the fixture dir named by FAKE_KUBECTL_FIXTURES.
set -o errexit -o nounset
if [[ "${1:-}" == "-n" ]]; then
	shift 2
fi
case "${1:-} ${2:-}" in
"get pods") cat "${FAKE_KUBECTL_FIXTURES}/pods.json" ;;
"get daemonsets") cat "${FAKE_KUBECTL_FIXTURES}/daemonsets.json" ;;
logs*) cat "${FAKE_KUBECTL_FIXTURES}/logs/${2}.log" ;;
*)
	echo "fake-kubectl: unsupported invocation: $*" >&2
	exit 2
	;;
esac
FAKE
chmod +x "${workdir}/fake-kubectl"

# run_collector FIXTURES_DIR — preflight.sh 'collect' against the stub.
run_collector() {
	FAKE_KUBECTL_FIXTURES="$1" \
		PREFLIGHT_KUBECTL="${workdir}/fake-kubectl" \
		KUBUSAN_PREFLIGHT_NS=pf-test \
		KUBUSAN_PREFLIGHT_TIMEOUT=1 \
		KUBUSAN_PREFLIGHT_OUT="${workdir}/out-$(basename "$1")" \
		"${preflight_sh}" collect 2>&1
}

# --- assertions ------------------------------------------------------------
# rc/out are set by the case body right before the expect* calls.
expect() { # expect DESC WANT_RC PATTERN — rc matches and output matches
	local desc="$1" want_rc="$2" pattern="$3"
	if [[ "${rc}" != "${want_rc}" ]]; then
		echo "NOT OK - ${desc}: exit ${rc}, want ${want_rc}"
		printf '%s\n' "${out}" | sed 's/^/    | /'
		fail_count=$((fail_count + 1))
		return
	fi
	if ! grep -qE -- "${pattern}" <<<"${out}"; then
		echo "NOT OK - ${desc}: output lacks /${pattern}/"
		printf '%s\n' "${out}" | sed 's/^/    | /'
		fail_count=$((fail_count + 1))
		return
	fi
	echo "ok - ${desc}"
	pass_count=$((pass_count + 1))
}

expect_absent() { # expect_absent DESC PATTERN — output must NOT match
	local desc="$1" pattern="$2"
	if grep -qE -- "${pattern}" <<<"${out}"; then
		echo "NOT OK - ${desc}: output unexpectedly matches /${pattern}/"
		printf '%s\n' "${out}" | sed 's/^/    | /'
		fail_count=$((fail_count + 1))
		return
	fi
	echo "ok - ${desc}"
	pass_count=$((pass_count + 1))
}

# Shared facts used by the healthy cases: one LUN (6001405f30000001)
# carrying my-vg everywhere, plus one LOCAL disk per node.
readonly SHARED=6001405f30000001

# --- case a: a planned node never reports ---------------------------------
fc="${workdir}/case-a"
write_case "${fc}" 3 "$(pod_done n1),$(pod_done n2),$(pod_pending n3)"
write_log "${fc}" n1 "$(device sda "${SHARED}" 21474836480)" \
	"$(vg_visible 100000 "$(pv_entry "${SHARED}")")"
write_log "${fc}" n2 "$(device sdb "${SHARED}" 21474836480)" \
	"$(vg_visible 100000 "$(pv_entry "${SHARED}")")"
rc=0
out="$(run_collector "${fc}")" || rc=$?
expect "a: planned node n3 silent -> exit 1" 1 .
expect "a: FAIL names the silent planned node" 1 \
	"FAIL: planned node n3 produced no report"
expect "a: the quorum rows fail on n3, not around it" 1 \
	"FAIL: node n3 does NOT see vg-visible my-vg"

# --- case b: the DaemonSet plans nothing (0 of 0) --------------------------
fc="${workdir}/case-b"
write_case "${fc}" 0 ""
rc=0
out="$(run_collector "${fc}")" || rc=$?
expect "b: 0 planned nodes exit 1" 1 .
expect "b: the failure names the desired-count cause" 1 "desire 0 pod\(s\)"

# --- case b2: no DaemonSet at all ------------------------------------------
fc="${workdir}/case-b2"
write_case "${fc}" "" ""
rc=0
out="$(run_collector "${fc}")" || rc=$?
expect "b2: missing DaemonSet exit 1" 1 .
expect "b2: says the planned node set is unknown" 1 \
	"planned node set .* unknown"

# --- case c: node-local disks, consistent shared VG (PASS) -----------------
fc="${workdir}/case-c"
write_case "${fc}" 3 \
	"$(pod_done n1),$(pod_done n2),$(pod_done n3)"
write_log "${fc}" n1 \
	"$(device sda "${SHARED}" 21474836480),$(device sdb 1111111111111111 1073741824),{\"name\":\"vda\",\"sizeBytes\":1}" \
	"$(vg_visible 100000 "$(pv_entry "${SHARED}")")"
write_log "${fc}" n2 \
	"$(device sda "${SHARED}" 21474836480),$(device sdc 2222222222222222 1073741824)" \
	"$(vg_visible 100000 "$(pv_entry "${SHARED}")")"
write_log "${fc}" n3 \
	"$(device sda "${SHARED}" 21474836480),$(device sdd 3333333333333333 1073741824)" \
	"$(vg_visible 100000 "$(pv_entry "${SHARED}")")"
rc=0
out="$(run_collector "${fc}")" || rc=$?
expect "c: local disks must pass -> exit 0" 0 .
expect "c: PASS verdict printed" 0 "PREFLIGHT PASSED"
expect "c: local devices stay visible in the table" 0 \
	"wwid 1111111111111111"
expect_absent "c: no FAIL line anywhere" "FAIL: "

# --- case c2: a shared PV missing on a node that sees the VG ---------------
fc="${workdir}/case-c2"
write_case "${fc}" 3 \
	"$(pod_done n1),$(pod_done n2),$(pod_done n3)"
write_log "${fc}" n1 "$(device sda "${SHARED}" 21474836480)" \
	"$(vg_visible 100000 "$(pv_entry "${SHARED}")")"
# n2 resolves the VG (metadata only) but the LUN is gone under it.
write_log "${fc}" n2 "" "$(vg_visible 100000 "")"
write_log "${fc}" n3 "$(device sda "${SHARED}" 21474836480)" \
	"$(vg_visible 100000 "$(pv_entry "${SHARED}")")"
rc=0
out="$(run_collector "${fc}")" || rc=$?
expect "c2: truly missing shared device -> exit 1" 1 .
expect "c2: FAIL names node n2 and the pv row" 1 \
	"FAIL: node n2 does NOT see pv my-vg wwid ${SHARED}"
expect_absent "c2: node-local absence alone never fails (no wwid FAIL)" \
	"FAIL: node n2 does NOT see wwid "

# --- case d: requested VG invisible on one node (documented shape) ---------
fc="${workdir}/case-d"
write_case "${fc}" 3 \
	"$(pod_done n1),$(pod_done n2),$(pod_done n3)"
write_log "${fc}" n1 "$(device sda "${SHARED}" 21474836480)" \
	"$(vg_visible 100000 "$(pv_entry "${SHARED}")")"
write_log "${fc}" n2 "$(device sda "${SHARED}" 21474836480)" \
	"$(vg_visible 100000 "$(pv_entry "${SHARED}")")"
write_log "${fc}" n3 "" "$(vg_invisible)" '"vg-not-visible:my-vg"'
rc=0
out="$(run_collector "${fc}")" || rc=$?
expect "d: blind node exit 1" 1 .
expect "d: quorum row FAILs the blind node" 1 \
	"FAIL: node n3 does NOT see vg-visible my-vg"
expect "d: the node's own problem still propagates" 1 \
	"FAIL: node n3: vg-not-visible:my-vg"

# --- case e: same canonical id, conflicting sizes --------------------------
fc="${workdir}/case-e"
write_case "${fc}" 2 "$(pod_done n1),$(pod_done n2)"
write_log "${fc}" n1 "$(device sda "${SHARED}" 21474836480)" \
	"$(vg_visible 100000 "$(pv_entry "${SHARED}")")"
# The LUN grew on the array; n2 still sees the old size (stale kernel
# facts on the very same WWID — exactly the inconsistency to name).
write_log "${fc}" n2 "$(device sda "${SHARED}" 10737418240)" \
	"$(vg_visible 100000 "$(pv_entry "${SHARED}")")"
rc=0
out="$(run_collector "${fc}")" || rc=$?
expect "e: conflicting device sizes exit 1" 1 .
expect "e: FAIL names the wwid and both sizes" 1 \
	"FAIL: wwid ${SHARED} reports conflicting sizes"

# --- case f: one shared VG, two VG sizes -----------------------------------
fc="${workdir}/case-f"
write_case "${fc}" 2 "$(pod_done n1),$(pod_done n2)"
write_log "${fc}" n1 "$(device sda "${SHARED}" 21474836480)" \
	"$(vg_visible 100000 "$(pv_entry "${SHARED}")")"
write_log "${fc}" n2 "$(device sda "${SHARED}" 21474836480)" \
	"$(vg_visible 90000 "$(pv_entry "${SHARED}")")"
rc=0
out="$(run_collector "${fc}")" || rc=$?
expect "f: inconsistent VG views exit 1" 1 .
expect "f: FAIL names the vg row and both sizes" 1 \
	"FAIL: vg my-vg reports conflicting sizes"

# --- case g: a completed pass whose log holds no JSON line -----------------
# The raw log must still be inspectable (.txt) while the node FAILs; no
# .json may be produced from a non-report (report-file contract,
# 2026-12-09).
fc="${workdir}/case-g"
write_case "${fc}" 1 "$(pod_done n9)"
mkdir -p "${fc}/logs"
printf 'preflight node=n9 failed\nno json here\n' >"${fc}/logs/storage-preflight-n9.log"
rc=0
out="$(run_collector "${fc}")" || rc=$?
expect "g: log without a JSON report exits 1" 1 .
expect "g: FAIL names the no-JSON pass" 1 "logged no JSON report"
check() { # check DESC COND — plain file-layout assertion
	local desc="$1"
	if eval "${2}"; then
		echo "ok - ${desc}"
		pass_count=$((pass_count + 1))
	else
		echo "NOT OK - ${desc}"
		fail_count=$((fail_count + 1))
	fi
}
check "g: raw log kept in n9.txt" \
	"grep -q 'no json here' '${workdir}/out-case-g/n9.txt'"
check "g: no n9.json from a non-report" \
	"[[ ! -e '${workdir}/out-case-g/n9.json' ]]"

# --- case c doubles as the report-file purity regression (2026-12-09) ------
# The complaint this guards: the collected .json held the merged pod log
# (human summary lines included), so it parsed as nothing. .json is the
# JSON document alone, .txt the human summary without the JSON line.
check "c: n1.json parses as JSON" \
	"python3 -c 'import json,sys; json.load(open(sys.argv[1]))' \
	'${workdir}/out-case-c/n1.json' 2>/dev/null"
check "c: n1.txt holds the human summary" \
	"grep -q 'preflight node=n1' '${workdir}/out-case-c/n1.txt'"
check "c: n1.txt excludes the JSON line" \
	"! grep -q '{' '${workdir}/out-case-c/n1.txt'"

# --- summary ---------------------------------------------------------------
echo
echo "${pass_count} check(s) passed, ${fail_count} failed"
[[ "${fail_count}" -eq 0 ]]
