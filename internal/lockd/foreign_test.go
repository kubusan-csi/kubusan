// SPDX-License-Identifier: Apache-2.0

package lockd

import (
	"os"
	"path/filepath"
	"testing"
)

// The takeover decision must NEVER fire on anything it cannot identify
// as its own spawn: classify strictly by the argv signature.

func TestCmdlineIsKubusanLockd(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		want bool
	}{
		{
			name: "supervisor spawn",
			argv: []string{"/usr/sbin/lvmlockd", "--foreground", "--pid-file", LvmlockdPidFile},
			want: true,
		},
		{
			name: "systemd unit (docs/1 adoption)",
			argv: []string{"/usr/sbin/lvmlockd"},
			want: false,
		},
		{
			name: "admin foreground debugging without our pid file",
			argv: []string{"lvmlockd", "--foreground"},
			want: false,
		},
		{
			name: "our pid file without foreground",
			argv: []string{"lvmlockd", "--pid-file", LvmlockdPidFile},
			want: false,
		},
		{
			name: "foreign pid file",
			argv: []string{"lvmlockd", "--foreground", "--pid-file", "/tmp/other.pid"},
			want: false,
		},
		{
			name: "truncated pid file flag",
			argv: []string{"lvmlockd", "--foreground", "--pid-file"},
			want: false,
		},
		{
			name: "different binary",
			argv: []string{"othertools", "--foreground", "--pid-file", LvmlockdPidFile},
			want: false,
		},
		{
			name: "empty",
			argv: nil,
			want: false,
		},
	}
	for _, tc := range cases {
		if got := cmdlineIsKubusanLockd(tc.argv); got != tc.want {
			t.Errorf("%s: cmdlineIsKubusanLockd(%q) = %v, want %v", tc.name, tc.argv, got, tc.want)
		}
	}
}

func TestCmdlineIsKubusanSanlock(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		want bool
	}{
		{
			name: "supervisor spawn with lease name",
			argv: []string{"/usr/sbin/sanlock", "daemon", "-D", "-w", "0", "-e", "node-a"},
			want: true,
		},
		{
			name: "supervisor spawn without name",
			argv: []string{spawnSanlockBinary, "daemon", "-D", "-w", "0"},
			want: true,
		},
		{
			name: "systemd sanlock (no daemon subcommand)",
			argv: []string{"/usr/sbin/sanlock"},
			want: false,
		},
		{
			name: "daemon with watchdog enabled",
			argv: []string{spawnSanlockBinary, "daemon", "-D", "-w", "1"},
			want: false,
		},
	}
	for _, tc := range cases {
		if got := cmdlineIsKubusanSanlock(tc.argv); got != tc.want {
			t.Errorf("%s: cmdlineIsKubusanSanlock(%q) = %v, want %v", tc.name, tc.argv, got, tc.want)
		}
	}
}

func TestReadPidFile(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "lvmlockd.pid")
	if err := os.WriteFile(good, []byte("  4242\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pid, err := readPidFile(good)
	if err != nil || pid != 4242 {
		t.Fatalf("readPidFile = %d, %v", pid, err)
	}

	bad := filepath.Join(dir, "bad.pid")
	if err := os.WriteFile(bad, []byte("not-a-pid"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readPidFile(bad); err == nil {
		t.Fatal("garbage pid file must fail")
	}
	if _, err := readPidFile(filepath.Join(dir, "missing.pid")); err == nil {
		t.Fatal("missing pid file must fail")
	}
}

func TestProcessAliveSelfAndBogus(t *testing.T) {
	if !processAlive(os.Getpid()) {
		t.Fatal("our own pid must be alive")
	}
	// A pid no process can ever own in this namespace.
	if processAlive(0x7FFFFFFF) {
		t.Fatal("bogus pid must be dead")
	}
}
