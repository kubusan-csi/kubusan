// SPDX-License-Identifier: Apache-2.0

package lockd

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Foreign-daemon inspection (finding N2): the supervisor must tell apart
//
//   - a HOST-managed lvmlockd (docs/1 adoption mode) - honoured with the
//     standby path, never touched,
//   - a KubuSAN-managed lvmlockd that answers on the host socket from
//     ANOTHER container - the sidecar form this release replaces, or a
//     previous incarnation of the lockd pod itself - which the new pod
//     takes over deterministically instead of standing by behind a
//     daemon its own operator intends to remove.
//
// The classification rides on the spawn signature: Run() starts its
// daemons with an exact, distinctive argv ("lvmlockd --foreground
// --pid-file /run/lvmlockd.pid", "sanlock daemon -D -w 0 ...").  Host
// packages carry neither: Fedora/RHEL systemd units run /usr/sbin/lvmlockd
// (Type=notify, no --foreground/--pid-file) and /usr/sbin/sanlock without
// the "daemon" subcommand.  A live daemon whose pid the supervisor cannot
// resolve at all is treated as host-managed (fail conservative: never
// kill what you cannot identify).

// foreignDaemon is the classification of the daemon answering on the
// host lock socket.
type foreignDaemon struct {
	// pid is the live lvmlockd the host pid file resolves to (0: no
	// matching live process - pidfile absent, stale, or unreadable).
	pid int
	// kubusanOwned is true when that process carries the supervisor's
	// own spawn signature; only a live pid can be owned.
	kubusanOwned bool
	// sanlockPids lists the live sanlock daemons carrying the
	// supervisor's spawn signature.  Only read when kubusanOwned is
	// true: sanlocks are taken over as part of the pair, never on their
	// own.
	sanlockPids []int
}

// inspectProduction reads the real /proc and pid file.
func inspectProduction(pidFile string) foreignDaemon {
	fd := foreignDaemon{}
	if pid, err := readPidFile(pidFile); err == nil && processAlive(pid) {
		fd.pid = pid
		fd.kubusanOwned = cmdlineIsKubusanLockd(procArgs(pid))
	}
	if fd.kubusanOwned {
		fd.sanlockPids = findKubusanSanlocks()
	}
	return fd
}

// readPidFile parses a pid file (leading integer, surrounding
// whitespace tolerated, like the lvm2 helpers do).
func readPidFile(path string) (int, error) {
	data, err := os.ReadFile(path) //nolint:gosec // caller passes only the fixed daemon pid-file constants
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0, err
	}
	if pid <= 0 {
		return 0, os.ErrInvalid
	}
	return pid, nil
}

// processAlive reports whether the pid exists; signaling 0 distinguishes
// "exists" from "we just cannot signal it" via EPERM.
func processAlive(pid int) bool {
	err := signalProcess(pid, 0)
	if err == nil {
		return true
	}
	// EPERM: it exists and only privileges keep us from signaling it.
	return strings.Contains(err.Error(), "operation not permitted")
}

// procArgs reads /proc/<pid>/cmdline (argv without the binary-path
// ambiguity: NUL-separated, trailing NUL).
func procArgs(pid int) []string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return nil
	}
	parts := strings.Split(string(data), "\x00")
	if len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts
}

// cmdlineIsKubusanLockd matches the exact spawn of Supervisor.Run:
// argv[0] basename "lvmlockd" with BOTH "--foreground" and
// "--pid-file <lvmlockdPidFile>".  Both halves of the signature are
// required: --foreground alone is what an admin debugging in a terminal
// runs, and an unidentifiable daemon must never be killed.
func cmdlineIsKubusanLockd(argv []string) bool {
	if len(argv) < 2 || filepath.Base(argv[0]) != spawnLockdBinary {
		return false
	}
	for i, a := range argv {
		if a == "--pid-file" && i+1 < len(argv) && argv[i+1] == LvmlockdPidFile {
			for _, b := range argv {
				if b == "--foreground" {
					return true
				}
			}
		}
	}
	return false
}

// findKubusanSanlocks scans /proc for sanlock daemons carrying the
// supervisor's spawn signature ("daemon" subcommand plus -D plus
// -w 0 - the watchdog-off shape only our supervisor combines with the
// subcommand).  Used only alongside a KubuSAN-owned lvmlockd, as part of
// taking over the whole pair.
func findKubusanSanlocks() []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || !entry.IsDir() {
			continue
		}
		if filepath.Base(procArg0(pid)) != spawnSanlockBinary {
			continue
		}
		if cmdlineIsKubusanSanlock(procArgs(pid)) {
			pids = append(pids, pid)
		}
	}
	return pids
}

// procArg0 is argv[0] alone (cheap single-field read for the comm
// filter of the /proc scan; falls back to "" on any error).
func procArg0(pid int) string {
	args := procArgs(pid)
	if len(args) == 0 {
		return ""
	}
	return args[0]
}

// cmdlineIsKubusanSanlock matches Supervisor.Run's spawn: subcommand
// "daemon", foreground "-D", and the documented "-w 0" (no watchdog).
func cmdlineIsKubusanSanlock(argv []string) bool {
	if len(argv) < 3 || argv[1] != "daemon" {
		return false
	}
	hasD, hasW0 := false, false
	for i, a := range argv {
		if a == "-D" {
			hasD = true
		}
		if a == "-w" && i+1 < len(argv) && argv[i+1] == "0" {
			hasW0 = true
		}
	}
	return hasD && hasW0
}
