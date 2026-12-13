// SPDX-License-Identifier: Apache-2.0

// Package storageplan holds the pure decision logic of the storage
// onboarding wizard (issue #131): which devices still need onboarding,
// which node executes each action, and which devices the
// allowExistingContent gate blocks.  Both the node reconcilers (who
// act) and the cluster reconciler (who reports) run the same
// functions, so the reported executor and the acting executor cannot
// drift apart.
//
// Executor election is deterministic, not leased: the
// lexicographically-first FRESH node that sees the device (for a VG
// creation: that sees ALL declared devices).  All nodes compute the
// same pick from the same status; the shared VG's own lvmlockd
// serializes concurrent volume-group metadata updates should status
// skew ever let two nodes act at once, and every command is
// idempotent-or-already-done on a re-plan.
package storageplan

import (
	"sort"
	"time"

	"kubusan.io/kubusan/api/v1alpha1"
)

// FreshWindow is how stale a node's report may be while it still
// counts.  It must match the cluster controller's staleness window
// (the Covered condition is computed over it); the value lives here
// so both sides import one constant.
const FreshWindow = 3 * time.Minute

// Fresh returns the node entries observed within FreshWindow of now.
func Fresh(nodes []v1alpha1.NodeStorageState, now time.Time) map[string]v1alpha1.NodeStorageState {
	fresh := map[string]v1alpha1.NodeStorageState{}
	for _, node := range nodes {
		if now.Sub(node.ObservedAt.Time) <= FreshWindow {
			fresh[node.Name] = node
		}
	}
	return fresh
}

// VGExists reports whether any fresh report sees the volume group.
func VGExists(fresh map[string]v1alpha1.NodeStorageState) bool {
	for _, node := range fresh {
		if node.VgVisible {
			return true
		}
	}
	return false
}

// PVUnion is the set of storage ids that are PVs of the managed VG,
// unioned over the fresh reports.
func PVUnion(fresh map[string]v1alpha1.NodeStorageState) map[string]bool {
	union := map[string]bool{}
	for _, node := range fresh {
		for _, id := range node.PVWWIDs {
			union[id] = true
		}
	}
	return union
}

// Declared returns spec.devices' wwids in spec order.
func Declared(cr *v1alpha1.KubuSanStorage) []string {
	ids := make([]string, 0, len(cr.Spec.Devices))
	for _, dev := range cr.Spec.Devices {
		ids = append(ids, dev.WWID)
	}
	return ids
}

// Missing returns the declared devices that are not PVs of the VG
// yet, in spec order.
func Missing(cr *v1alpha1.KubuSanStorage, pvUnion map[string]bool) []string {
	var missing []string
	for _, id := range Declared(cr) {
		if !pvUnion[id] {
			missing = append(missing, id)
		}
	}
	return missing
}

// SeesDevice reports whether a node's fresh report lists the device.
func SeesDevice(node v1alpha1.NodeStorageState, wwid string) bool {
	for _, id := range node.DeviceWWIDs {
		if id == wwid {
			return true
		}
	}
	return false
}

