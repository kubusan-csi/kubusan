// SPDX-License-Identifier: Apache-2.0

package node

// Internal tests for the issue #652 write-rate recorder: fixture
// procfs/sysfs trees and a fake clock, the same convention as
// blockio_test.go.  Sampling happens on WriteRate calls - the loops
// therefore call it every pass, like the probe and the pool poller
// do - and rates are asserted in bytes/s against per-minute
// increments.

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	rateMiB = int64(1) << 20
	// rateSampleGap mirrors a slow pool poll for the fixtures.
	rateSampleGap = time.Minute
)

// rateEnv drives the recorder against a fixture tree and a fake clock.
type rateEnv struct {
	t     *testing.T
	proc  string // <root>/proc/diskstats
	sys   string // <root>/sys
	clock time.Time
	rec   *vgWriteRateRecorder
	// pvs/pvsErr are mutable so a test can flip the `pvs` answer.
	pvs    []string
	pvsErr error
}

func newRateEnv(t *testing.T, pvs ...string) *rateEnv {
	t.Helper()
	root := t.TempDir()
	e := &rateEnv{
		t:     t,
		proc:  filepath.Join(root, "proc", "diskstats"),
		sys:   filepath.Join(root, "sys"),
		clock: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC),
		pvs:   pvs,
	}
	e.rec = &vgWriteRateRecorder{
		ProcRoot: filepath.Join(root, "proc"),
		SysRoot:  e.sys,
		ReadPVNames: func(string) ([]string, error) {
			if e.pvsErr != nil {
				return nil, e.pvsErr
			}
			return e.pvs, nil
		},
		Now: func() time.Time { return e.clock },
	}
	return e
}

