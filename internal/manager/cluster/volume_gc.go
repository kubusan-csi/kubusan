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
//   - the durable evidence sequence of issue #308 (KSA-03) has run its
//     course: an earlier pass recorded the absence in the
//     kubusan.io/pv-gone-since annotation and that record is itself older
//     than volumeCrGcGracePeriod.  The first pass that finds everything gone
//     only records and reports (event AbandonedVolumeCrSuspected) - the
//     grace period runs from the moment the absence was first observed, not
//     from the CR's creation, because creation says nothing about a PV that
//     lived and died unseen.  A record that contradicts itself (unparseable
//     or future-dated) is ambiguous evidence: report-only, never a delete,
//     until an operator decides.
//   - the binding intent of issue #568 (DATA-01) is provable: the aged
//     pv-gone-since record says WHEN the absence was first observed, but a
//     PV that lived and died entirely inside an operator outage leaves no
//     such trace behind - it looks exactly like the leaked provisioning of
//     issue #39 except that a Retain asset's data is destroyed.  So the
//     delete additionally demands the kubusan.io/pv-observation chain: a
//     birth stamp from CreateVolume (the provisioner only creates the PV
//     AFTER CreateVolume returns) or an unbroken chain of seen stamps from
//     this very cluster-manager process, proving the CR was continuously
//     observed PV-less since birth.  A CR without provable intent - a
//     legacy CR predating the contract, a chain broken by an unobserved
//     manager gap, evidence that contradicts itself - is never deleted: the
//     pass reports (event AbandonedVolumeCrIntentUnproven) and an operator
//     decides (recreate the PV to keep, annotate "admin" to reclaim).
//   - nothing is staged or attached to it, and it is not already being
//     deleted.
//
// The pass piggybacks on the Volume reconcile (no new goroutines or timers),
// runs at most once per volumeCrGcInterval, and is best effort: failures are
// logged, never propagated into volume reconciliation.  As in the orphan
// sweep, absence of the claim and of the PV is re-checked immediately before
// the delete, and an uncertainty aborts the reclaim; the delete additionally
// carries UID and resourceVersion preconditions (issue #308) - the CR must
// still be exactly the object this pass judged, or nothing is deleted.  The
// scan itself is cheap (one Volume list, one PV list, one PVC get per
// candidate) and touches no LVM.

// volumeCrGcGracePeriod is how long a Volume CR must have existed before it
// can be considered abandoned.
var volumeCrGcGracePeriod = 15 * time.Minute

// volumeCrGcInterval throttles the abandoned-CR sweep.
var volumeCrGcInterval = 5 * time.Minute

// gcNow is the sweep's clock; tests replace it.
var gcNow = time.Now

// observationEpochStart is when this cluster-manager process began
// observing the API (issue #568, DATA-01).  A process is a continuous
// observer only within its own lifetime: while it runs, its reconciles and
// sweep passes keep the window in which a PV can go unobserved at the
// sub-sweep-interval size the pre-issue-#568 design already accepted (see
// observePersistentVolumeForReconcile).  A timestamp that predates this
// instant sits across a window nobody watched, and evidence anchored in
// that window proves nothing.  Tests replace it to simulate manager
// restarts.
var observationEpochStart = time.Now()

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

// reclaimVerdict is what the durable-evidence stage (issue #308, KSA-03)
// makes of an abandoned candidate.  Deleting on the strength of the single
// pass that happens to see claim and PV gone is the KSA-03 bug: a Retain
// asset whose PV lived and died between two sweeps looks exactly like the
// leaked provisioning of issue #39.  The decision therefore rests on a
// record of the absence that survives manager restarts and has aged past
// the grace period - the driver's durable reclaim intent, report-only until
// it has.
type reclaimVerdict int

