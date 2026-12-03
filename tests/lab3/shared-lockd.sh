#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Shared-VG scenario (Tier T2, issue #138): proves the containerized
# lock stack end to end.  The lock daemons (sanlock + lvmlockd under
# one supervisor) run in the dedicated kubusan-lockd DaemonSet - no
# host installs anything.  On the SECOND lab LUN (lun1, strictly
# separate from the plain kubusan VG on lun0 that smoke.sh depends on)
# the script creates a --shared VG out of band, exactly like an
# administrator with real SAN hardware would, and then shows that a
# StorageClass on that VG works: provisioning, IO, a node handoff (the
# sanlock lease moves with the volume), snapshot and clone.
#
# Devices-file note: the driver runs its LVM commands with
# --devicesfile <vg>, which LVM rejects outright while that file is
# missing.  The node controllers notice and run vgimportdevices for
# unknown VGs themselves, so this script creates the VG with plain
# vgcreate and leaves device-file bookkeeping to the driver.
#
# Prerequisites: build-cluster.sh + deploy.sh have run and the VMs are
# up (vm3-ctl.sh all start).  Prints SHARED LOCKD PASSED on success.

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=lab3-lib.sh
source "${script_dir}/lab3-lib.sh"

vg=kubusan-shared
fail() { echo "SHARED LOCKD FAILED: $*" >&2; exit 1; }

lockd_pod() { # <node> -> the kubusan-lockd pod running there
	local pod
	pod=$(lab3_ssh server "kubectl -n kubusan-system get pods \
		-l app.kubernetes.io/component=lockd \
		--field-selector spec.nodeName=${1} \
		-o jsonpath='{.items[0].metadata.name}'" 2>/dev/null) || true
	[[ -n "${pod}" ]] || { echo "no kubusan-lockd pod on ${1}" >&2; return 1; }
	echo "${pod}"
}

# --- 0) the lock stack must already run on every node from the lock DS ----
# (deploy.sh brought the DaemonSets up; the lockd container started
# sanlock + lvmlockd because no host daemon answered on /run/lvm.)
for node in "${nodes[@]}"; do
	wait_ssh "${node}" 20 || fail "node ${node} not reachable (vm3-ctl.sh all start?)"
	for daemon in sanlock lvmlockd; do
		lab3_ssh "${node}" "pgrep -x ${daemon} >/dev/null" ||
			fail "${daemon} is not running on ${node} (kubusan-lockd pod?)"
	done
done
echo "=== sanlock + lvmlockd running on all ${#nodes[@]} nodes (kubusan-lockd DaemonSet)"

# host_id provisioning: the ConfigMap carries one entry per node and the
# hosts' lvmlocal.conf files agree with it.
ids=$(lab3_ssh server 'kubectl -n kubusan-system get configmap kubusan-host-ids -o jsonpath="{.data}"')
for node in "${nodes[@]}"; do
	[[ "${ids}" == *"${node}"* ]] || fail "host-id ConfigMap lacks ${node}: ${ids}"
	lab3_ssh "${node}" "sudo grep -Eq '^[[:space:]]*host_id[[:space:]]*=[[:space:]]*[0-9]+' /etc/lvm/lvmlocal.conf" ||
		fail "${node}: no host_id in /etc/lvm/lvmlocal.conf"
done
echo "=== host_id ConfigMap and per-node lvmlocal.conf present"

# The lock pod's own lvmlockctl must reach its daemon through the shared
# /run/lvm socket.
for node in "${nodes[@]}"; do
	lab3_ssh server "kubectl -n kubusan-system exec $(lockd_pod "${node}") -c lockd -- lvmlockctl --info" >/dev/null ||
		fail "lvmlockctl cannot reach the daemon on ${node}"
done
echo "=== lvmlockd control socket live on all nodes"

# --- 1) a shared VG the "administrator" creates out of band ---------------
ensure_lun1

