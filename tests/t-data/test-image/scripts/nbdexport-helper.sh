#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
# Usage: ./nbdexport-helper.sh uri orig [tlsdir]
#
# Helper script for tests/t/nbdexport.sh. The second node in the cluster
# runs this script with the URI to the NBD export exposed by the first
# node, and checks that it appears to be the same image as the ORIG drive.
#
# With TLSDIR set (issue #449), the export is served behind the NBD TLS
# gate (KUBUSAN_NBD_TLS, docs/13): TLSDIR holds ca.crt/client.crt/
# client.key -- the key material of the kubusan-nbd-tls Secret, whose
# keys are named exactly like that -- and the check connects with the
# very client the product uses: this image's /usr/sbin/nbd-client
# (pinned from quay.io/kubusan-csi/nbd-client-i, same as the driver
# image) speaks TLS as an embedded userspace proxy via
# -x -A -F -K -H.  qemu cannot stand in here: its nbd:// URI syntax has
# no TLS scheme (nbd_parse_uri in block/nbd.c knows only nbd, nbd+tcp,
# nbd+unix), so the product's own client is the honest harness.  The
# flag set mirrors commands.NBDClientConnect, including -H: the server
# certificate carries the fixed name nbd.kubusan.internal, not the pod
# IP that is dialed.  Without TLSDIR the plaintext path runs unchanged
# (gate off).

echo "starting $0, arguments: $@"

set -e
test $# -ge 2
test $# -le 3
test -b "$2"

uri=$1
orig=$2
tlsdir=${3:-}

# The URI the driver publishes always keeps the plaintext nbd:// shape
# (docs/13: only the client-side backend identifier gains the TLS
# scheme), host without port: StartExport never spells one.
[[ $uri =~ nbd://([^/]*)/([^/]*)$ ]]
host=${BASH_REMATCH[1]}
export_name=${BASH_REMATCH[2]}

if [[ -n $tlsdir ]]; then
    # TLS mode: connect exactly like the product's attach flow, read
    # the comparison data through the kernel NBD device, and leave the
    # device disconnected again (the test's own cleanup; the export's
    # clients entry is patched away by the test itself).
    out=$(nbd-client --identifier "nbds://${uri#nbd://}" --connections 8 \
        --name "${export_name}" \
        -x -A "${tlsdir}/ca.crt" -F "${tlsdir}/client.crt" -K "${tlsdir}/client.key" \
        -H nbd.kubusan.internal "${host}" 2>&1)
    echo "${out}"
    dev=$(grep -oE '/dev/nbd[0-9]+' <<<"${out}" | head -1)
    [[ -n ${dev} ]] && test -b "${dev}"
    # shellcheck disable=SC2064  # expand $dev NOW, at trap definition
    trap "nbd-client -d ${dev} || true" EXIT

    # Same size...
    expect=$(blockdev --getsize64 "${orig}")
    actual=$(blockdev --getsize64 "${dev}")
    [[ $expect == "$actual" ]]

    # ...and the same first 4k.  (The framework already activated
    # ${orig} as a shared VG: reads are safe, writes are not, and the
    # sanlock lease area beyond 4k may spot legitimate churn - hence
    # the first 4k only, same contract as the plaintext path below.)
    expect=$(dd if="${orig}" bs=4096 count=1 status=none | sha256sum)
    actual=$(dd if="${dev}" bs=4096 count=1 status=none | sha256sum)
    [[ $expect == "$actual" ]]

    echo "Comparison passed"
    exit 0
fi

# plaintext mode (gate off): qemu-io should report the same size
expect=$(qemu-io -f raw -c length "${orig}")
actual=$(qemu-io -f raw -c length "${uri}")
[[ $expect == "$actual" ]]

# qemu should see the same contents in the first 4k. Note that the
# unit test framework has already activated $orig as a shared VG,
# so writing to the image from here is unsafe, and reads may spot
# spurious differences in the portion of the image used by sanlock
# lease updates - but the first 4k should be stable.
expect=$(qemu-io -f raw -c 'r -v 0 4k' "${orig}" | sed '/^read/,$D')
actual=$(qemu-io -f raw -c 'r -v 0 4k' "${uri}" | sed '/^read/,$D')
[[ $expect == "$actual" ]]

echo "Comparison passed"
