// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

// The uninstall in-use guard (issue #347).
//
// docs/5-operator.md "Uninstall" prescribes the order: user workloads
// and PVCs first, controllers still up, so every Volume/Snapshot/
// ThinPoolLv finalizer releases its LVM cleanly before the driver
// goes away.  Nothing used to ENFORCE that order: deleting the
// KubuSanStorage CR (or the Subscription behind it) while volumes
// were still attached proceeded silently, leaving kernel dm-thin/NBD
// devices live on nodes whose driver is gone - VMI pods wedge in
// Terminating, Delete-policy PVs wedge in Terminating, and wiping the
// LUN under active mappers is the stale-dm/D-state trap that ends in
// a node reboot.
//
// The guard enforces the ORDER without owning the workloads: the
// operator must not stop user Pods on uninstall (it does not own
// them; destructive orchestration on teardown is a security
// boundary) and must not delete LVM data (persistence is the
// product).  So while any Volume of this CR's volume group still
// reports attachments - or still has a pending attach, or a
// ThinPoolLv of it is active on a node - the CR stays Terminating on
// config.UninstallGuardFinalizer, carries condition
// UninstallBlockedVolumesInUse=True naming the blockers and their
// nodes, and a Warning event fires once per distinct blocker set.
// Once every attachment is gone, the finalizer is released and the
// deletion proceeds exactly as before.
//
// The honest limit: a finalizer only guards deletion of THIS CR.
// Deleting the CRD itself removes every CR of the kind immediately,
// finalizers and all - no operator-side code can intercept that.  The
// guard protects the documented uninstall path; the CRD-brachial case
// keeps its wedge symptoms in the docs/5 gotchas section.

const (
	// uninstallGuardRequeue re-arms the blocked deletion without
	// depending on events; the Volume/ThinPoolLv watches usually wake
	// it sooner, and 30 s bounds the latency without a busy loop.
	uninstallGuardRequeue = 30 * time.Second

	// uninstallGuardMaxNamed is how many blockers the condition
	// message names verbatim; the rest are counted.
	uninstallGuardMaxNamed = 5

	// uninstallVolumesInUseEvent is the Warning event reason on the
	// CR, edge-triggered with the guard (not once per pass).
	uninstallVolumesInUseEvent = "UninstallVolumesInUse"
)

// inUseObject is one CR still holding the uninstall hostage.
type inUseObject struct {
	kind  string // "Volume" or "ThinPoolLv"
	name  string
	nodes []string // sorted, deduplicated
}

// collectUninstallBlockers returns every Volume of the driver
// namespace whose vgName matches that is still in use - attached now
// (status.attachedToNodes) or about to be (spec.attachToNodes: the
// attach the node reconciler has not confirmed yet) - plus every
// ThinPoolLv of that VG whose LV is active on a node per either its
// activation request (spec.activeOnNode) or its reported activation
// (status.activeOnNode).  Deterministically sorted.
func (r *KubuSanStorageReconciler) collectUninstallBlockers(ctx context.Context, vgName string) ([]inUseObject, error) {
	return collectInUseBlockers(ctx, r.Client, vgName, "")
}

// collectInUseBlockers is the guard's collector with the scope knobs
// the two callers need (issue #483): vgName == "" matches every
// volume group, nodeName == "" matches every node; otherwise only
// objects whose node set contains nodeName are reported (with their
// full node set, so the report names every co-attaching node).  The
// KubuSanNodeMaintenance reconciler narrows to one node; the
// uninstall guard keeps the whole-VG scope.  Deterministically
// sorted.
func collectInUseBlockers(ctx context.Context, c client.Client, vgName, nodeName string) ([]inUseObject, error) {
	var volumes v1alpha1.VolumeList
	if err := c.List(ctx, &volumes, client.InNamespace(config.Namespace)); err != nil {
		return nil, err
	}
	var pools v1alpha1.ThinPoolLvList
	if err := c.List(ctx, &pools, client.InNamespace(config.Namespace)); err != nil {
		return nil, err
	}

	var blockers []inUseObject
	for i := range volumes.Items {
		vol := &volumes.Items[i]
		if vgName != "" && vol.Spec.VgName != vgName {
			continue
		}
		nodes := append([]string{}, vol.Status.AttachedToNodes...)
		nodes = append(nodes, vol.Spec.AttachToNodes...)
		if len(nodes) == 0 {
			continue
		}
		slices.Sort(nodes)
		nodes = slices.Compact(nodes)
		if nodeName != "" && !slices.Contains(nodes, nodeName) {
			continue
		}
		blockers = append(blockers, inUseObject{kind: "Volume", name: vol.Name, nodes: nodes})
	}
	for i := range pools.Items {
		pool := &pools.Items[i]
		if vgName != "" && pool.Spec.VgName != vgName {
			continue
		}
		var nodes []string
		for _, node := range []string{pool.Spec.ActiveOnNode, pool.Status.ActiveOnNode} {
			if node != "" && !slices.Contains(nodes, node) {
				nodes = append(nodes, node)
			}
		}
		if len(nodes) == 0 {
			continue
		}
		slices.Sort(nodes)
		if nodeName != "" && !slices.Contains(nodes, nodeName) {
			continue
		}
		blockers = append(blockers, inUseObject{kind: "ThinPoolLv", name: pool.Name, nodes: nodes})
	}
	slices.SortFunc(blockers, func(a, b inUseObject) int {
		if c := strings.Compare(a.kind, b.kind); c != 0 {
			return c
		}
		return strings.Compare(a.name, b.name)
	})
	return blockers, nil
}

