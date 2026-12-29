// SPDX-License-Identifier: Apache-2.0

package controller_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	csiclient "kubusan.io/kubusan/internal/csi/common/client"
	"kubusan.io/kubusan/internal/csi/controller"
)

const gib = int64(1 << 30)

// makeStorage builds a KubuSanStorage CR whose aggregated status reports
// volume group vgName with the given size/free space (mutate may override
// further, e.g. clear status.vg).
func makeStorage(name, vgName string, sizeBytes, freeBytes int64, mutate func(*v1alpha1.KubuSanStorage)) *v1alpha1.KubuSanStorage {
	s := &v1alpha1.KubuSanStorage{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec:       v1alpha1.KubuSanStorageSpec{VgName: vgName},
		Status: v1alpha1.KubuSanStorageStatus{
			Vg: &v1alpha1.VolumeGroupState{Exists: true, SizeBytes: sizeBytes, FreeBytes: freeBytes},
		},
	}
	if mutate != nil {
		mutate(s)
	}
	return s
}

func newAdmissionServer(t *testing.T, objects ...client.Object) *controller.ControllerServer {
	t.Helper()
	fake := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(objects...).
		WithStatusSubresource(&v1alpha1.Volume{}, &v1alpha1.Snapshot{}, &v1alpha1.KubuSanStorage{}).
		Build()
	return controller.NewControllerServer(&csiclient.CsiK8sClient{Client: fake})
}

// createOutcome runs CreateVolume against a fake cluster nobody reconciles
// and reports whether the call rejected the request outright (the
// admission verdict) versus passed admission (then it only runs into the
// watch timeout, with the Volume CR created).
func createOutcome(t *testing.T, s *controller.ControllerServer, requiredBytes int64) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err := s.CreateVolume(ctx, createReq(safeName, requiredBytes))
	return err
}

// The fail-open half of issue #641: without a trustworthy vg_free reading
// the admission must never refuse provisioning.
func TestCreateVolumeAdmissionFailsOpen(t *testing.T) {
	tests := map[string][]client.Object{
		"no KubuSanStorage at all": nil,
		"other volume group":       {makeStorage("kstorages-other", "vg-other", 100*gib, 1*gib, nil)},
		"no aggregated vg status": {makeStorage("kstorages-a", vg, 0, 0, func(s *v1alpha1.KubuSanStorage) {
			s.Status.Vg = nil
		})},
		"vg not visible anywhere": {makeStorage("kstorages-a", vg, 100*gib, 0, func(s *v1alpha1.KubuSanStorage) {
			s.Status.Vg.Exists = false
		})},
	}

	for name, objects := range tests {
		t.Run(name, func(t *testing.T) {
			// Even the default 10 GiB floor must not fire: the data is missing.
			s := newAdmissionServer(t, objects...)
			err := createOutcome(t, s, 50*gib)
			if status.Code(err) == codes.FailedPrecondition {
				t.Fatalf("admission must fail open without vg data, got %v", err)
			}
		})
	}
}

// codeOf maps the CreateVolume outcome onto the admission question: a
// FailedPrecondition can only come from the floor (the watch-timeout path
// returns a plain context error, which status.Code reports as Unknown).
func codeOf(err error) codes.Code {
	return status.Code(err)
}

