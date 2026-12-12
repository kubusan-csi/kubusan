// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"

	corev1 "k8s.io/api/core/v1"
	k8serror "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"kubusan.io/kubusan/internal/common/config"
)

func hostIDMap(nodes map[string]int) *corev1.ConfigMap {
	data := map[string]string{}
	for node, id := range nodes {
		data[node] = strconv.Itoa(id)
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: config.Namespace, Name: config.HostIDConfigMapName},
		Data:       data,
	}
}

func getHostIDMap(t *testing.T, c client.Client) *corev1.ConfigMap {
	t.Helper()
	cm := &corev1.ConfigMap{}
	if err := c.Get(context.Background(),
		client.ObjectKey{Namespace: config.Namespace, Name: config.HostIDConfigMapName}, cm); err != nil {
		t.Fatalf("read assignment map: %v", err)
	}
	return cm
}

// The first node on an empty cluster creates the map and gets the lowest
// id; its entry is bound to the node name.
func TestReserveHostIDFirstNodeCreatesMap(t *testing.T) {
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).Build()

	id, err := reserveHostID(context.Background(), c, "node-a")
	if err != nil {
		t.Fatalf("reserveHostID: %v", err)
	}
	if id != config.MinHostID {
		t.Fatalf("first id = %d, want %d", id, config.MinHostID)
	}
	cm := getHostIDMap(t, c)
	if cm.Data["node-a"] != strconv.Itoa(id) {
		t.Fatalf("map not stamped with the node entry: %v", cm.Data)
	}
}

// Concurrently booting nodes must end up with distinct ids: each
// arriving node takes the lowest slot no OTHER node claims.
func TestReserveHostIDDistinctAcrossNodes(t *testing.T) {
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(hostIDMap(map[string]int{"node-a": 1})).Build()

	id, err := reserveHostID(context.Background(), c, "node-b")
	if err != nil {
		t.Fatalf("reserveHostID: %v", err)
	}
	if id != 2 {
		t.Fatalf("id = %d, want 2 (lowest free)", id)
	}

	c2 := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(hostIDMap(map[string]int{"node-a": 1, "node-b": 2, "node-c": 4})).Build()
	id, err = reserveHostID(context.Background(), c2, "node-d")
	if err != nil {
		t.Fatalf("reserveHostID: %v", err)
	}
	if id != 3 {
		t.Fatalf("id = %d, want 3 (hole in the used set)", id)
	}
}

// A reservation, once made, is stable: reboot-stability means the node
// keeps its original id even when a lower one becomes free again.
func TestReserveHostIDStable(t *testing.T) {
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(hostIDMap(map[string]int{"node-a": 1, "node-b": 7})).Build()

	id, err := reserveHostID(context.Background(), c, "node-b")
	if err != nil {
		t.Fatalf("reserveHostID: %v", err)
	}
	if id != 7 {
		t.Fatalf("id = %d, want the previously reserved 7", id)
	}
}

// A hand-corrupted own entry is replaced by a fresh reservation instead
// of erroring forever.
func TestReserveHostIDRepairsOwnCorruptEntry(t *testing.T) {
	cm := hostIDMap(map[string]int{"node-a": 1})
	cm.Data["node-b"] = "banana"
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(cm).Build()

	id, err := reserveHostID(context.Background(), c, "node-b")
	if err != nil {
		t.Fatalf("reserveHostID: %v", err)
	}
	if id != 2 {
		t.Fatalf("id = %d, want 2", id)
	}
	if got := getHostIDMap(t, c).Data["node-b"]; got != "2" {
		t.Fatalf("corrupt entry not repaired: %q", got)
	}
}

// Unparseable OTHER entries are conservatively treated as taken: an id
// that once meant something on a sanlock disk must never be handed to a
// second host, even if the map entry rotted.
func TestReserveHostIDForeignGarbageCountsAsUsed(t *testing.T) {
	cm := hostIDMap(map[string]int{"node-a": 1})
	cm.Data["ghost"] = "not-a-number"
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(cm).Build()

	id, err := reserveHostID(context.Background(), c, "node-b")
	if err != nil {
		t.Fatalf("reserveHostID: %v", err)
	}
	if id != 2 {
		t.Fatalf("id = %d, want 2 (garbage entry pinned id 1)", id)
	}
}

