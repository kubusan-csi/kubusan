// SPDX-License-Identifier: Apache-2.0

package nbd

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// These tests run the client-connection lifecycle (issue #86) against the
// fakeexec nbd-client/dd stubs and a fake API client.  Do not use
// t.Parallel: fakeexec adjusts the process environment and the package
// keeps a global connection map.

const (
	testNode   = "node-a"
	testExport = "pvc-test"
	testURI    = "nbd://10.42.0.7/pvc-test"
	devA       = "nbd0"
	devB       = "nbd1"
)

func resetClients() {
	clients.Lock()
	clients.m = make(map[string]string)
	clients.Unlock()
}

// availableExport mirrors what a serving export CR looks like to the client
// code: URI set, Available condition true, this node claimed.
func availableExport() *v1alpha1.NBDExport {
	e := &v1alpha1.NBDExport{
		ObjectMeta: metav1.ObjectMeta{Name: "node-b-thin-" + testExport, Namespace: config.Namespace},
		Spec: v1alpha1.NBDExportSpec{
			Export: testExport,
			Host:   "node-b",
		},
		Status: v1alpha1.NBDExportStatus{URI: testURI},
	}
	e.Spec.Clients = []string{testNode}
	metaSetAvailable(e, true)
	return e
}

func metaSetAvailable(e *v1alpha1.NBDExport, available bool) {
	status := metav1.ConditionFalse
	if available {
		status = metav1.ConditionTrue
	}
	e.Status.Conditions = []metav1.Condition{{
		Type:               v1alpha1.NBDExportConditionAvailable,
		Status:             status,
		Reason:             "Ready",
		LastTransitionTime: metav1.Now(),
	}}
}

func newFakeClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return crfake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

func init() {
	// config.LocalNodeName normally comes from NODE_NAME; make the package
	// deterministic for these tests.
	config.LocalNodeName = testNode
}

// A cached connection whose transport answers I/O is returned untouched:
// no probe failure, no disconnect, no fresh nbd-client call.
func TestConnectClientKeepsAliveConnection(t *testing.T) {
	fake := fakeexec.New(t)
	resetClients()
	clients.m[testURI] = devA

	fake.Add("cat", 0, testURI)            // backend identity matches
	fake.Add("dd", 0, "4096 bytes copied") // direct read succeeds

	c := newFakeClient(t, availableExport())
	dev, err := ConnectClient(context.Background(), c, availableExport())
	if err != nil {
		t.Fatalf("ConnectClient() error: %v", err)
	}
	if dev != "/dev/"+devA {
		t.Errorf("ConnectClient() = %q, want /%s", dev, devA)
	}
	if calls := fake.Calls("nbd-client"); len(calls) != 0 {
		t.Errorf("healthy connection must not touch nbd-client, got %v", calls)
	}
}

// Issue #86 core: a cached connection that errors I/O (server dropped the
// export; the dead device still reports its backend identity) must be
// disconnected and replaced with a fresh connection in the same call.
func TestConnectClientReplacesDeadConnection(t *testing.T) {
	fake := fakeexec.New(t)
	resetClients()
	clients.m[testURI] = devA

	fake.Add("cat", 0, testURI) // backend still identifies our (dead) connection
	fake.AddWithStderr("dd", 1, "", "dd: error reading '/dev/nbd0': Input/output error")
	fake.AddSequence("nbd-client",
		fakeexec.Result{ExitCode: 0},                                // --disconnect nbd0
		fakeexec.Result{ExitCode: 0, Stdout: "Connected /dev/nbd1"}, // fresh connect
	)

	export := availableExport()
	c := newFakeClient(t, export)
	before := nbdReconnectCount(t) // issue #645 before/after pattern
	dev, err := ConnectClient(context.Background(), c, export)
	if err != nil {
		t.Fatalf("ConnectClient() error: %v", err)
	}
	if got := nbdReconnectCount(t); got != before+1 {
		t.Errorf("reconnect counter = %v, want exactly %v: the probe path counts its own release once", got, before+1)
	}
	if dev != "/dev/"+devB {
		t.Errorf("ConnectClient() = %q, want the replacement /%s", dev, devB)
	}
	calls := fake.Calls("nbd-client")
	if len(calls) != 2 {
		t.Fatalf("want disconnect+connect, got %v", calls)
	}
	if !containsSeq(calls[0], "--disconnect", "/dev/"+devA) {
		t.Errorf("first call must release the dead device, got %v", calls[0])
	}
	clients.Lock()
	got := clients.m[testURI]
	clients.Unlock()
	if got != devB {
		t.Errorf("connection map = %q, want %s", got, devB)
	}
}

