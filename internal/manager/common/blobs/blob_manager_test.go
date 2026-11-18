// SPDX-License-Identifier: Apache-2.0

package blobs

import (
	"context"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"gitlab.com/kubesan/kubesan/api/v1alpha1"
	"gitlab.com/kubesan/kubesan/internal/common/config"
	"gitlab.com/kubesan/kubesan/internal/testutil/fakeexec"
)

func TestThinBlobManagerPathAndPolicies(t *testing.T) {
	t.Parallel()

	m := &ThinBlobManager{vgName: "vg0", poolName: "pool-0"}

	if got := m.GetPath("vol-1"); got != "/dev/mapper/kubesan-upper-vol-1" {
		t.Errorf("GetPath() = %q, want dm wrapper path", got)
	}
	if m.ExpansionMustBeOffline() {
		t.Error("ExpansionMustBeOffline() = true, want false (thin supports online expansion)")
	}
	if m.SizeNeedsCheck(true) {
		t.Error("SizeNeedsCheck(staged) = true, want false (node controller updates size)")
	}
	if !m.SizeNeedsCheck(false) {
		t.Error("SizeNeedsCheck(unstaged) = false, want true (cluster controller updates size)")
	}
}

func TestLinearBlobManagerPathAndPolicies(t *testing.T) {
	t.Parallel()

	m := NewLinearBlobManager("vg0")

	if got := m.GetPath("vol-1"); got != "/dev/vg0/vol-1" {
		t.Errorf("GetPath() = %q, want %q", got, "/dev/vg0/vol-1")
	}
	if !m.ExpansionMustBeOffline() {
		t.Error("ExpansionMustBeOffline() = false, want true")
	}
	if !m.SizeNeedsCheck(true) || !m.SizeNeedsCheck(false) {
		t.Error("SizeNeedsCheck() must always be true (offline expansion only cluster controller can observe)")
	}
}

func TestCheckThinLvExists(t *testing.T) {
	t.Parallel()

	m := &ThinBlobManager{vgName: "vg0", poolName: "pool-0"}

	pool := &v1alpha1.ThinPoolLv{}
	pool.Status.ThinLvs = []v1alpha1.ThinLvStatus{
		{Name: "thin-a", SizeBytes: 4096, State: v1alpha1.ThinLvStatusState{Name: v1alpha1.ThinLvStatusStateNameInactive}},
	}

	if !m.checkThinLvExists(pool, "thin-a", 4096) {
		t.Error("checkThinLvExists() = false, want true for exact size")
	}
	if !m.checkThinLvExists(pool, "thin-a", 1024) {
		t.Error("checkThinLvExists() = false, want true for smaller requested size")
	}
	if m.checkThinLvExists(pool, "thin-a", 8192) {
		t.Error("checkThinLvExists() = true, want false for larger requested size")
	}
	if m.checkThinLvExists(pool, "thin-missing", 1) {
		t.Error("checkThinLvExists() = true, want false for absent thin LV")
	}
}

func TestCheckThinLvRemoved(t *testing.T) {
	t.Parallel()

	m := &ThinBlobManager{vgName: "vg0", poolName: "pool-0"}

	removed := &v1alpha1.ThinPoolLv{}
	removed.Status.ThinLvs = []v1alpha1.ThinLvStatus{
		{Name: "thin-a", State: v1alpha1.ThinLvStatusState{Name: v1alpha1.ThinLvStatusStateNameRemoved}},
	}
	if !m.checkThinLvRemoved(removed, "thin-a") {
		t.Error("checkThinLvRemoved() = false, want true for status Removed")
	}

	active := &v1alpha1.ThinPoolLv{}
	active.Status.ThinLvs = []v1alpha1.ThinLvStatus{
		{Name: "thin-a", State: v1alpha1.ThinLvStatusState{Name: v1alpha1.ThinLvStatusStateNameActive}},
	}
	if m.checkThinLvRemoved(active, "thin-a") {
		t.Error("checkThinLvRemoved() = true, want false for status Active")
	}

	if !m.checkThinLvRemoved(&v1alpha1.ThinPoolLv{}, "thin-a") {
		t.Error("checkThinLvRemoved() = false, want true for absent status entry")
	}
}

// NF-13: the reality probe distinguishes "LV gone from the VG" (safe to
// treat the storage side as removed) from transient LVM failures (must
// not be guessed away).
func TestThinLvExistsOnStorage(t *testing.T) {
	tests := []struct {
		name       string
		exitCode   int
		stdout     string
		wantExists bool
		wantErr    bool
	}{
		{"LV present", 0, "104857600", true, false},
		{"LV removed out-of-band", 1, "  Failed to find logical volume vg0/thin-pvc-1", false, false},
		{"volume group gone", 1, "  Failed to find volume group \"vg0\"", false, false},
		{"transient failure is not 'gone'", 1, "Cannot process volume group vg0", false, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := fakeexec.New(t)
			fake.Add("lvm", tc.exitCode, tc.stdout)

			got, err := thinLvExistsOnStorage("vg0", "thin-pvc-1")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got exists=%v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.wantExists {
				t.Errorf("exists = %v, want %v", got, tc.wantExists)
			}
			// the probe must pin the VG via --devicesfile like every other lvm call
			calls := fake.Calls("lvm")
			if len(calls) != 1 || !slices.Contains(calls[0], "--devicesfile") {
				t.Errorf("unexpected lvm invocations: %v", calls)
			}
		})
	}
}

func TestPruneThinLvStatus(t *testing.T) {
	pool := &v1alpha1.ThinPoolLv{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-0", Namespace: config.Namespace},
		Status: v1alpha1.ThinPoolLvStatus{
			ThinLvs: []v1alpha1.ThinLvStatus{
				{Name: "thin-a", State: v1alpha1.ThinLvStatusState{Name: v1alpha1.ThinLvStatusStateNameActive}},
				{Name: "thin-b", State: v1alpha1.ThinLvStatusState{Name: v1alpha1.ThinLvStatusStateNameInactive}},
			},
		},
	}
	fakeClient := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(pool).
		WithStatusSubresource(&v1alpha1.ThinPoolLv{}).
		Build()
	m := &ThinBlobManager{client: fakeClient, vgName: "vg0", poolName: "pool-0"}

	if err := m.pruneThinLvStatus(context.Background(), pool, "thin-a"); err != nil {
		t.Fatal(err)
	}

	got := &v1alpha1.ThinPoolLv{}
	if err := fakeClient.Get(context.Background(),
		types.NamespacedName{Name: "pool-0", Namespace: config.Namespace}, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.FindThinLv("thin-a") != nil {
		t.Errorf("thin-a still in status: %+v", got.Status.ThinLvs)
	}
	if got.Status.FindThinLv("thin-b") == nil {
		t.Errorf("thin-b must be untouched: %+v", got.Status.ThinLvs)
	}

	// Pruning an absent entry is a no-op, not an error.
	if err := m.pruneThinLvStatus(context.Background(), pool, "thin-a"); err != nil {
		t.Errorf("re-prune = %v, want nil", err)
	}
}
