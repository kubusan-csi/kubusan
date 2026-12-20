// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/manager/common/storageplan"
)

// The setup/grow executor of the storage wizard (issue #131, design
// points 4 and 5): pvcreate/vgcreate/vgextend for the devices the CR
// declares, run by the deterministically elected node (see the
// storageplan package) and gated on the Covered condition the cluster
// side computed.  The command set mirrors docs/1 Step 2 exactly:
// the driver's own Lvm wrapper injects use_lvmlockd, the per-VG
// --devicesfile scopes every call, and --metadatasize comes from the
// CR.  The one deviation is the first-VG bootstrap (issue #370): a
// never-created VG is opened with the quickstart's
// `vgcreate --shared <vg> <first-device>` (blank-device init +
// sanlock global lock start) instead of a pvcreate that could only
// fail on that not-yet-existing global lock; everything after it
// uses the regular pvcreate/vgextend verbs again.
// Everything else the old Runbook required per node - the
// devices file and the lockspace start - the existing
// vgimportdevices/LockspaceStarter passes already do, on every node,
// once the VG exists.
//
// Safety stack (outermost first): spec.enableSetup (API opt-in), the
// Covered condition (quorum gate, the cluster names the blockers),
// allowExistingContent per device (content gate), and the executor's
// own pre-flight check against the live device right before
// pvcreate (the status is at most one probe interval old; this is
// the authoritative look).

// setupCoveredStaleness bounds how old the node reports behind the
// Covered=True verdict may be while they authorize an action (the
// verdict itself is recomputed from fresh reports on every probe
// wave; see planGate): the cluster controller requeues every
// storageReconcileRequeue (60s), so reports older than 2*60s+30s mean
// the watching stopped and the verdict can no longer be trusted.
const setupCoveredStaleness = 150 * time.Second

// resolveDevicePath finds the /dev/disk/by-id symlink for a canonical
// storage id on this node.  udev spells one WWID as naa.<hex> and
// wwn-0x<hex>; serial-joined devices match by name.  The by-id path
// (not /dev/sdX) is deliberate: kernel device names differ across
// nodes and can be recycled; the by-id name is the same stable
// identity the CRD stores.
func (r *KubuSanStorageNodeReconciler) resolveDevicePath(wwid string) (string, error) {
	out, err := r.runHost("ls", "/dev/disk/by-id")
	if err != nil {
		return "", fmt.Errorf("listing /dev/disk/by-id: %w", err)
	}
	return pickByIDPath(strings.Fields(string(out.Stdout)), wwid)
}

// pickByIDPath is the pure half of resolveDevicePath (unit-testable):
// match naa.<canonical>, wwn-0x<canonical>, or an exact (case
// insensitive) link name, preferring the by-wwid spellings in that
// order.
func pickByIDPath(links []string, canonical string) (string, error) {
	lowered := map[string]string{}
	for _, l := range links {
		lowered[strings.ToLower(l)] = l
	}
	for _, want := range []string{"naa." + canonical, "wwn-0x" + canonical, canonical} {
		if got, ok := lowered[strings.ToLower(want)]; ok {
			return "/dev/disk/by-id/" + got, nil
		}
	}
	return "", fmt.Errorf("no /dev/disk/by-id entry for device id %q", canonical)
}

// deviceIsPV reports whether the device carries an LVM PV label and,
// if so, which volume group owns it ("" for a spare PV).  This is
// the executor's authoritative live check: a device that is already a
// PV of the managed VG is DONE (skip silently - replans after a crash
// must not re-pvcreate), a PV of a FOREIGN vg is a hard refusal, and
// anything else falls through to the content gate.
func (r *KubuSanStorageNodeReconciler) deviceIsPV(path string) (vg string, isPV bool, err error) {
	// The scan must NOT consult any devices file: this check's whole
	// subject is a device that is in no devices file yet (a raw LUN),
	// and hosts with use_devicesfile on answer the scoped query with
	// "Cannot use ...: device is not in devices file" - an error this
	// function has no clean answer for (issue #265, wedged grow on
	// ocp4bm).  Create verbs bypass the filter on their own; only the
	// label scan needs the unscoped seam.
	out, err := r.lvmUnscoped("pvs", "--noheadings", "--separator", "|", "-o", "vg_name", path)
	if err != nil {
		// "Failed to find physical volume" is the clean no-label answer.
		if strings.Contains(string(out.Stdout)+string(out.Stderr), "Failed to find physical volume") {
			return "", false, nil
		}
		return "", false, fmt.Errorf("pvs %s: %w", path, err)
	}
	line := strings.TrimSpace(strings.SplitN(strings.TrimSpace(string(out.Stdout)), "\n", 2)[0])
	if line == "" {
		return "", false, nil
	}
	if line == "unknown" { // no-vgsysid spare PV reports this
		return "", true, nil
	}
	return line, true, nil
}

