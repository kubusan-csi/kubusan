# Issue #93: an orphaned Snapshot CR stuck in creation wedged origin Volume deletion

## Symptom (live run of the VM canon on lab cluster A — OpenShift bare metal —, on a test build)

Two internal `Snapshot` CRs in `kubusan-system` sat in their creation path
with `Reconciler error ... "source not found"` (168 retries, empty status,
finalizer `kubusan.io/finalizer`, **no** `deletionTimestamp`), and the two
`Volume` CRs behind two `Released` PVs never completed deletion - the
volume reconciler retried `watch pending: waiting for blob removal` for
90+ minutes.  Deleting the two orphaned `Snapshot` CRs by hand unblocked
the whole cascade immediately (ThinPoolLv -> LV -> Volume -> PV within
~3 min).

## Reproduction (lab cluster B — local qemu —, a pre-fix test build)

The wedge is reproducible without RBAC churn by making the source vanish
while the snapshot is still unbound (the CSI-visible creation window):

1. `Volume repro95-vol` (thin) applied directly and brought to Available;
   `Snapshot repro95-snap` applied 2 s before deleting the source Volume
   CR - the state a consumer gets into when the VolumeSnapshot/PVC die
   while `CreateSnapshot` is still in flight.
2. Result (before the fix): the Volume CR completes its own teardown, but
   the `Snapshot` CR - which never reached Available and has no external
   handle left that could delete it - loops on the source check forever
   (`source not found` while the source is Terminating, Get-NotFound once
   it is gone; both retried with capped backoff for all eternity), and its
   half-created snapshot thin LV plus the source's pool stay leaked with
   every owner already gone.  The same orphan in the incident additionally
   kept the origin LV itself unremovable, which is where the `Released`
   PV leak comes from.

A companion variant shows the other half: even with the snapshot already
bound (Available), an internal CR whose external `VolumeSnapshot`/content
pair is gone (the delete request never landed during the RBAC churn)
leaks its `ThinPoolLv` and snapshot LV forever - nothing in the cluster
ever owns that CR's deletion.  (Reclaiming *bound* orphans would break
the restore-after-source-deletion contract, so this fix deliberately
only ends the creation path; bound CRs still need the external handle to
ask for deletion - or an operator.)

## Root cause

`SnapshotReconciler.reconcileNotDeleting()` treated a source Volume whose
CR is gone or marked for deletion as a transient error:

```go
if volume.DeletionTimestamp != nil {
    return errors.NewBadRequest("source not found")
}
```

controller-runtime retries that (like any error) forever with capped
exponential backoff, but for a snapshot the loss of its source is
**terminal**: a thin snapshot needs a living origin, and CSI
`CreateSnapshot` itself refuses a deleted/terminating source.  So the CR
could neither complete nor fail - and it was load-bearing in the worst
way: `SnapshotBlob()` had already registered the snapshot thin LV inside
the source volume's `ThinPoolLv` CR (owner-referencing it, with
`blockOwnerDeletion`), so

* the node can never report the *origin* LV as removed while a snapshot
  LV lives in the pool (LVM dependency and/or the pending snapshot LV
  reconcile, depending on where the creation had gotten to),
* `Volume.reconcileDeleting -> RemoveBlob` therefore keeps returning
  `WatchPending("waiting for blob removal")`,
* the Volume CR's finalizer is never released, and the `Released` PV
  never finishes reclaiming.

Nobody can clean the orphan up: the only component that ever requests a
Snapshot CR's deletion is external-snapshotter via CSI `DeleteSnapshot`,
which fires when the `VolumeSnapshot`/`VolumeSnapshotContent` pair is
removed - and that pair was already gone (in the incident during an RBAC
churn window where the delete never landed).  Non-self-healing by
construction: the Volume's finalizer waits on something the stuck
Snapshot CR owns, while the Snapshot CR never progresses and never gets
a `deletionTimestamp`.

Two latent aggravators came with it:

* the snapshot controller did not watch `Volume`s at all, so a create
  parked on `WatchPending("waiting for volume to become available")`
  only ever woke from its own error-retries;
