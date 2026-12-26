// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/component-helpers/storage/ephemeral"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/common/dm"
	"kubusan.io/kubusan/internal/common/quiesce"
	kubusanslices "kubusan.io/kubusan/internal/common/slices"
)

// Stale attachToNodes reclamation (issue #44).
//
// spec.attachToNodes is written ONLY by CSI staging: NodeStageVolume appends
// config.LocalNodeName, NodeUnstageVolume removes it.  When a pod is
// force-deleted (--grace-period=0 --force) or kubelet skips teardown,
// NodeUnstageVolume never runs and the node name stays in the list forever.
// The mini-lab observed the full wedge: DeleteVolume answering
// FailedPrecondition "volume is still staged" until external-provisioner
// gives up, the PV stuck Released, and the LVs pinned — because the
// cluster-wide Volume-CR GC (#39) and the orphan-LV sweep both deliberately
// keep everything that looks staged.  Manual recovery verified in the lab:
// clearing spec.attachToNodes lets the normal detach+delete flow converge
// by itself.
//
// This sweep automates that recovery on the node that owns the stale entry.
// The predicate is deliberately narrow; an entry is reclaimed only if ALL of:
//
//   - the authoritative "pod actually uses this volume here" chain is EMPTY:
//     no pod scheduled on the local node (Pods filtered by the
//     spec.nodeName field selector) references, through its
//     .spec.volumes[].persistentVolumeClaim claim (or, for a generic
//     ephemeral inline volume, through the claim kubelet derives for it -
//     issue #44 follow-up, see staleAttachUsedHandles), a
//     PersistentVolume whose .spec.csi.volumeHandle is the Volume CR name.
//     The PV's claimRef ties claim to handle in one List, so the chain needs
//     no per-claim lookups.
//     status.attachedToNodes is NOT consulted: it is a write-only status
//     that the wedge itself keeps stale (see volume_controller.go deletion
//     gating).  Any API error on this chain means "in use" — we never
//     reclaim under uncertainty;
//   - anti-race: the stale observation persists across TWO consecutive
//     sweep passes (an in-memory first-seen map keyed by CR name, like
//     lastOrphanScan's throttle state) AND the kubusan.io/
//     staleAttachSince annotation stamped on first detection is older than
//     staleAttachGrace.  The annotation survives node-controller restarts,
//     so a crash loop cannot reset the clock; the map ensures that even a
//     doctored annotation needs two independent observations.  A pass that
//     finds the volume in use removes both (the annotation may only ever
//     describe a currently-stale state);
//   - the predicate is re-checked against fresh API reads immediately before
//     the mutation, mirroring reclaimLv's crPresent double-check, and the
//     Update is conflict-tolerant (a conflict leaves everything in place
//     for the next pass);
//   - and, as the last word before the mutation regardless of what kind of
//     volume this is, the volume's device-mapper wrapper must be provably
//     free on this host: dm.OpenCount is 0 (or the device is absent
//     entirely).  Whatever still has the volume open - a mount that refused
//     to go away because a process is using it, a raw opener, an export in
//     flight - vetoes the reclaim, and so does a lookup that cannot answer:
//     uncertainty means keep (issue #44 follow-up).
//
// What is removed is ONLY config.LocalNodeName; entries of other nodes are
// never touched (their own node controllers own them), and NbdExport CRs are
// left alone (they have no TTL and are recreated on demand by the attach
// flow).  A CR that is already being deleted is still a candidate — that is
// exactly the wedged-DeleteVolume case this sweep exists for.
//
// After stripping the entry the sweep also performs the node-local teardown
// the missed NodeUnstageVolume would have done, so the normal detach (dm
// device removal) is not left holding a busy device: the stale block
// staging symlink via the existing clearStaleBlockStagingSymlink helper, and
// stale kubelet mounts of the volume's device found through the host mount
// table.  The node controller manager does not mount the kubelet directory
// (it reaches the host via hostPID, like commands.PathExistsOnHost) and
// unmounts through nsenter, so this cannot call internal/csi/node's
// staging-path cleanup directly; it is the host-namespace equivalent for
// paths derived from the Volume rather than a CSI request.
//
// RBAC: the chain reads pods cluster-wide, which the node manager's cached,
// namespace-scoped client cannot serve — it uses the uncached ClusterClient
// (same pattern as the cluster Volume reconciler in #39/#42).  Pods are
// namespaced and live in namespaces the driver does not own, so this needs
// a cluster-scoped pods get;list; no narrower scope is expressible in RBAC
// (field selectors do not restrict authorization).  Reading pods
// cluster-wide is the same grant the csi-node-plugin sidecars already carry
// (deploy/kubernetes/rbac/csi.yaml); the sweep only ever reads a single
// node's pods via the server-side spec.nodeName selector and never writes
// outside kubusan-system.
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list

