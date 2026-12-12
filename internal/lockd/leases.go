// SPDX-License-Identifier: Apache-2.0

package lockd

import (
	"context"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"kubusan.io/kubusan/internal/common/commands"
)

// Lease re-acquisition
// ---------------------------------
//
// When the lock stack restarts, the LVs this node still has ACTIVE do
// NOT restart their leases: the old lvmlockd/sanlock pair released them
// on exit (or stopped renewing them), while the dm devices - and with
// them the write path of every workload on this node - stay exactly
// where they were.  The node controllers' activation code only ever
// takes the lock while ACTIVATING ("--activate ey"), so nothing would
// ever take it back for an activation that is already running.  From
// then on the volume is unguarded: a forced takeover or a handoff
// misunderstanding could activate it on a second node while this one
// still writes - two writers.
//
// The keeper closes that hole where it originates: the supervisor that
// (re)starts the daemons knows it just lost every lease the host had,
// so it walks the node's shared VGs and re-takes the lock of every
// active LV with "lvchange --activate ey" (see commands.LvmLvLockStart:
// for an already-active, healthy LV the activation is a no-op while the
// locking layer re-acquires the persistent lock - the half that must
// come back).  For anything ELSE the same command is a real activation,
// so the keeper never issues it for a pool whose metadata carries the
// needs-check warning (see pass; issue #165).
// The lockspace is started first
// (the lock daemon grants per-LV locks only inside a started lockspace),
// with the same idempotent vgchange --lock-start the node controller's
// LockspaceStarter uses - both paths are level-triggered, doing the
// work twice is harmless and doing it here removes the dependency on
// the node pod's 30 s pass cycle after a lockd restart.
//
// The keeper stops on its own: three consecutive passes that see no
// active LVs and hit no error end the walk (the node is done catching
// up); a hard window bounds it even on a node whose storage keeps
// failing, because past that point the node controllers' per-operation
// locking is the right mechanism again and hammering a broken host
// would only add noise.  It deliberately does NOT re-take anything
// while standing by behind a host-managed daemon: that daemon never
// lost its view, and the host's own tooling owns the situation.
const (
	// leaseKeeperInterval between passes.  Cheap (one vgs/lvs pair plus
	// the re-lock calls), short enough that the lease of a volume
	// that survived a lockd restart is back within seconds.
	leaseKeeperInterval = 5 * time.Second

	// leaseKeeperWindow bounds the whole walk (see the type doc).
	leaseKeeperWindow = 10 * time.Minute

	// leaseKeeperQuietPasses consecutive clean passes end the walk.
	leaseKeeperQuietPasses = 3
)

// leaseKeeper walks the node's shared VGs and re-takes the leases of
// the active LVs.  Zero-value fields select the production command
// implementations; unit tests inject stubs.
type leaseKeeper struct {
	// devicesFiles lists the VG names this node is supposed to serve
	// (the per-VG devices files on the host - the only VG discovery
	// available without API access).
	devicesFiles func() ([]string, error)
	// vgIsShared answers whether a VG is lvmlockd-managed (plain VGs
	// are nobody's lease: skipped silently, like everywhere else).
	vgIsShared func(vgName string) (bool, error)
	// lockStartVG idempotently starts the VG's lockspace.
	lockStartVG func(vgName string) (commands.Output, error)
	// activeLVs lists the VG's LVs that are active on this node.
	activeLVs func(vgName string) ([]string, error)
	// lockStartLV idempotently takes the LV's lock (never activates).
	lockStartLV func(vgName, lvName string) (commands.Output, error)
	// lvNeedsCheck reports a thin pool whose metadata carries the
	// needs-check flag; such pools never receive the keeper's
	// "--activate ey" re-lock (see pass; issue #165).
	lvNeedsCheck func(vgName, lvName string) (bool, error)
	// lvSuperblockGone reports a thin pool whose dm-thin superblock
	// reads all zeros - the damage shape lv_attr cannot show and a
	// raced fresh activation would silently reformat (issue #165; see
	// commands.LvmThinPoolSuperblockGone for why the full thin_check
	// stays on the controller's activation path).
	lvSuperblockGone func(vgName, lvName string) (bool, string, error)
	// releaseLoops sweeps the issue #354 circular loop relics (loops
	// backed by this node's kubusan dm targets) before the keeper's
	// LVM verbs run - the `lvchange --activate ey` re-locks were the
	// commands that wedged in D behind P_global in the rc2 incident.
	// The production seam is the rate-limited
	// commands.MaybeDetachDmBackedLoops; nil (unit-constructed keepers)
	// skips the sweep.
	releaseLoops func() []string

	// test seams
	interval    time.Duration
	window      time.Duration
	quietPasses int
}

