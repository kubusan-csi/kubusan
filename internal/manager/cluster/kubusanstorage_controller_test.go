// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/conditions"
)

// testCR builds a KubuSanStorage with declared devices and per-node
// entries.
func testCR(devices []string, nodes ...v1alpha1.NodeStorageState) *v1alpha1.KubuSanStorage {
	cr := &v1alpha1.KubuSanStorage{}
	cr.Name = "wizard"
	cr.Namespace = "kubusan-system"
	cr.Generation = 3
	cr.Spec.VgName = "kubusan-vg"
	for _, d := range devices {
		cr.Spec.Devices = append(cr.Spec.Devices, v1alpha1.StorageDevice{WWID: d})
	}
	cr.Status.Nodes = nodes
	return cr
}

// nodeEntry builds a report as old as age.
func nodeEntry(name string, age time.Duration, ids []string, vgVisible bool, pvs []string) v1alpha1.NodeStorageState {
	return v1alpha1.NodeStorageState{
		Name:        name,
		ObservedAt:  metav1.NewTime(time.Now().Add(-age)),
		DeviceWWIDs: ids,
		VgVisible:   vgVisible,
		PVWWIDs:     pvs,
		VgSizeBytes: 1 << 30,
		VgFreeBytes: 512 << 20,
	}
}

func cond(t *testing.T, status v1alpha1.KubuSanStorageStatus, condType string) metav1.Condition {
	t.Helper()
	c := meta.FindStatusCondition(status.Conditions, condType)
	if c == nil {
		t.Fatalf("condition %s missing in %+v", condType, status.Conditions)
	}
	return *c
}

func TestStatusFullyCoveredAndConfigured(t *testing.T) {
	now := time.Now()
	cr := testCR([]string{"ww-a", "ww-b"},
		nodeEntry("n1", 0, []string{"ww-a", "ww-b"}, true, []string{"ww-a", "ww-b"}),
		nodeEntry("n2", 10*time.Second, []string{"ww-b", "ww-a"}, true, []string{"ww-b", "ww-a"}),
	)

	status := computeKubuSanStorageStatus(cr, []string{"n1", "n2"}, now)

	if status.ObservedGeneration != 3 {
		t.Errorf("ObservedGeneration = %d, want 3", status.ObservedGeneration)
	}
	if c := cond(t, status, StorageConditionCovered); c.Status != metav1.ConditionTrue || c.Reason != "AllNodesCovered" {
		t.Errorf("Covered = %+v", c)
	}
	if c := cond(t, status, StorageConditionConfigured); c.Status != metav1.ConditionTrue || c.Reason != "VGMatchesSpec" {
		t.Errorf("Configured = %+v", c)
	}
	if c := cond(t, status, StorageConditionAbnormal); c.Status != metav1.ConditionFalse {
		t.Errorf("Abnormal = %+v", c)
	}
	if status.Vg == nil || !status.Vg.Exists || status.Vg.SizeBytes != 1<<30 {
		t.Errorf("Vg = %+v", status.Vg)
	}
	if strings.Join(status.Vg.PvWWIDs, ",") != "ww-a,ww-b" {
		t.Errorf("Vg.PvWWIDs = %v", status.Vg.PvWWIDs)
	}
	if strings.Join(status.CandidateWWIDs, ",") != "ww-a,ww-b" {
		t.Errorf("CandidateWWIDs = %v", status.CandidateWWIDs)
	}
}

// Issue #309 (KSA-06): every verdict this controller derives must say
// which spec generation it describes, or the node-side setup gate
// cannot tell a current Covered=True from a leftover one.
func TestStatusConditionsCarryObservedGeneration(t *testing.T) {
	now := time.Now()
	cr := testCR([]string{"ww-a"},
		nodeEntry("n1", 0, []string{"ww-a"}, true, []string{"ww-a"}),
	)

	status := computeKubuSanStorageStatus(cr, []string{"n1"}, now)

	if len(status.Conditions) != 4 {
		t.Fatalf("conditions = %+v, want Covered/Configured/Setup/Abnormal", status.Conditions)
	}
	for _, c := range status.Conditions {
		if c.ObservedGeneration != cr.Generation {
			t.Errorf("condition %s ObservedGeneration = %d, want %d",
				c.Type, c.ObservedGeneration, cr.Generation)
		}
	}
}

