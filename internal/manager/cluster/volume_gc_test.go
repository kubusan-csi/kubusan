// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

const (
	gcTestClaim  = "default/smoke-thin"
	gcTestVolume = "pvc-30429fac-9f77-480c-8b6d-3c3c5da072dc"
)

// gcTestNow is the frozen sweep clock; the leaked fixture is created an hour
// before it, well outside the grace period.
var gcTestNow = time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)

// freezeGcClock pins the sweep clock and the manager-instance epoch (issue
// #568: the frozen instance began observing two hours ago, well before the
// fixtures) and opens the throttle for the test.
func freezeGcClock(t *testing.T, now time.Time) {
	t.Helper()
	oldClock := gcNow
	oldEpoch := observationEpochStart
	gcNow = func() time.Time { return now }
	observationEpochStart = now.Add(-2 * time.Hour)
	lastVolumeCrGcScan.Delete(gcScanKey)
	t.Cleanup(func() {
		gcNow = oldClock
		observationEpochStart = oldEpoch
		lastVolumeCrGcScan.Delete(gcScanKey)
	})
}

// leakedCr builds the fixture of issue #39: a provisioned Volume CR whose
// claim and PV are both gone.
func leakedCr(name string, mutate func(*v1alpha1.Volume)) *v1alpha1.Volume {
	volume := &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: config.Namespace,
			Annotations: map[string]string{
				config.ClaimRefAnnotation: gcTestClaim,
				// Issue #568: provisioned storage whose never-bound
				// chain the (frozen) current observer can credit.
				// Tests for the conservative branch override or delete
				// the value.
				config.PvObservationAnnotation: config.PvObservationSeenPrefix +
					gcTestNow.Add(-time.Hour).Format(time.RFC3339),
			},
			CreationTimestamp: metav1.Time{Time: gcTestNow.Add(-time.Hour)},
		},
		Spec: v1alpha1.VolumeSpec{
			VgName:      "vg0",
			Mode:        v1alpha1.VolumeModeThin,
			WipePolicy:  v1alpha1.VolumeWipePolicyFull,
			Type:        v1alpha1.VolumeType{Block: &v1alpha1.VolumeTypeBlock{}},
			Contents:    v1alpha1.VolumeContents{ContentsType: v1alpha1.VolumeContentsTypeEmpty},
			AccessModes: []v1alpha1.VolumeAccessMode{v1alpha1.VolumeAccessModeSingleNodeMultiWriter},
			SizeBytes:   100 << 20,
		},
	}
	if mutate != nil {
		mutate(volume)
	}
	return volume
}

func claimPvc(namespace, name string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
	}
}

// abandonedCr is the leaked fixture of issue #39 (under gcTestVolume) as a
// LATER sweep pass sees it (issue #308): an earlier pass already recorded
// the durable absence, aged past the gone grace, so this pass may delete
// under preconditions.  The mutate runs last and can overwrite the record
// (wait/ambiguous cases).
func abandonedCr(mutate func(*v1alpha1.Volume)) *v1alpha1.Volume {
	return leakedCr(gcTestVolume, func(v *v1alpha1.Volume) {
		v.Annotations[config.PvGoneSinceAnnotation] =
			gcTestNow.Add(-volumeCrGcGracePeriod - time.Minute).Format(time.RFC3339)
		if mutate != nil {
			mutate(v)
		}
	})
}

func boundPv(name, volumeHandle, claimNamespace, claimName string) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{VolumeHandle: volumeHandle},
			},
			ClaimRef: &corev1.ObjectReference{
				Kind:       "PersistentVolumeClaim",
				Namespace:  claimNamespace,
				Name:       claimName,
				APIVersion: "v1",
			},
		},
	}
}

func drainer(t *testing.T, rec *record.FakeRecorder) []string {
	t.Helper()
	var events []string
	for {
		select {
		case event := <-rec.Events:
			events = append(events, event)
		default:
			return events
		}
	}
}

func exists(c client.Client, obj client.Object) bool {
	err := c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj)
	return err == nil
}

// --- pure predicate ----------------------------------------------------

func TestDecideAbandonedVolumeCr(t *testing.T) {
	base := func(mutate func(*abandonedInput)) abandonedInput {
		in := abandonedInput{
			Name:         gcTestVolume,
			ClaimRef:     gcTestClaim,
			CreationTime: gcTestNow.Add(-time.Hour),
			Now:          gcTestNow,
			GracePeriod:  15 * time.Minute,
		}
		if mutate != nil {
			mutate(&in)
		}
		return in
	}

	tests := []struct {
		name    string
		in      abandonedInput
		want    bool
		whyHint string // for keeps: a substring the reason must contain
	}{
		{
			name: "provisioned cr with no claim and no pv: reclaim",
			in:   base(nil),
			want: true,
		},
		{
			name:    "younger than the grace period: keep",
			in:      base(func(in *abandonedInput) { in.CreationTime = gcTestNow.Add(-10 * time.Minute) }),
			want:    false,
			whyHint: "grace period",
		},
		{
			name:    "no creation timestamp: keep",
			in:      base(func(in *abandonedInput) { in.CreationTime = time.Time{} }),
			want:    false,
			whyHint: "creation timestamp",
		},
		{
			name:    "without claimRef annotation: keep",
			in:      base(func(in *abandonedInput) { in.ClaimRef = "" }),
			want:    false,
			whyHint: config.ClaimRefAnnotation,
		},
		{
			name:    "claiming pvc still exists: keep",
			in:      base(func(in *abandonedInput) { in.ClaimExists = true }),
			want:    false,
			whyHint: "PVC still exists",
		},
		{
			name:    "pv using this volume: keep",
			in:      base(func(in *abandonedInput) { in.PvForHandle = true }),
			want:    false,
			whyHint: "uses this volume",
		},
		{
			name:    "pv bound to the claim (pvc recreated with another volume): keep",
			in:      base(func(in *abandonedInput) { in.PvForClaim = true }),
			want:    false,
			whyHint: "bound to the claiming PVC",
		},
		{
			name:    "a past PersistentVolume observation retains the cr",
			in:      base(func(in *abandonedInput) { in.PvObserved = true }),
			want:    false,
			whyHint: "PersistentVolume was observed",
		},
		{
			name:    "still attached: keep",
			in:      base(func(in *abandonedInput) { in.AttachedNodes = 1 }),
			want:    false,
			whyHint: "attached",
		},
		{
			name:    "still staged: keep",
			in:      base(func(in *abandonedInput) { in.StagedNodes = 1 }),
			want:    false,
			whyHint: "staged",
		},
		{
			name:    "already being deleted: keep",
			in:      base(func(in *abandonedInput) { in.BeingDeleted = true }),
			want:    false,
			whyHint: "being deleted",
		},
		{
			name:    "hashed csi name: keep",
			in:      base(func(in *abandonedInput) { in.Name = "kubusan-pvc-1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d" }),
			want:    false,
			whyHint: "pvc-<uuid>",
		},
		{
			name:    "hand-written volume name: keep",
			in:      base(func(in *abandonedInput) { in.Name = "vol-manual" }),
			want:    false,
			whyHint: "pvc-<uuid>",
		},
		{
			name:    "pvc- name that is not a uuid: keep",
			in:      base(func(in *abandonedInput) { in.Name = "pvc-smoke-thin" }),
			want:    false,
			whyHint: "pvc-<uuid>",
		},
		{
			name:    "snapshot name: keep",
			in:      base(func(in *abandonedInput) { in.Name = "snapshot-30429fac-9f77-480c-8b6d-3c3c5da072dc" }),
			want:    false,
			whyHint: "pvc-<uuid>",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, why := decideAbandonedVolumeCr(tc.in)
			if got != tc.want {
				t.Errorf("decideAbandonedVolumeCr() = %v (%q), want %v", got, why, tc.want)
			}
			if tc.want && why != "" {
				t.Errorf("reclaim decision must not carry a reason, got %q", why)
			}
			if !tc.want && !strings.Contains(why, tc.whyHint) {
				t.Errorf("keep reason %q does not mention %q", why, tc.whyHint)
			}
		})
	}
}

func TestParseClaimRef(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		want        string
	}{
		{"absent", nil, ""},
		{"other annotation", map[string]string{"other": "x"}, ""},
		{"well formed", map[string]string{config.ClaimRefAnnotation: "default/thin1"}, "default/thin1"},
		{"surrounding blanks", map[string]string{config.ClaimRefAnnotation: " default/thin1\n"}, "default/thin1"},
		{"no separator", map[string]string{config.ClaimRefAnnotation: "thin1"}, ""},
		{"empty namespace", map[string]string{config.ClaimRefAnnotation: "/thin1"}, ""},
		{"empty name", map[string]string{config.ClaimRefAnnotation: "default/"}, ""},
		{"too many parts", map[string]string{config.ClaimRefAnnotation: "default/thin1/extra"}, ""},
		{"blank inside", map[string]string{config.ClaimRefAnnotation: "default two/thin1"}, ""},
		{"empty value", map[string]string{config.ClaimRefAnnotation: ""}, ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseClaimRef(tc.annotations); got != tc.want {
				t.Errorf("parseClaimRef(%v) = %q, want %q", tc.annotations, got, tc.want)
			}
		})
	}
}

