// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

// Node-side quiesce watchdog (issue #97).  The host-facing side effects
// (mount discovery, FIFREEZE/FITHAW) are injected through freezeOps,
// mirroring how the node tests fake external commands with fakeexec:
// the decision flow under test is the production one.

var freezeTestMount = volumeMount{
	Path:       "/var/lib/kubelet/plugins/kubernetes.io/csi/pv/pvc-q/globalmount",
	MajorMinor: "253:7",
}

type freezeSpy struct {
	freezes []volumeMount
	thaws   []volumeMount
	mount   *volumeMount
	mountsC int
	// mountErr/freezeErr/thawErr are returned once by the respective
	// op until reset.
	mountErr  error
	freezeErr error
	thawErr   error
	// thawNoop models the EINVAL-on-unfrozen superblock (translated by
	// the production thaw into "success, but nothing was frozen"):
	// thaw reports done-without-having-thawed, and the KubusanThawed
	// event must stay silent.
	thawNoop bool
}

func (s *freezeSpy) ops() freezeOps {
	return freezeOps{
		mounts: func(*v1alpha1.Volume) (*volumeMount, error) {
			s.mountsC++
			return s.mount, s.mountErr
		},
		freeze: func(m volumeMount) error {
			s.freezes = append(s.freezes, m)
			err := s.freezeErr
			s.freezeErr = nil
			if err == nil {
				s.mount = nil // frozen state is now the reported reality
			}
			return err
		},
		thaw: func(m volumeMount) (bool, error) {
			s.thaws = append(s.thaws, m)
			err := s.thawErr
			s.thawErr = nil
			if err != nil {
				return false, err
			}
			s.mount = nil
			if s.thawNoop {
				return false, nil
			}
			return true, nil
		},
	}
}

// liveHostSpy models a REAL host: the volume's file system stays
// mounted across the freeze (frozen file systems are perfectly
// mountable), so mount discovery keeps finding it - exactly what
// findHostVolumeMount does - while the frozen flag tracks the ioctls.
type liveHostSpy struct {
	freezes   int
	thaws     int
	frozen    bool
	thawFails bool
}

func (s *liveHostSpy) ops() freezeOps {
	return freezeOps{
		mounts: func(*v1alpha1.Volume) (*volumeMount, error) { return &freezeTestMount, nil },
		freeze: func(volumeMount) error {
			s.freezes++
			s.frozen = true
			return nil
		},
		thaw: func(volumeMount) (bool, error) {
			s.thaws++
			if s.thawFails {
				return false, errors.New("frozen: Device or resource busy")
			}
			s.frozen = false
			return true, nil
		},
	}
}

// freezeClock pins freezeNow; returns the base time and a mover.
func freezeClock(t *testing.T) (time.Time, func(time.Duration)) {
	t.Helper()
	base := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	old := freezeNow
	freezeNow = func() time.Time { return base }
	oldGrace, oldRetry := freezeWatchdogGrace, freezeRetry
	freezeWatchdogGrace = 2 * time.Second
	freezeRetry = 5 * time.Second
	t.Cleanup(func() {
		freezeNow = old
		freezeWatchdogGrace, freezeRetry = oldGrace, oldRetry
		resetFreezeWatchdogState()
	})
	resetFreezeWatchdogState()
	return base, func(d time.Duration) { base = base.Add(d) }
}

func quiesceVolume(name string, mutate func(*v1alpha1.Volume)) *v1alpha1.Volume {
	v := &v1alpha1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace},
		Spec: v1alpha1.VolumeSpec{
			VgName:        "vg0",
			Mode:          v1alpha1.VolumeModeThin,
			Type:          v1alpha1.VolumeType{Filesystem: &v1alpha1.VolumeTypeFilesystem{FsType: "ext4"}},
			Contents:      v1alpha1.VolumeContents{ContentsType: v1alpha1.VolumeContentsTypeEmpty},
			AccessModes:   []v1alpha1.VolumeAccessMode{v1alpha1.VolumeAccessModeSingleNodeSingleWriter},
			SizeBytes:     100 << 20,
			AttachToNodes: []string{config.LocalNodeName},
		},
		Status: v1alpha1.VolumeStatus{
			SizeBytes:       100 << 20,
			Path:            "/dev/mapper/kubusan-upper-" + name,
			AttachedToNodes: []string{config.LocalNodeName},
		},
	}
	meta.SetStatusCondition(&v.Status.Conditions, metav1.Condition{
		Type: v1alpha1.VolumeConditionAvailable, Status: metav1.ConditionTrue, Reason: "Test",
	})
	if mutate != nil {
		mutate(v)
	}
	return v
}

func quiesceRequest(snapName string, deadline metav1.Time, nodes ...v1alpha1.VolumeFreezeNode) *v1alpha1.VolumeFreeze {
	if len(nodes) == 0 {
		nodes = []v1alpha1.VolumeFreezeNode{{Node: config.LocalNodeName}}
	}
	return &v1alpha1.VolumeFreeze{
		RequestedBy: snapName,
		RequestedAt: metav1.NewTime(deadline.Time.Add(-30 * time.Second)),
		Deadline:    deadline,
		Nodes:       nodes,
	}
}

