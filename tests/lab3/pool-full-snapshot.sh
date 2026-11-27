#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Regression test for issue #92 (multi-node lab, Tier T2): a thin pool
# that refuses new volumes with "free space ... reached threshold" must
# (a) self-heal - the pool controller extends the pool instead of
# livelocking on the failing lvcreate - and (b) not leak the internal
# Snapshot CR when external-snapshotter abandons an unbound create and
# the user deletes the VolumeSnapshot.
#
# lab's LVM (2.03.38) inline-extends thin pools at lvcreate time, so the
# refusing behaviour is emulated with a small wrapper around /usr/sbin/lvm
# that rejects snapshot creation while the pool is at or below a
# configurable size - exactly how older LVM builds (e.g. on RHCOS)
# behave. The wrapper is removed and the lab state cleaned up again by
# this script. Prints POOL-FULL SNAPSHOT PASSED on success.

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=lab3-lib.sh
source "${script_dir}/lab3-lib.sh"

pvc=pool92-vol
srcpod=pool92-src
vs_ok=pool92-snap
vs_orphan=pool92-orphan
maxpool_file=/etc/kubusan-issue92-maxpool
# Refuse far beyond any size the fix may grow to: keeps creates failing
# for the orphan scenario.
size_stuck=1073741824

on_nodes() { # <command-string>
	local cmd=$1 node
	for node in "${nodes[@]}"; do
		lab3_ssh "${node}" "${cmd}"
	done
}

# Wrapper installed on every node's /usr/sbin/lvm; the real multibit
# binary moves to /opt/kubusan-issue92/lvm. Two constraints: LVM only
# recognizes its subcommands under the basename "lvm" (renaming is out),
# and PATH (inherited through nsenter) searches /usr/local/sbin BEFORE
# /usr/sbin, so the stashed binary must live off the default PATH.
# $maxpool_file holds the refuse threshold (bytes, 0 = passthrough) so
# the test can drive phases without touching the wrapper itself.
wrapper="$(mktemp)"
cat >"${wrapper}" <<WRAP
#!/bin/bash
# lab wrapper (issue #92): emulate LVM builds without inline thin-pool
# extension: refuse snapshot creation while the target's thin pool is at
# or below the byte size in ${maxpool_file} (0 disables).
real=/opt/kubusan-issue92/lvm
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
	on_nodes "sudo mkdir -p /opt/kubusan-issue92 && sudo test -e /opt/kubusan-issue92/lvm || sudo mv /usr/sbin/lvm /opt/kubusan-issue92/lvm"
	local node
	for node in "${nodes[@]}"; do
		lab3_ssh "${node}" 'sudo tee /usr/sbin/lvm >/dev/null && sudo chmod +x /usr/sbin/lvm' <"${wrapper}"
	done
	on_nodes "echo 0 | sudo tee ${maxpool_file} >/dev/null"
}

remove_lvm_wrapper() {
	on_nodes "sudo grep -q 'lab wrapper (issue #92)' /usr/sbin/lvm 2>/dev/null && sudo rm -f /usr/sbin/lvm;
		sudo test -e /opt/kubusan-issue92/lvm && sudo mv /opt/kubusan-issue92/lvm /usr/sbin/lvm;
		sudo rmdir /opt/kubusan-issue92 2>/dev/null || true;
		sudo rm -f ${maxpool_file}" || true
}

set_maxpool() { # <bytes>
	on_nodes "echo $1 | sudo tee ${maxpool_file} >/dev/null"
}

pool_lv_name() {
	# Thin mode gives every volume its own thin pool named after the
	# volume CR, whose name is the PV name of the claim.
	lab3_ssh server "kubectl get pvc ${pvc} -o jsonpath={.spec.volumeName}"
}

cleanup() {
	set +o errexit
	lab3_ssh server "kubectl delete volumesnapshot/${vs_orphan} volumesnapshot/${vs_ok} --wait=false;
		kubectl delete pod/${srcpod} pvc/${pvc} --wait=false"
	remove_lvm_wrapper
	rm -f "${wrapper}"
}
trap cleanup EXIT
trap 'cleanup; trap - EXIT; exit 130' INT TERM

lab3_ssh server "kubectl get sc kubusan-thin >/dev/null" || {
	echo "FATAL: storage class kubusan-thin missing; run deploy.sh first" >&2
	exit 1
}

echo "==> installing issue #92 lvm wrapper on all nodes"
install_lvm_wrapper

echo "==> setting the autoextend threshold to 85% so a bounded fill suffices"
lab3_ssh server "kubectl -n kubusan-system set env daemonset/node-controller-manager \
	KUBUSAN_AUTOEXTEND_THRESHOLD=85 &&
	kubectl -n kubusan-system rollout status daemonset/node-controller-manager --timeout=240s"

