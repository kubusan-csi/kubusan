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
	stubTemplate = `#!/bin/bash
# Internal helpers must not resolve to our own fakes (recursion!)
PATH=/usr/bin:/bin
name="$(basename "$0")"
{
    printf 'CALL'
    printf 'PH_U%s' "$0"
    for a in "$@"; do printf 'PH_U%s' "$a"; done
    printf '\n'
} >> "$` + envLog + `"
code=0
if [ -f "$` + envDir + `/$name.exit" ]; then code="$(cat "$` + envDir + `/$name.exit")"; fi
if [ -f "$` + envDir + `/$name.out" ]; then cat "$` + envDir + `/$name.out"; fi
exit "$code"
`

	// Fake nsenter: strips the flags that commands.RunOnHost*/nbdClient
	// pass ("--target 1", "--all", "--net") and execs the wrapped
	// command, so the inner fake receives the interesting arguments.
	nsenterTemplate = `#!/bin/bash
args=()
skip=0
for a in "$@"; do
    if [ "$skip" = 1 ]; then skip=0; continue; fi
    case "$a" in
        --target) skip=1 ;;
        --all|--net) ;;
        *) args+=("$a") ;;
    esac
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
// always installed, because commands.RunOnHost* wraps everything in it.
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

	t.Setenv(envDir, dir)
	t.Setenv(envLog, f.logPath)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	return f
}

// Add registers a fake command with a fixed exit code and stdout (which
// commands.CombinedOutput captures).  Repeated calls overwrite.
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

func (f *Fake) write(path string, content []byte, mode os.FileMode) {
	f.t.Helper()
	if err := os.WriteFile(path, content, mode); err != nil {
		f.t.Fatal(err)
	}
}
