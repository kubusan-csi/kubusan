// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"k8s.io/apimachinery/pkg/api/errors"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/preflight"
)

// The storage-discovery probe (issue #131): one read-only pass per
// KubuSanStorage CR answering "which shared block devices does THIS
// node see, and does it see the volume group?".  The result goes into
// the CR's status.nodes entry for this node - each node writes only
// its own entry (server-side apply with a per-node-differentiated
// sub-key is unnecessary because status.nodes is listType=map keyed
// on name: applying one entry merges and leaves every other node's
// entry to its own owner).  This is the wizard's discovery step; the
// cluster-controller-manager aggregates the entries into the Covered
// condition and the candidate list.
//
// Everything host-facing is reused from internal/preflight (the
// v0.17.x preflight precursor): the same lsblk/LVM lens, the same
// --devicesfile visibility semantics the driver's own commands use,
// and the same cross-node join key (canonical WWID/serial).  The
// probe creates and changes nothing.

const (
	// storageProbeInterval is how often each node refreshes its own
	// status entry.  Discovery drives an admin-facing decision (which
	// LUNs to declare), not a hot path; 60s bounds the staleness the
	// cluster controller tolerates (storageReportStaleness) at a cost
	// of a handful of read-only LVM commands per minute and node.
	storageProbeInterval = 60 * time.Second

	// storageProbeFieldOwner is the server-side-apply field-manager
	// prefix for the per-node entry.  It must be per-NODE: one shared
	// manager owns the whole status.nodes field and would replace the
	// collection on every apply (measured against a real API server,
	// see TestKubuSanStorageStatusSSAConcurrentNodes); with a manager
	// per node each entry lives under its own owner and refreshes
	// cannot evict anyone else's.  "/" is inside the fieldManager
	// character set, node names are DNS-subdomains.
	storageProbeFieldOwnerPrefix = "kubusan-storage-probe/"
)

type KubuSanStorageNodeReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// nodeName is this node's Kubernetes node name (NODE_NAME, set
	// exactly like for the other node workloads).
	nodeName string

	// probe runs one read-only host probe for the given VG name and
	// returns this node's report entry (Name and ObservedAt filled).
	// Production is hostProbe (preflight through nsenter); unit tests
	// inject canned facts.
	probe func(vgName string) (v1alpha1.NodeStorageState, error)

	// Host mutation seams (setup/grow execution): production is
	// commands.Lvm / commands.RunOnHost / commands.LvmImportDevices;
	// unit tests inject transcripts. Same convention as the other
	// node reconcilers' command stubs.
	lvm           func(args ...string) (commands.Output, error)
	lvmUnscoped   func(args ...string) (commands.Output, error)
	runHost       func(args ...string) (commands.Output, error)
	importDevices func(vgName string) (commands.Output, error)
}

func SetUpKubuSanStorageNodeReconciler(mgr ctrl.Manager) error {
	r := &KubuSanStorageNodeReconciler{
		Client:        client.NewNamespacedClient(mgr.GetClient(), config.Namespace),
		Scheme:        mgr.GetScheme(),
		nodeName:      config.LocalNodeName,
		lvm:           commands.Lvm,
		lvmUnscoped:   commands.LvmUnscoped,
		runHost:       commands.RunOnHost,
		importDevices: commands.LvmImportDevices,
	}
	r.probe = r.hostProbe

	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: config.MaxConcurrentReconciles}).
		For(&v1alpha1.KubuSanStorage{}).
		Complete(r)
}

// +kubebuilder:rbac:groups=kubusan.io,resources=kubusanstorages,verbs=get;list;watch,namespace=kubusan-system
// +kubebuilder:rbac:groups=kubusan.io,resources=kubusanstorages/status,verbs=get;patch,namespace=kubusan-system

