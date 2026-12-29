// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestLvmConfigsCarryScanFilter pins the issue #354 wedge mitigation:
// both injected LVM config variants must carry the devices/global_filter
// that keeps loop devices and the driver's own kubusan dm wrappers
// unopened by LVM scans - and must not degrade into a catch-all reject
// that could blind the driver to legitimate LUN PVs.
func TestLvmConfigsCarryScanFilter(t *testing.T) {
	t.Parallel()
	for name, cfg := range map[string]string{
		"LvmLockdConfig":         LvmLockdConfig,
		"LvmLockdConfigUnscoped": LvmLockdConfigUnscoped,
	} {
		for _, want := range []string{
			`devices {`,
			`global_filter = [ "r|^/dev/loop[0-9]|", "r|^/dev/mapper/kubusan-|" ]`,
		} {
			if !strings.Contains(cfg, want) {
				t.Errorf("%s must contain %q, got %s", name, want, cfg)
			}
		}
		// No catch-all reject: devices the filter does not mention stay
		// usable (a "r|.*" tail would hide every LUN).
		if strings.Contains(cfg, `r|.*`) {
			t.Errorf("%s must not end in a catch-all reject, got %s", name, cfg)
		}
		// The single --config string must stay balanced: every section
		// opened with { is closed again, or lvm rejects the injection.
		if n := strings.Count(cfg, "{"); n != strings.Count(cfg, "}") {
			t.Errorf("%s has %d '{' but %d '}': %s", name, n, strings.Count(cfg, "}"), cfg)
		}
	}
}

func TestGetNamespaceFromEnv(t *testing.T) {
	t.Setenv("WATCH_NAMESPACE", "my-ns")

	ns, err := getNamespace()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ns != "my-ns" {
		t.Fatalf("got %q, want %q", ns, "my-ns")
	}
}

func TestGetNamespaceFromServiceAccountFile(t *testing.T) {
	t.Setenv("WATCH_NAMESPACE", "")
	// t.Setenv above makes LookupEnv report present; remove again for the
	// fallback path while keeping cleanup.
	os.Unsetenv("WATCH_NAMESPACE") //nolint:errcheck // restored by t.Cleanup

	dir := t.TempDir()
	path := filepath.Join(dir, "namespace")
	if err := os.WriteFile(path, []byte("sa-ns"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := serviceAccountNamespaceFile
	serviceAccountNamespaceFile = path
	t.Cleanup(func() { serviceAccountNamespaceFile = old })

	ns, err := getNamespace()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ns != "sa-ns" {
		t.Fatalf("got %q, want %q", ns, "sa-ns")
	}
}

func TestGetNamespaceMissingReportsErrorNotPanic(t *testing.T) {
	t.Setenv("WATCH_NAMESPACE", "")
	os.Unsetenv("WATCH_NAMESPACE") //nolint:errcheck // restored by t.Cleanup

	old := serviceAccountNamespaceFile
	serviceAccountNamespaceFile = filepath.Join(t.TempDir(), "absent")
	t.Cleanup(func() { serviceAccountNamespaceFile = old })

	ns, err := getNamespace()
	if !errors.Is(err, ErrCannotDetermineNamespace) {
		t.Fatalf("got (%q, %v), want error wrapping ErrCannotDetermineNamespace", ns, err)
	}
	if ns != "" {
		t.Fatalf("got namespace %q, want empty", ns)
	}
}

// TestInitContract pins the invariant established when init() stopped
// panicking: either a namespace was determined, or NamespaceErr explains
// why — never a panic at package load.
func TestInitContract(t *testing.T) {
	if (Namespace == "") == (NamespaceErr == nil) {
		t.Fatalf("Namespace=%q and NamespaceErr=%v must be mutually exclusive", Namespace, NamespaceErr)
	}
}

func TestDevLogsEnabled(t *testing.T) {
	// Shipped default: unset means production logging.
	t.Setenv("KUBUSAN_DEV_LOGS", "")
	if DevLogsEnabled() {
		t.Fatal("unset KUBUSAN_DEV_LOGS must mean production logging")
	}
	// Only the literal "true" flips it; near-misses stay production.
	for _, v := range []string{"1", "yes", "True"} {
		t.Setenv("KUBUSAN_DEV_LOGS", v)
		if DevLogsEnabled() {
			t.Fatalf("KUBUSAN_DEV_LOGS=%q must not enable development logs", v)
		}
	}
	t.Setenv("KUBUSAN_DEV_LOGS", "true")
	if !DevLogsEnabled() {
		t.Fatal("KUBUSAN_DEV_LOGS=true must enable development logging")
	}
}

// The NBD TLS gate (issue #374): shipped default disabled, only the
// exact value "enabled" flips it — the gate can never fail open on a
// typo.
func TestNbdTLSEnabled(t *testing.T) {
	t.Setenv(NbdTLSEnvVar, "")
	if NbdTLSEnabled() {
		t.Fatal("unset KUBUSAN_NBD_TLS must mean plaintext NBD")
	}
	for _, v := range []string{"disabled", "1", "true", "Enabled", "ENABLED", "enabled "} {
		t.Setenv(NbdTLSEnvVar, v)
		if NbdTLSEnabled() {
			t.Fatalf("KUBUSAN_NBD_TLS=%q must not enable NBD TLS", v)
		}
	}
	t.Setenv(NbdTLSEnvVar, "enabled")
	if !NbdTLSEnabled() {
		t.Fatal("KUBUSAN_NBD_TLS=enabled must enable NBD TLS")
	}
}

func TestHostCmdTimeoutDefault(t *testing.T) {
	t.Setenv(HostCmdTimeoutEnvVar, "sentinel") // cleanup restores the environment
	os.Unsetenv(HostCmdTimeoutEnvVar)          //nolint:errcheck // LookupEnv must report "absent"
	if got := HostCmdTimeout(); got != DefaultHostCmdTimeout {
		t.Errorf("HostCmdTimeout() = %v, want default %v", got, DefaultHostCmdTimeout)
	}
}

func TestHostCmdTimeoutFromEnv(t *testing.T) {
	tests := []struct {
		name string
		env  string
		want time.Duration
	}{
		{"explicit value", "42", 42 * time.Second},
		{"zero disables the default", "0", 0},
		{"empty falls back to default", "", DefaultHostCmdTimeout},
		{"non-numeric falls back to default", "five", DefaultHostCmdTimeout},
		{"negative falls back to default", "-1", DefaultHostCmdTimeout},
		{"fractional seconds are not accepted", "1.5", DefaultHostCmdTimeout},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(HostCmdTimeoutEnvVar, tc.env)
			if got := HostCmdTimeout(); got != tc.want {
				t.Errorf("HostCmdTimeout() with %q = %v, want %v", tc.env, got, tc.want)
			}
		})
	}
}

