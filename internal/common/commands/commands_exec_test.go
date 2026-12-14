// SPDX-License-Identifier: Apache-2.0

package commands_test

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/testutil/fakeexec"

	k8serror "k8s.io/apimachinery/pkg/api/errors"
)

// These tests run the production command wrappers against fake lvm,
// dmsetup, nbd-client and nsenter executables installed on $PATH.  Do
// not use t.Parallel here: fakeexec adjusts the process environment.

// lvmConfigFlag mirrors the flag commands.Lvm() injects; a constant so
// the assertions below cannot drift from the production spelling.
const lvmConfigFlag = "--config"

func containsSeq(haystack []string, needle ...string) bool {
	// Hide the injected "--config <block>" pair that commands.Lvm()
	// carries after the verb: sequence assertions describe the driver's
	// LVM invocation, not the plumbing that makes it shared-VG-safe.
	stripped := make([]string, 0, len(haystack))
	for i := 0; i < len(haystack); i++ {
		if haystack[i] == lvmConfigFlag && i+1 < len(haystack) {
			i++
			continue
		}
		stripped = append(stripped, haystack[i])
	}
	haystack = stripped
outer:
	for i := 0; i+len(needle) <= len(haystack); i++ {
		for j := range needle {
			if haystack[i+j] != needle[j] {
				continue outer
			}
		}
		return true
	}
	return false
}

// Every Lvm() call - and therefore every command wrapper built on it -
// must carry the driver's injected config directly after the lvm
// sub-command (lvm rejects global options before it).  This is how the
// shared-VG requirements (global/use_lvmlockd) and the docs/1
// performance settings
// reach the host's lvm without editing the host's /etc/lvm/lvm.conf.
func TestLvmInjectsConfig(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "  67108864 \n")

	if _, err := commands.LvmSize("vg0", "lv1"); err != nil {
		t.Fatalf("LvmSize() unexpected error: %v", err)
	}
	if _, err := commands.LvmLockStart("vg0"); err != nil {
		t.Fatalf("LvmLockStart() unexpected error: %v", err)
	}

	calls := fake.Calls("lvm")
	if len(calls) != 2 {
		t.Fatalf("recorded %d lvm calls, want 2", len(calls))
	}
	for i, call := range calls {
		if len(call) < 4 || call[1] != lvmConfigFlag || call[2] != config.LvmLockdConfig {
			t.Fatalf("call %d must carry the injected --config pair after the verb, got %v", i, call)
		}
		// exactly one --config per command: a second one would override
		// the driver's settings (lvm global switches are last-wins).
		for _, arg := range call[3:] {
			if arg == lvmConfigFlag {
				t.Fatalf("call %d carries a second --config: %v", i, call)
			}
		}
	}
	// the injected string must actually enable lvmlockd locking.
	if !strings.Contains(config.LvmLockdConfig, "use_lvmlockd = 1") {
		t.Fatal("injected config must set use_lvmlockd = 1")
	}
}

// Issue #354: every lvm invocation of the driver - scoped or unscoped -
// must carry the devices/global_filter that keeps /dev/loop* and the
// driver's own kubusan dm wrappers unopened, so no label scan can enter
// the circular loop/dm stack that wedged node LVM after a live-migration
// switch-over.  The config constants hold the text; this proves the text
// actually reaches the host commands.
func TestLvmInvocationsCarryScanFilter(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")

	if _, err := commands.LvmLvLockStart("vg0", "lv1"); err != nil {
		t.Fatalf("LvmLvLockStart() unexpected error: %v", err)
	}
	if _, err := commands.LvmUnscoped("pvs", "-o", "vg_name", "/dev/x"); err != nil {
		t.Fatalf("LvmUnscoped() unexpected error: %v", err)
	}

	calls := fake.Calls("lvm")
	if len(calls) != 2 {
		t.Fatalf("recorded %d lvm calls, want 2", len(calls))
	}
	for i, call := range calls {
		if len(call) < 4 || call[1] != lvmConfigFlag {
			t.Fatalf("call %d must carry --config after the verb, got %v", i, call)
		}
		for _, want := range []string{"r|^/dev/loop[0-9]|", "r|^/dev/mapper/kubusan-|"} {
			if !strings.Contains(call[2], want) {
				t.Errorf("call %d config must reject %s, got %s", i, want, call[2])
			}
		}
	}
}

func TestLvmSize(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "  67108864 \n")

	size, err := commands.LvmSize("vg0", "lv1")
	if err != nil {
		t.Fatalf("LvmSize() unexpected error: %v", err)
	}
	if size != 67108864 {
		t.Errorf("LvmSize() = %d, want 67108864", size)
	}

	calls := fake.Calls("lvm")
	if len(calls) != 1 {
		t.Fatalf("recorded %d lvm calls, want 1", len(calls))
	}
	if !containsSeq(calls[0], "lvs", "--devicesfile", "vg0") || !containsSeq(calls[0], "vg0/lv1") {
		t.Errorf("unexpected lvm arguments: %v", calls[0])
	}
}

func TestLvmLvGetCounter(t *testing.T) {
	fake := fakeexec.New(t)

	fake.Add("lvm", 0, "misc,kubusan/pop=7,kubusan/pop=3,kubusan/pop=abc\n")
	got, err := commands.LvmLvGetCounter("vg0", "lv1", "kubusan/pop")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != 7 {
		t.Errorf("LvmLvGetCounter() = %d, want 7 (maximum of valid values)", got)
	}

	// No matching tags means counter 0.
	fake.Add("lvm", 0, "nothing,here\n")
	got, err = commands.LvmLvGetCounter("vg0", "lv1", "kubusan/pop")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != 0 {
		t.Errorf("LvmLvGetCounter() = %d, want 0", got)
	}
}

