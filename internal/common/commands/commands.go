// SPDX-License-Identifier: Apache-2.0

package commands

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	k8serror "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/internal/common/config"
)

type Output struct {
	ExitCode int
	// Stdout is the command's standard output, unpolluted.  Report
	// parsers (lvs/vgs/dmsetup tables, sizes, tag lists) must read this
	// field: LVM and libdevmapper write their warnings ("Udev is running
	// and DM_DISABLE_UDEV environment variable is set...") to stderr, and
	// the lab3 incident showed those warnings wedging provisioning once
	// they reached a strconv.ParseInt.
	Stdout []byte
	// Stderr is the command's standard error, kept so callers can log or
	// match error text.  Never feed it to a report parser.
	Stderr []byte
	// Combined is Stdout followed by Stderr.  Use it only for matching
	// error strings on failed commands (LVM reports failures such as
	// "Failed to find logical volume" on stderr) and for error messages,
	// never to parse a successful report.
	Combined []byte
}

// ErrTimedOut marks the error of a command that hit a bounded execution
// timeout: killed by the host-side `timeout` wrapper (SIGKILL death or
// exit code 137/124, see timeoutKillExitCode) or cut off by an exceeded
// caller deadline.  Reconcilers can branch on it with IsTimedOut to
// requeue with a clear message instead of treating the kill like any
// other command failure.
var ErrTimedOut = errors.New("command timed out")

// IsTimedOut reports whether err is (or wraps) a timeout of a command
// run through this package.
func IsTimedOut(err error) bool {
	return errors.Is(err, ErrTimedOut)
}

const (
	// timeoutCommand is the coreutils timeout binary injected directly in
	// front of the real command, INSIDE any nsenter invocation.
	timeoutCommand = "timeout"

	// A host-side `timeout -s KILL` signals bound expiry in one of
	// several shapes, all of which we treat as a timeout:
	//   - SIGKILL death: modern coreutils `timeout` reflects the kill
	//     signal onto itself, and nsenter's continue_as_child()
	//     reflects a signal death the same way (kill(getpid(),
	//     WTERMSIG)), so the Go process sees the raw SIGKILL;
	//   - 137 (128 + SIGKILL) or 124 (coreutils' plain "command timed
	//     out") from wrappers that EXIT with the reflected status.
	// Either one from a bounded command means "we hit the bound", not
	// "the command failed".
	timeoutKillExitCode   = 137
	timeoutStatusExitCode = 124

	// waitDelay bounds how long cmd.Wait() blocks on the command's pipes
	// after the process died (or after the context killed it): a surviving
	// grandchild inheriting stdout/stderr could otherwise block Wait
	// forever (the "Run waits on pipes" failure mode).
	waitDelay = 5 * time.Second

	// deadlineMargin is subtracted from a caller context deadline when
	// sizing the host-side wrapper, so the host-side SIGKILL fires BEFORE
	// the Go context kill (which can only kill the nsenter wrapper and
	// would orphan the real process on the host).
	deadlineMargin = time.Second
)

// applyHostTimeout puts `timeout -s KILL <secs>` directly in front of
// command, INSIDE whatever namespace wrapper (nsenter) the caller adds:
// nsenter forks into the host namespaces, so killing nsenter from the
// container leaves the real command running there.  timeout
// runs with the target namespaces already joined and SIGKILLs the real
// process at the right place.
//
// A non-positive timeout leaves the command unchanged (unbounded).  A
// command that already starts with `timeout` is caller-managed (the
// bounded NBD probe) and is never double-wrapped; it still counts as
// bounded so its exit codes classify.  Sub-second bounds round up to
// whole seconds (minimum 1).
func applyHostTimeout(command []string, timeout time.Duration) (argv []string, bounded bool) {
	if len(command) > 0 && command[0] == timeoutCommand {
		return command, true
	}
	if timeout <= 0 {
		return command, false
	}
	secs := int64((timeout + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	return append(
		[]string{timeoutCommand, "-s", "KILL", strconv.FormatInt(secs, 10)},
		command...,
	), true
}

// deadlineTimeout sizes a host-side wrapper from the caller's context
// deadline.  The Context variants deliberately do NOT apply the default
// timeout: long-running-by-design commands (dd clone population,
// blkdiscard zeroing, umount under the reconcile context) run through
// them and must not be killed early.  A deadline is a bound the caller
// already accepted, so enforcing it host-side is pure gain: unlike the
// context kill it reaches the REAL process.  No deadline means no
// wrapper (the caller owns the risk).
func deadlineTimeout(ctx context.Context) time.Duration {
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0
	}
	return time.Until(deadline) - deadlineMargin
}

// resolveTimeout maps the per-call timeout convention onto the config
// knob: 0 selects the default (KUBUSAN_HOST_CMD_TIMEOUT), negative
// disables the wrapper, positive overrides.
func resolveTimeout(timeout time.Duration) time.Duration {
	if timeout == 0 {
		return config.HostCmdTimeout()
	}
	return timeout
}

// newCmd builds the exec.Cmd shared by every Run* path: WaitDelay keeps
// hung inherited pipes from blocking Wait after the kill, and LC_ALL=C
// pins command output to English (error-text matching).
func newCmd(ctx context.Context, argv []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // argv is assembled by this package
	cmd.WaitDelay = waitDelay
	cmd.Env = append(cmd.Environ(), "LC_ALL=C")
	cmd.Stdin = nil
	return cmd
}

// run executes argv and maps the result onto Output.  bounded says a
// `timeout` wrapper guards the real command (we injected one, or the
// caller brought their own), so its kill exit codes classify as
// ErrTimedOut.  An exceeded caller deadline classifies even without a
// wrapper (the context kill then at least reaped the local process).
//
// If the command exits with a non-zero status, an error is returned alongside the output.
func run(ctx context.Context, argv []string, bounded bool) (Output, error) {
	cmd := newCmd(ctx, argv)

	// Capture the streams separately (NOT CombinedOutput): stderr
	// diagnostics must never be spliced into report bytes.  Combined is
	// reconstructed below purely for error-text matching.
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()

	combined := make([]byte, 0, stdout.Len()+stderr.Len())
	combined = append(combined, stdout.Bytes()...)
	combined = append(combined, stderr.Bytes()...)

	output := Output{
		Stdout:   stdout.Bytes(),
		Stderr:   stderr.Bytes(),
		Combined: combined,
	}

	switch e := err.(type) {
	case nil:
		output.ExitCode = 0

	case *exec.ExitError:
		output.ExitCode = e.ExitCode()
		err = fmt.Errorf(
			"command \"%s\" failed with exit code %d: %s",
			strings.Join(argv, " "), output.ExitCode, combined,
		)
		if bounded && timedOutStatus(e) {
			err = fmt.Errorf("%w (killed by the host-side timeout wrapper): %s", ErrTimedOut, err)
		}
	default:
		output.ExitCode = -1
		err = fmt.Errorf("command \"%s\" failed: %s: %s", strings.Join(argv, " "), err, combined)
	}

	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("%w (caller context deadline exceeded): %s", ErrTimedOut, err)
	}

	return output, err
}

