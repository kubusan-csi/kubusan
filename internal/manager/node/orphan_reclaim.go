// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
)

// Orphan LV reclamation (docs/4-power-failure-spike.md NF-14 / AC-S2).
//
// A hard crash between "lvcreate" and "PV persisted" leaves the LV(s) of an
// acknowledged-but-lost provisioning on disk (a thin pool pvc-<uuid> plus
// its thin-pvc-<uuid>, or a linear pvc-<uuid>) with no Volume CR behind
// them; the provisioner retries under a new UUID and the old storage leaks
// forever. The live mini-lab reproduced this deterministically (S2 FAIL on
// its no-orphans criterion), so the reality-sync pass does not merely
// report such LVs, it reclaims them under a deliberately narrow predicate:
//
//   - only in KubuSAN volume groups, known through the ThinPoolLv CRs the
//     node reconciler handles;
//   - only LVs with proof of KubuSAN ownership: the kubusan.io/managed
//     tag stamped on every lvcreate, or the legacy kubusan.io/binding=
//     tag. LVs with neither are only reported, never deleted (they may
//     predate the tag or belong to someone else);
//   - only LVs whose owning CR is absent, re-checked immediately before the
//     deletion, not just from the scan snapshot;
//   - boot-anchored age: the LV must predate this process's start. LVs
//     created while we run may belong to provisioning in flight;
//   - thin pools are only removed once they hold no kept LVs, and snapshots
//     inside a pool whose Volume CR exists are snapshot data, never orphans.
//
// The pass piggybacks on the ThinPoolLv node reconcile (no new goroutines
// or timers), runs at most once per orphanScanInterval per VG, and is best
// effort: failures are logged, never propagated into pool reconciliation.

// processStart anchors the age predicate: an LV older than this driver
// process cannot belong to a provisioning this process is running.
var processStart = time.Now()

// orphanScanInterval throttles the per-VG orphan scan. The first scan after
// process start runs on the first ThinPoolLv reconcile, well inside AC-S2's
// 180 s window (driver Ready ~40-55 s after boot in the lab).
var orphanScanInterval = 5 * time.Minute

var lastOrphanScan sync.Map // vgName -> time.Time

// orphanAction is the reclaim decision for one logical volume.
type orphanAction int

const (
	// orphanKeep: this LV is (or may be) legitimately used.
	orphanKeep orphanAction = iota
	// orphanReport: everything says orphan but there is no proof of
	// KubuSAN ownership; emit a Warning event, never delete.
	orphanReport
	// orphanReclaim: provably dead KubuSAN storage, delete it.
	orphanReclaim
)

func (a orphanAction) String() string {
	switch a {
	case orphanKeep:
		return "keep"
	case orphanReport:
		return "report"
	case orphanReclaim:
		return "reclaim"
	}
	return fmt.Sprintf("orphanAction(%d)", int(a))
}

// orphanInput is the pure decision input for one LV. All fields are
// observations taken at scan time.
type orphanInput struct {
	Lv           commands.LvmLvInfo
	VolumeCRs    map[string]bool // Volume CR names present when scanning
	SnapshotCRs  map[string]bool // Snapshot CR names present when scanning
	ProcessStart time.Time
}

