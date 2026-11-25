// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/common/nbd"
	"kubusan.io/kubusan/internal/manager/common/util"
)

// Issue #73: after an activation-owner move or an NBD export transition, a
// consumer node's dm stack is (correctly) parked suspended/zero by
// reconcileThinNBDCleanup while the attach flow waits for its new path.
// That wait relied entirely on the watch event of the releasing edge being
// delivered: when a cached read raced the transition (or a watch delivery
// was lost), the consumer re-parked on the stale observation and no further
// event existed to wake it -- convergence then waited on some unrelated
// event or on the workqueue's accumulating error backoff (observed
// 12-18 min parks on lab3; smoke run 896 s).
//
// Two properties make the client-side resume path robust instead of
// event-delivery-bound, without weakening any #58/#60 semantics
// (transitions are still never torn down, only waited on):
//
//  1. Every park decision on the attach path is re-checked against the API
//     server (uncached read) before the reconcile waits, so a releasing
//     edge that already happened cannot be missed, and a Suspend is not
//     (re)applied from a stale drain observation.
//  2. Every park on the attach path carries a bounded guaranteed-wake
//     requeue (util.WatchPending.RequeueAfter): watch events remain the
//     fast path and act immediately; the timer only fires when the events
//     are late or lost.  The interval grows per consecutive park
//     (wakeIntervalMin doubling up to wakeIntervalMax) so a legitimately
//     long wait (owner pod rescheduling, node down) stays cheap.
const (
	WakeIntervalMin = 2 * time.Second
	WakeIntervalMax = 30 * time.Second
)

// wakeTracker tracks, per volume, the guaranteed-wake interval for
// consecutive parks on the attach path.  It is in-process state only: a
// manager restart resets it to the minimum, which is the desired behavior
// (a restart re-lists every watch anyway).
type wakeTracker struct {
	mu       sync.Mutex
	interval map[string]time.Duration
}

// next returns the wake interval for this park and schedules the next one
// (min, doubling, capped).
func (w *wakeTracker) next(key string) time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	current, ok := w.interval[key]
	if !ok {
		current = WakeIntervalMin
	}
	next := current * 2
	if next > WakeIntervalMax {
		next = WakeIntervalMax
	}
	w.interval[key] = next
	return current
}

// reset clears the progression after the volume's device was successfully
// resumed.
func (w *wakeTracker) reset(key string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.interval, key)
}

var attachWake = &wakeTracker{interval: make(map[string]time.Duration)}

// ResetAttachWakeForTest clears the park progression for one volume.
// Exported for tests that observe the wake schedule from outside.
func ResetAttachWakeForTest(name string) { attachWake.reset(name) }

// parkedAttach builds the WatchPending every attach-path wait returns: the
// watch drives normal progress, the bounded RequeueAfter guarantees it.
func parkedAttach(why string, volumeName string) *util.WatchPending {
	return util.NewWatchPendingAfter(why, attachWake.next(volumeName))
}

// exportReady reports whether an NBDExport can currently accept (or already
// serves) client connections.  It mirrors the rejection condition of
// nbd.ConnectClient.
func exportReady(export *v1alpha1.NBDExport) bool {
	return export != nil && export.Status.URI != "" &&
		!nbd.ExportDegraded(export) && !nbd.ExportDraining(export)
}

// exportGet fetches one NBDExport.  When fresh is true the read bypasses
// the informer cache (used on attach transitions, where a stale cached
// observation must not decide whether a consumer keeps waiting).  A
// not-found returns (nil, nil); callers treat nil as "not usable".
func (r *VolumeNodeReconciler) exportGet(ctx context.Context, name string, fresh bool) (*v1alpha1.NBDExport, error) {
	export := &v1alpha1.NBDExport{}
	reader := client.Reader(r.Client)
	if fresh && r.APIReader != nil {
		reader = r.APIReader
	}
	err := reader.Get(ctx, types.NamespacedName{Name: name, Namespace: config.Namespace}, export)
	if err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return export, nil
}

// findLiveExport looks up the NBDExport another node currently serves for
// this volume (spec.export is the Volume CR name).  It answers the
// "Status.NBDExport is still empty" attach for two cases at once: the
// normal fresh attach (the activation node has just created the export),
// and the lost-update case where this node's cached Volume still shows an
// empty or drained export name although a live replacement exists.
//
// The lookup prefers the uncached reader precisely because it decides
// whether the consumer parks.
func (r *VolumeNodeReconciler) findLiveExport(ctx context.Context, volumeName string) *v1alpha1.NBDExport {
	list := &v1alpha1.NBDExportList{}
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	if err := reader.List(ctx, list, client.InNamespace(config.Namespace)); err != nil {
		log.FromContext(ctx).Error(err, "could not list NBD exports while resolving the attach path",
			"volume", volumeName)
		return nil
	}
	var live *v1alpha1.NBDExport
	for i := range list.Items {
		export := &list.Items[i]
		if export.Spec.Export != volumeName || export.Spec.Host == config.LocalNodeName || !exportReady(export) {
			continue
		}
		// If more than one export for this volume is live, prefer the
		// most recently created one: that is the replacement an incoming
		// activation owner just brought up, while the previous owner's
		// export is about to be drained and torn down.
		if live == nil || export.CreationTimestamp.Time.After(live.CreationTimestamp.Time) {
			live = export
		}
	}
	return live
}

// freshThinPoolLv re-reads the ThinPoolLv bypassing the informer cache so
// that "waiting for thinlv activation" is only ever decided from reality
// (issue #73).  Returns nil when unavailable.
func (r *VolumeNodeReconciler) freshThinPoolLv(ctx context.Context, name string) *v1alpha1.ThinPoolLv {
	if r.APIReader == nil {
		return nil
	}
	pool := &v1alpha1.ThinPoolLv{}
	if err := r.APIReader.Get(ctx, types.NamespacedName{Name: name, Namespace: config.Namespace}, pool); err != nil {
		return nil
	}
	return pool
}
