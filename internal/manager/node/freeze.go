// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/common/dm"
)

// Node-side half of quiesced snapshot creates (issue #97).
//
// The cluster SnapshotReconciler parks a bounded freeze request in
// Volume.status.freeze naming every node the volume is attached to; this
// reconciler makes this node's part of that request true and keeps it
// true-or-reverted:
//
//   - live request, this node listed and unconfirmed => freeze the
//     volume's mounted file system here (or confirm there is no mount);
//   - anything else => ensure the superblock is NOT frozen.
//
// The "ensure thaw" is deliberately blind: the kernel's answer to a
// FITHAW on an unfrozen superblock is EINVAL ("nothing frozen"), which
// ioctlThawMount translates into success - so the watchdog needs no
// memory of having frozen: a node manager that crashes mid-freeze
// thaws on its first reconcile after a restart, and a request that
// expires or vanishes is reverted whatever the controller does or
// forgets to do.  The freeze window a live request opens is bounded by
// its deadline: while a request is being honored the reconcile also
// asks for a requeue just past the deadline, so even an event-less
// node thaws on time.
//
// Freezing happens via the raw FIFREEZE/FITHAW ioctls (fsfreeze(8) is
// just a wrapper around them) on an fd opened through /proc/1/root, the
// same host-namespace view PathExistsOnHost uses.  Two guards make the
// blast radius provably "this volume and nothing else":
//
//   - the mountpoint is selected by matching the volume's device
//     major:minor against the HOST mount table (same technique as the
//     issue #44 stale-mount sweep), not by guessing kubelet paths; and
//   - before the ioctl, fstat's st_dev must equal that major:minor, so
//     a path-resolution surprise (e.g. landing on the underlying root
//     file system instead of the volume's mount) can never freeze the
//     wrong superblock.

// FIFREEZE/FITHAW: _IOWR('X', 119/120, int) from linux/fs.h; the ioctl
// ignores the int argument, fsfreeze(8) passes 0.  The type is the
// magic 'X' (0x58) the whole file-system ioctl family shares - with any
// other letter every kernel answers ENOTTY.  (linux/fs.h spells them
// FIFREEZE = _IOWR(X, 119, int), FITHAW = _IOWR(X, 120, int).)
const (
	ioctlFIFREEZE = 0xC0045877
	ioctlFITHAW   = 0xC0045878
)

// freezeWatchdogGrace is added to a live request's deadline for the
// guaranteed requeue, so the watchdog pass runs just after the nodes'
// hard auto-thaw time rather than racing it.
var freezeWatchdogGrace = 2 * time.Second

// freezeRetry is the requeue after an inconclusive pass (host mount
// table unreadable, status conflict): short enough to keep the freeze
// window healthy, long enough not to spin.
var freezeRetry = 5 * time.Second

// freezeNow is the node watchdog's clock; tests replace it.
var freezeNow = time.Now

// volumeMount is a host mountpoint of a volume's file system plus the
// device number its superblock must verify against before any ioctl.
type volumeMount struct {
	// Path is the mountpoint as spelled in the HOST mount namespace.
	Path string
	// MajorMinor is the expected st_dev of everything mounted from the
	// volume's device, as the mountinfo field "major:minor".
	MajorMinor string
}

// freezeOps abstracts the host-facing side effects so unprivileged unit
// tests can drive the exact decision flow the production code runs.
type freezeOps struct {
	// mounts finds this volume's file system mount on the local host,
	// or (nil, nil) when no such mount exists (anymore).
	mounts func(volume *v1alpha1.Volume) (*volumeMount, error)
	freeze func(mount volumeMount) error
	// thaw unfreezes and reports whether the ioctl actually unfroze a
	// frozen superblock (false = there was nothing frozen here).
	thaw func(mount volumeMount) (bool, error)
}

var productionFreezeOps = freezeOps{
	mounts: findHostVolumeMount,
	freeze: ioctlFreezeMount,
	thaw:   ioctlThawMount,
}

