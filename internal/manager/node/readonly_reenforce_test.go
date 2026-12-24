// SPDX-License-Identifier: Apache-2.0

// Issue #300 (finding KSA-05): the kernel read-only flag a Block publish
// sets on this node's dm wrapper is NOT carried by a device-mapper table
// load.  The reload that converges an expanded volume's size -- and the one
// that heals a crash-wedged device -- therefore cleared it in silence,
// leaving a read-only volume writable until the next publish.  These tests
// drive the real attach flow (fake API + fakeexec) and assert the node
// controller re-applies and verifies read-only immediately after the resume,
// leaves writable volumes alone, and fails loudly rather than silently
// writable when the flag will not take.
//
// The flow is drivable here because the host device-tree probe behind
// dm.Create is injected (suite_test.go, issue #567): a stubbed create
// is reported as "path visible", independent of whether this host's
// /proc/1/root can be read (see the note in node_controllers_test.go
// for what remains integration-only).

package node

import (
	"slices"
	"strings"
	"testing"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/common/dm"
	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

const (
	// The concurrent-expansion shape: the thin LV has already grown, the
	// Volume status still publishes the old size, so the attach flow loads
	// new tables and resumes -- the exact reload that used to clear RO.
	roGrownBytes     = 200 * hMib
	roPublishedBytes = 100 * hMib
)

// roReenforceVolume builds the Volume of a provisioned thin Block volume
// this node has attached, with the access modes under test.
func roReenforceVolume(name string, modes []v1alpha1.VolumeAccessMode, publishedBytes int64) *v1alpha1.Volume {
	volume := &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec: v1alpha1.VolumeSpec{
			VgName:        hVg,
			Mode:          v1alpha1.VolumeModeThin,
			Type:          v1alpha1.VolumeType{Block: &v1alpha1.VolumeTypeBlock{}},
			Contents:      v1alpha1.VolumeContents{ContentsType: v1alpha1.VolumeContentsTypeEmpty},
			AccessModes:   modes,
			SizeBytes:     roGrownBytes,
			AttachToNodes: []string{hNodeA},
		},
	}
	volume.Status.SizeBytes = publishedBytes
	apimeta.SetStatusCondition(&volume.Status.Conditions, metav1.Condition{
		Type: v1alpha1.VolumeConditionAvailable, Status: metav1.ConditionTrue, Reason: "Test",
	})
	return volume
}

// roReenforcePool is the ThinPoolLv of such a volume: its thin LV active on
// this node, already at the grown size the flow converges onto.
func roReenforcePool(name string) *v1alpha1.ThinPoolLv {
	pool := &v1alpha1.ThinPoolLv{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec: v1alpha1.ThinPoolLvSpec{
			VgName:       hVg,
			SizeBytes:    roGrownBytes,
			ActiveOnNode: hNodeA,
			ThinLvs: []v1alpha1.ThinLvSpec{{
				Name:      "thin-" + name,
				SizeBytes: roGrownBytes,
				Contents:  v1alpha1.ThinLvContents{ContentsType: v1alpha1.ThinLvContentsTypeEmpty},
				State:     v1alpha1.ThinLvSpecState{Name: v1alpha1.ThinLvSpecStateNameActive},
			}},
		},
	}
	pool.Status.ActiveOnNode = hNodeA
	pool.Status.ThinLvs = []v1alpha1.ThinLvStatus{{
		Name:      "thin-" + name,
		SizeBytes: roGrownBytes,
		State:     v1alpha1.ThinLvStatusState{Name: v1alpha1.ThinLvStatusStateNameActive},
	}}
	apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ThinPoolLvConditionActive, Status: metav1.ConditionTrue, Reason: "Test",
	})
	return pool
}

// roAttachFakes scripts dmsetup for a fresh attach (the lower device does
// not exist yet, so reality-sync proceeds straight to create + resume) and
// the backing LV already at the demanded size.
func roAttachFakes(t *testing.T) *fakeexec.Fake {
	t.Helper()

	fake := fakeexec.New(t)
	fake.AddSequence("dmsetup",
		fakeexec.Result{ExitCode: 1, Stdout: "Device does not exist."}, // dm lower status
		fakeexec.Result{ExitCode: 0},                                   // create, mknodes, load, resume
	)
	fake.Add("lvm", 0, "209715200") // 200 MiB: the LV matches what the flow demands
	return fake
}