// --- re-check before the delete ----------------------------------------

// TestScanAbandonedVolumeCrsRechecksRace covers the window between the scan
// and the delete: if the claim or a PersistentVolume shows up in it, the CR
// stays.  The re-check mirrors the orphan sweep's crPresent.
func TestScanAbandonedVolumeCrsRechecksRace(t *testing.T) {
	t.Run("claim reappears before the delete", func(t *testing.T) {
		freezeGcClock(t, gcTestNow)

		var pvcGets int
		c := crfake.NewClientBuilder().WithScheme(config.Scheme).
			WithObjects(abandonedCr(nil)).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
					obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
						pvcGets++
						if pvcGets > 1 {
							// The provisioner's PV create landed and the
							// kubelet recreated the claim: it exists now.
							return nil
						}
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			}).Build()

		rec := record.NewFakeRecorder(16)
		scanAbandonedVolumeCrs(context.Background(), c, rec)

		if !exists(c, leakedCr(gcTestVolume, nil)) {
			t.Error("Volume CR was deleted although its claim reappeared")
		}
		if pvcGets < 2 {
			t.Errorf("the claim was looked up %d times, want a scan lookup and a re-check", pvcGets)
		}
		if events := drainer(t, rec); len(events) != 0 {
			t.Errorf("no event may be recorded for an aborted reclaim, got %v", events)
		}
	})

	t.Run("persistent volume appears before the delete", func(t *testing.T) {
		freezeGcClock(t, gcTestNow)

		var pvLists int
		c := crfake.NewClientBuilder().WithScheme(config.Scheme).
			WithObjects(abandonedCr(nil)).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList,
					opts ...client.ListOption) error {
					if pvs, ok := list.(*corev1.PersistentVolumeList); ok {
						pvLists++
						if pvLists > 1 {
							// The provisioner wrote the PV between the scan
							// and the delete.
							pvs.Items = append(pvs.Items,
								*boundPv(gcTestVolume, gcTestVolume, "default", "smoke-thin"))
							return nil
						}
					}
					return cl.List(ctx, list, opts...)
				},
			}).Build()

		rec := record.NewFakeRecorder(16)
		scanAbandonedVolumeCrs(context.Background(), c, rec)

		if !exists(c, leakedCr(gcTestVolume, nil)) {
			t.Error("Volume CR was deleted although its PersistentVolume appeared")
		}
		if pvLists < 2 {
			t.Errorf("PersistentVolumes were listed %d times, want a scan list and a re-check", pvLists)
		}
		if events := drainer(t, rec); len(events) != 0 {
			t.Errorf("no event may be recorded for an aborted reclaim, got %v", events)
		}
	})
}

// TestScanAbandonedVolumeCrsLeavesOtherCrsAlone checks the pass is surgical:
// one leaked CR among healthy ones reclaims only the leaked one.
func TestScanAbandonedVolumeCrsLeavesOtherCrsAlone(t *testing.T) {
	freezeGcClock(t, gcTestNow)

	const (
		leaked  = "pvc-30429fac-9f77-480c-8b6d-3c3c5da072dc"
		bound   = "pvc-11111111-2222-3333-4444-555555555555"
		pending = "pvc-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		manual  = "vol-manual"
	)

	stillBound := leakedCr(bound, func(v *v1alpha1.Volume) {
		v.Annotations[config.ClaimRefAnnotation] = "app/data"
	})
	justCreated := leakedCr(pending, func(v *v1alpha1.Volume) {
		v.Annotations[config.ClaimRefAnnotation] = "app/fresh"
		v.CreationTimestamp = metav1.Time{Time: gcTestNow.Add(-time.Minute)}
	})

	c := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(
		abandonedCr(nil),
		stillBound, claimPvc("app", "data"),
		justCreated,
		leakedCr(manual, nil),
	).Build()

	rec := record.NewFakeRecorder(16)
	reclaimed := scanAbandonedVolumeCrs(context.Background(), c, rec)

	if len(reclaimed) != 1 || !reclaimed[leaked] {
		t.Errorf("reclaimed = %v, want exactly {%s}", reclaimed, leaked)
	}
	for _, name := range []string{bound, pending, manual} {
		volume := &v1alpha1.Volume{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace}}
		if !exists(c, volume) {
			t.Errorf("Volume CR %s was deleted but must have been kept", name)
		}
	}
	events := drainer(t, rec)
	if len(events) != 1 || !strings.Contains(events[0], leaked) {
		t.Errorf("events = %v, want exactly one for %s", events, leaked)
	}
}

// --- throttling --------------------------------------------------------

func TestMaybeSweepAbandonedVolumeCrsThrottles(t *testing.T) {
	now := gcTestNow
	oldClock := gcNow
	gcNow = func() time.Time { return now }
	lastVolumeCrGcScan.Delete(gcScanKey)
	t.Cleanup(func() {
		gcNow = oldClock
		lastVolumeCrGcScan.Delete(gcScanKey)
	})

	var volumeLists int
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(leakedCr(gcTestVolume, func(v *v1alpha1.Volume) {
			// Kept by the grace period: the fixture survives, so every sweep
			// can be counted by its Volume list.
			v.CreationTimestamp = metav1.Time{Time: gcTestNow}
		})).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList,
				opts ...client.ListOption) error {
				if _, ok := list.(*v1alpha1.VolumeList); ok {
					volumeLists++
				}
				return cl.List(ctx, list, opts...)
			},
		}).Build()

	if reclaimed := maybeSweepAbandonedVolumeCrs(context.Background(), c, nil); len(reclaimed) != 0 {
		t.Errorf("first sweep reclaimed %v, want nothing (the CR is young)", reclaimed)
	}
	if reclaimed := maybeSweepAbandonedVolumeCrs(context.Background(), c, nil); reclaimed != nil {
		t.Errorf("second sweep within the interval ran and returned %v, want nil", reclaimed)
	}
	if volumeLists != 1 {
		t.Errorf("Volume CRs were listed %d times within the interval, want 1", volumeLists)
	}

	// Past the interval the sweep runs again.
	now = gcTestNow.Add(volumeCrGcInterval + time.Minute)
	if reclaimed := maybeSweepAbandonedVolumeCrs(context.Background(), c, nil); reclaimed == nil {
		t.Error("sweep after the interval was throttled, want it to run")
	}
	if volumeLists != 2 {
		t.Errorf("Volume CRs were listed %d times, want 2 after the interval", volumeLists)
	}
}

// A reconciler without a cluster-scoped client cannot judge claims, so the
// sweep must simply stay out of the way.
func TestMaybeSweepAbandonedVolumeCrsWithoutClusterClient(t *testing.T) {
	freezeGcClock(t, gcTestNow)
	if reclaimed := maybeSweepAbandonedVolumeCrs(context.Background(), nil, nil); reclaimed != nil {
		t.Errorf("sweep without a cluster client returned %v, want nil", reclaimed)
	}
}

// --- reconciler wiring -------------------------------------------------

func TestVolumeReconcilerSweepsAbandonedCr(t *testing.T) {
	freezeGcClock(t, gcTestNow)

	c := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(abandonedCr(nil)).Build()
	rec := record.NewFakeRecorder(16)
	r := &VolumeReconciler{Client: c, Scheme: config.Scheme, ClusterClient: c, Recorder: rec}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{
		Name: gcTestVolume, Namespace: config.Namespace}}); err != nil {
		t.Fatalf("reconcile of a reclaimed Volume = %v, want nil", err)
	}
	if exists(c, leakedCr(gcTestVolume, nil)) {
		t.Error("the abandoned Volume CR survived the reconciler sweep")
	}
	// The reconciler must stop after reclaiming its own subject: no blob work
	// may be queued for a CR that is already gone.
	lvList := &v1alpha1.ThinPoolLvList{}
	if err := c.List(context.Background(), lvList); err != nil {
		t.Fatal(err)
	}
	if len(lvList.Items) != 0 {
		t.Errorf("reconcile created ThinPoolLv specs for a reclaimed CR: %+v", lvList.Items)
	}
	if events := drainer(t, rec); len(events) != 1 || !strings.Contains(events[0], "ReclaimedAbandonedVolumeCr") {
		t.Errorf("events = %v, want one ReclaimedAbandonedVolumeCr", events)
	}
}

