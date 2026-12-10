// SPDX-License-Identifier: Apache-2.0

package preflight

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"kubusan.io/kubusan/internal/common/commands"
)

// fakeHost scripts host command outputs by exact argv and stats fake
// files; unscripted commands fail like a missing binary would.  The
// lock-daemon probe runs through RunLocal (the preflight's own
// container), recorded separately so tests can tell the two runners
// apart; both consult the same scripted outputs map.
type fakeHost struct {
	outputs map[string]commands.Output
	files   map[string]bool
	// errFiles makes FileExists fail (permission-denied shape).
	errFiles map[string]bool
	calls    []string
	// localCalls records the commands that ran in the preflight's own
	// container (the lvmlockctl probe), never through nsenter.
	localCalls []string
}

func okOut(text string) commands.Output {
	return commands.Output{Stdout: []byte(text)}
}

// argv keys are built by concatenation so the per-VG "devicesfile VG VG"
// repetition does not read as a typo to linters.
func vgsDfKey(vg string) string {
	return "lvm vgs --devicesfile " + vg + " " + vg + " -o " +
		vgReportFields + " --separator | --noheadings --units b --nosuffix"
}

func pvsDfKey(vg string) string {
	return "lvm pvs --devicesfile " + vg + " -o " +
		pvReportFields + " --separator | --noheadings --units b --nosuffix"
}

func lvsDfKey(vg string) string {
	return "lvm lvs --devicesfile " + vg + " " + vg + " -o " +
		lvReportFields + " --separator | --noheadings"
}

func (f *fakeHost) run(command ...string) (commands.Output, error) {
	key := strings.Join(command, " ")
	f.calls = append(f.calls, key)
	return f.script(key)
}

// runLocal answers from the same scripted map but records the call as
// container-local (the lock-daemon probe's runner, no nsenter).
func (f *fakeHost) runLocal(command ...string) (commands.Output, error) {
	key := strings.Join(command, " ")
	f.localCalls = append(f.localCalls, key)
	return f.script(key)
}

func (f *fakeHost) script(key string) (commands.Output, error) {
	out, ok := f.outputs[key]
	if !ok {
		return commands.Output{
			Stderr: []byte("executable file not found in $PATH: " + key),
		}, fmt.Errorf("command %q failed", key)
	}
	if out.ExitCode != 0 {
		if len(out.Combined) == 0 {
			out.Combined = append(
				append([]byte{}, out.Stdout...), out.Stderr...)
		}
		return out, fmt.Errorf("exit %d", out.ExitCode)
	}
	return out, nil
}

func (f *fakeHost) exists(path string) (bool, error) {
	if f.errFiles[path] {
		return false, errors.New("permission denied")
	}
	return f.files[path], nil
}

func (f *fakeHost) env() Env {
	return Env{Run: f.run, RunLocal: f.runLocal,
		FileExists: f.exists, NodeName: "testnode"}
}

const vgRow = "kubusan|wz--n--|||21470642176|21470642176|1044480|0"

const sharedVGRow = "my-vg|wz--n-a|shared|sanlock|100000|90000|67108864|0"

// withProcRoot points the lock-daemon lookup at a fixture directory for
// the duration of the test (deterministic regardless of whether the
// test machine happens to run lvmlockd).
func withProcRoot(t *testing.T, dir string) {
	t.Helper()
	old := procRoot
	procRoot = dir
	t.Cleanup(func() { procRoot = old })
}

// emptyProc is a /proc fixture without any lvmlockd: the probe falls
// back to a plain lvmlockctl invocation.
func emptyProc(t *testing.T) string {
	t.Helper()
	return t.TempDir()
}

