// SPDX-License-Identifier: Apache-2.0

// Executor tests for the LinearLv node reconciler (issue #304).  The LVM
// binary is the fakeexec PATH stub and the API is the controller-runtime
// fake client, mirroring thinpoollv_poolcreation_test.go; the node
// manager's own host device tree is never consulted (the executor works
// through LVM queries alone, which keeps this suite unprivileged).

package node

import (
	"context"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// linearClient builds the fake API with LinearLv's status subresource.
func linearClient(objs ...client.Object) client.Client {
	return crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.LinearLv{}).
		Build()
}

// eligibleInventory is the device-inventory signal making hNodeA
// storage-eligible for hVg (the gate of LinearLvNodeReconciler).
func eligibleInventory() *v1alpha1.KubuSanDeviceInventory {
	return &v1alpha1.KubuSanDeviceInventory{
		ObjectMeta: metav1.ObjectMeta{Name: config.DeviceInventoryCRName, Namespace: config.Namespace},
		Status: v1alpha1.KubuSanDeviceInventoryStatus{
			Nodes: []v1alpha1.DeviceInventoryNode{{
				Name:         hNodeA,
				ObservedAt:   metav1.Now(),
				VolumeGroups: []string{hVg},
			}},
		},
	}
}

func newLinearLv(name string, mode string, sizeBytes int64) *v1alpha1.LinearLv {
	return &v1alpha1.LinearLv{
		// The fake client keeps the generation we hand it; production
		// starts at 1 the same way.
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace, Generation: 1},
		Spec: v1alpha1.LinearLvSpec{
			VolumeName:         name,
			VgName:             hVg,
			Binding:            "pvc-" + name,
			Mode:               mode,
			RequestedSizeBytes: sizeBytes,
		},
		// The CRD defaults status.phase to Pending; the fake client does
		// not run defaults, so start requests in that state explicitly.
		Status: v1alpha1.LinearLvStatus{Phase: v1alpha1.LinearLvPhasePending},
	}
}

func reconcileLinear(t *testing.T, c client.Client, rec record.EventRecorder, name string) (ctrl.Result, error) {
	t.Helper()
	r := &LinearLvNodeReconciler{Client: c, Scheme: config.Scheme, recorder: rec}
	return r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: name, Namespace: config.Namespace},
	})
}

func getLinearLv(t *testing.T, c client.Client, name string) *v1alpha1.LinearLv {
	t.Helper()
	got := &v1alpha1.LinearLv{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: name, Namespace: config.Namespace}, got); err != nil {
		t.Fatalf("get LinearLv %s: %v", name, err)
	}
	return got
}

// countLvmSubcommands counts invocations of the lvm binary whose argument
// list starts with the given verb.
func countLvmSubcommand(fake *fakeexec.Fake, verb string) int {
	n := 0
	for _, args := range fake.Calls("lvm") {
		if len(args) > 0 && args[0] == verb {
			n++
		}
	}
	return n
}

