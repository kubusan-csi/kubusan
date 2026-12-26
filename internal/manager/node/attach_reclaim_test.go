// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

const (
	sweepNodeB = "node-b"
	sweepVg    = "vg0"
)

// fakeFreeDmDevice answers the open-count guard every reclaim pass runs into
// (issue #44 follow-up).  Unit tests have no host device tree, and the
// sweep may only strip an entry it positively knows is not open, so reclaim
// tests state that the device is absent - which is what a node that has
// already detached the volume reports.
func fakeFreeDmDevice(t *testing.T) {
	t.Helper()
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 1, "Device not found.")
}

// resetSweepState pins the sweep's clock and tunables and guarantees the
// package-level state does not leak between tests.
func resetSweepState(t *testing.T, base time.Time, grace time.Duration) (advance func(time.Duration)) {
	oldInterval, oldGrace, oldNow := staleAttachScanInterval, staleAttachGrace, staleAttachNow
	clock := base
	t.Cleanup(func() {
		staleAttachScanInterval, staleAttachGrace, staleAttachNow = oldInterval, oldGrace, oldNow
		lastStaleAttachScan.Delete(staleAttachScanKey)
		staleAttachFirstSeen.Range(func(k, _ any) bool { staleAttachFirstSeen.Delete(k); return true })
	})
	staleAttachScanInterval = 5 * time.Minute
	staleAttachGrace = grace
	staleAttachNow = func() time.Time { return clock }
	return func(d time.Duration) { clock = clock.Add(d) }
}

func sweepTestVolume(name string, attachTo []string, annotations map[string]string) *v1alpha1.Volume {
	return &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace, Annotations: annotations},
		Spec: v1alpha1.VolumeSpec{
			VgName:        sweepVg,
			AttachToNodes: attachTo,
		},
	}
}

func sweepTestPod(namespace, name, nodeName, claim string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: corev1.PodSpec{
			NodeName: nodeName,
			Volumes: []corev1.Volume{{
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
				},
			}},
		},
	}
}

func sweepTestPV(name, claimNamespace, claimName, handle string) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: claimNamespace, Name: claimName},
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{VolumeHandle: handle},
			},
		},
	}
}

// sweepFakeClient builds one fake client usable as both the local and the
// cluster client: Volume CRs plus the pod-usage chain objects, with the
// spec.nodeName index the predicate's field selector needs (the API server
// serves that selector natively in production).
func sweepFakeClient(objs ...client.Object) *crfake.ClientBuilder {
	return crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(objs...).
		WithIndex(&corev1.Pod{}, "spec.nodeName", func(o client.Object) []string {
			if p, ok := o.(*corev1.Pod); ok && p.Spec.NodeName != "" {
				return []string{p.Spec.NodeName}
			}
			return nil
		})
}

func getSweepVolume(t *testing.T, c client.Client, name string) *v1alpha1.Volume {
	t.Helper()
	vol := &v1alpha1.Volume{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Namespace: config.Namespace, Name: name}, vol); err != nil {
		t.Fatalf("get Volume %s: %v", name, err)
	}
	return vol
}

func setStaleSinceForTest(ctx context.Context, c client.Client, name string, since time.Time) error {
	vol := &v1alpha1.Volume{}
	key := types.NamespacedName{Namespace: config.Namespace, Name: name}
	if err := c.Get(ctx, key, vol); err != nil {
		return err
	}
	if vol.Annotations == nil {
		vol.Annotations = map[string]string{}
	}
	vol.Annotations[config.StaleAttachSinceAnnotation] = since.Format(time.RFC3339)
	return c.Update(ctx, vol)
}

