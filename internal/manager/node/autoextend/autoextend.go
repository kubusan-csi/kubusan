// SPDX-License-Identifier: Apache-2.0

// Package autoextend implements in-driver thin pool usage monitoring and
// expansion for the node controller.
//
// Historically KubuSAN relied on the lvm2 dmeventd thin plugin to grow thin
// pools automatically (the plugin reads the `thin_pool_autoextend_*` policy
// from the `kubusan` metadataprofile).  However, RHCOS (and therefore
// OpenShift nodes) ships lvm2 without any event-processing plugins, so dmeventd
// can never perform the extension there.  This package implements the same
// policy in the driver itself: the ThinPoolLv node reconciler periodically
// probes pool usage with a single `lvs` call and, when a usage counter crosses
// the threshold, performs the equivalent `lvextend` (the same math that
// `lvextend --use-policies` / dmeventd would apply), capped by the free space
// remaining in the volume group.
//
// The usage-probing approach (JSON report parsing; usage fields reported as
// empty strings when the pool is not active) mirrors the proven pattern in
// openshift/topolvm's lvmd, see
// https://github.com/openshift/topolvm/blob/main/internal/lvmd/command/lvm.go
// (Apache-2.0 licensed).
//
// Running this in-driver expansion alongside a host that *does* run dmeventd
// with the thin plugin is harmless: both apply the same policy and lvextend is
// effectively idempotent ("matches existing size" errors are suppressed).
package autoextend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/conditions"
	"kubusan.io/kubusan/internal/common/config"
)

const (
	// DefaultThreshold and DefaultPercent mirror the policy encoded in the
	// `kubusan` lvm metadataprofile (see internal/common/config/config.go).
	// They are extended to keep the in-driver expansion consistent with what
	// dmeventd would do on hosts that have the thin plugin available.
	DefaultThreshold = 95.0
	DefaultPercent   = 20.0

	// DefaultInterval is how often the node reconciler re-probes active pool
	// usage (via ctrl.Result{RequeueAfter: ...}).
	DefaultInterval = 30 * time.Second

	// VGFullEventInterval is the minimum delay between successive Warning
	// events emitted per pool when expansion is impossible because the volume
	// group has no free space.
	VGFullEventInterval = time.Hour

	// MinMetadataGrowthBytes is the floor for metadata LV growth; growth is
	// otherwise proportional to Percent.  Metadata exhaustion wedges the whole
	// pool, so extensions are preferred over data extensions and should not be
	// deferred waiting for a proportional amount.
	MinMetadataGrowthBytes = 4 << 20

	// SectorSizeBytes: lvm requires --size arguments of lvcreate/lvextend to
	// be a multiple of the 512-byte sector size; planned sizes are rounded
	// down to it.
	SectorSizeBytes = 512

	// ConditionExpandable is the status condition type maintained on
	// ThinPoolLv objects by the autoextend manager.
	ConditionExpandable = "Expandable"

	// ConditionReasonVGFreeAvailable means usage is below threshold or the
	// volume group still has free space to grow into.
	ConditionReasonVGFreeAvailable = "VGFreeAvailable"

	// ConditionReasonVGFreeExhausted means usage crossed the threshold but the
	// volume group has no free space left; an operator must add capacity.
	ConditionReasonVGFreeExhausted = "VGFreeExhausted"

	// EventReasonThinPoolFull is a Warning event emitted (rate-limited) when
	// a pool needs to grow but the volume group is exhausted.
	EventReasonThinPoolFull = "ThinPoolFull"

	// EventReasonThinPoolExtended is a Normal event emitted after a
	// successful data or metadata extension, naming the old and new size.
	EventReasonThinPoolExtended = "ThinPoolExtended"
)