func freezeFake(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	return crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.Volume{}).
		Build()
}

func getVol(t *testing.T, c client.Client, name string) *v1alpha1.Volume {
	t.Helper()
	v := &v1alpha1.Volume{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: name, Namespace: config.Namespace}, v); err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	return v
}

// Happy path: a live request listing this node freezes the discovered
// mount, stamps the confirmation, and arms the auto-thaw watchdog.  A
// steady-state re-run does nothing (the freeze stays held, no extra
// ioctls, no re-confirmation).
func TestQuiesceNodeFreezesAndConfirms(t *testing.T) {
	base, advance := freezeClock(t)
	volume := quiesceVolume("vol-qf", func(v *v1alpha1.Volume) {
		v.Status.Freeze = quiesceRequest("snap-qf1", metav1.NewTime(base.Add(30*time.Second)))
	})
	c := freezeFake(t, volume)
	spy := &freezeSpy{mount: &freezeTestMount}
	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme}

	wake := r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qf"), spy.ops(), true)
	if len(spy.freezes) != 1 || spy.freezes[0] != freezeTestMount {
		t.Fatalf("freeze calls = %+v, want the one discovered mount", spy.freezes)
	}
	if wake < 30*time.Second || wake > 32*time.Second {
		t.Errorf("watchdog wake = %v, want ~deadline+grace", wake)
	}
	entry := getVol(t, c, "vol-qf").Status.Freeze.FindNode(config.LocalNodeName)
	if entry == nil || entry.FrozenAt == nil || entry.Error != "" {
		t.Errorf("confirmation not recorded: %+v", entry)
	}

	// Steady state: nothing pending, nothing frozen again.
	wake2 := r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qf"), spy.ops(), true)
	if len(spy.freezes) != 1 || len(spy.thaws) != 0 {
		t.Errorf("steady state touched the host: freezes=%d thaws=%d", len(spy.freezes), len(spy.thaws))
	}
	if wake2 <= 0 {
		t.Errorf("watchdog should still be armed, got %v", wake2)
	}
	_ = advance
}

// A node that the volume is attached to but does not actually have it
// mounted (staged-never-published, or torn down already): honestly
// confirm without freezing.
func TestQuiesceNodeConfirmsWithoutMount(t *testing.T) {
	base, _ := freezeClock(t)
	volume := quiesceVolume("vol-qnm", func(v *v1alpha1.Volume) {
		v.Status.Freeze = quiesceRequest("snap-qnm1", metav1.NewTime(base.Add(30*time.Second)))
	})
	c := freezeFake(t, volume)
	spy := &freezeSpy{mount: nil}
	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme}

	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qnm"), spy.ops(), true)
	if len(spy.freezes) != 0 {
		t.Errorf("no mount here means no freeze, got %+v", spy.freezes)
	}
	entry := getVol(t, c, "vol-qnm").Status.Freeze.FindNode(config.LocalNodeName)
	if entry == nil || entry.FrozenAt == nil {
		t.Errorf("missing mount must still be confirmed: %+v", entry)
	}
}

// A failing fsfreeze is reported to the controller via the node entry
// (which aborts the create) instead of being retried forever here.
func TestQuiesceNodeReportsFreezeFailure(t *testing.T) {
	base, _ := freezeClock(t)
	volume := quiesceVolume("vol-qerr", func(v *v1alpha1.Volume) {
		v.Status.Freeze = quiesceRequest("snap-qerr1", metav1.NewTime(base.Add(30*time.Second)))
	})
	c := freezeFake(t, volume)
	spy := &freezeSpy{mount: &freezeTestMount, freezeErr: errors.New("Device or resource busy")}
	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme}

	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qerr"), spy.ops(), true)
	entry := getVol(t, c, "vol-qerr").Status.Freeze.FindNode(config.LocalNodeName)
	if entry == nil || entry.FrozenAt != nil || !strings.Contains(entry.Error, "busy") {
		t.Errorf("freeze failure not reported: %+v", entry)
	}
	// The error keeps the node out of the way: the next pass neither
	// freezes nor confirms.
	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qerr"), spy.ops(), true)
	if len(spy.freezes) != 1 {
		t.Errorf("failed node must not retry-freeze: %+v", spy.freezes)
	}
}

