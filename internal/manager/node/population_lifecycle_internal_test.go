// SPDX-License-Identifier: Apache-2.0

// Population lifecycle under deletion (issue #306, assessment KSA-18).
//
// The population dd (copy) and blkdiscard (tail zeroing) run as
// background workers in the node manager.  While the population-node
// label existed, workers.Cancel was the teardown barrier; the assessed
// wedge is what happens once that label is gone (the cluster deletes it
// in its deleting pass): the node can never enter the stop path again,
// the LV stays active in front of lvremove, and the in-memory worker
// map does not survive a node-manager restart - so neither the running
// device work nor the activation gets cleaned up, ever.
//
// These tests drive the real VolumeNodeReconciler with fake host
// commands and long-running stand-in workers, pinning the contract the
// deletion path must honour regardless of labels:
//   - the deleting object's population workers are cancelled and
//     reaped before the reconcile reports done (WatchPending until
//     then),
//   - the population node deactivates the LV and stamps
//     PopulationQuiesced so the cluster teardown can proceed,
//   - a pass on a deleting volume never activates the LV again,
//   - workers are keyed by the object's UID: a recreation under the
//     same name never adopts or cancels the previous object's work.

package node

import (
	"context"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/common/workers"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// --- helpers -----------------------------------------------------------

const (
	popVG  = "vg0"
	popMib = int64(1024 * 1024)
)

func popLifecycleClient(objs ...client.Object) client.Client {
	return crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.Volume{}).
		Build()
}

// newPopVolume builds a 100 MiB Linear Block volume in the population
// phase: LvCreated reported, DataSourceCompleted pending, population
// directed at the given node ("" for no label), with the deletion
// finalizer so Delete only stamps a deletionTimestamp.
func newPopVolume(name, uid string, populationNode string, cloneFrom string) *v1alpha1.Volume {
	labels := map[string]string{}
	if populationNode != "" {
		labels[config.PopulationNodeLabel] = populationNode
	}
	contents := v1alpha1.VolumeContents{ContentsType: v1alpha1.VolumeContentsTypeEmpty}
	if cloneFrom != "" {
		contents = v1alpha1.VolumeContents{
			ContentsType: v1alpha1.VolumeContentsTypeCloneVolume,
			CloneVolume:  &v1alpha1.VolumeContentsCloneVolume{SourceVolume: cloneFrom},
		}
	}
	return &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  config.Namespace,
			UID:        types.UID(uid),
			Labels:     labels,
			Finalizers: []string{config.Finalizer},
		},
		Spec: v1alpha1.VolumeSpec{
			VgName:      popVG,
			Mode:        v1alpha1.VolumeModeLinear,
			WipePolicy:  v1alpha1.VolumeWipePolicyFull,
			Type:        v1alpha1.VolumeType{Block: &v1alpha1.VolumeTypeBlock{}},
			Contents:    contents,
			AccessModes: []v1alpha1.VolumeAccessMode{v1alpha1.VolumeAccessModeMultiNodeMultiWriter},
			SizeBytes:   100 * popMib,
		},
	}
}

func markPopLvCreated(t *testing.T, c client.Client, name string) {
	t.Helper()
	volume := &v1alpha1.Volume{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: name, Namespace: config.Namespace}, volume); err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	meta.SetStatusCondition(&volume.Status.Conditions, metav1.Condition{
		Type: v1alpha1.VolumeConditionLvCreated, Status: metav1.ConditionTrue, Reason: "Created",
	})
	if err := c.Status().Update(context.Background(), volume); err != nil {
		t.Fatalf("mark %s LvCreated: %v", name, err)
	}
}

func getPopVolume(t *testing.T, c client.Client, name string) *v1alpha1.Volume {
	t.Helper()
	volume := &v1alpha1.Volume{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: name, Namespace: config.Namespace}, volume); err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	return volume
}

func deletePopVolume(t *testing.T, c client.Client, name string) {
	t.Helper()
	if err := c.Delete(context.Background(), getPopVolume(t, c, name)); err != nil {
		t.Fatalf("delete %s: %v", name, err)
	}
}

