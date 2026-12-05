# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash disable=SC2034,SC2154  # this is a library: "unused" vars are used by the sourcing scripts, and "unset" ones (maxpool_file, lvm_wrapper_dir, lvm_wrapper_tag, wrapper) are set by them
#
# Shared configuration and helpers for the KubuSAN multi-node lab
# (Tier T2). Sourced by vm3-create.sh, vm3-ctl.sh, build-cluster.sh,
# deploy.sh, smoke.sh, power-fail.sh and teardown.sh; callers must set
# errexit/pipefail/nounset themselves.
#
# The lab is a 3-node k3s cluster (1 server, 2 agents) on plain qemu
# with a shared 20 GiB "SAN LUN" served over NBD by a host
# qemu-storage-daemon. State lives in ~/.local/share/kubusan-lab3,
# strictly separate from the single-node T1 lab's ~/.local/share/kubusan-lab.

lab3_dir="${KUBUSAN_LAB3_DIR:-$HOME/.local/share/kubusan-lab3}"

base_image="Fedora-Cloud-Base-Generic-44-1.7.x86_64.qcow2"
base_sha256="28680fe5b371a5a82ebf43a31926e086a168e59949d03969c5093e7071f90b7f"
base_url="https://dl.fedoraproject.org/pub/fedora/linux/releases/44/Cloud/x86_64/images/${base_image}"

# Same channel the T1 lab runs (see tests/lab); override to test others.
k3s_version="${KUBUSAN_LAB3_K3S_VERSION:-v1.37.2+k3s1}"

# Driver image built by deploy.sh and consumed by smoke.sh/power-fail.sh.
# Override KUBUSAN_LAB3_IMAGE_TAG to pin an immutable per-commit tag
# (e.g. rb-<shortsha>) instead of the moving "lab3" tag.
image_tag="${KUBUSAN_LAB3_IMAGE_TAG:-lab3}"
lab3_image="localhost/kubusan:${image_tag}"

# --- shared LUN (host qemu-storage-daemon NBD export) -------------------
lun_size="${KUBUSAN_LAB3_LUN_SIZE:-20G}"
lun_port="${KUBUSAN_LAB3_LUN_PORT:-10888}"
lun_export="lun0"
# Explicit scsi-hd wwn so every VM sees the LUN with the same NAA id,
# mirroring one real multi-initiator SAN LUN.
lun_wwn="0x6001405f30000001"
lun_wwid="naa.6001405f30000001"
lun_byid="/dev/disk/by-id/scsi-36001405f30000001"

# --- networking ----------------------------------------------------------
# Inter-VM interconnect: qemu socket netdev joined on a loopback multicast
# group (acts as a shared hub, no root needed). Each VM gets a second
# user-net NIC for outbound internet + SSH port-forwarding.
mcast="${KUBUSAN_LAB3_MCAST:-230.0.0.1:1243}"
ssh_base_port="${KUBUSAN_LAB3_SSH_BASE_PORT:-2322}"

# --- topology -------------------------------------------------------------
nodes=(server agent1 agent2)
declare -A node_mem=([server]=4096 [agent1]=2048 [agent2]=2048)
# The server runs apiserver+kine+both controller deployments; with 2 vCPU
# it saturates and the driver's CR-driven flows miss kubelet's deadlines.
declare -A node_smp=([server]="${KUBUSAN_LAB3_SMP_SERVER:-4}" [agent1]="${KUBUSAN_LAB3_SMP:-3}" [agent2]="${KUBUSAN_LAB3_SMP:-3}")

node_index() {
	local i
	for i in "${!nodes[@]}"; do
		[[ ${nodes[i]} == "$1" ]] && { echo "$i"; return 0; }
	done
	echo "unknown node '$1' (have: ${nodes[*]})" >&2
	return 1
}

# Fixed inter-VM IPs: server=10.88.0.1, agent1=10.88.0.2, agent2=10.88.0.3
node_ip() { echo "10.88.0.$(($(node_index "$1") + 1))"; }
node_ssh_port() { echo "$((ssh_base_port + $(node_index "$1")))"; }
# wan = user-net (outbound + ssh), lan = mcast interconnect
node_mac_wan() { printf '52:54:00:12:3d:0%s' "$(node_index "$1")"; }
node_mac_lan() { printf '52:54:00:1a:3d:0%s' "$(node_index "$1")"; }

