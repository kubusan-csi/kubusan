#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Build the Kubusan multi-node mini-lab (Tier T2) end to end:
# shared LUN + k3s server, join token import, two agents, Ready check.
#
# Idempotent: boot what is down, wait for Ready, re-verify the shared
# VG on every node. Power state of the single-node T1 lab is never
# touched (separate state dir, ports and mcast group).

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=lab3-lib.sh
source "${script_dir}/lab3-lib.sh"

echo "==> shared LUN (qemu-storage-daemon NBD on 127.0.0.1:${lun_port})"
ensure_lun

echo "==> server"
"${script_dir}/vm3-create.sh" server
"${script_dir}/vm3-ctl.sh" server start
wait_ssh server
echo "--- waiting for k3s server to report node Ready"
for _ in $(seq 90); do
	if lab3_ssh server 'kubectl wait --for=condition=Ready node/server --timeout=10s' \
		>/dev/null 2>&1; then
		break
	fi
	sleep 5
done
lab3_ssh server 'kubectl get node server' || {
	echo "FATAL: k3s server not Ready after 450s" >&2
	lab3_ssh server 'journalctl -u k3s --no-pager | tail -30' || true
	exit 1
}

echo "==> fetching join token + shared-VG devices file"
lab3_ssh server 'sudo cat /var/lib/rancher/k3s/server/node-token' >"${lab3_dir}/node-token"
for _ in $(seq 60); do
	lab3_ssh server 'sudo vgs kubusan --devicesfile kubusan' >/dev/null 2>&1 && break
	sleep 5
done
lab3_ssh server 'sudo vgs kubusan --devicesfile kubusan'
lab3_ssh server 'sudo cat /etc/lvm/devices/kubusan' >"${lab3_dir}/devices-kubusan"

echo "==> agents"
"${script_dir}/vm3-create.sh" agent1 agent2
"${script_dir}/vm3-ctl.sh" agent1 start
"${script_dir}/vm3-ctl.sh" agent2 start
wait_ssh agent1
wait_ssh agent2

echo "--- waiting for all three nodes Ready"
for _ in $(seq 120); do
	if lab3_ssh server 'kubectl get nodes --no-headers' | grep -c ' Ready ' |
		grep -qx 3; then
		break
	fi
	sleep 5
done
lab3_ssh server 'kubectl get nodes -o wide'
lab3_ssh server 'kubectl get nodes --no-headers | grep -c " Ready " | grep -qx 3' || {
	echo "FATAL: cluster did not converge to 3 Ready nodes" >&2
	lab3_ssh server 'kubectl get events --sort-by=.lastTimestamp | tail -15' || true
	exit 1
}

echo "==> shared VG on every node"
vg_ok=0
for node in "${nodes[@]}"; do
	if lab3_ssh "${node}" 'sudo vgs kubusan --devicesfile kubusan' >/dev/null 2>&1; then
		vg_ok=1
	else
		vg_ok=0
		break
	fi
done
if ((vg_ok == 0)); then
	echo "--- vgimportdevices path failed; pushing the server's devices file"
	for node in agent1 agent2; do
		lab3_scp "${node}" "${lab3_dir}/devices-kubusan" "lab@127.0.0.1:~/devices-kubusan"
		lab3_ssh "${node}" 'sudo install -m 644 ~/devices-kubusan /etc/lvm/devices/kubusan'
	done
fi
for node in "${nodes[@]}"; do
	printf '%s: ' "${node}"
	lab3_ssh "${node}" "sudo vgs kubusan --devicesfile kubusan --noheadings -o vg_size,vg_free; \
		readlink ${lun_byid}; cat /sys/block/\$(basename \$(readlink ${lun_byid}))/device/wwid"
done

echo
echo "CLUSTER UP: server=10.88.0.1 agents=10.88.0.2,10.88.0.3"
echo "ssh: ${script_dir}/vm3-ctl.sh server ssh   (ports $((ssh_base_port))/$((ssh_base_port + 1))/$((ssh_base_port + 2)))"