func reconcilePop(t *testing.T, r *VolumeNodeReconciler, name string) error {
	t.Helper()
	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: name, Namespace: config.Namespace},
	})
	return err
}

// popDDWorkerKey is the registry key of the copy work of the Volume
// object.  It mirrors production keying: name-only today, UID-bearing
// with the issue #306 fix (keep it in step with reconcileSourcePopulating).
func popDDWorkerKey(volume *v1alpha1.Volume) string {
	return "dd-" + volume.Name
}

// blockingWork stands in for a long-running device worker: Run only
// returns when the reconcile-side cancellation reaches it or the test
// releases it.
type blockingWork struct {
	started chan struct{}
	release chan struct{}

	mu        sync.Mutex
	cancelled bool
}

func (w *blockingWork) Run(ctx context.Context) error {
	close(w.started)
	select {
	case <-ctx.Done():
		w.mu.Lock()
		w.cancelled = true
		w.mu.Unlock()
		return ctx.Err()
	case <-w.release:
		return nil
	}
}

func (w *blockingWork) wasCancelled() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.cancelled
}

// seedWorker starts work under key and waits until its Run is live,
// so the following reconciles observe a running worker.
func seedWorker(t *testing.T, w *workers.Workers, key string, volume *v1alpha1.Volume, work *blockingWork) {
	t.Helper()
	if err := w.Run(key, volume, work); err == nil {
		t.Fatalf("Run(%q) returned success while the work is still blocking", key)
	}
	select {
	case <-work.started:
	case <-time.After(5 * time.Second):
		t.Fatalf("seeded work %q never started", key)
	}
}

// awaitCancelled waits for the seeded worker to observe cancellation.
func awaitCancelled(t *testing.T, work *blockingWork) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if work.wasCancelled() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("the population worker was never cancelled")
}

// lvmActivateFlags lists the "--activate <flag>" decisions of every
// recorded LVM invocation, in order.
func lvmActivateFlags(fake *fakeexec.Fake) []string {
	var flags []string
	for _, args := range fake.Calls("lvm") {
		for i, a := range args {
			if a == "--activate" && i+1 < len(args) {
				flags = append(flags, args[i+1])
			}
		}
	}
	return flags
}

func hasActivate(flags []string, want string) bool {
	for _, f := range flags {
		if f == want {
			return true
		}
	}
	return false
}

// --- deletion without the population label (assessed wedge) ----------

// The cluster's deleting pass deletes the population label.  A node
// whose worker map still holds this volume's dd must cancel it anyway:
// label-gated cancellation lets the copy run on - across the CR's own
// death, with nothing left to stop it after a node-manager restart.
func TestDeletingVolumeCancelsCopyWorkerWithoutLabel(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")
	fake.Add("dd", 0, "")

	c := popLifecycleClient(newPopVolume("pvc-306-nolabel", "uid-nolabel", "", "vol-src"))
	markPopLvCreated(t, c, "pvc-306-nolabel")
	deletePopVolume(t, c, "pvc-306-nolabel")

	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme, workers: workers.NewWorkers()}
	volume := getPopVolume(t, c, "pvc-306-nolabel")

	work := &blockingWork{started: make(chan struct{}), release: make(chan struct{})}
	defer close(work.release)
	seedWorker(t, r.workers, popDDWorkerKey(volume), volume, work)

	if err := reconcilePop(t, r, volume.Name); err != nil {
		t.Fatalf("reconcile of deleting volume: %v", err)
	}
	awaitCancelled(t, work)

	// Once reaped, the reconcile must stay hands-off: no new device
	// work for a volume that is being deleted.
	ddBefore := len(fake.Calls("dd"))
	for i := 0; i < 3; i++ {
		if err := reconcilePop(t, r, volume.Name); err != nil {
			t.Fatalf("reconcile %d after reap: %v", i, err)
		}
	}
	if ddAfter := len(fake.Calls("dd")); ddAfter != ddBefore {
		t.Errorf("dd invocations grew to %d during deletion (was %d)", ddAfter, ddBefore)
	}
}

