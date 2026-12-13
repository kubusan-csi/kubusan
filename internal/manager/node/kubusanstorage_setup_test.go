// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/manager/common/storageplan"
)

func setupCR(devices ...v1alpha1.StorageDevice) *v1alpha1.KubuSanStorage {
	cr := &v1alpha1.KubuSanStorage{}
	cr.Name = "wizard"
	cr.Namespace = "kubusan-system"
	cr.Spec.VgName = "kubusan-vg"
	cr.Spec.MetadataSize = 64
	cr.Spec.EnableSetup = true
	cr.Spec.Devices = devices
	return cr
}

// recorder captures the command sequence; canned errors are keyed by
// the command verb.  pvsVg makes the pvs seam answer "this device is
// a PV of <vg>" ("" = no PV label at all); runHostContent makes the
// lsblk content scan answer "content present".
type lvmRecorder struct {
	calls          []string
	errs           map[string]string // verb -> error text
	pvsVg          string
	runHostContent bool
}

func (l *lvmRecorder) lvm(args ...string) (commands.Output, error) {
	l.calls = append(l.calls, strings.Join(args, " "))
	if msg, bad := l.errs[args[0]]; bad {
		return commands.Output{Stderr: []byte(msg)}, fmt.Errorf("exit: %s", msg)
	}
	if args[0] == "pvs" && l.pvsVg != "" {
		return commands.Output{Stdout: []byte(l.pvsVg + "\n")}, nil
	}
	return commands.Output{}, nil
}

// lvmUnscoped answers the unscoped seam with the same canned facts;
// deviceIsPV's ROUTING through it is what TestDeviceIsPVUnscoped pins
// (issue #265: the scoped pvs cannot see a raw LUN on hosts with
// use_devicesfile on).
func (l *lvmRecorder) lvmUnscoped(args ...string) (commands.Output, error) {
	return l.lvm(args...)
}

func (l *lvmRecorder) runHost(args ...string) (commands.Output, error) {
	l.calls = append(l.calls, strings.Join(args, " "))
	switch args[0] {
	case "ls":
		return commands.Output{Stdout: []byte("naa.6001405aaaa\nwwn-0x6001405BBBB\nscsi-SOTHER\n")}, nil
	case "lsblk":
		// content scan: empty (no content) unless runHostContent.
		if l.runHostContent {
			return commands.Output{Stdout: []byte("ext4\n")}, nil
		}
		return commands.Output{Stdout: []byte("\n")}, nil
	}
	return commands.Output{}, nil
}

// runHostWithContent is runHost with the content scan always answering
// "content present" (the live content-gate test).
func (l *lvmRecorder) runHostWithContent(args ...string) (commands.Output, error) {
	l.runHostContent = true
	return l.runHost(args...)
}

func TestDeviceIsPVUsesUnscopedSeam(t *testing.T) {
	// Issue #265: the pre-pvcreate scan must go through lvmUnscoped -
	// on hosts with use_devicesfile on, the scoped pvs answers a raw
	// LUN with "Cannot use ...: device is not in devices file", which
	// deviceIsPV can only surface as an error (wedge on ocp4bm).
	var scoped, unscoped bool
	r := &KubuSanStorageNodeReconciler{
		lvm: func(args ...string) (commands.Output, error) {
			scoped = true
			return commands.Output{}, nil
		},
		lvmUnscoped: func(args ...string) (commands.Output, error) {
			unscoped = true
			if args[0] != "pvs" {
				t.Errorf("expected a pvs query, got %v", args)
			}
			// The live unscoped answer for an unlabeled device.
			return commands.Output{Stderr: []byte("  Failed to find physical volume \"/dev/sdd\".\n")},
				errors.New("exit code 5")
		},
	}
	vg, isPV, err := r.deviceIsPV("/dev/disk/by-id/wwn-0xdeadbeef")
	if err != nil || isPV || vg != "" {
		t.Errorf("clean no-label answer must read as plain not-a-PV, got vg=%q isPV=%v err=%v", vg, isPV, err)
	}
	if scoped || !unscoped {
		t.Errorf("deviceIsPV must query the unscoped seam (scoped=%v unscoped=%v)", scoped, unscoped)
	}
}

