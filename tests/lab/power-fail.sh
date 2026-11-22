#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Power-loss spike (Phase 4a): hard-crash the mini-lab VM at defined
# operation points and check what self-heals after boot. Each scenario
# is non-interactive and idempotent: it cleans up its own resources
# first, drives the cluster into the trigger state, "pulls the plug"
# (vm-ctl.sh kill), boots, waits for Ready and verifies. Prints
# "S<n> PASS/FAIL: ..." as its last line; exit code mirrors the verdict.
#
# S6 runs without a reboot (driver-pod kill only). See
# docs/4-power-failure-spike.md for the expected-ideal behaviour of
# every scenario and how to read the verdicts.
#
# NOTE: a scenario's PASS encodes the *ideal* self-healing behaviour.
# Observations that contradict an assumption print "S<n>-note:" lines;
# they do not fail the script (the spike records reality, CI does not).

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
vm_ctl="${script_dir}/vm-ctl.sh"
ns=kubesan-system
img=localhost/kubesan:lab

# ---------------------------------------------------------------------------
# helpers
# ---------------------------------------------------------------------------

# run a command inside the VM (root-capable user, passwordless sudo)
v() { "${vm_ctl}" ssh "$*"; }

# delete resources inside the VM with the zombie-safe pattern: bounded
# --wait plus force fallback (blocked CSI teardowns must not hang us).
cleanup_res() {
	local r
	for r in "$@"; do
		v "kubectl delete ${r} --wait=true --timeout=90s --ignore-not-found" 2>/dev/null ||
			v "kubectl delete ${r} --force --grace-period=0 --wait=false --ignore-not-found" 2>/dev/null || true
	done
}

# wait until ssh into the VM works again after a boot
wait_ssh() {
	local
	for _ in $(seq 90); do
		if timeout 10 "${vm_ctl}" ssh true 2>/dev/null; then return 0; fi
		sleep 5
	done
	echo "FATAL: VM ssh not back after 450s" >&2
	return 1
}

# wait until the node object reflects the *current* boot: after a crash
# the stored Ready condition in etcd is stale-True until kubelet
# re-registers, and kubectl wait happily matches that stale status.
# Matching status.nodeInfo.bootID against the VM's live bootID proves a
# fresh kubelet registration (= apiserver up + kubelet up + heartbeats).
wait_node_ready() {
	local want now _
	for _ in $(seq 20); do
		want=$(v 'cat /proc/sys/kernel/random/boot_id' 2>/dev/null) && [[ -n "$want" ]] && break
		sleep 3
	done
	for _ in $(seq 90); do
		now=$(v "kubectl get node -o 'jsonpath={range .items[*]}{.status.nodeInfo.bootID}{end}'" 2>/dev/null) || true
		[[ -n "$now" && "$now" == "$want" ]] && return 0
		sleep 5
	done
	echo "FATAL: node did not re-register after boot" >&2
	return 1
}

# wait until all pods in kubesan-system are Ready
wait_drivers_ready() {
	local
	for _ in $(seq 90); do
		if v "kubectl -n ${ns} get pods --no-headers 2>/dev/null" |
			awk '{split($2, a, "/"); if (a[1] == a[2] && $3 == "Running") ok++; n++}
			     END {exit !(n > 0 && ok == n)}'; then
			return 0
		fi
		sleep 5
	done
	echo "S-note: driver pods not all Ready after 450s (continuing)"
}

# start the VM, tolerating the momentary qcow2 lock the kernel keeps after
# a SIGKILL of qemu (start would otherwise fail with "Failed to get write lock").
start_vm() {
	local _
	for _ in $(seq 15); do
		"${vm_ctl}" start >/dev/null 2>&1 && return 0
		sleep 3
	done
	echo "FATAL: VM did not start" >&2
	return 1
}