func TestLvmLvUpdateCounterIfLower(t *testing.T) {
	fake := fakeexec.New(t)

	// Pretend the addtag succeeded and the LV then carries these tags.
	fake.Add("lvm", 0, "k=1,k=5,k=9\n")

	got, err := commands.LvmLvUpdateCounterIfLower("vg0", "lv1", "k", 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != 9 {
		t.Errorf("LvmLvUpdateCounterIfLower() = %d, want 9 (latest value)", got)
	}

	calls := fake.Calls("lvm")
	if len(calls) < 2 {
		t.Fatalf("recorded %d calls, want addtag followed by lvs and prunes", len(calls))
	}
	if !containsSeq(calls[0], "--addtag", "k=1") {
		t.Errorf("first call = %v, want lvchange --addtag k=1", calls[0])
	}

	// Lower values must have been pruned.
	pruned := false
	for _, call := range calls {
		if containsSeq(call, "--deltag", "k=5") {
			pruned = true
			break
		}
	}
	if !pruned {
		t.Errorf("expected deltag of stale value k=5, calls: %v", calls)
	}
}

func TestLvmLvCreateIdempotent(t *testing.T) {
	// One fake per subtest: the "already exists" cases script sequenced
	// responses (lvcreate loss, then the lvs tag verification), and a
	// queued fake would shadow any later fixed-response Add on the same
	// fake instance.

	t.Run("success with binding tag", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("lvm", 0, "")
		if _, err := commands.LvmLvCreateIdempotent("ns/pvc-1", "--devicesfile", "vg0", "-n", "lv1", "vg0"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		calls := fake.Calls("lvm")
		if len(calls) != 1 {
			t.Fatalf("recorded %d calls, want 1", len(calls))
		}
		wantTag := config.Domain + "/binding=ns/pvc-1"
		if !containsSeq(calls[0], "lvcreate", "--addtag", commands.ManagedTag, "--addtag", wantTag) {
			t.Errorf("call = %v, want lvcreate with managed tag %q and binding tag %q", calls[0], commands.ManagedTag, wantTag)
		}
		if !containsSeq(calls[0], "--devicesfile", "vg0", "-n", "lv1") {
			t.Errorf("call = %v, want the vg scoping followed by the LV name", calls[0])
		}
	})

	t.Run("managed tag is stamped even without a binding", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("lvm", 0, "")
		if _, err := commands.LvmLvCreateIdempotent("", "--devicesfile", "vg0", "-n", "lv1", "vg0"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		calls := fake.Calls("lvm")
		if len(calls) != 1 {
			t.Fatalf("recorded %d calls, want 1", len(calls))
		}
		if !containsSeq(calls[0], "lvcreate", "--addtag", commands.ManagedTag, "--devicesfile", "vg0", "-n", "lv1") {
			t.Errorf("call = %v, want lvcreate stamped with %q", calls[0], commands.ManagedTag)
		}
	})

	// The KSA-30 sentinels (issue #307): "already exists" is idempotent
	// success only for LVs whose tags prove KubuSAN ownership.

	t.Run("already exists with managed tag is suppressed", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.AddSequence("lvm",
			fakeexec.Result{ExitCode: 1, Stdout: "  Can't create logical volume lv1 in volume group vg0: Volume already exists."},
			fakeexec.Result{ExitCode: 0, Stdout: commands.ManagedTag + ",kubusan.io/binding=ns/pvc-1"},
		)
		if _, err := commands.LvmLvCreateIdempotent("ns/pvc-1", "--devicesfile", "vg0", "--name", "lv1", "vg0"); err != nil {
			t.Fatalf("our own pre-existing LV must stay idempotent success, got %v", err)
		}
		calls := fake.Calls("lvm")
		if len(calls) != 2 {
			t.Fatalf("recorded %d calls, want lvcreate followed by the lvs tag check", len(calls))
		}
		if !containsSeq(calls[1], "lvs", "--devicesfile", "vg0") || !containsSeq(calls[1], "--options", "lv_tags") || !containsSeq(calls[1], "vg0/lv1") {
			t.Errorf("verification call = %v, want lvs --options lv_tags of vg0/lv1", calls[1])
		}
	})

	t.Run("already exists with only the matching binding tag is suppressed", func(t *testing.T) {
		// Volumes predating ManagedTag are recognised by the binding tag
		// of this very binding (see the ManagedTag comment).
		fake := fakeexec.New(t)
		fake.AddSequence("lvm",
			fakeexec.Result{ExitCode: 1, Stdout: "  Can't create logical volume lv1 in volume group vg0: Volume already exists."},
			fakeexec.Result{ExitCode: 0, Stdout: config.Domain + "/binding=ns/pvc-1"},
		)
		if _, err := commands.LvmLvCreateIdempotent("ns/pvc-1", "--devicesfile", "vg0", "--name", "lv1", "vg0"); err != nil {
			t.Fatalf("legacy volume with our binding tag must stay idempotent success, got %v", err)
		}
	})

	t.Run("already exists foreign LV without tags is a hard error", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.AddSequence("lvm",
			fakeexec.Result{ExitCode: 1, Stdout: "  Can't create logical volume lv1 in volume group vg0: Volume already exists."},
			fakeexec.Result{ExitCode: 0, Stdout: "-"},
		)
		_, err := commands.LvmLvCreateIdempotent("ns/pvc-1", "--devicesfile", "vg0", "--name", "lv1", "vg0")
		if err == nil {
			t.Fatal("a same-name foreign LV must not be adopted")
		}
		if !strings.Contains(err.Error(), "refusing to adopt") {
			t.Errorf("error %q does not name the refusal", err)
		}
		// The original lvcreate failure must stay readable.
		if !strings.Contains(err.Error(), "already exists") {
			t.Errorf("error %q lost the original lvcreate failure", err)
		}
	})

	t.Run("already exists LV with a different binding is a hard error", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.AddSequence("lvm",
			fakeexec.Result{ExitCode: 1, Stdout: "  Can't create logical volume lv1 in volume group vg0: Volume already exists."},
			fakeexec.Result{ExitCode: 0, Stdout: config.Domain + "/binding=ns/pvc-2"},
		)
		if _, err := commands.LvmLvCreateIdempotent("ns/pvc-1", "--devicesfile", "vg0", "--name", "lv1", "vg0"); err == nil {
			t.Fatal("an LV bound to a different binding must not be adopted")
		}
	})

	t.Run("already exists with unreadable tags is a hard error", func(t *testing.T) {
		// Transient verification failures must not silently adopt either:
		// we must not guess about ownership.
		fake := fakeexec.New(t)
		fake.AddSequence("lvm",
			fakeexec.Result{ExitCode: 1, Stdout: "  Can't create logical volume lv1 in volume group vg0: Volume already exists."},
			fakeexec.Result{ExitCode: 5, Stdout: "  Cluster manager is not available"},
		)
		_, err := commands.LvmLvCreateIdempotent("ns/pvc-1", "--devicesfile", "vg0", "--name", "lv1", "vg0")
		if err == nil {
			t.Fatal("expected verification failure to be propagated")
		}
		if !strings.Contains(err.Error(), "cannot verify ownership") {
			t.Errorf("error %q does not name the verification failure", err)
		}
	})

	t.Run("already exists without a recognisable target is a hard error", func(t *testing.T) {
		// No --devicesfile and no vg/lv path: the existing LV cannot be
		// located for verification, so nothing may be suppressed.
		fake := fakeexec.New(t)
		fake.Add("lvm", 1, "  Can't create logical volume lv1 in volume group vg0: Volume already exists.")
		if _, err := commands.LvmLvCreateIdempotent("", "--type", "thin", "vg0"); err == nil {
			t.Fatal("expected an unverifiable target to keep the error")
		}
		if calls := fake.Calls("lvm"); len(calls) != 1 {
			t.Errorf("recorded %d calls, want 1 (no verification query without a target)", len(calls))
		}
	})

	t.Run("other errors are preserved", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("lvm", 5, "  Insufficient free space")
		if _, err := commands.LvmLvCreateIdempotent("", "--devicesfile", "vg0", "--name", "lv1", "vg0"); err == nil {
			t.Error("expected error to be propagated")
		}
		if calls := fake.Calls("lvm"); len(calls) != 1 {
			t.Errorf("recorded %d calls, want 1 (no tag check for non-collisions)", len(calls))
		}
	})
}