const (
	// reclaimProceed: the CR carries a durable, sane absence record older
	// than the grace period; the delete may run under preconditions.
	reclaimProceed reclaimVerdict = iota
	// reclaimRecord: first pass that sees the CR abandoned.  Write the
	// record and report; do not delete on this pass.
	reclaimRecord
	// reclaimWait: the recorded absence has not aged past the grace period.
	reclaimWait
	// reclaimAmbiguous: the durable record contradicts itself (unparseable
	// or future-dated - a broken clock or an edit), so no grace period
	// anchored on it can be vouched for.  Report-only until an operator
	// decides.
	reclaimAmbiguous
)

// goneEvidenceInput is the pure decision input of the durable-evidence
// stage, taken from the CR's annotations at scan time.
type goneEvidenceInput struct {
	Raw         string    // config.PvGoneSinceAnnotation value; "" when absent
	Parsed      time.Time // parsed Raw; zero when unparseable
	Unparseable bool
	Now         time.Time
	GracePeriod time.Duration
}

// decideGoneEvidence is the pure durable-evidence predicate.
func decideGoneEvidence(in goneEvidenceInput) (reclaimVerdict, string) {
	switch {
	case in.Raw == "":
		return reclaimRecord, "PersistentVolume absence not durably recorded yet"
	case in.Unparseable:
		return reclaimAmbiguous, "unparseable " + config.PvGoneSinceAnnotation + " annotation"
	case in.Parsed.After(in.Now):
		return reclaimAmbiguous, config.PvGoneSinceAnnotation + " names a time in the future"
	case in.Now.Sub(in.Parsed) <= in.GracePeriod:
		return reclaimWait, fmt.Sprintf("PersistentVolume first seen absent less than the %s grace period ago", in.GracePeriod)
	}
	return reclaimProceed, ""
}

// parseGoneEvidence reads the durable absence record off a Volume CR's
// annotations.
func parseGoneEvidence(annotations map[string]string, now time.Time) goneEvidenceInput {
	in := goneEvidenceInput{
		Raw:         annotations[config.PvGoneSinceAnnotation],
		Now:         now,
		GracePeriod: volumeCrGcGracePeriod,
	}
	if in.Raw != "" {
		parsed, err := time.Parse(time.RFC3339, in.Raw)
		if err != nil {
			in.Unparseable = true
		} else {
			in.Parsed = parsed.UTC()
		}
	}
	return in
}

// observationKind classifies the persisted binding-intent value of issue
// #568 (DATA-01).
type observationKind int

const (
	// observationMissing: no kubusan.io/pv-observation at all.  CRs written
	// by drivers predating the contract are in this state; nothing proves
	// whether a Retain PV ever bound here, so the aged-absence delete is
	// forbidden until an operator acts.
	observationMissing observationKind = iota
	// observationBirth: the CreateVolume creation stamp - no PV existed when
	// the CR was created (the provisioner creates the PV only after
	// CreateVolume returns).  Provable only while the CR was born within the
	// current observer's lifetime (see decideObservationIntent).
	observationBirth
	// observationSeen: a cluster-manager observation confirmed "no PV" at
	// the stamped time and carried the chain forward within one process
	// lifetime.
	observationSeen
	// observationAdmin: the administrator explicitly asserts the volume is
	// genuinely abandoned - the documented way out of the conservative
	// branch.
	observationAdmin
	// observationCorrupt: a value that cannot be trusted (unknown shape,
	// unparseable or future-dated timestamp).
	observationCorrupt
)

// observationEvidence is the pure decision input of the issue #568
// binding-intent stage, taken from the CR's annotations at scan time.
type observationEvidence struct {
	Raw          string // config.PvObservationAnnotation value
	Kind         observationKind
	Parsed       time.Time // timestamp of a birth/ or seen/ value; zero otherwise
	Now          time.Time
	EpochStart   time.Time // this observer's lifetime boundary (observationEpochStart)
	CreationTime time.Time // the CR's own creation timestamp
}