// An inconclusive probe (hung transport: timeout, no EIO) must NOT be
// treated as dead: the connection stays as it is.
func TestConnectClientInconclusiveProbeKeepsConnection(t *testing.T) {
	fake := fakeexec.New(t)
	resetClients()
	clients.m[testURI] = devA

	fake.Add("cat", 0, testURI)
	fake.AddWithStderr("dd", 124, "", "Terminated") // `timeout -s KILL` fired

	c := newFakeClient(t, availableExport())
	before := nbdReconnectCount(t)
	dev, err := ConnectClient(context.Background(), c, availableExport())
	if err != nil {
		t.Fatalf("ConnectClient() error: %v", err)
	}
	if got := nbdReconnectCount(t); got != before {
		t.Errorf("an inconclusive probe must not count a reconnect, counter went %v -> %v", before, got)
	}
	if dev != "/dev/"+devA {
		t.Errorf("ConnectClient() = %q, want the existing /%s", dev, devA)
	}
	if calls := fake.Calls("nbd-client"); len(calls) != 0 {
		t.Errorf("inconclusive probe must not trigger nbd-client, got %v", calls)
	}
}

// Table for CheckClient's reality signal (issue #86).  transportDead
// (issue #645) separates the probe-proven transport death from
// transition-driven disconnect demands.
func TestCheckClientProbe(t *testing.T) {
	for _, tc := range []struct {
		name           string
		ddExit         int
		ddOut          string
		wantConnected  bool
		wantDisconnect bool
		wantDead       bool
	}{
		{"alive", 0, "4096 bytes copied", true, false, false},
		{"dead (EIO)", 1, "dd: error reading '/dev/nbd0': Input/output error", true, true, true},
		{"inconclusive (unopenable)", 1, "dd: failed to open '/dev/nbd0': No such file or directory", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := fakeexec.New(t)
			resetClients()
			clients.m[testURI] = devA
			fake.Add("cat", 0, testURI)
			fake.Add("dd", tc.ddExit, tc.ddOut)

			export := availableExport()
			connected, disconnect, dead := CheckClient(context.Background(), newFakeClient(t, export), export)
			if connected != tc.wantConnected || disconnect != tc.wantDisconnect || dead != tc.wantDead {
				t.Errorf("CheckClient() = (%t, %t, %t), want (%t, %t, %t)",
					connected, disconnect, dead, tc.wantConnected, tc.wantDisconnect, tc.wantDead)
			}
		})
	}
}

// A draining export must demand disconnection WITHOUT probing (issue #60
// drain semantics): the fake dd is set up to report "alive", so a
// disconnect verdict can only come from the drain condition.
func TestCheckClientDrainingSkipsProbe(t *testing.T) {
	fake := fakeexec.New(t)
	resetClients()
	clients.m[testURI] = devA
	fake.Add("cat", 0, testURI)
	fake.Add("dd", 0, "4096 bytes copied")

	export := availableExport()
	export.Status.Conditions = append(export.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.NBDExportConditionDraining,
		Status:             metav1.ConditionTrue,
		Reason:             "ActivationHandoff",
		LastTransitionTime: metav1.Now(),
	})
	connected, disconnect, dead := CheckClient(context.Background(), newFakeClient(t, export), export)
	if !connected || !disconnect {
		t.Errorf("CheckClient() = (%t, %t), want (true, true) while draining", connected, disconnect)
	}
	if dead {
		t.Error("a drain verdict is a transition, not a probed transport death (issue #645): the reconnect metric must not count it")
	}
	if calls := fake.Calls("dd"); len(calls) != 0 {
		t.Errorf("draining verdict needs no probe, got %v", calls)
	}
}

