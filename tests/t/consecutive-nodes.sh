# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
#
# This test verifies that an RWO volume can be accessed consecutively from
# each node. This ensures that there are no LV activation leaks after a
# node finishes accessing the volume.

ksan-supported-modes Linear Thin
ksan-requires-nodes 2 # consecutive cross-node access needs more than one node

# shellcheck disable=SC1090,SC2154  # intentional: repo_root is exported by tests/run.sh
source "${repo_root}/tests/t/lib/consecutive-nodes-common.sh"
ksan-consecutive-access rwo
