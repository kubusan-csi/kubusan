// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/mount-utils"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

// orderSpyMounter reports its one fake staging path as a mount point and
// records every call, so a test can pin the Q8 rule that the pre-unmount
// thaw strictly precedes the unmount.
type orderSpyMounter struct {
	mount.Interface
	events  *[]string
	path    string
	unmount int // CleanupMountPoint's re-check sees the mount gone after the first unmount
}

func (m *orderSpyMounter) IsMountPoint(file string) (bool, error) {
	return file == m.path && m.unmount == 0, nil
}

func (m *orderSpyMounter) IsLikelyNotMountPoint(file string) (bool, error) {
	isMnt, _ := m.IsMountPoint(file)
	return !isMnt, nil
}

func (m *orderSpyMounter) Unmount(string) error {
	*m.events = append(*m.events, "unmount")
	m.unmount++
	return nil
}

func TestNodeUnstageVolumeThawsBeforeUnmount(t *testing.T) {
	volume := newVolume(t, "pvc-thaw", func(v *v1alpha1.Volume) {
		v.Spec.AttachToNodes = []string{stageNode}
		// Status already reports "not attached": with no reconciler in
		// the fake cluster the detach watch is satisfied immediately.
		v.Status.AttachedToNodes = nil
	})
	s := newTestNodeServer(t, volume)
	dir := t.TempDir()
	staging := filepath.Join(dir, "globalmount")
	if err := os.Mkdir(staging, 0o750); err != nil {
		t.Fatal(err)
	}

	var events []string
	s.mounter = &orderSpyMounter{Interface: mount.NewFakeMounter(nil), events: &events, path: staging}
	oldThaw := preUnmountThaw
	t.Cleanup(func() { preUnmountThaw = oldThaw })
	preUnmountThaw = func(_ logr.Logger, path string) { events = append(events, "thaw:"+path) }

	if _, err := s.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
		VolumeId:          "pvc-thaw",
		StagingTargetPath: staging,
	}); err != nil {
		t.Fatalf("NodeUnstageVolume: %v", err)
	}

	want := []string{"thaw:" + staging, "unmount"}
	if strings.Join(events, "|") != strings.Join(want, "|") {
		t.Errorf("event sequence = %v, want %v (thaw must precede the unmount)", events, want)
	}

	stored := &v1alpha1.Volume{}
	if err := s.client.Get(context.Background(),
		types.NamespacedName{Name: "pvc-thaw", Namespace: config.Namespace}, stored); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(stored.Spec.AttachToNodes, stageNode) {
		t.Error("staging record not cleared")
	}
}
