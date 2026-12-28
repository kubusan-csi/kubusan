// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

// admitCapacityFloor is the CreateVolume admission of issue #641: a
// thin pool approaching physical exhaustion enters a severe
// performance cliff *before* it is full (the fire-demo measured 3
// MiB/s degrade to 2 MiB/min between 99.3% and 99.7%), and the space
// every auto-extend needs to keep pools ahead of that cliff comes
// from the volume group's free extents.  Until now CreateVolume
// performed no VG-capacity check at all, so a cluster under pressure
// kept accepting new volumes until the kernel returned ENOSPC.
//
// The rule: reject (FailedPrecondition) when granting `capacity`
// would leave the group below the hybrid reserve floor (see
// config.ReserveFloorBytes: max of KUBUSAN_RESERVE_FLOOR_GB and
// KUBUSAN_RESERVE_PCT percent of the group; the rate term of the
// issue's formula is not wired yet).  Like the TopoLVM lvmd precedent
// this only stops *new* commitments - live writes are never blocked
// (explicit non-goal of the issue).
//
// The data source is the cluster-aggregated `KubuSanStorage` status
// (status.vg, distilled from the nodes' fresh `vgs` reports): the CSI
// controller runs with no node access and today learns nothing about
// VG capacity, so this CR is the one channel that carries a real
// vg_free reading to the admission point.  Every uncertainty fails
// OPEN - no CR for this VG, no aggregated vg status yet, or even a
// List failure only logs: the floor must never break provisioning on
// clusters where the metric path is absent (e.g. VGs no
// KubuSanStorage manages, or a driver upgrade whose operand RBAC
// predates the kubusanstorages read rule).
func (s *ControllerServer) admitCapacityFloor(ctx context.Context, vgName string, capacity int64) error {
	log := log.FromContext(ctx).WithValues("vgName", vgName)

	storages := &v1alpha1.KubuSanStorageList{}
	if err := s.client.List(ctx, storages); err != nil {
		log.Info("capacity floor admission: cannot list KubuSanStorage; failing open", "error", err)
		return nil
	}

	// More than one CR may name the same group (the API does not
	// forbid it); the group is one shared VG, so the smallest
	// reported free space is the honest reading to admit against.
	var free, total int64
	reported := false
	for i := range storages.Items {
		vg := storages.Items[i].Status.Vg
		if storages.Items[i].Spec.VgName != vgName || vg == nil || !vg.Exists || vg.SizeBytes <= 0 {
			continue
		}
		if !reported || vg.FreeBytes < free {
			free, total = vg.FreeBytes, vg.SizeBytes
		}
		reported = true
	}
	if !reported {
		log.V(1).Info("capacity floor admission: no KubuSanStorage reports the volume group; failing open")
		return nil
	}

	reserve := config.ReserveFloorBytes(total)
	if free-capacity >= reserve {
		return nil
	}
	return status.Errorf(codes.FailedPrecondition,
		"volume group %q has %d bytes free; granting %d bytes would leave %d bytes, below the reserve floor of %d bytes (max of KUBUSAN_RESERVE_FLOOR_GB and KUBUSAN_RESERVE_PCT of the group, issue #641) - free space is kept so thin-pool auto-extend can keep running; add capacity to the volume group (docs/1 Step 2) or retune the reserve",
		vgName, free, capacity, free-capacity, reserve)
}