# Paths per VM
node_disk()    { echo "${lab3_dir}/$1-disk.qcow2"; }
node_seed()    { echo "${lab3_dir}/$1-seed.iso"; }
node_pid()     { echo "${lab3_dir}/$1.pid"; }
node_monitor() { echo "${lab3_dir}/$1-monitor.sock"; }
node_console() { echo "${lab3_dir}/$1-console.log"; }

# --- VM firmware -----------------------------------------------------------
# SeaBIOS on this (nested) KVM host hangs in POST whenever a VM has any
# second disk besides root+cdrom, so the lab boots via OVMF (UEFI),
# which handles multi-device + hotplug cleanly. Each VM gets its own
# OVMF_VARS copy; the pinned-code file is read-only.
ovmf_code="/usr/share/edk2/ovmf/OVMF_CODE.fd"
node_vars() { echo "${lab3_dir}/$1-vars.fd"; }
ensure_vars() { # <node>
	local v
	v=$(node_vars "$1")
	[[ -f "${v}" ]] || cp /usr/share/edk2/ovmf/OVMF_VARS.fd "${v}"
}

# --- ssh -------------------------------------------------------------------
lab3_ssh() { # <node> <command-string...>
	local node port
	node=$1
	shift
	port=$(node_ssh_port "${node}")
	ssh -i "${lab3_dir}/id_ed25519" -p "${port}" \
		-o StrictHostKeyChecking=accept-new \
		-o UserKnownHostsFile="${lab3_dir}/known_hosts" \
		-o ConnectTimeout=10 \
		lab@127.0.0.1 "$@"
}

lab3_scp() { # <node> <src> <dst>
	local node port
	node=$1
	shift
	port=$(node_ssh_port "${node}")
	scp -i "${lab3_dir}/id_ed25519" -P "${port}" \
		-o StrictHostKeyChecking=accept-new \
		-o UserKnownHostsFile="${lab3_dir}/known_hosts" \
		"$@"
}

# Wait until ssh into a VM works.
wait_ssh() { # <node> [rounds]
	local node=$1 rounds="${2:-90}" _
	for _ in $(seq "${rounds}"); do
		if lab3_ssh "${node}" true 2>/dev/null; then return 0; fi
		sleep 5
	done
	echo "FATAL: ssh to ${node} not up after $((rounds * 5))s" >&2
	return 1
}

# Wait until the k3s node object is Ready again *after a fresh boot*
# (a crashed node's stored Ready condition is stale until the kubelet
# re-registers, so match on the live boot id like tests/lab does).
wait_node_ready() { # <node> [rounds]
	local node=$1 rounds="${2:-90}" want now _ hostname
	hostname="${node}"
	for _ in $(seq 20); do
		want=$(lab3_ssh "${node}" 'cat /proc/sys/kernel/random/boot_id' 2>/dev/null) &&
			[[ -n "${want}" ]] && break
		sleep 3
	done
	for _ in $(seq "${rounds}"); do
		now=$(lab3_ssh server \
			"kubectl get node ${hostname} -o jsonpath={.status.nodeInfo.bootID} 2>/dev/null") || true
		[[ -n "${want}" && "${now}" == "${want}" ]] && return 0
		sleep 5
	done
	echo "FATAL: node ${node} did not (re-)register after boot" >&2
	return 1
}

# --- shared LUN: host qemu-nbd ---------------------------------------------
qsd_pid="${lab3_dir}/qsd.pid"

# Second LUN (1 GiB is plenty): the shared-VG scenario
# (tests/lab3/shared-lockd.sh) creates a --shared VG on this disk.
# Strictly separate from lun0, which carries the plain kubusan VG that
# the whole smoke suite depends on; the scenario must never touch lun0.
# A single-path NBD export is a legitimate sanlock target: all nodes'
# IOs serialize on the one qemu-nbd server, so no split-brain is
# possible (docs/1's warning concerns host-based replication).
# 3 GiB minimum: the sanlock lvmlock LV alone occupies ~256 MiB of the
# VG, and the driver's default thin pool is 1 GiB.
lun1_size="${KUBUSAN_LAB3_LUN1_SIZE:-3G}"
lun1_port="${KUBUSAN_LAB3_LUN1_PORT:-10889}"
lun1_export="lun1"
lun1_wwn="0x6001405f30000002"
lun1_wwid="naa.6001405f30000002"
lun1_byid="/dev/disk/by-id/scsi-36001405f30000002"
lun1_qsd_pid="${lab3_dir}/qsd-lun1.pid"