func TestPickByIDPath(t *testing.T) {
	links := []string{"scsi-SDISK_X", "wwn-0x6001405BBBB", "naa.6001405aaaa"}
	if got, err := pickByIDPath(links, "6001405aaaa"); err != nil || got != "/dev/disk/by-id/naa.6001405aaaa" {
		t.Errorf("naa match: got %q, err %v", got, err)
	}
	// canonical is lowercase; the wwn link carries uppercase hex.
	if got, err := pickByIDPath(links, "6001405bbbb"); err != nil || got != "/dev/disk/by-id/wwn-0x6001405BBBB" {
		t.Errorf("wwn match (case-insensitive): got %q, err %v", got, err)
	}
	if _, err := pickByIDPath(links, "6001405ffff"); err == nil {
		t.Error("unknown id must error")
	}
}

func TestRunSetupActionsVGCreateSequence(t *testing.T) {
	rec := &lvmRecorder{}
	r := &KubuSanStorageNodeReconciler{lvm: rec.lvm, lvmUnscoped: rec.lvmUnscoped, runHost: rec.runHost,
		importDevices: func(vg string) (commands.Output, error) {
			rec.calls = append(rec.calls, "importdevices "+vg)
			return commands.Output{}, nil
		}}
	cr := setupCR(
		v1alpha1.StorageDevice{WWID: "6001405aaaa"},
		v1alpha1.StorageDevice{WWID: "6001405bbbb", AllowExistingContent: true})

	actions := []storageplan.Action{
		{Kind: storageplan.ActionPVCreate, WWID: "6001405aaaa"},
		{Kind: storageplan.ActionPVCreate, WWID: "6001405bbbb", Force: true},
		{Kind: storageplan.ActionVGCreate, WWID: "6001405aaaa"},
	}
	if msg := r.runSetupActions(context.Background(), cr, actions); msg != "" {
		t.Fatalf("unexpected failure: %s", msg)
	}

	want := []string{
		"pvcreate --devicesfile kubusan-vg /dev/disk/by-id/naa.6001405aaaa",
		"pvcreate --devicesfile kubusan-vg -ff -y /dev/disk/by-id/wwn-0x6001405BBBB",
		"vgcreate --devicesfile kubusan-vg --metadatasize 64M --shared kubusan-vg " +
			"/dev/disk/by-id/naa.6001405aaaa /dev/disk/by-id/wwn-0x6001405BBBB",
		"importdevices kubusan-vg",
	}
	// pvs/lsblk/ls are the executor's read-only checks; the assertion
	// is about the mutation sequence.
	mutation := func(c string) bool {
		return strings.HasPrefix(c, "pvcreate") || strings.HasPrefix(c, "vgcreate") ||
			strings.HasPrefix(c, "vgextend") || strings.HasPrefix(c, "importdevices")
	}
	var seen []string
	for _, c := range rec.calls {
		if mutation(c) {
			seen = append(seen, c)
		}
	}
	if strings.Join(seen, "\n") != strings.Join(want, "\n") {
		t.Errorf("command sequence:\n%v\nwant:\n%v", seen, want)
	}
}

func TestRunSetupContentGateLive(t *testing.T) {
	rec := &lvmRecorder{}
	r := &KubuSanStorageNodeReconciler{lvm: rec.lvm, lvmUnscoped: rec.lvmUnscoped,
		runHost:       rec.runHostWithContent,
		importDevices: func(vg string) (commands.Output, error) { return commands.Output{}, nil }}
	cr := setupCR(v1alpha1.StorageDevice{WWID: "6001405aaaa"})

	actions := []storageplan.Action{{Kind: storageplan.ActionPVCreate, WWID: "6001405aaaa"}}
	msg := r.runSetupActions(context.Background(), cr, actions)
	if !strings.Contains(msg, "allowExistingContent") {
		t.Errorf("content without release value must refuse, got %q", msg)
	}
	for _, c := range rec.calls {
		if strings.HasPrefix(c, "pvcreate") {
			t.Errorf("must not pvcreate past the live content check: %v", rec.calls)
		}
	}
}

