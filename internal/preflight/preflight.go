// SPDX-License-Identifier: Apache-2.0

// Package preflight implements "kubusan preflight-storage": a read-only
// check that answers, per node, whether the shared VG the manual Runbook
// in docs/1 ("Shared VG configuration") requires is actually present on
// THIS node with the same facts every other node must agree on.
//
// READ-ONLY BY DESIGN.  This package runs no command that changes host
// state: every host invocation is a report query (lsblk, lvm vgs/pvs/lvs,
// lvmlockctl --info) or an os.Stat under /proc/1/root.  Creating PVs and
// VGs stays the admin's Runbook job (and, from the v0.18 wizard, an
// explicit product feature with its own confirmation flow); the preflight
// only names facts and errors so that a misconfigured node is found
// before the first PVC suffers on-demand.
package preflight

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"kubusan.io/kubusan/internal/common/commands"
)

const (
	// Report field lists, kept as single options to mirror how the
	// driver's own report parsers call LVM (see internal/common/commands).
	vgReportFields = "vg_name,vg_attr,vg_shared,vg_lock_type," +
		"vg_size,vg_free,vg_mda_size,vg_missing_pv_count"
	pvReportFields = "pv_name,vg_name,pv_device_id_type,pv_device_id," +
		"pv_size,pv_free"
	lvReportFields = "lv_name,lv_role"

	// devicesFileDir is the host directory LVM looks in for the
	// per-VG devices files named by --devicesfile (docs/1).
	devicesFileDir = "/etc/lvm/devices"

	// cmdBound bounds every host query; preflight must never hang a
	// node on a wedged storage stack (an unreachable NBD-backed LUN
	// would otherwise sit in the default 300 s command timeout).
	cmdBound = 30 * time.Second
)

// Device is one host-visible block device (whole disk, no partitions).
type Device struct {
	Name   string `json:"name"`
	WWN    string `json:"wwn,omitempty"`
	Serial string `json:"serial,omitempty"`
	// Canonical is the cross-node join key: the WWN (or, without a
	// WWN, the serial) normalized so LVM's "naa.<hex>" and lsblk's
	// "0x<hex>" spellings of the same LUN match.
	Canonical string `json:"canonical,omitempty"`
	SizeBytes int64  `json:"sizeBytes"`
}

// PV is one physical volume of a queried VG, with the LVM device id
// (typically sys_wwid) that makes it matchable across nodes.
type PV struct {
	Device    string `json:"device"`
	IDType    string `json:"idType,omitempty"`
	ID        string `json:"id,omitempty"`
	Canonical string `json:"canonical,omitempty"`
	SizeBytes int64  `json:"sizeBytes"`
	FreeBytes int64  `json:"freeBytes"`
}

// VGCheck is the node-local finding for one requested volume group.
type VGCheck struct {
	Name    string `json:"name"`
	Visible bool   `json:"visible"`
	// Problems names, machine-readable, why this VG is not ok HERE.
	Problems    []string `json:"problems,omitempty"`
	Warnings    []string `json:"warnings,omitempty"`
	DevicesFile string   `json:"devicesFile,omitempty"`
	Shared      bool     `json:"shared"`
	LockType    string   `json:"lockType,omitempty"`
	// LockSpace is "started", "not-started" or "unknown" (lvmlockd
	// unreachable or the VG is not a shared one).
	LockSpace  string   `json:"lockSpace"`
	LockDetail string   `json:"lockDetail,omitempty"`
	SizeBytes  int64    `json:"sizeBytes"`
	FreeBytes  int64    `json:"freeBytes"`
	MdaSize    int64    `json:"mdaSizeBytes"`
	MissingPVs int64    `json:"missingPvCount"`
	PVs        []PV     `json:"pvs,omitempty"`
	ThinPools  []string `json:"thinPools"`
}

