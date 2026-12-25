// SPDX-License-Identifier: Apache-2.0

package operands

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"k8s.io/client-go/util/retry"

	"kubusan.io/kubusan/internal/common/config"
)

const (
	// ManagedLabel marks objects the operand reconciler owns.  Existing
	// objects without the marker are never updated - they belong to a
	// kustomize install or an administrator who applied the extras by
	// hand (adoption matrix in docs/5-operator.md).
	ManagedLabel = "kubusan.io/managed"

	// ManagedValue is the marker value ManagedLabel must carry for the
	// reconciler to update an existing object.
	ManagedValue = "true"

	// nodeSCCName is the OpenShift SecurityContextConstraint the node
	// driver pods need (privileged, hostPID and — for the lock stack,
	// see deploy/kubernetes/manager/lockd.yaml — host network).
	// KubuSAN OWNS this SCC
	// (deploy/kubernetes/scc/scc.yaml rides the embedded operand set):
	// the reconciler creates it before the workloads and converges its
	// policy in place; membership of the two node service accounts
	// rides the scoped RBAC `use` rule alone (issue #556).  Pods
	// without an admissible SCC would sit in
	// CreateContainerConfigError (ocp4bm UAT finding), and SCC
	// admission is checked at pod creation, so an SCC racing the
	// DaemonSets from the same pass is too late.  It replaced the
	// built-in `privileged` SCC (KSA-14): the operand token's escalate
	// is pinned to this one kubusan-owned name, so a stolen token can
	// neither re-grant nor widen the cluster-wide constraint every
	// privileged workload on the platform depends on.  The two CSV
	// deployments (the operator itself, the CSI controller plugin) are
	// restricted since the self-service install and are deliberately
	// NOT granted: they must be admitted by restricted-v2.
	nodeSCCName = "kubusan-node"

	// sccKind is the operand kind ensureNodeSCC owns; the generic
	// apply loop skips it (its membership and policy lifecycle is its
	// own — see ensureNodeSCC and issue #556).
	sccKind = "SecurityContextConstraints"

	// sccAPIGroupVersion is where the SCC API lives.  The RBAC `use`
	// rules reference it under both group spellings (see
	// deploy/kubernetes/rbac/operand_bootstrap.yaml); the object itself
	// lives in security.openshift.io/v1.
	sccAPIGroupVersion = "security.openshift.io/v1"
	sccResource        = "securitycontextconstraints"

	snapshotGroupVersion    = "snapshot.storage.k8s.io/v1"
	snapshotClassResource   = "volumesnapshotclasses"
	volumeSnapshotClassKind = "VolumeSnapshotClass"
	// monitoringGroupVersion gates the Prometheus-Operator kinds the
	// metrics overlay ships (issue #285): a cluster without the
	// monitoring.coreos.com API simply never gets them, same pattern
	// as the snapshot class above.
	monitoringGroupVersion = "monitoring.coreos.com/v1"
	serviceMonitorKind     = "ServiceMonitor"
	serviceMonitorResource = "servicemonitors"
	prometheusRuleKind     = "PrometheusRule"
	prometheusRuleResource = "prometheusrules"
	// networkPolicyKind ships with the base install since issue #317
	// (NBD containment).  The API is part of every conformant cluster,
	// but a cluster may have dropped networking.k8s.io entirely, so
	// the operand is gated on API presence like the monitoring pair
	// rather than failing every pass there.
	networkPolicyKind       = "NetworkPolicy"
	networkingGroupVersion  = "networking.k8s.io/v1"
	networkPolicyResource   = "networkpolicies"
	serviceKind             = "Service"
	roleKind                = "Role"
	roleBindingKind         = "RoleBinding"
	clusterRoleKind         = "ClusterRole"
	clusterRoleBindingKind  = "ClusterRoleBinding"
	priorityClassKind       = "PriorityClass"
	daemonSetKind           = "DaemonSet"
	csiDriverKind           = "CSIDriver"
	privilegedPSALabelValue = "privileged"

	// operatorDeploymentName is the operator Deployment of every
	// install shape (deploy/kubernetes/manager/cluster.yaml, and the
	// CSV deployment generated from it).  A degraded pass reports
	// itself as a Warning event on THIS object (warnForeignNamespace):
	// it is namespaced — client-go parks events for cluster-scoped
	// objects like a Namespace in `default`, where the operand
	// identity has no events grant — and it exists by definition in
	// the install namespace, because its own pod runs the code.
	operatorDeploymentName = "cluster-controller-manager"

	// foreignInstallNamespaceReason tags the Warning event of a pass
	// that had to give up on the install namespace's PSA labels
	// (errNamespacePSADenied, issue #497).
	foreignInstallNamespaceReason = "ForeignInstallNamespace"

	// lockdDaemonSetName and nodeDaemonSetName are the two operands
	// whose apply ORDER is security-relevant: the dedicated lock-manager
	// DaemonSet must cover a node BEFORE the
	// node-controller-manager loses its lock-manager sidecar (the
	// migration from the sidecar form), and the OnDelete rollout of the
	// lockd DaemonSet is driven by rolloutLockdPods below.  The names
	// match deploy/kubernetes/manager/lockd.yaml and node.yaml.
	lockdDaemonSetName = "kubusan-lockd"
	nodeDaemonSetName  = "node-controller-manager"

	// lockdTemplateHashAnnotation carries the hash of the lockd pod
	// template the OPERATOR of this version wants.  A DaemonSet's
	// status reports no revisions, so this is what lets the planned
	// rollout tell an old pod from a current one: the DaemonSet
	// controller copies pod-template annotations onto every pod, so
	// comparing a pod's annotation against the template's is exactly
	// "was this pod built from the spec we manage?".
	lockdTemplateHashAnnotation = "kubusan.io/lockd-template-hash"
)

// errNamespacePSADenied wraps the Forbidden answers ensureNamespace can
// get on the install namespace.  Both sources mean the same thing: the
// KSA-14-pinned rules (deploy/kubernetes/rbac/operand_bootstrap.yaml:
// namespaces get+patch for the two shipped install names only) and a
// cluster PSA policy refusing privileged label values (the
// pod-security admission webhook denies with 403).  A namespace the
// platform will not let us even read or relabel is NOT ours — its
// label policy is the administrator's, exactly what KSA-14 demands we
// leave alone, and no retry changes a permanent RBAC or policy verdict.
// Reconcile therefore degrades on this sentinel instead of aborting
// the pass forever (issue #497); #485 (OwnNamespace) makes "some other
// name" the normal OLM case.
var errNamespacePSADenied = errors.New("install namespace is foreign")

