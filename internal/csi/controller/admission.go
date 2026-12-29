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
// would leave the group below the reserve floor (see
// config.ReserveFloorBytesWithForecast: the max of
// KUBUSAN_RESERVE_FLOOR_GB, KUBUSAN_RESERVE_PCT percent of the group
// and - issue #652, KUBUSAN_FORECAST_WINDOW - the fleet's observed
// write rate times the forecast window, which sees the cliff coming
// while the percent anchor can only watch it happen).  Like the
// TopoLVM lvmd precedent this only stops *new* commitments - live
// writes are never blocked (explicit non-goal of the issue).
//
// The data source is the cluster-aggregated `KubuSanStorage` status
// (status.vg, distilled from the nodes' fresh `vgs` reports and, for
// the rate, from their per-node diskstats observations): the CSI
// controller runs with no node access and today learns nothing about
// VG capacity, so this CR is the one channel that carries a real
// vg_free reading - and a real write pace - to the admission point.
// Every uncertainty fails OPEN - no CR for this VG, no aggregated vg
// status yet, no (or zero) reported write rate, or even a List
// failure only logs: the floor must never break provisioning on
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
	// The write rate is read as the max over the reporting CRs - the
	// aggregates should agree, and an honest ceiling keeps the
	// forecast honest when one CR's nodes are more fresh than
	// another's.
	var free, total, rate int64
	reported := false
	// Issue #663: the spec.tuning capacity terms ride the CR whose
	// volume group this is.  Where several CRs name the group, the
	// OLDEST wins the tuning (creationTimestamp, ties by name) - the
	// same precedence the operand tuning pass applies - while the
	// capacity readings keep their min-free/max-rate aggregation.
	var winner *v1alpha1.KubuSanStorage
	for i := range storages.Items {
		cr := &storages.Items[i]
		vg := cr.Status.Vg
		if cr.Spec.VgName != vgName || vg == nil || !vg.Exists || vg.SizeBytes <= 0 {
			continue
		}
		if !reported || vg.FreeBytes < free {
			free, total = vg.FreeBytes, vg.SizeBytes
		}
		if vg.WriteRateBytesPerSec > rate {
			rate = vg.WriteRateBytesPerSec
		}
		reported = true
		if winner == nil {
			winner = cr
		} else {
			ti, tj := winner.GetCreationTimestamp(), cr.GetCreationTimestamp()
			if tj.Before(&ti) || (ti.Equal(&tj) && cr.GetName() < winner.GetName()) {
				winner = cr
			}
		}
	}
	if !reported {
		log.V(1).Info("capacity floor admission: no KubuSanStorage reports the volume group; failing open")
		return nil
	}

	reserve := config.ReserveFloorBytesWithForecastOverrides(total, float64(rate), reserveOverridesOf(winner))
	if free-capacity >= reserve {
		return nil
	}
	return status.Errorf(codes.FailedPrecondition,
		"volume group %q has %d bytes free; granting %d bytes would leave %d bytes, below the reserve floor of %d bytes (max of the reserve terms - KubuSanStorage spec.tuning of %q where declared, else KUBUSAN_RESERVE_FLOOR_GB, KUBUSAN_RESERVE_PCT of the group, and KUBUSAN_FORECAST_WINDOW x the observed write rate %d bytes/s, issue #641/#652/#663) - free space is kept so thin-pool auto-extend can keep running; add capacity to the volume group (docs/1 Step 2) or retune the reserve",
		vgName, free, capacity, free-capacity, reserve, winner.GetName(), rate)
}

// reserveOverridesOf maps one wizard CR's spec.tuning capacity fields
// onto the reserve formula's overrides; a CR without the tuning
// section (or without a field) leaves that term to the env fallback.
func reserveOverridesOf(cr *v1alpha1.KubuSanStorage) config.ReserveOverrides {
	var o config.ReserveOverrides
	t := cr.Spec.Tuning
	if t == nil {
		return o
	}
	if t.ReserveFloorGB != nil {
		gib := float64(*t.ReserveFloorGB)
		o.ReserveFloorGB = &gib
	}
	if t.ReservePct != nil {
		pct := float64(*t.ReservePct)
		o.ReservePct = &pct
	}
	if t.ForecastWindow != nil {
		w := t.ForecastWindow.Duration
		o.ForecastWindow = &w
	}
	return o
}
