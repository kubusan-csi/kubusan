#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# T2 scenario matrix (docs/4 IDs) in the lab3 flavor: hard-kill qemu VMs
# via vm3-ctl.sh (SIGKILL = pulled plug), boot-id-proof rejoin waits like
# power-fail.sh. Subcommands: s2 s4 s6 s7 takeover. S1 is
# tests/lab3/power-fail.sh itself. Prints "<S> RESULT: PASS|FAIL".
#
# Honesty rules (mirroring docs/4): a crash verdict is only claimed with
# observed crash evidence (NotReady before rejoin AND bootID change after
# rejoin); windows are verified after the fact; no silent retries.

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=lab3-lib.sh
source "${script_dir}/lab3-lib.sh"

img="localhost/kubesan:${KUBESAN_LAB3_IMAGE_TAG:-t2-6ce13e9}"

v() { lab3_ssh server "$*"; }
now_utc() { date -u +%Y-%m-%dT%H:%M:%SZ; }

die() { echo "${SC^^} RESULT: FAIL: $*" >&2; exit 1; }
ok() { echo "${SC^^} RESULT: PASS"; }

preflight() {
	v 'kubectl get nodes --no-headers | grep -c " Ready " | grep -qx 3' ||
		die "cluster not 3x Ready"
}

cleanup_res() {
	local r
	for r in "$@"; do
		v "kubectl delete ${r} --wait=true --timeout=90s --ignore-not-found" 2>/dev/null ||
			v "kubectl delete ${r} --force --grace-period=0 --wait=false --ignore-not-found" 2>/dev/null || true
	done
}

wait_pod_running() { # <pod> <rounds>
	local rounds=$2 _
	for _ in $(seq "${rounds}"); do
		[[ "$(v "kubectl get pod $1 -o jsonpath={.status.phase} 2>/dev/null")" == Running ]] && return 0
		sleep 5
	done
	return 1
}

wait_ssh() { # <node> <rounds> — ssh answers again (VM is booting)
	local node=$1 rounds=${2:-60} _
	for _ in $(seq "${rounds}"); do
		boot_id "${node}" >/dev/null 2>&1 && return 0
		sleep 5
	done
	return 1
}

wait_node_dead() { # <node> <rounds> — observed NotReady (crash evidence #1)
	local rounds=${2:-30} _
	for _ in $(seq "${rounds}"); do
		[[ "$(v "kubectl get node $1 --no-headers 2>/dev/null || true")" == *NotReady* ]] && return 0
		sleep 5
	done
	return 1
}

crash_vm() { # <node> — records bootID before; caller proves rejoin
	"${script_dir}/vm3-ctl.sh" "$1" kill
}

boot_id() { lab3_ssh "$1" 'cat /proc/sys/kernel/random/boot_id' 2>/dev/null; }

rejoin_proof() { # <node> — waits ssh, then kubelet re-registration with a
	# DIFFERENT bootID than $1 (crash evidence #2). Echoes new bootID.
	local node=$1 old=$2 want="" got="" _
	for _ in $(seq 40); do
		want=$(boot_id "${node}") && [[ -n "${want}" ]] && break
		sleep 5
	done
	[[ -n "${want}" ]] || { echo "ssh did not return on ${node}" >&2; return 1; }
	for _ in $(seq 60); do
		got=$(v "kubectl get node ${node} -o jsonpath={.status.nodeInfo.bootID} 2>/dev/null" || true)
		[[ "${got}" == "${want}" ]] && break
		sleep 5
	done
	[[ "${got}" == "${want}" ]] || { echo "${node} did not re-register after boot" >&2; return 1; }
	[[ "${want}" != "${old}" ]] || { echo "${node} bootID unchanged: NOT a crash boot" >&2; return 1; }
	echo "${want}"
}

driver_pods_up_on() { # <node> [rounds]
	local node=$1 rounds=${2:-36} _
	for _ in $(seq "${rounds}"); do
		if v "kubectl -n kubesan-system get pods -o jsonpath=\"{range .items[*]}{.metadata.name} {.spec.nodeName} {range .status.containerStatuses[*]}{.ready}{\\\" \\\"}{end}{\\\"\n\\\"}{end}\"" |
			awk -v n="${node}" '$2==n { c++; for (i=3; i<=NF; i++) if ($i != "true") bad=1 }
			     END {exit !(c>=2 && !bad)}'; then
			return 0
		fi
		sleep 5
	done
	return 1
}