// TestReserveFloorBytes pins the hybrid floor of issue #641: the
// absolute GiB floor wins on small groups, the percent term wins when
// it computes more, invalid knob values keep the defaults (never a
// silently disabled floor), and a zero-size group cannot make the
// percent term drop below the floor.
func TestReserveFloorBytes(t *testing.T) {
	const (
		gib int64 = 1 << 30
	)

	// Defaults: 10 GiB floor, no percent term.
	if got := ReserveFloorBytes(20 * gib); got != 10*gib {
		t.Errorf("default floor = %d, want %d", got, 10*gib)
	}

	t.Run("percent term wins when larger", func(t *testing.T) {
		t.Setenv(ReservePctEnvVar, "20")
		if got := ReserveFloorBytes(100 * gib); got != 20*gib {
			t.Errorf("reserve = %d, want %d", got, 20*gib)
		}
		// On the small group the floor still wins (20% of 20 GiB < 10).
		if got := ReserveFloorBytes(20 * gib); got != 10*gib {
			t.Errorf("reserve = %d, want %d", got, 10*gib)
		}
	})

	t.Run("floor knob overrides default", func(t *testing.T) {
		t.Setenv(ReserveFloorEnvVar, "2.5")
		if got := ReserveFloorBytes(0); got != int64(2.5*float64(gib)) {
			t.Errorf("reserve = %d, want %d", got, int64(2.5*float64(gib)))
		}
		t.Setenv(ReserveFloorEnvVar, "0")
		if got := ReserveFloorBytes(0); got != 0 {
			t.Errorf("explicit 0 floor = %d, want 0 (opt-out must work)", got)
		}
	})

	t.Run("invalid values keep defaults", func(t *testing.T) {
		t.Setenv(ReserveFloorEnvVar, "ten")
		t.Setenv(ReservePctEnvVar, "-5")
		if got := ReserveFloorBytes(100 * gib); got != 10*gib {
			t.Errorf("reserve = %d, want %d", got, 10*gib)
		}
		// A percent above 100 clamps to the whole group.
		t.Setenv(ReservePctEnvVar, "400")
		if got := ReserveFloorBytes(100 * gib); got != 100*gib {
			t.Errorf("reserve = %d, want %d", got, 100*gib)
		}
	})
}