qsd_alive() {
	[[ -f "${qsd_pid}" ]] && kill -0 "$(cat "${qsd_pid}")" 2>/dev/null
}

lun1_qsd_alive() {
	[[ -f "${lun1_qsd_pid}" ]] && kill -0 "$(cat "${lun1_qsd_pid}")" 2>/dev/null
}

ensure_lun() {
	mkdir -p "${lab3_dir}"
	if [[ ! -f "${lab3_dir}/lun0.raw" ]]; then
		echo "creating shared LUN image (${lun_size} sparse)"
		qemu-img create -f raw "${lab3_dir}/lun0.raw" "${lun_size}" >/dev/null
	fi
	if qsd_alive; then return 0; fi
	echo "starting NBD LUN server (qemu-nbd) on 127.0.0.1:${lun_port}"
	# qemu-nbd daemonizes properly (setsid-fork) and serves multiple
	# simultaneous clients; the VMs connect as nbd clients.
	qemu-nbd --fork --persistent --shared=8 --format=raw \
		--port="${lun_port}" --bind=127.0.0.1 \
		--export-name="${lun_export}" --pid-file="${qsd_pid}" \
		"${lab3_dir}/lun0.raw" >"${lab3_dir}/qsd.log" 2>&1
	qsd_alive || { echo "FATAL: NBD server did not start:" >&2; tail -5 "${lab3_dir}/qsd.log" >&2; return 1; }
}

# ensure_lun1 brings up the shared-VG LUN. Separate qemu-nbd instance on
# its own port; called only by shared-lockd.sh, so a lab without the
# shared scenario is unaffected.
ensure_lun1() {
	mkdir -p "${lab3_dir}"
	if [[ ! -f "${lab3_dir}/lun1.raw" ]]; then
		echo "creating shared-VG LUN image (${lun1_size} sparse)"
		qemu-img create -f raw "${lab3_dir}/lun1.raw" "${lun1_size}" >/dev/null
	else
		# Grow-only: an image from an earlier default must not stay too
		# small for the pool.  Running NBD clients keep their old size
		# until they reconnect (i.e. until the VMs restart), and a VG
	# already carved out of the old size needs pvresize - not a
			# problem for this scratch LUN, whose scenario script recreates
		# the VG deterministically.
		qemu-img resize "${lab3_dir}/lun1.raw" "${lun1_size}" >/dev/null || true
	fi
	if lun1_qsd_alive; then return 0; fi
	echo "starting shared-VG NBD server (qemu-nbd) on 127.0.0.1:${lun1_port}"
	qemu-nbd --fork --persistent --shared=8 --format=raw \
		--port="${lun1_port}" --bind=127.0.0.1 \
		--export-name="${lun1_export}" --pid-file="${lun1_qsd_pid}" \
		"${lab3_dir}/lun1.raw" >"${lab3_dir}/qsd-lun1.log" 2>&1
	lun1_qsd_alive || { echo "FATAL: shared-VG NBD server did not start:" >&2; tail -5 "${lab3_dir}/qsd-lun1.log" >&2; return 1; }
}

qsd_stop() {
	if qsd_alive; then kill "$(cat "${qsd_pid}")" 2>/dev/null || true; fi
	if lun1_qsd_alive; then kill "$(cat "${lun1_qsd_pid}")" 2>/dev/null || true; fi
	rm -f "${qsd_pid}" "${lun1_qsd_pid}"
}

# --- shared scenario helpers ------------------------------------------------
# The lab scenario scripts used to redefine these helpers file by file, and
# the copies had begun to diverge (see the per-helper notes). They live here
# now; the success semantics of every variant are unchanged.

# The kubectl runner the helpers below use. Scripts whose cluster is only
# reachable through the lab server VM (everything driving kubectl via
# lab3_ssh) override it after sourcing, e.g.
#     lab3_kubectl() { lab3_ssh server "kubectl $*"; }
# Default: kubectl on the host. (smoke.sh is special: its whole scenario
# body is a heredoc executed INSIDE the server VM, so none of these lib
# functions reach it -- smoke.sh keeps literal remote copies.)
lab3_kubectl() { kubectl "$@"; }

