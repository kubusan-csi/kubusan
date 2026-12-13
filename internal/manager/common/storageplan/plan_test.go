// SPDX-License-Identifier: Apache-2.0

package storageplan

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"kubusan.io/kubusan/api/v1alpha1"
)

func crFor(devices ...v1alpha1.StorageDevice) *v1alpha1.KubuSanStorage {
	cr := &v1alpha1.KubuSanStorage{}
	cr.Spec.VgName = "kubusan-vg"
	cr.Spec.Devices = devices
	return cr
}

func dev(wwid string, allowContent bool) v1alpha1.StorageDevice {
	return v1alpha1.StorageDevice{WWID: wwid, AllowExistingContent: allowContent}
}

func entry(name string, devs, pvs []string, vgVisible bool) v1alpha1.NodeStorageState {
	return v1alpha1.NodeStorageState{
		Name:        name,
		ObservedAt:  metav1.NewTime(time.Now()),
		DeviceWWIDs: devs,
		PVWWIDs:     pvs,
		VgVisible:   vgVisible,
	}
}

func TestPlanNotAuthorized(t *testing.T) {
	cr := crFor(dev("ww-a", false))
	cr.Status.Nodes = []v1alpha1.NodeStorageState{entry("n1", []string{"ww-a"}, nil, false)}
	if got := Plan(cr, "n1", time.Now()); got != nil {
		t.Errorf("enableSetup=false must plan nothing, got %+v", got)
	}
}

// The look-first CR (docs/1 step 1) declares no devices; even with
// the opt-in this must plan NOTHING - vgcreate needs at least one
// device, SeesAll elects every node vacuously for an empty set, and
// the vgcreate action would index Declared()[0] on an empty list
// (found in the live ocp4bm E2E the moment empty lists were allowed).
func TestPlanEmptyDevices(t *testing.T) {
	cr := crFor()
	cr.Spec.EnableSetup = true
	cr.Status.Nodes = []v1alpha1.NodeStorageState{
		entry("n1", []string{"ww-a"}, nil, false),
	}
	if got := Plan(cr, "n1", time.Now()); got != nil {
		t.Errorf("empty spec.devices must plan nothing, got %+v", got)
	}
}

func TestPlanVGCreateElection(t *testing.T) {
	cr := crFor(dev("ww-a", false), dev("ww-b", false))
	cr.Spec.EnableSetup = true
	// n2 sees everything, n1 misses ww-b: n2 is the only candidate;
	// among all-visible nodes the lexicographic first acts.
	cr.Status.Nodes = []v1alpha1.NodeStorageState{
		entry("n1", []string{"ww-a"}, nil, false),
		entry("n2", []string{"ww-a", "ww-b"}, nil, false),
	}

	if got := Plan(cr, "n1", time.Now()); got != nil {
		t.Errorf("n1 must not create (misses ww-b), got %+v", got)
	}
	// Nothing reports this VG anywhere, so the plan is the first-VG
	// bootstrap of issue #370 (see TestPlanFirstVGBootstrap): the
	// election still runs exactly like before.
	got := Plan(cr, "n2", time.Now())
	want := []Action{
		{Kind: ActionVGCreate, WWID: "ww-a", Bootstrap: true},
		{Kind: ActionPVCreate, WWID: "ww-b"},
		{Kind: ActionVGExtend, WWID: "ww-b"},
	}
	if !sameActions(got, want) {
		t.Errorf("n2 plan = %+v, want %+v", got, want)
	}
}