func (r *KubuSanStorageNodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var cr v1alpha1.KubuSanStorage
	if err := r.Get(ctx, req.NamespacedName, &cr); err != nil {
		if errors.IsNotFound(err) {
			// Deleted CR: our status entry goes with it; nothing to
			// clean up.  Requeue at the slow pace so a same-named
			// re-creation is picked up even without events.
			return ctrl.Result{RequeueAfter: storageProbeInterval}, nil
		}
		return ctrl.Result{}, err
	}

	state, err := r.probe(cr.Spec.VgName)
	if err != nil {
		// A probe failure is itself a result worth reporting: keep
		// the entry fresh and put the failure in Error, so the
		// cluster controller (and the admin) see THIS node named in
		// the Abnormal condition instead of just a stale timestamp.
		logger.Error(err, "storage probe failed", "vg", cr.Spec.VgName)
		state = v1alpha1.NodeStorageState{
			Name:       r.nodeName,
			ObservedAt: metav1.Now(),
			Error:      truncate1024(err.Error()),
		}
	}
	state.Name = r.nodeName
	if state.ObservedAt.IsZero() {
		state.ObservedAt = metav1.Now()
	}

	// SetupError is sticky until the node's own view shows the CR
	// fully onboarded (or a setup run of this node succeeds): a
	// failure an administrator has not "seen through" yet must keep
	// being quoted by the Setup condition instead of vanishing on the
	// next probe.
	if prev := selfEntry(cr.Status.Nodes, r.nodeName); prev != nil {
		state.SetupError = prev.SetupError
	}
	if fullyOnboarded(&cr, state) {
		state.SetupError = ""
	}

	// The mutation pass (issue #131 design points 4/5): only for
	// authorized CRs, only under a fresh Covered verdict, only for
	// the deterministically elected executor.
	if cr.Spec.EnableSetup {
		if actions := actionsForMe(&cr, r.nodeName, time.Now()); len(actions) > 0 {
			if msg := r.runSetupActions(ctx, &cr, actions); msg != "" {
				logger.Error(fmt.Errorf("%s", msg), "storage setup failed", "vg", cr.Spec.VgName)
				state.SetupError = msg
			} else if setupNeedsReprobe(actions) {
				// The probe ran before the mutations: refresh once so
				// the applied entry reflects the new reality and the
				// cluster can flip Configured/Setup in the same wave.
				if fresh, err := r.probe(cr.Spec.VgName); err == nil {
					fresh.Name = r.nodeName
					state = fresh
				}
			}
		}
	}

	// Server-side apply of only our own entry: the CRD declares
	// status.nodes listType=map keyed on name, so SSA merges entries
	// per key and the other nodes' entries stay under their own
	// owners.  (ObservedGeneration and the conditions belong to the
	// cluster controller and are deliberately not touched here.)
	apply := &v1alpha1.KubuSanStorage{}
	apply.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("KubuSanStorage"))
	apply.Name = cr.Name
	apply.Namespace = cr.Namespace
	apply.Status.Nodes = []v1alpha1.NodeStorageState{state}
	if err := r.Status().Patch(ctx, apply, client.Apply,
		client.FieldOwner(storageProbeFieldOwnerPrefix+r.nodeName), client.ForceOwnership); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{RequeueAfter: storageProbeInterval}, nil
}

// hostProbe runs the production probe: preflight.Check over the CR's
// VG, translated into this node's status entry.  preflight.Check is
// exactly the read-only lens the standalone storage-preflight
// DaemonSet publishes (v0.17.x precursor of this wizard), which keeps
// the two views of a node consistent by construction.  The content
// scan is the wizard's one addition: whole-disk FSTYPE/PTTYPE per
// canonical id, feeding the allowExistingContent gate.
func (r *KubuSanStorageNodeReconciler) hostProbe(vgName string) (v1alpha1.NodeStorageState, error) {
	env := preflight.NewEnv()
	report := env.Check([]string{vgName})
	state := nodeStateFromReport(report, vgName)
	state.DevicesWithContent = deviceContentIDs(env, report)
	return state, nil
}

// deviceContentIDs returns the canonical ids of whole disks carrying
// detectable content (filesystem, partition table, PV label) -
// minus the devices that are already PVs of the managed VG (those
// carry LVM2_member labels BY DESIGN; the wizard's content question
// is about devices not yet onboarded).
func deviceContentIDs(env preflight.Env, report preflight.Report) []string {
	out, err := env.Run("lsblk", "-b", "-d", "-n",
		"-o", "NAME,WWN,SERIAL,FSTYPE,PTTYPE")
	if err != nil {
		// Content detection is best-effort: a failing scan leaves
		// the gate closed for nothing (unknown content still fails
		// the executor's own pre-pvcreate check, which is the
		// authoritative one).
		return nil
	}
	managed := map[string]bool{}
	for _, vg := range report.VolumeGroups {
		for _, pv := range vg.PVs {
			managed[pv.Canonical] = true
		}
	}
	seen := map[string]bool{}
	var ids []string
	for _, line := range strings.Split(string(out.Stdout), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 || fields[1] == "" {
			continue
		}
		fstype, pttype := fields[4], fields[5]
		if fstype == "" && pttype == "" {
			continue
		}
		canonical := preflight.CanonicalID(fields[1])
		if canonical == "" {
			canonical = preflight.CanonicalID(fields[2])
		}
		if canonical == "" || managed[canonical] || seen[canonical] {
			continue
		}
		seen[canonical] = true
		ids = append(ids, canonical)
	}
	return ids
}

