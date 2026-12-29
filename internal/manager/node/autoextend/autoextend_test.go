// SPDX-License-Identifier: Apache-2.0

package autoextend

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/conditions"
)

const miB = int64(1 << 20)
const giB = int64(1 << 30)

func TestParsePoolUsage(t *testing.T) {
	tests := []struct {
		name    string
		out     string
		want    *PoolUsage // nil means expect (nil, nil)
		wantErr bool
	}{
		{
			name: "active pool reports both percentages",
			out:  `{"report":[{"lv":[{"lv_name":"pool0","lv_size":"1073741824","data_percent":"95.10","metadata_percent":"0.75","lv_metadata_size":"4194304"}]}]}`,
			want: &PoolUsage{SizeBytes: 1073741824, DataPercent: 95.10, MetadataPercent: 0.75, MetadataSizeBytes: 4194304, HasData: true, HasMetadata: true},
		},
		{
			name: "lv_metadata_size absent stays zero",
			out:  `{"report":[{"lv":[{"lv_name":"pool0","lv_size":"1073741824","data_percent":"10.00","metadata_percent":"1.50"}]}]}`,
			want: &PoolUsage{SizeBytes: 1073741824, DataPercent: 10.00, MetadataPercent: 1.50, HasData: true, HasMetadata: true},
		},
		{
			name: "inactive pool reports empty percentage strings",
			out:  `{"report":[{"lv":[{"lv_name":"pool0","lv_size":"1073741824","data_percent":"","metadata_percent":""}]}]}`,
			want: &PoolUsage{SizeBytes: 1073741824},
		},
		{
			name: "inactive pool omits percentage fields entirely",
			out:  `{"report":[{"lv":[{"lv_name":"pool0","lv_size":"1073741824"}]}]}`,
			want: &PoolUsage{SizeBytes: 1073741824},
		},
		{
			name: "mixed: data active but metadata empty",
			out:  `{"report":[{"lv":[{"lv_name":"pool0","lv_size":"512","data_percent":"12.34","metadata_percent":""}]}]}`,
			want: &PoolUsage{SizeBytes: 512, DataPercent: 12.34, HasData: true},
		},
		{
			name: "active pool reports absolute free headroom (issue #641)",
			out:  `{"report":[{"lv":[{"lv_name":"pool0","lv_size":"1073741824","data_percent":"99.30","metadata_percent":"7.00","lv_metadata_size":"4194304","data_free":"7516192","metadata_free":"3892838"}]}]}`,
			want: &PoolUsage{SizeBytes: 1073741824, DataPercent: 99.30, MetadataPercent: 7.00, MetadataSizeBytes: 4194304,
				DataFreeBytes: 7516192, MetadataFreeBytes: 3892838,
				HasData: true, HasMetadata: true, HasDataFree: true, HasMetadataFree: true},
		},
		{
			name: "zero free space is reported, not confused with unknown",
			out:  `{"report":[{"lv":[{"lv_name":"pool0","lv_size":"1073741824","data_percent":"100.00","metadata_percent":"99.00","data_free":"0","metadata_free":"4194304"}]}]}`,
			want: &PoolUsage{SizeBytes: 1073741824, DataPercent: 100.00, MetadataPercent: 99.00, DataFreeBytes: 0, MetadataFreeBytes: 4194304,
				HasData: true, HasMetadata: true, HasDataFree: true, HasMetadataFree: true},
		},
		{
			name: "inactive pool reports empty free fields",
			out:  `{"report":[{"lv":[{"lv_name":"pool0","lv_size":"1073741824","data_percent":"","metadata_percent":"","data_free":"","metadata_free":""}]}]}`,
			want: &PoolUsage{SizeBytes: 1073741824},
		},
		{
			name: "pool gone: empty lv list",
			out:  `{"report":[{"lv":[]}]}`,
			want: nil,
		},
		{
			name: "lvm warning line before the JSON is ignored",
			out: "  WARNING: Something chatty on stderr\n" +
				`{"report":[{"lv":[{"lv_name":"pool0","lv_size":"1024","data_percent":"50.00","metadata_percent":"1.00"}]}]}`,
			want: &PoolUsage{SizeBytes: 1024, DataPercent: 50.00, MetadataPercent: 1.00, HasData: true, HasMetadata: true},
		},
		{
			// lab3 incident fixture: this exact libdevmapper warning appears
			// when DM_DISABLE_UDEV=1 is set on a udev-managed host.
			name: "DM_DISABLE_UDEV warning before the JSON is ignored",
			out: "  Udev is running and DM_DISABLE_UDEV environment variable is set. " +
				"Bypassing udev, device-mapper library will manage device nodes in device directory.\n" +
				`{"report":[{"lv":[{"lv_name":"pool0","lv_size":"1024","data_percent":"50.00","metadata_percent":"1.00"}]}]}`,
			want: &PoolUsage{SizeBytes: 1024, DataPercent: 50.00, MetadataPercent: 1.00, HasData: true, HasMetadata: true},
		},
		{
			name: "warning with braces after the JSON is ignored",
			out: `{"report":[{"lv":[{"lv_name":"pool0","lv_size":"1024","data_percent":"50.00","metadata_percent":""}]}]}` +
				"\n  WARNING: chatty {with braces} after the report\n",
			want: &PoolUsage{SizeBytes: 1024, DataPercent: 50.00, HasData: true},
		},
		{
			name:    "garbage output is an error",
			out:     "not json at all",
			wantErr: true,
		},
		{
			name:    "empty lv_size is an error",
			out:     `{"report":[{"lv":[{"lv_name":"pool0","lv_size":"","data_percent":"50.00","metadata_percent":"1.00"}]}]}`,
			wantErr: true,
		},
		{
			name:    "unparseable data_percent is an error",
			out:     `{"report":[{"lv":[{"lv_name":"pool0","lv_size":"1024","data_percent":"n/a","metadata_percent":""}]}]}`,
			wantErr: true,
		},
		{
			name:    "unparseable metadata_percent is an error",
			out:     `{"report":[{"lv":[{"lv_name":"pool0","lv_size":"1024","data_percent":"","metadata_percent":"NaN%"}]}]}`,
			wantErr: true,
		},
		{
			name:    "unparseable lv_metadata_size is an error",
			out:     `{"report":[{"lv":[{"lv_name":"pool0","lv_size":"1024","data_percent":"50.00","metadata_percent":"","lv_metadata_size":"4m"}]}]}`,
			wantErr: true,
		},
		{
			name:    "unparseable data_free is an error",
			out:     `{"report":[{"lv":[{"lv_name":"pool0","lv_size":"1024","data_percent":"50.00","metadata_percent":"","data_free":"4m"}]}]}`,
			wantErr: true,
		},
		{
			name:    "unparseable metadata_free is an error",
			out:     `{"report":[{"lv":[{"lv_name":"pool0","lv_size":"1024","data_percent":"50.00","metadata_percent":"","metadata_free":"4m"}]}]}`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParsePoolUsage([]byte(tt.out))
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got usage %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.want == nil {
				if got != nil {
					t.Fatalf("expected nil usage, got %+v", got)
				}
				return
			}
			if got == nil {
				t.Fatalf("expected usage %+v, got nil", tt.want)
			}
			if *got != *tt.want {
				t.Fatalf("got %+v, want %+v", *got, *tt.want)
			}
		})
	}
}