func TestLvmLvRemoveIdempotent(t *testing.T) {
	// KSA-30 (issue #307): a "not found" lvremove is only idempotent
	// success once a fresh authoritative query confirms the LV is gone.

	t.Run("genuinely missing LV is suppressed after fresh query", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.AddSequence("lvm",
			fakeexec.Result{ExitCode: 5, Stdout: "  Failed to find logical volume \"vg0/lv1\""},
			fakeexec.Result{ExitCode: 5, Stdout: "  Failed to find logical volume \"vg0/lv1\""},
		)
		if _, err := commands.LvmLvRemoveIdempotent("--devicesfile", "vg0", "vg0/lv1"); err != nil {
			t.Fatalf("removal of a genuinely missing LV must be idempotent success, got %v", err)
		}
		calls := fake.Calls("lvm")
		if len(calls) != 2 {
			t.Fatalf("recorded %d calls, want lvremove followed by the fresh lvs query", len(calls))
		}
		if !containsSeq(calls[1], "lvs", "--devicesfile", "vg0") || !containsSeq(calls[1], "vg0/lv1") {
			t.Errorf("confirmation call = %v, want lvs of vg0/lv1", calls[1])
		}
	})

	t.Run("gone volume group confirms absence", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.AddSequence("lvm",
			fakeexec.Result{ExitCode: 5, Stdout: "  Failed to find volume group \"vg0\""},
			fakeexec.Result{ExitCode: 5, Stdout: "  Failed to find volume group \"vg0\""},
		)
		if _, err := commands.LvmLvRemoveIdempotent("--devicesfile", "vg0", "vg0/lv1"); err != nil {
			t.Fatalf("a volume whose VG is gone is gone too, got %v", err)
		}
	})

	t.Run("LV still present after a not-found error is a hard error", func(t *testing.T) {
		// The stale-name trust hole: lvremove claims "not found" while a
		// same-name LV answers the fresh query.
		fake := fakeexec.New(t)
		fake.AddSequence("lvm",
			fakeexec.Result{ExitCode: 5, Stdout: "  Failed to find logical volume \"vg0/lv1\""},
			fakeexec.Result{ExitCode: 0, Stdout: commands.ManagedTag},
		)
		_, err := commands.LvmLvRemoveIdempotent("--devicesfile", "vg0", "vg0/lv1")
		if err == nil {
			t.Fatal("a present LV must not be reported as removed")
		}
		if !strings.Contains(err.Error(), "still present") {
			t.Errorf("error %q does not name the contradiction", err)
		}
	})

	t.Run("transient confirmation failure is a hard error", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.AddSequence("lvm",
			fakeexec.Result{ExitCode: 5, Stdout: "  Failed to find logical volume \"vg0/lv1\""},
			fakeexec.Result{ExitCode: 5, Stdout: "  Cluster manager is not available"},
		)
		_, err := commands.LvmLvRemoveIdempotent("--devicesfile", "vg0", "vg0/lv1")
		if err == nil {
			t.Fatal("expected the unanswerable query to keep the error")
		}
		if !strings.Contains(err.Error(), "cannot confirm removal") {
			t.Errorf("error %q does not name the confirmation failure", err)
		}
	})

	t.Run("other errors are preserved without a confirmation query", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("lvm", 5, "  Logical volume vg0/lv1 is active.  Use lvchange to deactivate it first.")
		if _, err := commands.LvmLvRemoveIdempotent("--devicesfile", "vg0", "vg0/lv1"); err == nil {
			t.Error("expected error to be propagated")
		}
		if calls := fake.Calls("lvm"); len(calls) != 1 {
			t.Errorf("recorded %d calls, want 1 (no confirmation for non-absence errors)", len(calls))
		}
	})

	t.Run("successful removal passes through", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("lvm", 0, "")
		if _, err := commands.LvmLvRemoveIdempotent("--devicesfile", "vg0", "vg0/lv1"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls := fake.Calls("lvm"); len(calls) != 1 {
			t.Errorf("recorded %d calls, want 1", len(calls))
		}
	})
}