// TestLinearNodeCreatesAndCompletes pins the create pass: claim -> LVM
// work -> LVMComplete with the existing naming convention (LV name ==
// Volume name, same lvcreate shape the pre-#304 cluster path ran), and a
// second pass that does not repeat any of it.
func TestLinearNodeCreatesAndCompletes(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 5, Stdout: `  Failed to find logical volume "vg0/vol-lv1"`}, // tags probe: absent
		fakeexec.Result{ExitCode: 0, Stdout: ``},                                              // lvcreate
		fakeexec.Result{ExitCode: 0, Stdout: ``},                                              // lvextend
		fakeexec.Result{ExitCode: 0, Stdout: `104857600`},                                     // lvs size
	)

	c := linearClient(newLinearLv("vol-lv1", v1alpha1.LinearLvModeCreate, hMib*100), eligibleInventory())
	rec := record.NewFakeRecorder(32)

	if _, err := reconcileLinear(t, c, rec, "vol-lv1"); err != nil {
		t.Fatalf("create pass: %v", err)
	}

	got := getLinearLv(t, c, "vol-lv1")
	if got.Status.Phase != v1alpha1.LinearLvPhaseLVMComplete {
		t.Errorf("phase = %q, want LVMComplete", got.Status.Phase)
	}
	if got.Status.ExecutorNode != hNodeA {
		t.Errorf("executor = %q, want %q", got.Status.ExecutorNode, hNodeA)
	}
	if got.Status.ObservedGeneration != got.Generation {
		t.Errorf("observedGeneration = %d, want %d", got.Status.ObservedGeneration, got.Generation)
	}
	if got.Status.SizeBytes != 100*hMib {
		t.Errorf("sizeBytes = %d, want %d", got.Status.SizeBytes, 100*hMib)
	}
	if got.Status.LvPath != "/dev/vg0/vol-lv1" {
		t.Errorf("lvPath = %q", got.Status.LvPath)
	}
	if !controllerutil.ContainsFinalizer(got, config.Finalizer) {
		t.Error("LinearLv finalizer missing after claim")
	}

	joined := joinHandoffCalls(fake, "lvm")
	for _, want := range []string{
		"lvcreate", "--name vol-lv1", "--type linear",
		"--size 104857600b", "--metadataprofile kubusan", "--devicesfile vg0",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("LVM invocation %q missing %q", joined, want)
		}
	}

	// A second pass must not re-run any LVM (generation observed).
	before := len(fake.Calls("lvm"))
	if _, err := reconcileLinear(t, c, rec, "vol-lv1"); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if after := len(fake.Calls("lvm")); after != before {
		t.Errorf("LVM re-invoked while LVMComplete: %d before, %d after", before, after)
	}
}

// TestLinearNodeFailoverNoSecondCreate pins the crash semantics: a
// predecessor claimed the generation, ran lvcreate, and died before
// reporting.  The lease expires, this node claims and PROVES the LV
// exists (probe with ownership tag) instead of issuing a second
// destructive command; only the converging lvextend and the size read
// follow.
func TestLinearNodeFailoverNoSecondCreate(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 0, Stdout: `kubusan.io/managed`}, // tags probe: LV exists, ours
		fakeexec.Result{ExitCode: 0, Stdout: ``},                   // lvextend (converge size)
		fakeexec.Result{ExitCode: 0, Stdout: `104857600`},          // lvs size
	)

	dead := metav1.NewTime(time.Now().Add(-2 * executorLease))
	lv := newLinearLv("vol-lv2", v1alpha1.LinearLvModeCreate, hMib*100)
	controllerutil.AddFinalizer(lv, config.Finalizer)
	lv.Status = v1alpha1.LinearLvStatus{
		Phase:              v1alpha1.LinearLvPhaseClaimed,
		ExecutorNode:       hNodeB,
		ClaimedAt:          &dead,
		ObservedGeneration: lv.Generation,
	}

	c := linearClient(lv, eligibleInventory())
	if _, err := reconcileLinear(t, c, record.NewFakeRecorder(32), "vol-lv2"); err != nil {
		t.Fatalf("failover pass: %v", err)
	}

	got := getLinearLv(t, c, "vol-lv2")
	if got.Status.Phase != v1alpha1.LinearLvPhaseLVMComplete {
		t.Errorf("phase = %q, want LVMComplete after failover", got.Status.Phase)
	}
	if got.Status.ExecutorNode != hNodeA {
		t.Errorf("executor = %q, want the failover node %q", got.Status.ExecutorNode, hNodeA)
	}
	if n := countLvmSubcommand(fake, "lvcreate"); n != 0 {
		t.Errorf("failover ran %d lvcreate commands, want 0", n)
	}
	if n := countLvmSubcommand(fake, "lvremove"); n != 0 {
		t.Errorf("failover ran %d lvremove commands, want 0", n)
	}
}