// ReconcileInterval is the cadence of a successful pass; RetryInterval the
// faster cadence after a failed one (a missing snapshot CRD or a lagging
// SCC write should converge quickly).
const (
	ReconcileInterval = 60 * time.Second
	RetryInterval     = 10 * time.Second
)

// DriverServiceAccounts are the service accounts of the two privileged
// node workloads.  Their access to the operator's kubusan-node SCC is
// the scoped RBAC `use` rule — the kustomize binding
// kubusan-privileged-scc and the CSV clusterPermissions derived from
// it (issue #556: one membership lifecycle; the reconciler retires
// legacy users-list entries instead of adding any).  The names match
// deploy/kubernetes (and the CSV permissions OLM derives from it).
// The operator's own service accounts are not on the list: their pods
// are restricted since the self-service install, and a `use` grant
// would make SCC admission prefer the privileged SCC for them.
var DriverServiceAccounts = []string{
	"node-controller-manager",
	"csi-node-plugin",
}

// applyOrder fixes what is created before what: the PriorityClass
// first because the DaemonSet pod templates reference it and pod
// creation fails while it is missing; the view role and the CSIDriver
// are cheap prerequisites; the DaemonSets must only come after the SCC
// grants (enforced in Reconcile before this loop); the API-gated
// kinds (snapshot class, ServiceMonitor/PrometheusRule) last because
// they depend on externally installed CRDs.  The NBD containment
// NetworkPolicy (issue #317) is gated too - on the networking API
// itself, which core clusters all have - and lands right after the
// DaemonSets: it selects those pods but nothing in the rollout
// depends on it, so its position only keeps the isolation converged
// once the workloads it protects exist.
var applyOrder = []string{priorityClassKind, clusterRoleKind, clusterRoleBindingKind,
	csiDriverKind, daemonSetKind, serviceKind, networkPolicyKind,
	volumeSnapshotClassKind, serviceMonitorKind, prometheusRuleKind}

// gatedResources are the operand kinds that only exist where an
// external API does: applying them blindly would fail every pass on a
// cluster without that API.  The reconciler checks presence and
// defers (retried next pass) instead; the generator keeps the same
// list (hack/generate_operands.py GATED_KINDS).
var gatedResources = map[string]struct{ groupVersion, resource string }{
	volumeSnapshotClassKind: {snapshotGroupVersion, snapshotClassResource},
	serviceMonitorKind:      {monitoringGroupVersion, serviceMonitorResource},
	prometheusRuleKind:      {monitoringGroupVersion, prometheusRuleResource},
	networkPolicyKind:       {networkingGroupVersion, networkPolicyResource},
}

// APIPresence answers which resources a (group, version) serves.  The
// production implementation is discovery.NewForConfig; tests inject stubs.
type APIPresence interface {
	ServerResourcesForGroupVersion(groupVersion string) (*metav1.APIResourceList, error)
}

// Reconciler applies the embedded operand manifests into the driver
// namespace and cluster.  It implements manager.Runnable and runs only on
// the leader (two cluster-controller-manager replicas must not race on the
// SCC users list).
type Reconciler struct {
	// Client talks to the API server directly (no cache): the operands
	// include cluster-scoped objects outside the manager's namespaced
	// cache, and drift must be read from the source of truth.
	Client      client.Client
	APIPresence APIPresence
	// Namespace is the driver namespace (= WATCH_NAMESPACE): the
	// DaemonSets land there, its PSA labels are patched, and its service
	// accounts are granted the SCC.
	Namespace string
	// Interval between successful passes; zero means ReconcileInterval.
	Interval time.Duration
	// Manifests is the desired operand set; nil means the embedded one.
	Manifests []*unstructured.Unstructured
	// Recorder reports degraded passes as Kubernetes events (issue
	// #497: a Forbidden on the install namespace's PSA labels must be
	// visible without log-grepping).  Nil-tolerant: tests construct
	// bare Reconcilers.
	Recorder record.EventRecorder
}

var (
	_ manager.Runnable               = &Reconciler{}
	_ manager.LeaderElectionRunnable = &Reconciler{}
)

// SetUpOperandReconciler registers the reconciler with the cluster
// controller manager (the Deployment the CSV/OLM owns).
func SetUpOperandReconciler(mgr ctrl.Manager) error {
	objs, err := Manifests()
	if err != nil {
		return err
	}
	// Emergency/dev images become a supported state without label
	// surgery (issue #226): RELATED_IMAGE_KUBUSAN - written by the
	// bundle generator onto this Deployment with the release
	// reference, overridable through the Subscription or directly on
	// the Deployment (OLM injects nothing from the CSV's relatedImages,
	// which is catalog metadata only, issue #551) - redirects the
	// operand image used for the marked workloads.
	if err := applyOperandImageOverride(objs); err != nil {
		return err
	}
	// Deliberately uncached clients: cluster-scoped objects are outside
	// the manager cache, and the pass must see live state, not a stale
	// informer snapshot.
	cl, err := client.New(mgr.GetConfig(), client.Options{Scheme: config.Scheme})
	if err != nil {
		return err
	}
	disc, err := discovery.NewDiscoveryClientForConfig(mgr.GetConfig())
	if err != nil {
		return err
	}
	return mgr.Add(&Reconciler{
		Client:      cl,
		APIPresence: disc,
		Namespace:   config.Namespace,
		Manifests:   objs,
		Recorder:    mgr.GetEventRecorderFor("kubusan-operand-reconciler"),
	})
}

// NeedLeaderElection implements manager.LeaderElectionRunnable.
func (r *Reconciler) NeedLeaderElection() bool { return true }

// Start runs Reconcile immediately, then every Interval (RetryInterval
// after a failed pass) until the context ends.  Errors are logged, never
// fatal: the operands converge on their own once the cause is gone (e.g.
// when the external-snapshotter CRDs arrive).
func (r *Reconciler) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("operand-reconciler")
	interval := r.Interval
	if interval <= 0 {
		interval = ReconcileInterval
	}
	for {
		if err := r.Reconcile(ctx); err != nil {
			logger.Error(err, "operand pass incomplete, retrying early",
				"retryIn", RetryInterval.String())
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(RetryInterval):
			}
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
}

// KubuSanConfig, the cluster configuration singleton (issue #442): the
// operand pass reads it every pass to resolve the NBD TLS gate and
// publishes the applied value to its status.  Cluster-scoped marker:
// the singleton lives outside the driver namespace by design, and the
// read set is exactly one object.
//
// +kubebuilder:rbac:groups=kubusan.io,resources=kubusanconfigs,verbs=get;list;watch
// +kubebuilder:rbac:groups=kubusan.io,resources=kubusanconfigs/status,verbs=get;update;patch