// Config is the autoextend policy for the node controller.
type Config struct {
	// Enabled is cleared by KUBUSAN_AUTOEXTEND_DISABLED=true to skip the
	// whole feature (useful for tests/debugging).
	Enabled bool
	// Threshold is the usage percentage (data or metadata) that triggers an
	// extension attempt.
	Threshold float64
	// Percent is the growth ratio applied per extension, in percent of the
	// current size.
	Percent float64
	// ReserveBytes is the minimum free space (headroom) the data LV
	// should still have after a data extension (issue #641): the
	// extension target becomes max(currentSize * (1 + Percent/100),
	// used + ReserveBytes), still capped by the volume group's free
	// space.  A percent-only step is the wrong anchor next to the
	// performance cliff - 20% of a small pool is seconds of burst
	// headroom - while a flat floor says nothing on a huge one; this
	// knob is the pool-side sibling of the CreateVolume admission
	// floor (config.ReserveFloorBytes).  0 (default) keeps the
	// historical dmeventd-mirroring behavior untouched.
	ReserveBytes int64
	// ForecastWindow is the time-to-full forecast of issue #652
	// (KUBUSAN_FORECAST_WINDOW): with a known write rate from Rates,
	// a pool whose percent-derived data headroom is below
	// rate x window extends NOW instead of waiting for the static
	// Threshold - the fire-demo cliff of #641 crossed 99.3% to 99.7%
	// in minutes, so a percent trigger sees it only while it happens.
	// Threshold stays the always-on backstop: the forecast only
	// extends EARLIER, never gates later, and 0 (default) disables
	// the layer entirely.
	ForecastWindow time.Duration
	// Interval is the polling interval for active pools.
	Interval time.Duration
}

// DefaultConfig returns the policy that mirrors the `kubusan` metadataprofile.
func DefaultConfig() Config {
	return Config{
		Enabled:   true,
		Threshold: DefaultThreshold,
		Percent:   DefaultPercent,
		Interval:  DefaultInterval,
	}
}

// ConfigFromEnv returns DefaultConfig() with the following overrides:
//
//	KUBUSAN_AUTOEXTEND_DISABLED=true   -> Enabled=false (feature fully skipped)
//	KUBUSAN_AUTOEXTEND_THRESHOLD=<pct> -> Threshold (float)
//	KUBUSAN_AUTOEXTEND_PERCENT=<pct>   -> Percent (float)
//	KUBUSAN_AUTOEXTEND_RESERVE_BYTES=<bytes> -> ReserveBytes (int64)
//	KUBUSAN_FORECAST_WINDOW=<dur>      -> ForecastWindow (Go duration; off when 0/unset/invalid, see config.ForecastWindow)
//	KUBUSAN_AUTOEXTEND_INTERVAL=<dur>  -> Interval (Go duration, e.g. "45s")
//
// Invalid values are logged and ignored (the default is kept).
func ConfigFromEnv() Config {
	cfg := DefaultConfig()
	logger := log.Log.WithName("autoextend")

	// The forecast window parses through the shared config helper so
	// the admission and this poller cannot drift on syntax or on the
	// fail-open-to-off behavior of a broken value (issue #652).
	cfg.ForecastWindow = config.ForecastWindow()

	switch strings.ToLower(os.Getenv("KUBUSAN_AUTOEXTEND_DISABLED")) {
	case "true", "1", "yes", "on":
		cfg.Enabled = false
	}

	if v := os.Getenv("KUBUSAN_AUTOEXTEND_INTERVAL"); v != "" {
		interval, err := time.ParseDuration(v)
		if err != nil {
			logger.Error(err, "invalid KUBUSAN_AUTOEXTEND_INTERVAL, using default", "value", v, "default", cfg.Interval)
		} else {
			cfg.Interval = interval
		}
	}

	if v := os.Getenv("KUBUSAN_AUTOEXTEND_THRESHOLD"); v != "" {
		threshold, err := strconv.ParseFloat(v, 64)
		if err != nil {
			logger.Error(err, "invalid KUBUSAN_AUTOEXTEND_THRESHOLD, using default", "value", v, "default", cfg.Threshold)
		} else {
			cfg.Threshold = threshold
		}
	}

	if v := os.Getenv("KUBUSAN_AUTOEXTEND_PERCENT"); v != "" {
		percent, err := strconv.ParseFloat(v, 64)
		if err != nil {
			logger.Error(err, "invalid KUBUSAN_AUTOEXTEND_PERCENT, using default", "value", v, "default", cfg.Percent)
		} else {
			cfg.Percent = percent
		}
	}

	if v := os.Getenv("KUBUSAN_AUTOEXTEND_RESERVE_BYTES"); v != "" {
		reserve, err := strconv.ParseInt(v, 10, 64)
		if err == nil && reserve < 0 {
			err = errors.New("reserve must be non-negative")
		}
		if err != nil {
			logger.Error(err, "invalid KUBUSAN_AUTOEXTEND_RESERVE_BYTES, using default", "value", v, "default", cfg.ReserveBytes)
		} else {
			cfg.ReserveBytes = reserve
		}
	}

	return cfg
}

