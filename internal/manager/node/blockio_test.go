// SPDX-License-Identifier: Apache-2.0

package node_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"kubusan.io/kubusan/internal/manager/node"
)

// The issue-#285 fixture: a multipath LUN (mpath0 over sdb+sdc), a
// bare disk (sdd), LVM's own dm device (dm-1), a loop device, and a
// partition - exactly the /proc/diskstats soup a real SAN node shows.
// The collector must emit mpath0 and sdd ONLY (the path disks would
// multiply the numbers, dm-1/loop/partitions are not LUN level),
// labelled with the inventory's canonical ids.
func writeFixture(t *testing.T, root string) (procRoot, sysRoot string) {
	t.Helper()
	procRoot = filepath.Join(root, "proc")
	sysRoot = filepath.Join(root, "sys")
	must := func(path, content string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	must(filepath.Join(procRoot, "diskstats"), `
   8       0 sda 1234 0 5678 90 4321 0 8765 12 0 30 150
   8      16 sdb 10 0 20 5 10 0 20 5 0 10 20
   8      32 sdc 10 0 20 5 10 0 20 5 0 10 20
   8      48 sdd 1 2 16 3 4 5 32 6 1 7 8
 253       0 mpath0 20 0 40 10 20 0 40 10 0 20 40
 253       1 dm-1 99 0 99 99 99 0 99 99 0 99 99
   7       0 loop0 1 1 1 1 1 1 1 1 0 1 1
   8       2 sdd1 7 0 7 7 7 0 7 7 0 7 7
   1       0 ram0 0 0 0 0 0 0 0 0 0 0 0
`)
	must(filepath.Join(sysRoot, "block", "mpath0", "dm", "uuid"), "mpath-36001405abc\n")
	must(filepath.Join(sysRoot, "block", "mpath0", "dm", "slaves"), "sdb\nsdc\n")
	for _, bare := range []string{"sda", "sdb", "sdc", "sdd", "loop0", "ram0"} {
		must(filepath.Join(sysRoot, "block", bare, "device", "vendor"), "fake\n")
	}
	must(filepath.Join(sysRoot, "block", "dm-1", "dm", "uuid"), "LVM-xyz\n")
	// sda is the boot disk: keep it (a whole disk is a whole disk),
	// the partition/loop/ram cases are what exclude themselves.
	return procRoot, sysRoot
}

func TestBlockIOCollectorClassification(t *testing.T) {
	root := t.TempDir()
	procRoot, sysRoot := writeFixture(t, root)

	c := &node.BlockIOCollector{
		ProcRoot: procRoot,
		SysRoot:  sysRoot,
		NodeName: "node-a",
		Run: func(_ context.Context, _ string, _ ...string) (string, error) {
			return `NAME="mpath0" WWN="0x6001405abc" SERIAL=""
NAME="sdd" WWN="" SERIAL="SER1"
NAME="sdb" WWN="0x6001405abc" SERIAL=""
NAME="sdc" WWN="0x6001405abc" SERIAL=""
NAME="sda" WWN="" SERIAL="bootdisk"
`, nil
		},
	}
	reg := prometheus.NewRegistry()
	if err := reg.Register(c); err != nil {
		t.Fatal(err)
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}

	devices := map[string]map[string]float64{} // "<device>|<wwid>" -> metric value
	for _, f := range families {
		for _, m := range f.GetMetric() {
			var dev, wwid string
			for _, l := range m.GetLabel() {
				switch l.GetName() {
				case "device":
					dev = l.GetValue()
				case "wwid":
					wwid = l.GetValue()
				case "node":
					if l.GetValue() != "node-a" {
						t.Errorf("node label = %q, want node-a", l.GetValue())
					}
				}
			}
			key := dev + "|" + wwid
			if devices[key] == nil {
				devices[key] = map[string]float64{}
			}
			devices[key][f.GetName()] = m.GetCounter().GetValue() + m.GetGauge().GetValue()
		}
	}

	if _, ok := devices["mpath0|6001405abc"]; !ok {
		t.Errorf("multipath parent mpath0 missing (canonical id must equal the inventory's): %v", devices)
	}
	// (canonical ids are lowercase - the inventory's normalization.)
	if _, ok := devices["sdd|ser1"]; !ok {
		t.Errorf("bare disk sdd missing: %v", devices)
	}
	for _, banned := range []string{"sdb", "sdc", "dm-1", "loop0", "ram0", "sdd1"} {
		for key := range devices {
			if strings.HasPrefix(key, banned+"|") {
				t.Errorf("%s must not appear (key %q): path disks, LVM dm devices, loop/ram and partitions are not LUN level", banned, key)
			}
		}
	}
	// Byte conversion: 16 sectors x 512.
	if got := devices["sdd|ser1"]["kubusan_disk_read_bytes_total"]; got != 16*512 {
		t.Errorf("read_bytes_total = %v, want %v", got, 16*512)
	}
	if got := devices["sdd|ser1"]["kubusan_disk_io_in_progress"]; got != 1 {
		t.Errorf("io_in_progress = %v, want 1", got)
	}
	// Time counters export SECONDS (the field is ms in /proc/diskstats;
	// the recording rules multiply back).  sdd row: msReading=3,
	// msDoingIO=7 -> 0.003s / 0.007s.  Pinning this is the regression
	// guard for the field bug where raw ms under *_seconds_total made
	// %util read back 1000x.
	if got := devices["sdd|ser1"]["kubusan_disk_read_seconds_total"]; got != 0.003 {
		t.Errorf("read_seconds_total = %v, want 0.003 (ms field / 1000)", got)
	}
	if got := devices["sdd|ser1"]["kubusan_disk_io_seconds_total"]; got != 0.007 {
		t.Errorf("io_seconds_total = %v, want 0.007 (ms field / 1000)", got)
	}
}

// A node whose lsblk is broken still reports counters - just
// unlabelled - and a node without /proc/diskstats reports nothing
// instead of failing the scrape.
func TestBlockIOCollectorDegrades(t *testing.T) {
	root := t.TempDir()
	procRoot, sysRoot := writeFixture(t, root)

	c := &node.BlockIOCollector{
		ProcRoot: procRoot,
		SysRoot:  sysRoot,
		NodeName: "node-a",
		Run: func(_ context.Context, _ string, _ ...string) (string, error) {
			return "", context.DeadlineExceeded
		},
	}
	reg := prometheus.NewRegistry()
	if err := reg.Register(c); err != nil {
		t.Fatal(err)
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("broken lsblk must not fail the scrape: %v", err)
	}
	found := false
	for _, f := range families {
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "device" && l.GetValue() == "sdd" {
					found = true
				}
			}
		}
	}
	if !found {
		t.Error("counters must survive a failed canonical lookup")
	}

	c2 := &node.BlockIOCollector{ProcRoot: filepath.Join(root, "nope"), SysRoot: sysRoot, NodeName: "n"}
	reg2 := prometheus.NewRegistry()
	if err := reg2.Register(c2); err != nil {
		t.Fatal(err)
	}
	if _, err := reg2.Gather(); err != nil {
		t.Fatalf("missing diskstats must yield an empty scrape, not an error: %v", err)
	}
}