// DisconnectExport releases exactly the connections belonging to the named
// export (URI path), and leaves other exports' healthy connections alone
// (issue #59: never tear down live consumers).
func TestDisconnectExport(t *testing.T) {
	fake := fakeexec.New(t)
	resetClients()
	otherURI := "nbd://10.42.0.9/pvc-other"
	clients.m[testURI] = devA
	clients.m[otherURI] = devB
	fake.Add("cat", 0, testURI)
	fake.Add("nbd-client", 0, "")

	released := DisconnectExport(testExport)
	if strings.Join(released, ",") != devA {
		t.Errorf("DisconnectExport() released %v, want [%s]", released, devA)
	}
	calls := fake.Calls("nbd-client")
	if len(calls) != 1 || !containsSeq(calls[0], "--disconnect", "/dev/"+devA) {
		t.Errorf("want one disconnect of nbd0, got %q", calls)
	}
	clients.Lock()
	_, gone := clients.m[testURI]
	_, other := clients.m[otherURI]
	clients.Unlock()
	if gone {
		t.Error("released connection still in map")
	}
	if !other {
		t.Error("another export's connection must be untouched")
	}
}

// When the kernel has already unconfigured the device underneath us
// (backend attribute unreadable), DisconnectExport must still forget the
// entry instead of failing forever on a phantom device.
func TestDisconnectExportPhantomDevice(t *testing.T) {
	fake := fakeexec.New(t)
	resetClients()
	clients.m[testURI] = devA
	fake.Add("cat", 1, "") // /sys backend gone: device already unconfigured

	released := DisconnectExport(testExport)
	if strings.Join(released, ",") != devA {
		t.Errorf("DisconnectExport() released %v, want [%s] for an already-released device", released, devA)
	}
	clients.Lock()
	_, still := clients.m[testURI]
	clients.Unlock()
	if still {
		t.Error("phantom device entry must be forgotten")
	}
}

// SweepGone (manager restart inheriting kernel state) releases connections
// whose export CR no longer exists and keeps the rest.  The shared cat
// stub reports the live URI for every backend read, so the orphan's
// disconnect correctly degrades to "backend no longer ours, forget it"
// (no nbd-client call) -- what matters here is the map outcome.
func TestSweepGone(t *testing.T) {
	fake := fakeexec.New(t)
	resetClients()
	goneURI := "nbd://10.42.0.8/pvc-deleted"
	clients.m[testURI] = devA
	clients.m[goneURI] = devB
	fake.Add("cat", 0, testURI)
	fake.Add("nbd-client", 0, "")

	c := newFakeClient(t, availableExport())
	SweepGone(context.Background(), c)

	clients.Lock()
	_, live := clients.m[testURI]
	_, orphan := clients.m[goneURI]
	clients.Unlock()
	if !live {
		t.Error("connection to a live export must survive the sweep")
	}
	if orphan {
		t.Error("orphaned connection must be released by the sweep")
	}
	// A sweep against a live export's connection would never release it:
	// double-check the live URI is still the one the map keys to.
	if n := len(clients.m); n != 1 {
		t.Errorf("map holds %d entries, want 1", n)
	}
}

func TestExportOf(t *testing.T) {
	for uri, want := range map[string]string{
		testURI:                 testExport,
		"nbd://[fe80::1]/pvc-x": "pvc-x",
		"://bad":                "",
	} {
		if got := exportOf(uri); got != want {
			t.Errorf("exportOf(%q) = %q, want %q", uri, got, want)
		}
	}
}

func containsSeq(haystack []string, needle ...string) bool {
outer:
	for i := 0; i+len(needle) <= len(haystack); i++ {
		for j := range needle {
			if haystack[i+j] != needle[j] {
				continue outer
			}
		}
		return true
	}
	return false
}