func TestParseVGSpace(t *testing.T) {
	tests := []struct {
		name    string
		out     string
		want    VGSpace
		wantErr bool
	}{
		{
			name: "free and total parsed",
			out:  `{"report":[{"vg":[{"vg_name":"vg0","vg_free":"1073741824","vg_size":"10737418240"}]}]}`,
			want: VGSpace{FreeBytes: 1073741824, TotalBytes: 10737418240},
		},
		{
			name: "zero free space parsed",
			out:  `{"report":[{"vg":[{"vg_name":"vg0","vg_free":"0","vg_size":"10737418240"}]}]}`,
			want: VGSpace{FreeBytes: 0, TotalBytes: 10737418240},
		},
		{
			name: "warning lines stripped",
			out:  "  WARNING: chatty\n" + `{"report":[{"vg":[{"vg_name":"vg0","vg_free":"42","vg_size":"4096"}]}]}`,
			want: VGSpace{FreeBytes: 42, TotalBytes: 4096},
		},
		{
			name:    "no vg row is an error",
			out:     `{"report":[{"vg":[]}]}`,
			wantErr: true,
		},
		{
			name:    "empty vg_free is an error",
			out:     `{"report":[{"vg":[{"vg_name":"vg0","vg_free":"","vg_size":"4096"}]}]}`,
			wantErr: true,
		},
		{
			name:    "missing vg_size is an error",
			out:     `{"report":[{"vg":[{"vg_name":"vg0","vg_free":"42"}]}]}`,
			wantErr: true,
		},
		{
			name:    "unparseable vg_size is an error",
			out:     `{"report":[{"vg":[{"vg_name":"vg0","vg_free":"42","vg_size":"n/a"}]}]}`,
			wantErr: true,
		},
		{
			name:    "garbage is an error",
			out:     "not json at all",
			wantErr: true,
		},
		{
			name:    "broken JSON starting with a brace is an error",
			out:     "{report [{\"vg_free\": oops}",
			wantErr: true,
		},
		{
			// noise must not mask a truncated report: a decodable prefix
			// alone does not make the missing vg_free acceptable.
			name: "warning plus truncated JSON body is an error",
			out: "  WARNING: chatty\n" +
				`{"report":[{"vg":[{"vg_name":"vg0","vg_free"`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseVGSpace([]byte(tt.out))
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestPlanData(t *testing.T) {
	tests := []struct {
		name         string
		sizeBytes    int64
		vgFreeBytes  int64
		wantExtend   bool
		wantFull     bool
		wantNewTotal int64
	}{
		{
			name: "grows by 20 percent",
			// DefaultConfig Percent = 20
			sizeBytes: 100 * giB, vgFreeBytes: 100 * giB,
			wantExtend: true, wantNewTotal: 120 * giB,
		},
		{
			name: "growth is rounded down to the 512-byte sector size",
			// ceil(999 * 1.2) = ceil(1198.8) = 1199, floored to 1024
			sizeBytes: 999, vgFreeBytes: giB,
			wantExtend: true, wantNewTotal: 1024,
		},
		{
			name: "512Mi pool growth aligns to sector (OCP live repro)",
			// 512Mi * 1.2 = 644245094.4 -> ceil 644245095 is NOT a multiple
			// of 512 and was rejected by lvextend ("Size is not a multiple
			// of 512"); must floor to 644244992.
			sizeBytes: 512 * miB, vgFreeBytes: 100 * giB,
			wantExtend: true, wantNewTotal: 644244992,
		},
		{
			name:      "capped at vg free space",
			sizeBytes: 100 * giB, vgFreeBytes: 1 * giB,
			wantExtend: true, wantNewTotal: 101 * giB,
		},
		{
			name:      "zero vg free means full",
			sizeBytes: 100 * giB, vgFreeBytes: 0,
			wantFull: true,
		},
		{
			name:      "negative vg free means full",
			sizeBytes: 100 * giB, vgFreeBytes: -5,
			wantFull: true,
		},
		{
			name:      "zero percent grows nothing",
			sizeBytes: 100 * giB, vgFreeBytes: 100 * giB,
			// handled below by overriding percent
		},
	}

	cfg := DefaultConfig()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testCfg := cfg
			if tt.name == "zero percent grows nothing" {
				testCfg.Percent = 0
			}
			usage := &PoolUsage{SizeBytes: tt.sizeBytes, DataPercent: 95, HasData: true}
			extend, full, newTotal := PlanData(testCfg, usage, tt.vgFreeBytes)
			if extend != tt.wantExtend || full != tt.wantFull || newTotal != tt.wantNewTotal {
				t.Fatalf("got (extend=%v full=%v newTotal=%d), want (extend=%v full=%v newTotal=%d)",
					extend, full, newTotal, tt.wantExtend, tt.wantFull, tt.wantNewTotal)
			}
		})
	}
}