// nodeStateFromReport translates one preflight report into the
// CR-shaped entry.  Pure function: canned reports make it unit
// testable without a host or an API server.
func nodeStateFromReport(report preflight.Report, vgName string) v1alpha1.NodeStorageState {
	state := v1alpha1.NodeStorageState{
		Name:        report.Node,
		ObservedAt:  metav1.Now(),
		DeviceWWIDs: []string{},
	}
	seen := map[string]bool{}
	for _, dev := range report.Devices {
		if dev.Canonical == "" || seen[dev.Canonical] {
			continue
		}
		seen[dev.Canonical] = true
		state.DeviceWWIDs = append(state.DeviceWWIDs, dev.Canonical)
	}

	var problems []string
	problems = append(problems, report.Problems...)
	for _, vg := range report.VolumeGroups {
		if vg.Name != vgName {
			continue
		}
		state.VgVisible = vg.Visible
		state.VgSizeBytes = vg.SizeBytes
		state.VgFreeBytes = vg.FreeBytes
		pvSeen := map[string]bool{}
		for _, pv := range vg.PVs {
			if pv.Canonical == "" || pvSeen[pv.Canonical] {
				continue
			}
			pvSeen[pv.Canonical] = true
			state.PVWWIDs = append(state.PVWWIDs, pv.Canonical)
		}
		problems = append(problems, vg.Problems...)
	}

	// Host-wide device->VG inventory (issue #270).  Devices without
	// an LVM id cannot be matched across nodes, so they stay out;
	// "[unknown]" (orphan PV) becomes an empty vgName rather than
	// failing the schema pattern.  Sorted so repeated probes apply
	// the same order and do not churn the object.
	pairSeen := map[string]bool{}
	for _, pv := range report.HostPVs {
		if pv.Canonical == "" || pairSeen[pv.Canonical] {
			continue
		}
		pairSeen[pv.Canonical] = true
		ownVg := pv.VG
		if ownVg == "[unknown]" {
			ownVg = ""
		}
		state.DeviceVGs = append(state.DeviceVGs,
			v1alpha1.DeviceVG{WWID: pv.Canonical, VgName: ownVg})
	}
	sort.Slice(state.DeviceVGs, func(i, j int) bool {
		return state.DeviceVGs[i].WWID < state.DeviceVGs[j].WWID
	})
	problems = wizardLens(problems, vgName, state.VgVisible)
	if len(problems) > 0 {
		state.Error = truncate1024(strings.Join(problems, "; "))
	}
	return state
}

// wizardLens translates the preflight problem list for the wizard.
//
// preflight.Check is the lens of an OPERATED cluster, where a
// declared-but-absent volume group is a genuine problem. For the
// wizard CR the invisible target VG is the documented starting state
// - it is what enableSetup would create - and the Configured
// condition already tells that story (VGNotFound) while the Setup
// gates name the next step. Reporting the absence itself as a probe
// error flagged EVERY node (Abnormal=True/ProbeErrors) on exactly the
// fresh-creation path the wizard exists for (issue #260, measured on
// ocp4bm). While the target VG is not visible, its own absence
// problems are therefore dropped; everything else - an unavailable
// lock daemon, content findings, other volume groups' problems -
// keeps reporting. The list is also deduplicated: preflight promotes
// the VG stanza's problems to the report level, and both levels are
// collected here, so each problem arrived twice.
func wizardLens(problems []string, vgName string, vgVisible bool) []string {
	if len(problems) == 0 {
		return nil
	}
	drop := []string{}
	if !vgVisible {
		for _, kind := range []string{
			"vg-not-visible:",
			"vg-not-visible-with-devices-file:",
			"devices-file-missing:",
		} {
			drop = append(drop, kind+vgName)
		}
	}
	out := make([]string, 0, len(problems))
	seen := map[string]bool{}
	for _, p := range problems {
		// Prefix, not equality: vg-not-visible-with-devices-file
		// carries an explanatory suffix after "<kind>:<vg>".
		dropped := false
		for _, d := range drop {
			if strings.HasPrefix(p, d) {
				dropped = true
				break
			}
		}
		if dropped || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// truncate1024 clips to the status field's MaxLength (1024, counted in
// runes as the API server counts it) so a verbose multi-problem
// report can never make the CR invalid.
func truncate1024(s string) string {
	const maxLen = 1024
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen-1]) + "…"
}
