# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
#
# This test verifies that an RWX volume can be accessed consecutively from
# each node. The volume is shared, but each pod is its only consumer for
# its turn: after a node finishes, the next one must attach and write with
# no leak from the previous node's attach or activation.

ksan-supported-modes Linear Thin
ksan-requires-nodes 2 # consecutive cross-node access needs more than one node

# shellcheck disable=SC1090,SC2154  # intentional: repo_root is exported by tests/run.sh
source "${repo_root}/tests/t/lib/consecutive-nodes-common.sh"
ksan-consecutive-access rwx
