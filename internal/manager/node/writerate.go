// SPDX-License-Identifier: Apache-2.0

package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/manager/node/autoextend"
)

// The per-volume-group observed write rate (issue #652, the third
// term of the reserve formula).  The counters live here, in
// /proc/diskstats: BlockIOCollector (issue #285) exports them raw to
// Prometheus, but the two decision points need the DERIVED rate -
// and each can only ever see this node's kernel, because a kernel
// counts only the I/O it issues itself (a remote node's NBD writes
// land on the export host's counters, not on the requester's).  So:
//
//   - the pool poller (autoextend layer 3) runs on the pool host,
//     where every thin write of the pool passes the PV counters, and
//     reads this recorder directly - no cross-node dependency;
//   - the CreateVolume admission runs in the leader's CSI controller
//     with no host access, so the storage probe publishes this node's
//     observation into its status.nodes entry and the cluster
//     controller SUMS the fresh entries into status.vg
//     (NodeStorageState.VgWriteRateBytesPerSec documents the sum
//     discipline; the CR is the bus, exactly like vgFreeBytes above).
//
// The rate is a moving average over a sliding sample window, NOT a
// two-point difference: the #641 cliff was minutes of sustained
// flooding, while single-scrape spikes (backup starts, page-cache
// flushes) are routine and must not swing the reserve.  Consecutive
// samples are kept inside the window and the average spans first to
// last, so any one outlier moves it by at most one sample interval.
// A counter reset (node restart - or a shrinking PV set, which reads
// the same) discards everything before it: the rate is unknown until
// a fresh span fills, and every consumer treats unknown as 0 (fail-
// open).  The devices of the VG come from `pvs`, matching the rows
// diskstats actually names (whole disks, multipath parents, dm-N
// resolved through sysfs; PV partitions roll up onto their parent
// disk whose counters include them).

const (
	// vgWriteRateWindow is how far back the moving average looks.
	// 15 minutes covers the rate-limit window of every poll cadence
	// (30 s pool poll, 60 s probe) with 15-30 samples while staying
	// short enough that a flood that ENDED stops inflating the reserve
	// within a quarter hour.
	vgWriteRateWindow = 15 * time.Minute

	// vgWriteRateMinSpan is the cold-start guard: before this much
	// time has been sampled the rate stays unknown (one 30 s burst
	// must not define the fleet's "pace").
	vgWriteRateMinSpan = 2 * time.Minute

	// vgWriteRatePVsTTL bounds how stale the VG's PV device set may
	// get between `pvs` reports (same cadence as the canonical-id
	// cache next door in blockio.go; a wedged lvm keeps the last set).
	vgWriteRatePVsTTL = 60 * time.Second

	// vgWriteRateQuantum is the status-publish granularity (1 MiB/s):
	// quantizeWriteRate says why.
	vgWriteRateQuantum = int64(1) << 20
)

// vgWriteSample is one cumulative reading of the VG's PV write
// counters, taken at a known time.
type vgWriteSample struct {
	at    time.Time
	bytes uint64
}

// vgWriteRateRecorder keeps the sliding sample ring per volume group.
// ProcRoot/SysRoot/ReadPVNames/Now are injectable for unit tests
// against fixture trees and a fake clock; the zero value of the
// production singleton is filled by newVGWriteRateRecorder.
type vgWriteRateRecorder struct {
	ProcRoot string // default "/proc"
	SysRoot  string // default "/sys"

	// ReadPVNames lists the PV device paths of a volume group
	// (production: a read-only `pvs` report through the host).
	ReadPVNames func(vgName string) ([]string, error)

	// Now is injectable for deterministic window tests.
	Now func() time.Time

	mu  sync.Mutex
	vgs map[string]*vgWriteState
}

type vgWriteState struct {
	// samples is ordered oldest -> newest, already trimmed to the
	// window and reset-cleaned (see WriteRate).
	samples []vgWriteSample
	// pvs is the last good PV device list, refreshed on vgWriteRatePVsTTL.
	pvs   []string
	pvsAt time.Time
}

// vgWriteRate is the process-wide recorder: one per node workload,
// observed by the storage probe and the pool poller alike.  It
// implements autoextend.WriteRateReader.
var vgWriteRate = newVGWriteRateRecorder()

var _ autoextend.WriteRateReader = vgWriteRate

func newVGWriteRateRecorder() *vgWriteRateRecorder {
	return &vgWriteRateRecorder{
		ReadPVNames: lvmPVNames,
		vgs:         map[string]*vgWriteState{},
	}
}

