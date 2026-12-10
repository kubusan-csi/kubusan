// SPDX-License-Identifier: Apache-2.0

package node

import (
	"testing"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/preflight"
)

// Issue #272: the pure report->entry mapping.  Id-less disks out,
// dedup first-wins, PV rows annotate their disk (orphan "[unknown]"
// normalizes to empty) and contribute their own entry when the disk
// list missed it, sorted for churn-free applies.
func TestInventoryEntryFromReport(t *testing.T) {
	report := preflight.Report{
		Node: "node-a",
		Devices: []preflight.Device{
			{Name: "sdb", Canonical: "ww-a", SizeBytes: 100},
			{Name: "sdc", Canonical: "ww-b", SizeBytes: 200},
			{Name: "sdd", Canonical: "ww-a", SizeBytes: 100}, // duplicate id
			{Name: "sr0", Canonical: "", SizeBytes: 50},      // no id: out
		},
		HostPVs: []preflight.PV{
			{Canonical: "ww-a", VG: "kubusan-vg"},
			{Canonical: "ww-b", VG: "[unknown]"},  // orphan -> empty
			{Canonical: "ww-c", VG: "foreign-vg"}, // PV on an unlisted disk
			{Canonical: "", VG: "idless-vg"},      // not matchable
		},
		AllVGs: []preflight.VGCheck{
			{Name: "kubusan-vg"}, {Name: "foreign-vg"}, {Name: "kubusan-vg"},
		},
	}

	entry := inventoryEntryFromReport(report)
	if entry.Name != "node-a" || entry.ObservedAt.IsZero() {
		t.Errorf("header = %+v", entry)
	}
	want := []v1alpha1.InventoryDevice{
		{WWID: "ww-a", SizeBytes: 100, VgName: "kubusan-vg"},
		{WWID: "ww-b", SizeBytes: 200},
		{WWID: "ww-c", VgName: "foreign-vg"},
	}
	if len(entry.Devices) != len(want) {
		t.Fatalf("Devices = %+v, want %+v", entry.Devices, want)
	}
	for i := range want {
		if entry.Devices[i] != want[i] {
			t.Errorf("Devices[%d] = %+v, want %+v", i, entry.Devices[i], want[i])
		}
	}
	if got := entry.VolumeGroups; len(got) != 2 || got[0] != "foreign-vg" || got[1] != "kubusan-vg" {
		t.Errorf("VolumeGroups = %v", got)
	}
	if entry.Error != "" {
		t.Errorf("Error = %q, want empty", entry.Error)
	}
}

// A failed scan is a named error in the entry, not a lost report.
func TestInventoryEntryFromReportError(t *testing.T) {
	report := preflight.Report{
		Node:     "node-b",
		Problems: []string{"block-devices-failed: lsblk timeout", "vgs-scan-failed: rc 5"},
	}
	entry := inventoryEntryFromReport(report)
	if entry.Error != "block-devices-failed: lsblk timeout; vgs-scan-failed: rc 5" {
		t.Errorf("Error = %q", entry.Error)
	}
	if entry.Devices != nil {
		t.Errorf("Devices = %+v, want nil", entry.Devices)
	}
}
