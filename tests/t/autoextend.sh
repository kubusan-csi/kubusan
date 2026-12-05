# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
#
# This test verifies that the thin pool grows automatically when a volume is
# overwritten while snapshots still reference old blocks. Worst case data
# consumption occurs when a snapshot is created and the volume is subsequently
# completely overwritten.

ksan-supported-modes Thin

ksan-stage "Creating volume..."
ksan-create-rwo-volume test-pvc-1 512Mi

ksan-fill-volume test-pvc-1 512

ksan-stage "Creating snapshot 1..."
ksan-create-snapshot test-pvc-1 test-vs-1

# The two fills that follow a snapshot rewrite the volume while the
# snapshot pins the old blocks: pool demand roughly doubles, and the
# pool only grows on the autoextend pace (every 30 s by 20 %).  On slow
# cluster storage the dd then legitimately takes 90+ s (measured on
# ocp4bm: 676->775->931->1117 MiB across three ticks; dd itself exits
# 0 with no EIO).  The first fill has no COW and rides the default.
ksan-fill-volume test-pvc-1 512 300

ksan-stage "Creating snapshot 2..."
ksan-create-snapshot test-pvc-1 test-vs-2

ksan-fill-volume test-pvc-1 512 300

ksan-delete-volume test-pvc-1
ksan-delete-snapshot test-vs-1
ksan-delete-snapshot test-vs-2
