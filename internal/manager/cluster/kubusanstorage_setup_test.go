// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"kubusan.io/kubusan/api/v1alpha1"
)

// setupCR builds a CR with per-device release values and the
// enableSetup opt-in, plus fresh node entries.
func setupCR(enableSetup bool, devices []v1alpha1.StorageDevice, nodes ...v1alpha1.NodeStorageState) *v1alpha1.KubuSanStorage {
	cr := &v1alpha1.KubuSanStorage{}
	cr.Name = "wizard"
	cr.Namespace = "kubusan-system"
	cr.Generation = 1
	cr.Spec.VgName = "kubusan-vg"
	cr.Spec.EnableSetup = enableSetup
	cr.Spec.Devices = devices
	cr.Status.Nodes = nodes
	return cr
}

func dev(wwid string, allow bool) v1alpha1.StorageDevice {
	return v1alpha1.StorageDevice{WWID: wwid, AllowExistingContent: allow}
}

func setupCond(t *testing.T, status v1alpha1.KubuSanStorageStatus) metav1.Condition {
	t.Helper()
	return cond(t, status, StorageConditionSetup)
}

func TestSetupCompleted(t *testing.T) {
	now := time.Now()
	cr := setupCR(true, []v1alpha1.StorageDevice{dev("ww-a", false)},
		nodeEntry("n1", 0, []string{"ww-a"}, true, []string{"ww-a"}))

	status := computeKubuSanStorageStatus(cr, []string{"n1"}, now)

	c := setupCond(t, status)
	if c.Status != metav1.ConditionTrue || c.Reason != "Completed" {
		t.Errorf("Setup = %+v, want True/Completed", c)
	}
}

func TestSetupNoActionsPending(t *testing.T) {
	// VG + full PV set visible on n1; n2 does not see the VG (its
	// devices file is missing). Configured refuses (named there),
	// but there is nothing to CREATE or EXTEND - setup has no work.
	now := time.Now()
	cr := setupCR(true, []v1alpha1.StorageDevice{dev("ww-a", false)},
		nodeEntry("n1", 0, []string{"ww-a"}, true, []string{"ww-a"}),
		nodeEntry("n2", 0, []string{"ww-a"}, false, nil))

	status := computeKubuSanStorageStatus(cr, []string{"n1", "n2"}, now)

	c := setupCond(t, status)
	if c.Status != metav1.ConditionTrue || c.Reason != "NoActionsPending" {
		t.Errorf("Setup = %+v, want True/NoActionsPending", c)
	}
}

func TestSetupBlockedCoverage(t *testing.T) {
	// n2 silent -> Covered False -> even an authorized CR must not
	// act (design point 3: quorum gate first).
	now := time.Now()
	cr := setupCR(true, []v1alpha1.StorageDevice{dev("ww-a", false)},
		nodeEntry("n1", 0, []string{"ww-a"}, false, nil),
		nodeEntry("n2", storageReportStaleness+time.Minute, []string{"ww-a"}, false, nil))

	status := computeKubuSanStorageStatus(cr, []string{"n1", "n2"}, now)

	c := setupCond(t, status)
	if c.Status != metav1.ConditionFalse || c.Reason != "BlockedCoverage" {
		t.Errorf("Setup = %+v, want False/BlockedCoverage", c)
	}
}

func TestSetupBlockedContentNamesDevice(t *testing.T) {
	now := time.Now()
	n1 := nodeEntry("n1", 0, []string{"ww-a", "ww-b"}, false, nil)
	n1.DevicesWithContent = []string{"ww-b"}
	cr := setupCR(true, []v1alpha1.StorageDevice{dev("ww-a", false), dev("ww-b", false)}, n1)

	status := computeKubuSanStorageStatus(cr, []string{"n1"}, now)

	c := setupCond(t, status)
	if c.Status != metav1.ConditionFalse || c.Reason != "BlockedContent" {
		t.Errorf("Setup = %+v, want False/BlockedContent", c)
	}
	if !strings.Contains(c.Message, "ww-b") || strings.Contains(c.Message, "ww-a") {
		t.Errorf("message must name exactly the blocked device: %q", c.Message)
	}
}