// Issue #309 (KSA-06): a spec bump closes the node-side gate until a
// fresh verdict lands.  Landing means: the recompute stamps every
// condition at the new generation, and the re-stamp alone counts as a
// status change so the SSA write actually happens (LastTransitionTime
// must NOT move - the verdict did not flip).
func TestStatusGenerationBumpRestampsCovered(t *testing.T) {
	now := time.Now()
	cr := testCR([]string{"ww-a"},
		nodeEntry("n1", 0, []string{"ww-a", "ww-b"}, true, []string{"ww-a"}),
	)
	first := computeKubuSanStorageStatus(cr, []string{"n1"}, now)
	cr.Status.ObservedGeneration = first.ObservedGeneration
	cr.Status.Conditions = first.Conditions
	oldCovered := cond(t, first, StorageConditionCovered)

	// Append LUN ww-b (generation 3 -> 4); the node already sees it,
	// so the verdict stays True - but at the new stamp, and that
	// re-stamp alone must trigger the write which reopens the gate.
	cr.Generation = 4
	cr.Spec.Devices = append(cr.Spec.Devices, v1alpha1.StorageDevice{WWID: "ww-b"})
	second := computeKubuSanStorageStatus(cr, []string{"n1"}, now)

	c := cond(t, second, StorageConditionCovered)
	if c.Status != metav1.ConditionTrue {
		t.Errorf("Covered = %+v, want True (device visible)", c)
	}
	if c.ObservedGeneration != 4 {
		t.Errorf("Covered ObservedGeneration = %d, want 4", c.ObservedGeneration)
	}
	if !c.LastTransitionTime.Equal(&oldCovered.LastTransitionTime) {
		t.Error("re-stamp must not fake a transition")
	}
	if !storageStatusChanged(cr.Status, second) {
		t.Error("re-stamped verdict must trigger the status write")
	}

	// The hazard case: the appended LUN is NOT visible on every
	// expected node, so the fresh verdict at generation 4 is False -
	// the gate reads Covered=False and setup stays blocked.
	cr.Status.ObservedGeneration = second.ObservedGeneration
	cr.Status.Conditions = second.Conditions
	third := computeKubuSanStorageStatus(cr, []string{"n1", "n2"}, now)
	c = cond(t, third, StorageConditionCovered)
	if c.Status != metav1.ConditionFalse || c.Reason != "MissingNodeReports" {
		t.Errorf("Covered = %+v, want False/MissingNodeReports for the silent node", c)
	}
	// Issue #484 gap 3: the pain verdict names the gauge the coverage
	// story continues in (docs/15 "From conditions to metrics").
	if !strings.Contains(c.Message,
		`see metric kubusan_inventory_node_device_size_bytes{vg="kubusan-vg"}`) {
		t.Errorf("Covered message must carry the metric reference: %q", c.Message)
	}
	if c.ObservedGeneration != 4 {
		t.Errorf("Covered ObservedGeneration = %d, want 4", c.ObservedGeneration)
	}
}