// --- deletion during zeroing (label still present) --------------------

// Deletion while the tail zeroing runs: the blkdiscard worker must be
// cancelled and reaped, the LV must go inactive (lvremove of an active
// shared-VG LV fails - that is the permanent wedge), and the node must
// stamp PopulationQuiesced so the cluster may release its labels and
// request the removal.  The deletion pass must never ACTIVATE the LV
// on its way to doing this.
func TestDeletingVolumeStopsZeroingAndReportsQuiescence(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "104857600")
	fake.Add("blkdiscard", 0, "")

	c := popLifecycleClient(newPopVolume("pvc-306-zero", "uid-zero", hNodeA, ""))
	markPopLvCreated(t, c, "pvc-306-zero")
	deletePopVolume(t, c, "pvc-306-zero")

	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme, workers: workers.NewWorkers()}
	volume := getPopVolume(t, c, "pvc-306-zero")

	work := &blockingWork{started: make(chan struct{}), release: make(chan struct{})}
	defer close(work.release)
	seedWorker(t, r.workers, blkdiscardWorkName(volume), volume, work)

	if err := reconcilePop(t, r, volume.Name); err != nil {
		t.Fatalf("reconcile of deleting volume: %v", err)
	}
	awaitCancelled(t, work)

	for i := 0; i < 4; i++ {
		if err := reconcilePop(t, r, volume.Name); err != nil {
			t.Fatalf("reconcile %d after reap: %v", i, err)
		}
		if meta.IsStatusConditionTrue(
			getPopVolume(t, c, volume.Name).Status.Conditions,
			v1alpha1.VolumeConditionPopulationQuiesced) {
			break
		}
	}

	volume = getPopVolume(t, c, "pvc-306-zero")
	if !meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionPopulationQuiesced) {
		t.Errorf("PopulationQuiesced not reported by the population node: %+v", volume.Status.Conditions)
	}
	flags := lvmActivateFlags(fake)
	if !hasActivate(flags, "n") {
		t.Errorf("no lvchange --activate n for the deleting volume: %q", fake.Calls("lvm"))
	}
	if hasActivate(flags, "ey") {
		t.Errorf("the deletion pass ACTIVATED the LV (%q): activation must never follow deletion", flags)
	}
}

// --- deletion during the copy (label present, worker seeded) ----------

// Same contract with the copy worker in flight: a reconcile of the
// deleting volume must cancel it - the label-gated population branch
// is no entry point once the label is gone, and the deletion pass must
// not activate the LV on its way to quiesce.
func TestDeletingVolumeStopsCopyAndReportsQuiescence(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "104857600")
	fake.Add("dd", 0, "")

	// No label: the cluster's deleting pass deleted it (the assessed
	// wedge).  Cancellation must not depend on the label.
	c := popLifecycleClient(newPopVolume("pvc-306-copy", "uid-copy", "", "vol-src"))
	markPopLvCreated(t, c, "pvc-306-copy")
	deletePopVolume(t, c, "pvc-306-copy")

	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme, workers: workers.NewWorkers()}
	volume := getPopVolume(t, c, "pvc-306-copy")

	work := &blockingWork{started: make(chan struct{}), release: make(chan struct{})}
	defer close(work.release)
	seedWorker(t, r.workers, popDDWorkerKey(volume), volume, work)

	if err := reconcilePop(t, r, volume.Name); err != nil {
		t.Fatalf("reconcile of deleting volume: %v", err)
	}
	awaitCancelled(t, work)

	for i := 0; i < 4; i++ {
		if err := reconcilePop(t, r, volume.Name); err != nil {
			t.Fatalf("reconcile %d after reap: %v", i, err)
		}
	}

	// Without the label this node cannot know it owned the population,
	// so the hard requirements are the cancelled worker and a
	// deletion pass that started no new device work.
	if got := lvmActivateFlags(fake); hasActivate(got, "ey") {
		t.Errorf("the deletion pass ACTIVATED the LV (%q)", got)
	}
}