func TestLvmListLVs(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0,
		"pvc-aaa|thin_pool|-|3225411584|2026-11-22 09:00:00 +0000|kubusan.io/managed\n"+
			"thin-pvc-aaa|thin|pvc-aaa|3221225472|2026-11-22 09:00:01 +0000|kubusan.io/managed,kubusan.io/binding=ns/pvc-aaa\n"+
			"pvc-bbb|thick|-|1073741824|2026-11-22 09:02:03 +0000|-\n")

	lvs, err := commands.LvmListLVs("vg0")
	if err != nil {
		t.Fatalf("LvmListLVs: %v", err)
	}
	if len(lvs) != 3 {
		t.Fatalf("listed %d LVs, want 3: %+v", len(lvs), lvs)
	}

	pool := lvs[0]
	if !pool.IsThinPool() || pool.IsThin() || pool.Name != "pvc-aaa" || pool.SizeBytes != 3225411584 {
		t.Errorf("pool entry = %+v", pool)
	}
	if len(pool.Tags) != 1 || pool.Tags[0] != commands.ManagedTag {
		t.Errorf("pool tags = %v, want [%s]", pool.Tags, commands.ManagedTag)
	}
	if want := time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC); !pool.CreatedAt.Equal(want) {
		t.Errorf("pool created at %v, want %v", pool.CreatedAt, want)
	}

	thin := lvs[1]
	if !thin.IsThin() || thin.Pool != "pvc-aaa" {
		t.Errorf("thin entry = %+v", thin)
	}
	if len(thin.Tags) != 2 {
		t.Errorf("thin tags = %v, want managed + binding", thin.Tags)
	}

	thick := lvs[2]
	if thick.IsThin() || thick.IsThinPool() || len(thick.Tags) != 0 {
		t.Errorf("thick entry = %+v, want no pool and no tags", thick)
	}

	calls := fake.Calls("lvm")
	if len(calls) != 1 || !containsSeq(calls[0], "lvs", "--devicesfile", "vg0", "vg0") {
		t.Errorf("lvs call = %v", calls)
	}
}

func TestLvmListLVsUnparseableTimeIsZero(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "pvc-ccc|thick|-|1048576||\n")

	lvs, err := commands.LvmListLVs("vg0")
	if err != nil {
		t.Fatalf("LvmListLVs: %v", err)
	}
	if len(lvs) != 1 || !lvs[0].CreatedAt.IsZero() {
		t.Fatalf("want one LV with zero creation time, got %+v", lvs)
	}
}

func TestDmsetupIdempotentWrappers(t *testing.T) {
	fake := fakeexec.New(t)

	t.Run("create resource busy suppressed", func(t *testing.T) {
		fake.Add("dmsetup", 1, "  device mapper task run failed: Device or resource busy\n")
		if _, err := commands.DmsetupCreateIdempotent("dev"); err != nil {
			t.Errorf("expected resource busy to be suppressed, got %v", err)
		}
		if calls := fake.Calls("dmsetup"); len(calls) == 0 || calls[0][0] != "create" {
			t.Errorf("expected dmsetup create call, got %v", calls)
		}
	})

	t.Run("create other error preserved", func(t *testing.T) {
		fake.Add("dmsetup", 1, "  something else went wrong\n")
		if _, err := commands.DmsetupCreateIdempotent("dev"); err == nil {
			t.Error("expected error to be propagated")
		}
	})

	t.Run("suspend missing device suppressed", func(t *testing.T) {
		fake.Add("dmsetup", 1, "  No such device or address\n")
		if _, err := commands.DmsetupSuspendIdempotent("dev"); err != nil {
			t.Errorf("expected missing device to be suppressed, got %v", err)
		}
	})

	t.Run("remove missing device suppressed", func(t *testing.T) {
		fake.Add("dmsetup", 1, "  No such device or address\n")
		if _, err := commands.DmsetupRemoveIdempotent("dev"); err != nil {
			t.Errorf("expected missing device to be suppressed, got %v", err)
		}
	})
}

func TestNBDClientConnect(t *testing.T) {
	fake := fakeexec.New(t)

	t.Run("invalid URI rejected without exec", func(t *testing.T) {
		_, err := commands.NBDClientConnect("http://host/export")
		if err == nil {
			t.Fatal("expected BadRequest for non-nbd URI")
		}
		if !k8serror.IsBadRequest(err) {
			t.Errorf("expected k8s BadRequest, got %v (%T)", err, err)
		}
		if calls := fake.Calls("nbd-client"); len(calls) != 0 {
			t.Errorf("expected no nbd-client invocation, got %v", calls)
		}
	})

	t.Run("device parsed from output", func(t *testing.T) {
		fake.Add("nbd-client", 0, "Connected /dev/nbd7\n")
		device, err := commands.NBDClientConnect("nbd://server.example/export1")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if device != "nbd7" {
			t.Errorf("NBDClientConnect() = %q, want %q", device, "nbd7")
		}
		calls := fake.Calls("nbd-client")
		if len(calls) != 1 {
			t.Fatalf("recorded %d nbd-client calls, want 1", len(calls))
		}
		want := []string{"--identifier", "nbd://server.example/export1", "--connections", "8", "--name", "export1", "server.example"}
		if strings.Join(calls[0], " ") != strings.Join(want, " ") {
			t.Errorf("nbd-client args = %v, want %v", calls[0], want)
		}
	})

	t.Run("unparseable output is BadRequest", func(t *testing.T) {
		fake.Add("nbd-client", 0, "no connection info here\n")
		_, err := commands.NBDClientConnect("nbd://server.example/export1")
		if err == nil || !k8serror.IsBadRequest(err) {
			t.Errorf("expected BadRequest, got %v", err)
		}
	})

	t.Run("command failure propagated", func(t *testing.T) {
		fake.Add("nbd-client", 5, "connection refused\n")
		if _, err := commands.NBDClientConnect("nbd://server.example/export1"); err == nil {
			t.Error("expected error to be propagated")
		}
	})
}

// KUBUSAN_NBD_TLS=enabled (issue #374): the attach gains the embedded-
// proxy TLS options (docs/13-nbd-tls.md b, flag set measured from the
// pinned binary) and the backend identifier carries the TLS-indicating
// scheme; the timeout wrapper keeps its exact position.
func TestNBDClientConnectWithTLS(t *testing.T) {
	fake := fakeexec.New(t)
	t.Setenv(config.NbdTLSEnvVar, "enabled")

	fake.Add("nbd-client", 0, "Connected /dev/nbd7\n")
	device, err := commands.NBDClientConnect("nbd://10.42.0.7/export1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if device != "nbd7" {
		t.Errorf("NBDClientConnect() = %q, want %q", device, "nbd7")
	}
	calls := fake.Calls("nbd-client")
	if len(calls) != 1 {
		t.Fatalf("recorded %d nbd-client calls, want 1", len(calls))
	}
	want := []string{
		"--identifier", "nbdtls://10.42.0.7/export1",
		"--connections", "8",
		"--name", "export1",
		"-x",
		"-A", "/etc/kubusan/nbd-tls/client/ca.crt",
		"-F", "/etc/kubusan/nbd-tls/client/client.crt",
		"-K", "/etc/kubusan/nbd-tls/client/client.key",
		"-H", "nbd.kubusan.internal",
		"10.42.0.7",
	}
	if strings.Join(calls[0], " ") != strings.Join(want, " ") {
		t.Errorf("nbd-client args = %v, want %v", calls[0], want)
	}
}