// WriteRate samples the VG's PV counters (cheap: a /proc read plus an
// amortized `pvs` report) and returns the moving-average write rate in
// bytes/s over the last vgWriteRateWindow.  ok=false means unknown -
// no samples yet, too little span, counters reset, PVs or diskstats
// unreadable - and every caller must treat it as 0, never as a
// reason to restrict anything (fail-open, issue #652).
func (r *vgWriteRateRecorder) WriteRate(vgName string) (float64, bool) {
	if r == nil {
		return 0, false
	}
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	at := now()

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.vgs == nil { // zero-value recorder (tests) is usable
		r.vgs = map[string]*vgWriteState{}
	}
	st := r.vgs[vgName]
	if st == nil {
		st = &vgWriteState{}
		r.vgs[vgName] = st
	}

	// PV device set, TTL-refreshed.  A failing report keeps the last
	// good set (a wedged lvm must not blind the rate); with no set at
	// all there is nothing to sum.
	if len(st.pvs) == 0 || at.Sub(st.pvsAt) >= vgWriteRatePVsTTL {
		pvs, err := r.readPVNames()(vgName)
		if err == nil {
			st.pvs, st.pvsAt = pvs, at
		} else if len(st.pvs) == 0 {
			return 0, false
		}
	}

	proc := r.ProcRoot
	if proc == "" {
		proc = "/proc"
	}
	rows, err := parseDiskstats(filepath.Join(proc, "diskstats"))
	if err != nil {
		// Transient: report unknown without polluting the ring - a
		// gap in sampling costs at most one window, a bogus sample
		// would poison the average.
		return 0, false
	}
	sys := r.SysRoot
	if sys == "" {
		sys = "/sys"
	}
	total, seen := pvWriteBytes(rows, st.pvs, sys)
	if seen == 0 {
		// None of the PVs is a live block device right now (mid
		// multipath flap, lvm reporting PVs the kernel lost): no
		// reading rather than a silently smaller one.
		return 0, false
	}

	// Counter reset: cumulative bytes went DOWN between two samples.
	// That is a node restart (diskstats counters start at zero) or a
	// shrinking device set - either way every earlier sample belongs
	// to a different total and the rate over the seam would be a
	// lie.  Drop the history; the term falls back to unknown/0 until
	// a fresh span fills (issue #652 fail-open contract).
	if n := len(st.samples); n > 0 && total < st.samples[n-1].bytes {
		st.samples = nil
	}
	st.samples = append(st.samples, vgWriteSample{at: at, bytes: total})
	for len(st.samples) > 1 && at.Sub(st.samples[0].at) > vgWriteRateWindow {
		st.samples = st.samples[1:]
	}

	first, last := st.samples[0], st.samples[len(st.samples)-1]
	span := last.at.Sub(first.at)
	if len(st.samples) < 2 || span < vgWriteRateMinSpan {
		return 0, false
	}
	return float64(last.bytes-first.bytes) / span.Seconds(), true
}

func (r *vgWriteRateRecorder) readPVNames() func(string) ([]string, error) {
	if r.ReadPVNames != nil {
		return r.ReadPVNames
	}
	return lvmPVNames
}

// quantizeWriteRate rounds a bytes/s rate to whole MiB/s before it
// rides the per-node status entry (issue #652).  The probe re-applies
// its entry whenever its content changed (KSA-23 only suppresses
// byte-identical passes), so the measurement noise of an exact rate
// would wake the API on every single probe; at MiB/s granularity an
// idle node is a stable 0 and a busy one changes coarsely.  The
// forecast reserve is rate x window - rounding below 1 MiB/s shifts
// it by at most window-sized tens of GiB at the default 30 m window,
// invisible next to the knob's whole purpose.
func quantizeWriteRate(rateBytesPerSec float64) int64 {
	if rateBytesPerSec <= 0 || math.IsNaN(rateBytesPerSec) || math.IsInf(rateBytesPerSec, 0) {
		return 0
	}
	return int64(math.Round(rateBytesPerSec/float64(vgWriteRateQuantum))) * vgWriteRateQuantum
}

