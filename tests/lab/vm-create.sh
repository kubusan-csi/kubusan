#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Mini-lab VM creation (Tier T1 of the three-tier test strategy).
#
# Builds a tiny KVM guest that hosts a single-node k3s cluster whose
# "SAN LUN" is a loop-device image, sufficient for smoke E2E:
# provisioning, RWO mount, filesystem, snapshot, clone, expansion.
# Deliberately libvirt-free: plain qemu-system with cloud-init seed.
#
# Idempotent: re-running only refreshes the seed ISO; --reset discards
# the guest disk (and optionally the cached base image).

set -o errexit -o pipefail -o nounset

lab_dir="${KUBESAN_LAB_DIR:-$HOME/.local/share/kubesan-lab}"
base_image="Fedora-Cloud-Base-Generic-44-1.7.x86_64.qcow2"
base_sha256="28680fe5b371a5a82ebf43a31926e086a168e59949d03969c5093e7071f90b7f"
base_url="https://dl.fedoraproject.org/pub/fedora/linux/releases/44/Cloud/x86_64/images/${base_image}"

reset=0
[[ "${1:-}" == "--reset" ]] && reset=1

if (( reset )); then
	rm -f "${lab_dir}/vm-disk.qcow2" "${lab_dir}/vm-console.log"
	[[ "${1:-}" == "--reset" && "${2:-}" == "--all" ]] && rm -f "${lab_dir}/${base_image}"
	echo "reset done"
	[[ -f "${lab_dir}/vm-disk.qcow2" ]] || :
fi

mkdir -p "${lab_dir}"

# --- ssh key for the lab user -----------------------------------------

key="${lab_dir}/id_ed25519"
if [[ ! -f "${key}" ]]; then
	ssh-keygen -q -t ed25519 -N '' -C kubesan-lab -f "${key}"
fi
pubkey="$(cat "${key}.pub")"

# --- cached Fedora Cloud base image ------------------------------------

if [[ ! -f "${lab_dir}/${base_image}" ]]; then
	echo "downloading ${base_image} (~584 MB)"
	curl -fL --retry 3 -o "${lab_dir}/${base_image}.tmp" "${base_url}"
	printf '%s  %s\n' "${base_sha256}" "${base_image}" |
		(cd "${lab_dir}" && sha256sum -c -)
	mv "${lab_dir}/${base_image}.tmp" "${lab_dir}/${base_image}"
fi

# --- guest disk (overlay so the base stays pristine) -------------------

if [[ ! -f "${lab_dir}/vm-disk.qcow2" ]]; then
	qemu-img create -f qcow2 -b "${lab_dir}/${base_image}" -F qcow2 \
		"${lab_dir}/vm-disk.qcow2" 20G >/dev/null
fi

# --- cloud-init seed (NoCloud) ------------------------------------------

seed_dir="$(mktemp -d)"
trap 'rm -rf "${seed_dir}"' EXIT

cat > "${seed_dir}/meta-data" <<EOF
instance-id: kubesan-lab-$(date +%s)
local-hostname: kubesan-lab
EOF

cat > "${seed_dir}/user-data" <<EOF
#cloud-config
hostname: kubesan-lab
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
  - targetcli
  - iscsi-initiator-utils
  - podman
  - rsync
  - git
write_files:
  - path: /usr/local/sbin/kubesan-lun
    permissions: '0755'
    content: |
      #!/bin/bash
      set -o errexit -o pipefail
      img=/var/lib/kubesan-lab/lun0.img
      mkdir -p /var/lib/kubesan-lab /etc/lvm/devices
      truncate -s 16G "\${img}"
      dev=\$(losetup -j "\${img}" | cut -d: -f1)
      [[ -n "\${dev}" ]] || dev=\$(losetup -f --show "\${img}")
      # The driver invokes lvm with a per-VG devices file
      # (--devicesfile <vg>); vgcreate with the flag creates it.
      pvs "\${dev}" >/dev/null 2>&1 || pvcreate --devicesfile kubesan -y "\${dev}"
      vgs kubesan >/dev/null 2>&1 || vgcreate --devicesfile kubesan kubesan "\${dev}"
  - path: /etc/systemd/system/kubesan-lun.service
    permissions: '0644'
    content: |
      [Unit]
      Description=KubeSAN lab loop LUN and volume group
      Before=k3s.service

      [Service]
      Type=oneshot
      RemainAfterExit=yes
      ExecStart=/usr/local/sbin/kubesan-lun

      [Install]
      WantedBy=multi-user.target
runcmd:
  - systemctl disable --now firewalld || true
  - systemctl enable --now kubesan-lun
  # Single-node k3s tuned for a 2 GiB guest.
  - curl -sfL https://get.k3s.io | INSTALL_K3S_EXEC="server --cluster-init --disable=traefik --disable=servicelb --disable=metrics-server --write-kubeconfig-mode=644" sh -
EOF

xorriso -as mkisofs -quiet -o "${lab_dir}/seed.iso" \
	-volid CIDATA -joliet -rock \
	"${seed_dir}/user-data" "${seed_dir}/meta-data"

echo "lab prepared in ${lab_dir}:"
ls -l "${lab_dir}" | tail -n +2
echo
echo "next: tests/lab/vm-ctl.sh start"