// decideOrphanLv is the pure reclamation predicate.
func decideOrphanLv(in orphanInput) orphanAction {
	lv := in.Lv

	// Internal LVs (thin-pool metadata etc.) are never handled
	// individually; they disappear with their parent pool.
	if strings.Contains(lv.Role, "meta") {
		return orphanKeep
	}

	// Boot-anchored age: unknown creation time or an LV created after our
	// process started stays untouched (provisioning may be in flight).
	if lv.CreatedAt.IsZero() || !lv.CreatedAt.Before(in.ProcessStart) {
		return orphanKeep
	}

	// Resolve the owning CR name. Thin LVs are "thin-<owner>" (owner is a
	// Volume name "pvc-..." or a Snapshot name "snapshot-...") inside the
	// pool of the Volume they belong to; pool and linear LVs carry the
	// Volume name directly.
	owner := lv.Name
	if lv.IsThin() {
		if !strings.HasPrefix(lv.Name, "thin-") {
			// unexpected naming inside a pool; leave alone
			return orphanKeep
		}
		owner = strings.TrimPrefix(lv.Name, "thin-")
		if strings.HasPrefix(owner, "clone-") {
			// transient snapshot used for a volume clone: outside the
			// reclaimed name patterns; its lifetime is managed with
			// the clone's Volume (which must exist to be cloning).
			return orphanKeep
		}
	}

	// The owner CR still exists: in use (or being deleted with the CR as
	// the source of truth); never reclaim from underneath it.
	if in.VolumeCRs[owner] || in.SnapshotCRs[owner] {
		return orphanKeep
	}

	// A snapshot whose own Snapshot CR is gone but which lives inside a
	// pool whose Volume CR exists is snapshot data of a live volume (the
	// CR bookkeeping may simply not have caught up); keep it. The pool's
	// own deletion cleans it up later.
	if strings.HasPrefix(owner, "snapshot-") && lv.Pool != "" && in.VolumeCRs[lv.Pool] {
		return orphanKeep
	}

	// Only reclaim KubuSAN-managed name patterns.
	if !strings.HasPrefix(owner, "pvc-") && !strings.HasPrefix(owner, "snapshot-") {
		return orphanKeep
	}

	// Ownership proof: the managed tag (all LVs created by current
	// versions) or the legacy binding tag. Without proof: report only.
	if !hasKubusanOwnershipTag(lv.Tags) {
		return orphanReport
	}
	return orphanReclaim
}

// hasKubusanOwnershipTag reports LVM proof that this driver created the LV.
func hasKubusanOwnershipTag(tags []string) bool {
	for _, tag := range tags {
		if tag == commands.ManagedTag || strings.HasPrefix(tag, config.Domain+"/binding=") {
			return true
		}
	}
	return false
}

// Event reasons of the orphan scan (issue #484).  They ride the finding's
// state transition on the involved CR: FoundUnmanagedVolumeLv fires once per
// unmanaged LV, UnmanagedVolumeLvResolved fires once when the finding is gone
// (the LV was deleted, tagged, or adopted by a CR).
const (
	EventReasonFoundUnmanagedVolumeLv    = "FoundUnmanagedVolumeLv"
	EventReasonReclaimedOrphanLv         = "ReclaimedOrphanLv"
	EventReasonUnmanagedVolumeLvResolved = "UnmanagedVolumeLvResolved"
)

// reportedUnmanagedLvs remembers which report-only findings already got
// their Warning event (key: vgName + "/" + lvName), so the recurring scan
// tells each story once instead of every pass (issue #484).  A finding
// that disappears from consecutive scans gets its Normal resolution event
// and is forgotten; a driver restart simply re-reports everything, which is
// honest after a restart.
var reportedUnmanagedLvs sync.Map // vgName + "/" + lvName -> struct{}