// Issue #370: on a cluster that never had the shared VG, pvcreate
// cannot lead - with use_lvmlockd = 1 it demands the sanlock global
// lock that only vgcreate --shared starts.  The elected executor
// must therefore bootstrap with a single-device vgcreate for the
// FIRST declared device (pvcreate count for it: zero) and run the
// regular pvcreate+vgextend pair for the remaining devices, in that
// order.
func TestPlanFirstVGBootstrap(t *testing.T) {
	cr := crFor(dev("ww-a", true), dev("ww-b", false), dev("ww-c", true))
	cr.Spec.EnableSetup = true
	cr.Status.Nodes = []v1alpha1.NodeStorageState{
		entry("alpha", []string{"ww-a", "ww-b", "ww-c"}, nil, false),
		entry("bravo", []string{"ww-a", "ww-b", "ww-c"}, nil, false),
	}
	if got := Plan(cr, "bravo", time.Now()); got != nil {
		t.Errorf("only the lexicographic first may bootstrap, got %+v", got)
	}

	got := Plan(cr, "alpha", time.Now())
	want := []Action{
		{Kind: ActionVGCreate, WWID: "ww-a", Force: true, Bootstrap: true},
		{Kind: ActionPVCreate, WWID: "ww-b"},
		{Kind: ActionVGExtend, WWID: "ww-b"},
		{Kind: ActionPVCreate, WWID: "ww-c", Force: true},
		{Kind: ActionVGExtend, WWID: "ww-c"},
	}
	if !sameActions(got, want) {
		t.Errorf("bootstrap plan = %+v, want %+v", got, want)
	}
	for _, a := range got {
		if a.Kind == ActionPVCreate && a.WWID == "ww-a" {
			t.Errorf("the bootstrap device must never be pvcreated first: %+v", got)
		}
	}
}

// A leftover PV label on the first device (failed earlier attempt,
// no owning VG: empty VgName in the host-wide scan) is NOT evidence
// that the VG existed - the bootstrap vgcreate adopts the labeled PV
// directly (idempotent-richtig), still with no pvcreate action.
func TestPlanBootstrapWithSparePVLabel(t *testing.T) {
	cr := crFor(dev("ww-a", false), dev("ww-b", false))
	cr.Spec.EnableSetup = true
	e := entry("n1", []string{"ww-a", "ww-b"}, nil, false)
	e.DeviceVGs = []v1alpha1.DeviceVG{{WWID: "ww-a", VgName: ""}}
	cr.Status.Nodes = []v1alpha1.NodeStorageState{e}

	got := Plan(cr, "n1", time.Now())
	want := []Action{
		{Kind: ActionVGCreate, WWID: "ww-a", Bootstrap: true},
		{Kind: ActionPVCreate, WWID: "ww-b"},
		{Kind: ActionVGExtend, WWID: "ww-b"},
	}
	if !sameActions(got, want) {
		t.Errorf("plan = %+v, want %+v", got, want)
	}
}

// Issue #370 only describes the FIRST VG: once any fresh node sees
// the VG, the plan is the ordinary grow path (no bootstrap, no
// vgcreate), even while other nodes have not caught up yet.
func TestPlanNoBootstrapOnceVGVisible(t *testing.T) {
	cr := crFor(dev("ww-a", false), dev("ww-b", false))
	cr.Spec.EnableSetup = true
	cr.Status.Nodes = []v1alpha1.NodeStorageState{
		entry("n1", []string{"ww-a", "ww-b"}, []string{"ww-a"}, true),
		entry("n2", []string{"ww-a", "ww-b"}, nil, false),
	}
	got := Plan(cr, "n1", time.Now())
	want := []Action{
		{Kind: ActionPVCreate, WWID: "ww-b"},
		{Kind: ActionVGExtend, WWID: "ww-b"},
	}
	if !sameActions(got, want) {
		t.Errorf("plan = %+v, want %+v", got, want)
	}
}

// A VG that exists but is hidden from the scoped lens (e.g. a stale
// devices file) still shows up in the host-wide deviceVGs scan and
// must keep the pre-#370 shape (the vgcreate answers "already
// exists" and the executor repairs its devices file) - the global
// lock exists there, so pvcreate is not wedged.
func TestPlanNoBootstrapWhenHostPVScanKnowsVG(t *testing.T) {
	cr := crFor(dev("ww-a", false), dev("ww-b", false))
	cr.Spec.EnableSetup = true
	e := entry("n1", []string{"ww-a", "ww-b"}, nil, false)
	e.DeviceVGs = []v1alpha1.DeviceVG{
		{WWID: "ww-a", VgName: "kubusan-vg"},
		{WWID: "ww-x", VgName: "other-vg"},
	}
	cr.Status.Nodes = []v1alpha1.NodeStorageState{e}

	got := Plan(cr, "n1", time.Now())
	want := []Action{
		{Kind: ActionPVCreate, WWID: "ww-a"},
		{Kind: ActionPVCreate, WWID: "ww-b"},
		{Kind: ActionVGCreate, WWID: "ww-a"},
	}
	if !sameActions(got, want) {
		t.Errorf("plan = %+v, want %+v", got, want)
	}
}

