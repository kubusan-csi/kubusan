// SPDX-License-Identifier: Apache-2.0

package util

import (
	"errors"
	"testing"
)

func TestWatchPendingError(t *testing.T) {
	t.Parallel()

	if got := NewWatchPending("waiting for thin pool creation").Error(); got != "watch pending: waiting for thin pool creation" {
		t.Errorf("Error() = %q, want reason to be included", got)
	}
	if got := (&WatchPending{}).Error(); got != "watch pending" {
		t.Errorf("Error() = %q, want generic message without reason", got)
	}
}

func TestWatchPendingIsDetectable(t *testing.T) {
	t.Parallel()

	// Callers classify this error via errors.As on *WatchPending; make
	// sure it keeps working through error wrapping.
	var err error = NewWatchPending("busy")
	wrapped := errors.Join(errors.New("outer"), err)

	var wp *WatchPending
	if !errors.As(wrapped, &wp) {
		t.Fatal("errors.As failed to find *WatchPending in wrapped error")
	}
	if wp.Why != "busy" {
		t.Errorf("WatchPending.Why = %q, want %q", wp.Why, "busy")
	}

	var other *WatchPending
	if errors.As(errors.New("unrelated"), &other) {
		t.Error("errors.As matched a non-WatchPending error")
	}
}
