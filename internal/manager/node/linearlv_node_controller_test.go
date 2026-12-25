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

// --- issue #616: cross-mode clone targets release their create-time activation ---
//
// lvcreate brings the linear LV up on THIS (executor) node, and sanlock
// keeps a whole-LV active on exactly one node. A clone target is
// populated on the node where the SOURCE thin pool is active (issue #611
// fixed the label), while the executor's own Volume-level release only
// runs once the Volume is Available - which waits for that population.
// Without an executor-side release the population node dead-locks on
// "LV locked by other host" (OCP5 evidence in the issue). The executor
// must therefore hand the activation over immediately after realizing a
// Create of a clone-target LV - and touch nothing else: empty targets,
// grows and foreign claims keep today's command sequences bit-for-bit.

// ownerVolumeCR builds the owner Volume the executor consults for the
// issue #616 release decision.
func ownerVolumeCR(name string, contents v1alpha1.VolumeContents) *v1alpha1.Volume {
	return &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec: v1alpha1.VolumeSpec{
			VgName:    hVg,
			Mode:      v1alpha1.VolumeModeLinear,
			Type:      v1alpha1.VolumeType{Block: &v1alpha1.VolumeTypeBlock{}},
			SizeBytes: 100 * hMib,
			Contents:  contents,
		},
	}
}

func cloneContents() v1alpha1.VolumeContents {
	return v1alpha1.VolumeContents{
		ContentsType:  v1alpha1.VolumeContentsTypeCloneSnapshot,
		CloneSnapshot: &v1alpha1.VolumeContentsCloneSnapshot{SourceSnapshot: "snap-616"},
	}
}

// attachVolumeOwner wires the request exactly like LinearBlobManager does
// (SetOwnerReference with the Volume as controller).
func attachVolumeOwner(t *testing.T, lv *v1alpha1.LinearLv, volume *v1alpha1.Volume) {
	t.Helper()
	if err := controllerutil.SetOwnerReference(volume, lv, config.Scheme); err != nil {
		t.Fatalf("set owner reference: %v", err)
	}
}

// lvmCall returns the argument list of the first lvm invocation with the
// given verb, or nil when there is none.
func lvmCall(fake *fakeexec.Fake, verb string) []string {
	for _, args := range fake.Calls("lvm") {
		if len(args) > 0 && args[0] == verb {
			return args
		}
	}
	return nil
}

// TestLinearNodeCloneTargetReleasesCreateActivation pins the fix: a
// Create for a Volume cloned from a snapshot releases the create-time
// activation (lvchange -an) after the size converged and BEFORE
// LVMComplete, so the population node (where the source pool is active)
// can activate the LV itself. lvcreate itself keeps --activate ey: the
// creation-time zeroing (--zero y) requires an active creation.
func TestLinearNodeCloneTargetReleasesCreateActivation(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 5, Stdout: `  Failed to find logical volume "vg0/vol-616a"`}, // tags probe: absent
		fakeexec.Result{ExitCode: 0, Stdout: ``},                                               // lvcreate (still --activate ey)
		fakeexec.Result{ExitCode: 0, Stdout: ``},                                               // lvextend (converge size)
		fakeexec.Result{ExitCode: 0, Stdout: `104857600`},                                      // lvs size
		fakeexec.Result{ExitCode: 0, Stdout: ``},                                               // lvchange -an (issue #616 release)
	)

	volume := ownerVolumeCR("vol-616a", cloneContents())
	lv := newLinearLv("vol-616a", v1alpha1.LinearLvModeCreate, hMib*100)
	attachVolumeOwner(t, lv, volume)

	c := linearClient(lv, volume, eligibleInventory())
	if _, err := reconcileLinear(t, c, record.NewFakeRecorder(32), "vol-616a"); err != nil {
		t.Fatalf("clone-target create pass: %v", err)
	}

	got := getLinearLv(t, c, "vol-616a")
	if got.Status.Phase != v1alpha1.LinearLvPhaseLVMComplete {
		t.Errorf("phase = %q, want LVMComplete", got.Status.Phase)
	}

	calls := fake.Calls("lvm")
	// The release must be the LAST LVM call (after the size read, before
	// any status write could publish the completion).  commands.Lvm
	// prepends its global --config block, so pin shape, not position:
	// verb first, then the release triple, device last.
	last := calls[len(calls)-1]
	if len(last) < 2 || last[0] != "lvchange" || last[len(last)-1] != "vg0/vol-616a" {
		t.Fatalf("last lvm call = %v, want an lvchange of vg0/vol-616a (the #616 release)", last)
	}
	if !containsPair(last, "--activate", "n") {
		t.Errorf("release call = %v, want --activate n", last)
	}
	if !containsPair(last, "--devicesfile", hVg) {
		t.Errorf("release call = %v, want --devicesfile %s", last, hVg)
	}
	// lvcreate keeps its active creation (zeroing semantics).
	if create := lvmCall(fake, "lvcreate"); create == nil ||
		!containsPair(create, "--activate", "ey") {
		t.Errorf("lvcreate = %v, want it to keep --activate ey (issue #616 releases afterwards, #304 semantics unchanged)", create)
	}

	// A second pass (LVMComplete awaiting publication) re-runs nothing.
	before := len(calls)
	if _, err := reconcileLinear(t, c, record.NewFakeRecorder(32), "vol-616a"); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if after := len(fake.Calls("lvm")); after != before {
		t.Errorf("LVM re-invoked while LVMComplete: %d before, %d after", before, after)
	}
}