// The watchdog core: a confirmed freeze whose request has expired gets
// this node to thaw it immediately, exactly once, with a loud event -
// even though the controller may be dead and never clears anything.
func TestQuiesceWatchdogAutoThawsExpiredRequest(t *testing.T) {
	base, advance := freezeClock(t)
	volume := quiesceVolume("vol-qwd", func(v *v1alpha1.Volume) {
		v.Status.Freeze = quiesceRequest("snap-qwd1", metav1.NewTime(base.Add(30*time.Second)),
			v1alpha1.VolumeFreezeNode{Node: config.LocalNodeName, FrozenAt: &metav1.Time{Time: base}})
	})
	c := freezeFake(t, volume)
	spy := &freezeSpy{mount: &freezeTestMount}
	rec := record.NewFakeRecorder(16)
	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme, recorder: rec}

	// Still live: stay frozen.
	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qwd"), spy.ops(), true)
	if len(spy.thaws) != 0 {
		t.Fatalf("live request must stay frozen, thaws=%+v", spy.thaws)
	}

	// Past the deadline: the spy still reports the mount frozen.
	spy.mount = &freezeTestMount
	advance(31 * time.Second)
	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qwd"), spy.ops(), true)
	if len(spy.thaws) != 1 {
		t.Fatalf("expired request must thaw the mount, thaws=%+v", spy.thaws)
	}
	select {
	case ev := <-rec.Events:
		if !strings.Contains(ev, "KubusanThawed") || !strings.Contains(ev, "snap-qwd1") {
			t.Errorf("unexpected watchdog event: %s", ev)
		}
	default:
		t.Fatal("watchdog must event KubusanThawed")
	}

	// The next pass (controller still dead, request still sitting
	// there): no second thaw storm.
	spy.mount = &freezeTestMount
	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qwd"), spy.ops(), true)
	if len(spy.thaws) != 1 {
		t.Errorf("auto-thaw must fire once per request, thaws=%+v", spy.thaws)
	}
}

// deadStatusAPI serves reads but fails every Status().Update: the exact
// shape of the node freezing successfully and then losing the API
// before it can confirm (round-2 review Q1).
type deadStatusAPI struct{ client.Client }

func (d deadStatusAPI) Status() client.SubResourceWriter { return deadStatusSub{} }

type deadStatusSub struct{}

func (deadStatusSub) Create(context.Context, client.Object, client.Object, ...client.SubResourceCreateOption) error {
	return errors.New("apiserver unreachable")
}
func (deadStatusSub) Update(context.Context, client.Object, ...client.SubResourceUpdateOption) error {
	return errors.New("apiserver unreachable")
}
func (deadStatusSub) Patch(context.Context, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
	return errors.New("apiserver unreachable")
}

// Round-2 review Q1: FIFREEZE succeeds, the confirmation write never
// lands, the request expires.  A freeze nobody ever confirmed is still
// a freeze THIS node took: the watchdog must thaw it at the deadline
// regardless of FrozenAtSet, and thawing needs no status write, so the
// dead API cannot hold the file system hostage.  A process restart with
// the same orphaned expired request must thaw too (the old
// AnyRequest-gated startup ensure did not).
func TestQuiesceExpiredUnconfirmedRequestThawsAnyway(t *testing.T) {
	base, advance := freezeClock(t)
	volume := quiesceVolume("vol-qeuc", func(v *v1alpha1.Volume) {
		v.Status.Freeze = quiesceRequest("snap-qeuc1", metav1.NewTime(base.Add(30*time.Second)))
	})
	inner := freezeFake(t, volume)
	spy := &liveHostSpy{}
	rec := record.NewFakeRecorder(32)
	r := &VolumeNodeReconciler{Client: deadStatusAPI{inner}, Scheme: config.Scheme, recorder: rec}

	// t=0..25: freeze, confirm fails, 5 s retry, re-freeze (EBUSY=ok)...
	for ts := 0; ts <= 25; ts += 5 {
		wake := r.ensureQuiesceState(context.Background(), getVol(t, inner, "vol-qeuc"), spy.ops(), true)
		if wake != freezeRetry {
			t.Fatalf("t=%ds: wake=%v, want the 5 s confirm retry", ts, wake)
		}
		if spy.thaws != 0 || !spy.frozen {
			t.Fatalf("t=%ds: live window must stay frozen: thaws=%d frozen=%v", ts, spy.thaws, spy.frozen)
		}
		advance(5 * time.Second)
	}
	if spy.freezes != 6 {
		t.Fatalf("retry shape wrong: freezes=%d, want 6", spy.freezes)
	}

	// t=30: the deadline itself already expires the request
	// (Active means strictly before it). The thaw needs no status
	// write, so it happens even though the API is dead.
	wake := r.ensureQuiesceState(context.Background(), getVol(t, inner, "vol-qeuc"), spy.ops(), true)
	if spy.thaws != 1 || spy.frozen {
		t.Fatalf("expired unconfirmed request must thaw at its deadline: thaws=%d frozen=%v", spy.thaws, spy.frozen)
	}
	if wake != 0 {
		t.Errorf("nothing is pending after the thaw, wake=%v", wake)
	}
	select {
	case ev := <-rec.Events:
		if !strings.Contains(ev, "KubusanThawed") || !strings.Contains(ev, "snap-qeuc1") {
			t.Errorf("unexpected watchdog event: %s", ev)
		}
	default:
		t.Error("the watchdog must event KubusanThawed for the thaw it performed")
	}

	// The request still sits there (controller dead): no thaw storm.
	for i := 0; i < 5; i++ {
		advance(30 * time.Second)
		if wake = r.ensureQuiesceState(context.Background(), getVol(t, inner, "vol-qeuc"), spy.ops(), true); wake != 0 || spy.thaws != 1 {
			t.Fatalf("expired request must be reverted once, wake=%v thaws=%d", wake, spy.thaws)
		}
	}

	// Restart (fresh process memory, same orphaned expired request):
	// the startup path must NOT be blocked by the request still naming
	// this node - the deadline bound holds across restarts.
	resetFreezeWatchdogState()
	spy.frozen = true // the host never forgot; this process did
	advance(30 * time.Second)
	r.ensureQuiesceState(context.Background(), getVol(t, inner, "vol-qeuc"), spy.ops(), true)
	if spy.thaws != 2 || spy.frozen {
		t.Fatalf("a restarted process must thaw the orphaned expired request: thaws=%d frozen=%v", spy.thaws, spy.frozen)
	}
}