func TestRunSetupSkipsAlreadyPV(t *testing.T) {
	rec := &lvmRecorder{pvsVg: "kubusan-vg"}
	r := &KubuSanStorageNodeReconciler{lvm: rec.lvm, lvmUnscoped: rec.lvmUnscoped, runHost: rec.runHost,
		importDevices: func(vg string) (commands.Output, error) { return commands.Output{}, nil }}
	cr := setupCR(v1alpha1.StorageDevice{WWID: "6001405aaaa"})

	actions := []storageplan.Action{{Kind: storageplan.ActionPVCreate, WWID: "6001405aaaa"}}
	if msg := r.runSetupActions(context.Background(), cr, actions); msg != "" {
		t.Fatalf("device already PV of the managed VG must skip cleanly, got %q", msg)
	}
	for _, c := range rec.calls {
		if strings.HasPrefix(c, "pvcreate") {
			t.Errorf("already-PV device must not be re-pvcreated: %v", rec.calls)
		}
	}
}

func TestRunSetupForeignPVRefused(t *testing.T) {
	rec := &lvmRecorder{pvsVg: "other-vg"}
	r := &KubuSanStorageNodeReconciler{lvm: rec.lvm, lvmUnscoped: rec.lvmUnscoped, runHost: rec.runHost,
		importDevices: func(vg string) (commands.Output, error) { return commands.Output{}, nil }}
	cr := setupCR(v1alpha1.StorageDevice{WWID: "6001405aaaa", AllowExistingContent: true})

	actions := []storageplan.Action{{Kind: storageplan.ActionPVCreate, WWID: "6001405aaaa", Force: true}}
	msg := r.runSetupActions(context.Background(), cr, actions)
	if !strings.Contains(msg, "other-vg") {
		t.Errorf("foreign PV must be refused naming the vg, got %q", msg)
	}
}

func TestRunSetupVGCreateAlreadyExistsTolerated(t *testing.T) {
	// Status-skew race: another node's executor won. The wanted end
	// state exists, so the pass must succeed (and still create our
	// own devices file).
	rec := &lvmRecorder{errs: map[string]string{
		"vgcreate": `  Volume group "kubusan-vg" already exists`,
	}}
	var imported bool
	r := &KubuSanStorageNodeReconciler{lvm: rec.lvm, lvmUnscoped: rec.lvmUnscoped, runHost: rec.runHost,
		importDevices: func(vg string) (commands.Output, error) {
			imported = true
			return commands.Output{}, nil
		}}
	cr := setupCR(v1alpha1.StorageDevice{WWID: "6001405aaaa"})

	actions := []storageplan.Action{{Kind: storageplan.ActionVGCreate, WWID: "6001405aaaa"}}
	if msg := r.runSetupActions(context.Background(), cr, actions); msg != "" {
		t.Errorf("already-existing VG must be tolerated, got %q", msg)
	}
	if !imported {
		t.Error("devices file must still be created on this node")
	}
}

// mutationCalls filters the recorded calls down to the host
// mutations (the read-only pvs/lsblk/ls probes are noise for the
// sequence assertions).
func mutationCalls(calls []string) []string {
	var seen []string
	for _, c := range calls {
		if strings.HasPrefix(c, "pvcreate") || strings.HasPrefix(c, "vgcreate") ||
			strings.HasPrefix(c, "vgextend") || strings.HasPrefix(c, "importdevices") {
			seen = append(seen, c)
		}
	}
	return seen
}

// Issue #370: the bootstrap plan runs vgcreate --shared against the
// single first device (which initializes the PV and starts the
// sanlock global lock), and the regular pvcreate+vgextend pair for
// the remaining ones - never a pvcreate for the bootstrap device.
func TestRunSetupBootstrapVGCreateSequence(t *testing.T) {
	rec := &lvmRecorder{}
	r := &KubuSanStorageNodeReconciler{lvm: rec.lvm, lvmUnscoped: rec.lvmUnscoped, runHost: rec.runHost,
		importDevices: func(vg string) (commands.Output, error) {
			rec.calls = append(rec.calls, "importdevices "+vg)
			return commands.Output{}, nil
		}}
	cr := setupCR(
		v1alpha1.StorageDevice{WWID: "6001405aaaa"},
		v1alpha1.StorageDevice{WWID: "6001405bbbb"})

	actions := []storageplan.Action{
		{Kind: storageplan.ActionVGCreate, WWID: "6001405aaaa", Bootstrap: true},
		{Kind: storageplan.ActionPVCreate, WWID: "6001405bbbb"},
		{Kind: storageplan.ActionVGExtend, WWID: "6001405bbbb"},
	}
	if msg := r.runSetupActions(context.Background(), cr, actions); msg != "" {
		t.Fatalf("unexpected failure: %s", msg)
	}

	want := []string{
		"vgcreate --devicesfile kubusan-vg --metadatasize 64M --shared kubusan-vg " +
			"/dev/disk/by-id/naa.6001405aaaa",
		"importdevices kubusan-vg",
		"pvcreate --devicesfile kubusan-vg /dev/disk/by-id/wwn-0x6001405BBBB",
		"vgextend --devicesfile kubusan-vg " + "kubusan-vg /dev/disk/by-id/wwn-0x6001405BBBB",
	}
	seen := mutationCalls(rec.calls)
	if strings.Join(seen, "\n") != strings.Join(want, "\n") {
		t.Errorf("command sequence:\n%v\nwant:\n%v", seen, want)
	}
	for _, c := range rec.calls {
		if strings.HasPrefix(c, "pvcreate") && strings.Contains(c, "6001405aaaa") {
			t.Errorf("the bootstrap device must never be pvcreated: %v", rec.calls)
		}
	}
}

