#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Build the KubuSAN driver image once on the host (podman), distribute it
# to all three lab VMs (k3s ctr images import), and deploy the driver +
# storage classes + external snapshotter onto the shared VG "kubusan".
# Re-runnable.

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=lab3-lib.sh
source "${script_dir}/lab3-lib.sh"
repo_root="$(realpath -e "${script_dir}/../..")"
image="${lab3_image}"

if sudo podman image exists "${image}"; then
	echo "==> ${image} already built; reusing it (immutable tag, e.g. for matrix runs)"
else
	echo "==> building ${image} on the host (cached layers make reruns cheap)"
	sudo podman build -q -f "${repo_root}/Containerfile" -t "${image}" "${repo_root}" >/dev/null
fi

echo "==> exporting image"
tar="${lab3_dir}/kubusan-lab3.tar"
rm -f "${tar}"
sudo podman save "${image}" -o "${tar}"
sudo chown "$(id -u):$(id -g)" "${tar}"

for node in "${nodes[@]}"; do
	echo "==> ${node}: import image"
	lab3_scp "${node}" "${tar}" "lab@127.0.0.1:/tmp/ksan.tar"
	# containerd's import refuses to overwrite an existing image.
	lab3_ssh "${node}" "sudo k3s ctr images rm ${image} 2>/dev/null;
		sudo k3s ctr images import /tmp/ksan.tar && sudo rm -f /tmp/ksan.tar" >/dev/null
done

echo "==> server: installing external snapshotter (CRDs + controller)"
lab3_ssh server 'kubectl apply -k "https://github.com/kubernetes-csi/external-snapshotter/client/config/crd?ref=v8.2.0" >/dev/null &&
	kubectl apply -k "https://github.com/kubernetes-csi/external-snapshotter/deploy/kubernetes/snapshot-controller?ref=v8.2.0" >/dev/null'

echo "==> server: deploying driver manifests"
# Minimal repo slice for kustomize + the storage-class template.
(cd "${repo_root}" && tar czf - deploy tests/t-data) |
	lab3_ssh server 'rm -rf ~/kubusan-min && mkdir ~/kubusan-min && tar xzf - -C ~/kubusan-min'
lab3_ssh server "cd ~/kubusan-min && k3s kubectl kustomize deploy/kubernetes > /tmp/deploy.yaml &&
	sed -E -i 's#^([[:space:]]*image:[[:space:]]*)[^[:space:]]*kubusan[^[:space:]]*#\1${image}#' /tmp/deploy.yaml &&
	grep -q 'image: ${image}' /tmp/deploy.yaml &&
	kubectl apply -f /tmp/deploy.yaml &&
	# Classes are immutable in provisioner/driver: if the driver API group
	# changed under us (kubesan.gitlab.io -> kubusan.io), drop stale ones.
	prov=\$(sed -n 's/^provisioner: //p' tests/t-data/storage-class.yaml | head -1) &&
	kubectl get sc -o jsonpath='{range .items[*]}{.metadata.name} {.provisioner}{\"\n\"}{end}' |
	while read -r name p; do
		[[ ( \"\${p}\" == kubusan.* || \"\${p}\" == kubesan.* ) && \"\${p}\" != \"\${prov}\" ]] && kubectl delete sc \"\${name}\" || true
	done &&
	kubectl get volumesnapshotclass -o jsonpath='{range .items[*]}{.metadata.name} {.driver}{\"\n\"}{end}' |
	while read -r name d; do
		[[ ( \"\${d}\" == kubusan.* || \"\${d}\" == kubesan.* ) && \"\${d}\" != \"\${prov}\" ]] && kubectl delete volumesnapshotclass \"\${name}\" || true
	done &&
	for crd in volumes thinpoollvs nbdexports snapshots; do
		old=\${crd}.kubesan.gitlab.io
		kubectl get crd \${old} >/dev/null 2>&1 || continue
		if [[ \"\$(kubectl get \${old} -A --no-headers 2>/dev/null | wc -l)\" == 0 ]]; then
			echo \"removing stale CRD \${old}\" && kubectl delete crd \${old}
		else
			echo \"WARNING: CRs still exist under \${old}; not deleting\"
		fi
	done &&
	sed 's/test-vg1/kubusan/' tests/t-data/storage-class.yaml | kubectl apply -f -"

# Guard against the documented kine flake: a snapshot-controller that
# started (at VM boot) before the default VolumeSnapshotClass was
# applied may never receive the ADD event through its watch, and every
# snapshot then stalls with "cannot find default snapshot class" (the
# 15-minute resync only re-reads the cache, it does not re-LIST).  A
# rollout restart after the class exists is cheap, idempotent and makes
# the controller re-LIST deterministically.
echo "==> server: guarding snapshot-controller against stale informer cache"
lab3_ssh server "if kubectl get volumesnapshotclass -o json | grep -qE 'is-default-class\\\": *\\\"true\\\"'; then
	kubectl -n kube-system rollout restart deployment/snapshot-controller >/dev/null &&
		kubectl -n kube-system rollout status deployment/snapshot-controller --timeout=120s >/dev/null &&
		echo 'snapshot-controller restarted (default class present)'
else
	echo 'no default snapshot class; skipping snapshot-controller restart'
fi"

echo "==> waiting for driver rollouts"
lab3_ssh server 'kubectl -n kubusan-system rollout status deployment/cluster-controller-manager --timeout=240s &&
	kubectl -n kubusan-system rollout status deployment/csi-controller-plugin --timeout=240s'
# DaemonSets on all three nodes
for _ in $(seq 60); do
	if lab3_ssh server 'kubectl -n kubusan-system get pods --no-headers' |
		awk '{split($2,a,"/"); if (a[1]==a[2] && $3=="Running") ok++; n++} END {exit !(n>=7 && ok==n)}'; then
		break
	fi
	sleep 5
done
lab3_ssh server 'kubectl -n kubusan-system get pods -o wide'
