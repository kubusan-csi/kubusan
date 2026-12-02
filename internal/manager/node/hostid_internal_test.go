// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"strconv"
	"strings"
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