// Issue #273: derived usage for printer columns and the console.
func TestStatusVGUsedPercent(t *testing.T) {
	now := time.Now()

	// nodeEntry reports size 1 GiB with 512 MiB free -> 50 %.
	cr := testCR([]string{"ww-a"},
		nodeEntry("n1", 0, []string{"ww-a"}, true, []string{"ww-a"}))
	status := computeKubuSanStorageStatus(cr, []string{"n1"}, now)
	if status.Vg == nil || status.Vg.UsedPercent == nil {
		t.Fatalf("visible VG must carry usedPercent, got %+v", status.Vg)
	}
	if *status.Vg.UsedPercent != 50 {
		t.Errorf("UsedPercent = %d, want 50", *status.Vg.UsedPercent)
	}

	// A completely free group must serialize 0, not drop the field
	// (pointer + omitempty): "0%" is the honest answer a printer
	// column must show, not <none>.
	free := nodeEntry("n1", 0, []string{"ww-a"}, true, []string{"ww-a"})
	free.VgFreeBytes = free.VgSizeBytes
	crFree := testCR([]string{"ww-a"}, free)
	status = computeKubuSanStorageStatus(crFree, []string{"n1"}, now)
	if status.Vg.UsedPercent == nil {
		t.Fatal("fully free VG must report 0, not omit the field")
	}
	if *status.Vg.UsedPercent != 0 {
		t.Errorf("UsedPercent = %d, want 0", *status.Vg.UsedPercent)
	}

	// No node has seen the VG: no aggregate at all, hence no percent.
	hidden := nodeEntry("n1", 0, []string{"ww-a"}, false, nil)
	status = computeKubuSanStorageStatus(testCR([]string{"ww-a"}, hidden), []string{"n1"}, now)
	if status.Vg != nil {
		t.Errorf("absent VG must aggregate to nil, got %+v", status.Vg)
	}
}

// Issue #270: status.devices is the union over fresh reports - one
// entry per device id with owning VG and the fresh nodes that see a
// PV on it.  Raw-only and stale-only devices stay out.
func TestStatusDevicePoolInventory(t *testing.T) {
	now := time.Now()
	n1 := nodeEntry("n1", 0, []string{"ww-a", "ww-b"}, true, []string{"ww-a"})
	n1.DeviceVGs = []v1alpha1.DeviceVG{
		{WWID: "ww-a", VgName: "kubusan-vg"},
		{WWID: "ww-c", VgName: "other-vg"},
	}
	n2 := nodeEntry("n2", 0, []string{"ww-a", "ww-b"}, true, []string{"ww-a"})
	n2.DeviceVGs = []v1alpha1.DeviceVG{
		{WWID: "ww-a", VgName: "kubusan-vg"},
	}
	stale := nodeEntry("n3", 10*time.Minute, []string{"ww-a"}, true, []string{"ww-a"})
	stale.DeviceVGs = []v1alpha1.DeviceVG{{WWID: "ww-d", VgName: "ghost-vg"}}

	status := computeKubuSanStorageStatus(testCR([]string{"ww-a"}, n1, n2, stale),
		[]string{"n1", "n2"}, now)

	want := []v1alpha1.DevicePoolEntry{
		{WWID: "ww-a", VgName: "kubusan-vg", PvOnNodes: []string{"n1", "n2"}},
		{WWID: "ww-c", VgName: "other-vg", PvOnNodes: []string{"n1"}},
	}
	if len(status.Devices) != len(want) {
		t.Fatalf("Devices = %+v, want %+v", status.Devices, want)
	}
	for i := range want {
		if status.Devices[i].WWID != want[i].WWID ||
			status.Devices[i].VgName != want[i].VgName ||
			strings.Join(status.Devices[i].PvOnNodes, ",") != strings.Join(want[i].PvOnNodes, ",") {
			t.Errorf("Devices[%d] = %+v, want %+v", i, status.Devices[i], want[i])
		}
	}

	// No pairs anywhere: the aggregate is nil, not an empty list.
	plain := computeKubuSanStorageStatus(testCR([]string{"ww-a"}, n1Raw()), []string{"n1"}, now)
	if plain.Devices != nil {
		t.Errorf("Devices without pairs = %+v, want nil", plain.Devices)
	}
}

func n1Raw() v1alpha1.NodeStorageState {
	return nodeEntry("n1", 0, []string{"ww-a"}, true, []string{"ww-a"})
}