func TestPlanVGCreateSkipsExistingPVs(t *testing.T) {
	// Crash-retry: ww-a was pvcreated (and is a PV) before the crash.
	cr := crFor(dev("ww-a", false), dev("ww-b", false))
	cr.Spec.EnableSetup = true
	cr.Status.Nodes = []v1alpha1.NodeStorageState{
		entry("n1", []string{"ww-a", "ww-b"}, []string{"ww-a"}, false),
	}
	got := Plan(cr, "n1", time.Now())
	want := []Action{
		{Kind: ActionPVCreate, WWID: "ww-b"},
		{Kind: ActionVGCreate, WWID: "ww-a"},
	}
	if !sameActions(got, want) {
		t.Errorf("plan = %+v, want %+v", got, want)
	}
}

func TestPlanGrow(t *testing.T) {
	cr := crFor(dev("ww-a", false), dev("ww-b", true))
	cr.Spec.EnableSetup = true
	// VG exists with ww-a; ww-b is missing and both nodes see it ->
	// the lexicographic first (n1) grows.
	cr.Status.Nodes = []v1alpha1.NodeStorageState{
		entry("n1", []string{"ww-a", "ww-b"}, []string{"ww-a"}, true),
		entry("n2", []string{"ww-a", "ww-b"}, []string{"ww-a"}, true),
	}

	if got := Plan(cr, "n2", time.Now()); got != nil {
		t.Errorf("n2 must not grow (n1 elected), got %+v", got)
	}
	got := Plan(cr, "n1", time.Now())
	want := []Action{
		{Kind: ActionPVCreate, WWID: "ww-b", Force: true},
		{Kind: ActionVGExtend, WWID: "ww-b"},
	}
	if !sameActions(got, want) {
		t.Errorf("plan = %+v, want %+v", got, want)
	}
}

func TestPlanNothingMissing(t *testing.T) {
	cr := crFor(dev("ww-a", false))
	cr.Spec.EnableSetup = true
	cr.Status.Nodes = []v1alpha1.NodeStorageState{
		entry("n1", []string{"ww-a"}, []string{"ww-a"}, true),
	}
	if got := Plan(cr, "n1", time.Now()); got != nil {
		t.Errorf("fully onboarded must plan nothing, got %+v", got)
	}
}

func TestPlanNoFreshReports(t *testing.T) {
	cr := crFor(dev("ww-a", false))
	cr.Spec.EnableSetup = true
	cr.Status.Nodes = []v1alpha1.NodeStorageState{{
		Name:       "n1",
		ObservedAt: metav1.NewTime(time.Now().Add(-2 * FreshWindow)),
	}}
	if got := Plan(cr, "n1", time.Now()); got != nil {
		t.Errorf("stale-only reports must plan nothing, got %+v", got)
	}
}

func TestExecutorForDevice(t *testing.T) {
	fresh := map[string]v1alpha1.NodeStorageState{
		"bravo": {Name: "bravo", DeviceWWIDs: []string{"ww-a"}},
		"alpha": {Name: "alpha", DeviceWWIDs: []string{"ww-a", "ww-b"}},
	}
	if got := ExecutorForDevice("ww-a", fresh); got != "alpha" {
		t.Errorf("ExecutorForDevice(ww-a) = %q, want alpha", got)
	}
	if got := ExecutorForDevice("ww-c", fresh); got != "" {
		t.Errorf("unseen device must elect nobody, got %q", got)
	}
}

func sameActions(got, want []Action) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
