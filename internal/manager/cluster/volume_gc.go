// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"gitlab.com/kubesan/kubesan/api/v1alpha1"
	"gitlab.com/kubesan/kubesan/internal/common/config"
)

// Abandoned Volume CR reclamation (issue #39).
//
// external-provisioner names the volume it asks the driver to create after
// the PersistentVolume object it is about to write, so CreateVolume stores the
// CR under that name (pvc-<uuid>).  If the provisioner dies between the
// successful CreateVolume call and the PV create, nobody ever calls
// DeleteVolume: the retry provisions a fresh CR under a fresh UUID and the old
// CR survives in kubesan-system with neither a PV nor its source PVC.  Because
// the node-side orphan reclamation deliberately keeps every LV whose Volume CR
// exists (see internal/manager/node/orphan_reclaim.go), such a leaked CR pins
// its storage forever — the mini-lab saw the LVs of
// pvc-30429fac-…-72dc tagged for a claim that had been gone for days.
//
// Deleting the CR is enough to reclaim that storage: the normal deletion flow
// (cluster reconcileDeleting → ThinPoolLv teardown → finalizer release) then
// removes the LVs exactly like a provisioned delete would, and a CR that a
// Snapshot still pins with a finalizer merely parks with a deletion timestamp.
// The predicate is deliberately narrow; a CR is reclaimed only if ALL of:
//
//   - its name is a provisioner name, i.e. pvc-<uuid> as external-provisioner
//     (and validate.SafeName) produce them; hashed "kubesan-pvc-…" names and
//     anything a human or test created are never touched;
//   - it carries the kubesan.gitlab.io/claimRef annotation, i.e. the driver
//     knew which PVC it was provisioning for.  CRs from older drivers lack it
//     and stay;
//   - the annotated PVC does not exist.  Any API error other than NotFound
//     means "cannot tell", which means keep;
//   - no PV uses the CR as its CSI volumeHandle, and no PV is bound to the
//     annotated claim either (the latter covers a PVC recreated under the same
//     name with a different volume);
//   - it is older than volumeCrGcGracePeriod: a provisioning that is still
//     between CreateVolume and PV create must not be raced;
//   - nothing is staged or attached to it, and it is not already being
//     deleted.
//
// The pass piggybacks on the Volume reconcile (no new goroutines or timers),
// runs at most once per volumeCrGcInterval, and is best effort: failures are
// logged, never propagated into volume reconciliation.  As in the orphan
// sweep, absence of the claim and of the PV is re-checked immediately before
// the delete, and an uncertainty aborts the reclaim.  The scan itself is cheap
// (one Volume list, one PV list, one PVC get per candidate) and touches no
// LVM.

// volumeCrGcGracePeriod is how long a Volume CR must have existed before it
// can be considered abandoned.
var volumeCrGcGracePeriod = 15 * time.Minute

// volumeCrGcInterval throttles the abandoned-CR sweep.
var volumeCrGcInterval = 5 * time.Minute

// gcNow is the sweep's clock; tests replace it.
var gcNow = time.Now

// gcScanKey is the single throttle slot: one sweep covers all Volume CRs.
const gcScanKey = "volumes"

var lastVolumeCrGcScan sync.Map // gcScanKey -> time.Time

