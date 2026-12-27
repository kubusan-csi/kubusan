// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	k8serror "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/internal/common/config"
)

// Lockd-pod re-registration escalation (issue #637, #351 family).
//
// A host_id re-key of a LIVE node (a kubusan-host-ids entry edited
// while the lock daemons run) leaves the running sanlock daemon
// renewing leases under the OLD id while the operator drives the NEW
// reservation - the #351 mismatch the HostProvisioner already names
// and fights with lock-stack restarts.  The #637 field finding is
// that the restart alone does not always clear it: the daemon keeps
// holding its lockspace registrations (and with them every lease
// renewal) under the foreign id, and the mismatch stands until that
// id's lease finally dies out or a lockd pod restart re-registers the
// host cleanly.
//
// The escalation therefore finishes what the restart started, in
// Kubernetes' own hands: the node manager deletes THIS node's
// kubusan-lockd pod.  The DaemonSet recreates it within seconds; the
// fresh supervisor starts a fresh pair with no registrations, the
// lease keeper's vgchange --lock-start (which reads the host's
// lvmlocal.conf through nsenter like every other lvm verb) registers
// the RESERVED id, and the keeper re-takes the leases of the still-
// active LVs under it.  Nothing waits for the lease timeout any more.
//
// The safety invariant (docs/14 invariant 2, "No lease violence")
// bounds every part of this to the own node: only the pod whose
// spec.nodeName IS this node is ever deleted, and only the pod the
// kubusan-lockd DaemonSet owns.  Leases attributed to FOREIGN nodes
// are never touched from here - if a shuffle hit a foreign live
// node, that node's own provisioner runs exactly this self-heal for
// its own pod (an admin edit of another node's reservation is an
// operator error AT that node; there is no cross-node cure and this
// code does not pretend there is one).
//
// The evidence channel is sanlock's own daemon query, not the
// lvmlockctl dump: the field's lvm2 (live-verified on OCP 5.0.5,
// issue #637) prints per-VG stanzas ("VG <vg> lock_type=sanlock",
// LS/LK lines) but NO per-lease "Owner <name> host_id <n>" lines, so
// "sanlock client status"'s per-lockspace host_id (sanlockDaemonHostIDs,
// the #351 channel) IS the lease truth - it is exactly the id live
// renewals are written under.  A stale registration that stands
// UNCHANGED across a restart that ACTED is therefore the daemon
// refusing to give the foreign id up - the phantom, and the fastest
// escalation trigger there is.
//
// Escalation stays deliberately rare and bounded:
//
//   - it requires the KubuSAN-managed pair (a restart that ACTED -
//     host-managed stacks are honoured, never fought, docs/1),
//   - evidence the restart is not converging: the same stale
//     registrations standing across an acted restart (trigger
//     "stale-registration", fires at the earliest re-check ~30 s in),
//     or a plain streak of acted restarts crossed with the mismatch
//     still standing (trigger "restart-streak", ~90 s in) for a
//     daemon whose registrations move around without ever agreeing,
//   - its own backoff, and a restraint window that refuses to delete
//     a lockd pod younger than lockdPodMinAge - a just-recreated
//     replacement is re-registering RIGHT NOW, killing it would undo
//     the escalation.
//
// RBAC: the node SA gains exactly `pods delete` in the install
// namespace (marker below, flows into the generated kubusan-manager-
// role Role that node-controller-manager binds).  RBAC cannot scope a
// delete by node, so the own-node and lockd-label bounds live here in
// code, checked against the API object, not the cache's assumption.

const (
	// EventReasonHostIDLockdPodDeleted marks each escalation: this
	// node's lockd pod was deleted to force re-registration under the
	// reserved host_id (issue #637).  Warning like the mismatch it
	// heals; bounded by lockdPodDeleteBackoff, so it cannot flood.
	EventReasonHostIDLockdPodDeleted = "HostIDLockdPodDeleted"

	// lockdComponentLabel/Value mirror the kubusan-lockd DaemonSet's
	// selector (deploy/kubernetes/manager/lockd.yaml:
	// app.kubernetes.io/component=lockd).  A constant pair, not a
	// package-wide label set: this matcher identifies THE lockd pods,
	// nothing else.
	lockdComponentLabel = "app.kubernetes.io/component"
	lockdComponentValue = "lockd"

	// hostIDForceLockdAfterRestarts is how many stack restarts that
	// ACTED (reported restarted=true) may pass with the mismatch
	// still standing before the provisioner escalates to deleting the
	// lockd pod, for a daemon whose stale registrations keep CHANGING
	// (a daemon that merely re-registers late re-keys under the
	// changed signature and stays inside the #351 ladder; one that
	// flaps between wrong ids never converges and reaches this rung).
	// One restart is #351's cure and stays untouched; the second is
	// the courtesy of a slow re-registration.  At the 30 s pass
	// cadence this lands roughly 90 s into a non-converging mismatch
	// - far inside the 15 m KubuSanHostIDMismatch alert window.
	hostIDForceLockdAfterRestarts = 2

	// lockdPodDeleteBackoff bounds repeat escalations against a
	// mismatch that survives even a pod delete (a VG whose on-disk
	// lease area still carries the old id - the re-key discipline of
	// hostid.go's header, which no amount of restarting fixes).  Four
	// minutes: pod recreation plus the keeper's lock-start plus a
	// verification pass needs ~1-2, and hammering the DaemonSet of a
	// node whose storage keeps failing is exactly what the #491 sweep
	// posture refuses to do.
	lockdPodDeleteBackoff = 4 * time.Minute

	// lockdPodMinAge is the restraint floor: a lockd pod younger than
	// this is NOT deleted - the DaemonSet may literally be re-running
	// the re-registration this escalation asked for, and killing its
	// container mid-lock-start would only extend the unguarded window.
	// It also absorbs kubelet- and image-level restarts that are
	// already converging the situation on their own.
	lockdPodMinAge = 90 * time.Second
)