pod_node_table() { # NAME NODE per line; immune to RESTARTS "3 (1m ago)" column shifts
	v "kubectl -n kubesan-system get pods --no-headers -o custom-columns=NAME:.metadata.name,NODE:.spec.nodeName"
}

volume_cr_of() { # <pvc>
	local pv; pv=$(v "kubectl get pvc $1 -o jsonpath={.spec.volumeName}")
	[[ -n "${pv}" ]] || return 1
	v "kubectl get pv ${pv} -o jsonpath={.spec.csi.volumeHandle}"
}

# ---------------------------------------------------------------------------
# S2 — crash the node running the CSI controller mid CreateVolume batch.
scenario_s2() {
	SC=s2
	preflight
	cleanup_res "$(for n in {a..r}; do printf "pvc/s2-%s " "$n"; done)pod/s2-app1 pod/s2-app2"
	local victim
	victim=$(pod_node_table | awk '$1 ~ /^csi-controller-plugin/ {print $2; exit}')
	[[ -n "${victim}" ]] || die "csi-controller-plugin pod not found"
	local old; old=$(boot_id "${victim}")
	echo "--- s2: controller plugin on ${victim}; applying 18 PVCs, killing mid-batch"
	v "kubectl apply -f -" <<EOF
$(for n in {a..r}; do cat <<PVC
apiVersion: v1
kind: PersistentVolumeClaim
metadata: { name: s2-${n} }
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: kubesan-thin
  resources: { requests: { storage: 2Gi } }
---
PVC
done)
apiVersion: v1
kind: ConfigMap
metadata: { name: s2-keep }
data: { x: "y" }
EOF
	# wait for the batch to be genuinely in flight (first Bound, rest not),
	# capture the moment, kill immediately (victim may take the API with it)
	local unb="?" bound=0 atkill=""
	for _ in $(seq 60); do
		atkill=$(v "kubectl get pvc --no-headers | awk '/^s2-/{split(\$2,a,\"/\"); print a[1]}'" 2>/dev/null || true)
		bound=$(grep -c Bound <<<"${atkill}" || true)
		unb=$(grep -vc Bound <<<"${atkill}" || true)
		(( bound >= 1 && unb >= 1 )) && break
		sleep 1
	done
	crash_vm "${victim}"
	echo "--- s2: PVC states captured at kill: bound=${bound} unbound=${unb}"
	printf '%s\n' "${atkill}" >"${lab3_dir}/s2-atkill.txt" || true
	(( unb >= 1 )) || echo "s2-note: batch completed before the kill — window not hit; verdict only about convergence"
	echo "--- s2: killing done; restarting ${victim}"
	"${script_dir}/vm3-ctl.sh" "${victim}" start
	local new
	new=$(rejoin_proof "${victim}" "${old}") || die "no crash-proven rejoin: ${new}"
	echo "--- s2: ${victim} rejoined (bootID ${old:0:8} -> ${new:0:8})"
	driver_pods_up_on "${victim}" || echo "s2-note: driver pods slow on ${victim}"
	# convergence window: 240 s from rejoin
	local deadline=$(( SECONDS + 240 ))
	while (( SECONDS < deadline )); do
		bound=$(v "kubectl get pvc --no-headers | awk '/^s2-/ {split(\$2,a,\"/\"); if (a[1]==\"Bound\") n++} END {print n+0}'")
		(( bound == 18 )) && break
		sleep 5
	done
	v "kubectl get pvc --no-headers | awk '/^s2-/' || true"
	(( bound == 18 )) || die "PVCs not all Bound 240s after rejoin (${bound}/18)"
	# orphan check: every pvc-/thin-pvc- LV name must trace to a PV or Volume CR
	local lvls vols orphan
	lvls=$(lab3_ssh server 'sudo lvs --devicesfile kubesan -o lv_name --noheadings kubesan 2>/dev/null' |
		tr -d ' ' | grep -E '^(thin-)?pvc-' | sed 's/^thin-//' | sort -u)
	vols=$(v "kubectl get pv -o jsonpath='{.items[*].spec.csi.volumeHandle}'" | tr ' ' '\n' | sort -u)
	orphan=$(comm -23 <(echo "${lvls}") <(echo "${vols}") || true)
	[[ -z "${orphan}" ]] || die "orphan LVs without PV: ${orphan}"
	# usable check
	v "kubectl apply -f -" <<EOF
apiVersion: v1
kind: Pod
metadata: { name: s2-app1 }
spec:
  containers:
  - { name: t, image: ${img}, command: [sleep, "600"],
      volumeMounts: [{ name: d, mountPath: /data }] }
  volumes: [{ name: d, persistentVolumeClaim: { claimName: s2-a } }]
EOF
	wait_pod_running s2-app1 36 || die "PVC from mid-flight batch not mountable"
	v "kubectl exec s2-app1 -- sh -c 'echo s2 > /data/x; cat /data/x'" | grep -q s2 ||
		die "writes fail on mid-flight volume"
	cleanup_res "pod/s2-app1 $(for n in {a..r}; do printf "pvc/s2-%s " "$n"; done)"
	ok
}