// deviceHasContent is the pre-pvcreate content check: filesystem or
// partition table on the whole device.  An LVM2 PV label is NOT
// content here (deviceIsPV decides PV cases precisely).
func (r *KubuSanStorageNodeReconciler) deviceHasContent(path string) (bool, error) {
	out, err := r.runHost("lsblk", "-b", "-d", "-n", "-o", "FSTYPE,PTTYPE", path)
	if err != nil {
		return false, fmt.Errorf("lsblk %s: %w", path, err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out.Stdout)), "\n") {
		for _, field := range strings.Fields(line) {
			if field != "" && field != "LVM2_member" {
				return true, nil
			}
		}
	}
	return false, nil
}

// runSetupActions executes the planned actions in order and returns
// "" on success or a one-line failure description (which lands in
// status.nodes[].setupError and is quoted by the Setup condition).
// It aborts at the first failure: the next reconcile re-probes and
// re-plans, so a partial pass converges instead of compounding.
func (r *KubuSanStorageNodeReconciler) runSetupActions(ctx context.Context, cr *v1alpha1.KubuSanStorage, actions []storageplan.Action) string {
	logger := log.FromContext(ctx)
	vg := cr.Spec.VgName

	// Pre-flight (issue #491): a stale lockspace from an earlier
	// cluster/install on a re-used LUN poisons lvmlockd's global lock
	// the moment these verbs wipe the old VG header, and then EVERY
	// pvcreate/vgcreate/vgextend dies with "Global lock failed: error
	// -218" forever.  Clearing the ghosts before the first verb keeps
	// the poison from happening at all; verbs that hit it anyway heal
	// and retry through runSetupVerb.  Safety and bounding: see
	// stalelock.go.
	if cleared, blocked, _ := r.healStaleLockspaces(cr, logger, false); blocked != "" {
		logger.Info("stale-lockspace pre-flight: "+blocked, "vg", vg)
	} else if len(cleared) > 0 {
		logger.Info("stale-lockspace pre-flight cleared ghost lockspaces", "vgs", strings.Join(cleared, ","))
	}

	declared := storageplan.Declared(cr)
	paths := make(map[string]string, len(declared))
	pathFor := func(wwid string) (string, error) {
		if p, ok := paths[wwid]; ok {
			return p, nil
		}
		p, err := r.resolveDevicePath(wwid)
		if err != nil {
			return "", err
		}
		paths[wwid] = p
		return p, nil
	}

	for _, a := range actions {
		switch a.Kind {
		case storageplan.ActionPVCreate:
			path, err := pathFor(a.WWID)
			if err != nil {
				return fail(a, err)
			}
			ownVg, isPV, err := r.deviceIsPV(path)
			if err != nil {
				return fail(a, err)
			}
			if isPV && ownVg == vg {
				continue // already onboarded (crash-replan); nothing to do
			}
			if isPV && ownVg != vg {
				return fail(a, fmt.Errorf("device %s is a PV of foreign volume group %q (refusing; detach it out-of-band or declare a different device)", a.WWID, ownVg))
			}
			content, err := r.deviceHasContent(path)
			if err != nil {
				return fail(a, err)
			}
			if content && !a.Force {
				return fail(a, fmt.Errorf("device %s carries content but its spec entry lacks allowExistingContent", a.WWID))
			}
			args := []string{"pvcreate", devicesFileFlag, vg}
			if a.Force {
				args = append(args, "-ff", "-y")
			}
			args = append(args, path)
			if out, err := r.runSetupVerb(ctx, cr, args...); err != nil {
				return fail(a, fmt.Errorf("%s", commandLineOutput(out, err)))
			}
			logger.Info("storage setup: pvcreate done", "vg", vg, "wwid", a.WWID, "force", a.Force)

		case storageplan.ActionVGCreate:
			if a.Bootstrap {
				// First-VG bootstrap (issue #370), see the method.
				if msg := r.bootstrapVGCreate(ctx, cr, a, pathFor); msg != "" {
					return msg
				}
				continue
			}
			var devs []string
			for _, wwid := range declared {
				p, err := pathFor(wwid)
				if err != nil {
					return fail(a, err)
				}
				devs = append(devs, p)
			}
			if out, err := r.runSetupVerb(ctx, cr, slices.Concat(
				[]string{"vgcreate", devicesFileFlag, vg,
					"--metadatasize", fmt.Sprintf("%dM", cr.Spec.MetadataSize),
					"--shared", vg},
				devs)...); err != nil && !alreadyDone(out) {
				return fail(a, fmt.Errorf("%s", commandLineOutput(out, err)))
			}
			// Create this node's devices file now; the
			// LockspaceStarter's vgimportdevices pass does every
			// other node (KubuSanStorage is one of its VG sources).
			if out, err := r.importDevices(vg); err != nil {
				return fail(a, fmt.Errorf("vgimportdevices: %s", commandLineOutput(out, err)))
			}
			logger.Info("storage setup: vgcreate done", "vg", vg, "devices", len(devs))

		case storageplan.ActionVGExtend:
			path, err := pathFor(a.WWID)
			if err != nil {
				return fail(a, err)
			}
			if out, err := r.runSetupVerb(ctx, cr, "vgextend", devicesFileFlag, vg, vg, path); err != nil && !alreadyDone(out) {
				return fail(a, fmt.Errorf("%s", commandLineOutput(out, err)))
			}
			logger.Info("storage setup: vgextend done", "vg", vg, "wwid", a.WWID)
		}
	}
	return ""
}

