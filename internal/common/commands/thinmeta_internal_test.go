// SPDX-License-Identifier: Apache-2.0

package commands

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

func TestParsePoolMetaReport(t *testing.T) {
	cases := []struct {
		name      string
		stdout    string
		wantAttr  string
		wantAct   bool
		wantMeta  string
		wantFound bool
	}{
		{
			name: "active pool", stdout: "  twi-a-tz--,active,[p8_tmeta]\n",
			wantAttr: "twi-a-tz--", wantAct: true, wantMeta: "p8_tmeta", wantFound: true,
		},
		{
			name:     "inactive pool keeps the empty middle column",
			stdout:   "  twi---tz--,,[p8_tmeta]\n",
			wantAttr: "twi---tz--", wantAct: false, wantMeta: "p8_tmeta", wantFound: true,
		},
		{
			name: "needs-check pool with C", stdout: "twi-a-tzC-,active,[pool_tmeta]",
			wantAttr: "twi-a-tzC-", wantAct: true, wantMeta: "pool_tmeta", wantFound: true,
		},
		{
			name: "nine-character attrs still parse", stdout: "twi--tz--,,tmeta\n",
			wantAttr: "twi--tz--", wantMeta: "tmeta", wantFound: true,
		},
		{name: "advisory lines are skipped", stdout: "  Reading VG shared without a lock\n", wantFound: false},
		{name: "unrelated columns are skipped", stdout: "  thin-vol 1048576\n", wantFound: false},
		{name: "empty report", stdout: "\n", wantFound: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			attr, active, meta, found := parsePoolMetaReport([]byte(tc.stdout))
			if attr != tc.wantAttr || active != tc.wantAct || meta != tc.wantMeta || found != tc.wantFound {
				t.Fatalf("parsePoolMetaReport(%q) = %q %v %q %v, want %q %v %q %v",
					tc.stdout, attr, active, meta, found, tc.wantAttr, tc.wantAct, tc.wantMeta, tc.wantFound)
			}
		})
	}
}

