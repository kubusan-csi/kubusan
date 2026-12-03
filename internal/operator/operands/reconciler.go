// SPDX-License-Identifier: Apache-2.0

package operands

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/discovery"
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

	// privilegedSCC is the OpenShift SecurityContextConstraint the node
	// driver pods need (privileged + hostPID).  The reconciler grants it
	// to them before creating the workloads: pods without it would sit in
	// CreateContainerConfigError (ocp4bm UAT finding), and SCC admission
	// is checked at pod creation, so a grant racing the DaemonSets from
	// the same pass is too late.  The two CSV deployments (the operator
	// itself, the CSI controller plugin) are restricted since the
	// self-service install and are deliberately NOT granted: they must
	// be admitted by restricted-v2.
	privilegedSCC = "privileged"

	// sccAPIGroupVersion is where the SCC API lives.  The RBAC `use`
	// rules reference it under both group spellings (see
	// deploy/kubernetes/rbac/operand_bootstrap.yaml); the object itself
	// lives in security.openshift.io/v1.
	sccAPIGroupVersion = "security.openshift.io/v1"
	sccResource        = "securitycontextconstraints"

	snapshotGroupVersion    = "snapshot.storage.k8s.io/v1"
	snapshotClassResource   = "volumesnapshotclasses"
	volumeSnapshotClassKind = "VolumeSnapshotClass"
	clusterRoleKind         = "ClusterRole"
	priorityClassKind       = "PriorityClass"
	daemonSetKind           = "DaemonSet"
	csiDriverKind           = "CSIDriver"
	privilegedPSALabelValue = "privileged"
)

// ReconcileInterval is the cadence of a successful pass; RetryInterval the
// faster cadence after a failed one (a missing snapshot CRD or a lagging
// SCC write should converge quickly).
const (
	ReconcileInterval = 60 * time.Second
	RetryInterval     = 10 * time.Second
)

// DriverServiceAccounts are the service accounts of the two privileged
// node workloads; the privileged SCC is granted to them on OpenShift.
// The names match deploy/kubernetes (and the CSV permissions OLM derives
// from it, which carry the RBAC `use` rule for the same accounts).  The
// operator's own service accounts are not on the list: their pods are
// restricted since the self-service install, and a `use` grant would
// make SCC admission prefer the privileged SCC for them.
var DriverServiceAccounts = []string{
	"node-controller-manager",
	"csi-node-plugin",
}

// applyOrder fixes what is created before what: the PriorityClass
// first because the DaemonSet pod templates reference it and pod
// creation fails while it is missing; the view role and the CSIDriver
// are cheap prerequisites; the DaemonSets must only come after the SCC
// grants (enforced in Reconcile before this loop); the snapshot class
// last because it depends on externally installed CRDs.
var applyOrder = []string{priorityClassKind, clusterRoleKind, csiDriverKind,
	daemonSetKind, volumeSnapshotClassKind}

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