func drainSweepEvents(rec *record.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func TestDecideStaleAttach(t *testing.T) {
	grace := 10 * time.Minute
	tests := []struct {
		name string
		in   staleAttachInput
		want staleAttachAction
	}{
		{
			name: "pod uses the volume here: keep",
			in:   staleAttachInput{InUse: true, SeenBefore: true, Annotated: true, Age: time.Hour, Grace: grace},
			want: staleAttachKeep,
		},
		{
			// The single-pass guard: a doctored or stale annotation must
			// never allow reclaim without a second observing pass.
			name: "first observation, old annotation: mark only",
			in:   staleAttachInput{SeenBefore: false, Annotated: true, Age: 2 * grace, Grace: grace},
			want: staleAttachMark,
		},
		{
			// Lost timestamp restarts the clock instead of trusting
			// its absence.
			name: "seen before but annotation missing: mark only",
			in:   staleAttachInput{SeenBefore: true, Annotated: false, Grace: grace},
			want: staleAttachMark,
		},
		{
			name: "seen before, annotation younger than grace: wait",
			in:   staleAttachInput{SeenBefore: true, Annotated: true, Age: grace - time.Second, Grace: grace},
			want: staleAttachWait,
		},
		{
			name: "seen before, past grace: reclaim",
			in:   staleAttachInput{SeenBefore: true, Annotated: true, Age: grace, Grace: grace},
			want: staleAttachReclaim,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := decideStaleAttach(tc.in); got != tc.want {
				t.Errorf("decideStaleAttach() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestStaleKubeletMounts(t *testing.T) {
	mountinfo := strings.Join([]string{
		// globalmount (+ a submount below it) and a zombie pod bind of
		// the volume's device (253:7), plus an unrelated device and a
		// manual mount outside the kubelet root.
		"101 22 253:7 / /var/lib/kubelet/plugins/kubernetes.io/csi/kubusan.io/hash123/globalmount rw - ext4 /dev/mapper/x rw",
		"102 101 253:7 / /var/lib/kubelet/plugins/kubernetes.io/csi/kubusan.io/hash123/globalmount/sub rw - ext4 /dev/mapper/x rw",
		"103 22 253:7 / /var/lib/kubelet/pods/uid-1/volumes/kubernetes.io~csi/pvc-a/mount rw - ext4 /dev/mapper/x rw",
		"104 22 253:9 / /var/lib/kubelet/plugins/kubernetes.io/csi/kubusan.io/other/globalmount rw - ext4 /dev/mapper/y rw",
		"105 22 253:7 / /mnt/manual rw - ext4 /dev/mapper/x rw",
		"malformed line",
	}, "\n")

	got := staleKubeletMounts(mountinfo, "253:7", "/var/lib/kubelet")
	if len(got) != 3 {
		t.Fatalf("staleKubeletMounts() = %v, want 3 kubelet mounts", got)
	}
	// Descendants before ancestors, so unmounts take the submount before
	// the global mount it holds busy.
	sub := "/var/lib/kubelet/plugins/kubernetes.io/csi/kubusan.io/hash123/globalmount/sub"
	global := "/var/lib/kubelet/plugins/kubernetes.io/csi/kubusan.io/hash123/globalmount"
	if slices.Index(got, sub) > slices.Index(got, global) {
		t.Errorf("submount must be unmounted before its ancestor: %v", got)
	}
	if !slices.Contains(got, "/var/lib/kubelet/pods/uid-1/volumes/kubernetes.io~csi/pvc-a/mount") {
		t.Errorf("zombie pod bind missing from %v", got)
	}
	for _, unwanted := range []string{"/mnt/manual", "/var/lib/kubelet/plugins/kubernetes.io/csi/kubusan.io/other/globalmount"} {
		if slices.Contains(got, unwanted) {
			t.Errorf("unrelated mount %s not filtered out of %v", unwanted, got)
		}
	}
}

func TestScanStaleAttachReclaimsAfterSecondPass(t *testing.T) {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	advance := resetSweepState(t, base, 10*time.Minute)
	fakeFreeDmDevice(t)

	vol := sweepTestVolume("pvc-wedged", []string{sweepNodeB, config.LocalNodeName}, nil)
	// The only pod using the volume lives on another node: the local entry
	// is still stale.
	c := sweepFakeClient(vol, sweepTestPod("default", "other-pod", sweepNodeB, "data")).Build()
	rec := record.NewFakeRecorder(32)
	ctx := context.Background()

	// Pass 1: first observation. Entry must survive; the annotation gets
	// stamped; nothing is emitted.
	if pending := scanStaleAttach(ctx, c, c, rec); !pending {
		t.Error("pass 1 should report a pending observation")
	}
	got := getSweepVolume(t, c, "pvc-wedged")
	if !slices.Contains(got.Spec.AttachToNodes, config.LocalNodeName) {
		t.Fatalf("single-pass volume lost its entry: %v", got.Spec.AttachToNodes)
	}
	if stamp := got.Annotations[config.StaleAttachSinceAnnotation]; stamp != base.Format(time.RFC3339) {
		t.Errorf("annotation = %q, want %q", stamp, base.Format(time.RFC3339))
	}
	if events := drainSweepEvents(rec); len(events) != 0 {
		t.Errorf("pass 1 emitted events: %v", events)
	}

	// Still within the grace period on the second pass: wait, keep.
	advance(9 * time.Minute)
	if pending := scanStaleAttach(ctx, c, c, rec); !pending {
		t.Error("grace period should still be pending")
	}
	if got := getSweepVolume(t, c, "pvc-wedged"); !slices.Contains(got.Spec.AttachToNodes, config.LocalNodeName) {
		t.Fatal("entry removed inside the grace period")
	}

	// Past the grace period on a confirming pass: reclaim. The non-local
	// entry must be untouched and the annotation cleared.
	advance(2 * time.Minute)
	if pending := scanStaleAttach(ctx, c, c, rec); pending {
		t.Error("reclaim should clear the pending state")
	}
	got = getSweepVolume(t, c, "pvc-wedged")
	if slices.Contains(got.Spec.AttachToNodes, config.LocalNodeName) {
		t.Errorf("stale entry not removed: %v", got.Spec.AttachToNodes)
	}
	if !slices.Contains(got.Spec.AttachToNodes, sweepNodeB) {
		t.Errorf("another node's entry was touched: %v", got.Spec.AttachToNodes)
	}
	if _, ok := got.Annotations[config.StaleAttachSinceAnnotation]; ok {
		t.Error("observation annotation was not removed with the reclaim")
	}
	if _, seen := staleAttachFirstSeen.Load("pvc-wedged"); seen {
		t.Error("first-seen entry was not removed after the reclaim")
	}
	var reclaimedEvents int
	for _, e := range drainSweepEvents(rec) {
		if strings.Contains(e, "ReclaimedStaleAttach") {
			reclaimedEvents++
			if !strings.Contains(e, config.LocalNodeName) || !strings.Contains(e, "Warning") {
				t.Errorf("unexpected reclaim event: %s", e)
			}
		}
	}
	if reclaimedEvents != 1 {
		t.Errorf("got %d ReclaimedStaleAttach events, want 1", reclaimedEvents)
	}
}

func TestScanStaleAttachKeepsVolumeInUseByPodChain(t *testing.T) {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	advance := resetSweepState(t, base, 10*time.Minute)
	stale := base.Add(-time.Hour).Format(time.RFC3339)

	vol := sweepTestVolume("pvc-used", []string{config.LocalNodeName},
		map[string]string{config.StaleAttachSinceAnnotation: stale})
	// A pre-existing observation, then the pod (chain) comes back: keep,
	// and the annotation + first-seen entry must be reset.
	staleAttachFirstSeen.Store("pvc-used", base.Add(-time.Hour))

	c := sweepFakeClient(
		vol,
		sweepTestPod("default", "consumer", config.LocalNodeName, "data1"),
		sweepTestPV("pv-used", "default", "data1", "pvc-used"),
	).Build()
	rec := record.NewFakeRecorder(32)

	advance(11 * time.Minute)
	if pending := scanStaleAttach(context.Background(), c, c, rec); pending {
		t.Error("an in-use volume should not stay pending")
	}
	got := getSweepVolume(t, c, "pvc-used")
	if !slices.Contains(got.Spec.AttachToNodes, config.LocalNodeName) {
		t.Errorf("in-use entry was removed: %v", got.Spec.AttachToNodes)
	}
	if _, ok := got.Annotations[config.StaleAttachSinceAnnotation]; ok {
		t.Error("in-use volume kept its stale observation annotation")
	}
	if _, seen := staleAttachFirstSeen.Load("pvc-used"); seen {
		t.Error("in-use volume kept its first-seen entry")
	}
	// Issue #484: the recovery of a previously observed stale attach is
	// told once on the CR - the clear of the annotation is the state
	// transition this Normal event marks.
	events := drainSweepEvents(rec)
	if len(events) != 1 ||
		!strings.Contains(events[0], "Normal") ||
		!strings.Contains(events[0], EventReasonStaleAttachInUseAgain) {
		t.Errorf("in-use recovery must produce exactly one %s Normal event, got: %v",
			EventReasonStaleAttachInUseAgain, events)
	}
}

func TestScanStaleAttachApiErrorAssumesInUse(t *testing.T) {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	advance := resetSweepState(t, base, 10*time.Minute)
	stale := base.Add(-time.Hour).Format(time.RFC3339)

	vol := sweepTestVolume("pvc-unsure", []string{config.LocalNodeName},
		map[string]string{config.StaleAttachSinceAnnotation: stale})
	staleAttachFirstSeen.Store("pvc-unsure", base.Add(-time.Hour))

	c := sweepFakeClient(vol).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.PodList); ok {
				return errors.New("pods is forbidden")
			}
			return c.List(ctx, list, opts...)
		},
	}).Build()
	rec := record.NewFakeRecorder(32)

	advance(11 * time.Minute)
	if pending := scanStaleAttach(context.Background(), c, c, rec); !pending {
		t.Error("an API-error pass must keep the pending state")
	}
	got := getSweepVolume(t, c, "pvc-unsure")
	if !slices.Contains(got.Spec.AttachToNodes, config.LocalNodeName) {
		t.Errorf("entry reclaimed despite the API error: %v", got.Spec.AttachToNodes)
	}
	if events := drainSweepEvents(rec); len(events) != 0 {
		t.Errorf("API-error pass produced events: %v", events)
	}
}

func TestScanStaleAttachReclaimsDeletingCr(t *testing.T) {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	advance := resetSweepState(t, base, 10*time.Minute)
	fakeFreeDmDevice(t)
	ctx := context.Background()

	c := sweepFakeClient().Build()
	// Wedged-DeleteVolume case: deletion in progress (finalizer holds the
	// object), attachToNodes still names this node.
	vol := sweepTestVolume("pvc-deleting", []string{config.LocalNodeName}, nil)
	vol.Finalizers = []string{"kubusan.io/test"}
	if err := c.Create(ctx, vol); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, vol); err != nil {
		t.Fatal(err)
	}
	if err := setStaleSinceForTest(ctx, c, "pvc-deleting", base.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	staleAttachFirstSeen.Store("pvc-deleting", base.Add(-time.Hour))
	rec := record.NewFakeRecorder(32)

	advance(11 * time.Minute)
	if pending := scanStaleAttach(ctx, c, c, rec); pending {
		t.Error("reclaim of the deleting CR should clear pending")
	}
	got := getSweepVolume(t, c, "pvc-deleting")
	if got.DeletionTimestamp == nil {
		t.Error("test fixture lost its deletion timestamp")
	}
	if slices.Contains(got.Spec.AttachToNodes, config.LocalNodeName) {
		t.Errorf("stale entry on the deleting CR was not reclaimed: %v", got.Spec.AttachToNodes)
	}
	var reclaimed bool
	for _, e := range drainSweepEvents(rec) {
		reclaimed = reclaimed || strings.Contains(e, "ReclaimedStaleAttach")
	}
	if !reclaimed {
		t.Error("no ReclaimedStaleAttach event for the deleting CR")
	}
}

func TestScanStaleAttachConflictRetriesNextPass(t *testing.T) {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	advance := resetSweepState(t, base, 10*time.Minute)
	fakeFreeDmDevice(t)
	stale := base.Add(-time.Hour).Format(time.RFC3339)

	vol := sweepTestVolume("pvc-conflict", []string{config.LocalNodeName},
		map[string]string{config.StaleAttachSinceAnnotation: stale})
	staleAttachFirstSeen.Store("pvc-conflict", base.Add(-time.Hour))

	var failedOnce bool
	c := sweepFakeClient(vol).WithInterceptorFuncs(interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*v1alpha1.Volume); ok && !failedOnce {
				failedOnce = true
				return apierrors.NewConflict(schema.GroupResource{Resource: "volumes"}, "pvc-conflict",
					errors.New("please retry"))
			}
			return c.Update(ctx, obj, opts...)
		},
	}).Build()
	rec := record.NewFakeRecorder(32)
	ctx := context.Background()

	// Pass with the conflict: nothing removed, observation kept.
	advance(11 * time.Minute)
	if pending := scanStaleAttach(ctx, c, c, rec); !pending {
		t.Error("a conflicted reclaim must stay pending for the next pass")
	}
	if got := getSweepVolume(t, c, "pvc-conflict"); !slices.Contains(got.Spec.AttachToNodes, config.LocalNodeName) {
		t.Fatal("entry removed despite the update conflict")
	}
	if _, seen := staleAttachFirstSeen.Load("pvc-conflict"); !seen {
		t.Error("first-seen entry was dropped on conflict")
	}
	if events := drainSweepEvents(rec); len(events) != 0 {
		t.Errorf("conflicted pass emitted events: %v", events)
	}

	// Next pass (predicate re-confirmed, conflict gone): reclaim succeeds.
	advance(5 * time.Minute)
	if pending := scanStaleAttach(ctx, c, c, rec); pending {
		t.Error("retry pass should have reclaimed")
	}
	if got := getSweepVolume(t, c, "pvc-conflict"); slices.Contains(got.Spec.AttachToNodes, config.LocalNodeName) {
		t.Errorf("entry not removed after conflict retry: %v", got.Spec.AttachToNodes)
	}
}