// parseObservationEvidence reads the binding-intent record off a Volume CR's
// annotations.  Future-dated timestamps are classified corrupt right away:
// no grace can be vouched for on a stamp from the future (same rule as the
// absence record of issue #308).
func parseObservationEvidence(annotations map[string]string, creationTime, now time.Time) observationEvidence {
	in := observationEvidence{
		Raw:          annotations[config.PvObservationAnnotation],
		Now:          now,
		EpochStart:   observationEpochStart,
		CreationTime: creationTime,
	}
	switch {
	case in.Raw == "":
		in.Kind = observationMissing
	case in.Raw == config.PvObservationAdminValue:
		in.Kind = observationAdmin
	case strings.HasPrefix(in.Raw, config.PvObservationBirthPrefix):
		in.Parsed, in.Kind = parseObservationStamp(
			in.Raw[len(config.PvObservationBirthPrefix):], observationBirth, now)
	case strings.HasPrefix(in.Raw, config.PvObservationSeenPrefix):
		in.Parsed, in.Kind = parseObservationStamp(
			in.Raw[len(config.PvObservationSeenPrefix):], observationSeen, now)
	default:
		in.Kind = observationCorrupt
	}
	return in
}

func parseObservationStamp(raw string, kind observationKind, now time.Time) (time.Time, observationKind) {
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil || parsed.After(now) {
		return time.Time{}, observationCorrupt
	}
	return parsed.UTC(), kind
}

// decideObservationIntent is the pure issue #568 predicate: can this record
// prove the CR was NEVER bound to a PersistentVolume, i.e. that the aged
// absence record cannot be the trace of a Retain asset whose PV lived and
// died inside an operator outage?
//
//   - admin: the operator asserted abandonment explicitly.  That is the
//     documented way out of the conservative branch and honoured as such.
//   - birth: no PV can exist when CreateVolume creates the CR, so the birth
//     stamp proves "not bound yet" - but the claim that none bound SINCE
//     needs a continuous witness from birth to now, and only a manager
//     process that started observing at or before the CR's birth can be one.
//   - seen: a chain stamp counts only when it was written by THIS observer
//     (not before EpochStart).  Every write is conditional on a creditable
//     predecessor, so a valid seen stamp ends an unbroken chain of
//     PV-less observations inside one process lifetime - which is exactly
//     the reach of its watches.
//
// Everything else - missing (legacy CRs), corrupt, or a stamp across an
// unobserved manager gap - cannot distinguish a Retain PV that lived and
// died unseen from provisioning that never reached the PV, and therefore
// forbids the delete.
func decideObservationIntent(in observationEvidence) (bool, string) {
	switch in.Kind {
	case observationAdmin:
		return true, ""
	case observationBirth:
		switch {
		case in.CreationTime.IsZero():
			return false, "no creation timestamp to anchor the " + config.PvObservationAnnotation + " birth stamp"
		case in.CreationTime.Before(in.EpochStart):
			return false, config.PvObservationAnnotation + " birth stamp names a Volume CR older than this cluster-manager instance: a PersistentVolume could have lived and died across the unobserved gap"
		}
		return true, ""
	case observationSeen:
		if in.Parsed.Before(in.EpochStart) {
			return false, config.PvObservationAnnotation + " chain stamp predates this cluster-manager instance: the absence chain does not cover the unobserved gap"
		}
		return true, ""
	case observationCorrupt:
		return false, fmt.Sprintf("unrecognised, unparseable or future-dated %s value %q",
			config.PvObservationAnnotation, in.Raw)
	}
	return false, "no " + config.PvObservationAnnotation + " evidence: the CR predates the binding-intent contract or its intent was removed; a Retain PersistentVolume that lived and died entirely during an operator outage would be indistinguishable from abandoned provisioning"
}

