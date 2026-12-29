// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/conditions"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/testutil/apievents"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// Issue #484: the reclaim sweeps must tell their story on the owning CR
// as Events an operator can read without log access.  These tests drive
// the sweeps against the suite's envtest API server with a REAL event
// recorder and assert the Event objects through the API - one Warning
// per destructive verdict, one Normal per recovery, never a repeat.

// crEventVolume builds an API-server-valid thin Volume attached to the
// local node (sweepTestVolume's minimal spec is fine for fake clients;
// the CRD validation of the envtest API server needs the full spec).
func crEventVolume(name string, annotations map[string]string) *v1alpha1.Volume {
	return &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   config.Namespace,
			Annotations: annotations,
		},
		Spec: v1alpha1.VolumeSpec{
			VgName:        sweepVg,
			Mode:          v1alpha1.VolumeModeThin,
			WipePolicy:    v1alpha1.VolumeWipePolicyFull,
			Type:          v1alpha1.VolumeType{Block: &v1alpha1.VolumeTypeBlock{}},
			Contents:      v1alpha1.VolumeContents{ContentsType: v1alpha1.VolumeContentsTypeEmpty},
			AccessModes:   []v1alpha1.VolumeAccessMode{v1alpha1.VolumeAccessModeSingleNodeMultiWriter},
			SizeBytes:     100 << 20,
			AttachToNodes: []string{config.LocalNodeName},
		},
	}
}

func TestStaleAttachSweepEventsOnVolumeCrViaApi(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	advance := resetSweepState(t, base, 10*time.Minute)
	fakeFreeDmDevice(t)

	c := TestEnvClient
	rec := apievents.Recorder(t, TestEnvConfig, "stale-attach-sweep-test")

	// --- Warning: the reclaim of a wedged attach entry ---------------
	wedged := crEventVolume("pvc-ev-wedged", nil)
	if err := c.Create(ctx, wedged); err != nil {
		t.Fatalf("create Volume: %v", err)
	}
	t.Cleanup(func() { _ = c.Delete(ctx, wedged) })

	// Pass 1: first observation only - no story yet, no events.
	if pending := scanStaleAttach(ctx, c, c, rec); !pending {
		t.Fatal("pass 1 should report a pending observation")
	}
	// Past the grace period: the entry is provably dead storage book-
	// keeping and goes with one Warning on the CR.
	advance(11 * time.Minute)
	if pending := scanStaleAttach(ctx, c, c, rec); pending {
		t.Fatal("reclaim should clear the pending state")
	}
	event := apievents.Require(t, c, wedged, corev1.EventTypeWarning, EventReasonReclaimedStaleAttach)
	if want := config.LocalNodeName; !containsString(event.Message, want) {
		t.Errorf("Warning message %q must name the reclaimed node %q", event.Message, want)
	}

	// --- Normal: a volume that came back into use --------------------
	inUse := crEventVolume("pvc-ev-inuse", map[string]string{
		config.StaleAttachSinceAnnotation: base.Add(-time.Hour).Format(time.RFC3339),
	})
	if err := c.Create(ctx, inUse); err != nil {
		t.Fatalf("create Volume: %v", err)
	}
	t.Cleanup(func() { _ = c.Delete(ctx, inUse) })
	// The pod -> claim -> PV.handle chain marks the volume as used on
	// this node again.
	pod := sweepTestPod("default", "ev-inuse-pod", config.LocalNodeName, "ev-inuse-claim")
	pod.Spec.Volumes[0].Name = "data"
	pod.Spec.Containers = []corev1.Container{{Name: "consumer", Image: "example.test/consumer:latest"}}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatalf("create Pod: %v", err)
	}
	t.Cleanup(func() { _ = c.Delete(ctx, pod) })
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-ev-inuse"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef:                      &corev1.ObjectReference{Namespace: "default", Name: "ev-inuse-claim"},
			AccessModes:                   []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			Capacity:                      corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("100Mi")},
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete,
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{Driver: "kubusan.io", VolumeHandle: "pvc-ev-inuse"},
			},
		},
	}
	if err := c.Create(ctx, pv); err != nil {
		t.Fatalf("create PersistentVolume: %v", err)
	}
	t.Cleanup(func() { _ = c.Delete(ctx, pv) })

	if pending := scanStaleAttach(ctx, c, c, rec); pending {
		t.Fatal("an in-use volume must not keep the sweep pending")
	}
	apievents.Require(t, c, inUse, corev1.EventTypeNormal, EventReasonStaleAttachInUseAgain)

	// The recovery is told once: the annotation (the observed-stale
	// state) is gone, so the next pass has no transition to report.
	settleEvents()
	apievents.RequireCount(t, c, inUse, corev1.EventTypeNormal, EventReasonStaleAttachInUseAgain, 1)

	fresh := getSweepVolume(t, c, "pvc-ev-inuse")
	if _, present := fresh.Annotations[config.StaleAttachSinceAnnotation]; present {
		t.Error("the stale-attach observation was not cleared on recovery")
	}
}

