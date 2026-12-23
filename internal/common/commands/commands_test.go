// SPDX-License-Identifier: Apache-2.0

package commands

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestWithUnscopedLvmConfig(t *testing.T) {
	t.Parallel()
	// Shape mirrors WithLvmConfig: injected right after the verb,
	// exactly one --config, non-lvm argv untouched.
	got := WithUnscopedLvmConfig("lvm", "pvs", "-o", "vg_name", "/dev/x")
	if got[0] != "lvm" || got[1] != "pvs" || got[2] != "--config" {
		t.Fatalf("injection shape wrong: %v", got)
	}
	if n := strings.Count(strings.Join(got, " "), "--config"); n != 1 {
		t.Fatalf("exactly one --config expected, got %d: %v", n, got)
	}
	if !strings.Contains(got[3], "use_devicesfile = 0") {
		t.Errorf("unscoped config must disable the devices file, got %q", got[3])
	}
	if !strings.Contains(got[3], "use_lvmlockd = 1") {
		t.Errorf("unscoped config must keep the shared-VG settings, got %q", got[3])
	}
	if out := WithUnscopedLvmConfig("lsblk", "-d"); !reflect.DeepEqual(out, []string{"lsblk", "-d"}) {
		t.Errorf("non-lvm argv must pass through unchanged, got %v", out)
	}
}

func TestMunge(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "empty",
			input: "",
			want:  "",
		},
		{
			name:  "safe characters pass through unchanged",
			input: "namespace/pvc-1234=abc_XYZ.9-",
			want:  "namespace/pvc-1234=abc_XYZ.9-",
		},
		{
			name:  "colon is escaped",
			input: "a:b",
			want:  "a#3Ab",
		},
		{
			name:  "space is escaped",
			input: "two words",
			want:  "two#20words",
		},
		{
			name:  "non-ascii bytes are escaped individually",
			input: "ä", // U+00E4, UTF-8 0xC3 0xA4
			want:  "#C3#A4",
		},
		{
			name:  "comma is escaped (it separates lvm tags)",
			input: "a,b",
			want:  "a#2Cb",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := munge(tc.input); got != tc.want {
				t.Errorf("munge(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestMungeRoundTripsPVCUIDNames(t *testing.T) {
	t.Parallel()

	// Realistic binding strings ("namespace/name") must survive munging
	// without escaping, since they only contain safe characters.
	binding := "storage/pvc-f47ac10b-58cc-4372-a567-0e02b2c3d479"
	if got := munge(binding); got != binding {
		t.Errorf("munge(%q) = %q, want unchanged", binding, got)
	}
}

func TestLvTargetFromArgs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
		vg   string
		lv   string
		ok   bool
	}{
		{
			name: "lvcreate with devicesfile and long name flag",
			args: []string{"--devicesfile", "vg0", "--type", "linear", "--name", "lv1", "--size", "1024b", "vg0"},
			vg:   "vg0",
			lv:   "lv1",
			ok:   true,
		},
		{
			name: "short name flag",
			args: []string{"--devicesfile", "vg0", "-n", "lv1", "vg0"},
			vg:   "vg0",
			lv:   "lv1",
			ok:   true,
		},
		{
			name: "equals forms",
			args: []string{"--devicesfile=vg0", "--name=lv1"},
			vg:   "vg0",
			lv:   "lv1",
			ok:   true,
		},
		{
			// lvcreate --snapshot vg/src creates --name new: ownership
			// must be verified on the NEW LV, never on the source.
			name: "snapshot keeps the new LV not the source path",
			args: []string{"--devicesfile", "vg0", "--name", "new", "--snapshot", "--permission", "r", "vg0/src"},
			vg:   "vg0",
			lv:   "new",
			ok:   true,
		},
		{
			name: "lvremove path without a name flag",
			args: []string{"--devicesfile", "vg0", "vg0/lv1"},
			vg:   "vg0",
			lv:   "lv1",
			ok:   true,
		},
		{
			name: "devicesfile falls back to the path prefix",
			args: []string{"vg0/lv1"},
			vg:   "vg0",
			lv:   "lv1",
			ok:   true,
		},
		{
			name: "thin flag values are not the target",
			args: []string{"--devicesfile", "vg0", "--type", "thin", "--name", "lv1", "--thinpool", "pool0", "vg0"},
			vg:   "vg0",
			lv:   "lv1",
			ok:   true,
		},
		{
			name: "bare vg has no LV half",
			args: []string{"--devicesfile", "vg0", "vg0"},
		},
		{
			name: "name without vg is not enough",
			args: []string{"--name", "lv1"},
		},
		{
			name: "nothing recognisable",
			args: []string{"--type", "thin", "--thinpool", "pool0", "vg0"},
		},
		{
			name: "trailing dangling flag",
			args: []string{"--devicesfile"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			vg, lv, ok := lvTargetFromArgs(tc.args)
			if ok != tc.ok || vg != tc.vg || lv != tc.lv {
				t.Errorf("lvTargetFromArgs(%q) = %q, %q, %v; want %q, %q, %v",
					tc.args, vg, lv, ok, tc.vg, tc.lv, tc.ok)
			}
		})
	}
}

