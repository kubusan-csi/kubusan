#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Multi-node mini-lab node creation (Tier T2): qcow2 overlay disks +
# NoCloud seeds for the k3s server and two agents.
#
# Idempotent: re-running refreshes seeds and creates missing disks.
# --reset discards guest disks (base image and LUN are kept).
#
# Agent seeds embed the k3s join token, so creating agents for the first
# time requires ${lab3_dir}/node-token (build-cluster.sh fetches it from
# the server automatically).

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=lab3-lib.sh
source "${script_dir}/lab3-lib.sh"

if [[ "${1:-}" == "--reset" ]]; then
	for node in "${nodes[@]}"; do
		rm -f "$(node_disk "${node}")" "$(node_console "${node}")"
	done
	echo "reset done (disks discarded; base image, seed and LUN kept)"
	exit 0
fi

if [[ $# -eq 0 || "${1:-}" == "all" ]]; then
	requested=("${nodes[@]}")
else
	requested=("$@")
fi

mkdir -p "${lab3_dir}"

# --- ssh key for the lab user -------------------------------------------
key="${lab3_dir}/id_ed25519"
if [[ ! -f "${key}" ]]; then
	ssh-keygen -q -t ed25519 -N '' -C kubusan-lab3 -f "${key}"
fi
pubkey="$(cat "${key}.pub")"

# --- cached Fedora Cloud base image --------------------------------------
# Reuse the T1 lab's verified copy when present (same pinned build),
# otherwise download and verify the pinned checksum.  Candidate
# directories include the pre-rename kubesan-era state dirs, so hosts
# that were set up before the rename keep benefiting from base reuse.
if [[ ! -f "${lab3_dir}/${base_image}" ]]; then
	t1_copy=""
	for t1_dir in "${KUBUSAN_LAB_DIR:-$HOME/.local/share/kubusan-lab}" \
	              "$HOME/.local/share/kubesan-lab"; do
		if [[ -f "${t1_dir}/${base_image}" ]]; then
			t1_copy="${t1_dir}/${base_image}"
			break
		fi
	done
	if [[ -n "${t1_copy}" ]]; then
		echo "reusing base image from the T1 lab (${t1_copy})"
		cp -p --reflink=auto "${t1_copy}" "${lab3_dir}/${base_image}"
	else
		echo "downloading ${base_image} (~584 MB)"
		curl -fL --retry 3 -o "${lab3_dir}/${base_image}.tmp" "${base_url}"
		printf '%s  %s\n' "${base_sha256}" "${base_image}.tmp" |
			(cd "${lab3_dir}" && sha256sum -c -)
		mv "${lab3_dir}/${base_image}.tmp" "${lab3_dir}/${base_image}"
	fi
fi

# --- shared LUN ------------------------------------------------------------
ensure_lun

# --- cloud-init user-data skeleton ----------------------------------------
# Common part: lab user, permissive SELinux, stable NIC names by MAC
# (wan0 = user-net, lan0 = mcast interconnect; k3s pins flannel to lan0).
common_user_data() {
	local node=$1
	cat <<EOF
#cloud-config
hostname: ${node}
users:
  - name: lab
    groups: [wheel]
    sudo: ALL=(ALL) NOPASSWD:ALL
    shell: /bin/bash
    ssh_authorized_keys:
      - ${pubkey}
ssh_pwauth: false
selinux:
  mode: permissive
package_update: false
packages:
  - lvm2
  - git
write_files:
  # Stable names from the second boot on; the first boot still shows
  # firmware names, so kubusan-set-flannel-iface resolves the cluster
  # NIC by MAC and rewrites k3s' flannel-iface on every start.
  - path: /etc/systemd/network/60-lab3-wan.link
    permissions: '0644'
    content: |
      [Match]
      MACAddress=$(node_mac_wan "${node}")
      [Link]
      Name=wan0
  - path: /etc/systemd/network/60-lab3-lan.link
    permissions: '0644'
    content: |
      [Match]
      MACAddress=$(node_mac_lan "${node}")
      [Link]
      Name=lan0
  - path: /usr/local/sbin/kubusan-set-flannel-iface
    permissions: '0755'
    content: |
      #!/bin/bash
      set -o errexit -o pipefail
      lan=""
      for d in /sys/class/net/*; do
        [[ -e "\${d}/address" ]] || continue
        [[ "\$(cat "\${d}/address")" == 52:54:00:1a:3d:* ]] && lan=\$(basename "\${d}")
      done
      [[ -n "\${lan}" ]] || { echo "cluster NIC (52:54:00:1a:3d:*) missing" >&2; exit 1; }
      f=/etc/rancher/k3s/config.yaml
      if grep -q "^flannel-iface:" "\${f}"; then
        sed -i "s|^flannel-iface:.*|flannel-iface: \${lan}|" "\${f}"
      else
        printf 'flannel-iface: %s\\n' "\${lan}" >>"\${f}"
      fi
  - path: /etc/systemd/system/k3s.service.d/10-flannel-iface.conf
    permissions: '0644'
    content: |
      [Service]
      ExecStartPre=/usr/local/sbin/kubusan-set-flannel-iface
  - path: /etc/systemd/system/k3s-agent.service.d/10-flannel-iface.conf
    permissions: '0644'
    content: |
      [Service]
      ExecStartPre=/usr/local/sbin/kubusan-set-flannel-iface
EOF
}

common_network_config() { # <node> — NoCloud network-config v2
	local node=$1
	cat <<EOF
version: 2
ethernets:
  wan0:
    match: {macaddress: "$(node_mac_wan "${node}")"}
    dhcp4: true
  lan0:
    match: {macaddress: "$(node_mac_lan "${node}")"}
    dhcp4: false
    addresses: [$(node_ip "${node}")/24]
EOF
}

make_seed() { # <node> <user-data-content-file> <network-config-content-file>
	local node=$1 ud=$2 nc=$3 sd
	sd="$(mktemp -d)"
	cp "${ud}" "${sd}/user-data"
	cp "${nc}" "${sd}/network-config"
	# stable instance-id: fresh (reset) disks re-provision, existing ones
	# do not re-run runcmd when seeds are regenerated.
	cat >"${sd}/meta-data" <<EOF
instance-id: kubusan-lab3-${node}
local-hostname: ${node}
EOF
	xorriso -as mkisofs -quiet -o "$(node_seed "${node}")" \
		-volid CIDATA -joliet -rock \
		"${sd}/user-data" "${sd}/meta-data" "${sd}/network-config"
	rm -rf "${sd}"
}

gen_server_seed() {
	local node=server ud nc
	ud=$(mktemp)
	nc=$(mktemp)
	common_user_data "${node}" >"${ud}"
	cat >>"${ud}" <<EOF
  - path: /usr/local/sbin/kubusan-lun
    permissions: '0755'
    content: |
      #!/bin/bash
      set -o errexit -o pipefail
      # Wait for the shared NBD LUN to appear (qemu attaches it at boot).
      dev=""
      for _ in \$(seq 120); do
        if [[ -e ${lun_byid} ]]; then dev=\$(readlink -f ${lun_byid}); break; fi
        sleep 2
      done
      [[ -n "\${dev}" ]] || { echo "shared LUN ${lun_byid} never appeared" >&2; exit 1; }
      # One-time provisioning of the shared VG (this node is the first
      # initiator; the agents import the on-disk VG metadata instead).
      # The driver invokes lvm with a per-VG devices file
      # (--devicesfile <vg>); vgcreate with the flag creates it.
      pvs "\${dev}" >/dev/null 2>&1 || pvcreate --devicesfile kubusan -y "\${dev}"
      vgs kubusan >/dev/null 2>&1 || vgcreate --devicesfile kubusan kubusan "\${dev}"
  - path: /etc/systemd/system/kubusan-lun.service
    permissions: '0644'
    content: |
      [Unit]
      Description=KubuSAN lab3 shared LUN volume group (server)
      Before=k3s.service
      [Service]
      Type=oneshot
      RemainAfterExit=yes
      ExecStart=/usr/local/sbin/kubusan-lun
      [Install]
      WantedBy=multi-user.target
  - path: /etc/rancher/k3s/config.yaml
    permissions: '0644'
    content: |
      disable:
        - traefik
        - servicelb
        - metrics-server
      write-kubeconfig-mode: 644
      node-ip: $(node_ip "${node}")
      flannel-iface: lan0
runcmd:
  - systemctl disable --now firewalld || true
  - systemctl enable --now kubusan-lun
  - curl -sfL https://get.k3s.io | INSTALL_K3S_VERSION=${k3s_version} sh -
EOF
	common_network_config "${node}" >"${nc}"
	make_seed "${node}" "${ud}" "${nc}"
	rm -f "${ud}" "${nc}"
	echo "server: seed written"
}

gen_agent_seed() {
	local node=$1 token ud nc
	if [[ ! -f "${lab3_dir}/node-token" ]]; then
		echo "node '${node}': ${lab3_dir}/node-token missing (start the server first)" >&2
		return 1
	fi
	token=$(cat "${lab3_dir}/node-token")
	ud=$(mktemp)
	nc=$(mktemp)
	common_user_data "${node}" >"${ud}"
	cat >>"${ud}" <<EOF
  - path: /usr/local/sbin/kubusan-lun-import
    permissions: '0755'
    content: |
      #!/bin/bash
      set -o errexit -o pipefail
      # The VG lives on the shared LUN and is provisioned by the server;
      # agents only import its devices into the per-VG devices file the
      # driver uses (--devicesfile kubusan).
      for _ in \$(seq 120); do
        if [[ -e ${lun_byid} ]]; then
          if lvm vgimportdevices --devicesfile kubusan kubusan; then exit 0; fi
        fi
        sleep 2
      done
      echo "could not import VG kubusan devices" >&2
      exit 1
  - path: /etc/systemd/system/kubusan-lun.service
    permissions: '0644'
    content: |
      [Unit]
      Description=KubuSAN lab3 shared LUN VG import (agent)
      Before=k3s.service
      [Service]
      Type=oneshot
      RemainAfterExit=yes
      ExecStart=/usr/local/sbin/kubusan-lun-import
      [Install]
      WantedBy=multi-user.target
  - path: /etc/rancher/k3s/config.yaml
    permissions: '0600'
    content: |
      server: https://$(node_ip server):6443
      token: ${token}
      node-ip: $(node_ip "${node}")
      flannel-iface: lan0
runcmd:
  - systemctl disable --now firewalld || true
  - systemctl enable --now kubusan-lun
  - curl -sfL https://get.k3s.io | INSTALL_K3S_VERSION=${k3s_version} INSTALL_K3S_EXEC=agent sh -
EOF
	common_network_config "${node}" >"${nc}"
	make_seed "${node}" "${ud}" "${nc}"
	rm -f "${ud}" "${nc}"
	echo "${node}: seed written"
}

for node in "${requested[@]}"; do
	case "${node}" in
	server)
		[[ -f "$(node_disk server)" ]] ||
			qemu-img create -f qcow2 -b "${lab3_dir}/${base_image}" -F qcow2 \
				"$(node_disk server)" 20G >/dev/null
		gen_server_seed
		;;
	agent1 | agent2)
		[[ -f "$(node_disk "${node}")" ]] ||
			qemu-img create -f qcow2 -b "${lab3_dir}/${base_image}" -F qcow2 \
				"$(node_disk "${node}")" 20G >/dev/null
		gen_agent_seed "${node}"
		;;
	*)
		echo "unknown node '${node}'" >&2
		exit 2
		;;
	esac
done

echo "lab3 nodes prepared in ${lab3_dir}"
