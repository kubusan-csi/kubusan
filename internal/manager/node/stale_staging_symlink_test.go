// SPDX-License-Identifier: Apache-2.0

package node

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
)

// clearStaleBlockStagingSymlinkAt is the NF-16 reboot-recovery hook: after
// the dm device is rebuilt, the stale block-mode staging symlink that
// NodeStageVolume left in kubelet's staging directory must be removed so
// that kubelet's MkdirAll succeeds and NodeStageVolume is finally called
// again.  Everything that is not our own symlink must survive.

const devicePath = "/dev/mapper/kubesan-upper-pvc-0815"

func TestClearStaleBlockStagingSymlinkAt(t *testing.T) {
	tests := []struct {
		name string
		// setup populates the staging root before the call
		setup func(t *testing.T, stagingRoot string)
		// expectGone asserts the staging path no longer exists
		expectGone bool
		// created asserts the setup actually placed something at the
		// staging path (which must then survive unless expectGone)
		created bool
	}{
		{
			name: "stale symlink to our device is removed",
			setup: func(t *testing.T, stagingRoot string) {
				// the post-reboot case: the dm node behind the target
				// is gone (dangling), exactly what wedged kubelet in
				// the spike
				if err := os.Symlink(devicePath, filepath.Join(stagingRoot, "pvc-0815")); err != nil {
					t.Fatal(err)
				}
			},
			expectGone: true,
		},
		{
			name: "symlink to another target is left alone",
			setup: func(t *testing.T, stagingRoot string) {
				if err := os.Symlink("/dev/mapper/kubesan-upper-pvc-other", filepath.Join(stagingRoot, "pvc-0815")); err != nil {
					t.Fatal(err)
				}
			},
			created: true,
		},
		{
			name: "directory is left alone",
			setup: func(t *testing.T, stagingRoot string) {
				if err := os.Mkdir(filepath.Join(stagingRoot, "pvc-0815"), 0o750); err != nil {
					t.Fatal(err)
				}
			},
			created: true,
		},
		{
			name: "regular file is left alone",
			setup: func(t *testing.T, stagingRoot string) {
				if err := os.WriteFile(filepath.Join(stagingRoot, "pvc-0815"), []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			created: true,
		},
		{
			name:  "missing staging path is a no-op",
			setup: func(t *testing.T, stagingRoot string) {},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stagingRoot := t.TempDir()
			test.setup(t, stagingRoot)

			clearStaleBlockStagingSymlinkAt(logr.Discard(), filepath.Join(stagingRoot, "pvc-0815"), devicePath)

			_, err := os.Lstat(filepath.Join(stagingRoot, "pvc-0815"))
			switch {
			case test.expectGone:
				if !os.IsNotExist(err) {
					t.Errorf("expected stale symlink to be removed, Lstat returned %v", err)
				}
			case test.created:
				if err != nil {
					t.Errorf("expected staging path to survive, Lstat returned %v", err)
				}
			}
		})
	}
}