// Reconcile runs one level-triggered pass.  Order matters (ocp4bm UAT):
// PSA labels first, then the node SCC (created if absent, then
// granted), then the workloads.  It continues past individual operand
// failures and returns the joined errors, so one flaky step does not
// hide progress on the others.
func (r *Reconciler) Reconcile(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("operand-reconciler")

	var errs []error
	if err := r.ensureNamespace(ctx); err != nil {
		if errors.Is(err, errNamespacePSADenied) {
			// The install namespace is FOREIGN (see the sentinel): a
			// permanent 403 from RBAC or PSA policy on its labels, not
			// a transient fault the next pass can fix.  Aborting here
			// would deadlock exactly the OLM installs #485 made
			// possible — no DaemonSets ever, 10 s retry forever — so
			// degrade instead: one log line, one Warning event (the
			// recorder aggregates the per-pass repeats into a growing
			// count), and the rest of the pass continues.  Nothing is
			// swept under the rug: if the namespace really enforces
			// restricted, the privileged operand pods deny at their
			// OWN admission, visibly on the workloads, and the event
			// has already named the admin's responsibility (issue #497).
			logger.Error(nil, "install namespace is foreign; privileged PSA labels are the administrator's responsibility",
				"namespace", r.Namespace, "denied", err)
			r.warnForeignNamespace(err)
		} else {
			// Without the privileged PSA labels the privileged node pods -
			// the operand DaemonSets - are rejected at admission, so the rest
			// of the pass cannot succeed; report and retry.  This is the
			// OUR-namespace path: the namespace missing, a transient read
			// failure, or a policy webhook stripping the labels after a
			// patch that succeeded (ensureNamespace's read-back).
			return fmt.Errorf("ensuring namespace %q PSA labels: %w", r.Namespace, err)
		}
	}
	if err := r.ensureNodeSCC(ctx); err != nil {
		// Same reasoning: pods created now would fail SCC admission and
		// the DaemonSet rollout would CrashLoop until the next grant.
		return fmt.Errorf("ensuring the %q SCC: %w", nodeSCCName, err)
	}

	// CR-declared runtime tuning (#131) rides on this pass: the
	// KubuSanStorage spec.tuning fields become KUBUSAN_* environment
	// variables on the node workload (and vanish with the fields).
	// A failure to read the CRs must never block operand
	// convergence - the untuned pass proceeds and the next pass
	// retries.
	objs, tuningErr := r.applyStorageTuning(ctx, r.desired())
	if tuningErr != nil {
		errs = append(errs, fmt.Errorf("reading storage tuning: %w", tuningErr))
	}

	// NBD transport TLS (issue #374, docs/13-nbd-tls.md): with the gate
	// enabled, the cluster key material Secret is generated here and
	// the node workload is converged onto the TLS transport.  The gate
	// (issue #442) resolves from the KubuSanConfig singleton, with an
	// explicitly set KUBUSAN_NBD_TLS environment on the operator
	// overriding it; disabled — the shipped default — returns the
	// objects untouched, so every other release's byte-identical path
	// stays byte-identical.  A gate input that cannot be read is NOT a
	// silent disabled (issue #555): the pass preserves the last
	// confirmed node template, reports the uncertainty, and retries.
	// The singleton's status learns what the pass ACTUALLY converged
	// (effectiveNBDTLS with rollout evidence, applied/ready
	// conditions) via reportNbdTLS at the END of this function.
	nbdGate, nbdGateErr := r.resolveNbdTLSGate(ctx)
	if nbdGateErr != nil {
		errs = append(errs, nbdGateErr)
	}
	// nodeApplyErr captures why the node workload operand did not
	// converge this pass (Secret or injection failure in
	// applyNbdTLS — which drops the operand from the list — or a
	// rollout prerequisite / apply error in the loop below) so the
	// end-of-pass NBDTLSApplied condition can name the cause
	// (issue #555).
	var nodeApplyErr error
	objs, nbdTLSErr := r.applyNbdTLS(ctx, objs, nbdGate)
	if nbdTLSErr != nil {
		nodeApplyErr = nbdTLSErr
		errs = append(errs, nbdTLSErr)
	}

	for _, desired := range objs {
		kind := desired.GetKind()
		if kind == sccKind {
			// The ownership step above owns this operand
			// (ensureNodeSCC): its membership lists are SHARED state
			// that cluster administrators edit concurrently, and
			// apply()'s full-object Update would squash whatever they
			// added between two passes.  The SCC's own convergence is
			// a field-by-field merge patch for exactly that reason.
			continue
		}
		if gate, gated := gatedResources[kind]; gated {
			present, err := resourcePresent(r.APIPresence, gate.groupVersion, gate.resource)
			if err != nil {
				errs = append(errs, fmt.Errorf("checking %s availability: %w", gate.groupVersion, err))
				continue
			}
			if !present {
				logger.Info("the API backing this operand is not installed yet; "+
					"deferring it (retried next pass)",
					"kind", kind, "groupVersion", gate.groupVersion)
				continue
			}
		}
		if kind == daemonSetKind && desired.GetName() == lockdDaemonSetName {
			// Stamp the wanted pod-template hash before applying
			// (see lockdTemplateHashAnnotation): this is what the
			// planned rollout compares pods against.
			stampLockdTemplateHash(desired)
		}
		if kind == daemonSetKind && desired.GetName() == nodeDaemonSetName {
			// Migration order: updating the node
			// DaemonSet toward its sidecar-free form kills the lock
			// daemons that run inside the OLD pods.  Doing that while
			// the dedicated kubusan-lockd DaemonSet does not cover the
			// node yet opens a window in which activated shared-VG
			// volumes hold no lease at all - the exact hazard the
			// dedicated DaemonSet exists to close.  Fresh installs are
			// exempt (lockdCoversNodes): nothing runs yet, so nothing
			// can lose a lease.
			ready, err := r.lockdCoversNodes(ctx)
			if err != nil {
				errs = append(errs, fmt.Errorf("checking the %s coverage: %w", lockdDaemonSetName, err))
				nodeApplyErr = err
				continue
			}
			if !ready {
				logger.Info("deferring the node DaemonSet until the lock-manager DaemonSet covers the nodes "+
					"(migration order: the lock stack first, then the pod form that drops it)",
					"operand", nodeDaemonSetName)
				nodeApplyErr = fmt.Errorf("%s not ready yet: deferring %s", lockdDaemonSetName, nodeDaemonSetName)
				errs = append(errs, nodeApplyErr)
				continue
			}
		}
		if err := r.apply(ctx, desired); err != nil {
			if kind == daemonSetKind && desired.GetName() == nodeDaemonSetName {
				nodeApplyErr = err
			}
			errs = append(errs, fmt.Errorf("%s %q: %w", kind, desired.GetName(), err))
		}
	}

	// Administrator-declared StorageClasses (ConfigMap feed, see
	// storageclasses.go): after the embedded loop so the CSIDriver the
	// classes reference already exists, and never when the ConfigMap
	// is absent — installs that manage classes by hand (docs/1 Step 3)
	// keep behaving exactly as before the feature.
	if err := r.ensureDeclaredStorageClasses(ctx); err != nil {
		errs = append(errs, fmt.Errorf("ensuring declared storage classes: %w", err))
	}

	// CDI StorageProfiles (issue #570) ride the same pass, right after
	// the declared classes so a class created THIS pass gets its
	// profile in the same pass.  Owned outside the generic apply loop
	// like the SCC: a profile is admin-edited shared state whose full-
	// object Update would squash concurrent edits (storageprofiles.go).
	if err := r.ensureCdiStorageProfiles(ctx); err != nil {
		errs = append(errs, fmt.Errorf("ensuring CDI storage profiles: %w", err))
	}

	// The kubusan-lockd DaemonSet updates OnDelete (an accidental
	// template restart would drop a node's lease stack); the planned
	// rollout is this reconciler's job - one old-revision pod per pass
	// while the rest of the fleet stays covered.
	if err := r.rolloutLockdPods(ctx); err != nil {
		errs = append(errs, fmt.Errorf("rolling out %s: %w", lockdDaemonSetName, err))
	}

	// Publish the NBD TLS state LAST (issue #555): the singleton's
	// status describes what this pass ACTUALLY converged — the
	// requested gate view, whether the node workload operand made it,
	// and whether the live transport carries rollout evidence — which
	// only exists once the operand loop above has run.  Stamping
	// before apply is what let status say Enabled over a plaintext
	// template.
	if err := r.reportNbdTLS(ctx, nbdGate, nodeApplyErr); err != nil {
		errs = append(errs, fmt.Errorf("reporting the NBD TLS gate: %w", err))
	}
	return errors.Join(errs...)
}