// timedOutStatus reports whether an ExitError looks like the bound of a
// `timeout` wrapper expiring (see timeoutKillExitCode for the shapes).
func timedOutStatus(e *exec.ExitError) bool {
	if code := e.ExitCode(); code == timeoutKillExitCode || code == timeoutStatusExitCode {
		return true
	}
	if status, ok := e.Sys().(syscall.WaitStatus); ok {
		return status.Signaled() && status.Signal() == syscall.SIGKILL
	}
	return false
}

// RunInContainerContext runs command in the container's own namespaces
// (not on the host).  Like the other Context variants it does NOT apply
// the default command timeout (see deadlineTimeout); a ctx deadline is
// enforced with a host-side `timeout` wrapper so the real process dies,
// not just the local fork.
func RunInContainerContext(ctx context.Context, command ...string) (Output, error) {
	argv, bounded := applyHostTimeout(command, deadlineTimeout(ctx))
	return run(ctx, argv, bounded)
}

// RunInContainer runs command in the container's own namespaces with the
// default bounded timeout (config.HostCmdTimeout, env
// KUBUSAN_HOST_CMD_TIMEOUT).
func RunInContainer(command ...string) (Output, error) {
	return RunInContainerWithTimeout(0, command...)
}

// RunInContainerWithTimeout runs command in the container's own
// namespaces with a per-call bound: timeout > 0 overrides the default,
// timeout == 0 uses the default (env knob), timeout < 0 disables the
// wrapper.  A command already starting with `timeout` keeps its
// caller-provided bound.
func RunInContainerWithTimeout(timeout time.Duration, command ...string) (Output, error) {
	argv, bounded := applyHostTimeout(command, resolveTimeout(timeout))
	return run(context.Background(), argv, bounded)
}

// hostArgv wraps command for execution in the host init process's
// namespaces.  The timeout wrapper (if any) must already be inside
// command: nsenter passes its argv to the real process after joining the
// namespaces, so `timeout` then runs there and kills the real process,
// not nsenter.
func hostArgv(nsFlags []string, command []string) []string {
	argv := append([]string{"nsenter", "--target", "1"}, nsFlags...)
	return append(argv, command...)
}

// RunOnHostContext runs command on the host.  It does NOT apply the
// default command timeout (see deadlineTimeout): callers own the bound
// (dd, blkdiscard, umount run long by design here).  A ctx deadline is
// enforced with a host-side `timeout` wrapper sized to the remaining
// time so the deadline kills the REAL process in the host namespaces.
func RunOnHostContext(ctx context.Context, command ...string) (Output, error) {
	inner, bounded := applyHostTimeout(command, deadlineTimeout(ctx))
	return run(ctx, hostArgv([]string{"--all"}, inner), bounded)
}

// RunOnHost runs command on the host with the default bounded timeout
// (config.HostCmdTimeout, env KUBUSAN_HOST_CMD_TIMEOUT).
func RunOnHost(command ...string) (Output, error) {
	return RunOnHostWithTimeout(0, command...)
}

// RunOnHostWithTimeout runs command on the host with a per-call bound:
// timeout > 0 overrides the default, timeout == 0 uses the default (env
// knob), timeout < 0 disables the wrapper.  A command already starting
// with `timeout` keeps its caller-provided bound.
func RunOnHostWithTimeout(timeout time.Duration, command ...string) (Output, error) {
	inner, bounded := applyHostTimeout(command, resolveTimeout(timeout))
	return run(context.Background(), hostArgv([]string{"--all"}, inner), bounded)
}

