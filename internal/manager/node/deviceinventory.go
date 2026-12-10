// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/preflight"
)

// The self-maintained device inventory (issue #272): every node
// periodically scans its own block devices - CR-independent, so the
// picture exists before any KubuSanStorage is ever created - and
// server-side-applies its entry into the well-known
// KubuSanDeviceInventory instance.  Same read-only lens as the
// storage wizard's probe (preflight.Check, no VG requested), which
// keeps the two views of a node consistent by construction.
const (
	deviceInventoryInterval = 60 * time.Second

	// Field owner per node, same layout as the wizard probe: the
	// per-node-differentiated manager is what makes status.nodes
	// (listType=map keyed on name) merge instead of replace.
	deviceInventoryFieldOwnerPrefix = "kubusan-device-inventory-probe/"
)

// +kubebuilder:rbac:groups=kubusan.io,resources=kubusandeviceinventories,verbs=get;list;watch,namespace=kubusan-system
// +kubebuilder:rbac:groups=kubusan.io,resources=kubusandeviceinventories/status,verbs=get;patch,namespace=kubusan-system

// DeviceInventoryRunner is a plain Runnable (no reconciler, no leader
// election): every node runs it for its own host.
type DeviceInventoryRunner struct {
	Client   client.Client
	Interval time.Duration

	// WaitFor gates the first pass on host provisioning having had
	// its bounded chance (same dependency shape as the lockspace
	// starter: the very first scan wants the multipath/lockd stack
	// settled, not mid-provisioning).
	WaitFor func(context.Context) error
}

func SetUpDeviceInventoryRunner(mgr ctrl.Manager) error {
	return mgr.Add(&DeviceInventoryRunner{
		Client:  mgr.GetClient(),
		WaitFor: hostProvisionerSingleton.WaitReady,
	})
}

// Start passes once immediately, then repeats until shutdown.  It
// always returns nil: a missing or unwritable inventory object
// degrades to log lines - the node controller must never crash or
// wedge over its own reporting channel.
func (r *DeviceInventoryRunner) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)
	if r.WaitFor != nil {
		logger.V(1).Info("waiting for node host provisioning before the first inventory pass")
		// WaitFor only ever surfaces the context error; shutting
		// down is not a failure (lockspace starter precedent).
		err := r.WaitFor(ctx)
		if ctx.Err() != nil {
			return nil //nolint:nilerr // WaitFor surfaces only ctx completion
		}
		_ = err
	}
	interval := r.Interval
	if interval <= 0 {
		interval = deviceInventoryInterval
	}
	for {
		if err := r.pass(ctx); err != nil {
			logger.V(1).Info("device inventory pass did not complete", "reason", err.Error())
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
}

// pass runs one scan-and-publish cycle.  Every early exit is a plain
// error (logged by Start at V(1), retried next pass): object missing,
// paused, or the apply failing.
func (r *DeviceInventoryRunner) pass(ctx context.Context) error {
	cr := &v1alpha1.KubuSanDeviceInventory{}
	key := client.ObjectKey{Namespace: config.Namespace, Name: config.DeviceInventoryCRName}
	if err := r.Client.Get(ctx, key, cr); err != nil {
		return fmt.Errorf("read inventory object: %w", err)
	}
	if cr.Spec.Pause {
		return errors.New("inventory paused via spec.pause")
	}

	entry := inventoryEntryFromReport(preflight.NewEnv().Check(nil))

	apply := &v1alpha1.KubuSanDeviceInventory{}
	apply.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("KubuSanDeviceInventory"))
	apply.Name = cr.Name
	apply.Namespace = cr.Namespace
	apply.Status.Nodes = []v1alpha1.DeviceInventoryNode{entry}
	if err := r.Client.Status().Patch(ctx, apply, client.Apply,
		client.FieldOwner(deviceInventoryFieldOwnerPrefix+config.LocalNodeName),
		client.ForceOwnership); err != nil {
		return fmt.Errorf("apply inventory entry: %w", err)
	}
	return nil
}

// inventoryEntryFromReport turns a facts-only preflight report into
// this node's inventory entry.  Pure function: canned reports make it
// unit testable without a host.  Disks without a canonical id cannot
// be matched across nodes and stay out; PV rows add the owning VG to
// their disk (orphan "[unknown]" normalizes to empty) and contribute
// a size-0 entry if they sit on a disk the block-device list did not
// include.
func inventoryEntryFromReport(report preflight.Report) v1alpha1.DeviceInventoryNode {
	entry := v1alpha1.DeviceInventoryNode{
		Name:       report.Node,
		ObservedAt: metav1.Now(),
	}
	byWWID := map[string]*v1alpha1.InventoryDevice{}
	for _, dev := range report.Devices {
		if dev.Canonical == "" || byWWID[dev.Canonical] != nil {
			continue
		}
		byWWID[dev.Canonical] = &v1alpha1.InventoryDevice{
			WWID:      dev.Canonical,
			SizeBytes: dev.SizeBytes,
		}
	}
	for _, pv := range report.HostPVs {
		if pv.Canonical == "" {
			continue
		}
		dev, ok := byWWID[pv.Canonical]
		if !ok {
			dev = &v1alpha1.InventoryDevice{WWID: pv.Canonical}
			byWWID[pv.Canonical] = dev
		}
		if dev.VgName == "" && pv.VG != "" && pv.VG != "[unknown]" {
			dev.VgName = pv.VG
		}
	}
	for _, dev := range byWWID {
		entry.Devices = append(entry.Devices, *dev)
	}
	sort.Slice(entry.Devices, func(i, j int) bool {
		return entry.Devices[i].WWID < entry.Devices[j].WWID
	})

	vgSeen := map[string]bool{}
	for _, vg := range report.AllVGs {
		if vg.Name != "" && !vgSeen[vg.Name] {
			vgSeen[vg.Name] = true
			entry.VolumeGroups = append(entry.VolumeGroups, vg.Name)
		}
	}
	sort.Strings(entry.VolumeGroups)

	if len(report.Problems) > 0 {
		entry.Error = truncate1024(strings.Join(report.Problems, "; "))
	}
	return entry
}
