#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# Shared helpers for the KubeVirt VM consumer tests (tests/t/vm-*.sh).
#
# run.sh sources this file unconditionally; it only defines functions and
# defaults, so clusters without KubeVirt are unaffected -- the VM tests
# gate themselves with ksan-requires-kubevirt (SKIP, exit code 77).
#
# Tunables (environment, defaults in parentheses):
#
#   VM_CONTAINERDISK       containerdisk image the VMs boot from
#                          (quay.io/kubevirt/cirros-container-disk-demo:latest).
#                          NOTE: bigger containerdisks do NOT fit the small
#                          test DVs: quay.io/containerdisks/fedora has a
#                          5 GiB virtual image (ubuntu 2.2 GiB, debian
#                          3 GiB, centos-stream 10 GiB) and CDI rejects them
#                          for a 2Gi PVC ("virtual image size ... is larger
#                          than the reported available storage"). Keep cirros
#                          unless KUBUSAN_VM_SIZE is raised accordingly.
#   VM_IMPORT_SOURCE       CDI DataVolume import source: "registry" (default,
#                          spec.source.registry.url=docker://$VM_CONTAINERDISK,
#                          works with any OCI image) or "container-disk"
#                          (spec.source.containerDisk.image, requires a CDI
#                          import-capable containerdisk image).
#   KUBUSAN_VM_NAMESPACE   dedicated namespace created per VM test and
#                          deleted with it (kubusan-vm-test)
#   KUBUSAN_VM_SIZE        root disk size (2Gi)
#   KUBUSAN_VM_MEMORY      guest memory (1Gi)
#   KUBUSAN_VM_BOOT_MAX_SECONDS
#                          performance gate per start->Running transition
#                          (60; measured ~9-10.5s incl. CSI attach on bare
#                          metal, ~6s clean stop)
#   KUBUSAN_FEATURE_FS_SNAPSHOTS=1
#                          declare filesystem-mode volume snapshots as
#                          available (product gap, issue #85); equivalent to
#                          --feature fs-snapshots. Gates tests/t/vm-snapshot-restore.sh.
#   KSAN_VM_CONSOLE_USER / KSAN_VM_CONSOLE_PASSWORD
#                          serial console credentials (cirros/gocubsgo, the
#                          cirros containerdisk defaults; the image has
#                          NOPASSWD sudo, so guest commands needing root
#                          privileges are passed as "sudo ...")

# shellcheck disable=SC2154  # repo_root is provided by run.sh
KSAN_VM_CONSOLE="${KSAN_VM_CONSOLE:-${repo_root}/tests/kubevirt/guest_console.py}"
: "${VM_CONTAINERDISK:=quay.io/kubevirt/cirros-container-disk-demo:latest}"
: "${VM_IMPORT_SOURCE:=registry}"
: "${KUBUSAN_VM_NAMESPACE:=kubusan-vm-test}"
: "${KUBUSAN_VM_SIZE:=2Gi}"
: "${KUBUSAN_VM_MEMORY:=1Gi}"
: "${KUBUSAN_VM_BOOT_MAX_SECONDS:=60}"
export KSAN_VM_CONSOLE VM_CONTAINERDISK VM_IMPORT_SOURCE KUBUSAN_VM_NAMESPACE
export KUBUSAN_VM_SIZE KUBUSAN_VM_MEMORY KUBUSAN_VM_BOOT_MAX_SECONDS

# Usage: ksan-requires-kubevirt
# Declarative attribute for tests/t/vm-*.sh: skip (exit 77, with reason)
# unless the cluster runs KubeVirt with CDI and the local machine has the
# tools the guest-console harness drives them through. Evaluated both by
# the suite eligibility check (before the cluster is touched) and when the
# test is sourced.
ksan-requires-kubevirt() {
    if ! kubectl get crd virtualmachines.kubevirt.io > /dev/null 2>&1; then
        echo "SKIP: no VirtualMachine CRD (kubevirt.io) on this cluster (no KubeVirt/CNV)" >&2
        exit 77
    fi
    if ! kubectl get crd datavolumes.cdi.kubevirt.io > /dev/null 2>&1; then
        echo "SKIP: KubeVirt CRDs present but no DataVolume CRD (cdi.kubevirt.io) (no CDI)" >&2
        exit 77
    fi
    if ! command -v virtctl > /dev/null 2>&1; then
        echo "SKIP: virtctl is not in PATH (VMs cannot be started or accessed; see tests/kubevirt/README.md)" >&2
        exit 77
    fi
    if ! python3 -c 'import pexpect' > /dev/null 2>&1; then
        echo "SKIP: python3 with pexpect is not available (guest console harness tests/kubevirt/guest_console.py)" >&2
        exit 77
    fi
}
export -f ksan-requires-kubevirt

