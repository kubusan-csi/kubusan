// SPDX-License-Identifier: Apache-2.0

package node

import (
	"strings"
	"testing"

	"kubusan.io/kubusan/internal/preflight"
)

func TestNodeStateFromReport(t *testing.T) {
	report := preflight.Report{
		Node: "node-a",
		Devices: []preflight.Device{
			{Name: "sda", Canonical: "naa.6001405aaaa"},
			{Name: "sdb", Canonical: "naa.6001405bbbb"},
			{Name: "sdc", Canonical: "naa.6001405aaaa"}, // duplicate id
			{Name: "sr0", Canonical: ""},                // no id: skipped
		},
		VolumeGroups: []preflight.VGCheck{
			{
				Name:      "kubusan-vg",
				Visible:   true,
				SizeBytes: 1 << 30,
				FreeBytes: 512 << 20,
				PVs: []preflight.PV{
					{Canonical: "naa.6001405aaaa"},
					{Canonical: "naa.6001405bbbb"},
					{Canonical: ""}, // PV without an id: not matchable, skipped
				},
			},
			{Name: "other-vg", Visible: true},
		},
	}

	state, err := nodeStateFromReport(report, "kubusan-vg")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if state.Name != "node-a" {
		t.Errorf("Name = %q, want node-a", state.Name)
	}
	if state.ObservedAt.IsZero() {
		t.Error("ObservedAt must be stamped")
	}
	if want := []string{"naa.6001405aaaa", "naa.6001405bbbb"}; !equalStrings(state.DeviceWWIDs, want) {
		t.Errorf("DeviceWWIDs = %v, want %v", state.DeviceWWIDs, want)
	}
	if !state.VgVisible {
		t.Error("VgVisible = false, want true")
	}
	if state.VgSizeBytes != 1<<30 || state.VgFreeBytes != 512<<20 {
		t.Errorf("VG sizes = %d/%d, want %d/%d",
			state.VgSizeBytes, state.VgFreeBytes, 1<<30, 512<<20)
	}
	if want := []string{"naa.6001405aaaa", "naa.6001405bbbb"}; !equalStrings(state.PVWWIDs, want) {
		t.Errorf("PVWWIDs = %v, want %v", state.PVWWIDs, want)
	}
	if state.Error != "" {
		t.Errorf("Error = %q, want empty", state.Error)
	}
}

func TestNodeStateFromReportProblems(t *testing.T) {
	// Report-level and VG-level problems must surface joined in
	// Error (that is what the cluster controller names nodes for),
	// and the requested-VG lookup must ignore other VGs.
	report := preflight.Report{
		Node:     "node-b",
		Problems: []string{"lsblk-failed: boom"},
		VolumeGroups: []preflight.VGCheck{
			{Name: "other-vg", Visible: true},
			{Name: "kubusan-vg", Visible: false, Problems: []string{"vg-not-visible:kubusan-vg"}},
		},
	}
	state, err := nodeStateFromReport(report, "kubusan-vg")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if state.VgVisible {
		t.Error("VgVisible = true, want false")
	}
	for _, want := range []string{"lsblk-failed: boom", "vg-not-visible:kubusan-vg"} {
		if !strings.Contains(state.Error, want) {
			t.Errorf("Error %q must contain %q", state.Error, want)
		}
	}
}

func TestNodeStateFromReportMissingVGEntry(t *testing.T) {
	// Check() only omits the requested VG on programmer error, but
	// the translation must not panic and must stay honest.
	report := preflight.Report{Node: "node-c", Devices: []preflight.Device{}}
	state, err := nodeStateFromReport(report, "kubusan-vg")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if state.VgVisible || len(state.PVWWIDs) != 0 || state.Error != "" {
		t.Errorf("unexpected state %+v", state)
	}
}

func TestTruncate1024(t *testing.T) {
	long := strings.Repeat("x", 2000)
	got := truncate1024(long)
	if len([]rune(got)) != 1024 {
		t.Errorf("rune length = %d, want 1024", len([]rune(got)))
	}
	short := "hello"
	if truncate1024(short) != short {
		t.Error("short strings must pass through untouched")
	}
	// Multibyte input must be clipped on a rune boundary.
	multi := strings.Repeat("ä", 2000)
	if len([]rune(truncate1024(multi))) != 1024 {
		t.Error("multibyte truncation must count runes")
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