func TestParseTmetaLayout(t *testing.T) {
	pvs := "/dev/loop0,1048576\n/dev/sdb1,2097152.00\n/dev/sdd,68157440\n"
	extent := "  4194304\n"
	t.Run("single PE", func(t *testing.T) {
		regions, total, skip, err := parseTmetaLayout([]byte("  linear,/dev/loop0(407),4194304\n"), []byte(extent), []byte(pvs))
		if err != nil || skip != "" {
			t.Fatalf("skip=%q err=%v", skip, err)
		}
		if total != 4194304 || len(regions) != 1 {
			t.Fatalf("regions=%v total=%d", regions, total)
		}
		want := int64(1048576 + 407*4194304)
		if regions[0].offset != want || regions[0].length != 4194304 || regions[0].pvName != "/dev/loop0" {
			t.Fatalf("region = %+v, want offset %d", regions[0], want)
		}
	})
	t.Run("multi-extent segment shown only by its first PE keeps its seg_size (issue #224)", func(t *testing.T) {
		// LVM 2.03.33-RHEL9 reports "linear,/dev/sdd(1863)" for an 8 MiB
		// contiguous _tmeta; deriving the length from the absent PE range
		// truncated the image to 4 MiB and thin_check refused healthy
		// metadata with "mapping top-level: node error: io error".
		regions, total, skip, err := parseTmetaLayout([]byte("  linear,/dev/sdd(1863),8388608\n"), []byte(extent), []byte(pvs))
		if err != nil || skip != "" {
			t.Fatalf("skip=%q err=%v", skip, err)
		}
		if len(regions) != 1 || total != 8388608 || regions[0].length != 8388608 {
			t.Fatalf("regions=%v total=%d, want one 8388608-byte region", regions, total)
		}
		if want := int64(68157440 + 1863*4194304); regions[0].offset != want {
			t.Fatalf("offset = %d, want %d", regions[0].offset, want)
		}
	})
	t.Run("PE range and multi-segment across PVs concatenate in order", func(t *testing.T) {
		segs := "linear,/dev/loop0(0-3),16777216\nlinear,/dev/sdb1(10-11),8388608\n"
		regions, total, skip, err := parseTmetaLayout([]byte(segs), []byte(extent), []byte(pvs))
		if err != nil || skip != "" || len(regions) != 2 || total != 6*4194304 {
			t.Fatalf("skip=%q err=%v regions=%v total=%d", skip, err, regions, total)
		}
		if regions[1].offset != 2097152+10*4194304 {
			t.Fatalf("second region offset %d", regions[1].offset)
		}
	})
	t.Run("non-linear segments are a skip, not an error", func(t *testing.T) {
		_, _, skip, err := parseTmetaLayout([]byte("raid1,/dev/loop0(0-3),16777216\n"), []byte(extent), []byte(pvs))
		if err != nil || skip == "" {
			t.Fatalf("skip=%q err=%v", skip, err)
		}
	})
	t.Run("unknown PV is an error", func(t *testing.T) {
		_, _, _, err := parseTmetaLayout([]byte("linear,/dev/sdz(0-3),16777216\n"), []byte(extent), []byte(pvs))
		if err == nil {
			t.Fatal("a PV missing from the pvs report must error")
		}
	})
	t.Run("unreadable segment size is an error", func(t *testing.T) {
		_, _, _, err := parseTmetaLayout([]byte("linear,/dev/loop0(0),??\n"), []byte(extent), []byte(pvs))
		if err == nil {
			t.Fatal("an unreadable seg_size must error rather than truncate the image")
		}
	})
	t.Run("garbage extent size is an error", func(t *testing.T) {
		_, _, _, err := parseTmetaLayout([]byte("linear,/dev/loop0(0),4194304\n"), []byte("  ??\n"), []byte(pvs))
		if err == nil {
			t.Fatal("an unreadable extent size must error")
		}
	})
	t.Run("advisory lines are skipped", func(t *testing.T) {
		_, _, skip, err := parseTmetaLayout(
			[]byte("  Reading VG shared without a lock\nlinear,/dev/loop0(7),4194304\n"), []byte(extent), []byte(pvs))
		if err != nil || skip != "" {
			t.Fatalf("skip=%q err=%v", skip, err)
		}
	})
}

// withTempPV writes a 2 MiB file that stands in for a PV: data at byte
// offset 4096 (the pe_start the tests report), the rest zeros.
// hostRootPrefix is pinned to "" for the duration so the production
// reader opens the path directly.
func withTempPV(t *testing.T, pattern []byte) string {
	t.Helper()
	const peStart = 4096
	const size = 2 << 20
	old := hostRootPrefix
	hostRootPrefix = ""
	t.Cleanup(func() { hostRootPrefix = old })
	path := filepath.Join(t.TempDir(), "pv.img")
	data := make([]byte, peStart+size)
	copy(data[peStart:], pattern)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func withLookPath(t *testing.T, path string, err error) {
	t.Helper()
	old := lookPathCommand
	lookPathCommand = func(string) (string, error) { return path, err }
	t.Cleanup(func() { lookPathCommand = old })
}

// The E4 acceptance shape, unit level: a metadata superblock that reads
// all zeros ABOVE written metadata is refused without needing any
// external tool.
func TestValidateZeroSuperblock(t *testing.T) {
	fake := fakeexec.New(t)
	// superblock block (the first 4 KiB at pe_start) zero, a written
	// byte further into the metadata: a formatted pool lost its SB.
	pattern := make([]byte, 8192)
	pattern[8191] = 0x42
	pv := withTempPV(t, pattern)
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 0, Stdout: "  twi---tz--,,[pool_tmeta]"},
		fakeexec.Result{ExitCode: 0, Stdout: "  linear," + pv + "(0-1),2097152"},
		fakeexec.Result{ExitCode: 0, Stdout: "  1048576"}, // vg_extent_size
		fakeexec.Result{ExitCode: 0, Stdout: "  " + pv + ",4096"},
	)
	check, detail, err := LvmThinPoolMetadataValidate("vg", "pool")
	if err != nil {
		t.Fatal(err)
	}
	if check != MetadataZeroSuperblock {
		t.Fatalf("verdict = %v (%s), want MetadataZeroSuperblock", check, detail)
	}
	// the guard reads before thin_check would ever run
	if n := len(fake.Calls("thin_check")); n != 0 {
		t.Fatalf("the zero guard must not need thin_check, saw %d calls", n)
	}
}