// bootstrapVGCreate runs the first-VG bootstrap action of issue #370:
// the documented quickstart command - vgcreate --shared against the
// blank first declared device initializes the PV itself AND starts
// the sanlock global lock that every pvcreate under
// use_lvmlockd = 1 demands (the #370 lab evidence: "Global lock
// failed: check that global lockspace is started", exit 5, forever).
// The driver flags match the regular vgcreate exactly
// (--devicesfile scoping, --metadatasize from the CR, --shared; the
// Lvm wrapper injects use_lvmlockd and the device filters) - only
// against the single bootstrap device.
//
// The pvcreate content gate stays in front of it: a foreign PV is
// refused (even with allowExistingContent - the pvcreate semantics),
// foreign content without the release value is refused, and an
// unnoticed signature could never be wiped silently anyway -
// vgcreate has no --wipesignatures default override in play and
// without -y it asks "Wipe it?", which a non-interactive host run
// (commands.RunOnHost leaves stdin closed) answers as no.  With the
// release value the command carries -f -y, mirroring pvcreate's
// -ff -y as far as vgcreate's flag set goes.  A spare PV label from
// a failed earlier attempt (pvs answers no owning VG: ownVg "") is
// adopted directly - vgcreate needs no pvcreate first - and a
// device already belonging to the managed VG answers "already
// exists", which alreadyDone tolerates like the regular action.
func (r *KubuSanStorageNodeReconciler) bootstrapVGCreate(ctx context.Context, cr *v1alpha1.KubuSanStorage,
	a storageplan.Action, pathFor func(wwid string) (string, error)) string {
	vg := cr.Spec.VgName

	path, err := pathFor(a.WWID)
	if err != nil {
		return fail(a, err)
	}
	ownVg, isPV, err := r.deviceIsPV(path)
	if err != nil {
		return fail(a, err)
	}
	if isPV && ownVg != "" && ownVg != vg {
		return fail(a, fmt.Errorf("device %s is a PV of foreign volume group %q (refusing; detach it out-of-band or declare a different device)", a.WWID, ownVg))
	}
	content, err := r.deviceHasContent(path)
	if err != nil {
		return fail(a, err)
	}
	if content && !a.Force {
		return fail(a, fmt.Errorf("device %s carries content but its spec entry lacks allowExistingContent", a.WWID))
	}
	args := []string{"vgcreate", devicesFileFlag, vg,
		"--metadatasize", fmt.Sprintf("%dM", cr.Spec.MetadataSize),
		"--shared", vg}
	if a.Force {
		args = append(args, "-f", "-y")
	}
	args = append(args, path)
	if out, err := r.runSetupVerb(ctx, cr, args...); err != nil && !alreadyDone(out) {
		return fail(a, fmt.Errorf("%s", commandLineOutput(out, err)))
	}
	// Same devices-file follow-up as the regular vgcreate: this
	// node's file now, the LockspaceStarter's pass every other node.
	if out, err := r.importDevices(vg); err != nil {
		return fail(a, fmt.Errorf("vgimportdevices: %s", commandLineOutput(out, err)))
	}
	log.FromContext(ctx).Info("storage setup: bootstrap vgcreate done", "vg", vg, "wwid", a.WWID, "force", a.Force)
	return ""
}

