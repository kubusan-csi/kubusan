// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"gitlab.com/kubesan/kubesan/api/v1alpha1"
	"gitlab.com/kubesan/kubesan/internal/common/commands"
	"gitlab.com/kubesan/kubesan/internal/common/config"
	"gitlab.com/kubesan/kubesan/internal/testutil/fakeexec"
)

func oldTime() time.Time { return processStart.Add(-time.Hour) }
func newTime() time.Time { return processStart.Add(time.Hour) }

func oldLV(name, role, pool string, tags ...string) commands.LvmLvInfo {
	return commands.LvmLvInfo{
		Name:      name,
		Role:      role,
		Pool:      pool,
		SizeBytes: 3 << 30,
		CreatedAt: oldTime(),
		Tags:      tags,
	}
}

func TestDecideOrphanLv(t *testing.T) {
	managed := []string{commands.ManagedTag}

	tests := []struct {
		name string
		in   orphanInput
		want orphanAction
	}{
		{
			// The in-flight provisioning guard: the S2 retry creates its
			// LV while this process runs; it must never be reclaimed.
			name: "created after process start: keep (provisioning in flight)",
			in: orphanInput{Lv: commands.LvmLvInfo{
				Name: "thin-pvc-fresh", Role: "thin", Pool: "pvc-fresh",
				CreatedAt: newTime(), Tags: managed,
			}},
			want: orphanKeep,
		},
		{
			name: "unparseable creation time: keep (skip gracefully)",
			in: orphanInput{Lv: commands.LvmLvInfo{
				Name: "pvc-legacy", Role: "thick", CreatedAt: time.Time{}, Tags: managed,
			}},
			want: orphanKeep,
		},
		{
			name: "thin-pool metadata: keep (dies with its pool)",
			in:   orphanInput{Lv: oldLV("pvc-a_tmeta", "thin_pool_meta", "", managed...)},
			want: orphanKeep,
		},
		{
			// The S2 crash leftover: pool + thin LV, tagged, no CR.
			name: "old tagged pool without CR: reclaim",
			in:   orphanInput{Lv: oldLV("pvc-30429fac", "thin_pool", "", managed...)},
			want: orphanReclaim,
		},
		{
			name: "old tagged thin LV without CR: reclaim",
			in:   orphanInput{Lv: oldLV("thin-pvc-30429fac", "thin", "pvc-30429fac", managed...)},
			want: orphanReclaim,
		},
		{
			name: "old tagged linear LV without CR: reclaim",
			in:   orphanInput{Lv: oldLV("pvc-11111111", "thick", "", managed...)},
			want: orphanReclaim,
		},
		{
			name: "legacy binding tag counts as ownership proof: reclaim",
			in:   orphanInput{Lv: oldLV("pvc-22222222", "thick", "", config.Domain+"/binding=ns/pvc-2222")},
			want: orphanReclaim,
		},
		{
			name: "old LV whose Volume CR exists: keep",
			in: orphanInput{
				Lv:        oldLV("thin-pvc-aaaa", "thin", "pvc-aaaa", managed...),
				VolumeCRs: map[string]bool{"pvc-aaaa": true},
			},
			want: orphanKeep,
		},
		{
			name: "snapshot LV whose Snapshot CR exists: keep",
			in: orphanInput{
				Lv:          oldLV("thin-snapshot-bbbb", "thin", "pvc-cccc", managed...),
				SnapshotCRs: map[string]bool{"snapshot-bbbb": true},
			},
			want: orphanKeep,
		},
		{
			// Safety rule 5: orphan-looking snapshot inside a live pool.
			name: "snapshot LV, Snapshot CR gone, pool CR exists: keep",
			in: orphanInput{
				Lv:          oldLV("thin-snapshot-bbbb", "thin", "pvc-cccc", managed...),
				VolumeCRs:   map[string]bool{"pvc-cccc": true},
				SnapshotCRs: map[string]bool{},
			},
			want: orphanKeep,
		},
		{
			name: "snapshot LV, Snapshot CR and pool CR gone: reclaim",
			in: orphanInput{
				Lv: oldLV("thin-snapshot-bbbb", "thin", "pvc-cccc", managed...),
			},
			want: orphanReclaim,
		},
		{
			name: "transient clone snapshot LV: keep",
			in:   orphanInput{Lv: oldLV("thin-clone-pvc-dddd", "thin", "pvc-eeee", managed...)},
			want: orphanKeep,
		},
		{
			// Everything says orphan, but there is no proof KubeSAN made
			// it: pre-tag LV (or someone else's) must only be reported.
			name: "untagged old volume-named LV: report only",
			in:   orphanInput{Lv: oldLV("pvc-33333333", "thin_pool", "")},
			want: orphanReport,
		},
		{
			name: "foreign (non-volume) name: keep",
			in:   orphanInput{Lv: oldLV("lvol0", "thick", "", managed...)},
			want: orphanKeep,
		},
		{
			name: "odd thin LV name inside a pool: keep",
			in:   orphanInput{Lv: oldLV("weird-name", "thin", "pvc-ffff", managed...)},
			want: orphanKeep,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.in
			if in.ProcessStart.IsZero() {
				in.ProcessStart = processStart
			}
			if got := decideOrphanLv(in); got != tc.want {
				t.Errorf("decideOrphanLv(%s) = %v, want %v", in.Lv.Name, got, tc.want)
			}
		})
	}
}