# Deterministic setup: drop everything a previous (possibly interrupted)
# run left behind.  Driver objects go FIRST - their finalizers release
# LVs against the live VG - and only then may the VG be recreated (an
# older run may also have used a smaller LUN geometry).
vg_objects() { # <volume|thinpoollv> -> names of objects of ${vg}
	lab3_ssh server "kubectl -n kubusan-system get $1s -o custom-columns=n:.metadata.name,vg:.spec.vgName --no-headers" 2>/dev/null |
		awk -v vg="${vg}" '$2 == vg {print $1}'
}
drop_objects() { # <volume|thinpoollv>
	local names
	names=$(vg_objects "$1" | tr '\n' ' ')
	[[ -z "${names// /}" ]] && return 0
	echo "dropping leftover $1 object(s) of ${vg}: ${names}"
	# shellcheck disable=SC2086 # names is a word list on purpose
	lab3_ssh server "kubectl -n kubusan-system delete $1s ${names} --wait=false --ignore-not-found" >/dev/null
	for _ in $(seq 60); do
		[[ -z "$(vg_objects "$1" | tr '\n' ' ')" ]] && return 0
		sleep 5
	done
	fail "leftover $1 objects of ${vg} would not go away (check their finalizers)"
}
lab3_ssh server 'kubectl delete pod shared-pod shared-pod2 clone-pod clone-pod2 --wait=true --timeout=120s --ignore-not-found;
	kubectl delete volumesnapshot shared-snap --wait=true --timeout=120s --ignore-not-found;
	kubectl delete pvc shared-pvc shared-clone --wait=true --timeout=120s --ignore-not-found;
	kubectl delete storageclass kubusan-shared-thin --ignore-not-found' >/dev/null
drop_objects volume
drop_objects thinpoollv
# vgs mixes advisory lines ("Reading VG ... without a lock") into
# stdout and pads the vg_name column, so match the name as its own
# trimmed line instead of comparing the raw output.
if lab3_ssh server "sudo lvm vgs --config 'global { use_lvmlockd = 1 }' --noheadings -o vg_name" 2>/dev/null |
	grep -qE "^[[:space:]]*${vg}[[:space:]]*$"; then
	# sanlock VGs may only be removed with every host's lockspace
	# stopped; the finalizers above deactivated the LVs, this releases
	# the lockspaces themselves.  vgremove then needs the lockspace
	# running locally (the "Global lock" it takes lives in it), and
	# sanlock refuses while the on-disk host table still shows a host
	# that died without releasing its token ("unknown host state
	# (wait and retry)") - that clears within ~20s as the delta-lease
	# owner takes the token over, so retry.
	for node in "${nodes[@]}"; do
		lab3_ssh "${node}" "sudo lvm vgchange --config 'global { use_lvmlockd = 1 }' --lockstop ${vg}" 2>/dev/null || true
	done
	lab3_ssh server "sudo lvm vgchange --config 'global { use_lvmlockd = 1 }' --lock-start ${vg}" >/dev/null 2>&1 || true
	dropped=no
	for _ in $(seq 10); do
		lab3_ssh server "sudo lvm vgremove --config 'global { use_lvmlockd = 1 }' -f ${vg}" >/dev/null 2>&1 && { dropped=yes; break; }
		sleep 5
	done
	[[ "${dropped}" == yes ]] ||
		fail "could not drop the leftover ${vg} (manual cleanup needed on the lab hosts)"
fi
# vgcreate --shared talks to the lock daemon for the initial lock:
# this step doubles as proof that HOST lvm clients work against the
# CONTAINER daemon over /run/lvm/lvmlockd.socket.  The host's plain
# lvm needs the one-off --config flag (its own lvm.conf is NOT
# touched - KubuSAN injects the same block into all of its commands).
lab3_ssh server "sudo pvcreate -ff -y ${lun1_byid} && sudo lvm vgcreate --config 'global { use_lvmlockd = 1 }' --shared ${vg} ${lun1_byid}" >/dev/null ||
	fail "vgcreate --shared failed on server"
for node in "${nodes[@]}"; do
	lab3_ssh "${node}" "sudo lvm vgs --config 'global { use_lvmlockd = 1 }' --shared --noheadings -o vg_name --select vg_name=${vg}" |
		grep -q "${vg}" || fail "${node}: shared VG ${vg} not visible"
done
echo "=== shared VG ${vg} recreated and visible on all nodes (host lvm via the lock pod daemon)"

# --- 2) a StorageClass on the shared VG + the workload --------------------
lab3_ssh server "KUBUSAN_LAB3_IMAGE_TAG=${image_tag} VG=${vg} bash -s" <<'REMOTE'
set -o errexit -o pipefail -o nounset
img="localhost/kubusan:${KUBUSAN_LAB3_IMAGE_TAG:-lab3}"
fail() { echo "SHARED LOCKD FAILED: $*" >&2; exit 1; }

cleanup() {
  local r
  for r in "$@"; do
    kubectl delete "$r" --wait=true --timeout=90s --ignore-not-found ||
      kubectl delete "$r" --force --grace-period=0 --wait=false --ignore-not-found || true
  done
}
cleanup pod/shared-pod pod/shared-pod2 pvc/shared-pvc volumesnapshot/shared-snap \
        pvc/shared-clone pod/clone-pod

