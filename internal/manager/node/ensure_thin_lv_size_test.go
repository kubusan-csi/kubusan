// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"strings"
	"testing"

	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

// ensureThinLvSize is the NF-11 reality-sync hook that runs before the
// dm linear tables are (re)loaded for a locally activated thin volume:
// the backing LV must be at least as large as the recorded/spec size,
// otherwise dmsetup resume fails with EINVAL and wedges consumer I/O.
// The tests drive it directly with a faked `lvm` command because the
// full attach flow additionally needs /dev/mapper visibility of the real
// host (see the note in node_controllers_test.go).

const gib = int64(1 << 30)

func TestEnsureThinLvSize(t *testing.T) {
	tests := []struct {
		name          string
		recordedBytes int64
		specBytes     int64
		// responses of the fake `lvm`, in call order
		seq []fakeexec.Result
		// expectations
		wantSize   int64
		wantErr    bool
		wantExtend bool
	}{
		{
			name:          "reality matches the record",
			recordedBytes: 2 * gib,
			specBytes:     2 * gib,
			seq:           []fakeexec.Result{{ExitCode: 0, Stdout: "2147483648"}},
			wantSize:      2 * gib,
		},
		{
			name:          "wedged expansion is grown to the recorded size",
			recordedBytes: 3 * gib, // status lied high
			specBytes:     3 * gib,
			seq: []fakeexec.Result{
				{ExitCode: 0, Stdout: "2147483648"}, // lvs: reality is still 2 GiB
				{ExitCode: 0, Stdout: ""},           // lvextend succeeds
				{ExitCode: 0, Stdout: "3221225472"}, // lvs: reality caught up
			},
			wantSize:   3 * gib,
			wantExtend: true,
		},
		{
			name:          "spec grows ahead of both record and reality",
			recordedBytes: 2 * gib,
			specBytes:     3 * gib,
			seq: []fakeexec.Result{
				{ExitCode: 0, Stdout: "2147483648"},
				{ExitCode: 0, Stdout: ""},
				{ExitCode: 0, Stdout: "3221225472"},
			},
			wantSize:   3 * gib,
			wantExtend: true,
		},
		{
			name:          "bigger reality is kept, never shrunk",
			recordedBytes: 2 * gib,
			specBytes:     2 * gib,
			seq:           []fakeexec.Result{{ExitCode: 0, Stdout: "4294967296"}},
			wantSize:      2 * gib,
		},
		{
			name:          "extend failure propagates",
			recordedBytes: 3 * gib,
			specBytes:     3 * gib,
			seq: []fakeexec.Result{
				{ExitCode: 0, Stdout: "2147483648"},
				{ExitCode: 1, Stdout: "Insufficient enough free extents"},
			},
			wantErr: true,
		},
		{
			name:          "extend that does not reach the demanded size errors",
			recordedBytes: 3 * gib,
			specBytes:     3 * gib,
			seq: []fakeexec.Result{
				{ExitCode: 0, Stdout: "2147483648"},
				{ExitCode: 0, Stdout: ""},
				{ExitCode: 0, Stdout: "2147483648"}, // still 2 GiB
			},
			wantErr: true,
		},
		{
			name:          "unreadable LV errors instead of guessing",
			recordedBytes: 3 * gib,
			specBytes:     3 * gib,
			seq:           []fakeexec.Result{{ExitCode: 1, Stdout: "Failed to find logical volume vg0/thin-pvc-1"}},
			wantErr:       true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := fakeexec.New(t)
			fake.AddSequence("lvm", tc.seq...)

			got, err := ensureThinLvSize(context.Background(), "vg0", "thin-pvc-1", tc.recordedBytes, tc.specBytes)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got size %d", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.wantSize {
				t.Errorf("table size = %d, want %d", got, tc.wantSize)
			}

			calls := joinLvmCalls(fake)
			hasExtend := strings.Contains(calls, "lvextend ")
			if hasExtend != tc.wantExtend {
				t.Errorf("lvextend invoked = %v, want %v; calls:\n%s", hasExtend, tc.wantExtend, calls)
			}
			if tc.wantExtend {
				want := "lvextend --devicesfile vg0 --size 3221225472b vg0/thin-pvc-1"
				if !strings.Contains(calls, want) {
					t.Errorf("missing extend invocation %q in:\n%s", want, calls)
				}
			}
		})
	}
}

// joinLvmCalls flattens the recorded argument lists of the fake lvm.
func joinLvmCalls(fake *fakeexec.Fake) string {
	var sb strings.Builder
	for _, args := range fake.Calls("lvm") {
		sb.WriteString(strings.Join(stripLockdConfig(args), " "))
		sb.WriteString("\n")
	}
	return sb.String()
}
