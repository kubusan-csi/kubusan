// SPDX-License-Identifier: Apache-2.0

package lockd

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"

	"kubusan.io/kubusan/internal/common/commands"
)

// The keeper is tested entirely through its command seams: what matters
// for correctness is WHICH LVs get re-locked (only
// active LVs of shared VGs), that lockspaces are started before the LV
// locks, and that the walk ends on its own.

type keeperRecorder struct {
	mu         sync.Mutex
	lockSpaces []string
	lockStarts []string // "vg/lv"
}

type keeperFixture struct {
	vgs         []string
	shared      map[string]bool
	sharedErr   map[string]error
	active      map[string][]string
	activeErr   map[string]error
	startVGErr  map[string]error
	startLVErr  map[string]error // keyed "vg/lv"
	needsCheck  map[string]bool  // keyed "vg/lv": pool flagged needs-check
	needsErr    map[string]error // keyed "vg/lv": state unreadable
	superGone   map[string]bool  // keyed "vg/lv": metadata superblock reads zeros
	superErr    map[string]error // keyed "vg/lv": superblock state unreadable
	failFirst   int              // fail the first N calls of each mutating command
	rec         keeperRecorder
	callsLocked int
	callsLV     int
}

func newKeeperFixture() *keeperFixture {
	return &keeperFixture{
		shared:     map[string]bool{},
		sharedErr:  map[string]error{},
		active:     map[string][]string{},
		activeErr:  map[string]error{},
		startVGErr: map[string]error{},
		startLVErr: map[string]error{},
		needsCheck: map[string]bool{},
		needsErr:   map[string]error{},
		superGone:  map[string]bool{},
		superErr:   map[string]error{},
	}
}

func (f *keeperFixture) keeper() *leaseKeeper {
	return &leaseKeeper{
		devicesFiles: func() ([]string, error) { return f.vgs, nil },
		vgIsShared: func(vg string) (bool, error) {
			if err, ok := f.sharedErr[vg]; ok {
				return false, err
			}
			return f.shared[vg], nil
		},
		lockStartVG: func(vg string) (commands.Output, error) {
			f.rec.mu.Lock()
			f.callsLocked++
			n := f.callsLocked
			f.rec.lockSpaces = append(f.rec.lockSpaces, vg)
			f.rec.mu.Unlock()
			if n <= f.failFirst {
				return commands.Output{}, errors.New("lvmlockd not available")
			}
			if err, ok := f.startVGErr[vg]; ok {
				return commands.Output{}, err
			}
			return commands.Output{}, nil
		},
		activeLVs: func(vg string) ([]string, error) {
			if err, ok := f.activeErr[vg]; ok {
				return nil, err
			}
			return f.active[vg], nil
		},
		lockStartLV: func(vg, lv string) (commands.Output, error) {
			f.rec.mu.Lock()
			f.callsLV++
			n := f.callsLV
			f.rec.lockStarts = append(f.rec.lockStarts, vg+"/"+lv)
			f.rec.mu.Unlock()
			if n <= f.failFirst {
				return commands.Output{}, errors.New("lockspace not started")
			}
			if err, ok := f.startLVErr[vg+"/"+lv]; ok {
				return commands.Output{}, err
			}
			return commands.Output{}, nil
		},
		lvNeedsCheck: func(vg, lv string) (bool, error) {
			if err, ok := f.needsErr[vg+"/"+lv]; ok {
				return false, err
			}
			return f.needsCheck[vg+"/"+lv], nil
		},
		lvSuperblockGone: func(vg, lv string) (bool, string, error) {
			if err, ok := f.superErr[vg+"/"+lv]; ok {
				return false, "", err
			}
			return f.superGone[vg+"/"+lv], "", nil
		},
		interval:    time.Millisecond,
		quietPasses: 2,
		window:      5 * time.Second,
	}
}

func quiet() logr.Logger { return logr.Discard() }

// Shared VGs: the lockspace is started and every ACTIVE LV (and only
// those) gets re-locked.  Plain VGs are skipped without any command.
func TestKeeperReTakesLocksOfActiveLVs(t *testing.T) {
	f := newKeeperFixture()
	f.vgs = []string{"plain-vg", "shared-vg"}
	f.shared = map[string]bool{"plain-vg": false, "shared-vg": true}
	f.active = map[string][]string{"shared-vg": {"pool0", "lv-1", "lv-2"}}

	pending := f.keeper().pass(quiet())
	if pending != 0 {
		t.Fatalf("clean pass must report no pending work, got %d", pending)
	}
	if len(f.rec.lockSpaces) != 1 || f.rec.lockSpaces[0] != "shared-vg" {
		t.Fatalf("plain VGs must not get a lock-start: %v", f.rec.lockSpaces)
	}
	want := []string{"shared-vg/pool0", "shared-vg/lv-1", "shared-vg/lv-2"}
	if len(f.rec.lockStarts) != len(want) {
		t.Fatalf("lockstarts = %v, want %v", f.rec.lockStarts, want)
	}
	for i := range want {
		if f.rec.lockStarts[i] != want[i] {
			t.Fatalf("lockstarts = %v, want %v", f.rec.lockStarts, want)
		}
	}
}