// A TLS handshake failure (a foreign or revoked key, a plaintext-only
// listener, an expired cert) is a plain command failure: it must
// surface as an error to the attach flow — never a hang — with the
// nbd-client diagnostic preserved for the caller.  The timeout wrapper
// (open unknown 2: proxy-death/hang semantics) stays in place over the
// TLS connect exactly as over a plaintext one.
func TestNBDClientConnectTLSTransportFailure(t *testing.T) {
	fake := fakeexec.New(t)
	t.Setenv(config.NbdTLSEnvVar, "enabled")

	fake.AddWithStderr("nbd-client", 1, "",
		"Error making handshake to server: A TLS packet with unexpected length was received.\n")
	if _, err := commands.NBDClientConnect("nbd://10.42.0.7/export1"); err == nil {
		t.Fatal("TLS handshake failure must be reported as an error")
	}
	assertTimeoutWrapper(t, fake, "300", "nbd-client")
}

func TestNBDClientBackendAndDisconnect(t *testing.T) {
	fake := fakeexec.New(t)

	t.Run("backend read", func(t *testing.T) {
		fake.Add("cat", 0, "nbd://server.example/export1\n")
		backend, err := commands.NBDClientBackend("nbd7")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if backend != "nbd://server.example/export1" {
			t.Errorf("backend = %q, want trailing newline trimmed", backend)
		}
	})

	t.Run("disconnect when backend matches", func(t *testing.T) {
		fake.Add("cat", 0, "nbd://server.example/export1\n")
		fake.Add("nbd-client", 0, "")
		if err := commands.NBDClientDisconnect("nbd://server.example/export1", "nbd7"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		calls := fake.Calls("nbd-client")
		if len(calls) == 0 || !containsSeq(calls[len(calls)-1], "--disconnect", "/dev/nbd7") {
			t.Errorf("expected disconnect invocation, got %v", calls)
		}
	})

	t.Run("no disconnect when backend differs", func(t *testing.T) {
		fake.Add("cat", 0, "nbd://other/thing\n")
		fake.Add("nbd-client", 0, "")
		before := len(fake.Calls("nbd-client"))
		if err := commands.NBDClientDisconnect("nbd://server.example/export1", "nbd7"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(fake.Calls("nbd-client")) != before {
			t.Error("nbd-client must not be invoked when backend URI differs")
		}
	})

	t.Run("backend read error propagated", func(t *testing.T) {
		fake.Add("cat", 1, "cat: /sys/block/nbd9/backend: No such file or directory\n")
		fake.Add("nbd-client", 0, "")
		before := len(fake.Calls("nbd-client"))
		if err := commands.NBDClientDisconnect("nbd://server.example/export1", "nbd9"); err == nil {
			t.Error("expected backend read error to be propagated")
		}
		if len(fake.Calls("nbd-client")) != before {
			t.Error("nbd-client must not be invoked after backend read error")
		}
	})
}

// The TLS indicator on the backend identifier (issue #374): a device
// attached over TLS carries nbdtls://, one attached before the gate
// flip carries nbd://; both belong to the same nbd:// export URI, so
// disconnect must act on either spelling — and on neither when the
// host or export differs.
func TestNBDClientDisconnectBackendSchemes(t *testing.T) {
	for _, tc := range []struct {
		name       string
		backend    string
		wantAction bool
	}{
		{"plain device", "nbd://server.example/export1", true},
		{"tls device", "nbdtls://server.example/export1", true},
		{"different export", "nbdtls://server.example/export2", false},
		{"different host", "nbdtls://10.42.0.9/export1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := fakeexec.New(t)
			fake.Add("cat", 0, tc.backend+"\n")
			fake.Add("nbd-client", 0, "")
			if err := commands.NBDClientDisconnect("nbd://server.example/export1", "nbd7"); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			calls := fake.Calls("nbd-client")
			if got := len(calls) > 0; got != tc.wantAction {
				t.Errorf("disconnect invoked = %t, want %t (calls %v)", got, tc.wantAction, calls)
			}
		})
	}
}

// The lab3 incident (T2 matrix): with DM_DISABLE_UDEV=1, libdevmapper
// writes its udev warning to stderr on every lvm call.  These tests pin the
// guarantee that stderr diagnostics can never reach report parsers, while
// stderr text stays available for error matching on failed commands.
const udevWarning = "  Udev is running and DM_DISABLE_UDEV environment variable is set. " +
	"Bypassing udev, device-mapper library will manage device nodes in device directory.\n"

func TestLvmSizeIgnoresStderrNoise(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddWithStderr("lvm", 0, "  67108864 \n", udevWarning)

	size, err := commands.LvmSize("vg0", "lv1")
	if err != nil {
		t.Fatalf("LvmSize() unexpected error: %v", err)
	}
	if size != 67108864 {
		t.Errorf("LvmSize() = %d, want 67108864", size)
	}
}

func TestLvmSizeRejectsGarbageStdout(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddWithStderr("lvm", 0, "not a size\n", udevWarning)

	if _, err := commands.LvmSize("vg0", "lv1"); err == nil {
		t.Fatal("LvmSize() = nil error, want error for unparseable stdout")
	}
}

func TestLvmListLVsIgnoresStderrNoise(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddWithStderr("lvm", 0,
		"  lv1|thin|pool0|1073741824|2026-11-25 10:00:00 +0100|"+config.Domain+"/managed\n",
		udevWarning+"  Another chatty line\n")

	lvs, err := commands.LvmListLVs("vg0")
	if err != nil {
		t.Fatalf("LvmListLVs() unexpected error: %v", err)
	}
	if len(lvs) != 1 || lvs[0].Name != "lv1" || lvs[0].SizeBytes != 1073741824 {
		t.Fatalf("LvmListLVs() = %+v, want one lv1 row", lvs)
	}
}

func TestLvmErrorKeepsStderrText(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddWithStderr("lvm", 5, "",
		"  Failed to find logical volume \"vg0/lv1\"\n")

	_, err := commands.LvmSize("vg0", "lv1")
	if err == nil {
		t.Fatal("expected error for failing lvm command")
	}
	// The "ailed to find" idiom used up and down the codebase for
	// idempotency must keep matching, i.e. stderr stays in the error.
	if !strings.Contains(err.Error(), "ailed to find") {
		t.Errorf("error %q lost stderr text", err)
	}
}

// --- bounded host commands ----------------------------------------------

// assertTimeoutWrapper checks that exactly one fake coreutils `timeout`
// ran with the given seconds, guarding the real command: the fake nsenter
// strips its flags and execs what remains, so a recorded timeout call
// whose tail is the real command PROVES the wrapper sits INSIDE the
// nsenter invocation (where it can kill the real process on the host).
// An outside placement would show up as argv starting with nsenter's
// flags.
func assertTimeoutWrapper(t *testing.T, fake *fakeexec.Fake, wantSecs string, wantRealCmd string) {
	t.Helper()
	calls := fake.Calls("timeout")
	if len(calls) != 1 {
		t.Fatalf("recorded %d timeout calls, want 1: %v", len(calls), calls)
	}
	call := calls[0]
	if !containsSeq(call, "-s", "KILL", wantSecs) {
		t.Fatalf("timeout argv = %v, want -s KILL %s ...", call, wantSecs)
	}
	rest := call[3:]
	if len(rest) == 0 || filepath.Base(rest[0]) != wantRealCmd {
		t.Errorf("wrapped command = %v, want %s to be the real command right after the wrapper", rest, wantRealCmd)
	}
}

// assertTermTimeoutWrapper is the issue #354 sibling of
// assertTimeoutWrapper for the TERM-first escalation shape
// `-s TERM -k <grace> <secs>` that endangered lvm verbs must carry.
func assertTermTimeoutWrapper(t *testing.T, fake *fakeexec.Fake, wantSecs string, wantRealCmd string) {
	t.Helper()
	calls := fake.Calls("timeout")
	if len(calls) != 1 {
		t.Fatalf("recorded %d timeout calls, want 1: %v", len(calls), calls)
	}
	call := calls[0]
	if !containsSeq(call, "-s", "TERM", "-k", "60", wantSecs) {
		t.Fatalf("timeout argv = %v, want -s TERM -k 60 %s ...", call, wantSecs)
	}
	rest := call[5:]
	if len(rest) == 0 || filepath.Base(rest[0]) != wantRealCmd {
		t.Errorf("wrapped command = %v, want %s to be the real command right after the wrapper", rest, wantRealCmd)
	}
}

func TestRunOnHostDefaultTimeoutWrapperPosition(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "  67108864 \n")

	size, err := commands.LvmSize("vg0", "lv1")
	if err != nil {
		t.Fatalf("LvmSize() unexpected error: %v", err)
	}
	if size != 67108864 {
		t.Errorf("LvmSize() = %d, want 67108864 (passthrough wrapper must not touch stdout)", size)
	}
	assertTimeoutWrapper(t, fake, "300", "lvm")
	// The inner fake still sees its arguments untouched.
	if calls := fake.Calls("lvm"); len(calls) != 1 || !containsSeq(calls[0], "lvs") {
		t.Errorf("lvm calls = %v", calls)
	}
}