kubectl apply -f - <<EOF
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: kubusan-shared-thin
provisioner: kubusan.io
parameters:
  lvmVolumeGroup: ${VG}
  mode: Thin
allowVolumeExpansion: true
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: shared-pvc
spec:
  accessModes: [ReadWriteOnce]
  volumeMode: Block
  storageClassName: kubusan-shared-thin
  resources:
    requests:
      storage: 1Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: shared-pod
spec:
  nodeSelector:
    kubernetes.io/hostname: agent1
  containers:
    - name: t
      image: ${img}
      command: ["sleep", "3600"]
      volumeDevices: [{name: d, devicePath: /dev/xblk}]
  volumes:
    - name: d
      persistentVolumeClaim: {claimName: shared-pvc}
EOF

for _ in $(seq 96); do
  [[ "$(kubectl get pod shared-pod -o jsonpath={.status.phase} 2>/dev/null)" == Running ]] && break
  sleep 5
done
[[ "$(kubectl get pod shared-pod -o jsonpath={.status.phase})" == Running ]] ||
  { echo "shared-pod not Running:"; kubectl get events --sort-by=.lastTimestamp | tail -10; exit 1; }
kubectl exec shared-pod -- dd if=/dev/zero of=/dev/xblk count=1 bs=1M status=none
kubectl exec shared-pod -- sh -c 'echo shared-lock-data | dd of=/dev/xblk bs=1 count=17 conv=notrunc status=none'
echo "=== provisioned and written on the shared VG"
REMOTE

# Once a driver object names the VG, every node controller lock-starts
# it; every lock pod must list the lockspace.
for node in "${nodes[@]}"; do
	for _ in $(seq 24); do
		lab3_ssh server "kubectl -n kubusan-system exec $(lockd_pod "${node}") -c lockd -- lvmlockctl --info" 2>/dev/null |
			grep -q "${vg}" && break
		sleep 5
	done
	lab3_ssh server "kubectl -n kubusan-system exec $(lockd_pod "${node}") -c lockd -- lvmlockctl --info" |
		grep -q "${vg}" || fail "${node}: lockspace ${vg} not started (node-controller events?)"
done
echo "=== lockspace ${vg} started on all nodes"

# --- 3) handoff: same volume, other node ----------------------------------
lab3_ssh server "KUBUSAN_LAB3_IMAGE_TAG=${image_tag} bash -s" <<'REMOTE'
set -o errexit -o pipefail -o nounset
img="localhost/kubusan:${KUBUSAN_LAB3_IMAGE_TAG:-lab3}"
fail() { echo "SHARED LOCKD FAILED: $*" >&2; exit 1; }

kubectl delete pod shared-pod --wait=true --timeout=120s
kubectl apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: shared-pod2
spec:
  nodeSelector:
    kubernetes.io/hostname: agent2
  containers:
    - name: t
      image: ${img}
      command: ["sleep", "3600"]
      volumeDevices: [{name: d, devicePath: /dev/xblk}]
  volumes:
    - name: d
      persistentVolumeClaim: {claimName: shared-pvc}
EOF
for _ in $(seq 96); do
  [[ "$(kubectl get pod shared-pod2 -o jsonpath={.status.phase} 2>/dev/null)" == Running ]] && break
  sleep 5
done
[[ "$(kubectl get pod shared-pod2 -o jsonpath={.status.phase})" == Running ]] ||
  { echo "shared-pod2 not Running:"; kubectl get events --sort-by=.lastTimestamp | tail -10; exit 1; }
kubectl exec shared-pod2 -- sh -c 'dd if=/dev/xblk bs=1 count=17 status=none | grep -q shared-lock-data' ||
  fail "data written on agent1 not readable on agent2 through the shared VG"
echo "=== volume moved agent1 -> agent2 with its data (sanlock lease handoff)"
REMOTE

# --- 4) snapshot + clone on the shared VG ---------------------------------
lab3_ssh server "KUBUSAN_LAB3_IMAGE_TAG=${image_tag} bash -s" <<'REMOTE'
set -o errexit -o pipefail -o nounset
img="localhost/kubusan:${KUBUSAN_LAB3_IMAGE_TAG:-lab3}"
fail() { echo "SHARED LOCKD FAILED: $*" >&2; exit 1; }

kubectl apply -f - <<EOF
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: shared-snap
spec:
  source:
    persistentVolumeClaimName: shared-pvc