// A Volume CR that a Snapshot (or an ordinary provisioning) pins with the
// driver finalizer does not vanish: the reclaim parks it with a deletion
// timestamp, and the owner of the finalizer finishes the job.
func TestVolumeReconcilerSweepParksCrWithFinalizer(t *testing.T) {
	freezeGcClock(t, gcTestNow)

	c := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(abandonedCr(func(v *v1alpha1.Volume) {
			v.Finalizers = []string{config.Finalizer}
		})).Build()
	rec := record.NewFakeRecorder(16)
	r := &VolumeReconciler{Client: c, Scheme: config.Scheme, ClusterClient: c, Recorder: rec}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{
		Name: gcTestVolume, Namespace: config.Namespace}}); err != nil {
		t.Fatalf("reconcile = %v, want nil", err)
	}

	volume := &v1alpha1.Volume{}
	if err := c.Get(context.Background(), client.ObjectKey{
		Name: gcTestVolume, Namespace: config.Namespace}, volume); err != nil {
		t.Fatalf("a finalizer-pinned Volume CR must survive its finalizer owner: %v", err)
	}
	if volume.DeletionTimestamp == nil {
		t.Error("the reclaim did not mark the finalizer-pinned CR for deletion")
	}
}

// Reconciling a healthy (young) Volume must be untouched by the sweep.
func TestVolumeReconcilerSweepKeepsYoungCr(t *testing.T) {
	freezeGcClock(t, gcTestNow)

	c := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(leakedCr(gcTestVolume, func(v *v1alpha1.Volume) {
			v.CreationTimestamp = metav1.Time{Time: gcTestNow}
		})).Build()
	r := &VolumeReconciler{Client: c, Scheme: config.Scheme, ClusterClient: c}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{
		Name: gcTestVolume, Namespace: config.Namespace}}); err != nil {
		t.Fatalf("reconcile = %v, want nil", err)
	}
	if !exists(c, leakedCr(gcTestVolume, nil)) {
		t.Error("a Volume CR younger than the grace period was reclaimed")
	}
	// The ordinary flow still ran: the thin blob manager asked for the LV.
	lvList := &v1alpha1.ThinPoolLvList{}
	if err := c.List(context.Background(), lvList); err != nil {
		t.Fatal(err)
	}
	if len(lvList.Items) != 1 {
		t.Errorf("ThinPoolLv specs = %+v, want the one for the kept Volume", lvList.Items)
	}
}

// --- scan against a client ---------------------------------------------

func TestScanAbandonedVolumeCrs(t *testing.T) {
	tests := []struct {
		name          string
		objects       []client.Object
		volumeName    string
		wantDeleted   bool
		wantEvents    map[string]int // event reason -> count
		wantGoneSince string         // "", "recorded", "cleared", or the exact raw value
		interceptors  *interceptor.Funcs
	}{
		{
			// The issue #39 fixture as a later pass sees it: the claim is
			// gone, no PV ever used the volume, and the durable absence
			// record of issue #308 has aged out, so the CR (and with it the
			// LVs it pins) goes.
			name:          "leaked cr with an aged gone-since record is reclaimed",
			objects:       []client.Object{abandonedCr(nil)},
			volumeName:    gcTestVolume,
			wantDeleted:   true,
			wantEvents:    map[string]int{"ReclaimedAbandonedVolumeCr": 1},
			wantGoneSince: gcTestNow.Add(-volumeCrGcGracePeriod - time.Minute).Format(time.RFC3339),
		},
		{
			// The KSA-03 acceptance test: the state a sweep sees after a PV
			// lived and died within one sweep gap.  A single look must never
			// delete - this pass records the absence and only reports.
			name:          "never-observed leak survives its first sweep (report-only)",
			objects:       []client.Object{leakedCr(gcTestVolume, nil)},
			volumeName:    gcTestVolume,
			wantGoneSince: "recorded",
			wantEvents:    map[string]int{"AbandonedVolumeCrSuspected": 1},
		},
		{
			// Inside the grace: the record says the absence started 5 min
			// ago, so nothing may be deleted on this pass.
			name: "absence recorded 5 minutes ago is kept",
			objects: []client.Object{abandonedCr(func(v *v1alpha1.Volume) {
				v.Annotations[config.PvGoneSinceAnnotation] = gcTestNow.Add(-5 * time.Minute).Format(time.RFC3339)
			})},
			volumeName:    gcTestVolume,
			wantGoneSince: gcTestNow.Add(-5 * time.Minute).Format(time.RFC3339),
		},
		{
			name: "an unparseable gone-since record is report-only",
			objects: []client.Object{abandonedCr(func(v *v1alpha1.Volume) {
				v.Annotations[config.PvGoneSinceAnnotation] = "yesterday"
			})},
			volumeName:    gcTestVolume,
			wantGoneSince: "yesterday", // untouched: an ambiguous report edits nothing
			wantEvents:    map[string]int{"AbandonedVolumeCrAmbiguous": 1},
		},
		{
			name: "a future-dated gone-since record is report-only",
			objects: []client.Object{abandonedCr(func(v *v1alpha1.Volume) {
				v.Annotations[config.PvGoneSinceAnnotation] = gcTestNow.Add(time.Hour).Format(time.RFC3339)
			})},
			volumeName:    gcTestVolume,
			wantGoneSince: gcTestNow.Add(time.Hour).Format(time.RFC3339),
			wantEvents:    map[string]int{"AbandonedVolumeCrAmbiguous": 1},
		},
		{
			// The record asserted a continuous absence; a PV proves that
			// false, so it must go (together with any reclaim intent) while
			// the observation retains the CR.
			name: "a live pv clears the stale gone-since record",
			objects: []client.Object{
				abandonedCr(nil),
				boundPv(gcTestVolume, gcTestVolume, "default", "smoke-thin"),
			},
			volumeName:    gcTestVolume,
			wantGoneSince: "cleared",
			wantEvents:    map[string]int{"RetainedByPvObservation": 1},
		},
		{
			name: "a reappearing claim clears the stale gone-since record",
			objects: []client.Object{
				abandonedCr(nil),
				claimPvc("default", "smoke-thin"),
			},
			volumeName:    gcTestVolume,
			wantGoneSince: "cleared",
		},
		{
			// Deleting the PV object is how an operator keeps a
			// Retain-policy volume; the annotation is what survives it.
			name: "cr retained by a past pv observation is kept",
			objects: []client.Object{leakedCr(gcTestVolume, func(v *v1alpha1.Volume) {
				v.Annotations[config.PvObservedAnnotation] = gcTestNow.Add(-time.Hour).Format(time.RFC3339)
			})},
			volumeName: gcTestVolume,
		},
		{
			name: "cr younger than the grace period is kept",
			objects: []client.Object{leakedCr(gcTestVolume, func(v *v1alpha1.Volume) {
				v.CreationTimestamp = metav1.Time{Time: gcTestNow.Add(-10 * time.Minute)}
			})},
			volumeName: gcTestVolume,
		},
		{
			name:       "cr whose pvc exists is kept",
			objects:    []client.Object{leakedCr(gcTestVolume, nil), claimPvc("default", "smoke-thin")},
			volumeName: gcTestVolume,
		},
		{
			name: "cr whose pv exists is kept",
			objects: []client.Object{
				leakedCr(gcTestVolume, nil),
				boundPv(gcTestVolume, gcTestVolume, "default", "smoke-thin"),
			},
			volumeName: gcTestVolume,
		},
		{
			// The PVC was recreated under the same name and bound to a
			// different volume: the old CR must not be blamed for it.
			name: "cr whose claim is served by another pv is kept",
			objects: []client.Object{
				leakedCr(gcTestVolume, nil),
				boundPv("pvc-11111111-2222-3333-4444-555555555555",
					"pvc-11111111-2222-3333-4444-555555555555", "default", "smoke-thin"),
			},
			volumeName: gcTestVolume,
		},
		{
			name: "cr without the claimRef annotation is kept",
			objects: []client.Object{leakedCr(gcTestVolume, func(v *v1alpha1.Volume) {
				v.Annotations = nil
			})},
			volumeName: gcTestVolume,
		},
		{
			name: "cr with a malformed claimRef is kept",
			objects: []client.Object{leakedCr(gcTestVolume, func(v *v1alpha1.Volume) {
				v.Annotations[config.ClaimRefAnnotation] = "smoke-thin"
			})},
			volumeName: gcTestVolume,
		},
		{
			name: "attached cr is kept",
			objects: []client.Object{leakedCr(gcTestVolume, func(v *v1alpha1.Volume) {
				v.Status.AttachedToNodes = []string{"node-a"}
			})},
			volumeName: gcTestVolume,
		},
		{
			name: "staged cr is kept",
			objects: []client.Object{leakedCr(gcTestVolume, func(v *v1alpha1.Volume) {
				v.Spec.AttachToNodes = []string{"node-a"}
			})},
			volumeName: gcTestVolume,
		},
		{
			// A Snapshot pins its source Volume with a finalizer, so the CR
			// is already terminating: the ordinary flow owns it, not the sweep.
			name: "cr being deleted is kept",
			objects: []client.Object{leakedCr(gcTestVolume, func(v *v1alpha1.Volume) {
				v.Finalizers = []string{config.Finalizer}
				v.DeletionTimestamp = &metav1.Time{Time: gcTestNow.Add(-time.Minute)}
			})},
			volumeName: gcTestVolume,
		},
		{
			name:       "cr with a hashed name is kept",
			objects:    []client.Object{leakedCr("kubusan-pvc-1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d", nil)},
			volumeName: "kubusan-pvc-1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d",
		},
		{
			name:       "cr created by hand is kept",
			objects:    []client.Object{leakedCr("vol-manual", nil)},
			volumeName: "vol-manual",
		},
		{
			// Uncertainty is not evidence: a failing PVC lookup keeps.
			name:       "api error while checking the pvc keeps the cr",
			objects:    []client.Object{leakedCr(gcTestVolume, nil)},
			volumeName: gcTestVolume,
			interceptors: &interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
					obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
						return errors.New("apiserver down")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			},
		},
		{
			// A failing PV lookup keeps everything, not just the candidate.
			name:       "api error while listing pvs keeps the cr",
			objects:    []client.Object{leakedCr(gcTestVolume, nil)},
			volumeName: gcTestVolume,
			interceptors: &interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList,
					opts ...client.ListOption) error {
					if _, ok := list.(*corev1.PersistentVolumeList); ok {
						return errors.New("apiserver down")
					}
					return c.List(ctx, list, opts...)
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			freezeGcClock(t, gcTestNow)

			builder := crfake.NewClientBuilder().WithScheme(config.Scheme)
			builder = builder.WithObjects(tc.objects...)
			if tc.interceptors != nil {
				builder = builder.WithInterceptorFuncs(*tc.interceptors)
			}
			c := builder.Build()

			rec := record.NewFakeRecorder(16)
			reclaimed := scanAbandonedVolumeCrs(context.Background(), c, rec)

			volume := &v1alpha1.Volume{ObjectMeta: metav1.ObjectMeta{
				Name: tc.volumeName, Namespace: config.Namespace}}
			deleted := !exists(c, volume)
			if deleted != tc.wantDeleted {
				t.Errorf("Volume deleted = %v, want %v (reclaimed=%v)", deleted, tc.wantDeleted, reclaimed)
			}
			if _, ok := reclaimed[tc.volumeName]; ok != tc.wantDeleted {
				t.Errorf("reclaimed map = %v, want presence=%v", reclaimed, tc.wantDeleted)
			}

			events := drainer(t, rec)
			for reason, want := range tc.wantEvents {
				if got := countEvents(events, reason); got != want {
					t.Errorf("got %d %s events, want %d: %v", got, reason, want, events)
				}
			}
			for _, event := range events {
				if strings.Contains(event, "ReclaimedAbandonedVolumeCr") &&
					(!strings.Contains(event, tc.volumeName) || !strings.Contains(event, gcTestClaim)) {
					t.Errorf("reclaim event does not name the volume and its claim: %s", event)
				}
			}

			if deleted {
				return // the annotations of a deleted CR prove nothing
			}
			stamp := getGcVolume(t, c, tc.volumeName).Annotations[config.PvGoneSinceAnnotation]
			switch tc.wantGoneSince {
			case "":
			case "recorded":
				if stamp == "" {
					t.Error("the first pass that saw the CR abandoned did not record the absence")
				}
			case "cleared":
				if stamp != "" {
					t.Errorf("a stale gone-since record survived: %q", stamp)
				}
			default:
				if stamp != tc.wantGoneSince {
					t.Errorf("gone-since annotation = %q, want %q", stamp, tc.wantGoneSince)
				}
			}
		})
	}
}

