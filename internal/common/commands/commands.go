// SPDX-License-Identifier: Apache-2.0

package commands

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	k8serror "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"golang.org/x/sys/unix"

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
// caller deadline.  Reconcilers can branch on it with
// errors.Is(err, ErrTimedOut) to requeue with a clear message instead of
// treating the kill like any other command failure.
var ErrTimedOut = errors.New("command timed out")

// ErrSuspectedLvmWedge marks the error of an ENDANGERED LVM command
// (see endangeredLvmArgv) whose host-side timeout had to escalate from
// SIGTERM to SIGKILL.  This is the exact shape that killed node LVM in
// the v0.21.0-rc2 acceptance (issue #354): an lvm scan/activation
// blocked in AIO against the circular migration dm/loop stack, then
// killed mid-I/O - the dying task never left the kernel (stack
// exit_aio), so it holds its open fds and the WRITE lock on
// /run/lock/lvm/P_global forever and every later lvm command on the
// node hangs in locks_lock_inode_wait.
//
// Honesty about what NOBODY can do from here: a D-state task cannot be
// killed by any signal, from any process, up to and including PID 1 -
// the kernel requeues the pending death until the blocked I/O
// completes.  The only levers that ever released such a task in the
// lab were releasing its carrier: losetup -d of the circular loop plus
// a dmsetup suspend --noflush / error-table reload of the dm target,
// after which the task left D immediately (issue #354 dossier).  A
// SIGKILLed lvm is therefore NOT a dead process to reap but a live
// hostage of the device stack, and this error is the signal to surface
// that (node-level event, see internal/manager/node/lvmwedge.go)
// instead of dying in silence: an admin who can clear the carrier
// clears the wedge; nobody who can only send signals can.
//
// The error always chains through ErrTimedOut as well, so existing
// timeout branches (the issue #350 takeover handling in the lockspace
// starter) keep working.
var ErrSuspectedLvmWedge = errors.New("suspected-P_global: lvm command killed by SIGKILL mid-scan, may be wedged in D holding the global LVM lock")

// LvmWedgeAlert describes one ErrSuspectedLvmWedge event for whoever
// can surface it (the node controller records a Warning event on a
// driver object of the affected VG; components without API access get
// the Error log line from notifyLvmWedge alone).
type LvmWedgeAlert struct {
	// Command is the killed lvm invocation, one display line, WITHOUT
	// the injected --config block (it is constant noise).
	Command string
	// Args is the lvm argv (verb + arguments, also without --config);
	// the --devicesfile value in it identifies the affected VG.
	Args []string
}

const (
	// timeoutCommand is the coreutils timeout binary injected directly in
	// front of the real command, INSIDE any nsenter invocation.
	timeoutCommand = "timeout"

	// A host-side `timeout` signals bound expiry in one of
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

	// lvmKillGrace is the second window of the TERM-first wrapper the
	// driver puts around ENDANGERED lvm commands (see endangeredLvmArgv
	// and ErrSuspectedLvmWedge): coreutils `timeout -s TERM -k
	// <lvmKillGrace> <secs>` sends SIGTERM at <secs> and SIGKILL only
	// if the command is still running <lvmKillGrace> later.
	//
	// Why TERM first at all: the issue #354 evidence shows a SIGKILL
	// landing on an in-flight AIO read is what turns a merely slow lvm
	// into an unkillable D-state holder of /run/lock/lvm/P_global.
	// SIGTERM gives the process a user-space chance - lvm between two
	// I/Os dies cleanly and releases everything; lvm genuinely stuck in
	// the kernel takes the grace to prove nothing moves.  The
	// escalation cannot rescue that process either (see
	// ErrSuspectedLvmWedge: a D-state task is beyond every signal up to
	// PID 1; the only lever is releasing the carrier device stack from
	// under it, elsewhere) - what the escalation DOES accomplish is
	// the exit shape that lets the driver surface the wedge as an event
	// instead of pretending the kill reclaimed anything.  60 s is a
	// deliberately generous window on top of a primary bound that is
	// already orders of magnitude above the healthy worst case; it
	// delays the failure REPORT of a truly stuck command, never the
	// recovery, which only the carrier release can bring about.
	lvmKillGrace = 60 * time.Second

	// waitDelay bounds how long cmd.Wait() blocks on the command's pipes
	// after the process died (or after the context killed it): a surviving
	// grandchild inheriting stdout/stderr could otherwise block Wait
	// forever (the "Run waits on pipes" failure mode).
	waitDelay = 5 * time.Second

	// deadlineMargin is subtracted from a caller context deadline when
	// sizing the host-side wrapper, so the host-side kill fires BEFORE
	// the Go context kill (which can only kill the nsenter wrapper and
	// would orphan the real process on the host).  With the TERM-first
	// lvm wrapper (applyHostTimeout) the escalation can still trail the
	// caller deadline by up to lvmKillGrace: exec.CommandContext kills
	// the local nsenter then, and the host-side timeout keeps ownership
	// of the real process until its grace ends.  That ordering is
	// accepted deliberately - the alternative (context kills the
	// wrapper early) is what orphaned lvm runs on the host.
	deadlineMargin = time.Second
)

// endangeredLvmVerbs are the LVM verbs that ACTIVATE, CREATE, REMOVE or
// SCAN block devices - the classes observed entering the circular
// loop/snapshot stack of a migration teardown and being SIGKILLed into
// D there (issue #354: `lvchange --activate ey` during the handoff,
// `vgchange --lock-start` on the following retries; the rc1 blocker of
// the same signature family was `vgimportdevices`).  Read-only reports
// (lvs/vgs/pvs) and everything else keep the plain SIGKILL bound.
var endangeredLvmVerbs = []string{
	"lvchange", "vgchange", "lvcreate", "lvremove", "lvconvert",
	"vgimportdevices", "vgexportdevices",
	"lvscan", "vgscan", "pvscan", "scan",
}

// endangeredLvmArgv reports whether argv invokes one of the
// endangeredLvmVerbs through the host's lvm binary.
func endangeredLvmArgv(argv []string) bool {
	return len(argv) >= 2 && argv[0] == lvmBinary && slices.Contains(endangeredLvmVerbs, argv[1])
}

// timeoutBound describes the host-side wrapper applyHostTimeout put (or
// did not put) around a command, so run() can classify its death.
type timeoutBound struct {
	// bounded says a `timeout` wrapper guards the real command (we
	// injected one, or the caller brought their own).
	bounded bool
	// termFirst is true for the `-s TERM -k <lvmKillGrace>` shape:
	// SIGTERM is the primary bound, and a SIGKILL death means the
	// wrapper escalated past the grace - the ErrSuspectedLvmWedge
	// shape.
	termFirst bool
}