// staleAttachScanInterval throttles the sweep: one pass per interval per
// node.  Consecutive passes are therefore always at least this far apart,
// which is what makes "seen in two consecutive passes" a real time guard.
var staleAttachScanInterval = 5 * time.Minute

// staleAttachGrace is how long a volume must be observed stale (per the
// staleAttachSince annotation) before reclamation.  It must comfortably
// exceed pod-creation-to-mount latency so a pod that is about to stage on
// this node is seen by the predicate as "in use" long before the reclaim.
var staleAttachGrace = 10 * time.Minute

// staleAttachNow is the sweep's clock; tests replace it.
var staleAttachNow = time.Now

const staleAttachScanKey = "volumes"

var lastStaleAttachScan sync.Map // staleAttachScanKey -> time.Time

// staleAttachFirstSeen records when this process first observed each volume
// stale.  Entries only exist between the pass that stamped the annotation
// and the pass that reclaimed (or found the volume in use again).
var staleAttachFirstSeen sync.Map // volume CR name -> time.Time

// staleAttachAction is the reclaim decision for one candidate Volume CR.
type staleAttachAction int

const (
	// staleAttachKeep: a pod on this node uses the volume (or it just came
	// back into use); clear any stale observation.
	staleAttachKeep staleAttachAction = iota
	// staleAttachMark: first observation of the stale condition (or the
	// timestamp annotation went missing); record it, reclaim nothing.
	staleAttachMark
	// staleAttachWait: stale and recorded, but the grace period has not
	// elapsed.
	staleAttachWait
	// staleAttachReclaim: stale across passes and past the grace period.
	staleAttachReclaim
)

func (a staleAttachAction) String() string {
	switch a {
	case staleAttachKeep:
		return "keep"
	case staleAttachMark:
		return "mark"
	case staleAttachWait:
		return "wait"
	case staleAttachReclaim:
		return "reclaim"
	}
	return fmt.Sprintf("staleAttachAction(%d)", int(a))
}

// staleAttachInput is the pure decision input for one candidate.  All
// fields are observations taken at scan time.
type staleAttachInput struct {
	InUse      bool          // the pod -> claim -> PV.handle chain matched
	SeenBefore bool          // an earlier pass already recorded this CR
	Annotated  bool          // staleAttachSince parsed successfully
	Age        time.Duration // now - staleAttachSince (meaningful when Annotated)
	Grace      time.Duration
}

// decideStaleAttach is the pure reclamation predicate.
func decideStaleAttach(in staleAttachInput) staleAttachAction {
	switch {
	case in.InUse:
		return staleAttachKeep
	case !in.SeenBefore:
		// First observation in this process: never reclaim on a single
		// pass, no matter what any annotation claims.
		return staleAttachMark
	case !in.Annotated:
		// The timestamp went missing (deleted, or written by a version we
		// cannot parse): restart the clock from the in-memory observation
		// instead of trusting its absence.
		return staleAttachMark
	case in.Age < in.Grace:
		return staleAttachWait
	default:
		return staleAttachReclaim
	}
}