func TestScanStaleAttachDropsStateForGoneCandidates(t *testing.T) {
	resetSweepState(t, time.Now(), 10*time.Minute)

	// Volume detached normally between passes: its in-memory observation
	// must not linger.
	vol := sweepTestVolume("pvc-gone", []string{sweepNodeB}, nil)
	staleAttachFirstSeen.Store("pvc-gone", time.Now())
	c := sweepFakeClient(vol).Build()
	if pending := scanStaleAttach(context.Background(), c, c, record.NewFakeRecorder(4)); pending {
		t.Error("nothing should be pending")
	}
	if _, seen := staleAttachFirstSeen.Load("pvc-gone"); seen {
		t.Error("observation for a non-candidate volume was not dropped")
	}
}

func TestMaybeSweepStaleAttachNilClusterClient(t *testing.T) {
	resetSweepState(t, time.Now(), time.Minute)
	if d := maybeSweepStaleAttach(context.Background(), nil, nil, nil); d != 0 {
		t.Errorf("nil ClusterClient should disable the sweep, got requeue %v", d)
	}
}

func TestMaybeSweepStaleAttachThrottles(t *testing.T) {
	base := time.Now()
	resetSweepState(t, base, time.Minute)

	var podLists int
	c := sweepFakeClient().WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.PodList); ok {
				podLists++
			}
			return c.List(ctx, list, opts...)
		},
	}).Build()

	if d := maybeSweepStaleAttach(context.Background(), c, c, record.NewFakeRecorder(4)); d != 0 {
		t.Errorf("first pass should run and leave nothing pending, got %v", d)
	}
	// Within the interval: second call is throttled and reports the wait.
	d := maybeSweepStaleAttach(context.Background(), c, c, record.NewFakeRecorder(4))
	if d <= 0 || d > 5*time.Minute {
		t.Errorf("throttled call should report the remaining interval, got %v", d)
	}
	if podLists != 1 {
		t.Errorf("predicate ran %d times within the interval, want 1", podLists)
	}
}

