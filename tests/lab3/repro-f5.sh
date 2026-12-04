#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Regression test for the full-pool snapshot livelock (v0.17.0-beta
# ocp4bm UAT, issue #92 family):
# a snapshot requested against a FULL, DEACTIVATED per-PVC thin pool
# must converge, not livelock.  Repro sequence (the deterministic OCP
# finding): fill the volume past the autoextend threshold while the
# writer pod runs, delete the writer pod (the node controller then
# deactivates the thin LV and the pool), and only then take the
# snapshot.  Pre-fix, lvcreate --snapshot fired against the inactive
# pool, LVM refused with "free space in thin pool ... reached
# threshold" (exit 5 -> the bounded 10 s retry), and because usage can
# only be measured on an ACTIVE pool the autoextend pass never extended
# it: the VolumeSnapshot never reached readyToUse.  The fix activates
# the pool on demand for creation work pinned to the node, so the same
# reconcile measures, extends and creates the snapshot.
#
# lab's LVM (2.03.38) inline-extends thin pools at lvcreate time, so
# the refusing behaviour of the affected (RHCOS) builds is emulated
# with a wrapper around /usr/sbin/lvm that rejects snapshot creation
# while the pool is at or below a configured size - the same technique
# as pool-full-snapshot.sh (issue #92), with its own threshold file so
# the two scripts never interfere.  The wrapper is removed and the lab
# state cleaned up by this script.
#
# Beyond readiness this script pins the follow-up health: the snapshot
# clones (marker readable from a volume restored out of it) and the
# source volume still serves writes afterwards.
# Prints REPRO-F5 PASSED / REPRO-F5 FAILED (mirroring exit code).

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=lab3-lib.sh
source "${script_dir}/lab3-lib.sh"

pvc=f5-vol
srcpod=f5-writer
clonetest=f5-clone-test
vs=f5-snap
evidence_dir="${KUBUSAN_LAB3_EVIDENCE_DIR:-/tmp/lab3-repro-evidence}"
maxpool_file=/etc/kubusan-f5-maxpool
orig_threshold=""

on_nodes() { # <command-string>
	local cmd=$1 node
	for node in "${nodes[@]}"; do
		lab3_ssh "${node}" "${cmd}"
	done
}

# Wrapper installed on every node's /usr/sbin/lvm; the real multibit
# binary moves to /opt/kubusan-f5/lvm (same constraints as documented
# in pool-full-snapshot.sh).  $maxpool_file holds the refuse threshold
# (bytes, 0 = passthrough).
wrapper="$(mktemp)"
cat >"${wrapper}" <<WRAP
#!/bin/bash
# lab wrapper (F5 repro): emulate LVM builds without inline thin-pool
# extension: refuse snapshot creation while the target's thin pool is
# at or below the byte size in ${maxpool_file} (0 disables).
real=/opt/kubusan-f5/lvm
base=\$(basename "\$0")
max=\$(cat ${maxpool_file} 2>/dev/null || echo 0)
if [[ \$base != lvm ]]; then
	exec "\$real" "\$base" "\$@"