// procFixtureWithLockd is a /proc fixture holding one lvmlockd with the
// given pid (plus noise entries a real /proc has).
func procFixtureWithLockd(t *testing.T, pid string) string {
	t.Helper()
	dir := t.TempDir()
	for name, comm := range map[string]string{
		pid:       "lvmlockd\n",
		"42":      "kubusan\n",
		"notapid": "lvmlockd\n",
		"1":       "systemd\n",
	} {
		if err := os.MkdirAll(dir+"/"+name, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir+"/"+name+"/comm", []byte(comm), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestLockDaemonPID(t *testing.T) {
	dir := procFixtureWithLockd(t, "4321")
	withProcRoot(t, dir)
	if got := lockDaemonPID(); got != "4321" {
		t.Fatalf("lockDaemonPID() = %q, want 4321", got)
	}
	withProcRoot(t, emptyProc(t))
	if got := lockDaemonPID(); got != "" {
		t.Fatalf("lockDaemonPID() = %q, want empty", got)
	}
}

// healthyHost mirrors the lab3 node facts as measured live: plain
// (non-lvmlockd) VG "kubusan", one PV with sys_wwid naa.6001405f30000001,
// lsblk reporting the same LUN as WWN 0x6001405f30000001.
func healthyHost() *fakeHost {
	return &fakeHost{
		outputs: map[string]commands.Output{
			"lsblk -b -d -n -o NAME,TYPE,SIZE,WWN,SERIAL": okOut(
				"loop0 loop 0\n" +
					"sda disk 21474836480 0x6001405f30000001 KUBUSAN-LAB3\n" +
					"sr0 rom 382976 QM00005\n"),
			"lvm vgs -o " + vgReportFields +
				" --separator | --noheadings --units b --nosuffix": okOut(
				vgRow + "\n"),
			vgsDfKey("kubusan"): okOut(vgRow + "\n"),
			pvsDfKey("kubusan"): okOut(
				"/dev/sda|kubusan|sys_wwid|naa.6001405f30000001" +
					"|21464358912|21464358912\n" +
					"/dev/sdz|other-vg|sys_wwid|naa.9|9|9\n"),
			lvsDfKey("kubusan"): okOut(""),
		},
		files: map[string]bool{"/etc/lvm/devices/kubusan": true},
	}
}

func TestCheckPlainVGWarnsWithoutFailing(t *testing.T) {
	host := healthyHost()
	report := host.env().Check([]string{"kubusan"})
	if !report.OK {
		t.Fatalf("healthy plain VG must be OK, got %v", report.Problems)
	}
	if !strings.Contains(strings.Join(report.Warnings, "\n"),
		"vg-not-shared:kubusan") {
		t.Fatalf("missing vg-not-shared warning: %v", report.Warnings)
	}
	vg := report.VolumeGroups[0]
	if !vg.Visible || vg.DevicesFile != "/etc/lvm/devices/kubusan" {
		t.Fatalf("unexpected vg finding: %+v", vg)
	}
	if len(report.AllVGs) != 1 || !report.AllVGs[0].Visible {
		t.Fatalf("scan rows must be marked visible: %+v",
			report.AllVGs)
	}
	if len(vg.PVs) != 1 || vg.PVs[0].Canonical != "6001405f30000001" {
		t.Fatalf("unexpected PVs: %+v", vg.PVs)
	}
	if len(report.Devices) != 1 ||
		report.Devices[0].Name != "sda" ||
		report.Devices[0].Canonical != "6001405f30000001" {
		t.Fatalf("loop/rom must be ignored: %+v", report.Devices)
	}
	if vg.LockSpace != lockSpaceUnknown {
		t.Fatalf("non-shared VG has no lockspace state: %+v", vg)
	}
}

func TestCheckVGNotFound(t *testing.T) {
	host := healthyHost()
	host.outputs[vgsDfKey("ghost")] = commands.Output{
		ExitCode: 5,
		Stderr: []byte("  Volume group \"ghost\" not found\n" +
			"  Cannot process volume group ghost"),
	}
	report := host.env().Check([]string{"ghost"})
	if report.OK {
		t.Fatal("missing VG must not be OK")
	}
	if !strings.Contains(strings.Join(report.Problems, "\n"),
		"vg-not-visible:ghost") {
		t.Fatalf("want vg-not-visible, got %v", report.Problems)
	}
}

// The dangerous half-configured node: global scanning still finds the
// VG, but the devices file (the only lens the driver uses) sees nothing.
func TestCheckDevicesFileStaleNamesRootCause(t *testing.T) {
	host := healthyHost()
	host.outputs[vgsDfKey("kubusan")] = okOut("")
	report := host.env().Check([]string{"kubusan"})
	if report.OK {
		t.Fatal("stale devices file must fail")
	}
	if !strings.Contains(strings.Join(report.Problems, "\n"),
		"vg-not-visible-with-devices-file:kubusan") {
		t.Fatalf("want devices-file staleness reason, got %v",
			report.Problems)
	}
}

func TestCheckDevicesFileMissingBothSpellings(t *testing.T) {
	host := healthyHost()
	host.files = map[string]bool{}
	report := host.env().Check([]string{"kubusan"})
	if report.OK {
		t.Fatal("missing devices file must fail")
	}
	if !strings.Contains(strings.Join(report.Problems, "\n"),
		"devices-file-missing:kubusan") {
		t.Fatalf("want devices-file-missing, got %v", report.Problems)
	}
}

func TestCheckHostFSNotReadable(t *testing.T) {
	host := healthyHost()
	host.errFiles = map[string]bool{"/etc/lvm/devices/kubusan": true}
	report := host.env().Check([]string{"kubusan"})
	if report.OK {
		t.Fatal("unreadable host fs must fail")
	}
	if !strings.Contains(strings.Join(report.Problems, "\n"),
		"host-fs-not-readable") {
		t.Fatalf("want host-fs-not-readable, got %v", report.Problems)
	}
}

// Real `lvmlockctl --info` samples from lab3 (lvm2 2.03.43, probe run
// inside the image's container against the sidecar's /run/lvm socket).
// A started lockspace is a VG stanza plus its LS line; a daemon without
// this node's lockspace answers without one (exit 0); a daemon nobody
// runs answers "Cannot connect to lvmlockd." (exit 255).
const lockInfoStarted = "VG my-vg lock_type=sanlock 1dYKCB-DWZc-d5Sp-5A8m-VYBp-pjW0-yXIKdH\n" +
	"LS sanlock lvm_my-vg\n" +
	"LK VG un ver 0\n" +
	"LK GL un ver 0\n"

func TestCheckSharedVGLockSpace(t *testing.T) {
	// Deterministic probe argv regardless of the test machine.
	withProcRoot(t, emptyProc(t))
	host := healthyHost()
	host.outputs[vgsDfKey("my-vg")] = okOut(sharedVGRow + "\n")
	host.outputs[pvsDfKey("my-vg")] = okOut(
		"/dev/sdb|my-vg|sys_wwid|naa.6001405f30000002|100000|90000\n")
	host.outputs[lvsDfKey("my-vg")] = okOut("[my-vg-tpool]|thin_pool\n")
	host.files["/etc/lvm/devices/my-vg.devices"] = true

	t.Run("started", func(t *testing.T) {
		host.outputs["lvmlockctl --info"] = okOut(lockInfoStarted)
		report := host.env().Check([]string{"my-vg"})
		if !report.OK {
			t.Fatalf("shared VG with started lockspace must pass: %v",
				report.Problems)
		}
		vg := report.VolumeGroups[0]
		if vg.LockSpace != lockSpaceStarted || !vg.Shared {
			t.Fatalf("unexpected lock facts: %+v", vg)
		}
		if len(vg.ThinPools) != 1 || vg.ThinPools[0] != "[my-vg-tpool]" {
			t.Fatalf("thin pool not listed: %+v", vg.ThinPools)
		}
		// The probe ran in this pod, not on the host (no nsenter): the
		// host's runner never saw lvmlockctl.
		for _, c := range host.calls {
			if strings.HasPrefix(c, "lvmlockctl") {
				t.Fatalf("lvmlockctl must not run on the host: %v",
					host.calls)
			}
		}
		if len(host.localCalls) == 0 ||
			host.localCalls[len(host.localCalls)-1] != "lvmlockctl --info" {
			t.Fatalf("probe must run through the local runner: %v",
				host.localCalls)
		}
	})

	t.Run("started, older single-line spelling", func(t *testing.T) {
		host.outputs["lvmlockctl --info"] = okOut(
			"VG my-vg lockspace lock_start sanlock\n")
		report := host.env().Check([]string{"my-vg"})
		if !report.OK {
			t.Fatalf("legacy lock_start spelling must stay accepted: %v",
				report.Problems)
		}
	})

	// The connect of lvmlockctl --info uses the FILE socket
	// /run/lvm/lvmlockd.socket and its dump travels over an ABSTRACT
	// unix socket (netns-scoped), so with a lock daemon visible in
	// our (host) PID namespace the probe must join that daemon's
	// MOUNT and NET namespace (ocp4bm live-E2E: --net alone cannot
	// connect, --mount alone never gets the answer).
	t.Run("probe joins the lock daemon's namespaces", func(t *testing.T) {
		withProcRoot(t, procFixtureWithLockd(t, "4321"))
		probe := "nsenter --target 4321 --mount --net lvmlockctl --info"
		host.outputs[probe] = okOut(lockInfoStarted)
		report := host.env().Check([]string{"my-vg"})
		if !report.OK {
			t.Fatalf("probe through the daemon's netns must pass: %v",
				report.Problems)
		}
		last := host.localCalls[len(host.localCalls)-1]
		if last != probe {
			t.Fatalf("probe argv = %q, want %q", last, probe)
		}
		delete(host.outputs, probe)
	})

	t.Run("daemon up, lockspace not started", func(t *testing.T) {
		// measured: the daemon lists only the lockspaces THIS node
		// started, so an unstarted VG is simply absent (exit 0)...
		host.outputs["lvmlockctl --info"] = okOut("")
		report := host.env().Check([]string{"my-vg"})
		if report.OK {
			t.Fatal("shared VG without lockspace must fail")
		}
		if !strings.Contains(strings.Join(report.Problems, "\n"),
			"vg-lockspace-not-started:my-vg") {
			t.Fatalf("want not-started reason, got %v", report.Problems)
		}
		// ...the same when the daemon knows OTHER lockspaces: only a
		// LS line inside THIS VG's stanza may count as started.
		host.outputs["lvmlockctl --info"] = okOut(
			"VG other-vg lock_type=sanlock uuid2\nLS sanlock lvm_other-vg\n")
		report = host.env().Check([]string{"my-vg"})
		if report.OK || !strings.Contains(strings.Join(report.Problems, "\n"),
			"vg-lockspace-not-started:my-vg") {
			t.Fatalf("another VG's lockspace must not count: %v",
				report.Problems)
		}
	})

	t.Run("lvmlockd-down", func(t *testing.T) {
		// measured error shape: no socket on this node (the driver
		// ships its lockd as the node sidecar; if that pod is not up,
		// the preflight names the operational cause).
		host.outputs["lvmlockctl --info"] = commands.Output{
			ExitCode: 255,
			Stderr:   []byte("Cannot connect to lvmlockd.\n"),
		}
		report := host.env().Check([]string{"my-vg"})
		if report.OK {
			t.Fatal("shared VG with unreachable lvmlockd must fail")
		}
		if !strings.Contains(strings.Join(report.Problems, "\n"),
			"lvmlockd-unavailable:my-vg") {
			t.Fatalf("want lvmlockd-unavailable problem, got %v",
				report.Problems)
		}
		if !strings.Contains(strings.Join(report.Problems, "\n"),
			"no lock daemon answering on this node") {
			t.Fatalf("want the actionable wording, got %v",
				report.Problems)
		}
	})
}

func TestCheckMissingPVs(t *testing.T) {
	host := healthyHost()
	host.outputs[vgsDfKey("kubusan")] = okOut(
		"kubusan|wz--n-p|||21470642176|21470642176|1044480|1\n")
	report := host.env().Check([]string{"kubusan"})
	if report.OK {
		t.Fatal("partial VG must fail")
	}
	if !strings.Contains(strings.Join(report.Problems, "\n"),
		"vg-missing-pvs:kubusan:1") {
		t.Fatalf("want vg-missing-pvs, got %v", report.Problems)
	}
}

func TestCheckNoVGRequestedIsFactsOnly(t *testing.T) {
	host := healthyHost()
	report := host.env().Check(nil)
	if !report.OK {
		t.Fatalf("facts-only pass must be OK, got %v", report.Problems)
	}
	if len(report.Warnings) == 0 {
		t.Fatal("facts-only pass must warn about missing --vg")
	}
}

func TestCheckLsblkFailureIsNamed(t *testing.T) {
	host := healthyHost()
	delete(host.outputs, "lsblk -b -d -n -o NAME,TYPE,SIZE,WWN,SERIAL")
	report := host.env().Check(nil)
	if report.OK {
		t.Fatal("lsblk failure must be a problem")
	}
	if !strings.Contains(strings.Join(report.Problems, "\n"),
		"lsblk-failed") {
		t.Fatalf("want lsblk-failed, got %v", report.Problems)
	}
}

func TestCanonicalID(t *testing.T) {
	cases := map[string]string{
		"0x6001405f30000001":     "6001405f30000001",
		"naa.6001405F30000001":   "6001405f30000001",
		" eui.4000cfe000000001 ": "4000cfe000000001",
		"":                       "",
		"KUBUSAN-LAB3":           "kubusan-lab3",
	}
	for in, want := range cases {
		if got := canonicalID(in); got != want {
			t.Errorf("canonicalID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseVGLineRejectsNoise(t *testing.T) {
	noise := "  WARNING: udev is running and DM_DISABLE_UDEV is set"
	if _, ok := parseVGLine(noise); ok {
		t.Error("stderr-style noise must not parse as a VG row")
	}
	if _, ok := parseVGLine(""); ok {
		t.Error("empty line must not parse")
	}
}

func TestEmitJSONAndHumanSummary(t *testing.T) {
	host := healthyHost()
	report := host.env().Check([]string{"kubusan"})
	var stdout, stderr bytes.Buffer
	if err := emit(report, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	var decoded Report
	if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
		t.Fatalf("stdout is not valid JSON: %v\n%s", err, stdout.String())
	}
	if decoded.Node != "testnode" || !decoded.OK {
		t.Fatalf("unexpected decoded report: %+v", decoded)
	}
	if !strings.Contains(stderr.String(), "preflight node=testnode ok") {
		t.Fatalf("missing human summary: %q", stderr.String())
	}
}

func TestParseFlags(t *testing.T) {
	opts, err := ParseFlags([]string{"--vg", "a", "--vg", "b"}, os.Stderr)
	if err != nil || len(opts.VGs) != 2 || opts.VGs[1] != "b" {
		t.Fatalf("bad parse: %+v %v", opts, err)
	}
	if _, err := ParseFlags([]string{"--vg", "bad/name"},
		os.Stderr); err == nil {
		t.Fatal("invalid VG name must be rejected")
	}
}