// --- generic ephemeral inline volumes (issue #44 follow-up) ---------------

// sweepTestEphemeralPod mirrors what a pod with a generic ephemeral inline
// volume looks like: no .persistentVolumeClaim anywhere, only the
// .ephemeral template.  kubelet and the ephemeral-claim controller resolve it
// to the claim "<pod name>-<volume name>" in the pod's namespace.
func sweepTestEphemeralPod(namespace, name, nodeName, volumeName string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: corev1.PodSpec{
			NodeName: nodeName,
			Volumes: []corev1.Volume{{
				Name: volumeName,
				VolumeSource: corev1.VolumeSource{
					Ephemeral: &corev1.EphemeralVolumeSource{
						VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{},
					},
				},
			}},
		},
	}
}

// An ephemeral volume's CSI handle is external-provisioner's own name for the
// generated claim, so nothing in the pod spells out the Volume CR name.  The
// claim prediction must close the chain anyway: the live volume stays staged.
func TestScanStaleAttachKeepsGenericEphemeralVolume(t *testing.T) {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	advance := resetSweepState(t, base, 10*time.Minute)
	fakeFreeDmDevice(t)
	stale := base.Add(-time.Hour).Format(time.RFC3339)

	// The handle of the ephemeral volume: what CreateVolume was asked for.
	const handle = "pvc-9b2f3d4e-5a6b-7c8d-9e0f-1a2b3c4d5e6f"
	vol := sweepTestVolume(handle, []string{config.LocalNodeName},
		map[string]string{config.StaleAttachSinceAnnotation: stale})
	staleAttachFirstSeen.Store(handle, base.Add(-time.Hour))

	c := sweepFakeClient(
		vol,
		sweepTestEphemeralPod("default", "vm-0", config.LocalNodeName, "scratch"),
		// The claim the ephemeral volume owns, and the PV bound to it.
		sweepTestPV("pv-ephemeral", "default", "vm-0-scratch", handle),
	).Build()
	rec := record.NewFakeRecorder(32)

	advance(11 * time.Minute)
	if pending := scanStaleAttach(context.Background(), c, c, rec); pending {
		t.Error("a volume its pod's ephemeral source uses must not stay pending")
	}
	got := getSweepVolume(t, c, handle)
	if !slices.Contains(got.Spec.AttachToNodes, config.LocalNodeName) {
		t.Errorf("the live ephemeral volume was un-staged: %v", got.Spec.AttachToNodes)
	}
	if _, ok := got.Annotations[config.StaleAttachSinceAnnotation]; ok {
		t.Error("the ephemeral volume kept its stale observation")
	}
	// Issue #484: exactly the one recovery Normal for the cleared
	// observation - and nothing else.
	events := drainSweepEvents(rec)
	if len(events) != 1 || !strings.Contains(events[0], EventReasonStaleAttachInUseAgain) {
		t.Errorf("events for a volume in use: %v", events)
	}
}

