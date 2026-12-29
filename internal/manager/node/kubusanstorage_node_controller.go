// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"k8s.io/apimachinery/pkg/api/errors"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/commands"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/common/storageplan"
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

	// storageStatusHeartbeat is the maximum age this node tolerates
	// for its own status.nodes entry while the probed CONTENT is
	// unchanged: only once the stored entry is older than this does a
	// pass re-apply it with a fresh ObservedAt (the heartbeat); in
	// between, an unchanged pass writes NOTHING (KSA-23 - the
	// unconditional per-pass apply made this node watch its own
	// writes, so the nsenter probe ran at event-loop rate instead of
	// on this cadence).
	//
	// The value leaves one full requeue interval of margin before the
	// entry would leave storageplan.FreshWindow: a pass wakes AT the
	// requeue interval at the earliest, never exactly at it, so
	// heartbeat at FreshWindow minus storageProbeInterval keeps the
	// entry inside the window the cluster controller filters on even
	// with a delayed pass (measured worst case here: written at age
	// 2*storageProbeInterval = 120 s, window 180 s).  Stable state
	// therefore costs one status write per two probe intervals
	// instead of one per pass.
	storageStatusHeartbeat = storageplan.FreshWindow - storageProbeInterval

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

	// Recorder emits the StaleLockspace* events of the issue #491
	// self-heal on the CR; nil is tolerated like the other node
	// helpers'.
	Recorder record.EventRecorder

	// vgMetrics mirrors this node's VG readings onto the shared
	// kubusan_vg_* gauges (issue #646): every node whose probe sees
	// the CR's VG exports the row, independent of pool placement.
	// Production is the package recorder; unit tests inject their own
	// (nil is tolerated like the other optional helpers).
	vgMetrics *vgSpaceRecorder

	// writeRates observes this node's write rate onto the CR's VG
	// (issue #652); the probe is one of its samplers and publishes
	// the quantized reading into status.nodes.  Production is the
	// package recorder (nil is tolerated like the other helpers).
	writeRates *vgWriteRateRecorder

	// Stale-lockspace self-heal seams (issue #491, stalelock.go);
	// production is lvmlockctlInfoDump / vgReadGoneViaLvm /
	// clearStaleGhostVG / restartKubusanLockStack, unit tests inject
	// canned verdicts.
	lockspaceDump func() (string, error)
	vgReadGone    func(vgName string) (bool, error)
	clearStaleVG  func(vgName string) error
	restartLocks  func() (bool, error)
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
		Recorder:      mgr.GetEventRecorderFor("kubusan-storage-node"),
		vgMetrics:     vgSpace,
		writeRates:    vgWriteRate,
		// issue #491 self-heal (stalelock.go).
		lockspaceDump: lvmlockctlInfoDump,
		vgReadGone:    vgReadGoneViaLvm,
		clearStaleVG:  clearStaleGhostVG,
		restartLocks:  restartKubusanLockStack,
	}
	r.probe = r.hostProbe

	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: config.MaxConcurrentReconciles}).
		// Generation-gated watch (KSA-23): every status write in the
		// game - this node's own entry apply, the other nodes' entry
		// applies, the cluster controller's aggregation - leaves
		// metadata.generation untouched, so none of it wakes the probe
		// anymore; the 60s requeue carries the steady-state cadence
		// and spec edits (vgName, devices, enableSetup) still wake it
		// immediately instead of waiting for the next requeue.  Same
		// pattern as the NBDExport node watch.
		For(&v1alpha1.KubuSanStorage{}, builder.WithPredicates(storageProbeWatchPredicate())).
		Complete(r)
}

// storageProbeWatchPredicate is the watch filter of the storage probe
// (see SetUpKubuSanStorageNodeReconciler); split out so the test pins
// exactly what production wires, not a copy of it.
func storageProbeWatchPredicate() predicate.Predicate {
	return predicate.GenerationChangedPredicate{}
}

// +kubebuilder:rbac:groups=kubusan.io,resources=kubusanstorages,verbs=get;list;watch,namespace=kubusan-system
// +kubebuilder:rbac:groups=kubusan.io,resources=kubusanstorages/status,verbs=get;patch,namespace=kubusan-system