// applyHostTimeout puts the bounded-execution `timeout` wrapper
// directly in front of command, INSIDE whatever namespace wrapper
// (nsenter) the caller adds: nsenter forks into the host namespaces, so
// killing nsenter from the container leaves the real command running
// there.  timeout runs with the target namespaces already joined and
// kills the real process at the right place.
//
// Endangered lvm commands (endangeredLvmArgv) get the TERM-first shape
// `-s TERM -k <lvmKillGrace> <secs>` instead of plain `-s KILL <secs>`:
// SIGKILLing a scan that is mid-AIO on a blocked device stack is the
// documented wedge trigger (issue #354, see ErrSuspectedLvmWedge), so
// such a command first gets a termination request it can honor between
// I/Os, and SIGKILL remains only the escalation after the grace.
//
// A non-positive timeout leaves the command unchanged (unbounded).  A
// command that already starts with `timeout` is caller-managed (the
// bounded NBD probe) and is never double-wrapped; it still counts as
// bounded so its exit codes classify.  Sub-second bounds round up to
// whole seconds (minimum 1).
func applyHostTimeout(command []string, timeout time.Duration) (argv []string, bound timeoutBound) {
	if len(command) > 0 && command[0] == timeoutCommand {
		return command, timeoutBound{bounded: true}
	}
	if timeout <= 0 {
		return command, timeoutBound{}
	}
	secs := int64((timeout + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	if endangeredLvmArgv(command) {
		return append(
			[]string{
				timeoutCommand, "-s", "TERM",
				"-k", strconv.FormatInt(int64(lvmKillGrace/time.Second), 10),
				strconv.FormatInt(secs, 10),
			},
			command...,
		), timeoutBound{bounded: true, termFirst: true}
	}
	return append(
		[]string{timeoutCommand, "-s", "KILL", strconv.FormatInt(secs, 10)},
		command...,
	), timeoutBound{bounded: true}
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

// run executes argv and maps the result onto Output.  bound describes
// the `timeout` wrapper guarding the real command (we injected one, or
// the caller brought their own), so its kill exit codes classify as
// ErrTimedOut.  For the TERM-first lvm wrapper (bound.termFirst) a
// death by the SIGKILL escalation additionally marks the
// ErrSuspectedLvmWedge shape and notifies the wedge observer (issue
// #354, see ErrSuspectedLvmWedge for what that does and does not mean).
// An exceeded caller deadline classifies even without a wrapper (the
// context kill then at least reaped the local process).
//
// If the command exits with a non-zero status, an error is returned alongside the output.
func run(ctx context.Context, argv []string, bound timeoutBound) (Output, error) {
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
		if bound.bounded && timedOutStatus(e, bound) {
			err = fmt.Errorf("%w (killed by the host-side timeout wrapper): %s", ErrTimedOut, err)
		}
		if bound.termFirst && killDeath(e) {
			// The TERM-first wrapper escalated to SIGKILL.  On an
			// endangered lvm verb this is the issue #354 shape: the
			// command may now sit in D holding /run/lock/lvm/P_global,
			// and NOTHING in this process will ever reap it - only
			// releasing its carrier stack (losetup -d + dm error
			// table) makes it leave D.  Say so, loudly, and hand the
			// alert to whoever can put it on the cluster's record.
			notifyLvmWedge(argv)
			err = fmt.Errorf("%w (this command's death is chained below): %w", ErrSuspectedLvmWedge, err)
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
// A TERM-first wrapper adds the reflected-SIGTERM death to them.
func timedOutStatus(e *exec.ExitError, bound timeoutBound) bool {
	if code := e.ExitCode(); code == timeoutKillExitCode || code == timeoutStatusExitCode {
		return true
	}
	if status, ok := e.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		if status.Signal() == syscall.SIGKILL {
			return true
		}
		return bound.termFirst && status.Signal() == syscall.SIGTERM
	}
	return false
}

// killDeath reports whether an ExitError reflects death by SIGKILL -
// either the raw reflected signal or the 137 spelling (see
// timeoutKillExitCode).  For a TERM-first wrapper that is the
// escalation past the grace, i.e. the wedge shape; for a plain
// `-s KILL` wrapper it is simply the bound firing.
func killDeath(e *exec.ExitError) bool {
	if e.ExitCode() == timeoutKillExitCode {
		return true
	}
	if status, ok := e.Sys().(syscall.WaitStatus); ok {
		return status.Signaled() && status.Signal() == syscall.SIGKILL
	}
	return false
}

// lvmWedgeObserver is the optional bridge the node controller manager
// installs (see internal/manager/node/lvmwedge.go) so a KILL escalation
// becomes a Warning event next to the affected VG; components without
// API access (the lvmlockd sidecar's lease keeper) rely on the Error
// log line notifyLvmWedge always writes.
var (
	lvmWedgeObserverMu sync.Mutex
	lvmWedgeObserver   func(LvmWedgeAlert)
)

// SetLvmWedgeObserver registers (nil clears) the wedge observer.  It is
// called synchronously from the goroutine whose command was killed;
// implementations must not block on the API (queue and go).
func SetLvmWedgeObserver(observer func(LvmWedgeAlert)) {
	lvmWedgeObserverMu.Lock()
	defer lvmWedgeObserverMu.Unlock()
	lvmWedgeObserver = observer
}

// notifyLvmWedge logs the KILL-escalation as the suspected-P_global
// event and hands it to the observer, if any.
func notifyLvmWedge(argv []string) {
	verb := ""
	if len(argv) > 1 {
		verb = argv[1]
	}
	// The injected --config block is a constant; drop it from the
	// display/Args so events and logs stay readable.
	var args []string
	for i := 0; i < len(argv); i++ {
		if argv[i] == "--config" {
			i++
			continue
		}
		args = append(args, argv[i])
	}
	alert := LvmWedgeAlert{
		Command: excerptOneLine([]byte(strings.Join(args, " "))),
		Args:    args,
	}
	log := log.FromContext(context.Background())
	log.Error(ErrSuspectedLvmWedge,
		"an endangered LVM command was SIGKILLed after its SIGTERM grace; it may now be stuck in D holding /run/lock/lvm/P_global (issue #354). The wedge clears only when its carrier stack is released (losetup -d of any loop backed by a kubusan dm device, dmsetup suspend --noflush + error-table on the dm target); no signal from here can reap it",
		"verb", verb, "command", alert.Command)

	lvmWedgeObserverMu.Lock()
	observer := lvmWedgeObserver
	lvmWedgeObserverMu.Unlock()
	if observer != nil {
		observer(alert)
	}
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
// lvmBinary is the host's lvm verb every injected command runs
// through (commands.WithLvmConfig recognises it as the argv[0] that
// needs the --config injection).
const lvmBinary = "lvm"

func Lvm(args ...string) (Output, error) {
	return lvmWithTimeout(0, args...)
}

// lvmWithTimeout is Lvm() with a per-call host-side bound: timeout > 0
// overrides the driver-wide default, timeout == 0 uses it (see
// RunOnHostWithTimeout).  The command-shape injection is exactly Lvm()'s.
func lvmWithTimeout(timeout time.Duration, args ...string) (Output, error) {
	log := log.FromContext(context.Background())
	log.Info("LVM command", "args", args)
	// Use the host's lvm, with the driver's config injected right after
	// the verb.
	return RunOnHostWithTimeout(timeout, WithLvmConfig(append([]string{lvmBinary}, args...)...)...)
}

// lockStartWindow is the dedicated host-side window for vgchange
// --lock-start, in place of the driver-wide default (300 s): a lockspace
// TAKEOVER - reclaiming the leases a dead node held - legitimately blocks
// for up to ~3 minutes, as lvm2's own progress message documents
// ("Starting locking. Waiting for sanlock may take a few seconds to 3
// min", printed by the lock-start path; verified verbatim in the
// v0.21.0-rc1 lab node logs).  The default bound proved fatal exactly
// when it mattered: on the contaminated lab host the kill landed while
// sanlock was still waiting out the dead owner's leases, and a SIGKILLed
// vgchange makes sanlock discard that in-progress acquisition - every
// retry restarted the expiry wait from zero, so no attempt ever completed
// and the retry loop livelocked for > 30 minutes (issue #350; a manual
// vgchange with > 90 s of tolerance healed the node immediately).
// 6 minutes = double the documented takeover maximum, leaving equal
// headroom for the host-side scan and lockd-queue delays that push the
// takeover's start late on such a host, while still bounding the call so
// a genuinely broken host converges to errors and events instead of
// hanging unbounded.
const lockStartWindow = 6 * time.Minute

// LvmUnscoped runs an LVM command that must see devices OUTSIDE the
// host's active devices file - the wizard's pre-pvcreate PV check on a
// raw LUN (config.LvmLockdConfigUnscoped explains why the plain Lvm()
// scoping makes such a device invisible, issue #265).  Everything else
// about the injection matches Lvm().
func LvmUnscoped(args ...string) (Output, error) {
	log := log.FromContext(context.Background())
	log.Info("LVM command (unscoped)", "args", args)
	return RunOnHost(WithUnscopedLvmConfig(append([]string{lvmBinary}, args...)...)...)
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
	return injectLvmConfig(argv, config.LvmLockdConfig)
}

// WithUnscopedLvmConfig injects config.LvmLockdConfigUnscoped (the
// LvmLockdConfig settings plus devices/use_devicesfile = 0) in exactly
// the shape WithLvmConfig uses - for the one class of queries that
// must see devices no devices file lists yet (see
// config.LvmLockdConfigUnscoped and LvmUnscoped).
func WithUnscopedLvmConfig(argv ...string) []string {
	return injectLvmConfig(argv, config.LvmLockdConfigUnscoped)
}

func injectLvmConfig(argv []string, cfg string) []string {
	if len(argv) < 2 || argv[0] != lvmBinary {
		return argv
	}
	out := make([]string, 0, len(argv)+2)
	out = append(out, argv[0], argv[1])
	out = append(out, "--config", cfg)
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
//
// The call runs with the takeover-sized lockStartWindow instead of the
// driver-wide default: the wait IS the work when leases must be taken
// over, and cutting it short re-drops the takeover on the floor
// (issue #350, see the constant).
func LvmLockStart(vgName string) (Output, error) {
	output, err := lvmWithTimeout(lockStartWindow,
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

// ---- Pre-activation validation of thin pool metadata (issue #165) ----
//
// The driver's LVM settings (config.LvmLockdConfig) skip metadata
// validation for speed, so NO activation path of LVM itself notices a
// damaged dm-thin superblock - and that damage is invisible to lv_attr:
// a pool whose superblock was torn by an interrupted metadata commit
// reports clean attributes (only the needs-check "C" shows up there),
// and activating it makes the kernel format a fresh empty metadata set
// over the old one (pool TransId 1, every thin mapping gone, the tdata
// payload still physically present - issue #165).  Three candidate
// pre-activation mechanisms were probed on the lab3 stack (LVM 2.03.38,
// kernel 6.19):
//
//   - the dm thin-pool "no_formatting" table feature: the kernel parses
//     it ("<block size> <low water> <transaction id> no_formatting"
//     loads), but it formatted a torn metadata device anyway, and LVM
//     never emits the argument on activation (no lvm.conf knob injects
//     it).  Not usable from a driver that activates through lvchange.
//   - a constant superblock-magic check: the dm-thin superblock does NOT
//     carry a fixed magic (its first word differs per pool - freshly
//     created pools showed three different values), so there is no
//     cheap universal positive test; the all-zero negative case stays
//     as the cheap guard below, refined by the observation that LVM
//     creates pools with "--activate n" and the kernel formats on the
//     FIRST activation - a never-activated pool reads entirely zeros
//     and must not be refused for it.
//   - a real thin_check over a byte-identical copy of the metadata LV
//     (implemented): possible with the thin tools shipped in the driver
//     image (/usr/sbin/thin_check), sound for a quiescent pool because
//     only the copy is read, and it catches everything thin_check
//     catches.  It runs WITHOUT --clear-needs-check-flag and WITHOUT
//     --skip-mappings - exactly the validation config.LvmLockdConfig
//     disables on the hot path.
//
// Both guards read only; every refusal they produce is loud.

// ThinPoolMetadataCheck is the verdict of LvmThinPoolMetadataValidate and
// the informational outcome of LvmThinPoolSuperblockGone.
type ThinPoolMetadataCheck int

const (
	// MetadataClean: a full thin_check passed (or the LV is not a thin
	// pool at all - nothing to validate).
	MetadataClean ThinPoolMetadataCheck = iota
	// MetadataActiveHere: the pool is active on this node.  Its metadata
	// was validated (or not) by whatever activated it last, and checking
	// a live metadata region is unsound - thin_check itself refuses busy
	// metadata devices for the same reason.
	MetadataActiveHere
	// MetadataUnchecked: a verdict is impossible here (non-linear
	// metadata layout, oversized metadata LV, or no thin_check binary).
	// Activation proceeds with the reason logged - an honest gap, not a
	// silent pass: the zero-superblock guard still ran.
	MetadataUnchecked
	// MetadataZeroSuperblock: the superblock block of the metadata
	// region is all zeros while the rest of the metadata LV is written
	// - a formatted pool whose superblock was torn or zeroed.
	MetadataZeroSuperblock
	// MetadataFreshPool: the ENTIRE metadata LV reads all zeros.  LVM
	// creates pools with "--activate n" and leaves the dm-thin
	// formatting to the kernel's first activation, so an untouched
	// pool's metadata is legitimately zero: it has nothing to lose and
	// must proceed (only a written-then-torn superblock is damage).
	MetadataFreshPool
	// MetadataNeedsCheck: thin_check reports the needs-check flag.  The
	// lv_attr gate normally catches this first; same refusal either way.
	MetadataNeedsCheck
	// MetadataDamaged: thin_check rejects the metadata image.
	MetadataDamaged
)

// maxThinCheckImage bounds the deep check: metadata LVs above this size
// are reported MetadataUnchecked rather than copied and checked in full.
const maxThinCheckImage = 8 << 30

// hostRootPrefix maps a host device path into this (privileged,
// hostPID) container's mount namespace - the same /proc/1/root view
// PathExistsOnHost uses.  Unprivileged unit tests override it to "".
var hostRootPrefix = "/proc/1/root"

// lookPathCommand resolves the thin_check binary of the driver image;
// a var so unit tests can observe the no-tools fallback.
var lookPathCommand = exec.LookPath

// metaRegion is a byte range on a host PV that forms part of a thin
// pool's metadata LV, in metadata-LV order.
type metaRegion struct {
	pvName string
	// offset is bytes from the start of the PV device.
	offset int64
	// length is the size of the range in bytes.
	length int64
}

// LvmThinPoolMetadataValidate reads a thin pool's metadata off the raw
// PV extents (works while the pool is inactive, when no dev node
// exists) and answers whether it may be activated.  Order matters: the
// 4 KiB zero-guard costs one read and already catches the torn/zeroed
// superblock shape; the full thin_check copy runs only for pools that
// pass it.  The error return is reserved for infrastructure failures
// (unreadable reports, unreadable PV); a damaged pool is a verdict, not
// an error.
//
// Soundness: the copy is only consistent while nobody writes the
// region.  Pools active on this node are skipped (MetadataActiveHere);
// pools active on another node can only race a takeover this node is
// not entitled to run (the foreign-claim gate keeps the controller
// away), and the worst outcome of such a torn copy is a refusal that
// the paced retry re-evaluates once the pool is genuinely quiescent -
// a false alarm is safe here, the reverse is not.
func LvmThinPoolMetadataValidate(vgName, lvName string) (ThinPoolMetadataCheck, string, error) {
	attr, active, tmeta, found, err := lvmThinPoolMetaRow(vgName, lvName)
	if err != nil {
		return MetadataUnchecked, "", err
	}
	if !found || attr[0] != 't' {
		return MetadataClean, "", nil
	}
	if active {
		return MetadataActiveHere, "pool is active on this node", nil
	}
	if tmeta == "" {
		return MetadataUnchecked, "pool reports no metadata LV", nil
	}
	regions, total, skip, err := lvmTmetaRegions(vgName, tmeta)
	if err != nil {
		return MetadataUnchecked, "", err
	}
	if skip != "" {
		return MetadataUnchecked, skip, nil
	}
	zero, err := thinMetaStartsZero(regions)
	if err != nil {
		return MetadataUnchecked, "", err
	}
	if zero {
		// A never-activated pool reads entirely zeros (LVM created it
		// with "--activate n" and the kernel formats on first
		// activation): that pool has no mappings to lose and must
		// proceed.  Only a zero superblock ABOVE written metadata is
		// the torn-superblock damage.  The scan stops at the first
		// non-zero byte, and beyond the copy bound the question
		// degrades to Unchecked rather than an unbounded read.
		if total > maxThinCheckImage {
			return MetadataUnchecked, "the superblock reads zeros and the metadata LV is larger than the copy bound: a fresh pool cannot be told from a torn superblock", nil
		}
		written, err := thinMetaHasWrittenBytes(regions)
		if err != nil {
			return MetadataUnchecked, "", err
		}
		if !written {
			return MetadataFreshPool, "the metadata LV is entirely zeros: the pool was never activated and the kernel formats it on this activation", nil
		}
		return MetadataZeroSuperblock, "the metadata superblock block reads all zeros while the metadata beyond it is written", nil
	}
	if total > maxThinCheckImage {
		return MetadataUnchecked, fmt.Sprintf("metadata LV is larger than %d bytes: full thin_check skipped", maxThinCheckImage), nil
	}
	thinCheck, err := lookPathCommand("thin_check")
	if err != nil {
		return MetadataUnchecked, "thin_check is not available in this image: only the zero-superblock guard ran", nil
	}
	image, err := os.CreateTemp("", "kubusan-thinmeta-")
	if err != nil {
		return MetadataUnchecked, "", err
	}
	defer func() { _ = os.Remove(image.Name()) }()
	if err := writeThinMetaImage(regions, image); err != nil {
		_ = image.Close()
		return MetadataUnchecked, "", err
	}
	if err := image.Close(); err != nil {
		return MetadataUnchecked, "", err
	}
	output, err := RunInContainer(thinCheck, image.Name())
	if err == nil {
		return MetadataClean, "", nil
	}
	check, detail := classifyThinCheckOutput(output)
	return check, detail, nil
}

// LvmThinPoolSuperblockGone is the lease keeper's cheap guard: it answers
// whether the metadata superblock of a thin pool active on this node
// reads all zeros (a pool whose superblock is gone must never receive a
// fresh "--activate ey" reload should it have lost its activation
// between the listing and the re-lock).  Unlike
// LvmThinPoolMetadataValidate it runs against active pools too, because
// the read is a single 4 KiB pread and an active pool's superblock is
// never legitimately all zeros mid-commit.  The full thin_check stays
// on the controller's activation path: reading a live metadata region
// whole is unsound.
func LvmThinPoolSuperblockGone(vgName, lvName string) (bool, string, error) {
	attr, _, tmeta, found, err := lvmThinPoolMetaRow(vgName, lvName)
	if err != nil {
		return false, "", err
	}
	if !found || attr[0] != 't' || tmeta == "" {
		return false, "", nil
	}
	regions, _, skip, err := lvmTmetaRegions(vgName, tmeta)
	if err != nil {
		return false, "", err
	}
	if skip != "" {
		return false, skip, nil
	}
	zero, err := thinMetaStartsZero(regions)
	if err != nil {
		return false, "", err
	}
	if zero {
		return true, "the metadata superblock block reads all zeros", nil
	}
	return false, "", nil
}

// lvmThinPoolMetaRow reads the three fields the guards need from one
// lvs pass: lv_attr (type, needs-check), lv_active and metadata_lv.
// With "--separator ," LVM keeps empty fields as empty columns
// (verified on 2.03.38: an inactive pool reports "twi---tz--,,[p_tmeta]"),
// and the metadata LV of an internal pool is bracketed.
func lvmThinPoolMetaRow(vgName, lvName string) (attr string, active bool, tmeta string, found bool, err error) {
	output, err := Lvm(
		"lvs",
		"--devicesfile", vgName,
		"--noheadings",
		"--separator", ",",
		"--options", "lv_attr,lv_active,metadata_lv",
		vgName+"/"+lvName,
	)
	if err != nil {
		return "", false, "", false, err
	}
	attr, active, tmeta, found = parsePoolMetaReport(output.Stdout)
	return attr, active, tmeta, found, nil
}

// parsePoolMetaReport is the table reader of lvmThinPoolMetaRow: the
// first well-formed row wins.  Advisory lines LVM mixes into stdout
// ("Reading VG ... without a lock") never match the three-column shape
// with a nine- or ten-character attr.
func parsePoolMetaReport(stdout []byte) (attr string, active bool, tmeta string, found bool) {
	for _, line := range strings.Split(string(stdout), "\n") {
		fields := strings.Split(strings.TrimSpace(line), ",")
		if len(fields) != 3 {
			continue
		}
		if len(fields[0]) != 9 && len(fields[0]) != 10 {
			continue
		}
		return fields[0], fields[1] == "active", strings.Trim(fields[2], "[]"), true
	}
	return "", false, "", false
}

// lvmTmetaRegions maps a metadata LV to byte ranges on the underlying
// PVs: segment layout (only linear segments are copyable statically),
// the VG's extent size and the PVs' data-start offsets.  The skip
// return explains why no verdict is possible (non-linear layout);
// malformed reports and command failures are errors.
func lvmTmetaRegions(vgName, tmetaName string) ([]metaRegion, int64, string, error) {
	segments, err := Lvm(
		"lvs", "-a",
		"--segments",
		"--devicesfile", vgName,
		"--noheadings",
		"--nosuffix",
		"--units", "b",
		"--separator", ",",
		"--options", "segtype,devices,seg_size",
		vgName+"/"+tmetaName,
	)
	if err != nil {
		return nil, 0, "", err
	}
	extent, err := Lvm(
		"vgs",
		"--devicesfile", vgName,
		"--noheadings",
		"--nosuffix",
		"--units", "b",
		"--options", "vg_extent_size",
		vgName,
	)
	if err != nil {
		return nil, 0, "", err
	}
	pvs, err := Lvm(
		"pvs",
		"--devicesfile", vgName,
		"--noheadings",
		"--nosuffix",
		"--units", "b",
		"--separator", ",",
		"--options", "pv_name,pe_start",
		// No VG positional: pvs selects PVs, not VGs ("pvs vg" is
		// "Cannot use vg: device not found" on LVM 2.03); the
		// per-VG devices file already confines the report.
	)
	if err != nil {
		return nil, 0, "", err
	}
	return parseTmetaLayout(segments.Stdout, extent.Stdout, pvs.Stdout)
}

// parseTmetaLayout is the pure reader of lvmTmetaRegions.  A metadata
// LV row looks like "linear,/dev/loop0(407),4194304" - one row per
// linear segment: the devices field names the PV and the segment's
// FIRST PE, and seg_size (bytes, --nosuffix --units b) is the segment's
// true length.  The length must come from seg_size, never from a PE
// range in the devices field: LVM 2.03.33-RHEL9 lists only the first PE
// even for a multi-extent segment, and deriving the length from the
// missing range truncated the image to one extent - thin_check then
// refused the healthy metadata with a mapping-tree read error past the
// image end and the pool could never activate again (issue #224).
// LVM pads rows with leading blanks.
func parseTmetaLayout(segments, extentSize, pvStarts []byte) ([]metaRegion, int64, string, error) {
	extent, err := parseReportBytes(extentSize)
	if err != nil {
		return nil, 0, "", fmt.Errorf("could not read the VG extent size: %w", err)
	}
	if extent <= 0 {
		return nil, 0, "", fmt.Errorf("VG extent size reads %d", extent)
	}
	starts := map[string]int64{}
	for _, line := range strings.Split(string(pvStarts), "\n") {
		fields := strings.Split(strings.TrimSpace(line), ",")
		if len(fields) != 2 {
			continue
		}
		start, err := parseReportBytes([]byte(fields[1]))
		if err != nil {
			continue
		}
		starts[fields[0]] = start
	}
	segRows := strings.Split(string(segments), "\n")
	regions := make([]metaRegion, 0, len(segRows))
	var total int64
	for _, line := range segRows {
		fields := strings.Split(strings.TrimSpace(line), ",")
		if len(fields) != 3 {
			continue
		}
		if fields[0] != "linear" {
			return nil, 0, fmt.Sprintf("metadata LV has %s segments: no static metadata image can be built", fields[0]), nil
		}
		length, err := parseReportBytes([]byte(fields[2]))
		if err != nil || length <= 0 {
			return nil, 0, "", fmt.Errorf("could not read the byte size of metadata segment %q", line)
		}
		devs := strings.Fields(fields[1])
		if len(devs) != 1 {
			return nil, 0, "metadata LV segment spans several devices: no static metadata image can be built", nil
		}
		m := metaDevicesPattern.FindStringSubmatch(devs[0])
		if m == nil {
			return nil, 0, "", fmt.Errorf("could not parse metadata segment device %q", devs[0])
		}
		peStart, err := strconv.ParseInt(m[2], 10, 64)
		if err != nil {
			return nil, 0, "", fmt.Errorf("could not parse PE range of %q: %w", devs[0], err)
		}
		start, known := starts[m[1]]
		if !known {
			return nil, 0, "", fmt.Errorf("metadata segment device %q is not a PV with a readable pe_start", m[1])
		}
		regions = append(regions, metaRegion{pvName: m[1], offset: start + peStart*extent, length: length})
		total += length
	}
	if len(regions) == 0 {
		return nil, 0, "metadata LV reports no segments", nil
	}
	return regions, total, "", nil
}

// metaDevicesPattern matches the lvs "devices" spelling
// "/dev/sdb1(0-3)" where a range is shown and, on the LVM builds that
// show only a segment's first PE (2.03.33-RHEL9), "/dev/sdb1(4)".  The
// start PE is the only number the parser uses; the length comes from
// seg_size (see parseTmetaLayout and issue #224).
var metaDevicesPattern = regexp.MustCompile(`^(.+)\((\d+)(?:-(\d+))?\)$`)

// parseReportBytes reads an "--nosuffix --units b" report number; LVM
// may append fractional digits ("1048576.00").
func parseReportBytes(field []byte) (int64, error) {
	trimmed := strings.TrimSpace(string(field))
	if i := strings.IndexByte(trimmed, '.'); i >= 0 {
		trimmed = trimmed[:i]
	}
	return strconv.ParseInt(trimmed, 10, 64)
}

// hostDevicePath maps a host PV path into this (privileged, hostPID)
// container's /proc/1/root view.  The path may be a symlink chain
// (by-id, by-uuid) whose targets are host-absolute, so the stat
// resolves them in the host view and the device is reopened through
// the host's /dev/block nodes - the one location whose major:minor
// naming cannot escape it.
func hostDevicePath(pvName string) (string, error) {
	full := hostRootPrefix + pvName
	info, err := os.Stat(full)
	if err != nil {
		return "", err
	}
	if dev, ok := info.Sys().(*syscall.Stat_t); ok && (info.Mode()&os.ModeDevice) != 0 {
		full = hostRootPrefix + fmt.Sprintf("/dev/block/%d:%d",
			unixMajor(dev.Rdev), unixMinor(dev.Rdev))
	}
	return full, nil
}

// hostBlockReader reads a host PV through /proc/1/root, bypassing the
// raw device's PAGE CACHE where the device allows it.  This matters:
// dm targets submit their writes as bios straight to the underlying
// device, and those never enter the page cache of that block device's
// inode - a buffered reader of the PV can keep seeing the stale (often
// still zero) pages that were cached when the LV was provisioned.
// Every validation read below goes O_DIRECT for exactly that reason;
// the callers read at extent-aligned offsets with extents-sized
// lengths, so the only alignment the reader must add is a page-aligned
// bounce buffer.  Files that reject O_DIRECT (tmpfs, and the plain
// files the unit tests hand in) fall back to buffered reads.
type hostBlockReader struct {
	file   *os.File
	direct bool
}

func openHostBlock(pvName string) (*hostBlockReader, error) {
	full, err := hostDevicePath(pvName)
	if err != nil {
		return nil, err
	}
	// #nosec G304 -- read-only open of a device path the host's LVM
	// reports, inside a privileged driver container by design.
	if f, err := os.OpenFile(full, os.O_RDONLY|syscall.O_DIRECT, 0); err == nil {
		return &hostBlockReader{file: f, direct: true}, nil
	}
	// #nosec G304 -- as above.
	f, err := os.Open(full)
	if err != nil {
		return nil, err
	}
	return &hostBlockReader{file: f}, nil
}

func (r *hostBlockReader) Close() error { return r.file.Close() }

func (r *hostBlockReader) ReadAt(p []byte, off int64) (int, error) {
	if !r.direct {
		return r.file.ReadAt(p, off)
	}
	// The mmap is page-aligned by construction, which satisfies every
	// O_DIRECT buffer alignment (devices are at most 4 KiB aligned).
	buf, err := unix.Mmap(-1, 0, len(p), unix.PROT_READ|unix.PROT_WRITE,
		unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		return 0, err
	}
	defer func() { _ = unix.Munmap(buf) }()
	n, err := r.file.ReadAt(buf, off)
	copy(p, buf[:n])
	return n, err
}

// Linux device numbers (kdev_t) fit in 32 bits by construction: the
// macros below mask every wider bit away.
// #nosec G115 -- masked conversion, cannot overflow
func unixMajor(rdev uint64) uint32 { return uint32(rdev>>8) & 0xfff }

// #nosec G115 -- masked conversion, cannot overflow
func unixMinor(rdev uint64) uint32 { return uint32(rdev&0xff) | uint32((rdev>>12)&0xfff00) }

// thinMetaStartsZero answers whether the first superblock block of the
// metadata image is all zeros - the shape a torn or zeroed dm-thin
// superblock leaves behind (the healthy superblock's first word is not
// a constant magic, so a positive test would be pool-specific; the
// all-zero negative test is universal).
func thinMetaStartsZero(regions []metaRegion) (bool, error) {
	if len(regions) == 0 {
		return false, errors.New("empty metadata image")
	}
	if regions[0].length < 4096 {
		return false, errors.New("metadata LV is smaller than one superblock block")
	}
	file, err := openHostBlock(regions[0].pvName)
	if err != nil {
		return false, err
	}
	defer func() { _ = file.Close() }()
	block := make([]byte, 4096)
	if _, err := file.ReadAt(block, regions[0].offset); err != nil {
		return false, err
	}
	for _, b := range block {
		if b != 0 {
			return false, nil
		}
	}
	return true, nil
}

// thinMetaHasWrittenBytes answers whether any byte of the metadata
// image is non-zero.  It streams the regions in chunks and returns at
// the first non-zero byte, so a formatted pool costs one chunk read and
// only the (rare) fully-zero question reads the metadata LV whole -
// which its caller has already bounded.
func thinMetaHasWrittenBytes(regions []metaRegion) (bool, error) {
	const chunk = 256 << 10
	buf := make([]byte, chunk)
	for _, region := range regions {
		file, err := openHostBlock(region.pvName)
		if err != nil {
			return false, err
		}
		for done := int64(0); done < region.length; {
			n := int64(len(buf))
			if region.length-done < n {
				n = region.length - done
			}
			if _, err := file.ReadAt(buf[:n], region.offset+done); err != nil {
				_ = file.Close()
				return false, err
			}
			for _, b := range buf[:n] {
				if b != 0 {
					_ = file.Close()
					return true, nil
				}
			}
			done += n
		}
		_ = file.Close()
	}
	return false, nil
}

// writeThinMetaImage concatenates the metadata regions into dst in
// metadata-LV order: the result is a byte-identical image thin_check
// accepts.
func writeThinMetaImage(regions []metaRegion, dst io.Writer) error {
	const chunk = 256 << 10
	buf := make([]byte, chunk)
	for _, region := range regions {
		file, err := openHostBlock(region.pvName)
		if err != nil {
			return err
		}
		var writtenErr error
		for done := int64(0); done < region.length && writtenErr == nil; {
			n := int64(len(buf))
			if region.length-done < n {
				n = region.length - done
			}
			if _, err := file.ReadAt(buf[:n], region.offset+done); err != nil {
				writtenErr = err
				break
			}
			if _, err := dst.Write(buf[:n]); err != nil {
				writtenErr = err
			}
			done += n
		}
		closeErr := file.Close()
		if writtenErr != nil {
			return writtenErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}

// classifyThinCheckOutput maps a thin_check run onto a verdict.  Exit
// codes: 0 clean, 64 and friends "the image is what a check found" -
// so anything non-zero is a refusal; only the wording tells the two
// repair stories apart (needs-check vs damaged).
func classifyThinCheckOutput(output Output) (ThinPoolMetadataCheck, string) {
	lower := strings.ToLower(string(output.Combined))
	needsCheck := strings.Contains(lower, "needs check") ||
		strings.Contains(lower, "needs-check") ||
		strings.Contains(lower, "check is needed")
	if needsCheck {
		return MetadataNeedsCheck, excerptOneLine(output.Combined)
	}
	return MetadataDamaged, excerptOneLine(output.Combined)
}

// excerptOneLine squeezes command output into one quoted-safe log/event
// line of bounded length.
func excerptOneLine(out []byte) string {
	joined := strings.Join(strings.Fields(string(out)), " ")
	const maxExcerptLen = 300
	if len(joined) > maxExcerptLen {
		return joined[:maxExcerptLen] + "..."
	}
	return joined
}

// VgNotFoundText reports whether an LVM answer says a volume group (or
// its per-VG devices file) is DEFINITIVELY absent, as opposed to the
// VG existing while an I/O, device or daemon error makes it unreadable
// right now.  The classification is what lets the lease keeper and the
// setup executor tell a stale per-VG devices file (a ghost VG whose
// metadata a re-used LUN no longer carries - issue #491) from a LUN
// still settling, where "unknown" must stay retryable.  The matched
// spellings are lvm2's own ("Volume group "x" not found", "Devices
// file "x" not found", verified on lvm 2.03.38+); an exec-level "not
// found" (no lvm binary) deliberately does NOT match, since it says
// nothing about the VG.
func VgNotFoundText(s string) bool {
	lower := strings.ToLower(s)
	if !strings.Contains(lower, "not found") && !strings.Contains(lower, "failed to find") {
		return false
	}
	return strings.Contains(lower, "volume group") ||
		strings.Contains(lower, "devices file") ||
		strings.Contains(lower, "devicesfile")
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

// bindingTag is the per-binding ownership tag LvmLvCreateIdempotent
// stamps next to ManagedTag.  Volumes created before ManagedTag existed
// carry only this tag (see ManagedTag's comment), so it counts as second
// proof of KubuSAN ownership - but only when it names THIS very binding;
// another binding's tag proves the opposite.
func bindingTag(binding string) string {
	return config.Domain + "/binding=" + munge(binding)
}

// lvTargetFromArgs extracts the volume group and logical volume a
// lvcreate/lvremove argument list operates on, for the ownership
// verification of issue #307 (KSA-30).
//
// The LV name comes from --name/-n when present (for lvcreate --snapshot
// the trailing vg/lv is the SOURCE, never the new LV); otherwise from a
// positional "vg/lv" path.  The volume group comes from --devicesfile,
// which every LVM command of the driver carries, or from the path's
// prefix as fallback.  ok is false when either half cannot be read: the
// callers must then refuse to guess instead of trusting the name.
func lvTargetFromArgs(args []string) (vgName string, lvName string, ok bool) {
	var pathVg, pathLv string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--devicesfile":
			if i+1 < len(args) {
				vgName = args[i+1]
				i++
			}
			continue
		case strings.HasPrefix(arg, "--devicesfile="):
			vgName = strings.TrimPrefix(arg, "--devicesfile=")
			continue
		case arg == "--name", arg == "-n":
			if i+1 < len(args) {
				lvName = args[i+1]
				i++
			}
			continue
		case strings.HasPrefix(arg, "--name="):
			lvName = strings.TrimPrefix(arg, "--name=")
			continue
		}
		// Positional "vg/lv" path; an LV name never contains a slash.
		if !strings.HasPrefix(arg, "-") && strings.Contains(arg, "/") {
			pathVg, pathLv, _ = strings.Cut(arg, "/")
		}
	}
	if vgName == "" {
		vgName = pathVg
	}
	if lvName == "" {
		lvName = pathLv
	}
	if vgName == "" || lvName == "" {
		return "", "", false
	}
	return vgName, lvName, true
}

// Call lvcreate, and filter out errors if device already exists.
//
// The suppression is gated on an ownership check (issue #307, KSA-30):
// an "already exists" LV is only ours to adopt when its tags prove it.
// Without the check, a third-party LV with a colliding name in a shared
// VG was silently adopted (and on the pool path stamped Available).
func LvmLvCreateIdempotent(binding string, args ...string) (Output, error) {
	prefixArgs := []string{"lvcreate", "--addtag", ManagedTag}
	if binding != "" {
		prefixArgs = append(prefixArgs, "--addtag", bindingTag(binding))
	}
	output, err := Lvm(append(prefixArgs, args...)...)

	if err != nil && strings.Contains(string(output.Combined), "already exists") {
		if verifyErr := verifyExistingLvOwned(binding, args); verifyErr != nil {
			return output, errors.Join(err, verifyErr)
		}
		err = nil // our own LV from an earlier attempt: idempotent success
	}

	return output, err
}

// verifyExistingLvOwned proves that the LV an lvcreate lost to
// "already exists" carries KubuSAN's ownership tags: the managed tag, or
// - for volumes predating it - the binding tag of this very binding.
// Anything else (foreign LV, unreadable tags, unrecognisable target) is
// a hard error: idempotency may only ever absorb our own retries.
func verifyExistingLvOwned(binding string, args []string) error {
	vgName, lvName, ok := lvTargetFromArgs(args)
	if !ok {
		return fmt.Errorf(
			"cannot verify ownership of the LV that lvcreate found existing: target not recognised in arguments %q",
			args)
	}
	tags, err := LvmLvGetTags(vgName, lvName)
	if err != nil {
		return fmt.Errorf(
			"cannot verify ownership of pre-existing volume %s/%s: %w",
			vgName, lvName, err)
	}
	if LvCarriesOwnershipTag(tags, binding) {
		return nil
	}
	return fmt.Errorf(
		"refusing to adopt pre-existing volume %s/%s: it does not carry the %q ownership tag (tags: %s)",
		vgName, lvName, ManagedTag, strings.Join(tags, " "))
}

// LvCarriesOwnershipTag reports whether the tags read from an existing LV
// prove it belongs to the driver's request for this binding: the managed
// tag, or - for volumes predating it - the binding tag of this very
// binding.  This is the adoption rule of issue #307, factored out of
// verifyExistingLvOwned so the LinearLv executor's probe path (issue #304)
// applies exactly the same discipline before trusting an LV it did not
// just create.
func LvCarriesOwnershipTag(tags []string, binding string) bool {
	if slices.Contains(tags, ManagedTag) {
		return true
	}
	return binding != "" && slices.Contains(tags, bindingTag(binding))
}

// generationTagPrefix marks the per-generation ownership tags of issue
// #548. ManagedTag proves an LV is the driver's, but NOT which request
// for the SAME volume name created it - exactly the hole the
// delete/recreate provisioning race needs. A generation tag names the
// UID of the CR generation that created the LV.
var generationTagPrefix = config.Domain + "/gen-"

// LvGenerationTag is the ownership tag stamping an LV as created by a
// specific CR generation (pass the object's UID). Unlike ManagedTag -
// shared by every generation of a name - it fences same-name
// generations: a superseded delete or create pass can prove at command
// time that the on-disk LV is no longer the one its own CR generation
// produced (issue #548).
func LvGenerationTag(generation string) string {
	return generationTagPrefix + munge(generation)
}

// LvCarriesForeignGeneration reports whether the tags read from an LV
// positively prove it belongs to a DIFFERENT KubuSAN generation than
// the given one: any generation tag that is not the caller's. The
// ABSENCE of a generation tag is not proof of a successor - LVs created
// before issue #548 carry none - so callers keep their legacy behaviour
// unless the storage names another generation.
func LvCarriesForeignGeneration(tags []string, generation string) bool {
	own := LvGenerationTag(generation)
	for _, tag := range tags {
		if strings.HasPrefix(tag, generationTagPrefix) && tag != own {
			return true
		}
	}
	return false
}

// Call lvcreate, and filter out errors if device is already removed.
//
// The suppression is gated on a fresh authoritative query (issue #307,
// KSA-30): the lvremove error text alone once reported removal success
// for names we never owned and masked transient failures.
func LvmLvRemoveIdempotent(args ...string) (Output, error) {
	output, err := Lvm(append([]string{"lvremove"}, args...)...)

	// ignore both "failed to find" and "Failed to find"
	if err != nil && strings.Contains(string(output.Combined), "ailed to find") {
		if confirmErr := confirmLvRemoved(args); confirmErr != nil {
			return output, errors.Join(err, confirmErr)
		}
		err = nil // a fresh query confirms the LV is gone: idempotent success
	}

	return output, err
}

// confirmLvRemoved asks the storage a second time - through an lvs tag
// read - whether the LV an lvremove reported as not-found is really
// absent.  "Not found" from the fresh query (both LVM spellings, VG
// gone counts too: the LV cannot outlive its VG) confirms removal; the
// LV still being present, or a query that cannot answer (lockd or
// metadata trouble), is a hard error - we must not guess.
func confirmLvRemoved(args []string) error {
	vgName, lvName, ok := lvTargetFromArgs(args)
	if !ok {
		return fmt.Errorf(
			"cannot confirm removal: target not recognised in lvremove arguments %q",
			args)
	}
	_, err := LvmLvGetTags(vgName, lvName)
	if err == nil {
		return fmt.Errorf(
			"volume %s/%s is still present although lvremove reported it missing",
			vgName, lvName)
	}
	if !strings.Contains(err.Error(), "ailed to find") {
		return fmt.Errorf(
			"cannot confirm removal of %s/%s: %w", vgName, lvName, err)
	}
	return nil
}

// Call lvextend, and filter out errors if device is already sized large enough.
func LvmLvExtendIdempotent(args ...string) (Output, error) {
	output, err := Lvm(append([]string{"lvextend"}, args...)...)

	if err != nil && (strings.Contains(string(output.Combined), "matches existing size") || strings.Contains(string(output.Combined), "not larger than existing size")) {
		err = nil // suppress error for idempotency
	}

	return output, err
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

// LvAdoptGenerationTag stamps this generation's ownership tag onto an
// LV this pass did not create (issue #548 adoption path) and clears
// every FOREIGN generation tag, so at most one generation tag remains:
// the tags stay an unambiguous ownership record for the pre-remove
// fence. Stacking {old,new} would make the remove-side question "whose
// LV is this?" unanswerable - the old generation's late tail must keep
// the LV and the new generation's own deletion must not leak it, which
// only a single authoritative tag guarantees.
//
// The own tag is added BEFORE foreign tags are pruned: a probe racing in
// the middle sees both stamps, which LvCarriesForeignGeneration reads
// as "a newer generation owns this" - fail-safe toward keeping the LV,
// never toward a blind delete. A prune that fails (lockd contention)
// returns the joined error so the pass retries into convergence.
func LvAdoptGenerationTag(vgName string, lvName string, generation string) error {
	tags, err := LvmLvGetTags(vgName, lvName)
	if err != nil {
		return err
	}
	own := LvGenerationTag(generation)
	if err := LvmLvAddTag(vgName, lvName, own); err != nil {
		return err
	}
	var errs []error
	for _, tag := range tags {
		if strings.HasPrefix(tag, generationTagPrefix) && tag != own {
			if err := LvmLvDelTag(vgName, lvName, tag); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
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

// SetBlockReadOnly makes a host block device genuinely read-only at the
// kernel level (BLKROSET via blockdev --setro) and verifies the flag took
// (BLKGETRO via --getro) before returning nil.
//
// It is the node-side mirror of the CSI publish-time enforcement
// (internal/csi/node/publish.go, enforceBlockReadOnly).  The two cannot
// share one implementation -- the CSI plugin runs blockdev through its own
// injected exec.Interface inside its namespaces and reports gRPC status
// errors, while controller code reaches the host through RunOnHost -- so
// both keep their own wording and MUST keep the same semantics: set, then
// verify, and fail when the device is still writable.
//
// Callers must expect to call this more than once per device lifetime: a
// device-mapper table reload re-derives the read-only state from the table
// and therefore CLEARS a flag set here (issue #300).  Anything that loads a
// new table onto a live device (the node volume controller's size
// convergence, an activation hand-off) re-enforces afterwards with this
// function.
func SetBlockReadOnly(devicePath string) error {
	if output, err := RunOnHost("blockdev", "--setro", devicePath); err != nil {
		return fmt.Errorf("could not set device %s read-only: %w. blockdev output: %s", devicePath, err, output.Combined)
	}
	output, err := RunOnHost("blockdev", "--getro", devicePath)
	if err != nil {
		return fmt.Errorf("could not verify the read-only state of device %s: %w. blockdev output: %s", devicePath, err, output.Combined)
	}
	reported := strings.TrimSpace(string(output.Stdout))
	if reported != "1" {
		return fmt.Errorf("device %s is still writable after BLKROSET (blockdev --getro reports %q)", devicePath, reported)
	}
	return nil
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

// The two spellings of an NBD backend identifier: "nbd://" is what
// NBDExport.Status.URI carries (StartExport builds it from the pod IP),
// "nbdtls://" is the TLS indicator written into
// /sys/block/nbdX/backend when the attach went over the TLS proxy
// (issue #374, docs/13-nbd-tls.md).  The URI keeps its nbd:// shape
// everywhere else; only the kernel-side forensic identifier changes
// scheme, so forensics can tell a TLS connection from a plaintext one
// while every comparison in this tree goes through the scheme-aware
// helpers below.
const (
	nbdScheme    = "nbd://"
	nbdTLSScheme = "nbdtls://"
)

// backendIdentifier returns what NBDClientConnect writes as the
// device's --identifier for uri: the TLS-indicating scheme when the
// gate is on, uri verbatim otherwise.
func backendIdentifier(uri string) string {
	if config.NbdTLSEnabled() {
		if rest, ok := strings.CutPrefix(uri, nbdScheme); ok {
			return nbdTLSScheme + rest
		}
	}
	return uri
}

// NBDCanonicalURI normalizes a /sys/block/nbdX/backend identifier to
// the canonical nbd:// URI as stored in NBDExport.Status.URI, mapping
// the TLS-indicating scheme back onto the plain one.  Identifiers
// without a recognized scheme are returned unchanged.
func NBDCanonicalURI(backend string) string {
	if rest, ok := strings.CutPrefix(backend, nbdTLSScheme); ok {
		return nbdScheme + rest
	}
	return backend
}

// NBDBackendMatches reports whether the backend identifier of a device
// refers to the given export URI.  Both scheme spellings count as the
// same connection: a device attached before the gate flip carries
// "nbd://" and must still disconnect cleanly after it, and vice versa.
func NBDBackendMatches(uri, backend string) bool {
	return NBDCanonicalURI(uri) == NBDCanonicalURI(backend)
}

// Connect to the NBD server at uri, and return the nbdX device that was
// allocated. For safety, /sys/block/nbdX/backend will contain uri — with
// the TLS-indicating scheme while KUBUSAN_NBD_TLS is enabled.
func NBDClientConnect(uri string) (string, error) {
	// nbd-client doesn't take URIs, so we have to break up the input
	matches := nbdClientURIPattern.FindStringSubmatch(uri)
	if matches == nil {
		return "", k8serror.NewBadRequest("could not parse NBD URI")
	}

	args := []string{"--identifier", backendIdentifier(uri), "--connections", "8", "--name", matches[2]}
	if config.NbdTLSEnabled() {
		// nbd-client implements TLS as an embedded userspace proxy
		// (kernel untouched): no kernel support is needed, and the
		// proxy forks per connection.  The exact flag set is from the
		// pinned binary's --help, measured in docs/13-nbd-tls.md b.
		// -H is mandatory: without it nbd-client verifies against the
		// dialed host (the server pod IP), while the server
		// certificate carries the cluster DNS name (config
		// constants; open unknown 1 decision).  Passing -A explicitly
		// is what makes the handshake verify the peer at all —
		// nbd-client treats a missing CA as insecure.
		args = append(args,
			"-x",
			"-A", path.Join(config.NbdTLSClientDir, "ca.crt"),
			"-F", path.Join(config.NbdTLSClientDir, "client.crt"),
			"-K", path.Join(config.NbdTLSClientDir, "client.key"),
			"-H", config.NbdTLSServerName)
	}

	output, err := nbdClient(append(args, matches[1])...)
	if err != nil {
		// Under the gate a TLS handshake failure lands here: nbd-client
		// exits non-zero with the gnutls error on stderr, the timeout
		// wrapper bounds a hung handshake exactly like any other connect
		// failure, and the caller sees a clean error (never a hang).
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
// with a different uri, this command is a safe no-op).  The association
// test accepts both backend scheme spellings (see NBDBackendMatches), so a
// device attached before a KUBUSAN_NBD_TLS flip is still disconnectable
// after it.
func NBDClientDisconnect(uri, device string) error {
	// By itself, this function has a TOCTTOU race. But as long as
	// the caller uses a mutex around this function, we know that
	// no other kubusan thread can win the race between our
	// backend check and the actual disconnect call.
	if backend, err := NBDClientBackend(device); err != nil || !NBDBackendMatches(uri, backend) {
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