// advancePvObservation advances the issue #568 absence chain of a Volume CR
// the abandoned-CR sweep has just judged PV-less and kept (absence recorded
// or grace awaited).  Only the sweep advances the chain - a reconcile-side
// stamp would rewrite pending provisioning CRs as fast as the resulting
// watch events arrive, and adds nothing: no delete decision exists outside
// a sweep pass anyway.
//
// The chain is never repaired by itself: a value that cannot be credited
// now - missing on a legacy CR, corrupt, or reaching across a manager gap -
// stays exactly as it is, because restarting it here would let the next
// sweep forget an outage, which is precisely the indistinguishable asset
// this issue forbids deleting.  A creditable value, and an administrator's
// admin assertion, move to "seen/now" under the current observer: that is
// the only stamp later delete decisions may trust.
//
// CRs retained by the pv-observed annotation are left alone (retention
// outranks the chain).  Like every stamp here, conflicts are tolerated -
// the next pass retries, and nothing deletes on lost evidence.
func advancePvObservation(
	ctx context.Context,
	c client.Client,
	name string,
	now time.Time,
	log logr.Logger,
) {
	fresh := &v1alpha1.Volume{}
	key := client.ObjectKey{Namespace: config.Namespace, Name: name}
	if err := c.Get(ctx, key, fresh); err != nil {
		log.Error(client.IgnoreNotFound(err), "abandoned CR sweep: could not read the Volume CR to advance its absence-observation chain",
			"volume", name)
		return
	}
	if fresh.Annotations[config.PvObservedAnnotation] != "" {
		return // retained; the chain proves nothing any more
	}
	in := parseObservationEvidence(fresh.Annotations, fresh.CreationTimestamp.Time, now)
	if provable, _ := decideObservationIntent(in); !provable {
		return // report-only until an operator acts; never auto-repair
	}
	next := config.PvObservationSeenPrefix + now.Format(time.RFC3339)
	if in.Raw == next {
		return // already carries the current stamp
	}
	if fresh.Annotations == nil {
		fresh.Annotations = map[string]string{}
	}
	fresh.Annotations[config.PvObservationAnnotation] = next
	if err := c.Update(ctx, fresh); err != nil {
		log.Error(err, "abandoned CR sweep: advancing the absence-observation chain failed; retrying next pass",
			"volume", name)
	}
}