func TestApplyHostTimeout(t *testing.T) {
	t.Parallel()

	lvm := []string{"lvm", "lvs", "vg0"}
	tests := []struct {
		name        string
		command     []string
		timeout     time.Duration
		want        []string
		wantBounded bool
	}{
		{
			name:        "default bounds the real command",
			command:     lvm,
			timeout:     300 * time.Second,
			want:        []string{"timeout", "-s", "KILL", "300", "lvm", "lvs", "vg0"},
			wantBounded: true,
		},
		{
			name:        "zero disables the wrapper",
			command:     lvm,
			timeout:     0,
			want:        lvm,
			wantBounded: false,
		},
		{
			name:        "negative disables the wrapper",
			command:     lvm,
			timeout:     -1,
			want:        lvm,
			wantBounded: false,
		},
		{
			name:        "sub-second bounds round up to one second",
			command:     lvm,
			timeout:     200 * time.Millisecond,
			want:        []string{"timeout", "-s", "KILL", "1", "lvm", "lvs", "vg0"},
			wantBounded: true,
		},
		{
			name:        "fractional seconds round up",
			command:     lvm,
			timeout:     2501 * time.Millisecond,
			want:        []string{"timeout", "-s", "KILL", "3", "lvm", "lvs", "vg0"},
			wantBounded: true,
		},
		{
			name: "caller-managed timeout is never double-wrapped but stays bounded",
			// The bounded NBD probe shape.
			command:     []string{"timeout", "-s", "KILL", "5", "dd", "if=/dev/nbd3", "of=/dev/null"},
			timeout:     300 * time.Second,
			want:        []string{"timeout", "-s", "KILL", "5", "dd", "if=/dev/nbd3", "of=/dev/null"},
			wantBounded: true,
		},
		{
			// Issue #354: verbs that activate/create/remove/scan
			// devices get the TERM-first shape - SIGTERM at the
			// bound, SIGKILL only after the grace - because
			// killing a scan mid-AIO is the wedge trigger.
			name:        "endangered lvm verbs wrap TERM-first with a kill grace",
			command:     []string{"lvm", "lvchange", "--activate", "ey", "vg0/lv1"},
			timeout:     300 * time.Second,
			want:        []string{"timeout", "-s", "TERM", "-k", "60", "300", "lvm", "lvchange", "--activate", "ey", "vg0/lv1"},
			wantBounded: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			argv, bound := applyHostTimeout(tc.command, tc.timeout)
			if !reflect.DeepEqual(argv, tc.want) {
				t.Errorf("applyHostTimeout(%v, %v) argv = %v, want %v", tc.command, tc.timeout, argv, tc.want)
			}
			if bound.bounded != tc.wantBounded {
				t.Errorf("applyHostTimeout(%v, %v) bounded = %v, want %v", tc.command, tc.timeout, bound, tc.wantBounded)
			}
		})
	}
}