// TestPlanDataReserve covers the issue #641 reserve target: with
// cfg.ReserveBytes set the data LV keeps at least that much headroom
// after the extension (used + ReserveBytes wins over the Percent step
// when bigger), still capped by the volume group's free space and
// sector-aligned; the trigger behavior (caller's Threshold check) is
// untouched, and an unset reserve keeps the historical math.
func TestPlanDataReserve(t *testing.T) {
	tests := []struct {
		name         string
		reserveBytes int64
		usage        PoolUsage
		vgFreeBytes  int64
		wantExtend   bool
		wantFull     bool
		wantNewTotal int64
	}{
		{
			// The fire-demo shape: a small pool near the cliff where the
			// 20% step leaves seconds of headroom.  10 GiB at 95% used is
			// 9.5 GiB; reserve 8 GiB lifts the target from 12 to 17.5 GiB.
			name:         "reserve raises the target above the percent step",
			reserveBytes: 8 * giB,
			usage:        PoolUsage{SizeBytes: 10 * giB, DataPercent: 95, HasData: true},
			vgFreeBytes:  20 * giB,
			wantExtend:   true, wantNewTotal: 17*giB + 512*miB,
		},
		{
			name:         "percent step already covers the reserve",
			reserveBytes: 4 * giB,
			usage:        PoolUsage{SizeBytes: 10 * giB, DataPercent: 50, HasData: true},
			vgFreeBytes:  20 * giB,
			wantExtend:   true, wantNewTotal: 12 * giB,
		},
		{
			name:         "reserve target still capped by vg free",
			reserveBytes: 8 * giB,
			usage:        PoolUsage{SizeBytes: 10 * giB, DataPercent: 95, HasData: true},
			vgFreeBytes:  3 * giB,
			wantExtend:   true, wantNewTotal: 13 * giB,
		},
		{
			name:         "exhausted vg reports full regardless of reserve",
			reserveBytes: 8 * giB,
			usage:        PoolUsage{SizeBytes: 10 * giB, DataPercent: 95, HasData: true},
			vgFreeBytes:  0,
			wantFull:     true,
		},
		{
			// Metadata-driven probe without a data reading: the reserve
			// term needs used bytes and stays out; Percent math applies.
			name:         "no data reading keeps the historical step",
			reserveBytes: 100 * giB,
			usage:        PoolUsage{SizeBytes: 10 * giB},
			vgFreeBytes:  20 * giB,
			wantExtend:   true, wantNewTotal: 12 * giB,
		},
		{
			name:         "zero reserve is byte-for-byte the historical math",
			reserveBytes: 0,
			usage:        PoolUsage{SizeBytes: 10 * giB, DataPercent: 99.7, HasData: true},
			vgFreeBytes:  20 * giB,
			wantExtend:   true, wantNewTotal: 12 * giB,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.ReserveBytes = tt.reserveBytes
			extend, full, newTotal := PlanData(cfg, &tt.usage, tt.vgFreeBytes)
			if extend != tt.wantExtend || full != tt.wantFull || newTotal != tt.wantNewTotal {
				t.Fatalf("got (extend=%v full=%v total=%d), want (extend=%v full=%v total=%d)",
					extend, full, newTotal, tt.wantExtend, tt.wantFull, tt.wantNewTotal)
			}
			if extend && newTotal%SectorSizeBytes != 0 {
				t.Errorf("newTotal %d is not sector aligned", newTotal)
			}
		})
	}
}