// The content gate that led pvcreate must stay in front of the
// bootstrap vgcreate (issue #370 acceptance): foreign content
// without allowExistingContent is refused, and a foreign PV is
// refused even WITH the release value - exactly the pvcreate
// semantics.
func TestRunSetupBootstrapContentGateRefuses(t *testing.T) {
	rec := &lvmRecorder{}
	r := &KubuSanStorageNodeReconciler{lvm: rec.lvm, lvmUnscoped: rec.lvmUnscoped,
		runHost:       rec.runHostWithContent,
		importDevices: func(vg string) (commands.Output, error) { return commands.Output{}, nil }}
	cr := setupCR(v1alpha1.StorageDevice{WWID: "6001405aaaa"})

	actions := []storageplan.Action{{Kind: storageplan.ActionVGCreate, WWID: "6001405aaaa", Bootstrap: true}}
	msg := r.runSetupActions(context.Background(), cr, actions)
	if !strings.Contains(msg, "allowExistingContent") {
		t.Errorf("content without release value must refuse the bootstrap vgcreate too, got %q", msg)
	}
	for _, c := range rec.calls {
		if strings.HasPrefix(c, "vgcreate") {
			t.Errorf("must not vgcreate past the live content check: %v", rec.calls)
		}
	}
}

func TestRunSetupBootstrapForeignPVRefused(t *testing.T) {
	rec := &lvmRecorder{pvsVg: "other-vg"}
	r := &KubuSanStorageNodeReconciler{lvm: rec.lvm, lvmUnscoped: rec.lvmUnscoped, runHost: rec.runHost,
		importDevices: func(vg string) (commands.Output, error) { return commands.Output{}, nil }}
	cr := setupCR(v1alpha1.StorageDevice{WWID: "6001405aaaa", AllowExistingContent: true})

	// allowExistingContent releases content, never a foreign PV -
	// same as the pvcreate path (TestRunSetupForeignPVRefused).
	actions := []storageplan.Action{{Kind: storageplan.ActionVGCreate, WWID: "6001405aaaa",
		Force: true, Bootstrap: true}}
	msg := r.runSetupActions(context.Background(), cr, actions)
	if !strings.Contains(msg, "other-vg") {
		t.Errorf("foreign PV must be refused naming the vg, got %q", msg)
	}
	for _, c := range rec.calls {
		if strings.HasPrefix(c, "vgcreate") {
			t.Errorf("must not vgcreate onto a foreign PV: %v", rec.calls)
		}
	}
}

// With allowExistingContent the bootstrap vgcreate carries the
// confirm flags (mirroring pvcreate's -ff -y as far as vgcreate
// goes: -f -y), so wiping needs no interactive prompt; blank
// devices keep the plain quickstart command without them.
func TestRunSetupBootstrapForceCarriesConfirmFlags(t *testing.T) {
	rec := &lvmRecorder{}
	r := &KubuSanStorageNodeReconciler{lvm: rec.lvm, lvmUnscoped: rec.lvmUnscoped,
		runHost:       rec.runHostWithContent,
		importDevices: func(vg string) (commands.Output, error) { return commands.Output{}, nil }}
	cr := setupCR(v1alpha1.StorageDevice{WWID: "6001405aaaa", AllowExistingContent: true})

	actions := []storageplan.Action{{Kind: storageplan.ActionVGCreate, WWID: "6001405aaaa",
		Force: true, Bootstrap: true}}
	if msg := r.runSetupActions(context.Background(), cr, actions); msg != "" {
		t.Fatalf("released content must pass, got %q", msg)
	}
	for _, c := range rec.calls {
		if strings.HasPrefix(c, "vgcreate") {
			if !strings.Contains(c, "-f -y") {
				t.Errorf("released vgcreate must carry the confirm flags, got %q", c)
			}
			return
		}
	}
	t.Errorf("expected a vgcreate call, got %v", rec.calls)
}