// uninstallBlockedMessage renders the condition message: count, up to
// uninstallGuardMaxNamed blockers with their nodes, and the pointer to
// docs/5 step 1 the operator must actually follow.
func uninstallBlockedMessage(vgName string, blockers []inUseObject) string {
	named := blockers
	suffix := ""
	if len(named) > uninstallGuardMaxNamed {
		suffix = fmt.Sprintf("; +%d more", len(named)-uninstallGuardMaxNamed)
		named = named[:uninstallGuardMaxNamed]
	}
	described := make([]string, 0, len(named))
	for _, b := range named {
		described = append(described, fmt.Sprintf("%s %s (nodes: %s)", b.kind, b.name, strings.Join(b.nodes, ",")))
	}
	return fmt.Sprintf("%d volume-group object(s) still in use: %s%s; complete step 1 of the "+
		"docs/5-operator.md Uninstall sequence (delete workloads and PVCs, wait for the Volume, "+
		"Snapshot and ThinPoolLv CRs of VG %q to finalize) before removing the driver - this guard "+
		"never stops user workloads and never deletes LVM data",
		len(blockers), strings.Join(described, "; "), suffix, vgName)
}

// reconcileUninstall is the whole deletion path of a KubuSanStorage CR:
// hold while blocked, release when clear.  It never runs a host
// command and never touches LVM; besides the guard condition it only
// performs the guard-finalizer removal.
func (r *KubuSanStorageReconciler) reconcileUninstall(ctx context.Context, cr *v1alpha1.KubuSanStorage) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	blockers, err := r.collectUninstallBlockers(ctx, cr.Spec.VgName)
	if err != nil {
		return ctrl.Result{}, err
	}

	if len(blockers) == 0 {
		// Issue #517, reversing issue #469: deleting the LAST
		// KubuSanStorage CR deliberately does NOT touch the console
		// integration any more.  The live UAT rounds proved that
		// release removed exactly the UX an admin needs next - the
		// KubuSAN page and its wizard are how a replacement setup gets
		// built, and an empty namespace is a normal state the page
		// serves with the create CTA.  The release belongs to operator
		// removal alone (the enabler's shutdown hook plus the manual
		// belt in docs/5-operator.md).  What remains here is the guard
		// itself: drop the finalizer and let the deletion run through.
		if controllerutil.RemoveFinalizer(cr, config.UninstallGuardFinalizer) {
			if err := r.Update(ctx, cr); err != nil {
				return ctrl.Result{}, client.IgnoreNotFound(err)
			}
			logger.Info("uninstall guard released: no volumes in use")
		}
		return ctrl.Result{}, nil
	}

	message := uninstallBlockedMessage(cr.Spec.VgName, blockers)
	previous := meta.FindStatusCondition(cr.Status.Conditions, v1alpha1.StorageConditionUninstallBlockedVolumesInUse)

	// Status write through the same server-side-apply field owner as
	// the aggregate fields: the blocked condition joins the existing
	// list (preserved as-is), and the object stays valid while
	// Terminating.
	apply := &v1alpha1.KubuSanStorage{}
	apply.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("KubuSanStorage"))
	apply.Name = cr.Name
	apply.Namespace = cr.Namespace
	apply.Status.Conditions = append([]metav1.Condition{}, cr.Status.Conditions...)
	meta.SetStatusCondition(&apply.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.StorageConditionUninstallBlockedVolumesInUse,
		Status:             metav1.ConditionTrue,
		Reason:             "VolumesInUse",
		Message:            message,
		ObservedGeneration: cr.Generation,
	})
	if err := r.Status().Patch(ctx, apply, client.Apply,
		client.FieldOwner(storageReconcilerFieldOwner), client.ForceOwnership); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Edge-triggered event: only when the guard newly blocks or the
	// blocker set changed, never once per requeue pass.
	if r.Recorder != nil &&
		(previous == nil || previous.Status != metav1.ConditionTrue || previous.Message != message) {
		r.Recorder.Eventf(cr, corev1.EventTypeWarning, uninstallVolumesInUseEvent, "%s", message)
	}

	logger.V(1).Info("uninstall guard holding: volumes still in use", "blockers", len(blockers))
	return ctrl.Result{RequeueAfter: uninstallGuardRequeue}, nil
}

// mapVolumeToStorage wakes the KubuSanStorage CRs whose uninstall the
// changed Volume/ThinPoolLv can unblock: same volume group and already
// deleting.  Ordinary (non-deleting) CRs have no use for volume
// traffic, so they stay asleep.
func (r *KubuSanStorageReconciler) mapVolumeToStorage(ctx context.Context, obj client.Object) []ctrl.Request {
	var vgName string
	switch o := obj.(type) {
	case *v1alpha1.Volume:
		vgName = o.Spec.VgName
	case *v1alpha1.ThinPoolLv:
		vgName = o.Spec.VgName
	default:
		return nil
	}

	var storages v1alpha1.KubuSanStorageList
	if err := r.List(ctx, &storages, client.InNamespace(config.Namespace)); err != nil {
		// The 30 s requeue of a blocked deletion is the safety net.
		return nil
	}
	var requests []ctrl.Request
	for i := range storages.Items {
		s := &storages.Items[i]
		if s.DeletionTimestamp != nil && s.Spec.VgName == vgName {
			requests = append(requests, ctrl.Request{
				NamespacedName: client.ObjectKey{Namespace: s.Namespace, Name: s.Name},
			})
		}
	}
	return requests
}