# Usage: ksan-requires-fs-snapshots
# Gate for the still-unimplemented filesystem-mode volume snapshots
# (product gap, issue #85: the CSI driver answers Unimplemented). Declared
# available with KUBUSAN_FEATURE_FS_SNAPSHOTS=1 or --feature fs-snapshots
# once the feature ships; until then the gated tests skip cleanly and the
# block-mode variant (tests/t/vm-snapshot-restore-block.sh) covers the
# snapshot -> restore -> clone VM flow.
ksan-requires-fs-snapshots() {
    [[ "${KUBUSAN_FEATURE_FS_SNAPSHOTS:-0}" == 1 ]] && return
    local feature
    # shellcheck disable=SC2154  # ksan_features is provided by the deployer
    for feature in ${ksan_features}; do
        if [[ "${feature}" == fs-snapshots ]]; then
            return
        fi
    done
    echo "SKIP: filesystem-mode volume snapshots are not implemented by KubuSAN (issue #85); set KUBUSAN_FEATURE_FS_SNAPSHOTS=1 or --feature fs-snapshots when the feature ships" >&2
    exit 77
}
export -f ksan-requires-fs-snapshots

# Usage: ksan-vm-prepare
# Create (or reuse) the per-suite namespace and purge resources a
# previously failed VM test may have left behind in it.
ksan-vm-prepare() {
    local ns="${KUBUSAN_VM_NAMESPACE}" phase

    phase="$( kubectl get namespace "$ns" -o jsonpath='{.status.phase}' --ignore-not-found )"
    if [[ "${phase}" == Terminating ]]; then
        ksan-stage "Namespace \"%s\" of a previous run is still terminating, waiting..." "${ns}"
        kubectl wait --for=delete "namespace/${ns}" --timeout=300s
    fi
    kubectl create namespace "${ns}" --dry-run=client -o yaml | kubectl apply -f -

    # OpenShift CNV blocks VM management traffic (e.g. the serial console
    # the guest harness uses) via OVN network policies unless the VM
    # namespace carries the kubevirt.io label; plain metadata on vanilla
    # KubeVirt, so always apply.
    kubectl label --overwrite "namespace/${ns}" kubevirt.io= > /dev/null 2>&1 || true

    ksan-vm-purge
}
export -f ksan-vm-prepare

# Usage: ksan-vm-purge
# Best-effort removal of all VM test resources in the namespace, waiting
# for VMI deletion (volume detach) and PVC deletion (volume deletion) so
# the next DV/PVC with the same name starts from a clean state.
ksan-vm-purge() {
    local ns="${KUBUSAN_VM_NAMESPACE}"

    if [[ -n "$( kubectl get virtualmachine --namespace "${ns}" --no-headers --ignore-not-found )" ]]; then
        ksan-stage 'Purging VirtualMachines left over from a previous failed run...'
        kubectl delete virtualmachine --all --namespace "${ns}" --ignore-not-found --wait=false
        ksan-poll 2 46 \
            "[[ -z \"\$( kubectl get virtualmachineinstance --namespace '${ns}' --no-headers --ignore-not-found )\" ]]" || true
    fi
    kubectl delete virtualmachineinstancemigration --all --namespace "${ns}" --ignore-not-found --wait=false
    kubectl delete volumesnapshot --all --namespace "${ns}" --ignore-not-found --wait=false
    kubectl delete datavolume --all --namespace "${ns}" --ignore-not-found --wait=false
    kubectl delete persistentvolumeclaim --all --namespace "${ns}" --ignore-not-found --timeout=120s || true
    ksan-poll 2 46 \
        "[[ -z \"\$( kubectl get persistentvolumeclaim --namespace '${ns}' --no-headers --ignore-not-found )\" ]]" || true
}
export -f ksan-vm-purge

# Usage: ksan-vm-cleanup
# Delete the per-suite namespace (VMs, DVs, snapshots, PVCs and the
# KubuSAN volumes behind them) and wait until it is gone.
ksan-vm-cleanup() {
    local ns="${KUBUSAN_VM_NAMESPACE}"
    ksan-stage "Deleting namespace \"%s\"..." "${ns}"
    kubectl delete namespace "${ns}" --timeout=300s
}
export -f ksan-vm-cleanup

# Usage: ksan-vm-dv <name> <access-mode> <volume-mode> <size> <source>
# Create a DataVolume. source: "import" (containerdisk from
# VM_IMPORT_SOURCE), "blank", or "snapshot:<volumesnapshot-name>".
ksan-vm-dv() {
    [[ $# == 5 ]] || { echo "usage: ${FUNCNAME[0]} name access-mode volume-mode size source"; return 2; }

    local name=$1 access=$2 volmode=$3 size=$4 source=$5 src

    case "${source}" in
    import)
        case "${VM_IMPORT_SOURCE}" in
        registry)
            # The registry source pulls the containerdisk image layer with
            # the disk in it through CDI's importer; works with any OCI
            # registry the cluster can reach.
            src="    registry:
      url: docker://${VM_CONTAINERDISK}"
            ;;
        container-disk)
            src="    containerDisk:
      image: ${VM_CONTAINERDISK}"
            ;;
        *)
            echo "invalid VM_IMPORT_SOURCE \"${VM_IMPORT_SOURCE}\" (registry | container-disk)" >&2
            return 1
            ;;
        esac
        ;;
    blank)
        src='    blank: {}'
        ;;
    snapshot:*)
        # NOTE (observed with the lab CDI): spec.source.snapshot.volumeSnapshotKind
        # is rejected as unknown field by strict decoding, while the
        # namespace is required.
        src="    snapshot:
      name: ${source#snapshot:}
      namespace: ${KUBUSAN_VM_NAMESPACE}"
        ;;
    *)
        echo "invalid DataVolume source \"${source}\" (import | blank | snapshot:<name>)" >&2
        return 1
        ;;
    esac

    kubectl create --namespace "${KUBUSAN_VM_NAMESPACE}" -f - <<EOF