// --- reconcile-time stamping (issue #308, KSA-03) -------------------------

// TestVolumeReconcileStampsPvObservation closes the KSA-03 trigger on the
// observation side: a reconcile that sees the volume's PersistentVolume stamps
// the durable evidence itself, with the sweep throttled away.  A PV that lives
// and dies between two sweeps therefore only goes unrecorded if no reconcile
// at all ran while it existed - and even that survives the sweep, which is
// pinned by TestScanAbandonedVolumeCrsGoneSinceAnchorsGrace.
func TestVolumeReconcileStampsPvObservation(t *testing.T) {
	freezeGcClock(t, gcTestNow)
	// Throttle the sweep away: within this test only the reconcile's own
	// observation may write the annotation.
	lastVolumeCrGcScan.Store(gcScanKey, gcTestNow)

	c := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(
		leakedCr(gcTestVolume, func(v *v1alpha1.Volume) {
			v.CreationTimestamp = metav1.Time{Time: gcTestNow}
		}),
		boundPv(gcTestVolume, gcTestVolume, "default", "smoke-thin"),
	).Build()
	rec := record.NewFakeRecorder(16)
	r := &VolumeReconciler{Client: c, Scheme: config.Scheme, ClusterClient: c, Recorder: rec}

	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{
			Name: gcTestVolume, Namespace: config.Namespace}}); err != nil {
			t.Fatalf("reconcile with the volume's PersistentVolume present = %v, want nil", err)
		}
	}

	reconcile()
	if stamp := getGcVolume(t, c, gcTestVolume).Annotations[config.PvObservedAnnotation]; stamp != gcTestNow.Format(time.RFC3339) {
		t.Errorf("Volume annotation = %q, want %q", stamp, gcTestNow.Format(time.RFC3339))
	}
	if got := countEvents(drainer(t, rec), "RetainedByPvObservation"); got != 1 {
		t.Errorf("got %d RetainedByPvObservation events, want 1", got)
	}

	// Idempotent: the annotation already exists, so a second reconcile must
	// neither write again nor event again.
	reconcile()
	if got := countEvents(drainer(t, rec), "RetainedByPvObservation"); got != 0 {
		t.Errorf("second reconcile re-stamped: %d events", got)
	}
}

// The reconcile-time lookup is scoped to CRs the reclamation could ever judge:
// a foreign-shaped name or a missing claimRef must not cost a PV Get, and a PV
// under a foreign name must not retain anything.
func TestVolumeReconcileStampsPvObservationScope(t *testing.T) {
	tests := []struct {
		name       string
		volumeName string
		pvName     string // "" = no PV object at all
		wantStamp  bool
	}{
		{
			name:       "provisioned name with its pv: stamped",
			volumeName: gcTestVolume,
			pvName:     gcTestVolume,
			wantStamp:  true,
		},
		{
			// The reconcile looks the PV up under the CR's name (the handle);
			// a hand-written PV carrying the handle under another name is
			// invisible here - the sweep's full list remains its stamping
			// trigger.
			name:       "pv under a foreign name is not stamped",
			volumeName: gcTestVolume,
			pvName:     "static-retain-pv",
			wantStamp:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			freezeGcClock(t, gcTestNow)
			lastVolumeCrGcScan.Store(gcScanKey, gcTestNow)

			objects := []client.Object{leakedCr(tc.volumeName, func(v *v1alpha1.Volume) {
				v.CreationTimestamp = metav1.Time{Time: gcTestNow}
			})}
			if tc.pvName != "" {
				objects = append(objects, boundPv(tc.pvName, tc.volumeName, "default", "smoke-thin"))
			}
			c := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(objects...).Build()
			rec := record.NewFakeRecorder(16)
			r := &VolumeReconciler{Client: c, Scheme: config.Scheme, ClusterClient: c, Recorder: rec}

			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{
				Name: tc.volumeName, Namespace: config.Namespace}}); err != nil {
				t.Fatalf("reconcile = %v, want nil", err)
			}
			stamp := getGcVolume(t, c, tc.volumeName).Annotations[config.PvObservedAnnotation]
			if (stamp != "") != tc.wantStamp {
				t.Errorf("stamp = %q, wantStamp = %v", stamp, tc.wantStamp)
			}
		})
	}
}

// --- retention by PersistentVolume observation (issue #39 follow-up) -------

func getGcVolume(t *testing.T, c client.Client, name string) *v1alpha1.Volume {
	t.Helper()
	volume := &v1alpha1.Volume{}
	if err := c.Get(context.Background(), client.ObjectKey{
		Name: name, Namespace: config.Namespace}, volume); err != nil {
		t.Fatalf("get Volume %s: %v", name, err)
	}
	return volume
}

func countEvents(events []string, reason string) int {
	var got int
	for _, event := range events {
		if strings.Contains(event, reason) {
			got++
		}
	}
	return got
}