// containsPair reports whether args contain want[0] immediately followed
// by want[1].
func containsPair(args []string, want ...string) bool {
	for i := 0; i+len(want) <= len(args); i++ {
		match := true
		for j, w := range want {
			if args[i+j] != w {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// TestLinearNodeEmptyTargetKeepsCreateActivation pins the untouched
// normal path: a Create whose owner Volume is EMPTY keeps today's command
// sequence bit-for-bit (no lvchange) - its population runs on THIS node
// (the executor is the population node for empty targets) and releases
// the activation itself at the end.
func TestLinearNodeEmptyTargetKeepsCreateActivation(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 5, Stdout: `  Failed to find logical volume "vg0/vol-616b"`}, // tags probe: absent
		fakeexec.Result{ExitCode: 0, Stdout: ``},                                               // lvcreate
		fakeexec.Result{ExitCode: 0, Stdout: ``},                                               // lvextend
		fakeexec.Result{ExitCode: 0, Stdout: `104857600`},                                      // lvs size
	)

	volume := ownerVolumeCR("vol-616b", v1alpha1.VolumeContents{ContentsType: v1alpha1.VolumeContentsTypeEmpty})
	lv := newLinearLv("vol-616b", v1alpha1.LinearLvModeCreate, hMib*100)
	attachVolumeOwner(t, lv, volume)

	c := linearClient(lv, volume, eligibleInventory())
	if _, err := reconcileLinear(t, c, record.NewFakeRecorder(32), "vol-616b"); err != nil {
		t.Fatalf("empty-target create pass: %v", err)
	}
	if got := getLinearLv(t, c, "vol-616b"); got.Status.Phase != v1alpha1.LinearLvPhaseLVMComplete {
		t.Fatalf("phase = %q, want LVMComplete", got.Status.Phase)
	}
	if n := countLvmSubcommand(fake, "lvchange"); n != 0 {
		t.Errorf("empty target ran %d lvchange commands, want 0 (normal linear path must stay unchanged)", n)
	}
}

// TestLinearNodeCloneTargetFailoverAlsoReleases pins the retry hole: a
// predecessor crashed after lvcreate (LV exists, tagged), this node
// adopts; the release predicate keys on the request (Create + clone
// owner), not on whether THIS pass ran lvcreate - otherwise a failed
// first release attempt could never converge.
func TestLinearNodeCloneTargetFailoverAlsoReleases(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 0, Stdout: `kubusan.io/managed`}, // tags probe: LV exists, ours
		fakeexec.Result{ExitCode: 0, Stdout: ``},                   // lvextend (converge size)
		fakeexec.Result{ExitCode: 0, Stdout: `104857600`},          // lvs size
		fakeexec.Result{ExitCode: 0, Stdout: ``},                   // lvchange -an (issue #616 release)
	)

	volume := ownerVolumeCR("vol-616c", cloneContents())
	dead := metav1.NewTime(time.Now().Add(-2 * executorLease))
	lv := newLinearLv("vol-616c", v1alpha1.LinearLvModeCreate, hMib*100)
	attachVolumeOwner(t, lv, volume)
	controllerutil.AddFinalizer(lv, config.Finalizer)
	lv.Status = v1alpha1.LinearLvStatus{
		Phase:              v1alpha1.LinearLvPhaseClaimed,
		ExecutorNode:       hNodeB,
		ClaimedAt:          &dead,
		ObservedGeneration: lv.Generation,
	}

	c := linearClient(lv, volume, eligibleInventory())
	if _, err := reconcileLinear(t, c, record.NewFakeRecorder(32), "vol-616c"); err != nil {
		t.Fatalf("clone-target failover pass: %v", err)
	}
	if got := getLinearLv(t, c, "vol-616c"); got.Status.Phase != v1alpha1.LinearLvPhaseLVMComplete {
		t.Fatalf("phase = %q, want LVMComplete after failover", got.Status.Phase)
	}
	if n := countLvmSubcommand(fake, "lvcreate"); n != 0 {
		t.Errorf("failover ran %d lvcreate commands, want 0", n)
	}
	if n := countLvmSubcommand(fake, "lvchange"); n != 1 {
		t.Errorf("failover ran %d lvchange commands, want exactly 1 (the #616 release)", n)
	}
}