func TestPlanMetadata(t *testing.T) {
	tests := []struct {
		name        string
		tmetaBytes  int64
		vgFreeBytes int64
		wantExtend  bool
		wantFull    bool
		wantGrow    int64
	}{
		{
			name: "proportional growth above the minimum",
			// 1 GiB * 20% = 214748364.8 -> ceil = 214748365 >= 4 MiB,
			// then floored to the 512-byte sector size
			tmetaBytes: giB, vgFreeBytes: 100 * giB,
			wantExtend: true, wantGrow: 214748160,
		},
		{
			name:       "minimum 4 MiB growth for small tmeta",
			tmetaBytes: 1 * miB, vgFreeBytes: 100 * miB,
			wantExtend: true, wantGrow: 4 * miB,
		},
		{
			name:       "growth capped at vg free",
			tmetaBytes: giB, vgFreeBytes: 1 * miB,
			wantExtend: true, wantGrow: 1 * miB,
		},
		{
			name:       "zero vg free means full",
			tmetaBytes: giB, vgFreeBytes: 0,
			wantFull: true,
		},
	}

	cfg := DefaultConfig()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			extend, full, grow := PlanMetadata(cfg, tt.tmetaBytes, tt.vgFreeBytes)
			if extend != tt.wantExtend || full != tt.wantFull || grow != tt.wantGrow {
				t.Fatalf("got (extend=%v full=%v grow=%d), want (extend=%v full=%v grow=%d)",
					extend, full, grow, tt.wantExtend, tt.wantFull, tt.wantGrow)
			}
		})
	}
}

// --- fakes ---------------------------------------------------------------

type fakeReader struct {
	usage    *PoolUsage
	usageErr error

	vgFree    int64
	vgFreeErr error

	// scripted per-LV sizes; the last entry repeats once exhausted
	sizeQueue map[string][]int64
	sizeCalls []string

	usageCalls  int
	vgFreeCalls int
}

func (f *fakeReader) ReadPoolUsage(_ context.Context, _, _ string) (*PoolUsage, error) {
	f.usageCalls++
	return f.usage, f.usageErr
}

func (f *fakeReader) ReadVGSpace(_ context.Context, _ string) (VGSpace, error) {
	f.vgFreeCalls++
	return VGSpace{FreeBytes: f.vgFree}, f.vgFreeErr
}

func (f *fakeReader) ReadLVSizeBytes(_ context.Context, vgName, lvName string) (int64, error) {
	f.sizeCalls = append(f.sizeCalls, vgName+"/"+lvName)
	q := f.sizeQueue[lvName]
	if len(q) == 0 {
		return 0, fmt.Errorf("unexpected size read for %s", vgName+"/"+lvName)
	}
	if len(q) > 1 {
		f.sizeQueue[lvName] = q[1:]
	}
	return q[0], nil
}

type dataCall struct {
	vg, pool string
	newTotal int64
}

type metaCall struct {
	vg, pool string
	grow     int64
}

type fakeExpander struct {
	dataCalls []dataCall
	metaCalls []metaCall
	dataErr   error
	metaErr   error
}

func (f *fakeExpander) ExtendPoolData(_ context.Context, vg, pool string, newTotal int64) error {
	f.dataCalls = append(f.dataCalls, dataCall{vg, pool, newTotal})
	return f.dataErr
}

func (f *fakeExpander) ExtendPoolMetadata(_ context.Context, vg, pool string, grow int64) error {
	f.metaCalls = append(f.metaCalls, metaCall{vg, pool, grow})
	return f.metaErr
}

type recordedEvent struct {
	eventType string
	reason    string
	message   string
}

type fakeSink struct {
	events     []recordedEvent
	conditions []metav1.Condition
	setErr     error
}

func (f *fakeSink) Eventf(_ *v1alpha1.ThinPoolLv, eventType, reason, messageFmt string, args ...interface{}) {
	f.events = append(f.events, recordedEvent{eventType, reason, fmt.Sprintf(messageFmt, args...)})
}

func (f *fakeSink) SetExpandable(_ context.Context, _ *v1alpha1.ThinPoolLv, cond metav1.Condition) error {
	f.conditions = append(f.conditions, cond)
	return f.setErr
}

func testPool() *v1alpha1.ThinPoolLv {
	return &v1alpha1.ThinPoolLv{
		ObjectMeta: metav1.ObjectMeta{Name: "pool0"},
		Spec:       v1alpha1.ThinPoolLvSpec{VgName: "vg0", SizeBytes: 512},
	}
}

// --- decision logic ------------------------------------------------------

