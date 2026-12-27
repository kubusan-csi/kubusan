// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/common/storageplan"
)

// Stale-lockspace self-heal (issue #491).
//
// A LUN re-used from an earlier cluster/install can carry a GHOST
// lockspace: lvmlockd on the executor node still knows the old VG name
// (typically kept alive by the stale per-VG devices file
// /etc/lvm/devices/<old-vg> the old tooling left behind, which the
// lease keeper happily re-locks), while the setup run wipes the old VG
// header on that LUN.  The wiped VG is the sanlock GLOBAL lock's lease
// carrier, so from that moment EVERY global-lock operation - the
// pvcreates, the vgcreate, the vgextend - dies with
// "Global lock failed: error -218" and no retry of the same command
// can ever heal it (the upstream pattern RH#1271299/#1271291; live
// evidence 2026-12-17 on ocp4bm, operator v0.24.1).  This is distinct
// from issue #370 ("Global lock failed: check that global lockspace is
// started" - the bootstrap vgcreate answers that) and from issue #351
// (the RUNNING daemon holds a stale host_id - passHostIDEffective
// in hostsetup.go covers that, and a fresh install's empty daemon
// answers it vacuously).
//
// The self-heal runs from the setup executor: before the actions, and
// again when a verb answers with the -218/EINVAL class.  It lists the
// VGs lvmlockd reports registered ("lvmlockctl --info", the same
// two-namespace probe preflight's lockProbe uses) and clears only
// GHOSTS: a registered VG whose metadata reads definitively not-found
// ON THIS NODE and which no FRESH node report in the CR's status.nodes
// claims as owning a PV (for the managed VG's own name, additionally
// no fresh report may see the VG at all - it is being created and must
// not be torn down mid-flight).  The freshness evidence is exactly the
// host-seen signal the wizard is built on: the executor only acts at
// all under a Covered=True verdict computed from fresh reports of
// every node (planGate), so "no fresh report names it" is a real
// observation, not the silence of a dead cluster.  A lock that any
// live node sees is therefore NEVER cleared; the pass instead refuses
// (event StaleLockspaceRefused) and keeps waiting.
//
// The cure per ghost mirrors the lab remedy and is node-local by
// construction: lvmlockctl --drop <vg> for the daemon's registration,
// rm of the stale devices file (the ghost's food source - without it
// the lease keeper stops feeding the ghost too), and dmsetup remove of
// the leftover lease dm device under its ESCAPED name (lvm2 dm-escapes
// '-' to '--': VG "ghostsrc-vg" answers to "ghostsrc--vg-lvmlock").
// Every clear then RE-OBSERVES reality instead of trusting exit codes
// (live evidence 2026-12-20: the old "lvmlockctl --kill --force <vg>"
// spelling swallowed the name into --force's argument and answered 0
// while the daemon kept the lockspace registered - 13 "successful"
// clears, wedge forever): the daemon's dump must no longer name the VG
// and no candidate dm carrier may still exist, or the clear reports an
// error.  If the global lock is still poisoned after clearing every
// ghost (or a clear could not be verified), the pass escalates exactly
// once: a restart of the KubuSAN-managed lock stack (host-managed
// daemons are honoured, never signaled - the docs/1 posture, same as
// the #351 restart path).  Everything is bounded per pass - one
// pre-flight sweep, one clear attempt per ghost, one retry, one
// restart - and the reconcile loop (60 s) re-runs the same idempotent
// steps until reality converges; each step's trail is an event on the
// KubuSanStorage CR.