# full boot wait: ssh -> node Ready -> drivers Ready, timing each step.
boot_and_wait() {
	local t0=$SECONDS
	echo "--- booting VM (power was pulled)"
	start_vm
	wait_ssh
	echo "--- ssh reachable after $((SECONDS - t0))s"
	wait_node_ready
	echo "--- node Ready after $((SECONDS - t0))s"
	wait_drivers_ready
	echo "--- kubesan drivers Ready after $((SECONDS - t0))s"
}

power_kill() {
	echo "--- pulling the plug (SIGKILL qemu)"
	"${vm_ctl}" kill
}

# apply a pod + PVC pair inside the VM.
# args: <pod> <pvc> <size> <fs|block> [dataSource-yaml]
apply_pod() {
	local pod=$1 pvc=$2 size=$3 mode=$4 extra=${5:-}
	local vmode="" mount
	[[ "$mode" == block ]] && vmode="  volumeMode: Block"
	if [[ "$mode" == block ]]; then
		mount='      volumeDevices: [{name: d, devicePath: /dev/xblk}]'
	else
		mount='      volumeMounts: [{name: d, mountPath: /data}]'
	fi
	cat >"/tmp/pf-$pod.yaml" <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: ${pvc}
spec:
  accessModes: [ReadWriteOnce]
${vmode}
  storageClassName: kubesan-thin
  resources:
    requests:
      storage: ${size}
${extra}
---
apiVersion: v1
kind: Pod
metadata:
  name: ${pod}
spec:
  containers:
    - name: t
      image: ${img}
      command: ["sleep", "3600"]
${mount}
  volumes:
    - name: d
      persistentVolumeClaim: {claimName: ${pvc}}
EOF
	"${vm_ctl}" ssh "kubectl apply -f -" <"/tmp/pf-$pod.yaml"
	rm -f "/tmp/pf-$pod.yaml"
}

# wait for a pod to be Running (bounded)
wait_pod_running() { # $1=pod [$2=rounds]
	local rounds="${2:-60}"
	for _ in $(seq "$rounds"); do
		[[ "$(v "kubectl get pod $1 -o jsonpath={.status.phase} 2>/dev/null")" == Running ]] && return 0
		sleep 5
	done
	return 1
}

lvs_state() {
	v 'sudo lvs --devicesfile kubesan -a -o lv_name,lv_attr,lv_size 2>/dev/null;
	   echo ---; sudo dmsetup ls 2>/dev/null | grep -c . ;
	   echo ---; lsblk 2>/dev/null | grep nbd || echo "(no nbd devices)"'
}

# verdict printer: PASS/FAIL line + exit code
verdict() { # $1=scenario $2=0/1 $3=message
	if [[ "$2" == 0 ]]; then
		echo "$1 PASS: $3"
	else
		echo "$1 FAIL: $3"
	fi
	return "$2"
}

# ---------------------------------------------------------------------------
# scenarios
# ---------------------------------------------------------------------------

scenario_s1() {
	echo "=== S1: crash with a volume mounted and a synced writer running ==="
	cleanup_res pod/s1-app pvc/s1-thin
	apply_pod s1-app s1-thin 2Gi fs
	wait_pod_running s1-app || { verdict S1 1 "app never came up"; return 1; }
	local marker="s1-$RANDOM$RANDOM"
	# durable marker + a background writer that syncs every second
	v "kubectl exec s1-app -- sh -c 'echo ${marker} > /data/hello; sync; nohup sh -c \"i=0; while true; do i=\\\$((i+1)); echo \\\$i > /data/counter; sync; sleep 1; done\" >/dev/null 2>&1 &'"
	sleep 8
	power_kill
	boot_and_wait
	local rc=0 phase
	# the app pod needs its own restart cycle (sandbox recreated) after boot;
	# give kubelet + driver time to converge before checking data
	wait_pod_running s1-app 60 || echo "S1-note: pod not Running within 300s after boot"
	# ideal: k3s restarts the pod, mount works again, data intact, no manual steps
	phase=$(v "kubectl get pod s1-app -o jsonpath={.status.phase} 2>/dev/null")
	[[ "$phase" == Running ]] || echo "S1-note: pod phase=${phase} (not auto-restarted?)"
	[[ "$(v "kubectl exec s1-app -- cat /data/hello 2>/dev/null")" == "$marker" ]] || {
		echo "S1-note: durable marker lost"
		rc=1
	}
	v "kubectl exec s1-app -- sh -c 'echo survived > /data/after-crash; sync; cat /data/after-crash'" 2>/dev/null |
		grep -q survived || {
		echo "S1-note: writes after crash fail"
		rc=1
	}
	echo "--- ext4 recovery messages:"
	v 'sudo dmesg | grep -iE "ext4.*(error|recover|orphan|journal)" | tail -5; true'
	echo "--- LVM/dm state:"
	lvs_state
	# counter file was written+synced before the crash: must exist
	v "kubectl exec s1-app -- sh -c 'test -s /data/counter'" 2>/dev/null ||
		echo "S1-note: counter file missing/empty after boot"
	verdict S1 "$rc" "self-heal after power loss with mounted volume (notes above)"
}

