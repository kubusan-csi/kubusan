// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"strconv"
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
// that the restart alone does not always clear it: the lease table
// keeps renewing leases attributed to this node under the foreign id
// (lvmlockctl --info names them), and the mismatch stands until the
// old id's lease finally dies out or a lockd pod restart re-registers
// the host cleanly.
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
// Escalation stays deliberately rare and bounded:
//
//   - it requires the KubuSAN-managed pair (a restart that ACTED -
//     host-managed stacks are honoured, never fought, docs/1),
//   - a restart-success streak proving the restart is not converging,
//     or an observed live lease this node's own name holds under a
//     foreign id (the #637 phantom),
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
	// lockd pod.  One restart is #351's cure and stays untouched; the
	// second is the courtesy of a slow re-registration.  At the 30 s
	// pass cadence the escalation lands roughly 90 s into a non-
	// converging mismatch - far inside the 15 m KubuSanHostIDMismatch
	// alert window.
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

// parseLockctlLeaseOwners extracts the lease-holder lines of an
// "lvmlockctl --info" dump.  lvmlockd prints one indented
// "Owner <lease-name> host_id <id> LV <lv> <mode>" line per held
// resource lock (lvmlockd's sanlock lock dump; the lease name is what
// the supervisor exports as NODE_NAME, i.e. the Kubernetes node name,
// so owner lines are attributable to nodes without a second mapping).
// Lines other than an Owner line, "Owner none" placeholders and
// unparsable ids are dropped: a misread dump must not fake a phantom
// lease, and the caller treats "no phantoms" as the safe direction
// (same posture as parseSanlockStatusLockspaceIDs).
func parseLockctlLeaseOwners(dump string) (owners []string, ids []int) {
	for _, line := range strings.Split(dump, "\n") {
		f := strings.Fields(line)
		// "Owner <name> host_id <id> ..." - the name never contains
		// whitespace (it is a hostname-derived lease name), so field
		// positions are stable.
		if len(f) < 4 || f[0] != "Owner" || f[2] != "host_id" {
			continue
		}
		id, err := strconv.Atoi(f[3])
		if err != nil || f[1] == "none" {
			continue
		}
		owners = append(owners, f[1])
		ids = append(ids, id)
	}
	return owners, ids
}

// ownsForeignIDLease answers whether the dump shows a live lease
// owned by THIS node (lease name == config.LocalNodeName) under a
// host_id other than the reserved one - the issue #637 phantom.  This
// is deliberately not "any lease under an id no reservation matches":
// foreign nodes' leases are theirs to heal (file header), and their
// presence here is not evidence that deleting THIS pod helps them.
func ownsForeignIDLease(dump string, hostID int) bool {
	owners, ids := parseLockctlLeaseOwners(dump)
	for i, owner := range owners {
		if owner == config.LocalNodeName && ids[i] != hostID {
			return true
		}
	}
	return false
}

// escalationWarrantsLockdDelete decides whether this mismatching pass
// escalates to deleting the lockd pod, and for what reason (recorded
// on the metric/event trail).  "" means no escalation this pass.
//
// Trigger A is the streak: at least hostIDForceLockdAfterRestarts
// restarts that ACTED have gone by with the mismatch standing.
// Trigger B is the phantom: the daemon's own lease dump already names
// this node under a foreign id - the direct #637 evidence, escalated
// after a single acted restart (the restart is what proves the pair
// is ours and the mismatch is real).  Both require sawStackRestart,
// so a host-managed stack (docs/1 adoption mode, where the lockd pod
// merely stands by and never holds the leases) is never churned.
func (p *HostProvisioner) escalationWarrantsLockdDelete(logger logr.Logger) string {
	if p.deleteLockdPod == nil || !p.sawStackRestart {
		return ""
	}
	if p.mismatchStreak >= hostIDForceLockdAfterRestarts {
		return "restart-streak"
	}
	if p.mismatchStreak >= 1 && p.leaseDump != nil {
		dump, err := p.leaseDump()
		if err != nil {
			// Cannot tell is not permission to churn the lock stack;
			// the streak trigger still carries the situation.
			logger.Info("could not query the lease dump for the phantom-lease check; will retry",
				"error", err.Error())
			return ""
		}
		if ownsForeignIDLease(dump, p.hostID) {
			return "phantom-lease"
		}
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
