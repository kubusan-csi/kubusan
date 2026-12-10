// SPDX-License-Identifier: Apache-2.0

package cluster_test

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

// Field owner literal on purpose: the constant lives in the internal
// test package; this file pins the applied spelling itself.
const invClusterFieldOwner = "kubusan-device-inventory-controller"

// The two-writer contract for the inventory object against a real
// API server: per-node probe owners coexist in status.nodes, the
// cluster-owned status.devices coexists with all of them, and
// refreshes on either side never evict the other.
func TestDeviceInventorySSATwoWriters(t *testing.T) {
	ctx := context.Background()
	cr := &v1alpha1.KubuSanDeviceInventory{}
	cr.Name = "inv-two-writers"
	cr.Namespace = config.Namespace
	if err := apiClient.Create(ctx, cr); err != nil {
		t.Fatalf("create inventory: %v", err)
	}
	t.Cleanup(func() { _ = apiClient.Delete(ctx, cr) })

	applyNode := func(ownerNode, node string, devs []v1alpha1.InventoryDevice) {
		t.Helper()
		patch := &v1alpha1.KubuSanDeviceInventory{}
		patch.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("KubuSanDeviceInventory"))
		patch.Name = cr.Name
		patch.Namespace = cr.Namespace
		patch.Status.Nodes = []v1alpha1.DeviceInventoryNode{
			{Name: node, ObservedAt: metav1.Now(), Devices: devs},
		}
		if err := apiClient.Status().Patch(ctx, patch, client.Apply,
			client.FieldOwner("kubusan-device-inventory-probe/"+ownerNode),
			client.ForceOwnership); err != nil {
			t.Fatalf("apply entry for %s: %v", node, err)
		}
	}

	applyNode("n1", "n1", []v1alpha1.InventoryDevice{{WWID: "ww-a", SizeBytes: 100, VgName: "kubusan-vg"}})
	applyNode("n2", "n2", []v1alpha1.InventoryDevice{{WWID: "ww-a", SizeBytes: 100}, {WWID: "ww-b", SizeBytes: 200}})

	clusterApply := func(devs []v1alpha1.DeviceInventoryEntry) {
		t.Helper()
		patch := &v1alpha1.KubuSanDeviceInventory{}
		patch.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("KubuSanDeviceInventory"))
		patch.Name = cr.Name
		patch.Namespace = cr.Namespace
		patch.Status.Devices = devs
		if err := apiClient.Status().Patch(ctx, patch, client.Apply,
			client.FieldOwner(invClusterFieldOwner),
			client.ForceOwnership); err != nil {
			t.Fatalf("apply cluster devices: %v", err)
		}
	}
	clusterApply([]v1alpha1.DeviceInventoryEntry{
		{WWID: "ww-a", SizeBytes: 100, VgName: "kubusan-vg",
			SeenOnNodes: []string{"n1", "n2"}, PvOnNodes: []string{"n1"}},
	})

	var got v1alpha1.KubuSanDeviceInventory
	if err := apiClient.Get(ctx, client.ObjectKeyFromObject(cr), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Status.Nodes) != 2 {
		t.Fatalf("both node entries must coexist, got %+v", got.Status.Nodes)
	}
	if len(got.Status.Devices) != 1 || got.Status.Devices[0].VgName != "kubusan-vg" {
		t.Fatalf("cluster-owned devices must land, got %+v", got.Status.Devices)
	}

	// A node refresh must not evict the cluster aggregate, and vice
	// versa (the #258 lesson, re-pinned for this object).
	applyNode("n1", "n1", []v1alpha1.InventoryDevice{{WWID: "ww-a", SizeBytes: 100, VgName: "kubusan-vg"}})
	clusterApply(nil)
	if err := apiClient.Get(ctx, client.ObjectKeyFromObject(cr), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Status.Nodes) != 2 || got.Status.Nodes[0].ObservedAt.IsZero() {
		t.Errorf("node entries damaged by cluster apply: %+v", got.Status.Nodes)
	}
}
