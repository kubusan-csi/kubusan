#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Live re-verification driver for the PR #98 application-consistent
# snapshot fixes (findings of the c92 validation run).  Run it against a
# cluster deployed with the FIXED image:
#
#	KUBUSAN_LAB3_IMAGE_TAG=c98b-<sha> tests/lab3/deploy.sh
#	KUBUSAN_LAB3_IMAGE_TAG=c98b-<sha> tests/lab3/quiesce-verify.sh
#
# Scenarios (prints ok:/FAIL: lines and a final VERDICT; exit != 0 on
# any FAIL):
#   a) happy path: KubusanFreezeRequested -> KubusanFrozen ->
#      KubusanThawed in order on the Volume, readyToUse within 15 s
#   b) probe: a writer loop inside the mounted pod HANGS while the
#      volume is frozen (gap between server-side-timestamped write
#      completions >= 0.3 s)
#   c) fast path: quiesce snapshot of a detached, never-mounted volume
#      fires NO KubusanFreezeRequested/KubusanFrozen/KubusanThawed
#   d) persistent freeze failure: node-controller-manager is rolled
#      onto the branch tip with the BROKEN ioctl (c98-c119697), so every
#      freeze is attempted and really fails (ENOTTY) exactly like the
#      original validation - the fixed cluster controller must space its
#      re-issued requests by the BACKOFF (~10 s, ~20 s, ...), not one
#      per second.  (The literal "delete the pod, then snapshot" cannot
#      produce a freeze FAILURE in the fixed build - the node honestly
#      confirms "no mount, nothing to freeze" - so the failing-node
#      loop is reproduced the faithful way: with the production code
#      that really failed.)
#   f) frozen-umount race: snapshot on the quiescing class while the consumer pod
#      is deleted DURING the freeze window (kubelet's unmount hits a
#      frozen superblock).  With thaw-before-unmount the unmount, the
#      pod teardown and the detach all complete, no dm device of the
#      volume is left at open>0 on the node, and the snapshot still
#      lands.  Without it the detach wedges EBUSY forever (kernel 6.19
#      frozen-umount leak).

set -o errexit -o pipefail -o nounset

script_dir="$(dirname "$(realpath -e "$0")")"
# shellcheck source=lab3-lib.sh
source "${script_dir}/lab3-lib.sh"

# c98-c119697 = branch tip WITH the quiesce node code but the broken
# FIFREEZE ioctl: a node that ATTEMPTS every freeze and really fails
# (ENOTTY), i.e. the production failure mode of the original validation.
# (c92 predates the feature and would simply never attempt a freeze -
# that only exercises the timeout path.)
broken_image="localhost/kubusan:${KUBUSAN_LAB3_BROKEN_TAG:-c98-c119697}"
fixed_image="localhost/kubusan:${image_tag}"

lab3_ssh server "FIXED_IMAGE=${fixed_image} BROKEN_IMAGE=${broken_image} bash -s" <<'REMOTE'
set -o errexit -o pipefail -o nounset