// Round-2 review Q1 addition: the auto-thaw memo is keyed by
// {requestedBy, requestedAt}, so a SECOND window of the SAME snapshot
// (the node never observed the clear in between - event coalescing or
// a partition) gets its own expiry thaw instead of being skipped as
// "already reverted".
func TestQuiesceMemoRekeysForSecondWindowSameSnapshot(t *testing.T) {
	base, advance := freezeClock(t)
	volume := quiesceVolume("vol-q2wd", func(v *v1alpha1.Volume) {
		v.Status.Freeze = quiesceRequest("snap-m1", metav1.NewTime(base.Add(30*time.Second)))
	})
	c := freezeFake(t, volume)
	spy := &liveHostSpy{}
	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme}

	// Window 1: freeze + confirm succeed, then expire -> thaw once.
	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-q2wd"), spy.ops(), true)
	if !spy.frozen {
		t.Fatal("window 1 must freeze")
	}
	advance(31 * time.Second)
	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-q2wd"), spy.ops(), true)
	if spy.thaws != 1 || spy.frozen {
		t.Fatalf("first expiry must thaw, thaws=%d frozen=%v", spy.thaws, spy.frozen)
	}

	// The controller clears and re-issues under the SAME snapshot name;
	// this node never sees the intermediate freeze == nil state.
	fresh := getVol(t, c, "vol-q2wd")
	fresh.Status.Freeze = quiesceRequest("snap-m1", metav1.NewTime(base.Add(61*time.Second)))
	if err := c.Status().Update(context.Background(), fresh); err != nil {
		t.Fatal(err)
	}
	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-q2wd"), spy.ops(), true)
	if spy.freezes != 2 || !spy.frozen {
		t.Fatalf("window 2 must re-freeze, freezes=%d frozen=%v", spy.freezes, spy.frozen)
	}

	// Window 2 expires: the memo from window 1 must NOT skip this thaw.
	advance(31 * time.Second)
	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-q2wd"), spy.ops(), true)
	if spy.thaws != 2 || spy.frozen {
		t.Fatalf("second window of the same snapshot must thaw at its own expiry, thaws=%d frozen=%v", spy.thaws, spy.frozen)
	}
}

// The thaw event is honest: a FITHAW that the kernel answered with
// EINVAL (nothing was frozen here) must NOT produce a KubusanThawed
// claiming this node unfroze the file system.
func TestQuiesceExpiredThawEventsOnlyOnRealThaw(t *testing.T) {
	base, advance := freezeClock(t)
	volume := quiesceVolume("vol-qnoev", func(v *v1alpha1.Volume) {
		v.Status.Freeze = quiesceRequest("snap-qnoev1", metav1.NewTime(base.Add(30*time.Second)),
			v1alpha1.VolumeFreezeNode{Node: config.LocalNodeName, FrozenAt: &metav1.Time{Time: base}})
	})
	c := freezeFake(t, volume)
	spy := &freezeSpy{mount: &freezeTestMount, thawNoop: true}
	rec := record.NewFakeRecorder(16)
	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme, recorder: rec}

	advance(31 * time.Second)
	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qnoev"), spy.ops(), true)
	if len(spy.thaws) != 1 {
		t.Fatalf("the thaw attempt must still run, thaws=%+v", spy.thaws)
	}
	select {
	case ev := <-rec.Events:
		t.Errorf("a thaw that unfroze nothing must not event: %s", ev)
	default:
	}
	// The memo still marks the window reverted: no re-thaw storm.
	spy.mount = &freezeTestMount
	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qnoev"), spy.ops(), true)
	if len(spy.thaws) != 1 {
		t.Errorf("auto-thaw must stay once per request, thaws=%+v", spy.thaws)
	}
}

