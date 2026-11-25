#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Mini-lab VM lifecycle: start | stop | kill | status | ssh | console
#
# stop  = ACPI shutdown (graceful)
# kill  = pull the plug (power-loss simulation, like virsh destroy)
#
# Memory footprint is deliberately tiny: default 2 GiB / 2 vCPU,
# override via KUBUSAN_LAB_MEM / KUBUSAN_LAB_SMP.

set -o errexit -o pipefail -o nounset

lab_dir="${KUBUSAN_LAB_DIR:-$HOME/.local/share/kubusan-lab}"
disk="${lab_dir}/vm-disk.qcow2"
seed="${lab_dir}/seed.iso"
key="${lab_dir}/id_ed25519"
pidfile="${lab_dir}/vm.pid"
monitor="${lab_dir}/vm-monitor.sock"
console_log="${lab_dir}/vm-console.log"
mem="${KUBUSAN_LAB_MEM:-2048}"
smp="${KUBUSAN_LAB_SMP:-2}"
ssh_port="${KUBUSAN_LAB_SSH_PORT:-2222}"

running() {
	[[ -f "${pidfile}" ]] && kill -0 "$(cat "${pidfile}")" 2>/dev/null
}

# Send a Human Monitor command over the monitor socket.
monitor_cmd() {
	python3 - "$@" <<'PYEOF'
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

case "${1:-status}" in
start)
	[[ -f "${disk}" && -f "${seed}" ]] || {
		echo "lab not created; run $(dirname "$0")/vm-create.sh first" >&2
		exit 1
	}
	if running; then
		echo "already running (pid $(cat "${pidfile}"))"
		exit 0
	fi
	rm -f "${monitor}"
	qemu-system-x86_64 \
		-enable-kvm -machine q35 -cpu host -smp "${smp}" -m "${mem}" \
		-drive "file=${disk},if=virtio,format=qcow2,cache=none" \
		-cdrom "${seed}" \
		-netdev "user,id=n0,hostfwd=tcp:127.0.0.1:${ssh_port}-:22" \
		-device virtio-net-pci,netdev=n0 \
		-device virtio-rng-pci \
		-serial "file:${console_log}" \
		-monitor "unix:${monitor},server,nowait" \
		-display none -daemonize -pidfile "${pidfile}"
	echo "started (pid $(cat "${pidfile}"), ${mem} MiB). first boot provisions k3s:"
	echo "  ${0} console      # watch cloud-init"
	echo "  ${0} ssh          # lab@127.0.0.1:${ssh_port}"
	;;
stop)
	running || { echo "not running"; exit 0; }
	monitor_cmd "${monitor}" system_powerdown
	for _ in $(seq 60); do
		running || { echo "stopped"; exit 0; }
		sleep 2
	done
	echo "still running after 120s; use kill" >&2
	exit 1
	;;
kill)
	running || { echo "not running"; exit 0; }
	kill -9 "$(cat "${pidfile}")"
	rm -f "${pidfile}" "${monitor}"
	echo "hard-killed (simulated power loss)"
	;;
status)
	if running; then
		echo "running (pid $(cat "${pidfile}"))"
	else
		echo "not running"
	fi
	;;
ssh)
	exec ssh -i "${key}" -p "${ssh_port}" \
		-o StrictHostKeyChecking=accept-new \
		-o UserKnownHostsFile="${lab_dir}/known_hosts" \
		lab@127.0.0.1 "${@:2}"
	;;
console)
	tail -f "${console_log}"
	;;
*)
	echo "usage: ${0} {start|stop|kill|status|ssh [cmd...]|console}" >&2
	exit 2
	;;
esac
