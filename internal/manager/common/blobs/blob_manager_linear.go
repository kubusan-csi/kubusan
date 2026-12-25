// SPDX-License-Identifier: Apache-2.0

package blobs

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/common/util"
)

// Per-reconcile invocation state
type LinearBlobManager struct {
	client client.Client
	scheme *runtime.Scheme
	vgName string
}

// NewLinearBlobManager returns a BlobManager for LVM's linear logical
// volumes. Linear LVs are fully provisioned and support direct
// ReadWriteMany without NBD when used without LVM's COW snapshots. They are
// a natural fit for use cases that require constant RWX and do not need
// snapshots.
//
// This manager runs in the cluster controller, which has NO host access
// (issue #304): it never runs an LVM command. Instead it writes LinearLv
// request CRs, and a storage-eligible node-controller-manager claims them,
// executes the LVM work and reports the result in status — the same split
// the thin path uses with ThinPoolLv. Every method therefore "completes"
// only once the node's status says the LVM work is done; until then it
// returns util.WatchPending so the Volume reconcile waits (the Owns watch
// on LinearLv re-triggers it on every status change).
func NewLinearBlobManager(client client.Client, scheme *runtime.Scheme, vgName string) BlobManager {
	return &LinearBlobManager{
		client: client,
		scheme: scheme,
		vgName: vgName,
	}
}

func (m *LinearBlobManager) getLinearLv(ctx context.Context, name string) (*v1alpha1.LinearLv, error) {
	linearLv := &v1alpha1.LinearLv{}
	err := m.client.Get(ctx, types.NamespacedName{Name: name, Namespace: config.Namespace}, linearLv)
	if err != nil {
		return nil, err
	}
	return linearLv, nil
}

// createLinearLv creates the request CR for name (which is also the Volume
// name and the LV name). It returns the existing CR when a concurrent pass
// won the race.
func (m *LinearBlobManager) createLinearLv(ctx context.Context, name string, binding string, mode string, sizeBytes int64, owner client.Object) (*v1alpha1.LinearLv, error) {
	linearLv := &v1alpha1.LinearLv{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: config.Namespace,
			Labels:    config.CommonLabels,
		},
		Spec: v1alpha1.LinearLvSpec{
			VolumeName:         name,
			VgName:             m.vgName,
			Binding:            binding,
			Mode:               mode,
			RequestedSizeBytes: sizeBytes,
		},
	}
	if err := controllerutil.SetOwnerReference(owner, linearLv, m.scheme, controllerutil.WithBlockOwnerDeletion(true)); err != nil {
		return nil, err
	}
	if err := m.client.Create(ctx, linearLv); err != nil {
		if errors.IsAlreadyExists(err) {
			return m.getLinearLv(ctx, name)
		}
		return nil, err
	}
	return linearLv, nil
}

// ensureRequested makes the LinearLv for name exist and carry the desired
// mode and size, and returns the freshest copy. The spec only ever grows
// (requestedSizeBytes is monotonic, enforced by the CRD); a request whose
// generation has not been reported complete again after an update is
// reported through WatchPending.
func (m *LinearBlobManager) ensureRequested(ctx context.Context, name string, binding string, mode string, sizeBytes int64, owner client.Object) (*v1alpha1.LinearLv, error) {
	log := log.FromContext(ctx).WithValues("linearLv", name, "nodeName", config.LocalNodeName)

	linearLv, err := m.getLinearLv(ctx, name)
	if errors.IsNotFound(err) {
		linearLv, err = m.createLinearLv(ctx, name, binding, mode, sizeBytes, owner)
		if err != nil {
			return nil, err
		}
		log.Info("Created LinearLv request", "mode", mode, "sizeBytes", sizeBytes)
		return linearLv, nil
	}
	if err != nil {
		return nil, err
	}

	specChanged := false
	if sizeBytes > linearLv.Spec.RequestedSizeBytes {
		linearLv.Spec.RequestedSizeBytes = sizeBytes
		specChanged = true
		if linearLv.Spec.Mode == v1alpha1.LinearLvModeCreate && linearLv.Status.ObservedGeneration > 0 {
			// Re-label only a request that already completed something:
			// before that, the original Create mode describes reality
			// better.  Remove is never touched (the CRD forbids it).
			linearLv.Spec.Mode = v1alpha1.LinearLvModeGrow
		}
	}
	if mode == v1alpha1.LinearLvModeRemove && linearLv.Spec.Mode != v1alpha1.LinearLvModeRemove {
		linearLv.Spec.Mode = v1alpha1.LinearLvModeRemove
		specChanged = true
	}

	if specChanged {
		if err := m.client.Update(ctx, linearLv); err != nil {
			return nil, err
		}
		log.Info("Updated LinearLv request", "mode", linearLv.Spec.Mode, "sizeBytes", linearLv.Spec.RequestedSizeBytes)
	}
	return linearLv, nil
}