// Randfall (issue #370): the first device carries a leftover PV
// label from a failed earlier attempt with no owning VG (pvs
// answers "unknown").  vgcreate adopts the labeled PV directly -
// no pvcreate (which the old plan would have run and the spare-PV
// check would have wedged), no refusal.
func TestRunSetupBootstrapSparePVAdopted(t *testing.T) {
	rec := &lvmRecorder{pvsVg: "unknown"}
	r := &KubuSanStorageNodeReconciler{lvm: rec.lvm, lvmUnscoped: rec.lvmUnscoped, runHost: rec.runHost,
		importDevices: func(vg string) (commands.Output, error) { return commands.Output{}, nil }}
	cr := setupCR(v1alpha1.StorageDevice{WWID: "6001405aaaa"})

	actions := []storageplan.Action{{Kind: storageplan.ActionVGCreate, WWID: "6001405aaaa", Bootstrap: true}}
	if msg := r.runSetupActions(context.Background(), cr, actions); msg != "" {
		t.Fatalf("spare PV (no owning VG) must be adopted by vgcreate, got %q", msg)
	}
	var sawVGCreate, sawPVCreate bool
	for _, c := range rec.calls {
		if strings.HasPrefix(c, "vgcreate") {
			sawVGCreate = true
		}
		if strings.HasPrefix(c, "pvcreate") {
			sawPVCreate = true
		}
	}
	if !sawVGCreate || sawPVCreate {
		t.Errorf("expected vgcreate without pvcreate, got %v", rec.calls)
	}
}

func TestPlanGate(t *testing.T) {
	now := time.Now()
	cr := setupCR(v1alpha1.StorageDevice{WWID: "ww-a"})
	if actionsForMe(cr, "n1", now) != nil {
		t.Error("no Covered condition must block actions")
	}
	setCoveredOn(cr, metav1.ConditionFalse, "x", "x", now, 0)
	if actionsForMe(cr, "n1", now) != nil {
		t.Error("Covered=False must block actions")
	}
	setCoveredOn(cr, metav1.ConditionTrue, "x", "x", now, 0)
	cr.Status.Nodes = []v1alpha1.NodeStorageState{{
		Name: "n1", ObservedAt: metav1.NewTime(now),
		DeviceWWIDs: []string{"ww-a"},
	}}
	if got := actionsForMe(cr, "n1", now); len(got) == 0 {
		t.Error("fresh Covered=True + authorized must act")
	}
	// A long-steady True verdict must keep acting: LastTransitionTime
	// only moves on flips, and the opt-in normally comes minutes after
	// the last one (issue #263 - gating on the flip wedged setup
	// forever in the live grow E2E).
	setCoveredOn(cr, metav1.ConditionTrue, "x", "x",
		now.Add(-setupCoveredStaleness-time.Hour), 0)
	if got := actionsForMe(cr, "n1", now); len(got) == 0 {
		t.Error("steadily-True Covered with fresh reports must act (issue #263)")
	}
	// Stale evidence: a node stopped reporting, so the verdict behind
	// it is no longer recomputed and must not authorize anything.
	cr.Status.Nodes = []v1alpha1.NodeStorageState{
		{Name: "n1", ObservedAt: metav1.NewTime(now), DeviceWWIDs: []string{"ww-a"}},
		{Name: "n2", ObservedAt: metav1.NewTime(now.Add(-setupCoveredStaleness - time.Minute)),
			DeviceWWIDs: []string{"ww-a"}},
	}
	if actionsForMe(cr, "n1", now) != nil {
		t.Error("stale node reports must block actions")
	}
	// True verdict but no reports at all: nothing was ever watched.
	cr.Status.Nodes = nil
	if actionsForMe(cr, "n1", now) != nil {
		t.Error("Covered=True without any node report must block actions")
	}
}

