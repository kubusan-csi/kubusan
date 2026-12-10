// SPDX-License-Identifier: Apache-2.0

package preflight

import (
	"fmt"
	"strings"
	"testing"

	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// These tests run the production NewEnv() (commands.RunOnHostWithTimeout
// over the fake nsenter/timeout wrappers) against fake host commands.
// The fakeHost-based tests cover the verdict logic; these cover the
// COMMAND FORM of the preflight path: every lvm invocation must carry
// the driver's injected --config pair directly after the verb, exactly
// like commands.Lvm() does for the driver's own commands, or a shared
// VG answers "requires lvmlockd" and the preflight is blind to it
// (ocp4bm acceptance run).  Do not use t.Parallel here:
// fakeexec adjusts the process environment.

// configFlag mirrors the flag WithLvmConfig injects; a constant so the
// assertions below cannot drift from the production spelling.
const configFlag = "--config"

// containsSeq describes the preflight's LVM invocation, not the injected
// plumbing: like the commands package's helper of the same name, it
// hides the "--config <block>" pair before matching.
func containsSeq(haystack []string, needle ...string) bool {
	stripped := make([]string, 0, len(haystack))
	for i := 0; i < len(haystack); i++ {
		if haystack[i] == configFlag && i+1 < len(haystack) {
			i++
			continue
		}
		stripped = append(stripped, haystack[i])
	}
	haystack = stripped
outer:
	for i := 0; i+len(needle) <= len(haystack); i++ {
		for j := range needle {
			if haystack[i+j] != needle[j] {
				continue outer
			}
		}
		return true
	}
	return false
}

// assertLvmCallsInjectConfig checks the --config-injection guarantee: every
// recorded lvm call carries an injected pair directly after the verb
// (the scoped driver settings, or the devices-file-blind variant the
// host-wide PV scan uses, issue #270) and never a second --config
// (LVM global switches are last-wins).
func assertLvmCallsInjectConfig(t *testing.T, fake *fakeexec.Fake) {
	t.Helper()
	calls := fake.Calls("lvm")
	if len(calls) == 0 {
		t.Fatal("the preflight ran no lvm command")
	}
	for i, call := range calls {
		if len(call) < 3 || call[1] != configFlag ||
			(call[2] != config.LvmLockdConfig &&
				call[2] != config.LvmLockdConfigUnscoped) {
			t.Fatalf("lvm call %d must carry the injected --config pair "+
				"directly after the verb, got %v", i, call)
		}
		for _, arg := range call[3:] {
			if arg == configFlag {
				t.Fatalf("lvm call %d carries a second --config: %v", i, call)
			}
		}
	}
}

// assertNoConfig checks non-lvm commands (lsblk, lvmlockctl) stay
// unchanged: injecting into them is impossible (they are not lvm) and
// would break them.
func assertNoConfig(t *testing.T, fake *fakeexec.Fake, name string) {
	t.Helper()
	for _, call := range fake.Calls(name) {
		for _, arg := range call {
			if arg == configFlag {
				t.Fatalf("%s call %v must not carry lvm's --config", name, call)
			}
		}
	}
}

func TestNewEnvInjectsLvmConfigSharedVG(t *testing.T) {
	// The lock probe joins the netns of the lvmlockd this fixture
	// makes visible (pid 4321); everything else runs as usual.
	withProcRoot(t, procFixtureWithLockd(t, "4321"))
	fake := fakeexec.New(t)
	fake.Add("lsblk", 0, "sdb disk 100000 0x6001405f30000002 LAB-LUN\n")
	fake.Add("lvm", 0, sharedVGRow)
	fake.Add("lvmlockctl", 0, lockInfoStarted)

	env := NewEnv()
	// The host-filesystem check is not under test here (it stats
	// /proc/1/root, which no fake can fake).
	env.FileExists = func(string) (bool, error) { return true, nil }

	report := env.Check([]string{"my-vg"})
	vg := VGCheck{}
	for _, v := range report.VolumeGroups {
		if v.Name == "my-vg" {
			vg = v
		}
	}
	for _, p := range report.Problems {
		if strings.HasPrefix(p, "vg-query-failed:my-vg") {
			t.Fatalf("the shared VG must answer the preflight's query, "+
				"a missing --config would look like this: %q", p)
		}
	}
	if !vg.Visible || !vg.Shared || vg.LockSpace != lockSpaceStarted {
		t.Fatalf("shared VG must check out through the production env, "+
			"got %+v (problems %v)", vg, report.Problems)
	}

	assertLvmCallsInjectConfig(t, fake)

	// The injection composes with the preflight's own "--devicesfile"
	// scoping (the driver's convention, docs/1): hiding the injected
	// pair, the requested-VG query reads verb + devicesfile + VG.
	var queried bool
	for _, call := range fake.Calls("lvm") {
		if call[0] == "vgs" &&
			containsSeq(call, "vgs", "--devicesfile", "my-vg", "my-vg") {
			queried = true
		}
	}
	if !queried {
		t.Fatalf("no devicesfile-scoped vgs query for my-vg: %v",
			fake.Calls("lvm"))
	}

	// Non-lvm HOST commands stay untouched, and the lock-daemon probe
	// never runs on the host: it runs in this pod (the image ships
	// lvmlockctl), using nsenter to join the daemon's MOUNT and NET
	// namespace - the file socket /run/lvm/lvmlockd.socket lives in
	// the mount ns (ours does not have it), the abstract dump socket
	// in the net ns (ocp4bm live-E2E measurement: --net alone fails
	// "Cannot connect", --mount alone hangs).  The recording fake
	// nsenter separates the two kinds: host commands carry "--all"
	// (and never lvmlockctl), the probe joins the fixture pid with
	// --mount --net.
	assertNoConfig(t, fake, "lsblk")
	nsenter := fake.Calls("nsenter")
	hostCalls, joinCalls := 0, 0
	for _, call := range nsenter {
		if strings.Contains(strings.Join(call, " "), "lvmlockctl") {
			joinCalls++
			want := []string{"--target", "4321", "--mount", "--net",
				"lvmlockctl", "--info"}
			if strings.Join(call, " ") != strings.Join(want, " ") {
				t.Fatalf("probe nsenter argv = %v, want %v",
					call, want)
			}
			continue
		}
		hostCalls++
	}
	if hostCalls == 0 {
		t.Fatalf("host commands must still run through nsenter: %v",
			nsenter)
	}
	if joinCalls != 1 {
		t.Fatalf("exactly one daemon namespace join for the lock probe: %v",
			nsenter)
	}
	lockCalls := fake.Calls("lvmlockctl")
	if len(lockCalls) != 1 ||
		strings.Join(lockCalls[0], " ") != "--info" {
		t.Fatalf("lock probe must run once, container-local: %v",
			lockCalls)
	}
	// The probe is still bounded (RunInContainerWithTimeout): the
	// wrapper sits directly in front of it.
	var bounded bool
	for _, call := range fake.Calls("timeout") {
		if strings.Contains(strings.Join(call, " "), "lvmlockctl") {
			bounded = true
		}
	}
	if !bounded {
		t.Fatalf("the lock probe must carry the cmdBound wrapper: %v",
			fake.Calls("timeout"))
	}
}

// The plain-VG path (labs) keeps working through the production env:
// the same injection rides along (mirroring commands.Lvm(), which never
// distinguishes either, and config.go documents why plain VGs stay
// fully usable under use_lvmlockd = 1), the verdict stays a warning,
// and no lvmlockctl probe runs.
func TestNewEnvPlainVGPathUnchanged(t *testing.T) {
	withProcRoot(t, emptyProc(t))
	fake := fakeexec.New(t)
	fake.Add("lsblk", 0, "sda disk 21474836480 0x6001405f30000001 KUBUSAN-LAB3\n")
	fake.Add("lvm", 0, vgRow)

	env := NewEnv()
	env.FileExists = func(string) (bool, error) { return true, nil }

	report := env.Check([]string{"kubusan"})
	if !report.OK {
		t.Fatalf("healthy plain VG must be OK, got %v", report.Problems)
	}
	if !strings.Contains(strings.Join(report.Warnings, "\n"),
		"vg-not-shared:kubusan") {
		t.Fatalf("missing vg-not-shared warning: %v", report.Warnings)
	}
	if calls := fake.Calls("lvmlockctl"); len(calls) != 0 {
		t.Fatalf("plain VGs have no lockspace to probe, got %v", calls)
	}
	assertLvmCallsInjectConfig(t, fake)
	assertNoConfig(t, fake, "lsblk")
}

func TestNewEnvHostPVsScanIsUnscoped(t *testing.T) {
	// Issue #270: the host-wide PV scan must run devices-file-blind
	// (#265: a scoped scan answers "device is not in devices file"
	// for exactly the foreign devices the inventory is about) and
	// must land in Report.HostPVs with the cross-node join key.
	withProcRoot(t, emptyProc(t))
	fake := fakeexec.New(t)
	fake.Add("lsblk", 0, "sda disk 21474836480 0x6001405f30000001 KUBUSAN-LAB3\n")
	fake.Add("lvm", 0, "/dev/sdb|other-vg|sys_wwid|naa.6001405f30000002|1073741824|536870912\n")

	env := NewEnv()
	env.FileExists = func(string) (bool, error) { return true, nil }

	report := env.Check([]string{"kubusan"})

	var scan []string
	for _, call := range fake.Calls("lvm") {
		if len(call) > 2 && call[0] == "pvs" && call[2] == config.LvmLockdConfigUnscoped {
			scan = call
		}
	}
	if scan == nil {
		for _, call := range fake.Calls("lvm") {
			if len(call) > 0 && call[0] == "pvs" {
				t.Fatalf("host PV scan is not unscoped: %v", call)
			}
		}
		t.Fatalf("no host-wide pvs scan ran: %v", fake.Calls("lvm"))
	}
	for _, arg := range scan {
		if arg == "--devicesfile" {
			t.Fatalf("unscoped scan must not pass --devicesfile: %v", scan)
		}
	}
	if len(report.HostPVs) != 1 {
		t.Fatalf("HostPVs = %+v, want one entry", report.HostPVs)
	}
	pv := report.HostPVs[0]
	if pv.Device != "/dev/sdb" || pv.VG != "other-vg" ||
		pv.Canonical != "6001405f30000002" {
		t.Errorf("HostPVs[0] = %+v", pv)
	}
}

func TestNewEnvHostPVsForeignPVJoinKey(t *testing.T) {
	// Issue #279: a PV no devices file ever registered reports an
	// empty pv_device_id - the very foreign PVs the host-wide scan
	// exists for.  Their join key must come from the block device
	// (lsblk WWN/serial), with partitions joining through the parent
	// disk.
	withProcRoot(t, emptyProc(t))
	fake := fakeexec.New(t)
	fake.Add("lvm", 0,
		"/dev/sdf|fremd-vg|||10733223936|10464788480\n"+
			"/dev/sdg1|alt-vg|-|-|5368709120|1048576\n")
	fake.AddSequence("lsblk",
		// the whole-disk scan (blockDevices)
		fakeexec.Result{Stdout: "sda disk 21474836480 0x6001405f30000001 KUBUSAN-LAB3"},
		// fallback lookup for the foreign whole-disk PV: no WWN, serial only
		fakeexec.Result{Stdout: `NAME="sdf" TYPE="disk" PKNAME="" WWN="" SERIAL="SER-FOREIGN-1"`},
		// fallback lookup for the partition PV: joins via parent sdg
		fakeexec.Result{Stdout: `NAME="sdg1" TYPE="part" PKNAME="sdg" WWN="" SERIAL=""`},
		fakeexec.Result{Stdout: `NAME="sdg" TYPE="disk" PKNAME="" WWN="0x6000c29fabcdef01" SERIAL=""`},
	)

	env := NewEnv()
	env.FileExists = func(string) (bool, error) { return true, nil }

	report := env.Check([]string{"kubusan"})
	if len(report.HostPVs) != 2 {
		t.Fatalf("HostPVs = %+v, want two entries", report.HostPVs)
	}
	if got := report.HostPVs[0]; got.Device != "/dev/sdf" ||
		got.Canonical != "ser-foreign-1" {
		t.Errorf("foreign whole-disk PV = %+v", got)
	}
	if got := report.HostPVs[1]; got.Device != "/dev/sdg1" ||
		got.Canonical != "6000c29fabcdef01" {
		t.Errorf("foreign partition PV = %+v", got)
	}
	// one whole-disk scan plus one lookup per distinct foreign path
	// (sdg1 and its parent sdg)
	if calls := fake.Calls("lsblk"); len(calls) != 4 {
		t.Errorf("lsblk calls = %d, want 4: %v", len(calls), calls)
	}
	assertNoConfig(t, fake, "lsblk")
}

func TestListPVsResolvesUnboundDeviceIDs(t *testing.T) {
	// Issue #279 (second live face): a MANAGED PV whose devices-file
	// entry lost its PVID binding reports no pv_device_id; the scoped
	// VG scan must still deliver the join key, or status.vg.pvWWIDs
	// empties and the setup plan re-plans vgextend for PVs already in
	// the VG ("already in volume group" executor storm, ocp4bm).
	lookups := 0
	e := Env{Run: func(command ...string) (commands.Output, error) {
		switch command[0] {
		case "lvm":
			return commands.Output{Stdout: []byte(
				"/dev/sdb|kubusan|-|-|1073741824|536870912\n")}, nil
		case "lsblk":
			lookups++
			return commands.Output{Stdout: []byte(
				`NAME="sdb" TYPE="disk" PKNAME="" WWN="0x6001405f300000aa" SERIAL=""` + "\n")}, nil
		}
		return commands.Output{}, fmt.Errorf("unexpected command %v", command)
	}}

	vg := &VGCheck{Name: "kubusan"}
	pvs := e.listPVs("kubusan", vg)
	if len(pvs) != 1 {
		t.Fatalf("listPVs = %+v, want one entry", pvs)
	}
	if pvs[0].Canonical != "6001405f300000aa" {
		t.Errorf("Canonical = %q, want join key from the block device", pvs[0].Canonical)
	}
	if lookups != 1 {
		t.Errorf("lsblk lookups = %d, want exactly 1", lookups)
	}
	if len(vg.Problems) != 0 {
		t.Errorf("problems = %v, want none", vg.Problems)
	}
}