// TestScanAbandonedVolumeCrsStampsPvObservation pins the stamping itself: a CR
// whose PV is visible gets the annotation (once) and a loud event, while a PV
// that merely serves the same claim name proves nothing about this CR.
func TestScanAbandonedVolumeCrsStampsPvObservation(t *testing.T) {
	freezeGcClock(t, gcTestNow)

	const other = "pvc-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(
		leakedCr(gcTestVolume, nil),
		// Serves gcTestClaim but is a different volume: indirect evidence
		// only, and must not retain anything.
		boundPv("pvc-11111111-2222-3333-4444-555555555555",
			"pvc-11111111-2222-3333-4444-555555555555", "default", "smoke-thin"),
		// Directly bound: this one must be retained.
		leakedCr(other, func(v *v1alpha1.Volume) {
			v.Annotations[config.ClaimRefAnnotation] = "app/other-claim"
		}),
		boundPv(other, other, "app", "other-claim"),
	).Build()
	rec := record.NewFakeRecorder(16)

	if reclaimed := scanAbandonedVolumeCrs(context.Background(), c, rec); len(reclaimed) != 0 {
		t.Fatalf("a pass that sees PersistentVolumes reclaimed %v", reclaimed)
	}

	if stamp := getGcVolume(t, c, other).Annotations[config.PvObservedAnnotation]; stamp != gcTestNow.Format(time.RFC3339) {
		t.Errorf("bound Volume annotation = %q, want %q", stamp, gcTestNow.Format(time.RFC3339))
	}
	if stamp := getGcVolume(t, c, gcTestVolume).Annotations[config.PvObservedAnnotation]; stamp != "" {
		t.Errorf("Volume retained by a claim match alone: %q", stamp)
	}
	events := drainer(t, rec)
	if got := countEvents(events, "RetainedByPvObservation"); got != 1 {
		t.Errorf("got %d RetainedByPvObservation events, want 1: %v", got, events)
	}

	// The stamp is a one-time cost: a second pass over the same state must not
	// write or event again.
	if reclaimed := scanAbandonedVolumeCrs(context.Background(), c, rec); len(reclaimed) != 0 {
		t.Errorf("second pass reclaimed %v", reclaimed)
	}
	if events := drainer(t, rec); len(events) != 0 {
		t.Errorf("second pass emitted events: %v", events)
	}
}

// TestScanAbandonedVolumeCrsRetainsBoundThenDeletedCr is the PV-retention
// scenario: a
// Retain-policy volume is kept for reuse by deleting its PV object, which
// leaves the CR looking exactly like the leaked provisioning of issue #39.  The
// observation recorded while the PV existed must survive the PVC-absent pass.
func TestScanAbandonedVolumeCrsRetainsBoundThenDeletedCr(t *testing.T) {
	freezeGcClock(t, gcTestNow)
	ctx := context.Background()

	c := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(
		leakedCr(gcTestVolume, nil),
		claimPvc("default", "smoke-thin"),
		boundPv(gcTestVolume, gcTestVolume, "default", "smoke-thin"),
	).Build()
	rec := record.NewFakeRecorder(16)

	// Pass 1: bound, so nothing is reclaimed and the evidence is recorded.
	scanAbandonedVolumeCrs(ctx, c, rec)
	if getGcVolume(t, c, gcTestVolume).Annotations[config.PvObservedAnnotation] == "" {
		t.Fatal("the pass that saw the PersistentVolume did not record the observation")
	}
	drainer(t, rec)

	// The operator keeps the volume: the claim goes, then the PV object.
	if err := client.IgnoreNotFound(c.Delete(ctx, claimPvc("default", "smoke-thin"))); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, boundPv(gcTestVolume, gcTestVolume, "default", "smoke-thin")); err != nil {
		t.Fatal(err)
	}

	// Pass 2: no claim, no PV - the issue #39 shape. Only the observation
	// keeps the CR (and with it the Retain-policy LVs) alive.
	if reclaimed := scanAbandonedVolumeCrs(ctx, c, rec); len(reclaimed) != 0 {
		t.Errorf("the Retain-policy Volume was reclaimed: %v", reclaimed)
	}
	if !exists(c, leakedCr(gcTestVolume, nil)) {
		t.Error("Volume CR of a formerly bound Retain-policy volume is gone")
	}
	if events := drainer(t, rec); len(events) != 0 {
		t.Errorf("a kept Volume produced events: %v", events)
	}
}

// A Volume that was never bound keeps the reclaim behavior of issue #39: the
// claim-evidence exemption must not turn into amnesia about real leaks.  The
// sequence is the durable one of issue #308: the first pass that finds the
// CR abandoned records the absence and only reports, and a later pass -
// after the record has aged past the grace period - reclaims it.
func TestScanAbandonedVolumeCrsStillReclaimsNeverBoundCr(t *testing.T) {
	oldClock := gcNow
	oldEpoch := observationEpochStart
	setClock := func(ts time.Time) {
		gcNow = func() time.Time { return ts }
		lastVolumeCrGcScan.Delete(gcScanKey)
	}
	setClock(gcTestNow)
	observationEpochStart = gcTestNow.Add(-2 * time.Hour) // this instance predates the fixtures
	t.Cleanup(func() {
		gcNow = oldClock
		observationEpochStart = oldEpoch
		lastVolumeCrGcScan.Delete(gcScanKey)
	})
	ctx := context.Background()

	const other = "pvc-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(
		leakedCr(other, nil),
		// Another volume serves the same claim name: the CR under test was
		// never bound itself.
		boundPv("pvc-11111111-2222-3333-4444-555555555555",
			"pvc-11111111-2222-3333-4444-555555555555", "default", "smoke-thin"),
	).Build()
	rec := record.NewFakeRecorder(16)

	scanAbandonedVolumeCrs(ctx, c, rec)
	if stamp := getGcVolume(t, c, other).Annotations[config.PvObservedAnnotation]; stamp != "" {
		t.Fatalf("a never-bound Volume was retained by a claim match: %q", stamp)
	}
	if stamp := getGcVolume(t, c, other).Annotations[config.PvGoneSinceAnnotation]; stamp != "" {
		t.Fatalf("a CR whose claim is served by another PV was recorded as abandoned: %q", stamp)
	}
	if err := c.Delete(ctx, boundPv("pvc-11111111-2222-3333-4444-555555555555",
		"pvc-11111111-2222-3333-4444-555555555555", "default", "smoke-thin")); err != nil {
		t.Fatal(err)
	}

	// Pass 2: everything is gone now, but a single look never deletes -
	// the absence is recorded and reported (issue #308).
	if reclaimed := scanAbandonedVolumeCrs(ctx, c, rec); len(reclaimed) != 0 {
		t.Errorf("the pass that first saw the leak reclaimed %v", reclaimed)
	}
	if got := countEvents(drainer(t, rec), "AbandonedVolumeCrSuspected"); got != 1 {
		t.Fatalf("got %d Suspected events, want 1", got)
	}

	// Pass 3, still inside the gone grace: kept.
	setClock(gcTestNow.Add(volumeCrGcGracePeriod - time.Minute))
	if reclaimed := scanAbandonedVolumeCrs(ctx, c, rec); len(reclaimed) != 0 {
		t.Errorf("the leak was reclaimed inside the gone grace: %v", reclaimed)
	}
	if events := drainer(t, rec); len(events) != 0 {
		t.Errorf("the waiting pass emitted events: %v", events)
	}

	// Past the grace anchored on the record: the never-bound leak is
	// reclaimed exactly like before issue #308.
	setClock(gcTestNow.Add(volumeCrGcGracePeriod + time.Minute))
	if reclaimed := scanAbandonedVolumeCrs(ctx, c, rec); !reclaimed[other] {
		t.Errorf("the never-bound leaked Volume was not reclaimed: %v", reclaimed)
	}
	if got := countEvents(drainer(t, rec), "ReclaimedAbandonedVolumeCr"); got != 1 {
		t.Errorf("got %d reclaim events, want 1", got)
	}
}

// --- durable gone-since anchor and delete preconditions (issue #308) -------