func PathExistsOnHost(hostPath string) (bool, error) {
	// We run with hostPID: true so we can see the host's root file system
	containerPath := path.Join("/proc/1/root", hostPath)
	_, err := os.Stat(containerPath)
	if err == nil {
		return true, nil
	} else if errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else {
		return false, err
	}
}

// KernelModuleLoaded reports whether the kernel module modName is loaded
// on the host.  sysfs spells module names with underscores (the modprobe
// name "dm-thin-pool" shows up as /sys/module/dm_thin_pool), so normalize
// before the stat.  This is the host-side equivalent of checking lsmod,
// without forking a process for it.
func KernelModuleLoaded(modName string) (bool, error) {
	sysfs := "/proc/1/root/sys/module/" + strings.ReplaceAll(modName, "-", "_")
	return PathExistsOnHost(strings.TrimPrefix(sysfs, "/proc/1/root"))
}

// LoadKernelModule loads a kernel module on the host (modprobe is
// idempotent - loading an already-loaded module succeeds).  The command
// runs in the host's namespaces through nsenter, so it sees the host's
// /lib/modules and works even on hosts like RHCOS that keep the kernel
// modules out of our container.
func LoadKernelModule(modName string) error {
	_, err := RunOnHost("modprobe", modName)
	return err
}

func Dmsetup(args ...string) (Output, error) {
	log := log.FromContext(context.Background())
	log.Info("dmsetup command", "args", args)
	// Use the host's dmsetup
	return RunOnHost(append([]string{"dmsetup"}, args...)...)
}

func DmsetupCreateIdempotent(args ...string) (Output, error) {
	output, err := Dmsetup(append([]string{"create"}, args...)...)

	if err != nil && strings.Contains(string(output.Combined), "resource busy") {
		err = nil // suppress error for idempotency
	}

	return output, err
}

func DmsetupSuspendIdempotent(args ...string) (Output, error) {
	output, err := Dmsetup(append([]string{"suspend"}, args...)...)

	if err != nil && strings.Contains(string(output.Combined), "No such device or address") {
		err = nil // suppress error for idempotency
	}

	return output, err
}

func DmsetupRemoveIdempotent(args ...string) (Output, error) {
	output, err := Dmsetup(append([]string{"remove"}, args...)...)

	if err != nil && strings.Contains(string(output.Combined), "No such device or address") {
		err = nil // suppress error for idempotency
	}

	return output, err
}

// Atomic. Overwrites the profile if it already exists.
func LvmCreateProfile(name string, contents string) error {
	// This should never happen but be extra careful since the name is used to build a path outside the container's
	// mount namespace and container escapes must be prevented.
	if strings.ContainsAny(name, "/") {
		return fmt.Errorf("lvm profile name \"%s\" must not contain a '/' character", name)
	}
	if name == ".." {
		return fmt.Errorf("lvm profile name \"%s\" must not be \"..\"", name)
	}

	return writeManagedFileOnHost("etc/lvm/profile", name+".profile", contents)
}

// WriteLvmLocalConf atomically writes /etc/lvm/lvmlocal.conf on the host
// (see HostProvisioner in internal/manager/node: the file carries the
// sanlock host_id reserved for this node).  Like LvmCreateProfile it
// writes through the init process's root so the host's real file is
// replaced, and it creates /etc/lvm first on hosts where no LVM package
// ever ran.
func WriteLvmLocalConf(contents string) error {
	return writeManagedFileOnHost("etc/lvm", "lvmlocal.conf", contents)
}

// ReadLvmLocalConf returns the current contents of the host's
// /etc/lvm/lvmlocal.conf ("" when the file does not exist).
func ReadLvmLocalConf() (string, error) {
	data, err := os.ReadFile("/proc/1/root/etc/lvm/lvmlocal.conf")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return string(data), nil
}

