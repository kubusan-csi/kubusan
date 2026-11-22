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

	"gitlab.com/kubesan/kubesan/api/v1alpha1"
	"gitlab.com/kubesan/kubesan/internal/common/config"
)

const (
	gcTestClaim  = "default/smoke-thin"
	gcTestVolume = "pvc-30429fac-9f77-480c-8b6d-3c3c5da072dc"
)

// gcTestNow is the frozen sweep clock; the leaked fixture is created an hour
// before it, well outside the grace period.
var gcTestNow = time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)

// freezeGcClock pins the sweep clock and opens the throttle for the test.
func freezeGcClock(t *testing.T, now time.Time) {
	t.Helper()
	oldClock := gcNow
	gcNow = func() time.Time { return now }
	lastVolumeCrGcScan.Delete(gcScanKey)
	t.Cleanup(func() {
		gcNow = oldClock
		lastVolumeCrGcScan.Delete(gcScanKey)
	})
}

// leakedCr builds the fixture of issue #39: a provisioned Volume CR whose
// claim and PV are both gone.
func leakedCr(name string, mutate func(*v1alpha1.Volume)) *v1alpha1.Volume {
	volume := &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         config.Namespace,
			Annotations:       map[string]string{config.ClaimRefAnnotation: gcTestClaim},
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
			in:      base(func(in *abandonedInput) { in.Name = "kubesan-pvc-1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d" }),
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
			WithObjects(leakedCr(gcTestVolume, nil)).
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
			WithObjects(leakedCr(gcTestVolume, nil)).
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
		leakedCr(leaked, nil),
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
		WithObjects(leakedCr(gcTestVolume, nil)).Build()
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
		WithObjects(leakedCr(gcTestVolume, func(v *v1alpha1.Volume) {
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
		name         string
		objects      []client.Object
		volumeName   string
		wantDeleted  bool
		wantedEvents int
		interceptors *interceptor.Funcs
	}{
		{
			// The issue #39 fixture: the claim is gone and no PV ever used
			// the volume, so the CR (and with it the LVs it pins) goes.
			name:         "leaked cr is reclaimed",
			objects:      []client.Object{leakedCr(gcTestVolume, nil)},
			volumeName:   gcTestVolume,
			wantDeleted:  true,
			wantedEvents: 1,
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
			objects:    []client.Object{leakedCr("kubesan-pvc-1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d", nil)},
			volumeName: "kubesan-pvc-1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d",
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
			var reclaimEvents int
			for _, event := range events {
				if strings.Contains(event, "ReclaimedAbandonedVolumeCr") {
					reclaimEvents++
					if !strings.Contains(event, tc.volumeName) || !strings.Contains(event, gcTestClaim) {
						t.Errorf("event does not name the volume and its claim: %s", event)
					}
				}
			}
			if reclaimEvents != tc.wantedEvents {
				t.Errorf("got %d reclaim events, want %d: %v", reclaimEvents, tc.wantedEvents, events)
			}
		})
	}
}