func TestOrphanScanEventsOnThinPoolLvCrViaApi(t *testing.T) {
	ctx := context.Background()
	pool := &v1alpha1.ThinPoolLv{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-ev-orphanhost", Namespace: config.Namespace},
		Spec:       v1alpha1.ThinPoolLvSpec{VgName: "vg-ev-events", SizeBytes: 100 << 20},
	}
	if err := TestEnvClient.Create(ctx, pool); err != nil {
		t.Fatalf("create ThinPoolLv: %v", err)
	}
	t.Cleanup(func() { _ = TestEnvClient.Delete(ctx, pool) })

	const lvName = "pvc-ev-unmanaged-legacy"
	old := oldTime().Format("2006-01-02 15:04:05 -0700")
	row := lvName + "|thick|-|1073741824|" + old + "|-" // no ownership tag: report-only
	// Three passes: finding, finding again (must stay silent), gone.
	fake := fakeexec.New(t)
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 0, Stdout: row},
		fakeexec.Result{ExitCode: 0, Stdout: row},
		fakeexec.Result{ExitCode: 0, Stdout: "gone|thick|-|0|" + old + "|-"},
	)

	rec := apievents.Recorder(t, TestEnvConfig, "orphan-scan-test")
	scanOrphanLvs(ctx, TestEnvClient, rec, "vg-ev-events", pool)
	apievents.Require(t, TestEnvClient, pool, corev1.EventTypeWarning, EventReasonFoundUnmanagedVolumeLv)

	// The recurring scan re-observes the same unmanaged LV: no second
	// Warning (the finding was already told).
	scanOrphanLvs(ctx, TestEnvClient, rec, "vg-ev-events", pool)
	settleEvents()
	apievents.RequireCount(t, TestEnvClient, pool,
		corev1.EventTypeWarning, EventReasonFoundUnmanagedVolumeLv, 1)

	// The next pass no longer sees the LV (deleted, tagged or adopted):
	// the finding resolves with one Normal event on the same CR.
	scanOrphanLvs(ctx, TestEnvClient, rec, "vg-ev-events", pool)
	apievents.Require(t, TestEnvClient, pool, corev1.EventTypeNormal, EventReasonUnmanagedVolumeLvResolved)

	// A further pass with nothing to report tells nothing new.
	scanOrphanLvs(ctx, TestEnvClient, rec, "vg-ev-events", pool)
	settleEvents()
	apievents.RequireCount(t, TestEnvClient, pool,
		corev1.EventTypeNormal, EventReasonUnmanagedVolumeLvResolved, 1)
}

func TestHostIDMismatchEventsOnStorageCrViaApi(t *testing.T) {
	ctx := context.Background()
	storage := &v1alpha1.KubuSanStorage{
		ObjectMeta: metav1.ObjectMeta{Name: "storage-ev-hostid", Namespace: config.Namespace},
		Spec: v1alpha1.KubuSanStorageSpec{
			VgName:  "vg-ev-hostid",
			Devices: []v1alpha1.StorageDevice{{WWID: "wwid-ev-hostid"}},
		},
	}
	if err := TestEnvClient.Create(ctx, storage); err != nil {
		t.Fatalf("create KubuSanStorage: %v", err)
	}
	t.Cleanup(func() {
		// Leave no mismatch verdict standing on any CR.
		_ = applyHostIDMismatchCondition(ctx, TestEnvClient, nil, "")
		_ = TestEnvClient.Delete(ctx, storage)
	})

	rec := apievents.Recorder(t, TestEnvConfig, "host-provisioner-test")
	message := "the sanlock daemon still holds stale registrations [lvm_vg=2] while the reserved host_id is 3"

	// The mismatch verdict lands on the CR with one Warning.
	if err := applyHostIDMismatchCondition(ctx, TestEnvClient, rec, message); err != nil {
		t.Fatalf("apply mismatch: %v", err)
	}
	apievents.Require(t, TestEnvClient, storage, corev1.EventTypeWarning, EventReasonHostIDMismatch)

	// Issue #484 gap 3: the condition (and the Warning carrying the
	// same message) names the mismatch gauge the provisioner pins
	// while this verdict stands, plus the alert's runbook
	// (docs/15 "From conditions to metrics").
	var annotated v1alpha1.KubuSanStorage
	if err := TestEnvClient.Get(ctx, client.ObjectKeyFromObject(storage), &annotated); err != nil {
		t.Fatalf("get storage CR: %v", err)
	}
	hostIDCond := meta.FindStatusCondition(annotated.Status.Conditions, v1alpha1.StorageConditionHostIDMismatch)
	if hostIDCond == nil {
		t.Fatalf("HostIDMismatch condition missing: %+v", annotated.Status.Conditions)
	}
	if want := fmt.Sprintf(`see metric kubusan_host_id_mismatch{node=%q}`, config.LocalNodeName); !containsString(hostIDCond.Message, want) {
		t.Errorf("condition message %q must reference %q", hostIDCond.Message, want)
	}
	if want := `(runbook ` + conditions.RunbookBase + `#kubusanhostidmismatch)`; !containsString(hostIDCond.Message, want) {
		t.Errorf("condition message %q must name the runbook %q", hostIDCond.Message, want)
	}
	if !containsString(hostIDCond.Message, message) {
		t.Errorf("condition message %q must keep the prose %q", hostIDCond.Message, message)
	}

	// The provisioner re-applies the standing verdict on every pass
	// (shared condition key across nodes); the story stays told once.
	if err := applyHostIDMismatchCondition(ctx, TestEnvClient, rec, message); err != nil {
		t.Fatalf("re-apply mismatch: %v", err)
	}
	settleEvents()
	apievents.RequireCount(t, TestEnvClient, storage,
		corev1.EventTypeWarning, EventReasonHostIDMismatch, 1)

	// The daemon agrees again: the clear is one Normal recovery.
	if err := applyHostIDMismatchCondition(ctx, TestEnvClient, rec, ""); err != nil {
		t.Fatalf("apply recovery: %v", err)
	}
	apievents.Require(t, TestEnvClient, storage, corev1.EventTypeNormal, EventReasonHostIDMismatchResolved)
}

// containsString and settleEvents are the local shorthands of this
// file: the event recorder delivers asynchronously, so "no repeat"
// assertions get a settle head start before counting.
func containsString(s, substr string) bool { return strings.Contains(s, substr) }

func settleEvents() { time.Sleep(400 * time.Millisecond) }