const (
	// Event reasons of the stale-lockspace self-heal, emitted on the
	// KubuSanStorage CR.
	// StaleLockspaceCleared (Normal) names each ghost that was removed;
	// StaleLockspaceRefused (Warning) is the distinct "not clearing -
	// this lock is live" verdict; StaleLockspaceClearFailed (Warning)
	// is a failing cure command; StaleLockspaceLockStackRestarted
	// (Normal) marks the single escalation to a lock-stack restart.
	EventReasonStaleLockspaceCleared          = "StaleLockspaceCleared"
	EventReasonStaleLockspaceRefused          = "StaleLockspaceRefused"
	EventReasonStaleLockspaceClearFailed      = "StaleLockspaceClearFailed"
	EventReasonStaleLockspaceLockStackRestart = "StaleLockspaceLockStackRestarted"

	// staleLockspaceDmSuffix is the lvm2 name suffix of the lease LV's
	// dm target ("lvmlockd reserves <vgname><suffix> for the lockspace"
	// - the ghost dm device the lab cure removed with dmsetup); the
	// device's real name is staleLockDmNames' dm-escaped spelling.
	staleLockspaceDmSuffix = "-lvmlock"

	// staleLockspaceQueryTimeout bounds the read-only lvmlockctl
	// queries; they answer from daemon memory in milliseconds (same
	// posture as sanlockStatusTimeout in hostid.go).
	staleLockspaceQueryTimeout = 10 * time.Second
)