scenario_s2() {
	echo "=== S2: crash while CreateVolume is in flight ==="
	cleanup_res pod/s2-app pvc/s2-thin
	local before
	before=$(v 'sudo lvs --devicesfile kubesan -a --noheadings -o lv_name 2>/dev/null | grep -c . || true')
	echo "--- creating PVC, killing 2s later (mid CreateVolume)"
	v "kubectl apply -f - <<'EOT'
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: s2-thin
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: kubesan-thin
  resources:
    requests:
      storage: 2Gi
EOT"
	sleep 2
	power_kill
	boot_and_wait
	local rc=0 bound="" after n_pv
	for _ in $(seq 36); do
		[[ "$(v 'kubectl get pvc s2-thin -o jsonpath={.status.phase} 2>/dev/null')" == Bound ]] && {
			bound=1
			break
		}
		sleep 5
	done
	v 'kubectl get pvc s2-thin 2>&1
	   kubectl get events --sort-by=.lastTimestamp 2>/dev/null | grep -iE "s2|provision" | tail -6; true'
	[[ -n "$bound" ]] || {
		echo "S2-note: pvc did not converge to Bound within 180s"
		rc=1
	}
	after=$(v 'sudo lvs --devicesfile kubesan -a --noheadings -o lv_name 2>/dev/null | grep -c . || true')
	n_pv=$(v 'kubectl get pv --no-headers 2>/dev/null | grep -c kubesan || true')
	echo "--- LV count before=${before} after=${after}; kubesan PVs=${n_pv}"
	# orphan = volume LV (or its thin- layer) whose UUID has no PV object.
	# each thin volume owns 4 LVs (thin-pvc-X, pvc-X, _tdata, _tmeta) — counting
	# totals is meaningless, compare UUIDs against PVs (and Volume CRs, which
	# cover snapshot LVs) instead.
	# PVs are cluster-scoped; Volume CRs live in the driver namespace —
	# a combined "kubectl get pv,volumes..." would silently omit the CRs
	# (issue #38).
	orphans=$(v 'comm -23 <(sudo lvs --devicesfile kubesan -a --noheadings -o lv_name 2>/dev/null |
		grep -oE "(thin-)?pvc-[0-9a-f-]{36}" | sed "s/^thin-//" | sort -u) <(
		{ kubectl get pv -o jsonpath="{range .items[*]}{.metadata.name}{\"\n\"}{end}";
		  kubectl -n kubesan-system get volumes.kubesan.gitlab.io -o jsonpath="{range .items[*]}{.metadata.name}{\"\n\"}{end}"; } 2>/dev/null | sort -u)') || true
	if [[ -n "$orphans" ]]; then
		echo "S2-note: orphan LVs without PV/Volume object:"
		echo "$orphans"
		rc=1
	fi
	# usable?
	apply_pod s2-app s2-thin 2Gi fs
	wait_pod_running s2-app 36 || {
		echo "S2-note: volume not mountable after convergence"
		rc=1
	}
	v 'kubectl exec s2-app -- sh -c "echo ok > /data/x; sync; cat /data/x"' 2>/dev/null | grep -q ok || rc=1
	verdict S2 "$rc" "provisioning crash converges via retry without orphans (notes above)"
}