// lockdCoversNodes reports whether updating the node DaemonSet now is
// safe from the lease point of view: the dedicated lock-manager
// DaemonSet must be reported by the DaemonSet controller as covering
// the nodes (at least one ready pod, at most one node uncovered -
// the same availability budget the DaemonSet rollout itself uses), or
// the node DaemonSet must not exist at all (fresh install: there is no
// running workload that could lose a lease, and the node pods wait on
// the lockd socket themselves through the HostProvisioner).
//
// The budget tolerates exactly one uncovered node on purpose: a dead
// node never hosts a ready pod, and demanding numberReady == desired
// would stall the migration (and every later node DaemonSet update)
// forever on a single unreachable node.  Two or more dead nodes pause
// the node-side update by design - an operator should look at that
// cluster before the driver changes its own pod form underneath it.
func (r *Reconciler) lockdCoversNodes(ctx context.Context) (bool, error) {
	key := client.ObjectKey{Namespace: r.Namespace, Name: nodeDaemonSetName}
	node := &unstructured.Unstructured{}
	node.SetGroupVersionKind(daemonSetGVK())
	if err := r.Client.Get(ctx, key, node); apierrors.IsNotFound(err) {
		return true, nil
	} else if err != nil {
		return false, err
	}

	lockd := &unstructured.Unstructured{}
	lockd.SetGroupVersionKind(daemonSetGVK())
	if err := r.Client.Get(ctx,
		client.ObjectKey{Namespace: r.Namespace, Name: lockdDaemonSetName}, lockd); apierrors.IsNotFound(err) {
		// Not applied yet; the same pass applies it before this check
		// would be reached for the node DaemonSet (desired() orders
		// kubusan-lockd alphabetically before node-controller-manager),
		// so "absent" here means the apply failed - block and retry.
		return false, nil
	} else if err != nil {
		return false, err
	}

	observed, _, _ := unstructured.NestedInt64(lockd.Object, "status", "observedGeneration")
	if observed < lockd.GetGeneration() {
		// The DaemonSet controller has not processed the current spec
		// (or does not exist in this test environment) - no trustworthy
		// coverage report yet.
		return false, nil
	}
	desired, _, _ := unstructured.NestedInt64(lockd.Object, "status", "desiredNumberScheduled")
	if desired == 0 {
		// No node wants the pod (empty cluster, or every node tainted
		// away): there is nothing to cover.
		return true, nil
	}
	ready, _, _ := unstructured.NestedInt64(lockd.Object, "status", "numberReady")
	unavailable, _, _ := unstructured.NestedInt64(lockd.Object, "status", "numberUnavailable")
	// Same budget rule as the rollout walk (issue #278): wedged
	// old-template pods are down regardless and must not hold the node
	// DaemonSet hostage.  Only measurable while the operator stamps the
	// lockd template; a kustomize-managed lockd keeps the raw verdict.
	if wanted, found, err := unstructured.NestedString(lockd.Object,
		"spec", "template", "metadata", "annotations", lockdTemplateHashAnnotation); err != nil {
		return false, err
	} else if found && wanted != "" {
		budget, err := r.currentTemplateUnavailable(ctx, lockd, wanted)
		if err != nil {
			return false, err
		}
		unavailable = int64(budget)
	}
	return ready >= 1 && unavailable <= 1, nil
}

