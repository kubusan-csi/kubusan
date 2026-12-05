// SPDX-License-Identifier: Apache-2.0

package thinpoollv

import (
	"context"
	"testing"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"k8s.io/apimachinery/pkg/api/errors"
)

func TestVolumeToThinLvName(t *testing.T) {
	t.Parallel()

	if got := VolumeToThinLvName("pvc-1234"); got != "thin-pvc-1234" {
		t.Errorf("VolumeToThinLvName() = %q, want %q", got, "thin-pvc-1234")
	}
}

func TestSpecStateToStatusState(t *testing.T) {
	t.Parallel()

	tests := []struct {
		spec string
		want string
	}{
		{v1alpha1.ThinLvSpecStateNameInactive, v1alpha1.ThinLvStatusStateNameInactive},
		{v1alpha1.ThinLvSpecStateNameActive, v1alpha1.ThinLvStatusStateNameActive},
		// "Removed" has no status counterpart; the entry disappears
		// from Status instead.
		{v1alpha1.ThinLvSpecStateNameRemoved, ""},
		{"bogus", ""},
	}
	for _, tc := range tests {
		if got := specStateToStatusState(tc.spec); got != tc.want {
			t.Errorf("specStateToStatusState(%q) = %q, want %q", tc.spec, got, tc.want)
		}
	}
}

const (
	localNode = "pool-node"
	nodeA     = "node-a"
	nodeB     = "node-b"
)

func poolWith(specLvs []v1alpha1.ThinLvSpec, statusLvs []v1alpha1.ThinLvStatus) *v1alpha1.ThinPoolLv {
	pool := &v1alpha1.ThinPoolLv{}
	pool.Spec.ThinLvs = specLvs
	pool.Status.ThinLvs = statusLvs
	return pool
}

func thinLvSpec(name, state string, sizeBytes int64, readOnly bool) v1alpha1.ThinLvSpec {
	return v1alpha1.ThinLvSpec{
		Name:      name,
		SizeBytes: sizeBytes,
		ReadOnly:  readOnly,
		State:     v1alpha1.ThinLvSpecState{Name: state},
	}
}

func thinLvStatus(name, state string, sizeBytes int64) v1alpha1.ThinLvStatus {
	return v1alpha1.ThinLvStatus{
		Name:      name,
		SizeBytes: sizeBytes,
		State:     v1alpha1.ThinLvStatusState{Name: state},
	}
}

func TestThinPoolLvNeedsActivation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		pool      *v1alpha1.ThinPoolLv
		deleting  bool
		wantNeed  bool
		wantError bool
	}{
		{
			name:     "empty pool",
			pool:     poolWith(nil, nil),
			wantNeed: false,
		},
		{
			name: "new thin LV without status needs activation",
			pool: poolWith(
				[]v1alpha1.ThinLvSpec{thinLvSpec("thin-a", v1alpha1.ThinLvSpecStateNameInactive, 4096, false)},
				nil,
			),
			wantNeed: true,
		},
		{
			name: "mixed states: second LV requiring extension dominates",
			pool: poolWith(
				[]v1alpha1.ThinLvSpec{
					thinLvSpec("thin-a", v1alpha1.ThinLvSpecStateNameInactive, 4096, false),
					thinLvSpec("thin-b", v1alpha1.ThinLvSpecStateNameInactive, 8192, false),
				},
				[]v1alpha1.ThinLvStatus{
					thinLvStatus("thin-a", v1alpha1.ThinLvStatusStateNameInactive, 4096),
					thinLvStatus("thin-b", v1alpha1.ThinLvStatusStateNameInactive, 2048),
				},
			),
			wantNeed: true,
		},
		{
			name: "pending removal without status does not need activation",
			pool: poolWith(
				[]v1alpha1.ThinLvSpec{thinLvSpec("thin-a", v1alpha1.ThinLvSpecStateNameRemoved, 0, false)},
				nil,
			),
			wantNeed: false,
		},
		{
			name: "creating a new thin LV in a deleted pool is an error",
			pool: poolWith(
				[]v1alpha1.ThinLvSpec{thinLvSpec("thin-a", v1alpha1.ThinLvSpecStateNameInactive, 4096, false)},
				nil,
			),
			deleting:  true,
			wantError: true,
		},
		{
			name: "state transition inactive -> active needs activation",
			pool: poolWith(
				[]v1alpha1.ThinLvSpec{thinLvSpec("thin-a", v1alpha1.ThinLvSpecStateNameActive, 4096, false)},
				[]v1alpha1.ThinLvStatus{thinLvStatus("thin-a", v1alpha1.ThinLvStatusStateNameInactive, 4096)},
			),
			wantNeed: true,
		},
		{
			name: "steady state inactive needs no activation",
			pool: poolWith(
				[]v1alpha1.ThinLvSpec{thinLvSpec("thin-a", v1alpha1.ThinLvSpecStateNameInactive, 4096, false)},
				[]v1alpha1.ThinLvStatus{thinLvStatus("thin-a", v1alpha1.ThinLvStatusStateNameInactive, 4096)},
			),
			wantNeed: false,
		},
		{
			name: "steady state active still needs activation",
			pool: poolWith(
				[]v1alpha1.ThinLvSpec{thinLvSpec("thin-a", v1alpha1.ThinLvSpecStateNameActive, 4096, false)},
				[]v1alpha1.ThinLvStatus{thinLvStatus("thin-a", v1alpha1.ThinLvStatusStateNameActive, 4096)},
			),
			wantNeed: true,
		},
		{
			name: "extension needs activation",
			pool: poolWith(
				[]v1alpha1.ThinLvSpec{thinLvSpec("thin-a", v1alpha1.ThinLvSpecStateNameInactive, 8192, false)},
				[]v1alpha1.ThinLvStatus{thinLvStatus("thin-a", v1alpha1.ThinLvStatusStateNameInactive, 4096)},
			),
			wantNeed: true,
		},
		{
			name: "read-only oversize does not need activation",
			pool: poolWith(
				[]v1alpha1.ThinLvSpec{thinLvSpec("thin-a", v1alpha1.ThinLvSpecStateNameInactive, 8192, true)},
				[]v1alpha1.ThinLvStatus{thinLvStatus("thin-a", v1alpha1.ThinLvStatusStateNameInactive, 4096)},
			),
			wantNeed: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.deleting {
				now := metav1.Now()
				tc.pool.DeletionTimestamp = &now
			}
			got, err := thinPoolLvNeedsActivation(tc.pool)
			if tc.wantError {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if !errors.IsBadRequest(err) {
					t.Errorf("expected BadRequest error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.wantNeed {
				t.Errorf("thinPoolLvNeedsActivation() = %v, want %v", got, tc.wantNeed)
			}
		})
	}
}