// TestLinearNodeCloneTargetWithoutOwnerVolumeKeepsActivation pins the
// conservative side: when the owner Volume is already gone (deletion
// racing the create) the executor does NOT guess - the deletion flow
// deactivates the LV on every node (deactivateLinearForDeletion), and
// releasing based on a dangling reference is not this pass's call.
func TestLinearNodeCloneTargetWithoutOwnerVolumeKeepsActivation(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 5, Stdout: `  Failed to find logical volume "vg0/vol-616d"`}, // tags probe: absent
		fakeexec.Result{ExitCode: 0, Stdout: ``},                                               // lvcreate
		fakeexec.Result{ExitCode: 0, Stdout: ``},                                               // lvextend
		fakeexec.Result{ExitCode: 0, Stdout: `104857600`},                                      // lvs size
	)

	// Owner reference to a Volume the API does not have.
	ghost := ownerVolumeCR("vol-616d", cloneContents())
	lv := newLinearLv("vol-616d", v1alpha1.LinearLvModeCreate, hMib*100)
	attachVolumeOwner(t, lv, ghost)

	c := linearClient(lv, eligibleInventory()) // NO owner volume
	if _, err := reconcileLinear(t, c, record.NewFakeRecorder(32), "vol-616d"); err != nil {
		t.Fatalf("owner-gone create pass: %v", err)
	}
	if got := getLinearLv(t, c, "vol-616d"); got.Status.Phase != v1alpha1.LinearLvPhaseLVMComplete {
		t.Fatalf("phase = %q, want LVMComplete", got.Status.Phase)
	}
	if n := countLvmSubcommand(fake, "lvchange"); n != 0 {
		t.Errorf("owner-gone target ran %d lvchange commands, want 0", n)
	}
}

// TestLinearNodeGrowOfCloneVolumeDoesNotRelease pins the Grow gate: even
// for a clone Volume, a Grow must never deactivate - its previous
// generation can legitimately be active elsewhere.
func TestLinearNodeGrowOfCloneVolumeDoesNotRelease(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.AddSequence("lvm",
		fakeexec.Result{ExitCode: 0, Stdout: `kubusan.io/managed`}, // probe: present
		fakeexec.Result{ExitCode: 0, Stdout: ``},                   // lvextend --size 200MiB
		fakeexec.Result{ExitCode: 0, Stdout: `209715200`},          // lvs size
	)

	volume := ownerVolumeCR("vol-616e", cloneContents())
	lv := newLinearLv("vol-616e", v1alpha1.LinearLvModeGrow, hMib*200)
	attachVolumeOwner(t, lv, volume)
	lv.Generation = 2
	controllerutil.AddFinalizer(lv, config.Finalizer)
	lv.Status = v1alpha1.LinearLvStatus{
		Phase:              v1alpha1.LinearLvPhasePublished,
		ExecutorNode:       hNodeA,
		ObservedGeneration: 1,
		SizeBytes:          100 * hMib,
		LvPath:             "/dev/vg0/vol-616e",
	}

	c := linearClient(lv, volume, eligibleInventory())
	if _, err := reconcileLinear(t, c, record.NewFakeRecorder(32), "vol-616e"); err != nil {
		t.Fatalf("grow pass: %v", err)
	}
	if n := countLvmSubcommand(fake, "lvchange"); n != 0 {
		t.Errorf("grow of a clone volume ran %d lvchange commands, want 0 (Grow never releases)", n)
	}
}