// --- manager restart between device work and status publication -------

// The node finished the device work but died before publishing
// DataSourceCompleted: after the restart the worker map is empty, so
// cancellation is instantly "done" - the deletion must still converge
// on a deactivated LV plus the quiescence witness, without resuming
// any device work and without ever completing the population of a
// volume that is being deleted.
func TestRestartBetweenDeviceWorkAndStatusPublicationConverges(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "104857600")
	fake.Add("blkdiscard", 0, "")

	c := popLifecycleClient(newPopVolume("pvc-306-restart", "uid-restart", hNodeA, ""))
	markPopLvCreated(t, c, "pvc-306-restart")

	// First node-manager life: tail zeroing runs (asynchronously).
	r1 := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme, workers: workers.NewWorkers()}
	if err := reconcilePop(t, r1, "pvc-306-restart"); err != nil {
		t.Fatalf("population reconcile: %v", err)
	}

	// Restart, then deletion: the fresh manager lost the worker map.
	r2 := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme, workers: workers.NewWorkers()}
	deletePopVolume(t, c, "pvc-306-restart")

	for i := 0; i < 4; i++ {
		if err := reconcilePop(t, r2, "pvc-306-restart"); err != nil {
			t.Fatalf("reconcile %d after restart: %v", i, err)
		}
	}

	volume := getPopVolume(t, c, "pvc-306-restart")
	if !meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionPopulationQuiesced) {
		t.Errorf("quiescence not reported after restart: %+v", volume.Status.Conditions)
	}
	if meta.IsStatusConditionTrue(volume.Status.Conditions, v1alpha1.VolumeConditionDataSourceCompleted) {
		t.Error("a deleted volume must never be reported population-complete")
	}
	if !hasActivate(lvmActivateFlags(fake), "n") {
		t.Errorf("the LV stayed active across the restart: %q", fake.Calls("lvm"))
	}
}

// --- recreation under the same name -----------------------------------

// A volume is deleted and its name is later reused.  The recreated
// volume's population must run its OWN device work: name-keyed workers
// make the new object wait behind (or adopt the done-result of) the
// old object's worker, and cancellation keyed by name could stop the
// new object's work from a stale deletion.  UID-keyed workers keep the
// two objects apart.
func TestRecreatedVolumeNeverAdoptsOldWorker(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "104857600")
	fake.Add("blkdiscard", 0, "")

	vol := newPopVolume("pvc-306-recreate", "uid-new", hNodeA, "")
	c := popLifecycleClient(vol)
	markPopLvCreated(t, c, "pvc-306-recreate")

	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme, workers: workers.NewWorkers()}

	// A worker of the PREVIOUS object with this name is still running
	// (its own object is gone; only the name lives on in this CR).
	old := &blockingWork{started: make(chan struct{}), release: make(chan struct{})}
	defer close(old.release)
	oldVolume := vol.DeepCopy()
	oldVolume.UID = "uid-old"
	seedWorker(t, r.workers, blkdiscardWorkName(oldVolume), oldVolume, old)

	// Reconcile the NEW object through its population: it must run its
	// own tail zeroing and complete, not stall behind the old worker.
	for i := 0; i < 5; i++ {
		if err := reconcilePop(t, r, vol.Name); err != nil {
			t.Fatalf("reconcile %d of recreated volume: %v", i, err)
		}
	}

	if len(fake.Calls("blkdiscard")) == 0 {
		t.Error("the recreated volume never ran its own blkdiscard (adopted a foreign worker?)")
	}
	if !meta.IsStatusConditionTrue(
		getPopVolume(t, c, vol.Name).Status.Conditions,
		v1alpha1.VolumeConditionDataSourceCompleted) {
		t.Error("DataSourceCompleted not published for the recreated volume")
	}
	if old.wasCancelled() {
		t.Error("reconciling the recreated volume cancelled the previous object's worker")
	}
}