// staleSignature renders the mismatching registrations of one pass
// (the #351 "stale" verdict, "<lockspace>=<id>" entries) into a
// comparable signature.  Two consecutive mismatching passes with the
// SAME signature across an acted restart mean the daemon did not give
// a single registration up - the file header's phantom evidence.
func staleSignature(stale []string) string { return strings.Join(stale, ",") }

// escalationWarrantsLockdDelete decides whether this mismatching pass
// escalates to deleting the lockd pod, and for what reason (recorded
// on the metric/event trail).  "" means no escalation this pass.
// `stale` is the pass's mismatching registrations (non-empty - the
// caller only asks on a mismatch).
func (p *HostProvisioner) escalationWarrantsLockdDelete(stale []string, logger logr.Logger) string {
	if p.deleteLockdPod == nil || !p.sawStackRestart {
		return ""
	}
	sig := staleSignature(stale)
	if p.mismatchStreak >= 1 && sig == p.lastStaleSig {
		// An acted restart changed NOTHING: the same lockspaces are
		// still registered under the same foreign ids.
		logger.Info("the lock stack restart did not change the stale registrations; escalating to a lockd pod delete",
			"registrations", sig)
		return "stale-registration"
	}
	if p.mismatchStreak >= hostIDForceLockdAfterRestarts {
		return "restart-streak"
	}
	return ""
}

// forceLockdReregistration deletes this node's lockd pod so the
// DaemonSet re-runs the lock stack from scratch (file header).  The
// reason is the escalationWarrantsLockdDelete verdict carried into
// the event trail.  It returns the message phrase appended to the
// mismatch verdict ("" when it stayed out of the way).  Callers gate
// on the backoff deadlines; everything here is the safety net: own
// node only, lockd pods only, DaemonSet-owned only, not-terminating,
// old enough.
func (p *HostProvisioner) forceLockdReregistration(ctx context.Context, reason string) string {
	logger := log.FromContext(ctx)
	podName, err := p.deleteLockdPod(ctx)
	if err != nil {
		// Back off from the failure itself (a permission problem in
		// particular must not be hammered every pass).
		return fmt.Sprintf("forcing lockd re-registration failed: %s", err)
	}
	if podName == "" {
		// Nothing deletable: no pod, a terminating one, or one too
		// young.  The next pass re-judges; the deadlines in the caller
		// bound how often we look.
		return ""
	}
	lockdMetrics.recordLockStackRestart(lockStackRestartLockdPod)
	p.eventf(EventReasonHostIDLockdPodDeleted,
		"deleted this node's lock pod %s to force sanlock re-registration under the reserved host_id %d (issue #637): the mismatch survived the lock-stack restarts (trigger: %s); the DaemonSet brings the pod back within seconds and the lease keeper re-takes this node's active volumes under the reserved id",
		podName, p.hostID, reason)
	logger.Info("deleted this node's lockd pod to force re-registration under the reserved host_id",
		"pod", podName, "hostID", p.hostID, "trigger", reason)
	return fmt.Sprintf("deleted this node's lockd pod %s to force re-registration under the reserved id (issue #637, trigger: %s)", podName, reason)
}

// deleteOwnLockdPod is the production seam behind
// forceLockdReregistration.  It lists the kubusan-lockd pods (one per
// node - a label list, because the cached client's field indexing for
// spec.nodeName would be a wider change than #637 needs and the
// code-side filter is the actual bound anyway) and deletes exactly
// THIS node's, never any other.
//
// It reports ("", nil) - "nothing to do" - for a foreign pod, a pod
// already terminating, a pod that is not lockd DaemonSet-owned, and a
// pod younger than lockdPodMinAge.  An error means the List or the
// Delete failed.
func (p *HostProvisioner) deleteOwnLockdPod(ctx context.Context) (string, error) {
	pods := &corev1.PodList{}
	if err := p.Client.List(ctx, pods,
		client.InNamespace(config.Namespace),
		client.MatchingLabels{lockdComponentLabel: lockdComponentValue}); err != nil {
		return "", fmt.Errorf("could not list the kubusan-lockd pods: %w", err)
	}
	now := time.Now
	if p.now != nil {
		now = p.now
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		// THE invariant (docs/14 #2): a pod of another node is not
		// ours, whatever else matches.
		if pod.Spec.NodeName != config.LocalNodeName {
			continue
		}
		if pod.DeletionTimestamp != nil {
			continue // already on its way out; do not re-fire
		}
		if !ownedByDaemonSet(pod) {
			// Only the DaemonSet's own pods have the recreate-
			// immediately property this escalation relies on; a
			// same-labelled stray must not be deleted by it.
			continue
		}
		if pod.Status.StartTime != nil && now().Sub(pod.Status.StartTime.Time) < lockdPodMinAge {
			continue // just restarted; it is re-registering right now
		}
		if err := p.Client.Delete(ctx, pod); err != nil {
			if k8serror.IsNotFound(err) {
				return "", nil
			}
			return "", fmt.Errorf("could not delete lock pod %s on node %s: %w", pod.Name, config.LocalNodeName, err)
		}
		return pod.Name, nil
	}
	return "", nil
}

// ownedByDaemonSet reports whether the pod carries a DaemonSet owner
// reference (the DaemonSet controller stamps every pod it creates).
func ownedByDaemonSet(pod *corev1.Pod) bool {
	for _, ref := range pod.OwnerReferences {
		if ref.Kind == "DaemonSet" {
			return true
		}
	}
	return false
}

// +kubebuilder:rbac:groups="",resources=pods,verbs=delete,namespace=kubusan-system
