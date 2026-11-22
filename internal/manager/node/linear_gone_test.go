// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"slices"
	"testing"

	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"gitlab.com/kubesan/kubesan/api/v1alpha1"
	"gitlab.com/kubesan/kubesan/internal/common/config"
	"gitlab.com/kubesan/kubesan/internal/testutil/fakeexec"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// NF-13 on the linear path: with the LV removed from storage out-of-band,
// the node reconciler must still drain Status.AttachedToNodes[] so the
// cluster controller can drop the finalizer and delete the Volume, instead
// of failing the lvchange deactivation forever.

func newLinearVolumeObj(name string) *v1alpha1.Volume {
	return &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec: v1alpha1.VolumeSpec{
			VgName:      "vg0",
			Mode:        v1alpha1.VolumeModeLinear,
			Type:        v1alpha1.VolumeType{Block: &v1alpha1.VolumeTypeBlock{}},
			Contents:    v1alpha1.VolumeContents{ContentsType: v1alpha1.VolumeContentsTypeEmpty},
			AccessModes: []v1alpha1.VolumeAccessMode{v1alpha1.VolumeAccessModeSingleNodeMultiWriter},
			SizeBytes:   8 * 1024 * 1024,
		},
	}
}

func TestReconcileLinearDeactivateToleratesGoneLV(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 1, "Failed to find logical volume vg0/vol-lin-gone")

	vol := newLinearVolumeObj("vol-lin-gone")
	vol.Spec.AttachToNodes = nil // NodeUnstage already detached it
	vol.Status.AttachedToNodes = []string{config.LocalNodeName}
	meta.SetStatusCondition(&vol.Status.Conditions, metav1.Condition{
		Type: v1alpha1.VolumeConditionAvailable, Status: metav1.ConditionTrue, Reason: "Test",
	})

	c := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(vol).
		WithStatusSubresource(&v1alpha1.Volume{}).
		Build()
	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme}

	stored := &v1alpha1.Volume{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: "vol-lin-gone", Namespace: config.Namespace}, stored); err != nil {
		t.Fatal(err)
	}

	// The device probe claims the LV is still active here; the deactivate
	// then meets "Failed to find logical volume" — that must be success.
	if err := r.reconcileLinearProbed(context.Background(), stored,
		func(string) (bool, error) { return true, nil }); err != nil {
		t.Fatalf("deactivate with gone LV: %v", err)
	}

	updated := &v1alpha1.Volume{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: "vol-lin-gone", Namespace: config.Namespace}, updated); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(updated.Status.AttachedToNodes, config.LocalNodeName) {
		t.Errorf("Status.AttachedToNodes = %v, want node drained so deletion can progress",
			updated.Status.AttachedToNodes)
	}
}

func TestReconcileLinearDeactivatePropagatesOtherErrors(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 1, "device-mapper: message ioctl on vg0-vol_lin_busy failed: Device or resource busy")

	vol := newLinearVolumeObj("vol-lin-busy")
	vol.Status.AttachedToNodes = []string{config.LocalNodeName}

	c := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(vol).
		WithStatusSubresource(&v1alpha1.Volume{}).
		Build()
	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme}

	stored := &v1alpha1.Volume{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: "vol-lin-busy", Namespace: config.Namespace}, stored); err != nil {
		t.Fatal(err)
	}

	if err := r.reconcileLinearProbed(context.Background(), stored,
		func(string) (bool, error) { return true, nil }); err == nil {
		t.Fatal("a busy-device failure must not be swallowed by the gone-LV tolerance")
	}

	updated := &v1alpha1.Volume{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: "vol-lin-busy", Namespace: config.Namespace}, updated); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(updated.Status.AttachedToNodes, config.LocalNodeName) {
		t.Error("status must stay unchanged when the deactivate failed")
	}
}