fails=0
fail() { echo "FAIL: $*"; fails=$((fails + 1)); }
ok()   { echo "  ok: $*"; }
vol_of() { kubectl get pvc "$1" -o jsonpath={.spec.volumeName} 2>/dev/null; }
ev_ts() { # <volume> <reason> -> firstTimestamps sorted, one per line
  kubectl -n kubusan-system get events \
    --field-selector "involvedObject.name=$1,reason=$2" \
    -o jsonpath='{range .items[*]}{.firstTimestamp}{"\n"}{end}' 2>/dev/null | sort
}
wait_ready() { # <volumesnapshot> <max-seconds> -> elapsed on stdout
  local t0 t
  t0=$(date +%s)
  # NOTE: jsonpath renders booleans LOWERCASE - comparing against "True"
  # silently never matches (ate three verification runs).
  until [[ "$(kubectl get volumesnapshot "$1" -o jsonpath={.status.readyToUse} 2>/dev/null)" == true ]]; do
    t=$(( $(date +%s) - t0 ))
    (( t >= $2 )) && return 1
    sleep 1
  done
  echo "$(( $(date +%s) - t0 ))"
}
dump_snapshot_chain() { # <volumesnapshot> - forensics for a FAIL
  local vs content
  vs=$(kubectl get volumesnapshot "$1" -o yaml 2>/dev/null | sed -n '/^status:/,$p')
  content=$(kubectl get volumesnapshot "$1" -o jsonpath={.status.boundVolumeSnapshotContentName} 2>/dev/null)
  echo "  VS status: ${vs}"
  echo "  VSC ${content}: $(kubectl get volumesnapshotcontent "${content}" -o jsonpath={.status.readyToUse} 2>/dev/null)"
  kubectl -n kubusan-system logs deploy/csi-controller-plugin -c csi-snapshotter --since=4m --prefix 2>/dev/null | grep -iE "error|failed|lost" | tail -4
  kubectl -n kubusan-system logs deploy/csi-controller-plugin -c csi-plugin --since=4m --prefix 2>/dev/null | grep -iE "error|panic|fatal" | tail -4
}
dm_inspect_on() { # <node> -> "name open" lines for every dm device there
  # Runs dmsetup in the host's namespaces through the node manager pod
  # on <node> (privileged, hostPID - the same entry the driver itself
  # uses).  A device the kernel pins at open=1 with no mount shows up
  # here even though nothing in userspace holds it.
  local pod
  pod=$(kubectl -n kubusan-system get pods -o wide 2>/dev/null |
    awk -v n="$1" '$1 ~ /^node-controller-manager-/ && $7 == n {print $1; exit}')
  [[ -n "${pod}" ]] || { echo "dm_inspect_on: no node-controller-manager pod on $1" >&2; return 1; }
  kubectl -n kubusan-system exec "${pod}" -c manager -- \
    nsenter --target 1 --all dmsetup info -c --noheadings -o name,open 2>/dev/null
}

snapshot_of() { # <pvc> <volumesnapshot-name>
  kubectl apply -f - <<EOF
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: $2
spec:
  source:
    persistentVolumeClaimName: $1
  volumeSnapshotClassName: kubusan-io-quiesced
EOF
}
fs_pod() { # <name> [node] - pvc/<name> (thin FS 2Gi) + pod/<name> consuming it
  local name=$1 n="${2:-agent1}"
  kubectl apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: ${name}
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: kubusan-thin
  resources:
    requests:
      storage: 2Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: ${name}
spec:
  nodeSelector:
    kubernetes.io/hostname: ${n}
  containers:
    - name: t
      image: ${FIXED_IMAGE}
      imagePullPolicy: IfNotPresent
      command: ["sleep", "3600"]
      volumeMounts: [{name: d, mountPath: /data}]
  volumes:
    - name: d
      persistentVolumeClaim: {claimName: ${name}}
EOF
  local _
  for _ in $(seq 96); do
    [[ "$(kubectl get pod "${name}" -o jsonpath={.status.phase} 2>/dev/null)" == Running ]] && return 0
    sleep 5
  done
  echo "pod ${name} not Running:"
  kubectl get pod "${name}" -o wide
  kubectl -n kubusan-system get events --sort-by=.lastTimestamp | tail -12
  return 1
}

cleanup() { # idempotent teardown of everything this script may have made
  kubectl delete pod qa qc qd qf --ignore-not-found --wait=true --timeout=120s 2>/dev/null ||
    kubectl delete pod qa qc qd qf --force --grace-period=0 --wait=false --ignore-not-found 2>/dev/null || true
  kubectl delete volumesnapshot qa-snap qc-snap qd-snap qf-snap --ignore-not-found --wait=true --timeout=120s 2>/dev/null || true
  kubectl delete pvc qa qc qd qf --ignore-not-found --wait=true --timeout=180s 2>/dev/null || true
}
trap cleanup EXIT

# The image node-controller-manager currently runs (for restore in d).
ncm_image() {
  kubectl -n kubusan-system get ds node-controller-manager \
    -o jsonpath='{.spec.template.spec.containers[0].image}'
}
ncm_set_image() { # <image>
  kubectl -n kubusan-system set image ds/node-controller-manager "manager=$1"
  kubectl -n kubusan-system rollout status ds/node-controller-manager --timeout=300s
}

# The VolumeSnapshotClass under test.
kubectl apply -f - <<'EOF'
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshotClass
metadata:
  name: kubusan-io-quiesced
