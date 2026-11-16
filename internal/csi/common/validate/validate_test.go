// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gitlab.com/kubesan/kubesan/internal/common/config"
)

// Note: importing the config package requires WATCH_NAMESPACE to be set
// (see Makefile test-unit target), because config.Namespace is resolved
// during package init.

func TestSafeNamePassthrough(t *testing.T) {
	t.Parallel()

	safe := "pvc-f47ac10b-58cc-4372-a567-0e02b2c3d479"
	if got := SafeName(safe, "pvc"); got != safe {
		t.Errorf("SafeName(%q, pvc) = %q, want unchanged", safe, got)
	}

	// Same safe-looking name but different prefix must be re-hashed.
	if got := SafeName(safe, "vol"); got == safe {
		t.Errorf("SafeName(%q, vol) = %q, want re-hashed name", safe, got)
	}
}

func TestSafeNameGenerated(t *testing.T) {
	t.Parallel()

	got := SafeName("Mein Volume/1", "pvc")

	if !strings.HasPrefix(got, "kubesan-pvc-") {
		t.Errorf("SafeName() = %q, want prefix %q", got, "kubesan-pvc-")
	}

	hash := strings.TrimPrefix(got, "kubesan-pvc-")
	if len(hash) != 32 {
		t.Errorf("SafeName() hash %q has length %d, want 32", hash, len(hash))
	}
	for _, r := range hash {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			t.Errorf("SafeName() hash %q contains non-hex character %q", hash, r)
			break
		}
	}

	// Generation must be deterministic.
	if again := SafeName("Mein Volume/1", "pvc"); again != got {
		t.Errorf("SafeName() = %q, second call = %q, want deterministic", got, again)
	}

	// Different inputs must produce different outputs.
	if other := SafeName("Mein Volume/2", "pvc"); other == got {
		t.Errorf("SafeName() produced the same name %q for different inputs", got)
	}
}

func TestValidateID(t *testing.T) {
	t.Parallel()

	t.Run("valid", func(t *testing.T) {
		t.Parallel()

		nn, err := ValidateVolumeID("my-volume-1")
		if err != nil {
			t.Fatalf("ValidateVolumeID() unexpected error: %v", err)
		}
		if nn.Name != "my-volume-1" {
			t.Errorf("ValidateVolumeID() name = %q, want %q", nn.Name, "my-volume-1")
		}
		if nn.Namespace != config.Namespace {
			t.Errorf("ValidateVolumeID() namespace = %q, want %q", nn.Namespace, config.Namespace)
		}

		nn, err = ValidateSnapshotID("snap-1")
		if err != nil {
			t.Fatalf("ValidateSnapshotID() unexpected error: %v", err)
		}
		if nn.Name != "snap-1" {
			t.Errorf("ValidateSnapshotID() name = %q, want %q", nn.Name, "snap-1")
		}
	})

	t.Run("empty", func(t *testing.T) {
		t.Parallel()
		_, err := ValidateVolumeID("")
		requireInvalidArgument(t, err, "volume")
		_, err = ValidateSnapshotID("")
		requireInvalidArgument(t, err, "snapshot")
	})

	t.Run("invalid labels", func(t *testing.T) {
		t.Parallel()
		for _, id := range []string{
			"UPPERCASE",
			"bad_name",
			"bad/name",
			"-leading-dash",
			"trailing-dash-",
			strings.Repeat("a", 64),
		} {
			_, err := ValidateVolumeID(id)
			requireInvalidArgument(t, err, "volume")
		}
	})
}

func requireInvalidArgument(t *testing.T, err error, wantContains string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", wantContains)
	}
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument, got %v", err)
	}
	if !strings.Contains(st.Message(), wantContains) {
		t.Errorf("error message %q does not contain %q", st.Message(), wantContains)
	}
}

func TestValidateVolumeContext(t *testing.T) {
	t.Parallel()

	if err := ValidateVolumeContext(nil); err != nil {
		t.Errorf("ValidateVolumeContext(nil) = %v, want nil", err)
	}
	if err := ValidateVolumeContext(map[string]string{}); err != nil {
		t.Errorf("ValidateVolumeContext(empty) = %v, want nil", err)
	}
	if err := ValidateVolumeContext(map[string]string{"foo": "bar"}); err == nil {
		t.Error("ValidateVolumeContext(non-empty) = nil, want error")
	}
}

func volumeCapability(
	access csi.VolumeCapability_AccessMode_Mode,
	blockOrMount bool,
) *csi.VolumeCapability {
	vc := &csi.VolumeCapability{
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: access},
	}
	if blockOrMount {
		vc.AccessType = &csi.VolumeCapability_Mount{
			Mount: &csi.VolumeCapability_MountVolume{},
		}
	} else {
		vc.AccessType = &csi.VolumeCapability_Block{
			Block: &csi.VolumeCapability_BlockVolume{},
		}
	}
	return vc
}

func TestValidateVolumeCapability(t *testing.T) {
	t.Parallel()

	// Block volumes accept all access modes.
	blockModes := []csi.VolumeCapability_AccessMode_Mode{
		csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
		csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
		csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER,
		csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER,
	}
	for _, mode := range blockModes {
		if err := ValidateVolumeCapability(volumeCapability(mode, false)); err != nil {
			t.Errorf("ValidateVolumeCapability(block, %v) = %v, want nil", mode, err)
		}
	}

	// Mount (filesystem) volumes only accept single-node modes.
	mountOK := []csi.VolumeCapability_AccessMode_Mode{
		csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER,
	}
	for _, mode := range mountOK {
		if err := ValidateVolumeCapability(volumeCapability(mode, true)); err != nil {
			t.Errorf("ValidateVolumeCapability(mount, %v) = %v, want nil", mode, err)
		}
	}

	mountRejected := []csi.VolumeCapability_AccessMode_Mode{
		csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
		csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER,
		csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
	}
	for _, mode := range mountRejected {
		err := ValidateVolumeCapability(volumeCapability(mode, true))
		if err == nil {
			t.Errorf("ValidateVolumeCapability(mount, %v) = nil, want error", mode)
			continue
		}
		st, ok := status.FromError(err)
		if !ok || st.Code() != codes.InvalidArgument {
			t.Errorf("ValidateVolumeCapability(mount, %v) error = %v, want InvalidArgument", mode, err)
		}
	}

	// Neither block nor mount.
	bare := &csi.VolumeCapability{
		AccessMode: &csi.VolumeCapability_AccessMode{
			Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		},
	}
	if err := ValidateVolumeCapability(bare); err == nil {
		t.Error("ValidateVolumeCapability(neither block nor mount) = nil, want error")
	}
}
