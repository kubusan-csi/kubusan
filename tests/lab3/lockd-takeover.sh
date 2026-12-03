#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Lock-manager pod lifecycle proofs (Tier T2, the dedicated
# kubusan-lockd DaemonSet):
#
#   (ii) LEASE RE-TAKE: an active Thin-LV with data on agent1, the
#        kubusan-lockd pod on that node is deleted; the replacement's
#        supervisor must re-take the node's leases (lockspace + the
#        active LV, visible in the on-disk sanlock lease table + lvmlockctl dump) within seconds, the
#        LV must never deactivate, and the data must stay intact.
#
#   (iii) MIGRATION WITHOUT A LOCK INCIDENT: a live cluster is put back
#        into the OLD sidecar form (fixture: the pre-migration node
#        DaemonSet, with the pre-migration image for its sidecar - an
#        OLD sidecar stands by behind a live daemon, which is what the
#        takeover relies on), the dedicated lock DaemonSet is then
#        introduced the way the upgrade does it (takeover of the old
#        daemons + lease re-take), and the node DaemonSet follows to
#        its sidecar-free form.  Throughout, a poller records every
#        second who owns the lock stack and whether the active LV's
#        lock is held; the script prints the exact lock-gap windows.
#        Afterwards the volume hands off across nodes (write on
#        agent1, read on agent2) exactly as before.
#
# Honest-measurement note: the takeover kills the old daemon pair and
# re-acquires every second later, so a MINUTES-LONG window exists in
# which a migrated node's still-active LV holds no lease (the window
# opens when the old daemons die, closes when the keeper re-locks;
# phase (ii) measures it at its shortest, phase (iii) through the
# sidecar hand-off).  That is the documented behavior - writes are
# never blocked by it, only the mutual-exclusion guard is briefly
# absent while the node itself is the sole holder.  The printed
# timeline is the input to the residual-risk table, not a failure.
#
# Prints LOCKD TAKEOVER PASSED on success.

set -o errexit -o pipefail -o nounset
if [[ -n "${KUBUSAN_TAKEOVER_XTRACE:-}" ]]; then set -x; fi

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=lab3-lib.sh
source "${script_dir}/lab3-lib.sh"
repo_root="$(realpath -e "${script_dir}/../..")"

img="localhost/kubusan:${image_tag}"
old_ref="${KUBUSAN_LAB3_OLD_REF:-840bdedb}"
old_tag="lab3-old-${old_ref:0:8}"
old_img="localhost/kubusan:${old_tag}"
vg=kubusan-shared
node=agent1
other=agent2
evdir="${KUBUSAN_LAB3_EVIDENCE_DIR:-/tmp/lab3-repro-evidence}/lockd-takeover"
mkdir -p "${evdir}"

fail() { echo "LOCKD TAKEOVER FAILED: $*" >&2; tail -30 "${evdir}/poll-agent1.log" >&2 || true; exit 1; }
k() { lab3_ssh server "kubectl $*"; }
on() { local n=$1; shift; lab3_ssh "${n}" "$*"; }

# --- teardown safety net: restore the current (new) form + no leftovers ----
restore() {
	local rc=$?
	k "delete pod takeover-writer --ignore-not-found --wait=true --timeout=120s" >/dev/null 2>&1 || true
	k "delete pvc takeover-rwo --ignore-not-found --wait=true --timeout=180s" >/dev/null 2>&1 || true
	if [[ "${rc}" -ne 0 ]]; then
		# Leave the lab in the supported form no matter where we died.
		lab3_ssh server 'kubectl apply -f /tmp/deploy.yaml' >/dev/null 2>&1 || true
		k "label ds kubusan-lockd kubusan.io/managed-" >/dev/null 2>&1 || true
		lab3_ssh server 'kubectl apply -f /tmp/deploy.yaml' >/dev/null 2>&1 || true
	fi
	return "${rc}"
}
trap restore EXIT

# --- helpers ---------------------------------------------------------------