// reportUnprovenBindingIntent handles a delete candidate whose absence
// record has aged but whose issue #568 binding intent cannot be proven:
// without an unbroken never-bound chain this CR could be a Retain volume
// whose PersistentVolume lived and died entirely inside an operator
// outage, and deleting it would destroy the kept backing data.  The sweep
// keeps its hands off and says so loudly - report-only until an operator
// decides: recreating the PV under the recorded handle keeps the volume
// permanently (the observation stamps it), and an
// kubusan.io/pv-observation=admin assertion re-arms the reclamation.
func reportUnprovenBindingIntent(
	recorder record.EventRecorder,
	volume *v1alpha1.Volume,
	claim, why string,
	log logr.Logger,
) {
	log.Error(fmt.Errorf("Volume CR %s looks abandoned but its binding intent cannot be proven: %s", volume.Name, why),
		"abandoned CR sweep: unproven binding intent; report-only", "claim", claim)
	if recorder != nil {
		recorder.Eventf(volume, corev1.EventTypeWarning, "AbandonedVolumeCrIntentUnproven",
			"Volume CR %s has neither its claim %s nor a PersistentVolume and the absence record has aged, but its %s binding intent cannot be proven: %s. "+
				"The sweep will not delete it - if its PersistentVolume was deleted to keep the data (Retain policy, docs/1 \"Keeping a Retain volume\"), recreate that PersistentVolume under the recorded volume handle now to keep the volume permanently; if the volume is genuinely abandoned, set the annotation %s=%s on the Volume CR to re-arm the reclamation",
			volume.Name, claim, config.PvObservationAnnotation, why,
			config.PvObservationAnnotation, config.PvObservationAdminValue)
	}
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
//
// It deliberately does NOT write anything when the PV is absent: absence is
// only worth recording where the reclamation will have to judge it (the
// sweep's record/wait passes, issue #568), and stamping from every reconcile
// would rewrite pending provisioning CRs as fast as the resulting watch
// events arrive.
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

// stampPvGoneSince records the RFC3339 time this pass FIRST observed the
// CR's PersistentVolume and claim to be absent (issue #308, KSA-03).  The
// pass that stamps never deletes: from here the grace period runs from the
// record instead of from the CR's creation, and the record is the driver's
// durable reclaim intent across manager restarts.  The Warning event gives
// the operator the documented off-ramp (recreate the PV under the recorded
// handle) before any delete can happen.  Like stampPvObserved only a
// missing record is written and conflicts are tolerated - the next pass
// retries.
func stampPvGoneSince(
	ctx context.Context,
	c client.Client,
	recorder record.EventRecorder,
	name, claim string,
	now time.Time,
	log logr.Logger,
) {
	fresh := &v1alpha1.Volume{}
	key := client.ObjectKey{Namespace: config.Namespace, Name: name}
	if err := c.Get(ctx, key, fresh); err != nil {
		log.Error(client.IgnoreNotFound(err), "abandoned CR sweep: could not read the Volume CR to record the first absence observation",
			"volume", name)
		return
	}
	if fresh.Annotations[config.PvGoneSinceAnnotation] != "" {
		return // a concurrent pass recorded it
	}
	if fresh.Annotations == nil {
		fresh.Annotations = map[string]string{}
	}
	fresh.Annotations[config.PvGoneSinceAnnotation] = now.Format(time.RFC3339)
	if err := c.Update(ctx, fresh); err != nil {
		log.Error(err, "abandoned CR sweep: recording the first absence observation failed; retrying next pass",
			"volume", name)
		return
	}

	log.Error(fmt.Errorf("Volume CR %s looks abandoned: claim %s and its PersistentVolume are both gone (first observed %s); it will not be reclaimed before %s after that unless its PersistentVolume or claim reappear",
		name, claim, now.Format(time.RFC3339), volumeCrGcGracePeriod),
		"abandoned CR sweep: abandoning Volume CR recorded; report-only this pass", "claim", claim)
	if recorder != nil {
		recorder.Eventf(fresh, corev1.EventTypeWarning, "AbandonedVolumeCrSuspected",
			"Volume CR %s has neither its claim %s nor a PersistentVolume; the driver recorded %s as the time it first saw the volume abandoned and will not reclaim it before that time plus %s. "+
				"If the volume's PersistentVolume was deleted to keep the data (Retain policy, docs/1 \"Keeping a Retain volume\"), recreate that PersistentVolume under the recorded volume handle now - that stops the reclamation permanently",
			name, claim, now.Format(time.RFC3339), volumeCrGcGracePeriod)
	}
}

// reportAmbiguousGoneEvidence handles a candidate whose durable record
// contradicts itself: with timestamps that cannot be trusted, no grace
// period anchored on them can be vouched for, so the sweep keeps its hands
// off and says so loudly - report-only until an operator decides (remove
// the annotation to restart the record from scratch, or recreate the PV to
// keep the volume).
func reportAmbiguousGoneEvidence(
	recorder record.EventRecorder,
	volume *v1alpha1.Volume,
	claim, why string,
	log logr.Logger,
) {
	log.Error(fmt.Errorf("Volume CR %s looks abandoned but its %s evidence is unusable: %s",
		volume.Name, config.PvGoneSinceAnnotation, why),
		"abandoned CR sweep: ambiguous evidence; report-only", "claim", claim)
	if recorder != nil {
		recorder.Eventf(volume, corev1.EventTypeWarning, "AbandonedVolumeCrAmbiguous",
			"Volume CR %s looks abandoned (claim %s and its PersistentVolume are gone), but its %s evidence is unusable: %s. "+
				"The sweep will not delete it; remove the annotation to record the absence from scratch, or recreate the PersistentVolume under the recorded volume handle to keep the volume (docs/1 \"Keeping a Retain volume\")",
			volume.Name, claim, config.PvGoneSinceAnnotation, why)
	}
}

// EventReasonAbandonedVolumeCrRecovered is the Normal event that closes
// the AbandonedVolumeCrSuspected story: the CR's PersistentVolume or
// claim came back, the stale absence record is cleared, and the
// reclamation window resets.
const EventReasonAbandonedVolumeCrRecovered = "AbandonedVolumeCrRecovered"

// clearPvGoneSince removes a stale absence record from a Volume CR whose
// evidence says the volume is live again (a PV uses it, it was retained by
// observation, or its claim came back): the record asserted a continuous
// absence, and keeping a false one would shorten a future reclaim window.
// Like the stamping, a failure only costs this pass - the next retries.
func clearPvGoneSince(ctx context.Context, c client.Client, recorder record.EventRecorder, name string, log logr.Logger) {
	fresh := &v1alpha1.Volume{}
	key := client.ObjectKey{Namespace: config.Namespace, Name: name}
	if err := c.Get(ctx, key, fresh); err != nil {
		log.Error(client.IgnoreNotFound(err), "abandoned CR sweep: could not read the Volume CR to clear its stale absence record",
			"volume", name)
		return
	}
	if _, present := fresh.Annotations[config.PvGoneSinceAnnotation]; !present {
		return
	}
	delete(fresh.Annotations, config.PvGoneSinceAnnotation)
	if err := c.Update(ctx, fresh); err != nil {
		log.Error(err, "abandoned CR sweep: clearing the stale absence record failed; retrying next pass",
			"volume", name)
		return
	}
	// Issue #484: the recovery half of the AbandonedVolumeCrSuspected
	// story, told on the CR: the absence the record asserted is over.
	if recorder != nil {
		recorder.Eventf(fresh, corev1.EventTypeNormal, EventReasonAbandonedVolumeCrRecovered,
			"Volume CR %s is bound or claimed again; its stale PersistentVolume-absent record is cleared and the abandoned-CR reclamation window is reset",
			name)
	}
	log.Info("abandoned CR sweep: cleared the stale PersistentVolume-absent record of a live Volume CR",
		"volume", name)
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

		// Issue #308: a durable absence record is only meaningful while the
		// volume actually looks abandoned.  The moment the evidence says it
		// is bound or claimed again the record is stale, and a later absence
		// must start its grace from scratch.
		if volume.Annotations[config.PvGoneSinceAnnotation] != "" &&
			(in.PvObserved || in.PvForHandle || in.ClaimExists) {
			clearPvGoneSince(ctx, c, recorder, volume.Name, log)
		}

		if !mayDelete {
			log.V(2).Info("abandoned CR sweep: keeping Volume CR",
				"volume", volume.Name, "why", why)
			continue
		}

		// Issue #308 (KSA-03): deletion must rest on a durable record, not
		// on the single pass that happens to see everything gone.  The first
		// pass that finds the CR abandoned only records WHEN the absence was
		// first observed - loudly, and report-only - and the grace period
		// runs from that record, not from the CR's creation, which says
		// nothing about a PV that lived and died unseen.  Evidence that
		// contradicts itself never deletes; an operator decides.
		switch verdict, evidenceWhy := decideGoneEvidence(parseGoneEvidence(volume.Annotations, now)); verdict {
		case reclaimRecord:
			// Issue #568: a pass that keeps an abandonment candidate is
			// itself an absence observation - advance the intent chain
			// while the record ages, and turn an administrator's admin
			// assertion into a fresh chain stamp.
			advancePvObservation(ctx, c, volume.Name, now, log)
			stampPvGoneSince(ctx, c, recorder, volume.Name, claim, now, log)
			continue
		case reclaimAmbiguous:
			reportAmbiguousGoneEvidence(recorder, volume, claim, evidenceWhy, log)
			continue
		case reclaimWait:
			advancePvObservation(ctx, c, volume.Name, now, log)
			log.V(2).Info("abandoned CR sweep: waiting out the gone-since grace period",
				"volume", volume.Name, "why", evidenceWhy)
			continue
		case reclaimProceed:
			// Issue #568 (DATA-01): the aged absence record proves only
			// SINCE WHEN the driver has been seeing claim and PV gone.  A
			// Retain PV that lived and died entirely inside an operator
			// outage produces exactly the same record as the leaked
			// provisioning of issue #39 - and deleting it destroys kept
			// data.  So the delete goes on only on top of a provable
			// never-bound observation chain; everything else is
			// report-only until an operator decides.  This pass writes
			// nothing, keeping the delete preconditions below exactly as
			// issue #308 established them.
			intent := parseObservationEvidence(volume.Annotations, volume.CreationTimestamp.Time, now)
			if provable, intentWhy := decideObservationIntent(intent); !provable {
				reportUnprovenBindingIntent(recorder, volume, claim, intentWhy, log)
				continue
			}
			// aged durable intent on a provable never-bound chain:
			// fall through to the pre-conditioned delete
		}

		if reclaimAbandonedVolumeCr(ctx, c, recorder, log, volume, claim) {
			reclaimed[volume.Name] = true
		}
	}
	return reclaimed
}

