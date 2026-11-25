#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Teardown for the multi-node mini-lab:
#   teardown.sh          graceful shutdown of all VMs + the LUN server
#   teardown.sh --kill   hard-kill instead of ACPI shutdown
#   teardown.sh --all    the above + delete ~/.local/share/kubusan-lab3
#                        (VM disks, seeds, LUN image — everything)
#
# The single-node T1 lab in ~/.local/share/kubusan-lab is never touched.

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=lab3-lib.sh
source "${script_dir}/lab3-lib.sh"

mode="${1:-}"

for node in "${nodes[@]}"; do
	case "${mode}" in
	--kill | --all) "${script_dir}/vm3-ctl.sh" "${node}" kill || true ;;
	*) "${script_dir}/vm3-ctl.sh" "${node}" stop || true ;;
	esac
done

qsd_stop
echo "NBD LUN server stopped"

if [[ "${mode}" == "--all" ]]; then
	rm -rf "${lab3_dir}"
	echo "deleted ${lab3_dir}"
fi