func TestCheck(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		// reader/expander state for the single Check invocation
		usage       *PoolUsage
		usageErr    error
		vgFree      int64
		sizeQueue   map[string][]int64
		expanderErr error

		wantRequeue      bool
		wantDataExtend   []dataCall
		wantMetaExtend   []metaCall
		wantEventReasons []string
		wantEventTypes   []string
		wantCondition    []metav1.Condition // in order; empty means none
		wantErr          bool
	}{
		{
			name:        "disabled skips everything",
			cfg:         Config{Enabled: false, Threshold: DefaultThreshold, Percent: DefaultPercent, Interval: DefaultInterval},
			usage:       &PoolUsage{SizeBytes: 100 * giB, DataPercent: 99, HasData: true},
			wantRequeue: false,
		},
		{
			name:        "pool gone (nil usage) skips without requeue",
			cfg:         DefaultConfig(),
			usage:       nil,
			wantRequeue: false,
		},
		{
			name:        "inactive pool (no counters) skips without requeue",
			cfg:         DefaultConfig(),
			usage:       &PoolUsage{SizeBytes: 100 * giB},
			wantRequeue: false,
		},
		{
			name:        "usage below threshold polls and stays expandable",
			cfg:         DefaultConfig(),
			usage:       &PoolUsage{SizeBytes: 100 * giB, DataPercent: 94.9, MetadataPercent: 1, HasData: true, HasMetadata: true},
			vgFree:      giB,
			wantRequeue: true,
			wantCondition: []metav1.Condition{
				cond(metav1.ConditionTrue, ConditionReasonVGFreeAvailable),
			},
		},
		{
			name:        "data at threshold extends data",
			cfg:         DefaultConfig(),
			usage:       &PoolUsage{SizeBytes: 100 * giB, DataPercent: 95, MetadataPercent: 2, HasData: true, HasMetadata: true},
			vgFree:      100 * giB,
			sizeQueue:   map[string][]int64{"pool0": {120 * giB}},
			wantRequeue: true,
			wantDataExtend: []dataCall{
				{"vg0", "pool0", 120 * giB},
			},
			wantEventReasons: []string{EventReasonThinPoolExtended},
			wantEventTypes:   []string{"Normal"},
			wantCondition: []metav1.Condition{
				cond(metav1.ConditionTrue, ConditionReasonVGFreeAvailable),
			},
		},
		{
			name:        "metadata above threshold is preferred over data",
			cfg:         DefaultConfig(),
			usage:       &PoolUsage{SizeBytes: 100 * giB, DataPercent: 99, MetadataPercent: 99, HasData: true, HasMetadata: true},
			vgFree:      100 * giB,
			sizeQueue:   map[string][]int64{"pool0_tmeta": {200 * miB, 204 * miB}},
			wantRequeue: true,
			wantMetaExtend: []metaCall{
				// grow = max(4 MiB, ceil(200 MiB * 0.2)) = 40 MiB
				{"vg0", "pool0", 40 * miB},
			},
			wantEventReasons: []string{EventReasonThinPoolExtended},
			wantEventTypes:   []string{"Normal"},
			wantCondition: []metav1.Condition{
				cond(metav1.ConditionTrue, ConditionReasonVGFreeAvailable),
			},
		},
		{
			name:             "metadata exceeded without vg free raises ThinPoolFull",
			cfg:              DefaultConfig(),
			usage:            &PoolUsage{SizeBytes: 100 * giB, DataPercent: 10, MetadataPercent: 96, HasData: true, HasMetadata: true},
			vgFree:           0,
			sizeQueue:        map[string][]int64{"pool0_tmeta": {200 * miB}},
			wantRequeue:      true,
			wantEventReasons: []string{EventReasonThinPoolFull},
			wantEventTypes:   []string{"Warning"},
			wantCondition: []metav1.Condition{
				cond(metav1.ConditionFalse, ConditionReasonVGFreeExhausted),
			},
		},
		{
			name:             "data exceeded without vg free raises ThinPoolFull",
			cfg:              DefaultConfig(),
			usage:            &PoolUsage{SizeBytes: 100 * giB, DataPercent: 95, MetadataPercent: 1, HasData: true, HasMetadata: true},
			vgFree:           0,
			wantRequeue:      true,
			wantEventReasons: []string{EventReasonThinPoolFull},
			wantEventTypes:   []string{"Warning"},
			wantCondition: []metav1.Condition{
				cond(metav1.ConditionFalse, ConditionReasonVGFreeExhausted),
			},
		},
		{
			name:        "usage reader error propagates",
			cfg:         DefaultConfig(),
			usageErr:    errors.New("lvs exploded"),
			wantErr:     true,
			wantRequeue: false,
		},
		{
			name:        "expander error propagates",
			cfg:         DefaultConfig(),
			usage:       &PoolUsage{SizeBytes: 100 * giB, DataPercent: 99, HasData: true},
			vgFree:      100 * giB,
			expanderErr: errors.New("lvextend exploded"),
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader := &fakeReader{
				usage:     tt.usage,
				usageErr:  tt.usageErr,
				vgFree:    tt.vgFree,
				sizeQueue: tt.sizeQueue,
			}
			expander := &fakeExpander{dataErr: tt.expanderErr, metaErr: tt.expanderErr}
			sink := &fakeSink{}

			m := NewManager(tt.cfg, reader, expander, sink)

			requeue, err := m.Check(context.Background(), testPool())
			if requeue != tt.wantRequeue {
				t.Fatalf("requeue: got %v, want %v", requeue, tt.wantRequeue)
			}

			switch {
			case tt.wantErr && err == nil:
				t.Fatal("expected error, got nil")
			case !tt.wantErr && err != nil:
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantErr {
				return
			}

			if len(expander.dataCalls) != len(tt.wantDataExtend) {
				t.Fatalf("data extends: got %v, want %v", expander.dataCalls, tt.wantDataExtend)
			}
			for i := range tt.wantDataExtend {
				if expander.dataCalls[i] != tt.wantDataExtend[i] {
					t.Fatalf("data extend %d: got %+v, want %+v", i, expander.dataCalls[i], tt.wantDataExtend[i])
				}
			}
			if len(expander.metaCalls) != len(tt.wantMetaExtend) {
				t.Fatalf("meta extends: got %v, want %v", expander.metaCalls, tt.wantMetaExtend)
			}
			for i := range tt.wantMetaExtend {
				if expander.metaCalls[i] != tt.wantMetaExtend[i] {
					t.Fatalf("meta extend %d: got %+v, want %+v", i, expander.metaCalls[i], tt.wantMetaExtend[i])
				}
			}

			if len(sink.events) != len(tt.wantEventReasons) {
				t.Fatalf("events: got %+v, want reasons %v", sink.events, tt.wantEventReasons)
			}
			for i, reason := range tt.wantEventReasons {
				if sink.events[i].reason != reason {
					t.Fatalf("event %d reason: got %q, want %q", i, sink.events[i].reason, reason)
				}
			}
			for i, wantType := range tt.wantEventTypes {
				if sink.events[i].eventType != wantType {
					t.Fatalf("event %d type: got %q, want %q", i, sink.events[i].eventType, wantType)
				}
			}

			if len(sink.conditions) != len(tt.wantCondition) {
				t.Fatalf("conditions: got %+v, want %+v", sink.conditions, tt.wantCondition)
			}
			for i := range tt.wantCondition {
				if sink.conditions[i].Type != tt.wantCondition[i].Type ||
					sink.conditions[i].Status != tt.wantCondition[i].Status ||
					sink.conditions[i].Reason != tt.wantCondition[i].Reason {
					t.Fatalf("condition %d: got %+v, want %+v", i, sink.conditions[i], tt.wantCondition[i])
				}
			}
		})
	}
}