func TestDeadlineTimeout(t *testing.T) {
	t.Parallel()

	if got := deadlineTimeout(context.Background()); got != 0 {
		t.Errorf("deadlineTimeout(no deadline) = %v, want 0 (unbounded)", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	got := deadlineTimeout(ctx)
	if got <= 8*time.Second || got > 10*time.Second {
		t.Errorf("deadlineTimeout(10s deadline) = %v, want just under 10s (margin for the host-side kill)", got)
	}

	// A deadline shorter than the margin yields no wrapper: the context
	// kill is imminent anyway, and classification still reports it.
	short, cancelShort := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelShort()
	if got := deadlineTimeout(short); got > 0 {
		t.Errorf("deadlineTimeout(100ms deadline) = %v, want <= 0", got)
	}
}

func TestNewCmdSetsWaitDelay(t *testing.T) {
	t.Parallel()

	cmd := newCmd(context.Background(), []string{"true"})
	if cmd.WaitDelay != waitDelay {
		t.Errorf("cmd.WaitDelay = %v, want %v (hung pipes must not block Wait after the kill)", cmd.WaitDelay, waitDelay)
	}
	var lcAll string
	for _, kv := range cmd.Env {
		if after, ok := strings.CutPrefix(kv, "LC_ALL="); ok {
			lcAll = after
		}
	}
	if lcAll != "C" {
		t.Errorf("cmd.Env lacks LC_ALL=C: %v", cmd.Env)
	}
}

func TestVgNotFoundText(t *testing.T) {
	gone := []string{
		`  Volume group "test-vg1" not found`,
		`  Volume group "test-vg1" not found\n  Cannot process volume group test-vg1`,
		`  Devices file "test-vg1" not found`,
		`failed to find volume group "x"`,
		"COULD NOT READ VG: Volume group not found",
	}
	for _, s := range gone {
		if !VgNotFoundText(s) {
			t.Errorf("must classify as definitively gone: %q", s)
		}
	}
	other := []string{
		`  Cannot read volume group metadata`,             // exists, unreadable
		`  Can't open dev /dev/sdd: Input/output error`,   // device trouble
		`exec: "lvm": executable file not found in $PATH`, // says nothing about the VG
		`Global lock failed: error -218`,                  // poison, not absence
		`  logical volume not found`,                      // an LV, not a VG
	}
	for _, s := range other {
		if VgNotFoundText(s) {
			t.Errorf("must NOT classify as definitively gone: %q", s)
		}
	}
}

// TestLvGenerationTags pins the issue #548 same-name generation fence:
// the tag names the creating CR generation, and only a FOREIGN
// generation tag proves a successor owns the LV. Absence of a generation
// tag (legacy LVs) must not read as a successor, or every pre-#548 pool
// would become undeletable.
func TestLvGenerationTags(t *testing.T) {
	own := LvGenerationTag("aaaa-1")
	if !strings.HasPrefix(own, "kubusan.io/gen-") {
		t.Errorf("unexpected tag shape %q", own)
	}
	other := LvGenerationTag("bbbb-2")
	if own == other {
		t.Fatal("generations must produce distinct tags")
	}

	cases := []struct {
		name    string
		tags    []string
		foreign bool
	}{
		{"own tag", []string{ManagedTag, own}, false},
		{"foreign tag", []string{ManagedTag, other}, true},
		{"own and foreign (adopted pool, both stamps present)", []string{ManagedTag, own, other}, true},
		{"legacy managed-only", []string{ManagedTag}, false},
		{"empty", nil, false},
		{"unrelated tags", []string{"foo", "kubusan.io/binding=x"}, false},
	}
	for _, tc := range cases {
		if got := LvCarriesForeignGeneration(tc.tags, "aaaa-1"); got != tc.foreign {
			t.Errorf("%s: LvCarriesForeignGeneration(%q) = %v, want %v", tc.name, tc.tags, got, tc.foreign)
		}
	}
}