// reclaimAbandonedVolumeCr deletes one abandoned CR whose durable absence
// record has aged past the grace period.  The delete is the last act of the
// issue #308 sequence and carries preconditions at every step: a fresh read
// of the CR that must still be exactly what this pass judged (same UID, same
// resourceVersion - anything that wrote in between, an observation stamp or a
// rebind attempt, defers the verdict to the next pass), a re-check that no
// claim or PersistentVolume appeared, and UID plus resourceVersion
// preconditions on the delete itself, so a write landing between the last
// read and the delete aborts it with a conflict instead of being silently
// overwritten.
func reclaimAbandonedVolumeCr(
	ctx context.Context,
	c client.Client,
	recorder record.EventRecorder,
	log logr.Logger,
	volume *v1alpha1.Volume,
	claim string,
) bool {
	fresh := &v1alpha1.Volume{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(volume), fresh); err != nil {
		log.Error(client.IgnoreNotFound(err), "abandoned CR sweep: could not re-read the Volume CR before deletion; leaving the CR in place",
			"volume", volume.Name, "claim", claim)
		return false
	}
	if fresh.UID != volume.UID || fresh.ResourceVersion != volume.ResourceVersion {
		// Something wrote the CR since this pass listed it.  Healthy CRs are
		// written to constantly, so an aborted reclaim stays silent (see the
		// re-check tests) and the next pass re-judges from the changed CR.
		log.Info("abandoned CR sweep: the Volume CR changed since the scan; leaving the CR in place",
			"volume", volume.Name, "claim", claim)
		return false
	}
	if fresh.DeletionTimestamp != nil ||
		fresh.Annotations[config.PvObservedAnnotation] != "" ||
		len(fresh.Spec.AttachToNodes) > 0 ||
		len(fresh.Status.AttachedToNodes) > 0 {
		log.Info("abandoned CR sweep: the Volume CR became live since the scan; leaving the CR in place",
			"volume", volume.Name, "claim", claim)
		return false
	}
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

	// The evidence is as fresh as it gets here; the preconditions close the
	// window between this read and the delete itself.
	uid, rv := fresh.UID, fresh.ResourceVersion
	if err := c.Delete(ctx, fresh, &client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil {
		if !errors.IsNotFound(err) {
			// Includes the Conflict of a write that landed after the read:
			// the next pass re-judges from the changed CR.
			log.Error(err, "abandoned CR sweep: deleting the Volume CR failed",
				"volume", volume.Name, "claim", claim)
			return false
		}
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