// rolloutLockdPods advances the planned rollout of the OnDelete
// kubusan-lockd DaemonSet by deleting AT MOST one old-revision pod per
// pass.  The DaemonSet controller recreates it from the current
// template immediately; the next pass (60 s later, or 10 s on a retry)
// sees its readiness reflected in status and advances again - so an
// image bump rolls node by node, never taking more than one node's
// lock stack down at a time, and a stuck node halts the walk with at
// most one uncovered node instead of cascading.  The budget counts
// only CURRENT-template pods that are not ready (issue #278):
// old-template pods are down whether or not the walk proceeds, and
// deleting them is the recovery - counting them wedged the rollout
// permanently after a bundle shipped an unpullable operand image.
func (r *Reconciler) rolloutLockdPods(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("operand-reconciler")

	lockd := &unstructured.Unstructured{}
	lockd.SetGroupVersionKind(daemonSetGVK())
	if err := r.Client.Get(ctx,
		client.ObjectKey{Namespace: r.Namespace, Name: lockdDaemonSetName}, lockd); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	wanted, found, err := unstructured.NestedString(lockd.Object,
		"spec", "template", "metadata", "annotations", lockdTemplateHashAnnotation)
	if err != nil {
		return fmt.Errorf("reading the %s template stamp: %w", lockdDaemonSetName, err)
	}
	if !found || wanted == "" {
		// Not operator-stamped (a kustomize install manages this
		// DaemonSet): the rollout is the administrator's, as documented.
		return nil
	}
	// Issue #278: the DaemonSet status counts EVERY unready pod,
	// including old-template pods that are wedged (e.g. on a bad
	// image) - the very pods this rollout deletes to heal.  They
	// are down with or without the rollout; counting them against
	// the budget wedged the walk forever on ocp4bm.  Only pods of
	// the CURRENT template - the replacements the rollout itself
	// may be waiting on - consume the budget.
	unavailable, _, _ := unstructured.NestedInt64(lockd.Object, "status", "numberUnavailable")
	budget, err := r.currentTemplateUnavailable(ctx, lockd, wanted)
	if err != nil {
		return err
	}
	if unavailable > int64(budget) {
		logger.V(1).Info("lockd pods unavailable outside the rollout budget are ignored for the walk",
			"statusNumberUnavailable", unavailable, "currentTemplateUnavailable", budget)
	}
	unavailable = int64(budget)
	if unavailable > 1 {
		// More than the budget is already down in replacements of the
		// current template; wait for one to recover before deleting
		// another pod (the retry interval revisits).
		logger.Info("lockd rollout paused: too many current-template pods unavailable",
			"currentTemplateUnavailable", unavailable)
		return nil
	}

	selector, err := metav1.LabelSelectorAsSelector(
		&metav1.LabelSelector{MatchLabels: selectorMatchLabels(lockd)})
	if err != nil {
		return fmt.Errorf("could not read the %s selector: %w", lockdDaemonSetName, err)
	}
	pods := &unstructured.UnstructuredList{}
	pods.SetGroupVersionKind(podListGVK())
	if err := r.Client.List(ctx, pods,
		client.InNamespace(r.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return err
	}

	var oldest string
	var oldestObj client.Object
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.GetDeletionTimestamp() != nil {
			continue
		}
		if pod.GetAnnotations()[lockdTemplateHashAnnotation] == wanted {
			continue // built from the current template
		}
		// Deterministic order: one pass per node, names ascending.
		if oldest == "" || pod.GetName() < oldest {
			oldest = pod.GetName()
			oldestObj = pod
		}
	}
	if oldestObj == nil {
		return nil // pods all current: an OnDelete rollout is done by DELETING them
	}
	if err := r.Client.Delete(ctx, oldestObj); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	logger.Info("deleted an old-template lock-manager pod for the planned rollout "+
		"(one per pass; the replacement rejoins and its lease keeper re-takes this node's leases)",
		"pod", oldest, "templateHash", wanted)
	return nil
}

// currentTemplateUnavailable counts the lockd pods that are NOT ready
// yet built from the current stamped template - the budget the
// rollout spends (issue #278: old-template pods that are wedged must
// not hold it).  Requires the wanted stamp to exist; callers guard
// that.
func (r *Reconciler) currentTemplateUnavailable(ctx context.Context, lockd *unstructured.Unstructured, wanted string) (int, error) {
	selector, err := metav1.LabelSelectorAsSelector(
		&metav1.LabelSelector{MatchLabels: selectorMatchLabels(lockd)})
	if err != nil {
		return 0, fmt.Errorf("could not read the %s selector: %w", lockdDaemonSetName, err)
	}
	pods := &unstructured.UnstructuredList{}
	pods.SetGroupVersionKind(podListGVK())
	if err := r.Client.List(ctx, pods,
		client.InNamespace(r.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return 0, err
	}
	count := 0
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.GetDeletionTimestamp() != nil {
			continue // already on its way out in either direction
		}
		if pod.GetAnnotations()[lockdTemplateHashAnnotation] == wanted && !podIsReady(pod) {
			count++
		}
	}
	return count, nil
}

// podIsReady reads the kubelet's authoritative verdict: the Ready
// condition true.  A pod without conditions (not scheduled yet) is not
// ready.
func podIsReady(pod *unstructured.Unstructured) bool {
	conds, found, err := unstructured.NestedSlice(pod.Object, "status", "conditions")
	if err != nil || !found {
		return false
	}
	for _, c := range conds {
		m, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		if m["type"] == "Ready" && m["status"] == "True" {
			return true
		}
	}
	return false
}

// stampLockdTemplateHash writes lockdTemplateHashAnnotation onto the
// desired lockd pod template: a hash of the template WITHOUT the
// annotation itself (so the value is stable across passes and derives
// purely from what this operator release wants the pod to be).
// DaemonSet controllers copy template annotations onto pods, which
// turns the annotation into "which operator version built this pod".
func stampLockdTemplateHash(desired *unstructured.Unstructured) {
	template, found, err := unstructured.NestedMap(desired.Object, "spec", "template")
	if err != nil || !found {
		return
	}
	hash := templateHash(template)
	annotations, found, err := unstructured.NestedStringMap(desired.Object,
		"spec", "template", "metadata", "annotations")
	if err != nil {
		return
	}
	if !found || annotations == nil {
		annotations = map[string]string{}
	}
	if annotations[lockdTemplateHashAnnotation] == hash {
		return
	}
	annotations[lockdTemplateHashAnnotation] = hash
	if err := unstructured.SetNestedStringMap(desired.Object, annotations,
		"spec", "template", "metadata", "annotations"); err != nil {
		return
	}
}

// templateHash renders the pod template (minus the rollout annotation,
// which is derived, not input) and hashes it.  encoding/json sorts map
// keys, so the value is deterministic across processes and releases.
func templateHash(template map[string]any) string {
	clone := make(map[string]any, len(template))
	for k, v := range template {
		clone[k] = v
	}
	if meta, ok := clone["metadata"].(map[string]any); ok {
		metaCopy := make(map[string]any, len(meta))
		for k, v := range meta {
			metaCopy[k] = v
		}
		if annotations, ok := metaCopy["annotations"].(map[string]any); ok {
			annotationsCopy := make(map[string]any, len(annotations))
			for k, v := range annotations {
				if k == lockdTemplateHashAnnotation {
					continue
				}
				annotationsCopy[k] = v
			}
			// Drop the key entirely when the stamp was its only entry:
			// absent and empty-map encode differently in JSON, and the
			// hash MUST be identical whether or not the stamp is already
			// on the template - otherwise every other pass would re-
			// write the DaemonSet spec (generation bump, coverage gate
			// stuck behind it).
			if len(annotationsCopy) > 0 {
				metaCopy["annotations"] = annotationsCopy
			} else {
				delete(metaCopy, "annotations")
			}
		}
		clone["metadata"] = metaCopy
	}
	data, err := json.Marshal(clone)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:16]
}