func TestDecideGoneEvidence(t *testing.T) {
	base := func(mutate func(*goneEvidenceInput)) goneEvidenceInput {
		in := goneEvidenceInput{
			Raw:         gcTestNow.Add(-time.Hour).Format(time.RFC3339),
			Parsed:      gcTestNow.Add(-time.Hour),
			Now:         gcTestNow,
			GracePeriod: 15 * time.Minute,
		}
		if mutate != nil {
			mutate(&in)
		}
		return in
	}

	tests := []struct {
		name    string
		in      goneEvidenceInput
		want    reclaimVerdict
		whyHint string
	}{
		{
			name:    "no record yet: record the absence, do not delete",
			in:      base(func(in *goneEvidenceInput) { in.Raw = "" }),
			want:    reclaimRecord,
			whyHint: "not durably recorded",
		},
		{
			name: "aged record: proceed",
			in:   base(nil),
			want: reclaimProceed,
		},
		{
			name: "record younger than the grace period: wait",
			in: base(func(in *goneEvidenceInput) {
				in.Parsed = gcTestNow.Add(-time.Minute)
				in.Raw = in.Parsed.Format(time.RFC3339)
			}),
			want:    reclaimWait,
			whyHint: "grace period",
		},
		{
			name: "unparseable record: ambiguous",
			in: base(func(in *goneEvidenceInput) {
				in.Raw = "not-a-timestamp"
				in.Parsed = time.Time{}
				in.Unparseable = true
			}),
			want:    reclaimAmbiguous,
			whyHint: "unparseable",
		},
		{
			name: "future-dated record: ambiguous",
			in: base(func(in *goneEvidenceInput) {
				in.Parsed = gcTestNow.Add(time.Hour)
				in.Raw = in.Parsed.Format(time.RFC3339)
			}),
			want:    reclaimAmbiguous,
			whyHint: "future",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, why := decideGoneEvidence(tc.in)
			if got != tc.want {
				t.Errorf("decideGoneEvidence() = %v (%q), want %v", got, why, tc.want)
			}
			if tc.want == reclaimProceed && why != "" {
				t.Errorf("a proceed verdict must not carry a reason, got %q", why)
			}
			if tc.whyHint != "" && !strings.Contains(why, tc.whyHint) {
				t.Errorf("verdict reason %q does not mention %q", why, tc.whyHint)
			}
		})
	}
}

// TestScanAbandonedVolumeCrsGoneSinceAnchorsGrace is the KSA-03 scenario end
// to end: the CR is an hour old - far beyond the creation-time grace that
// condemned Retain assets before the fix - but the absence was only first
// observed now, so the sweep records and reports, waits out the grace
// measured from THAT anchor, and only then deletes.
func TestScanAbandonedVolumeCrsGoneSinceAnchorsGrace(t *testing.T) {
	oldClock := gcNow
	oldEpoch := observationEpochStart
	setClock := func(ts time.Time) {
		gcNow = func() time.Time { return ts }
		lastVolumeCrGcScan.Delete(gcScanKey)
	}
	setClock(gcTestNow)
	observationEpochStart = gcTestNow.Add(-2 * time.Hour) // this instance predates the fixtures
	t.Cleanup(func() {
		gcNow = oldClock
		observationEpochStart = oldEpoch
		lastVolumeCrGcScan.Delete(gcScanKey)
	})
	ctx := context.Background()

	c := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(leakedCr(gcTestVolume, nil)).Build() // created an hour ago
	rec := record.NewFakeRecorder(16)

	// Pass 1 (PV gone for good just now, from the driver's point of view):
	// report-only, the CR survives although it is an hour old.
	if reclaimed := scanAbandonedVolumeCrs(ctx, c, rec); len(reclaimed) != 0 {
		t.Fatalf("the pass that first saw the CR abandoned reclaimed %v", reclaimed)
	}
	if got := countEvents(drainer(t, rec), "AbandonedVolumeCrSuspected"); got != 1 {
		t.Errorf("got %d Suspected events, want 1", got)
	}

	// Inside the grace anchored on the record: kept, silently.
	setClock(gcTestNow.Add(volumeCrGcGracePeriod - time.Minute))
	if reclaimed := scanAbandonedVolumeCrs(ctx, c, rec); len(reclaimed) != 0 {
		t.Errorf("reclaimed inside the gone-since grace: %v", reclaimed)
	}
	if events := drainer(t, rec); len(events) != 0 {
		t.Errorf("the waiting pass emitted events: %v", events)
	}

	// Past the anchor: the delete runs.
	setClock(gcTestNow.Add(volumeCrGcGracePeriod + time.Minute))
	if reclaimed := scanAbandonedVolumeCrs(ctx, c, rec); !reclaimed[gcTestVolume] {
		t.Errorf("the aged abandoned CR was not reclaimed: %v", reclaimed)
	}
	if got := countEvents(drainer(t, rec), "ReclaimedAbandonedVolumeCr"); got != 1 {
		t.Errorf("got %d reclaim events, want 1", got)
	}
}

// TestScanAbandonedVolumeCrsDeleteAbortsOnChangedCr covers the pre-delete
// preconditions of issue #308: the fresh read must still find the exact CR
// this pass judged.  A write between the scan list and the delete - whatever
// it was - defers the verdict to the next pass.
func TestScanAbandonedVolumeCrsDeleteAbortsOnChangedCr(t *testing.T) {
	freezeGcClock(t, gcTestNow)

	c := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(abandonedCr(nil)).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
				obj client.Object, opts ...client.GetOption) error {
				if err := cl.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if v, ok := obj.(*v1alpha1.Volume); ok && key.Name == gcTestVolume {
					v.SetResourceVersion("999999") // pretend anything wrote the CR
				}
				return nil
			},
		}).Build()

	rec := record.NewFakeRecorder(16)
	if reclaimed := scanAbandonedVolumeCrs(context.Background(), c, rec); len(reclaimed) != 0 {
		t.Errorf("a CR that changed since the scan was reclaimed: %v", reclaimed)
	}
	if !exists(c, leakedCr(gcTestVolume, nil)) {
		t.Error("Volume CR was deleted although its resourceVersion changed")
	}
	if events := drainer(t, rec); len(events) != 0 {
		t.Errorf("no event may be recorded for an aborted reclaim, got %v", events)
	}
}

// TestScanAbandonedVolumeCrsDeleteAbortsOnPreconditionConflict covers the
// last window: a write that lands AFTER the verified pre-delete read.  The
// delete itself carries UID and resourceVersion preconditions, so the API
// server answers Conflict and the CR stays.
func TestScanAbandonedVolumeCrsDeleteAbortsOnPreconditionConflict(t *testing.T) {
	freezeGcClock(t, gcTestNow)

	var pvcGets int
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(abandonedCr(nil)).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
				obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
					pvcGets++
					if pvcGets == 2 {
						// The very last check before the delete: behind the
						// sweep's back, something writes the Volume CR.
						victim := &v1alpha1.Volume{}
						if err := cl.Get(ctx, client.ObjectKey{
							Namespace: config.Namespace, Name: gcTestVolume}, victim); err == nil {
							victim.Annotations["someone"] = "touched this CR"
							_ = cl.Update(ctx, victim)
						}
					}
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()

	rec := record.NewFakeRecorder(16)
	if reclaimed := scanAbandonedVolumeCrs(context.Background(), c, rec); len(reclaimed) != 0 {
		t.Errorf("a CR written to during the pre-delete window was reclaimed: %v", reclaimed)
	}
	if !exists(c, leakedCr(gcTestVolume, nil)) {
		t.Error("Volume CR was deleted although a write landed after the pre-delete read")
	}
	if events := drainer(t, rec); len(events) != 0 {
		t.Errorf("no event may be recorded for an aborted reclaim, got %v", events)
	}
}

// --- binding-intent evidence (issue #568, DATA-01) ------------------------

func TestParseObservationEvidence(t *testing.T) {
	oldEpoch := observationEpochStart
	observationEpochStart = gcTestNow.Add(-time.Hour)
	t.Cleanup(func() { observationEpochStart = oldEpoch })

	tests := []struct {
		name        string
		annotations map[string]string
		wantKind    observationKind
	}{
		{"absent", nil, observationMissing},
		{"other annotation only", map[string]string{"x": "y"}, observationMissing},
		{"admin", map[string]string{config.PvObservationAnnotation: "admin"}, observationAdmin},
		{
			"birth",
			map[string]string{config.PvObservationAnnotation: "birth/" + gcTestNow.Add(-time.Hour).Format(time.RFC3339)},
			observationBirth,
		},
		{
			"seen",
			map[string]string{config.PvObservationAnnotation: "seen/" + gcTestNow.Add(-time.Minute).Format(time.RFC3339)},
			observationSeen,
		},
		{
			// No absence can be vouched for on a stamp from the future.
			"future seen is corrupt",
			map[string]string{config.PvObservationAnnotation: "seen/" + gcTestNow.Add(time.Hour).Format(time.RFC3339)},
			observationCorrupt,
		},
		{
			"unparseable birth is corrupt",
			map[string]string{config.PvObservationAnnotation: "birth/yesterday"},
			observationCorrupt,
		},
		{"unknown shape", map[string]string{config.PvObservationAnnotation: "gone"}, observationCorrupt},
		{"empty value", map[string]string{config.PvObservationAnnotation: ""}, observationMissing},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := parseObservationEvidence(tc.annotations, gcTestNow.Add(-time.Hour), gcTestNow)
			if in.Kind != tc.wantKind {
				t.Errorf("kind = %v, want %v (raw %q)", in.Kind, tc.wantKind, in.Raw)
			}
		})
	}
}