func TestRecalcActiveOnNode(t *testing.T) {
	t.Parallel()

	oldLocalNode := config.LocalNodeName
	config.LocalNodeName = localNode
	t.Cleanup(func() { config.LocalNodeName = oldLocalNode })

	t.Run("assigns local node when activation is needed", func(t *testing.T) {
		t.Parallel()
		pool := poolWith(
			[]v1alpha1.ThinLvSpec{thinLvSpec("thin-a", v1alpha1.ThinLvSpecStateNameInactive, 4096, false)},
			nil,
		)
		if err := recalcActiveOnNode(pool); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if pool.Spec.ActiveOnNode != localNode {
			t.Errorf("Spec.ActiveOnNode = %q, want %q", pool.Spec.ActiveOnNode, localNode)
		}
	})

	t.Run("keeps an already assigned node", func(t *testing.T) {
		t.Parallel()
		pool := poolWith(
			[]v1alpha1.ThinLvSpec{thinLvSpec("thin-a", v1alpha1.ThinLvSpecStateNameInactive, 4096, false)},
			nil,
		)
		pool.Spec.ActiveOnNode = "other-node"
		if err := recalcActiveOnNode(pool); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if pool.Spec.ActiveOnNode != "other-node" {
			t.Errorf("Spec.ActiveOnNode = %q, want %q (level-triggered: do not steal)", pool.Spec.ActiveOnNode, "other-node")
		}
	})

	t.Run("clears assignment when idle", func(t *testing.T) {
		t.Parallel()
		pool := poolWith(
			[]v1alpha1.ThinLvSpec{thinLvSpec("thin-a", v1alpha1.ThinLvSpecStateNameInactive, 4096, false)},
			[]v1alpha1.ThinLvStatus{thinLvStatus("thin-a", v1alpha1.ThinLvStatusStateNameInactive, 4096)},
		)
		pool.Spec.ActiveOnNode = localNode
		if err := recalcActiveOnNode(pool); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if pool.Spec.ActiveOnNode != "" {
			t.Errorf("Spec.ActiveOnNode = %q, want cleared", pool.Spec.ActiveOnNode)
		}
	})
}

