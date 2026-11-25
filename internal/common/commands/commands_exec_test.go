// SPDX-License-Identifier: Apache-2.0

package commands_test

import (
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

func containsSeq(haystack []string, needle ...string) bool {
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

func TestLvmLvHasTag(t *testing.T) {
	fake := fakeexec.New(t)

	fake.Add("lvm", 0, "  1 image listed.\n")
	got, err := commands.LvmLvHasTag("vg0", "lv1", "my-tag")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !got {
		t.Error("LvmLvHasTag() = false, want true when lvs produces output")
	}

	fake.Add("lvm", 0, "")
	got, err = commands.LvmLvHasTag("vg0", "lv1", "my-tag")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got {
		t.Error("LvmLvHasTag() = true, want false when lvs produces no output")
	}

	fake.Add("lvm", 1, "SomeError: device missing")
	if _, err := commands.LvmLvHasTag("vg0", "lv1", "my-tag"); err == nil {
		t.Error("LvmLvHasTag() = nil error, want error when lvm fails")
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
	fake := fakeexec.New(t)

	t.Run("success with binding tag", func(t *testing.T) {
		fake.Add("lvm", 0, "")
		if _, err := commands.LvmLvCreateIdempotent("ns/pvc-1", "-n", "lv1", "vg0"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		calls := fake.Calls("lvm")
		if len(calls) != 1 {
			t.Fatalf("recorded %d calls, want 1", len(calls))
		}
		wantTag := config.Domain + "/binding=ns/pvc-1"
		if !containsSeq(calls[0], "lvcreate", "--addtag", commands.ManagedTag, "--addtag", wantTag, "-n", "lv1") {
			t.Errorf("call = %v, want lvcreate with managed tag %q and binding tag %q", calls[0], commands.ManagedTag, wantTag)
		}
	})

	t.Run("managed tag is stamped even without a binding", func(t *testing.T) {
		fake.Add("lvm", 0, "")
		if _, err := commands.LvmLvCreateIdempotent("", "-n", "lv1", "vg0"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		calls := fake.Calls("lvm")
		if len(calls) != 2 {
			t.Fatalf("recorded %d calls, want 2", len(calls))
		}
		if !containsSeq(calls[1], "lvcreate", "--addtag", commands.ManagedTag, "-n", "lv1") {
			t.Errorf("call = %v, want lvcreate stamped with %q", calls[1], commands.ManagedTag)
		}
	})

	t.Run("already exists is suppressed", func(t *testing.T) {
		fake.Add("lvm", 1, "  Can't create logical volume lv1 in volume group vg0: Volume already exists.\n")
		if _, err := commands.LvmLvCreateIdempotent("", "-n", "lv1", "vg0"); err != nil {
			t.Errorf("expected \"already exists\" error to be suppressed, got %v", err)
		}
	})

	t.Run("other errors are preserved", func(t *testing.T) {
		fake.Add("lvm", 5, "  Insufficient free space\n")
		if _, err := commands.LvmLvCreateIdempotent("", "-n", "lv1", "vg0"); err == nil {
			t.Error("expected error to be propagated")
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

// The lab3 incident (T2 matrix F-3): with DM_DISABLE_UDEV=1, libdevmapper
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

func TestLvmLvHasTagIgnoresStderrNoise(t *testing.T) {
	fake := fakeexec.New(t)
	// No report rows on stdout; stderr warning must not count as output.
	fake.AddWithStderr("lvm", 0, "", udevWarning)

	got, err := commands.LvmLvHasTag("vg0", "lv1", "my-tag")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got {
		t.Error("LvmLvHasTag() = true, want false when only stderr has bytes")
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