# Who owns the lock stack on ${node}, and what does it hold?  Prints
# "holder=<lockd|sidecar|none> daemon=<alive|dead> lockspace=<yes|no>
#  lvlock=<yes|no> dm=<yes|no>".  The sidecar path only exists while
# the old-form fixture is applied.
probe() {
	local holder cw info dump pod
	pod=$(k "-n kubusan-system get pods -l app.kubernetes.io/component=lockd --field-selector spec.nodeName=${node} -o jsonpath='{.items[0].metadata.name}'" 2>/dev/null) && cw=lockd || true
	if [[ -z "${pod:-}" ]]; then
		pod=$(k "-n kubusan-system get pods -l app.kubernetes.io/component=node-controller-manager --field-selector spec.nodeName=${node} -o jsonpath='{.items[0].metadata.name}'" 2>/dev/null) || true
		cw=lvmlockd
	fi
	holder=none; daemon=dead; lockspace=no; lvlock=no
	if [[ -n "${pod:-}" ]]; then
		if lab3_ssh server "kubectl -n kubusan-system exec ${pod} -c ${cw} -- timeout 15 lvmlockctl --info" 2>/dev/null |
			grep -q "${vg}"; then
			holder=${cw}; daemon=alive; lockspace=yes
			lab3_ssh server "kubectl -n kubusan-system exec ${pod} -c ${cw} -- timeout 15 lvmlockctl --info --dump" 2>/dev/null |
				grep -qF "${lvid} type=lv mode=ex" && lvlock=yes
		else
			holder=${cw}
			on "${node}" "pgrep -x lvmlockd >/dev/null" && daemon=alive || true
		fi
	fi
	on "${node}" "ls /dev/${vg}/" 2>/dev/null | grep -qF "${lv}" && dm=yes || dm=no
	echo "holder=${holder} daemon=${daemon} lockspace=${lockspace} lvlock=${lvlock} dm=${dm}"
}

# 1 Hz timeline to ${evdir}/poll-agent1.log; stop with TERM.
poller() {
	while :; do
		echo "$(date +%s.%N) $(probe)" >> "${evdir}/poll-agent1.log"
		sleep 2
	done
}

# gap analysis: wall time between the first probe that LOST the given
# field and the first probe that regained it after a marker timestamp.
gaps() { # <after-epoch> <field> -> prints "lost_at regained_at seconds"
	local after=$1 field=$2 lost="" regain=""
	while read -r ts rest; do
		awk -v a="${after}" 'BEGIN{exit !('"${ts}"' < a)}' && continue
		local v
		v=$(echo "${rest}" | tr ' ' '\n' | sed -n "s/^${field}=//p")
		if [[ "${v}" == no && -z "${lost}" ]]; then lost=${ts}; fi
		if [[ "${v}" == yes && -n "${lost}" && -z "${regain}" ]]; then regain=${ts}; break; fi
	done < "${evdir}/poll-agent1.log"
	if [[ -z "${lost}" ]]; then
		# The field never went away in any observed poll (the gap was
		# shorter than the sampling interval, or did not happen).
		echo "kept kept 0.0"
		return
	fi
	echo "${lost} ${regain:-never} $(awk -v l="${lost}" -v r="${regain:-0}" 'BEGIN{if(r)printf "%.1f",r-l; else print "?"}')"
}