// completedNow reports whether the node manager finished the LVM work for
// the request's CURRENT generation: an older completion (e.g. of the
// create) must never satisfy a newer grow/remove.
func completedNow(linearLv *v1alpha1.LinearLv) bool {
	return linearLv.Status.Phase == v1alpha1.LinearLvPhaseLVMComplete &&
		linearLv.Status.ObservedGeneration == linearLv.Generation
}

// publish flips the completed request to Published (safe-to-publish
// witness: the cluster controller writes it only after the LVM result has
// been propagated to the Volume status by the caller).  The write is
// guarded on the same completion it publishes, so it cannot stomp a newer
// claim, and it retries conflicts against fresh copies.
func (m *LinearBlobManager) publish(ctx context.Context, name string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh, err := m.getLinearLv(ctx, name)
		if err != nil {
			return client.IgnoreNotFound(err)
		}
		if fresh.Status.Phase == v1alpha1.LinearLvPhasePublished {
			return nil
		}
		if !completedNow(fresh) {
			// A newer generation arrived between our check and this
			// write; the caller is still waiting for that generation.
			return nil
		}
		fresh.Status.Phase = v1alpha1.LinearLvPhasePublished
		return m.client.Status().Update(ctx, fresh)
	})
}

// waitComplete turns the request's current state into the BlobManager
// contract: nil when the LVM work for the current generation is done (and
// the request is published), WatchPending while a node has not completed
// it.  A Failed request waits too — the executor retries after its lease
// expires (auto-failover), and the Volume must not proceed meanwhile.
func (m *LinearBlobManager) waitComplete(ctx context.Context, linearLv *v1alpha1.LinearLv, why string) error {
	if linearLv.Status.Phase == v1alpha1.LinearLvPhasePublished &&
		linearLv.Status.ObservedGeneration == linearLv.Generation {
		return nil
	}
	if !completedNow(linearLv) {
		return util.NewWatchPending(why)
	}
	return m.publish(ctx, linearLv.Name)
}

// Create or expand a blob: route a LinearLv request to a storage-eligible
// node and wait for its completion (issue #304 — the cluster controller
// runs no LVM commands).
func (m *LinearBlobManager) CreateBlob(ctx context.Context, name string, binding string, sizeBytes int64, owner client.Object) error {
	log := log.FromContext(ctx).WithValues("blobName", name, "nodeName", config.LocalNodeName)

	linearLv, err := m.ensureRequested(ctx, name, binding, v1alpha1.LinearLvModeCreate, sizeBytes, owner)
	if err != nil {
		log.Error(err, "CreateBlob ensureRequested failed")
		return err
	}
	err = m.waitComplete(ctx, linearLv, "waiting for a storage-eligible node to create/extend the linear LV")
	if err == nil {
		log.Info("CreateBlob complete", "sizeBytes", linearLv.Status.SizeBytes)
	}
	return err
}

// RemoveBlob routes the removal through the same request object and holds
// (via the caller's Volume finalizer) until a node reports the LV removed.
func (m *LinearBlobManager) RemoveBlob(ctx context.Context, name string, owner client.Object) error {
	log := log.FromContext(ctx).WithValues("blobName", name, "nodeName", config.LocalNodeName)

	// The legacy path (linear volume provisioned before the LinearLv
	// request existed) has no request yet: create one already in Remove
	// mode, so the executor's idempotent lvremove adopts and removes the
	// pre-existing LV by its deterministic name.  Size is irrelevant for
	// removal but the field is required; mirror the Volume's spec when we
	// can read it.
	var sizeBytes int64 = 512
	if volume, ok := owner.(*v1alpha1.Volume); ok && volume.Spec.SizeBytes >= 512 {
		sizeBytes = volume.Spec.SizeBytes
	}

	linearLv, err := m.ensureRequested(ctx, name, "", v1alpha1.LinearLvModeRemove, sizeBytes, owner)
	if err != nil {
		log.Error(err, "RemoveBlob ensureRequested failed")
		return err
	}
	err = m.waitComplete(ctx, linearLv, "waiting for a storage-eligible node to remove the linear LV")
	if err == nil {
		log.Info("RemoveBlob complete")
	}
	return err
}

func (m *LinearBlobManager) SnapshotBlob(ctx context.Context, name string, binding string, sourceName string, owner client.Object) error {
	// Linear volumes do not support snapshots
	return errors.NewBadRequest("linear volumes do not support snapshots")
}