// Reconcile runs one level-triggered pass.  Order matters (ocp4bm UAT):
// PSA labels first, then the privileged SCC grants, then the workloads.
// It continues past individual operand failures and returns the joined
// errors, so one flaky step does not hide progress on the others.
func (r *Reconciler) Reconcile(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("operand-reconciler")

	var errs []error
	if err := r.ensureNamespace(ctx); err != nil {
		// Without the privileged PSA labels the privileged node pods -
		// the operand DaemonSets - are rejected at admission, so the rest
		// of the pass cannot succeed; report and retry.
		return fmt.Errorf("ensuring namespace %q PSA labels: %w", r.Namespace, err)
	}
	if err := r.grantPrivilegedSCC(ctx); err != nil {
		// Same reasoning: pods created now would fail SCC admission and
		// the DaemonSet rollout would CrashLoop until the next grant.
		return fmt.Errorf("granting the %q SCC: %w", privilegedSCC, err)
	}

	for _, desired := range r.desired() {
		kind := desired.GetKind()
		if kind == volumeSnapshotClassKind {
			present, err := resourcePresent(r.APIPresence, snapshotGroupVersion, snapshotClassResource)
			if err != nil {
				errs = append(errs, fmt.Errorf("checking %s availability: %w", snapshotGroupVersion, err))
				continue
			}
			if !present {
				logger.Info("external-snapshotter CRDs are not installed yet; "+
					"deferring the VolumeSnapshotClass (retried next pass)",
					"groupVersion", snapshotGroupVersion)
				continue
			}
		}
		if err := r.apply(ctx, desired); err != nil {
			errs = append(errs, fmt.Errorf("%s %q: %w", kind, desired.GetName(), err))
		}
	}
	return errors.Join(errs...)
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
func (r *Reconciler) ensureNamespace(ctx context.Context) error {
	ns := &unstructured.Unstructured{}
	ns.SetGroupVersionKind(coreNamespaceGVK())
	if err := r.Client.Get(ctx, client.ObjectKey{Name: r.Namespace}, ns); err != nil {
		return err
	}
	labels := ns.GetLabels()
	patch := client.MergeFrom(ns.DeepCopy())
	changed := false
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

// grantPrivilegedSCC adds the node driver service accounts to the users
// of the privileged SCC - the explicit grant that `oc adm policy
// add-scc-to-user privileged -z ... -n <ns>` performs, so admins see the
// principals where they expect them.  The RBAC `use` rules the CSV
// derives from deploy/kubernetes/rbac/operand_bootstrap.yaml are the
// primary mechanism for those same accounts; this is the belt.  The
// operator grants the SCC without using it itself: the operand-bootstrap
// rules carry `escalate` for this one named SCC (see that file for why
// the operator's own service accounts must not be able to `use` it).
// Skipped quietly on clusters without the SCC API.
//
// The users list is a SHARED resource: cluster administrators (and
// other automation) edit it concurrently.  A plain merge patch applies
// unconditionally, so a read-modify-write that raced an administrator's
// change would silently drop the users they added in the gap.  The fix
// is the upstream optimistic-concurrency idiom: patch with a
// resourceVersion precondition (MergeFromWithOptimisticLock) and retry
// the whole Get→merge→Patch on Conflict, so every attempt merges into
// the freshly read list (finding N15).
func (r *Reconciler) grantPrivilegedSCC(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("operand-reconciler")
	present, err := resourcePresent(r.APIPresence, sccAPIGroupVersion, sccResource)
	if err != nil {
		return err
	}
	if !present {
		logger.V(1).Info("no SecurityContextConstraints API (not OpenShift?); skipping SCC grants")
		return nil
	}

	logger = logger.WithValues("scc", privilegedSCC)
	key := client.ObjectKey{Name: privilegedSCC}
	var added int
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj := newSCC()
		if err := r.Client.Get(ctx, key, obj); err != nil {
			return err
		}
		users, _, err := unstructured.NestedStringSlice(obj.Object, "users")
		if err != nil {
			return fmt.Errorf("reading SCC users: %w", err)
		}
		desired := append([]string(nil), users...)
		for _, sa := range DriverServiceAccounts {
			principal := fmt.Sprintf("system:serviceaccount:%s:%s", r.Namespace, sa)
			if !slices.Contains(desired, principal) {
				desired = append(desired, principal)
			}
		}
		if slices.Equal(users, desired) {
			added = 0
			return nil
		}
		patch := client.MergeFromWithOptions(obj.DeepCopy(),
			client.MergeFromWithOptimisticLock{})
		if err := unstructured.SetNestedStringSlice(obj.Object, desired, "users"); err != nil {
			return err
		}
		if err := r.Client.Patch(ctx, obj, patch); err != nil {
			return err
		}
		added = len(desired) - len(users)
		return nil
	})
	if apierrors.IsNotFound(err) {
		logger.Info("SCC API is present but the privileged SCC does not exist; skipping grants")
		return nil
	}
	if err != nil {
		return err
	}
	if added > 0 {
		logger.Info("granted the privileged SCC to the driver service accounts",
			"namespace", r.Namespace, "added", added)
	}
	return nil
}

// apply creates or updates one operand with CreateOrUpdate semantics:
// missing → create (with the ManagedLabel marker); present with marker →
// update toward the embedded spec; present without marker → leave to its
// owner (adoption matrix).
func (r *Reconciler) apply(ctx context.Context, desired *unstructured.Unstructured) error {
	logger := log.FromContext(ctx).WithName("operand-reconciler").WithValues(
		"operand", desired.GetKind()+"/"+desired.GetName())

	target := desired.DeepCopy()
	if ns := target.GetNamespace(); ns == "" && isNamespacedKind(target.GetKind()) {
		target.SetNamespace(r.Namespace)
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
