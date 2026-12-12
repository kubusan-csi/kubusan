// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
)

// The issue #354 wedge alert bridge
// --------------------------------
//
// commands.run() detects the one command death that must never pass in
// silence: an endangered LVM verb (activation/creation/removal/scan)
// whose host-side timeout escalated from SIGTERM to SIGKILL.  Such a
// command may now be an uninterruptible D-state task holding the
// host-wide WRITE lock on /run/lock/lvm/P_global - every later LVM
// operation on this node hangs behind it, and nothing this process
// does can reap the task (see commands.ErrSuspectedLvmWedge: only
// releasing the carrier stack - losetup -d of a loop backed by a
// kubusan dm device, dmsetup suspend --noflush + error-table on the dm
// target - has ever cleared it in the lab; PID 1's scan reaps the task
// afterward).  A dead-silent timeout in that shape is what made the
// rc2 incident untriageable for an hour; this bridge turns it into a
// Warning event on a driver object of the affected VG, naming the node
// and the runbook's clearing steps.
//
// The lvmlockd sidecar's lease keeper (the other process that runs
// endangered verbs) has no API access by design; there the Error log
// line notifyLvmWedge always writes is the record.

// EventReasonLvmKillSuspectedWedge is emitted when a driver LVM command
// was SIGKILLed after its SIGTERM grace and may be wedged in D holding
// the global LVM lock.
const EventReasonLvmKillSuspectedWedge = "LvmKillSuspectedWedge"

// devicesFileFlag is the lvm option every driver command scopes its VG
// with (and the marker wedgeAlertVG reads the affected VG from).
const devicesFileFlag = "--devicesfile"

// SetUpLvmWedgeEvents registers the node controller manager's bridge
// from commands' wedge alerts (see commands.SetLvmWedgeObserver) onto
// Kubernetes Warning events.
func SetUpLvmWedgeEvents(mgr ctrl.Manager) error {
	commands.SetLvmWedgeObserver(
		lvmWedgeEventHandler(mgr.GetClient(), mgr.GetEventRecorderFor("kubusan-lvm-wedge")))
	return nil
}

// lvmWedgeEventHandler builds the observer callback; split out from
// SetUpLvmWedgeEvents so unit tests drive it directly.
func lvmWedgeEventHandler(c client.Client, recorder record.EventRecorder) func(commands.LvmWedgeAlert) {
	return func(alert commands.LvmWedgeAlert) {
		ctx := context.Background()
		logger := log.FromContext(ctx).WithValues("nodeName", config.LocalNodeName)

		vg := wedgeAlertVG(alert.Args)
		target := findWedgeEventTarget(ctx, c, vg)
		if target == nil {
			// Nothing to hang the event on (no driver object visible -
			// early boot, or an alert for a VG this node no longer
			// serves).  The commands-layer Error log is the record.
			logger.Info("no driver object to record the LVM wedge alert on; see the suspected-P_global error log line",
				"vg", vg, "command", alert.Command)
			return
		}
		logger.Error(commands.ErrSuspectedLvmWedge,
			"recording the LVM kill escalation as a Warning event",
			"vg", vg, "command", alert.Command)
		if recorder == nil {
			return
		}
		recorder.Eventf(target, corev1.EventTypeWarning, EventReasonLvmKillSuspectedWedge,
			"node %s: LVM command %q was SIGKILLed after its SIGTERM grace and may now be stuck in D holding /run/lock/lvm/P_global; every later LVM operation on this node hangs behind it. Nothing can kill that task - clear the wedge by releasing its carrier: losetup -d any /dev/loop backed by a kubusan dm device, then dmsetup suspend --noflush + error-table on the dm target (issue #354).",
			config.LocalNodeName, alert.Command)
	}
}

// wedgeAlertVG returns the VG an alert was scoped to (the --devicesfile
// value every driver LVM command carries), "" when the argv carries
// none.
func wedgeAlertVG(args []string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == devicesFileFlag {
			return args[i+1]
		}
	}
	return ""
}

// findWedgeEventTarget picks the object to record the alert on: a
// ThinPoolLv of the VG (first choice - activation is its subject),
// else a Volume of the VG, else any KubuSanStorage declaration (the VG
// may not exist on this node yet), and as a last resort any driver
// object, so an alert never disappears for want of a perfect target.
// vg == "" (an unscoped scan) matches the first object of each class.
func findWedgeEventTarget(ctx context.Context, c client.Client, vg string) client.Object {
	var fallback client.Object

	pools := &v1alpha1.ThinPoolLvList{}
	if err := c.List(ctx, pools, client.InNamespace(config.Namespace)); err == nil {
		for i := range pools.Items {
			if vg == "" || pools.Items[i].Spec.VgName == vg {
				return &pools.Items[i]
			}
			if fallback == nil {
				fallback = &pools.Items[i]
			}
		}
	}

	volumes := &v1alpha1.VolumeList{}
	if err := c.List(ctx, volumes, client.InNamespace(config.Namespace)); err == nil {
		for i := range volumes.Items {
			if vg == "" || volumes.Items[i].Spec.VgName == vg {
				return &volumes.Items[i]
			}
			if fallback == nil {
				fallback = &volumes.Items[i]
			}
		}
	}

	storages := &v1alpha1.KubuSanStorageList{}
	if err := c.List(ctx, storages, client.InNamespace(config.Namespace)); err == nil {
		for i := range storages.Items {
			if vg == "" || storages.Items[i].Spec.VgName == vg {
				return &storages.Items[i]
			}
			if fallback == nil {
				fallback = &storages.Items[i]
			}
		}
	}

	return fallback
}