// firstCallWithPrefix locates the first recorded host command starting with
// prefix in the global call order ("blockdev --setro", "dmsetup resume",
// ...).  AllCalls renders every invocation as "<command> <args>", and the
// wrapper fakes render under their own names, so the prefix pins the real
// command.  Returns -1 when absent.
func firstCallWithPrefix(fake *fakeexec.Fake, prefix string) int {
	for i, call := range fake.AllCalls() {
		if strings.HasPrefix(call, prefix) {
			return i
		}
	}
	return -1
}

// lastCallWithPrefix is firstCallWithPrefix searched from the end: the
// position of the LAST reload, which is the one the flag has to survive.
func lastCallWithPrefix(fake *fakeexec.Fake, prefix string) int {
	calls := fake.AllCalls()
	for i := len(calls) - 1; i >= 0; i-- {
		if strings.HasPrefix(calls[i], prefix) {
			return i
		}
	}
	return -1
}

// The acceptance case: a read-only Block volume whose size converges while
// it is attached.  The resume must be followed by the read-only
// re-enforcement on this node's device, in the setro-then-getro order the
// publish side uses, and the attach must succeed.
func TestReadOnlyReenforcedAfterAttachResume(t *testing.T) {
	pinLocalNode(t)
	fake := roAttachFakes(t)
	fake.AddSequence("blockdev",
		fakeexec.Result{ExitCode: 0},              // --setro
		fakeexec.Result{ExitCode: 0, Stdout: "1"}, // --getro confirms
	)

	rec := record.NewFakeRecorder(32)
	c := handoffClient(
		roReenforceVolume("vol300-rox", []v1alpha1.VolumeAccessMode{
			v1alpha1.VolumeAccessModeMultiNodeReaderOnly,
		}, roPublishedBytes),
		roReenforcePool("vol300-rox"),
	)
	attachWake.reset("vol300-rox")

	if err := reconcileVolumeNode(t, c, rec, "vol300-rox"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	device := dm.GetDevicePath("vol300-rox")
	resume := lastCallWithPrefix(fake, "dmsetup resume")
	if resume < 0 {
		t.Fatal("the test did not reach the table reload it is about")
	}
	calls := fake.Calls("blockdev")
	if len(calls) != 2 {
		t.Fatalf("blockdev calls = %v, want --setro then --getro on %s", calls, device)
	}
	if len(calls[0]) != 2 || calls[0][0] != "--setro" || calls[0][1] != device {
		t.Errorf("first blockdev call = %v, want [--setro %s]", calls[0], device)
	}
	if len(calls[1]) != 2 || calls[1][0] != "--getro" || calls[1][1] != device {
		t.Errorf("second blockdev call = %v, want [--getro %s]", calls[1], device)
	}
	// Ordering IS the fix: enforcing before the reload would clear nothing.
	if setro := firstCallWithPrefix(fake, "blockdev --setro"); setro < resume {
		t.Errorf("read-only was enforced (call %d) before the final table reload (call %d):\n%v",
			setro, resume, fake.AllCalls())
	}
	expectNoEvent(t, rec, "ReadOnlyEnforceFailed")

	// The re-enforcement runs before this node is published as attached,
	// which is what CSI NodeStageVolume waits for.
	if volume := getHandoffVolume(t, c, "vol300-rox"); !slices.Contains(volume.Status.AttachedToNodes, hNodeA) {
		t.Errorf("status.AttachedToNodes = %v, want %s after a successful attach",
			volume.Status.AttachedToNodes, hNodeA)
	}
}

// A writable volume must never have its device set read-only by the
// controller: the re-enforcement is gated on the declared access modes, and
// touching it would break the consumer.
func TestWritableVolumeGetsNoSetroOnResume(t *testing.T) {
	pinLocalNode(t)
	fake := roAttachFakes(t)
	fake.Add("blockdev", 0, "1")

	rec := record.NewFakeRecorder(32)
	c := handoffClient(
		roReenforceVolume("vol300-rwo", []v1alpha1.VolumeAccessMode{
			v1alpha1.VolumeAccessModeSingleNodeSingleWriter,
		}, roPublishedBytes),
		roReenforcePool("vol300-rwo"),
	)
	attachWake.reset("vol300-rwo")

	if err := reconcileVolumeNode(t, c, rec, "vol300-rwo"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if resume := lastCallWithPrefix(fake, "dmsetup resume"); resume < 0 {
		t.Fatal("the test did not reach the table reload it is about")
	}
	if calls := fake.Calls("blockdev"); len(calls) != 0 {
		t.Errorf("a writable volume must never be set read-only, got %v", calls)
	}
	expectNoEvent(t, rec, "ReadOnlyEnforceFailed")
}

// The rebuild path of the acceptance: a crash left the lower device on the
// zero placeholder while a live read-only consumer still holds the upper
// device open.  The flow reloads the tables in place (never tearing the
// device away from its holder) -- so this is a table reload of a device with
// a live RO consumer, and read-only must come back out of it too.
func TestReadOnlyReenforcedAfterInPlaceRebuild(t *testing.T) {
	pinLocalNode(t)
	fake := fakeexec.New(t)
	fake.AddSequence("dmsetup",
		fakeexec.Result{ExitCode: 0, Stdout: "kubusan-lower-vol300-rebuild: 0 512 zero"},
		fakeexec.Result{ExitCode: 0, Stdout: "State: [SUSPENDED]"},
		fakeexec.Result{ExitCode: 0, Stdout: "1"}, // the RO consumer holds it open
		fakeexec.Result{ExitCode: 0},              // create, mknodes, load, resume
	)
	fake.Add("lvm", 0, "209715200")
	fake.AddSequence("blockdev",
		fakeexec.Result{ExitCode: 0},
		fakeexec.Result{ExitCode: 0, Stdout: "1"},
	)

	rec := record.NewFakeRecorder(32)
	c := handoffClient(
		roReenforceVolume("vol300-rebuild", []v1alpha1.VolumeAccessMode{
			v1alpha1.VolumeAccessModeSingleNodeReaderOnly,
		}, roGrownBytes),
		roReenforcePool("vol300-rebuild"),
	)
	attachWake.reset("vol300-rebuild")

	if err := reconcileVolumeNode(t, c, rec, "vol300-rebuild"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	// The reload is what the flag has to survive: pin it first.
	resume := lastCallWithPrefix(fake, "dmsetup resume")
	if resume < 0 {
		t.Fatal("the rebuild did not reload the tables")
	}
	device := dm.GetDevicePath("vol300-rebuild")
	calls := fake.Calls("blockdev")
	if len(calls) != 2 || calls[0][0] != "--setro" || calls[0][1] != device {
		t.Errorf("blockdev calls = %v, want --setro %s then --getro", calls, device)
	}
	if setro := firstCallWithPrefix(fake, "blockdev --setro"); setro < resume {
		t.Errorf("read-only was enforced (call %d) before the rebuild's table reload (call %d)",
			setro, resume)
	}
	expectNoEvent(t, rec, "ReadOnlyEnforceFailed")
}

// An RO volume must never stay writable in silence: when the flag does not
// take, the reconcile fails, the operator gets a warning event, and this
// node is not published as attached (NodeStageVolume keeps waiting instead
// of handing the device to a consumer).
func TestReadOnlyReenforceFailureIsSurfaced(t *testing.T) {
	pinLocalNode(t)
	fake := roAttachFakes(t)
	fake.AddSequence("blockdev",
		fakeexec.Result{ExitCode: 0},              // --setro "succeeds"
		fakeexec.Result{ExitCode: 0, Stdout: "0"}, // --getro: still writable
	)

	rec := record.NewFakeRecorder(32)
	c := handoffClient(
		roReenforceVolume("vol300-stuck", []v1alpha1.VolumeAccessMode{
			v1alpha1.VolumeAccessModeMultiNodeReaderOnly,
		}, roGrownBytes),
		roReenforcePool("vol300-stuck"),
	)
	attachWake.reset("vol300-stuck")

	err := reconcileVolumeNode(t, c, rec, "vol300-stuck")
	if err == nil {
		t.Fatal("a read-only volume that stayed writable must fail the reconcile")
	}
	if !strings.Contains(err.Error(), "read-only") {
		t.Errorf("error must name the read-only enforcement, got %v", err)
	}
	expectEvent(t, rec, "ReadOnlyEnforceFailed")

	if volume := getHandoffVolume(t, c, "vol300-stuck"); slices.Contains(volume.Status.AttachedToNodes, hNodeA) {
		t.Errorf("status.AttachedToNodes = %v, must not list %s while read-only is unverified",
			volume.Status.AttachedToNodes, hNodeA)
	}
}
