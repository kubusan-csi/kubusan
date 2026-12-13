// SPDX-License-Identifier: Apache-2.0

// The Linear clone/restore copy runs with dd
// conv=sparse, which skips zero blocks in the source.  Without zeroing
// the target first, the target LV keeps its previous tenant's bytes
// exactly where the source had zeros - inside the copied range, behind
// where the tail wipe starts.  These tests pin the wipe ordering and
// arguments of both Linear wipe call sites - the clone/restore pre-wipe
// (ddWork) and the Block tail pass (blkdiscardWork) - with fake host
// commands: the full-LV wipe must happen before the copy, blkdiscard is
// the fast path on both, and a device without discard support falls back
// to a ranged dd zero-fill on both.

package node

import (
	"context"
	"slices"
	"strings"
	"testing"

	"kubusan.io/kubusan/internal/testutil/fakeexec"
)

const (
	wipeTestSource = "/dev/vg1/clone-pvc-1"
	wipeTestTarget = "/dev/vg1/pvc-1"
)

// callIndex returns the position of the first call matching prefix in
// AllCalls, or -1.
func callIndex(calls []string, prefix string) int {
	for i, c := range calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

// Retry semantics: workers.Run re-invokes the whole work item after an
// error or a manager restart, and every case below is what one Run()
// invocation must leave in the exec log - a retried reconcile therefore
// re-zeros before re-copying.

func TestDDWorkWipesWholeTargetBeforeSparseCopy(t *testing.T) {
	// not t.Parallel: fakeexec mutates the process environment.
	fake := fakeexec.New(t)
	fake.Add("blkdiscard", 0, "")
	fake.Add("dd", 0, "")

	work := &ddWork{
		targetPathOnHost: wipeTestTarget,
		sourcePathOnHost: wipeTestSource,
		preWipeBytes:     4 << 30, // 4 GiB, a multiple of the 1M block size
	}
	if err := work.Run(context.Background()); err != nil {
		t.Fatalf("Run() failed: %v", err)
	}

	calls := fake.AllCalls()

	wipe := callIndex(calls, "blkdiscard ")
	copyIdx := callIndex(calls, "dd if="+wipeTestSource)
	if wipe < 0 {
		t.Fatalf("no blkdiscard call in %q", calls)
	}
	if copyIdx < 0 {
		t.Fatalf("no copy dd call in %q", calls)
	}
	if wipe > copyIdx {
		t.Fatalf("wipe (call %d) must precede the copy (call %d): %q", wipe, copyIdx, calls)
	}

	// The wipe covers the WHOLE device: no offset argument.
	if got := fake.Calls("blkdiscard"); len(got) != 1 ||
		!slices.Equal(got[0], []string{"--zeroout", wipeTestTarget}) {
		t.Errorf("blkdiscard call = %q, want one [--zeroout %s]", got, wipeTestTarget)
	}

	// The copy keeps its sparse fast path (zero reads after the wipe),
	// and it is the only dd invocation: blkdiscard handled the wipe.
	if got := fake.Calls("dd"); len(got) != 1 ||
		!slices.Equal(got[0], []string{
			"if=" + wipeTestSource, "of=" + wipeTestTarget,
			"bs=1M", "conv=fsync,nocreat,sparse",
		}) {
		t.Errorf("copy dd call = %q, want second call if=... bs=1M conv=fsync,nocreat,sparse", got)
	}
}

func TestDDWorkFallsBackToZeroFillWithoutDiscards(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddWithStderr("blkdiscard", 1, "",
		"blkdiscard: /dev/vg1/pvc-1: the device does not support discard")
	fake.Add("dd", 0, "")

	work := &ddWork{
		targetPathOnHost: wipeTestTarget,
		sourcePathOnHost: wipeTestSource,
		preWipeBytes:     8 << 20, // 8 MiB
	}
	if err := work.Run(context.Background()); err != nil {
		t.Fatalf("Run() failed despite the fallback: %v", err)
	}

	calls := fake.AllCalls()
	fallback := callIndex(calls, "dd if=/dev/zero")
	copyIdx := callIndex(calls, "dd if="+wipeTestSource)
	if fallback < 0 {
		t.Fatalf("no zero-fill fallback dd call in %q", calls)
	}
	if copyIdx < 0 {
		t.Fatalf("no copy dd call after the fallback in %q", calls)
	}
	if fallback > copyIdx {
		t.Fatalf("zero-fill (call %d) must precede the copy (call %d): %q", fallback, copyIdx, calls)
	}

	// count*bs must fill the LV exactly.
	want := "dd if=/dev/zero of=" + wipeTestTarget + " bs=1048576 count=8 conv=fsync"
	if calls[fallback] != want {
		t.Errorf("zero-fill call =\n  %q\nwant\n  %q", calls[fallback], want)
	}
}

// A smaller VG extent size can make the LV size not divide by the 1M
// block size; the fill then uses 512-byte blocks so count stays exact
// (writing past the end of the device would fail the wipe).
func TestDDWorkZeroFillKeepsCountExactForSmallBlocks(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddWithStderr("blkdiscard", 1, "", "not supported")
	fake.Add("dd", 0, "")

	work := &ddWork{
		targetPathOnHost: wipeTestTarget,
		sourcePathOnHost: wipeTestSource,
		preWipeBytes:     (1 << 20) + 512, // 1 MiB + one 512-byte sector
	}
	if err := work.Run(context.Background()); err != nil {
		t.Fatalf("Run() failed: %v", err)
	}

	want := "dd if=/dev/zero of=" + wipeTestTarget + " bs=512 count=2049 conv=fsync"
	if got := callIndex(fake.AllCalls(), want); got < 0 {
		t.Errorf("no call %q in %q", want, fake.AllCalls())
	}
}

// The tail pass (blkdiscardWork) must deliver exactly the same
// sanitization guarantee as the pre-wipe above, on the same devices:
// blkdiscard --zeroout fast path with the historical argv, and the dd
// zero-fill fallback for devices without discard support (issue #327 -
// the tail pass used to fail outright there).  The range is
// [offset, size): bytes below the safe-offset counter were already
// exposed to the user and must never be touched, so the fallback must
// carry the offset into dd as `seek` and stop exactly at the end of the
// device.

func TestBlkdiscardWorkZeroesTailWithBlkdiscardOnly(t *testing.T) {
	// not t.Parallel: fakeexec mutates the process environment.
	fake := fakeexec.New(t)
	fake.Add("blkdiscard", 0, "")
	fake.Add("dd", 0, "")

	work := &blkdiscardWork{
		device: wipeTestTarget,
		offset: 4 << 20, // 4 MiB safe-offset: everything below stays untouched
		size:   10 << 20,
	}
	if err := work.Run(context.Background()); err != nil {
		t.Fatalf("Run() failed: %v", err)
	}

	// Historical happy-path argv: --zeroout, --offset, device; no
	// --length, so the zero range runs to the end of the device.
	if got := fake.Calls("blkdiscard"); len(got) != 1 ||
		!slices.Equal(got[0], []string{"--zeroout", "--offset", "4194304", wipeTestTarget}) {
		t.Errorf("blkdiscard call = %q, want one [--zeroout --offset 4194304 %s]", got, wipeTestTarget)
	}
	// blkdiscard succeeded, so no dd zero-fill may run.
	if got := fake.Calls("dd"); len(got) != 0 {
		t.Errorf("dd calls = %q, want none when blkdiscard succeeds", got)
	}
}

// A tail pass at offset 0 (fresh empty volume, nothing exposed yet)
// drops the historically passed redundant --offset 0: blkdiscard starts
// at byte 0 by default, so the zeroed range is identical.
func TestBlkdiscardWorkAtOffsetZeroDropsRedundantOffset(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("blkdiscard", 0, "")
	fake.Add("dd", 0, "")

	work := &blkdiscardWork{
		device: wipeTestTarget,
		offset: 0,
		size:   2 << 20,
	}
	if err := work.Run(context.Background()); err != nil {
		t.Fatalf("Run() failed: %v", err)
	}

	if got := fake.Calls("blkdiscard"); len(got) != 1 ||
		!slices.Equal(got[0], []string{"--zeroout", wipeTestTarget}) {
		t.Errorf("blkdiscard call = %q, want one [--zeroout %s]", got, wipeTestTarget)
	}
	if got := fake.Calls("dd"); len(got) != 0 {
		t.Errorf("dd calls = %q, want none when blkdiscard succeeds", got)
	}
}

func TestBlkdiscardWorkFallsBackToRangedZeroFill(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddWithStderr("blkdiscard", 1, "", "not supported")
	fake.Add("dd", 0, "")

	work := &blkdiscardWork{
		device: wipeTestTarget,
		offset: 4 << 20,  // 4 MiB already exposed, never touched again
		size:   10 << 20, // 10 MiB device
	}
	if err := work.Run(context.Background()); err != nil {
		t.Fatalf("Run() failed despite the fallback: %v", err)
	}

	// blkdiscard was still tried first, with the fast-path argv.
	if got := fake.Calls("blkdiscard"); len(got) != 1 ||
		!slices.Equal(got[0], []string{"--zeroout", "--offset", "4194304", wipeTestTarget}) {
		t.Errorf("blkdiscard call = %q, want one [--zeroout --offset 4194304 %s]", got, wipeTestTarget)
	}

	// The fallback covers exactly [offset, size): seek skips the
	// 4 already-exposed 1 MiB blocks, count writes the remaining 6.
	calls := fake.AllCalls()
	want := "dd if=/dev/zero of=" + wipeTestTarget + " bs=1048576 seek=4 count=6 conv=fsync"
	if callIndex(calls, want) < 0 {
		t.Errorf("no call %q in %q", want, calls)
	}
}

// Same small-extent fallback as the pre-wipe: when offset or length does
// not divide by 1M, the fill uses 512-byte blocks so seek, count and the
// range end stay exact.
func TestBlkdiscardWorkZeroFillKeepsCountExactForSmallBlocks(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddWithStderr("blkdiscard", 1, "", "not supported")
	fake.Add("dd", 0, "")

	work := &blkdiscardWork{
		device: wipeTestTarget,
		offset: 4 << 20,
		size:   (4 << 20) + 3*512,
	}
	if err := work.Run(context.Background()); err != nil {
		t.Fatalf("Run() failed: %v", err)
	}

	want := "dd if=/dev/zero of=" + wipeTestTarget + " bs=512 seek=8192 count=3 conv=fsync"
	if got := callIndex(fake.AllCalls(), want); got < 0 {
		t.Errorf("no call %q in %q", want, fake.AllCalls())
	}
}

// Idempotency under retry: workers.Run re-invokes the whole work item
// after an error or a manager restart, so every pass attempts blkdiscard
// again and re-zeroes the very same range - a retried wipe never shifts,
// shrinks or skips it.
func TestBlkdiscardWorkRetryReZeroesSameRange(t *testing.T) {
	fake := fakeexec.New(t)
	fake.AddWithStderr("blkdiscard", 1, "", "not supported")
	fake.Add("dd", 0, "")

	work := &blkdiscardWork{
		device: wipeTestTarget,
		offset: 4 << 20,
		size:   10 << 20,
	}
	for i := 1; i <= 2; i++ {
		if err := work.Run(context.Background()); err != nil {
			t.Fatalf("Run() pass %d failed despite the fallback: %v", i, err)
		}
	}

	if got := fake.Calls("blkdiscard"); len(got) != 2 {
		t.Errorf("blkdiscard calls = %d, want one attempt per Run()", len(got))
	}
	wantArgs := []string{"if=/dev/zero", "of=" + wipeTestTarget,
		"bs=1048576", "seek=4", "count=6", "conv=fsync"}
	got := fake.Calls("dd")
	if len(got) != 2 || !slices.Equal(got[0], wantArgs) || !slices.Equal(got[1], wantArgs) {
		t.Errorf("dd calls = %q, want two identical %q", got, wantArgs)
	}
}

// Thin targets are unprovisioned thin LVs that read back zeros, so they
// must NOT be wiped: preWipeBytes == 0 keeps the single sparse copy.
func TestDDWorkWithoutPreWipeOnlyCopies(t *testing.T) {
	fake := fakeexec.New(t)
	fake.Add("blkdiscard", 0, "")
	fake.Add("dd", 0, "")

	work := &ddWork{
		targetPathOnHost: wipeTestTarget,
		sourcePathOnHost: wipeTestSource,
	}
	if err := work.Run(context.Background()); err != nil {
		t.Fatalf("Run() failed: %v", err)
	}

	if got := fake.Calls("blkdiscard"); len(got) != 0 {
		t.Errorf("unexpected blkdiscard calls: %q", got)
	}
	if got := fake.Calls("dd"); len(got) != 1 {
		t.Errorf("dd calls = %q, want only the sparse copy", got)
	}
}