// Round-2 review Q3: with the volume's device flow broken or pending
// (allowFreeze = false at the call site) the watchdog must still do
// its reverting and wake-arming work: a live request merely defers its
// freeze - the deadline wake stays armed - while an expired request
// thaws unconditionally.  The old code skipped the whole ensure while
// reconcileThin kept failing or parked on WatchPending, which is how
// "bounded by the deadline" quietly became unbounded.
func TestQuiesceWatchdogRunsWhileDeviceFlowBroken(t *testing.T) {
	base, advance := freezeClock(t)
	volume := quiesceVolume("vol-q3", func(v *v1alpha1.Volume) {
		v.Status.Freeze = quiesceRequest("snap-d1", metav1.NewTime(base.Add(30*time.Second)))
	})
	c := freezeFake(t, volume)
	spy := &liveHostSpy{}
	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme}

	// Live request, broken device flow: no new freeze, armed wake.
	wake := r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-q3"), spy.ops(), false)
	if spy.freezes != 0 || spy.frozen {
		t.Fatalf("unsettled device flow must not start a freeze: freezes=%d frozen=%v", spy.freezes, spy.frozen)
	}
	if wake < 30*time.Second || wake > 32*time.Second {
		t.Errorf("the deadline wake must stay armed over a broken device path, got %v", wake)
	}

	// The flow settles: the next pass freezes as usual.
	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-q3"), spy.ops(), true)
	if spy.freezes != 1 || !spy.frozen {
		t.Fatalf("a settled flow must freeze: freezes=%d frozen=%v", spy.freezes, spy.frozen)
	}

	// Expired while the flow is broken again: the thaw runs anyway.
	advance(31 * time.Second)
	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-q3"), spy.ops(), false)
	if spy.thaws != 1 || spy.frozen {
		t.Fatalf("the expired thaw must ignore the device flow: thaws=%d frozen=%v", spy.thaws, spy.frozen)
	}
}

// Startup sweep: after a manager crash (fresh in-memory state), the
// first pass over an attached FS volume without any request still
// ensures the superblock is thawed - a freeze that survived the crash
// cannot outlive the restart plus one reconcile.
func TestQuiesceStartupPassEnsuresThaw(t *testing.T) {
	_, _ = freezeClock(t)
	volume := quiesceVolume("vol-qss", nil)
	c := freezeFake(t, volume)
	spy := &freezeSpy{mount: &freezeTestMount}
	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme}

	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qss"), spy.ops(), true)
	if len(spy.thaws) != 1 {
		t.Fatalf("startup pass must thaw a possibly-surviving freeze, thaws=%+v", spy.thaws)
	}

	// Steady state afterwards: the hot path must NOT keep ioctling.
	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qss"), spy.ops(), true)
	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qss"), spy.ops(), true)
	if len(spy.thaws) != 1 {
		t.Errorf("steady state must not repeat the startup thaw, thaws=%+v", spy.thaws)
	}
}

// Normal completion: the controller releases the request; the node's
// next pass thaws (once), and later passes do nothing.
func TestQuiesceReleasedRequestThawsOnce(t *testing.T) {
	base, _ := freezeClock(t)
	volume := quiesceVolume("vol-qr", func(v *v1alpha1.Volume) {
		v.Status.Freeze = quiesceRequest("snap-qr1", metav1.NewTime(base.Add(30*time.Second)))
	})
	c := freezeFake(t, volume)
	spy := &freezeSpy{mount: &freezeTestMount}
	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme}

	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qr"), spy.ops(), true) // freeze + confirm
	if len(spy.freezes) != 1 {
		t.Fatalf("expected one freeze, got %+v", spy.freezes)
	}

	fresh := getVol(t, c, "vol-qr")
	fresh.Status.Freeze = nil
	if err := c.Status().Update(context.Background(), fresh); err != nil {
		t.Fatalf("release: %v", err)
	}
	spy.mount = &freezeTestMount // still frozen in reality
	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qr"), spy.ops(), true)
	if len(spy.thaws) != 1 {
		t.Fatalf("released request must thaw once, thaws=%+v", spy.thaws)
	}
	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qr"), spy.ops(), true)
	if len(spy.thaws) != 1 {
		t.Errorf("later passes must not re-thaw, thaws=%+v", spy.thaws)
	}
}