// pvWriteBytes sums sectorsWritten (x 512, as in blockio.go) over the
// diskstats rows backing the given PV device paths and reports how
// many PVs matched a row.  The join tolerates every spelling an LVM
// PV path can carry: whole disks (/dev/sdb - the shipped convention),
// multipath parents (/dev/mapper/mpath0, whose diskstats row sysfs
// resolves from its dm-N name), raw dm paths (/dev/dm-3) and PV
// partitions, which roll up onto the parent disk whose counters
// include the partition's I/O.  Multipath path disks are never listed
// as PVs on a sanlock host, so no path double count enters here.
func pvWriteBytes(rows []diskstatsRow, pvs []string, sysRoot string) (uint64, int) {
	keys := diskRowKeys(sysRoot, rows)
	matched := map[string]bool{}
	for _, pv := range pvs {
		for _, candidate := range pvRowCandidates(pv) {
			if row, ok := keys[candidate]; ok {
				matched[row] = true
				break
			}
		}
	}
	var total uint64
	for _, row := range rows {
		if matched[row.name] {
			total += row.sectorsWritten * blockIOSectorBytes
		}
	}
	return total, len(matched)
}

// diskRowKeys indexes the diskstats rows by every name that can
// address them: the row's own name plus the mapped name sysfs knows
// for device-mapper rows ("dm-7" -> "mpath0", "vg0-pool0").
func diskRowKeys(sysRoot string, rows []diskstatsRow) map[string]string {
	keys := make(map[string]string, 2*len(rows))
	for _, row := range rows {
		if _, dup := keys[row.name]; !dup {
			keys[row.name] = row.name
		}
		if mapped := strings.TrimSpace(readSysfs(filepath.Join(sysRoot, "block", row.name, "dm", "name"))); mapped != "" {
			if _, dup := keys[mapped]; !dup {
				keys[mapped] = row.name
			}
		}
	}
	return keys
}

// pvPartitionSuffix recognizes the partition spellings whose parent
// disk carries the counters: sdb1 -> sdb, nvme0n1p2 -> nvme0n1,
// mmcblk0p1 -> mmcblk0.  Whole-disk names with digits are NOT
// partitions (mpath0 keeps its name) - the shipped convention puts
// PVs on whole LUNs anyway, this only keeps hand-made PVs honest.
var pvPartitionSuffix = regexp.MustCompile(
	`^((?:sd|vd|xvd|hd)[a-z]+)\d+$|^(nvme\d+n\d+)p\d+$|^(mmcblk\d+)p\d+$`)

// pvRowCandidates returns the row names a PV path may match, most
// specific first.
func pvRowCandidates(pvPath string) []string {
	base := filepath.Base(pvPath)
	if parent := pvPartitionSuffix.FindStringSubmatch(base); parent != nil {
		for _, g := range parent[1:] {
			if g != "" {
				return []string{base, g}
			}
		}
	}
	return []string{base}
}

// pvsReportArgs is the argv for the PV-set query (everything after
// the verb `pvs` stays free of a positional VG argument - see
// lvmPVNames for why the positional shape is broken on shared-VG
// hosts).  Split out so the shape is pinned by a unit test.
func pvsReportArgs(vgName string) []string {
	return []string{
		"pvs",
		"--devicesfile", vgName,
		"--reportformat", "json",
		"--nosuffix",
		"--options", "pv_name",
		"--select", "vg_name=" + vgName,
	}
}

// lvmPVNames is the production ReadPVNames: the read-only `pvs`
// report of the VG, scoped like every other driver LVM command.
//
// The VG is named via --select, NOT as a positional argument.  Live
// OCP5 evidence (29.12.2026, shared VG with lvmlockd + a per-VG
// devices file): `pvs --devicesfile <vg> ... <vg>` answers
// `{"pv":[]}` with a label-scan error and exits 0, so the recorder
// would read "no PVs" forever and the #652 rate term would fail
// open permanently.  `--select vg_name=<vg>` returns the PV rows on
// the same host.
func lvmPVNames(vgName string) ([]string, error) {
	output, err := commands.Lvm(pvsReportArgs(vgName)...)
	if err != nil {
		return nil, err
	}
	var report struct {
		Report []struct {
			Pvs []struct {
				PvName string `json:"pv_name"`
			} `json:"pv"`
		} `json:"report"`
	}
	if err := json.Unmarshal(autoextend.ExtractJSON(output.Stdout), &report); err != nil {
		return nil, fmt.Errorf("failed to parse pvs JSON report %q: %w", output.Stdout, err)
	}
	var names []string
	for _, group := range report.Report {
		for _, pv := range group.Pvs {
			if pv.PvName != "" {
				names = append(names, pv.PvName)
			}
		}
	}
	if len(names) == 0 {
		// "no PVs" from a VG that autoextend just probed is a bogus
		// answer; keep the last good set instead of a silent zero.
		return nil, errors.New("pvs JSON report lists no PVs")
	}
	return names, nil
}