// SeesAll returns the fresh node names that see every declared
// device, sorted; the wizard's VG-creation executor is the first one.
func SeesAll(cr *v1alpha1.KubuSanStorage, fresh map[string]v1alpha1.NodeStorageState) []string {
	var names []string
	for name, node := range fresh {
		all := true
		for _, dev := range cr.Spec.Devices {
			if !SeesDevice(node, dev.WWID) {
				all = false
				break
			}
		}
		if all {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// ExecutorForDevice returns the lexicographically-first fresh node
// that sees the device ("" when none does).
func ExecutorForDevice(wwid string, fresh map[string]v1alpha1.NodeStorageState) string {
	var names []string
	for name, node := range fresh {
		if SeesDevice(node, wwid) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

// VGNeverCreated reports whether the managed VG demonstrably never
// existed anywhere - the first-VG bootstrap case of issue #370.  The
// verdict is evidence-based over the same signals every other plan
// decision uses: no fresh report sees the VG (VGExists), no fresh
// report lists a PV belonging to it (PVUnion), and no node's
// host-wide PV scan (status.nodes[].deviceVGs, issue #270 - it runs
// WITHOUT the devices file and names each PV's owning VG) knows the
// name.  A VG that exists but is hidden from the scoped lens (stale
// devices file) still shows up in deviceVGs and is therefore NOT a
// bootstrap; a device carrying a spare PV label (a failed earlier
// attempt, no owning VG: empty VgName) does not count as evidence
// that the VG existed.
func VGNeverCreated(cr *v1alpha1.KubuSanStorage, fresh map[string]v1alpha1.NodeStorageState) bool {
	if VGExists(fresh) || len(PVUnion(fresh)) > 0 {
		return false
	}
	for _, node := range fresh {
		for _, pair := range node.DeviceVGs {
			if pair.VgName == cr.Spec.VgName {
				return false
			}
		}
	}
	return true
}

// VGCreateExecutor returns the node that creates the missing volume
// group ("" when no fresh node sees every declared device, or the VG
// exists).
func VGCreateExecutor(cr *v1alpha1.KubuSanStorage, fresh map[string]v1alpha1.NodeStorageState) string {
	if VGExists(fresh) {
		return ""
	}
	candidates := SeesAll(cr, fresh)
	if len(candidates) == 0 {
		return ""
	}
	return candidates[0]
}

// ActionKind enumerates the host mutations the executor runs.
type ActionKind string

const (
	ActionPVCreate ActionKind = "pvcreate"
	ActionVGCreate ActionKind = "vgcreate"
	ActionVGExtend ActionKind = "vgextend"
)

// Action is one host mutation.  WWID identifies the target device
// (for vgcreate: the FIRST device, for logging; Paths are resolved
// by the executor node-local).
type Action struct {
	Kind ActionKind
	WWID string
	// Force is set when the device's spec entry carries
	// allowExistingContent; the executor adds the pvcreate flags
	// that confirm wiping.
	Force bool
	// Bootstrap marks the vgcreate that creates the very first
	// shared VG (issue #370): with use_lvmlockd = 1 every pvcreate
	// demands the sanlock GLOBAL lock, which only a successful
	// vgcreate --shared starts - so the executor must NOT lead with
	// pvcreate here.  vgcreate --shared on the (blank) device
	// initializes the PV itself and enables the global lock,
	// exactly like the documented quickstart command; the executor
	// runs it against this single device with the same content gate
	// pvcreate enforces.
	Bootstrap bool
}

// Plan returns the actions the node "me" must run right now, given
// the CR and the fresh reports.  Empty when nothing is due, when the
// CR is not authorized (spec.enableSetup is false - checked here so
// every caller shares the gate), or when me is not the elected
// executor.
func Plan(cr *v1alpha1.KubuSanStorage, me string, now time.Time) []Action {
	if !cr.Spec.EnableSetup {
		return nil
	}
	if len(cr.Spec.Devices) == 0 {
		// The documented look-first state (docs/1 step 1): nothing is
		// declared, so nothing may be planned - SeesAll would elect an
		// executor vacuously and the vgcreate action needs at least
		// one declared device.
		return nil
	}
	fresh := Fresh(cr.Status.Nodes, now)
	pvUnion := PVUnion(fresh)
	missing := Missing(cr, pvUnion)

	if !VGExists(fresh) {
		if me != VGCreateExecutor(cr, fresh) {
			return nil
		}
		var actions []Action
		forceByWWID := forceSet(cr)
		if VGNeverCreated(cr, fresh) {
			// First-VG bootstrap (issue #370): a cluster that never
			// had this VG cannot pvcreate its way in - with
			// use_lvmlockd = 1 pvcreate demands the sanlock global
			// lock ("Global lock failed: check that global lockspace
			// is started", exit 5 in the #370 lab logs), and only a
			// vgcreate --shared bootstraps it.  The documented
			// quickstart proves the way through: vgcreate --shared
			// on a blank device creates the PV itself AND starts the
			// global lock.  So the FIRST declared device gets the
			// bootstrap vgcreate (a leftover PV label from a failed
			// earlier attempt is fine - vgcreate adopts it, no
			// pvcreate); every remaining device then runs the normal
			// pvcreate+vgextend pair with the global lock alive.
			first := Declared(cr)[0]
			actions = append(actions, Action{
				Kind: ActionVGCreate, WWID: first,
				Bootstrap: true, Force: forceByWWID[first],
			})
			for _, wwid := range missing {
				if wwid == first {
					continue
				}
				actions = append(actions,
					Action{Kind: ActionPVCreate, WWID: wwid, Force: forceByWWID[wwid]},
					Action{Kind: ActionVGExtend, WWID: wwid},
				)
			}
			return actions
		}
		for _, dev := range cr.Spec.Devices {
			if !pvUnion[dev.WWID] {
				actions = append(actions, Action{
					Kind: ActionPVCreate, WWID: dev.WWID, Force: forceByWWID[dev.WWID],
				})
			}
		}
		// vgcreate needs a device list even when every device is
		// already a PV (crash-retry): the whole declared set is the
		// VG's shape.
		actions = append(actions, Action{Kind: ActionVGCreate, WWID: Declared(cr)[0]})
		return actions
	}

	forceByWWID := forceSet(cr)
	var actions []Action
	for _, wwid := range missing {
		if ExecutorForDevice(wwid, fresh) != me {
			continue
		}
		actions = append(actions,
			Action{Kind: ActionPVCreate, WWID: wwid, Force: forceByWWID[wwid]},
			Action{Kind: ActionVGExtend, WWID: wwid},
		)
	}
	return actions
}

func forceSet(cr *v1alpha1.KubuSanStorage) map[string]bool {
	force := map[string]bool{}
	for _, dev := range cr.Spec.Devices {
		force[dev.WWID] = dev.AllowExistingContent
	}
	return force
}
