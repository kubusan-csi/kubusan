// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/internal/common/config"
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

// TestLocalPodUsesVolumeHandle pins the issue #65 gate on that clear: the
// device rebuild may only delete kubelet's staging symlink while a pod on
// THIS node still consumes the volume (its kubelet will re-stage).  Pods on
// other nodes, claims that resolve to no CSI PV, and an absent cluster
// client must all keep the symlink (fail closed: a leftover symlink is
// harmless, a wrong removal wedges kubelet's unstage).
func TestLocalPodUsesVolumeHandle(t *testing.T) {
	old := config.LocalNodeName
	config.LocalNodeName = "node-local"
	t.Cleanup(func() { config.LocalNodeName = old })

	pod := func(name, node, claim string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: corev1.PodSpec{
				NodeName: node,
				Volumes: []corev1.Volume{{
					Name:         "data",
					VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim}},
				}},
			},
		}
	}
	pv := func(name, ns, claim, handle string) *corev1.PersistentVolume {
		return &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{Driver: "kubesan.io", VolumeHandle: handle},
				},
				ClaimRef: &corev1.ObjectReference{Namespace: ns, Name: claim},
			},
		}
	}
	newClient := func(objs ...client.Object) client.Client {
		return crfake.NewClientBuilder().WithScheme(config.Scheme).
			WithIndex(&corev1.Pod{}, "spec.nodeName", func(o client.Object) []string {
				return []string{o.(*corev1.Pod).Spec.NodeName}
			}).
			WithObjects(objs...).Build()
	}

	tests := []struct {
		name   string
		client client.Client
		volume string
		want   bool
	}{
		{
			name:   "local pod consuming the volume",
			client: newClient(pod("w", "node-local", "data"), pv("pv1", "default", "data", "pvc-65")),
			volume: "pvc-65", want: true,
		},
		{
			name:   "pod on another node",
			client: newClient(pod("w", "node-other", "data"), pv("pv1", "default", "data", "pvc-65")),
			volume: "pvc-65", want: false,
		},
		{
			name:   "local pod on an unrelated volume",
			client: newClient(pod("w", "node-local", "data"), pv("pv1", "default", "data", "pvc-other")),
			volume: "pvc-65", want: false,
		},
		{
			name:   "no pods",
			client: newClient(),
			volume: "pvc-65", want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := localPodUsesVolumeHandle(context.Background(), tt.client, tt.volume)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("localPodUsesVolumeHandle() = %v, want %v", got, tt.want)
			}
		})
	}

	if used, err := localPodUsesVolumeHandle(context.Background(), nil, "pvc-65"); err != nil || !used {
		t.Errorf("nil cluster client must fail closed (in use), got used=%v err=%v", used, err)
	}
}