scenario_s3() {
	echo "=== S3: crash during continuous unsynced I/O ==="
	cleanup_res pod/s3-app pvc/s3-thin
	apply_pod s3-app s3-thin 2Gi fs
	wait_pod_running s3-app || { verdict S3 1 "app never came up"; return 1; }
	local durable="s3durable-$RANDOM$RANDOM" src
	v "kubectl exec s3-app -- sh -c 'echo ${durable} > /data/durable.txt; sync'"
	# dirty writer: 400 MiB of urandom with NO sync (page cache only)
	v "kubectl exec s3-app -- sh -c 'nohup sh -c \"dd if=/dev/urandom of=/data/dirty.bin bs=1M count=400 2>/dev/null; echo done > /data/dd-done\" >/dev/null 2>&1 &'"
	sleep 4 # mid-dd almost certainly on this VM
	power_kill
	boot_and_wait
	local rc=0 got
	wait_pod_running s3-app 60 || {
		echo "S3-note: pod not Running after boot"
		rc=1
	}
	got=$(v "kubectl exec s3-app -- cat /data/durable.txt 2>/dev/null")
	[[ "$got" == "$durable" ]] || {
		echo "S3-note: SYNCED file lost! got='${got}'"
		rc=1
	}
	echo "--- ext4 journal/recovery messages:"
	v 'sudo dmesg | grep -iE "ext4.*(recover|error|orphan|journal)" | tail -8; true'
	echo "--- /data contents + dirty file hash:"
	v "kubectl exec s3-app -- sh -c 'ls -l /data/; md5sum /data/dirty.bin 2>&1 | head -1' || true"
	echo "--- dd exit marker (missing = the write never made it to disk):"
	v "kubectl exec s3-app -- cat /data/dd-done 2>/dev/null || echo '(no dd-done file)'"
	echo "--- fs superblock state:"
	src=$(v "kubectl exec s3-app -- findmnt -no SOURCE /data 2>/dev/null")
	echo "mount source: ${src}"
	v "sudo dumpe2fs -h ${src} 2>/dev/null | grep -Ei 'File system state|errors|Mount count' || true"
	# PASS = fs consistent + synced write survived; unsynced loss is POSIX-correct.
	verdict S3 "$rc" "ext4 journalling protected synced writes; unsynced loss documented above"
}