// selectorMatchLabels digs the DaemonSet's spec.selector.matchLabels
// out (the only selector shape deploy/kubernetes generates).
func selectorMatchLabels(ds *unstructured.Unstructured) map[string]string {
	labels, found, err := unstructured.NestedStringMap(ds.Object, "spec", "selector", "matchLabels")
	if err != nil || !found {
		return nil
	}
	return labels
}

func (r *Reconciler) desired() []*unstructured.Unstructured {
	objs := r.Manifests
	if objs == nil {
		parsed, err := Manifests()
		if err != nil {
			// Manifests() is deterministic over an embedded file that
			// compiled into the binary; SetUpOperandReconciler already
			// parsed it once.  Nothing sensible to apply if it fails.
			panic("embedded operand manifests do not parse: " + err.Error())
		}
		r.Manifests = parsed
		objs = parsed
	}
	sorted := slices.Clone(objs)
	slices.SortStableFunc(sorted, func(a, b *unstructured.Unstructured) int {
		return rank(a.GetKind()) - rank(b.GetKind())
	})
	return sorted
}

func rank(kind string) int {
	i := slices.Index(applyOrder, kind)
	if i < 0 {
		return len(applyOrder)
	}
	return i
}

// ensureNamespace patches the privileged pod-security labels onto the
// driver namespace before any privileged operand exists.  This is the
// self-service install mechanism: the reconciler runs inside the
// operator's own RESTRICTED pod (which needs no labels to be admitted),
// so the namespace only has to exist — created however you like — and
// not carry anything in advance (docs/5-operator.md, Prerequisite 2).
// The patch only ever adds labels (merge patch), so administrators'
// additional namespace labels survive.  After patching it reads the
// labels back: a cluster-policy webhook that strips or vetoes them is
// reported as such, with an early retry, instead of surfacing later as
// admission-denied DaemonSet pods.  Such a cluster does need an
// administrator's hand (or an audit-only exception) — that is cluster
// policy, not something the operator may overrule.
//
// A Forbidden on the Get or the Patch is the one denial that must NOT
// fail the pass: it says the namespace is foreign (errNamespacePSADenied,
// issue #497), where "fail" means the 10 s retry loop that never
// converges — see Reconcile's degrade branch.
func (r *Reconciler) ensureNamespace(ctx context.Context) error {
	ns := &unstructured.Unstructured{}
	ns.SetGroupVersionKind(coreNamespaceGVK())
	if err := r.Client.Get(ctx, client.ObjectKey{Name: r.Namespace}, ns); err != nil {
		if apierrors.IsForbidden(err) {
			return fmt.Errorf("%w: %w", errNamespacePSADenied, err)
		}
		return err
	}
	labels := ns.GetLabels()
	patch := client.MergeFrom(ns.DeepCopy())
	changed := false
	// openshift.io/cluster-monitoring opts the namespace into
	// OpenShift's user-workload monitoring: without it the user-workload
	// Prometheus never scrapes here (issue #285; the scrape RBAC ships
	// with the metrics operands).  On plain Kubernetes the label is
	// inert.
	if labels["openshift.io/cluster-monitoring"] != "true" {
		if labels == nil {
			labels = map[string]string{}
		}
		labels["openshift.io/cluster-monitoring"] = "true"
		changed = true
	}
	for _, mode := range []string{"enforce", "audit", "warn"} {
		key := "pod-security.kubernetes.io/" + mode
		if labels[key] != privilegedPSALabelValue {
			if labels == nil {
				labels = map[string]string{}
			}
			labels[key] = privilegedPSALabelValue
			changed = true
		}
	}
	if !changed {
		return nil
	}
	ns.SetLabels(labels)
	if err := r.Client.Patch(ctx, ns, patch); err != nil {
		if apierrors.IsForbidden(err) {
			// RBAC mid-pass verdict or a PSA admission deny on the
			// label values — permanent, see errNamespacePSADenied.
			return fmt.Errorf("%w: %w", errNamespacePSADenied, err)
		}
		return err
	}
	fresh := &unstructured.Unstructured{}
	fresh.SetGroupVersionKind(coreNamespaceGVK())
	if err := r.Client.Get(ctx, client.ObjectKey{Name: r.Namespace}, fresh); err != nil {
		return err
	}
	applied := fresh.GetLabels()
	for _, mode := range []string{"enforce", "audit", "warn"} {
		key := "pod-security.kubernetes.io/" + mode
		if applied[key] != privilegedPSALabelValue {
			return fmt.Errorf("namespace %q did not accept label %s=%s: a cluster policy must be vetoing Pod security labels; "+
				"until an administrator allows privileged Pods in this namespace, the privileged operand pods will be rejected at admission",
				r.Namespace, key, privilegedPSALabelValue)
		}
	}
	log.FromContext(ctx).Info("added privileged PSA labels", "namespace", r.Namespace)
	return nil
}

// warnForeignNamespace reports the degraded PSA step of a pass on a
// foreign install namespace as one Warning event (issue #497).  The
// reference object is the operator's own Deployment — deliberately NOT
// the Namespace: client-go places events for cluster-scoped objects in
// the `default` namespace, where no KubuSAN identity may create events,
// while the manager Role/CSV permissions grant events create+patch in
// the install namespace itself, and the Deployment is what an admin
// inspecting the install describes first.  The recorder aggregates
// identical repeats, so the per-pass emission stays one event with a
// growing count.
func (r *Reconciler) warnForeignNamespace(cause error) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Namespace: r.Namespace,
		Name:      operatorDeploymentName,
	}}, corev1.EventTypeWarning, foreignInstallNamespaceReason,
		"install namespace %q is foreign; privileged PSA labels are the administrator's responsibility: %v",
		r.Namespace, cause)
}