func TestDecideObservationIntent(t *testing.T) {
	base := func(kind observationKind, mutate func(*observationEvidence)) observationEvidence {
		in := observationEvidence{
			Kind:         kind,
			Now:          gcTestNow,
			EpochStart:   gcTestNow.Add(-time.Hour), // this instance started an hour ago
			CreationTime: gcTestNow.Add(-time.Hour), // the CR was born with it
		}
		switch kind {
		case observationBirth:
			in.Parsed = gcTestNow.Add(-time.Hour)
			in.Raw = config.PvObservationBirthPrefix + in.Parsed.Format(time.RFC3339)
		case observationSeen:
			in.Parsed = gcTestNow.Add(-time.Minute)
			in.Raw = config.PvObservationSeenPrefix + in.Parsed.Format(time.RFC3339)
		case observationAdmin:
			in.Raw = config.PvObservationAdminValue
		case observationCorrupt:
			in.Raw = "nonsense"
		}
		if mutate != nil {
			mutate(&in)
		}
		return in
	}

	tests := []struct {
		name    string
		in      observationEvidence
		want    bool
		whyHint string
	}{
		{
			name: "birth under continuous observation: provable",
			in:   base(observationBirth, nil),
			want: true,
		},
		{
			name: "birth of a CR older than this instance: unprovable",
			in: base(observationBirth, func(in *observationEvidence) {
				in.CreationTime = gcTestNow.Add(-48 * time.Hour)
			}),
			want:    false,
			whyHint: "unobserved gap",
		},
		{
			name:    "birth without a creation timestamp: unprovable",
			in:      base(observationBirth, func(in *observationEvidence) { in.CreationTime = time.Time{} }),
			want:    false,
			whyHint: "creation timestamp",
		},
		{
			name: "chain stamp from this instance: provable",
			in:   base(observationSeen, nil),
			want: true,
		},
		{
			name: "chain stamp from before this instance: unprovable",
			in: base(observationSeen, func(in *observationEvidence) {
				in.Parsed = gcTestNow.Add(-48 * time.Hour)
			}),
			want:    false,
			whyHint: "unobserved gap",
		},
		{
			name: "administrator assertion: provable",
			in:   base(observationAdmin, nil),
			want: true,
		},
		{
			// The upgrade path: a legacy CR without the contract must
			// never take the aged-absence delete.
			name:    "no evidence at all: unprovable",
			in:      observationEvidence{Now: gcTestNow, EpochStart: gcTestNow.Add(-time.Hour)},
			want:    false,
			whyHint: "binding-intent",
		},
		{
			name:    "corrupt evidence: unprovable",
			in:      base(observationCorrupt, nil),
			want:    false,
			whyHint: "unrecognised",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, why := decideObservationIntent(tc.in)
			if got != tc.want {
				t.Errorf("decideObservationIntent() = %v (%q), want %v", got, why, tc.want)
			}
			if tc.want && why != "" {
				t.Errorf("a provable verdict must not carry a reason, got %q", why)
			}
			if !tc.want && !strings.Contains(why, tc.whyHint) {
				t.Errorf("unprovable reason %q does not mention %q", why, tc.whyHint)
			}
		})
	}
}

// TestScanAbandonedVolumeCrsTotalOutageRetainVolumeIsNeverDeleted is the
// acceptance scenario of issue #568: the CR was born under an EARLIER
// manager instance (birth stamp); while the operator was completely down
// the provisioner's PV appeared and was deleted again with Retain intent -
// no reconcile and no sweep pass saw either event.  The absence record
// written before the outage has aged past the grace, so the pre-#568 sweep
// deleted the CR and the backing data the operator had kept.  Now the
// chain crosses the unobserved gap: the intent is unprovable, the CR is
// kept report-only - permanently, because a chain is never repaired by
// itself - and the operator decides.
func TestScanAbandonedVolumeCrsTotalOutageRetainVolumeIsNeverDeleted(t *testing.T) {
	oldClock := gcNow
	oldEpoch := observationEpochStart
	gcNow = func() time.Time { return gcTestNow }
	lastVolumeCrGcScan.Delete(gcScanKey)
	t.Cleanup(func() {
		gcNow = oldClock
		observationEpochStart = oldEpoch
		lastVolumeCrGcScan.Delete(gcScanKey)
	})
	ctx := context.Background()

	c := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(leakedCr(gcTestVolume, func(v *v1alpha1.Volume) {
			// Born two hours ago, under a manager instance that is
			// gone: two hours before this one began observing.
			v.CreationTimestamp = metav1.Time{Time: gcTestNow.Add(-2 * time.Hour)}
			v.Annotations[config.PvObservationAnnotation] =
				config.PvObservationBirthPrefix + gcTestNow.Add(-2*time.Hour).Format(time.RFC3339)
			// The previous instance recorded the absence before it died.
			v.Annotations[config.PvGoneSinceAnnotation] =
				gcTestNow.Add(-time.Hour).Format(time.RFC3339)
		})).Build()
	observationEpochStart = gcTestNow // the restarted operator only begins observing now

	rec := record.NewFakeRecorder(16)
	if reclaimed := scanAbandonedVolumeCrs(ctx, c, rec); len(reclaimed) != 0 {
		t.Fatalf("the sweep deleted a volume whose binding intent crosses an unobserved outage: %v", reclaimed)
	}
	if got := countEvents(drainer(t, rec), "AbandonedVolumeCrIntentUnproven"); got != 1 {
		t.Errorf("got %d AbandonedVolumeCrIntentUnproven events, want 1", got)
	}
	if !exists(c, leakedCr(gcTestVolume, nil)) {
		t.Fatal("the Retain volume's CR was deleted - its backing data is gone")
	}

	// Report-only is not a one-time warning: a later pass keeps the CR and
	// the chain exactly as they are; only an operator can end this state.
	if reclaimed := scanAbandonedVolumeCrs(ctx, c, rec); len(reclaimed) != 0 {
		t.Errorf("a second pass deleted the unprovable CR: %v", reclaimed)
	}
	events := drainer(t, rec)
	if got := countEvents(events, "AbandonedVolumeCrIntentUnproven"); got != 1 {
		t.Errorf("got %d intent events on the second pass, want 1", got)
	}
	if got := countEvents(events, "ReclaimedAbandonedVolumeCr"); got != 0 {
		t.Errorf("the unprovable CR was reclaimed: %v", events)
	}
	if stamp := getGcVolume(t, c, gcTestVolume).Annotations[config.PvObservationAnnotation]; !strings.HasPrefix(stamp, config.PvObservationBirthPrefix) {
		t.Errorf("the broken chain was silently repaired: %q", stamp)
	}
}

// TestScanAbandonedVolumeCrsLegacyCrWithoutIntentIsReportOnly is the
// upgrade path of issue #568: a legacy CR - even one the reclamation had
// already condemned with an aged absence record - lacks the contract
// annotation, and its history cannot distinguish an old Retain binding
// from never-bound provisioning.  It must not be deleted, and the missing
// chain must not be repaired by the sweep.
func TestScanAbandonedVolumeCrsLegacyCrWithoutIntentIsReportOnly(t *testing.T) {
	freezeGcClock(t, gcTestNow)

	c := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(abandonedCr(func(v *v1alpha1.Volume) {
			delete(v.Annotations, config.PvObservationAnnotation) // predates the contract
		})).Build()

	rec := record.NewFakeRecorder(16)
	if reclaimed := scanAbandonedVolumeCrs(context.Background(), c, rec); len(reclaimed) != 0 {
		t.Fatalf("a legacy CR without persisted intent was reclaimed: %v", reclaimed)
	}
	if got := countEvents(drainer(t, rec), "AbandonedVolumeCrIntentUnproven"); got != 1 {
		t.Errorf("got %d AbandonedVolumeCrIntentUnproven events, want 1", got)
	}
	if !exists(c, leakedCr(gcTestVolume, nil)) {
		t.Error("the legacy Volume CR was deleted")
	}
	if stamp := getGcVolume(t, c, gcTestVolume).Annotations[config.PvObservationAnnotation]; stamp != "" {
		t.Errorf("the sweep auto-repaired a legacy CR's missing intent: %q", stamp)
	}
}

