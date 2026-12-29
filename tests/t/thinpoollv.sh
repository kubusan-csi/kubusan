# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash

# This test directly tests the ThinPoolLv CRD without using Volumes or
# StorageClass at all.
ksan-supported-modes Any
ksan-requires-nodes 2          # moves pool activation between two nodes
ksan-requires-feature test-vg1 # creates the pool directly in volume group test-vg1

# delete_thin_lv <name> <index>
# Deletes a thin LV with a given name and its index in the ThinLvs[] array.
delete_thin_lv() {
    name=$1
    index=$2

    ksan-stage "Requesting deletion for thin LV \"$name\"..."
    kubectl patch --namespace kubusan-system thinpoollv thinpoollv --type json --patch '
[
  {"op": "test", "path": "/spec/thinLvs/'$index'/name", "value": "'$name'"},
  {"op": "replace", "path": "/spec/thinLvs/'$index'/state/name", "value": "Removed"}
]
'
    ksan-poll 1 30 "[[ -z \"\$(kubectl get --namespace kubusan-system -o=jsonpath='{.status.thinLvs[?(@.name==\"$name\")].name}' thinpoollv thinpoollv)\" ]]"

    ksan-stage "Removing thin LV \"$name\" from Spec..."
    kubectl patch --namespace kubusan-system thinpoollv thinpoollv --type json --patch '
[
  {"op": "test", "path": "/spec/thinLvs/'$index'/name", "value": "'$name'"},
  {"op": "remove", "path": "/spec/thinLvs/'$index'"}
]
'
}

# check_active_on_node <expected>
# Check that the thinpoollv resource has the expected Status.ActiveOnNode.
check_active_on_node() {
    expected=$1
    [[ $(kubectl get --namespace kubusan-system thinpoollv thinpoollv --output jsonpath='{.status.activeOnNode}' 2>&1) == "$expected" ]]
}


ksan-stage "Creating empty ThinPoolLv..."

kubectl create -f - <<EOF
apiVersion: kubusan.io/v1alpha1
kind: ThinPoolLv
metadata:
  name: thinpoollv
  namespace: kubusan-system
spec:
  vgName: test-vg1
  sizeBytes: 67108864
EOF

# Wait for Status.Conditions["Available"]
ksan-poll 1 30 '[[ "$(ksan-get-condition thinpoollv thinpoollv Available)" == True ]]'

ksan-stage "Creating thin LV..."
kubectl patch --namespace kubusan-system thinpoollv thinpoollv --type merge --patch "
spec:
  activeOnNode: $(__ksan-get-node-name 0)
  thinLvs:
    - name: thinlv
      contents:
        contentsType: Empty
      readOnly: false
      sizeBytes: 67108864
      state:
        name: Inactive
"
ksan-poll 1 30 "[[ -n \"\$(kubectl get --namespace kubusan-system -o=jsonpath='{.status.thinLvs[?(@.name==\"thinlv\")].name}' thinpoollv thinpoollv)\" ]]"

ksan-stage "Creating snapshot..."
kubectl patch --namespace kubusan-system thinpoollv thinpoollv --type merge --patch "
spec:
  thinLvs:
    - name: thinlv
      contents:
        contentsType: Empty
      readOnly: false
      sizeBytes: 67108864
      state:
        name: Inactive
    - name: snap
      contents:
        contentsType: Snapshot
        snapshot:
          sourceThinLvName: thinlv
      readOnly: false
      sizeBytes: 67108864
      state:
        name: Inactive
"
ksan-poll 1 30 "[[ -n \"\$(kubectl get --namespace kubusan-system -o=jsonpath='{.status.thinLvs[?(@.name==\"snap\")]}' thinpoollv thinpoollv)\" ]]"

# The owning node reports the snapshot in status.thinLvs first and
# clears the pool activation claim (activeOnNode back to "") only in a
# FOLLOW-UP reconcile pass: ~1 s on a healthy lockspace, but a deferred
# pass is only re-readied on the controller's paced 20 s requeue -- the
# same budget rationale as the "Switching the active node" step below
# (issue #648 measured a lost immediate check during lockspace
# recovery, with the clear landing seconds later).  So poll it like
# every other activation transition instead of probing exactly once.
ksan-poll 1 30 'check_active_on_node ""'

ksan-stage "Activating thin LV..."
kubectl patch --namespace kubusan-system thinpoollv thinpoollv --type json --patch '
[
  {"op": "test", "path": "/spec/thinLvs/0/name", "value": "thinlv"},
  {"op": "replace", "path": "/spec/thinLvs/0/state/name", "value": "Active"}
]
'

ksan-poll 1 30 "check_active_on_node '$(__ksan-get-node-name 0)'"

ksan-stage "Switching the active node for the pool..."
# The 30 s budgets of the ksan-poll activation waits (here and the
# initial one above) are deliberately generous: a pool activation pass
# can be deferred while the volume group's lockspace is being brought
# up, and such a deferral is only re-readied on the controller's paced
# requeue of every 20 s (poolActivationDeferralRequeue,
# internal/manager/node/thinpoollv_node_controller.go).  One full idle
# tick may elapse between a spec change and the status flip, so the
# waits must comfortably exceed it.
kubectl patch --namespace kubusan-system thinpoollv thinpoollv --type json --patch '
[
  {"op": "replace", "path": "/spec/activeOnNode", "value": "'"$( __ksan-get-node-name 1 )"'"}
]
'

ksan-poll 1 30 "check_active_on_node '$(__ksan-get-node-name 1)'"

# Cleanup; ksan-stage in delete_thin_lv
delete_thin_lv thinlv 0
check_active_on_node ""

delete_thin_lv snap 0

ksan-stage "Deleting ThinPoolLv..."
kubectl delete --namespace kubusan-system thinpoollv thinpoollv
ksan-poll 1 30 "! kubectl get --namespace kubusan-system thinpoollv thinpoollv"