// Report is the single-node machine-readable result printed as one JSON
// document on stdout; the compact human summary goes to stderr.
type Report struct {
	Node        string   `json:"node"`
	GeneratedAt string   `json:"generatedAt"`
	OK          bool     `json:"ok"`
	Problems    []string `json:"problems,omitempty"`
	Warnings    []string `json:"warnings,omitempty"`
	Devices     []Device `json:"devices"`
	// AllVGs lists every VG this node sees WITHOUT a devices file:
	// on a node where the per-VG devices file is missing, that scan
	// may still succeed while the driver's own commands (which always
	// pass --devicesfile, docs/1) do not.
	AllVGs       []VGCheck `json:"allVgs"`
	VolumeGroups []VGCheck `json:"volumeGroups"`
}

// Env isolates the outside world for testability: Run executes a command
// on the host, FileExists stats a path on the host.
type Env struct {
	Run        func(command ...string) (commands.Output, error)
	FileExists func(hostPath string) (bool, error)
	NodeName   string
}

// NewEnv returns the production Env: bounded host commands through the
// driver's own RunOnHost (nsenter) idiome, no privilege beyond what the
// node pods already carry (hostPID + privileged, see commands.go).
// lvm invocations get the driver's settings injected directly after the
// verb (commands.WithLvmConfig), the same --config every command the
// driver itself runs carries (commands.Lvm): without use_lvmlockd = 1
// a shared VG answers "requires lvmlockd" and the preflight cannot
// check the very VGs docs/1 shows it checking (ocp4bm acceptance run,
// finding F-3).
func NewEnv() Env {
	return Env{
		Run: func(command ...string) (commands.Output, error) {
			return commands.RunOnHostWithTimeout(cmdBound,
				commands.WithLvmConfig(command...)...)
		},
		FileExists: commands.PathExistsOnHost,
		NodeName:   detectNodeName(),
	}
}

func detectNodeName() string {
	if n := os.Getenv("NODE_NAME"); n != "" {
		return n
	}
	n, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	return n
}

// Options carries the parsed command line.
type Options struct {
	VGs []string
}