EOF
for _ in $(seq 120); do
  [[ "$(kubectl get volumesnapshot shared-snap -o jsonpath={.status.readyToUse} 2>/dev/null)" == true ]] && break
  sleep 5
done
[[ "$(kubectl get volumesnapshot shared-snap -o jsonpath={.status.readyToUse})" == true ]] ||
  { echo "snapshot not ready:"; kubectl get volumesnapshot shared-snap -o yaml | tail -20; exit 1; }
kubectl apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: shared-clone
spec:
  accessModes: [ReadWriteOnce]
  volumeMode: Block
  storageClassName: kubusan-shared-thin
  resources:
    requests:
      storage: 1Gi
  dataSource:
    apiGroup: snapshot.storage.k8s.io
    kind: VolumeSnapshot
    name: shared-snap
---
apiVersion: v1
kind: Pod
metadata:
  name: clone-pod
spec:
  nodeSelector:
    kubernetes.io/hostname: server
  containers:
    - name: t
      image: ${img}
      command: ["sleep", "3600"]
      volumeDevices: [{name: d, devicePath: /dev/xblk}]
  volumes:
    - name: d
      persistentVolumeClaim: {claimName: shared-clone}
EOF
for _ in $(seq 96); do
  [[ "$(kubectl get pod clone-pod -o jsonpath={.status.phase} 2>/dev/null)" == Running ]] && break
  sleep 5
done
[[ "$(kubectl get pod clone-pod -o jsonpath={.status.phase})" == Running ]] ||
  { echo "clone-pod not Running:"; kubectl get events --sort-by=.lastTimestamp | tail -10; exit 1; }
kubectl exec clone-pod -- sh -c 'dd if=/dev/xblk bs=1 count=17 status=none | grep -q shared-lock-data' ||
  fail "clone does not carry the snapshot content"
echo "=== snapshot + clone on the shared VG verified"
REMOTE

# --- 5) teardown: leave nothing behind -------------------------------------
lab3_ssh server 'kubectl delete pod shared-pod2 clone-pod --wait=true --timeout=120s --ignore-not-found;
	kubectl delete volumesnapshot shared-snap --wait=true --timeout=120s --ignore-not-found;
	kubectl delete pvc shared-pvc shared-clone --wait=true --timeout=120s --ignore-not-found;
	kubectl delete storageclass kubusan-shared-thin --ignore-not-found'
# Wait until the driver removed all LVs, then drop the VG like the
# administrator who created it would.
for _ in $(seq 60); do
	lvn=$(lab3_ssh server "sudo lvm lvs --config 'global { use_lvmlockd = 1 }' --noheadings -o lv_name ${vg}" 2>/dev/null |
		grep -vcE 'Reading|WARNING' || true)
	[[ "${lvn}" == "0" ]] && break
	sleep 5
done
# vgremove of a sanlock VG requires every host to have stopped the
# lockspace - KubuSAN never stops one on its own (a started lockspace
# stays until the pod goes away), so do it on all nodes first; then the
# same local lock-start + retry dance as the reset step above.
for node in "${nodes[@]}"; do
	lab3_ssh "${node}" "sudo lvm vgchange --config 'global { use_lvmlockd = 1 }' --lockstop ${vg}" 2>/dev/null || true
done
lab3_ssh server "sudo lvm vgchange --config 'global { use_lvmlockd = 1 }' --lock-start ${vg}" >/dev/null 2>&1 || true
dropped=no
for _ in $(seq 10); do
	lab3_ssh server "sudo lvm vgremove --config 'global { use_lvmlockd = 1 }' -f ${vg}" >/dev/null 2>&1 && { dropped=yes; break; }
	sleep 5
done
[[ "${dropped}" == yes ]] ||
	fail "teardown of ${vg} failed (manual cleanup needed on the lab hosts)"
lab3_ssh server "sudo pvremove -f ${lun1_byid}" ||
	fail "pvremove of ${lun1_byid} failed"
# The driver may have populated its --devicesfile copies on the hosts;
# the VG is gone, the files are dead weight.
for node in "${nodes[@]}"; do
	lab3_ssh "${node}" "sudo rm -f /etc/lvm/devices/${vg}" || true
done
echo "=== ${vg} removed; lun1 is empty again"

# The plain VG must be untouched by all of this (the point of the
# separate LUN): a quick health check mirroring smoke.sh's assumption.
lab3_ssh server "sudo vgs kubusan --devicesfile kubusan --noheadings -o vg_name" | grep -q kubusan ||
	fail "the plain kubusan VG is not intact after the shared scenario"

echo "SHARED LOCKD PASSED"
