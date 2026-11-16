// SPDX-License-Identifier: Apache-2.0

package dm

import "testing"

func TestNames(t *testing.T) {
	t.Parallel()

	if got := lowerName("vol-1"); got != "kubesan-lower-vol-1" {
		t.Errorf("lowerName() = %q, want %q", got, "kubesan-lower-vol-1")
	}
	if got := upperName("vol-1"); got != "kubesan-upper-vol-1" {
		t.Errorf("upperName() = %q, want %q", got, "kubesan-upper-vol-1")
	}
	if got := GetDevicePath("vol-1"); got != "/dev/mapper/kubesan-upper-vol-1" {
		t.Errorf("GetDevicePath() = %q, want %q", got, "/dev/mapper/kubesan-upper-vol-1")
	}
}

func TestTables(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		got  string
		want string
	}{
		{"zero", zeroTable(1024), "0 2 zero"},
		{"zero exact 512", zeroTable(512), "0 1 zero"},
		{"lower", lowerTable(1024, "/dev/mapper/vg-lv"), "0 2 linear /dev/mapper/vg-lv 0"},
		{"upper", upperTable(2048, "vol-1"), "0 4 linear /dev/mapper/kubesan-lower-vol-1 0"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.got != tc.want {
				t.Errorf("got %q, want %q", tc.got, tc.want)
			}
		})
	}
}