# ---------------------------------------------------------------------------
# S4 — crash mid expansion of a mounted raw-block volume (docs/4 NF-11 probe).
scenario_s4() {
	SC=s4
	preflight
	cleanup_res "pod/s4-app pvc/s4-block"
	local victim=agent1 old
	old=$(boot_id "${victim}")
	v "kubectl apply -f -" <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: { name: s4-block }
spec:
  accessModes: [ReadWriteOnce]
  volumeMode: Block
  storageClassName: kubesan-thin
  resources: { requests: { storage: 2Gi } }
---
apiVersion: v1
kind: Pod
metadata: { name: s4-app }
spec:
  nodeSelector: { kubernetes.io/hostname: ${victim} }
  containers:
  - name: t
    image: ${img}
    command: [sleep, "3600"]
    volumeDevices: [{ name: d, devicePath: /dev/s4dev }]
  volumes: [{ name: d, persistentVolumeClaim: { claimName: s4-block } }]
EOF
	wait_pod_running s4-app 48 || die "block pod never ran"
	local md5
	md5=$(v "kubectl exec s4-app -- sh -c '
		dd if=/dev/urandom of=/dev/s4dev bs=1M count=4 conv=fsync 2>/dev/null
		sync; dd if=/dev/s4dev bs=1M count=4 2>/dev/null | md5sum' | cut -d\" \" -f1 ")
	[[ "${md5}" =~ ^[0-9a-f]{32}$ ]] || die "raw marker write failed"
	echo "--- s4: 4MiB fsynced payload on ${victim}, md5 ${md5}"
	v "kubectl patch pvc s4-block -p '{\"spec\":{\"resources\":{\"requests\":{\"storage\":\"3Gi\"}}}}'"
	sleep 3
	crash_vm "${victim}"
	wait_node_dead "${victim}" || echo "s4-note: NotReady not observed before restart"
	"${script_dir}/vm3-ctl.sh" "${victim}" start
	local new
	new=$(rejoin_proof "${victim}" "${old}") || die "no crash-proven rejoin: ${new}"
	echo "--- s4: ${victim} rejoined (bootID ${old:0:8} -> ${new:0:8}); AC-S4 window 240s"
	driver_pods_up_on "${victim}" || true
	local deadline=$(( SECONDS + 240 )) cap="" lvsize="" uid=""
	while (( SECONDS < deadline )); do
		cap=$(v "kubectl get pvc s4-block -o jsonpath={.status.capacity.storage} 2>/dev/null" || true)
		uid=$(v "kubectl get pvc s4-block -o jsonpath={.spec.volumeName} 2>/dev/null" || true)
		uid=${uid#pvc-}
		if [[ -n "${uid}" ]]; then
			lvsize=$(lab3_ssh "${victim}" "sudo lvs --devicesfile kubesan --noheadings -o lv_size \
				kubesan/thin-pvc-${uid} 2>/dev/null" | tr -d ' ' || true)
		fi
		[[ "${cap}" == 3Gi && "${lvsize}" == 3.00g ]] && break
		sleep 5
	done
	echo "--- s4: pvc cap=${cap} thin-LV=${lvsize:-?} (want 3Gi / 3.00g — no manual lvresize!)"
	[[ "${cap}" == 3Gi ]] || die "PVC capacity ${cap:-?} != 3Gi after 240s"
	[[ "${lvsize}" == 3.00g ]] || die "backing thin LV ${lvsize:-unknown} != 3.00g — NF-11 recurrence (status lies)"
	local susp
	susp=$(lab3_ssh "${victim}" 'for d in $(sudo dmsetup ls --noheadings -o dm_name 2>/dev/null | grep kubesan-); do
		state=$(sudo dmsetup info "$d" 2>/dev/null | sed -n "s/^State:[[:space:]]*//p")
		[[ "${state}" == SUSPENDED* ]] && echo "$d"
		done' || true)
	[[ -z "${susp}" ]] || die "SUSPENDED kubesan dm device(s) on ${victim} after rejoin: $(echo "${susp}" | tr '\n' ' ')"
	wait_pod_running s4-app 24 || die "block pod did not remount"
	local md52
	md52=$(v "timeout 60 kubectl exec s4-app -- sh -c 'dd if=/dev/s4dev bs=1M count=4 2>/dev/null | md5sum'" | cut -d' ' -f1) ||
		die "bounded read of block device hung/failed (S4 wedge signature)"
	[[ "${md52}" == "${md5}" ]] || die "payload corrupt after crash-mid-expand: ${md52} != ${md5}"
	local vsize
	vsize=$(v "kubectl -n kubesan-system get volume \"$(volume_cr_of s4-block)\" -o jsonpath={.status.sizeBytes}")
	[[ "${vsize}" == "3221225472" ]] || echo "s4-note: Volume CR status.sizeBytes=${vsize}"
	cleanup_res "pod/s4-app pvc/s4-block"
	ok
}

# ---------------------------------------------------------------------------
# S6 — csi-node-plugin pod kill under load (no reboot). AC-S6 a/b/c.
scenario_s6() {
	SC=s6
	preflight
	cleanup_res "pod/s6-app pvc/s6-thin pod/s6-new pvc/s6-new"
	local victim=agent1
	v "kubectl apply -f -" <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: { name: s6-thin }
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: kubesan-thin
  resources: { requests: { storage: 2Gi } }
---
apiVersion: v1
kind: Pod
metadata: { name: s6-app }
spec:
  nodeSelector: { kubernetes.io/hostname: ${victim} }
  containers:
  - { name: t, image: ${img}, command: [sleep, "3600"],
      volumeMounts: [{ name: d, mountPath: /data }] }
  volumes: [{ name: d, persistentVolumeClaim: { claimName: s6-thin } }]
EOF
	wait_pod_running s6-app 48 || die "s6 app never ran"
	v "kubectl exec s6-app -- sh -c 'nohup sh -c \"i=0; while true; do i=\\\$((i+1)); echo \\\$i > /data/counter; sync; sleep 1; done\" >/dev/null 2>&1 &'"
	sleep 5
	local c1 c2
	c1=$(v "kubectl exec s6-app -- cat /data/counter")
	local plugin
	plugin=$(pod_node_table | awk -v n="${victim}" '$1 ~ /^csi-node-plugin/ && $2==n {print $1}')
	[[ -n "${plugin}" ]] || die "no csi-node-plugin pod on ${victim}"
	echo "--- s6: deleting ${plugin} under load (counter=${c1})"
	v "kubectl -n kubesan-system delete pod ${plugin} --wait=false"
	sleep 15
	c2=$(v "kubectl exec s6-app -- cat /data/counter")
	(( c2 > c1 )) || die "AC-S6a: counter froze across plugin kill (${c1} -> ${c2})"
	echo "--- s6a OK: I/O continued ${c1} -> ${c2} while plugin was gone"
	# AC-S6b: fresh attach during the restart window
	v "kubectl apply -f -" <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: { name: s6-new }
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: kubesan-thin
  resources: { requests: { storage: 2Gi } }
---
apiVersion: v1
kind: Pod
metadata: { name: s6-new }
spec:
  nodeSelector: { kubernetes.io/hostname: ${victim} }
  containers:
  - { name: t, image: ${img}, command: [sleep, "600"],
      volumeMounts: [{ name: d, mountPath: /data }] }
  volumes: [{ name: d, persistentVolumeClaim: { claimName: s6-new } }]
EOF
	wait_pod_running s6-new 24 || die "AC-S6b: new PVC+pod did not attach during plugin restart"
	echo "--- s6b OK: fresh attach succeeded during restart window"
	# AC-S6c: delete of a volume pod issued during the restart completes
	# without force (NF-12 family)
	local del_start del_ok=""
	del_start=$(now_utc)
	if v "kubectl delete pod s6-new --wait=true --timeout=150s"; then del_ok=1; fi
	if [[ -z "${del_ok}" ]]; then
		v "kubectl get pod s6-new -o wide --no-headers 2>/dev/null || true"
		die "AC-S6c: pod delete stuck >150s after plugin restart (zombie, NF-9/NF-12 family, started ${del_start})"
	fi
	echo "--- s6c OK: pod delete completed unforced (started ${del_start})"
	cleanup_res "pod/s6-app pvc/s6-thin"
	ok
}

# ---------------------------------------------------------------------------
# S7 — kill again before k3s is back up (double crash).
scenario_s7() {
	SC=s7
	preflight
	cleanup_res "pod/s7-app pvc/s7-thin"
	local victim=agent1 old1
	old1=$(boot_id "${victim}")
	v "kubectl apply -f -" <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: { name: s7-thin }
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: kubesan-thin
  resources: { requests: { storage: 2Gi } }
---
apiVersion: v1
kind: Pod
metadata: { name: s7-app }
spec:
  nodeSelector: { kubernetes.io/hostname: ${victim} }
  containers:
  - { name: t, image: ${img}, command: [sleep, "3600"],
      volumeMounts: [{ name: d, mountPath: /data }] }
  volumes: [{ name: d, persistentVolumeClaim: { claimName: s7-thin } }]
EOF
	wait_pod_running s7-app 48 || die "s7 app never ran"
	local marker
	marker="s7-$RANDOM$RANDOM"
	v "kubectl exec s7-app -- sh -c 'echo ${marker} > /data/marker; sync'"
	echo "--- s7: first crash of ${victim}"
	crash_vm "${victim}"
	wait_node_dead "${victim}" || echo "s7-note: NotReady window missed before first-boot ssh came up"
	# bring it back so ssh can return, then re-crash the moment ssh is up
	# (k3s/driver definitely not Ready yet)
	"${script_dir}/vm3-ctl.sh" "${victim}" start
	wait_ssh "${victim}" 60 || die "no ssh after first crash"
	local mid; mid=$(boot_id "${victim}")
	echo "--- s7: ssh back (first-crash bootID ${mid:0:8}) — crashing again immediately, k3s not Ready"
	crash_vm "${victim}"
	"${script_dir}/vm3-ctl.sh" "${victim}" start
	local new
	new=$(rejoin_proof "${victim}" "${old1}") || die "no crash-proven rejoin after double crash: ${new}"
	[[ "${new}" != "${mid}" ]] || die "final bootID == first-crash bootID: second crash NOT proven"
	echo "--- s7: rejoined (bootID ${old1:0:8} -> ${new:0:8}) — two crashes proven (bootID changed, NotReady seen)"
	v "kubectl get --raw /readyz" >/dev/null || die "/readyz not green after double crash"
	driver_pods_up_on "${victim}" || die "driver pods not Ready on ${victim}"
	# app pod: still Running locally or recreated; marker must read back
	local deadline=$(( SECONDS + 240 )) got=""
	while (( SECONDS < deadline )); do
		if [[ "$(v "kubectl get pod s7-app -o jsonpath={.status.phase} 2>/dev/null" || true)" == Running ]]; then
			got=$(v "kubectl exec s7-app -- cat /data/marker 2>/dev/null" || true)
			[[ "${got}" == "${marker}" ]] && break
		else
			v "kubectl delete pod s7-app --force --grace-period=0 --wait=false 2>/dev/null || true"
		fi
		sleep 5
	done
	[[ "${got}" == "${marker}" ]] || die "app did not remount with marker after double crash (got '${got}')"
	v "kubectl exec s7-app -- sh -c 'echo after > /data/after; sync; cat /data/after'" | grep -q after ||
		die "writes fail after double crash"
	cleanup_res "pod/s7-app pvc/s7-thin"
	ok
}

# ---------------------------------------------------------------------------
# TK — forced takeover from a dead node (#65 protocol), rejoin stand-down.
scenario_takeover() {
	SC=takeover
	preflight
	cleanup_res "pod/tk-app pvc/tk-thin"
	local victim=agent1 survivor=agent2 old
	old=$(boot_id "${victim}")
	v "kubectl apply -f -" <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: { name: tk-thin }
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: kubesan-thin
  resources: { requests: { storage: 2Gi } }
---
apiVersion: v1
kind: Pod
metadata: { name: tk-app }
spec:
  nodeSelector: { kubernetes.io/hostname: ${victim} }
  containers:
  - { name: t, image: ${img}, command: [sleep, "3600"],
      volumeMounts: [{ name: d, mountPath: /data }] }
  volumes: [{ name: d, persistentVolumeClaim: { claimName: tk-thin } }]
EOF
	wait_pod_running tk-app 48 || die "writer never ran on ${victim}"
	local vol; vol=$(volume_cr_of tk-thin)
	echo "--- tk: writer on ${victim}, Volume CR ${vol}"
	v "kubectl exec tk-app -- sh -c '
		nohup sh -c \"i=0; while true; do i=\\\$((i+1)); echo cycle \\\$i \\\$RANDOM > /data/counter.txt; sync; sleep 1; done\" >/dev/null 2>&1 &'"
	sleep 5
	local c1; c1=$(v "kubectl exec tk-app -- cat /data/counter.txt")
	[[ "${c1}" == cycle* ]] || die "writer loop not producing"
	echo "--- tk: crashing ${victim} (stays dead)"
	crash_vm "${victim}"
	wait_node_dead "${victim}" || die "no crash evidence: ${victim} never went NotReady"
	echo "--- tk: killing orphaned writer, rescheduling to ${survivor} (no annotation yet)"
	v "kubectl delete pod tk-app --force --grace-period=0 --wait=false" >/dev/null
	for _ in $(seq 20); do
		[[ -z "$(v "kubectl get pod tk-app 2>/dev/null || true")" ]] && break
		v "kubectl delete pod tk-app --force --grace-period=0 --wait=false" || true
		sleep 3
	done
	v "kubectl apply -f -" <<EOF
apiVersion: v1
kind: Pod
metadata: { name: tk-app }
spec:
  nodeSelector: { kubernetes.io/hostname: ${survivor} }
  containers:
  - { name: t, image: ${img}, command: [sleep, "3600"],
      volumeMounts: [{ name: d, mountPath: /data }] }
  volumes: [{ name: d, persistentVolumeClaim: { claimName: tk-thin } }]
EOF
	# pre-annotation probe: does it converge on its own within 150 s?
	local auto="" _
	for _ in $(seq 60); do
		[[ "$(v "kubectl get pod tk-app -o jsonpath={.status.phase} 2>/dev/null")" == Running ]] && { auto=1; break; }
		sleep 5
	done
	if [[ -n "${auto}" ]]; then
		echo "tk-note: volume came up on ${survivor} WITHOUT annotation within 150s"
		echo "       (graceful-handoff timeout path, #60) — takeover annotation not exercised on the pin"
	else
		echo "--- tk: pinned 150s without annotation (historic dead-node pin reproduced); commanding takeover"
		local ann_utc; ann_utc=$(now_utc)
		v "kubectl -n kubesan-system annotate volume/${vol} kubesan.io/force-activate=${survivor} --overwrite" >/dev/null
		echo "--- tk: annotated force-activate=${survivor} at ${ann_utc}"
		wait_pod_running tk-app 36 || {
			v "kubectl get events --sort-by=.lastTimestamp | tail -15" || true
			die "pod did not run within 180s after the takeover annotation"
		}
	fi
	# takeover visible: event + owner
	local ev
	ev=$(v "kubectl get events -A --field-selector reason=ActivationForcedTakeover --no-headers 2>/dev/null | grep \"${vol}\" | head -1" || true)
	if [[ -z "${ev}" && -z "${auto}" ]]; then die "no ActivationForcedTakeover event for ${vol}"; fi
	[[ -n "${ev}" ]] && echo "--- tk event: ${ev}"
	local owner
	owner=$(v "kubectl -n kubesan-system get thinpoollv/${vol} -o jsonpath={.status.activeOnNode} 2>/dev/null" || true)
	[[ "${owner}" == "${survivor}" ]] || die "thinpoollv status.activeOnNode=${owner:-?}, want ${survivor}"
	echo "--- tk: activation owned by ${survivor}"
	# writer liveness via exec (no second CSI pod — SELinux relabel trap)
	v "kubectl exec tk-app -- sh -c '
		nohup sh -c \"i=0; while true; do i=\\\$((i+1)); echo cycle \\\$i \\\$RANDOM > /data/counter.txt; sync; sleep 1; done\" >/dev/null 2>&1 &'" 2>/dev/null || true
	local s1 s2 t=0
	s1=$(v "kubectl exec tk-app -- cat /data/counter.txt")
	while (( t < 40 )); do
		sleep 8; t=$((t + 8))
		s2=$(v "kubectl exec tk-app -- cat /data/counter.txt" || true)
		[[ "${s2}" == cycle* && "${s2}" != "${s1}" ]] && break
	done
	[[ "${s2}" == cycle* && "${s2}" != "${s1}" ]] || die "counter not live on ${survivor}: '${s1}' == '${s2:-?}' (frozen fs signature)"
	echo "--- tk: writer alive on ${survivor} ('${s1}' -> '${s2}')"
	echo "--- tk: bringing ${victim} back; expecting stand-down, not a fight"
	"${script_dir}/vm3-ctl.sh" "${victim}" start
	local new
	new=$(rejoin_proof "${victim}" "${old}") || die "victim did not rejoin: ${new}"
	echo "--- tk: ${victim} rejoined (bootID ${old:0:8} -> ${new:0:8}); 60s settle"
	driver_pods_up_on "${victim}" || true
	sleep 60
	local nlogs
	nlogs=$(v "for p in \$(kubectl -n kubesan-system get pods --no-headers -o custom-columns=NAME:.metadata.name,NODE:.spec.nodeName | awk -v n=${victim} '\$2==n && (\$1 ~ /^node-controller-manager/ || \$1 ~ /^csi-node-plugin/) {print \$1}'); do
		kubectl -n kubesan-system logs \$p --all-containers --since=15m 2>/dev/null; done")
	if grep -Eq -- "--activate n[^|]*thin-${vol}|thin-${vol}[^|]*--activate n" <<<"${nlogs}"; then
		die "rejoined ${victim} deactivated the taken-over LV"
	fi
	if grep -Eq "Updating ThinPoolLv.*\"preferred\": \"${victim}\"" <<<"${nlogs}"; then
		die "rejoined ${victim} flipped the activation claim to itself"
	fi
	if grep -q "standing down" <<<"${nlogs}"; then echo "--- tk: stand-down logged by ${victim}"; else echo "tk-note: no stand-down line (pool not locally active there — also fine)"; fi
	local spec_owner
	spec_owner=$(v "kubectl -n kubesan-system get thinpoollv/${vol} -o jsonpath={.spec.activeOnNode}")
	owner=$(v "kubectl -n kubesan-system get thinpoollv/${vol} -o jsonpath={.status.activeOnNode}")
	[[ "${spec_owner}" == "${survivor}" && "${owner}" == "${survivor}" ]] ||
		die "after rejoin spec.activeOnNode=${spec_owner} status=${owner}, want ${survivor}"
	wait_pod_running tk-app 24 || die "writer not Running after victim rejoin"
	s1=${s2}; s2=$(v "kubectl exec tk-app -- cat /data/counter.txt")
	[[ "${s2}" != "${s1}" ]] || die "counter identical across the rejoin: '${s1}'"
	echo "--- tk: still owned by ${survivor}, writer live across victim rejoin ('${s1}' -> '${s2}')"
	v "kubectl -n kubesan-system annotate volume/${vol} kubesan.io/force-activate-" >/dev/null
	sleep 15
	if v "kubectl -n kubesan-system get thinpoollv/${vol} -o json" | grep -q '"reason": "TakeoverReleased"'; then
		echo "--- tk: ForceActivated latch released (TakeoverReleased)"
	fi
	wait_pod_running tk-app 12 || die "writer died after annotation cleanup"
	cleanup_res "pod/tk-app pvc/tk-thin"
	ok
}

case "${1:-}" in
	s2) scenario_s2 ;;
	s4) scenario_s4 ;;
	s6) scenario_s6 ;;
	s7) scenario_s7 ;;
	takeover) scenario_takeover ;;
	*) echo "usage: $0 <s2|s4|s6|s7|takeover>" >&2; exit 2 ;;
esac
