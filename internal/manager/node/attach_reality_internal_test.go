// SPDX-License-Identifier: Apache-2.0

package node

import (
	"testing"
	"time"
)

// Issue #73: the guaranteed-wake progression behind every attach-path park.
// Watch events remain the fast path; this timer bounds the wait when the
// releasing watch event is late or lost.
func TestWakeTrackerProgression(t *testing.T) {
	w := &wakeTracker{interval: make(map[string]time.Duration)}

	if got := w.next("vol-a"); got != WakeIntervalMin {
		t.Errorf("first wake = %v, want %v", got, WakeIntervalMin)
	}
	if got := w.next("vol-a"); got != 2*WakeIntervalMin {
		t.Errorf("second wake = %v, want %v", got, 2*WakeIntervalMin)
	}
	// Doubling must cap at WakeIntervalMax, not accumulate unbounded
	// (the accumulating backoff this issue is about).
	for i := 0; i < 10; i++ {
		if got := w.next("vol-a"); got > WakeIntervalMax {
			t.Fatalf("wake %d = %v, exceeds cap %v", i, got, WakeIntervalMax)
		}
	}
	if got := w.next("vol-a"); got != WakeIntervalMax {
		t.Errorf("steady wake = %v, want %v", got, WakeIntervalMax)
	}
	// Other volumes track independently.
	if got := w.next("vol-b"); got != WakeIntervalMin {
		t.Errorf("wake for a different volume = %v, want %v", got, WakeIntervalMin)
	}
	// A successful resume clears the progression.
	w.reset("vol-a")
	if got := w.next("vol-a"); got != WakeIntervalMin {
		t.Errorf("wake after reset = %v, want %v", got, WakeIntervalMin)
	}
}

// parkedAttach must always carry a positive RequeueAfter: a park without a
// bounded wake is exactly the unbounded-wait shape of issue #73.
func TestParkedAttachAlwaysCarriesWake(t *testing.T) {
	wp := parkedAttach("waiting for NBD server", "vol-parked")
	if wp.RequeueAfter <= 0 {
		t.Errorf("parkedAttach RequeueAfter = %v, want > 0", wp.RequeueAfter)
	}
	if wp.Why != "waiting for NBD server" {
		t.Errorf("parkedAttach Why = %q", wp.Why)
	}
	attachWake.reset("vol-parked")
}