// staleAttachUsedHandles answers the authoritative predicate for one pass:
// the set of CSI volume handles (= Volume CR names) that pods scheduled on
// the local node actually use, by way of their PVCs and the PersistentVolume
// bound to them.  An error must be treated as "everything is in use": the
// sweep skips the pass rather than reclaim under uncertainty.
//
// It reads through the uncached cluster client: the manager cache covers only
// the driver namespace, and pods live in every namespace.  The
// spec.nodeName field selector is served natively by the API server for
// pods, so only this node's pods ever cross the wire.
//
// Pods that are terminating or completed still count as "in use": kubelet
// owns their teardown, and a NodeUnstageVolume may still be on its way.
func staleAttachUsedHandles(ctx context.Context, clusterClient client.Client) (map[string]bool, error) {
	pods := &corev1.PodList{}
	if err := clusterClient.List(ctx, pods, client.MatchingFields{"spec.nodeName": config.LocalNodeName}); err != nil {
		return nil, fmt.Errorf("listing pods on node %s: %w", config.LocalNodeName, err)
	}

	claims := make(map[string]bool)
	for i := range pods.Items {
		pod := &pods.Items[i]
		for j := range pod.Spec.Volumes {
			v := &pod.Spec.Volumes[j]
			switch {
			case v.PersistentVolumeClaim != nil:
				claims[pod.Namespace+"/"+v.PersistentVolumeClaim.ClaimName] = true
			case v.Ephemeral != nil:
				// Generic ephemeral inline volumes reference no claim that
				// exists yet: the claim is created FOR the pod under a name
				// upstream derives deterministically from pod and volume
				// name ("<pod name>-<volume name>"), which is what
				// k8s.io/component-helpers/storage/ephemeral.VolumeClaimName
				// encodes and what both the ephemeral-claim controller
				// (pkg/controller/volume/ephemeral) and the kubelet's
				// desired-state-of-world populator resolve the volume
				// through.  Predicting it puts an ephemeral volume on the
				// same pod -> claim -> PV.handle chain as an ordinary PVC.
				//
				// The handle itself cannot be predicted from the pod: the
				// kubelet asks for the claim, and the CSI volume handle
				// behind it is external-provisioner's own name for the claim
				// ("pvc-<claim uid>", or its hashed form), so following the
				// claim is the only mapping that survives name translation.
				claims[pod.Namespace+"/"+ephemeral.VolumeClaimName(pod, v)] = true
			}
		}
	}
	if len(claims) == 0 {
		return map[string]bool{}, nil
	}

	// PVs carry both ends of the chain: the claim they serve and the CSI
	// volume handle they point at.
	pvs := &corev1.PersistentVolumeList{}
	if err := clusterClient.List(ctx, pvs); err != nil {
		return nil, fmt.Errorf("listing PersistentVolumes: %w", err)
	}
	used := make(map[string]bool)
	for i := range pvs.Items {
		pv := &pvs.Items[i]
		if pv.Spec.CSI == nil || pv.Spec.CSI.VolumeHandle == "" || pv.Spec.ClaimRef == nil {
			continue
		}
		if claims[pv.Spec.ClaimRef.Namespace+"/"+pv.Spec.ClaimRef.Name] {
			used[pv.Spec.CSI.VolumeHandle] = true
		}
	}
	return used, nil
}

// Event reasons of the stale-attach sweep (issue #484).  ReclaimedStaleAttach
// predates the constants and keeps its exact string; StaleAttachInUseAgain is
// the recovery half of that story: the volume is used by a pod on this node
// again, the stale observation goes away and the attach entry stays.
const (
	EventReasonReclaimedStaleAttach  = "ReclaimedStaleAttach"
	EventReasonStaleAttachInUseAgain = "StaleAttachInUseAgain"
)