// planGate decides whether this node may act at all: the cluster's
// Covered=True verdict must describe the CR's CURRENT spec generation
// and be fresh (it is the quorum decision, issue #131 design point 3 -
// without it setup is refused with the named reason the condition
// already carries).
//
// Generation tie (issue #309, KSA-06): a spec bump invalidates every
// verdict about the older spec.  Without this tie, appending a LUN
// could let an executor that already probed the new device run
// pvcreate/vgextend on the spec event while the coverage check for
// the new generation has never been computed (event-triggered node
// reconcile vs the cluster's 60 s requeue).  The cluster stamps both
// status.observedGeneration and each condition's observedGeneration
// from cr.Generation on every recompute, so requiring equality on
// both closes the gate from the bump until the fresh verdict lands.
// A Covered condition carried over from before the stamping upgrade
// has observedGeneration 0: like any older generation, it is stale.
//
// Freshness is measured on the REPORTS behind the verdict, not on the
// condition's LastTransitionTime: that timestamp only moves when the
// status FLIPS, so gating on it wedged setup ~150 s after the last
// flip even while coverage was steadily True - the opt-in flow
// (declare devices, review, enableSetup minutes later) is exactly the
// normal human flow, and the executor silently refused to act while
// the cluster reported Setup=Running (issue #263, wedged live on
// ocp4bm). The cluster recomputes Covered from fresh node reports on
// every probe wave, so the verdict is exactly as fresh as the
// reports: require every reporting node's observedAt to be within
// setupCoveredStaleness. If the cluster side ever stopped watching,
// the reports age out and the gate closes as intended.
func planGate(cr *v1alpha1.KubuSanStorage, now time.Time) bool {
	if cr.Status.ObservedGeneration != cr.Generation {
		return false
	}
	c := metaFind(cr.Status.Conditions, v1alpha1.StorageConditionCovered)
	if c == nil || c.Status != metav1.ConditionTrue {
		return false
	}
	if c.ObservedGeneration != cr.Generation {
		return false
	}
	if len(cr.Status.Nodes) == 0 {
		return false
	}
	for _, n := range cr.Status.Nodes {
		if now.Sub(n.ObservedAt.Time) > setupCoveredStaleness {
			return false
		}
	}
	return true
}

// actionsForMe is the node-side entry point: plan under the gate.
func actionsForMe(cr *v1alpha1.KubuSanStorage, me string, now time.Time) []storageplan.Action {
	if !planGate(cr, now) {
		return nil
	}
	return storageplan.Plan(cr, me, now)
}

// setupNeedsReprobe reports whether a pass changed host reality
// enough that the just-probed status entry (the probe ran BEFORE
// execution in the same reconcile) is stale.
func setupNeedsReprobe(actions []storageplan.Action) bool {
	return len(actions) > 0
}

func fail(a storageplan.Action, err error) string {
	return truncate1024(fmt.Sprintf("%s %s: %v", a.Kind, a.WWID, err))
}

// alreadyDone recognises lvm2's "you are not the first" answers.  The
// deterministic election makes concurrent executors unlikely, but two
// nodes may briefly plan from skewed status (lvmlockd serialises the
// metadata updates themselves); a VG/PV that exists by then IS the
// wanted end state, so the pass reports success and the replan stops
// retrying a command that can never newly succeed.
func alreadyDone(out commands.Output) bool {
	combined := strings.ToLower(string(out.Stdout) + " " + string(out.Stderr))
	return strings.Contains(combined, "already exists") ||
		strings.Contains(combined, "already included")
}

func commandLineOutput(out commands.Output, err error) string {
	clean := strings.TrimSpace(string(out.Stdout))
	if clean == "" {
		clean = strings.TrimSpace(string(out.Stderr))
	}
	if err != nil && clean == "" {
		clean = err.Error()
	}
	if err != nil && clean != err.Error() {
		clean = err.Error() + ": " + clean
	}
	return truncate1024(clean)
}

// metaFind finds a condition by type (tiny local helper so the setup
// file does not pull the meta package for one call).
func metaFind(conds []metav1.Condition, condType string) *metav1.Condition {
	for i := range conds {
		if conds[i].Type == condType {
			return &conds[i]
		}
	}
	return nil
}

// selfEntry finds this node's existing status entry (nil when absent)
// so the previous SetupError can be carried over.
func selfEntry(nodes []v1alpha1.NodeStorageState, name string) *v1alpha1.NodeStorageState {
	for i := range nodes {
		if nodes[i].Name == name {
			return &nodes[i]
		}
	}
	return nil
}

// fullyOnboarded reports whether this node's own fresh view already
// shows the VG plus every declared device as its PV - the condition
// under which a carried-over SetupError is cleared (the failure it
// describes demonstrably no longer applies).
func fullyOnboarded(cr *v1alpha1.KubuSanStorage, state v1alpha1.NodeStorageState) bool {
	if !state.VgVisible {
		return false
	}
	pvs := map[string]bool{}
	for _, id := range state.PVWWIDs {
		pvs[id] = true
	}
	for _, dev := range cr.Spec.Devices {
		if !pvs[dev.WWID] {
			return false
		}
	}
	return true
}
