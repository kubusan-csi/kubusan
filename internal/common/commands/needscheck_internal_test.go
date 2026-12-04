// SPDX-License-Identifier: Apache-2.0

package commands

import "testing"

// parseNeedsCheckReport is the guard behind every pool (re-)activation
// path (issue #165): a thin pool whose lv_attr carries the needs-check
// "C" must read as true, everything else - other volume types, clean
// pools, short nine-character attrs of older lvm2 builds, and the
// advisory text LVM mixes into stdout - as false.
func TestParseNeedsCheckReport(t *testing.T) {
	cases := []struct {
		name   string
		stdout string
		want   bool
	}{
		{"clean active pool", "twi-aotz--\n", false},
		{"clean inactive pool", "twi---tz--\n", false},
		{"needs-check active pool", "twi-aotz-C\n", true},
		{"needs-check inactive pool", "twi---tzC-\n", true},
		{"nine-char attr with needs-check (older lvm2)", "twi-aot-C\n", true},
		{"nine-char clean attr", "twi-aotz\n", false},
		{"thin volume not pool", "Vwi-a-tz--\n", false},
		{"linear volume", "-wi-a-----\n", false},
		{"advisory line skipped", "  Reading VG shared without a lock\n", false},
		{"advisory then report", "  Reading VG shared without a lock\ntwi---tzC-\n", true},
		{"empty", "", false},
		{"garbage short", "tC\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseNeedsCheckReport([]byte(tc.stdout)); got != tc.want {
				t.Errorf("parseNeedsCheckReport(%q) = %v, want %v", tc.stdout, got, tc.want)
			}
		})
	}
}