// ParseFlags parses the preflight-storage command line.
func ParseFlags(args []string, out io.Writer) (Options, error) {
	var opts Options
	fs := flag.NewFlagSet("preflight-storage", flag.ContinueOnError)
	fs.SetOutput(out)
	fs.Var(&vgFlag{&opts.VGs}, "vg",
		"volume group to check; repeatable (default: report facts only)")
	fs.Usage = func() {
		//nolint:errcheck // best-effort usage text; the parse error below carries the verdict
		fmt.Fprintln(out,
			"usage: kubusan preflight-storage [--vg NAME]...")
		//nolint:errcheck // best-effort usage text; the parse error below carries the verdict
		fmt.Fprintln(out,
			"read-only shared-VG preflight; JSON on stdout, summary on stderr")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	for _, vg := range opts.VGs {
		if vg == "" || strings.ContainsAny(vg, "/ \t") {
			return opts, fmt.Errorf("invalid volume group name %q", vg)
		}
	}
	return opts, nil
}

type vgFlag struct{ list *[]string }

func (f *vgFlag) String() string {
	if f.list == nil {
		return ""
	}
	return strings.Join(*f.list, ",")
}

func (f *vgFlag) Set(v string) error {
	*f.list = append(*f.list, v)
	return nil
}

// Run executes one preflight pass: collect facts, print the JSON report
// to stdout and a compact human summary to stderr, and return an error
// naming the problems when the local node is not ok (caller exits 1).
func Run(args []string, stdout, stderr io.Writer) error {
	opts, err := ParseFlags(args, stderr)
	if err != nil {
		return err
	}
	env := NewEnv()
	report := env.Check(opts.VGs)
	if err := emit(report, stdout, stderr); err != nil {
		return err
	}
	if !report.OK {
		return fmt.Errorf("preflight found %d problem(s) on node %s",
			len(report.Problems), report.Node)
	}
	return nil
}

func emit(report Report, stdout, stderr io.Writer) error {
	encoded, err := json.Marshal(report)
	if err != nil {
		return err
	}
	if _, err := stdout.Write(append(encoded, '\n')); err != nil {
		return err
	}
	_, err = fmt.Fprint(stderr, humanSummary(report))
	return err
}

// Check gathers all facts and computes the verdict.  It never returns an
// error: every failure mode becomes a named problem in the report so
// that a broken node still produces machine-readable output.
func (e Env) Check(vgNames []string) Report {
	report := Report{
		Node:         e.NodeName,
		GeneratedAt:  time.Now().UTC().Format(time.RFC3339),
		Devices:      []Device{},
		AllVGs:       []VGCheck{},
		VolumeGroups: []VGCheck{},
	}
	if len(vgNames) == 0 {
		report.Warnings = append(report.Warnings,
			"no --vg given: reporting facts only, no verdict inputs")
	}

	report.Devices = e.blockDevices(&report)
	report.AllVGs = e.listAllVGs(&report)
	plainNames := make(map[string]bool, len(report.AllVGs))
	for _, vg := range report.AllVGs {
		plainNames[vg.Name] = true
	}
	for _, name := range vgNames {
		vg := e.checkVG(name, plainNames[name])
		report.VolumeGroups = append(report.VolumeGroups, vg)
		report.Problems = append(report.Problems, vg.Problems...)
		report.Warnings = append(report.Warnings, vg.Warnings...)
	}
	report.OK = len(report.Problems) == 0
	return report
}

// blockDevices lists whole disks on the host with their WWN/serial.
// loop and rom devices are ignored (they are never SAN LUNs; the lab
// boots from them and the driver must not confuse them for shared
// storage).
func (e Env) blockDevices(report *Report) []Device {
	devices := []Device{}
	out, err := e.Run("lsblk", "-b", "-d", "-n",
		"-o", "NAME,TYPE,SIZE,WWN,SERIAL")
	if err != nil {
		report.Problems = append(report.Problems,
			"lsblk-failed: "+commandError(out, err))
		return devices
	}
	for _, line := range strings.Split(string(out.Stdout), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[1] != "disk" {
			continue
		}
		size, _ := strconv.ParseInt(fields[2], 10, 64)
		dev := Device{
			Name:      fields[0],
			WWN:       fields[3],
			Serial:    fields[4],
			SizeBytes: size,
		}
		dev.Canonical = canonicalID(dev.WWN)
		if dev.Canonical == "" {
			dev.Canonical = canonicalID(dev.Serial)
		}
		devices = append(devices, dev)
	}
	return devices
}

// listAllVGs runs the plain (no devices file) VG scan.  Its emptiness on
// a production node is expected once global filtering is in place, so
// only a command failure is a problem here.
func (e Env) listAllVGs(report *Report) []VGCheck {
	list := []VGCheck{}
	out, err := e.Run("lvm", "vgs", "-o", vgReportFields,
		"--separator", "|", "--noheadings", "--units", "b", "--nosuffix")
	if err != nil {
		report.Problems = append(report.Problems,
			"vgs-scan-failed: "+commandError(out, err))
		return list
	}
	for _, line := range strings.Split(string(out.Stdout), "\n") {
		if vg, ok := parseVGLine(line); ok {
			// every row of this scan IS visible BY scan; the field
			// only stays false for the requested-VG checks that
			// failed their --devicesfile lookup.
			vg.Visible = true
			list = append(list, vg)
		}
	}
	return list
}

// checkVG builds the node-local finding for one requested VG.  The
// authoritative visibility check uses --devicesfile, exactly the lens
// the driver's own LVM calls use (docs/1: "KubuSAN restricts its LVM
// commands to access only devices listed in this file").
func (e Env) checkVG(name string, visiblePlain bool) VGCheck {
	vg := VGCheck{
		Name:      name,
		LockSpace: lockSpaceUnknown,
		ThinPools: []string{},
	}
	vg.DevicesFile, vg.Problems = e.devicesFile(name, vg.Problems)

	out, err := e.Run("lvm", "vgs", "--devicesfile", name, name,
		"-o", vgReportFields, "--separator", "|", "--noheadings",
		"--units", "b", "--nosuffix")
	switch {
	case err == nil:
		lines := reportLines(out.Stdout)
		if len(lines) == 0 {
			vg.Problems = append(vg.Problems,
				notVisible(name, visiblePlain))
			return vg
		}
		found, ok := parseVGLine(lines[0])
		if !ok || found.Name != name {
			vg.Problems = append(vg.Problems,
				"vg-query-unparsable:"+name)
			return vg
		}
		vg.Visible = true
		vg.Shared = found.Shared
		vg.LockType = found.LockType
		vg.SizeBytes = found.SizeBytes
		vg.FreeBytes = found.FreeBytes
		vg.MdaSize = found.MdaSize
		vg.MissingPVs = found.MissingPVs
	case looksLikeMissingVG(out):
		vg.Problems = append(vg.Problems, notVisible(name, visiblePlain))
		return vg
	default:
		vg.Problems = append(vg.Problems,
			"vg-query-failed:"+name+": "+commandError(out, err))
		return vg
	}

	if vg.MissingPVs > 0 {
		vg.Problems = append(vg.Problems,
			fmt.Sprintf("vg-missing-pvs:%s:%d", name, vg.MissingPVs))
	}
	vg.PVs = e.listPVs(name, &vg)
	vg.ThinPools = e.listThinPools(name, &vg)
	vg.Shared = vg.Shared || vg.LockType != "" && vg.LockType != "none"
	vg.LockSpace, vg.LockDetail, vg.Problems, vg.Warnings =
		e.lockSpace(name, vg.Shared, vg.Problems, vg.Warnings)
	if !vg.Shared {
		vg.Warnings = append(vg.Warnings,
			"vg-not-shared:"+name+": not a --shared lvmlockd VG; fine "+
				"for labs, docs/1 requires shared VGs in production")
	}
	return vg
}

func notVisible(name string, visiblePlain bool) string {
	if visiblePlain {
		return "vg-not-visible-with-devices-file:" + name +
			" (visible without --devicesfile: the devices file is " +
			"stale or empty)"
	}
	return "vg-not-visible:" + name
}

// devicesFile checks the two paths LVM's --devicesfile <vg> resolves
// to: /etc/lvm/devices/<vg> first (docs/1: "a devices file with the
// same name as the LVM Volume Group"), <vg>.devices second.
func (e Env) devicesFile(name string, problems []string) (string, []string) {
	for _, candidate := range []string{
		devicesFileDir + "/" + name,
		devicesFileDir + "/" + name + ".devices",
	} {
		exists, err := e.FileExists(candidate)
		if err != nil {
			return "", append(problems,
				"host-fs-not-readable: "+err.Error())
		}
		if exists {
			return candidate, problems
		}
	}
	return "", append(problems, "devices-file-missing:"+name)
}

func (e Env) listPVs(name string, vg *VGCheck) []PV {
	pvs := []PV{}
	// No VG positional here (and none anywhere the driver takes): on
	// LVM 2.03.38 "pvs <vgname>" fails "Cannot use <vg>: device not
	// found" even when the same node resolves "vgs <vgname>" fine
	// (measured on lab3).  Filter by the vg_name report column
	// instead, which the scan supports everywhere.
	out, err := e.Run("lvm", "pvs", "--devicesfile", name,
		"-o", pvReportFields, "--separator", "|", "--noheadings",
		"--units", "b", "--nosuffix")
	if err != nil {
		vg.Problems = append(vg.Problems,
			"pv-query-failed:"+name+": "+commandError(out, err))
		return pvs
	}
	for _, line := range strings.Split(string(out.Stdout), "\n") {
		fields := trimmedFields(line)
		if len(fields) < 6 || fields[0] == "" {
			continue
		}
		if fields[1] != name {
			continue
		}
		size, _ := strconv.ParseInt(fields[4], 10, 64)
		free, _ := strconv.ParseInt(fields[5], 10, 64)
		pvs = append(pvs, PV{
			Device:    fields[0],
			IDType:    dashToEmpty(fields[2]),
			ID:        dashToEmpty(fields[3]),
			Canonical: canonicalID(dashToEmpty(fields[3])),
			SizeBytes: size,
			FreeBytes: free,
		})
	}
	if len(pvs) == 0 {
		vg.Warnings = append(vg.Warnings,
			"vg-without-pvs:"+name+" reports no physical volumes")
	}
	return pvs
}

func (e Env) listThinPools(name string, vg *VGCheck) []string {
	pools := []string{}
	out, err := e.Run("lvm", "lvs", "--devicesfile", name, name,
		"-o", lvReportFields, "--separator", "|", "--noheadings")
	if err != nil {
		vg.Warnings = append(vg.Warnings,
			"lv-query-skipped:"+name+": "+commandError(out, err))
		return pools
	}
	for _, line := range strings.Split(string(out.Stdout), "\n") {
		fields := trimmedFields(line)
		if len(fields) < 2 {
			continue
		}
		if strings.Contains(fields[1], "thin_pool") {
			pools = append(pools, fields[0])
		}
	}
	return pools
}

const (
	lockSpaceStarted    = "started"
	lockSpaceNotStarted = "not-started"
	lockSpaceUnknown    = "unknown"
)

// lockSpace asks lvmlockd (through lvmlockctl --info, itself read-only)
// whether this node started the VG's lockspace, i.e. whether the
// per-boot "vgchange --devicesfile <vg> --lock-start" step of docs/1
// happened HERE.  On a shared VG a missing lockspace is a hard problem:
// the node cannot use the VG at all until it starts.
func (e Env) lockSpace(name string, shared bool,
	problems, warnings []string,
) (string, string, []string, []string) {
	if !shared {
		return lockSpaceUnknown, "", problems, warnings
	}
	out, err := e.Run("lvmlockctl", "--info")
	if err != nil {
		// On a shared VG this is itself fatal: without lvmlockd the
		// node can never take part (and is exactly the forgotten
		// package/docs/1 failure class), so fail with a named reason
		// rather than guessing.
		return lockSpaceUnknown, firstLine(out.Combined),
			append(problems, "lvmlockd-unavailable:"+name+": "+
				commandError(out, err)),
			append(warnings, "lvmlockctl-unavailable: cannot verify "+
				"lock-start on a shared VG")
	}
	for _, line := range strings.Split(string(out.Stdout), "\n") {
		if !strings.Contains(line, "VG "+name+" lockspace") {
			continue
		}
		if strings.Contains(line, "lock_start") {
			return lockSpaceStarted, strings.TrimSpace(line),
				problems, warnings
		}
		return lockSpaceNotStarted, strings.TrimSpace(line),
			append(problems, "vg-lockspace-not-started:"+name),
			warnings
	}
	return lockSpaceNotStarted, "",
		append(problems, "vg-lockspace-not-started:"+name), warnings
}

func parseVGLine(line string) (VGCheck, bool) {
	fields := trimmedFields(line)
	if len(fields) < 8 || fields[0] == "" {
		return VGCheck{}, false
	}
	size, _ := strconv.ParseInt(fields[4], 10, 64)
	free, _ := strconv.ParseInt(fields[5], 10, 64)
	mda, _ := strconv.ParseInt(fields[6], 10, 64)
	missing, _ := strconv.ParseInt(fields[7], 10, 64)
	lockType := dashToEmpty(fields[3])
	shared := fields[2] == "1" || fields[2] == "shared" ||
		(lockType != "" && lockType != "none")
	return VGCheck{
		Name:       fields[0],
		Shared:     shared,
		LockType:   lockType,
		SizeBytes:  size,
		FreeBytes:  free,
		MdaSize:    mda,
		MissingPVs: missing,
		ThinPools:  []string{},
	}, true
}

// canonicalID normalizes a WWN/WWID/serial spelling into a join key for
// the cross-node quorum table: LVM reports the lab LUN as
// "naa.6001405f30000001", lsblk reports "0x6001405f30000001".
func canonicalID(raw string) string {
	id := strings.ToLower(strings.TrimSpace(raw))
	for _, prefix := range []string{"naa.", "eui.", "0x"} {
		id = strings.TrimPrefix(id, prefix)
	}
	return id
}

func trimmedFields(line string) []string {
	line = strings.TrimSpace(line)
	if line == "" {
		return nil
	}
	fields := strings.Split(line, "|")
	for i := range fields {
		fields[i] = strings.TrimSpace(fields[i])
	}
	return fields
}

func reportLines(stdout []byte) []string {
	lines := []string{}
	for _, line := range strings.Split(string(stdout), "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func dashToEmpty(v string) string {
	if v == "-" {
		return ""
	}
	return v
}

func firstLine(combined []byte) string {
	lines := reportLines(combined)
	if len(lines) == 0 {
		return ""
	}
	return lines[0]
}

// looksLikeMissingVG classifies a failing "lvm vgs <vg>" as "this VG is
// not here" rather than "LVM is broken" (error texts from LVM 2.03.x).
func looksLikeMissingVG(out commands.Output) bool {
	combined := strings.ToLower(string(out.Combined))
	return strings.Contains(combined, "no such volume group") ||
		strings.Contains(combined, "not found") ||
		strings.Contains(combined, "cannot find volume group")
}

func commandError(out commands.Output, err error) string {
	if text := strings.TrimSpace(string(out.Combined)); text != "" {
		return text
	}
	return err.Error()
}

func humanSummary(report Report) string {
	var sb strings.Builder
	status := "ok"
	if !report.OK {
		status = "NOT OK"
	}
	fmt.Fprintf(&sb, "preflight node=%s %s\n", report.Node, status)
	fmt.Fprintf(&sb, "  devices: %d disk(s)\n", len(report.Devices))
	fmt.Fprintf(&sb, "  vgs visible without devices file: %d\n",
		len(report.AllVGs))
	for _, vg := range report.VolumeGroups {
		fmt.Fprintf(&sb, "  vg %s: visible=%v devices-file=%s shared=%v "+
			"lockspace=%s free=%d/%d pools=%d\n",
			vg.Name, vg.Visible, orNone(vg.DevicesFile), vg.Shared,
			vg.LockSpace, vg.FreeBytes, vg.SizeBytes, len(vg.ThinPools))
		for _, p := range vg.Problems {
			fmt.Fprintf(&sb, "    PROBLEM %s\n", p)
		}
		for _, w := range vg.Warnings {
			fmt.Fprintf(&sb, "    WARN %s\n", w)
		}
	}
	perVG := map[string]bool{}
	for _, vg := range report.VolumeGroups {
		for _, p := range vg.Problems {
			perVG[p] = true
		}
	}
	for _, p := range report.Problems {
		if !perVG[p] {
			fmt.Fprintf(&sb, "  PROBLEM %s\n", p)
		}
	}
	for _, w := range report.Warnings {
		if !strings.HasPrefix(w, "vg-not-shared:") &&
			!strings.HasPrefix(w, "vg-without-pvs:") {
			fmt.Fprintf(&sb, "  WARN %s\n", w)
		}
	}
	return sb.String()
}

func orNone(v string) string {
	if v == "" {
		return "MISSING"
	}
	return v
}