// Round-2 review Q5: when the thaw for a RELEASED request fails (a
// transient host error), the owner memory must survive so the 5 s
// retry re-issues the thaw.  The old code deleted the memory before
// executing the action, so whether a failed release-thaw was ever
// retried was an interleaving lottery (it depended on whether some
// pass had marked the volume seen during the window); losing the
// lottery left the file system frozen until a process restart.
func TestQuiesceFailedReleaseThawIsRetried(t *testing.T) {
	base, _ := freezeClock(t)
	volume := quiesceVolume("vol-q5", func(v *v1alpha1.Volume) {
		v.Status.Freeze = quiesceRequest("snap-r1", metav1.NewTime(base.Add(30*time.Second)))
	})
	c := freezeFake(t, volume)
	spy := &liveHostSpy{}
	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme}

	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-q5"), spy.ops(), true) // freeze + confirm
	// A pass DURING the confirmed window - the losing ticket in the old
	// interleaving lottery, because it marks the volume seen.
	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-q5"), spy.ops(), true)

	// Release (the capture succeeded), but the thaw fails.
	fresh := getVol(t, c, "vol-q5")
	fresh.Status.Freeze = nil
	if err := c.Status().Update(context.Background(), fresh); err != nil {
		t.Fatal(err)
	}
	spy.thawFails = true
	wake := r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-q5"), spy.ops(), true)
	if wake != freezeRetry || spy.thaws != 1 || !spy.frozen {
		t.Fatalf("release pass must attempt the thaw and retry: wake=%v thaws=%d frozen=%v", wake, spy.thaws, spy.frozen)
	}

	// The retry pass: the owner memory must still say "this was ours".
	spy.thawFails = false // the transient host failure cleared
	wake = r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-q5"), spy.ops(), true)
	if wake != 0 || spy.thaws != 2 || spy.frozen {
		t.Fatalf("the failed release-thaw must be retried: wake=%v thaws=%d frozen=%v", wake, spy.thaws, spy.frozen)
	}

	// Steady state afterwards: no repeat ioctls, no wake.
	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-q5"), spy.ops(), true)
	if spy.thaws != 2 {
		t.Errorf("thawed volume must be left alone, thaws=%d", spy.thaws)
	}
}

// Round-2 review Q6, node-side effect: the controller (snapshot
// deleted or reclaimed) clears the request this node froze for, and
// this process restarts before the thaw ran.  The first pass of the
// new process sees no request at all and the startup sweep reverts the
// freeze - a freeze whose snapshot is gone never survives to the next
// reconcile.
func TestQuiesceSnapshotGoneAndRestartedSweepThaws(t *testing.T) {
	base, _ := freezeClock(t)
	volume := quiesceVolume("vol-qorphan", func(v *v1alpha1.Volume) {
		v.Status.Freeze = quiesceRequest("snap-dead1", metav1.NewTime(base.Add(30*time.Second)))
	})
	c := freezeFake(t, volume)
	spy := &liveHostSpy{}
	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme}

	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qorphan"), spy.ops(), true)
	if !spy.frozen {
		t.Fatal("window must have frozen the mount")
	}

	// The Q6 controller path clears the request; the node never gets a
	// pass before the manager restarts.
	fresh := getVol(t, c, "vol-qorphan")
	fresh.Status.Freeze = nil
	if err := c.Status().Update(context.Background(), fresh); err != nil {
		t.Fatal(err)
	}
	resetFreezeWatchdogState()

	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qorphan"), spy.ops(), true)
	if spy.thaws != 1 || spy.frozen {
		t.Fatalf("the first sweep after the snapshot is gone must thaw: thaws=%d frozen=%v", spy.thaws, spy.frozen)
	}
}

// A request that does not list this node (the volume attached here
// concurrently with the snapshot create - a documented limitation):
// we neither freeze nor report, and nothing on the host is touched.
func TestQuiesceForeignListNodeDoesNothing(t *testing.T) {
	base, _ := freezeClock(t)
	volume := quiesceVolume("vol-qx", func(v *v1alpha1.Volume) {
		v.Status.Freeze = quiesceRequest("snap-qx1", metav1.NewTime(base.Add(30*time.Second)),
			v1alpha1.VolumeFreezeNode{Node: "some-other-node"})
	})
	c := freezeFake(t, volume)
	spy := &freezeSpy{mount: &freezeTestMount}
	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme}

	wake := r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qx"), spy.ops(), true)
	if len(spy.freezes) != 0 || len(spy.thaws) != 0 {
		t.Errorf("unlisted node touched the host: freezes=%+v thaws=%+v", spy.freezes, spy.thaws)
	}
	if wake != 0 {
		t.Errorf("unlisted node must not arm a watchdog for someone else's request, got %v", wake)
	}
}

// Block-mode volumes never participate: the ensure must not even look
// at the host.
func TestQuiesceSkipsBlockVolumes(t *testing.T) {
	_, _ = freezeClock(t)
	volume := quiesceVolume("vol-qblk", func(v *v1alpha1.Volume) {
		v.Spec.Type = v1alpha1.VolumeType{Block: &v1alpha1.VolumeTypeBlock{}}
	})
	c := freezeFake(t, volume)
	spy := &freezeSpy{mount: &freezeTestMount}
	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme}

	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qblk"), spy.ops(), true)
	if spy.mountsC != 0 || len(spy.freezes) != 0 || len(spy.thaws) != 0 {
		t.Errorf("block volume hit the host: mounts=%d freezes=%+v thaws=%+v",
			spy.mountsC, spy.freezes, spy.thaws)
	}
}

