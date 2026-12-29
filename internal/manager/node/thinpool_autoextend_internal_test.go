// SPDX-License-Identifier: Apache-2.0

package node

import (
	"strings"
	"testing"
)

// Issue #650: `data_free`/`metadata_free` exist on no released LVM, and
// such a rejected column fails the WHOLE lvs command - the usage probe
// (and with it every thin LV creation waiting on it) must fall back to
// the field list real LVMs answer with, permanently and after exactly
// one failed attempt.

func TestPoolUsageOptionsFollowsCapabilityFlag(t *testing.T) {
	defer func(saved bool) { poolFreeFieldsUnsupported.Store(saved) }(poolFreeFieldsUnsupported.Load())

	poolFreeFieldsUnsupported.Store(false)
	opts := poolUsageOptions()
	if !strings.Contains(opts, "data_free") || !strings.Contains(opts, "metadata_free") {
		t.Errorf("optimistic probe must request the free-space columns, got %q", opts)
	}

	poolFreeFieldsUnsupported.Store(true)
	opts = poolUsageOptions()
	if strings.Contains(opts, "free") {
		t.Errorf("fallback probe must not request free-space columns, got %q", opts)
	}
	for _, f := range []string{"lv_name", "lv_size", "data_percent", "metadata_percent", "lv_metadata_size"} {
		if !strings.Contains(opts, f) {
			t.Errorf("fallback probe lost the pre-#641 column %q: %q", f, opts)
		}
	}
}

func TestIsUnrecognisedFieldReport(t *testing.T) {
	// LVM's actual answer shape (JSON log channel, issue #650 lab capture).
	lvm := `{"log":[ {"log_type":"error", "log_message":"Unrecognised field: data_free", "log_errno":"-1"} ]}`
	if !isUnrecognisedFieldReport(lvm) {
		t.Error("the lvm JSON-log rejection must classify as an unrecognised-field report")
	}
	// Capability answers are recognised narrowly: a lockspace or device
	// failure is NOT permission to drop columns.
	for _, other := range []string{
		"Cannot access VG test-vg1 with lock type sanlock that requires lvmlockd.",
		"  VG test-vg1 lock failed: lock start in progress",
		"  Failed to find logical volume \"test-vg1/pool\"",
	} {
		if isUnrecognisedFieldReport(other) {
			t.Errorf("must not classify as unrecognised-field: %q", other)
		}
	}
}