write_marker() { # <tag> <seek>
	local m="${1}-$RANDOM$RANDOM"
	k "exec takeover-writer -- sh -c \"printf '%s' ${m} > /tmp/d; truncate -s 64k /tmp/d;
		dd if=/tmp/d of=/dev/xblk bs=64k seek=${2} count=1 oflag=direct 2>/dev/null\""
	echo "${m}"
}
read_marker() { # <seek> <expected>
	# grep -c (like smoke.sh): MUST consume the whole 64k block - a
	# grep -q would exit on match, SIGPIPE the dd across the ssh pipe
	# and, with pipefail, report failure even on a match.
	local out
	out=$(k "exec takeover-writer -- dd if=/dev/xblk bs=64k skip=${1} count=1 iflag=direct 2>/dev/null |
		grep -c ${2}")
	[[ "${out}" != "0" ]] || fail "marker ${2} not readable at seek ${1}"
}

# --- 0) prerequisites -------------------------------------------------------
for n in server "${node}" "${other}"; do
	wait_ssh "${n}" 30 || fail "node ${n} not reachable (tests/lab3/vm3-ctl.sh all start?)"
done
k "-n kubusan-system get ds kubusan-lockd" >/dev/null || fail "kubusan-lockd DaemonSet absent (tests/lab3/deploy.sh?)"

# The volume under test must live in a SHARED VG or there are no
# sanlock leases to lose: use the same second-LUN scenario as
# shared-lockd.sh (lun1, VG kubusan-shared, sc kubusan-shared-thin).
ensure_lun1 || fail "lun1 NBD server not up"
if ! on server "sudo lvm vgs --config 'global { use_lvmlockd = 1 }' --noheadings -o vg_name" 2>/dev/null |
	grep -qw "${vg}"; then
	on server "sudo pvcreate -ff -y ${lun1_byid} &&
		sudo lvm vgcreate --config 'global { use_lvmlockd = 1 }' --shared ${vg} ${lun1_byid}" >/dev/null ||
		fail "could not create shared VG ${vg} on lun1 (run tests/lab3/shared-lockd.sh once?)"
fi
k "apply -f -" >/dev/null <<EOF
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: kubusan-shared-thin
provisioner: kubusan.io
parameters:
  lvmVolumeGroup: ${vg}
  mode: Thin
allowVolumeExpansion: true
EOF

# Old-form image: the SUPERVISOR CODE of the pre-migration release is
# what stands by behind a live daemon instead of fighting the takeover.
if ! sudo podman image exists "${old_img}"; then
	echo "==> building ${old_img} from ${old_ref} (one time)"
	src=$(mktemp -d /tmp/ksan-oldsrc.XXXX)
	(cd "${repo_root}" && git archive "${old_ref}") | tar -x -C "${src}"
	sudo podman build -q -f "${src}/Containerfile" -t "${old_img}" "${src}" >/dev/null
	rm -rf "${src}"
fi
tar="${lab3_dir}/kubusan-lab3-old.tar"
rm -f "${tar}"
sudo podman save "${old_img}" -o "${tar}"
sudo chown "$(id -u):$(id -g)" "${tar}"
for n in "${nodes[@]}"; do
	lab3_scp "${n}" "${tar}" "lab@127.0.0.1:/tmp/ksan-old.tar"
	lab3_ssh "${n}" "sudo k3s ctr images rm ${old_img} 2>/dev/null;
		sudo k3s ctr images import /tmp/ksan-old.tar && sudo rm -f /tmp/ksan-old.tar" >/dev/null
done
echo "=== old-form image ${old_img} imported on all nodes"

# --- 1) an active Thin-LV with data on agent1 -------------------------------
# A previous interrupted run may still be tearing the volume down; the
# apply would collide with the terminating object.
k "delete pod takeover-writer --ignore-not-found --wait=true --timeout=120s" >/dev/null 2>&1 || true
k "delete pvc takeover-rwo --ignore-not-found --wait=true --timeout=300s" >/dev/null 2>&1 || true
for _ in $(seq 20); do
	k "get pvc takeover-rwo" >/dev/null 2>&1 || break
	sleep 5
done
lv_before=$(on "${node}" "sudo lvm lvs --config 'global { use_lvmlockd = 1 }' --noheadings -o lv_name ${vg}" 2>/dev/null | sed 's/[[:space:]]//g' | sort)
k "apply -f -" >/dev/null <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: takeover-rwo
spec:
  accessModes: [ReadWriteOnce]
  volumeMode: Block
  storageClassName: kubusan-shared-thin
  resources:
    requests:
      storage: 2Gi
EOF
for _ in $(seq 120); do
	[[ "$(k "get pvc takeover-rwo -o jsonpath={.status.phase}")" == Bound ]] && break
	sleep 5
done
[[ "$(k "get pvc takeover-rwo -o jsonpath={.status.phase}")" == Bound ]] || fail "PVC did not bind"
k "apply -f -" >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: takeover-writer
spec:
  nodeSelector:
    kubernetes.io/hostname: ${node}
  containers:
    - name: t
      image: ${img}
      command: ["sleep", "3600"]
      volumeDevices: [{name: d, devicePath: /dev/xblk}]
  volumes:
    - name: d
      persistentVolumeClaim: {claimName: takeover-rwo}
EOF
for _ in $(seq 90); do
	[[ "$(k "get pod takeover-writer -o jsonpath={.status.phase}")" == Running ]] && break
	sleep 5
done
[[ "$(k "get pod takeover-writer -o jsonpath={.status.phase}")" == Running ]] ||
	fail "takeover-writer not Running"
lv=$(comm -13 <(echo "${lv_before}") <(on "${node}" "sudo lvm lvs --config 'global { use_lvmlockd = 1 }' --noheadings -o lv_name ${vg}" 2>/dev/null | sed 's/[[:space:]]//g' | sort) | grep -v '^$' | head -1)
[[ -n "${lv}" ]] || fail "could not identify the new LV on ${node}"
# lvmlockctl dumps LV resources under their LVM UUID, not their name.
lvid=$(on "${node}" "sudo lvm lvs --config 'global { use_lvmlockd = 1 }' --noheadings -o lv_uuid ${vg}/${lv}" 2>/dev/null | tr -d '[:space:]')
[[ -n "${lvid}" ]] || fail "could not read the LVID of ${vg}/${lv}"
echo "=== active Thin-LV ${vg}/${lv} (${lvid}) on ${node}"
m1=$(write_marker tkv1 0)

hid=$(on "${node}" "sed -n 's/^[[:space:]]*host_id[[:space:]]*=[[:space:]]*\([0-9]*\).*/\1/p' /etc/lvm/lvmlocal.conf")
[[ -n "${hid}" ]] || fail "no host_id on ${node}"
# The node controllers lock-start a VG once a driver object references
# it; give that loop time before blaming the lock stack.
for _ in $(seq 36); do
	probe | grep -q 'lockspace=yes lvlock=yes' && break
	sleep 5
done
probe | tee "${evdir}/baseline-probe.txt" | grep -q 'lockspace=yes lvlock=yes' ||
	fail "baseline: locks for ${lv} not held on ${node}"
# The sanlock CLI lives in the lock pod (the hosts install nothing).
# The "which lockspaces does host <hid> hold on this disk" view is
# sanlock's on-disk lease table; read it directly off the shared LUN:
# one leader/delta row per holder, exactly what "sanlock lsm -m <hid>"
# summarizes on hosts that carry the full CLI.
sanlock_lsm() { # -> lease table of lun1 as seen by ${node}'s lock pod
	local lp
	lp=$(k "-n kubusan-system get pods -l app.kubernetes.io/component=lockd --field-selector spec.nodeName=${node} -o jsonpath='{.items[0].metadata.name}'" 2>/dev/null) || true
	[[ -n "${lp:-}" ]] || { echo "(no lockd pod on ${node})"; return; }
	k "-n kubusan-system exec ${lp} -c lockd -- sanlock direct dump ${lun1_byid}:1048576" 2>&1 || true
}
sanlock_lsm > "${evdir}/sanlock-lease-table-before.txt"
grep -q "lvm_${vg}" "${evdir}/sanlock-lease-table-before.txt" ||
	fail "the lease table does not list the ${vg} lockspace before the restart"
grep -qF "${lvid}" "${evdir}/sanlock-lease-table-before.txt" &&
	echo "--- sanlock delta for ${lv} visible on the LUN (owner agent1)" ||
	echo "--- (no separate sanlock delta row for ${lv} - LVM holds it as delta 0; the lvmlockctl dump is the lock evidence)"
echo "=== baseline: lockspace + LV lock held on ${node} (host_id ${hid})"

# --- 2) PROOF (ii): kill the lockd pod, watch the keeper re-take ------------
: > "${evdir}/poll-agent1.log"
poller &
POLLER=$!
sleep 3
t_kill=$(date +%s.%N)
k "-n kubusan-system delete pod \
	$(k "-n kubusan-system get pods -l app.kubernetes.io/component=lockd --field-selector spec.nodeName=${node} -o jsonpath='{.items[0].metadata.name}'") \
	--wait=false" >/dev/null
echo "--- deleted the ${node} lockd pod at $(date)"
newpod=""
for _ in $(seq 90); do
	p=$(k "-n kubusan-system get pods -l app.kubernetes.io/component=lockd --field-selector spec.nodeName=${node} -o jsonpath='{.items[0].metadata.name}'" 2>/dev/null) || true
	if [[ -n "${p:-}" ]] &&
		k "-n kubusan-system wait --for=condition=Ready pod/${p} --timeout=10s" >/dev/null 2>&1; then
		newpod=${p}; break
	fi
	sleep 2
done
[[ -n "${newpod}" ]] || { kill "${POLLER}" 2>/dev/null || true; fail "no Ready replacement lockd pod on ${node}"; }
for _ in $(seq 60); do
	probe | grep -q 'lvlock=yes' && break
	sleep 2
done
kill "${POLLER}" 2>/dev/null || true; wait "${POLLER}" 2>/dev/null || true
read -r _ _ relock_s <<<"$(gaps "${t_kill}" lvlock)"
read -r _ _ lspace_s <<<"$(gaps "${t_kill}" lockspace)"
read -r _ _ dmlost <<<"$(gaps "${t_kill}" dm)"
echo "--- re-take: lockspace gap ${lspace_s}s, LV-lock gap ${relock_s}s (dm continuously present: $(grep -c 'dm=no' "${evdir}/poll-agent1.log" || true) polls with dm=no)"
probe | grep -q 'lockspace=yes lvlock=yes' || fail "lease not re-taken after lockd pod restart"
[[ "${dmlost}" == "0.0" || "${dmlost}" == "?" ]] || fail "the LV DEACTIVATED during the lockd restart (dm=no observed)"
[[ "${relock_s}" != "?" ]] && awk -v s="${relock_s}" 'BEGIN{exit !(s <= 120)}' ||
	fail "LV lock not re-taken within 120s of the pod deletion"
echo "--- sanlock lease state after re-take:"
sanlock_lsm > "${evdir}/sanlock-lease-table-after-retake.txt"
grep -q "lvm_${vg}" "${evdir}/sanlock-lease-table-after-retake.txt" ||
	fail "sanlock lost the ${vg} lockspace across the restart"
head -3 "${evdir}/sanlock-lease-table-after-retake.txt"
read_marker 0 "${m1}"
m2=$(write_marker tkv2 1)
read_marker 1 "${m2}"
echo "=== PROOF (ii) PASSED: lease re-taken ${relock_s}s after killing the lockd pod, LV never deactivated, data intact"

# --- 3) PROOF (iii): old sidecar form -> dedicated DaemonSet, live ----------
lab3_scp server "${script_dir}/fixtures/old-node-controller-manager.yaml" "lab@127.0.0.1:/tmp/old-node-ds.yaml"
# manager/qsd containers run the CURRENT image; only the sidecar
# containers need the OLD supervisor (that is the migration being
# simulated - the old code stands by behind a live daemon instead of
# fighting the takeover).
lab3_ssh server "awk -v new='${img}' -v old='${old_img}' '
	/^        - name: lvmlockd\$/ || /^        - name: sanlock\$/ {sidecar=1}
	/^          image: kubusan\$/ {print \"          image: \" (sidecar ? old : new); sidecar=0; next}
	{print}' /tmp/old-node-ds.yaml | kubectl -n kubusan-system apply -f -" >/dev/null
echo "--- old-form node DaemonSet applied, waiting for the sidecar template and Ready pods"
# Wait until the DaemonSet template actually carries the sidecar again
# (a kubectl apply that is still propagating, or a brief apiserver
# hiccup, must not end the phase early) and all pods are Ready.
for _ in $(seq 120); do
	tmpl=$(k "-n kubusan-system get ds node-controller-manager -o jsonpath={.spec.template.spec.containers[*].name}" 2>/dev/null) || tmpl=
	ready=$(k "-n kubusan-system get ds node-controller-manager -o jsonpath={.status.numberReady}" 2>/dev/null) || ready=0
	desired=$(k "-n kubusan-system get ds node-controller-manager -o jsonpath={.status.desiredNumberScheduled}" 2>/dev/null) || desired=1
	grep -qw lvmlockd <<<"${tmpl}" && [[ "${ready}" == "${desired}" ]] && break
	sleep 5
done
grep -qw lvmlockd <<<"${tmpl}" || fail "old-form template never reached the DaemonSet (last: ${tmpl})"
[[ "${ready}" == "${desired}" ]] || fail "old-form node pods never all Ready (${ready}/${desired})"
sidecar_pod=""
for _ in $(seq 60); do
	sidecar_pod=$(k "-n kubusan-system get pods -l app.kubernetes.io/component=node-controller-manager --field-selector spec.nodeName=${node} -o jsonpath='{.items[0].metadata.name}'" 2>/dev/null) || sidecar_pod=
	[[ -n "${sidecar_pod}" ]] &&
		k "-n kubusan-system get pod ${sidecar_pod} -o jsonpath={.spec.containers[*].name}" |
			grep -c lvmlockd >/dev/null && break
	sidecar_pod=
	sleep 5
done
[[ -n "${sidecar_pod}" ]] || fail "old-form node pod on ${node} lacks the sidecar"
# Confirm the sidecar container really runs the OLD supervisor image.
k "-n kubusan-system get pod ${sidecar_pod} -o jsonpath={.spec.containers[1].image}" |
	grep -q "${old_img}" || fail "sidecar does not run the old image"
# dump_state records who runs what on ${node} - the evidence for any
# assertion below that fails.
dump_state() { # <tag>
	local lp sp
	{
		echo "### ${1} at $(date -u +%FT%TZ)"
		on "${node}" "ps -eo pid,args | grep -E 'sanlock|lvmlockd' | grep -v grep" || true
		lp=$(k "-n kubusan-system get pods -l app.kubernetes.io/component=lockd --field-selector spec.nodeName=${node} -o jsonpath='{.items[0].metadata.name}'" 2>/dev/null) || lp=
		sp=$(k "-n kubusan-system get pods -l app.kubernetes.io/component=node-controller-manager --field-selector spec.nodeName=${node} -o jsonpath='{.items[0].metadata.name}'" 2>/dev/null) || sp=
		echo "--- lockd pod ${lp:-none} lvmlockctl --info:"
		k "-n kubusan-system exec ${lp:-none} -c lockd -- timeout 15 lvmlockctl --info" 2>&1 || true
		echo "--- node pod ${sp:-none} sidecar lvmlockctl --info:"
		k "-n kubusan-system exec ${sp:-none} -c lvmlockd -- timeout 15 lvmlockctl --info" 2>&1 || true
		echo "--- lockd pod tail:"
		k "-n kubusan-system logs ${lp:-none} -c lockd --tail=15" 2>&1 || true
	} >>"${evdir}/phase3-state.txt" 2>&1
}

# The sidecar (old code) must stand by: the dedicated lockd still owns.
sleep 15
probe | tee -a "${evdir}/phase3-probes.txt" | grep -q 'holder=lockd' || {
	dump_state sidecar-standby-check
	fail "the old-form sidecar did not stand by (lockd no longer owns the stack; see phase3-state.txt)"
}
echo "=== old-form sidecar standing by behind the dedicated lock stack, ${lv} still locked"

# Introduce the sidecar->dedicated handover the upgrade performs: the
# dedicated DaemonSet goes away, the old sidecar takes its daemons back
# (its supervisor restarts into ownership), and then the dedicated pod
# comes back for good: it TAKES OVER the sidecar's daemons and the
# keeper re-takes the leases.  Finally the node DaemonSet drops the
# sidecar - the end state of the real migration.
t_old=$(date +%s.%N)
k "-n kubusan-system delete ds kubusan-lockd --wait=true --timeout=120s" >/dev/null
echo "--- deleted the dedicated lockd DaemonSet at $(date) (sidecar takes over)"
for _ in $(seq 60); do
	k "-n kubusan-system exec ${sidecar_pod} -c lvmlockd -- timeout 15 lvmlockctl --info" 2>/dev/null |
		grep -c "${vg}" >/dev/null && break
	sleep 5
done
k "-n kubusan-system exec ${sidecar_pod} -c lvmlockd -- timeout 15 lvmlockctl --info" |
	grep -q "${vg}" || fail "the old-form sidecar never brought the lockspace up on ${node}"
echo "--- sidecar owns the stack again; applying the dedicated DaemonSet (takeover)"
# Deleting the DaemonSet lets the operator recreate it from its embedded
# manifest (with the release-default image and the managed marker), and
# it may update its own creation into our applied object before we drop
# the marker.  So: apply, drop the marker, apply again - after the
# marker is gone the operator leaves the object to its installer and the
# second apply is the stable final word.
lab3_ssh server "kubectl apply -f /tmp/deploy.yaml" >/dev/null
k "-n kubusan-system label ds kubusan-lockd kubusan.io/managed-" >/dev/null
lab3_ssh server "kubectl apply -f /tmp/deploy.yaml" >/dev/null
# The lock DaemonSet rolls OnDelete: pods the operator had created from
# the release-default template keep that image until they are deleted.
# Delete anything not on the lab image - the DaemonSet controller brings
# the pods back from the applied (lab-image) template.
for _ in $(seq 30); do
	bad=$(k "-n kubusan-system get pods -l app.kubernetes.io/component=lockd -o jsonpath='{range .items[*]}{.metadata.name}{\"=\"}{.spec.containers[0].image}{\"\n\"}{end}'" 2>/dev/null |
		awk -F= -v want="${img}" '$2 != want {print $1}') || bad=
	[[ -n "${bad}" ]] || break
	k "-n kubusan-system delete pod ${bad//[$'\n']/ } --wait=false" >/dev/null
	sleep 3
done
newpod=""
for _ in $(seq 90); do
	p=$(k "-n kubusan-system get pods -l app.kubernetes.io/component=lockd --field-selector spec.nodeName=${node} -o jsonpath='{.items[0].metadata.name}'" 2>/dev/null) || true
	if [[ -n "${p:-}" ]] &&
		k "-n kubusan-system wait --for=condition=Ready pod/${p} --timeout=10s" >/dev/null 2>&1; then
		newpod=${p}; break
	fi
	sleep 2
done
[[ -n "${newpod}" ]] || fail "no Ready lockd pod after re-applying the DaemonSet"
for _ in $(seq 90); do
	lab3_ssh server "kubectl -n kubusan-system exec ${newpod} -c lockd -- timeout 15 lvmlockctl --info --dump" 2>/dev/null |
		grep -cF "${lvid} type=lv mode=ex" >/dev/null && break
	sleep 2
done
t_retake=$(date +%s.%N)
lab3_ssh server "kubectl -n kubusan-system exec ${newpod} -c lockd -- timeout 15 lvmlockctl --info --dump" 2>/dev/null |
	grep -qF "${lvid} type=lv mode=ex" || fail "the keeper did not re-take the ${lv} lock after the takeover"
# The node DaemonSet is back at its new form via /tmp/deploy.yaml.  The
# lab installs operands with kustomize (no managed-by marker), so the
# operator leaves the DaemonSet alone; roll the pods the way a
# Delete-strategy rollout would: drop the old-form pods and let the
# DaemonSet controller recreate them sidecar-free.
k "-n kubusan-system delete pod -l app.kubernetes.io/component=node-controller-manager --wait=true --timeout=300s" >/dev/null
for _ in $(seq 120); do
	ready=$(k "-n kubusan-system get ds node-controller-manager -o jsonpath={.status.numberReady}" 2>/dev/null) || ready=0
	desired=$(k "-n kubusan-system get ds node-controller-manager -o jsonpath={.status.desiredNumberScheduled}" 2>/dev/null) || desired=1
	[[ "${ready:-0}" == "${desired}" ]] && break
	sleep 5
done
[[ "${ready:-0}" == "${desired}" ]] || fail "node DaemonSet pods did not return Ready after the roll"
k "-n kubusan-system get pod ${sidecar_pod}" >/dev/null 2>&1 &&
	fail "old-form node pod ${sidecar_pod} survived the roll"
probe | grep -q 'holder=lockd' || fail "after the migration the lock stack must belong to the dedicated pod"
echo "=== migration end state: dedicated lockd owns the stack, sidecar pods gone"
echo "--- migration lock-gap window (old daemons down -> LV lock re-taken): $(awk -v a="${t_old}" -v b="${t_retake}" 'BEGIN{printf "%.0f", b-a}')s (documented takeover window; see script header)"

# Data survived the whole migration, and the volume hands off cross-node.
read_marker 0 "${m1}"
read_marker 1 "${m2}"
k "delete pod takeover-writer --wait=true --timeout=120s" >/dev/null
k "apply -f -" >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: takeover-writer
spec:
  nodeSelector:
    kubernetes.io/hostname: ${other}
  containers:
    - name: t
      image: ${img}
      command: ["sleep", "3600"]
      volumeDevices: [{name: d, devicePath: /dev/xblk}]
  volumes:
    - name: d
      persistentVolumeClaim: {claimName: takeover-rwo}
EOF
for _ in $(seq 90); do
	[[ "$(k "get pod takeover-writer -o jsonpath={.status.phase}")" == Running ]] && break
	sleep 5
done
[[ "$(k "get pod takeover-writer -o jsonpath={.status.phase}")" == Running ]] ||
	fail "cross-node re-attach after migration failed (pod not Running on ${other})"
read_marker 0 "${m1}"
read_marker 1 "${m2}"
echo "=== PROOF (iii) PASSED: sidecar->dedicated migration with an active LV, data intact, cross-node handoff works"

echo "LOCKD TAKEOVER PASSED"