// scanOrphanLvs runs one orphan pass over vgName. involved is the object
// that hosts the emitted events (the ThinPoolLv whose reconcile triggered
// the scan): events on the cluster-scoped Node object would land in a
// namespace the driver has no RBAC for, while ThinPoolLv events already have
// the proven namespaced pattern (autoextend's ThinPoolFull events).
func scanOrphanLvs(ctx context.Context, c client.Client, recorder record.EventRecorder, vgName string, involved client.Object) {
	log := log.FromContext(ctx).WithValues("vg", vgName, "nodeName", config.LocalNodeName)

	volumeCRs, snapshotCRs, err := listOwnedCrNames(ctx, c)
	if err != nil {
		log.Error(err, "orphan scan: could not list Volume/Snapshot CRs; skipping pass")
		return
	}

	lvs, err := commands.LvmListLVs(vgName)
	if err != nil {
		log.Error(err, "orphan scan: could not list logical volumes; skipping pass")
		return
	}

	actions := make([]orphanAction, len(lvs))
	for i, lv := range lvs {
		actions[i] = decideOrphanLv(orphanInput{
			Lv:           lv,
			VolumeCRs:    volumeCRs,
			SnapshotCRs:  snapshotCRs,
			ProcessStart: processStart,
		})
	}

	// A pool may only be reclaimed once nothing inside it survives the
	// scan: a kept snapshot proves the pool still holds data.
	for i, lv := range lvs {
		if actions[i] != orphanReclaim || !lv.IsThinPool() {
			continue
		}
		for j, child := range lvs {
			if j != i && child.Pool == lv.Name && actions[j] != orphanReclaim {
				actions[i] = orphanKeep
				log.Info("orphan scan: pool is otherwise orphaned but still holds an LV; keeping it",
					"pool", lv.Name, "heldLv", child.Name)
				break
			}
		}
	}

	// Reclaim order: thin LVs first, then linear LVs, pools last (an
	// lvremove of the pool also releases its metadata LV).
	for pass := 0; pass < 3; pass++ {
		for i, lv := range lvs {
			if actions[i] != orphanReclaim {
				continue
			}
			isPool := lv.IsThinPool()
			isThin := !isPool && lv.IsThin()
			if (pass == 0 && !isThin) || (pass == 1 && (isThin || isPool)) || (pass == 2 && !isPool) {
				continue
			}
			reclaimLv(ctx, c, recorder, log.WithValues("lv", lv.Name), vgName, lv, involved)
		}
	}

	// Report-only findings (no ownership proof): loud, but hands off -
	// once per finding (issue #484).  The recurring scan re-observes the
	// same unmanaged LV every interval; re-warning about it would be the
	// event flood this task exists to eliminate, and the aggregation
	// layer would fold the repeats into one line anyway.  A finding that
	// is gone in the next pass (deleted, tagged, or adopted by a CR)
	// gets its Normal resolution event.
	current := make(map[string]bool)
	for i, lv := range lvs {
		if actions[i] != orphanReport {
			continue
		}
		key := vgName + "/" + lv.Name
		current[key] = true
		if _, reported := reportedUnmanagedLvs.LoadOrStore(key, struct{}{}); reported {
			continue
		}
		log.Error(fmt.Errorf("LV %s (%d bytes) matches a KubuSAN volume name pattern but has no Volume CR and no ownership tag",
			lv.Name, lv.SizeBytes),
			"orphan scan: unmanaged volume LV left in place (report only)")
		if recorder != nil {
			recorder.Eventf(involved, corev1.EventTypeWarning, EventReasonFoundUnmanagedVolumeLv,
				"logical volume %s (%d bytes) in VG %s matches a KubuSAN volume name but has no Volume CR and no ownership tag; left in place",
				lv.Name, lv.SizeBytes, vgName)
		}
	}
	reportedUnmanagedLvs.Range(func(key, _ any) bool {
		name, ok := key.(string)
		if !ok || !strings.HasPrefix(name, vgName+"/") || current[name] {
			return true
		}
		reportedUnmanagedLvs.Delete(name)
		lvName := strings.TrimPrefix(name, vgName+"/")
		log.Info("orphan scan: a previously reported unmanaged volume LV is gone or adopted",
			"lv", lvName)
		if recorder != nil {
			recorder.Eventf(involved, corev1.EventTypeNormal, EventReasonUnmanagedVolumeLvResolved,
				"logical volume %s in VG %s is no longer reported as an unmanaged volume LV: it was deleted, tagged, or adopted by a CR",
				lvName, vgName)
		}
		return true
	})
}