// provisionedVolumeCrName matches the names external-provisioner generates and
// validate.SafeName passes through unchanged.  Anything else (hashed CSI names,
// hand-written CRs, snapshot or clone names) is never reclaimed.
var provisionedVolumeCrName = regexp.MustCompile(
	`^pvc-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// abandonedInput is the pure decision input for one Volume CR.  All fields are
// observations taken at scan time.
type abandonedInput struct {
	Name          string
	ClaimRef      string // "ns/name" from the claimRef annotation, "" if absent or malformed
	CreationTime  time.Time
	Now           time.Time
	GracePeriod   time.Duration
	BeingDeleted  bool
	StagedNodes   int // len(spec.attachToNodes)
	AttachedNodes int // len(status.attachedToNodes)
	ClaimExists   bool
	// PvForHandle is set when any PV has .spec.csi.volumeHandle == Name.  The
	// owning driver is not checked: any PV using this CR is reason enough to
	// keep it.
	PvForHandle bool
	// PvForClaim is set when any PV claims the annotated PVC.
	PvForClaim bool
}

// decideAbandonedVolumeCr is the pure reclamation predicate.  It returns
// whether the CR may be deleted, and why not when it may not.
func decideAbandonedVolumeCr(in abandonedInput) (bool, string) {
	switch {
	case !provisionedVolumeCrName.MatchString(in.Name):
		return false, "name is not a provisioned pvc-<uuid> name"
	case in.ClaimRef == "":
		return false, "no " + config.ClaimRefAnnotation + " annotation"
	case in.BeingDeleted:
		return false, "already being deleted"
	case in.StagedNodes > 0:
		return false, "still staged on a node"
	case in.AttachedNodes > 0:
		return false, "still attached to a node"
	case in.CreationTime.IsZero():
		return false, "no creation timestamp"
	case in.Now.Sub(in.CreationTime) <= in.GracePeriod:
		return false, fmt.Sprintf("younger than the %s grace period", in.GracePeriod)
	case in.ClaimExists:
		return false, "claiming PVC still exists"
	case in.PvForHandle:
		return false, "a PersistentVolume uses this volume"
	case in.PvForClaim:
		return false, "a PersistentVolume is bound to the claiming PVC"
	}
	return true, ""
}

// parseClaimRef extracts the claiming PVC ("namespace/name") from a Volume CR,
// returning "" when the annotation is absent or malformed (which makes the CR
// off-limits for reclamation).
func parseClaimRef(annotations map[string]string) string {
	raw, present := annotations[config.ClaimRefAnnotation]
	if !present {
		return ""
	}
	namespace, name, found := strings.Cut(strings.TrimSpace(raw), "/")
	if !found || namespace == "" || name == "" || strings.Contains(name, "/") ||
		strings.ContainsAny(name, " \t\n") || strings.ContainsAny(namespace, " \t\n") {
		return ""
	}
	return namespace + "/" + name
}

// pvIndex is the cluster-side evidence a sweep needs from the PV objects:
// which CSI volume handles are in use and which claims are served.
type pvIndex struct {
	handles map[string]bool // .spec.csi.volumeHandle
	claims  map[string]bool // "ns/name" of .spec.claimRef
}

func loadPvIndex(ctx context.Context, c client.Client) (pvIndex, error) {
	pvList := &corev1.PersistentVolumeList{}
	if err := c.List(ctx, pvList); err != nil {
		return pvIndex{}, err
	}
	index := pvIndex{
		handles: make(map[string]bool, len(pvList.Items)),
		claims:  make(map[string]bool, len(pvList.Items)),
	}
	for i := range pvList.Items {
		pv := &pvList.Items[i]
		if pv.Spec.CSI != nil && pv.Spec.CSI.VolumeHandle != "" {
			index.handles[pv.Spec.CSI.VolumeHandle] = true
		}
		if ref := pv.Spec.ClaimRef; ref != nil && ref.Namespace != "" && ref.Name != "" {
			index.claims[ref.Namespace+"/"+ref.Name] = true
		}
	}
	return index, nil
}

// pvcExists reports whether the claim ("ns/name") exists.  Uncertainty (any
// API error other than NotFound) is returned as an error, and callers must
// treat it as "keep".
func pvcExists(ctx context.Context, c client.Client, claim string) (bool, error) {
	namespace, name, _ := strings.Cut(claim, "/")
	err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &corev1.PersistentVolumeClaim{})
	switch {
	case errors.IsNotFound(err):
		return false, nil
	case err != nil:
		return true, err
	}
	return true, nil
}

// scanAbandonedVolumeCrs runs one sweep over the Volume CRs of the driver
// namespace and returns the names it deleted.  Events ride on the reclaimed
// CR itself: like the orphan sweep's ThinPoolLv events, they then land in the
// namespace the driver has RBAC for.
func scanAbandonedVolumeCrs(ctx context.Context, c client.Client, recorder record.EventRecorder) map[string]bool {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	volumeList := &v1alpha1.VolumeList{}
	if err := c.List(ctx, volumeList, client.InNamespace(config.Namespace)); err != nil {
		log.Error(err, "abandoned CR sweep: could not list Volume CRs; skipping pass")
		return nil
	}
	pvs, err := loadPvIndex(ctx, c)
	if err != nil {
		log.Error(err, "abandoned CR sweep: could not list PersistentVolumes; skipping pass")
		return nil
	}

	now := gcNow()
	reclaimed := map[string]bool{}
	for i := range volumeList.Items {
		volume := &volumeList.Items[i]
		claim := parseClaimRef(volume.Annotations)
		in := abandonedInput{
			Name:          volume.Name,
			ClaimRef:      claim,
			CreationTime:  volume.CreationTimestamp.Time,
			Now:           now,
			GracePeriod:   volumeCrGcGracePeriod,
			BeingDeleted:  volume.DeletionTimestamp != nil,
			StagedNodes:   len(volume.Spec.AttachToNodes),
			AttachedNodes: len(volume.Status.AttachedToNodes),
			PvForHandle:   pvs.handles[volume.Name],
			PvForClaim:    pvs.claims[claim],
		}

		// Everything the two lists already answer is decided without another
		// API call: ClaimExists is the only missing observation, and it can
		// only ever turn a "reclaim" into a "keep", so a first pass that
		// assumes "gone" is a safe filter for who needs the PVC lookup.
		mayDelete, why := decideAbandonedVolumeCr(in)
		if mayDelete {
			exists, err := pvcExists(ctx, c, claim)
			if err != nil {
				// Uncertainty about the claim keeps the CR, exactly like an
				// existing one would.
				log.Error(err, "abandoned CR sweep: could not check the claiming PVC; keeping the CR",
					"volume", volume.Name, "claim", claim)
				in.ClaimExists = true
			} else {
				in.ClaimExists = exists
			}
			mayDelete, why = decideAbandonedVolumeCr(in)
		}
		if !mayDelete {
			log.V(2).Info("abandoned CR sweep: keeping Volume CR",
				"volume", volume.Name, "why", why)
			continue
		}

		if reclaimAbandonedVolumeCr(ctx, c, recorder, log, volume, claim) {
			reclaimed[volume.Name] = true
		}
	}
	return reclaimed
}

// reclaimAbandonedVolumeCr deletes one abandoned CR after re-checking, right
// before the delete, that nothing appeared that would make it live again.
func reclaimAbandonedVolumeCr(
	ctx context.Context,
	c client.Client,
	recorder record.EventRecorder,
	log logr.Logger,
	volume *v1alpha1.Volume,
	claim string,
) bool {
	if exists, err := pvcExists(ctx, c, claim); err != nil {
		log.Error(err, "abandoned CR sweep: could not re-check the claiming PVC; leaving the CR in place",
			"volume", volume.Name, "claim", claim)
		return false
	} else if exists {
		log.Info("abandoned CR sweep: claiming PVC reappeared before deletion; leaving the CR in place",
			"volume", volume.Name, "claim", claim)
		return false
	}
	if pvs, err := loadPvIndex(ctx, c); err != nil {
		log.Error(err, "abandoned CR sweep: could not re-check PersistentVolumes; leaving the CR in place",
			"volume", volume.Name)
		return false
	} else if pvs.handles[volume.Name] || pvs.claims[claim] {
		log.Info("abandoned CR sweep: a PersistentVolume appeared before deletion; leaving the CR in place",
			"volume", volume.Name, "claim", claim)
		return false
	}

	if err := c.Delete(ctx, volume); err != nil && !errors.IsNotFound(err) {
		log.Error(err, "abandoned CR sweep: deleting the Volume CR failed",
			"volume", volume.Name, "claim", claim)
		return false
	}

	log.Error(fmt.Errorf("Volume CR %s (created %s, claim %s) had no PersistentVolume and no PersistentVolumeClaim",
		volume.Name, volume.CreationTimestamp.Time.Format(time.RFC3339), claim),
		"abandoned CR sweep: AUTO-REPAIR removed abandoned Volume CR", "claim", claim)
	if recorder != nil {
		recorder.Eventf(volume, corev1.EventTypeWarning, "ReclaimedAbandonedVolumeCr",
			"reclaimed abandoned Volume CR %s (created %s): claiming PVC %s and its PersistentVolume are both gone "+
				"(the provisioner died after the driver acknowledged the volume and retried under a different name); "+
				"its logical volumes are being deleted",
			volume.Name, volume.CreationTimestamp.Time.Format(time.RFC3339), claim)
	}
	return true
}

// maybeSweepAbandonedVolumeCrs throttles scanAbandonedVolumeCrs to once per
// volumeCrGcInterval and must be called from the Volume reconciler.  It
// returns the reclaimed CR names, or nil when the pass was throttled.
func maybeSweepAbandonedVolumeCrs(ctx context.Context, c client.Client, recorder record.EventRecorder) map[string]bool {
	if c == nil {
		// No cluster-scoped client (tests that only exercise the volume flow,
		// or a reconciler assembled without one): the sweep cannot judge PVCs
		// and PVs, so it does not run at all.
		return nil
	}
	now := gcNow()
	if last, ok := lastVolumeCrGcScan.Load(gcScanKey); ok {
		if lastTime, ok := last.(time.Time); ok && now.Sub(lastTime) < volumeCrGcInterval {
			return nil
		}
	}
	lastVolumeCrGcScan.Store(gcScanKey, now)
	return scanAbandonedVolumeCrs(ctx, c, recorder)
}