fi
snap=0
for a in "\$@"; do [[ \$a == --snapshot ]] && snap=1; done
if [[ \$snap == 1 && \$max =~ ^[0-9]+$ ]] && ((max > 0)); then
	target=\${@: -1}
	if [[ \$target == */* ]]; then
		pool=\$(\$real lvs -o pool_lv --noheadings "\$target" 2>/dev/null | tr -d ' ')
		if [[ -n \$pool ]]; then
			sz=\$(\$real lvs -o lv_size --noheadings --nosuffix --units b "\${target%%/*}/\$pool" 2>/dev/null | head -1 | cut -d. -f1 | tr -d ' ')
			if [[ -n \$sz && \$sz =~ ^[0-9]+$ ]] && ((sz <= max)); then
				echo "  Cannot create new thin volume, free space in thin pool \${target%%/*}/\$pool reached threshold." >&2
				exit 5
			fi
		fi
	fi
fi
exec \$real "\$@"
WRAP

install_lvm_wrapper() {
	on_nodes "sudo mkdir -p /opt/kubusan-f5 && sudo test -e /opt/kubusan-f5/lvm || sudo mv /usr/sbin/lvm /opt/kubusan-f5/lvm"
	local node
	for node in "${nodes[@]}"; do
		lab3_ssh "${node}" 'sudo tee /usr/sbin/lvm >/dev/null && sudo chmod +x /usr/sbin/lvm' <"${wrapper}"
	done
	on_nodes "echo 0 | sudo tee ${maxpool_file} >/dev/null"
}

remove_lvm_wrapper() {
	on_nodes "sudo grep -q 'lab wrapper (F5 repro)' /usr/sbin/lvm 2>/dev/null && sudo rm -f /usr/sbin/lvm;
		sudo test -e /opt/kubusan-f5/lvm && sudo mv /opt/kubusan-f5/lvm /usr/sbin/lvm;
		sudo rmdir /opt/kubusan-f5 2>/dev/null || true;
		sudo rm -f ${maxpool_file}" || true
}

set_maxpool() { # <bytes>
	on_nodes "echo $1 | sudo tee ${maxpool_file} >/dev/null"
}

pool_of_pvc() {
	lab3_ssh server "kubectl get pvc ${pvc} -o jsonpath={.spec.volumeName}"
}

pool_field() { # <pool> <field>: max across nodes (a pool active on one
	# node reports live usage there; other nodes report the last value
	# committed to metadata, "-" when nothing is known yet)
	local node value best=""
	for node in "${nodes[@]}"; do
		value=$(lab3_ssh "${node}" "sudo nsenter --target 1 --all lvs -o $2 --noheadings --nosuffix --units b kubusan/$1 2>/dev/null" |
			head -1 | cut -d. -f1 | tr -d ' ')
		[[ ${value} =~ ^[0-9]+$ ]] || continue
		[[ -z ${best} || ${value} -gt ${best} ]] && best=${value}
	done
	echo "${best}"
}

# auto-extend environment handling. The OCP finding crossed the
# threshold and deactivated the pool BEFORE the next 30 s poll, so no
# extension ever raced the create. A slow lab fill would do exactly
# that (measured: the pool grew 512 -> 616 MiB mid-fill and the
# snapshot was then refused nowhere), so during the fill the feature
# is off; it is re-enabled before the snapshot - pre-fix the
# deactivated pool is then still unmeasurable (livelock), fixed it
# activates and extends.
save_ds_env() {
	orig_threshold=$(lab3_ssh server "kubectl -n kubusan-system get ds node-controller-manager -o json |
		tr -d ' \\n' | grep -o 'KUBUSAN_AUTOEXTEND_THRESHOLD\",\"value\":\"[0-9.]*' |
		cut -d'\"' -f3 | head -1" || true)
	echo "original KUBUSAN_AUTOEXTEND_THRESHOLD: ${orig_threshold:-unset}"
}

set_ds_env() { # <rollout-wait: yes|no> <kubectl set env args...>
	local wait=$1
	shift
	if [[ ${wait} == yes ]]; then
		lab3_ssh server "kubectl -n kubusan-system set env daemonset/node-controller-manager $* &&
			kubectl -n kubusan-system rollout status daemonset/node-controller-manager --timeout=240s"
	else
		lab3_ssh server "kubectl -n kubusan-system set env daemonset/node-controller-manager $*"
	fi
}

# The lab guests DO run a working dmeventd with the thin plugin (the
# OCP finding came from RHCOS nodes that ship lvm2 WITHOUT any event
# plugins - journalctl evidence: dmeventd grew the fill pool 512 -> 616
# MiB mid-write). That host daemon would forever keep an active pool
# below the threshold during a lab fill, so the finding's premise -
# crossing the threshold with nobody healing it - requires silencing
# dmeventd for the fill/deactivation window. It can only act on active
# pools anyway, so it stays down until the very end (cleanup restores
# it) and the fixed build's convergence is driven purely by the driver.
quiet_dmeventd() {
	on_nodes 'sudo systemctl stop lvm2-monitor.service 2> /dev/null; sudo pkill -x dmeventd 2> /dev/null || true'
}

restore_dmeventd() {
	on_nodes 'sudo systemctl start lvm2-monitor.service 2> /dev/null || true'
}

dump_evidence() { # <stage>
	local stage=$1 pool
	mkdir -p "${evidence_dir}"
	pool="$(pool_of_pvc || true)"
	{
		echo "== evidence stage: ${stage} ($(date -Is)) image tag: ${image_tag}"
		echo "-- VolumeSnapshot"
		lab3_ssh server "kubectl get volumesnapshot ${vs} -o yaml" 2>&1 || true
		echo "-- thinpoollv ${pool}"
		lab3_ssh server "kubectl -n kubusan-system get thinpoollv ${pool} -o yaml" 2>&1 || true
		echo "-- pool state on server"
		lab3_ssh server "sudo nsenter --target 1 --all lvs -a -o lv_name,lv_size,lv_attr,data_percent,metadata_percent kubusan/${pool} 2>&1" || true
		echo "-- node controller log (threshold/activation lines)"
		lab3_ssh server "kubectl -n kubusan-system logs daemonset/node-controller-manager --prefix --since=10m" 2>&1 |
			grep -iE 'threshold|activate|snapshot|expanded' | tail -n 60 || true
	} >"${evidence_dir}/f5-${stage}.txt" 2>&1
	echo "evidence written to ${evidence_dir}/f5-${stage}.txt"
}

fail() { # <message>
	dump_evidence fail || true
	echo "REPRO-F5 FAILED: $*" >&2
	exit 1
}

cleanup() {
	set +o errexit
	lab3_ssh server "kubectl delete pod/${srcpod} pod/${clonetest} volumesnapshot/${vs} pvc/${pvc} pvc/f5-clone --ignore-not-found --wait=false"
	if [[ -n ${orig_threshold} ]]; then
		lab3_ssh server "kubectl -n kubusan-system set env daemonset/node-controller-manager KUBUSAN_AUTOEXTEND_THRESHOLD=${orig_threshold} KUBUSAN_AUTOEXTEND_DISABLED-" >/dev/null 2>&1
	else
		lab3_ssh server "kubectl -n kubusan-system set env daemonset/node-controller-manager KUBUSAN_AUTOEXTEND_THRESHOLD- KUBUSAN_AUTOEXTEND_DISABLED-" >/dev/null 2>&1
	fi
	restore_dmeventd
	remove_lvm_wrapper
	rm -f "${wrapper}"
}
trap cleanup EXIT
trap 'cleanup; trap - EXIT; exit 130' INT TERM

lab3_ssh server "kubectl get sc kubusan-thin >/dev/null" || {
	echo "FATAL: storage class kubusan-thin missing; run deploy.sh first" >&2
	exit 1
}

echo "==> installing the F5 lvm wrapper on all nodes (snapshot refusal at threshold)"
install_lvm_wrapper

# Idempotent: drop resources a previous (possibly failed) run left behind,
# fully, before recreating them.
lab3_ssh server "kubectl delete pod/${srcpod} pod/${clonetest} volumesnapshot/${vs} pvc/f5-clone pvc/${pvc} --ignore-not-found --wait=true --timeout=240s"

echo "==> freezing auto-extend (the OCP finding crossed the threshold between polls)"
save_ds_env
set_ds_env yes KUBUSAN_AUTOEXTEND_THRESHOLD=95 KUBUSAN_AUTOEXTEND_DISABLED=true

echo "==> creating a 512Mi thin volume with a writer pod and filling it past 95%"
lab3_ssh server "cat <<'YAML' | kubectl apply -f -
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: ${pvc}
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: kubusan-thin
  resources:
    requests:
      storage: 512Mi
---
apiVersion: v1
kind: Pod
metadata:
  name: ${srcpod}
spec:
  containers:
    - name: writer
      image: localhost/kubusan:${image_tag}
      command: [\"sleep\", \"infinity\"]
      volumeMounts: [{mountPath: /data, name: data}]
  volumes:
    - name: data
      persistentVolumeClaim: {claimName: ${pvc}}
YAML
	kubectl wait --for=jsonpath='{.status.phase}'=Bound pvc/${pvc} --timeout=240s &&
	kubectl wait --for=jsonpath='{.status.phase}'=Running pod/${srcpod} --timeout=240s"

echo "==> silencing host dmeventd (the finding's premise: no host-side healer)"
quiet_dmeventd
lab3_ssh server "kubectl exec ${srcpod} -- sh -c 'echo f5-marker > /data/marker'"
# Fill close to the ext4 capacity (the journal + metadata eat ~22 MiB
# of the 512 MiB, so the last write may legitimately end in ENOSPC);
# conv=fsync + sync are REQUIRED: with ext4 delayed allocation an
# unflushed dd never reaches the thin pool and its data_percent stays
# far below what the file size suggests (measured 83% for a 460 MiB
# unflushed file). The exact 95% crossing is verified and topped up
# below.
lab3_ssh server "kubectl exec ${srcpod} -- dd if=/dev/zero of=/data/fill bs=1M count=460 conv=fsync status=none" || true
lab3_ssh server "kubectl exec ${srcpod} -- sync" || true

pool="$(pool_of_pvc)"
# The fill is only meaningful once the pool's DATA usage is at or above
# the autoextend threshold (95% default): lvcreate's refusal is then
# exactly the OCP condition.  Top up in 8 MiB steps if ext4 overhead
# kept it below.
usage="$(pool_field "${pool}" data_percent | cut -d. -f1)"
for _ in $(seq 8); do
	[[ -n ${usage} && ${usage} -ge 95 ]] && break
	lab3_ssh server "kubectl exec ${srcpod} -- dd if=/dev/zero of=/data/fill bs=1M count=8 conv=notrunc,fsync seek=\$((460 + ${_} * 8)) status=none" 2> /dev/null || true
	usage="$(pool_field "${pool}" data_percent | cut -d. -f1)"
done
if [[ -z ${usage} || ${usage} -lt 95 ]]; then
	fail "pool ${pool} data usage is ${usage:-unreadable}% after filling; the fill never crossed the autoextend threshold"
fi
sz0="$(pool_field "${pool}" lv_size)"
echo "pool ${pool} at ${sz0} bytes, data usage ${usage}%"

echo "==> removing the writer pod and waiting for the pool to deactivate"
lab3_ssh server "kubectl delete pod/${srcpod} --wait=true --timeout=240s"
deactivated=""
for _ in $(seq 60); do
	if [[ -z "$(lab3_ssh server "kubectl -n kubusan-system get thinpoollv ${pool} -o jsonpath={.status.activeOnNode}" 2>/dev/null)" ]]; then
		deactivated=yes
		break
	fi
	sleep 5
done
[[ ${deactivated} == yes ]] || fail "pool ${pool} never deactivated after the writer left"
# All nodes must now report the pool LV inactive; if dm shows it active
# anywhere, the preconditions of the finding are not met.
for node in "${nodes[@]}"; do
	# Quoted select; dmsetup's "No devices found" fallback sentence (the
	# quiesced node, stdout rc0) is not a report row either - same trap
	# the dm.IsLvmActive fix (F5) addresses on the driver side.
	out="$(lab3_ssh "${node}" "sudo nsenter --target 1 --all dmsetup info --select \"vg_name=kubusan && lv_name=${pool}\" --columns --noheadings" 2> /dev/null |
		grep -v '^No devices found$' || true)"
	if [[ -n ${out} ]]; then
		fail "pool ${pool} still active on ${node} after the writer left"
	fi
done
echo "pool ${pool} is inactive on all nodes"

echo "==> re-enabling auto-extend, then requesting the snapshot against the full, deactivated pool"
set_ds_env yes KUBUSAN_AUTOEXTEND_DISABLED-
set_maxpool "${sz0}"
lab3_ssh server "cat <<'YAML' | kubectl apply -f -
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: ${vs}
spec:
  volumeSnapshotClassName: kubusan.io
  source:
    persistentVolumeClaimName: ${pvc}
YAML"
vs_ready=""
for _ in $(seq 60); do
	if lab3_ssh server "kubectl get volumesnapshot ${vs} -o jsonpath={.status.readyToUse}" | grep -q true; then
		vs_ready=yes
		break
	fi
	sleep 5
done
if [[ ${vs_ready} != yes ]]; then
	# The finding verbatim: the create fires against the inactive pool,
	# hits the threshold refusal, and autoextend never measures or
	# extends an inactive pool - the bounded retry livelocks.
	dump_evidence livelock
	# Both phrasings: the raw LVM refusal ("reached threshold") and the
	# driver's own retry-log line ("at its space threshold").
	lab3_ssh server "kubectl -n kubusan-system logs daemonset/node-controller-manager --since=5m" 2> /dev/null |
		grep -cE 'reached threshold|at its space threshold' > "${evidence_dir}/f5-threshold-hits.txt" 2> /dev/null || true
	echo "   threshold-refusal log lines in the last 5 m: $(cat "${evidence_dir}/f5-threshold-hits.txt" 2>/dev/null || echo '?')" >&2
	fail "VolumeSnapshot ${vs} never became readyToUse - livelock on the deactivated full pool (F5)"
fi
echo "snapshot ${vs} readyToUse"

sz1="$(pool_field "${pool}" lv_size)"
if [[ -z ${sz1} || ! ${sz1} =~ ^[0-9]+$ ]] || ((sz1 <= sz0)); then
	fail "pool ${pool} became ready but was never extended (got '${sz1}', was '${sz0}')"
fi
echo "pool ${pool} extended from $((sz0 / 1048576)) MiB to $((sz1 / 1048576)) MiB"

echo "==> clone from the snapshot must carry the data"
lab3_ssh server "cat <<'YAML' | kubectl apply -f -
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: f5-clone
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: kubusan-thin
  dataSource:
    apiGroup: snapshot.storage.k8s.io
    kind: VolumeSnapshot
    name: ${vs}
  resources:
    requests:
      storage: 512Mi
---
apiVersion: v1
kind: Pod
metadata:
  name: ${clonetest}
spec:
  containers:
    - name: t
      image: localhost/kubusan:${image_tag}
      command: [\"sleep\", \"infinity\"]
      volumeMounts: [{mountPath: /data, name: data}]
  volumes:
    - name: data
      persistentVolumeClaim: {claimName: f5-clone}
YAML
	kubectl wait --for=jsonpath='{.status.phase}'=Bound pvc/f5-clone --timeout=240s &&
	kubectl wait --for=jsonpath='{.status.phase}'=Running pod/${clonetest} --timeout=240s"
marker="$(lab3_ssh server "kubectl exec ${clonetest} -- cat /data/marker" 2> /dev/null || true)"
[[ ${marker} == f5-marker ]] || fail "clone from the snapshot lost data (marker: '${marker}')"
echo "clone reads back f5-marker"

echo "==> source volume still healthy: re-attach and write"
lab3_ssh server "cat <<'YAML' | kubectl apply -f -
apiVersion: v1
kind: Pod
metadata:
  name: ${srcpod}
spec:
  containers:
    - name: writer
      image: localhost/kubusan:${image_tag}
      command: [\"sleep\", \"infinity\"]
      volumeMounts: [{mountPath: /data, name: data}]
  volumes:
    - name: data
      persistentVolumeClaim: {claimName: ${pvc}}
YAML
	kubectl wait --for=jsonpath='{.status.phase}'=Running pod/${srcpod} --timeout=240s"
lab3_ssh server "kubectl exec ${srcpod} -- sh -c 'echo after-f5 >> /data/marker && cat /data/marker'" |
	grep -q "after-f5" || fail "source volume ${pvc} not writable after the snapshot"
echo "source volume healthy"

dump_evidence pass || true

echo "==> cleaning up"
cleanup
trap - EXIT
lab3_ssh server "kubectl delete pod/${srcpod} pod/${clonetest} volumesnapshot/${vs} pvc/${pvc} pvc/f5-clone --wait=true --timeout=240s"
echo "REPRO-F5 PASSED"
