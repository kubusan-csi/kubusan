// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/preflight"
)

// Per-device block I/O counters (issue #285).  The node manager
// exposes every host-visible LUN-level block device's /proc/diskstats
// counters through the manager's own metrics endpoint, labelled with
// the same canonical id the device inventory uses (issue #272), so a
// dashboard can join load onto inventory rows.
//
// The counters are exported raw (cumulative); rates, kB/s, await and
// %util belong to the recording rules shipped alongside (docs/5
// "Metrics"), computed by differencing scrapes - exactly how iostat
// derives its columns from the same file.
//
// The multipath discipline (the trap this design hinges on): a SAN
// LUN behind multipath shows up in /proc/diskstats as the
// device-mapper parent AND once per path disk.  Counting both would
// multiply the fleet's numbers by the path count, so path disks that
// are slaves of a multipath parent are excluded, and the parent -
// whose canonical id equals the inventory's - carries the numbers.
// LVM's own device-mapper devices (uuid prefix "LVM-") are excluded
// too: their I/O is already counted on the LUNs below them, and
// summing both levels would double-count a node.

const (
	blockIONamespace     = "kubusan"
	blockIOSubsystem     = "disk"
	blockIOUUIDMultipath = "mpath-"
	blockIOSectorBytes   = 512
	// canonicalRefreshTTL bounds how stale the lsblk name->canonical
	// map may get between scrapes; the device rescan is the expensive
	// part, the /proc read is not.
	canonicalRefreshTTL = 60 * time.Second
)

// blockIOMetrics is the fixed metric set: name -> help.  Describe and
// Collect must hand out the very same *Desc objects, so both look
// names up here.
var blockIOMetrics = []struct{ name, help string }{
	{"reads_completed_total", "Completed reads from the device (cumulative /proc/diskstats counter)."},
	{"reads_merged_total", "Read requests merged while queued (cumulative)."},
	{"read_bytes_total", "Bytes read from the device (cumulative; sectors x 512)."},
	{"read_seconds_total", "Seconds spent reading, accumulated (cumulative; seconds, per Prometheus' base time unit)."},
	{"writes_completed_total", "Completed writes to the device (cumulative)."},
	{"writes_merged_total", "Write requests merged while queued (cumulative)."},
	{"written_bytes_total", "Bytes written to the device (cumulative; sectors x 512)."},
	{"write_seconds_total", "Seconds spent writing, accumulated (cumulative)."},
	{"io_in_progress", "I/Os currently in progress (instantaneous)."},
	{"io_seconds_total", "Seconds the device had I/O in flight (cumulative; the %util numerator)."},
	{"io_weighted_seconds_total", "Weighted seconds of in-flight I/O (cumulative; the queue-depth numerator)."},
}

// diskstatsRow is one parsed line of /proc/diskstats.
type diskstatsRow struct {
	name            string
	readsCompleted  uint64
	readsMerged     uint64
	sectorsRead     uint64
	msReading       uint64
	writesCompleted uint64
	writesMerged    uint64
	sectorsWritten  uint64
	msWriting       uint64
	ioInProgress    uint64
	msDoingIO       uint64
	weightedMsIO    uint64
}

// BlockIOCollector reads /proc/diskstats (under ProcRoot) and labels
// the surviving rows with canonical device ids (lsblk through Run).
// ProcRoot/SysRoot/Run are injectable so classification and parsing
// are unit-testable against a fixture tree; the zero values are the
// live ones.
type BlockIOCollector struct {
	ProcRoot string // default "/proc"
	SysRoot  string // default "/sys"
	NodeName string
	// Run executes a host command and returns stdout.  nil means
	// exec.CommandContext: the node container is privileged with the
	// host PID namespace, so lsblk there sees the host's disks.
	Run func(ctx context.Context, name string, args ...string) (string, error)

	mu      sync.Mutex
	canons  map[string]string // device name -> canonical ("" = none)
	canonAt time.Time

	descOnce sync.Once
	descs    map[string]*prometheus.Desc
}

var _ prometheus.Collector = &BlockIOCollector{}

// SetUpBlockIOMetrics registers the collector with the manager's
// metrics registry, served on -metrics-bind-address.  Every node
// registers for its own host; the node label keeps the fleet apart.
func SetUpBlockIOMetrics(mgr ctrl.Manager) error {
	metrics.Registry.MustRegister(&BlockIOCollector{
		NodeName: config.LocalNodeName,
		// The canonical-id query runs ON THE HOST: the operator
		// container carries no util-linux, so a local lsblk degrades
		// every scrape to unlabelled rows (field finding on beta.1).
		// Same host-execution pattern as every LVM/preflight query
		// (hostPID + nsenter); a wedged host lookup still degrades to
		// unlabelled counters, never to a failing scrape.
		Run: func(ctx context.Context, name string, args ...string) (string, error) {
			out, err := commands.RunOnHostContext(ctx, append([]string{name}, args...)...)
			return string(out.Stdout), err
		},
	})
	return nil
}

