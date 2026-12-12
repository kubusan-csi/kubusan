// SPDX-License-Identifier: Apache-2.0

package cluster_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/cluster"
)

// Issue #347: the uninstall in-use guard.  KubuSanStorage CRs carry
// config.UninstallGuardFinalizer (also retro-fitted to pre-existing
// CRs on an ordinary pass), and while any Volume of the CR's volume
// group still reports attachments - or any ThinPoolLv of it is active
// on a node - deleting the CR must HOLD: condition
// UninstallBlockedVolumesInUse=True naming the blockers and their
// nodes, a once-per-blocker-set Warning event, a bounded requeue, and
// the finalizer stays.  Only when every attachment is gone does the
// deletion run through.  The envtest API server alone runs here (no
// controllers, no hosts): the deletion path provably performs no
// hostexec and no LVM operation.

func guardReconciler(rec *record.FakeRecorder) *cluster.KubuSanStorageReconciler {
	return &cluster.KubuSanStorageReconciler{
		Client:    client.NewNamespacedClient(apiClient, config.Namespace),
		APIReader: apiClient,
		Scheme:    config.Scheme,
		Recorder:  rec,
	}
}

func createStorageCR(t *testing.T, ctx context.Context, name, vgName string) *v1alpha1.KubuSanStorage {
	t.Helper()
	cr := &v1alpha1.KubuSanStorage{}
	cr.Name = name
	cr.Namespace = config.Namespace
	cr.Spec.VgName = vgName
	cr.Spec.Devices = []v1alpha1.StorageDevice{}
	if err := apiClient.Create(ctx, cr); err != nil {
		t.Fatalf("create KubuSanStorage %s: %v", name, err)
	}
	t.Cleanup(func() {
		force := metav1.DeletePropagationForeground
		_ = apiClient.Delete(ctx, cr, &client.DeleteOptions{PropagationPolicy: &force})
	})
	return cr
}

func reconcileOK(t *testing.T, r *cluster.KubuSanStorageReconciler, cr *v1alpha1.KubuSanStorage) ctrl.Result {
	t.Helper()
	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: client.ObjectKey{Namespace: cr.Namespace, Name: cr.Name},
	})
	if err != nil {
		t.Fatalf("reconcile %s: %v", cr.Name, err)
	}
	return res
}

// createAttachedVolume creates a Volume of vgName and reports it
// attached to nodes via its status (the cluster VolumeReconciler does
// not run in envtest, so nothing overwrites what we stamp).
func createAttachedVolume(t *testing.T, ctx context.Context, name, vgName string, nodes ...string) *v1alpha1.Volume {
	t.Helper()
	vol := &v1alpha1.Volume{}
	vol.Name = name
	vol.Namespace = config.Namespace
	vol.Spec = v1alpha1.VolumeSpec{
		VgName:      vgName,
		Mode:        v1alpha1.VolumeModeThin,
		Type:        v1alpha1.VolumeType{Block: &v1alpha1.VolumeTypeBlock{}},
		Contents:    v1alpha1.VolumeContents{ContentsType: v1alpha1.VolumeContentsTypeEmpty},
		AccessModes: []v1alpha1.VolumeAccessMode{v1alpha1.VolumeAccessModeSingleNodeSingleWriter},
		SizeBytes:   1048576,
	}
	if err := apiClient.Create(ctx, vol); err != nil {
		t.Fatalf("create Volume %s: %v", name, err)
	}
	t.Cleanup(func() { _ = apiClient.Delete(ctx, vol) })
	setVolumeAttachments(t, ctx, vol, nodes)
	return vol
}

func setVolumeAttachments(t *testing.T, ctx context.Context, vol *v1alpha1.Volume, nodes []string) {
	t.Helper()
	fresh := &v1alpha1.Volume{}
	if err := apiClient.Get(ctx, client.ObjectKeyFromObject(vol), fresh); err != nil {
		t.Fatalf("get Volume %s: %v", vol.Name, err)
	}
	fresh.Status.ObservedGeneration = fresh.Generation
	fresh.Status.SizeBytes = fresh.Spec.SizeBytes
	fresh.Status.AttachedToNodes = nodes
	if err := apiClient.Status().Update(ctx, fresh); err != nil {
		t.Fatalf("stamp attachments %v on Volume %s: %v", nodes, vol.Name, err)
	}
	vol.ResourceVersion = fresh.ResourceVersion
}

