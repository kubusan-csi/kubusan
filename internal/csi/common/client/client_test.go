// SPDX-License-Identifier: Apache-2.0

package client

import (
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"kubusan.io/kubusan/api/v1alpha1"
)

// Issue #316 (KSA-17): the client must be explicitly unhealthy once
// its manager goroutine died, so the gRPC lifecycle and the identity
// Probe can couple to it instead of serving "ready" against a dead
// cache.  NewCsiK8sClient wires reportFailure into the manager
// goroutine; this pins the bookkeeping itself (the constructor needs a
// kubeconfig).
func TestHealthTracksManagerFailure(t *testing.T) {
	c := &CsiK8sClient{}
	if !c.Health() {
		t.Error("a fresh client must be healthy")
	}
	if c.HealthMessage() != "" {
		t.Errorf("fresh client HealthMessage = %q, want empty", c.HealthMessage())
	}

	c.reportFailure("failed to start controllers: no kind is registered")
	if c.Health() {
		t.Error("client must be unhealthy after the manager failed")
	}
	if c.HealthMessage() != "failed to start controllers: no kind is registered" {
		t.Errorf("HealthMessage = %q, want the manager's error verbatim", c.HealthMessage())
	}

	// A fresh client (what a process restart builds) is healthy again.
	fresh := &CsiK8sClient{}
	if !fresh.Health() {
		t.Error("a fresh client must be healthy again")
	}
}

// The terminal-failure detection used by the waits: only a True
// Failed condition reported for the object's CURRENT generation is
// terminal; everything else keeps the wait running.
func TestTerminalFailureDetection(t *testing.T) {
	failed := metav1.Condition{
		Type:    v1alpha1.VolumeConditionFailed,
		Status:  metav1.ConditionTrue,
		Reason:  v1alpha1.VolumeConditionFailedReasonVolumeGroupMissing,
		Message: "volume group \"vg0\" does not exist",
	}

	tests := []struct {
		name        string
		generation  int64
		observed    int64
		conditions  []metav1.Condition
		wantFailure bool
	}{
		{
			name:       "fresh terminal verdict",
			generation: 2, observed: 2,
			conditions:  []metav1.Condition{failed},
			wantFailure: true,
		},
		{
			name:       "verdict from a stale generation",
			generation: 3, observed: 2,
			conditions: []metav1.Condition{failed},
		},
		{
			name:       "cleared verdict",
			generation: 2, observed: 2,
			conditions: []metav1.Condition{{
				Type:   v1alpha1.VolumeConditionFailed,
				Status: metav1.ConditionFalse,
				Reason: v1alpha1.VolumeConditionFailedReasonReconciling,
			}},
		},
		{
			name:       "no verdict at all",
			generation: 1, observed: 0,
			conditions: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			terminal := terminalFailure("Volume", "pvc-x", tc.generation, tc.observed,
				tc.conditions, v1alpha1.VolumeConditionFailed)
			if tc.wantFailure {
				if terminal == nil {
					t.Fatal("expected a terminal failure, got none")
				}
				if terminal.Reason != v1alpha1.VolumeConditionFailedReasonVolumeGroupMissing {
					t.Errorf("Reason = %q, want %q",
						terminal.Reason, v1alpha1.VolumeConditionFailedReasonVolumeGroupMissing)
				}
				if terminal.Message != failed.Message {
					t.Errorf("Message = %q, want the manager's %q", terminal.Message, failed.Message)
				}
				return
			}
			if terminal != nil {
				t.Errorf("expected no terminal failure, got %+v", terminal)
			}
		})
	}
}

// The typed error must survive errors.As across the CSI layer's
// translation.
func TestTerminalConditionErrorUnwrapping(t *testing.T) {
	err := error(&TerminalConditionError{
		Kind:    "Volume",
		Name:    "pvc-x",
		Reason:  "VolumeGroupMissing",
		Message: "volume group \"vg0\" does not exist",
	})
	var terminal *TerminalConditionError
	if !errors.As(err, &terminal) {
		t.Fatal("errors.As must recognise TerminalConditionError")
	}
	if terminal.Name != "pvc-x" {
		t.Errorf("Name = %q, want pvc-x", terminal.Name)
	}
}
