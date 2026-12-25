// SPDX-License-Identifier: Apache-2.0

// Package fakeexec provides fake external commands (lvm, dmsetup,
// nbd-client, ...) for unit tests, by installing stub executables at the
// front of $PATH.  This exercises the real invocation path of the
// commands package (including the nsenter wrapper for host commands)
// without requiring any production-code seams and without touching the
// real host.
//
// Note: fakeexec modifies the process environment via t.Setenv, so
// tests using it must not call t.Parallel.
package fakeexec

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const (
	envDir = "FAKE_EXEC_DIR"
	envLog = "FAKE_EXEC_LOG"

	// Each call is logged on its own line: "CALL" followed by the
	// arguments, separated by the unit-separator byte 0x1f.
	sep = "\x1f"

	// PH_U is replaced with the literal \x1f escape understood by bash
	// printf; spelling it this way keeps the raw string readable.
	//
	// The CALL record MUST leave the process as ONE write() (a single
	// printf of the assembled line): stubs run concurrently (async
	// workers vs. reconciles, and every nsenter/timeout exec chain),
	// and one printf per argv element lets sibling writers interleave
	// into a corrupted line mid-record - which made
	// Fake.Calls(name) intermittently blind to calls that DID happen
	// (the TestRecreatedVolumeNeverAdoptsOldWorker flake, PR #609 CI).
	// A single append to the O_APPEND log is atomic against sibling
	// appenders.
	stubTemplate = `#!/bin/bash
# Internal helpers must not resolve to our own fakes (recursion!)
PATH=/usr/bin:/bin
name="$(basename "$0")"
{
    printf -v sep 'PH_U'
    line="CALL${sep}$0"
    for a in "$@"; do line+="${sep}${a}"; done
    printf '%s\n' "$line"
} >> "$` + envLog + `"
code=0
if [ -f "$` + envDir + `/$name.queue" ]; then
    # Sequenced responses: one "<exit>:<stdout>" line per invocation,
    # the last line repeats once the queue is exhausted.
    nfile="$` + envDir + `/$name.queue.n"
    n=$(cat "$nfile" 2>/dev/null || echo 0)
    printf '%d' "$((n+1))" > "$nfile"
    line=$(sed -n "$((n+1))p" "$` + envDir + `/$name.queue")
    if [ -z "$line" ]; then
        total=$(grep -c . "$` + envDir + `/$name.queue")
        line=$(sed -n "${total}p" "$` + envDir + `/$name.queue")
    fi
    code="${line%%:*}"
    out="${line#*:}"
    if [ -n "$out" ]; then printf '%s\n' "$out"; fi
    exit "$code"
fi
if [ -f "$` + envDir + `/$name.exit" ]; then code="$(cat "$` + envDir + `/$name.exit")"; fi
if [ -f "$` + envDir + `/$name.err" ]; then cat "$` + envDir + `/$name.err" >&2; fi
if [ -f "$` + envDir + `/$name.out" ]; then cat "$` + envDir + `/$name.out"; fi
exit "$code"
`

	// Fake nsenter: records the invocation (so tests can prove a command
	// did or did not travel through the host-namespace wrapper), strips
	// the flags that commands.RunOnHost*/nbdClient and the lock probe
	// pass ("--target 1", "--all", "--net", "--mount") and execs the
	// wrapped command, so the inner fake receives the interesting
	// arguments.
	nsenterTemplate = `#!/bin/bash
{
    printf -v sep '\x1f'
    line="CALL${sep}$0"
    for a in "$@"; do line+="${sep}${a}"; done
    printf '%s\n' "$line"
} >> "$` + envLog + `"
args=()
skip=0
for a in "$@"; do
    if [ "$skip" = 1 ]; then skip=0; continue; fi
    case "$a" in
        --target) skip=1 ;;
        --all|--net|--mount) ;;
        *) args+=("$a") ;;
    esac
done
exec "${args[@]}"
`

	// Fake coreutils timeout (the bounded-execution wrapper):
	// records the invocation - so tests can assert the wrapper's PRESENCE
	// and POSITION relative to nsenter, and its SIGNAL shape (`-s KILL`
	// vs the issue #354 `-s TERM -k <grace>` escalation for endangered
	// lvm verbs) - then strips "-s <signal>", "-k <duration>" and the
	// duration and execs the wrapped command unchanged.  Not honoring
	// the durations keeps faked inner commands running at full speed;
	// Add("timeout", ...) replaces this passthrough when a test needs to
	// simulate the wrapper itself expiring (exit 124 for a plain TERM
	// bound, 137 for a KILL or an escalation past the grace).
	timeoutTemplate = `#!/bin/bash
{
    printf -v sep '\x1f'
    line="CALL${sep}$0"
    for a in "$@"; do line+="${sep}${a}"; done
    printf '%s\n' "$line"
} >> "$` + envLog + `"
args=()
mode=0
for a in "$@"; do
    case "$mode" in
        1) mode=2; continue ;; # signal name after -s
        2)
            # duration after the signal, or the -k escalation flag before it
            if [ "$a" = "-k" ]; then mode=3; continue; fi
            mode=0; continue ;;
        3) mode=4; continue ;; # grace duration after -k
        4) mode=0; continue ;; # main duration after the escalation pair
    esac
    if [ "$a" = "-s" ]; then mode=1; continue; fi
    args+=("$a")
done
exec "${args[@]}"
`
)