func createActivePool(t *testing.T, ctx context.Context, name, vgName, activeNode string) *v1alpha1.ThinPoolLv {
	t.Helper()
	pool := &v1alpha1.ThinPoolLv{}
	pool.Name = name
	pool.Namespace = config.Namespace
	pool.Spec = v1alpha1.ThinPoolLvSpec{VgName: vgName, SizeBytes: 1048576}
	if err := apiClient.Create(ctx, pool); err != nil {
		t.Fatalf("create ThinPoolLv %s: %v", name, err)
	}
	t.Cleanup(func() { _ = apiClient.Delete(ctx, pool) })
	fresh := &v1alpha1.ThinPoolLv{}
	if err := apiClient.Get(ctx, client.ObjectKeyFromObject(pool), fresh); err != nil {
		t.Fatalf("get ThinPoolLv %s: %v", name, err)
	}
	fresh.Status.ObservedGeneration = fresh.Generation
	fresh.Status.ActiveOnNode = activeNode
	if err := apiClient.Status().Update(ctx, fresh); err != nil {
		t.Fatalf("stamp activeOnNode on ThinPoolLv %s: %v", name, err)
	}
	return pool
}

func setActivePoolNode(t *testing.T, ctx context.Context, pool *v1alpha1.ThinPoolLv, node string) {
	t.Helper()
	fresh := &v1alpha1.ThinPoolLv{}
	if err := apiClient.Get(ctx, client.ObjectKeyFromObject(pool), fresh); err != nil {
		t.Fatalf("get ThinPoolLv %s: %v", pool.Name, err)
	}
	fresh.Status.ActiveOnNode = node
	if err := apiClient.Status().Update(ctx, fresh); err != nil {
		t.Fatalf("clear activeOnNode on ThinPoolLv %s: %v", pool.Name, err)
	}
}

func getCR(t *testing.T, ctx context.Context, name string) (*v1alpha1.KubuSanStorage, error) {
	t.Helper()
	cr := &v1alpha1.KubuSanStorage{}
	err := apiClient.Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: name}, cr)
	return cr, err
}

func expectStillTerminating(t *testing.T, cr *v1alpha1.KubuSanStorage) {
	t.Helper()
	if cr.DeletionTimestamp.IsZero() {
		t.Fatalf("KubuSanStorage %s lost its deletion timestamp", cr.Name)
	}
	if !controllerutil.ContainsFinalizer(cr, config.UninstallGuardFinalizer) {
		t.Fatalf("guard finalizer removed while volumes in use: %v", cr.Finalizers)
	}
}

// (d) Upgrade path: a CR created before the guard existed gets the
// finalizer on the next ordinary pass.
func TestUninstallGuardFinalizerAddedOnOrdinaryPass(t *testing.T) {
	ctx := context.Background()
	cr := createStorageCR(t, ctx, "guard-upgrade", "vg-guard-upgrade")

	if controllerutil.ContainsFinalizer(cr, config.UninstallGuardFinalizer) {
		t.Fatal("freshly created CR must not carry the guard finalizer before a pass")
	}
	reconcileOK(t, guardReconciler(record.NewFakeRecorder(16)), cr)

	got, err := getCR(t, ctx, cr.Name)
	if err != nil {
		t.Fatalf("get after ordinary pass: %v", err)
	}
	if !controllerutil.ContainsFinalizer(got, config.UninstallGuardFinalizer) {
		t.Errorf("ordinary pass did not add %q: %v", config.UninstallGuardFinalizer, got.Finalizers)
	}
}

// (a) A Volume with status.attachedToNodes set holds the deleting CR:
// Terminating with condition True naming the volume and node and the
// docs/5 pointer, a Warning event, a bounded requeue, no finalizer
// removal - and no second event on the next identical pass.
func TestUninstallGuardHoldsWhileVolumeAttached(t *testing.T) {
	ctx := context.Background()
	cr := createStorageCR(t, ctx, "guard-blocked", "vg-guard-blocked")
	reconcileOK(t, guardReconciler(record.NewFakeRecorder(16)), cr)
	createAttachedVolume(t, ctx, "guard-blocked-vol", "vg-guard-blocked", "node-a")

	if err := apiClient.Delete(ctx, cr); err != nil {
		t.Fatalf("delete KubuSanStorage: %v", err)
	}

	rec := record.NewFakeRecorder(32)
	r := guardReconciler(rec)
	res := reconcileOK(t, r, cr)
	if res.RequeueAfter == 0 {
		t.Errorf("blocked pass must requeue (bounded), got %+v", res)
	}

	got, err := getCR(t, ctx, cr.Name)
	if err != nil {
		t.Fatalf("get while blocked: %v", err)
	}
	expectStillTerminating(t, got)

	cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.StorageConditionUninstallBlockedVolumesInUse)
	if cond == nil {
		t.Fatalf("UninstallBlockedVolumesInUse condition missing: %+v", got.Status.Conditions)
	}
	if cond.Status != metav1.ConditionTrue || cond.Reason != "VolumesInUse" {
		t.Errorf("condition = %+v, want True/VolumesInUse", cond)
	}
	for _, want := range []string{"guard-blocked-vol", "node-a", "docs/5-operator.md", "1 volume-group object(s)"} {
		if !strings.Contains(cond.Message, want) {
			t.Errorf("condition message %q missing %q", cond.Message, want)
		}
	}

	events := drainEvents(t, rec)
	if len(events) != 1 || !strings.Contains(events[0], "Warning") ||
		!strings.Contains(events[0], "UninstallVolumesInUse") || !strings.Contains(events[0], "guard-blocked-vol") {
		t.Fatalf("expected one Warning UninstallVolumesInUse event naming the volume, got %v", events)
	}

	// Edge-triggered: the same blocker set must not re-fire.
	reconcileOK(t, r, cr)
	if again := drainEvents(t, rec); len(again) != 0 {
		t.Errorf("event re-fired on unchanged blocker set: %v", again)
	}
}