func TestInterestedNodes(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("no active node returns attach list unchanged", func(t *testing.T) {
		t.Parallel()
		pool := poolWith(nil, nil)
		attach := []string{nodeA, nodeB}
		got := InterestedNodes(ctx, pool, attach)
		if len(got) != 2 || got[0] != nodeA || got[1] != nodeB {
			t.Errorf("InterestedNodes() = %v, want unchanged attach list", got)
		}
	})

	t.Run("active clone source pins its node to the front", func(t *testing.T) {
		t.Parallel()
		pool := poolWith(
			[]v1alpha1.ThinLvSpec{thinLvSpec("thin-clone-src", v1alpha1.ThinLvSpecStateNameActive, 4096, true)},
			nil,
		)
		pool.Spec.ActiveOnNode = nodeB
		got := InterestedNodes(ctx, pool, []string{nodeA, nodeB})
		if len(got) != 2 || got[0] != nodeB || got[1] != nodeA {
			t.Errorf("InterestedNodes() = %v, want [node-b node-a]", got)
		}
	})

	// Regression: callers pass the live volume.Spec.AttachToNodes
	// slice.  The clone-source pin used to run slices.DeleteFunc on it
	// directly, which shrank the caller's backing array in place: the
	// source owner silently removed itself from its own Volume and got
	// detached under its own mount.  The result must be reordered AND
	// the input must come back untouched.
	t.Run("clone-source pin does not mutate the caller's slice", func(t *testing.T) {
		t.Parallel()
		pool := poolWith(
			[]v1alpha1.ThinLvSpec{thinLvSpec("thin-clone-src", v1alpha1.ThinLvSpecStateNameActive, 4096, true)},
			nil,
		)
		pool.Spec.ActiveOnNode = nodeB
		attachList := []string{nodeA, nodeB}
		got := InterestedNodes(ctx, pool, attachList)
		if len(got) != 2 || got[0] != nodeB || got[1] != nodeA {
			t.Errorf("InterestedNodes() = %v, want [node-b node-a]", got)
		}
		if len(attachList) != 2 || attachList[0] != nodeA || attachList[1] != nodeB {
			t.Errorf("input slice mutated: got %v, want [node-a node-b] intact", attachList)
		}
	})

	t.Run("active node without clone LV does not pin", func(t *testing.T) {
		t.Parallel()
		pool := poolWith(
			[]v1alpha1.ThinLvSpec{thinLvSpec("thin-volume", v1alpha1.ThinLvSpecStateNameActive, 4096, false)},
			nil,
		)
		pool.Spec.ActiveOnNode = nodeB
		got := InterestedNodes(ctx, pool, []string{nodeA})
		if len(got) != 1 || got[0] != nodeA {
			t.Errorf("InterestedNodes() = %v, want [node-a]", got)
		}
	})

	// The clone-source match is exact ("thin-clone-<volume>"), not a
	// "clone-" substring: a user-chosen Volume name that merely
	// CONTAINS clone- (volume "x-clone-1" -> blob LV "thin-x-clone-1")
	// must not pin activation to the current owner while its LV is
	// active -- the old substring match did.
	t.Run("volume name containing clone- does not pin", func(t *testing.T) {
		t.Parallel()
		pool := poolWith(
			[]v1alpha1.ThinLvSpec{thinLvSpec("thin-x-clone-1", v1alpha1.ThinLvSpecStateNameActive, 4096, false)},
			nil,
		)
		pool.Spec.ActiveOnNode = nodeB
		got := InterestedNodes(ctx, pool, []string{nodeA, nodeB})
		if len(got) != 2 || got[0] != nodeA || got[1] != nodeB {
			t.Errorf("InterestedNodes() = %v, want the attach list unchanged", got)
		}
	})

	// ... while a genuine clone source still pins, even listed only
	// after clone-like names.
	t.Run("real clone source pins even next to clone-like names", func(t *testing.T) {
		t.Parallel()
		pool := poolWith(
			[]v1alpha1.ThinLvSpec{
				thinLvSpec("thin-x-clone-1", v1alpha1.ThinLvSpecStateNameInactive, 4096, false),
				thinLvSpec(VolumeToThinLvName("clone-pvc-9"), v1alpha1.ThinLvSpecStateNameActive, 4096, true),
			},
			nil,
		)
		pool.Spec.ActiveOnNode = nodeB
		got := InterestedNodes(ctx, pool, []string{nodeA, nodeB})
		if len(got) != 2 || got[0] != nodeB || got[1] != nodeA {
			t.Errorf("InterestedNodes() = %v, want [node-b node-a]", got)
		}
	})
}