// Issue #350: vgchange --lock-start must carry its own takeover-sized
// host-side window (6 min = double the sanlock lease takeover documented
// by lvm2 as "may take a few seconds to 3 min").  The driver-wide default
// (300 s) proved too tight in the v0.21.0-rc1 lab: the wrapper kill landed
// while sanlock still waited out the dead owner's leases, and a killed
// vgchange restarts that wait from zero - the retry loop livelocked.  The
// window is deliberately independent of the driver-wide knob: lock-start
// keeps its documented floor even on hosts that tune commands down.
func TestLvmLockStartCarriesTakeoverWindow(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "  Global lock for VG vg0 started for node node-a (1)")

	if _, err := commands.LvmLockStart("vg0"); err != nil {
		t.Fatalf("LvmLockStart() unexpected error: %v", err)
	}
	// vgchange is an endangered verb (issue #354): TERM first, KILL only
	// after the grace - and still the takeover-sized 360 s primary bound.
	assertTermTimeoutWrapper(t, fake, "360", "lvm")
	// Still a lock-start of exactly that VG.
	calls := fake.Calls("lvm")
	if len(calls) != 1 || !containsSeq(calls[0], "--lock-start", "vg0") {
		t.Fatalf("lvm calls = %v", calls)
	}
}

// The takeover window is a floor for the takeover wait, not the generic
// knob's victim: a lowered KUBUSAN_HOST_CMD_TIMEOUT must not shrink it
// back below the documented 3 minutes.
func TestLvmLockStartWindowBeatsEnvKnob(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "1\n")
	t.Setenv(config.HostCmdTimeoutEnvVar, "42")

	if _, err := commands.LvmLockStart("vg0"); err != nil {
		t.Fatal(err)
	}
	assertTermTimeoutWrapper(t, fake, "360", "lvm")
}