scenario_s4() {
	echo "=== S4: crash mid volume expansion ==="
	cleanup_res pod/s4-app pvc/s4-block
	apply_pod s4-app s4-block 2Gi block
	wait_pod_running s4-app || { verdict S4 1 "block app never came up"; return 1; }
	local marker="s4-$RANDOM$RANDOM"
	v "kubectl exec s4-app -- sh -c 'echo ${marker} | dd of=/dev/xblk bs=1k count=1 conv=fsync 2>/dev/null'"
	echo "--- growing to 3Gi, killing 3s later (mid-expand window)"
	v 'kubectl patch pvc s4-block -p "{\"spec\":{\"resources\":{\"requests\":{\"storage\":\"3Gi\"}}}}"'
	sleep 3
	power_kill
	boot_and_wait
	local rc=0 cap="" devsz pvname lower lstate
	for _ in $(seq 36); do
		[[ "$(v 'kubectl get pvc s4-block -o jsonpath={.status.capacity.storage} 2>/dev/null')" == 3Gi ]] && {
			cap=1
			break
		}
		sleep 5
	done
	v 'kubectl get pvc s4-block 2>&1 | tail -2
	   kubectl get events --sort-by=.lastTimestamp 2>/dev/null | grep -iE "expand|resiz" | tail -5; true'
	[[ -n "$cap" ]] || {
		echo "S4-note: expansion did not converge to 3Gi within 180s"
		rc=1
	}
	echo "--- kubesan dm devices vs expected size (1 MiB sectors per GiB):"
	# shellcheck disable=SC2016  # dmsetup loop runs on the remote host
	v 'sudo dmsetup ls --columns --noheadings -o name,tables_used 2>/dev/null | grep kubesan-upper |
	   while read -r n _; do sudo dmsetup table "$n" 2>/dev/null | sed "s|^|$n: |"; done; true'
	wait_pod_running s4-app 36 || {
		echo "S4-note: pod not remountable"
		rc=1
	}
	# the kubesan-lower dm device must not survive the crash SUSPENDED:
	# a suspended device queues consumer I/O forever (D-state hang).
	pvname=$(v 'kubectl get pvc s4-block -o jsonpath={.spec.volumeName} 2>/dev/null' || true)
	lower="kubesan-lower-${pvname}"
	lstate=$(v "sudo dmsetup info ${lower} 2>/dev/null | sed -n 's/^State:[[:space:]]*//p'" || true)
	echo "--- ${lower}: state=${lstate}"
	# dmsetup reports "ACTIVE" or "SUSPENDED"; only a suspended device is a
	# failure (it would queue consumer I/O forever). Empty means the device is
	# gone, which the read and size checks below catch on their own.
	[[ "$lstate" == "ACTIVE" || -z "$lstate" ]] || {
		echo "S4-note: dm device SUSPENDED after boot — consumer I/O would hang"
		rc=1
	}
	# bounded read: on a suspended device an unbounded dd never returns
	if ! v "timeout 20 kubectl exec s4-app -- dd if=/dev/xblk bs=1k count=1 2>/dev/null" | grep -q "$marker"; then
		echo "S4-note: block read wrong or hung (expected suspended dm)"
		rc=1
	fi
	devsz=$(v "timeout 20 kubectl exec s4-app -- blockdev --getsize64 /dev/xblk 2>/dev/null" || true)
	echo "--- in-pod device size: ${devsz}"
	((devsz >= 3221225472)) || {
		echo "S4-note: device did not grow in pod"
		rc=1
	}
	verdict S4 "$rc" "expansion converges on retry, dm tables consistent (notes above)"
}