// The same chain, once the pod is gone: the ephemeral volume is genuinely
// stale and the reclaim proceeds (this is what the retention and
// open-count guards must not break).
func TestScanStaleAttachReclaimsGoneEphemeralVolume(t *testing.T) {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	advance := resetSweepState(t, base, 10*time.Minute)
	fakeFreeDmDevice(t)
	ctx := context.Background()

	const handle = "pvc-9b2f3d4e-5a6b-7c8d-9e0f-1a2b3c4d5e6f"
	pod := sweepTestEphemeralPod("default", "vm-0", config.LocalNodeName, "scratch")
	c := sweepFakeClient(
		sweepTestVolume(handle, []string{config.LocalNodeName}, nil),
		pod,
		sweepTestPV("pv-ephemeral", "default", "vm-0-scratch", handle),
	).Build()

	// Pass 1: the pod is there, so the volume is in use.
	if pending := scanStaleAttach(ctx, c, c, record.NewFakeRecorder(32)); pending {
		t.Error("nothing should be pending while the ephemeral pod uses the volume")
	}
	if got := getSweepVolume(t, c, handle); !slices.Contains(got.Spec.AttachToNodes, config.LocalNodeName) {
		t.Fatal("the entry went away while the pod was alive")
	}

	// The pod is deleted; its PV lingers for a moment.  The first stale pass
	// may only record the observation.
	if err := c.Delete(ctx, pod); err != nil {
		t.Fatal(err)
	}
	advance(time.Minute)
	if pending := scanStaleAttach(ctx, c, c, record.NewFakeRecorder(32)); !pending {
		t.Error("the first stale pass must record the observation and stay pending")
	}
	if got := getSweepVolume(t, c, handle); !slices.Contains(got.Spec.AttachToNodes, config.LocalNodeName) {
		t.Fatal("the entry went away on a single stale pass")
	}

	// Past the grace period, with the pod still gone: reclaim.
	advance(11 * time.Minute)
	if pending := scanStaleAttach(ctx, c, c, record.NewFakeRecorder(32)); pending {
		t.Error("the reclaim of the gone ephemeral volume should clear pending")
	}
	if got := getSweepVolume(t, c, handle); slices.Contains(got.Spec.AttachToNodes, config.LocalNodeName) {
		t.Errorf("the stale ephemeral entry was not reclaimed: %v", got.Spec.AttachToNodes)
	}
}