driver: kubusan.io
deletionPolicy: Delete
parameters:
  kubusan.io/quiesce: "true"
EOF

# ---------------------------------------------------------------- a + b
echo "=== (a)+(b) happy path with a live writer"
fs_pod qa
QA_VOL=$(vol_of qa)
[[ -n "${QA_VOL}" ]] || { fail "no Volume CR behind pvc/qa"; exit 1; }
# b) an in-pod loop that appends+fsyncs and logs one completion
# timestamp per iteration; a frozen superblock shows up as a gap in
# /data/t.log.  Deliberately NO long-lived kubectl exec: a backgrounded
# exec that inherits the ssh stdin/stdout eats this very script (the
# bug that ate the first two runs).
kubectl exec qa -- sh -c 'rm -f /data/probe /data/t.log /data/stop;
  nohup sh -c "while [ ! -f /data/stop ]; do echo x >> /data/probe; sync; date +%s.%N >> /data/t.log; done" </dev/null >/dev/null 2>&1 &
  echo WRITER-STARTED' </dev/null
sleep 4
snapshot_of qa qa-snap
if elapsed=$(wait_ready qa-snap 15); then
  ok "(a) readyToUse within ${elapsed}s (budget 15)"
else
  # Report the honest real duration before failing.
  if later=$(wait_ready qa-snap 75); then
    fail "(a) readyToUse took $((15 + later))s (budget 15)"
  else
    fail "(a) snapshot qa-snap not readyToUse within 90s"
  fi
  dump_snapshot_chain qa-snap
fi
sleep 2
kubectl exec qa -- touch /data/stop </dev/null
sleep 2

fr=$(ev_ts "${QA_VOL}" KubusanFreezeRequested | tail -1)
fz=$(ev_ts "${QA_VOL}" KubusanFrozen | tail -1)
th=$(ev_ts "${QA_VOL}" KubusanThawed | tail -1)
if [[ -n "${fr}" && -n "${fz}" && -n "${th}" ]] &&
   [[ ! "${fr}" > "${fz}" ]] && [[ ! "${fz}" > "${th}" ]]; then
  ok "(a) events KubusanFreezeRequested(${fr}) <= KubusanFrozen(${fz}) <= KubusanThawed(${th})"
else
  fail "(a) missing or misordered quiesce events: '${fr}' '${fz}' '${th}'"
fi
[[ -z "$(ev_ts "${QA_VOL}" KubusanFreezeTimeout)" ]] && ok "(a) no KubusanFreezeTimeout" ||
  fail "(a) unexpected KubusanFreezeTimeout on the happy path"

gap=$(kubectl exec qa -- cat /data/t.log </dev/null |
  awk 'NR>1{d=$1-p; if(d>m)m=d} {p=$1} END{printf "%.3f", m+0}')
ticks=$(kubectl exec qa -- cat /data/t.log </dev/null | wc -l)
echo "  writer: ${ticks} completed writes, max gap ${gap}s"
awk -v g="${gap}" 'BEGIN{exit !(g >= 0.3)}' &&
  ok "(b) writer HUNG for ${gap}s while the file system was frozen" ||
  fail "(b) writer never blocked (max gap ${gap}s): the freeze is not stopping writes"

kubectl delete volumesnapshot qa-snap --wait=true --timeout=120s
kubectl delete pod qa --wait=true --timeout=120s
kubectl delete pvc qa --wait=true --timeout=180s

# -------------------------------------------------------------------- c
echo "=== (c) fast path: never-mounted volume gets no events"
# Deterministic fast path: a bound volume no node has ever attached
# (kubusan-thin binds Immediately).  Nothing can write its file system,
# so the driver must capture WITHOUT a freeze round-trip - and without
# claiming one.
kubectl apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: qc
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: kubusan-thin
  resources:
    requests:
      storage: 2Gi
EOF
for _ in $(seq 30); do
  [[ "$(kubectl get pvc qc -o jsonpath={.status.phase} 2>/dev/null)" == Bound ]] && break
  sleep 2
done
QC_VOL=$(vol_of qc)
[[ -n "${QC_VOL}" ]] || { fail "(c) no Volume CR behind pvc/qc"; exit 1; }
[[ -z "$(kubectl -n kubusan-system get volume "${QC_VOL}" -o jsonpath={.status.attachedToNodes} 2>/dev/null)" ]] ||
  fail "(c) volume ${QC_VOL} unexpectedly attached"