func cond(status metav1.ConditionStatus, reason string) metav1.Condition {
	return metav1.Condition{Type: ConditionExpandable, Status: status, Reason: reason}
}

// Issue #484 gap 3: the VGFreeExhausted verdict names the gauge the
// autoextend poll itself writes for this node/VG, so `kubectl describe`
// hands the operator the copy-paste-ready PromQL selector (docs/15
// "From conditions to metrics"); the Warning event keeps the bare prose.
func TestNotExpandableMessageCarriesMetricReference(t *testing.T) {
	reader := &fakeReader{
		usage:  &PoolUsage{SizeBytes: 100 * giB, DataPercent: 95, HasData: true},
		vgFree: 0,
	}
	sink := &fakeSink{}
	m := NewManager(DefaultConfig(), reader, &fakeExpander{}, sink)
	m.NodeName = "w1"

	if _, err := m.Check(context.Background(), testPool()); err != nil {
		t.Fatalf("Check: %v", err)
	}
	if len(sink.conditions) != 1 {
		t.Fatalf("conditions = %+v, want the one VGFreeExhausted verdict", sink.conditions)
	}
	got := sink.conditions[0].Message
	if want := `see metric kubusan_vg_free_bytes{node="w1",vg="vg0"}: `; !strings.HasPrefix(got, want) {
		t.Errorf("message = %q, want it to start with %q", got, want)
	}
	// Issue #484 gap 3 (runbook tail): KubuSanVGSpaceLow alerts on this
	// series, so its runbook rides in the message too.
	if want := `(runbook ` + conditions.RunbookBase + `#kubusanvgspacelow)`; !strings.HasSuffix(got, want) {
		t.Errorf("message = %q, want it to end with %q", got, want)
	}
	if len(sink.events) != 1 || strings.HasPrefix(sink.events[0].message, conditions.MessagePrefix) {
		t.Errorf("the ThinPoolFull event must keep the bare prose, got %v", sink.events)
	}
}

func TestFullEventRateLimit(t *testing.T) {
	now := time.Unix(1700000000, 0)
	m := NewManager(DefaultConfig(), &fakeReader{}, &fakeExpander{}, &fakeSink{})
	m.now = func() time.Time { return now }

	pool := testPool()

	if !m.emitFullEvent(pool) {
		t.Fatal("first emission must pass")
	}
	if m.emitFullEvent(pool) {
		t.Fatal("immediate second emission must be rate-limited")
	}

	now = now.Add(VGFullEventInterval - time.Minute)
	if m.emitFullEvent(pool) {
		t.Fatal("emission just before the interval must be rate-limited")
	}

	now = now.Add(time.Minute) // exactly one interval after the first
	if !m.emitFullEvent(pool) {
		t.Fatal("emission after the interval must pass")
	}

	// a different pool is rate-limited independently
	other := testPool()
	other.Name = "pool1"
	if !m.emitFullEvent(other) {
		t.Fatal("other pool must not share the rate limit")
	}
}