// TestLinearNodeForeignLvRefused pins the issue #307 adoption rule on the
// probe path: an LV with a colliding name that does not carry the driver's
// ownership tags is never adopted and never destroyed — the request fails
// terminally and loudly.
func TestLinearNodeForeignLvRefused(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 0, Stdout: `someone-elses-tag`}, // tags probe: foreign LV
	)

	c := linearClient(newLinearLv("vol-lv3", v1alpha1.LinearLvModeCreate, hMib*100), eligibleInventory())
	rec := record.NewFakeRecorder(32)

	if _, err := reconcileLinear(t, c, rec, "vol-lv3"); err == nil {
		t.Fatal("foreign LV must fail the pass")
	}
	got := getLinearLv(t, c, "vol-lv3")
	if got.Status.Phase != v1alpha1.LinearLvPhaseFailed {
		t.Errorf("phase = %q, want Failed", got.Status.Phase)
	}
	if !strings.Contains(got.Status.Message, "ownership tag") {
		t.Errorf("message = %q, must name the ownership refusal", got.Status.Message)
	}
	if n := countLvmSubcommand(fake, "lvcreate"); n != 0 {
		t.Errorf("ran %d lvcreate commands against a foreign LV, want 0", n)
	}
	if n := countLvmSubcommand(fake, "lvremove"); n != 0 {
		t.Errorf("ran %d lvremove commands against a foreign LV, want 0", n)
	}
}

// TestLinearNodeRemoveCompletesThenReleasesFinalizer pins the teardown:
// a Remove generation is claimed (even right after a published create),
// the LV is removed, and a later owner-GC deletion of the request itself
// converges through the finalizer without touching a gone LV again.
func TestLinearNodeRemoveCompletesThenReleasesFinalizer(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 0, Stdout: `kubusan.io/managed`},                            // probe: present
		fakeexec.Result{ExitCode: 0, Stdout: ``},                                              // lvremove
		fakeexec.Result{ExitCode: 5, Stdout: `  Failed to find logical volume "vg0/vol-lv4"`}, // deletion-pass probe: gone
	)

	lv := newLinearLv("vol-lv4", v1alpha1.LinearLvModeRemove, hMib*100)
	lv.Generation = 2
	controllerutil.AddFinalizer(lv, config.Finalizer)
	lv.Status = v1alpha1.LinearLvStatus{
		Phase:              v1alpha1.LinearLvPhasePublished,
		ExecutorNode:       hNodeA,
		ObservedGeneration: 1,
	}

	c := linearClient(lv, eligibleInventory())
	rec := record.NewFakeRecorder(32)

	if _, err := reconcileLinear(t, c, rec, "vol-lv4"); err != nil {
		t.Fatalf("remove pass: %v", err)
	}
	got := getLinearLv(t, c, "vol-lv4")
	if got.Status.Phase != v1alpha1.LinearLvPhaseLVMComplete || got.Status.ObservedGeneration != 2 {
		t.Errorf("status after remove = %+v, want LVMComplete/2", got.Status)
	}
	if got.Status.LvPath != "" || got.Status.SizeBytes != 0 {
		t.Errorf("removed LV must report no path/size: %+v", got.Status)
	}
	if n := countLvmSubcommand(fake, "lvremove"); n != 1 {
		t.Errorf("ran %d lvremove commands, want exactly 1", n)
	}

	// Owner-GC deletes the request; our finalizer path confirms reality
	// (gone) and releases without another destructive call.
	if err := c.Delete(context.Background(), getLinearLv(t, c, "vol-lv4")); err != nil {
		t.Fatal(err)
	}
	if _, err := reconcileLinear(t, c, rec, "vol-lv4"); err != nil {
		t.Fatalf("deletion pass: %v", err)
	}
	err := c.Get(context.Background(),
		types.NamespacedName{Name: "vol-lv4", Namespace: config.Namespace}, &v1alpha1.LinearLv{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("LinearLv stuck behind its finalizer: %v", err)
	}
	if n := countLvmSubcommand(fake, "lvremove"); n != 1 {
		t.Errorf("deletion pass ran another lvremove (total %d), want still 1", n)
	}
}