// Nothing active anywhere: pass is clean, and the run loop terminates
// after the quiet passes instead of spinning until the window expires.
func TestKeeperStopsWhenNothingActive(t *testing.T) {
	f := newKeeperFixture()
	f.vgs = []string{"shared-vg"}
	f.shared = map[string]bool{"shared-vg": true}
	f.active = map[string][]string{"shared-vg": nil}

	done := make(chan struct{})
	k := f.keeper()
	go func() { k.run(context.Background(), quiet()); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("keeper did not stop after the quiet passes")
	}
	if len(f.rec.lockStarts) != 0 {
		t.Fatalf("nothing is active, nothing must be lock-started: %v", f.rec.lockStarts)
	}
}

// A VG that cannot be read (LUN still settling) counts as pending: the
// walk stays alive and retries it on the next pass.
func TestKeeperRetriesUnreadableVG(t *testing.T) {
	f := newKeeperFixture()
	f.vgs = []string{"shared-vg"}
	f.sharedErr = map[string]error{"shared-vg": errors.New("cannot read")}

	if pending := f.keeper().pass(quiet()); pending == 0 {
		t.Fatal("an unreadable VG must count as pending")
	}
	if len(f.rec.lockSpaces) != 0 {
		t.Fatalf("no command may run against an unreadable VG: %v", f.rec.lockSpaces)
	}
}

// Lockspaces before LV locks: while the lockspace start fails, no LV
// re-lock is attempted (the daemon would refuse them anyway), and the
// pass keeps pending so the walk retries.
func TestKeeperWaitsForLockspace(t *testing.T) {
	f := newKeeperFixture()
	f.vgs = []string{"shared-vg"}
	f.shared = map[string]bool{"shared-vg": true}
	f.active = map[string][]string{"shared-vg": {"lv-1"}}
	f.startVGErr = map[string]error{"shared-vg": errors.New("lock manager sanlock is not running")}

	if pending := f.keeper().pass(quiet()); pending == 0 {
		t.Fatal("a failing lockspace start must keep the walk alive")
	}
	if len(f.rec.lockStarts) != 0 {
		t.Fatalf("no LV locks before the lockspace is up: %v", f.rec.lockStarts)
	}
}

// The walk bounds itself even on a permanently broken node: with an
// error that never clears, run() returns when the window expires.
func TestKeeperWindowBoundsTheWalk(t *testing.T) {
	f := newKeeperFixture()
	f.vgs = []string{"shared-vg"}
	f.sharedErr = map[string]error{"shared-vg": errors.New("still broken")}

	k := f.keeper()
	k.window = 100 * time.Millisecond
	start := time.Now()
	k.run(context.Background(), quiet())
	if time.Since(start) > 3*time.Second {
		t.Fatal("run did not return when the window expired")
	}
}

// Cancellation (pod shutdown mid-recovery) ends the walk promptly.
func TestKeeperStopsOnContext(t *testing.T) {
	f := newKeeperFixture()
	f.vgs = []string{"shared-vg"}
	f.sharedErr = map[string]error{"shared-vg": errors.New("still broken")}

	k := f.keeper()
	k.window = time.Hour
	k.interval = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { k.run(ctx, quiet()); close(done) }()
	time.Sleep(80 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not return on cancel")
	}
}

// Issue #165: a thin pool whose metadata carries the needs-check flag
// must never receive the keeper's "--activate ey" re-lock - with the
// driver's validation-skipping settings that is the silent-mapping-loss
// shape of the incident.  It stays pending (loud) instead; the other
// LVs are re-locked normally.
func TestKeeperRefusesNeedsCheckPool(t *testing.T) {
	f := newKeeperFixture()
	f.vgs = []string{"shared-vg"}
	f.shared = map[string]bool{"shared-vg": true}
	f.active = map[string][]string{"shared-vg": {"pool0", "lv-1"}}
	f.needsCheck = map[string]bool{"shared-vg/pool0": true}

	pending := f.keeper().pass(quiet())
	if pending == 0 {
		t.Fatal("a needs-check pool must keep the walk alive")
	}
	for _, s := range f.rec.lockStarts {
		if s == "shared-vg/pool0" {
			t.Fatalf("needs-check pool must not be re-locked: %v", f.rec.lockStarts)
		}
	}
	if len(f.rec.lockStarts) != 1 || f.rec.lockStarts[0] != "shared-vg/lv-1" {
		t.Fatalf("the other LVs must still be re-locked: %v", f.rec.lockStarts)
	}
}

