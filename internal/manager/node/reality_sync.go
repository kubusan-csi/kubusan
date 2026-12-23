// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"strings"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/common/dm"
	"kubusan.io/kubusan/internal/manager/common/util"

	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Reality-sync for the dm wrapper of a thin Volume (recovery recommendations 1
// and 1c in docs/4-power-failure-spike.md).
//
// The power-failure spike observed (S4, NF-11) that a hard crash during an
// online expansion can leave the host holding a kubusan-lower device that is
// SUSPENDED with a "0 N zero" placeholder table while the backing thin LV is
// smaller than the sizes recorded in the CRs.  Consumer I/O against such a
// device hangs forever, and a plain load/resume of the correct linear table
// keeps failing with EINVAL as long as the LV is too small.  Manual
// "lvresize to spec + next reconcile" healed it, which is exactly the two
// steps this pass automates, in order:
//
//  1. resize-before-table: the backing LV is grown to the demanded size
//     (ensureThinLvSize) before any linear table is loaded or resumed, and
//  2. tear-down-and-rebuild: a SUSPENDED or zero-table device that should be
//     active is removed so the normal attach flow rebuilds it fresh from LVM
//     reality, instead of waiting on the wedged one.
//
// The pass runs inside the regular reconcile flow (reconcileThinAttaching),
// which already re-runs on every watch event and on controller restart, so no
// extra timers are needed: after a crash boot the first attach reconcile
// converges.  Async expansion (#29) makes this outcome rare; this pass is
// what turns that convergence from incidental into guaranteed.

// lowerSyncAction is the outcome of comparing the dm device state with LVM
// reality for one attaching volume.
type lowerSyncAction int

const (
	// actionProceed: reality is consistent (or there is no device yet);
	// continue with the normal create/load/resume flow.
	actionProceed lowerSyncAction = iota
	// actionResizeThenTable: the device is healthy but the backing LV is
	// smaller than demanded; ensureThinLvSize on the normal path grows it
	// before the tables are (re)loaded.
	actionResizeThenTable
	// actionRebuild: the device is wedged (SUSPENDED or still on the zero
	// placeholder) while the LV exists; tear it down and rebuild it from
	// LVM reality.
	actionRebuild
	// actionWait: the device is wedged and the backing LV is not even
	// present; do not tear down over missing storage, wait for reality.
	actionWait
)

func (a lowerSyncAction) String() string {
	switch a {
	case actionProceed:
		return "proceed"
	case actionResizeThenTable:
		return "resize-then-table"
	case actionRebuild:
		return "rebuild"
	case actionWait:
		return "wait"
	}
	return fmt.Sprintf("lowerSyncAction(%d)", int(a))
}

// realitySyncOptions carries the reconcile context that reality-sync must
// respect: who owns the backing LV right now, and whether an expansion is
// mid-flight.  Both are issue #58 guards against AUTO-REPAIR racing the
// driver's own in-place reload mechanisms.  HandoffPending is the guard
// against AUTO-REPAIR wounding a live consumer in the middle of an
// activation hand-off.
type realitySyncOptions struct {
	// NbdClient is true when another node owns the backing LV activation
	// and this node consumes the volume through an NBD client.
	NbdClient bool

	// HandoffPending is true while this node has claimed the activation
	// but the backing LV is not recorded active here yet: the volume is
	// mid activation hand-off onto this node.
	HandoffPending bool

	// ExpansionPending is true while the recorded blob size (thin LV
	// status) has grown past what the Volume status publishes.
	ExpansionPending bool
}

// lowerSyncInput captures everything the decision needs; all fields are
// observations (dmsetup status + lvs + CR sizes). The function performs no
// I/O so it can be exercised with a table.
type lowerSyncInput struct {
	// kubusan-lower device state (from dm.GetStatus)
	DeviceExists bool
	Suspended    bool
	ZeroTable    bool

	// backing thin LV reality
	LvPresent bool
	// LvSizeBytes is 0 when the local LV could not be consulted: there is
	// no device yet, or the activation is not this node's to know (NBD
	// client, activation hand-off in flight).
	LvSizeBytes int64

	// sizes the CRs demand: thinPoolLv status + Volume spec
	RecordedBytes int64
	SpecBytes     int64

	// NbdClient is true when the backing LV is activated on another node
	// and this node consumes it through an NBD client (issue #58).
	NbdClient bool

	// HandoffPending is true while this node has claimed the activation of
	// the backing LV but the LV is not recorded active here yet: the volume
	// is mid activation hand-off onto this node.
	HandoffPending bool

	// ExpansionPending is true while the recorded blob size has grown
	// past what the Volume status publishes: an online expansion is
	// still converging through the watch-driven flow (issue #58).
	ExpansionPending bool
}

// decideLowerSync is the pure decision core of the reality-sync pass and the
// single place where the #58/#60/#73 guards are implemented: realitySyncLower
// only collects observations and acts on the returned action, so a guard can
// never live in one half and silently drift in the other.
//
// Normal provisioning must not regress: before the first dm.Create there is
// no device at all, and the zero placeholder table that Create() leaves behind
// until Resume() is correct behavior in that flow.  A device that still shows
// the placeholder (or is suspended) while the volume is (re)attaching can
// therefore only come from a crash in the middle of the create/expand/suspend
// machinery, and gets rebuilt.
func decideLowerSync(in lowerSyncInput) lowerSyncAction {
	desired := in.RecordedBytes
	if in.SpecBytes > desired {
		desired = in.SpecBytes
	}

	switch {
	case !in.DeviceExists:
		// Nothing to reconcile: the normal create path (zero placeholder
		// until the resume at the end of this reconcile) is correct.
		return actionProceed
	case in.NbdClient && (in.Suspended || in.ZeroTable):
		// Issue #58: on an NBD client node a suspended or zero-table
		// lower device is the driver's own stale-export transition:
		// reconcileThinNBDCleanup suspends the stack and drops the NBD
		// connection, and the attach flow below reconnects and reloads
		// the tables in place (dmsetup load/resume works on the live
		// device).  Tearing down is wrong here: a live block consumer
		// pins the dm stack (kubelet never re-binds a published block
		// device), so the remove fails EBUSY and AUTO-REPAIR fights the
		// pending watch-driven reload in a tight loop.
		return actionProceed
	case in.HandoffPending && (in.Suspended || in.ZeroTable):
		// Hand-off pending: this node has claimed the activation but the
		// backing LV is not active here yet -- the dm stack is in the
		// transitional state the issue #60 drain handshake put it in
		// (suspend the upper, drop the lower onto the zero placeholder,
		// disconnect the NBD client).  A live consumer on this node holds
		// the upper device open and its I/O is QUEUED on the suspended
		// queue, which is the designed bounded I/O pause of a hand-off.
		// Rebuilding here is what turned that pause into EIO: the
		// teardown of an open device leaves the holder facing an error
		// table until the resume lands.  There is also nothing to rebuild
		// FROM: the LV is still activated on the outgoing owner.  Waiting
		// is correct, and the next reconcile (thin LV active here, issue
		// #60 step 3) resumes onto the local device in place.
		return actionProceed
	case (in.Suspended || in.ZeroTable) && !in.LvPresent:
		// Wedged device but no backing LV to rebuild from: refuse to
		// tear down over missing storage and wait for the next pass.
		return actionWait
	case in.Suspended || in.ZeroTable:
		if in.ExpansionPending {
			// Issue #58: the online expansion still converges through
			// the watch-driven flow (export recreate, client reconnect,
			// in-place dm reload).  Rebuilding over the top of it races
			// that flow; the normal path's ensureThinLvSize + Resume
			// reload the correct linear table on this same reconcile.
			return actionProceed
		}
		// Crash-wedged state (docs/4 S4): explicit LV-reality rebuild.
		// This also covers "LV at (or above) spec size with a stale
		// zero/suspended table": the rebuild reloads the correct linear
		// table from the current LV.
		return actionRebuild
	case in.LvSizeBytes > 0 && in.LvSizeBytes < desired:
		// Healthy device, lagging LV: resize-before-table on the normal
		// path (ensureThinLvSize runs before every table load/resume).
		return actionResizeThenTable
	default:
		return actionProceed
	}
}

// lvmLvGone reports whether an LVM command failed because the LV (or its VG)
// is not there; the "ailed to find" convention covers both "Failed to find"
// and "failed to find" spellings of LVM's "Failed to find logical volume" /
// "Failed to find volume group" messages, and matches the idempotent command
// wrappers in internal/common/commands as well as thinLvExistsOnStorage.
func lvmLvGone(err error, output []byte) bool {
	return strings.Contains(err.Error(), "ailed to find") ||
		strings.Contains(string(output), "ailed to find")
}

// realitySyncLower inspects the volume's kubusan-lower device against LVM
// reality before the device is (re)created and resumed by the attach flow.
// When it reports tornDown, the wedged device has been removed (after first
// growing the backing LV, keeping the resize-before-table ordering) and the
// caller must treat the device as new so dm.Create rebuilds it and the stale
// block-staging symlink handling runs.
//
// When it instead reports repairInPlace, AUTO-REPAIR left a wedged device
// that somebody is holding open on this node and the attach flow must heal
// it with an in-place table reload -- and that reload MUST then go through
// dm.RepairReloadTables (issue #596 flush-before-table rule: a flushing
// suspend precedes every table swap, or writeback the consumer was already
// told "OK" about dies silently).  The two flags are mutually exclusive.
func realitySyncLower(
	ctx context.Context,
	volume *v1alpha1.Volume,
	thinLvName string,
	recordedBytes int64,
	opts realitySyncOptions,
) (tornDown bool, repairInPlace bool, err error) {
	log := log.FromContext(ctx).WithValues(
		"nodeName", config.LocalNodeName, "lv", volume.Spec.VgName+"/"+thinLvName)

	// Data collection only -- every decision, including the issue #58/#60
	// guards, belongs to decideLowerSync.  The local-LVM consultation below
	// is not a decision about the dm device either: it is about whether
	// local LVM is even a source of truth here.  Before the first device
	// exists there is nothing to compare against, and while the activation
	// lives on another node (NBD client) or is mid hand-off onto this one,
	// lvs on this host does not describe the reality any rebuild would
	// rebuild from -- the LV is activated elsewhere.
	status, err := dm.GetStatus(ctx, volume.Name)
	if err != nil {
		return false, false, err
	}
	in := lowerSyncInput{
		DeviceExists:     status.Exists,
		Suspended:        status.Suspended,
		ZeroTable:        status.ZeroTable,
		RecordedBytes:    recordedBytes,
		SpecBytes:        volume.Spec.SizeBytes,
		NbdClient:        opts.NbdClient,
		HandoffPending:   opts.HandoffPending,
		ExpansionPending: opts.ExpansionPending,
	}
	if status.Exists && !opts.NbdClient && !opts.HandoffPending {
		lvSize, err := commands.LvmSize(volume.Spec.VgName, thinLvName)
		if err != nil {
			if !lvmLvGone(err, nil) {
				return false, false, err
			}
		} else {
			in.LvPresent = true
			in.LvSizeBytes = lvSize
		}
	}

	action := decideLowerSync(in)

	switch action {
	case actionProceed:
		// Loud about every transition we are deliberately leaving alone
		// (issue #58/#60), so a real wedge is never silently ignored.
		if status.Exists && (status.Suspended || status.ZeroTable) {
			switch {
			case in.NbdClient:
				log.Info("reality-sync: leaving suspended/zero dm device in place; this node is an NBD client and the attach flow reloads the tables in place after reconnecting",
					"suspended", status.Suspended, "zeroTable", status.ZeroTable)
			case in.HandoffPending:
				log.Info("reality-sync: leaving suspended/zero dm device in place; this node claimed the activation but the backing LV is not active here yet (activation hand-off in flight)",
					"suspended", status.Suspended, "zeroTable", status.ZeroTable)
			case in.ExpansionPending:
				log.Info("reality-sync: leaving suspended/zero dm device in place; an online expansion is still converging and will reload the tables in place",
					"suspended", status.Suspended, "zeroTable", status.ZeroTable,
					"recordedBytes", recordedBytes, "statusBytes", volume.Status.SizeBytes)
			}
		}
		return false, false, nil

	case actionResizeThenTable:
		// Healthy device over a lagging LV: nothing to do here.  The
		// ensureThinLvSize call on the normal path runs before every table
		// load/resume, so the resize-before-table ordering holds.
		return false, false, nil

	case actionWait:
		log.Info("reality-sync: dm device is wedged but the backing LV is gone; waiting",
			"suspended", status.Suspended, "zeroTable", status.ZeroTable)
		return false, false, util.NewWatchPending("waiting for backing LV before dm device rebuild")

	case actionRebuild:
		// Loud: this is the automated version of the manual lvresize +
		// teardown that the spike had to apply to heal the S4 wedge.
		log.Error(fmt.Errorf("dm lower is suspended=%t zero-table=%t while the volume is attaching (LV size %d bytes)",
			status.Suspended, status.ZeroTable, in.LvSizeBytes),
			"reality-sync: AUTO-REPAIR rebuilding wedged dm device from LVM reality",
			"recordedBytes", recordedBytes, "specBytes", volume.Spec.SizeBytes)

		// Resize before touching any table: the fresh device must be
		// resumable onto the LV at the demanded size.
		if _, err := ensureThinLvSize(ctx, volume.Spec.VgName, thinLvName, recordedBytes, volume.Spec.SizeBytes); err != nil {
			log.Error(err, "reality-sync: AUTO-REPAIR failed to grow backing LV before rebuild")
			return false, false, err
		}

		// NEVER tear down a device somebody is using.
		// "dmsetup remove --force" on an open device does not politely
		// fail -- it takes the mapped device away from its holders, who
		// then face an error target: the consumer's I/O turns into
		// "Buffer I/O error" (EIO) until a resume reloads a real table.
		// That is exactly the wound the activation hand-off must not
		// inflict (measured ~13 s of EIO for 26 writes in lab3), and the
		// teardown is only ever a convenience: the caller's create/resume
		// flow loads the correct linear table onto the existing device in
		// place, which heals a wedge without disturbing anyone holding it
		// open.  An unreadable open count means uncertainty, and
		// uncertainty means somebody may be holding the volume.
		//
		// Issue #596: the in-place reload that replaces the teardown here
		// runs on a device whose queue may still hold writes the consumer
		// was acknowledged for.  It must NOT be a bare load + resume
		// --noflush -- report repairInPlace so the caller reloads through
		// dm.RepairReloadTables, which fronts every table swap with a
		// flushing suspend (dmsetup suspend without --noflush).
		if open, err := dm.OpenCount(volume.Name); err != nil || open > 0 {
			log.Info("reality-sync: AUTO-REPAIR leaving the wedged device in place, it is open on this node; reloading its tables in place instead",
				"openCount", open, "openCountError", fmt.Sprint(err))
			return false, true, nil
		}
		if err := dm.Remove(ctx, volume.Name); err != nil {
			// Issue #58: a live consumer can pin the dm stack (kubelet
			// never re-binds a published block volume), so the teardown
			// may legitimately fail with EBUSY.  The removal is only a
			// convenience: the backing LV has just been grown, and the
			// caller's create/resume flow loads the correct linear table
			// onto the existing device in place, which heals the wedge
			// without disturbing anyone holding it open.
			//
			// Issue #596: a remove that fails EBUSY raced an opener onto
			// a device that was closed at probe time -- its queue can
			// hold acknowledged writeback right now, so this fallback
			// takes the same flush-before-table reload as the open
			// branch above.  (A remove that SUCCEEDS needs no flush
			// here: dmsetup's own remove ioctl suspends and waits for
			// in-flight I/O before it destroys anything.)
			log.Error(err, "reality-sync: AUTO-REPAIR could not remove the wedged dm device; reloading its tables in place instead")
			return false, true, nil
		}
		return true, false, nil

	default:
		return false, false, nil
	}
}