// TestLinearNodeGrowClaimsNewGeneration pins grow: a Published request
// whose generation was bumped (monotonically larger requestedSizeBytes)
// is new work — claim, extend, complete at the new generation, never a
// fresh create.
func TestLinearNodeGrowClaimsNewGeneration(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 0, Stdout: `kubusan.io/managed`}, // probe: present
		fakeexec.Result{ExitCode: 0, Stdout: ``},                   // lvextend --size 200MiB
		fakeexec.Result{ExitCode: 0, Stdout: `209715200`},          // lvs size
	)

	lv := newLinearLv("vol-lv5", v1alpha1.LinearLvModeGrow, hMib*200)
	lv.Generation = 2
	controllerutil.AddFinalizer(lv, config.Finalizer)
	lv.Status = v1alpha1.LinearLvStatus{
		Phase:              v1alpha1.LinearLvPhasePublished,
		ExecutorNode:       hNodeA,
		ObservedGeneration: 1,
		SizeBytes:          100 * hMib,
		LvPath:             "/dev/vg0/vol-lv5",
	}

	c := linearClient(lv, eligibleInventory())
	if _, err := reconcileLinear(t, c, record.NewFakeRecorder(32), "vol-lv5"); err != nil {
		t.Fatalf("grow pass: %v", err)
	}

	got := getLinearLv(t, c, "vol-lv5")
	if got.Status.Phase != v1alpha1.LinearLvPhaseLVMComplete || got.Status.ObservedGeneration != 2 {
		t.Errorf("status after grow = %+v, want LVMComplete/2", got.Status)
	}
	if got.Status.SizeBytes != 200*hMib {
		t.Errorf("sizeBytes = %d, want %d", got.Status.SizeBytes, 200*hMib)
	}
	if n := countLvmSubcommand(fake, "lvcreate"); n != 0 {
		t.Errorf("grow ran %d lvcreate commands, want 0", n)
	}
	joined := joinHandoffCalls(fake, "lvm")
	if !strings.Contains(joined, "lvextend --devicesfile vg0 --size 209715200b") {
		t.Errorf("expected a converge lvextend at the requested size:\n%s", joined)
	}
}

// TestLinearNodeSkipsWhenNotStorageEligible pins the gate: without a
// fresh inventory report naming the VG for this node, the request is not
// claimed and no LVM runs (operators may schedule the cluster manager and
// unqualified nodes away from the storage workers).
func TestLinearNodeSkipsWhenNotStorageEligible(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("lvm", 1, "refused: not a storage node")

	// Inventory exists but names a different node only.
	inv := eligibleInventory()
	inv.Status.Nodes[0].Name = hNodeB

	c := linearClient(newLinearLv("vol-lv6", v1alpha1.LinearLvModeCreate, hMib*100), inv)
	res, err := reconcileLinear(t, c, record.NewFakeRecorder(32), "vol-lv6")
	if err != nil {
		t.Fatalf("ineligible pass must not error: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Error("ineligible pass must re-arm its own poll")
	}
	got := getLinearLv(t, c, "vol-lv6")
	if got.Status.Phase != v1alpha1.LinearLvPhasePending || got.Status.ExecutorNode != "" {
		t.Errorf("ineligible node claimed the request: %+v", got.Status)
	}
	if calls := fake.Calls("lvm"); len(calls) != 0 {
		t.Errorf("ineligible node ran LVM: %v", calls)
	}
}

// TestLinearNodeLeavesLVOnManualDelete pins the deletion guard: a request
// deleted WITHOUT Remove mode (manual delete of a mid-air request, or GC
// racing a completed create) releases our finalizer but never touches the
// LV — the data decision belongs to the Volume.
func TestLinearNodeLeavesLVOnManualDelete(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.Add("lvm", 1, "refused: no LVM allowed on this path")

	lv := newLinearLv("vol-lv7", v1alpha1.LinearLvModeCreate, hMib*100)
	controllerutil.AddFinalizer(lv, config.Finalizer)
	lv.Status = v1alpha1.LinearLvStatus{
		Phase:              v1alpha1.LinearLvPhasePublished,
		ExecutorNode:       hNodeA,
		ObservedGeneration: 1,
	}

	c := linearClient(lv, eligibleInventory())
	if err := c.Delete(context.Background(), getLinearLv(t, c, "vol-lv7")); err != nil {
		t.Fatal(err)
	}
	if _, err := reconcileLinear(t, c, record.NewFakeRecorder(32), "vol-lv7"); err != nil {
		t.Fatalf("manual-delete pass: %v", err)
	}
	err := c.Get(context.Background(),
		types.NamespacedName{Name: "vol-lv7", Namespace: config.Namespace}, &v1alpha1.LinearLv{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("request stuck behind finalizer: %v", err)
	}
	if calls := fake.Calls("lvm"); len(calls) != 0 {
		t.Errorf("manual delete touched LVM: %v", calls)
	}
}
