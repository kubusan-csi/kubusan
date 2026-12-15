// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Finding KSA-13 (issue #302): the plugin's gRPC socket is a control
// interface for a privileged driver, and a unix socket inherits its mode
// from the umask of whatever created it.  listenCsiSocket pins both the
// socket and the directory it lives in.

var errTestChmod = errors.New("chmod denied")

// t.TempDir() names are far too long for a unix socket (the kernel
// allows 107 bytes), so these tests use short temporary directories.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ksa13")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func socketPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(shortTempDir(t), "socket")
}

func TestListenCsiSocketModes(t *testing.T) {
	t.Run("a created directory is 0750 and the socket is owner-only", func(t *testing.T) {
		// The leaf directory does not exist yet, the way the hostPath of
		// a first plugin start does not: MkdirAll must land it at 0750
		// whatever the umask is.
		dir := filepath.Join(shortTempDir(t), "plugins", "kubusan-node")
		path := filepath.Join(dir, "socket")
		l, err := listenCsiSocket(path)
		if err != nil {
			t.Fatalf("listenCsiSocket: %v", err)
		}
		t.Cleanup(func() { _ = l.Close() })

		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o700 {
			t.Errorf("socket mode = %04o, want 0700", got)
		}
		created, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := created.Mode().Perm(); got != 0o750 {
			t.Errorf("socket directory mode = %04o, want 0750 (umask must not widen it)", got)
		}
	})

	t.Run("an existing directory is not loosened", func(t *testing.T) {
		// MkdirTemp (shortTempDir) creates 0700: tighter than the 0750
		// this package asks for when it creates a directory itself.
		dir := shortTempDir(t)
		l, err := listenCsiSocket(filepath.Join(dir, "socket"))
		if err != nil {
			t.Fatalf("listenCsiSocket: %v", err)
		}
		t.Cleanup(func() { _ = l.Close() })

		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o700 {
			t.Errorf("socket directory mode = %04o, want the tighter 0700 to be kept", got)
		}
	})

	t.Run("a world-writable directory is tightened, not refused", func(t *testing.T) {
		// The controller pod's /run/csi: a Kubernetes emptyDir, always
		// 0777 (issue #418).  The guard's contract is to never END with
		// a world-reachable socket, so the tightening must take effect
		// and serving proceed.
		dir := shortTempDir(t)
		if err := os.Chmod(dir, 0o777); err != nil { //nolint:gosec // G302: this case recreates the emptyDir's world-writable mode on purpose
			t.Fatal(err)
		}
		path := filepath.Join(dir, "socket")
		l, err := listenCsiSocket(path)
		if err != nil {
			t.Fatalf("a world-writable socket directory must be tightened and served, got %v", err)
		}
		t.Cleanup(func() { _ = l.Close() })

		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o750 {
			t.Errorf("socket directory mode after tightening = %04o, want 0750", got)
		}
		sock, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := sock.Mode().Perm(); got != 0o700 {
			t.Errorf("socket mode = %04o, want 0700", got)
		}
	})

	t.Run("a chmod that cannot succeed serves with the group socket", func(t *testing.T) {
		// The OpenShift controller pod: restricted admission, a random
		// per-container UID, and a kubelet-owned emptyDir the plugin
		// cannot chmod (EPERM).  The volume's reach is exactly the pod,
		// so serving proceeds — but the socket goes to 0770, closed to
		// everyone outside the pod's fsGroup.
		dir := shortTempDir(t)
		if err := os.Chmod(dir, 0o777); err != nil { //nolint:gosec // G302: world-writable start state is the point of this case
			t.Fatal(err)
		}
		orig := chmodFn
		chmodFn = func(string, os.FileMode) error { return errTestChmod }
		t.Cleanup(func() { chmodFn = orig })

		path := filepath.Join(dir, "socket")
		l, err := listenCsiSocket(path)
		if err != nil {
			t.Fatalf("an unchmodable pod volume must serve with the group socket, got %v", err)
		}
		t.Cleanup(func() { _ = l.Close() })

		sock, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := sock.Mode().Perm(); got != 0o770 {
			t.Errorf("socket mode = %04o, want 0770 (group-accessible, world-closed)", got)
		}
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o777 {
			t.Errorf("socket directory mode = %04o, want the unchmodable dir left as it was", got)
		}
	})

	t.Run("an ineffective chmod refuses to serve", func(t *testing.T) {
		dir := shortTempDir(t)
		if err := os.Chmod(dir, 0o777); err != nil { //nolint:gosec // G302: world-writable start state is the point of this case
			t.Fatal(err)
		}
		orig := chmodFn
		chmodFn = func(string, os.FileMode) error { return nil } // "succeeds" without changing anything
		t.Cleanup(func() { chmodFn = orig })

		l, err := listenCsiSocket(filepath.Join(dir, "socket"))
		if err == nil {
			_ = l.Close()
			t.Fatal("a chmod without effect must refuse to serve")
		}
		if !strings.Contains(err.Error(), "remains world-writable") {
			t.Errorf("error = %v, want it to name the remaining world-writable mode", err)
		}
	})

	t.Run("a stale socket file is replaced", func(t *testing.T) {
		path := socketPath(t)
		if err := os.WriteFile(path, []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
		l, err := listenCsiSocket(path)
		if err != nil {
			t.Fatalf("listenCsiSocket over a leftover file: %v", err)
		}
		t.Cleanup(func() { _ = l.Close() })

		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o700 {
			t.Errorf("replaced socket mode = %04o, want 0700", got)
		}
	})
}