func TestCreateVolumeAdmissionFloor(t *testing.T) {
	const (
		size = 100 * gib
	)
	tests := []struct {
		name     string
		free     int64
		required int64
		env      map[string]string
		wantOK   bool
	}{
		{
			// Default floor 10 GiB: 20 - 15 = 5 GiB remain < 10.
			name: "reject below floor", free: 20 * gib, required: 15 * gib, wantOK: false,
		},
		{
			name: "allow exactly at floor", free: 25 * gib, required: 15 * gib, wantOK: true,
		},
		{
			// free - requested < 0 can only mean below floor.
			name: "reject over-commitment", free: 1 * gib, required: 2 * gib, wantOK: false,
		},
		{
			name: "floor knob opens the gate", free: 12 * gib, required: 10 * gib,
			env: map[string]string{"KUBUSAN_RESERVE_FLOOR_GB": "1"}, wantOK: true,
		},
		{
			name: "floor knob closes the gate", free: 50 * gib, required: 10 * gib,
			env: map[string]string{"KUBUSAN_RESERVE_FLOOR_GB": "50"}, wantOK: false,
		},
		{
			// 20% of the 100 GiB group = 20 GiB > 10 GiB default floor.
			name: "percent term raises the floor", free: 30 * gib, required: 15 * gib,
			env: map[string]string{"KUBUSAN_RESERVE_PCT": "20"}, wantOK: false,
		},
		{
			// Zero floor and zero percent: the reservation is off, but
			// the grant still has to fit into the reported free space.
			name: "opt-out reserves nothing but still needs space", free: 100 * gib, required: 95 * gib,
			env: map[string]string{"KUBUSAN_RESERVE_FLOOR_GB": "0"}, wantOK: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			s := newAdmissionServer(t, makeStorage("kstorages-a", vg, size, tc.free, nil))
			err := createOutcome(t, s, tc.required)
			if rejected := codeOf(err) == codes.FailedPrecondition; rejected == tc.wantOK {
				t.Fatalf("rejected = %v (err %v), want accepted = %v", rejected, err, tc.wantOK)
			}
			if !tc.wantOK {
				msg := err.Error()
				for _, want := range []string{vg, "reserve floor", "KUBUSAN_RESERVE_FLOOR_GB"} {
					if !strings.Contains(msg, want) {
						t.Errorf("rejection message %q must name %q", msg, want)
					}
				}
			}
		})
	}
}

// Multiple CRs may name the same VG; the admission admits against the
// smallest reported free space.
func TestCreateVolumeAdmissionMultipleStorages(t *testing.T) {
	s := newAdmissionServer(t,
		makeStorage("kstorages-a", vg, 100*gib, 90*gib, nil),
		makeStorage("kstorages-b", vg, 100*gib, 5*gib, nil),
	)
	err := createOutcome(t, s, 1*gib)
	if codeOf(err) != codes.FailedPrecondition {
		t.Fatalf("expected rejection against the smallest reported free space, got %v", err)
	}
}

// The floor guards new commitments only: an idempotent retry of a volume
// that was already granted must pass even when the VG has meanwhile sunk
// below the floor (issue #311's retry contract).
func TestCreateVolumeAdmissionIdempotentRetry(t *testing.T) {
	existing := makeVolume(safeName, 100*mib, nil)
	s := newAdmissionServer(t, existing, makeStorage("kstorages-a", vg, 10*gib, 1*mib, nil))

	if _, err := s.CreateVolume(context.Background(), createReq(safeName, 100*mib)); err != nil {
		t.Fatalf("idempotent retry rejected by admission: %v", err)
	}
}