// Deletion must never race a freeze: teardown thaws immediately, even
// while the request is technically still live.
func TestQuiesceDeletionThaws(t *testing.T) {
	base, _ := freezeClock(t)
	now := metav1.NewTime(base)
	volume := quiesceVolume("vol-qdel", func(v *v1alpha1.Volume) {
		v.DeletionTimestamp = &now
		v.Finalizers = []string{config.Finalizer}
		v.Status.Freeze = quiesceRequest("snap-qdel1", metav1.NewTime(base.Add(30*time.Second)))
	})
	c := freezeFake(t, volume)
	spy := &freezeSpy{mount: &freezeTestMount}
	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme}

	r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qdel"), spy.ops(), true)
	if len(spy.thaws) != 1 || len(spy.freezes) != 0 {
		t.Errorf("deletion must thaw, not freeze: thaws=%+v freezes=%+v", spy.thaws, spy.freezes)
	}
}

// An unreadable host mount table must not wedge the volume reconcile:
// the pass requeues shortly instead.
func TestQuiesceMountProbeErrorRequeues(t *testing.T) {
	base, _ := freezeClock(t)
	volume := quiesceVolume("vol-qpe", func(v *v1alpha1.Volume) {
		v.Status.Freeze = quiesceRequest("snap-qpe1", metav1.NewTime(base.Add(30*time.Second)))
	})
	c := freezeFake(t, volume)
	spy := &freezeSpy{mountErr: errors.New("permission denied")}
	r := &VolumeNodeReconciler{Client: c, Scheme: config.Scheme}

	wake := r.ensureQuiesceState(context.Background(), getVol(t, c, "vol-qpe"), spy.ops(), true)
	if wake != freezeRetry {
		t.Errorf("wake = %v, want the short retry", wake)
	}
	entry := getVol(t, c, "vol-qpe").Status.Freeze.FindNode(config.LocalNodeName)
	if entry.FrozenAt != nil || entry.Error != "" {
		t.Errorf("an inconclusive pass must report nothing: %+v", entry)
	}
}

func TestPickVolumeMount(t *testing.T) {
	mountinfo := strings.Join([]string{
		"36 35 253:7 / /var/lib/kubelet/plugins/kubernetes.io/csi/pv/pvc-a/globalmount rw,relatime shared:12 - ext4 /dev/mapper/kubusan-upper-pvc-a rw",
		"41 1 253:7 /sub /home/extra rw shared:9 - ext4 /dev/mapper/kubusan-upper-pvc-a rw",
		"42 35 8:3 / /home/other rw shared:4 - ext4 /dev/sda3 rw,seclabel",
		"43 41 253:7 /sub/deep /var/lib/kubelet/pods/xx/volumes/kubernetes.io~csi/pvc-a/mount rw shared:13 - ext4 /dev/mapper/kubusan-upper-pvc-a rw",
		"",
	}, "\n")

	got := pickVolumeMount(mountinfo, "253:7")
	// The shallowest mount of that superblock (a plain host mount here;
	// on real nodes typically the kubelet global mount).  Which one is
	// irrelevant for the freeze - the superblock is one - it must only
	// be deterministic.
	if got == nil || got.Path != "/home/extra" || got.MajorMinor != "253:7" {
		t.Errorf("pickVolumeMount = %+v, want the shallowest 253:7 mount", got)
	}

	// A bind-mount-only match is still the right superblock to freeze.
	only := "99 8 253:9 /x /some/pod/bind rw shared:5 - xfs /dev/mapper/kubusan-upper-v rw"
	if got := pickVolumeMount(only, "253:9"); got == nil || got.Path != "/some/pod/bind" {
		t.Errorf("bind-only mount = %+v, want /some/pod/bind", got)
	}
	if got := pickVolumeMount(mountinfo, "253:99"); got != nil {
		t.Errorf("no match must yield nil, got %+v", got)
	}
}

// The st_dev guard: opening a path whose superblock is NOT the expected
// device must fail before any ioctl (this is what makes freezing the
// wrong file system - e.g. the host root - impossible by construction).
func TestIoctlMountRefusesWrongSuperblock(t *testing.T) {
	oldPrefix := hostRootPrefix
	hostRootPrefix = "" // test the guard against real local paths
	t.Cleanup(func() { hostRootPrefix = oldPrefix })

	dir := t.TempDir() // a real directory on the test's own file system
	err := ioctlFreezeMount(volumeMount{Path: dir, MajorMinor: "999:999"})
	if err == nil || !strings.Contains(err.Error(), "refusing ioctl") {
		t.Fatalf("guard did not reject the mismatched superblock: %v", err)
	}
	if _, err := ioctlThawMount(volumeMount{Path: "/definitely-not-here-42", MajorMinor: "253:7"}); err == nil ||
		!strings.Contains(err.Error(), "opening") {
		t.Fatalf("missing path must report an open failure: %v", err)
	}
}