// PoolUsage is a point-in-time usage snapshot of a thin pool LV as reported by
// `lvs`.  The usage percentages are only meaningful when the pool is active;
// LVM reports them as empty (and HasData/HasMetadata are false) otherwise.
type PoolUsage struct {
	// SizeBytes is the pool's lv_size, i.e. the current size of its data LV.
	SizeBytes int64
	// DataPercent is the data usage percentage; valid only if HasData.
	DataPercent float64
	// MetadataPercent is the metadata usage percentage; valid only if
	// HasMetadata.
	MetadataPercent float64
	// MetadataSizeBytes is the lv_metadata_size, i.e. the size of the LV
	// holding the pool's metadata (`_tmeta`).  LVM reports it from on-disk
	// metadata whenever the pool exists; it is 0 only for lvm versions or
	// pool layouts that omit the field.
	MetadataSizeBytes int64

	// DataFreeBytes / MetadataFreeBytes are lvm's direct `data_free` /
	// `metadata_free` readings (issue #641): the absolute headroom of
	// the pool's data and metadata LVs.  They are reported exactly
	// when the pool is active and empty otherwise (HasDataFree /
	// HasMetadataFree false) - unlike the percent-derived byte gauges,
	// they stay precise next to the full mark, where a 2-decimal
	// percent quantizes gigabytes on a big pool.  An lvm that omits
	// the fields entirely leaves them unknown rather than guessing.
	DataFreeBytes     int64
	MetadataFreeBytes int64

	HasData         bool
	HasMetadata     bool
	HasDataFree     bool
	HasMetadataFree bool
}

type lvsRow struct {
	LVName          string `json:"lv_name"`
	LvSize          string `json:"lv_size"`
	DataPercent     string `json:"data_percent"`
	MetadataPercent string `json:"metadata_percent"`
	MetadataSize    string `json:"lv_metadata_size"`
	DataFree        string `json:"data_free"`
	MetadataFree    string `json:"metadata_free"`
}

type lvsReport struct {
	Report []struct {
		Lvs []lvsRow `json:"lv"`
	} `json:"report"`
}

// ParsePoolUsage parses the JSON report produced by
//
//	lvs --reportformat json --nosuffix --units b -o lv_name,lv_size,data_percent,metadata_percent,lv_metadata_size,data_free,metadata_free
//
// A report with no LV rows (pool gone from storage) yields (nil, nil).  Empty
// percent fields (pool exists but is not active) produce a usage snapshot with
// HasData/HasMetadata cleared so callers can skip it.
func ParsePoolUsage(out []byte) (*PoolUsage, error) {
	var report lvsReport
	if err := json.Unmarshal(ExtractJSON(out), &report); err != nil {
		return nil, fmt.Errorf("failed to parse lvs JSON report %q: %w", out, err)
	}
	var row *lvsRow
	for i := range report.Report {
		if len(report.Report[i].Lvs) > 0 {
			row = &report.Report[i].Lvs[0]
			break
		}
	}
	if row == nil {
		// The pool LV does not exist (anymore); nothing to monitor.  This is
		// a normal outcome (e.g. pool deleted out-of-band), not an invalid
		// value paired with a nil error.
		//nolint:nilnil // "absent pool" is a valid probe result meaning skip
		return nil, nil
	}

	usage := &PoolUsage{}

	// lv_size comes from on-disk metadata and is always reported for an
	// existing LV; an empty value here means the report is malformed.
	if row.LvSize == "" {
		return nil, fmt.Errorf("lvs JSON report for pool %q has an empty lv_size", row.LVName)
	}
	size, err := strconv.ParseInt(row.LvSize, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("lvs JSON report for pool %q has an unparseable lv_size %q: %w", row.LVName, row.LvSize, err)
	}
	usage.SizeBytes = size

	// Usage counters are reported as empty strings when the pool is not
	// active, and are simply absent in some lvm versions; treat both as
	// "unknown" so the caller skips the pool (topolvm pattern).
	if row.DataPercent != "" {
		pct, err := strconv.ParseFloat(row.DataPercent, 64)
		if err != nil {
			return nil, fmt.Errorf("lvs JSON report for pool %q has an unparseable data_percent %q: %w", row.LVName, row.DataPercent, err)
		}
		usage.DataPercent = pct
		usage.HasData = true
	}
	if row.MetadataPercent != "" {
		pct, err := strconv.ParseFloat(row.MetadataPercent, 64)
		if err != nil {
			return nil, fmt.Errorf("lvs JSON report for pool %q has an unparseable metadata_percent %q: %w", row.LVName, row.MetadataPercent, err)
		}
		usage.MetadataPercent = pct
		usage.HasMetadata = true
	}
	// lv_metadata_size comes from on-disk metadata (the _tmeta LV size)
	// and is reported whenever the field is supported; an empty value
	// merely means "unknown", which the usage-bytes derivation tolerates.
	if row.MetadataSize != "" {
		size, err := strconv.ParseInt(row.MetadataSize, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("lvs JSON report for pool %q has an unparseable lv_metadata_size %q: %w", row.LVName, row.MetadataSize, err)
		}
		usage.MetadataSizeBytes = size
	}
	// data_free / metadata_free (issue #641) track the percent fields'
	// activity semantics: empty (or absent) means "not reported",
	// never zero free space, so the presence flags guard the export.
	if row.DataFree != "" {
		free, err := strconv.ParseInt(row.DataFree, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("lvs JSON report for pool %q has an unparseable data_free %q: %w", row.LVName, row.DataFree, err)
		}
		usage.DataFreeBytes = free
		usage.HasDataFree = true
	}
	if row.MetadataFree != "" {
		free, err := strconv.ParseInt(row.MetadataFree, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("lvs JSON report for pool %q has an unparseable metadata_free %q: %w", row.LVName, row.MetadataFree, err)
		}
		usage.MetadataFreeBytes = free
		usage.HasMetadataFree = true
	}

	return usage, nil
}