// --- open-count guard (issue #44 follow-up) -------------------------------

// Whatever the pod chain says, a device that is open on this host right now is
// in use: the entry, its observation and the pending state are all kept, and
// nothing is unmounted or stripped.
func TestScanStaleAttachOpenCountVetoesReclaim(t *testing.T) {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	advance := resetSweepState(t, base, 10*time.Minute)
	fake := fakeexec.New(t)
	fake.Add("dmsetup", 0, "1")
	stale := base.Add(-time.Hour).Format(time.RFC3339)

	vol := sweepTestVolume("pvc-open", []string{config.LocalNodeName},
		map[string]string{config.StaleAttachSinceAnnotation: stale})
	staleAttachFirstSeen.Store("pvc-open", base.Add(-time.Hour))

	c := sweepFakeClient(vol).Build()
	rec := record.NewFakeRecorder(32)

	advance(11 * time.Minute)
	if pending := scanStaleAttach(context.Background(), c, c, rec); !pending {
		t.Error("a veto must keep the pass pending for the next one")
	}
	got := getSweepVolume(t, c, "pvc-open")
	if !slices.Contains(got.Spec.AttachToNodes, config.LocalNodeName) {
		t.Errorf("the entry was stripped despite the open device: %v", got.Spec.AttachToNodes)
	}
	if got.Annotations[config.StaleAttachSinceAnnotation] != stale {
		t.Error("the observation was cleared by a vetoed pass")
	}
	if events := drainSweepEvents(rec); len(events) != 0 {
		t.Errorf("a veto emitted events: %v", events)
	}
	var asked bool
	for _, args := range fake.Calls("dmsetup") {
		if strings.HasSuffix(strings.Join(args, " "), "--options open kubusan-upper-pvc-open") {
			asked = true
		}
	}
	if !asked {
		t.Error("the sweep did not ask about the volume's own upper wrapper")
	}
}