// (b) Releasing the attachments releases the guard: finalizer gone,
// CR gone, deletion runs through.  A ThinPoolLv active on a node
// blocks on its own and joins the message (second signal source).
func TestUninstallGuardReleasesWhenInUseEnds(t *testing.T) {
	ctx := context.Background()
	cr := createStorageCR(t, ctx, "guard-release", "vg-guard-release")
	reconcileOK(t, guardReconciler(record.NewFakeRecorder(16)), cr)
	vol := createAttachedVolume(t, ctx, "guard-release-vol", "vg-guard-release", "node-a")
	pool := createActivePool(t, ctx, "guard-release-pool", "vg-guard-release", "node-b")

	if err := apiClient.Delete(ctx, cr); err != nil {
		t.Fatalf("delete KubuSanStorage: %v", err)
	}

	rec := record.NewFakeRecorder(32)
	r := guardReconciler(rec)
	reconcileOK(t, r, cr)
	got, err := getCR(t, ctx, cr.Name)
	if err != nil {
		t.Fatalf("get while blocked: %v", err)
	}
	expectStillTerminating(t, got)
	cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.StorageConditionUninstallBlockedVolumesInUse)
	if cond == nil || !strings.Contains(cond.Message, "guard-release-pool") || !strings.Contains(cond.Message, "node-b") {
		t.Fatalf("ThinPoolLv activation must block on its own and be named: %+v", cond)
	}
	if !strings.Contains(cond.Message, "2 volume-group object(s)") {
		t.Errorf("count over both signal sources missing: %q", cond.Message)
	}
	drainEvents(t, rec)

	// One blocker left: still held (and a new event: the set changed).
	setVolumeAttachments(t, ctx, vol, nil)
	reconcileOK(t, r, cr)
	got, err = getCR(t, ctx, cr.Name)
	if err != nil {
		t.Fatalf("get while still blocked by pool: %v", err)
	}
	expectStillTerminating(t, got)
	if events := drainEvents(t, rec); len(events) != 1 || !strings.Contains(events[0], "guard-release-pool") {
		t.Errorf("changed blocker set must re-fire exactly one event, got %v", events)
	}

	// Both gone: the deletion runs through.
	setActivePoolNode(t, ctx, pool, "")
	reconcileOK(t, r, cr)

	err = wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 5*time.Second, true, func(ctx context.Context) (bool, error) {
		_, err := getCR(t, ctx, cr.Name)
		if errors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	})
	if err != nil {
		t.Fatalf("KubuSanStorage not deleted after all attachments went away: %v", err)
	}
}

// (c) Without ever-attached Volumes the deletion is unchanged: the
// guard pass removes the finalizer immediately.
func TestUninstallGuardNotHeldWithoutVolumes(t *testing.T) {
	ctx := context.Background()
	cr := createStorageCR(t, ctx, "guard-clear", "vg-guard-clear")
	// A Volume of a DIFFERENT VG attached elsewhere must not block.
	createAttachedVolume(t, ctx, "guard-clear-other", "vg-someone-elses", "node-c")
	reconcileOK(t, guardReconciler(record.NewFakeRecorder(16)), cr)

	if err := apiClient.Delete(ctx, cr); err != nil {
		t.Fatalf("delete KubuSanStorage: %v", err)
	}

	rec := record.NewFakeRecorder(32)
	reconcileOK(t, guardReconciler(rec), cr)

	err := wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 5*time.Second, true, func(ctx context.Context) (bool, error) {
		_, err := getCR(t, ctx, cr.Name)
		if errors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	})
	if err != nil {
		t.Fatalf("deletion did not run through untouched: %v", err)
	}
	if events := drainEvents(t, rec); len(events) != 0 {
		t.Errorf("no event expected without blockers, got %v", events)
	}
}