// writeManagedFileOnHost atomically replaces dirName/fileName under the
// host's root (reached through the init process, see
// PathExistsOnHost).  The path components are compiled-in constants
// (callers pass e.g. "etc/lvm"), never user input, so no traversal
// checks are needed here; LvmCreateProfile guards its user-derived name
// before delegating.
func writeManagedFileOnHost(dirName, fileName, contents string) error {
	// This process runs in the host PID namespace, so the host's root dir is accessible through the init process.
	dirPath := path.Join("/proc/1/root", dirName)
	targetPath := path.Join(dirPath, fileName)

	if err := os.MkdirAll(dirPath, 0o750); err != nil {
		return fmt.Errorf("failed to create host directory %s: %s", dirName, err)
	}

	f, err := os.CreateTemp(dirPath, "kubusan-*")
	if err != nil {
		return fmt.Errorf("failed to create temporary file for \"%s\": %s", targetPath, err)
	}
	fClosed := false
	fRenamed := false
	defer func() {
		if !fClosed {
			if err := f.Close(); err != nil {
				panic(fmt.Sprintf("failed to close \"%s\": %s", targetPath, err))
			}
		}
		if !fRenamed {
			if err := os.Remove(f.Name()); err != nil {
				panic(fmt.Sprintf("failed to remove temporary file for \"%s\": %s", targetPath, err))
			}
		}
	}()

	if err := f.Chmod(0644); err != nil {
		return fmt.Errorf("failed to chmod \"%s\": %s", targetPath, err)
	}
	if _, err := f.WriteString(contents); err != nil {
		return fmt.Errorf("failed to write \"%s\": %s", targetPath, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("failed to close \"%s\": %s", targetPath, err)
	}
	fClosed = true
	if err := os.Rename(f.Name(), targetPath); err != nil {
		return fmt.Errorf("failed to rename \"%s\": %s", targetPath, err)
	}
	fRenamed = true
	return nil
}

// Lvm calls an lvm command on the host, injecting config.LvmLockdConfig
// through the global --config switch on every invocation.  This is how
// the driver applies the shared-VG requirements and the documented
// performance settings WITHOUT owning the host's /etc/lvm/lvm.conf: LVM
// has no conf.d, and overwriting a file that belongs to the host and to
// every other LVM user there would be a hostile takeover.  The host-side
// scripts of labs and runbooks keep their own (untouched) view.
//
// --config is a global switch and composes with the driver's
// "--devicesfile <vg>" scoping (verified on lvm2 2.03.43); it must
// appear exactly once, so callers must not pass their own --config.
// It follows the verb, not precedes it: the lvm binary refuses global
// options before the command name ("Specify options after a command",
// verified on Fedora 44's lvm2 2.03.38 against a live shared VG).
func Lvm(args ...string) (Output, error) {
	log := log.FromContext(context.Background())
	log.Info("LVM command", "args", args)
	// Use the host's lvm, with the driver's config injected right after
	// the verb.
	return RunOnHost(WithLvmConfig(append([]string{"lvm"}, args...)...)...)
}

// WithLvmConfig injects the driver's settings (config.LvmLockdConfig)
// into an argv that invokes the host's lvm, directly after the verb and
// in exactly the shape Lvm() uses.  Callers that run LVM through their
// own runner - the preflight, which bounds every query with its own
// timeout instead of the driver default (see internal/preflight) - use
// it so NO lvm invocation on the host runs without use_lvmlockd: a
// shared VG answers such commands with "requires lvmlockd", which made
// preflight-storage blind to the very VGs docs/1 shows it checking
// (ocp4bm acceptance run).  Injecting into plain-VG and
// read-only commands too is deliberate, mirroring Lvm(): upstream keeps
// plain VGs fully usable under use_lvmlockd = 1 (config.go documents
// why each setting is safe), and the preflight cannot know whether a VG
// is shared before querying it.  An argv that does not invoke lvm
// (lsblk, lvmlockctl, ...) is returned unchanged.  As with Lvm(), the
// argv must not carry its own --config (LVM global switches are
// last-wins).
func WithLvmConfig(argv ...string) []string {
	if len(argv) < 2 || argv[0] != "lvm" {
		return argv
	}
	out := make([]string, 0, len(argv)+2)
	out = append(out, argv[0], argv[1])
	out = append(out, "--config", config.LvmLockdConfig)
	return append(out, argv[2:]...)
}

// Munge a string into bytes suitable for lvchange --addtag.
func munge(input string) string {
	var sb strings.Builder
	for _, b := range []byte(input) {
		switch {
		case b >= 'a' && b <= 'z':
			fallthrough
		case b >= 'A' && b <= 'Z':
			fallthrough
		case b >= '0' && b <= '9':
			fallthrough
		case b == '/' || b == '=' || b == '.' || b == '-' || b == '_':
			sb.WriteByte(b)
		default:
			sb.WriteString(fmt.Sprintf("#%02X", b))
		}
	}
	return sb.String()
}

// ManagedTag is stamped onto every logical volume the driver creates.
// Crash recovery (docs/4-power-failure-spike.md NF-14) requires it as proof
// of KubuSAN ownership before orphan LVs are reclaimed; LVs predating the
// tag fall back to the binding tag or report-only handling.
var ManagedTag = config.Domain + "/managed"

// LvmLockStart starts the lvmlockd lockspace of the shared volume group
// vgName on this host (docs/1-getting-started.md, "Shared VG
// configuration").  This is the operation lvm documents as "must be
// performed every time a node boots"; lvm2 does not start lockspaces on
// its own, so the node controller does it (see the node package's
// LockspaceStarter).  Uses the same "--devicesfile <vg>" convention as
// every other LVM call of the driver.
//
// lvmlockd lock-start is idempotent: current lvm2 treats an already
// started (or still starting) lockspace as success and exits 0 (see
// lockd_start_vg, where -EEXIST/-ESTARTING return 1 with only a debug
// message).  Older lvm2 builds reported "already started" with a
// non-zero exit code; that shape is suppressed here for idempotency.
func LvmLockStart(vgName string) (Output, error) {
	output, err := Lvm(
		"vgchange",
		"--devicesfile", vgName,
		"--lock-start",
		vgName,
	)

	if err != nil && strings.Contains(string(output.Combined), "already started") {
		err = nil // suppress error for idempotency
	}

	return output, err
}

// LvmLvLockStart (re-)acquires the lvmlockd lock of the LV vgName/lvName
// on this host WITHOUT disturbing activation (after a
// lock-daemon restart the LV stays active in the kernel while its lease
// is gone; nobody would take it back, so a later forced activation
// elsewhere could produce two writers).  Upstream lvm2 has no lock-only
// verb for LVs (--lockstart is a VG-level vgchange option), so this uses
// the exclusive-activation request "--activate ey": for an LV that is
// already active on this host the activation itself is a no-op that
// leaves the device in place (verified on the lab3 nodes: same dm, no
// reload, exit 0), while the locking layer (lockd_lv) acquires the
// persistent exclusive lock and keeps it for the activation - exactly
// the half that has to come back after a daemon restart.  Callers must
// therefore only ever run it for LVs they just observed ACTIVE on this
// node (see LvmActiveLVs); between the observation and this call a
// legitimate deactivation could still happen, which is why a concurrent
// driver deactivation always wins long-term (the next lockstep flow
// removes what this pass re-activated at worst one lease early - the
// window is a single 5 s keeper pass).
func LvmLvLockStart(vgName, lvName string) (Output, error) {
	output, err := Lvm(
		"lvchange",
		"--devicesfile", vgName,
		"--activate", "ey",
		vgName+"/"+lvName,
	)

	if err != nil && strings.Contains(string(output.Combined), "already") {
		err = nil // idempotent: this host holds the lock
	}

	return output, err
}

// LvmActiveLVs lists the names of the LVs of vgName that are ACTIVE on
// this node right now (kernel dm state; the lv_active report field).
// This is the input the lease re-acquisition pass filters
// on: only an active LV's lease is worth taking back.  Advisory lines
// LVM mixes into stdout ("Reading VG ... without a lock") are skipped
// by requiring the exact two-column shape.
func LvmActiveLVs(vgName string) ([]string, error) {
	output, err := Lvm(
		"lvs",
		"--devicesfile", vgName,
		"--noheadings",
		"--options", "lv_name,lv_active",
		vgName,
	)
	if err != nil {
		return nil, err
	}
	return parseActiveLVReport(output.Stdout), nil
}

// parseActiveLVReport extracts the LV names from an
// "lvs --noheadings -o lv_name,lv_active" table.  Only exact
// two-column lines whose state reads "active" count; advisory text LVM
// mixes into stdout is skipped.
func parseActiveLVReport(stdout []byte) []string {
	var active []string
	for _, line := range strings.Split(string(stdout), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		if fields[1] == "active" {
			active = append(active, fields[0])
		}
	}
	return active
}

// LvmThinPoolNeedsCheck reports whether vgName/lvName is a thin pool
// whose metadata carries the needs-check flag - the single warning
// dm-thin leaves behind after an unclean pool teardown (lvs lv_attr
// "C" slot).  Every code path that (re-)activates a pool must consult
// it first: the driver's injected activation settings (see
// config.LvmLockdConfig) deliberately skip metadata validation, so LVM
// answers such an activation with exit 0 while the kernel is about to
// treat unreadable metadata as a fresh pool - committed mappings gone
// with the data blocks still physically in tdata (issue #165).  LVs
// that are not thin pools are never flagged.
func LvmThinPoolNeedsCheck(vgName, lvName string) (bool, error) {
	output, err := Lvm(
		"lvs",
		"--devicesfile", vgName,
		"--noheadings",
		"--options", "lv_attr",
		vgName+"/"+lvName,
	)
	if err != nil {
		return false, err
	}
	return parseNeedsCheckReport(output.Stdout), nil
}

// parseNeedsCheckReport is the table reader of LvmThinPoolNeedsCheck:
// it answers true for thin pools ("t" volume type) whose lv_attr shows
// the needs-check "C".  LVM reports the flag in the second-to-last
// character of the ten-character attr (older builds nine); advisory
// lines LVM mixes into stdout ("Reading VG ... without a lock") are
// skipped like everywhere else.
func parseNeedsCheckReport(stdout []byte) bool {
	for _, line := range strings.Split(string(stdout), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 1 {
			continue
		}
		attr := fields[0]
		if len(attr) != 9 && len(attr) != 10 {
			continue
		}
		if attr[0] == 't' && strings.Contains(attr[7:], "C") {
			return true
		}
	}
	return false
}

// LvmDevicesFiles lists the VG names that have a per-VG devices file on
// the host (/etc/lvm/devices/<vg>, the files every "--devicesfile <vg>"
// command of the driver requires; see LvmDevicesFilePresent for the
// path and the sanity rules).  It is how a component that knows nothing
// about the API server - the lockd supervisor - learns which VGs this
// node is supposed to serve.  LVM's own system.devices file is not a
// per-VG file and is not listed.
func LvmDevicesFiles() ([]string, error) {
	entries, err := os.ReadDir("/proc/1/root/etc/lvm/devices")
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || name == "system.devices" || strings.HasPrefix(name, ".") {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// Call lvcreate, and filter out errors if device already exists.
func LvmLvCreateIdempotent(binding string, args ...string) (Output, error) {
	prefixArgs := []string{"lvcreate", "--addtag", ManagedTag}
	if binding != "" {
		prefixArgs = append(prefixArgs, "--addtag", config.Domain+"/binding="+munge(binding))
	}
	output, err := Lvm(append(prefixArgs, args...)...)

	if err != nil && strings.Contains(string(output.Combined), "already exists") {
		err = nil // suppress error for idempotency
	}

	return output, err
}

// Call lvcreate, and filter out errors if device is already removed.
func LvmLvRemoveIdempotent(args ...string) (Output, error) {
	output, err := Lvm(append([]string{"lvremove"}, args...)...)

	// ignore both "failed to find" and "Failed to find"
	if err != nil && strings.Contains(string(output.Combined), "ailed to find") {
		err = nil // suppress error for idempotency
	}

	return output, err
}

// Call lvextend, and filter out errors if device is already sized large enough.
func LvmLvExtendIdempotent(args ...string) (Output, error) {
	output, err := Lvm(append([]string{"lvextend"}, args...)...)

	if err != nil && (strings.Contains(string(output.Combined), "matches existing size") || strings.Contains(string(output.Combined), "not larger than existing size")) {
		err = nil // suppress error for idempotency
	}

	return output, err
}

// Low-level check for an exact tag match.
func LvmLvHasTag(vgName string, lvName string, tag string) (bool, error) {
	output, err := Lvm(
		"lvs",
		"--devicesfile", vgName,
		"--select", fmt.Sprintf("lv_tags = {\"%s\"}", tag),
		fmt.Sprintf("%s/%s", vgName, lvName),
	)
	if err != nil {
		return false, err
	}

	// there is output only if the tag is present (stdout only: a stderr
	// warning must not be mistaken for a report row)
	return len(bytes.TrimSpace(output.Stdout)) > 0, nil
}

// Low-level creation of a complete tag.
func LvmLvAddTag(vgName string, lvName string, tag string) error {
	// lvchange succeeds if the tag is already present
	_, err := Lvm(
		"lvchange",
		"--devicesfile", vgName,
		"--addtag", tag,
		fmt.Sprintf("%s/%s", vgName, lvName),
	)
	return err
}

// Low-level removal of a complete tag.
func LvmLvDelTag(vgName string, lvName string, tag string) error {
	// lvchange succeeds if the tag is already removed
	_, err := Lvm(
		"lvchange",
		"--devicesfile", vgName,
		"--deltag", tag,
		fmt.Sprintf("%s/%s", vgName, lvName),
	)
	return err
}

// Low-level grab of all tags on an lv.
func LvmLvGetTags(vgName string, lvName string) ([]string, error) {
	output, err := Lvm(
		"lvs",
		"--devicesfile", vgName,
		"--options", "lv_tags",
		"--noheadings",
		fmt.Sprintf("%s/%s", vgName, lvName),
	)
	if err != nil {
		return nil, err
	}
	return strings.Split(strings.TrimSpace(string(output.Stdout)), ","), nil
}

// We are going to emulate a key=counter store on top of lvm tags,
// where counter is a monotonically-increasing integer.  To do this,
// we read all tags, select only the tags with matching key, and
// ignore any tags with value smaller than the maximum.  If no tag
// matches, assume value is 0.

// Return the current value of the counter.  Does not modify the lv.
func LvmLvGetCounter(vgName string, lvName string, key string) (int64, error) {
	tags, err := LvmLvGetTags(vgName, lvName)
	if err != nil {
		return 0, err
	}
	value := int64(0)
	for _, tag := range tags {
		suffix, ok := strings.CutPrefix(tag, key+"=")
		if !ok {
			continue
		}
		candidate, err := strconv.ParseInt(suffix, 10, 64)
		if err == nil && candidate > value {
			value = candidate
		}
	}
	return value, nil
}

// Idempotently update the value of a counter.  Attempts to remove
// any lower values, but succeeds even if that cleanup fails.  Returns
// the latest value, which may be larger than the input.
func LvmLvUpdateCounterIfLower(vgName string, lvName string, key string, value int64) (int64, error) {
	// First, stick in the requested value.
	if err := LvmLvAddTag(vgName, lvName, fmt.Sprintf("%s=%d", key, value)); err != nil {
		return 0, err
	}

	// Then walk the keys, pruning as we go.
	tags, err := LvmLvGetTags(vgName, lvName)
	if err != nil {
		return 0, err
	}
	value = 0
	for _, tag := range tags {
		suffix, ok := strings.CutPrefix(tag, key+"=")
		if !ok {
			continue
		}
		candidate, err := strconv.ParseInt(suffix, 10, 64)
		switch {
		case err != nil:
			_ = LvmLvDelTag(vgName, lvName, tag)
		case candidate > value:
			_ = LvmLvDelTag(vgName, lvName, fmt.Sprintf("%s=%d", key, value))
			value = candidate
		case candidate < value:
			_ = LvmLvDelTag(vgName, lvName, tag)
		}
	}
	return value, nil
}

// LvmDevicesFilePresent reports whether the host carries the per-VG
// devices file /etc/lvm/devices/<vgName>.  It matters because every
// "--devicesfile <vg>" command is a hard error ("Devices file not
// found", exit 5, verified on Fedora 44's lvm2 2.03.38) while the file
// is missing - an externally created VG (the documented shared-VG
// workflow) arrives without it.  The name is path-sanitized like
// LvmCreateProfile's, because it reaches a path outside the container's
// mount namespace.
func LvmDevicesFilePresent(vgName string) (bool, error) {
	if strings.ContainsAny(vgName, "/") {
		return false, fmt.Errorf("vg name %q must not contain a '/' character", vgName)
	}
	if vgName == ".." {
		return false, fmt.Errorf("vg name %q must not be \"..\"", vgName)
	}
	_, err := os.Stat(path.Join("/proc/1/root/etc/lvm/devices", vgName))
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

// LvmImportDevices creates the per-VG devices file from the devices the
// VG actually uses (vgimportdevices writes the file named by
// --devicesfile itself; verified on a live shared VG).
func LvmImportDevices(vgName string) (Output, error) {
	return Lvm("vgimportdevices", "--devicesfile", vgName, vgName)
}

// LvmVGIsShared reports whether the volume group vgName exists (through
// the driver's "--devicesfile <vg>" lens, like every other command) and
// is a shared VG managed by lvmlockd.  The answer comes from the VG
// metadata itself (vg_shared / vg_lock_type), the same fields the
// preflight reads.  Callers must treat an error as "unknown" (the VG may
// not be visible on this node yet) rather than "not shared".
func LvmVGIsShared(vgName string) (bool, error) {
	output, err := Lvm(
		"vgs",
		"--devicesfile", vgName,
		vgName,
		"--options", "vg_shared,vg_lock_type",
		"--separator", "|",
		"--noheadings",
	)

	if err != nil {
		combined := strings.Join(strings.Fields(string(output.Combined)), " ")
		if len(combined) > 200 {
			combined = combined[:200] + "..."
		}
		return false, fmt.Errorf("could not read VG %s: %s: %w", vgName, combined, err)
	}
	for _, line := range strings.Split(string(output.Stdout), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, "|")
		if len(fields) < 2 {
			return false, fmt.Errorf("unexpected vgs output %q", line)
		}
		shared := strings.TrimSpace(fields[0])
		lockType := strings.TrimSpace(fields[1])
		if shared == "1" || shared == "shared" || (lockType != "" && lockType != "-" && lockType != "none") {
			return true, nil
		}
		return false, nil
	}
	return false, fmt.Errorf("VG %s not visible in the vgs report", vgName)
}

// Return the current size of the LV.
func LvmSize(vgName string, lvName string) (int64, error) {
	output, err := Lvm(
		"lvs",
		"--devicesfile", vgName,
		"--options", "lv_size",
		"--units", "b",
		"--no-headings",
		"--no-suffix",
		vgName+"/"+lvName,
	)
	if err != nil {
		return 0, err
	}
	// stdout only: an LVM warning on stderr must not reach ParseInt
	// (lab3 incident with DM_DISABLE_UDEV=1).
	return strconv.ParseInt(strings.TrimSpace(string(output.Stdout)), 10, 64)
}

// BlockDeviceSize reports the current size of a block device path on the
// host, in bytes.
func BlockDeviceSize(devicePath string) (int64, error) {
	output, err := RunOnHost("blockdev", "--getsize64", devicePath)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(output.Stdout)), 10, 64)
}

// LvmLvInfo describes one logical volume as reported by lvs.
type LvmLvInfo struct {
	Name      string
	Role      string // lv_role: "thin", "thin_pool", "thick", ...
	Pool      string // thin pool of a thin LV or snapshot; empty otherwise
	SizeBytes int64
	// CreatedAt is the LV creation time (lv_time).  It is the zero time
	// when LVM did not report a parseable value, so age-based decisions
	// can skip such LVs gracefully.
	CreatedAt time.Time
	Tags      []string
}

// IsThin reports whether the LV is a thin LV or a snapshot of one.
func (i LvmLvInfo) IsThin() bool {
	return i.Pool != ""
}

// IsThinPool reports whether the LV is itself a thin pool.
func (i LvmLvInfo) IsThinPool() bool {
	return strings.Contains(i.Role, "thin_pool")
}

// List the logical volumes of a volume group.  LVM's default report hides
// internal LVs (thin pool metadata, outer LVs of raids); they disappear
// together with their parent and must never be handled individually.
func LvmListLVs(vgName string) ([]LvmLvInfo, error) {
	output, err := Lvm(
		"lvs",
		"--devicesfile", vgName,
		vgName,
		"--options", "lv_name,lv_role,pool_lv,lv_size,lv_time,lv_tags",
		"--separator", "|",
		"--noheadings",
		"--nosuffix",
		"--units", "b",
	)
	if err != nil {
		return nil, err
	}

	// stdout only, so stderr warnings cannot produce phantom rows.
	lines := strings.Split(string(output.Stdout), "\n")
	listed := make([]LvmLvInfo, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, "|")
		if len(fields) < 6 {
			return nil, fmt.Errorf("unexpected lvs output line %q", line)
		}
		size, err := strconv.ParseInt(strings.TrimSpace(fields[3]), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("could not parse LV size in %q: %w", line, err)
		}
		info := LvmLvInfo{
			Name:      strings.TrimSpace(fields[0]),
			Role:      strings.TrimSpace(fields[1]),
			Pool:      strings.TrimSpace(fields[2]),
			SizeBytes: size,
		}
		if info.Pool == "-" {
			info.Pool = ""
		}
		// lv_time comes as "YYYY-MM-DD HH:MM:SS +ZZZZ" (verified on a
		// live host); an unparsable time leaves CreatedAt zero, which
		// the orphan predicate treats as "keep".
		if created, err := time.Parse("2006-01-02 15:04:05 -0700", strings.TrimSpace(fields[4])); err == nil {
			info.CreatedAt = created
		}
		for _, tag := range strings.Split(fields[5], ",") {
			if tag = strings.TrimSpace(tag); tag != "" && tag != "-" {
				info.Tags = append(info.Tags, tag)
			}
		}
		listed = append(listed, info)
	}
	return listed, nil
}