// An open count that cannot be read is not an open count of zero.
func TestScanStaleAttachOpenCountErrorVetoesReclaim(t *testing.T) {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	advance := resetSweepState(t, base, 10*time.Minute)
	fake := fakeexec.New(t)
	fake.AddWithStderr("dmsetup", 1, "", "Command failed while scanning procfs")
	stale := base.Add(-time.Hour).Format(time.RFC3339)

	vol := sweepTestVolume("pvc-unsure-open", []string{config.LocalNodeName},
		map[string]string{config.StaleAttachSinceAnnotation: stale})
	staleAttachFirstSeen.Store("pvc-unsure-open", base.Add(-time.Hour))

	c := sweepFakeClient(vol).Build()
	rec := record.NewFakeRecorder(32)

	advance(11 * time.Minute)
	if pending := scanStaleAttach(context.Background(), c, c, rec); !pending {
		t.Error("an unreadable open count must keep the pass pending")
	}
	if got := getSweepVolume(t, c, "pvc-unsure-open"); !slices.Contains(got.Spec.AttachToNodes, config.LocalNodeName) {
		t.Errorf("the entry was reclaimed on an unreadable open count: %v", got.Spec.AttachToNodes)
	}
	if events := drainSweepEvents(rec); len(events) != 0 {
		t.Errorf("a veto emitted events: %v", events)
	}
}