func TestConfigFromEnv(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantCfg Config
	}{
		{
			name:    "defaults without env",
			env:     map[string]string{},
			wantCfg: DefaultConfig(),
		},
		{
			name:    "disabled",
			env:     map[string]string{"KUBUSAN_AUTOEXTEND_DISABLED": "true"},
			wantCfg: Config{Enabled: false, Threshold: DefaultThreshold, Percent: DefaultPercent, Interval: DefaultInterval},
		},
		{
			name:    "disabled uppercase",
			env:     map[string]string{"KUBUSAN_AUTOEXTEND_DISABLED": "TRUE"},
			wantCfg: Config{Enabled: false, Threshold: DefaultThreshold, Percent: DefaultPercent, Interval: DefaultInterval},
		},
		{
			name:    "other values do not disable",
			env:     map[string]string{"KUBUSAN_AUTOEXTEND_DISABLED": "false"},
			wantCfg: DefaultConfig(),
		},
		{
			name:    "interval override",
			env:     map[string]string{"KUBUSAN_AUTOEXTEND_INTERVAL": "2m"},
			wantCfg: Config{Enabled: true, Threshold: DefaultThreshold, Percent: DefaultPercent, Interval: 2 * time.Minute},
		},
		{
			name:    "invalid interval keeps default",
			env:     map[string]string{"KUBUSAN_AUTOEXTEND_INTERVAL": "45"},
			wantCfg: DefaultConfig(),
		},
		{
			name:    "threshold and percent overrides",
			env:     map[string]string{"KUBUSAN_AUTOEXTEND_THRESHOLD": "88.5", "KUBUSAN_AUTOEXTEND_PERCENT": "10"},
			wantCfg: Config{Enabled: true, Threshold: 88.5, Percent: 10, Interval: DefaultInterval},
		},
		{
			name:    "invalid threshold and percent keep defaults",
			env:     map[string]string{"KUBUSAN_AUTOEXTEND_THRESHOLD": "high", "KUBUSAN_AUTOEXTEND_PERCENT": ""},
			wantCfg: DefaultConfig(),
		},
		{
			name:    "reserve bytes override (issue #641)",
			env:     map[string]string{"KUBUSAN_AUTOEXTEND_RESERVE_BYTES": "8589934592"},
			wantCfg: Config{Enabled: true, Threshold: DefaultThreshold, Percent: DefaultPercent, Interval: DefaultInterval, ReserveBytes: 8 * giB},
		},
		{
			name:    "invalid or negative reserve keeps the default",
			env:     map[string]string{"KUBUSAN_AUTOEXTEND_RESERVE_BYTES": "-1"},
			wantCfg: DefaultConfig(),
		},
		{
			// issue #652: the forecast window parses through the
			// shared config helper (fail-open to off on garbage).
			name:    "forecast window override",
			env:     map[string]string{"KUBUSAN_FORECAST_WINDOW": "30m"},
			wantCfg: Config{Enabled: true, Threshold: DefaultThreshold, Percent: DefaultPercent, Interval: DefaultInterval, ForecastWindow: 30 * time.Minute},
		},
		{
			name:    "invalid forecast window keeps the default (off)",
			env:     map[string]string{"KUBUSAN_FORECAST_WINDOW": "half an hour"},
			wantCfg: DefaultConfig(),
		},
	}

	envVars := []string{
		"KUBUSAN_AUTOEXTEND_DISABLED",
		"KUBUSAN_AUTOEXTEND_INTERVAL",
		"KUBUSAN_AUTOEXTEND_THRESHOLD",
		"KUBUSAN_AUTOEXTEND_PERCENT",
		"KUBUSAN_AUTOEXTEND_RESERVE_BYTES",
		"KUBUSAN_FORECAST_WINDOW",
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, name := range envVars {
				// t.Setenv cannot unset; simulate absence with empty
				// string, which all parsers treat as "not set".
				v := tt.env[name]
				t.Setenv(name, v)
			}
			got := ConfigFromEnv()
			if got != tt.wantCfg {
				t.Fatalf("got %+v, want %+v", got, tt.wantCfg)
			}
		})
	}
}

// --- issue #652 forecast layer ------------------------------------------

// fakeRates is a canned WriteRateReader.
type fakeRates struct {
	rate float64
	ok   bool
}

func (f *fakeRates) WriteRate(string) (float64, bool) { return f.rate, f.ok }

