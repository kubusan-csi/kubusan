// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"sort"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/common/storageplan"
)

// The cluster side of the self-maintained device inventory (issue
// #272): ensure the well-known instance exists, and distill the
// fleet-wide status.devices from the fresh node entries.  It never
// touches a host and never interprets the data - sharing is reported
// as seenOnNodes counts, decisions stay with the reader.

const (
	// Field owner distinct from the per-node probe owners, matching
	// the two-writer layout of the wizard controller.
	deviceInventoryControllerFieldOwner = "kubusan-device-inventory-controller"

	// Same freshness window as the wizard's reports: the inventory
	// and the wizard must not disagree about what "fresh" means.
	inventoryReportStaleness = storageplan.FreshWindow

	// Node probes report every 60 s; re-reconciling on the same
	// bound notices entries going stale without waiting for writes.
	inventoryReconcileRequeue = 60 * time.Second

	// The initializer retries creating the instance until the API
	// answers (early startup, CRD registration may lag the manager).
	inventoryEnsureRetry = 10 * time.Second
)

// +kubebuilder:rbac:groups=kubusan.io,resources=kubusandeviceinventories,verbs=get;list;watch;create,namespace=kubusan-system
// +kubebuilder:rbac:groups=kubusan.io,resources=kubusandeviceinventories/status,verbs=get;patch,namespace=kubusan-system

type DeviceInventoryReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

func SetUpDeviceInventoryReconciler(mgr ctrl.Manager) error {
	r := &DeviceInventoryReconciler{
		Client: client.NewNamespacedClient(mgr.GetClient(), config.Namespace),
		Scheme: mgr.GetScheme(),
	}
	if err := mgr.Add(&deviceInventoryInitializer{Client: r.Client}); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.KubuSanDeviceInventory{}).
		Complete(r)
}

// deviceInventoryInitializer creates the well-known instance once and
// then exits; recreation on deletion rides the next operator restart
// (the inventory is derived data - a deliberate delete while the
// operator runs stays deleted, which is the honest reading of
// "someone removed it" and avoids fighting the user).
type deviceInventoryInitializer struct {
	Client client.Client
}

func (i *deviceInventoryInitializer) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithValues("inventory", config.DeviceInventoryCRName)
	cr := &v1alpha1.KubuSanDeviceInventory{}
	cr.Name = config.DeviceInventoryCRName
	cr.Namespace = config.Namespace
	for {
		err := i.Client.Create(ctx, cr)
		switch {
		case err == nil:
			logger.Info("created the device inventory instance")
			return nil
		case errors.IsAlreadyExists(err):
			return nil
		case ctx.Err() != nil:
			return nil //nolint:nilerr // shutdown while the API was briefly unreachable is not a failure
		}
		// CRD not served yet or API briefly unreachable: retry on a
		// bounded cadence, the manager must not crash over it.
		logger.V(1).Info("device inventory instance not ready yet, retrying", "reason", err.Error())
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(inventoryEnsureRetry):
		}
	}
}

func (r *DeviceInventoryReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var cr v1alpha1.KubuSanDeviceInventory
	if err := r.Get(ctx, req.NamespacedName, &cr); err != nil {
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	devices := distillInventoryDevices(&cr, time.Now())
	if equality.Semantic.DeepEqual(cr.Status.Devices, devices) {
		return ctrl.Result{RequeueAfter: inventoryReconcileRequeue}, nil
	}

	// SSA of the cluster-owned field only; status.nodes stays under
	// the per-node probe owners (wizard controller layout).
	apply := &v1alpha1.KubuSanDeviceInventory{}
	apply.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("KubuSanDeviceInventory"))
	apply.Name = cr.Name
	apply.Namespace = cr.Namespace
	apply.Status.Devices = devices
	if err := r.Status().Patch(ctx, apply, client.Apply,
		client.FieldOwner(deviceInventoryControllerFieldOwner), client.ForceOwnership); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: inventoryReconcileRequeue}, nil
}

// distillInventoryDevices unions the fresh entries into one entry per
// device id: size is the max over fresh reporters (a node mid-rescan
// must not shrink a disk), vgName the first non-empty report with
// nodes visited in name order (deterministic), seenOnNodes every
// fresh node that lists the disk, pvOnNodes every fresh node that
// sees a PV on it.  Fact list: stale entries contribute nothing
// (their disks may simply be missing from a silent node's world),
// and nil output means "no fresh report knows any device".  Pure
// function (time injected) for the unit matrix.
func distillInventoryDevices(cr *v1alpha1.KubuSanDeviceInventory, now time.Time) []v1alpha1.DeviceInventoryEntry {
	type acc struct {
		size int64
		vg   string
		seen map[string]bool
		pv   map[string]bool
	}
	byWWID := map[string]*acc{}
	fresh := map[string]v1alpha1.DeviceInventoryNode{}
	names := make([]string, 0, len(cr.Status.Nodes))
	for _, node := range cr.Status.Nodes {
		if now.Sub(node.ObservedAt.Time) > inventoryReportStaleness {
			continue
		}
		fresh[node.Name] = node
		names = append(names, node.Name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, dev := range fresh[name].Devices {
			a := byWWID[dev.WWID]
			if a == nil {
				a = &acc{seen: map[string]bool{}, pv: map[string]bool{}}
				byWWID[dev.WWID] = a
			}
			a.seen[name] = true
			if dev.SizeBytes > a.size {
				a.size = dev.SizeBytes
			}
			if a.vg == "" && dev.VgName != "" {
				a.vg = dev.VgName
			}
			if dev.VgName != "" {
				a.pv[name] = true
			}
		}
	}
	if len(byWWID) == 0 {
		return nil
	}
	out := make([]v1alpha1.DeviceInventoryEntry, 0, len(byWWID))
	for wwid, a := range byWWID {
		entry := v1alpha1.DeviceInventoryEntry{
			WWID:      wwid,
			SizeBytes: a.size,
			VgName:    a.vg,
		}
		for n := range a.seen {
			entry.SeenOnNodes = append(entry.SeenOnNodes, n)
		}
		sort.Strings(entry.SeenOnNodes)
		for n := range a.pv {
			entry.PvOnNodes = append(entry.PvOnNodes, n)
		}
		sort.Strings(entry.PvOnNodes)
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].WWID < out[j].WWID })
	return out
}