// An unreadable needs-check state ("unknown", e.g. a lockspace still
// settling) is treated like needs-check: never activate blind.
func TestKeeperRetriesUnreadableNeedsCheck(t *testing.T) {
	f := newKeeperFixture()
	f.vgs = []string{"shared-vg"}
	f.shared = map[string]bool{"shared-vg": true}
	f.active = map[string][]string{"shared-vg": {"pool0"}}
	f.needsErr = map[string]error{"shared-vg/pool0": errors.New("lock start in progress")}

	pending := f.keeper().pass(quiet())
	if pending == 0 {
		t.Fatal("an unreadable needs-check state must keep the walk alive")
	}
	if len(f.rec.lockStarts) != 0 {
		t.Fatalf("no LV locks while the needs-check state is unreadable: %v", f.rec.lockStarts)
	}
}

// Issue #165, the shape lv_attr cannot show: a thin pool whose dm-thin
// superblock reads all zeros must never receive the keeper's
// "--activate ey" re-lock (should it have lost its activation, the
// reload would silently reformat the metadata).  It stays pending
// (loud) while the other LVs are re-locked normally.
func TestKeeperRefusesZeroSuperblockPool(t *testing.T) {
	f := newKeeperFixture()
	f.vgs = []string{"shared-vg"}
	f.shared = map[string]bool{"shared-vg": true}
	f.active = map[string][]string{"shared-vg": {"pool0", "lv-1"}}
	f.superGone = map[string]bool{"shared-vg/pool0": true}

	pending := f.keeper().pass(quiet())
	if pending == 0 {
		t.Fatal("a pool with a zeroed metadata superblock must keep the walk alive")
	}
	for _, s := range f.rec.lockStarts {
		if s == "shared-vg/pool0" {
			t.Fatalf("zero-superblock pool must not be re-locked: %v", f.rec.lockStarts)
		}
	}
	if len(f.rec.lockStarts) != 1 || f.rec.lockStarts[0] != "shared-vg/lv-1" {
		t.Fatalf("the other LVs must still be re-locked: %v", f.rec.lockStarts)
	}
}

// An unreadable superblock state is retried (pending), never re-locked
// blind - same rule as the needs-check read.
func TestKeeperRetriesUnreadableSuperblock(t *testing.T) {
	f := newKeeperFixture()
	f.vgs = []string{"shared-vg"}
	f.shared = map[string]bool{"shared-vg": true}
	f.active = map[string][]string{"shared-vg": {"pool0"}}
	f.superErr = map[string]error{"shared-vg/pool0": errors.New("cannot open the PV")}

	pending := f.keeper().pass(quiet())
	if pending == 0 {
		t.Fatal("an unreadable superblock state must keep the walk alive")
	}
	if len(f.rec.lockStarts) != 0 {
		t.Fatalf("no LV locks while the superblock state is unreadable: %v", f.rec.lockStarts)
	}
}

// Issue #354: the run loop releases circular loop relics (loops backed
// by this node's kubusan dm targets - the migration teardown residue
// that wedged `lvchange --activate ey` in D behind P_global) BEFORE the
// pass' LVM verbs, once per pass; the production seam is rate-limited
// inside commands, and the nil seam (unit fixtures) skips the sweep.
func TestKeeperSweepsLoopRelicsBeforeItsLvmVerbs(t *testing.T) {
	f := newKeeperFixture()
	f.vgs = []string{"shared-vg"}
	f.shared = map[string]bool{"shared-vg": true}

	k := f.keeper()
	var seq []string
	k.releaseLoops = func() []string {
		seq = append(seq, "sweep")
		return nil
	}
	origLockStart := k.lockStartVG
	k.lockStartVG = func(vg string) (commands.Output, error) {
		seq = append(seq, "lockstart")
		return origLockStart(vg)
	}

	k.run(context.Background(), quiet())

	// Two quiet passes end the walk; each must open with the sweep.
	want := []string{"sweep", "lockstart", "sweep", "lockstart"}
	if len(seq) != len(want) {
		t.Fatalf("sequence = %v, want %v", seq, want)
	}
	for i := range want {
		if seq[i] != want[i] {
			t.Fatalf("sequence = %v, want %v", seq, want)
		}
	}
}
