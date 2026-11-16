// SPDX-License-Identifier: Apache-2.0

package commands_test

import (
	"strings"
	"testing"

	"gitlab.com/kubesan/kubesan/internal/common/commands"
	"gitlab.com/kubesan/kubesan/internal/common/config"
	"gitlab.com/kubesan/kubesan/internal/testutil/fakeexec"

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

	fake.Add("lvm", 0, "misc,kubesan/pop=7,kubesan/pop=3,kubesan/pop=abc\n")
	got, err := commands.LvmLvGetCounter("vg0", "lv1", "kubesan/pop")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != 7 {
		t.Errorf("LvmLvGetCounter() = %d, want 7 (maximum of valid values)", got)
	}

	// No matching tags means counter 0.
	fake.Add("lvm", 0, "nothing,here\n")
	got, err = commands.LvmLvGetCounter("vg0", "lv1", "kubesan/pop")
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
		if !containsSeq(calls[0], "lvcreate", "--addtag", wantTag, "-n", "lv1") {
			t.Errorf("call = %v, want lvcreate with binding tag %q", calls[0], wantTag)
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
