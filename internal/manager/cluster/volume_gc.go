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

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

// Abandoned Volume CR reclamation (issue #39).
//
// external-provisioner names the volume it asks the driver to create after
// the PersistentVolume object it is about to write, so CreateVolume stores the
// CR under that name (pvc-<uuid>).  If the provisioner dies between the
// successful CreateVolume call and the PV create, nobody ever calls
// DeleteVolume: the retry provisions a fresh CR under a fresh UUID and the old
// CR survives in kubusan-system with neither a PV nor its source PVC.  Because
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
//     (and validate.SafeName) produce them; hashed "kubusan-pvc-…" names and
//     anything a human or test created are never touched;
//   - it carries the kubusan.io/claimRef annotation, i.e. the driver
//     knew which PVC it was provisioning for.  CRs from older drivers lack it
//     and stay;
//   - the annotated PVC does not exist.  Any API error other than NotFound
//     means "cannot tell", which means keep;
//   - no PV uses the CR as its CSI volumeHandle, and no PV is bound to the
//     annotated claim either (the latter covers a PVC recreated under the same
//     name with a different volume);
//   - the driver never saw a PV for the CR, i.e. it carries no
//     kubusan.io/pv-observed annotation (issue #39 follow-up): a
//     Retain-policy volume whose PV object was deleted - the documented way
//     to keep the asset for later reuse - must not be mistaken for leaked
//     provisioning storage.  See stampPvObserved; a CR that was never bound
//     keeps the reclaim behavior above.  Issue #308 (KSA-03) widened the
//     stamping trigger: EVERY Volume reconcile that observes a matching PV
//     records the annotation, not just a sweep pass that happens to look at
//     the right moment (see observePersistentVolumeForReconcile).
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
	// PvObserved is set when the CR carries the config.PvObservedAnnotation,
	// i.e. some earlier pass saw a PV using this CR as its volumeHandle.  The
	// PV object may be long gone (deleting it is how a Retain-policy volume is
	// kept for reuse), and that evidence outranks the reclaim: such a CR was
	// bound once, so it is not the residue of a failed provisioning.
	PvObserved bool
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
	case in.PvObserved:
		// Checked before the claim and PV lookups: the annotation is the one
		// piece of evidence that outlives both objects, so a CR carrying it
		// is never a candidate, whatever the API says about them now.
		return false, "a PersistentVolume was observed for this volume (" +
			config.PvObservedAnnotation + ")"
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

// stampPvObserved records on a Volume CR that this pass saw a PersistentVolume
// using it as their CSI volumeHandle, so the CR outlives that PV: with a
// Retain policy the PV object is what an operator deletes to keep the volume
// around for later reuse (or to bind it by hand), and afterwards nothing else
// distinguishes the CR from the leaked provisioning of issue #39.  The event is
// a Warning because the CR is now immortal by design: an operator who wants
// the storage back has to delete the Volume CR (which tears the LVs down like
// any other delete).
//
// Only a missing annotation is written, conflicts are tolerated (the next pass
// retries; while a PV exists nothing can delete the CR), and a failure here
// costs the durability of the evidence, never the CR of this pass.
// It reports whether the annotation was written, so a caller that continues to
// work from a pre-stamp copy of the CR (the Volume reconcile) can refresh it.
func stampPvObserved(
	ctx context.Context,
	c client.Client,
	recorder record.EventRecorder,
	name string,
	now time.Time,
	log logr.Logger,
) bool {
	fresh := &v1alpha1.Volume{}
	key := client.ObjectKey{Namespace: config.Namespace, Name: name}
	if err := c.Get(ctx, key, fresh); err != nil {
		log.Error(client.IgnoreNotFound(err), "abandoned CR sweep: could not read the Volume CR to record the PersistentVolume observation",
			"volume", name)
		return false
	}
	if fresh.Annotations[config.PvObservedAnnotation] != "" {
		return false // already retained
	}
	if fresh.Annotations == nil {
		fresh.Annotations = map[string]string{}
	}
	fresh.Annotations[config.PvObservedAnnotation] = now.Format(time.RFC3339)
	if err := c.Update(ctx, fresh); err != nil {
		log.Error(err, "abandoned CR sweep: recording the PersistentVolume observation failed; retrying next pass",
			"volume", name)
		return false
	}

	log.Error(fmt.Errorf("Volume CR %s is bound to a PersistentVolume now; it will be kept even after that PersistentVolume and its claim are deleted", name),
		"abandoned CR sweep: Volume CR is retained by PersistentVolume observation", "claim", parseClaimRef(fresh.Annotations))
	if recorder != nil {
		recorder.Eventf(fresh, corev1.EventTypeWarning, "RetainedByPvObservation",
			"Volume CR %s was observed bound to a PersistentVolume and is now exempt from abandoned-CR reclamation: "+
				"if its PersistentVolume object is deleted (the documented way to keep a Retain-policy volume for reuse), "+
				"its logical volumes are kept as well. Delete the Volume CR to release the storage",
			name)
	}
	return true
}