scenario_s5() {
	echo "=== S5: crash during snapshot->clone copy ==="
	cleanup_res pod/s5-clone pvc/s5-clone volumesnapshot/s5-snap pod/s5-src pvc/s5-src
	echo "--- source volume + 400 MiB of data + snapshot"
	apply_pod s5-src s5-src 2Gi block
	wait_pod_running s5-src || { verdict S5 1 "source never came up"; return 1; }
	local marker="s5-$RANDOM$RANDOM" srcmd5
	# random payload (NOT zeros): a half-written clone would be undetectable otherwise
	v "kubectl exec s5-src -- sh -c 'echo ${marker} | dd of=/dev/xblk bs=1k count=1 conv=fsync 2>/dev/null; dd if=/dev/urandom of=/dev/xblk bs=1M count=400 seek=64 conv=fsync 2>/dev/null'"
	srcmd5=$(v "kubectl exec s5-src -- dd if=/dev/xblk bs=1M skip=64 count=400 2>/dev/null | md5sum")
	echo "--- source payload md5: ${srcmd5}"
	v 'kubectl apply -f - <<EOT
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: s5-snap
spec:
  source:
    persistentVolumeClaimName: s5-src
EOT'
	local bound="" got
	for _ in $(seq 60); do
		[[ "$(v 'kubectl get volumesnapshot s5-snap -o jsonpath={.status.readyToUse} 2>/dev/null')" == true ]] && break
		sleep 5
	done
	[[ "$(v 'kubectl get volumesnapshot s5-snap -o jsonpath={.status.readyToUse} 2>/dev/null')" == true ]] || {
		verdict S5 1 "snapshot not ready"
		return 1
	}
	echo "--- cloning, killing 3s later (mid copy window)"
	apply_pod s5-clone s5-clone 2Gi block "  dataSource:
    apiGroup: snapshot.storage.k8s.io
    kind: VolumeSnapshot
    name: s5-snap"
	sleep 3
	power_kill
	boot_and_wait
	local rc=0
	# ideal (assumption 7): copy restarts from scratch and ends correct;
	# a half-written destination must not be served as ready.
	for _ in $(seq 48); do
		[[ "$(v 'kubectl get pvc s5-clone -o jsonpath={.status.phase} 2>/dev/null')" == Bound ]] && {
			bound=1
			break
		}
		sleep 5
	done
	[[ -n "$bound" ]] || echo "S5-note: clone pvc not Bound within 240s"
	wait_pod_running s5-clone 36 || echo "S5-note: clone pod not Running"
	got=$(v "timeout 20 kubectl exec s5-clone -- dd if=/dev/xblk bs=1k count=1 2>/dev/null" 2>/dev/null || true)
	if [[ -n "$bound" ]]; then
		[[ "$got" == "$marker" ]] || {
			echo "S5-note: clone served WRONG head (half-written destination?): got='${got}'"
			rc=1
		}
		clonemd5=$(v "timeout 120 kubectl exec s5-clone -- dd if=/dev/xblk bs=1M skip=64 count=400 2>/dev/null | md5sum" 2>/dev/null || true)
		[[ "$clonemd5" == "$srcmd5" ]] || {
			echo "S5-note: clone payload corrupt (half-written destination served?): got=${clonemd5} want=${srcmd5}"
			rc=1
		}
	fi
	echo "--- LV/dm state after clone retry:"
	lvs_state
	verdict S5 "$rc" "clone copy restarts from scratch and serves correct data (notes above)"
}

scenario_s6() {
	echo "=== S6: driver-pod kill with a mounted volume (no reboot) ==="
	cleanup_res pod/s6-app pvc/s6-thin pod/s6-new pvc/s6-new
	apply_pod s6-app s6-thin 2Gi fs
	wait_pod_running s6-app || { verdict S6 1 "app never came up"; return 1; }
	# background synced writer so we can observe I/O across the kill
	v "kubectl exec s6-app -- sh -c 'nohup sh -c \"i=0; while true; do i=\\\$((i+1)); echo \\\$i > /data/counter; sync; sleep 1; done\" >/dev/null 2>&1 &'"
	sleep 3
	local c1 c2
	c1=$(v "kubectl exec s6-app -- cat /data/counter")
	echo "--- deleting csi-node-plugin pod (I/O running; counter=${c1})"
	v "kubectl -n ${ns} get pods --no-headers | awk '/csi-node-plugin/ {print \$1}' | xargs -r kubectl -n ${ns} delete pod --wait=false"
	sleep 4
	c2=$(v "kubectl exec s6-app -- cat /data/counter 2>/dev/null || echo GONE")
	echo "--- counter while driver gone: ${c2} (was ${c1})"
	[[ "$c2" == GONE || "$c2" -le "$c1" ]] &&
		echo "S6-note: I/O stopped or pod lost while node plugin deleted"
	# new attach while node plugin is restarting
	apply_pod s6-new s6-new 2Gi fs
	if wait_pod_running s6-new 24; then
		echo "--- new volume attaches fine while node plugin restarts"
	else
		echo "S6-note: new attach delayed/failed while node plugin restarting"
		v 'kubectl get pod s6-new -o wide 2>&1 | tail -2
		   kubectl get events --sort-by=.lastTimestamp 2>/dev/null | tail -5; true'
	fi
	wait_drivers_ready
	# assumption 9: pod deletion after node-plugin kill -> zombie Terminating?
	echo "--- deleting s6-app (checking assumption 9: zombie Terminating)"
	if v 'kubectl delete pod s6-app --wait=true --timeout=15s' 2>&1; then
		echo "S6-obs: pod deletion COMPLETED (assumption 9 not reproduced in this window)"
	else
		echo "S6-obs: pod deletion BLOCKED -> zombie confirmed"
		v 'kubectl get pod s6-app 2>&1 | tail -2; true'
	fi
	# assumption 9b: kill node plugin *again* while s6-new is mounted, then
	# delete s6-new while the plugin is still down (the documented repro).
	v "kubectl -n ${ns} get pods --no-headers | awk '/csi-node-plugin/ {print \$1}' | xargs -r kubectl -n ${ns} delete pod --wait=false"
	v 'kubectl delete pod s6-new --wait=false'
	sleep 10
	if v 'timeout 12 kubectl get pod s6-new 2>/dev/null | grep -q Terminating'; then
		echo "S6-obs: s6-new stuck Terminating while node plugin restarting"
		v "kubectl get pod s6-new; kubectl -n ${ns} logs -l app=csi-node-plugin --tail=5 2>/dev/null; true"
	fi
	cleanup_res pod/s6-new pvc/s6-new
	verdict S6 0 "observations recorded (S6-note/S6-obs lines above)"
}

