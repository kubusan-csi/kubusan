// SPDX-License-Identifier: Apache-2.0

package commands

import "testing"

func TestMunge(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "empty",
			input: "",
			want:  "",
		},
		{
			name:  "safe characters pass through unchanged",
			input: "namespace/pvc-1234=abc_XYZ.9-",
			want:  "namespace/pvc-1234=abc_XYZ.9-",
		},
		{
			name:  "colon is escaped",
			input: "a:b",
			want:  "a#3Ab",
		},
		{
			name:  "space is escaped",
			input: "two words",
			want:  "two#20words",
		},
		{
			name:  "non-ascii bytes are escaped individually",
			input: "ä", // U+00E4, UTF-8 0xC3 0xA4
			want:  "#C3#A4",
		},
		{
			name:  "comma is escaped (it separates lvm tags)",
			input: "a,b",
			want:  "a#2Cb",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := munge(tc.input); got != tc.want {
				t.Errorf("munge(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestMungeRoundTripsPVCUIDNames(t *testing.T) {
	t.Parallel()

	// Realistic binding strings ("namespace/name") must survive munging
	// without escaping, since they only contain safe characters.
	binding := "storage/pvc-f47ac10b-58cc-4372-a567-0e02b2c3d479"
	if got := munge(binding); got != binding {
		t.Errorf("munge(%q) = %q, want unchanged", binding, got)
	}
}