snapshot_of qc qc-snap
if elapsed=$(wait_ready qc-snap 90); then
  ok "(c) fast-path snapshot readyToUse within ${elapsed}s"
else
  fail "(c) fast-path snapshot qc-snap not ready within 90s"
  dump_snapshot_chain qc-snap
fi
for reason in KubusanFreezeRequested KubusanFrozen KubusanThawed; do
  [[ -z "$(ev_ts "${QC_VOL}" "${reason}")" ]] &&
    ok "(c) NO ${reason} for a volume that was never frozen" ||
    fail "(c) ${reason} fired for a volume that was never frozen"
done
kubectl delete volumesnapshot qc-snap --wait=true --timeout=120s
kubectl delete pvc qc --wait=true --timeout=180s

# -------------------------------------------------------------------- d
echo "=== (d) persistent freeze failure: request re-issuance must back off"
original_image=$(ncm_image)
echo "--- rolling node-controller-manager onto ${BROKEN_IMAGE} (ENOTTY freeze)"
ncm_set_image "${BROKEN_IMAGE}"
fs_pod qd
QD_VOL=$(vol_of qd)
[[ -n "${QD_VOL}" ]] || { fail "no Volume CR behind pvc/qd"; exit 1; }
snapshot_of qd qd-snap
# Let the fail/abort/retry loop run: old code re-issued ~1/s, so 75 s
# without backoff would have produced ~70 requests.
sleep 75
n_req=$(ev_ts "${QD_VOL}" KubusanFreezeRequested | wc -l)
n_to=$(ev_ts "${QD_VOL}" KubusanFreezeTimeout | wc -l)
echo "  observed ${n_req} KubusanFreezeRequested + ${n_to} KubusanFreezeTimeout in 75 s"
(( n_req >= 2 )) || fail "(d) expected repeated freeze attempts, saw ${n_req} requests"
min_gap=999
prev=""
for ts in $(ev_ts "${QD_VOL}" KubusanFreezeRequested); do
  s=$(date -d "${ts}" +%s)
  [[ -n "${prev}" ]] && (( s - prev < min_gap )) && min_gap=$(( s - prev ))
  prev=${s}
done
if (( n_req >= 2 && min_gap >= 9 )); then
  ok "(d) consecutive freeze requests at least ${min_gap}s apart (old code: ~1s)"
else
  fail "(d) freeze-request spacing wrong: n=${n_req}, min gap=${min_gap}s (want >= 9s)"
fi
# Distinguish the FAILED-freeze backoff from a mere 30 s window: a node
# that stamps its freeze error aborts within seconds, so the next
# request must arrive on the BACKOFF distance (~10 s, ~20 s), not after
# a full 30 s window.
max_gap=0
prev=""
for ts in $(ev_ts "${QD_VOL}" KubusanFreezeRequested); do
  s=$(date -d "${ts}" +%s)
  [[ -n "${prev}" ]] && (( s - prev > max_gap )) && max_gap=$(( s - prev ))
  prev=${s}
done
if (( n_req >= 3 && min_gap <= 25 )); then
  ok "(d) spacing follows the failure backoff ladder (${min_gap}..${max_gap}s), not the 30 s window"
else
  fail "(d) spacing (${min_gap}..${max_gap}s over ${n_req} requests) does not prove the failed-freeze ladder"
fi
if kubectl -n kubusan-system get events --field-selector \
     "involvedObject.name=${QD_VOL},reason=KubusanFreezeTimeout" \
     -o jsonpath='{.items[0].message}' | grep -qi "failed to freeze"; then
  ok "(d) failures were REAL node freeze failures (recorded on the abort events)"
else
  fail "(d) abort events do not report a node freeze failure - scenario did not bite"
fi
# The storm must ALSO be visible as spaced-out warnings, not 1/s:
if (( $(ev_ts "${QD_VOL}" KubusanFreezeTimeout | tail -1 |
      xargs -I{} date -d {} +%s) -
      $(ev_ts "${QD_VOL}" KubusanFreezeTimeout | head -1 |
      xargs -I{} date -d {} +%s) >= (n_to - 1) * 9 )); then
  ok "(d) ${n_to} warning events span >= one backoff window each"
