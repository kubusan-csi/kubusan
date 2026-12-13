// SPDX-License-Identifier: Apache-2.0

package cluster_test

import (
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/cluster"
)

// The issue-#286 gauges: fleet device rows (size / seen / PV), the
// per-node scan rows, and the managed-VG capacity trio.  Values come
// straight off the two CRs' status - the collector is a view, so the
// test seeds a realistic distilled state and reads the exposition.
func TestInventoryGauges(t *testing.T) {
	inv := &v1alpha1.KubuSanDeviceInventory{}
	inv.Name = config.DeviceInventoryCRName
	inv.Namespace = config.Namespace
	inv.Status.Devices = []v1alpha1.DeviceInventoryEntry{
		{
			WWID:        "6001405aaa",
			SizeBytes:   100 << 30,
			VgName:      "kubusan-vg",
			SeenOnNodes: []string{"n1", "n2", "n3"},
			PvOnNodes:   []string{"n1", "n2", "n3"},
		},
		{
			WWID:        "6001405bbb",
			SizeBytes:   50 << 30,
			SeenOnNodes: []string{"n1"},
		},
	}
	inv.Status.Nodes = []v1alpha1.DeviceInventoryNode{
		{
			Name:       "n1",
			ObservedAt: metav1.Now(),
			Devices: []v1alpha1.InventoryDevice{
				{WWID: "6001405aaa", SizeBytes: 100 << 30, VgName: "kubusan-vg"},
			},
		},
		// KSA-23: n2 stopped reporting - its last scan must NOT
		// export, it would read as current truth in dashboards and
		// the #285 joins.  n3 reports fresh and must export, so the
		// filter is "fresh only", not "first entry only".
		{
			Name:       "n2",
			ObservedAt: metav1.NewTime(time.Now().Add(-10 * time.Minute)),
			Devices: []v1alpha1.InventoryDevice{
				{WWID: "6001405bbb", SizeBytes: 50 << 30},
			},
		},
		{
			Name:       "n3",
			ObservedAt: metav1.Now(),
			Devices: []v1alpha1.InventoryDevice{
				{WWID: "6001405bbb", SizeBytes: 50 << 30},
			},
		},
	}

	used := int64(42)
	kstorage := &v1alpha1.KubuSanStorage{}
	kstorage.Name = "kubusan-storage"
	kstorage.Namespace = config.Namespace
	kstorage.Spec.VgName = "kubusan-vg"
	kstorage.Status.Vg = &v1alpha1.VolumeGroupState{
		Exists:      true,
		SizeBytes:   300 << 30,
		FreeBytes:   174 << 30,
		UsedPercent: &used,
	}

	cl := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(inv, kstorage).Build()

	reg := prometheus.NewRegistry()
	if err := reg.Register(&cluster.InventoryMetrics{Client: cl}); err != nil {
		t.Fatal(err)
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			parts := make([]string, 0, len(m.GetLabel())+1)
			parts = append(parts, f.GetName())
			for _, l := range m.GetLabel() {
				parts = append(parts, l.GetValue())
			}
			got[strings.Join(parts, "|")] = m.GetGauge().GetValue()
		}
	}

	want := map[string]float64{
		"kubusan_inventory_device_size_bytes|kubusan-vg|6001405aaa":         float64(100 << 30),
		"kubusan_inventory_device_seen_on_nodes|kubusan-vg|6001405aaa":      3,
		"kubusan_inventory_device_pv_on_nodes|kubusan-vg|6001405aaa":        3,
		"kubusan_inventory_device_size_bytes||6001405bbb":                   float64(50 << 30),
		"kubusan_inventory_device_seen_on_nodes||6001405bbb":                1,
		"kubusan_inventory_device_pv_on_nodes||6001405bbb":                  0,
		"kubusan_inventory_node_device_size_bytes|n1|kubusan-vg|6001405aaa": float64(100 << 30),
		"kubusan_inventory_node_device_size_bytes|n3||6001405bbb":           float64(50 << 30),
		"kubusan_storage_vg_exists|kubusan-storage|kubusan-vg":              1,
		"kubusan_storage_vg_size_bytes|kubusan-storage|kubusan-vg":          float64(300 << 30),
		"kubusan_storage_vg_free_bytes|kubusan-storage|kubusan-vg":          float64(174 << 30),
		"kubusan_storage_vg_used_percent|kubusan-storage|kubusan-vg":        42,
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %v, want %v", key, got[key], value)
		}
	}
	// KSA-23 explicit pin (the exposition size already proves nothing
	// stale slipped in): the stale node's row is absent, its last scan
	// exports nothing.
	for key := range got {
		if strings.Contains(key, "|n2|") {
			t.Errorf("stale node n2 must export no per-node series (KSA-23): %s", key)
		}
	}
	if len(got) != len(want) {
		t.Errorf("unexpected exposition size %d, want %d: %v", len(got), len(want), got)
	}
}

// The standby replica (leader election not yet won) exports nothing:
// two replicas scrape as two targets, and duplicate rows are what
// broke the group_left inventory join on the lab cluster.  The
// collector must degrade to a valid-but-empty scrape, never a
// half-populated one.
func TestInventoryGaugesStandbyEmpty(t *testing.T) {
	inv := &v1alpha1.KubuSanDeviceInventory{}
	inv.Name = config.DeviceInventoryCRName
	inv.Namespace = config.Namespace
	inv.Status.Devices = []v1alpha1.DeviceInventoryEntry{
		{WWID: "6001405aaa", SizeBytes: 100 << 30, VgName: "kubusan-vg"},
	}
	cl := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(inv).Build()

	reg := prometheus.NewRegistry()
	if err := reg.Register(&cluster.InventoryMetrics{
		Client: cl,
		Leader: func() bool { return false },
	}); err != nil {
		t.Fatal(err)
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if len(f.GetMetric()) > 0 {
			t.Errorf("standby exported %d %s series, want 0", len(f.GetMetric()), f.GetName())
		}
	}
}