// Run a command with nbd-client.
func nbdClient(args ...string) (Output, error) {
	log := log.FromContext(context.Background())
	log.Info("nbd-client command", "args", args)
	// nbd-client lives in our container, so sharing --mount (part
	// of --all) would cause ENOENT (if the host has not installed
	// nbd) or other problems (if the host version lacks -i). But
	// netlink sockets may cause EACCES if we don't share --net.
	// The timeout wrapper sits INSIDE the --net nsenter invocation
	// (like every host command) so a hung connect/disconnect is
	// killed for real, not just orphaned alongside nsenter.
	inner, bounded := applyHostTimeout(append([]string{"nbd-client"}, args...), resolveTimeout(0))
	return run(context.Background(), hostArgv([]string{"--net"}, inner), bounded)
}

var (
	nbdClientURIPattern       = regexp.MustCompile(`nbd://([^/]*)/(\S*)`)
	nbdClientConnectedPattern = regexp.MustCompile(`Connected /dev/(\S*)`)
)

// Connect to the NBD server at uri, and return the nbdX device that was
// allocated. For safety, /sys/block/nbdX/backend will contain uri.
func NBDClientConnect(uri string) (string, error) {
	// nbd-client doesn't take URIs, so we have to break up the input
	matches := nbdClientURIPattern.FindStringSubmatch(uri)
	if matches == nil {
		return "", k8serror.NewBadRequest("could not parse NBD URI")
	}

	output, err := nbdClient("--identifier", uri, "--connections", "8", "--name", matches[2], matches[1])
	if err != nil {
		return "", err
	}

	match := nbdClientConnectedPattern.FindSubmatch(output.Combined)
	if match == nil {
		log := log.FromContext(context.Background())
		log.Info("nbd-client output", "output", output.Combined)
		return "", k8serror.NewBadRequest("could not parse NBD device from nbd-client")
	}

	return string(match[1]), nil
}

