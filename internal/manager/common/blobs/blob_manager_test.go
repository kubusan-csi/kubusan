// SPDX-License-Identifier: Apache-2.0

package blobs

import (
	"testing"

	"gitlab.com/kubesan/kubesan/api/v1alpha1"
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
