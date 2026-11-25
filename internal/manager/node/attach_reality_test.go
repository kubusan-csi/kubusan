// SPDX-License-Identifier: Apache-2.0

// Issue #73: the consumer node's resume/reconnect path after an activation
// owner move (or any NBD export transition) must be driven by reality, not
// by which watch events happen to be delivered:
//
//   * every park carries a bounded guaranteed-wake requeue;
//   * park/suspend decisions are re-checked against the API server, so a
//     cached view that predates the releasing edge neither parks a ready
//     consumer nor (re)suspends a healthy one.
//
// The stale-cache conditions are injected with a client wrapper that
// serves a mutated view of NBDExports as the reconciler's cached reader
// while APIReader reads the same API truthfully -- exactly the shape of a
// lagged or lost informer delivery.

package node_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/node"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// staleExportClient serves a mutated view of NBDExports (the "lagging
// informer") while delegating everything else, including writes, to the
// real API client.
type staleExportClient struct {
	client.Client
	mutate func(*v1alpha1.NBDExport)
}

func (s staleExportClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := s.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if e, ok := obj.(*v1alpha1.NBDExport); ok && s.mutate != nil {
		s.mutate(e)
	}
	return nil
}

func (s staleExportClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := s.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	if exports, ok := list.(*v1alpha1.NBDExportList); ok && s.mutate != nil {
		for i := range exports.Items {
			s.mutate(&exports.Items[i])
		}
	}
	return nil
}

// createConsumerVolume sets up the CR state of a volume whose LV activation
// lives on nodeB while this node (nodeA) is an NBD client consumer.
func createConsumerVolume(t *testing.T, name string) {
	t.Helper()
	mustCreate(t, newVolume(name, []string{nodeB, nodeA}))
	markVolumeAvailable(t, name)
	setVolumeStatus(t, name, func(v *v1alpha1.Volume) {
		v.Status.AttachedToNodes = []string{nodeB, nodeA}
	})
	createProvisionedPool(t, name, true, nodeB)
}

func reconcileVolumeResult(t *testing.T, cached, fresh client.Client, name string) (ctrl.Result, error) {
	t.Helper()
	r := &node.VolumeNodeReconciler{Client: cached, Scheme: config.Scheme, APIReader: fresh}
	return r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: name, Namespace: config.Namespace},
	})
}

func resetWake(name string) {
	node.ResetAttachWakeForTest(name)
}

// Without any export the consumer must park -- but with the bounded
// guaranteed wake, never as an open-ended wait-for-Watch.
func TestConsumerParkCarriesBoundedWake(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "")
	fake.Add("lvm", 0, "")

	createConsumerVolume(t, "vol-73-park")
	resetWake("vol-73-park")

	res, err := reconcileVolumeResult(t, apiClient, apiClient, "vol-73-park")
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if res.RequeueAfter != node.WakeIntervalMin {
		t.Errorf("park RequeueAfter = %v, want %v", res.RequeueAfter, node.WakeIntervalMin)
	}

	res, err = reconcileVolumeResult(t, apiClient, apiClient, "vol-73-park")
	if err != nil {
		t.Fatalf("reconcile 2: %v", err)
	}
	if res.RequeueAfter != 2*node.WakeIntervalMin {
		t.Errorf("second park RequeueAfter = %v, want %v", res.RequeueAfter, 2*node.WakeIntervalMin)
	}
	if res.RequeueAfter > node.WakeIntervalMax {
		t.Errorf("park RequeueAfter exceeds cap")
	}
}

// The export is ready on the API server while the cached read still shows
// it without a URI: the consumer must connect and resume from the direct
// read instead of parking on the stale observation.
func TestConsumerResolvesStaleExportCacheFromAPI(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "")
	fake.Add("lvm", 0, "")
	fake.Add("nbd-client", 0, "Connected /dev/nbd7")
	fake.Add("blockdev", 0, "104857600")

	createConsumerVolume(t, "vol-73-stale")
	setVolumeStatus(t, "vol-73-stale", func(v *v1alpha1.Volume) {
		v.Status.NBDExport = nodeB + "-thin-vol-73-stale"
	})
	uri := "nbd://10.73.0.1/vol-73-stale"
	createClientExport(t, nodeB+"-thin-vol-73-stale", "vol-73-stale", 100*mib, uri)

	stale := staleExportClient{Client: apiClient, mutate: func(e *v1alpha1.NBDExport) {
		e.Status.URI = "" // the cached copy predates the export start
	}}
	resetWake("vol-73-stale")

	res, err := reconcileVolumeResult(t, stale, apiClient, "vol-73-stale")
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if res.RequeueAfter != 0 {
		t.Errorf("reconcile parked (%v) although the export is live", res.RequeueAfter)
	}
	dm := joinCalls(fake, "dmsetup")
	if !strings.Contains(dm, "resume") || !strings.Contains(dm, "/dev/nbd7") {
		t.Errorf("expected the lower table to be resumed onto the live NBD device:\n%s", dm)
	}
	if e := getExport(t, nodeB+"-thin-vol-73-stale"); !slices.Contains(e.Spec.Clients, nodeA) {
		t.Errorf("export clients = %v, want %s registered from the fresh export read", e.Spec.Clients, nodeA)
	}
}