type vgsReport struct {
	Report []struct {
		Vgs []struct {
			VgFree string `json:"vg_free"`
			VgSize string `json:"vg_size"`
		} `json:"vg"`
	} `json:"report"`
}

// VGSpace is a point-in-time capacity snapshot of a volume group as
// reported by `vgs`.  FreeBytes is the unallocated (extendable) space,
// TotalBytes the VG's overall size; the VG gauges (vg_metrics.go,
// issue #646) export both so alerting can derive the coverage ratio.
type VGSpace struct {
	FreeBytes  int64
	TotalBytes int64
}

// ParseVGSpace parses the JSON report produced by
//
//	vgs --reportformat json --nosuffix --units b -o vg_name,vg_free,vg_size
//
// Both size fields come from on-disk VG metadata and are always
// reported for an existing VG; an empty value means a malformed report.
func ParseVGSpace(out []byte) (VGSpace, error) {
	var report vgsReport
	if err := json.Unmarshal(ExtractJSON(out), &report); err != nil {
		return VGSpace{}, fmt.Errorf("failed to parse vgs JSON report %q: %w", out, err)
	}

	var free, size *string
	for i := range report.Report {
		if len(report.Report[i].Vgs) > 0 {
			free = &report.Report[i].Vgs[0].VgFree
			size = &report.Report[i].Vgs[0].VgSize
			break
		}
	}
	if free == nil || *free == "" {
		return VGSpace{}, fmt.Errorf("vgs JSON report %q has no vg_free", out)
	}
	if size == nil || *size == "" {
		return VGSpace{}, fmt.Errorf("vgs JSON report %q has no vg_size", out)
	}

	freeBytes, err := strconv.ParseInt(*free, 10, 64)
	if err != nil {
		return VGSpace{}, fmt.Errorf("vgs JSON report has an unparseable vg_free %q: %w", *free, err)
	}
	totalBytes, err := strconv.ParseInt(*size, 10, 64)
	if err != nil {
		return VGSpace{}, fmt.Errorf("vgs JSON report has an unparseable vg_size %q: %w", *size, err)
	}
	return VGSpace{FreeBytes: freeBytes, TotalBytes: totalBytes}, nil
}

