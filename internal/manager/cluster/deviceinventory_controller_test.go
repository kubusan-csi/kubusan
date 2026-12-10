// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

func invNode(name string, age time.Duration, devs []v1alpha1.InventoryDevice) v1alpha1.DeviceInventoryNode {
	return v1alpha1.DeviceInventoryNode{
		Name:       name,
		ObservedAt: metav1.NewTime(time.Now().Add(-age)),
		Devices:    devs,
	}
}

// Issue #272: the distillation matrix - union per device, max size,
// first non-empty VG over name-sorted fresh nodes, seen vs pv node
// sets, stale entries contributing nothing, nil when nothing fresh.
func TestDistillInventoryDevices(t *testing.T) {
	now := time.Now()
	cr := &v1alpha1.KubuSanDeviceInventory{}
	cr.Name = "device-inventory"
	cr.Namespace = config.Namespace
	cr.Status.Nodes = []v1alpha1.DeviceInventoryNode{
		invNode("n1", 0, []v1alpha1.InventoryDevice{
			{WWID: "ww-a", SizeBytes: 100, VgName: "kubusan-vg"},
			{WWID: "ww-b", SizeBytes: 200},
		}),
		invNode("n2", 10*time.Second, []v1alpha1.InventoryDevice{
			// mid-rescan disagreement: smaller size must lose to the max
			{WWID: "ww-a", SizeBytes: 90, VgName: "kubusan-vg"},
			{WWID: "ww-c", SizeBytes: 300, VgName: "other-vg"},
		}),
		invNode("n3", 10*time.Minute, []v1alpha1.InventoryDevice{
			{WWID: "ww-d", SizeBytes: 400, VgName: "ghost-vg"},
		}),
	}

	got := distillInventoryDevices(cr, now)
	if len(got) != 3 {
		t.Fatalf("want 3 entries (stale n3 contributes nothing), got %+v", got)
	}
	checks := []struct {
		wwid, vg string
		size     int64
		seen, pv string
	}{
		{"ww-a", "kubusan-vg", 100, "n1,n2", "n1,n2"},
		{"ww-b", "", 200, "n1", ""},
		{"ww-c", "other-vg", 300, "n2", "n2"},
	}
	for i, c := range checks {
		e := got[i]
		if e.WWID != c.wwid || e.VgName != c.vg || e.SizeBytes != c.size ||
			strings.Join(e.SeenOnNodes, ",") != c.seen ||
			strings.Join(e.PvOnNodes, ",") != c.pv {
			t.Errorf("entry %d = %+v, want %s/%s/%d seen=%s pv=%s",
				i, e, c.wwid, c.vg, c.size, c.seen, c.pv)
		}
	}

	empty := &v1alpha1.KubuSanDeviceInventory{}
	empty.Status.Nodes = []v1alpha1.DeviceInventoryNode{invNode("n1", 0, nil)}
	if distillInventoryDevices(empty, now) != nil {
		t.Error("no fresh device facts must distill to nil, not an empty list")
	}
}