func newLeaseKeeper() *leaseKeeper {
	return &leaseKeeper{
		devicesFiles:     commands.LvmDevicesFiles,
		vgIsShared:       commands.LvmVGIsShared,
		lockStartVG:      commands.LvmLockStart,
		activeLVs:        commands.LvmActiveLVs,
		lockStartLV:      commands.LvmLvLockStart,
		lvNeedsCheck:     commands.LvmThinPoolNeedsCheck,
		lvSuperblockGone: commands.LvmThinPoolSuperblockGone,
		releaseLoops:     commands.MaybeDetachDmBackedLoops,
	}
}

// run loops passes until the node is caught up, the window expires, or
// ctx ends.  It never returns an error to its caller: like every other
// supervisor-side helper, degraded lock recovery degrades to log lines
// (the node controllers keep reporting per-VG through their events).
func (k *leaseKeeper) run(ctx context.Context, logger logr.Logger) {
	logger = logger.WithName("lease-keeper")
	interval := k.interval
	if interval <= 0 {
		interval = leaseKeeperInterval
	}
	window := k.window
	if window <= 0 {
		window = leaseKeeperWindow
	}
	quietNeeded := k.quietPasses
	if quietNeeded <= 0 {
		quietNeeded = leaseKeeperQuietPasses
	}
	deadline := time.Now().Add(window)
	quiet := 0

	for {
		// Issue #354: before this pass' LVM verbs (the `lvchange
		// --activate ey` re-locks were the observed wedge victims),
		// sweep circular loop relics off the node.  Rate-limited inside
		// commands; failures are logged there and never fail a pass.
		if k.releaseLoops != nil {
			if released := k.releaseLoops(); len(released) > 0 {
				logger.Info("released circular loop relics before the lease pass",
					"loops", released)
			}
		}
		pending := k.pass(logger)
		if pending == 0 {
			quiet++
			if quiet >= quietNeeded {
				logger.Info("all active LVs on this node hold their leases again")
				return
			}
		} else {
			quiet = 0
		}
		if !time.Now().Before(deadline) {
			logger.Info("lease re-acquisition window expired; the node controllers' "+
				"activation paths and their events take over from here",
				"window", window.String())
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// pass re-takes the leases of this node's active LVs and reports the
// number of VGs/LVs that still need attention (errors included, so a
// lockspace the keeper could not start keeps the walk alive).
func (k *leaseKeeper) pass(logger logr.Logger) int {
	if k.devicesFiles == nil {
		k.devicesFiles = commands.LvmDevicesFiles
	}
	if k.vgIsShared == nil {
		k.vgIsShared = commands.LvmVGIsShared
	}
	if k.lockStartVG == nil {
		k.lockStartVG = commands.LvmLockStart
	}
	if k.activeLVs == nil {
		k.activeLVs = commands.LvmActiveLVs
	}
	if k.lockStartLV == nil {
		k.lockStartLV = commands.LvmLvLockStart
	}
	if k.lvNeedsCheck == nil {
		k.lvNeedsCheck = commands.LvmThinPoolNeedsCheck
	}
	if k.lvSuperblockGone == nil {
		k.lvSuperblockGone = commands.LvmThinPoolSuperblockGone
	}

	vgs, err := k.devicesFiles()
	if err != nil {
		logger.Error(err, "could not list the per-VG devices files on the host; will retry")
		return 1
	}

	pending := 0
	for _, vg := range vgs {
		shared, err := k.vgIsShared(vg)
		if err != nil {
			// Unknown (VG not visible yet - the LUN may still be
			// settling after a lockd restart) counts as pending: the
			// leases cannot be verified before the VG can be read.
			logger.V(1).Info("cannot read the VG during lease re-acquisition; will retry",
				"vg", vg, "err", err.Error())
			pending++
			continue
		}
		if !shared {
			continue
		}

		// The lockspace first: per-LV locks live inside it.  Idempotent,
		// and an already-started lockspace (the node controller won the
		// race) exits 0.
		if output, err := k.lockStartVG(vg); err != nil {
			logger.Info("could not (re-)start the lockspace during lease re-acquisition; will retry",
				"vg", vg, "output", truncate(string(output.Combined)))
			pending++
			continue
		}

		lvs, err := k.activeLVs(vg)
		if err != nil {
			logger.Info("could not list the active LVs during lease re-acquisition; will retry",
				"vg", vg, "err", err.Error())
			pending++
			continue
		}
		for _, lv := range lvs {
			// The re-take rides on "lvchange --activate ey".  For a thin
			// pool that flag is not inert when its metadata carries the
			// needs-check warning: the driver's activation settings skip
			// validation and the kernel would come back with an
			// unvalidated pool - the silent-mapping-loss shape of
			// issue #165.  Refuse (loudly) until an operator repairs the
			// metadata; an LV whose state cannot be read is treated the
			// same way, because "unknown" is exactly what a lockspace
			// still settling reports.
			needsCheck, err := k.lvNeedsCheck(vg, lv)
			if err != nil {
				logger.Info("could not read the needs-check state of an active LV; will retry",
					"vg", vg, "lv", lv, "err", err.Error())
				pending++
				continue
			}
			if needsCheck {
				logger.Error(nil, "REFUSING to re-take the lock of a thin pool flagged needs-check: "+
					"activating it without metadata validation can silently drop its mappings; "+
					"run a full thin_check and repair the pool, then restart the lockd pod",
					"vg", vg, "lv", lv)
				pending++
				continue
			}
			// The damage shape lv_attr cannot show: a dm-thin
			// superblock that reads all zeros.  Should this LV have
			// lost its activation between the listing and this
			// re-take, "--activate ey" would reload it from that
			// superblock - and the kernel would format a fresh empty
			// metadata set over the old one (issue #165).  The cheap
			// zero-guard is sound on active pools; the full thin_check
			// belongs to the node controller's activation path.
			gone, why, err := k.lvSuperblockGone(vg, lv)
			if err != nil {
				logger.Info("could not read the metadata superblock of an active LV; will retry",
					"vg", vg, "lv", lv, "err", err.Error())
				pending++
				continue
			}
			if gone {
				logger.Error(nil, "REFUSING to re-take the lock of a thin pool whose metadata superblock reads all zeros: "+
					"a fresh activation from it would silently reformat the metadata and drop every mapping; "+
					"run a full thin_check and repair the pool, then restart the lockd pod ("+why+")",
					"vg", vg, "lv", lv)
				pending++
				continue
			}
			if output, err := k.lockStartLV(vg, lv); err != nil {
				// A deactivate that raced the listing lands here ("not
				// active"); it is gone by the next pass.  Anything else
				// keeps the walk alive until it succeeds.
				logger.Info("could not re-take the lock of an active LV; will retry",
					"vg", vg, "lv", lv, "output", truncate(string(output.Combined)))
				pending++
				continue
			}
			logger.V(1).Info("lock held for active LV", "vg", vg, "lv", lv)
		}
	}
	return pending
}

// truncate keeps command output short enough for one log line.
func truncate(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		return s[:300] + "..."
	}
	return s
}