func TestDecideQuiesce(t *testing.T) {
	live := quiesceInput{HasRequest: true, Active: true}
	cases := []struct {
		name string
		in   quiesceInput
		want quiesceAction
	}{
		{"live unconfirmed request freezes", live, actionFreeze},
		{"confirmed request does nothing", quiesceInput{HasRequest: true, Active: true, FrozenAtSet: true}, actionNone},
		{"failed request does not retry until replaced", quiesceInput{HasRequest: true, Active: true, HasError: true}, actionNone},
		{"expired confirmation thaws with notice", quiesceInput{HasRequest: true, FrozenAtSet: true}, actionExpiredThaw},
		{"expired unconfirmed request thaws too (bounded window)", quiesceInput{HasRequest: true}, actionExpiredThaw},
		{"expired failed request thaws too", quiesceInput{HasRequest: true, HasError: true}, actionExpiredThaw},
		{"foreign live request keeps hands off", quiesceInput{AnyRequest: true, Attached: true}, actionNone},
		{"deletion beats everything", quiesceInput{Deleting: true, HasRequest: true, Active: true}, actionDeletionThaw},
		{"released request we owned gets ensure-thaw", quiesceInput{HadOwner: true, SeenBefore: true}, actionEnsureThaw},
		{"first pass on attached volume gets ensure-thaw", quiesceInput{Attached: true}, actionEnsureThaw},
		{"first pass on detached volume skips probing", quiesceInput{}, actionNone},
	}
	for _, tc := range cases {
		if got, _ := decideQuiesce(tc.in); got != tc.want {
			t.Errorf("%s: decideQuiesce(%+v) = %v, want %v", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestFreezeOpsLookupNormalizesMissingMount(t *testing.T) {
	ops := freezeOps{mounts: func(*v1alpha1.Volume) (*volumeMount, error) {
		return nil, fmt.Errorf("wrap: %w", errNoVolumeMount)
	}}
	mount, err := ops.lookup(&v1alpha1.Volume{})
	if mount != nil || err != nil {
		t.Errorf("a missing mount must read as (nil, nil) to the state machine, got (%v, %v)", mount, err)
	}
	found := &volumeMount{Path: "/x", MajorMinor: "8:1"}
	ops.mounts = func(*v1alpha1.Volume) (*volumeMount, error) {
		return nil, errors.New("mountinfo unreadable")
	}
	if _, err := ops.lookup(&v1alpha1.Volume{}); err == nil {
		t.Error("a real probe failure must stay an error")
	}
	ops.mounts = func(*v1alpha1.Volume) (*volumeMount, error) { return found, nil }
	if got, err := ops.lookup(&v1alpha1.Volume{}); got != found || err != nil {
		t.Errorf("found mount must pass through, got (%v, %v)", got, err)
	}
}

// Deleted-volume hygiene: once the Volume CR is gone and this host has
// no mount of it either, the watchdog's per-volume memory is a pure
// leak and must be dropped; while a mount is left (or the probe failed)
// the memory stays - the startup ensure cannot cover a CR-less volume,
// so forgetting a freeze of a still-mounted volume would be worse than
// any leak.
func TestQuiesceEvictStateForDeletedVolume(t *testing.T) {
	freezeClock(t)

	arm := func(name string) {
		freezeRequests.Store(name, freezeMemory{owner: "snap-ev", autoThawed: true})
		volumesSeen.Store(name, struct{}{})
	}
	assertForgotten := func(t *testing.T, name string) {
		t.Helper()
		if _, ok := freezeRequests.Load(name); ok {
			t.Errorf("%s: freezeRequests entry survived a deleted, unmounted volume", name)
		}
		if _, ok := volumesSeen.Load(name); ok {
			t.Errorf("%s: volumesSeen entry survived a deleted, unmounted volume", name)
		}
	}
	assertKept := func(t *testing.T, name string) {
		t.Helper()
		if _, ok := freezeRequests.Load(name); !ok {
			t.Errorf("%s: freezeRequests memory must survive while the volume may still be frozen here", name)
		}
		if _, ok := volumesSeen.Load(name); !ok {
			t.Errorf("%s: volumesSeen memory must survive while the volume may still be frozen here", name)
		}
	}

	// gone CR, no mount: forgotten.
	arm("vol-evx")
	evictQuiesceStateIfGone("vol-evx", (&freezeSpy{mount: nil}).ops())
	assertForgotten(t, "vol-evx")

	// gone CR, mount still here: kept (watchdog crash-safety).
	arm("vol-evm")
	evictQuiesceStateIfGone("vol-evm", (&freezeSpy{mount: &freezeTestMount}).ops())
	assertKept(t, "vol-evm")

	// gone CR, mount probe fails: uncertainty means keep.
	arm("vol-eve")
	evictQuiesceStateIfGone("vol-eve", (&freezeSpy{mountErr: errors.New("mountinfo unreadable")}).ops())
	assertKept(t, "vol-eve")

	// a volume this node never tracked: evicted without probing hosts.
	spy := &freezeSpy{}
	evictQuiesceStateIfGone("vol-evt", spy.ops())
	if spy.mountsC != 0 {
		t.Error("untracked volumes must not trigger a host mount probe")
	}
}
