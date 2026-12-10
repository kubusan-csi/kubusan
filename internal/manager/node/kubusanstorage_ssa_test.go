// SPDX-License-Identifier: Apache-2.0

package node_test

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

// The two-writer contract of the storage wizard (issue #131): each
// node-controller-manager server-side-applies ONLY its own
// status.nodes entry, and the API server's listType=map merge keeps
// every other node's entry intact under its own field owner.  If this
// ever stopped holding, concurrent probes would clobber each other's
// reports across the cluster - so it is pinned here against a real
// API server, not just argued from the CRD schema.
func TestKubuSanStorageStatusSSAConcurrentNodes(t *testing.T) {
	ctx := context.Background()
	cr := &v1alpha1.KubuSanStorage{}
	cr.Name = "ssa-wizard"
	cr.Namespace = config.Namespace
	cr.Spec.VgName = "kubusan-vg"
	cr.Spec.Devices = []v1alpha1.StorageDevice{{WWID: "ww-a"}}
	if err := apiClient.Create(ctx, cr); err != nil {
		t.Fatalf("create CR: %v", err)
	}
	t.Cleanup(func() { _ = apiClient.Delete(ctx, cr) })

	apply := func(fieldOwner, node string, ids []string) {
		t.Helper()
		patch := &v1alpha1.KubuSanStorage{}
		patch.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("KubuSanStorage"))
		patch.Name = cr.Name
		patch.Namespace = cr.Namespace
		patch.Status.Nodes = []v1alpha1.NodeStorageState{{
			Name:        node,
			ObservedAt:  metav1.Now(),
			DeviceWWIDs: ids,
		}}
		if err := apiClient.Status().Patch(ctx, patch, client.Apply,
			client.FieldOwner(fieldOwner), client.ForceOwnership); err != nil {
			t.Fatalf("apply entry for %s: %v", node, err)
		}
	}

	apply("kubusan-storage-probe/node-a", "node-a", []string{"ww-a"})
	// The field manager must be per-node: one manager owning the
	// whole status.nodes field would replace the collection on every
	// apply (measured against envtest), so the probe applies as
	// "kubusan-storage-probe/<node>" and each entry lives under its
	// node's own manager.
	apply("kubusan-storage-probe/node-b", "node-b", []string{"ww-a", "ww-b"})

	var got v1alpha1.KubuSanStorage
	if err := apiClient.Get(ctx, client.ObjectKeyFromObject(cr), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Status.Nodes) != 2 {
		t.Fatalf("both node entries must coexist, got %+v", got.Status.Nodes)
	}

	// node-a refreshes: node-b's entry must survive untouched.
	apply("kubusan-storage-probe/node-a", "node-a", []string{"ww-a", "ww-c"})
	if err := apiClient.Get(ctx, client.ObjectKeyFromObject(cr), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Status.Nodes) != 2 {
		t.Fatalf("refresh of one entry must not evict the other, got %+v", got.Status.Nodes)
	}
	byName := map[string]v1alpha1.NodeStorageState{}
	for _, n := range got.Status.Nodes {
		byName[n.Name] = n
	}
	if len(byName["node-a"].DeviceWWIDs) != 2 {
		t.Errorf("node-a entry not refreshed: %+v", byName["node-a"])
	}
	if len(byName["node-b"].DeviceWWIDs) != 2 || byName["node-b"].DeviceWWIDs[1] != "ww-b" {
		t.Errorf("node-b entry was touched: %+v", byName["node-b"])
	}
}