// The other all-zeros shape: LVM creates pools with "--activate n" and
// the kernel formats on first activation, so a NEVER-ACTIVATED pool
// reads entirely zeros.  It has no mappings to lose and must proceed
// (refusing it would refuse provisioning itself).
func TestValidateFreshPoolProceeds(t *testing.T) {
	fake := fakeexec.New(t)
	pv := withTempPV(t, nil) // all zeros
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 0, Stdout: "  twi---tz--,,[pool_tmeta]"},
		fakeexec.Result{ExitCode: 0, Stdout: "  linear," + pv + "(0-1),2097152"},
		fakeexec.Result{ExitCode: 0, Stdout: "  1048576"},
		fakeexec.Result{ExitCode: 0, Stdout: "  " + pv + ",4096"},
	)
	check, detail, err := LvmThinPoolMetadataValidate("vg", "pool")
	if err != nil {
		t.Fatal(err)
	}
	if check != MetadataFreshPool {
		t.Fatalf("verdict = %v (%s), want MetadataFreshPool", check, detail)
	}
	if n := len(fake.Calls("thin_check")); n != 0 {
		t.Fatalf("a fresh pool must not run thin_check, saw %d calls", n)
	}
}

func TestValidateRunsThinCheck(t *testing.T) {
	segs := func(pv string) []fakeexec.Result {
		return []fakeexec.Result{
			{ExitCode: 0, Stdout: "  twi---tz--,,[pool_tmeta]"},
			{ExitCode: 0, Stdout: "  linear," + pv + "(0-1),2097152"},
			{ExitCode: 0, Stdout: "  1048576"},
			{ExitCode: 0, Stdout: "  " + pv + ",4096"},
		}
	}
	t.Run("clean image passes", func(t *testing.T) {
		fake := fakeexec.New(t)
		pv := withTempPV(t, []byte{0xde, 0xad, 0xbe, 0xef})
		fake.AddSequence("lvm", segs(pv)...)
		fake.Add("thin_check", 0, "Checking thin metadata")
		withLookPath(t, "thin_check", nil)
		check, detail, err := LvmThinPoolMetadataValidate("vg", "pool")
		if err != nil || check != MetadataClean {
			t.Fatalf("verdict = %v (%s), err %v", check, detail, err)
		}
		if n := len(fake.Calls("thin_check")); n != 1 {
			t.Fatalf("thin_check calls = %d, want 1", n)
		}
	})
	t.Run("thin_check refusal is MetadataDamaged with the output", func(t *testing.T) {
		fake := fakeexec.New(t)
		pv := withTempPV(t, []byte{1, 2, 3})
		fake.AddSequence("lvm", segs(pv)...)
		fake.AddWithStderr("thin_check", 64, "", "bad checksum in superblock")
		withLookPath(t, "thin_check", nil)
		check, detail, err := LvmThinPoolMetadataValidate("vg", "pool")
		if err != nil {
			t.Fatal(err)
		}
		if check != MetadataDamaged || !strings.Contains(detail, "bad checksum") {
			t.Fatalf("verdict = %v (%s), want MetadataDamaged quoting the checksum error", check, detail)
		}
	})
	t.Run("needs-check wording maps to MetadataNeedsCheck", func(t *testing.T) {
		fake := fakeexec.New(t)
		pv := withTempPV(t, []byte{1, 2, 3})
		fake.AddSequence("lvm", segs(pv)...)
		fake.AddWithStderr("thin_check", 64, "", "Superblock flag indicates a check is needed")
		withLookPath(t, "thin_check", nil)
		check, _, err := LvmThinPoolMetadataValidate("vg", "pool")
		if err != nil || check != MetadataNeedsCheck {
			t.Fatalf("verdict = %v, err %v", check, err)
		}
	})
	t.Run("missing tools degrade to the zero guard", func(t *testing.T) {
		fake := fakeexec.New(t)
		pv := withTempPV(t, []byte{1, 2, 3})
		fake.AddSequence("lvm", segs(pv)...)
		withLookPath(t, "", errors.New("not found"))
		check, detail, err := LvmThinPoolMetadataValidate("vg", "pool")
		if err != nil || check != MetadataUnchecked {
			t.Fatalf("verdict = %v (%s), err %v", check, detail, err)
		}
		if !strings.Contains(detail, "thin_check") {
			t.Fatalf("the skip must be explained: %q", detail)
		}
	})
}