func (c *BlockIOCollector) initDescs() {
	c.descOnce.Do(func() {
		c.descs = make(map[string]*prometheus.Desc, len(blockIOMetrics))
		for _, m := range blockIOMetrics {
			c.descs[m.name] = prometheus.NewDesc(
				prometheus.BuildFQName(blockIONamespace, blockIOSubsystem, m.name),
				m.help, []string{"node", "device", "wwid"}, nil)
		}
	})
}

// Describe declares the whole fixed metric set.
func (c *BlockIOCollector) Describe(ch chan<- *prometheus.Desc) {
	c.initDescs()
	for _, m := range blockIOMetrics {
		ch <- c.descs[m.name]
	}
}

// Collect reads one snapshot of /proc/diskstats and emits the rows
// that survive the multipath/LVM classification.  A host with no
// readable diskstats (or no LUNs yet) yields no metrics - never an
// error: the endpoint stays scrapeable in every node state.
func (c *BlockIOCollector) Collect(ch chan<- prometheus.Metric) {
	c.initDescs()
	proc, sys := c.ProcRoot, c.SysRoot
	if proc == "" {
		proc = "/proc"
	}
	if sys == "" {
		sys = "/sys"
	}
	rows, err := parseDiskstats(filepath.Join(proc, "diskstats"))
	if err != nil {
		return
	}
	keep := classifyBlockDevices(sys)
	canons := c.canonicalIDs()
	for _, row := range rows {
		if !keep[row.name] {
			continue
		}
		labels := []string{c.NodeName, row.name, canons[row.name]}
		counter := func(name string, value uint64) {
			ch <- prometheus.MustNewConstMetric(c.descs[name], prometheus.CounterValue, float64(value), labels...)
		}
		// Time counters export SECONDS (Prometheus' base time unit):
		// diskstats reports these four fields in milliseconds, and the
		// recording rules derive await (1000*seconds/ops -> ms) and
		// %util (100*seconds/second) on that basis.  Exporting the raw
		// milliseconds under the *_seconds_total name inflated %util
		// 1000x (a ~6% LUN read back as ~6000%).
		counterSec := func(name string, ms uint64) {
			ch <- prometheus.MustNewConstMetric(c.descs[name], prometheus.CounterValue, float64(ms)/1000.0, labels...)
		}
		counter("reads_completed_total", row.readsCompleted)
		counter("reads_merged_total", row.readsMerged)
		counter("read_bytes_total", row.sectorsRead*blockIOSectorBytes)
		counterSec("read_seconds_total", row.msReading)
		counter("writes_completed_total", row.writesCompleted)
		counter("writes_merged_total", row.writesMerged)
		counter("written_bytes_total", row.sectorsWritten*blockIOSectorBytes)
		counterSec("write_seconds_total", row.msWriting)
		ch <- prometheus.MustNewConstMetric(c.descs["io_in_progress"], prometheus.GaugeValue,
			float64(row.ioInProgress), labels...)
		counterSec("io_seconds_total", row.msDoingIO)
		counterSec("io_weighted_seconds_total", row.weightedMsIO)
	}
}

// parseDiskstats reads the kernel's flat file; short or unparseable
// lines are skipped (newer kernels append discard/flush columns we do
// not use).  Partitions need no name-shape guessing: classify drops
// every name sysfs does not list at the top level.
func parseDiskstats(path string) ([]diskstatsRow, error) {
	// #nosec G304 -- path is always ProcRoot + "diskstats" (procfs,
	// fixed name); ProcRoot/SysRoot are compile-time defaults or test
	// fixtures, never request data.
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rows []diskstatsRow
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 14 {
			continue
		}
		var v [11]uint64
		ok := true
		for i := range v {
			n, err := strconv.ParseUint(fields[3+i], 10, 64)
			if err != nil {
				ok = false
				break
			}
			v[i] = n
		}
		if !ok {
			continue
		}
		rows = append(rows, diskstatsRow{
			name:            fields[2],
			readsCompleted:  v[0],
			readsMerged:     v[1],
			sectorsRead:     v[2],
			msReading:       v[3],
			writesCompleted: v[4],
			writesMerged:    v[5],
			sectorsWritten:  v[6],
			msWriting:       v[7],
			ioInProgress:    v[8],
			msDoingIO:       v[9],
			weightedMsIO:    v[10],
		})
	}
	return rows, nil
}