apiVersion: cdi.kubevirt.io/v1beta1
kind: DataVolume
metadata:
  name: $name
spec:
  source:
$src
  pvc:
    accessModes:
      - $access
    volumeMode: $volmode
    storageClassName: kubusan-$mode
    resources:
      requests:
        storage: $size
EOF
}
export -f ksan-vm-dv

# Usage: ksan-vm-wait-dv <name> <timeout_seconds>
ksan-vm-wait-dv() {
    [[ $# == 2 ]] || { echo "usage: ${FUNCNAME[0]} name timeout"; return 2; }

    local name=$1 timeout=$2 t0 elapsed phase
    t0="$( date +%s )"
    # ksan-poll takes <delay> <tries>; convert the seconds budget.
    if ! ksan-poll 2 "$(( timeout / 2 + 1 ))" \
        "[[ \"\$( kubectl get datavolume \"$name\" --namespace '${KUBUSAN_VM_NAMESPACE}' -o jsonpath='{.status.phase}' 2> /dev/null )\" == Succeeded ]]"; then
        phase="$( kubectl get datavolume "$name" --namespace "${KUBUSAN_VM_NAMESPACE}" -o jsonpath='{.status.phase}' 2> /dev/null || true )"
        echo "DataVolume \"$name\" did not reach Succeeded within ${timeout}s (phase: ${phase:-unknown})" >&2
        kubectl get datavolume "$name" --namespace "${KUBUSAN_VM_NAMESPACE}" -o yaml 2> /dev/null |
            sed -n '/^status:/,$p' | head -n 40 >&2 || true
        kubectl get events --namespace "${KUBUSAN_VM_NAMESPACE}" --sort-by=.lastTimestamp 2> /dev/null |
            tail -n 20 >&2 || true
        return 1
    fi
    elapsed=$(( $( date +%s ) - t0 ))
    echo "DataVolume \"$name\" ready in ${elapsed}s"
}
export -f ksan-vm-wait-dv

# Usage: ksan-vm-create <vm-name> <pvc-name> [LiveMigrate]
# Create a minimal VirtualMachine booting from the given PVC (pod network,
# 1 vCPU). Pass "LiveMigrate" as the third argument to add the
# evictionStrategy (migration itself is driven by virtctl migrate and uses
# whatever migration network the cluster is configured with -- no NAD is
# assumed or required).
ksan-vm-create() {
    [[ $# -ge 2 ]] || { echo "usage: ${FUNCNAME[0]} vm-name pvc-name [LiveMigrate]"; return 2; }

    local name=$1 pvc=$2 eviction=''
    [[ ${3:-} == LiveMigrate ]] && eviction='      evictionStrategy: LiveMigrate'

    kubectl create --namespace "${KUBUSAN_VM_NAMESPACE}" -f - <<EOF
apiVersion: kubevirt.io/v1
kind: VirtualMachine
metadata:
  name: $name
spec:
  runStrategy: Manual
  template:
    spec:
${eviction}
      domain:
        cpu:
          cores: 1
        memory:
          guest: ${KUBUSAN_VM_MEMORY}
        devices:
          disks:
            # NOTE: the legacy block device field was removed from the
            # kubevirt.io/v1 API (strict decoding rejects it); a
            # volumeMode: Block PVC attached through a plain disk device is
            # exposed raw to the guest, dd writes included.
            - name: rootfs
              disk:
                bus: virtio
          interfaces:
            - name: default
              masquerade: {}
      networks:
        - name: default
          pod: {}
      volumes:
        - name: rootfs
          persistentVolumeClaim:
            claimName: $pvc
EOF
}
export -f ksan-vm-create

# Usage: ksan-vm-start <vm-name>
# virtctl start, wait for the VMI to reach Running, and enforce the
# KUBUSAN_VM_BOOT_MAX_SECONDS budget for the start->Running transition
# (includes the CSI attach for a fresh node placement).
ksan-vm-start() {
    [[ $# == 1 ]] || { echo "usage: ${FUNCNAME[0]} vm-name"; return 2; }

    local name=$1 t0 elapsed
    t0="$( date +%s )"
    virtctl start "$name" --namespace "${KUBUSAN_VM_NAMESPACE}"
    if ! ksan-poll 1 300 \
        "[[ \"\$( kubectl get virtualmachineinstance \"$name\" --namespace '${KUBUSAN_VM_NAMESPACE}' -o jsonpath='{.status.phase}' 2> /dev/null )\" == Running ]]"; then
        echo "VM \"$name\" did not reach Running within 300s" >&2
        kubectl get virtualmachineinstance "$name" --namespace "${KUBUSAN_VM_NAMESPACE}" -o yaml 2> /dev/null |
            sed -n '/^status:/,$p' | head -n 60 >&2 || true
        kubectl get events --namespace "${KUBUSAN_VM_NAMESPACE}" --sort-by=.lastTimestamp 2> /dev/null |
            tail -n 20 >&2 || true
        return 1
    fi
    elapsed=$(( $( date +%s ) - t0 ))
    echo "VM \"$name\" reached Running in ${elapsed}s (node $( ksan-vm-node "$name" ))"
    if (( elapsed > KUBUSAN_VM_BOOT_MAX_SECONDS )); then
        echo "FAIL: VM \"$name\" took ${elapsed}s to boot, above the KUBUSAN_VM_BOOT_MAX_SECONDS budget (${KUBUSAN_VM_BOOT_MAX_SECONDS}s)" >&2
        return 1
    fi
}
export -f ksan-vm-start

# Usage: ksan-vm-stop <vm-name>
# Graceful virtctl stop, waiting for the VMI (and with it the launcher
# pod and the volume detach) to be gone.
ksan-vm-stop() {
    [[ $# == 1 ]] || { echo "usage: ${FUNCNAME[0]} vm-name"; return 2; }

    local name=$1 t0 elapsed
    t0="$( date +%s )"
    virtctl stop "$name" --namespace "${KUBUSAN_VM_NAMESPACE}"
    if ! ksan-poll 1 180 \
        "[[ -z \"\$( kubectl get virtualmachineinstance \"$name\" --namespace '${KUBUSAN_VM_NAMESPACE}' --ignore-not-found )\" ]]"; then
        echo "VMI of VM \"$name\" was not deleted within 180s of virtctl stop" >&2
        return 1
    fi
    elapsed=$(( $( date +%s ) - t0 ))
    echo "VM \"$name\" stopped and detached in ${elapsed}s"
}
export -f ksan-vm-stop

# Usage: ksan-vm-phase <vmi-name>
# Running status of the VMI (empty when it does not (yet) exist).
# Output-terminator contract (see ksan-vm-node): every value helper here
# terminates its output with a newline; single-value readers strip it via
# "$()" and aggregation readers (sort -u over several calls) need it.
ksan-vm-phase() {
    kubectl get virtualmachineinstance "$1" --namespace "${KUBUSAN_VM_NAMESPACE}" \
        -o jsonpath='{.status.phase}' 2> /dev/null || true
    echo
}
export -f ksan-vm-phase

# Usage: ksan-vm-node <vmi-name>
# Node the VMI runs (or ran) on.
# jsonpath emits NO trailing newline, and $() stripping hides that as
# long as one call feeds one comparison. Aggregating helpers over
# several calls breaks: piping multiple ksan-vm-node outputs through
# sort -u concatenated them into one line ("node1node1node1"), so a
# perfectly converged (or spread) trio failed its placement check.
# Terminate the line so each value is one record.
ksan-vm-node() {
    kubectl get virtualmachineinstance "$1" --namespace "${KUBUSAN_VM_NAMESPACE}" \
        -o jsonpath='{.status.nodeName}' 2> /dev/null || true
    echo
}
export -f ksan-vm-node

# Usage: ksan-vm-condition <vmi-name> <condition-type>
# Status of a VMI condition (empty when the condition is absent).
ksan-vm-condition() {
    kubectl get virtualmachineinstance "$1" --namespace "${KUBUSAN_VM_NAMESPACE}" \
        -o jsonpath="{.status.conditions[?(@.type==\"$2\")].status}" 2> /dev/null || true
    echo
}
export -f ksan-vm-condition

# Usage: ksan-vm-guest <vmi-name> <overall-timeout> <cmd> [<cmd>...]
# Run commands in the guest through the serial console harness
# (guest_console.py, --strict), retrying the whole session until every
# command exits 0 or the timeout expires: right after boot the console
# login can take a few seconds. Prints the session transcript.
ksan-vm-guest() {
    [[ $# -ge 3 ]] || { echo "usage: ${FUNCNAME[0]} vmi-name timeout cmd..."; return 2; }

    local name=$1 timeout=$2
    shift 2
    local deadline=$(( $( date +%s ) + timeout )) out rc
    while :; do
        # NB: capture the status from the substitution itself -- "$?" after
        # the fi would be the status of the if statement (always 0 when the
        # condition failed and there is no else branch), silently turning
        # every guest failure into an rc=0 "retry" until the deadline.
        rc=0
        out="$( python3 "${KSAN_VM_CONSOLE}" \
            --namespace "${KUBUSAN_VM_NAMESPACE}" --strict -- "${name}" "$@" 2>&1 )" || rc=$?
        if (( rc == 0 )); then
            printf '%s\n' "${out}"
            return 0
        fi
        if (( $( date +%s ) >= deadline )); then
            printf '%s\n' "${out}" >&2
            echo "guest console commands on \"$name\" failed within ${timeout}s (VMI phase: $( ksan-vm-phase "$name" ))" >&2
            return "${rc}"
        fi
        sleep 5
    done
}
export -f ksan-vm-guest

# Usage: ksan-vm-guest-out <vmi-name> <overall-timeout> <cmd>
# Run one command in the guest and print just its stdout (CRs stripped),
# with the same session retry semantics as ksan-vm-guest.
ksan-vm-guest-out() {
    [[ $# == 3 ]] || { echo "usage: ${FUNCNAME[0]} vmi-name timeout cmd"; return 2; }

    local name=$1 timeout=$2 cmd=$3
    local deadline=$(( $( date +%s ) + timeout )) out rc
    while :; do
        # Same status-capture caveat as ksan-vm-guest: "$?" after the fi
        # would always be 0, see there.
        rc=0
        out="$( python3 "${KSAN_VM_CONSOLE}" \
            --namespace "${KUBUSAN_VM_NAMESPACE}" --out -- "${name}" "${cmd}" 2>&1 )" || rc=$?
        if (( rc == 0 )); then
            printf '%s\n' "${out//$'\r'/}"
            return 0
        fi
        if (( $( date +%s ) >= deadline )); then
            printf '%s\n' "${out}" >&2
            echo "guest console command on \"$name\" failed within ${timeout}s (VMI phase: $( ksan-vm-phase "$name" )): ${cmd}" >&2
            return "${rc}"
        fi
        sleep 5
    done
}
export -f ksan-vm-guest-out

# Usage: ksan-vm-guest-sha256 <vmi-name> <overall-timeout> <cmd>
# Run a command producing a sha256sum line in the guest and print just
# the 64 hex digest.
ksan-vm-guest-sha256() {
    [[ $# == 3 ]] || { echo "usage: ${FUNCNAME[0]} vmi-name timeout cmd"; return 2; }

    local digest
    digest="$( ksan-vm-guest-out "$1" "$2" "$3" | sed -n -e 's/^\([0-9a-f]\{64\}\).*/\1/p' | head -n 1 )"
    if [[ -z "${digest}" ]]; then
        echo "no sha256 digest in guest output of: $3" >&2
        return 1
    fi
    printf '%s\n' "${digest}"
}
export -f ksan-vm-guest-sha256

# ---------------------------------------------------------------------------
# Serial-console command relay
#
# The virt-api serial console drops single input lines beyond ~1 KiB
# (observed sharply on CNV 4.22: 1024 bytes through, 1150 bytes never
# reach the guest on any client version, at any send pace, with the
# guest in canonical mode or not). guest_console.py wraps every command
# with its marker protocol, so anything approaching the limit from the
# command side is unreachable: the session dies with "console lost".
# Short lines always work, so long commands are relayed as FILES: the
# payload is base64-folded into short chunks on the host, appended to a
# scratch file in the guest one console line at a time, decoded and
# verified against the expected sha256 INSIDE the guest, and only then
# executed. A chunk cut off mid-line is therefore caught by the digest
# check, never silently executed; the enclosing ksan-vm-guest session
# retry starts over with rm, so the whole upload is idempotent.
#
# Usage: ksan-vm-relay-chunks [width]   (reads stdin)
# Encode stdin to base64 and print it folded to <width> characters per
# line (default 800 -- comfortably below the console line limit even
# with the marker protocol and the append command around it). A pure
# host-side filter; proven offline by ksan-vm-relay-selftest.
ksan-vm-relay-chunks() {
    local width=${1:-800}
    # fold leaves a final PARTIAL line unterminated, and a
    # while IFS= read -r consumer treats trailing data without a newline
    # as no line at all (read returns non-zero and the loop body never
    # runs) -- the last chunk would silently never reach the guest and
    # only the sha256 guard would catch it, failing the upload
    # deterministically whenever the payload is not an exact multiple of
    # the fold width. Terminate the stream explicitly.
    base64 | tr -d '\n' | fold -w "${width}"; printf '\n'
}
export -f ksan-vm-relay-chunks

# Usage: ksan-vm-script-put <vmi-name> <overall-timeout> <guest-path> <content>
# Stage <content> as a file at <guest-path> in the guest through the
# console relay (chunked append, base64 decode, sha256 check against the
# locally computed digest -- all inside ONE retried console session, so
# a mid-upload console hiccup re-starts from the rm and cannot leave a
# half file in place). The guest needs base64 and sha256sum (the cirros
# containerdisk ships both; the vm tests already probe sha256sum). The
# <guest-path> is typed into the guest shell verbatim, so quote host
# side and escape what the guest must expand: "\$HOME/relay.sh".
ksan-vm-script-put() {
    [[ $# == 4 ]] || { echo "usage: ${FUNCNAME[0]} vmi-name timeout guest-path content"; return 2; }

    local name=$1 timeout=$2 path=$3 content=$4
    local want chunk
    want="$( printf '%s\n' "${content}" | sha256sum | cut -d' ' -f1 )"
    local -a cmds=( "rm -f ${path}.b64 ${path}" )
    while IFS= read -r chunk; do
        # base64's alphabet cannot contain a single quote, so the chunk
        # is single-quoting-safe verbatim.
        cmds+=( "printf '%s' '${chunk}' >> ${path}.b64" )
    done < <( printf '%s\n' "${content}" | ksan-vm-relay-chunks )
    # The digest check is part of the session: a wrong digest exits 1,
    # the session retries from the rm until the timeout, and a persisting
    # mismatch fails the call -- an unverified script is never executed.
    cmds+=(
        "base64 -d ${path}.b64 > ${path}"
        "[ \"\$( sha256sum ${path} | cut -d' ' -f1 )\" = ${want} ]"
    )
    ksan-vm-guest "${name}" "${timeout}" "${cmds[@]}" > /dev/null
}
export -f ksan-vm-script-put

# Usage: ksan-vm-relay-selftest [log-file]
# Offline proof of the relay chunker (no cluster): a >3 KiB payload with
# quote-heavy and non-ASCII content round-trips chunk-for-byte identical
# with matching sha256; the while IFS= read -r consumer shape used by
# ksan-vm-script-put receives every chunk (terminated-stream guard); and
# BOTH damage shapes the console can inflict -- a middle chunk truncated
# by one byte and the final chunk cut at the line limit -- are caught by
# the digest check. Logs to [log-file]
# (default /tmp/opencode/c45-relay-selftest.log) and to stdout.
ksan-vm-relay-selftest() {
    local log=${1:-/tmp/opencode/c45-relay-selftest.log}
    local work rc=0
    work="$( mktemp -d )" || return 1
    # Rebuild <chunks-file> from the folded base64 lines the way the
    # guest does it, print its sha256.
    _ksan_relay_digest() { tr -d '\n' < "$1" | base64 -d 2> /dev/null | sha256sum | cut -d' ' -f1; }
    _ksan_relay_note() { printf '%s\n' "$*" | tee -a "${log}"; }

    {
        echo "=== relay chunker selftest $( date -Is ) on $( uname -sr )"
        echo "payload: >3 KiB with quotes, backslashes, non-ASCII, long lines"
    } >> "${log}"

    # Payload with everything the relay must survive verbatim.
    {
        seq 1 400
        printf "single'quote double\"quote back\\tick \$dollar (paren) {brace}\n"
        printf 'utf8 äöü€ -> <- 1143-byte-writer-shape\n'
        head -c 2048 /dev/zero | tr '\0' 'A'
        printf '%s\n' "nohup sh -c 'while :; do sleep 1; done' > \$HOME/writer.log 2>&1 &"
    } > "${work}/payload"
    local size want
    size=$( wc -c < "${work}/payload" )
    (( size > 3072 )) || { _ksan_relay_note "FAIL payload is only ${size} bytes"; return 1; }
    want="$( sha256sum < "${work}/payload" | cut -d' ' -f1 )"

    ksan-vm-relay-chunks 700 < "${work}/payload" > "${work}/chunks"
    local maxline count expected
    maxline="$( awk '{ if (length($0) > m) m = length($0) } END { print m + 0 }' "${work}/chunks" )"
    count="$( awk 'END { print NR + 0 }' "${work}/chunks" )"
    # exact fold count of the base64 stream: ceil(ceil(size/3)*4 / 700)
    expected=$(( ( ( ( size + 2 ) / 3 ) * 4 + 699 ) / 700 ))
    if (( maxline <= 700 )) && (( count == expected )); then
        _ksan_relay_note "PASS chunking: ${count} chunks of at most ${maxline} chars (payload ${size} B, expected fold count ${expected})"
    else
        _ksan_relay_note "FAIL chunking: ${count} chunks (want ${expected}), longest ${maxline} (payload ${size} B)"
        rc=1
    fi

    local got
    got="$( _ksan_relay_digest "${work}/chunks" )"
    if [[ "${got}" == "${want}" ]] && tr -d '\n' < "${work}/chunks" | base64 -d | cmp -s - "${work}/payload"; then
        _ksan_relay_note "PASS round trip: reconstruction byte-identical, sha256 ${got}"
    else
        _ksan_relay_note "FAIL round trip: got ${got}, want ${want}"
        rc=1
    fi

    # Consumer fidelity: ksan-vm-script-put consumes the chunk stream
    # with "while IFS= read -r". A stream whose final chunk lacks the
    # terminating newline makes that loop drop the tail (read exits
    # non-zero on the partial line) -- invisible to the byte/line counts
    # above, because awk and fold both count the unterminated tail as a
    # record. Assert the CONSUMER sees exactly the fold: same chunk
    # count, same concatenated base64. Regression guard for the
    # missing-final-newline bug.
    local seen=0 chunk_line
    : > "${work}/consumer.b64"
    while IFS= read -r chunk_line; do
        seen=$(( seen + 1 ))
        printf '%s' "${chunk_line}" >> "${work}/consumer.b64"
    done < "${work}/chunks"
    if (( seen == count )) && cmp -s "${work}/consumer.b64" <( tr -d '\n' < "${work}/chunks" ); then
        _ksan_relay_note "PASS while-read consumer: all ${seen} chunks delivered, stream byte-identical"
    else
        _ksan_relay_note "FAIL while-read consumer: saw ${seen} of ${count} chunks (final chunk unterminated?)"
        rc=1
    fi

    # Damage shape 1: one byte missing mid-upload (a chunk line cut).
    awk 'NR == 3 { $0 = substr($0, 1, length($0) - 1) } { print }' "${work}/chunks" > "${work}/cut-mid"
    got="$( _ksan_relay_digest "${work}/cut-mid" )"
    if [[ "${got}" != "${want}" ]]; then
        _ksan_relay_note "PASS truncation (middle chunk -1 byte): digest ${got} != ${want} -> detected"
    else
        _ksan_relay_note "FAIL truncation (middle chunk -1 byte) went undetected"
        rc=1
    fi

    # Damage shape 2: the console limit cuts the LAST chunk line (the
    # observed shape: everything past the limit never arrives).
    head -n 1 "${work}/chunks" > "${work}/cut-tail"
    awk 'NR == 2 { print substr($0, 1, 120); exit }' "${work}/chunks" >> "${work}/cut-tail"
    got="$( _ksan_relay_digest "${work}/cut-tail" )"
    if [[ "${got}" != "${want}" ]]; then
        _ksan_relay_note "PASS truncation (final line cut at console limit): digest ${got} != ${want} -> detected"
    else
        _ksan_relay_note "FAIL truncation (final line cut) went undetected"
        rc=1
    fi

    if (( rc == 0 )); then
        _ksan_relay_note "RELAY SELFTEST PASS ($( date -Is ))"
    else
        _ksan_relay_note "RELAY SELFTEST FAIL ($( date -Is ))"
    fi
    rm -rf "${work}"
    return "${rc}"
}
export -f ksan-vm-relay-selftest

# Usage: ksan-vm-snapshot <pvc-name> <volumesnapshot-name>
# VolumeSnapshot with the KubuSAN VolumeSnapshotClass (same class the pod
# tests use).
ksan-vm-snapshot() {
    [[ $# == 2 ]] || { echo "usage: ${FUNCNAME[0]} pvc-name snapshot-name"; return 2; }

    kubectl create --namespace "${KUBUSAN_VM_NAMESPACE}" -f - <<EOF
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: $2
spec:
  volumeSnapshotClassName: kubusan.io
  source:
    persistentVolumeClaimName: $1
EOF
}
export -f ksan-vm-snapshot

# Usage: ksan-node-controller-manager-pod <node-name>
# Pod of the per-node DaemonSet that carries the host dm/LVM access
# (hostPID + privileged, default container "manager") on the given node;
# empty when there is none. The driver's own host access goes through
# this pod (internal/common/commands RunOnHost), so host-side probes
# based on nsenter --target 1 --all see exactly what the driver sees.
ksan-node-controller-manager-pod() {
    kubectl get pod --namespace kubusan-system \
        --selector 'app.kubernetes.io/component=node-controller-manager' \
        --field-selector "spec.nodeName=$1" \
        -o jsonpath='{.items[0].metadata.name}' 2> /dev/null || true
    echo
}
export -f ksan-node-controller-manager-pod

# Usage: ksan-node-dm-lines <node-name> <name-substring>
# Echo "<name>:<open-count>" lines of the host device-mapper devices whose
# name contains <name-substring>; empty output with exit status 0 means no
# such device (clean), exit 1 means the probe itself failed. LVM renders
# "-" as "--" in device-mapper names, so a volume/pv name becomes a
# substring of its dm devices by doubling its hyphens.
ksan-node-dm-lines() {
    local pod out
    pod="$( ksan-node-controller-manager-pod "$1" )"
    [[ -n "${pod}" ]] || return 1
    # -c is NOT cosmetic: dmsetup rejects -o FIELD without a report
    # separator (rc=1 "Option not recognised" on device-mapper 1.02.207,
    # measured on RHCOS). With -c the fields come colon-separated
    # ("name:open").
    out="$( kubectl exec --namespace kubusan-system "${pod}" -- \
        nsenter --target 1 --all dmsetup info -c --noheadings -o name,open 2> /dev/null )" || return 1
    printf '%s\n' "${out}" | grep -F "$2" || true
}
export -f ksan-node-dm-lines

# Usage: ksan-vm-patch-node-selector <vm-name> <hostname>
# Pin the VirtualMachine's placement (nodeSelector kubernetes.io/hostname)
# to the given node; an empty second argument removes the selector again
# and lets the scheduler choose. Applies to the VM template; KubeVirt's
# scheduler honours it for the next placement (start or live-migration
# target selection).
ksan-vm-patch-node-selector() {
    [[ $# == 2 ]] || { echo "usage: ${FUNCNAME[0]} vm-name hostname|\"\""; return 2; }

    local name=$1 host=$2 sel='null'
    [[ -n "${host}" ]] && sel="{\"kubernetes.io/hostname\":\"${host}\"}"
    kubectl patch virtualmachine "${name}" --namespace "${KUBUSAN_VM_NAMESPACE}" \
        --type=merge -p "{\"spec\":{\"template\":{\"spec\":{\"nodeSelector\":${sel}}}}}" > /dev/null
}
export -f ksan-vm-patch-node-selector

# Usage: ksan-vm-dump-migration <vmim-name> <vmi-name>
# Preserve WHY a migration did not succeed: phase/reason/message and
# the conditions of the VMIM plus a short source-VMI excerpt, into the
# captured test log. Without this the failure evidence self-destructs --
# the failure cleanup deletes the VMIM, and a poll that only reports a
# timeout reports nothing else (measured: a VMIM that ended Failed came
# back with no reason, source or target ever set, and the plain timeout
# line was all there was).
ksan-vm-dump-migration() {
    kubectl get virtualmachineinstancemigration "$1" --namespace "${KUBUSAN_VM_NAMESPACE}" \
        -o 'jsonpath={.status.phase} {.status.reason} {.status.message}{"\n"}{range .status.conditions[*]}{.type}={.status} {.reason} {.message}{"\n"}{end}' >&2 2>&1 || true
    kubectl get virtualmachineinstance "$2" --namespace "${KUBUSAN_VM_NAMESPACE}" \
        -o 'jsonpath={.status.phase} nodename={.status.nodeName} migrated={.status.conditions[?(@.type=="LiveMigratable")].status}{"\n"}' >&2 2>&1 || true
}
export -f ksan-vm-dump-migration

# Usage: ksan-vm-migrate-to <vm-name> <expected-node>
# One virtctl migrate with the full bookkeeping: no VMIM may be left over,
# the new VMIM must reach Succeeded (300 s budget), the VMI must stay
# Running afterwards, and the guest must not have rebooted is NOT checked
# here (callers keep their uptime assertions). Echoes the node the VMI
# ended up on; exit 0 only if it is <expected-node>, exit 3 if the
# migration itself succeeded but the scheduler chose another node (the
# caller decides whether to retry or fail). Any other failure returns 1.
ksan-vm-migrate-to() {
    [[ $# == 2 ]] || { echo "usage: ${FUNCNAME[0]} vm-name expected-node"; return 2; }

    local name=$1 target=$2 vmim node vmim_phase budget
    kubectl delete virtualmachineinstancemigration --all \
        --namespace "${KUBUSAN_VM_NAMESPACE}" --ignore-not-found --wait=true --timeout=60s
    virtctl migrate "${name}" --namespace "${KUBUSAN_VM_NAMESPACE}"
    vmim="$( kubectl get virtualmachineinstancemigration --namespace "${KUBUSAN_VM_NAMESPACE}" \
        -o "jsonpath={.items[?(@.spec.vmiName==\"${name}\")].metadata.name}" | tr ' ' '\n' | tail -n 1 )"
    [[ -n "${vmim}" ]] || { echo "no VMIM created for ${name}" >&2; return 1; }
    echo "migration object: ${vmim}" >&2
    # Poll the VMIM phase explicitly instead of a "keep polling until
    # == Succeeded" loop: a VMIM that ends in Failed is terminal, and
    # waiting for Succeeded anyway burns the whole 300 s budget before
    # reporting what the very first sample already knew. Succeeded
    # passes, Failed aborts immediately, anything else (empty phase
    # included, the object may not exist yet) keeps waiting -- and both
    # failure paths dump the VMIM state before returning, while the
    # object still exists.
    budget=300
    vmim_phase="$( kubectl get virtualmachineinstancemigration "${vmim}" --namespace "${KUBUSAN_VM_NAMESPACE}" \
        -o jsonpath='{.status.phase}' 2> /dev/null || true )"
    while [[ "${vmim_phase}" != Succeeded && "${vmim_phase}" != Failed ]] && (( budget > 0 )); do
        sleep 2
        budget=$(( budget - 2 ))
        vmim_phase="$( kubectl get virtualmachineinstancemigration "${vmim}" --namespace "${KUBUSAN_VM_NAMESPACE}" \
            -o jsonpath='{.status.phase}' 2> /dev/null || true )"
    done
    if [[ "${vmim_phase}" == Failed ]]; then
        echo "migration ${vmim} reached Failed after $(( 300 - budget ))s" >&2
        ksan-vm-dump-migration "${vmim}" "${name}"
        return 1
    fi
    if [[ "${vmim_phase}" != Succeeded ]]; then
        echo "migration ${vmim} did not reach Succeeded within 300s (last phase: ${vmim_phase:-none})" >&2
        ksan-vm-dump-migration "${vmim}" "${name}"
        return 1
    fi
    if ! ksan-poll 2 31 \
        "[[ \"\$( kubectl get virtualmachineinstance \"${name}\" --namespace '${KUBUSAN_VM_NAMESPACE}' -o jsonpath='{.status.phase}' 2> /dev/null )\" == Running ]]"; then
        echo "VMI ${name} left the Running phase after migration ${vmim}" >&2
        return 1
    fi
    node="$( ksan-vm-node "${name}" )"
    [[ "${node}" == "${target}" ]] || { echo "${node}"; return 3; }
    echo "${node}"
}
export -f ksan-vm-migrate-to

# Usage: ksan-vm-wait-node-agent-ready <node-name> <timeout_seconds> [<old-pod-name>]
# Wait until the KubuSAN node plugin pod on the given node is Ready again
# (optionally: as a pod other than the one just deleted).
ksan-vm-wait-node-agent-ready() {
    [[ $# -ge 2 ]] || { echo "usage: ${FUNCNAME[0]} node-name timeout [old-pod-name]"; return 2; }

    local node=$1 timeout=$2 old=${3:-}
    local deadline=$(( $( date +%s ) + timeout )) line name status
    while :; do
        line="$( kubectl get pod --namespace kubusan-system \
            --selector 'app.kubernetes.io/component=csi-node-plugin' \
            --field-selector "spec.nodeName=${node}" \
            -o jsonpath='{.items[0].metadata.name} {.items[0].status.conditions[?(@.type=="Ready")].status}' 2> /dev/null || true )"
        read -r name status <<< "${line}"
        if [[ -n "${name}" && "${name}" != "${old}" && "${status}" == True ]]; then
            echo "KubuSAN node plugin on ${node} is Ready again (${name})"
            return 0
        fi
        if (( $( date +%s ) >= deadline )); then
            echo "KubuSAN node plugin pod on ${node} not Ready again within ${timeout}s (last: '${line}')" >&2
            return 1
        fi
        sleep 2
    done
}
export -f ksan-vm-wait-node-agent-ready

# Direct invocation (sourcing above stays side-effect-free): offline
# selftests for the pure helpers, mirroring the
# `bash tests/t/lib/vm-trio-ledger.sh selftest` idiom.
if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
    case "${1:-selftest-relay}" in
    selftest-relay) ksan-vm-relay-selftest "${2:-}" ;;
    *) echo "usage: $0 selftest-relay [log-file]" >&2; exit 2 ;;
    esac
fi