type Fake struct {
	t       *testing.T
	dir     string
	binDir  string
	logPath string
	stub    string
}

// New creates a fake execution environment and puts its bin directory at
// the front of $PATH for the duration of the test.  A fake nsenter is
// always installed, because commands.RunOnHost* wraps everything in it,
// and so is a fake coreutils `timeout` (recording passthrough), because
// commands bounds every host command with it.
func New(t *testing.T) *Fake {
	t.Helper()

	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o750); err != nil {
		t.Fatal(err)
	}

	f := &Fake{
		t:       t,
		dir:     dir,
		binDir:  binDir,
		logPath: filepath.Join(dir, "calls.log"),
		stub:    strings.ReplaceAll(stubTemplate, "PH_U", `\x1f`),
	}
	if err := os.WriteFile(f.logPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.write(filepath.Join(binDir, "nsenter"), []byte(nsenterTemplate), 0o755)
	f.write(filepath.Join(binDir, "timeout"), []byte(timeoutTemplate), 0o755)

	t.Setenv(envDir, dir)
	t.Setenv(envLog, f.logPath)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	return f
}

// Add registers a fake command with a fixed exit code and stdout (which
// commands.Output captures per-stream).  Repeated calls overwrite.
func (f *Fake) Add(name string, exitCode int, stdout string) {
	f.t.Helper()

	f.write(filepath.Join(f.binDir, name), []byte(f.stub), 0o755)
	f.write(filepath.Join(f.dir, name+".exit"), []byte(strconv.Itoa(exitCode)), 0o600)
	out := filepath.Join(f.dir, name+".out")
	if stdout == "" {
		_ = os.Remove(out)
		return
	}
	f.write(out, []byte(stdout), 0o600)
}

// AddWithStderr registers a fake command whose stderr emits the given text
// on every call, in addition to the Add() exit code and stdout.  Use it to
// simulate diagnostics (e.g. the LVM "Udev is running and
// DM_DISABLE_UDEV..." warning) that must never reach report parsers.
// Repeated calls overwrite.
func (f *Fake) AddWithStderr(name string, exitCode int, stdout, stderr string) {
	f.t.Helper()

	f.Add(name, exitCode, stdout)
	errFile := filepath.Join(f.dir, name+".err")
	if stderr == "" {
		_ = os.Remove(errFile)
		return
	}
	f.write(errFile, []byte(stderr), 0o600)
}

// Result is one scripted response for a faked command.
type Result struct {
	ExitCode int
	// Stdout is the single-line stdout for this invocation.
	Stdout string
}

// AddSequence registers a fake command that answers successive calls
// with the given results in order; the last result repeats once the
// sequence is exhausted.  Use this where the production code re-reads
// state after a mutation (e.g. `lvs` after `lvextend`).
func (f *Fake) AddSequence(name string, results ...Result) {
	f.t.Helper()

	if len(results) == 0 {
		f.t.Fatalf("AddSequence(%q): at least one result is required", name)
	}
	var sb strings.Builder
	for _, r := range results {
		if strings.Contains(r.Stdout, "\n") {
			f.t.Fatalf("AddSequence(%q): stdout must be a single line, got %q", name, r.Stdout)
		}
		fmt.Fprintf(&sb, "%d:%s\n", r.ExitCode, r.Stdout)
	}
	f.write(filepath.Join(f.dir, name+".queue"), []byte(sb.String()), 0o600)
	f.write(filepath.Join(f.binDir, name), []byte(f.stub), 0o755)
}

// Calls returns the recorded argument lists (excluding argv[0]) for all
// invocations of the named fake command, in order.
func (f *Fake) Calls(name string) [][]string {
	f.t.Helper()

	file, err := os.Open(f.logPath)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = file.Close() }()

	var calls [][]string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Split(scanner.Text(), sep)
		if len(fields) == 0 || fields[0] != "CALL" {
			continue
		}
		args := fields[1:]
		// bash resolves $0 to the absolute path when exec'ing via PATH.
		if len(args) == 0 || filepath.Base(args[0]) != name {
			continue
		}
		calls = append(calls, args[1:])
	}
	if err := scanner.Err(); err != nil {
		f.t.Fatal(err)
	}
	return calls
}

// AllCalls returns every recorded invocation in strict global order,
// each rendered as "<command> <arg> <arg> ...".  Unlike Calls, this
// preserves interleavings across different faked commands, so tests can
// assert cross-command ordering (e.g. lvextend before dmsetup remove).
func (f *Fake) AllCalls() []string {
	f.t.Helper()

	file, err := os.Open(f.logPath)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = file.Close() }()

	var calls []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Split(scanner.Text(), sep)
		if len(fields) < 2 || fields[0] != "CALL" {
			continue
		}
		args := append([]string{filepath.Base(fields[1])}, fields[2:]...)
		calls = append(calls, strings.Join(args, " "))
	}
	if err := scanner.Err(); err != nil {
		f.t.Fatal(err)
	}
	return calls
}

func (f *Fake) write(path string, content []byte, mode os.FileMode) {
	f.t.Helper()
	if err := os.WriteFile(path, content, mode); err != nil {
		f.t.Fatal(err)
	}
}