// TestCreateVolumeAdmissionForecast pins the rate term of issue #652:
// a fleet writing at the observed pace projects a time-to-full below
// KUBUSAN_FORECAST_WINDOW, and that rejects the grant even though the
// static floor is comfortably met (the #641 cliff: 99.3%->99.7% took
// minutes - the percent anchor could not see it, the projection can).
// Unknown data must fail open: no window (the shipped default),
// window 0, or no reported rate all keep the exact pre-#652 verdict.
func TestCreateVolumeAdmissionForecast(t *testing.T) {
	const (
		size = 100 * gib
		// 100 MiB/s x 30 min = 180000 MiB ~ 176 GiB - a projected
		// flood that dwarfs every static term.
		floodRate = 100 * 1024 * 1024
	)
	withRate := func(rate int64) func(*v1alpha1.KubuSanStorage) {
		return func(s *v1alpha1.KubuSanStorage) {
			s.Status.Vg.WriteRateBytesPerSec = rate
		}
	}

	t.Run("projected time-to-full below the window rejects despite the static floor", func(t *testing.T) {
		t.Setenv("KUBUSAN_FORECAST_WINDOW", "30m")
		// free - required = 15 GiB: clears the 10 GiB default floor.
		s := newAdmissionServer(t, makeStorage("kstorages-a", vg, size, 20*gib, withRate(floodRate)))
		err := createOutcome(t, s, 5*gib)
		if codeOf(err) != codes.FailedPrecondition {
			t.Fatalf("forecast term must reject, got %v", err)
		}
		for _, want := range []string{"reserve floor", "KUBUSAN_FORECAST_WINDOW", "write rate"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("rejection message %q must name %q", err.Error(), want)
			}
		}
	})

	t.Run("window off (default) ignores any rate", func(t *testing.T) {
		t.Setenv("KUBUSAN_FORECAST_WINDOW", "")
		s := newAdmissionServer(t, makeStorage("kstorages-a", vg, size, 20*gib, withRate(floodRate)))
		if err := createOutcome(t, s, 5*gib); codeOf(err) == codes.FailedPrecondition {
			t.Fatalf("rate term must be inert with the window unset: %v", err)
		}
	})

	t.Run("explicit window 0 disables the term", func(t *testing.T) {
		t.Setenv("KUBUSAN_FORECAST_WINDOW", "0")
		s := newAdmissionServer(t, makeStorage("kstorages-a", vg, size, 20*gib, withRate(floodRate)))
		if err := createOutcome(t, s, 5*gib); codeOf(err) == codes.FailedPrecondition {
			t.Fatalf("rate term must be inert with the window 0: %v", err)
		}
	})

	t.Run("unknown rate fails open", func(t *testing.T) {
		t.Setenv("KUBUSAN_FORECAST_WINDOW", "30m")
		// No node reported a pace (fresh cluster, reset counters,
		// operand predating the field): the static floor alone decides -
		// and here it is met.
		s := newAdmissionServer(t, makeStorage("kstorages-a", vg, size, 20*gib, withRate(0)))
		if err := createOutcome(t, s, 5*gib); codeOf(err) == codes.FailedPrecondition {
			t.Fatalf("unknown rate must not reject: %v", err)
		}
	})

	t.Run("trickle keeps the static verdict", func(t *testing.T) {
		t.Setenv("KUBUSAN_FORECAST_WINDOW", "30m")
		// 1 MiB/s x 30m = 1.76 GiB < 10 GiB floor: nothing changes.
		s := newAdmissionServer(t, makeStorage("kstorages-a", vg, size, 20*gib, withRate(1024*1024)))
		if err := createOutcome(t, s, 5*gib); codeOf(err) == codes.FailedPrecondition {
			t.Fatalf("trickle must not raise the reserve past the floor: %v", err)
		}
	})

	t.Run("multiple storages take the highest reported rate", func(t *testing.T) {
		t.Setenv("KUBUSAN_FORECAST_WINDOW", "30m")
		// The 20 GiB free CR would pass on its own (15 GiB left,
		// 1 MiB/s trickle); the other CR on the same VG reports the
		// flood against the same free space - the honest ceiling wins.
		s := newAdmissionServer(t,
			makeStorage("kstorages-a", vg, size, 20*gib, withRate(1024*1024)),
			makeStorage("kstorages-b", vg, size, 20*gib, withRate(floodRate)),
		)
		if err := createOutcome(t, s, 5*gib); codeOf(err) != codes.FailedPrecondition {
			t.Fatalf("expected rejection against the highest reported rate, got %v", err)
		}
	})
}