// ensureNodeSCC owns the operator's own kubusan-node SCC
// (deploy/kubernetes/scc/scc.yaml, riding the embedded operand set).
//
// Membership has exactly ONE lifecycle (issue #556): the scoped RBAC
// `use` rule.  kustomize installs ship its binding
// (kubusan-privileged-scc in deploy/kubernetes/rbac/operand_bootstrap.
// yaml, applied with the SCC so pods are admissible from the first
// second); OLM binds the same rule from the CSV clusterPermissions
// before it creates the workloads.  Releases through v0.25.x
// ADDITIONALLY wrote the two node service accounts into the SCC's own
// users list — a second membership record with the worse lifecycle: it
// survives install moves and reinstalls until someone cleans it by
// hand.  This step therefore RETIRES those legacy entries instead of
// adding any (see legacyDriverGrant), and a created-from-scratch SCC
// carries no users at all.  Admission rides the RBAC rule end to end:
// both install paths bind it before any workload pod is created, so
// the create-before-workloads order below still holds.
//
// Policy converges in place.  A marked existing SCC is moved
// field-by-field toward the embedded manifest in the same
// optimistic-lock retry: the fields the manifest declares are owned,
// a null or empty declaration carries no intent (equality.go's rule),
// and everything undeclared — an administrator's priority, future
// API fields — survives untouched.  Releases through v0.25.x ignored
// spec drift on an existing SCC and made deletion the documented
// update mechanism, which opened an admission gap for every pod
// created while the object was gone; in-place convergence replaces
// it.  An SCC WITHOUT the managed marker belongs to its installer
// (the adoption matrix — its policy is kustomize's to update), but
// the membership retirement runs regardless: the entries it removes
// are the operator's own older writes, not the installer's.
//
// Creating this SCC instead of editing the built-in `privileged` one is
// the KSA-14 fix: the operand-bootstrap rules pin get/update/patch/
// escalate to this single kubusan-owned name, so a stolen operand
// token cannot touch the platform's shared constraints.  (Create itself
// cannot be name-pinned — RBAC has no object name on a collection
// request — which is harmless here: a fresh SCC binds no workload at
// all now, and every write that touches membership rides the
// name-pinned grant guard.)
//
// The operator never holds `use` on the SCC itself: SCC admission picks
// the most privileged SCC a service account can use, so a `use` grant
// on the operator's own accounts would silently re-privilege the
// restricted operator pod; `escalate` (name-pinned) is what lets the
// restricted operator keep maintaining its own constraint.
//
// The users list is a SHARED resource: cluster administrators (and
// other automation) edit it concurrently.  A plain merge patch applies
// unconditionally, so a read-modify-write that raced an administrator's
// change would silently drop the users they added in the gap.  The fix
// is the upstream optimistic-concurrency idiom: patch with a
// resourceVersion precondition (MergeFromWithOptimisticLock) and retry
// the whole Get→converge→Patch on Conflict, so every attempt merges
// into the freshly read object.  Skipped quietly on clusters without
// the SCC API.
func (r *Reconciler) ensureNodeSCC(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("operand-reconciler")
	present, err := resourcePresent(r.APIPresence, sccAPIGroupVersion, sccResource)
	if err != nil {
		return err
	}
	if !present {
		logger.V(1).Info("no SecurityContextConstraints API (not OpenShift?); skipping SCC ownership")
		return nil
	}

	logger = logger.WithValues("scc", nodeSCCName)
	key := client.ObjectKey{Name: nodeSCCName}
	var created, converged bool
	var retired int
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		created, retired, converged = false, 0, false // never report a lost attempt's tally
		obj := newSCC()
		err := r.Client.Get(ctx, key, obj)
		if apierrors.IsNotFound(err) {
			wanted := findSCC(r.desired())
			if wanted == nil {
				// The operand set carries no SCC spec (a hand-trimmed
				// set in tests); without one there is nothing to
				// create.  Never fail the pass over it.
				logger.V(1).Info("no kubusan-node SCC exists and the operand set carries no spec for it; skipping")
				return nil
			}
			fresh := wanted.DeepCopy()
			labels := fresh.GetLabels()
			if labels == nil {
				labels = map[string]string{}
			}
			labels[ManagedLabel] = ManagedValue
			fresh.SetLabels(labels)
			// Membership is deliberately NOT stamped here: the RBAC
			// `use` rules are the one membership mechanism (issue #556).
			if err := r.Client.Create(ctx, fresh); err != nil {
				if apierrors.IsAlreadyExists(err) {
					// Created between Get and Create; next pass
					// converges it.
					return nil
				}
				return err
			}
			created = true
			return nil
		}
		if err != nil {
			return err
		}

		updated := obj.DeepCopy()
		if obj.GetLabels()[ManagedLabel] == ManagedValue {
			if wanted := findSCC(r.desired()); wanted != nil {
				if err := convergeSCC(obj, updated, wanted); err != nil {
					return err
				}
			}
		}
		users, _, err := unstructured.NestedStringSlice(obj.Object, "users")
		if err != nil {
			return fmt.Errorf("reading SCC users: %w", err)
		}
		kept := make([]string, 0, len(users))
		for _, u := range users {
			if !legacyDriverGrant(u) {
				kept = append(kept, u)
			}
		}
		if len(kept) != len(users) {
			if err := unstructured.SetNestedStringSlice(updated.Object, kept, "users"); err != nil {
				return err
			}
			retired = len(users) - len(kept)
		}
		if jsonEqual(obj.Object, updated.Object) {
			return nil
		}
		patch := client.MergeFromWithOptions(obj.DeepCopy(),
			client.MergeFromWithOptimisticLock{})
		if err := r.Client.Patch(ctx, updated, patch); err != nil {
			return err
		}
		converged = true
		return nil
	})
	if err != nil {
		return err
	}
	if created {
		logger.Info("created the operator-owned node SCC (membership rides the RBAC `use` grants)",
			"namespace", r.Namespace)
	}
	if converged {
		logger.Info("converged the node SCC (policy fields toward the embedded manifest; legacy user grants retired)",
			"namespace", r.Namespace, "retiredUserGrants", retired)
	}
	return nil
}

// sccMembershipFields are the top-level SCC keys the policy
// convergence never copies wholesale: identity, and the membership
// lists.  users is this step's own retirement target; groups and
// serviceAccounts stay administrator-owned records (issue #556: the
// operator is no longer a writer of SCC membership at all).
var sccMembershipFields = []string{"apiVersion", "kind", "metadata", "users", "groups", "serviceAccounts"}

// convergeSCC moves updated (a copy of existing) toward the embedded
// SCC manifest: every declared policy field that existing does not
// already satisfy is set from the manifest, metadata is merged (the
// admin's labels/annotations survive), and retired fields
// (fieldownership.go) are removed so the merge patch spells them as
// null.  Null/empty declarations carry no intent — equality.go's
// rule — so the manifest's `priority:` stays exactly as an
// administrator set it.
func convergeSCC(existing, updated, wanted *unstructured.Unstructured) error {
	updated.SetLabels(merge(existing.GetLabels(), wanted.GetLabels()))
	updated.SetAnnotations(merge(existing.GetAnnotations(), wanted.GetAnnotations()))
	for field, want := range wanted.Object {
		if slices.Contains(sccMembershipFields, field) {
			continue
		}
		if unsetToNil(want) == nil {
			continue
		}
		if declaredIn(want, existing.Object[field]) {
			continue
		}
		updated.Object[field] = want
	}
	return pruneRetired(wanted, updated)
}