func TestHasKubesanOwnershipTag(t *testing.T) {
	if !hasKubesanOwnershipTag([]string{"other", commands.ManagedTag}) {
		t.Error("managed tag must prove ownership")
	}
	if !hasKubesanOwnershipTag([]string{config.Domain + "/binding=ns/x"}) {
		t.Error("legacy binding tag must prove ownership")
	}
	if hasKubesanOwnershipTag([]string{"other", "kubesan.gitlab.io/something"}) {
		t.Error("unrelated tags must not prove ownership")
	}
	if hasKubesanOwnershipTag(nil) {
		t.Error("no tags must not prove ownership")
	}
}

// TestScanOrphanLvsReclaimsS2StyleLeak replays the live S2 crash fixture:
// the acknowledged-but-lost provisioning left its pool and thin LV behind
// while the provisioner's retry (a different UUID, with a Volume CR) became
// the real PV. The scan must remove exactly the leaked pair — thin LV
// first, then the now-empty pool — and leave everything else alone.
func TestScanOrphanLvsReclaimsS2StyleLeak(t *testing.T) {
	fake := fakeexec.New(t)
	old := oldTime().Format("2006-01-02 15:04:05 -0700")
	const (
		orphaned = "pvc-30429fac-9f77-480c-8b6d-3c3c5da072dc"
		retried  = "pvc-d8c26159-1d02-4f57-9f92-39cfb32cd7a0"
		legacy   = "pvc-40bd0015-7717-4f3b-9b40-9e1c1b0a1c2a"
		heldPool = "pvc-5a0b0000-1111-2222-3333-444444444444"
		heldSnap = "snapshot-6b0c0000-1111-2222-3333-444444444444"
	)
	m := commands.ManagedTag
	fake.Add("lvm", 0, strings.Join([]string{
		orphaned + "|thin_pool|-|3225411584|" + old + "|" + m,
		"thin-" + orphaned + "|thin|" + orphaned + "|3221225472|" + old + "|" + m,
		retried + "|thin_pool|-|3225411584|" + old + "|" + m,
		"thin-" + retried + "|thin|" + retried + "|3221225472|" + old + "|" + m,
		legacy + "|thick|-|1073741824|" + old + "|-",
		heldPool + "|thin_pool|-|3225411584|" + old + "|" + m,
		"thin-" + heldSnap + "|thin|" + heldPool + "|3221225472|" + old + "|" + m,
	}, "\n"))

	c := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(
			&v1alpha1.Volume{ObjectMeta: metav1.ObjectMeta{Name: retried, Namespace: config.Namespace}},
			&v1alpha1.Snapshot{ObjectMeta: metav1.ObjectMeta{Name: heldSnap, Namespace: config.Namespace}},
			&v1alpha1.ThinPoolLv{ObjectMeta: metav1.ObjectMeta{Name: retried, Namespace: config.Namespace}},
		).
		Build()
	rec := record.NewFakeRecorder(32)

	scanOrphanLvs(context.Background(), c, rec, "vg0",
		&v1alpha1.ThinPoolLv{ObjectMeta: metav1.ObjectMeta{Name: retried, Namespace: config.Namespace}})

	// Which LVs were lvremoved?
	var removed []string
	for _, call := range fake.Calls("lvm") {
		if len(call) > 0 && call[0] == "lvremove" {
			removed = append(removed, call[len(call)-1])
		}
	}
	wantRemoved := map[string]bool{"vg0/thin-" + orphaned: true, "vg0/" + orphaned: true}
	for _, r := range removed {
		if !wantRemoved[r] {
			t.Errorf("unexpected lvremove of %s; removed=%v", r, removed)
		}
		delete(wantRemoved, r)
	}
	for missing := range wantRemoved {
		t.Errorf("orphan %s was never reclaimed; removed=%v", missing, removed)
	}

	// Ordering: the thin LV must go before its pool.
	thinIdx, poolIdx := -1, -1
	for i, call := range fake.AllCalls() {
		switch {
		case strings.HasSuffix(call, "vg0/thin-"+orphaned) && strings.Contains(call, "lvremove"):
			thinIdx = i
		case strings.HasSuffix(call, "vg0/"+orphaned) && strings.Contains(call, "lvremove"):
			poolIdx = i
		}
	}
	if thinIdx < 0 || poolIdx < 0 || thinIdx > poolIdx {
		t.Errorf("expected thin LV removed before pool (thin=%d pool=%d) in:\n%s",
			thinIdx, poolIdx, strings.Join(fake.AllCalls(), "\n"))
	}

	// Events: two reclaims, one report-only for the untagged legacy LV,
	// nothing at all for the pool that still holds a live snapshot.
	drain := func() []string {
		var out []string
		for {
			select {
			case e := <-rec.Events:
				out = append(out, e)
			default:
				return out
			}
		}
	}
	events := drain()
	var reclaimed, reported int
	for _, e := range events {
		switch {
		case strings.Contains(e, "ReclaimedOrphanLv"):
			reclaimed++
			if strings.Contains(e, retried) || strings.Contains(e, heldPool) {
				t.Errorf("reclaimed the wrong LV: %s", e)
			}
		case strings.Contains(e, "FoundUnmanagedVolumeLv"):
			reported++
			if !strings.Contains(e, legacy) {
				t.Errorf("report-only event for unexpected LV: %s", e)
			}
		}
	}
	if reclaimed != 2 {
		t.Errorf("got %d reclaim events, want 2: %v", reclaimed, events)
	}
	if reported != 1 {
		t.Errorf("got %d report-only events, want 1: %v", reported, events)
	}
}

func TestMaybeScanOrphansThrottlesPerVg(t *testing.T) {
	old := orphanScanInterval
	orphanScanInterval = time.Hour
	t.Cleanup(func() {
		orphanScanInterval = old
		lastOrphanScan.Delete("vg-throttle")
	})

	fake := fakeexec.New(t)
	fake.Add("lvm", 0, "")
	c := crfake.NewClientBuilder().WithScheme(config.Scheme).Build()
	pool := &v1alpha1.ThinPoolLv{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: config.Namespace}}

	maybeScanOrphans(context.Background(), c, record.NewFakeRecorder(4), "vg-throttle", pool)
	maybeScanOrphans(context.Background(), c, record.NewFakeRecorder(4), "vg-throttle", pool)

	var lists int
	for _, call := range fake.Calls("lvm") {
		if len(call) > 0 && call[0] == "lvs" {
			lists++
		}
	}
	if lists != 1 {
		t.Errorf("lvs listing ran %d times within the interval, want 1", lists)
	}
}
