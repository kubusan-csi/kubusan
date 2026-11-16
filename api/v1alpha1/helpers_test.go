// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import "testing"

func TestVolumeSpecReadOnly(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		accessModes  []VolumeAccessMode
		wantReadOnly bool
	}{
		{
			name:         "empty",
			accessModes:  nil,
			wantReadOnly: true,
		},
		{
			name:         "single node reader only",
			accessModes:  []VolumeAccessMode{VolumeAccessModeSingleNodeReaderOnly},
			wantReadOnly: true,
		},
		{
			name:         "multi node reader only",
			accessModes:  []VolumeAccessMode{VolumeAccessModeMultiNodeReaderOnly},
			wantReadOnly: true,
		},
		{
			name:         "single node single writer",
			accessModes:  []VolumeAccessMode{VolumeAccessModeSingleNodeSingleWriter},
			wantReadOnly: false,
		},
		{
			name:         "single node multi writer",
			accessModes:  []VolumeAccessMode{VolumeAccessModeSingleNodeMultiWriter},
			wantReadOnly: false,
		},
		{
			name:         "multi node single writer",
			accessModes:  []VolumeAccessMode{VolumeAccessModeMultiNodeSingleWriter},
			wantReadOnly: false,
		},
		{
			name:         "multi node multi writer",
			accessModes:  []VolumeAccessMode{VolumeAccessModeMultiNodeMultiWriter},
			wantReadOnly: false,
		},
		{
			name: "mixed read-only and read-write is read-write",
			accessModes: []VolumeAccessMode{
				VolumeAccessModeMultiNodeReaderOnly,
				VolumeAccessModeSingleNodeSingleWriter,
			},
			wantReadOnly: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec := VolumeSpec{AccessModes: tc.accessModes}
			if got := spec.ReadOnly(); got != tc.wantReadOnly {
				t.Errorf("ReadOnly() = %v, want %v", got, tc.wantReadOnly)
			}
		})
	}
}

func TestThinPoolLvSpecFindThinLv(t *testing.T) {
	t.Parallel()

	spec := &ThinPoolLvSpec{
		ThinLvs: []ThinLvSpec{
			{Name: "alpha"},
			{Name: "beta"},
		},
	}

	if got := spec.FindThinLv("beta"); got == nil {
		t.Fatal("FindThinLv(beta) = nil, want element")
	} else if got.Name != "beta" {
		t.Errorf("FindThinLv(beta).Name = %q, want %q", got.Name, "beta")
	}

	// The returned pointer must allow in-place updates (this is how
	// callers modify the spec).
	if got := spec.FindThinLv("alpha"); got != nil {
		got.SizeBytes = 4096
	}
	if spec.ThinLvs[0].SizeBytes != 4096 {
		t.Error("FindThinLv() did not return a pointer into the original slice")
	}

	if got := spec.FindThinLv("gamma"); got != nil {
		t.Errorf("FindThinLv(gamma) = %v, want nil", got)
	}

	empty := &ThinPoolLvSpec{}
	if got := empty.FindThinLv("anything"); got != nil {
		t.Errorf("FindThinLv() on empty spec = %v, want nil", got)
	}
}

func TestVolumeStatusIsAttachedToNode(t *testing.T) {
	t.Parallel()

	status := VolumeStatus{AttachedToNodes: []string{"node-a", "node-b"}}

	if !status.IsAttachedToNode("node-a") {
		t.Error("IsAttachedToNode(node-a) = false, want true")
	}
	if !status.IsAttachedToNode("node-b") {
		t.Error("IsAttachedToNode(node-b) = false, want true")
	}
	if status.IsAttachedToNode("node-c") {
		t.Error("IsAttachedToNode(node-c) = true, want false")
	}
	if (&VolumeStatus{}).IsAttachedToNode("node-a") {
		t.Error("IsAttachedToNode() on empty status = true, want false")
	}
}