// errNoVolumeMount is what the production mount lookup reports when
// this host has no mounted file system of the volume (device gone, or
// staged but never mounted).  The ops wrapper normalizes it to a plain
// (nil, nil) for the state machine.
var errNoVolumeMount = errors.New("volume file system is not mounted on this host")

func (ops freezeOps) lookup(volume *v1alpha1.Volume) (*volumeMount, error) {
	mount, err := ops.mounts(volume)
	if errors.Is(err, errNoVolumeMount) {
		mount = nil
		err = nil
	}
	return mount, err
}

// findHostVolumeMount locates the volume's mounted file system on this
// host: the device (Status.Path, falling back to the dm wrapper) is
// resolved to its major:minor through the host device tree, and the
// host mount table is searched for a mount backed by exactly that
// device.  All bind mounts of one superblock report the same number, so
// any single match is a valid freeze target; the shallowest is preferred
// for determinism.
func findHostVolumeMount(volume *v1alpha1.Volume) (*volumeMount, error) {
	device := volume.Status.Path
	if device == "" {
		device = dm.GetDevicePath(volume.Name)
	}
	majorMinor, ok := hostDeviceMajorMinor(device)
	if !ok {
		// The device node is not present locally: without it there is
		// no superblock identity to verify, and a volume whose device
		// this host does not have cannot be mounted from it (leftover
		// mounts of vanished devices are the #44 sweep's job).
		return nil, errNoVolumeMount
	}
	mountinfo, err := os.ReadFile("/proc/1/mountinfo")
	if err != nil {
		return nil, fmt.Errorf("reading host mount table: %w", err)
	}
	mount := pickVolumeMount(string(mountinfo), majorMinor)
	if mount == nil {
		return nil, errNoVolumeMount
	}
	return mount, nil
}

// pickVolumeMount is the pure mountinfo selector: shallowest mountpoint
// whose backing device is majorMinor, or nil.  (Kubelet paths contain
// no characters mountinfo escapes, so mountpoints are read verbatim.)
func pickVolumeMount(mountinfo, majorMinor string) *volumeMount {
	best := ""
	for _, line := range strings.Split(mountinfo, "\n") {
		// mountinfo fields: ID parent major:minor root mountpoint options...
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[2] != majorMinor {
			continue
		}
		mountpoint := fields[4]
		if best == "" || fewerSlashes(mountpoint, best) {
			best = mountpoint
		}
	}
	if best == "" {
		return nil
	}
	return &volumeMount{Path: best, MajorMinor: majorMinor}
}

func fewerSlashes(a, b string) bool {
	na, nb := strings.Count(a, "/"), strings.Count(b, "/")
	if na != nb {
		return na < nb
	}
	return a < b
}

// hostRootPrefix is the view of the host's root file system available
// to the manager container (hostPID, as in commands.PathExistsOnHost).
// A variable so unprivileged unit tests can exercise the superblock
// guard against real local paths; production never reassigns it.
var hostRootPrefix = "/proc/1/root"

// ioctlMount opens the host mountpoint, verifies its superblock's
// device number against the expected one, and issues the freeze or
// thaw ioctl.  The verification is the wrong-target guard described at
// the top of this file.
func ioctlMount(mount volumeMount, request uintptr) error {
	containerPath := filepath.Join(hostRootPrefix, mount.Path)
	// #nosec G304 -- the path is our own prefix plus a mountpoint read
	// from the HOST mount table; whoever can mount paths is root on the
	// node already, and the st_dev check below additionally proves the
	// target is the volume's superblock.
	f, err := os.Open(containerPath)
	if err != nil {
		return fmt.Errorf("opening %s: %w", mount.Path, err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat %s: %w", mount.Path, err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("stat %s: unsupported stat type", mount.Path)
	}
	major, minor := decomposeDevice(stat.Dev)
	if got := fmt.Sprintf("%d:%d", major, minor); got != mount.MajorMinor {
		return fmt.Errorf("refusing ioctl on %s: superblock is %s, expected %s",
			mount.Path, got, mount.MajorMinor)
	}

	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), request, 0); errno != 0 {
		return fmt.Errorf("ioctl on %s: %w", mount.Path, errno)
	}
	return nil
}