// scanStaleAttach runs one sweep over the Volume CRs attached to this node
// and reports whether any observation is still pending (so the caller should
// arrange a follow-up reconcile).  Events land on the Volume CR itself:
// like the orphan and abandoned-CR sweeps, that keeps them in the namespace
// the driver has RBAC for.
func scanStaleAttach(ctx context.Context, c client.Client, clusterClient client.Client, recorder record.EventRecorder) (pending bool) {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	volumeList := &v1alpha1.VolumeList{}
	if err := c.List(ctx, volumeList, client.InNamespace(config.Namespace)); err != nil {
		log.Error(err, "stale attach sweep: could not list Volume CRs; skipping pass")
		return true
	}
	used, err := staleAttachUsedHandles(ctx, clusterClient)
	if err != nil {
		// Uncertainty means "in use": keep all state and retry next pass.
		log.Error(err, "stale attach sweep: could not evaluate pod usage on this node; skipping pass")
		return true
	}
	now := staleAttachNow()

	candidates := make(map[string]bool)
	for i := range volumeList.Items {
		volume := &volumeList.Items[i]
		if !slices.Contains(volume.Spec.AttachToNodes, config.LocalNodeName) {
			continue
		}
		candidates[volume.Name] = true

		ann := volume.Annotations[config.StaleAttachSinceAnnotation]
		first, seen := staleAttachFirstSeen.Load(volume.Name)
		since, parseErr := time.Parse(time.RFC3339, ann)
		in := staleAttachInput{
			InUse:      used[volume.Name],
			SeenBefore: seen,
			Annotated:  parseErr == nil,
			Age:        now.Sub(since),
			Grace:      staleAttachGrace,
		}
		switch decideStaleAttach(in) {
		case staleAttachKeep:
			if _, had := staleAttachFirstSeen.LoadAndDelete(volume.Name); had || ann != "" {
				log.Info("stale attach sweep: volume is used by a pod on this node again; clearing the stale observation",
					"volume", volume.Name)
			}
			if ann != "" {
				// Issue #484: the recovery of a previously observed stale
				// attach is a story worth telling once on the CR - the
				// annotation existed (that IS the state transition) and
				// clearing it is the recovery.
				if clearStaleAttachAnnotation(ctx, clusterClient, volume.Name, log) && recorder != nil {
					recorder.Eventf(volume, corev1.EventTypeNormal, EventReasonStaleAttachInUseAgain,
						"Volume %s is used by a pod on node %s again; the stale-attach observation is cleared and the attach entry stays",
						volume.Name, config.LocalNodeName)
				}
			}

		case staleAttachMark:
			// Anchor the clock at the earliest trusted observation.
			since := now
			if firstTime, ok := first.(time.Time); ok {
				since = firstTime
			} else {
				staleAttachFirstSeen.Store(volume.Name, now)
			}
			setStaleAttachAnnotation(ctx, clusterClient, volume.Name, since, log)
			log.Info("stale attach sweep: volume is attached to this node but no pod on this node uses it",
				"volume", volume.Name, "staleSince", since.Format(time.RFC3339), "gracePeriod", staleAttachGrace.String())
			pending = true

		case staleAttachWait:
			pending = true
			log.V(2).Info("stale attach sweep: still within the grace period",
				"volume", volume.Name, "age", in.Age.String())

		case staleAttachReclaim:
			reclaimStaleAttach(ctx, clusterClient, recorder, log, volume)
			if _, stillPending := staleAttachFirstSeen.Load(volume.Name); stillPending {
				pending = true
			}
		}
	}

	// Drop in-memory observations for CRs that are no longer candidates
	// (detached normally, or deleted): their annotations describe states
	// that no longer exist.
	staleAttachFirstSeen.Range(func(key, _ any) bool {
		if name, ok := key.(string); ok && !candidates[name] {
			staleAttachFirstSeen.Delete(key)
		}
		return true
	})
	return pending
}