// ExtractJSON returns the first complete JSON object embedded in the
// command output, tolerating warning lines LVM may mix in before or after
// the report (e.g. "Udev is running and DM_DISABLE_UDEV environment
// variable is set..." with that env set).  It only locates the document
// boundary: field values inside the report are still validated strictly,
// and when no complete JSON object exists nil is returned so the caller's
// Unmarshal fails loudly with the raw output in the error.
//
// Exported for the node package's rate sampler (issue #652), which
// parses `pvs` reports under the exact same warning tolerance.
func ExtractJSON(out []byte) []byte {
	for i := 0; i < len(out); i++ {
		if out[i] != '{' {
			continue
		}
		var doc json.RawMessage
		if err := json.NewDecoder(bytes.NewReader(out[i:])).Decode(&doc); err == nil {
			return doc
		}
	}
	return nil
}

// PlanData implements the dmeventd/`lvextend --use-policies` growth math for a
// pool's data LV: the new total size is
// ceil(currentSize * (1 + Percent/100)) capped at currentSize + vgFreeBytes.
// When the volume group has no free space left, lvextend cannot grow the pool
// at all and full=true is returned instead so the caller can surface the
// situation to an operator.
//
// With cfg.ReserveBytes set (issue #641), the target is additionally raised
// so the data LV keeps at least that much free space after the extension
// (used + ReserveBytes), still capped by the volume group's free space: the
// Percent step alone leaves a small pool with seconds of headroom right at
// the performance cliff.  The 95%-style Threshold trigger itself is
// unchanged - the reserve shapes the target, never the trigger, so it keeps
// acting as the always-on backstop.
func PlanData(cfg Config, usage *PoolUsage, vgFreeBytes int64) (extend bool, full bool, newTotalBytes int64) {
	if vgFreeBytes <= 0 {
		return false, true, 0
	}
	newTotal := int64(math.Ceil(float64(usage.SizeBytes) * (1 + cfg.Percent/100)))
	if cfg.ReserveBytes > 0 && usage.HasData {
		// Ceil the used amount so the reserve holds even when lvm's
		// 2-decimal percent rounds the usage down.
		used := int64(math.Ceil(float64(usage.SizeBytes) * usage.DataPercent / 100))
		if withReserve := used + cfg.ReserveBytes; withReserve > newTotal {
			newTotal = withReserve
		}
	}
	if maxTotal := usage.SizeBytes + vgFreeBytes; newTotal > maxTotal {
		newTotal = maxTotal
	}
	// lvm rejects --size values that are not a multiple of the 512-byte
	// sector size ("Size is not a multiple of 512"), and the ceil above can
	// produce one; round down (LVM would round to a PE multiple either way).
	newTotal -= newTotal % SectorSizeBytes
	if newTotal <= usage.SizeBytes {
		return false, false, 0
	}
	return true, false, newTotal
}

// PlanMetadata computes the growth amount for a pool's metadata LV:
// max(MinMetadataGrowthBytes, ceil(tmetaSize * Percent/100)), capped at
// vgFreeBytes.  See PlanData for the full semantics.
func PlanMetadata(cfg Config, tmetaSizeBytes int64, vgFreeBytes int64) (extend bool, full bool, growBytes int64) {
	if vgFreeBytes <= 0 {
		return false, true, 0
	}
	grow := int64(math.Ceil(float64(tmetaSizeBytes) * (cfg.Percent / 100)))
	if grow < MinMetadataGrowthBytes {
		grow = MinMetadataGrowthBytes
	}
	if grow > vgFreeBytes {
		grow = vgFreeBytes
	}
	// Same 512-byte sector alignment requirement as PlanData.
	grow -= grow % SectorSizeBytes
	if grow <= 0 {
		return false, false, 0
	}
	return true, false, grow
}

// UsageReader reads on-disk pool state (usage probe, volume group space,
// individual LV sizes).
type UsageReader interface {
	ReadPoolUsage(ctx context.Context, vgName, poolName string) (*PoolUsage, error)
	ReadVGSpace(ctx context.Context, vgName string) (VGSpace, error)
	ReadLVSizeBytes(ctx context.Context, vgName, lvName string) (int64, error)
}

// Expander grows pool data and metadata LVs.  Implementations must be
// idempotent with respect to a size that has already been reached.
type Expander interface {
	ExtendPoolData(ctx context.Context, vgName, poolName string, newTotalBytes int64) error
	ExtendPoolMetadata(ctx context.Context, vgName, poolName string, growBytes int64) error
}