// observePersistentVolumeForReconcile is the issue #308 (KSA-03) widening of
// the stamping trigger: a PV that lives and dies between two throttled sweeps
// used to leave no trace, and the CR then looked exactly like the leaked
// provisioning of issue #39 - the reclamation deleted a Retain asset whose
// only crime was having a short-lived PV.  So EVERY Volume reconcile that can
// see the volume's PV records the observation, whatever triggered it; the
// window in which a PV can go unobserved shrinks to "no reconcile at all ran
// while the PV existed", which the sweep closes again the moment the PV
// outlives the gap.
//
// The lookup is deliberately cheap: only CRs the reclamation could ever judge
// (provisioner-shaped name plus claimRef annotation, issue #39) without the
// durable evidence yet cost a Get, and external-provisioner names the PV after
// the volumeHandle it sends, so the PV of a provisioned volume IS this CR's
// name.  A hand-written PV that carries the handle under a different name is
// invisible here and remains the sweep's full-list job (docs/1 "Keeping a
// Retain volume" tells operators to recreate it under the recorded handle).
// It reports whether the stamp was written, so the reconcile can refresh its
// copy of the CR before continuing to work on it.
func observePersistentVolumeForReconcile(
	ctx context.Context,
	c client.Client,
	recorder record.EventRecorder,
	volume *v1alpha1.Volume,
	now time.Time,
	log logr.Logger,
) bool {
	if c == nil ||
		!provisionedVolumeCrName.MatchString(volume.Name) ||
		parseClaimRef(volume.Annotations) == "" ||
		volume.Annotations[config.PvObservedAnnotation] != "" {
		return false
	}
	pv := &corev1.PersistentVolume{}
	if err := c.Get(ctx, client.ObjectKey{Name: volume.Name}, pv); err != nil {
		if !errors.IsNotFound(err) {
			log.Error(err, "volume reconcile: could not look for the volume's PersistentVolume",
				"volume", volume.Name)
		}
		return false
	}
	if pv.Spec.CSI == nil || pv.Spec.CSI.VolumeHandle != volume.Name {
		return false // a foreign PV under this name proves nothing
	}
	return stampPvObserved(ctx, c, recorder, volume.Name, now, log)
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
			PvObserved:    volume.Annotations[config.PvObservedAnnotation] != "",
		}

		// The CR's own past is worth recording while we are here: a PV whose
		// volumeHandle IS this CR proves the volume was bound at some point,
		// which is exactly the fact that cannot be reconstructed after the PV
		// object is deleted (see stampPvObserved).  Only that direct evidence
		// is stamped - pvs.claims is about the claim, and a PVC recreated
		// under an old name proves nothing about this CR.  CRs the sweep could
		// never reclaim (foreign names, no claimRef) are skipped, so a live
		// PV costs at most one annotation write per CR.
		if !in.PvObserved && pvs.handles[volume.Name] &&
			claim != "" && provisionedVolumeCrName.MatchString(volume.Name) {
			stampPvObserved(ctx, c, recorder, volume.Name, now, log)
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
		// Leaving the CR in place is the whole response: an aborted reclaim
		// stays silent (see the re-check tests), and the next pass sees the PV
		// in its own list and records the observation.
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