// The cached Volume no longer names any export (lost status write during
// the owner move) while a live export for this volume exists: the consumer
// must find it instead of parking forever on "waiting for NBD server".
func TestConsumerFindsLiveExportWithoutStatusName(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "")
	fake.Add("lvm", 0, "")
	fake.Add("nbd-client", 0, "Connected /dev/nbd7")
	fake.Add("blockdev", 0, "104857600")

	createConsumerVolume(t, "vol-73-find")
	createClientExport(t, nodeB+"-thin-vol-73-find", "vol-73-find", 100*mib, "nbd://10.73.0.2/vol-73-find")

	resetWake("vol-73-find")
	res, err := reconcileVolumeResult(t, apiClient, apiClient, "vol-73-find")
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if res.RequeueAfter != 0 {
		t.Errorf("reconcile parked (%v) although a live export exists", res.RequeueAfter)
	}
	if dm := joinCalls(fake, "dmsetup"); !strings.Contains(dm, "/dev/nbd7") {
		t.Errorf("expected resume onto the discovered export device:\n%s", dm)
	}
}

// A DRAINING condition that only the cached read still shows (the drain was
// already retracted) must not (re)suspend a healthy consumer stack -- the
// ordering flap that re-parked consumers after their resume had succeeded.
// A confirmed drain still suspends: the #60 semantics are unchanged.
func TestConsumerStaleDrainDoesNotResuspend(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "")
	fake.Add("lvm", 0, "")
	fake.Add("nbd-client", 0, "Connected /dev/nbd7")
	fake.Add("blockdev", 0, "104857600")
	uri := "nbd://10.73.0.3/vol-73-drain"
	fake.Add("cat", 0, uri) // /sys/block backend of the connected device

	createConsumerVolume(t, "vol-73-drain")
	setVolumeStatus(t, "vol-73-drain", func(v *v1alpha1.Volume) {
		v.Status.NBDExport = nodeB + "-thin-vol-73-drain"
	})
	createClientExport(t, nodeB+"-thin-vol-73-drain", "vol-73-drain", 100*mib, uri)

	// Attach once for real, so this node is connected and registered.
	resetWake("vol-73-drain")
	if _, err := reconcileVolumeResult(t, apiClient, apiClient, "vol-73-drain"); err != nil {
		t.Fatalf("initial attach: %v", err)
	}

	// Cached copy still shows Draining although the real export is not
	// draining any more: the stack must stay up.  In-process observable
	// signature of "stayed up": no disconnect and no reconnect (the
	// dmsetup suspend itself cannot run in unit tests because the device
	// tree probe through /proc/1/root fails without privileges).
	stale := staleExportClient{Client: apiClient, mutate: func(e *v1alpha1.NBDExport) {
		meta.SetStatusCondition(&e.Status.Conditions, metav1.Condition{
			Type: v1alpha1.NBDExportConditionDraining, Status: metav1.ConditionTrue,
			Reason: "ActivationHandoffRequested", Message: "stale cached drain",
		})
	}}
	if _, err := reconcileVolumeResult(t, stale, apiClient, "vol-73-drain"); err != nil {
		t.Fatalf("reconcile with stale drain: %v", err)
	}
	if calls := joinCalls(fake, "nbd-client"); strings.Contains(calls, "--disconnect") {
		t.Errorf("a retracted drain seen only through stale cache must not disconnect the healthy client:\n%s", calls)
	}
	if n := countConnects(fake); n != 1 {
		t.Errorf("the healthy client must keep its existing connection, connects = %d, want 1", n)
	}

	// A drain that the API server confirms keeps the #60 behavior:
	// quiesce (suspend where the device tree is visible), disconnect,
	// and park with a bounded guaranteed wake.
	export := getExport(t, nodeB+"-thin-vol-73-drain")
	meta.SetStatusCondition(&export.Status.Conditions, metav1.Condition{
		Type: v1alpha1.NBDExportConditionDraining, Status: metav1.ConditionTrue,
		Reason: "ActivationHandoffRequested", Message: "real drain",
	})
	if err := apiClient.Status().Update(context.Background(), export); err != nil {
		t.Fatal(err)
	}
	res, err := reconcileVolumeResult(t, apiClient, apiClient, "vol-73-drain")
	if err != nil {
		t.Fatalf("reconcile with confirmed drain: %v", err)
	}
	if calls := joinCalls(fake, "nbd-client"); !strings.Contains(calls, "--disconnect") {
		t.Errorf("a confirmed drain must disconnect the client:\n%s", calls)
	}
	if res.RequeueAfter < node.WakeIntervalMin || res.RequeueAfter > node.WakeIntervalMax {
		t.Errorf("post-drain park RequeueAfter = %v, want within [%v, %v]",
			res.RequeueAfter, node.WakeIntervalMin, node.WakeIntervalMax)
	}
}

// countConnects counts actual nbd-client connect calls (the disconnect
// calls share the binary).
func countConnects(fake *fakeexec.Fake) int {
	n := 0
	for _, args := range fake.Calls("nbd-client") {
		if !slices.Contains(args, "--disconnect") {
			n++
		}
	}
	return n
}
