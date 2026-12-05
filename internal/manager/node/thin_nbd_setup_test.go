// SPDX-License-Identifier: Apache-2.0

// Unit tests for reconcileThinNBDSetup -- the creation side of the thin NBD
// export.  The rule they pin is the gate in front of the export: an export
// is only useful when OTHER nodes must reach this node's activated thin LV,
// so it is skipped unless the local node is in the interested-nodes list AND
// that list has more than one member (a lone interested node reads the
// device directly).  The deletion/drain side lives in
// activation_handoff_test.go.

package node

import (
	"context"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

func TestThinNBDSetupSkippedForLoneInterestedNode(t *testing.T) {
	pinLocalNode(t)

	const vol = "solo-vol"
	// Local node activated the thin LV and is the only interested node.
	volume := newHandoffVolume(vol, "", []string{hNodeA}, []string{hNodeA})
	pool := newHandoffPool(vol, hNodeA)
	c := handoffClient(volume, pool)

	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme}
	if err := r.reconcileThinNBDSetup(context.Background(), volume, pool); err != nil {
		t.Fatalf("reconcileThinNBDSetup: %v", err)
	}

	if volume.Status.NBDExport != "" {
		t.Errorf("status.NBDExport = %q, want empty (no export for a lone node)", volume.Status.NBDExport)
	}
	var exports v1alpha1.NBDExportList
	if err := c.List(context.Background(), &exports, ctrlclient.InNamespace(config.Namespace)); err != nil {
		t.Fatalf("list NBDExports: %v", err)
	}
	if len(exports.Items) != 0 {
		t.Errorf("expected no NBDExport, got %d: %v", len(exports.Items), names(exports.Items))
	}
}

func TestThinNBDSetupSkippedWhenLocalNodeNotInterested(t *testing.T) {
	pinLocalNode(t)

	const vol = "away-vol"
	// The volume is staged on node-b and node-c; the local node merely
	// happens to still hold the thin LV active (activation lag).  It must
	// not host an export that nobody will connect to.
	volume := newHandoffVolume(vol, "", []string{hNodeB, hNodeC}, []string{hNodeB, hNodeC})
	pool := newHandoffPool(vol, hNodeA)
	c := handoffClient(volume, pool)

	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme}
	if err := r.reconcileThinNBDSetup(context.Background(), volume, pool); err != nil {
		t.Fatalf("reconcileThinNBDSetup: %v", err)
	}

	if volume.Status.NBDExport != "" {
		t.Errorf("status.NBDExport = %q, want empty (local node not interested)", volume.Status.NBDExport)
	}
	var exports v1alpha1.NBDExportList
	if err := c.List(context.Background(), &exports, ctrlclient.InNamespace(config.Namespace)); err != nil {
		t.Fatalf("list NBDExports: %v", err)
	}
	if len(exports.Items) != 0 {
		t.Errorf("expected no NBDExport, got %d: %v", len(exports.Items), names(exports.Items))
	}
}

func TestThinNBDSetupCreatesExportForSharedVolume(t *testing.T) {
	pinLocalNode(t)

	const vol = "shared-vol"
	volume := newHandoffVolume(vol, "", []string{hNodeA, hNodeB}, []string{hNodeA, hNodeB})
	pool := newHandoffPool(vol, hNodeA)
	c := handoffClient(volume, pool)

	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme}
	if err := r.reconcileThinNBDSetup(context.Background(), volume, pool); err != nil {
		t.Fatalf("reconcileThinNBDSetup: %v", err)
	}

	wantName := hNodeA + "-thin-" + vol
	if volume.Status.NBDExport != wantName {
		t.Errorf("status.NBDExport = %q, want %q", volume.Status.NBDExport, wantName)
	}

	var export v1alpha1.NBDExport
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: wantName, Namespace: config.Namespace}, &export); err != nil {
		t.Fatalf("get NBDExport %s: %v", wantName, err)
	}
	if export.Spec.Host != hNodeA {
		t.Errorf("spec.host = %q, want %q", export.Spec.Host, hNodeA)
	}
	if export.Spec.Export != vol {
		t.Errorf("spec.export = %q, want %q", export.Spec.Export, vol)
	}
	if wantPath := "/dev/" + hVg + "/thin-" + vol; export.Spec.Path != wantPath {
		t.Errorf("spec.path = %q, want %q", export.Spec.Path, wantPath)
	}
	if export.Spec.SizeBytes != 100*hMib {
		t.Errorf("spec.sizeBytes = %d, want %d", export.Spec.SizeBytes, 100*hMib)
	}
	if !slices.Contains(export.Finalizers, config.Finalizer) {
		t.Errorf("finalizer %q missing on export (finalizers: %v)", config.Finalizer, export.Finalizers)
	}
	owner := metav1.GetControllerOf(&export)
	if owner == nil || owner.Name != vol {
		t.Errorf("controller ownerRef = %+v, want volume %q", owner, vol)
	}

	// The status must be persisted, not only set in memory.
	var stored v1alpha1.Volume
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: vol, Namespace: config.Namespace}, &stored); err != nil {
		t.Fatalf("get volume: %v", err)
	}
	if stored.Status.NBDExport != wantName {
		t.Errorf("stored status.NBDExport = %q, want %q", stored.Status.NBDExport, wantName)
	}
}

func TestThinNBDSetupIdempotentOnceStatusRecordsExport(t *testing.T) {
	pinLocalNode(t)

	const vol = "done-vol"
	wantName := hNodeA + "-thin-" + vol
	// The export object is gone but the status still names it (reconcile
	// will not race ahead and re-create; the teardown path owns the
	// status once it was written).
	volume := newHandoffVolume(vol, wantName, []string{hNodeA, hNodeB}, []string{hNodeA, hNodeB})
	pool := newHandoffPool(vol, hNodeA)
	c := handoffClient(volume, pool)

	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme}
	if err := r.reconcileThinNBDSetup(context.Background(), volume, pool); err != nil {
		t.Fatalf("reconcileThinNBDSetup: %v", err)
	}

	if volume.Status.NBDExport != wantName {
		t.Errorf("status.NBDExport = %q, want it left at %q", volume.Status.NBDExport, wantName)
	}
	var exports v1alpha1.NBDExportList
	if err := c.List(context.Background(), &exports, ctrlclient.InNamespace(config.Namespace)); err != nil {
		t.Fatalf("list NBDExports: %v", err)
	}
	if len(exports.Items) != 0 {
		t.Errorf("expected no re-creation, got %v", names(exports.Items))
	}
}

func names(exports []v1alpha1.NBDExport) []string {
	out := make([]string, 0, len(exports))
	for i := range exports {
		out = append(out, exports[i].Name)
	}
	return out
}