* `Reconcile` swallowed `WatchPending` into `err = nil` with **no
  requeue** - the exact anti-pattern the #73 fix list warns about
  ("every park needs a bounded guaranteed-wake").

## Fix

Following the repo's established pattern (issue #39 abandoned-CR sweep,
issue #86/NF-13 reality-check AUTO-REPAIR: decide against reality,
bounded retries, orphan self-heal - never more finalizer states):

1. **Terminal source loss ends the creation loop by reclaiming the CR.**
   In `reconcileNotDeleting`, a source Volume that is NotFound or carries
   a `deletionTimestamp` now goes through
   `reclaimStrandedSnapshot()`: loud `AUTO-REPAIR` error log +
   `Warning ReclaimedStrandedSnapshotCr` event + `Delete` of the
   orphaned CR itself.  Deleting is the *complete* remedy because the
   normal deletion flow (`reconcileDeleting -> RemoveBlob -> finalizer
   release`) then removes the snapshot LV, releases the pool and lets
   the origin Volume's deletion cascade finish - exactly what the manual
   `kubectl delete snapshot` did on the live cluster.
   Safety:
   * this code path is reached only while the Snapshot is **not**
     Available, i.e. it was never bound - a bound snapshot stays a
     restore source the CSI world may still reference, untouched;
   * a Volume that is still being populated *from* this snapshot
     (`spec.contents.cloneSnapshot`, `DataSourceCompleted != True`) keeps
     the CR alive until its restore finished (events re-reconcile);
   * any uncertainty (List/Get error other than NotFound - e.g. the RBAC
     churn that triggered the incident: 403s are *not* NotFound) keeps
     the CR and retries; only the two terminal facts reclaim.
2. **The snapshot controller now watches source Volumes**
   (`mapVolumeToSnapshots`), so both the park wake-up and the reclaim
   fire event-driven the moment the source is deleted.
3. **The parked create carries a bounded requeue** (15 s, the #73
   guaranteed-wake lesson) instead of relying purely on watch delivery.

No RBAC changes (the cluster controller already has
`volumes get;list;watch` and `snapshots ... delete`), no API changes,
and the #59/#60/#73/#86 activation/NBD paths are untouched.  The normal
snapshot lifecycle (create -> restore -> delete) runs through the
unchanged bound/CSI-driven flows.

## Verification

* envtest wedge repro (`internal/manager/cluster`):
  `TestSnapshotOrphanWedgeSelfHeals` - orphan CR + deleted source =>
  both deletions complete within bounded reconciles;
  `TestSnapshotMissingSource` - never-bound orphan with a vanished
  source is reclaimed in two passes;
  `TestSnapshotStrandedRestoreKept` - an in-flight restore keeps it.
* lab B, before (pre-fix test build): the variant-C2 orphan looped
  `Reconciler error ... Volume.kubusan.io "repro96-vol" not found` from
  00:37:49 through 00:40:18 (still growing backoff, no
  `deletionTimestamp`, no progress - would have run forever);
  the bound-variant orphan (repro95) held its pool and snapshot LV
  pinned indefinitely.
* lab B, after (fixed test build): the pre-fix orphan wedged on the cluster
  was reclaimed by the new controller on its first pass after startup
  (00:43:01, `AUTO-REPAIR removing orphaned Snapshot CR` +
  `Warning ReclaimedStrandedSnapshotCr`), and the fresh variant-C2 run
  self-healed the same second the reclaim event fired (00:47:18; the
  Volume's transient "waiting for blob removal" resolved via the NF-13
  reality check below it, the whole cascade drained in seconds).
  Re-running variant C showed the same: bounded self-heal, no leaked
  CRs, no leaked LVs.
* lab B, normal lifecycle (CSI-driven, via `VolumeSnapshot`): create
  snapshot -> readyToUse -> restore PVC with matching data -> delete
  snapshot -> internal Snapshot CR and snapshot LV cleaned up; source
  and restore PVC teardown leaves no `pvc-*` CRs or LVs behind.
* lab B: `smoke.sh` (RWO 3-node handoff, RWX cross-node, snapshot A ->
  clone B, expand while mounted) green on the fixed build.