// WriteRateReader answers the write rate (bytes/s) the calling node's
// kernel observed on a volume group's PV devices, averaged over the
// node's rate window.  ok=false means "unknown" - not sampled long
// enough, the counters reset (node restart), or the devices are not
// visible - and callers must treat unknown exactly like a rate of 0:
// the forecast term fails open (issue #652).  The production
// implementation is the node package's write-rate recorder; the
// poller runs on the pool host, where every thin write of the pool
// lands on the PV counters, so a node-local source suffices and no
// cross-node data is needed here.
type WriteRateReader interface {
	WriteRate(vgName string) (rateBytesPerSec float64, ok bool)
}

// Sink delivers operator-visible outcomes: Kubernetes events on the
// ThinPoolLv object and the Expandable status condition.
type Sink interface {
	Eventf(pool *v1alpha1.ThinPoolLv, eventType, reason, messageFmt string, args ...interface{})
	// SetExpandable merges the condition into the ThinPoolLv status and
	// persists it only if it actually changed.
	SetExpandable(ctx context.Context, pool *v1alpha1.ThinPoolLv, cond metav1.Condition) error
}

// Manager combines a Config with a UsageReader, Expander and Sink to run one
// usage-probe + potential-extension per reconcile pass.  It is safe for
// concurrent use.
type Manager struct {
	Cfg      Config
	Reader   UsageReader
	Expander Expander
	Sink     Sink

	// Rates supplies the observed write rate for the issue #652
	// forecast layer; nil (or a rate that is unknown) disables the
	// layer, keeping the Threshold backstop alone.
	Rates WriteRateReader

	// NodeName labels the VG-free gauge rows of this node (the
	// metric reference on the VGFreeExhausted condition, issue #484).
	// The zero value resolves to config.LocalNodeName at use time -
	// same live default as the thin-pool usage recorder.
	NodeName string

	// now is injectable for deterministic rate-limit tests.
	now func() time.Time

	mu            sync.Mutex
	lastFullEvent map[string]time.Time
}

func NewManager(cfg Config, reader UsageReader, expander Expander, sink Sink) *Manager {
	return &Manager{
		Cfg:           cfg,
		Reader:        reader,
		Expander:      expander,
		Sink:          sink,
		now:           time.Now,
		lastFullEvent: make(map[string]time.Time),
	}
}

// Check probes one thin pool and expands it if necessary.  It returns true
// when the pool is active and was successfully probed, i.e. when the caller
// should schedule a follow-up reconcile via
// ctrl.Result{RequeueAfter: m.Cfg.Interval}.  Inactive or deleted pools return
// false so polling stops until the pool state changes again.
func (m *Manager) Check(ctx context.Context, pool *v1alpha1.ThinPoolLv) (requeue bool, err error) {
	if m == nil || !m.Cfg.Enabled {
		return false, nil
	}

	log := log.FromContext(ctx).WithValues("thinPoolLv", pool.Name, "vgName", pool.Spec.VgName)

	usage, err := m.Reader.ReadPoolUsage(ctx, pool.Spec.VgName, pool.Name)
	if err != nil {
		return false, err
	}
	if usage == nil || (!usage.HasData && !usage.HasMetadata) {
		// The pool LV does not exist or is not active: lvm does not
		// report usage counters, so polling has nothing to do until an
		// activation changes the situation (which itself triggers a
		// reconcile).
		log.V(1).Info("Thin pool not active; skipping autoextend usage probe")
		return false, nil
	}

	space, err := m.Reader.ReadVGSpace(ctx, pool.Spec.VgName)
	if err != nil {
		return false, err
	}
	vgFree := space.FreeBytes

	// Prefer metadata extensions over data: a full tmeta LV wedges the whole
	// pool fatally, while data exhaustion only blocks new allocations.  Data
	// is picked up on the next pass (RequeueAfter below).
	if usage.HasMetadata && usage.MetadataPercent >= m.Cfg.Threshold {
		return m.extendMetadata(ctx, pool, usage, vgFree)
	}

	if usage.HasData && usage.DataPercent >= m.Cfg.Threshold {
		return m.extendData(ctx, pool, usage, vgFree, extendTrigger{
			verdict: fmt.Sprintf("data usage %.2f%% reached the autoextend threshold %.0f%%",
				usage.DataPercent, m.Cfg.Threshold),
			short: fmt.Sprintf("data usage %.2f%% >= threshold %.0f%%",
				usage.DataPercent, m.Cfg.Threshold),
		})
	}

	// Issue #652 (layer 3): at the write pace this node observes, the
	// pool is projected to hit the usage cliff within one forecast
	// window - extend now instead of waiting for the percent trigger
	// to catch the cliff as it happens.  The forecast can only extend
	// EARLIER: with the window off, no rate reader wired, or the rate
	// unknown (never sampled, counters reset by a node restart), this
	// pass is a no-op and the Threshold above stays the sole trigger.
	if due, rate := m.forecastDue(usage, pool.Spec.VgName); due {
		free := float64(usage.SizeBytes) * (100 - usage.DataPercent) / 100
		return m.extendData(ctx, pool, usage, vgFree, extendTrigger{
			verdict: fmt.Sprintf(
				"data usage %.2f%% is projected to reach the autoextend threshold %.0f%% within KUBUSAN_FORECAST_WINDOW (%v) at the observed write rate of %.0f bytes/s",
				usage.DataPercent, m.Cfg.Threshold, m.Cfg.ForecastWindow, rate),
			short: fmt.Sprintf(
				"projected time to threshold %.0f s < forecast window %v at observed %.0f bytes/s",
				free/rate, m.Cfg.ForecastWindow, rate),
		})
	}

	// Usage fine: make sure a previously raised VGFreeExhausted condition
	// is cleared.  SetExpandable is a no-op write when unchanged.
	if err := m.setExpandable(ctx, pool); err != nil {
		return true, err
	}

	return true, nil
}