func TestNBDClientDefaultTimeoutWrapperPosition(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("nbd-client", 0, "Connected /dev/nbd7\n")

	if _, err := commands.NBDClientConnect("nbd://server.example/export1"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// nbdClient joins only the host's --net namespace; the wrapper must
	// still sit inside the nsenter invocation, directly over nbd-client.
	assertTimeoutWrapper(t, fake, "300", "nbd-client")
}

func TestHostTimeoutOverridePrecedence(t *testing.T) {
	t.Run("explicit override beats the env knob", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("lvm", 0, "1\n")
		t.Setenv(config.HostCmdTimeoutEnvVar, "42")
		if _, err := commands.RunOnHostWithTimeout(7*time.Second, "lvm", "lvs", "vg0"); err != nil {
			t.Fatal(err)
		}
		assertTimeoutWrapper(t, fake, "7", "lvm")
	})

	t.Run("env knob applies without an override", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("lvm", 0, "1\n")
		t.Setenv(config.HostCmdTimeoutEnvVar, "42")
		if _, err := commands.RunOnHost("lvm", "lvs", "vg0"); err != nil {
			t.Fatal(err)
		}
		assertTimeoutWrapper(t, fake, "42", "lvm")
	})

	t.Run("negative override disables the wrapper", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("lvm", 0, "1\n")
		if _, err := commands.RunOnHostWithTimeout(-1, "lvm", "lvs", "vg0"); err != nil {
			t.Fatal(err)
		}
		if calls := fake.Calls("timeout"); len(calls) != 0 {
			t.Errorf("negative timeout must not wrap, got %v", calls)
		}
	})

	t.Run("env knob zero disables the wrapper", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("lvm", 0, "1\n")
		t.Setenv(config.HostCmdTimeoutEnvVar, "0")
		if _, err := commands.RunOnHost("lvm", "lvs", "vg0"); err != nil {
			t.Fatal(err)
		}
		if calls := fake.Calls("timeout"); len(calls) != 0 {
			t.Errorf("KUBUSAN_HOST_CMD_TIMEOUT=0 must disable the default wrapper, got %v", calls)
		}
	})
}

func TestContextVariantBoundedness(t *testing.T) {
	t.Run("no deadline: Context variants keep no default wrapper (dd, blkdiscard, umount)", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("lvm", 0, "1\n")
		if _, err := commands.RunOnHostContext(context.Background(), "lvm", "lvs", "vg0"); err != nil {
			t.Fatal(err)
		}
		if calls := fake.Calls("timeout"); len(calls) != 0 {
			t.Errorf("Context variants must not gain the default wrapper, got %v", calls)
		}
	})

	t.Run("caller deadline becomes a host-side wrapper", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("lvm", 0, "1\n")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := commands.RunOnHostContext(ctx, "lvm", "lvs", "vg0"); err != nil {
			t.Fatal(err)
		}
		calls := fake.Calls("timeout")
		if len(calls) != 1 {
			t.Fatalf("recorded %d timeout calls, want 1: %v", len(calls), calls)
		}
		secs, err := strconv.Atoi(calls[0][2])
		if err != nil {
			t.Fatalf("unparsable timeout duration in %v", calls[0])
		}
		// sized from the remaining deadline, minus the kill-order margin
		if secs < 8 || secs > 10 {
			t.Errorf("wrapper timeout = %d s, want ~10 s", secs)
		}
	})

	t.Run("NBD probe keeps exactly one caller-provided bound", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("dd", 0, "1+0 records in\n")
		reachable, err := commands.NBDClientReachable("nbd3")
		if err != nil || !reachable {
			t.Fatalf("NBDClientReachable() = %v, %v; want true, nil", reachable, err)
		}
		// No double-wrap: the probe's own 5 s bound survives alone.
		assertTimeoutWrapper(t, fake, "5", "dd")
	})
}

func TestTimeoutClassification(t *testing.T) {
	t.Run("wrapper expiry surfaces as ErrTimedOut", func(t *testing.T) {
		fake := fakeexec.New(t)
		// Replace the recording passthrough with an "expired" wrapper.
		fake.Add("timeout", 137, "")
		output, err := commands.RunOnHost("lvm", "lvs", "vg0")
		if err == nil {
			t.Fatal("expected an error when the wrapper kills the command")
		}
		if !errors.Is(err, commands.ErrTimedOut) {
			t.Errorf("errors.Is(%v, ErrTimedOut) = false, want true", err)
		}
		if output.ExitCode != 137 {
			t.Errorf("ExitCode = %d, want 137", output.ExitCode)
		}
		// The raw failure stays readable for logs.
		if !strings.Contains(err.Error(), "exit code 137") {
			t.Errorf("error %q lost the exit-code detail", err)
		}
	})

	t.Run("plain command failure is not a timeout", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("lvm", 5, "insufficient free space")
		_, err := commands.RunOnHost("lvm", "lvcreate", "-n", "x", "vg0")
		if err == nil {
			t.Fatal("expected the lvm failure to propagate")
		}
		if errors.Is(err, commands.ErrTimedOut) {
			t.Errorf("errors.Is(%v, ErrTimedOut) = true, want false for exit 5", err)
		}
	})

	t.Run("context cancel is not a timeout", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(100 * time.Millisecond)
			cancel()
		}()
		if _, err := commands.RunInContainerContext(ctx, "sleep", "5"); err == nil {
			t.Fatal("expected the canceled command to fail")
		} else if errors.Is(err, commands.ErrTimedOut) {
			t.Errorf("errors.Is(%v, ErrTimedOut) = true, want false for a plain cancel", err)
		}
	})

	t.Run("caller deadline expiry classifies even without a wrapper", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, err := commands.RunInContainerContext(ctx, "sleep", "5")
		if err == nil {
			t.Fatal("expected the expired command to fail")
		}
		if !errors.Is(err, commands.ErrTimedOut) {
			t.Errorf("errors.Is(%v, ErrTimedOut) = false, want true for an exceeded deadline", err)
		}
	})
}

// --- issue #354: kill strategy for endangered lvm verbs -----------------

// The wrapper-shape matrix: verbs that activate/create/remove/scan
// block devices (the classes that entered the circular migration dm/loop
// stack) must be bounded SIGTERM-first with a SIGKILL escalation grace;
// read-only reports keep the plain SIGKILL bound.
func TestEndangeredLvmVerbsGetTermFirstWrapper(t *testing.T) {
	t.Run("lvchange activation is TERM-first", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("lvm", 0, "")
		if _, err := commands.LvmLvLockStart("vg0", "lv1"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertTermTimeoutWrapper(t, fake, "300", "lvm")
	})

	t.Run("read-only reports keep the plain KILL bound", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("lvm", 0, "1\n")
		if _, err := commands.LvmSize("vg0", "lv1"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertTimeoutWrapper(t, fake, "300", "lvm")
	})

	t.Run("unbounded override stays unbounded for endangered verbs too", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("lvm", 0, "")
		if _, err := commands.RunOnHostWithTimeout(-1, "lvm", "lvremove", "vg0/lv1"); err != nil {
			t.Fatal(err)
		}
		if calls := fake.Calls("timeout"); len(calls) != 0 {
			t.Errorf("negative timeout must not wrap, got %v", calls)
		}
	})
}

