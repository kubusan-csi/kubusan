// SPDX-License-Identifier: Apache-2.0

package cluster

// Terminal failure detection for Volume and Snapshot CRs (issue #316,
// assessment KSA-17).
//
// The CSI driver waits on these CRs, and a bare requeue error is
// invisible to that wait: every CreateVolume/CreateSnapshot RPC
// suffocated in its own timeout while the manager "knew" the request
// could never succeed.  A failure is therefore reported on the CR as
// VolumeConditionFailed / SnapshotConditionFailed (True, with the
// manager's message) when - and only when - it is DEFINITIVE:
//
//   - VolumeGroupMissing: the volume group is absent from a completed
//     device inventory.  "Completed" means the KubuSanStorage managing
//     that volume group reports Covered=True (every expected node
//     delivered a fresh report) and not one of those fresh reports
//     sees the volume group.  The whole fleet looked and nobody saw
//     it: only onboarding the volume group (docs/1) can change that,
//     never a retry.
//   - InvalidSpec (reported by the Volume reconciler itself): the spec
//     violates invariants no LVM action will ever accept.
//
// Everything else stays retryable WITHOUT a condition - deliberately
// so, as a Reason whitelist evaluated at the reporting sites:
//
//   - a transient API failure while reading the inventory returns the
//     error for the normal backoff-retry; reporting "missing" on an
//     uncertainty would make volumes blink red during an API blip;
//   - an incomplete inventory (no KubuSanStorage for the volume group
//     yet, no fresh reports yet, Covered False while nodes are still
//     rolling out or silent) means the fleet has not finished
//     looking: the verdict is unknown, not negative;
//   - every other reconcile error (node agent not arrived, lock
//     contention, quiesce backoff, ...) is transient by design.
//
// A condition once set is cleared as soon as the terminal cause is
// gone (a single False transition, then silence), so a recovered
// inventory resumes provisioning and the CSI waits stop aborting.

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/manager/common/storageplan"
)

// vgMissingVerdict inspects the device inventory reports aggregated on
// the KubuSanStorage CRs and explains why vgName cannot currently
// host anything - but only on a completed inventory, see the package
// comment.  It returns "" both when the volume group exists and when
// the inventory cannot answer (that is the retryable uncertainty
// case); a non-nil error is a transient failure to read the inventory
// and must be retried without any condition.
//
// now is taken as a parameter so tests freeze the freshness window.
func vgMissingVerdict(ctx context.Context, c client.Client, vgName string, now time.Time) (string, error) {
	var storages v1alpha1.KubuSanStorageList
	if err := c.List(ctx, &storages); err != nil {
		// API hiccup: nothing is known, so nothing is terminal.
		return "", err
	}

	for i := range storages.Items {
		storage := &storages.Items[i]
		if storage.Spec.VgName != vgName {
			continue
		}

		fresh := storageplan.Fresh(storage.Status.Nodes, now)
		if len(fresh) == 0 {
			// Inventory still empty for this volume group: nobody has
			// (freshly) looked, which is uncertainty, not absence.
			return "", nil
		}
		if !meta.IsStatusConditionTrue(storage.Status.Conditions, v1alpha1.StorageConditionCovered) {
			// Covered False: not every expected node reported fresh
			// (rollout, silent node, missing devices).  The fleet has
			// not finished looking - retry, keep the CR quiet.
			return "", nil
		}
		if storageplan.VGExists(fresh) {
			// At least one complete-report node sees the volume group.
			return "", nil
		}

		return fmt.Sprintf(
			"volume group %q does not exist on any node with a fresh storage report: KubuSanStorage %q reports every expected node fresh (Covered=True), yet no node sees the volume group; it must be created or onboarded (docs/1) before volumes can live in it",
			vgName, storage.Name), nil
	}

	// No KubuSanStorage manages this volume group.  Volumes may well
	// reference a volume group the operator manages outside the CR;
	// without an inventory there is no completed report to call the
	// volume group missing from, so this stays retryable.
	return "", nil
}