// classifyBlockDevices decides from sysfs which /proc/diskstats rows
// are LUN-level.  Only names present in the returned map are emitted:
// multipath parents (kept, their slave path disks excluded), and
// whole physical disks (sd*/vd*/xvd*/nvme*).  Excluded: path disks
// under a multipath parent, every other device-mapper device (LVM's
// "LVM-" dm devices, kpartx "partN-" children, crypt and friends),
// loop/ram devices, and partitions (they never appear under
// /sys/block at all).
func classifyBlockDevices(sysRoot string) map[string]bool {
	keep := map[string]bool{}
	excluded := map[string]bool{}
	blockDir := filepath.Join(sysRoot, "block")
	entries, err := os.ReadDir(blockDir)
	if err != nil {
		return keep
	}
	// First pass: multipath parents define the slave exclusion set.
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(dmUUID(blockDir, name), blockIOUUIDMultipath) {
			continue
		}
		keep[name] = true
		for _, slave := range strings.Fields(readSysfs(filepath.Join(blockDir, name, "dm", "slaves"))) {
			excluded[slave] = true
		}
	}
	// Second pass: everything else on its own merits.
	for _, e := range entries {
		name := e.Name()
		if excluded[name] || keep[name] {
			continue
		}
		if dmUUID(blockDir, name) != "" {
			continue // non-multipath device-mapper: see above
		}
		if strings.HasPrefix(name, "loop") || strings.HasPrefix(name, "ram") ||
			strings.HasPrefix(name, "zram") {
			continue
		}
		keep[name] = true
	}
	return keep
}

// dmUUID reads the device-mapper uuid of a top-level block device
// ("" for non-dm devices and on any read error - sysfs can vanish
// mid-scan while LUNs come and go, which is not an error).
func dmUUID(blockDir, name string) string {
	return strings.TrimSpace(readSysfs(filepath.Join(blockDir, name, "dm", "uuid")))
}

func readSysfs(path string) string {
	// #nosec G304 -- sysfs paths assembled from the fixed name set of
	// the /sys/block scan; see parseDiskstats for the same reasoning.
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}

// canonicalIDs returns the device-name -> canonical-id map, refreshing
// it through lsblk when the cache is stale.  The normalization is the
// inventory's own (preflight.CanonicalID) - the point being that the
// wwid label on a metric row equals the inventory row's key.  On
// lsblk failure the stale cache (or no ids at all) is kept: a node
// with a wedged device scan still reports its counters, just
// unlabelled.
//
// The key-value output form (-P) parses robustly when WWN or SERIAL
// are absent; plain columns would collapse and shift.
func (c *BlockIOCollector) canonicalIDs() map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.canons != nil && time.Since(c.canonAt) < canonicalRefreshTTL {
		return c.canons
	}
	run := c.Run
	if run == nil {
		run = func(ctx context.Context, name string, args ...string) (string, error) {
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			// #nosec G204 -- the only call site passes the constant
			// "lsblk" with a constant flag list; Run is injectable for
			// tests, not for callers.
			out, err := exec.CommandContext(ctx, name, args...).Output()
			return string(out), err
		}
	}
	out, err := run(context.Background(), "lsblk", "-d", "-n", "-P", "-o", "NAME,WWN,SERIAL")
	if err != nil {
		if c.canons == nil {
			c.canons = map[string]string{}
		}
		c.canonAt = time.Now() // back off until stale again, no hot loop
		return c.canons
	}
	fresh := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		fields := parseLsblkPairs(line)
		name := fields["NAME"]
		if name == "" {
			continue
		}
		wwid := preflight.CanonicalID(fields["WWN"])
		if wwid == "" {
			wwid = preflight.CanonicalID(fields["SERIAL"])
		}
		fresh[name] = wwid
	}
	c.canons = fresh
	c.canonAt = time.Now()
	return c.canons
}

// parseLsblkPairs parses one `-P` line (NAME="sda" WWN="36..."
// SERIAL="...") into its quoted values; malformed lines yield what
// parsed.
func parseLsblkPairs(line string) map[string]string {
	values := map[string]string{}
	for len(line) > 0 {
		eq := strings.Index(line, "=")
		if eq < 0 {
			break
		}
		key := strings.TrimSpace(line[:eq])
		line = strings.TrimLeft(line[eq+1:], " ")
		if !strings.HasPrefix(line, "\"") {
			// unquoted token up to the next space (lsblk quotes
			// everything, but be tolerant)
			end := strings.IndexByte(line, ' ')
			if end < 0 {
				end = len(line)
			}
			values[key] = line[:end]
			line = line[end:]
			continue
		}
		line = line[1:]
		end := strings.IndexByte(line, '"')
		if end < 0 {
			values[key] = line
			break
		}
		values[key] = line[:end]
		line = line[end+1:]
	}
	return values
}