# delete resources with the zombie-safe pattern: bounded --wait plus
# force fallback (blocked CSI teardowns must not hang the scenario).
cleanup_res() { # <kind>/<name>...
	local r
	for r in "$@"; do
		lab3_kubectl delete "${r}" --wait=true --timeout=90s --ignore-not-found 2>/dev/null ||
			lab3_kubectl delete "${r}" --force --grace-period=0 --wait=false --ignore-not-found 2>/dev/null || true
	done
}

# wait until the pod reports Running. Home of the two former lab3
# variants: smoke.sh had the strict one (default rounds + failure
# diagnostics), power-fail.sh and t2-matrix.sh a bare one. Unified to
# the strict variant -- a timeout now shows what kubectl sees instead of
# only returning 1; callers that pass <rounds> behave as before. (The
# strict original in smoke.sh stays a literal copy there: its scenario
# runs inside the server VM and never sources this lib.)
wait_pod_running() { # <pod> [rounds]
	local rounds="${2:-48}" _
	for _ in $(seq "${rounds}"); do
		[[ "$(lab3_kubectl get pod "$1" -o "jsonpath={.status.phase}" 2>/dev/null)" == Running ]] && return 0
		sleep 5
	done
	echo "pod $1 not Running:"
	lab3_kubectl get pod "$1" -o wide
	lab3_kubectl get events --sort-by=.lastTimestamp | tail -8
	return 1
}

# name of the kubusan-lockd pod running on a node.
# Divergence note: shared-lockd.sh failed when no pod answered, while
# thinlock-repro.sh silently returned empty. The failing variant won --
# callers that deliberately poll through a lockd restart say so with an
# explicit "|| true".
lockd_pod() { # <node>
	local pod
	pod=$(lab3_kubectl -n kubusan-system get pods \
		-l app.kubernetes.io/component=lockd \
		--field-selector spec.nodeName=${1} \
		-o "jsonpath={.items[0].metadata.name}" 2>/dev/null) || true
	[[ -n "${pod}" ]] || { echo "no kubusan-lockd pod on ${1}" >&2; return 1; }
	echo "${pod}"
}

# node where the volume's thin LV is activated ("" when unknown).
# The repro-k5.sh and thinlock-repro.sh copies differed in formatting
# only; both bodies were the same query.
active_on() { # <thinpoollv-name>
	lab3_kubectl -n kubusan-system get thinpoollvs "$1" -o "jsonpath={.status.activeOnNode}" 2>/dev/null || true
}

# run a command string on every lab node
on_nodes() { # <command-string>
	local cmd=$1 node
	for node in "${nodes[@]}"; do
		lab3_ssh "${node}" "${cmd}"
	done
}

# --- /usr/sbin/lvm wrapper plumbing (pool-full-snapshot.sh, repro-f5.sh) ---
# install_lvm_wrapper stashes the real binary in ${lvm_wrapper_dir} (off
# the default PATH) and installs the scenario's wrapper from ${wrapper};
# remove_lvm_wrapper reverses it but only ever deletes a /usr/sbin/lvm
# that carries the scenario's ${lvm_wrapper_tag} marker. ${maxpool_file}
# is the refuse-threshold file the wrapper reads. All three variables are
# set by the sourcing scripts -- the copies these functions replace were
# identical except for those exact values.
install_lvm_wrapper() {
	on_nodes "sudo mkdir -p ${lvm_wrapper_dir} && sudo test -e ${lvm_wrapper_dir}/lvm || sudo mv /usr/sbin/lvm ${lvm_wrapper_dir}/lvm"
	local node
	for node in "${nodes[@]}"; do
		lab3_ssh "${node}" 'sudo tee /usr/sbin/lvm >/dev/null && sudo chmod +x /usr/sbin/lvm' <"${wrapper}"
	done
	on_nodes "echo 0 | sudo tee ${maxpool_file} >/dev/null"
}

remove_lvm_wrapper() {
	on_nodes "sudo grep -q '${lvm_wrapper_tag}' /usr/sbin/lvm 2>/dev/null && sudo rm -f /usr/sbin/lvm;
		sudo test -e ${lvm_wrapper_dir}/lvm && sudo mv ${lvm_wrapper_dir}/lvm /usr/sbin/lvm;
		sudo rmdir ${lvm_wrapper_dir} 2>/dev/null || true;
		sudo rm -f ${maxpool_file}" || true
}

set_maxpool() { # <bytes>
	on_nodes "echo $1 | sudo tee ${maxpool_file} >/dev/null"
}
