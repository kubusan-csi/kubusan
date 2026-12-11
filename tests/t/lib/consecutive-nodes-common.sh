# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
#
# Shared body of the consecutive-nodes pair: consecutive-nodes.sh runs it
# RWO, consecutive-nodes-rwx.sh runs it RWX. The two test files used to be
# byte-identical apart from the volume-creation line -- every change to the
# access loop (the #72 grace lesson being the type) had to be made twice,
# which is exactly how nbd-pod-restart drifted. Both files keep their own
# header comment and attribute lines because tests/run.sh reads
# ksan-supported-modes/ksan-requires-* from the test file itself, and the
# suite reports the two shapes as two tests (docs/10 lists both).

# Usage: ksan-consecutive-access <rwo|rwx>
# Create one volume, then have each node write to it in turn: attach,
# dd the whole volume, succeed, leave. A leak of the activation (or of the
# attach bookkeeping) after some node is done makes the NEXT node's pod
# fail or hang.
ksan-consecutive-access() {
    # Name this local "access", not "mode": ksan-create-volume synthesises
    # its StorageClass as kubusan-$mode (the suite's volume mode, exported
    # by tests/run.sh) and bash scoping is dynamic -- a local "mode" here
    # would shadow it and yield the non-existent kubusan-rwo/kubusan-rwx
    # (issue #348: both tests failed on every fresh install).
    local access=$1

    ksan-stage 'Creating volume...'
    case "${access}" in
    rwo) ksan-create-rwo-volume test-pvc 64Mi ;;
    rwx) ksan-create-rwx-volume test-pvc 64Mi ;;
    *)
        echo "ksan-consecutive-access: unknown access mode '${access}'" >&2
        return 2
        ;;
    esac

    for i in "${!NODES[@]}"; do
        ksan-stage "Accessing volume from node ${NODES[i]}..."
        ksan-create-device-pod test-pod --node-selector "${NODES[i]}" \
            --claim test-pvc -- \
            bash -c "set -o errexit -o pipefail -o nounset -o xtrace
dd if=/dev/zero of=/var/pvc bs=1M count=64"

        ksan-wait-for-pod-to-succeed 60 test-pod
        kubectl delete pod test-pod --timeout=60s
    done

    ksan-delete-volume test-pvc
}
export -f ksan-consecutive-access