// reclaimStaleAttach strips config.LocalNodeName from one Volume CR after
// re-checking the predicate and the entry immediately before the mutation.
// Only the local node's entry is ever removed; other entries in
// spec.attachToNodes belong to their own nodes' sweeps.  A CR that is being
// deleted is exactly the wedged-DeleteVolume case and is reclaimed too.
func reclaimStaleAttach(
	ctx context.Context,
	clusterClient client.Client,
	recorder record.EventRecorder,
	log logr.Logger,
	volume *v1alpha1.Volume,
) {
	// Re-check the predicate with fresh reads, not the scan snapshot
	// (mirror of reclaimLv's crPresent double-check).
	used, err := staleAttachUsedHandles(ctx, clusterClient)
	if err != nil {
		log.Error(err, "stale attach sweep: could not re-check pod usage; leaving the entry in place",
			"volume", volume.Name)
		return
	}
	if used[volume.Name] {
		log.Info("stale attach sweep: a pod appeared before the reclaim; leaving the entry in place",
			"volume", volume.Name)
		staleAttachFirstSeen.Delete(volume.Name)
		clearStaleAttachAnnotation(ctx, clusterClient, volume.Name, log)
		return
	}

	fresh := &v1alpha1.Volume{}
	key := types.NamespacedName{Namespace: config.Namespace, Name: volume.Name}
	if err := clusterClient.Get(ctx, key, fresh); err != nil {
		if errors.IsNotFound(err) {
			staleAttachFirstSeen.Delete(volume.Name)
		}
		log.Error(client.IgnoreNotFound(err), "stale attach sweep: could not re-read the Volume CR",
			"volume", volume.Name)
		return
	}
	if !slices.Contains(fresh.Spec.AttachToNodes, config.LocalNodeName) {
		// NodeUnstageVolume (or an operator) already did the job; tidy up.
		staleAttachFirstSeen.Delete(volume.Name)
		if _, ok := fresh.Annotations[config.StaleAttachSinceAnnotation]; ok {
			clearStaleAttachAnnotation(ctx, clusterClient, volume.Name, log)
		}
		return
	}

	// Node-local teardown first, mirroring NodeUnstageVolume (unmount, then
	// detach): the missed call may have left a mount that would make the
	// normal detach fail with a busy device.  Failures here are logged, not
	// fatal; what may not be left behind is an open device, which the guard
	// below turns into a refusal to strip the entry.
	staleAttachNodeTeardown(ctx, log, fresh)

	// The last word, and it outranks every observation above: if anything on
	// this host still has the volume open after the unmount pass, the volume
	// is live and this node must not let go of it.  The check runs after the
	// unmount pass rather than before it because a mount is itself an open -
	// refusing while the zombie mount of a force-deleted pod is still in place
	// (the very state #44 exists to repair) would make that wedge permanent,
	// whereas umount cannot harm a live consumer anyway: it fails EBUSY on a
	// busy mount point and that mount then shows up here.  What survives to
	// this check is an opener the sweep has no claim on - a raw consumer of
	// the device, a pod scheduled since the predicate ran, a remote consumer
	// behind this node's NBD export - and a lookup that cannot answer is
	// treated exactly the same way.  The entry and its observation are kept,
	// so the pass reports pending and the next one re-evaluates.
	if open, err := dm.OpenCount(fresh.Name); err != nil || open > 0 {
		if err != nil {
			log.Error(err, "stale attach sweep: could not tell whether the volume is open on this node; leaving the entry in place",
				"volume", volume.Name, "device", dm.GetDevicePath(fresh.Name))
		} else {
			log.Error(fmt.Errorf("device %s is open %d time(s) on this node while no pod on this node claims the volume",
				dm.GetDevicePath(fresh.Name), open),
				"stale attach sweep: something still has the volume open; leaving the entry in place",
				"volume", volume.Name, "open", open)
		}
		return
	}

	staleSince := staleSinceString(fresh.Annotations[config.StaleAttachSinceAnnotation])
	fresh.Spec.AttachToNodes = kubusanslices.RemoveAll(fresh.Spec.AttachToNodes, config.LocalNodeName)
	delete(fresh.Annotations, config.StaleAttachSinceAnnotation)
	if err := clusterClient.Update(ctx, fresh); err != nil {
		if errors.IsConflict(err) {
			// Somebody else touched the CR (possibly a real staging):
			// keep the observation and re-evaluate next pass.
			log.Info("stale attach sweep: update conflicted; retrying next pass", "volume", volume.Name)
			return
		}
		log.Error(err, "stale attach sweep: updating the Volume CR failed", "volume", volume.Name)
		return
	}
	staleAttachFirstSeen.Delete(volume.Name)

	log.Error(fmt.Errorf("Volume %s had %s in spec.attachToNodes (stale since %s) but no pod on this node uses it"+
		" (NodeUnstageVolume never ran: force-deleted pod or skipped teardown)",
		volume.Name, config.LocalNodeName, staleSince),
		"stale attach sweep: AUTO-REPAIR removed stale attachToNodes entry")
	if recorder != nil {
		recorder.Eventf(fresh, corev1.EventTypeWarning, EventReasonReclaimedStaleAttach,
			"removed stale attachToNodes entry %s from Volume %s: no pod on this node uses the volume"+
				" (stale since %s; NodeUnstageVolume never ran after a force-deleted pod or skipped teardown);"+
				" normal detach and deletion can now proceed",
			config.LocalNodeName, volume.Name, staleSince)
	}
}

func staleSinceString(raw string) string {
	if raw == "" {
		return "unknown"
	}
	return raw
}

// setStaleAttachAnnotation stamps (or preserves) the staleAttachSince
// timestamp.  A parseable existing value is never overwritten: it is the
// earliest observation.  Conflicts and errors are tolerated: the next pass
// retries, and the in-memory first-seen entry alone still prevents a
// reclaim (the annotation is required by decideStaleAttach).
func setStaleAttachAnnotation(ctx context.Context, clusterClient client.Client, name string, since time.Time, log logr.Logger) {
	fresh := &v1alpha1.Volume{}
	key := types.NamespacedName{Namespace: config.Namespace, Name: name}
	if err := clusterClient.Get(ctx, key, fresh); err != nil {
		log.Error(client.IgnoreNotFound(err), "stale attach sweep: could not read the Volume CR to stamp the observation",
			"volume", name)
		return
	}
	if existing, ok := fresh.Annotations[config.StaleAttachSinceAnnotation]; ok {
		if _, err := time.Parse(time.RFC3339, existing); err == nil {
			return // keep the original first-seen time
		}
	}
	if fresh.Annotations == nil {
		fresh.Annotations = map[string]string{}
	}
	fresh.Annotations[config.StaleAttachSinceAnnotation] = since.Format(time.RFC3339)
	if err := clusterClient.Update(ctx, fresh); err != nil && !errors.IsNotFound(err) {
		// Conflicts included: next pass re-stamps.  Without the annotation
		// decideStaleAttach stays at "mark", so this can never cause an
		// early reclaim.
		log.Error(err, "stale attach sweep: stamping the observation failed; retrying next pass", "volume", name)
	}
}