func (r *KubuSanStorageNodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var cr v1alpha1.KubuSanStorage
	if err := r.Get(ctx, req.NamespacedName, &cr); err != nil {
		if errors.IsNotFound(err) {
			// Deleted CR: our status entry goes with it; nothing to
			// clean up.  Issue #646: this CR's probe view on the VG
			// gauges goes with it too - no pass will report the VG
			// from here again (another CR naming the same VG, or an
			// active pool, keeps the row through its own view).
			r.vgMetrics.release(vgViewSourceProbe + req.Name)
			// Requeue at the slow pace so a same-named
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

	// Issue #646: mirror the probe onto this node's kubusan_vg_* rows
	// on EVERY pass - the write suppression below is about API writes,
	// the gauges ride the probe cadence (60 s) regardless of whether
	// the CR content changed, so a draining VG keeps refreshing its
	// free-space row.  A VG this node does not see - invisible target
	// VG (the wizard's starting state) or a failed probe - releases
	// the view instead of pinning the last value: nodes without a view
	// export nothing.
	r.vgMetrics.recordProbe(cr.Name, cr.Spec.VgName, state)

	// Issue #652: sample this node's write rate onto the VG (the
	// recorder is shared with the pool poller; the probe is the
	// sampler that keeps the bus fed even on nodes without pools) and
	// publish the quantized reading into our own status entry - the
	// CreateVolume admission reads the fleet sum from status.vg and
	// has no host access of its own.  Only a node that actually sees
	// the VG has an honest number; unknown stays 0 (summed terms
	// vanish, never blockade).  An actively writing node changes this
	// field on most passes, so its entry re-applies at probe cadence
	// while the fleet writes - bounded, deliberate, and exactly when
	// the forecast needs fresh pace; idle nodes stay byte-identical
	// under the KSA-23 suppression above.
	if state.VgVisible && r.writeRates != nil {
		if rate, ok := r.writeRates.WriteRate(cr.Spec.VgName); ok {
			state.VgWriteRateBytesPerSec = quantizeWriteRate(rate)
		}
	}

	// KSA-23: publish only what changed.  While the probed content
	// equals this node's stored entry the only difference an apply
	// would make is the heartbeat timestamp - and stamping it every
	// pass is what made this node watch its own writes (own apply ->
	// watch event -> next probe at event-loop rate).  An unchanged
	// entry is re-applied (timestamp-only) once it is older than
	// storageStatusHeartbeat; until then the pass writes nothing and
	// rides the requeue.
	if self := selfEntry(cr.Status.Nodes, r.nodeName); self != nil &&
		time.Since(self.ObservedAt.Time) < storageStatusHeartbeat &&
		probeContentEqual(self, &state) {
		return ctrl.Result{RequeueAfter: storageProbeInterval}, nil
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

// probeContentEqual compares two entries of status.nodes on the probe
// CONTENT, ignoring the heartbeat timestamp and the nil-vs-empty
// distinction of the JSON round trip: an empty omitempty list is
// omitted from the apply configuration and reads back as nil, which
// says exactly the same about the storage as the empty list the probe
// produced.  Without this, every stored entry whose device lists are
// empty would differ from the fresh probe forever and KSA-23 would
// keep writing.
func probeContentEqual(a, b *v1alpha1.NodeStorageState) bool {
	x, y := a.DeepCopy(), b.DeepCopy()
	for _, s := range []*v1alpha1.NodeStorageState{x, y} {
		s.ObservedAt = metav1.Time{}
		if len(s.DeviceWWIDs) == 0 {
			s.DeviceWWIDs = nil
		}
		if len(s.DevicesWithContent) == 0 {
			s.DevicesWithContent = nil
		}
		if len(s.PVWWIDs) == 0 {
			s.PVWWIDs = nil
		}
		if len(s.DeviceVGs) == 0 {
			s.DeviceVGs = nil
		}
	}
	return apiequality.Semantic.DeepEqual(x, y)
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
