#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Build the Kubusan image inside the mini-lab VM, import it into k3s'
# containerd, and deploy the driver plus a thin/linear StorageClass on
# VG "kubusan". Re-runnable: syncs the repo, rebuilds and restarts the
# driver workloads with the new image.

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
vm_ssh="${script_dir}/vm-ctl.sh"
repo_root="$(realpath -e "${script_dir}/../..")"
image="localhost/kubusan:lab"

echo "==> syncing repo to VM"
lab_dir="${KUBUSAN_LAB_DIR:-$HOME/.local/share/kubusan-lab}"
key="${lab_dir}/id_ed25519"
ssh_port="${KUBUSAN_LAB_SSH_PORT:-2222}"
rsync -a --exclude .git --exclude bin \
	-e "ssh -i ${key} -p ${ssh_port} -o StrictHostKeyChecking=accept-new -o UserKnownHostsFile=${lab_dir}/known_hosts" \
	"${repo_root}/" lab@127.0.0.1:~/kubusan

echo "==> building ${image} in the VM"
"${vm_ssh}" ssh "cd ~/kubusan && sudo podman build -q -f Containerfile -t ${image} ."

echo "==> importing into k3s containerd"
# containerd's import refuses to overwrite an existing image, so drop it first.
"${vm_ssh}" ssh "sudo podman save ${image} -o /tmp/ksan.tar && sudo k3s ctr images rm ${image} 2>/dev/null; sudo k3s ctr images import /tmp/ksan.tar && sudo rm -f /tmp/ksan.tar"

echo "==> installing external snapshotter (CRDs + controller)"
"${vm_ssh}" ssh 'kubectl apply -k "https://github.com/kubernetes-csi/external-snapshotter/client/config/crd?ref=v8.2.0" >/dev/null && kubectl apply -k "https://github.com/kubernetes-csi/external-snapshotter/deploy/kubernetes/snapshot-controller?ref=v8.2.0" >/dev/null'

echo "==> deploying driver"
"${vm_ssh}" ssh "cd ~/kubusan && kubectl kustomize deploy/kubernetes > /tmp/deploy.yaml && sed -E -i 's#^([[:space:]]*image:[[:space:]]*)[^[:space:]]*kubusan[^[:space:]]*#\\1${image}#' /tmp/deploy.yaml && grep -q 'image: ${image}' /tmp/deploy.yaml && kubectl apply -f /tmp/deploy.yaml && sed 's/test-vg1/kubusan/' tests/t-data/storage-class.yaml | kubectl apply -f - && kubectl -n kubesan-system scale deployment/cluster-controller-manager deployment/csi-controller-plugin --replicas=1 && kubectl -n kubesan-system rollout restart deployment/cluster-controller-manager deployment/csi-controller-plugin daemonset/csi-node-plugin daemonset/node-controller-manager && kubectl -n kubesan-system rollout status deployment/cluster-controller-manager --timeout=180s"

"${vm_ssh}" ssh 'kubectl -n kubesan-system get pods'