// set rewrites /proc/diskstats with one line per row: name ->
// cumulative written bytes (the kernel's sector counter).
func (e *rateEnv) set(rows map[string]uint64) {
	e.t.Helper()
	lines := make([]string, 0, len(rows))
	for name, bytes := range rows {
		lines = append(lines, fmt.Sprintf("8 16 %s 0 0 0 0 0 0 %d 0 0 0 0", name, bytes/512))
	}
	if err := os.MkdirAll(filepath.Dir(e.proc), 0o750); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(e.proc, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

// addDMName plants the sysfs dm/name alias of a device-mapper row
// (kernel name "dm-N" -> mapped name, e.g. "mpath0").
func (e *rateEnv) addDMName(row, mapped string) {
	e.t.Helper()
	path := filepath.Join(e.sys, "block", row, "dm", "name")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(mapped+"\n"), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func (e *rateEnv) advance(d time.Duration) { e.clock = e.clock.Add(d) }

// sample takes the sample a probe/poller pass would take.
func (e *rateEnv) sample() {
	e.t.Helper()
	e.rec.WriteRate("vg0")
}

// rate reads the recorder and expects it to answer want bytes/s.
func (e *rateEnv) rate(want float64) {
	e.t.Helper()
	got, ok := e.rec.WriteRate("vg0")
	if !ok {
		e.t.Fatalf("rate must be known at %v", e.clock)
	}
	if math.Abs(got-want) > 1 {
		e.t.Errorf("rate = %f B/s, want %f B/s", got, want)
	}
}

func (e *rateEnv) rateUnknown() {
	e.t.Helper()
	if got, ok := e.rec.WriteRate("vg0"); ok {
		e.t.Fatalf("rate must be unknown at %v, got %f B/s", e.clock, got)
	}
}

// The cold-start contract (issue #652): before a meaningful span was
// sampled the rate stays unknown - one reading, or a single short
// burst, must never define the fleet's pace, and the average that
// returns runs from the FIRST sample in the window.
func TestVGWriteRateColdStartUnknown(t *testing.T) {
	e := newRateEnv(t, "/dev/sdb")
	e.set(map[string]uint64{"sdb": 0})

	e.rateUnknown() // first sample ever
	e.advance(30 * time.Second)
	e.set(map[string]uint64{"sdb": 500 * uint64(rateMiB)})
	e.rateUnknown() // 30 s span < vgWriteRateMinSpan

	e.advance(2 * time.Minute)
	e.set(map[string]uint64{"sdb": 600 * uint64(rateMiB)})
	// Now the span reaches 150 s and the window average runs from the
	// FIRST sample: 600 MiB over 150 s.
	e.rate(600 * float64(rateMiB) / 150)
}

// The rate is the sliding average over the whole window, not the
// last delta: several PV rows of the same VG add up first-to-last.
func TestVGWriteRateSlidingAverage(t *testing.T) {
	e := newRateEnv(t, "/dev/sdb", "/dev/sdc")
	var b, c uint64
	e.set(map[string]uint64{"sdb": b, "sdc": c})
	e.sample()
	for i := 0; i < 5; i++ {
		e.advance(rateSampleGap)
		b += 1500 * uint64(rateMiB) // 25 MiB/s
		c += 0
		e.set(map[string]uint64{"sdb": b, "sdc": c})
		e.sample()
	}
	// 25 MiB/s steady at every sample once the span is long enough.
	e.rate(25 * float64(rateMiB))

	// The average smooths a single-sample spike instead of chasing it:
	// one extra 1500 MiB on top of a full-pace minute moves the
	// 6-minute average by only ~4%.
	e.advance(rateSampleGap)
	e.set(map[string]uint64{"sdb": b + 1500*uint64(rateMiB), "sdc": c})
	got, ok := e.rec.WriteRate("vg0")
	if !ok {
		t.Fatal("rate lost")
	}
	if steady, spike := 25*float64(rateMiB), got; spike < steady || spike > steady*1.05 {
		t.Errorf("spike moved the rate to %f, expected 25..26.25 MiB/s", spike)
	}
}

// Foreign block devices (the node's OS disk, LUNs of other VGs) must
// not leak into the rate even while they churn.
func TestVGWriteRateIgnoresForeignDevices(t *testing.T) {
	e := newRateEnv(t, "/dev/sdb")
	var mine, foreign uint64
	e.set(map[string]uint64{"sdb": mine, "sda": foreign, "sdd": foreign})
	e.sample()
	for i := 0; i < 3; i++ {
		e.advance(rateSampleGap)
		mine += 1500 * uint64(rateMiB)     // 25 MiB/s on our VG...
		foreign += 60000 * uint64(rateMiB) // ...while the OS disk floods
		e.set(map[string]uint64{"sdb": mine, "sda": foreign, "sdd": foreign * 2})
		e.sample()
	}
	e.rate(25 * float64(rateMiB))
}

// The fail-open contract on a node restart (issue #652, and the case
// the task spells out): cumulative bytes going DOWN invalidates every
// older sample immediately - never a nonsense rate over the seam -
// and the term only returns once a fresh span filled, counting only
// post-reset samples.
func TestVGWriteRateCounterReset(t *testing.T) {
	e := newRateEnv(t, "/dev/sdb")
	var b uint64
	e.set(map[string]uint64{"sdb": b})
	e.sample()
	for i := 0; i < 3; i++ {
		e.advance(rateSampleGap)
		b += 1500 * uint64(rateMiB)
		e.set(map[string]uint64{"sdb": b})
		e.sample()
	}
	e.rate(25 * float64(rateMiB))

	// Node reboot: the kernel counter restarts below our last sample.
	e.advance(rateSampleGap)
	b = 4 * uint64(rateMiB)
	e.set(map[string]uint64{"sdb": b})
	e.rateUnknown()

	// The new window must fill from scratch: even a good reading
	// inside the minimum span stays unknown...
	e.advance(30 * time.Second)
	b += 5 * uint64(rateMiB)
	e.set(map[string]uint64{"sdb": b})
	e.rateUnknown()

	// ...and the rate that returns counts ONLY post-reset samples:
	// 150 MiB over the 150 s after the reboot, never the seam (which
	// would read far lower across the drop).
	e.advance(2 * time.Minute)
	b += 145 * uint64(rateMiB)
	e.set(map[string]uint64{"sdb": b})
	e.rate(1 * float64(rateMiB))
}

// A flood that ENDED must stop inflating the reserve: once the flood
// is a full window behind "now", its samples leave the average
// (bounded memory, bounded recency).
func TestVGWriteRateWindowTrimDropsOldFlood(t *testing.T) {
	e := newRateEnv(t, "/dev/sdb")
	var b uint64
	e.set(map[string]uint64{"sdb": b})
	e.sample()
	for i := 0; i < 5; i++ { // a 100 GiB/min flood for 5 min
		e.advance(rateSampleGap)
		b += 6000 * uint64(rateMiB) // 100 MiB/s
		e.set(map[string]uint64{"sdb": b})
		e.sample()
	}
	e.rate(100 * float64(rateMiB))

	// Writes stop; the clock runs a full window past the flood.
	for i := 0; i < 16; i++ {
		e.advance(rateSampleGap)
		e.set(map[string]uint64{"sdb": b})
		e.sample()
	}
	e.rate(0) // the flood is out of the window
}

// The PV path -> diskstats row join must survive every spelling LVM
// reports: multipath parents via the sysfs dm/name alias, raw dm-N
// paths, plain disks.  Rows that belong to none of the PVs (another
// VG's dm-7, the OS disks) must stay out.
func TestVGWriteRateDeviceJoin(t *testing.T) {
	e := newRateEnv(t, "/dev/mapper/mpath0", "/dev/dm-3", "/dev/sdc")
	e.addDMName("dm-9", "mpath0")   // kernel row dm-9 is the mpath0 PV
	e.addDMName("dm-7", "other-pv") // another VG - never counted
	var mp, dm, sd, foreign, os_ uint64
	write := func() map[string]uint64 {
		return map[string]uint64{
			"dm-9": mp, "dm-3": dm, "sdc": sd,
			"dm-7": foreign, "sdb": os_, "sda": os_,
		}
	}
	e.set(write())
	e.sample()
	for i := 0; i < 3; i++ {
		e.advance(rateSampleGap)
		mp += 600 * uint64(rateMiB)
		dm += 1200 * uint64(rateMiB)
		sd += 1800 * uint64(rateMiB)
		foreign += 1000 * uint64(rateMiB)
		os_ += 1000 * uint64(rateMiB)
		e.set(write())
		e.sample()
	}
	e.rate(60 * float64(rateMiB))
}

// A PV on a partition rolls up onto its row without double-counting
// the whole-disk view of the same writes.
func TestVGWriteRatePartitionPV(t *testing.T) {
	e := newRateEnv(t, "/dev/sdb1")
	var part, disk uint64
	e.set(map[string]uint64{"sdb": disk, "sdb1": part})
	e.sample()
	for i := 0; i < 3; i++ {
		e.advance(rateSampleGap)
		part += 420 * uint64(rateMiB)
		disk += 420 * uint64(rateMiB) // same writes, whole-disk view
		e.set(map[string]uint64{"sdb": disk, "sdb1": part})
		e.sample()
	}
	// The most specific row wins: 7 MiB/s from the partition row,
	// never the doubled sum of both views.
	e.rate(7 * float64(rateMiB))
}

// A failing `pvs` report keeps the last good device set (a wedged
// lvm must not blind the rate); with no set at all, unknown.
func TestVGWriteRatePVSetResilience(t *testing.T) {
	e := newRateEnv(t, "/dev/sdb")
	var b uint64
	e.set(map[string]uint64{"sdb": b})
	e.sample()
	for i := 0; i < 2; i++ {
		e.advance(rateSampleGap)
		b += 1800 * uint64(rateMiB)
		e.set(map[string]uint64{"sdb": b})
		e.sample()
	}
	e.rate(30 * float64(rateMiB))

	e.advance(rateSampleGap)
	b += 1800 * uint64(rateMiB)
	e.set(map[string]uint64{"sdb": b})
	e.pvsErr = errors.New("pvs: lvm wedged")
	e.rate(30 * float64(rateMiB)) // stale set kept

	fresh := newRateEnv(t)
	fresh.pvsErr = errors.New("pvs: lvm wedged")
	fresh.set(map[string]uint64{"sdb": 0})
	fresh.rateUnknown() // never had a set: no reading
}

// No PV visible in diskstats (mid multipath flap) means "no reading",
// not "wrote nothing".
func TestVGWriteRateDevicesMissing(t *testing.T) {
	e := newRateEnv(t, "/dev/sdb")
	e.set(map[string]uint64{"sda": 999}) // sdb vanished from the kernel
	e.rateUnknown()
}

func TestQuantizeWriteRate(t *testing.T) {
	tests := []struct {
		rate float64
		want int64
	}{
		{0, 0},
		{-1, 0},
		{math.NaN(), 0},
		{math.Inf(1), 0},
		{0.4 * float64(rateMiB), 0},           // below the quantum: idle
		{1.4 * float64(rateMiB), rateMiB},     // rounds down
		{1.6 * float64(rateMiB), 2 * rateMiB}, // rounds up
	}
	for _, tc := range tests {
		if got := quantizeWriteRate(tc.rate); got != tc.want {
			t.Errorf("quantizeWriteRate(%v) = %d, want %d", tc.rate, got, tc.want)
		}
	}
}

// TestPVSReportArgsNoPositionalVG pins the issue #652 live lesson:
// `pvs ... <vg>` (positional VG) answers an empty PV list with rc 0
// on shared-VG hosts (lvmlockd + per-VG devices file), which reads as
// "no PVs" and blinds the rate recorder forever.  The VG must be
// named through --select instead.
func TestPVSReportArgsNoPositionalVG(t *testing.T) {
	args := pvsReportArgs("test-vg1")
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--select vg_name=test-vg1") {
		t.Errorf("args must select the VG by vg_name, got %q", joined)
	}
	// The VG name may only appear as a value (--devicesfile,
	// vg_name=...), never as a bare positional argument.
	for i, a := range args {
		if a != "test-vg1" {
			continue
		}
		if i == 0 || (args[i-1] != "--devicesfile" && !strings.HasPrefix(args[i-1], "vg_name=")) {
			t.Errorf("VG name %q at position %d is a positional argument: %q", a, i, joined)
		}
	}
}