func TestStatusSilentNode(t *testing.T) {
	now := time.Now()
	cr := testCR([]string{"ww-a"},
		nodeEntry("n1", 0, []string{"ww-a"}, true, []string{"ww-a"}),
		nodeEntry("n2", storageReportStaleness+time.Minute, []string{"ww-a"}, true, []string{"ww-a"}),
	)

	status := computeKubuSanStorageStatus(cr, []string{"n1", "n2"}, now)

	c := cond(t, status, StorageConditionCovered)
	if c.Status != metav1.ConditionFalse || c.Reason != "MissingNodeReports" {
		t.Errorf("Covered = %+v", c)
	}
	if !strings.Contains(c.Message, "n2") {
		t.Errorf("Covered message must name the silent node: %q", c.Message)
	}
	// An incomplete cluster yields no candidate optimism.
	if len(status.CandidateWWIDs) != 0 {
		t.Errorf("CandidateWWIDs = %v, want empty", status.CandidateWWIDs)
	}
}

func TestStatusNodeNeverReported(t *testing.T) {
	now := time.Now()
	cr := testCR([]string{"ww-a"},
		nodeEntry("n1", 0, []string{"ww-a"}, true, nil),
	)

	status := computeKubuSanStorageStatus(cr, []string{"n1", "n3"}, now)

	c := cond(t, status, StorageConditionCovered)
	if c.Status != metav1.ConditionFalse || c.Reason != "MissingNodeReports" || !strings.Contains(c.Message, "n3") {
		t.Errorf("Covered = %+v", c)
	}
}

func TestStatusDeviceNotVisibleNamentlich(t *testing.T) {
	now := time.Now()
	cr := testCR([]string{"ww-a", "ww-b"},
		nodeEntry("n1", 0, []string{"ww-a", "ww-b"}, true, nil),
		nodeEntry("n2", 0, []string{"ww-a"}, true, nil), // blind for ww-b
	)

	status := computeKubuSanStorageStatus(cr, []string{"n1", "n2"}, now)

	c := cond(t, status, StorageConditionCovered)
	if c.Status != metav1.ConditionFalse || c.Reason != "DevicesNotVisible" {
		t.Errorf("Covered = %+v", c)
	}
	if !strings.Contains(c.Message, "ww-b:n2") {
		t.Errorf("message must name device AND node: %q", c.Message)
	}
	if strings.Contains(c.Message, "ww-a") {
		t.Errorf("visible device must not appear: %q", c.Message)
	}
	// Candidates drop the device not every node sees.
	if strings.Join(status.CandidateWWIDs, ",") != "ww-a" {
		t.Errorf("CandidateWWIDs = %v, want [ww-a]", status.CandidateWWIDs)
	}
}

// The documented look-first CR (docs/1 step 1: devices empty) must
// report that NOTHING is pending - even with enableSetup true and no
// VG in sight there is nothing to create before devices are declared
// (the live E2E originally showed NotAuthorized/"actions pending"
// here, and the executor would have had nothing to run anyway).
func TestStatusEmptyDevicesLookFirst(t *testing.T) {
	now := time.Now()
	cr := testCR(nil,
		nodeEntry("n1", 0, []string{"ww-a"}, false, nil),
	)
	cr.Spec.EnableSetup = true

	status := computeKubuSanStorageStatus(cr, []string{"n1"}, now)

	if c := cond(t, status, StorageConditionSetup); c.Status != metav1.ConditionTrue ||
		c.Reason != "NoDevicesDeclared" {
		t.Errorf("Setup = %+v, want True/NoDevicesDeclared", c)
	}
	// Candidates still flow: that is the whole point of step 1.
	if strings.Join(status.CandidateWWIDs, ",") != "ww-a" {
		t.Errorf("CandidateWWIDs = %v, want ww-a", status.CandidateWWIDs)
	}
	// Coverage over zero declared devices is vacuously true.
	if c := cond(t, status, StorageConditionCovered); c.Status != metav1.ConditionTrue {
		t.Errorf("Covered = %+v, want True", c)
	}
}