// A lost optimistic-concurrency race is surfaced as an error (the
// HostProvisioner retries the step on its next pass against fresh map
// content) - never papered over with a possibly duplicated id.
func TestReserveHostIDConflictPropagates(t *testing.T) {
	cm := hostIDMap(map[string]int{"node-a": 1})
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(cm).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				return k8serror.NewConflict(
					schema.GroupResource{Resource: "configmaps"},
					config.HostIDConfigMapName,
					errors.New("someone else updated first"),
				)
			},
		}).Build()

	if _, err := reserveHostID(context.Background(), c, "node-b"); err == nil {
		t.Fatal("a conflict during Update must surface, not guess an id")
	}
}

// Exhausting the 1..2000 sanlock space is a named, loud failure (a
// silent fallback would be a sanlock identity collision waiting to
// happen).
func TestReserveHostIDExhausted(t *testing.T) {
	nodes := map[string]int{}
	for i := config.MinHostID; i <= config.MaxHostID; i++ {
		nodes["node-"+strconv.Itoa(i)] = i
	}
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(hostIDMap(nodes)).Build()

	_, err := reserveHostID(context.Background(), c, "node-new")
	if err == nil {
		t.Fatal("expected an exhaustion error")
	}
}

// The rendered lvmlocal.conf must carry the managed-file marker (like
// config.LvmProfile) and the reserved id in the local section.
func TestLvmLocalConfContent(t *testing.T) {
	got := lvmLocalConf(42)
	for _, want := range []string{"Do not edit", "host_id = 42", "local {", config.HostIDConfigMapName} {
		if !strings.Contains(got, want) {
			t.Errorf("lvmlocal.conf content missing %q:\n%s", want, got)
		}
	}
}

// parseSanlockStatusLockspaceIDs pins the "s <name>:<host_id>:..."
// extraction to the sanlock 5.1.1 client_cmd.c status_lockspace
// printf ("s %.48s:%llu:%s:%llu" plus the optional list marker).
// The host_id on that line is what the RUNNING daemon renews this
// host's leases under - the very value issue #351 lost when
// lvmlocal.conf was re-keyed underneath a live daemon.
func TestParseSanlockStatusLockspaceIDs(t *testing.T) {
	out := "daemon acm2\n" +
		"s lvm_acm-vg:3:/dev/acm-vg/leases:1048576\n" +
		"p 4142 \n" +
		"r lvm_acm-vg:pvc-0001:\\/dev/acm-vg/pvc-0001:0:1 p 4142\n" +
		"s lvm_other-vg:2:/dev/other-vg/leases:1048576 REM\n"
	got := parseSanlockStatusLockspaceIDs(out)
	if len(got) != 2 {
		t.Fatalf("want both lockspace lines, got %v", got)
	}
	if got["lvm_acm-vg"] != 3 || got["lvm_other-vg"] != 2 {
		t.Fatalf("host ids misread: %v", got)
	}
}

// Junk must never fake a registration: unparseable ids, missing
// fields and foreign line types all drop out; an empty output (a
// daemon without any registered lockspace) parses to an empty map -
// the SAFE direction the verification treats as "nothing stale".
func TestParseSanlockStatusLockspaceIDsJunk(t *testing.T) {
	cases := []string{
		"",
		"daemon acm3\n",
		"s broken-notanumber:/dev/x:0\n",
		"s :3:/dev/x:0\n",
		"garbage\n",
		"s two:words here:1:x\n", // embedded space: malformed, ignored
	}
	for _, in := range cases {
		if got := parseSanlockStatusLockspaceIDs(in); len(got) != 0 {
			t.Errorf("input %q must parse to no registrations, got %v", in, got)
		}
	}
}

