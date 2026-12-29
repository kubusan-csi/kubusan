// SPDX-License-Identifier: Apache-2.0

package node_test

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/conditions"
	"kubusan.io/kubusan/internal/common/config"
)

// The HostIDMismatch condition of issue #351 is written by the NODE's
// HostProvisioner (field owner "kubusan-host-provisioner/<node>")
// onto the shared KubuSanStorage CR - while the cluster controller
// owns the other conditions and every node owns its status.nodes
// entry.  This test pins against a real API server that the three
// writers coexist: neither the cluster's condition apply (which
// re-applies every condition it OBSERVES, its computed status
// starting from the current ones) nor a node's storage-probe entry
// apply may evict the provisioner-owned verdict - and that the
// clear-to-False the provisioner performs survives the cluster's
// preservation loop (removal would NOT: co-ownership keeps the last
// cluster-applied True, which is why the provisioner flips the
// status instead of deleting the entry).
func TestHostIDMismatchConditionSSA(t *testing.T) {
	ctx := context.Background()
	cr := &v1alpha1.KubuSanStorage{}
	cr.Name = "ssa-hostid"
	cr.Namespace = config.Namespace
	cr.Spec.VgName = "kubusan-vg"
	cr.Spec.Devices = []v1alpha1.StorageDevice{{WWID: "ww-a"}}
	if err := apiClient.Create(ctx, cr); err != nil {
		t.Fatalf("create CR: %v", err)
	}
	t.Cleanup(func() { _ = apiClient.Delete(ctx, cr) })

	applyConditions := func(fieldOwner string, conds ...metav1.Condition) {
		t.Helper()
		patch := &v1alpha1.KubuSanStorage{}
		patch.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("KubuSanStorage"))
		patch.Name = cr.Name
		patch.Namespace = cr.Namespace
		patch.Status.Conditions = conds
		if err := apiClient.Status().Patch(ctx, patch, client.Apply,
			client.FieldOwner(fieldOwner), client.ForceOwnership); err != nil {
			t.Fatalf("apply conditions as %s: %v", fieldOwner, err)
		}
	}

	// node-a's provisioner reports the mismatch (the exact shape
	// applyHostIDMismatchCondition sends, gap-3 correlation included).
	applyConditions("kubusan-host-provisioner/node-a", metav1.Condition{
		Type:   v1alpha1.StorageConditionHostIDMismatch,
		Status: metav1.ConditionTrue,
		Reason: "SanlockDaemonStaleHostID",
		Message: "see metric kubusan_host_id_mismatch{node=\"node-a\"}: the sanlock daemon " +
			"on node node-a still holds stale registrations [lvm_vg=2] while the reserved host_id is 3 " +
			"(runbook " + conditions.RunbookBase + "#kubusanhostidmismatch)",
		LastTransitionTime: metav1.Now(),
	})

	// The cluster controller applies its conditions PLUS everything it
	// observed (mirroring computeKubuSanStorageStatus, whose status
	// starts from cr.Status.Conditions).
	var got v1alpha1.KubuSanStorage
	if err := apiClient.Get(ctx, client.ObjectKeyFromObject(cr), &got); err != nil {
		t.Fatal(err)
	}
	clusterConds := append([]metav1.Condition{}, got.Status.Conditions...)
	clusterConds = append(clusterConds, metav1.Condition{
		Type:               v1alpha1.StorageConditionAbnormal,
		Status:             metav1.ConditionFalse,
		Reason:             "AsExpected",
		Message:            "no storage probe reports problems",
		LastTransitionTime: metav1.Now(),
	})
	applyConditions("kubusan-storage-controller", clusterConds...)

	// A node's storage-probe per-entry apply (different field owner,
	// different status field) must not disturb the conditions.
	probe := &v1alpha1.KubuSanStorage{}
	probe.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("KubuSanStorage"))
	probe.Name = cr.Name
	probe.Namespace = cr.Namespace
	probe.Status.Nodes = []v1alpha1.NodeStorageState{{
		Name:        "node-a",
		ObservedAt:  metav1.Now(),
		DeviceWWIDs: []string{"ww-a"},
	}}
	if err := apiClient.Status().Patch(ctx, probe, client.Apply,
		client.FieldOwner("kubusan-storage-probe/node-a"), client.ForceOwnership); err != nil {
		t.Fatalf("probe entry apply: %v", err)
	}

	if err := apiClient.Get(ctx, client.ObjectKeyFromObject(cr), &got); err != nil {
		t.Fatal(err)
	}
	cond, found := conditionByType(got.Status.Conditions, v1alpha1.StorageConditionHostIDMismatch)
	if !found || cond.Status != metav1.ConditionTrue {
		t.Fatalf("the provisioner-owned mismatch must survive every other writer, got %+v", got.Status.Conditions)
	}

	// node-a verifies its daemon again and CLEARS (flip to False -
	// not removal, see the comment above).
	applyConditions("kubusan-host-provisioner/node-a", metav1.Condition{
		Type:               v1alpha1.StorageConditionHostIDMismatch,
		Status:             metav1.ConditionFalse,
		Reason:             "DaemonHostIDAgrees",
		Message:            "the sanlock daemon on node node-a uses the reserved host_id",
		LastTransitionTime: metav1.Now(),
	})
	if err := apiClient.Get(ctx, client.ObjectKeyFromObject(cr), &got); err != nil {
		t.Fatal(err)
	}
	if cond, found = conditionByType(got.Status.Conditions, v1alpha1.StorageConditionHostIDMismatch); !found ||
		cond.Status != metav1.ConditionFalse || cond.Reason != "DaemonHostIDAgrees" {
		t.Fatalf("the clear-to-False must win, got %+v", cond)
	}

	// A KubuSanStorage CR that vanishes mid-report: the provisioner's
	// apply must degrade to "nothing to report" via NotFound, not a
	// permanent error loop - the production wrapper filters NotFound,
	// here the API server is pinned to actually answer it that way.
	other := &v1alpha1.KubuSanStorage{}
	other.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("KubuSanStorage"))
	other.Name = "gone"
	other.Namespace = config.Namespace
	err := apiClient.Status().Patch(ctx, other, client.Apply,
		client.FieldOwner("kubusan-host-provisioner/node-a"), client.ForceOwnership)
	if !errors.IsNotFound(err) {
		t.Fatalf("applying status onto a missing CR must be NotFound, got %v", err)
	}
}

func conditionByType(conds []metav1.Condition, typ string) (metav1.Condition, bool) {
	for _, c := range conds {
		if c.Type == typ {
			return c, true
		}
	}
	return metav1.Condition{}, false
}
