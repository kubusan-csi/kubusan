#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Multi-node mini-lab VM lifecycle: <node|all> {start|stop|kill|status|ssh|console}
#
# stop  = ACPI shutdown (graceful)
# kill  = pull the plug (power-loss simulation, like virsh destroy)
#
# Each VM gets: virtio root disk (cache=none, like tests/lab), the shared
# LUN as an NBD-backed scsi-hd with a pinned WWID, a user-net NIC (outbound
# + SSH forward) and a socket/mcast NIC (inter-VM cluster network).

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=lab3-lib.sh
source "${script_dir}/lab3-lib.sh"

# Send a Human Monitor command over a VM's monitor socket.
monitor_cmd() {
	local mon=$1
	shift
	python3 - "${mon}" "$@" <<'PYEOF'
import socket, sys, time
s = socket.socket(socket.AF_UNIX)
s.settimeout(10)
s.connect(sys.argv[1])
def read():
    buf = b''
    s.settimeout(2)
    try:
        while True:
            d = s.recv(4096)
            if not d:
                break
            buf += d
            if b'(qemu)' in buf:
                break
    except socket.timeout:
        pass
    return buf
read()  # banner
for cmd in sys.argv[2:]:
    s.sendall((cmd + '\n').encode())
    time.sleep(0.3)
    out = read()
    if out:
        sys.stdout.write(out.decode(errors='replace'))
s.close()
PYEOF
}

vm_running() { # <node>
	local pidfile
	pidfile=$(node_pid "$1")
	[[ -f "${pidfile}" ]] && kill -0 "$(cat "${pidfile}")" 2>/dev/null
}

vm_start() { # <node>
	local node=$1 disk seed mon
	disk=$(node_disk "${node}")
	seed=$(node_seed "${node}")
	mon=$(node_monitor "${node}")
	[[ -f "${disk}" && -f "${seed}" ]] || {
		echo "node '${node}' not created; run build-cluster.sh or vm3-create.sh first" >&2
		return 1
	}
	if vm_running "${node}"; then
		echo "${node}: already running (pid $(cat "$(node_pid "${node}")"))"
		return 0
	fi
	ensure_lun
	ensure_lun1
	ensure_vars "${node}"
	rm -f "${mon}"
	# A SIGKILLed qemu can leave the kernel holding the qcow2 write lock
	# for a moment; retry instead of failing (same accommodation tests/lab
	# power-fail.sh makes).
	local try=0
	until qemu-system-x86_64 \
		-enable-kvm -machine q35 -cpu host -smp "${node_smp[$node]}" -m "${node_mem[$node]}" \
		-drive "file=${disk},if=none,id=root,format=qcow2,cache=none" \
		-device virtio-blk-pci,drive=root,bootindex=1 \
		-drive "file=${ovmf_code},if=pflash,format=raw,unit=0,readonly=on" \
		-drive "file=$(node_vars "${node}"),if=pflash,format=raw,unit=1" \
		-blockdev "driver=nbd,node-name=lun0,server.type=inet,server.host=127.0.0.1,server.port=${lun_port},export=${lun_export}" \
		-device virtio-scsi-pci,id=scsi0 \
		-device "scsi-hd,drive=lun0,bus=scsi0.0,serial=KUBUSAN-LAB3,wwn=${lun_wwn}" \
		-blockdev "driver=nbd,node-name=lun1,server.type=inet,server.host=127.0.0.1,server.port=${lun1_port},export=${lun1_export}" \
		-device "scsi-hd,drive=lun1,bus=scsi0.0,serial=KUBUSAN-LAB3-SHARED,wwn=${lun1_wwn}" \
		-cdrom "${seed}" \
		-netdev "user,id=wan,hostfwd=tcp:127.0.0.1:$(node_ssh_port "${node}")-:22" \
		-device "virtio-net-pci,netdev=wan,mac=$(node_mac_wan "${node}")" \
		-netdev "socket,id=lan,mcast=${mcast},localaddr=127.0.0.1" \
		-device "virtio-net-pci,netdev=lan,mac=$(node_mac_lan "${node}")" \
		-device virtio-rng-pci \
		-serial "file:$(node_console "${node}")" \
		-monitor "unix:${mon},server,nowait" \
		-display none -daemonize -pidfile "$(node_pid "${node}")" 2>"${lab3_dir}/${node}-start.err"; do
		((++try >= 15)) && {
			echo "FATAL: ${node} did not start:" >&2
			cat "${lab3_dir}/${node}-start.err" >&2
			return 1
		}
		sleep 3
	done
	echo "${node}: started (pid $(cat "$(node_pid "${node}")"), ${node_mem[$node]} MiB)"
}

vm_stop() { # <node>
	local node=$1
	vm_running "${node}" || { echo "${node}: not running"; return 0; }
	monitor_cmd "$(node_monitor "${node}")" system_powerdown >/dev/null 2>&1 || true
	for _ in $(seq 60); do
		vm_running "${node}" || { echo "${node}: stopped"; return 0; }
		sleep 2
	done
	echo "${node}: still running after 120s; use kill" >&2
	return 1
}

vm_kill() { # <node>
	local node=$1
	vm_running "${node}" || { echo "${node}: not running"; return 0; }
	kill -9 "$(cat "$(node_pid "${node}")")"
	rm -f "$(node_pid "${node}")" "$(node_monitor "${node}")"
	echo "${node}: hard-killed (simulated power loss)"
}

vm_status() { # <node>
	local node=$1
	if vm_running "${node}"; then
		echo "${node}: running (pid $(cat "$(node_pid "${node}")"))"
	else
		echo "${node}: not running"
	fi
}

action="${2:-status}"
target="${1:-}"
[[ "${target}" == "all" && "${action}" != "ssh" && "${action}" != "console" ]] || {
	# single-node actions
	case "${action}" in
	start)   vm_start "${target}" ;;
	stop)    vm_stop "${target}" ;;
	kill)    vm_kill "${target}" ;;
	status)  vm_status "${target}" ;;
	ssh)     lab3_ssh "${target}" "${@:3}" ;;
	console) tail -f "$(node_console "${target}")" ;;
	*)
		echo "usage: $0 <node|all> {start|stop|kill|status|ssh cmd...|console}" >&2
		echo "nodes: ${nodes[*]}" >&2
		exit 2
		;;
	esac
	exit 0
}

for node in "${nodes[@]}"; do
	case "${action}" in
	start)  vm_start "${node}" ;;
	stop)   vm_stop "${node}" ;;
	kill)   vm_kill "${node}" ;;
	status) vm_status "${node}" ;;
	esac
done