// Classification and observation of the escalation: 124 (the primary
// TERM bound fired) is a plain timeout; 137 (SIGKILL after the grace)
// additionally marks the suspected-P_global wedge and reaches the
// observer - on an endangered verb only.
func TestLvmWedgeClassification(t *testing.T) {
	t.Run("TERM expiry on an endangered verb is a plain timeout", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("lvm", 0, "")
		fake.Add("timeout", 124, "")
		wedged := captureWedgeAlerts(t, func() error {
			_, err := commands.LvmLvLockStart("vg0", "lv1")
			return err
		})
		if wedged.err == nil {
			t.Fatal("expected the wrapper expiry to fail the command")
		}
		if !errors.Is(wedged.err, commands.ErrTimedOut) {
			t.Errorf("errors.Is(%v, ErrTimedOut) = false", wedged.err)
		}
		if errors.Is(wedged.err, commands.ErrSuspectedLvmWedge) {
			t.Errorf("a SIGTERM death must not look wedged: %v", wedged.err)
		}
		if len(wedged.alerts) != 0 {
			t.Errorf("no wedge alert expected for a SIGTERM death, got %v", wedged.alerts)
		}
	})

	t.Run("KILL escalation on an endangered verb marks the wedge and alerts", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("lvm", 0, "")
		fake.Add("timeout", 137, "")
		wedged := captureWedgeAlerts(t, func() error {
			_, err := commands.Lvm("lvchange", "--devicesfile", "test-vg1", "--activate", "ey", "test-vg1/pvc-1")
			return err
		})
		if wedged.err == nil {
			t.Fatal("expected the wrapper escalation to fail the command")
		}
		if !errors.Is(wedged.err, commands.ErrTimedOut) {
			t.Errorf("the wedge error must stay a timeout too: %v", wedged.err)
		}
		if !errors.Is(wedged.err, commands.ErrSuspectedLvmWedge) {
			t.Errorf("errors.Is(%v, ErrSuspectedLvmWedge) = false", wedged.err)
		}
		if len(wedged.alerts) != 1 {
			t.Fatalf("recorded %d wedge alerts, want 1", len(wedged.alerts))
		}
		alert := wedged.alerts[0]
		if !strings.Contains(alert.Command, "lvchange") || !strings.Contains(alert.Command, "--devicesfile test-vg1") {
			t.Errorf("alert command = %q, want the lvchange invocation", alert.Command)
		}
		if strings.Contains(alert.Command, "--config") {
			t.Errorf("the injected --config block must not pollute the alert: %q", alert.Command)
		}
		// The VG-carrying argv survives for the event bridge.
		found := false
		for i, a := range alert.Args {
			if a == "--devicesfile" && i+1 < len(alert.Args) && alert.Args[i+1] == "test-vg1" {
				found = true
			}
		}
		if !found {
			t.Errorf("alert args lost the --devicesfile scoping: %v", alert.Args)
		}
	})

	t.Run("KILL on a read-only verb is not a wedge", func(t *testing.T) {
		fake := fakeexec.New(t)
		fake.Add("lvm", 0, "")
		fake.Add("timeout", 137, "")
		wedged := captureWedgeAlerts(t, func() error {
			_, err := commands.LvmSize("vg0", "lv1")
			return err
		})
		if wedged.err == nil || !errors.Is(wedged.err, commands.ErrTimedOut) {
			t.Fatalf("expected a plain timeout, got %v", wedged.err)
		}
		if errors.Is(wedged.err, commands.ErrSuspectedLvmWedge) {
			t.Errorf("lvs is not an endangered verb: %v", wedged.err)
		}
		if len(wedged.alerts) != 0 {
			t.Errorf("no wedge alert expected for a non-endangered verb, got %v", wedged.alerts)
		}
	})
}

// wedgeCapture is the outcome of captureWedgeAlerts.
type wedgeCapture struct {
	err    error
	alerts []commands.LvmWedgeAlert
}

// captureWedgeAlerts runs fn with a wedge observer installed and returns
// its error plus every alert the observer saw.
func captureWedgeAlerts(t *testing.T, fn func() error) wedgeCapture {
	t.Helper()
	var alerts []commands.LvmWedgeAlert
	commands.SetLvmWedgeObserver(func(a commands.LvmWedgeAlert) { alerts = append(alerts, a) })
	defer commands.SetLvmWedgeObserver(nil)
	err := fn()
	return wedgeCapture{err: err, alerts: alerts}
}

// TestRealExecTimeoutKillsRealProcess exercises the timeout mechanism with
// the REAL coreutils timeout: a genuinely hanging command must die at
// its bound (not merely have its wrapper killed), return promptly with a
// structured timeout error, and leave no orphaned process behind.
func TestRealExecTimeoutKillsRealProcess(t *testing.T) {
	if _, err := exec.LookPath("timeout"); err != nil {
		t.Skipf("coreutils timeout not installed: %v", err)
	}
	// A distinctive sleep duration so the orphan check cannot match
	// unrelated sleeps.
	const marker = "91.31415"

	start := time.Now()
	output, err := commands.RunInContainerWithTimeout(time.Second, "bash", "-c", "exec sleep "+marker)
	if err == nil {
		t.Fatalf("expected a timeout kill, got output %+v", output)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("hung command returned only after %v, want ~1 s", elapsed)
	}
	if !errors.Is(err, commands.ErrTimedOut) {
		t.Errorf("errors.Is(%v, ErrTimedOut) = false, want true", err)
	}
	// The kill surfaces as a reflected SIGKILL death (coreutils timeout
	// re-raises the signal; ExitCode() == -1), as exit status 137, or as
	// plain 124 ("command timed out") depending on the coreutils version
	// and whether exec replaced the shell.  All three mean the wrapper
	// fired; the orphan check below proves the REAL process died.
	if code := output.ExitCode; code != -1 && code != 137 && code != 124 {
		t.Errorf("ExitCode = %d, want SIGKILL death (-1), 137 or 124", code)
	}

	pids, perr := exec.Command("pgrep", "-f", "sleep "+marker).CombinedOutput()
	if perr == nil || len(bytes.TrimSpace(pids)) > 0 {
		t.Errorf("the real process survived the wrapper kill (orphaned sleeps):\n%s", pids)
	}
}