// clearStaleAttachAnnotation removes the observation timestamp after the
// volume came back into use (or the entry went away by other means).
// Conflict-tolerant like everything else here.  It reports whether the
// annotation was actually removed, so the caller can mark the recovery of
// a previously observed stale attach with one Normal event (issue #484).
func clearStaleAttachAnnotation(ctx context.Context, clusterClient client.Client, name string, log logr.Logger) bool {
	fresh := &v1alpha1.Volume{}
	key := types.NamespacedName{Namespace: config.Namespace, Name: name}
	if err := clusterClient.Get(ctx, key, fresh); err != nil {
		log.Error(client.IgnoreNotFound(err), "stale attach sweep: could not read the Volume CR to clear the observation",
			"volume", name)
		return false
	}
	if _, ok := fresh.Annotations[config.StaleAttachSinceAnnotation]; !ok {
		return false
	}
	delete(fresh.Annotations, config.StaleAttachSinceAnnotation)
	if err := clusterClient.Update(ctx, fresh); err != nil && !errors.IsNotFound(err) {
		log.Error(err, "stale attach sweep: clearing the observation failed; retrying next pass", "volume", name)
		return false
	}
	return true
}

// staleAttachNodeTeardown performs the node-local cleanup the missed
// NodeUnstageVolume would have done, best effort and loudly logged:
// the block staging symlink (reusing the reboot-recovery helper) and stale
// kubelet mounts that still hold the volume's device open.
func staleAttachNodeTeardown(ctx context.Context, log logr.Logger, volume *v1alpha1.Volume) {
	clearStaleBlockStagingSymlink(ctx, volume.Name)

	device := volume.Status.Path
	if device == "" {
		device = dm.GetDevicePath(volume.Name)
	}
	unmountStaleKubeletMounts(ctx, log, device)
}

// unmountStaleKubeletMounts unmounts host mounts that still reference the
// volume's device below the kubelet root — the global staging mount and any
// zombie per-pod bind mounts NF-16 observed.  The predicate has already
// (twice) proven no pod on this node uses the volume, so anything mounted
// from its device below the kubelet root is by definition stale; anything
// mounted elsewhere by an operator is left alone.
//
// runOnHost and readHostMountinfo are the host-touching seams of this
// teardown (unprivileged unit tests cannot nsenter or read the host
// mount table); production uses the real ones.
var (
	runOnHost = func(ctx context.Context, command ...string) (commands.Output, error) {
		return commands.RunOnHostContext(ctx, command...)
	}
	readHostMountinfo = func() ([]byte, error) { return os.ReadFile("/proc/1/mountinfo") }
	// preUnmountThaw is the freeze-leak guard in front of every host
	// umount below (a seam so unprivileged unit tests can watch it run
	// before the umount without a real frozen file system).
	preUnmountThaw = quiesce.ThawBeforeUnmount
)