// Issue #309 (KSA-06): a Covered=True made about an older spec
// generation must not authorize destructive setup.  Scenario as it
// raced live: LUN appended, node informer delivers the spec bump,
// executor already sees the device - only the generation tie closes
// the gate until the cluster has recomputed coverage.
func TestPlanGateGenerationTie(t *testing.T) {
	now := time.Now()
	cr := setupCR(v1alpha1.StorageDevice{WWID: "ww-a"}, v1alpha1.StorageDevice{WWID: "ww-b"})
	cr.Generation = 4
	cr.Status.ObservedGeneration = 4
	cr.Status.Nodes = []v1alpha1.NodeStorageState{{
		Name: "n1", ObservedAt: metav1.NewTime(now),
		DeviceWWIDs: []string{"ww-a", "ww-b"},
	}}
	setCoveredOn(cr, metav1.ConditionTrue,
		"AllNodesCovered", "all covered", now, 4)
	if got := actionsForMe(cr, "n1", now); len(got) == 0 {
		t.Fatal("Covered=True stamped at the current generation must act")
	}

	// Spec bump (the LUN-C append): the node sees generation 5 while
	// status and verdict still describe 4 - gate closed.
	cr.Generation = 5
	if actionsForMe(cr, "n1", now) != nil {
		t.Error("bumped generation with a status of an older one must block actions")
	}

	// Even if the status-level observedGeneration were current, a
	// Covered condition stamped at an older generation describes an
	// older coverage decision and must not act.
	cr.Status.ObservedGeneration = 5
	setCoveredOn(cr, metav1.ConditionTrue,
		"AllNodesCovered", "all covered", now, 4)
	if actionsForMe(cr, "n1", now) != nil {
		t.Error("Covered stamped at an older generation must block actions")
	}

	// Upgrade transition: an existing object carries status
	// observedGeneration but conditions without any stamp (0); zero is
	// never the current generation, so it reads as stale too.
	setCoveredOn(cr, metav1.ConditionTrue,
		"AllNodesCovered", "all covered", now, 0)
	if actionsForMe(cr, "n1", now) != nil {
		t.Error("Covered without observedGeneration (pre-upgrade object) must block actions")
	}

	// Fresh verdict for generation 5 (the cluster's recompute landed,
	// stamping status and condition together): gate opens.
	setCoveredOn(cr, metav1.ConditionTrue,
		"AllNodesCovered", "all covered", now, 5)
	if got := actionsForMe(cr, "n1", now); len(got) == 0 {
		t.Error("fresh verdict stamped at the current generation must act")
	}
}

// setCoveredOn overwrites (or appends) the Covered condition with the
// given verdict, transition time and generation stamp - the test-side
// stand-in for the cluster controller's setCond.
func setCoveredOn(cr *v1alpha1.KubuSanStorage, status metav1.ConditionStatus,
	reason, msg string, ts time.Time, observedGen int64) {
	const condType = v1alpha1.StorageConditionCovered
	for i := range cr.Status.Conditions {
		if cr.Status.Conditions[i].Type == condType {
			cr.Status.Conditions[i].Status = status
			cr.Status.Conditions[i].LastTransitionTime = metav1.NewTime(ts)
			cr.Status.Conditions[i].ObservedGeneration = observedGen
			return
		}
	}
	cr.Status.Conditions = append(cr.Status.Conditions, metav1.Condition{
		Type: condType, Status: status, Reason: reason, Message: msg,
		LastTransitionTime: metav1.NewTime(ts), ObservedGeneration: observedGen,
	})
}

func TestFullyOnboarded(t *testing.T) {
	cr := setupCR(v1alpha1.StorageDevice{WWID: "ww-a"}, v1alpha1.StorageDevice{WWID: "ww-b"})
	state := v1alpha1.NodeStorageState{VgVisible: true, PVWWIDs: []string{"ww-a"}}
	if fullyOnboarded(cr, state) {
		t.Error("ww-b missing must not count as onboarded")
	}
	state.PVWWIDs = []string{"ww-a", "ww-b"}
	if !fullyOnboarded(cr, state) {
		t.Error("complete VG with both devices must be onboarded")
	}
	state.VgVisible = false
	if fullyOnboarded(cr, state) {
		t.Error("invisible VG must not count")
	}
}