// TestScanAbandonedVolumeCrsStaticPvReuseUnderDifferentObjectName is the
// static-reuse acceptance case: an operator re-binds the Retain asset by
// hand, with a PV that carries the recorded handle under a DIFFERENT
// object name.  The sweep's handle index must record the observation, and
// from then on the CR is exempt from reclamation outright - even after
// that hand-written PV is removed again.
func TestScanAbandonedVolumeCrsStaticPvReuseUnderDifferentObjectName(t *testing.T) {
	freezeGcClock(t, gcTestNow.Add(volumeCrGcGracePeriod+time.Minute))
	ctx := context.Background()

	const staticPv = "static-retain-reuse"
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(
		leakedCr(gcTestVolume, nil),
		boundPv(staticPv, gcTestVolume, "", ""), // same handle, foreign object name, unbound
	).Build()
	rec := record.NewFakeRecorder(16)

	if reclaimed := scanAbandonedVolumeCrs(ctx, c, rec); len(reclaimed) != 0 {
		t.Fatalf("a pass that can see the volume's handle in use reclaimed %v", reclaimed)
	}
	if getGcVolume(t, c, gcTestVolume).Annotations[config.PvObservedAnnotation] == "" {
		t.Fatal("the sweep did not record the observation of the reused handle")
	}
	if got := countEvents(drainer(t, rec), "RetainedByPvObservation"); got != 1 {
		t.Errorf("got %d RetainedByPvObservation events, want 1", got)
	}

	// The kept volume falls out of use again - long past any grace: with
	// the observation on the CR, no absence may condemn it.
	if err := c.Delete(ctx, boundPv(staticPv, gcTestVolume, "", "")); err != nil {
		t.Fatal(err)
	}
	if reclaimed := scanAbandonedVolumeCrs(ctx, c, rec); len(reclaimed) != 0 {
		t.Errorf("the formerly reused Retain Volume was reclaimed: %v", reclaimed)
	}
	if !exists(c, leakedCr(gcTestVolume, nil)) {
		t.Error("the Volume CR of the statically reused Retain asset is gone")
	}
	if stamp := getGcVolume(t, c, gcTestVolume).Annotations[config.PvGoneSinceAnnotation]; stamp != "" {
		t.Errorf("a CR retained by observation was recorded as abandoned: %q", stamp)
	}
}

// TestScanAbandonedVolumeCrsExpiredGraceAfterControllerRestart is the
// restart acceptance case: the absence record has aged, but only across a
// window this manager instance never watched - the delete must not fire.
// The documented way out is the explicit administrator assertion, after
// which the ordinary reclaim runs.
func TestScanAbandonedVolumeCrsExpiredGraceAfterControllerRestart(t *testing.T) {
	freezeGcClock(t, gcTestNow)
	ctx := context.Background()

	c := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(abandonedCr(func(v *v1alpha1.Volume) {
			// The chain's last stamp comes from the PREVIOUS manager
			// instance, three hours ago.
			v.Annotations[config.PvObservationAnnotation] =
				config.PvObservationSeenPrefix + gcTestNow.Add(-3*time.Hour).Format(time.RFC3339)
		})).Build()
	observationEpochStart = gcTestNow.Add(-30 * time.Minute) // restarted half an hour ago

	rec := record.NewFakeRecorder(16)
	if reclaimed := scanAbandonedVolumeCrs(ctx, c, rec); len(reclaimed) != 0 {
		t.Fatalf("an aged absence across a manager restart deleted the CR: %v", reclaimed)
	}
	if got := countEvents(drainer(t, rec), "AbandonedVolumeCrIntentUnproven"); got != 1 {
		t.Errorf("got %d AbandonedVolumeCrIntentUnproven events, want 1", got)
	}
	if !exists(c, leakedCr(gcTestVolume, nil)) {
		t.Fatal("the Volume CR was deleted across the unobserved window")
	}

	// The operator confirms the volume is genuinely abandoned: the reclaim
	// runs with the next pass.
	fresh := getGcVolume(t, c, gcTestVolume)
	fresh.Annotations[config.PvObservationAnnotation] = config.PvObservationAdminValue
	if err := c.Update(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	if reclaimed := scanAbandonedVolumeCrs(ctx, c, rec); !reclaimed[gcTestVolume] {
		t.Errorf("the administrator re-armed reclaim did not run: %v", reclaimed)
	}
	if got := countEvents(drainer(t, rec), "ReclaimedAbandonedVolumeCr"); got != 1 {
		t.Errorf("got %d reclaim events, want 1", got)
	}
}

// TestScanAbandonedVolumeCrsBirthStampedLeakReclaimsUnderOneInstance keeps
// the other side of issue #568 honest: a provisioning abandoned BEFORE any
// PV ever existed, born under the current observer, must still be
// reclaimed after the durable absence record ages - the conservative
// branch may report forever, but legitimate cleanup must not deadlock.
// The birth stamp is the provisioner's contract: CreateVolume creates the
// CR before the provisioner can create its PV.
func TestScanAbandonedVolumeCrsBirthStampedLeakReclaimsUnderOneInstance(t *testing.T) {
	oldClock := gcNow
	oldEpoch := observationEpochStart
	setClock := func(ts time.Time) {
		gcNow = func() time.Time { return ts }
		lastVolumeCrGcScan.Delete(gcScanKey)
	}
	setClock(gcTestNow)
	observationEpochStart = gcTestNow.Add(-time.Hour) // the leak was born under this instance
	t.Cleanup(func() {
		gcNow = oldClock
		observationEpochStart = oldEpoch
		lastVolumeCrGcScan.Delete(gcScanKey)
	})
	ctx := context.Background()

	c := crfake.NewClientBuilder().WithScheme(config.Scheme).
		WithObjects(leakedCr(gcTestVolume, func(v *v1alpha1.Volume) {
			v.CreationTimestamp = metav1.Time{Time: gcTestNow.Add(-30 * time.Minute)}
			v.Annotations[config.PvObservationAnnotation] =
				config.PvObservationBirthPrefix + gcTestNow.Add(-30*time.Minute).Format(time.RFC3339)
		})).Build()
	rec := record.NewFakeRecorder(16)

	// First pass: the absence is recorded, and the creditable birth stamp
	// becomes this instance's first chain stamp.
	if reclaimed := scanAbandonedVolumeCrs(ctx, c, rec); len(reclaimed) != 0 {
		t.Fatalf("the first pass reclaimed %v", reclaimed)
	}
	if stamp := getGcVolume(t, c, gcTestVolume).Annotations[config.PvObservationAnnotation]; stamp !=
		config.PvObservationSeenPrefix+gcTestNow.Format(time.RFC3339) {
		t.Errorf("the birth stamp did not become a chain stamp: %q", stamp)
	}
	if got := countEvents(drainer(t, rec), "AbandonedVolumeCrSuspected"); got != 1 {
		t.Errorf("got %d Suspected events, want 1", got)
	}

	// Past the grace anchored on the record: the provably never-bound leak
	// is reclaimed exactly like before issue #568.
	setClock(gcTestNow.Add(volumeCrGcGracePeriod + time.Minute))
	if reclaimed := scanAbandonedVolumeCrs(ctx, c, rec); !reclaimed[gcTestVolume] {
		t.Errorf("the never-bound leaked Volume was not reclaimed: %v", reclaimed)
	}
	if got := countEvents(drainer(t, rec), "ReclaimedAbandonedVolumeCr"); got != 1 {
		t.Errorf("got %d reclaim events, want 1", got)
	}
}

// TestVolumeReconcileNeverWritesAbsenceChain guards against re-adding an
// absence stamp to the reconcile path: a pending provisioning reconciles
// over and over while its PersistentVolume does not exist yet, and a stamp
// per reconcile would rewrite - and re-trigger - the CR as fast as the
// resulting watch events arrive.  Recording absence is the sweep's job,
// where the reclamation actually judges (see advancePvObservation).
func TestVolumeReconcileNeverWritesAbsenceChain(t *testing.T) {
	tests := []struct {
		name  string
		chain string // initial pv-observation annotation value, "" = absent
	}{
		{"creditable birth untouched", config.PvObservationBirthPrefix + gcTestNow.Add(-time.Minute).Format(time.RFC3339)},
		{"administrator assertion untouched", config.PvObservationAdminValue},
		{"broken chain untouched", config.PvObservationSeenPrefix + "yesterday"},
		{"legacy CR untouched", ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			freezeGcClock(t, gcTestNow)
			// Throttle the sweep away: only the reconcile observes here.
			lastVolumeCrGcScan.Store(gcScanKey, gcTestNow)

			c := crfake.NewClientBuilder().WithScheme(config.Scheme).
				WithObjects(leakedCr(gcTestVolume, func(v *v1alpha1.Volume) {
					if tc.chain == "" {
						delete(v.Annotations, config.PvObservationAnnotation)
					} else {
						v.Annotations[config.PvObservationAnnotation] = tc.chain
					}
				})).Build()
			rec := record.NewFakeRecorder(16)
			r := &VolumeReconciler{Client: c, Scheme: config.Scheme, ClusterClient: c, Recorder: rec}

			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{
				Name: gcTestVolume, Namespace: config.Namespace}}); err != nil {
				t.Fatalf("reconcile without the volume's PersistentVolume = %v, want nil", err)
			}
			if stamp := getGcVolume(t, c, gcTestVolume).Annotations[config.PvObservationAnnotation]; stamp != tc.chain {
				t.Errorf("chain annotation = %q after a reconcile, want the unchanged %q", stamp, tc.chain)
			}
			if events := drainer(t, rec); len(events) != 0 {
				t.Errorf("the reconcile path is silent about the chain, got %v", events)
			}
		})
	}
}
