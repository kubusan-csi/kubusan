// SPDX-License-Identifier: Apache-2.0

// Issue #567: the mapper-path sanity check at the end of Create used to
// call commands.PathExistsOnHost unconditionally, so its outcome
// depended on the test host: unprivileged processes got a probe error
// ("trust dmsetup", fast pass), while a host with a readable /proc/1/
// root/dev/mapper made every fakeexec-backed case wait out the full
// 10 s timeout and fail "missing expected dm mapper path" even though
// the stubbed dmsetup had reported success.  With the observer and the
// wait timing injected (SetMapperPathProbeForTests), Create's outcome
// is decided by the TEST -- visible, delayed, missing or unreadable --
// deterministically and in milliseconds on any host.

package dm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// joinDmsetupCalls renders the fake dmsetup log with one call per line.
func joinDmsetupCalls(fake *fakeexec.Fake) string {
	var sb strings.Builder
	for _, call := range fake.Calls("dmsetup") {
		sb.WriteString(strings.Join(call, " "))
		sb.WriteString("\n")
	}
	return sb.String()
}

func TestCreateMapperPathOutcomes(t *testing.T) {
	// Deliberately tiny timing: it proves the wait honors the INJECTED
	// clock (production would need 10 s per waiting case).
	const (
		timeout  = 300 * time.Millisecond
		interval = 5 * time.Millisecond
	)
	unreadable := errors.New("cannot read host device tree")

	tests := []struct {
		name string
		// probe builds a fresh stateful probe per subtest run.
		probe        func() func(string) (bool, error)
		wantErr      string // substring; empty means Create must succeed
		wantRemove   bool   // the fake dmsetup log must contain the Remove teardown
		wantProbeMin int    // minimum number of observer calls
	}{
		{
			name: "visible",
			probe: func() func(string) (bool, error) {
				return func(string) (bool, error) { return true, nil }
			},
			wantProbeMin: 1,
		},
		{
			name: "delayed",
			probe: func() func(string) (bool, error) {
				calls := 0
				return func(string) (bool, error) {
					calls++
					return calls >= 3, nil
				}
			},
			wantProbeMin: 3,
		},
		{
			name: "missing",
			probe: func() func(string) (bool, error) {
				return func(string) (bool, error) { return false, nil }
			},
			wantErr:      "missing expected dm mapper path",
			wantRemove:   true,
			wantProbeMin: 1,
		},
		{
			name: "unreadable",
			probe: func() func(string) (bool, error) {
				return func(string) (bool, error) { return false, unreadable }
			},
			wantProbeMin: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := fakeexec.New(t)
			fake.Add("dmsetup", 0, "")

			var probes int
			inner := tc.probe()
			probe := func(path string) (bool, error) {
				probes++
				return inner(path)
			}
			restore := SetMapperPathProbeForTests(probe, timeout, interval)
			defer restore()

			start := time.Now()
			err := Create(context.Background(), "vol-probe", 1<<20)
			elapsed := time.Since(start)

			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Create() = %v, want success", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Create() = %v, want error containing %q", err, tc.wantErr)
			}

			if probes < tc.wantProbeMin {
				t.Errorf("observer called %d times, want at least %d", probes, tc.wantProbeMin)
			}
			// The missing case is the only waiter: it must have honored
			// the injected timeout -- and finished nowhere near the
			// production default.
			if tc.wantErr != "" && elapsed < timeout {
				t.Errorf("Create() gave up after %v, want at least the injected timeout %v", elapsed, timeout)
			}
			if elapsed > 5*time.Second {
				t.Errorf("Create() took %v; the injected timing must keep fake-command cases fast", elapsed)
			}

			calls := joinDmsetupCalls(fake)
			if tc.wantRemove != strings.Contains(calls, "remove") {
				t.Errorf("teardown remove present = %v, want %v:\n%s",
					strings.Contains(calls, "remove"), tc.wantRemove, calls)
			}
			// The create handshake must have reached the fake either way.
			if !strings.Contains(calls, "mknodes kubusan-upper-vol-probe") {
				t.Errorf("dmsetup mknodes missing from the fake log:\n%s", calls)
			}
		})
	}
}

// TestCreateRealMapperVisibility is the privileged twin: it builds a
// REAL dm stack (zero-backed, no external devices) and proves the
// production observer -- commands.PathExistsOnHost through /proc/1/
// root -- actually sees the node udev creates, which is what the
// fake-command cases above can no longer demonstrate.  Skips
// unprivileged (repo precedent: freeze_ioctl_test.go).
func TestCreateRealMapperVisibility(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: creating real device-mapper devices is privileged")
	}
	if _, err := exec.LookPath("dmsetup"); err != nil {
		t.Skip("dmsetup not installed")
	}
	misc, err := os.ReadFile("/proc/misc")
	if err != nil || !strings.Contains(string(misc), "device-mapper") {
		t.Skip("device-mapper misc device not available on this host")
	}

	ctx := context.Background()
	name := fmt.Sprintf("unittest-%d", os.Getpid())
	if err := Create(ctx, name, 1<<20); err != nil {
		t.Fatalf("Create() = %v, want the real mapper path to be visible to the production observer", err)
	}
	t.Cleanup(func() {
		if err := Remove(ctx, name); err != nil {
			t.Errorf("Remove() = %v", err)
		}
	})

	exists, err := commands.PathExistsOnHost(GetDevicePath(name))
	if err != nil || !exists {
		t.Errorf("PathExistsOnHost(%s) = %v, %v, want (true, nil) after a real create",
			GetDevicePath(name), exists, err)
	}
}