// staleVGNamePattern pins what a parsed lockspace VG name must look
// like before it is ever interpolated into an rm path, a dmsetup name
// or an lvmlockctl argument (the name is COMMAND text on the hostile
// path between a daemon dump and a root exec; the CRD's DeviceVG.VgName
// pattern is the model).  It additionally excludes names starting with
// "-", which an argv parser would read as flags.
var staleVGNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._+_-]*$`)

// globalLockFailure reports whether a failed LVM verb answers with the
// poisoned-global-lock class of issue #491: lvm2's "Global lock failed"
// prefix (the -218/EINVAL and friends travel behind it: "Global lock
// failed: error -218") and sanlock's "invalid lockspace" from the same
// failure shape.  The #370 spelling ("check that global lockspace is
// started") matches "Global lock failed" too and is harmless here:
// healStaleLockspaces on a healthy node finds no ghost and the pass
// fails with its original error plus the diagnostic hint.
func globalLockFailure(out commands.Output) bool {
	combined := strings.ToLower(string(out.Stdout) + " " + string(out.Stderr) + " " + string(out.Combined))
	return strings.Contains(combined, "global lock failed") ||
		strings.Contains(combined, "error -218") ||
		strings.Contains(combined, "invalid lockspace")
}

// lockspaceDumpVGs lists the VG names an "lvmlockctl --info" dump
// reports as registered on this node.  The answer is one stanza per VG
// ("VG <name> lock_type=sanlock <uuid>", then "LS"/"LK" lines; the
// older one-line spelling "VG <name> lockspace lock_start <lm>" shares
// the prefix) - every "VG "-prefixed name counts, since even a VG
// without an LS line can hold the global lease.  Names that are not
// valid VG names (the GLOBAL bookkeeping line, or anything an old
// daemon spells oddly) are dropped: they are not ghosts we may clear.
func lockspaceDumpVGs(dump string) []string {
	seen := map[string]bool{}
	var names []string
	for _, line := range strings.Split(dump, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "VG" {
			continue
		}
		name := fields[1]
		if name == "GLOBAL" || !staleVGNamePattern.MatchString(name) || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names
}

// staleLockspaceHint is the actionable text the -218 failure carries
// into status.nodes[].setupError (and from there the Setup condition)
// when the automated heal cannot fix it: the diagnosis, the inspection
// command and the manual cure, per the issue's demand that a bare
// "error -218" never stands alone.
func staleLockspaceHint(extra string) string {
	msg := "stale sanlock lockspace from an earlier cluster/install is poisoning lvmlockd's global lock (issue #491): " +
		"inspect with 'oc -n " + config.Namespace + " exec ds/kubusan-lockd -c lockd -- lvmlockctl --info' and per affected node clear the ghost VG: " +
		"lvmlockctl --drop <vg> --stderr (in the lockd container; do NOT use --kill --force: that --force takes an argument and swallows the VG name), " +
		"rm /etc/lvm/devices/<vg>, dmsetup remove <vg with every '-' doubled>-lvmlock (lvm2 dm-escapes '-': test-vg1 -> test--vg1-lvmlock), " +
		"restart the kubusan-lockd pod, then re-check --info actually lost the name"
	if extra != "" {
		msg = extra + " (" + msg + ")"
	}
	return msg
}

// healStaleLockspaces sweeps this node's lvmlockd registrations and
// clears every ghost lockspace (see the file header).  It returns the
// names it cleared, a one-line verdict naming why it could not heal
// ("" when it healed or found nothing) and whether that verdict
// FORBADES clearing (a live or unreadable VG).  The distinction drives
// the escalation in healAndRetryVerb: a forbidden VG must never see a
// lock-stack restart (it would take that VG's lockspace down on this
// node too), while a clear that merely FAILED describes a real ghost
// the verbs could not remove - a fresh lock stack is exactly the next
// cure.  triggered distinguishes the two callers: on a verb's -218
// failure (triggered=true) the reasons NOT to clear (a live or
// only-unknown VG) are themselves worth the StaleLockspaceRefused
// Warning; during the pre-flight sweep they are routine (a healthy
// host with legacy shared VGs must not flood events) and stay silent.
// Clearing and clear failures always event, because both are rare and
// both decide whether setup proceeds.
func (r *KubuSanStorageNodeReconciler) healStaleLockspaces(
	cr *v1alpha1.KubuSanStorage, logger logr.Logger, triggered bool) (cleared []string, blocked string, forbidden bool) {
	if r.lockspaceDump == nil || r.vgReadGone == nil {
		// Unit-constructed reconciler without the host seams: no
		// verdict to invent (the nil-seam convention of the other
		// node helpers).
		return nil, "", false
	}
	dump, err := r.lockspaceDump()
	if err != nil {
		// An unreadable daemon forbids the restart escalation too:
		// whatever is registered here, we cannot tell ghosts from
		// live VGs, and a restart would drop every lockspace on
		// this node.
		return nil, fmt.Sprintf("could not list the lockspaces registered on node %s: %s", config.LocalNodeName, err), true
	}
	names := lockspaceDumpVGs(dump)
	if len(names) == 0 {
		return nil, "", false
	}

	// The freshness safety net (file header): every report inside the
	// planGate window that names the VG - as a PV owner, or (for the
	// managed name) as a visible VG - makes it LIVE, on any node.
	fresh := storageplan.Fresh(cr.Status.Nodes, time.Now())
	reportedAsPV := map[string][]string{}
	vgVisibleSomewhere := false
	for nodeName, entry := range fresh {
		if entry.VgVisible {
			vgVisibleSomewhere = true
		}
		for _, dv := range entry.DeviceVGs {
			reportedAsPV[dv.VgName] = append(reportedAsPV[dv.VgName], nodeName)
		}
	}

	for _, name := range names {
		gone, err := r.vgReadGone(name)
		if err != nil {
			// "Cannot tell" is never permission to destroy: refuse.
			blocked = fmt.Sprintf("lockspace %s is registered on node %s but its state could not be read (%s); not clearing it",
				name, config.LocalNodeName, err)
			forbidden = true
			if triggered {
				r.eventf(cr, corev1.EventTypeWarning, EventReasonStaleLockspaceRefused, "%s", blocked)
				lockdMetrics.recordStaleLockspaceRefusal()
			}
			continue
		}
		if !gone {
			// Readable on THIS node: a real VG (the managed one, or a
			// legacy shared one) - not ours to kill.  On a triggered
			// heal that verdict is the answer to "why did nothing
			// heal?", so name it.
			if triggered {
				blocked = fmt.Sprintf("the registered lockspace %s on node %s is a live volume group (readable here): not a stale ghost - not clearing it",
					name, config.LocalNodeName)
				r.eventf(cr, corev1.EventTypeWarning, EventReasonStaleLockspaceRefused, "%s", blocked)
				lockdMetrics.recordStaleLockspaceRefusal()
			}
			forbidden = true
			continue
		}
		if owners, live := reportedAsPV[name]; live && name != cr.Spec.VgName {
			blocked = fmt.Sprintf("lockspace %s is registered on node %s, whose scan cannot read it, but fresh reports from node(s) [%s] still see PVs of that volume group: it is a live foreign VG, not a stale ghost - not clearing it",
				name, config.LocalNodeName, strings.Join(owners, ", "))
			forbidden = true
			if triggered {
				r.eventf(cr, corev1.EventTypeWarning, EventReasonStaleLockspaceRefused, "%s", blocked)
				lockdMetrics.recordStaleLockspaceRefusal()
			}
			continue
		}
		if name == cr.Spec.VgName && vgVisibleSomewhere {
			// The managed VG exists somewhere right now (a concurrent
			// executor won, or this node's view is the one that
			// broke); killing its registration would fight reality.
			blocked = fmt.Sprintf("the managed VG %s is registered on node %s and at least one fresh node report still sees it; not clearing its lockspace",
				name, config.LocalNodeName)
			forbidden = true
			if triggered {
				r.eventf(cr, corev1.EventTypeWarning, EventReasonStaleLockspaceRefused, "%s", blocked)
				lockdMetrics.recordStaleLockspaceRefusal()
			}
			continue
		}

		// Ghost: gone here, unseen everywhere fresh.  Clear it.  A
		// failed (or unverifiable) clear is NOT a forbidden verdict:
		// this ghost is real, so healAndRetryVerb may escalate to the
		// lock-stack restart the incident proved to be the fallback.
		if r.clearStaleVG == nil {
			return cleared, blocked, forbidden
		}
		if err := r.clearStaleVG(name); err != nil {
			blocked = fmt.Sprintf("clearing the stale lockspace %s on node %s failed: %s", name, config.LocalNodeName, err)
			r.eventf(cr, corev1.EventTypeWarning, EventReasonStaleLockspaceClearFailed, "%s", blocked)
			lockdMetrics.recordStaleLockspaceClearFailure()
			logger.Error(err, "stale-lockspace clear failed; the next setup pass will retry it", "vg", name)
			continue
		}
		cleared = append(cleared, name)
		logger.Info("cleared a stale lockspace left by an earlier cluster/install", "vg", name)
		r.eventf(cr, corev1.EventTypeNormal, EventReasonStaleLockspaceCleared,
			"cleared the stale lockspace of ghost VG %s on node %s (lvmlockctl --drop, removed the stale /etc/lvm/devices/%s and the %s dm device, re-checked the daemon's dump): its dead lease carrier poisoned lvmlockd's global lock (issue #491)",
			name, config.LocalNodeName, name, strings.Join(staleLockDmNames(name), "/"))
		lockdMetrics.recordStaleLockspaceClear()
	}
	return cleared, blocked, forbidden
}

// runSetupVerb runs one setup mutation verb (pvcreate/vgcreate/
// vgextend) and heals the issue #491 failure shape instead of letting
// it wedge the wizard: on a -218-class answer, sweep-and-clear the
// ghost lockspaces, retry once, and if the daemon stays poisoned
// escalate once to a restart of the KubuSAN-managed lock stack.  Any
// other error (including lvm2's "already exists" answers the callers
// tolerate) passes through untouched.
func (r *KubuSanStorageNodeReconciler) runSetupVerb(ctx context.Context,
	cr *v1alpha1.KubuSanStorage, args ...string) (commands.Output, error) {
	out, err := r.lvm(args...)
	if err == nil || !globalLockFailure(out) {
		return out, err
	}
	return r.healAndRetryVerb(ctx, cr, args, out, err)
}

// healAndRetryVerb is the triggered half of the self-heal: one
// clear-sweep, one retry after clearing, one lock-stack restart, then
// a failure that carries the full manual cure (staleLockspaceHint).
// The restart escalation runs whenever the sweep found nothing that
// FORBADE clearing - the pre-flight may already have removed the
// ghosts, leaving a clean daemon that still refuses the global lock,
// and a fresh KubuSAN pair is exactly the lab cure for that.  A clear
// that FAILED (post-verification caught the daemon still holding the
// ghost, or the verb itself errored) escalates too - the incident's
// 13 lying "successful" clears proved that retrying the same verbs is
// not enough once a real ghost resists them.  Only a FORBIDDEN verdict
// (a live or unreadable VG we must not touch) never escalates:
// restarting the pair would take that VG's lockspace down on this node
// too.  Bounded by construction; the reconcile loop (60 s) is the
// retry loop, and every step is idempotent.
func (r *KubuSanStorageNodeReconciler) healAndRetryVerb(ctx context.Context,
	cr *v1alpha1.KubuSanStorage, args []string, out commands.Output, err error) (commands.Output, error) {
	logger := log.FromContext(ctx)
	cleared, blocked, forbidden := r.healStaleLockspaces(cr, logger, true)
	if len(cleared) > 0 {
		out, err = r.lvm(args...)
		if err == nil || !globalLockFailure(out) {
			return out, err
		}
	}
	if forbidden {
		return out, fmt.Errorf("%w; %s", err, staleLockspaceHint(blocked))
	}

	// The ghosts are gone (or a clear against them failed - either way
	// nothing here forbids the restart) and the daemon is STILL
	// refusing the global lock: its in-memory lease-carrier state
	// needs a fresh pair (the lab cure restarted the lockd pods for
	// exactly this).
	verdict := func(def string) string {
		if blocked != "" {
			return blocked
		}
		return def
	}
	if r.restartLocks == nil {
		return out, fmt.Errorf("%w; %s", err, staleLockspaceHint(verdict(
			"no stale lockspace is left to clear but the global lock still fails")))
	}
	restarted, restartErr := r.restartLocks()
	if restartErr != nil {
		return out, fmt.Errorf("%w; %s", err, staleLockspaceHint(verdict(fmt.Sprintf(
			"the global lock still fails and restarting the KubuSAN lock stack failed: %s", restartErr))))
	}
	if !restarted {
		return out, fmt.Errorf("%w; %s", err, staleLockspaceHint(
			"the global lock still fails and KubuSAN does not restart host-managed sanlock/lvmlockd - restart them to drop the poisoned lease state"))
	}
	r.eventf(cr, corev1.EventTypeNormal, EventReasonStaleLockspaceLockStackRestart,
		"the global lock still failed on node %s after the stale-lockspace sweep%s, so the KubuSAN lock stack was restarted; %s retries on the next setup pass (issue #491)",
		config.LocalNodeName, clearedPhrase(cleared), args[0])
	lockdMetrics.recordLockStackRestart(lockStackRestartStaleLockspace)
	if blocked != "" {
		// A clear that failed (post-verification residual): say so in
		// the failure too, so the operator sees WHICH ghost resisted.
		return out, fmt.Errorf("%w; swept stale lockspaces and restarted the KubuSAN lock stack on node %s, but %s; %s is retried automatically once the daemons are back (issue #491)",
			err, config.LocalNodeName, blocked, args[0])
	}
	return out, fmt.Errorf("%w; swept stale lockspaces and restarted the KubuSAN lock stack on node %s - %s is retried automatically once the daemons are back (issue #491)",
		err, config.LocalNodeName, args[0])
}

// clearedPhrase qualifies the restart event with what the sweep had
// removed by now (possibly nothing: the pre-flight may have done it).
func clearedPhrase(cleared []string) string {
	if len(cleared) == 0 {
		return ""
	}
	return fmt.Sprintf(" (removed [%s])", strings.Join(cleared, ", "))
}

// eventf emits on the given object with a nil-safe recorder, like the
// other node-side helpers.
func (r *KubuSanStorageNodeReconciler) eventf(obj client.Object, eventType, reason, messageFmt string, args ...interface{}) {
	if r.Recorder == nil || obj == nil {
		return
	}
	r.Recorder.Eventf(obj, eventType, reason, messageFmt, args...)
}

// lvmlockctlInfoDump reads the raw "lvmlockctl --info" answer of this
// node's lock daemon.  The two-namespace join is the established one
// (preflight.lockProbe, hostid.sanlockDaemonHostIDs): the file socket
// lives in the daemon's mount namespace, the dump answer travels over
// an ABSTRACT socket in its network namespace, and the lvmlockctl
// binary is only guaranteed inside the lockd container.  No daemon at
// all answers as the empty dump: nothing can be registered.
func lvmlockctlInfoDump() (string, error) {
	pid := findLockDaemonPID("lvmlockd")
	if pid == "" {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), staleLockspaceQueryTimeout)
	defer cancel()
	out, err := commands.RunInContainerContext(ctx,
		"nsenter", "--target", pid, "--mount", "--net", "lvmlockctl", "--info")
	if err != nil {
		return "", fmt.Errorf("could not query the lvmlockd daemon (pid %s) for its registered lockspaces: %w (%s)",
			pid, err, firstLineOf(string(out.Combined)))
	}
	return string(out.Stdout), nil
}

// vgReadGoneViaLvm answers whether the VG's metadata reads DEFINITIVELY
// absent on this node, through the driver's own --devicesfile lens.
// An empty successful report and lvm2's not-found answers (commands.
// VgNotFoundText) are "gone"; every other error is "unknown", which
// callers must never treat as permission to destroy.
func vgReadGoneViaLvm(vgName string) (bool, error) {
	out, err := commands.Lvm("vgs", "--devicesfile", vgName, vgName, "--noheadings", "-o", "vg_name")
	if err == nil {
		return strings.TrimSpace(string(out.Stdout)) == "", nil
	}
	if commands.VgNotFoundText(string(out.Combined)) {
		return true, nil
	}
	return false, fmt.Errorf("could not read VG %s: %w (%s)", vgName, err, truncateOneLine(string(out.Combined)))
}

// staleLockspaceVerifyDump is the post-clear re-probe of
// clearStaleGhostVG (see there why exit codes are no evidence).
// Package-level seam in the hostProcRoot/hostDeviceMajorMinor idiom,
// so a unit test can hand back the incident's answer: every clear
// command exited 0 and the daemon STILL lists the ghost.
var staleLockspaceVerifyDump = lvmlockctlInfoDump

// staleLockspaceCarrierGone answers whether a lease dm carrier is NOT
// (still) present, judged by dmsetup info's exit status: dmsetup exits
// 0 exactly for an existing device, "not found" and unmappable
// leftovers answer non-zero.  Seam for tests.
var staleLockspaceCarrierGone = func(dmName string) bool {
	_, err := commands.Dmsetup("info", dmName)
	return err != nil
}

// staleLockDmNames lists the device-mapper names the ghost's lease
// carrier can answer under: lvm2 dm-escapes '-' to '--' in device
// names (live evidence 2026-12-20: VG "ghostsrc-vg" -> carrier
// "ghostsrc--vg-lvmlock", incident VG "test-vg1" -> "test--vg1-lvmlock").
// The escaped spelling comes first - it is the real one for hyphenated
// names; the raw spelling follows as a harmless second attempt
// (identical for names without hyphens).
func staleLockDmNames(vgName string) []string {
	esc := strings.ReplaceAll(vgName, "-", "--") + staleLockspaceDmSuffix
	if raw := vgName + staleLockspaceDmSuffix; esc != raw {
		return []string{esc, raw}
	}
	return []string{esc}
}

// clearStaleGhostVG removes one ghost lockspace from this node: the
// daemon's registration (lvmlockctl --drop <vg> --stderr, the
// live-verified verb; the previous "--kill --force <vg>" spelling was
// a FALSE-SUCCESS no-op - that lvmlockctl's --force TAKES an argument
// (0|1), swallowed the VG name as its value, --kill got no operand,
// exit 0, lockspace registered; the "--kill <vg> --force 1" spelling
// answers with a usage error on the real daemon, so --drop alone
// carries the cure), the stale devices file that feeds it (without
// removing it the lease keeper would re-lock the ghost after the next
// lockd restart), and the leftover lease dm device under its ESCAPED
// name (staleLockDmNames).  All three are node-local; the sanlock
// bookkeeping of any OTHER node on any still-existing disk structure
// is untouched (the caller only clears VGs no live node sees).  An
// already-gone target on any of the three steps counts as success
// (idempotency across passes and daemon restarts).
//
// Exit codes alone are NOT evidence (live evidence 2026-12-20: the
// incident daemon kept the lockspace registered through 13
// "successful" clears, and the dmsetup idempotency swallowed the
// un-escaped name as "already gone"), so the clear ends by
// RE-OBSERVING reality: the daemon's own dump must no longer name the
// VG (staleLockspaceVerifyDump) and no candidate dm carrier may still
// exist (staleLockspaceCarrierGone).  A residual reports as an error,
// which lets healStaleLockspaces' bounded retry and the lock-stack
// restart escalation take over where the verbs lied.  Daemon warnings
// next to an otherwise-working --drop (e.g. "unrecognized config value
// global/lvmlockctl_kill_command") are likewise judged by this
// post-verification, not by the answer text.
func clearStaleGhostVG(vgName string) error {
	var errs []error
	if pid := findLockDaemonPID("lvmlockd"); pid != "" {
		ctx, cancel := context.WithTimeout(context.Background(), staleLockspaceQueryTimeout)
		defer cancel()
		out, err := commands.RunInContainerContext(ctx,
			"nsenter", "--target", pid, "--mount", "--net", "lvmlockctl", "--drop", vgName, "--stderr")
		combined := strings.ToLower(string(out.Combined))
		// "the VG is not even known any more" is the wanted end state.
		if err != nil && !commands.VgNotFoundText(combined) &&
			!strings.Contains(combined, "not recognized") && !strings.Contains(combined, "no such") &&
			!strings.Contains(combined, "not found") {
			errs = append(errs, fmt.Errorf("lvmlockctl --drop %s: %w (%s)", vgName, err, firstLineOf(string(out.Combined))))
		}
	}
	for _, dmName := range staleLockDmNames(vgName) {
		// The idempotent variant tolerates "No such device or address":
		// the lease device is usually already gone once the lockspace
		// stopped.
		if out, err := commands.DmsetupRemoveIdempotent(dmName); err != nil {
			errs = append(errs, fmt.Errorf("could not remove the ghost lease device %s: %w (%s)",
				dmName, err, firstLineOf(string(out.Combined))))
		}
	}
	// The devices file (the ghost's food source) goes last: purge
	// order drop -> dm remove -> devices file, so a lease keeper
	// cycling mid-cure can never observe "file gone, carrier to
	// re-lock" halfway through.
	if out, err := commands.RunOnHost("rm", "-f", "/etc/lvm/devices/"+vgName); err != nil {
		errs = append(errs, fmt.Errorf("could not remove the stale devices file /etc/lvm/devices/%s: %w (%s)",
			vgName, err, firstLineOf(string(out.Combined))))
	}
	// Post-verification: judge by reality, not by exit codes.
	dump, err := staleLockspaceVerifyDump()
	if err != nil {
		errs = append(errs, fmt.Errorf("could not re-check the registered lockspaces after clearing %s: %w", vgName, err))
	} else {
		for _, n := range lockspaceDumpVGs(dump) {
			if n == vgName {
				errs = append(errs, fmt.Errorf("lvmlockd still lists the lockspace %s after the clear commands answered success: the ghost is not gone", vgName))
				break
			}
		}
	}
	for _, dmName := range staleLockDmNames(vgName) {
		if !staleLockspaceCarrierGone(dmName) {
			errs = append(errs, fmt.Errorf("the ghost lease device %s is still present after the remove answered success", dmName))
		}
	}
	return errors.Join(errs...)
}