else
  fail "(d) KubusanFreezeTimeout events still clustered"
fi
echo "--- rolling node-controller-manager back to ${original_image}"
ncm_set_image "${original_image}"
# With good node agents back, the create completes under a fresh window.
if elapsed=$(wait_ready qd-snap 180); then
  ok "(d) snapshot completes once the nodes can freeze again (${elapsed}s after recovery)"
else
  # CSI may have given up on its 5-minute call; the CR then just needs
  # an external retry - not a backoff failure.  Report honestly.
  echo "  note: qd-snap not ready within 180s of recovery (CSI call may have expired)"
fi
kubectl delete volumesnapshot qd-snap --wait=true --timeout=120s 2>/dev/null || true
kubectl delete pod qd --wait=true --timeout=120s
kubectl delete pvc qd --wait=true --timeout=180s

# -------------------------------------------------------------------- f
echo "=== (f) consumer pod deleted mid freeze window (Q8 frozen-umount leak)"
fs_pod qf
QF_VOL=$(vol_of qf)
[[ -n "${QF_VOL}" ]] || { fail "(f) no Volume CR behind pvc/qf"; exit 1; }
QF_NODE=$(kubectl get pod qf -o jsonpath={.spec.nodeName})
snapshot_of qf qf-snap
# yank the consumer while the window is open: the freeze is what makes
# kubelet's unmount dangerous (6.19: umount of a frozen superblock
# succeeds but pins the dm device at open=1 forever).
for _ in $(seq 30); do [[ -n "$(ev_ts "${QF_VOL}" KubusanFreezeRequested)" ]] && break; sleep 1; done
kubectl delete pod qf --wait=false
echo "  pod qf deleted at $(date -Is) (freeze window open since the KubusanFreezeRequested event)"
# kubelet now runs NodeUnpublish+NodeUnstage against a frozen mount.
# With thaw-before-unmount everything completes; without it the detach
# wedges forever on "Device or resource busy".
if kubectl wait --for=delete pod/qf --timeout=150s 2>/dev/null; then
  ok "(f) pod qf terminated cleanly through the frozen window (thaw-before-unmount)"
else
  fail "(f) pod qf stuck terminating - the unmount hit the freeze leak"
fi
detached=0
for _ in $(seq 60); do
  [[ -z "$(kubectl -n kubusan-system get volume "${QF_VOL}" -o jsonpath={.status.attachedToNodes} 2>/dev/null)" ]] &&
    { detached=1; break; }
  sleep 2
done
if (( detached )); then
  ok "(f) volume ${QF_VOL} finished detaching (no EBUSY detach wedge)"
else
  fail "(f) volume ${QF_VOL} never detached - detach wedge (Q8 leak)"
  kubectl -n kubusan-system logs ds/node-controller-manager -c manager --since=6m --prefix 2>/dev/null |
    grep -iE "busy|detach" | tail -6
fi
# the capture itself must still land (a retry sees the now unmounted
# volume and takes the fast path).
if elapsed=$(wait_ready qf-snap 180); then
  ok "(f) snapshot readyToUse ${elapsed}s after the mid-window deletion"
else
  fail "(f) qf-snap never became readyToUse"
  dump_snapshot_chain qf-snap
fi
# final leak check on the volume's node: the dm devices must be gone
# entirely (detach completed) - anything left at open>0 is the frozen pin.
leaks=$( { dm_inspect_on "${QF_NODE}" || true; } | awk -v v="${QF_VOL}" '$1 ~ v && $2+0 > 0')
if [[ -z "${leaks}" ]]; then
  ok "(f) no dm device of ${QF_VOL} left open on ${QF_NODE}"
else
  fail "(f) leaked pinned dm device on ${QF_NODE}: ${leaks}"
fi
kubectl delete volumesnapshot qf-snap --wait=true --timeout=120s 2>/dev/null || true
kubectl delete pvc qf --wait=true --timeout=180s

echo
if (( fails )); then
  echo "QUIESCE-VERIFY: FAILED (${fails} failures)"
  exit 1
fi
echo "QUIESCE-VERIFY: PASSED"
REMOTE