// TestCreateVolumeAdmissionCROverrides pins the issue #663 contract:
// the wizard's spec.tuning capacity fields drive the admission WITHOUT
// any environment (the CSI controller Deployment is installer-owned,
// the operand pass never injects there), per field the CR wins over
// the env knob, a declared 0 window disarms an armed env window, and
// where several CRs name the group the OLDEST wins the tuning while
// the capacity readings keep their min-free/max-rate aggregation.
func TestCreateVolumeAdmissionCROverrides(t *testing.T) {
	const size = 100 * gib
	i32 := func(v int32) *int32 { return &v }
	dur := func(s string) *metav1.Duration {
		d, err := time.ParseDuration(s)
		if err != nil {
			panic(err)
		}
		return &metav1.Duration{Duration: d}
	}
	floodRate := int64(100 * 1024 * 1024)

	t.Run("CR floor alone rejects while the env default would allow", func(t *testing.T) {
		// free - required = 15 GiB: clears the 10 GiB default floor.
		s := newAdmissionServer(t, makeStorage("wizard", vg, size, 25*gib,
			func(st *v1alpha1.KubuSanStorage) {
				st.Spec.Tuning = &v1alpha1.StorageTuning{ReserveFloorGB: i32(20)}
			}))
		err := createOutcome(t, s, 10*gib)
		if codeOf(err) != codes.FailedPrecondition {
			t.Fatalf("CR floor 20 GiB must reject, got %v", err)
		}
		for _, want := range []string{"spec.tuning", "wizard"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("rejection message %q must name %q", err.Error(), want)
			}
		}
	})

	t.Run("CR floor 0 opens a gate the env knob closed", func(t *testing.T) {
		// The env asks for 50 GiB; the wizard explicitly reserves
		// nothing - the CR wins (primary configuration path).
		t.Setenv("KUBUSAN_RESERVE_FLOOR_GB", "50")
		s := newAdmissionServer(t, makeStorage("wizard", vg, size, 60*gib,
			func(st *v1alpha1.KubuSanStorage) {
				st.Spec.Tuning = &v1alpha1.StorageTuning{ReserveFloorGB: i32(0)}
			}))
		if err := createOutcome(t, s, 10*gib); codeOf(err) == codes.FailedPrecondition {
			t.Fatalf("CR floor 0 must overrule the env floor: %v", err)
		}
	})

	t.Run("CR window alone rejects and CR window 0 disarms the env window", func(t *testing.T) {
		// 30m on the CR, no env anywhere: the rate term arms.
		s := newAdmissionServer(t, makeStorage("wizard", vg, size, 20*gib,
			func(st *v1alpha1.KubuSanStorage) {
				st.Spec.Tuning = &v1alpha1.StorageTuning{ForecastWindow: dur("30m")}
				st.Status.Vg.WriteRateBytesPerSec = floodRate
			}))
		if err := createOutcome(t, s, 5*gib); codeOf(err) != codes.FailedPrecondition {
			t.Fatalf("CR window must arm the rate term without env, got %v", err)
		}
		// An explicit 0 is a decision, not an absence: it disarms an
		// armed env window.
		t.Setenv("KUBUSAN_FORECAST_WINDOW", "30m")
		s = newAdmissionServer(t, makeStorage("wizard", vg, size, 20*gib,
			func(st *v1alpha1.KubuSanStorage) {
				st.Spec.Tuning = &v1alpha1.StorageTuning{ForecastWindow: dur("0s")}
				st.Status.Vg.WriteRateBytesPerSec = floodRate
			}))
		if err := createOutcome(t, s, 5*gib); codeOf(err) == codes.FailedPrecondition {
			t.Fatalf("declared window 0 must disable the term: %v", err)
		}
	})

	t.Run("oldest CR wins contested tuning", func(t *testing.T) {
		// Young CR demands a 45 GiB floor (would reject 100-50=50 ->
		// 50 >= 45 admits... picked so only the OLDEST's 90 GiB floor
		// rejects); both CRs report the same free space.
		old := makeStorage("a-old", vg, size, 50*gib,
			func(st *v1alpha1.KubuSanStorage) {
				st.CreationTimestamp = metav1.Unix(100, 0)
				st.Spec.Tuning = &v1alpha1.StorageTuning{ReserveFloorGB: i32(90)}
			})
		young := makeStorage("b-young", vg, size, 50*gib,
			func(st *v1alpha1.KubuSanStorage) {
				st.CreationTimestamp = metav1.Unix(200, 0)
				st.Spec.Tuning = &v1alpha1.StorageTuning{ReserveFloorGB: i32(0)}
			})
		s := newAdmissionServer(t, young, old)
		err := createOutcome(t, s, 10*gib)
		if codeOf(err) != codes.FailedPrecondition {
			t.Fatalf("the oldest CR's floor must win, got %v", err)
		}
		if !strings.Contains(err.Error(), "a-old") {
			t.Errorf("rejection must name the winning CR: %v", err)
		}
	})
}