echo "==> creating a thin volume and filling it"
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
    - name: src
      image: localhost/kubusan:${image_tag}
      command: [\"sleep\", \"infinity\"]
      volumeMounts: [{mountPath: /data, name: data}]
  volumes:
    - name: data
      persistentVolumeClaim: {claimName: ${pvc}}
YAML
	kubectl wait --for=jsonpath='{.status.phase}'=Bound pvc/${pvc} --timeout=240s &&
	kubectl wait --for=jsonpath='{.status.phase}'=Running pod/${srcpod} --timeout=240s"
# Fill to just BELOW the autoextend threshold (~82% of the pool's data
# including file system overhead) while the pool is still its initial
# size - both drivers' periodic checks stay idle here.
lab3_ssh server "kubectl exec ${srcpod} -- dd if=/dev/zero of=/data/fill bs=1M count=400 status=none"

echo "==> pool full: snapshot must self-heal by extending the pool"
pool=$(pool_lv_name)
sz0=$(lab3_ssh server "sudo nsenter --target 1 --all lvs -o lv_size --noheadings --nosuffix --units b kubusan/${pool} |
	cut -d. -f1 | tr -d ' '" | head -1)
echo "pool ${pool} at ${sz0} bytes; refusing snapshots at that size"
set_maxpool "${sz0}"
lab3_ssh server "cat <<'YAML' | kubectl apply -f -
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: ${vs_ok}
spec:
  volumeSnapshotClassName: kubusan.io
  source:
    persistentVolumeClaimName: ${pvc}
YAML"
# The real-world livelock: bursty writes cross the threshold between two
# pool polls, so the snapshot create is the first to meet "pool full".
# Wait until the create is demonstrably pending in the pool (snapshot
# thin LV content present), then cross - the extended create loop must
# pick it up on its next bounded retry.
for _ in $(seq 12); do
	if lab3_ssh server "kubectl -n kubusan-system get thinpoollvs ${pool} -o yaml | grep -q Snapshot"; then
		break
	fi
	sleep 5
done
lab3_ssh server "kubectl exec ${srcpod} -- dd if=/dev/zero of=/data/fill bs=1M count=25 seek=400 status=none"
vs_ready=""
for _ in $(seq 36); do
	if lab3_ssh server "kubectl get volumesnapshot ${vs_ok} -o jsonpath={.status.readyToUse}" | grep -q true; then
		vs_ready=yes
		break
	fi
	sleep 5
done
if [[ ${vs_ready} != yes ]]; then
	echo "FAIL: snapshot never became ready - livelock at pool full (issue #92)" >&2
	lab3_ssh server "kubectl -n kubusan-system logs daemonset/node-controller-manager --prefix --since=5m" >&2 || true
	exit 1
fi
echo "snapshot ${vs_ok} Ready"

pool=$(pool_lv_name)
sz=$(on_nodes "sudo nsenter --target 1 --all lvs -o lv_size --noheadings --nosuffix --units b kubusan/${pool} 2>/dev/null" |
	cut -d. -f1 | tr -d ' ' | sort -rn | head -1)
if [[ -z ${sz} || ! ${sz} =~ ^[0-9]+$ ]] || ((sz <= sz0)); then
	echo "FAIL: pool ${pool} never extended beyond its full size (got '${sz}', was '${sz0}')" >&2
	exit 1
fi
echo "pool ${pool} extended from $((sz0 / 1048576)) MiB to $((sz / 1048576)) MiB"
lab3_ssh server "kubectl -n kubusan-system logs daemonset/node-controller-manager --since=5m |
	grep -m2 'expanded thin pool'"

echo "==> abandoned create: deleting the VolumeSnapshot must reclaim the orphaned CR"
set_maxpool "${size_stuck}"
lab3_ssh server "cat <<'YAML' | kubectl apply -f -
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: ${vs_orphan}
spec:
  volumeSnapshotClassName: kubusan.io
  source:
    persistentVolumeClaimName: ${pvc}
YAML"
orphan_cr=""
for _ in $(seq 24); do
	orphan_cr=$(lab3_ssh server "kubectl get snapshots.kubusan.io -A --no-headers \
		-o custom-columns=NS:.metadata.namespace,N:.metadata.name,B:.spec.binding |
		awk -v b=default/${vs_orphan} '\$3 == b {print \$1 \"/\" \$2; exit}'")
		if [[ -n ${orphan_cr} ]]; then break; fi
	sleep 5
done
if [[ -z ${orphan_cr} ]]; then
	echo "FAIL: no internal Snapshot CR bound to ${vs_orphan} appeared" >&2
	exit 1
fi
echo "internal CR ${orphan_cr} exists while the external create is stuck"

lab3_ssh server "kubectl delete volumesnapshot ${vs_orphan} --wait=false"
for _ in $(seq 36); do
	if ! lab3_ssh server "kubectl get ${orphan_cr}" 2>/dev/null | grep -q .; then
		echo "orphaned CR ${orphan_cr} reclaimed"
		break
	fi
	sleep 5
done
if lab3_ssh server "kubectl get ${orphan_cr}" 2>/dev/null | grep -q .; then
	echo "FAIL: internal CR ${orphan_cr} still there 180 s after its VolumeSnapshot was deleted (issue #92)" >&2
	lab3_ssh server "kubectl -n kubusan-system logs deploy/cluster-controller-manager --prefix --since=5m" >&2 || true
	exit 1
fi

echo "==> removing wrapper, cleaning up"
remove_lvm_wrapper
trap - EXIT
rm -f "${wrapper}"
lab3_ssh server "kubectl delete volumesnapshot/${vs_ok} pod/${srcpod} pvc/${pvc} --wait=true --timeout=240s"
echo "POOL-FULL SNAPSHOT PASSED"