// extendTrigger says in operator-visible text why a data extension
// happened: the Threshold backstop or the issue #652 forecast.
type extendTrigger struct {
	// verdict names the situation in the VGFreeExhausted report when
	// the extension is impossible because the group has no space.
	verdict string
	// short is the parenthetical of the ThinPoolExtended event.
	short string
}

// forecastDue reports whether the issue #652 rate term demands an
// extension of this pool now: percent-derived data headroom below
// observed rate x forecast window.  Unknown rates (and an inactive
// pool, and a disabled window or unwired reader) answer "not due" -
// fail-open, exactly like the admission's rate term.  The headroom is
// computed from lvs's usage percentage, never from the absolute
// data_free column: released LVM does not report it (issue #650) and
// the forecast must work without it.
func (m *Manager) forecastDue(usage *PoolUsage, vgName string) (bool, float64) {
	if m.Cfg.ForecastWindow <= 0 || m.Rates == nil || !usage.HasData {
		return false, 0
	}
	rate, ok := m.Rates.WriteRate(vgName)
	if !ok || rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
		return false, 0
	}
	free := float64(usage.SizeBytes) * (100 - usage.DataPercent) / 100
	return free < rate*m.Cfg.ForecastWindow.Seconds(), rate
}

func (m *Manager) extendData(ctx context.Context, pool *v1alpha1.ThinPoolLv, usage *PoolUsage, vgFree int64, trigger extendTrigger) (bool, error) {
	log := log.FromContext(ctx).WithValues("thinPoolLv", pool.Name, "vgName", pool.Spec.VgName)

	extend, full, newTotal := PlanData(m.Cfg, usage, vgFree)
	if full {
		return true, m.reportNotExpandable(ctx, pool, fmt.Sprintf(
			"thin pool %s/%s %s but volume group %s has no free space left; add capacity to the volume group to allow the pool to grow",
			pool.Spec.VgName, pool.Name, trigger.verdict, pool.Spec.VgName,
		))
	}
	if !extend {
		return true, nil
	}

	if err := m.Expander.ExtendPoolData(ctx, pool.Spec.VgName, pool.Name, newTotal); err != nil {
		return false, err
	}

	newSize, err := m.Reader.ReadLVSizeBytes(ctx, pool.Spec.VgName, pool.Name)
	if err != nil {
		return false, err
	}

	log.Info("Expanded thin pool data", "oldSizeBytes", usage.SizeBytes, "newSizeBytes", newSize, "trigger", trigger.short)
	m.Sink.Eventf(pool, corev1.EventTypeNormal, EventReasonThinPoolExtended,
		"expanded thin pool %s/%s from %d to %d bytes (%s)",
		pool.Spec.VgName, pool.Name, usage.SizeBytes, newSize, trigger.short)

	return true, m.setExpandable(ctx, pool)
}

