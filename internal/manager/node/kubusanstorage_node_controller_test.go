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

	state := nodeStateFromReport(report, "kubusan-vg")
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
	// Report-level problems surface joined in Error (that is what the
	// cluster controller names nodes for) - but NOT the target VG's
	// own absence: while the wizard's VG is invisible that is the
	// documented starting state (Configured=VGNotFound tells it), and
	// a daemon that cannot answer stays a problem either way.
	report := preflight.Report{
		Node: "node-b",
		Problems: []string{
			"lsblk-failed: boom",
			"lvmlockd-unavailable:kubusan-vg: no lock daemon answering",
		},
		VolumeGroups: []preflight.VGCheck{
			{Name: "other-vg", Visible: true},
			{Name: "kubusan-vg", Visible: false, Problems: []string{"vg-not-visible:kubusan-vg"}},
		},
	}
	state := nodeStateFromReport(report, "kubusan-vg")
	if state.VgVisible {
		t.Error("VgVisible = true, want false")
	}
	for _, want := range []string{
		"lsblk-failed: boom",
		"lvmlockd-unavailable:kubusan-vg",
	} {
		if !strings.Contains(state.Error, want) {
			t.Errorf("Error %q must contain %q", state.Error, want)
		}
	}
	if strings.Contains(state.Error, "vg-not-visible") {
		t.Errorf("an invisible target VG is the wizard's starting state, not a probe error (issue #260): %q", state.Error)
	}
}

func TestNodeStateFromReportAbsentTargetVGNotAnError(t *testing.T) {
	// The exact ocp4bm live-E2E evidence of issue #260: the
	// fresh-creation CR produced these preflight problems, EACH TWICE
	// because preflight promotes the VG stanza's problems to the
	// report level and the translation collects both levels.  None
	// may reach status.nodes[].error - Abnormal must stay quiet while
	// the wizard is simply waiting for its devices declaration and
	// enableSetup.
	report := preflight.Report{
		Node:     "node-d",
		Problems: []string{"devices-file-missing:lookfirst-vg", "vg-not-visible:lookfirst-vg"},
		VolumeGroups: []preflight.VGCheck{
			{Name: "lookfirst-vg", Visible: false,
				Problems: []string{"devices-file-missing:lookfirst-vg", "vg-not-visible:lookfirst-vg"}},
		},
	}
	state := nodeStateFromReport(report, "lookfirst-vg")
	if state.Error != "" {
		t.Errorf("Error = %q, want empty", state.Error)
	}
}

func TestWizardLensDedupAndStaleDevicesFile(t *testing.T) {
	// Dedup applies to problems that are NOT absence-cased, and the
	// suffixed vg-not-visible-with-devices-file spelling is dropped
	// too (prefix match).  Once the VG IS visible, a stale devices
	// file is a real problem again.
	got := wizardLens([]string{"dup", "dup", "other"}, "my-vg", true)
	if want := []string{"dup", "other"}; !equalStrings(got, want) {
		t.Errorf("wizardLens dedup = %v, want %v", got, want)
	}
	stale := "vg-not-visible-with-devices-file:my-vg (visible without --devicesfile: the devices file is stale or empty)"
	if got := wizardLens([]string{stale}, "my-vg", false); got != nil {
		t.Errorf("stale-devices-file absence must drop, got %v", got)
	}
	if got := wizardLens([]string{stale}, "my-vg", true); len(got) != 1 {
		t.Errorf("with the VG visible the stale devices file must keep reporting, got %v", got)
	}
}

func TestNodeStateFromReportMissingVGEntry(t *testing.T) {
	// Check() only omits the requested VG on programmer error, but
	// the translation must not panic and must stay honest.
	report := preflight.Report{Node: "node-c", Devices: []preflight.Device{}}
	state := nodeStateFromReport(report, "kubusan-vg")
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