// legacyDriverGrant reports whether a users-list entry is one of the
// membership records this operator's earlier releases wrote into the
// kubusan-node SCC (issue #556): a service-account principal named
// after one of the two node workloads.  The match is by SA NAME in any
// namespace — the old reconciler always wrote its CURRENT install
// namespace, so a moved install's stale entries carry the old name and
// retire with the first pass in the new one.  The driver-SA names are
// the boundary: every other principal on this kubusan-owned SCC is
// somebody else's record (an administrator's user, group or account)
// and survives untouched; an admin who deliberately wants direct
// membership for a node-shaped account uses a differently named
// principal or their own SCC.
func legacyDriverGrant(principal string) bool {
	const prefix = "system:serviceaccount:"
	if !strings.HasPrefix(principal, prefix) {
		return false
	}
	i := strings.LastIndexByte(principal, ':')
	if i < 0 || i == len(principal)-1 {
		return false
	}
	return slices.Contains(DriverServiceAccounts, principal[i+1:])
}

// findSCC returns the SecurityContextConstraints operand of the desired
// set (the spec ensureNodeSCC creates from), or nil when the set
// carries none.
func findSCC(objs []*unstructured.Unstructured) *unstructured.Unstructured {
	for _, o := range objs {
		if o.GetKind() == sccKind {
			return o
		}
	}
	return nil
}

// apply creates or updates one operand with CreateOrUpdate semantics:
// missing → create (with the ManagedLabel marker); present with marker →
// update toward the embedded spec; present without marker → leave to its
// owner (adoption matrix).  A marked operand that already carries the
// desired content is not written at all (issue #326, see equality.go).
func (r *Reconciler) apply(ctx context.Context, desired *unstructured.Unstructured) error {
	logger := log.FromContext(ctx).WithName("operand-reconciler").WithValues(
		"operand", desired.GetKind()+"/"+desired.GetName())

	target := desired.DeepCopy()
	if ns := target.GetNamespace(); ns == "" && isNamespacedKind(target.GetKind()) {
		target.SetNamespace(r.Namespace)
	}
	// Parse the retirement annotation up front, on the create path
	// too: a malformed path is a build bug in the manifest set (the
	// manifests are generated content), so it must fail loudly on
	// every pass and every path, never half-apply the operand it
	// documents (issue #556, fieldownership.go).
	if _, err := retiredFields(target); err != nil {
		return err
	}

	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(target.GroupVersionKind())
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(target), existing)
	if apierrors.IsNotFound(err) {
		labels := target.GetLabels()
		if labels == nil {
			labels = map[string]string{}
		}
		labels[ManagedLabel] = ManagedValue
		target.SetLabels(labels)
		if err := r.Client.Create(ctx, target); err != nil {
			if apierrors.IsAlreadyExists(err) {
				// Created between Get and Create; next pass updates it.
				return nil
			}
			return err
		}
		logger.Info("created operand")
		return nil
	}
	if err != nil {
		return err
	}

	if existing.GetLabels()[ManagedLabel] != ManagedValue {
		logger.Info("operand exists without the kubusan.io/managed marker; "+
			"leaving it to its installer (kustomize or manual apply) — "+
			"delete it to have the operator adopt it",
			"namespace", target.GetNamespace())
		return nil
	}

	// The operator owns this object: move it toward the embedded spec.
	// Metadata is merged (labels/annotations an admin added survive);
	// everything else — spec, rules, driver, deletionPolicy — is the
	// generated truth of this release.
	updated := target.DeepCopy()
	updated.SetResourceVersion(existing.GetResourceVersion())
	updated.SetLabels(merge(existing.GetLabels(), target.GetLabels()))
	updated.SetAnnotations(merge(existing.GetAnnotations(), target.GetAnnotations()))
	// A field a previous release declared and this release explicitly
	// retired (fieldownership.go) is drift the comparator cannot see —
	// undeclared live data is not compared, so without this check the
	// removal would wait for some unrelated field to drift and only
	// drop non-deterministically with that write (issue #556).  The
	// Update below replaces the whole object, which carries the
	// removal out deterministically.
	retiredDrift, err := retiredPresent(target, existing)
	if err != nil {
		return fmt.Errorf("checking retired fields: %w", err)
	}
	if !retiredDrift && operandUpToDate(existing, updated) {
		// Nothing this pass owns differs from what is stored: skip the
		// write (issue #326).  The no-op still costs a full write plus
		// the admission chain behind it, once per operand per pass —
		// on a cluster whose webhooks count writes, that was most of
		// this reconciler's API traffic.  See equality.go for what
		// "differs" means and what it deliberately does not cover.
		logger.V(1).Info("operand already current; no write needed")
		return nil
	}
	if err := r.Client.Update(ctx, updated); err != nil {
		if apierrors.IsInvalid(err) {
			// Immutable field (e.g. CSIDriver.spec.attachRequired,
			// DaemonSet .spec.selector): retrying cannot help.  Loud log,
			// no fast-retry storm.
			logger.Error(err, "operand drift touches an immutable field; "+
				"an administrator must delete the object to let the operator recreate it")
			return nil
		}
		return err
	}
	logger.V(1).Info("updated operand")
	return nil
}

func merge(existing, desired map[string]string) map[string]string {
	out := make(map[string]string, len(existing)+len(desired))
	for k, v := range existing {
		out[k] = v
	}
	for k, v := range desired {
		out[k] = v
	}
	return out
}

// resourcePresent reports whether the served resources of groupVersion
// include resource.  A group/version the cluster does not serve is not an
// error, it is simply absent: client-go signals that either as a typed
// ErrGroupDiscoveryFailed (aggregated API down), a NotFound status, or a
// plain "not found" error from the cached discovery helper.  Anything
// else is a genuine error the caller must retry.
func resourcePresent(presence APIPresence, groupVersion, resource string) (bool, error) {
	list, err := presence.ServerResourcesForGroupVersion(groupVersion)
	if err != nil {
		if discovery.IsGroupDiscoveryFailedError(err) ||
			apierrors.IsNotFound(err) ||
			strings.Contains(err.Error(), "not found") {
			return false, nil
		}
		return false, err
	}
	return slices.ContainsFunc(list.APIResources,
		func(r metav1.APIResource) bool { return r.Name == resource }), nil
}