func ioctlFreezeMount(mount volumeMount) error {
	err := ioctlMount(mount, ioctlFIFREEZE)
	if errors.Is(err, syscall.EBUSY) {
		// Already frozen (our own retry after a lost status write).
		return nil
	}
	return err
}

// ioctlThawMount unfreezes if needed and reports whether it actually
// did.  On an UNfrozen superblock the kernel answers FITHAW with EINVAL
// (thaw_super demands SB_FROZEN) - exactly the "there was nothing to
// thaw" case - and this translates that answer into (false, nil), which
// is what makes the blind ensure-thaw safe: the watchdog needs no
// memory of having frozen and no ownership check.  The bool is purely
// informational: it keeps the KubusanThawed event honest (we only claim
// to have unfrozen something the ioctl actually unfroze).
func ioctlThawMount(mount volumeMount) (bool, error) {
	err := ioctlMount(mount, ioctlFITHAW)
	if errors.Is(err, syscall.EINVAL) {
		// Nothing was frozen here (never, or our own retry already
		// thawed it).  A file system without freeze support answers
		// the same way - and has nothing to thaw either.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// freezeMemory is this process's view of the volume's quiesce request:
// which request we have seen and whether our watchdog already reverted
// it, so repeated passes over an expired request neither re-signal nor
// re-think.  The memo is keyed by {owner, requestedAt}: the SAME
// snapshot may open a second window (the controller aborted the first,
// cleared, and re-issued), and that fresh window must get its own
// expiry thaw - a memo keyed only by the snapshot name would skip it.
// It is deliberately NOT the basis of the crash-safety guarantee: that
// is the startup ensure and the request deadline.
type freezeMemory struct {
	owner       string
	requestedAt time.Time
	autoThawed  bool
}

// freezeRequests tracks freezeMemory per volume.
var freezeRequests sync.Map // volume name -> freezeMemory

// volumesSeen tracks whether this process has done its first
// ensure-thaw pass for each volume: that first pass is the startup
// sweep that catches a freeze surviving a manager crash.
var volumesSeen sync.Map // volume name -> struct{}

// resetFreezeWatchdogState clears the in-memory quiesce state (tests).
func resetFreezeWatchdogState() {
	freezeRequests.Range(func(k, _ any) bool { freezeRequests.Delete(k); return true })
	volumesSeen.Range(func(k, _ any) bool { volumesSeen.Delete(k); return true })
}

// evictQuiesceStateIfGone forgets the watchdog's in-memory state for a
// volume whose CR a reconcile found gone - but only once this host has
// no mount of it either.  That second half is what makes the eviction
// safe: the startup ensure (volumesSeen) can only sweep volumes whose
// CR exists again, so a vanished volume with a live leftover mount still
// depends on this process remembering - and on the deadline-bound
// watchdog - that a freeze of it must never be left standing.  With no
// CR and no mount nothing can ever observe or revert a freeze here, and
// mount leftovers of vanished volumes are the issue #44 sweep's job, so
// the entries are pure leak: drop them.  Uncertainty (a failed mount
// lookup) means keep.  A volume this node never tracked costs nothing.
func evictQuiesceStateIfGone(volumeName string, ops freezeOps) {
	_, seen := volumesSeen.Load(volumeName)
	_, tracked := freezeRequests.Load(volumeName)
	if !seen && !tracked {
		return
	}
	mount, err := ops.lookup(&v1alpha1.Volume{ObjectMeta: metav1.ObjectMeta{Name: volumeName}})
	if err != nil || mount != nil {
		return
	}
	freezeRequests.Delete(volumeName)
	volumesSeen.Delete(volumeName)
}

// quiesceAction is what this node's watchdog pass must do about this
// volume's mount.  The mapping from state to action is the pure
// decideQuiesce below; ensureQuiesceState only executes it.
type quiesceAction int

const (
	actionNone quiesceAction = iota
	// actionFreeze: a live request waits on this node's confirmation.
	actionFreeze
	// actionExpiredThaw: a request naming this node reached its
	// deadline (or was failed) - thaw it whether or not we confirmed.
	actionExpiredThaw
	// actionDeletionThaw: teardown started; never hold it hostage.
	actionDeletionThaw
	// actionEnsureThaw: no request, but a freeze might still be ours
	// (released request, or the first pass since startup).
	actionEnsureThaw
)

// quiesceInput is the flattened, decision-relevant view of one volume.
type quiesceInput struct {
	Deleting    bool // this Volume is being deleted
	AnyRequest  bool // some freeze request exists on the volume
	HasRequest  bool // a freeze request exists naming THIS node
	Active      bool // its deadline has not passed
	FrozenAtSet bool // we already confirmed it
	HasError    bool // we already failed it
	Attached    bool // volume attached to this node
	SeenBefore  bool // this process reconciled the volume before
	HadOwner    bool // we saw a (different or same) request earlier
}

// decideQuiesce is the watchdog's whole policy as a table: an expired
// request naming this node => thaw, whether or not this node ever
// confirmed it (an unconfirmed freeze is still a freeze we took, and
// "never freeze anything indefinitely" does not bargain about
// confirmation state); live unconfirmed request => freeze; deletion =>
// thaw now; no request at all while a freeze might still belong to us
// (we released one, or this is the startup sweep for an attached
// volume) => blind ensure-thaw.  While a request names other nodes but
// not us, their window is running: we keep our hands off the host
// entirely.  Everything else does nothing.
func decideQuiesce(in quiesceInput) (quiesceAction, string) {
	switch {
	case in.Deleting:
		return actionDeletionThaw, "volume deletion"
	case in.AnyRequest && !in.HasRequest:
		return actionNone, ""
	case in.HasRequest && !in.Active:
		return actionExpiredThaw, "freeze request expired or failed"
	case in.HasRequest && !in.FrozenAtSet && !in.HasError:
		return actionFreeze, ""
	case !in.AnyRequest && in.HadOwner:
		return actionEnsureThaw, "released freeze request"
	case !in.AnyRequest && !in.SeenBefore && in.Attached:
		return actionEnsureThaw, "startup ensure"
	}
	return actionNone, ""
}

// ensureQuiesceState reconciles this node's mount of the volume with
// the freeze request on its status and reports how long from now the
// watchdog must run again (0 = nothing pending).  It never fails the
// volume reconcile: every failure mode degrades into a logged problem
// plus a bounded requeue, and the request's own deadline bounds the
// worst case (a freeze nobody clears is auto-thawed by the same
// ensure-thaw path).
//
// allowFreeze says whether the volume's device flow has settled and new
// freezes may be ordered.  The caller keeps it false while the flow is
// broken or pending, but still runs this reconcile unconditionally:
// the revert half of the promise (expired-request thaws, released-
// request thaws, the startup sweep, the deadline wake-up) must never
// wait for the device path - that is what makes the bound real even
// when reconcileThin keeps failing or parks on WatchPending (round-2
// review Q3).
func (r *VolumeNodeReconciler) ensureQuiesceState(
	ctx context.Context,
	volume *v1alpha1.Volume,
	ops freezeOps,
	allowFreeze bool,
) time.Duration {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

	// Quiesce is an FS-mode thin-volume feature; linear volumes and
	// Block volumes never carry requests (CreateSnapshot rejects the
	// combination) and need no host probing at all.
	if volume.Spec.Mode != v1alpha1.VolumeModeThin || volume.Spec.Type.Filesystem == nil {
		freezeRequests.Delete(volume.Name)
		return 0
	}

	freeze := volume.Status.Freeze
	entry := freeze.FindNode(config.LocalNodeName)
	now := freezeNow()
	watchdog := time.Duration(0)
	if freeze != nil && entry != nil && freeze.Active(now) {
		watchdog = deadlineWake(freeze.Deadline.Time, now)
	}

	_, seenBefore := volumesSeen.Load(volume.Name)
	rawMem, hadMem := freezeRequests.Load(volume.Name)
	mem, _ := rawMem.(freezeMemory)
	oldOwner := mem.owner
	if freeze != nil {
		if !hadMem || mem.owner != freeze.RequestedBy || !mem.requestedAt.Equal(freeze.RequestedAt.Time) {
			// A request we have not seen in this process - including a
			// SECOND window of the same snapshot: a memo keyed by the
			// snapshot name alone would skip this window's expiry thaw.
			mem = freezeMemory{owner: freeze.RequestedBy, requestedAt: freeze.RequestedAt.Time}
		}
		freezeRequests.Store(volume.Name, mem)
	}
	// A vanished request does NOT forget the owner here: the released-
	// request ensure-thaw below must stay retryable (round-2 review
	// Q5 - forgetting made a failed release-thaw un-retryable in this
	// process), so the entry is deleted only once that thaw succeeded.

	action, reason := decideQuiesce(quiesceInput{
		Deleting:    volume.DeletionTimestamp != nil,
		AnyRequest:  freeze != nil,
		HasRequest:  freeze != nil && entry != nil,
		Active:      freeze != nil && freeze.Active(now),
		FrozenAtSet: entry != nil && entry.FrozenAt != nil,
		HasError:    entry != nil && entry.Error != "",
		Attached:    volume.Status.IsAttachedToNode(config.LocalNodeName),
		SeenBefore:  seenBefore,
		HadOwner:    oldOwner != "",
	})

	switch action {
	case actionFreeze:
		if !allowFreeze {
			// Round-2 review Q3: the device flow is broken or pending,
			// so do not START a new freeze - but fall through, because
			// the deadline wake below must stay armed whatever the
			// device path does.
			log.Info("quiesce: volume's device flow is unsettled; deferring the freeze to the next pass")
			break
		}
		// The snapshot create waits on us: stop writes here.
		mount, err := ops.lookup(volume)
		if err != nil {
			log.Error(err, "quiesce: could not inspect host mounts; retrying shortly")
			return freezeRetry
		}
		if mount == nil {
			// No mounted file system on this node (staged but never
			// mounted, or already unmounted): nothing writes here, the
			// trivially consistent confirmation is the honest answer.
			log.Info("quiesce: volume's file system is not mounted on this node; confirming without freezing")
			return r.confirmQuiesce(ctx, volume, entry, "", watchdog)
		}
		if err := ops.freeze(*mount); err != nil {
			log.Error(err, "quiesce: FREEZE FAILED", "path", mount.Path)
			return r.confirmQuiesce(ctx, volume, entry,
				fmt.Sprintf("fsfreeze %s: %v", mount.Path, err), watchdog)
		}
		log.Info("quiesce: file system frozen", "path", mount.Path,
			"autoThaw", freeze.Deadline.Time.Format(time.RFC3339))
		return r.confirmQuiesce(ctx, volume, entry, "", watchdog)

	case actionExpiredThaw:
		// The request has run out of time (expired deadline, or another
		// node failed it).  Whatever this node stamped, if this request
		// ever led us to a FIFREEZE the superblock is frozen NOW - the
		// controller may have died before clearing anything, and a
		// freeze nobody clears must still not outlive the deadline.
		// Thaw immediately and say so exactly once per request window.
		if mem.autoThawed {
			return 0
		}
		thawed, err := r.ensureThawed(ctx, volume, ops, reason)
		if err != nil {
			return freezeRetry
		}
		mem.autoThawed = true
		freezeRequests.Store(volume.Name, mem)
		// Honest event: the ioctl only reports success when it really
		// unfroze a frozen superblock (an EINVAL "nothing frozen" reads
		// as thawed=false), so we never claim a thaw this node did not
		// perform.
		if thawed && r.recorder != nil {
			r.recorder.Eventf(volume, corev1.EventTypeWarning, "KubusanThawed",
				"node %s unfroze the file system: the freeze request of snapshot %s expired or was aborted"+
					" (hard auto-thaw deadline %s)",
				config.LocalNodeName, freeze.RequestedBy, freeze.Deadline.Time.Format(time.RFC3339))
		}
		return 0

	case actionDeletionThaw:
		// Teardown must never be held hostage by a freeze, so a failed
		// thaw is reported and we proceed: the request deadline stays
		// as the backstop for anything still frozen.
		if _, err := r.ensureThawed(ctx, volume, ops, reason); err != nil {
			log.Error(err, "quiesce: continuing volume teardown after failed thaw")
		}

	case actionEnsureThaw:
		// No request right now, but this node might be holding a
		// freeze: we saw one in this process (the controller released
		// it), or this is the volume's first pass since the manager
		// started (the sweep that catches a freeze surviving a crash).
		// The ioctl is a no-op unless the superblock really is frozen.
		if _, err := r.ensureThawed(ctx, volume, ops, reason); err != nil {
			return freezeRetry
		}
		// The released owner memory is consumed only now: a failed
		// thaw above keeps HadOwner set so the 5 s retry re-issues it
		// (round-2 review Q5).
		if freeze == nil {
			freezeRequests.Delete(volume.Name)
		}
	}

	volumesSeen.Store(volume.Name, struct{}{})
	return watchdog
}

// confirmQuiesce stamps this node's freeze confirmation (or failure)
// and keeps the watchdog armed; a status conflict is retried via the
// returned requeue rather than failing the whole volume reconcile.
func (r *VolumeNodeReconciler) confirmQuiesce(
	ctx context.Context,
	volume *v1alpha1.Volume,
	entry *v1alpha1.VolumeFreezeNode,
	failure string,
	watchdog time.Duration,
) time.Duration {
	now := metav1.Time{Time: freezeNow()}
	entry.Error = failure
	if failure == "" {
		entry.FrozenAt = &now
	}
	volume.Status.ObservedGeneration = volume.Generation
	if err := r.Status().Update(ctx, volume); err != nil {
		// A status conflict here is routine (the controller may clear or
		// rewrite the request concurrently) and the watchdog retries in a
		// moment - not operator-actionable, so deliberately not Error.
		log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)
		log.Info("quiesce: could not record the freeze confirmation; retrying shortly", "error", err.Error())
		return freezeRetry
	}
	return watchdog
}

// ensureThawed thaws the volume's superblock if mounted here and
// reports whether the ioctl actually unfroze anything.  FITHAW is a
// no-op on an unfrozen file system, so this is the universal "make sure
// nothing stays frozen" action.
func (r *VolumeNodeReconciler) ensureThawed(
	ctx context.Context,
	volume *v1alpha1.Volume,
	ops freezeOps,
	reason string,
) (bool, error) {
	log := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)
	mount, err := ops.lookup(volume)
	if err != nil {
		log.Error(err, "quiesce: could not inspect host mounts for the thaw-ensure")
		return false, err
	}
	if mount == nil {
		return false, nil
	}
	thawed, err := ops.thaw(*mount)
	if err != nil {
		log.Error(err, "quiesce: THAW FAILED; retrying before the request deadline",
			"path", mount.Path, "reason", reason)
		return false, err
	}
	if thawed {
		log.Info("quiesce: file system thawed", "path", mount.Path, "reason", reason)
	}
	return thawed, nil
}

// deadlineWake is the guaranteed watchdog requeue: just past the hard
// auto-thaw deadline, never negative.  The deadline itself is the
// controller-provided bound, so this can never drift.
func deadlineWake(deadline, now time.Time) time.Duration {
	d := deadline.Sub(now) + freezeWatchdogGrace
	if d < time.Second {
		return time.Second
	}
	return d
}