func TestStatusVGNotFoundAwaitingSetup(t *testing.T) {
	now := time.Now()
	cr := testCR([]string{"ww-a"},
		nodeEntry("n1", 0, []string{"ww-a"}, false, nil),
	)

	status := computeKubuSanStorageStatus(cr, []string{"n1"}, now)

	c := cond(t, status, StorageConditionConfigured)
	if c.Status != metav1.ConditionFalse || c.Reason != "VGNotFound" {
		t.Errorf("Configured = %+v", c)
	}
	if !strings.Contains(c.Message, "enableSetup") {
		t.Errorf("message must explain the opt-in: %q", c.Message)
	}
	// Issue #484 gap 3: the existence gauge reads 0 while this verdict
	// stands (docs/15 "From conditions to metrics").
	if !strings.Contains(c.Message,
		`see metric kubusan_storage_vg_exists{storage="wizard",vg="kubusan-vg"}`) {
		t.Errorf("Configured message must carry the metric reference: %q", c.Message)
	}
	if status.Vg != nil {
		t.Errorf("Vg = %+v, want nil while absent", status.Vg)
	}
	// Coverage is about devices, not the VG: still True here.
	if c := cond(t, status, StorageConditionCovered); c.Status != metav1.ConditionTrue {
		t.Errorf("Covered = %+v, want True (device is visible)", c)
	}
}

func TestStatusVGHiddenOnOneNode(t *testing.T) {
	now := time.Now()
	cr := testCR([]string{"ww-a"},
		nodeEntry("n1", 0, []string{"ww-a"}, true, []string{"ww-a"}),
		nodeEntry("n2", 0, []string{"ww-a"}, false, nil), // devices file missing
	)

	status := computeKubuSanStorageStatus(cr, []string{"n1", "n2"}, now)

	c := cond(t, status, StorageConditionConfigured)
	if c.Status != metav1.ConditionFalse || c.Reason != "VGNotVisibleEverywhere" {
		t.Errorf("Configured = %+v", c)
	}
	if !strings.Contains(c.Message, "n2") {
		t.Errorf("message must name the node: %q", c.Message)
	}
}

func TestStatusPVSetMismatch(t *testing.T) {
	now := time.Now()
	cr := testCR([]string{"ww-a", "ww-b"},
		// vg spans ww-a plus a foreign PV; the declared ww-b is not in
		nodeEntry("n1", 0, []string{"ww-a", "ww-b"}, true, []string{"ww-a", "ww-x"}),
	)

	status := computeKubuSanStorageStatus(cr, []string{"n1"}, now)

	c := cond(t, status, StorageConditionConfigured)
	if c.Status != metav1.ConditionFalse || c.Reason != "PVSetMismatch" {
		t.Errorf("Configured = %+v", c)
	}
	if !strings.Contains(c.Message, "ww-b") || !strings.Contains(c.Message, "ww-x") {
		t.Errorf("message must name missing and extra PVs: %q", c.Message)
	}
	// Issue #484 gap 3: the per-device PV rows are the metric face of
	// the set diff (docs/15 "From conditions to metrics").
	if !strings.Contains(c.Message,
		`see metric kubusan_inventory_device_pv_on_nodes{vg="kubusan-vg"}`) {
		t.Errorf("Configured message must carry the metric reference: %q", c.Message)
	}
}

func TestStatusProbeErrorsAbnormal(t *testing.T) {
	now := time.Now()
	entry := nodeEntry("n1", 0, []string{"ww-a"}, true, nil)
	entry.Error = "lsblk-failed: boom"
	cr := testCR([]string{"ww-a"}, entry)

	status := computeKubuSanStorageStatus(cr, []string{"n1"}, now)

	c := cond(t, status, StorageConditionAbnormal)
	if c.Status != metav1.ConditionTrue || c.Reason != "ProbeErrors" || !strings.Contains(c.Message, "n1") {
		t.Errorf("Abnormal = %+v", c)
	}
	// Issue #484 gap 3: reference into the distilled trio the probes write.
	if !strings.Contains(c.Message,
		`see metric kubusan_storage_vg_free_bytes{storage="wizard",vg="kubusan-vg"}`) {
		t.Errorf("Abnormal message must carry the metric reference: %q", c.Message)
	}
	// Issue #484 gap 3 (runbook tail): the drift alert's runbook rides
	// in the message, so describe resolves the whole chain.
	if !strings.Contains(c.Message, `(runbook `+conditions.RunbookBase+`#kubusanvgstatusdrift)`) {
		t.Errorf("Abnormal message must name the drift runbook: %q", c.Message)
	}
}