// CreationOrExtensionPending is the
// node-facing half of thinPoolLvNeedsActivation. It must be true exactly
// for the work reconcileThinLvCreation can only do against an active
// pool (creation, extension) and false for everything the guarded
// deactivation path owns (state transitions to inactive, removals), so
// on-demand activation never fights the owner hand-off logic.
func TestCreationOrExtensionPending(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		pool *v1alpha1.ThinPoolLv
		want bool
	}{
		{
			name: "empty pool",
			pool: poolWith(nil, nil),
			want: false,
		},
		{
			name: "steady state inactive",
			pool: poolWith(
				[]v1alpha1.ThinLvSpec{thinLvSpec("thin-a", v1alpha1.ThinLvSpecStateNameInactive, 4096, false)},
				[]v1alpha1.ThinLvStatus{thinLvStatus("thin-a", v1alpha1.ThinLvStatusStateNameInactive, 4096)},
			),
			want: false,
		},
		{
			name: "new LV without status is pending creation",
			pool: poolWith(
				[]v1alpha1.ThinLvSpec{thinLvSpec("thin-a", v1alpha1.ThinLvSpecStateNameInactive, 4096, false)},
				nil,
			),
			want: true,
		},
		{
			name: "pending snapshot create alongside a quiet source",
			pool: poolWith(
				[]v1alpha1.ThinLvSpec{
					thinLvSpec("thin-src", v1alpha1.ThinLvSpecStateNameInactive, 4096, false),
					{
						Name:     "thin-snap",
						ReadOnly: true,
						Contents: v1alpha1.ThinLvContents{
							ContentsType: v1alpha1.ThinLvContentsTypeSnapshot,
							Snapshot:     &v1alpha1.ThinLvContentsSnapshot{SourceThinLvName: "thin-src"},
						},
						State: v1alpha1.ThinLvSpecState{Name: v1alpha1.ThinLvSpecStateNameInactive},
					},
				},
				[]v1alpha1.ThinLvStatus{thinLvStatus("thin-src", v1alpha1.ThinLvStatusStateNameInactive, 4096)},
			),
			want: true,
		},
		{
			name: "extension is pending work",
			pool: poolWith(
				[]v1alpha1.ThinLvSpec{thinLvSpec("thin-a", v1alpha1.ThinLvSpecStateNameInactive, 8192, false)},
				[]v1alpha1.ThinLvStatus{thinLvStatus("thin-a", v1alpha1.ThinLvStatusStateNameInactive, 4096)},
			),
			want: true,
		},
		{
			name: "read-only oversize is not an extension",
			pool: poolWith(
				[]v1alpha1.ThinLvSpec{thinLvSpec("thin-a", v1alpha1.ThinLvSpecStateNameInactive, 8192, true)},
				[]v1alpha1.ThinLvStatus{thinLvStatus("thin-a", v1alpha1.ThinLvStatusStateNameInactive, 4096)},
			),
			want: false,
		},
		{
			// Deactivation belongs to the drain-guarded branch of the node
			// reconciler; on-demand activation must not keep (or make) the
			// pool busy for it.
			name: "active-to-inactive transition is not creation work",
			pool: poolWith(
				[]v1alpha1.ThinLvSpec{thinLvSpec("thin-a", v1alpha1.ThinLvSpecStateNameInactive, 4096, false)},
				[]v1alpha1.ThinLvStatus{thinLvStatus("thin-a", v1alpha1.ThinLvStatusStateNameActive, 4096)},
			),
			want: false,
		},
		{
			name: "steady state active is not creation work",
			pool: poolWith(
				[]v1alpha1.ThinLvSpec{thinLvSpec("thin-a", v1alpha1.ThinLvSpecStateNameActive, 4096, false)},
				[]v1alpha1.ThinLvStatus{thinLvStatus("thin-a", v1alpha1.ThinLvStatusStateNameActive, 4096)},
			),
			want: false,
		},
		{
			// lvremove works against an inactive pool.
			name: "pending removal is not creation work",
			pool: poolWith(
				[]v1alpha1.ThinLvSpec{thinLvSpec("thin-a", v1alpha1.ThinLvSpecStateNameRemoved, 0, false)},
				[]v1alpha1.ThinLvStatus{thinLvStatus("thin-a", v1alpha1.ThinLvStatusStateNameInactive, 4096)},
			),
			want: false,
		},
		{
			// Removal requests have no status either, but they must not
			// read as creation.
			name: "removal request without status is not creation work",
			pool: poolWith(
				[]v1alpha1.ThinLvSpec{thinLvSpec("thin-a", v1alpha1.ThinLvSpecStateNameRemoved, 0, false)},
				nil,
			),
			want: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := CreationOrExtensionPending(tc.pool); got != tc.want {
				t.Errorf("CreationOrExtensionPending() = %v, want %v", got, tc.want)
			}
		})
	}
}