// TestCheckForecastLayer pins the rate term of issue #652: a pool
// whose percent-derived data headroom is below observed rate x window
// extends NOW instead of waiting for the 95% backstop, and every
// disabled/unknown input leaves the historical behavior untouched.
func TestCheckForecastLayer(t *testing.T) {
	forecast := func() Config {
		cfg := DefaultConfig()
		cfg.ForecastWindow = 30 * time.Minute
		return cfg
	}
	// 50% of a 100 GiB pool: 50 GiB derived headroom.
	halfFull := &PoolUsage{SizeBytes: 100 * giB, DataPercent: 50, HasData: true}

	tests := []struct {
		name           string
		cfg            Config
		usage          *PoolUsage
		vgFree         int64
		rates          *fakeRates
		sizeQueue      map[string][]int64
		wantExtend     []dataCall
		wantEventMsg   string // substring of the single event, if any
		wantEventType  string
		wantReason     string // condition reason
		wantRateCalled bool
	}{
		{
			name:   "free below rate x window extends below the threshold",
			cfg:    forecast(),
			usage:  halfFull,
			vgFree: 100 * giB,
			// 100 MiB/s x 30m = 175.8 GiB > 50 GiB headroom.
			rates:          &fakeRates{rate: 100 * float64(miB), ok: true},
			sizeQueue:      map[string][]int64{"pool0": {120 * giB}},
			wantExtend:     []dataCall{{"vg0", "pool0", 120 * giB}},
			wantEventMsg:   "forecast window",
			wantEventType:  "Normal",
			wantReason:     ConditionReasonVGFreeAvailable,
			wantRateCalled: true,
		},
		{
			name:   "window disabled never consults the rate",
			cfg:    DefaultConfig(),
			usage:  halfFull,
			vgFree: 100 * giB,
			rates:  &fakeRates{rate: 100 * float64(miB), ok: true},
		},
		{
			name:           "unknown rate fails open (no extension)",
			cfg:            forecast(),
			usage:          halfFull,
			vgFree:         100 * giB,
			rates:          &fakeRates{ok: false},
			wantReason:     ConditionReasonVGFreeAvailable,
			wantRateCalled: true,
		},
		{
			name:           "zero rate (idle cluster) extends nothing",
			cfg:            forecast(),
			usage:          halfFull,
			vgFree:         100 * giB,
			rates:          &fakeRates{rate: 0, ok: true},
			wantReason:     ConditionReasonVGFreeAvailable,
			wantRateCalled: true,
		},
		{
			name:           "headroom above rate x window waits",
			cfg:            forecast(),
			usage:          halfFull,
			vgFree:         100 * giB,
			rates:          &fakeRates{rate: 1 * float64(miB), ok: true}, // 1.76 GiB < 50 GiB
			wantReason:     ConditionReasonVGFreeAvailable,
			wantRateCalled: true,
		},
		{
			name:   "forecast breach on an exhausted VG raises ThinPoolFull",
			cfg:    forecast(),
			usage:  halfFull,
			vgFree: 0,
			rates:  &fakeRates{rate: 100 * float64(miB), ok: true},
			// The forecast must warn without waiting for 95%: the
			// condition names the projected exhaustion.
			wantEventMsg:   "KUBUSAN_FORECAST_WINDOW",
			wantEventType:  "Warning",
			wantReason:     ConditionReasonVGFreeExhausted,
			wantRateCalled: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reader := &fakeReader{usage: tc.usage, vgFree: tc.vgFree, sizeQueue: tc.sizeQueue}
			expander := &fakeExpander{}
			sink := &fakeSink{}
			m := NewManager(tc.cfg, reader, expander, sink)
			m.Rates = tc.rates

			if _, err := m.Check(context.Background(), testPool()); err != nil {
				t.Fatalf("Check: %v", err)
			}
			if len(expander.dataCalls) != len(tc.wantExtend) {
				t.Fatalf("data extensions = %v, want %v", expander.dataCalls, tc.wantExtend)
			}
			for i, want := range tc.wantExtend {
				if expander.dataCalls[i] != want {
					t.Errorf("extension %d = %+v, want %+v", i, expander.dataCalls[i], want)
				}
			}
			if tc.wantEventMsg != "" {
				if len(sink.events) != 1 {
					t.Fatalf("events = %v, want one naming %q", sink.events, tc.wantEventMsg)
				}
				if !strings.Contains(sink.events[0].message, tc.wantEventMsg) {
					t.Errorf("event %q must name %q", sink.events[0].message, tc.wantEventMsg)
				}
				if sink.events[0].eventType != tc.wantEventType {
					t.Errorf("event type = %q, want %q", sink.events[0].eventType, tc.wantEventType)
				}
			} else if len(sink.events) != 0 {
				t.Errorf("unexpected events: %v", sink.events)
			}
			if tc.wantReason != "" {
				if len(sink.conditions) != 1 || sink.conditions[0].Reason != tc.wantReason {
					t.Errorf("conditions = %v, want reason %q", sink.conditions, tc.wantReason)
				}
			}
		})
	}
}

// The forecast layer must not change the backstop: at or above the
// threshold the pool extends with the historical threshold wording,
// regardless of the rate.
func TestCheckThresholdBackstopUnchangedWithForecast(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ForecastWindow = 30 * time.Minute
	reader := &fakeReader{
		usage:     &PoolUsage{SizeBytes: 100 * giB, DataPercent: 95, MetadataPercent: 1, HasData: true, HasMetadata: true},
		vgFree:    100 * giB,
		sizeQueue: map[string][]int64{"pool0": {120 * giB}},
	}
	expander := &fakeExpander{}
	sink := &fakeSink{}
	m := NewManager(cfg, reader, expander, sink)
	m.Rates = &fakeRates{rate: 0, ok: false} // unknown rate: the threshold stands alone

	if _, err := m.Check(context.Background(), testPool()); err != nil {
		t.Fatalf("Check: %v", err)
	}
	if len(expander.dataCalls) != 1 || expander.dataCalls[0].newTotal != 120*giB {
		t.Fatalf("threshold backstop did not extend: %v", expander.dataCalls)
	}
	if len(sink.events) != 1 || !strings.Contains(sink.events[0].message, ">= threshold") {
		t.Fatalf("extension event must keep the threshold wording: %v", sink.events)
	}
}