func unmountStaleKubeletMounts(ctx context.Context, log logr.Logger, devicePath string) {
	majorMinor, ok := hostDeviceMajorMinor(devicePath)
	if !ok {
		// No local device node (never attached here, or already detached):
		// nothing on this host can have it mounted.
		return
	}
	mountinfo, err := readHostMountinfo()
	if err != nil {
		// hostPID gives us the host mount table; without it we cannot be
		// sure there are no stale mounts, but the normal detach will fail
		// loudly on a busy device, so this is not silent.
		log.Error(err, "stale attach teardown: could not read the host mount table", "device", devicePath)
		return
	}
	for _, mountPoint := range staleKubeletMounts(string(mountinfo), majorMinor, defaultKubeletRoot) {
		// Never leave a frozen superblock behind an umount (kernel
		// 6.19): the umount would succeed yet keep the dm device pinned at
		// open=1 forever, and the next mount would come back frozen.
		// Blind FITHAW first through the host-root view of the mount,
		// EINVAL-tolerant, same rule as NodeUnstageVolume.
		preUnmountThaw(log, filepath.Join(hostRootPrefix, mountPoint))
		// umount runs on the host, like every other host mutation this
		// manager makes (nsenter into PID 1's namespaces).  No lazy
		// fallback: a mount that refuses to go away is being actively
		// used (e.g. a pod scheduled since the predicate ran), and
		// detaching it lazily would be exactly the race the grace period
		// exists to avoid.  The detach flow will surface the busy device.
		if _, err := runOnHost(ctx, "umount", mountPoint); err != nil {
			log.Error(err, "stale attach teardown: umount failed; leaving the mount for the detach flow to report",
				"path", mountPoint)
			continue
		}
		log.Error(fmt.Errorf("host mount %s still referenced volume device %s (%s) while no pod used the volume",
			mountPoint, devicePath, majorMinor),
			"stale attach teardown: AUTO-REPAIR unmounted stale kubelet mount", "path", mountPoint)
	}
}

// hostDeviceMajorMinor resolves the volume's device through the host root
// (the manager container reaches host files via /proc/1/root, as in
// commands.PathExistsOnHost) and returns its "major:minor" as printed in
// /proc/1/mountinfo.  A variable so unprivileged unit tests can stand in
// for a device node they cannot stat; production never reassigns it.
var hostDeviceMajorMinor = func(devicePath string) (string, bool) {
	info, err := os.Stat(filepath.Join("/proc/1/root", devicePath))
	if err != nil {
		return "", false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Rdev == 0 {
		return "", false
	}
	major, minor := decomposeDevice(stat.Rdev)
	return fmt.Sprintf("%d:%d", major, minor), true
}

// decomposeDevice splits st_rdev the way glibc's gnu_dev_major/gnu_dev_minor
// do (the "new" kdev encoding), which is what x/sys/unix.Major/Minor decode
// and what the kernel prints as the third mountinfo field.
func decomposeDevice(rdev uint64) (major, minor uint64) {
	return (rdev>>8)&0xfff | (rdev>>32)&^0xfff,
		rdev&0xff | (rdev>>12)&^0xff
}

// staleKubeletMounts is the pure mountinfo filter: mount points below
// kubeletRoot whose backing device is majorMinor, deepest first so unmounts
// take zombie binds before the global mount they hold busy.
func staleKubeletMounts(mountinfo, majorMinor, kubeletRoot string) []string {
	lines := strings.Split(mountinfo, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		// mountinfo fields: ID parent major:minor root mountpoint options...
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[2] != majorMinor {
			continue
		}
		if !strings.HasPrefix(fields[4], kubeletRoot+"/") {
			continue
		}
		out = append(out, fields[4])
	}
	sort.SliceStable(out, func(i, j int) bool {
		di, dj := strings.Count(out[i], "/"), strings.Count(out[j], "/")
		if di != dj {
			return di > dj // descendants before ancestors
		}
		return out[i] > out[j] // deterministic tie-break
	})
	return out
}

// maybeSweepStaleAttach throttles scanStaleAttach to once per
// staleAttachScanInterval and must be called from the Volume node
// reconciler.  It returns how long from now the next pass is due (0 = no
// pass pending), so the reconciler can requeue and guarantee that the
// confirming second pass actually happens on an otherwise event-less wedged
// cluster.
func maybeSweepStaleAttach(ctx context.Context, c client.Client, clusterClient client.Client, recorder record.EventRecorder) time.Duration {
	if clusterClient == nil {
		// No cluster-scoped client (tests that only exercise the volume
		// flow, or a reconciler assembled without one): the sweep cannot
		// judge pod usage, so it does not run at all.
		return 0
	}
	now := staleAttachNow()
	if last, ok := lastStaleAttachScan.Load(staleAttachScanKey); ok {
		if lastTime, ok := last.(time.Time); ok {
			if wait := staleAttachScanInterval - now.Sub(lastTime); wait > 0 {
				return wait
			}
		}
	}
	lastStaleAttachScan.Store(staleAttachScanKey, now)
	if scanStaleAttach(ctx, c, clusterClient, recorder) {
		return staleAttachScanInterval
	}
	return 0
}