func (m *LinearBlobManager) ActivateBlobForCloneSource(ctx context.Context, name string, owner client.Object) error {
	// Linear volumes do not support clone source
	return errors.NewBadRequest("linear volumes do not support cloning")
}

// ActivateBlobForCloneTarget reports the node where population may run.
//
// Without a clone source (empty target), population is wipe-only and runs
// where the LV was realized: the LinearLv executor.  This deliberately
// does NOT use config.LocalNodeName — that is the cluster manager's own
// node, which has no storage access and must never be told to run the
// population work (issue #304, blob_manager_linear.go:81 of the pre-fix
// code).
//
// With a clone source (issue #611), the copy (dd) reads the temporary
// clone snapshot LV inside the SOURCE's thin pool, and lvmlockd keeps a
// thin pool — and every LV in it — active on exactly one node.  The
// population node therefore must be the node where the source pool is
// activated, mirroring what ThinBlobManager.ActivateBlobForCloneTarget
// does for a thin target (it pins the target pool to the source pool's
// Status.ActiveOnNode).  The executor that CREATED the linear LV is
// irrelevant here: the LV lives in the shared VG, the population node
// activates it locally (reconcileLinearPopulating's lvchange) and
// releases it again afterwards.  Reporting the executor instead put dd
// on a node without the source blob (issue #611: "unexpected missing
// source mount" forever on a 3-node cluster).
func (m *LinearBlobManager) ActivateBlobForCloneTarget(ctx context.Context, name string, dataSrcBlobMgr BlobManager) (string, error) {
	if dataSrcBlobMgr != nil {
		// Clone/restore: follow the source's activation node.  Only a
		// thin source can get here at all (LinearBlobManager.
		// ActivateBlobForCloneSource rejects linear sources loudly), so
		// a foreign manager type is a wiring error, never a fallback.
		dataSrcThinBlobMgr, ok := dataSrcBlobMgr.(*ThinBlobManager)
		if !ok {
			return "", errors.NewBadRequest("clone data source is not a thin pool")
		}
		dataSrcThinPoolLv, err := dataSrcThinBlobMgr.getThinPoolLv(ctx, dataSrcThinBlobMgr.poolName)
		if err != nil {
			return "", err
		}
		if dataSrcThinPoolLv.Status.ActiveOnNode == "" {
			// The pool's node reports Status.ActiveOnNode when it
			// activates; wait with pace for that report instead of
			// sending population to a node that cannot see the blob.
			return "", util.NewWatchPending("waiting for the source thin pool to report its activation node")
		}
		return dataSrcThinPoolLv.Status.ActiveOnNode, nil
	}

	linearLv, err := m.getLinearLv(ctx, name)
	if err != nil {
		if errors.IsNotFound(err) {
			// A linear volume mid-population from before the LinearLv
			// routing (its LvCreated status skips CreateBlob, so no
			// request exists to name an executor).  Wait with pace
			// instead of erroring; the population itself rides the label
			// the pre-upgrade pass left behind and converges on that
			// node's manager, which has the host access.
			return "", util.NewWatchPending(fmt.Sprintf("no LinearLv request for %q yet", name))
		}
		return "", err
	}
	if linearLv.Status.ExecutorNode == "" {
		return "", util.NewWatchPending("waiting for a storage-eligible node to claim the linear LV request")
	}
	return linearLv.Status.ExecutorNode, nil
}

func (m *LinearBlobManager) DeactivateBlobForCloneSource(ctx context.Context, name string, owner client.Object) error {
	// Linear volumes do not support clone source
	return errors.NewBadRequest("linear volumes do not support cloning")
}

func (m *LinearBlobManager) DeactivateBlobForCloneTarget(ctx context.Context, name string) error {
	// Deactivation was taken care of in the node reconciler.
	return nil
}

// Return the actual size of the blob.  The node executor measured it; this
// controller never asks LVM.
func (m *LinearBlobManager) GetSize(ctx context.Context, name string) (int64, error) {
	linearLv, err := m.getLinearLv(ctx, name)
	if err != nil {
		return 0, err
	}
	if !completedNow(linearLv) && linearLv.Status.SizeBytes == 0 {
		return 0, errors.NewBadRequest(fmt.Sprintf("linear LV request %q has not been completed by a node yet", name))
	}
	return linearLv.Status.SizeBytes, nil
}

func (m *LinearBlobManager) GetPath(name string) string {
	return fmt.Sprintf("/dev/%s/%s", m.vgName, name)
}

// Linear blobs must be expanded offline.
func (m *LinearBlobManager) ExpansionMustBeOffline() bool {
	return true
}

// Since expansion was offline, only the cluster controller can update size.
func (m *LinearBlobManager) SizeNeedsCheck(staged bool) bool {
	return true
}