func TestValidateShortCircuits(t *testing.T) {
	t.Run("pool active here", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("lvm", 0, "  twi-a-tz--,active,[pool_tmeta]")
		check, _, err := LvmThinPoolMetadataValidate("vg", "pool")
		if err != nil || check != MetadataActiveHere {
			t.Fatalf("verdict = %v, err %v", check, err)
		}
		// only the one attribute read
		if n := len(fake.Calls("lvm")); n != 1 {
			t.Fatalf("lvm calls = %d, want 1", n)
		}
	})
	t.Run("not a thin pool", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("lvm", 0, "  -wi-a-----,,")
		check, _, err := LvmThinPoolMetadataValidate("vg", "linear")
		if err != nil || check != MetadataClean {
			t.Fatalf("verdict = %v, err %v", check, err)
		}
	})
}

func TestSuperblockGone(t *testing.T) {
	t.Run("zeroed pool is gone", func(t *testing.T) {
		fake := fakeexec.New(t)
		pv := withTempPV(t, nil)
		fake.AddSequence("lvm",
			fakeexec.Result{ExitCode: 0, Stdout: "  twi-a-tz--,active,[pool_tmeta]"},
			fakeexec.Result{ExitCode: 0, Stdout: "  linear," + pv + "(0-1),2097152"},
			fakeexec.Result{ExitCode: 0, Stdout: "  1048576"},
			fakeexec.Result{ExitCode: 0, Stdout: "  " + pv + ",4096"},
		)
		gone, detail, err := LvmThinPoolSuperblockGone("vg", "pool")
		if err != nil || !gone || detail == "" {
			t.Fatalf("gone = %v (%s), err %v", gone, detail, err)
		}
	})
	t.Run("active healthy pool is not gone", func(t *testing.T) {
		fake := fakeexec.New(t)
		pv := withTempPV(t, []byte{9, 9, 9})
		fake.AddSequence("lvm",
			fakeexec.Result{ExitCode: 0, Stdout: "  twi-a-tz--,active,[pool_tmeta]"},
			fakeexec.Result{ExitCode: 0, Stdout: "  linear," + pv + "(0-1),2097152"},
			fakeexec.Result{ExitCode: 0, Stdout: "  1048576"},
			fakeexec.Result{ExitCode: 0, Stdout: "  " + pv + ",4096"},
		)
		gone, _, err := LvmThinPoolSuperblockGone("vg", "pool")
		if err != nil || gone {
			t.Fatalf("gone = %v, err %v", gone, err)
		}
	})
	t.Run("a linear LV never even reads the PV", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("lvm", 0, "  -wi-a-----,,")
		gone, _, err := LvmThinPoolSuperblockGone("vg", "lv")
		if err != nil || gone {
			t.Fatalf("gone = %v, err %v", gone, err)
		}
		if n := len(fake.Calls("lvm")); n != 1 {
			t.Fatalf("lvm calls = %d, want 1", n)
		}
	})
}

func TestExcerptOneLine(t *testing.T) {
	long := strings.Repeat("x", 400)
	if got := excerptOneLine([]byte("a\n  b\tc")); got != "a b c" {
		t.Fatalf("excerpt = %q", got)
	}
	if got := excerptOneLine([]byte(long)); len(got) != 303 || !strings.HasSuffix(got, "...") {
		t.Fatalf("long excerpt = %d chars", len(got))
	}
}
