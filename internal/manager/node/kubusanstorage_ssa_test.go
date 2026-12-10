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

	// Issue #270: the per-node deviceVGs list rides the very same
	// partial apply, and the cluster-owned status.devices aggregate
	// coexists with every node entry - separate field owners must
	// not evict each other's fields.
	withVGs := &v1alpha1.KubuSanStorage{}
	withVGs.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("KubuSanStorage"))
	withVGs.Name = cr.Name
	withVGs.Namespace = cr.Namespace
	withVGs.Status.Nodes = []v1alpha1.NodeStorageState{{
		Name:       "node-a",
		ObservedAt: metav1.Now(),
		DeviceVGs:  []v1alpha1.DeviceVG{{WWID: "ww-a", VgName: "kubusan-vg"}},
	}}
	if err := apiClient.Status().Patch(ctx, withVGs, client.Apply,
		client.FieldOwner("kubusan-storage-probe/node-a"), client.ForceOwnership); err != nil {
		t.Fatalf("apply deviceVGs: %v", err)
	}
	clusterOwn := &v1alpha1.KubuSanStorage{}
	clusterOwn.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("KubuSanStorage"))
	clusterOwn.Name = cr.Name
	clusterOwn.Namespace = cr.Namespace
	clusterOwn.Status.Devices = []v1alpha1.DevicePoolEntry{
		{WWID: "ww-a", VgName: "kubusan-vg", PvOnNodes: []string{"node-a"}},
	}
	if err := apiClient.Status().Patch(ctx, clusterOwn, client.Apply,
		client.FieldOwner("kubusan-storage-controller"), client.ForceOwnership); err != nil {
		t.Fatalf("apply cluster devices: %v", err)
	}
	if err := apiClient.Get(ctx, client.ObjectKeyFromObject(cr), &got); err != nil {
		t.Fatal(err)
	}
	byName = map[string]v1alpha1.NodeStorageState{}
	for _, n := range got.Status.Nodes {
		byName[n.Name] = n
	}
	if len(byName["node-a"].DeviceVGs) != 1 || byName["node-a"].DeviceVGs[0].VgName != "kubusan-vg" {
		t.Errorf("node-a deviceVGs did not land: %+v", byName["node-a"])
	}
	if len(byName["node-b"].DeviceWWIDs) != 2 {
		t.Errorf("cluster apply touched node-b: %+v", byName["node-b"])
	}
	if len(got.Status.Devices) != 1 || got.Status.Devices[0].WWID != "ww-a" {
		t.Errorf("cluster-owned devices did not land: %+v", got.Status.Devices)
	}
}

// The second half of the two-writer contract: the cluster manager
// owns status.observedGeneration and the per-node probe must never
// touch it.  Without `omitempty` on the field the node's apply
// configuration marshalled the zero value, the node manager claimed
// the field, and the CRD's monotonicity rule (self>=oldSelf)
// rejected EVERY node apply once the cluster manager had written a
// real generation - status.nodes stayed empty forever (found in the
// live E2E on ocp4bm; the per-node tests alone could never see this,
// it needs exactly this interleaving against a real API server).
func TestKubuSanStorageStatusObservedGenerationSurvivesNodeApply(t *testing.T) {
	ctx := context.Background()
	cr := &v1alpha1.KubuSanStorage{}
	cr.Name = "ssa-obsgen"
	cr.Namespace = config.Namespace
	cr.Spec.VgName = "kubusan-vg"
	cr.Spec.Devices = []v1alpha1.StorageDevice{{WWID: "ww-a"}}
	if err := apiClient.Create(ctx, cr); err != nil {
		t.Fatalf("create CR: %v", err)
	}
	t.Cleanup(func() { _ = apiClient.Delete(ctx, cr) })

	// The cluster manager's aggregation pass writes the generation.
	clusterPatch := &v1alpha1.KubuSanStorage{}
	clusterPatch.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("KubuSanStorage"))
	clusterPatch.Name = cr.Name
	clusterPatch.Namespace = cr.Namespace
	clusterPatch.Status.ObservedGeneration = cr.Generation
	if err := apiClient.Status().Patch(ctx, clusterPatch, client.Apply,
		client.FieldOwner("kubusan-cluster-controller"), client.ForceOwnership); err != nil {
		t.Fatalf("cluster status apply: %v", err)
	}

	// The node probe's apply must not mention observedGeneration -
	// and must neither be rejected nor change it.
	nodePatch := &v1alpha1.KubuSanStorage{}
	nodePatch.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("KubuSanStorage"))
	nodePatch.Name = cr.Name
	nodePatch.Namespace = cr.Namespace
	nodePatch.Status.Nodes = []v1alpha1.NodeStorageState{{
		Name:        "node-a",
		ObservedAt:  metav1.Now(),
		DeviceWWIDs: []string{"ww-a"},
	}}
	if err := apiClient.Status().Patch(ctx, nodePatch, client.Apply,
		client.FieldOwner("kubusan-storage-probe/node-a"), client.ForceOwnership); err != nil {
		t.Fatalf("node apply after the cluster wrote a generation: %v", err)
	}

	var got v1alpha1.KubuSanStorage
	if err := apiClient.Get(ctx, client.ObjectKeyFromObject(cr), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.ObservedGeneration != cr.Generation {
		t.Errorf("node apply changed observedGeneration: got %d, want %d",
			got.Status.ObservedGeneration, cr.Generation)
	}
	if len(got.Status.Nodes) != 1 {
		t.Errorf("node report missing: %+v", got.Status.Nodes)
	}
}

// An empty device list is the wizard's documented entry point
// (docs/1 step 1: apply the CR, read status.candidateWWIDs, then
// declare).  MinItems=1 rejected exactly that apply in the live
// E2E; the grow-only CEL must keep working around it.
func TestKubuSanStorageEmptyDevicesAccepted(t *testing.T) {
	ctx := context.Background()
	cr := &v1alpha1.KubuSanStorage{}
	cr.Name = "ssa-empty-devices"
	cr.Namespace = config.Namespace
	cr.Spec.VgName = "kubusan-vg"
	cr.Spec.Devices = []v1alpha1.StorageDevice{}
	if err := apiClient.Create(ctx, cr); err != nil {
		t.Fatalf("empty devices must be accepted (docs/1 step 1): %v", err)
	}
	t.Cleanup(func() { _ = apiClient.Delete(ctx, cr) })

	// Declaring the first device works like growing from one to two.
	cr.Spec.Devices = append(cr.Spec.Devices, v1alpha1.StorageDevice{WWID: "ww-a"})
	if err := apiClient.Update(ctx, cr); err != nil {
		t.Fatalf("declaring the first device: %v", err)
	}

	// And the list stays grow-only: emptying it again is rejected.
	var got v1alpha1.KubuSanStorage
	if err := apiClient.Get(ctx, client.ObjectKeyFromObject(cr), &got); err != nil {
		t.Fatal(err)
	}
	got.Spec.Devices = nil
	if err := apiClient.Update(ctx, &got); err == nil {
		t.Fatal("devices is grow-only; removing the declared device must be rejected")
	}
}