func TestSetupContentReleaseUnblocks(t *testing.T) {
	now := time.Now()
	n1 := nodeEntry("n1", 0, []string{"ww-a", "ww-b"}, false, nil)
	n1.DevicesWithContent = []string{"ww-b"}
	cr := setupCR(true, []v1alpha1.StorageDevice{dev("ww-a", false), dev("ww-b", true)}, n1)

	status := computeKubuSanStorageStatus(cr, []string{"n1"}, now)

	c := setupCond(t, status)
	if c.Status != metav1.ConditionTrue || c.Reason != "Running" {
		t.Errorf("allowExistingContent must release the gate, Setup = %+v", c)
	}
	if !strings.Contains(c.Message, "n1") {
		t.Errorf("Running must name the elected executor: %q", c.Message)
	}
}

func TestSetupNotAuthorized(t *testing.T) {
	now := time.Now()
	cr := setupCR(false, []v1alpha1.StorageDevice{dev("ww-a", false)},
		nodeEntry("n1", 0, []string{"ww-a"}, false, nil))

	status := computeKubuSanStorageStatus(cr, []string{"n1"}, now)

	c := setupCond(t, status)
	if c.Status != metav1.ConditionFalse || c.Reason != "NotAuthorized" {
		t.Errorf("Setup = %+v, want False/NotAuthorized", c)
	}
	if !strings.Contains(c.Message, "enableSetup") {
		t.Errorf("message must name the opt-in: %q", c.Message)
	}
}

func TestSetupRunningNamesVGCreateExecutor(t *testing.T) {
	// Both nodes see everything, VG absent: the lexicographically
	// first (alpha) is elected - the SAME election the nodes run.
	now := time.Now()
	cr := setupCR(true, []v1alpha1.StorageDevice{dev("ww-a", false)},
		nodeEntry("bravo", 0, []string{"ww-a"}, false, nil),
		nodeEntry("alpha", 0, []string{"ww-a"}, false, nil))

	status := computeKubuSanStorageStatus(cr, []string{"alpha", "bravo"}, now)

	c := setupCond(t, status)
	if c.Status != metav1.ConditionTrue || c.Reason != "Running" {
		t.Errorf("Setup = %+v, want True/Running", c)
	}
	if !strings.Contains(c.Message, "alpha") || !strings.Contains(c.Message, "creating") {
		t.Errorf("message must say creating on alpha: %q", c.Message)
	}
}

func TestSetupRunningGrowNamesExtendExecutor(t *testing.T) {
	now := time.Now()
	cr := setupCR(true, []v1alpha1.StorageDevice{dev("ww-a", false), dev("ww-b", false)},
		nodeEntry("n1", 0, []string{"ww-a", "ww-b"}, true, []string{"ww-a"}))

	status := computeKubuSanStorageStatus(cr, []string{"n1"}, now)

	c := setupCond(t, status)
	if c.Status != metav1.ConditionTrue || c.Reason != "Running" {
		t.Errorf("Setup = %+v, want True/Running", c)
	}
	if !strings.Contains(c.Message, "extending") || !strings.Contains(c.Message, "n1") {
		t.Errorf("message must say extending on n1: %q", c.Message)
	}
}

func TestSetupFailedQuotesExecutor(t *testing.T) {
	now := time.Now()
	n1 := nodeEntry("n1", 0, []string{"ww-a"}, false, nil)
	n1.SetupError = "pvcreate ww-a: /dev/sdb: I/O error"
	cr := setupCR(true, []v1alpha1.StorageDevice{dev("ww-a", false)}, n1)

	status := computeKubuSanStorageStatus(cr, []string{"n1"}, now)

	c := setupCond(t, status)
	if c.Status != metav1.ConditionFalse || c.Reason != "Failed" {
		t.Errorf("Setup = %+v, want False/Failed", c)
	}
	if !strings.Contains(c.Message, "I/O error") || !strings.Contains(c.Message, "n1") {
		t.Errorf("message must quote executor and error: %q", c.Message)
	}
	// Issue #484 gap 3: the existence gauge is the chart that shows the
	// refused action never landed (docs/15 "From conditions to metrics").
	if !strings.Contains(c.Message,
		`see metric kubusan_storage_vg_exists{storage="wizard",vg="kubusan-vg"}`) {
		t.Errorf("Setup message must carry the metric reference: %q", c.Message)
	}
	// And the failure surfaces as Abnormal too.
	a := cond(t, status, StorageConditionAbnormal)
	if a.Status != metav1.ConditionTrue || a.Reason != "SetupFailures" {
		t.Errorf("Abnormal = %+v, want True/SetupFailures", a)
	}
}