func (m *Manager) extendMetadata(ctx context.Context, pool *v1alpha1.ThinPoolLv, usage *PoolUsage, vgFree int64) (bool, error) {
	log := log.FromContext(ctx).WithValues("thinPoolLv", pool.Name, "vgName", pool.Spec.VgName)

	tmetaLv := pool.Name + "_tmeta"
	tmetaSize, err := m.Reader.ReadLVSizeBytes(ctx, pool.Spec.VgName, tmetaLv)
	if err != nil {
		return false, err
	}

	extend, full, grow := PlanMetadata(m.Cfg, tmetaSize, vgFree)
	if full {
		return true, m.reportNotExpandable(ctx, pool, fmt.Sprintf(
			"thin pool %s/%s metadata usage %.2f%% reached the autoextend threshold %.0f%% but volume group %s has no free space left; add capacity to the volume group to allow the pool metadata to grow",
			pool.Spec.VgName, pool.Name, usage.MetadataPercent, m.Cfg.Threshold, pool.Spec.VgName,
		))
	}
	if !extend {
		return true, nil
	}

	if err := m.Expander.ExtendPoolMetadata(ctx, pool.Spec.VgName, pool.Name, grow); err != nil {
		return false, err
	}

	newSize, err := m.Reader.ReadLVSizeBytes(ctx, pool.Spec.VgName, tmetaLv)
	if err != nil {
		return false, err
	}

	log.Info("Expanded thin pool metadata", "lv", pool.Spec.VgName+"/"+tmetaLv, "oldSizeBytes", tmetaSize, "newSizeBytes", newSize)
	m.Sink.Eventf(pool, corev1.EventTypeNormal, EventReasonThinPoolExtended,
		"expanded thin pool metadata LV %s/%s from %d to %d bytes (metadata usage %.2f%% >= threshold %.0f%%)",
		pool.Spec.VgName, tmetaLv, tmetaSize, newSize, usage.MetadataPercent, m.Cfg.Threshold)

	return true, m.setExpandable(ctx, pool)
}

func (m *Manager) setExpandable(ctx context.Context, pool *v1alpha1.ThinPoolLv) error {
	return m.Sink.SetExpandable(ctx, pool, metav1.Condition{
		Type:    ConditionExpandable,
		Status:  metav1.ConditionTrue,
		Reason:  ConditionReasonVGFreeAvailable,
		Message: "thin pool usage is below the autoextend threshold or the volume group still has free space",
	})
}

func (m *Manager) reportNotExpandable(ctx context.Context, pool *v1alpha1.ThinPoolLv, message string) error {
	log := log.FromContext(ctx)
	err := fmt.Errorf("%s", message)
	log.Error(err, "Thin pool needs expansion but the volume group is out of free space",
		"thinPoolLv", pool.Name, "vgName", pool.Spec.VgName)

	if m.emitFullEvent(pool) {
		m.Sink.Eventf(pool, corev1.EventTypeWarning, EventReasonThinPoolFull, "%s", message)
	}

	// Issue #484: the condition names the gauge the verdict reads
	// (this node's `vgs` free-space row), so `kubectl describe` hands
	// the operator the exact PromQL selector - no guessing.  The event
	// above keeps the bare prose: events are the story, the condition
	// is the pointer into Prometheus.
	return m.Sink.SetExpandable(ctx, pool, metav1.Condition{
		Type:   ConditionExpandable,
		Status: metav1.ConditionFalse,
		Reason: ConditionReasonVGFreeExhausted,
		Message: conditions.Message("ThinPoolLv", ConditionExpandable, ConditionReasonVGFreeExhausted,
			map[string]string{"node": m.nodeName(), "vg": pool.Spec.VgName}, message),
	})
}

// nodeName resolves the metric label for this node (see the NodeName
// field).
func (m *Manager) nodeName() string {
	if m.NodeName != "" {
		return m.NodeName
	}
	return config.LocalNodeName
}

// emitFullEvent returns true at most once per VGFullEventInterval per pool.
func (m *Manager) emitFullEvent(pool *v1alpha1.ThinPoolLv) bool {
	key := pool.Spec.VgName + "/" + pool.Name

	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	if last, ok := m.lastFullEvent[key]; ok && now.Sub(last) < VGFullEventInterval {
		return false
	}
	m.lastFullEvent[key] = now
	return true
}