// writeFakeProc plants a /proc-style pid entry (argv NUL-separated,
// trailing NUL, like the real cmdline file).
func writeFakeProc(t *testing.T, pid string, argv ...string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(dir+"/"+pid, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/"+pid+"/cmdline",
		[]byte(strings.Join(argv, "\x00")+"\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestFindLockDaemonPIDPreferenceAndForeign(t *testing.T) {
	old := hostProcRoot
	t.Cleanup(func() { hostProcRoot = old })

	// A KubuSAN pair and an unrelated "sanlock-srv" comm: only exact
	// argv[0] basenames match, and earlier names win.
	hostProcRoot = writeFakeProc(t, "101", "lvmlockd", "--foreground", "--pid-file", "/run/lvmlockd.pid")
	if err := os.Mkdir(hostProcRoot+"/202", 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hostProcRoot+"/202/cmdline",
		[]byte("/usr/sbin/sanlock\x00daemon\x00-D\x00-w\x000\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	if pid := findLockDaemonPID("sanlock", "lvmlockd"); pid != "202" {
		t.Fatalf("sanlock preferred, got %q", pid)
	}
	if pid := findLockDaemonPID("lvmlockd"); pid != "101" {
		t.Fatalf("lvmlockd lookup, got %q", pid)
	}
	hostProcRoot = t.TempDir() // no daemon at all
	if pid := findLockDaemonPID("sanlock", "lvmlockd"); pid != "" {
		t.Fatalf("empty proc tree must find nothing, got %q", pid)
	}
}

// The spawn-signature matchers must agree with internal/lockd's
// Supervisor.Run argvs (see internal/lockd/foreign.go): only those
// processes may be signaled.
func TestCmdlineIsKubusanMatchers(t *testing.T) {
	if !cmdlineIsKubusanLockd([]string{"/usr/sbin/lvmlockd", "--foreground", "--pid-file", "/run/lvmlockd.pid"}) {
		t.Error("the supervisor's lvmlockd spawn must match")
	}
	if cmdlineIsKubusanLockd([]string{"/usr/sbin/lvmlockd"}) {
		t.Error("a plain systemd lvmlockd must NOT match")
	}
	if cmdlineIsKubusanLockd([]string{"lvmlockd", "--foreground"}) {
		t.Error("--foreground alone is an admin terminal run, not ours")
	}
	if !cmdlineIsKubusanSanlock([]string{"/usr/sbin/sanlock", "daemon", "-D", "-w", "0", "-e", "node"}) {
		t.Error("the supervisor's sanlock spawn must match")
	}
	if cmdlineIsKubusanSanlock([]string{"/usr/sbin/sanlock", "daemon"}) {
		t.Error("a host systemd sanlock (no -D/-w 0) must NOT match")
	}
}

// The restart acts on the KubuSAN pair only: signaling the lvmlockd
// is enough (the supervisor takes sanlock down with it and the
// container restarts), and host-managed daemons are left untouched -
// the caller keeps reporting instead.
func TestRestartKubusanLockStackSignals(t *testing.T) {
	oldRoot, oldSignal := hostProcRoot, signalHostPid
	t.Cleanup(func() { hostProcRoot, signalHostPid = oldRoot, oldSignal })

	var signaled []string
	signalHostPid = func(pid int, sig syscall.Signal) error {
		if sig != syscall.SIGTERM {
			t.Errorf("signal %v, want SIGTERM", sig)
		}
		signaled = append(signaled, strconv.Itoa(pid))
		return nil
	}

	hostProcRoot = writeFakeProc(t, "4242", "lvmlockd", "--foreground", "--pid-file", "/run/lvmlockd.pid")
	if err := os.Mkdir(hostProcRoot+"/4243", 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hostProcRoot+"/4243/cmdline",
		[]byte("sanlock\x00daemon\x00-D\x00-w\x000\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	acted, err := restartKubusanLockStack()
	if err != nil || !acted {
		t.Fatalf("expected the KubuSAN pair restart, got acted=%v err=%v", acted, err)
	}
	if len(signaled) != 1 || signaled[0] != "4242" {
		t.Fatalf("only the lvmlockd carries the pair down, signaled %v", signaled)
	}

	// Host-managed daemons only: report, never signal.
	signaled = nil
	hostProcRoot = writeFakeProc(t, "55", "/usr/sbin/lvmlockd")
	if err := os.Mkdir(hostProcRoot+"/56", 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hostProcRoot+"/56/cmdline",
		[]byte("/usr/sbin/sanlock\x00-w\x001\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	acted, err = restartKubusanLockStack()
	if err != nil || acted {
		t.Fatalf("host-managed daemons must never be signaled, got acted=%v err=%v", acted, err)
	}
	if len(signaled) != 0 {
		t.Fatalf("host-managed daemons must never be signaled, signaled %v", signaled)
	}

	// KubuSAN sanlock without a matching lvmlockd: the orphans go.
	signaled = nil
	hostProcRoot = writeFakeProc(t, "77", "sanlock", "daemon", "-D", "-w", "0")
	acted, err = restartKubusanLockStack()
	if err != nil || !acted || len(signaled) != 1 || signaled[0] != "77" {
		t.Fatalf("orphaned KubuSAN sanlock must be terminated, acted=%v err=%v signaled=%v", acted, err, signaled)
	}
}