scenario_s7() {
	echo "=== S7: double crash — kill again before drivers are Ready ==="
	cleanup_res pod/s7-app pvc/s7-thin
	apply_pod s7-app s7-thin 2Gi fs
	wait_pod_running s7-app || { verdict S7 1 "app never came up"; return 1; }
	local marker="s7-$RANDOM$RANDOM"
	v "kubectl exec s7-app -- sh -c 'echo ${marker} > /data/hello; sync'"
	power_kill
	echo "--- boot #1, killing again as soon as ssh is up (k3s certainly not Ready)"
	start_vm
	wait_ssh
	power_kill
	echo "--- boot #2 (final)"
	boot_and_wait
	local rc=0 phase
	v 'kubectl get pods -n kubesan-system -o wide 2>&1 | tail -6; true'
	# k3s/etcd must still be functional
	v 'kubectl get --raw=/readyz >/dev/null 2>&1' || {
		echo "S7-note: apiserver not ready"
		rc=1
	}
	echo "--- k3s error log excerpt:"
	v 'journalctl -u k3s --no-pager 2>/dev/null | grep -icE "error|panic" || true'
	wait_pod_running s7-app 60 || true
	phase=$(v "kubectl get pod s7-app -o jsonpath={.status.phase} 2>/dev/null")
	[[ "$phase" == Running ]] || echo "S7-note: app pod phase=${phase}"
	[[ "$(v "kubectl exec s7-app -- cat /data/hello 2>/dev/null")" == "$marker" ]] || {
		echo "S7-note: data lost"
		rc=1
	}
	v "kubectl exec s7-app -- sh -c 'echo x >> /data/hello; sync'" 2>/dev/null || rc=1
	echo "--- driver CR state:"
	v 'kubectl get volumes.kubesan.gitlab.io -A --no-headers 2>/dev/null | wc -l
	   kubectl get thinpoollvs.kubesan.gitlab.io -A -o wide 2>/dev/null | head -3; true'
	verdict S7 "$rc" "double crash recovers, k3s+data intact (notes above)"
}

# ---------------------------------------------------------------------------

usage() {
	echo "usage: $0 <s1|s2|s3|s4|s5|s6|s7>" >&2
	exit 2
}

# scenarios start from a running, booted cluster; recover automatically
# if a previous run left the VM powered off.
"${vm_ctl}" status | grep -q "^running" || boot_and_wait

case "${1:-}" in
s1) scenario_s1 ;;
s2) scenario_s2 ;;
s3) scenario_s3 ;;
s4) scenario_s4 ;;
s5) scenario_s5 ;;
s6) scenario_s6 ;;
s7) scenario_s7 ;;
*) usage ;;
esac