// TestForecastWindow pins the duration knob of issue #652: valid Go
// durations pass, and everything a broken value could be (unset/
// empty/zero/negative/unparsable/unit-less) disables the term - the
// knob extrapolates rejections, so unlike HostCmdTimeout a typo must
// never arm it, only turn it off.
func TestForecastWindow(t *testing.T) {
	tests := []struct {
		env  string
		want time.Duration
	}{
		{"", 0},
		{"0", 0},
		{"30m", 30 * time.Minute},
		{"45s", 45 * time.Second},
		{"1h30m", 90 * time.Minute},
		{"-5m", 0},
		{"30", 0},
		{"half an hour", 0},
	}
	for _, tc := range tests {
		t.Setenv(ForecastWindowEnvVar, tc.env)
		if got := ForecastWindow(); got != tc.want {
			t.Errorf("ForecastWindow() with %q = %v, want %v", tc.env, got, tc.want)
		}
	}
}

// TestForecastReserveBytes pins the rate term of issue #652: the
// product rate x window, zero (fail-open) for window off and every
// unknown or nonsense rate, and a clamp instead of an overflow.
func TestForecastReserveBytes(t *testing.T) {
	const mib = 1 << 20

	t.Run("window off ignores any rate", func(t *testing.T) {
		t.Setenv(ForecastWindowEnvVar, "")
		if got := ForecastReserveBytes(1 << 30); got != 0 {
			t.Errorf("rate term with window off = %d, want 0", got)
		}
	})

	t.Setenv(ForecastWindowEnvVar, "30m")
	t.Run("rate x window", func(t *testing.T) {
		// 2 MiB/s over 1800 s = 3600 MiB.
		if got := ForecastReserveBytes(2 * mib); got != 3600*mib {
			t.Errorf("rate term = %d, want %d", got, 3600*mib)
		}
	})
	t.Run("unknown or nonsense rates fail open", func(t *testing.T) {
		for _, rate := range []float64{0, -1, math.NaN(), math.Inf(1)} {
			if got := ForecastReserveBytes(rate); got != 0 {
				t.Errorf("rate term for %v = %d, want 0", rate, got)
			}
		}
	})
	t.Run("absurd product clamps", func(t *testing.T) {
		if got := ForecastReserveBytes(1e300); got != math.MaxInt64 {
			t.Errorf("rate term = %d, want clamp %d", got, int64(math.MaxInt64))
		}
	})
}

// TestReserveFloorBytesWithForecast pins how issue #652 composes onto
// the #642 static floor: off-window or unknown-rate clusters get the
// static answer exactly (backwards compatibility), a sustained flood
// raises the reserve above it, a trickle does not touch it.
func TestReserveFloorBytesWithForecast(t *testing.T) {
	const (
		gib int64 = 1 << 30
		mib int64 = 1 << 20
	)

	t.Run("window off equals the static floor", func(t *testing.T) {
		t.Setenv(ForecastWindowEnvVar, "")
		if got := ReserveFloorBytesWithForecast(100*gib, float64(100*mib)); got != ReserveFloorBytes(100*gib) {
			t.Errorf("reserve with window off = %d, want %d", got, ReserveFloorBytes(100*gib))
		}
	})

	t.Setenv(ForecastWindowEnvVar, "30m")
	t.Run("trickle keeps the static floor", func(t *testing.T) {
		// 1 MiB/s x 30m = 1.76 GiB < 10 GiB default floor.
		if got := ReserveFloorBytesWithForecast(100*gib, float64(1*mib)); got != 10*gib {
			t.Errorf("reserve = %d, want %d", got, 10*gib)
		}
	})
	t.Run("sustained flood raises the reserve", func(t *testing.T) {
		// 100 MiB/s x 1800 s = 180000 MiB > every static term.
		if got := ReserveFloorBytesWithForecast(100*gib, float64(100*mib)); got != 180000*mib {
			t.Errorf("reserve = %d, want %d", got, 180000*mib)
		}
	})
	t.Run("unknown rate keeps the static floor", func(t *testing.T) {
		if got := ReserveFloorBytesWithForecast(100*gib, 0); got != 10*gib {
			t.Errorf("reserve with unknown rate = %d, want %d", got, 10*gib)
		}
	})
}