func TestStatusNoFlappingOnRerun(t *testing.T) {
	// Re-running the computation over its own result must not
	// restate conditions (LastTransitionTime stability through
	// meta.SetStatusCondition).
	now := time.Now()
	cr := testCR([]string{"ww-a"},
		nodeEntry("n1", 0, []string{"ww-a"}, true, []string{"ww-a"}),
	)

	first := computeKubuSanStorageStatus(cr, []string{"n1"}, now)
	// compute() owns only the aggregate fields (conditions, vg,
	// candidates, observedGeneration); status.nodes stays on the node
	// side - mirror just the aggregates back, exactly as the SSA
	// write does.
	cr.Status.ObservedGeneration = first.ObservedGeneration
	cr.Status.Conditions = first.Conditions
	cr.Status.Vg = first.Vg
	cr.Status.CandidateWWIDs = first.CandidateWWIDs
	second := computeKubuSanStorageStatus(cr, []string{"n1"}, now)

	if storageStatusChanged(first, second) {
		t.Errorf("status must be stable across reruns:\nfirst: %+v\nsecond: %+v", first, second)
	}
	for _, c := range second.Conditions {
		old := meta.FindStatusCondition(first.Conditions, c.Type)
		if old == nil || !c.LastTransitionTime.Equal(&old.LastTransitionTime) {
			t.Errorf("condition %s transition time changed on rerun", c.Type)
		}
	}
}

func TestStatusNoExpectedNodes(t *testing.T) {
	// Degenerate but reachable: DS pods not up yet. Everything is
	// vacuously covered; nothing claims a VG.
	now := time.Now()
	cr := testCR([]string{"ww-a"})

	status := computeKubuSanStorageStatus(cr, nil, now)

	if c := cond(t, status, StorageConditionCovered); c.Status != metav1.ConditionTrue {
		t.Errorf("Covered = %+v, want vacuously true", c)
	}
	if c := cond(t, status, StorageConditionConfigured); c.Status != metav1.ConditionFalse || c.Reason != "VGNotFound" {
		t.Errorf("Configured = %+v", c)
	}
}

// Issue #652: the fleet write rate is a SUM over the fresh per-node
// reports (each kernel counts only its own writes), silent nodes
// contribute nothing, and invisible VGs contribute no aggregate at
// all - the fail-open direction of the reserve's rate term.
func TestStatusVGWriteRateSum(t *testing.T) {
	now := time.Now()

	n1 := nodeEntry("n1", 0, []string{"ww-a"}, true, []string{"ww-a"})
	n1.VgWriteRateBytesPerSec = 10 << 20
	n2 := nodeEntry("n2", 10*time.Second, []string{"ww-a"}, true, []string{"ww-a"})
	n2.VgWriteRateBytesPerSec = 5 << 20
	// Stale: counted against coverage, contributes no pace.
	old := nodeEntry("n3", 10*time.Minute, []string{"ww-a"}, true, []string{"ww-a"})
	old.VgWriteRateBytesPerSec = 1 << 30

	cr := testCR([]string{"ww-a"}, n1, n2, old)
	status := computeKubuSanStorageStatus(cr, []string{"n1", "n2", "n3"}, now)
	if status.Vg == nil {
		t.Fatal("visible VG must carry an aggregate")
	}
	if want := int64(15 << 20); status.Vg.WriteRateBytesPerSec != want {
		t.Errorf("WriteRateBytesPerSec = %d, want %d (sum over FRESH nodes only)",
			status.Vg.WriteRateBytesPerSec, want)
	}

	// Nodes that do not see the VG never contribute to the sum.
	blind := nodeEntry("n1", 0, []string{"ww-a"}, false, nil)
	blind.VgWriteRateBytesPerSec = 1 << 30
	crBlind := testCR([]string{"ww-a"}, blind)
	status = computeKubuSanStorageStatus(crBlind, []string{"n1"}, now)
	if status.Vg != nil {
		t.Errorf("no visible VG must mean no aggregate, got %+v", status.Vg)
	}
}