func listOwnedCrNames(ctx context.Context, c client.Client) (volumeCRs map[string]bool, snapshotCRs map[string]bool, err error) {
	volumes := &v1alpha1.VolumeList{}
	if err := c.List(ctx, volumes, client.InNamespace(config.Namespace)); err != nil {
		return nil, nil, err
	}
	volumeCRs = make(map[string]bool, len(volumes.Items))
	for i := range volumes.Items {
		volumeCRs[volumes.Items[i].Name] = true
	}
	snapshots := &v1alpha1.SnapshotList{}
	if err := c.List(ctx, snapshots, client.InNamespace(config.Namespace)); err != nil {
		return nil, nil, err
	}
	snapshotCRs = make(map[string]bool, len(snapshots.Items))
	for i := range snapshots.Items {
		snapshotCRs[snapshots.Items[i].Name] = true
	}
	return volumeCRs, snapshotCRs, nil
}

// reclaimLv deletes one orphan LV, re-checking that its owner CR is still
// absent immediately before touching storage.
func reclaimLv(
	ctx context.Context,
	c client.Client,
	recorder record.EventRecorder,
	log logr.Logger,
	vgName string,
	lv commands.LvmLvInfo,
	involved client.Object,
) {
	owner := lv.Name
	if lv.IsThin() {
		owner = strings.TrimPrefix(lv.Name, "thin-")
	}
	if present, err := crPresent(ctx, c, owner); err != nil {
		log.Error(err, "orphan reclaim: could not re-check the owning CR; leaving the LV in place")
		return
	} else if present {
		log.Info("orphan reclaim: owning CR reappeared before deletion; leaving the LV in place")
		return
	}

	// Deactivate first (best effort: the LV may be inactive, or already
	// gone, and an auto-activated pool must not block its own removal);
	// then remove idempotently — "already gone" is success, mirroring the
	// blob manager's delete logic.
	if _, err := commands.Lvm("lvchange",
		"--devicesfile", vgName, "--activate", "n", vgName+"/"+lv.Name); err != nil &&
		!lvmLvGone(err, nil) {
		log.Error(err, "orphan reclaim: deactivation failed", "vg", vgName)
		// continue: lvremove below still decides with full information
	}
	if _, err := commands.LvmLvRemoveIdempotent("--devicesfile", vgName, vgName+"/"+lv.Name); err != nil {
		log.Error(err, "orphan reclaim: lvremove failed", "vg", vgName)
		return
	}

	log.Error(fmt.Errorf("logical volume %s (%d bytes, created %s) had no Volume CR and no PV",
		lv.Name, lv.SizeBytes, lv.CreatedAt.Format(time.RFC3339)),
		"orphan reclaim: AUTO-REPAIR removed orphan logical volume", "vg", vgName)
	if recorder != nil {
		recorder.Eventf(involved, corev1.EventTypeWarning, EventReasonReclaimedOrphanLv,
			"reclaimed orphan logical volume %s (%d bytes, created %s) from VG %s: no Volume CR and no PV (crash between lvcreate and PV persistence)",
			lv.Name, lv.SizeBytes, lv.CreatedAt.Format(time.RFC3339), vgName)
	}
}

// crPresent re-checks, right before a reclaim, whether the owning CR has
// appeared since the scan. Uncertainty (API errors) counts as present: we
// never delete storage we are not sure about.
func crPresent(ctx context.Context, c client.Client, owner string) (bool, error) {
	namespaced := types.NamespacedName{Name: owner, Namespace: config.Namespace}
	var err error
	if strings.HasPrefix(owner, "snapshot-") {
		err = c.Get(ctx, namespaced, &v1alpha1.Snapshot{})
	} else {
		err = c.Get(ctx, namespaced, &v1alpha1.Volume{})
	}
	if errors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	return true, nil
}

// maybeScanOrphans throttles scanOrphanLvs to once per orphanScanInterval
// per VG and must be called from the ThinPoolLv node reconciler.
func maybeScanOrphans(ctx context.Context, c client.Client, recorder record.EventRecorder, vgName string, involved client.Object) {
	now := time.Now()
	if last, ok := lastOrphanScan.Load(vgName); ok {
		if lastTime, ok := last.(time.Time); ok && now.Sub(lastTime) < orphanScanInterval {
			return
		}
	}
	lastOrphanScan.Store(vgName, now)
	scanOrphanLvs(ctx, c, recorder, vgName, involved)
}