// Return the backend uri associated with the NBD client device, or the
// empty string if it does not appear to be a kubusan nbd client.
func NBDClientBackend(device string) (string, error) {
	output, err := RunOnHost("cat", "/sys/block/"+device+"/backend")
	if err != nil {
		return "", err
	}

	return strings.TrimSuffix(string(output.Stdout), "\n"), nil
}

// Disconnect the NBD client device, if it is still associated with the
// given backend uri (if the device is already disconnected or is associated
// with a different uri, this command is a safe no-op).
func NBDClientDisconnect(uri, device string) error {
	// By itself, this function has a TOCTTOU race. But as long as
	// the caller uses a mutex around this function, we know that
	// no other kubusan thread can win the race between our
	// backend check and the actual disconnect call.
	if backend, err := NBDClientBackend(device); err != nil || backend != uri {
		return err
	}
	// TODO: Once the kernel and nbd-client support it, we should pass
	// --identifier uri to the disconnect call for even more safety.
	// See upstream project issue #88.
	_, err := nbdClient("--disconnect", "/dev/"+device)
	return err
}

// NBDClientReachable probes the NBD transport behind a client device with a
// single direct 4 KiB read (issue #86).  The sysfs attributes of an nbd
// device (backend identifier, pid) SURVIVE a dead socket: the kernel keeps
// the device configured while anything (our dm stack) references it, so
// reading the identifier says "connected" even when every data connection
// to the export has been torn down.  Reading through the device is the only
// reality check for "the export is still reachable over this connection".
// Returns:
//   - true, nil  - the read succeeded: the transport is alive;
//   - false, nil - the read failed with EIO: the connection is dead and I/O
//     against it errors immediately;
//   - false, err - inconclusive (device unopenable, transport HUNG so the
//     probe timed out, ...): callers must keep treating the connection as
//     alive and let other signals decide.
func NBDClientReachable(device string) (bool, error) {
	const probeSeconds = 5
	// The outer context deadline is generous: the host-side `timeout`
	// wrapper fires first, so even a dd stuck in uninterruptible D state
	// against a hung transport is SIGILL-killed inside the host without
	// this process having to wait for it.  Because the command already
	// starts with `timeout`, RunOnHostContext treats it as caller-
	// managed and adds no second wrapper (no premature kill).
	ctx, cancel := context.WithTimeout(context.Background(), (2*probeSeconds+5)*time.Second)
	defer cancel()
	output, err := RunOnHostContext(ctx, "timeout", "-s", "KILL", strconv.Itoa(probeSeconds),
		"dd", "if=/dev/"+device, "of=/dev/null", "bs=4k", "count=1", "iflag=direct")
	if err == nil {
		return true, nil
	}
	if strings.Contains(string(output.Combined), "Input/output error") {
		return false, nil
	}
	return false, err
}
