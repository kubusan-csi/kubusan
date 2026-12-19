// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/discovery"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/internal/common/config"
)

// The console plugin enabler (issue #356): where an OpenShift Console
// exists, the operator stands up the pieces the Console needs to offer
// the KubuSanStorage create form backed by the device inventory -
// ServiceAccount, Service (with the serving-cert injection
// annotation), Deployment and the ConsolePlugin resource that defines
// the plugin.  Activation is a separate step: the Console only serves
// plugins named in spec.plugins of the cluster Console operator
// config (consoles.operator.openshift.io/v1 "cluster"), so the enabler
// appends "kubusan" to that list as the last step of every pass
// (ensureEnabledInConsole).  Where no console exists, it does nothing.
//
// Why an operator reconciler instead of static manifests: the
// ConsolePlugin API (console.openshift.io/v1) does not exist on plain
// Kubernetes, and an owner of record must not fail on that.  The same
// argument the operand reconciler uses for the monitoring kinds
// (internal/operator/operands gatedResources) applies to all four
// objects at once here - they are only wanted together with the
// console anyway - which makes this enabler the single owner of the
// whole set on both install paths (kustomize runs the same
// cluster-controller-manager).  Consequences worth spelling out:
//   - the bundle never carries them (no CSV representation for a
//     gated CR), so the enabler also creates the ServiceAccount it
//     runs the plugin pod under; the kustomize base carries the same
//     ServiceAccount declaratively (deploy/kubernetes/console-plugin)
//     for visibility and uninstall, and create-if-missing makes the
//     two paths idempotent twins;
//   - the plugin image is this operator's own image (same binary, new
//     flavor), resolved per pass from the cluster-controller-manager
//     Deployment - so an operator upgrade moves the plugin pod to the
//     matching asset set without a second image to release.
//
// Ownership uses server-side apply under a dedicated field manager;
// the Console's own controllers may co-own status, which we never
// touch.  The single exception is the Console operator config itself:
// the CVO co-owns its spec.plugins activation list, so that one write
// is a surgical merge patch (see ensureEnabledInConsole).
const (
	// consolePluginFieldOwner is the SSA field manager name.
	consolePluginFieldOwner = "kubusan-console-plugin-enabler"

	// Names of the four objects.  The Deployment/Service/secret names
	// follow the component prefix; the ConsolePlugin is a cluster-wide
	// singleton named after the product.
	consolePluginCRName             = "kubusan"
	consolePluginComponentName      = "kubusan-console-plugin"
	consolePluginServiceAccount     = "console-plugin"
	consolePluginServingCertName    = "kubusan-console-plugin-serving-cert"
	servingCertSecretNameAnnotation = "service.beta.openshift.io/serving-cert-secret-name" //nolint:gosec // G101: OpenShift annotation key, not a credential
	consoleOperatorDeploymentName   = "cluster-controller-manager"

	// consoleAPIGroupVersion gates the whole feature: no such group
	// (plain Kubernetes) means nothing to enable, and no error either.
	consoleAPIGroupVersion = "console.openshift.io/v1"
	consolePluginResource  = "consoleplugins"

	// The cluster Console operator config whose spec.plugins list is
	// the actual activation record (verified live on 4.22, issue #356
	// follow-up): the ConsolePlugin CR alone defines the backend but
	// stays invisible to the Console until its name joins this list.
	consoleOperatorAPIVersion = "operator.openshift.io/v1"
	consoleOperatorKind       = "Console"
	consoleOperatorCRName     = "cluster"

	// consolePluginListenPort must match the consoleplugin flavor's
	// DefaultAddress; consolePluginServicePort is the port the console
	// (and the ConsolePlugin backend) talks to, the Service mapping it
	// to the container port.  The ConsolePlugin's backend.service.port
	// therefore carries the SERVICE port, as the verified 4.22 lab
	// reference (advanced-cluster-management) does.
	consolePluginListenPort  = int32(9443)
	consolePluginServicePort = int32(443)

	// shutdownReleaseTimeout bounds the uninstall-release write of
	// issue #469 (see releaseOnShutdown): the kubelet grace is 30 s,
	// the manager gives Runnables the same window; 20 s leaves the
	// rest to the other shutdown hooks.
	shutdownReleaseTimeout = 20 * time.Second

	// Cadences: after an applied pass and while the console API is
	// absent the same leisurely 5 minutes (level-triggered SSA makes
	// "someone deleted it" converge within one interval, and the skip
	// case must produce no requeue storm); errors retry sooner.
	consolePluginPassInterval  = 5 * time.Minute
	consolePluginRetryInterval = 60 * time.Second

	// ConsolePluginImageEnvVar overrides the operator-image lookup
	// (emergency/dev builds; same idea as RELATED_IMAGE_KUBUSAN for
	// the operands, issue #226).
	ConsolePluginImageEnvVar = "KUBUSAN_CONSOLE_PLUGIN_IMAGE"

	// consoleIntegrationAnnotation is the RETIRED release marker of
	// the reversed issue #469 semantics.  That design stamped
	// (since #508: as "released/<deployment-uid>") this annotation on
	// the operator's own ServiceAccount when the LAST KubuSanStorage CR
	// was deleted, and the enabler stayed down while the stamp matched
	// - so that a teardown starting at the manifests, where RBAC dies
	// before the Deployment and no hook can write (see
	// releaseOnShutdown), still left no dangling plugin behind.
	//
	// Issue #517 reversed that release, live-confirmed twice across the
	// v0.25.x UAT rounds: deleting the last CR removes exactly the UX
	// needed to create replacement storage - the KubuSAN nav page and
	// its wizard go down with the CR, OperatorHub's "Create" lands on
	// the generic CRD form, and re-arming needs a CLI marker deletion
	// plus a rollout restart.  Zero KubuSanStorage CRs is a NORMAL
	// empty state (the KubuSAN page answers it with the create CTA),
	// so the integration now stays armed for the operator's entire
	// lifetime and releases only with the operator itself - the
	// shutdown hook plus the documented manual belt (docs/5-operator.md
	// "Removing it").  With the behavior gone, the marker grammar
	// (released/enabled/released/<uid>) is gone too: an upgrading
	// install may still carry a leftover annotation - the v0.25.0
	// acceptance round proved the ServiceAccount survives an uninstall -
	// and it decides NOTHING here.  The pass always (re)arms;
	// clearStaleConsoleIntegrationMarker retires the leftover value
	// opportunistically so admins, who inspect this ServiceAccount
	// during exactly these acceptance rounds, see an honest object.
	consoleIntegrationAnnotation = "kubusan.io/console-integration" //nolint:gosec // G101: annotation key, not a credential
	consoleIntegrationMarkerName = "cluster-controller-manager"
)

// The enabler also releases the plugin on uninstall shutdown (issue
// #469), which needs delete on its own ConsolePlugin CR.
// +kubebuilder:rbac:groups=console.openshift.io,resources=consoleplugins,verbs=create;patch;delete
// Activation of the plugin edits the CVO-owned cluster Console operator
// config: read the activation list, append our name (ensureEnabledIn-
// Console).  Never create: the CR belongs to the CVO and may legitimately
// be absent off OpenShift.
// +kubebuilder:rbac:groups=operator.openshift.io,resources=consoles,verbs=get;patch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;create;patch,namespace=kubusan-system
// +kubebuilder:rbac:groups="",resources=services,verbs=create;patch,namespace=kubusan-system
// The plugin's own ServiceAccount needs only create;patch (SSA) - the
// plugin holds no cluster permissions by design, so there is nothing
// further to grant and no RBAC creation here.  get and patch also
// serve the retired console-integration marker of issue #469 on the
// operator's own ServiceAccount, which the enabler clears but never
// reads for a decision (issue #517).
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;create;patch,namespace=kubusan-system

// consoleAPIPresence is the discovery slice this enabler needs (the
// same shape the operand reconciler defines; kept local to avoid a
// dependency between the two gate sites).
type consoleAPIPresence interface {
	ServerResourcesForGroupVersion(groupVersion string) (*metav1.APIResourceList, error)
}

// ConsolePluginEnabler is a leader-elected poller Runnable: it drives
// the four plugin objects toward the desired state with SSA and never
// returns until ctx ends.  Polling instead of a watch: the ConsolePlugin
// API may not exist at startup (plain Kubernetes), where a typed or
// even unstructured informer cannot even be constructed; the objects
// are static, so a 5-minute drift pass plus the discovery re-check is
// the honest minimum, and a re-discovery watch would add machinery
// without catching materially more.
type ConsolePluginEnabler struct {
	// Client talks to the API server directly (no cache): the
	// ConsolePlugin is cluster-scoped (outside the manager's
	// namespaced cache) and drift must be read from the source of
	// truth.
	Client client.Client
	// APIPresence answers whether the console API exists.
	APIPresence consoleAPIPresence
	// Namespace is the operator namespace (WATCH_NAMESPACE): all names
	// except the ConsolePlugin itself live there.
	Namespace string
	// Image overrides the operator-image lookup; empty reads
	// ConsolePluginImageEnvVar, then the live
	// cluster-controller-manager Deployment.
	Image string
	// consoleCRMissingLogged keeps the "console operator CR not found"
	// notice to one line per process (Start drives pass serially from
	// a single goroutine, so no synchronisation is needed).
	consoleCRMissingLogged bool
	// activationPending reports that the object set is applied but
	// the console activation is deferred because the plugin backend
	// does not serve yet (issue #531).  Start ticks at the retry
	// interval while it is set - no error, just no idle 5-minute
	// sleep in front of a cold image pull.
	activationPending bool
	// activationWaitLogged keeps the deferral notice to one line per
	// wait episode so the minutes of a cold pull stay readable.
	activationWaitLogged bool
}

var _ interface {
	Start(ctx context.Context) error
} = &ConsolePluginEnabler{}

// SetUpConsolePluginEnabler registers the enabler with the cluster
// controller manager (both install paths run it; it self-disables
// where the console API is absent).
func SetUpConsolePluginEnabler(mgr ctrl.Manager) error {
	cl, err := client.New(mgr.GetConfig(), client.Options{Scheme: config.Scheme})
	if err != nil {
		return err
	}
	disc, err := discovery.NewDiscoveryClientForConfig(mgr.GetConfig())
	if err != nil {
		return err
	}
	return mgr.Add(&ConsolePluginEnabler{
		Client:      cl,
		APIPresence: disc,
		Namespace:   config.Namespace,
		Image:       os.Getenv(ConsolePluginImageEnvVar),
	})
}

// Start runs one pass, then one per pass interval (retry interval
// after errors), until ctx ends.  Errors are logged, never fatal: a
// broken pass must not take the whole operator down over a nicety.
func (e *ConsolePluginEnabler) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("console-plugin-enabler")
	skipLogged := false
	interval := time.Duration(0)
	for {
		applied, err := e.pass(ctx)
		switch {
		case err != nil:
			logger.Error(err, "console plugin pass failed, retrying early",
				"retryIn", consolePluginRetryInterval.String())
			interval = consolePluginRetryInterval
		case !applied:
			if !skipLogged {
				// The common case on plain Kubernetes: say it once,
				// then stay quiet while re-checking discovery.
				logger.Info("no console.openshift.io/v1 ConsolePlugin API; "+
					"console plugin disabled (re-checked periodically, no action taken)",
					"groupVersion", consoleAPIGroupVersion)
				skipLogged = true
			}
			interval = consolePluginPassInterval
		case applied && e.activationPending:
			// Fresh-install window (issue #531): the objects
			// are applied, only the activation waits for the
			// backend to serve.  Tick at the retry interval
			// to append the name on the first pass that sees
			// a Ready replica - and keep it out of the error
			// log: deferring is the healthy state here.
			interval = consolePluginRetryInterval
		default:
			skipLogged = false
			interval = consolePluginPassInterval
		}
		select {
		case <-ctx.Done():
			e.releaseOnShutdown(logger)
			return nil
		case <-time.After(interval):
		}
	}
}

// pass runs one ensure cycle.  The bool reports whether the console
// API was present (and the objects ensured or attempted).
func (e *ConsolePluginEnabler) pass(ctx context.Context) (bool, error) {
	present, err := consoleAPIPresent(e.APIPresence)
	if err != nil {
		return false, fmt.Errorf("checking %s availability: %w", consoleAPIGroupVersion, err)
	}
	if !present {
		return false, nil
	}
	// Issue #517: the plugin is ensured whenever this pass runs, full
	// stop.  A running enabler means a running operator, and an
	// installed operator serves the console integration - a zero
	// KubuSanStorage cluster is the empty state the KubuSAN page is
	// built for (it offers the create flow), not a reason to tear the
	// wizard down.  The pre-#517 marker read that stood the plugin down
	// here is gone; a leftover annotation decides nothing and is
	// cleared on the way below.
	image, err := e.resolveImage(ctx)
	if err != nil {
		return true, err
	}
	var errs []error
	for _, obj := range e.desired(image) {
		if err := e.Client.Patch(ctx, obj, client.Apply,
			client.FieldOwner(consolePluginFieldOwner), client.ForceOwnership); err != nil {
			errs = append(errs, fmt.Errorf("applying %s/%s: %w",
				obj.GetObjectKind().GroupVersionKind().Kind, obj.GetName(), err))
		}
	}
	// Activation last, and only over a cleanly applied object set:
	// listing the plugin while its ConsolePlugin CR or backend failed
	// to apply would hand the console-operator a dangling entry to log
	// about until the next pass fixes the set.  The early retry
	// interval then re-runs the whole sequence.
	if len(errs) == 0 {
		if err := e.ensureEnabledInConsole(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	// Housekeeping for the reversed #469 semantics, best-effort: it
	// never gates anything above and must never fail the pass.
	clearStaleConsoleIntegrationMarker(ctx, e.Client, e.Namespace)
	return true, errors.Join(errs...)
}

// ensureEnabledInConsole appends "kubusan" to spec.plugins of the
// cluster Console operator config (consoles.operator.openshift.io/v1
// "cluster"), which is what actually activates the plugin: the 4.22
// lab proved the Console ignores a mere ConsolePlugin CR until its
// name joins that list (console-config then gains the plugin__kubusan
// key and proxy, and the Console rolls).
//
// Merge patch, not SSA: the Console CR belongs to the CVO, and its
// spec.plugins list is co-owned by every plugin an administrator (or
// another operator) has enabled.  SSA would have us claim the whole
// list under our field manager — deleting entries we never added the
// moment they appear in another owner's apply, and fighting the CVO
// over spec otherwise.  A read-modify-write JSON merge patch of the
// observed list plus our name preserves foreign entries and their
// order, touches nothing else in spec, and re-runs are no-ops once
// the name is present.  The millisecond GET→PATCH window can in
// theory drop a concurrent foreign append; the level-triggered pass
// (and the other owner's own reconcile) re-converge, so no extra
// machinery is warranted.
//
// The append is readiness-gated (issue #531): a fresh install pulls
// the plugin image for minutes (measured 2m32s for 374 MB), and the
// console fetches /plugin-manifest.json the moment the name lands -
// every fetch before the pod serves is a visible "plugin without
// status" window in the UI.  Listing the plugin only once the
// Deployment reports a Ready replica makes the KubuSAN nav item
// appear exactly when the wizard behind it works.  Once the name IS
// present (upgrade rollouts, pod restarts) there is no re-gating and
// no un-listing: the console polls back to 200 on its own.
//
// The CR is CVO-managed and may be absent (non-OCP clusters where
// the discovery gate still passed): that reads as "plugin stays
// disabled" — one log line, never a create, never an error, and
// never a pending fast-retry either.
// backendServing reports whether the plugin Deployment has at least
// one Ready replica - its readiness probe is a TLS GET against the
// plugin port, so Ready means the manifest endpoint answers.  A
// missing Deployment reads as "not serving, no error": the SSA earlier
// in the same pass has just created it.
func (e *ConsolePluginEnabler) backendServing(ctx context.Context) (bool, error) {
	dep := &appsv1.Deployment{}
	key := client.ObjectKey{Namespace: e.Namespace, Name: consolePluginComponentName}
	if err := e.Client.Get(ctx, key, dep); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("reading plugin Deployment %s/%s for activation gating: %w",
			e.Namespace, consolePluginComponentName, err)
	}
	return dep.Status.ReadyReplicas >= 1, nil
}

func (e *ConsolePluginEnabler) ensureEnabledInConsole(ctx context.Context) error {
	logger := log.FromContext(ctx)
	console := &unstructured.Unstructured{}
	console.SetAPIVersion(consoleOperatorAPIVersion)
	console.SetKind(consoleOperatorKind)
	key := client.ObjectKey{Name: consoleOperatorCRName}
	if err := e.Client.Get(ctx, key, console); err != nil {
		if apierrors.IsNotFound(err) {
			if !e.consoleCRMissingLogged {
				logger.Info("console operator CR not found; plugin remains disabled",
					"apiVersion", consoleOperatorAPIVersion, "name", consoleOperatorCRName)
				e.consoleCRMissingLogged = true
			}
			return nil
		}
		return fmt.Errorf("reading %s %s for plugin activation: %w",
			consoleOperatorAPIVersion, consoleOperatorCRName, err)
	}
	plugins, _, err := unstructured.NestedStringSlice(console.Object, "spec", "plugins")
	if err != nil {
		return fmt.Errorf("reading spec.plugins of %s %s: %w",
			consoleOperatorKind, consoleOperatorCRName, err)
	}
	if slices.Contains(plugins, consolePluginCRName) {
		e.activationPending = false
		return nil
	}
	// Issue #531: do not activate a backend that cannot serve yet -
	// see the function doc for the measured fresh-install window this
	// closes.  The flag hands the faster cadence to Start.
	serving, err := e.backendServing(ctx)
	if err != nil {
		return err
	}
	if !serving {
		e.activationPending = true
		if !e.activationWaitLogged {
			logger.Info("plugin backend not serving yet; console activation deferred",
				"deployment", consolePluginComponentName)
			e.activationWaitLogged = true
		}
		return nil
	}
	e.activationPending = false
	e.activationWaitLogged = false
	updated := append(plugins, consolePluginCRName)
	original := console.DeepCopy()
	if err := unstructured.SetNestedStringSlice(console.Object, updated, "spec", "plugins"); err != nil {
		return fmt.Errorf("building spec.plugins patch: %w", err)
	}
	if err := e.Client.Patch(ctx, console, client.MergeFrom(original)); err != nil {
		return fmt.Errorf("adding %q to spec.plugins of %s %s: %w",
			consolePluginCRName, consoleOperatorAPIVersion, consoleOperatorCRName, err)
	}
	logger.Info("enabled console plugin: appended name to console operator spec.plugins",
		"plugin", consolePluginCRName)
	return nil
}

// consoleAPIPresent reports whether the cluster serves
// console.openshift.io/v1 consoleplugins; a missing group reads as
// absent, not as an error.
func consoleAPIPresent(presence consoleAPIPresence) (bool, error) {
	list, err := presence.ServerResourcesForGroupVersion(consoleAPIGroupVersion)
	if err != nil {
		if discovery.IsGroupDiscoveryFailedError(err) ||
			apierrors.IsNotFound(err) ||
			strings.Contains(err.Error(), "not found") {
			return false, nil
		}
		return false, err
	}
	return slices.ContainsFunc(list.APIResources,
		func(r metav1.APIResource) bool { return r.Name == consolePluginResource }), nil
}

// resolveImage returns the image for the plugin container: this
// operator's own image, per pass, so an operator upgrade re-points
// the plugin pod at the asset set compiled into the new binary.
func (e *ConsolePluginEnabler) resolveImage(ctx context.Context) (string, error) {
	if e.Image != "" {
		return e.Image, nil
	}
	dep := &appsv1.Deployment{}
	key := client.ObjectKey{Namespace: e.Namespace, Name: consoleOperatorDeploymentName}
	if err := e.Client.Get(ctx, key, dep); err != nil {
		return "", fmt.Errorf("reading operator deployment %s for the plugin image: %w", key, err)
	}
	for _, c := range dep.Spec.Template.Spec.Containers {
		if c.Name == "manager" && c.Image != "" {
			return c.Image, nil
		}
	}
	return "", fmt.Errorf("deployment %s has no manager container image", key)
}

// consolePluginSelectorLabels is the Deployment selector (immutable
// once created, so these labels are load-bearing and fixed).
func consolePluginSelectorLabels() map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":      "kubusan",
		"app.kubernetes.io/component": "console-plugin",
	}
}

// desired builds the full object set the enabler owns, in dependency
// order (ServiceAccount before the pod that names it, Service before
// the ConsolePlugin that points at it, Deployment with the secret the
// Service annotation will provision).  Pure builders keep the unit
// tests honest.
func (e *ConsolePluginEnabler) desired(image string) []client.Object {
	return []client.Object{
		consolePluginServiceAccountObj(e.Namespace),
		consolePluginServiceObj(e.Namespace),
		consolePluginDeploymentObj(e.Namespace, image),
		consolePluginCRObj(e.Namespace),
	}
}

func consolePluginServiceAccountObj(namespace string) *corev1.ServiceAccount {
	return &corev1.ServiceAccount{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      consolePluginServiceAccount,
			Namespace: namespace,
			Labels:    consolePluginSelectorLabels(),
		},
	}
}

func consolePluginServiceObj(namespace string) *corev1.Service {
	return &corev1.Service{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      consolePluginComponentName,
			Namespace: namespace,
			Labels:    consolePluginSelectorLabels(),
			Annotations: map[string]string{
				// The OpenShift service CA signs a serving cert into
				// this secret; the console-plugin flavor waits for
				// and reloads it (internal/consoleplugin).
				servingCertSecretNameAnnotation: consolePluginServingCertName,
			},
		},
		Spec: corev1.ServiceSpec{
			Selector: consolePluginSelectorLabels(),
			Ports: []corev1.ServicePort{{
				Name:       "https",
				Port:       consolePluginServicePort,
				TargetPort: intstr.FromInt32(consolePluginListenPort),
			}},
		},
	}
}

func consolePluginDeploymentObj(namespace, image string) *appsv1.Deployment {
	replicas := int32(1)
	return &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      consolePluginComponentName,
			Namespace: namespace,
			Labels:    consolePluginSelectorLabels(),
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: consolePluginSelectorLabels()},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: consolePluginSelectorLabels()},
				Spec: corev1.PodSpec{
					ServiceAccountName: consolePluginServiceAccount,
					Containers: []corev1.Container{{
						Name:  "plugin",
						Image: image,
						Args:  []string{"console-plugin"},
						Ports: []corev1.ContainerPort{{
							Name:          "https",
							ContainerPort: consolePluginListenPort,
						}},
						VolumeMounts: []corev1.VolumeMount{{
							Name:      "serving-cert",
							MountPath: "/var/serving-cert",
							ReadOnly:  true,
						}},
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								HTTPGet: &corev1.HTTPGetAction{
									Path:   "/healthz",
									Port:   intstr.FromInt32(consolePluginListenPort),
									Scheme: corev1.URISchemeHTTPS,
								},
							},
							InitialDelaySeconds: 5,
							PeriodSeconds:       10,
						},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("10m"),
								corev1.ResourceMemory: resource.MustParse("32Mi"),
							},
							Limits: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("100m"),
								corev1.ResourceMemory: resource.MustParse("64Mi"),
							},
						},
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{"ALL"},
							},
							SeccompProfile: &corev1.SeccompProfile{
								Type: corev1.SeccompProfileTypeRuntimeDefault,
							},
						},
					}},
					Volumes: []corev1.Volume{{
						Name: "serving-cert",
						VolumeSource: corev1.VolumeSource{
							Secret: &corev1.SecretVolumeSource{
								SecretName: consolePluginServingCertName,
							},
						},
					}},
				},
			},
		},
	}
}

// consolePluginCRObj builds the ConsolePlugin resource (OCP 4.22
// shape, verified live): the backend is the plugin Service, port is
// the SERVICE port, basePath "/" because the plugin serves its
// manifest at the root.  Correction from the live lab (issue #356
// follow-up): the earlier assumption that this resource's mere
// existence activates the plugin is wrong — the Console only loads
// plugins named in spec.plugins of the Console operator config; the
// enabler's ensureEnabledInConsole maintains that entry.  No
// contentSecurityPolicy entry is needed because the plugin only
// serves same-origin assets.
func consolePluginCRObj(namespace string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": consoleAPIGroupVersion,
		"kind":       "ConsolePlugin",
		"metadata": map[string]any{
			"name":   consolePluginCRName,
			"labels": toAnyMap(consolePluginSelectorLabels()),
		},
		"spec": map[string]any{
			"displayName": "KubuSAN",
			"backend": map[string]any{
				"type": "Service",
				"service": map[string]any{
					"name":      consolePluginComponentName,
					"namespace": namespace,
					"port":      int64(consolePluginServicePort),
					"basePath":  "/",
				},
			},
			"i18n": map[string]any{"loadType": "Preload"},
		},
	}}
}

// releaseOnShutdown drops the console integration when the process is
// being torn down because the OPERATOR itself is going away.  Since
// issue #517 reversed the release-on-last-CR semantics of issue #469,
// this hook is the operator's ONLY automatic release: the integration
// stays armed for the operator's whole lifetime, so deregistration can
// only ride on the operator's own teardown.  It covers the teardowns
// where the RBAC outlives the pod - namespace cascade, an OLM order
// that keeps permissions, a bare `kubectl delete deployment`.  The
// known honest gap, unchanged from #469's analysis: a teardown that
// starts at the manifests (`kubectl delete -k`) deletes the operator's
// own RBAC before its Deployment and leaves this hook nothing to write
// with; no in-operator mechanism can win that race from beyond its own
// process, so docs/5-operator.md "Removing it" and the test deployer
// carry the manual belt for exactly that case.
//
// The Deployment GET is what distinguishes the cases: a rollout
// (upgrade, config change) leaves the Deployment alive and only the
// pod moves - releasing there would fight the incoming pod for nothing
// and roll the Console twice per upgrade - while a deleted or
// terminating Deployment has no future pass to re-add anything, so
// releasing is exactly what keeps the Console clean.
//
// Best-effort by design: a racing RBAC teardown on a fast
// kustomize-delete stream (or an unreachable API) can make the write
// fail, and the manual belt above is then the recovery.
func (e *ConsolePluginEnabler) releaseOnShutdown(logger logr.Logger) {
	// The runnable ctx is already cancelled at this point; the write
	// runs on a fresh deadline within the kubelet grace.
	ctx, cancel := context.WithTimeout(context.Background(), shutdownReleaseTimeout)
	defer cancel()

	present, err := consoleAPIPresent(e.APIPresence)
	if err != nil || !present {
		return // plain Kubernetes never had the integration to release
	}
	dep := &appsv1.Deployment{}
	key := client.ObjectKey{Namespace: e.Namespace, Name: consoleOperatorDeploymentName}
	err = e.Client.Get(ctx, key, dep)
	if err == nil && dep.DeletionTimestamp.IsZero() {
		return // rollout: the operator lives on, keep the plugin warm
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return // cannot decide on a broken read, and cannot write either
	}
	if err := releaseConsoleIntegration(ctx, e.Client, logger); err != nil {
		logger.Error(err, "console plugin release on shutdown failed; "+
			"remove the ConsolePlugin, the dashboard ConfigMap and the console operator "+
			"spec.plugins entry manually (docs/5-operator.md, Uninstall)")
	}
}

// clearStaleConsoleIntegrationMarker retires a leftover release marker
// of the reversed issue #469 semantics from the operator's own
// ServiceAccount (named like its Deployment, issue #517).  The marker
// decides nothing any more - pass() ensures the full object set
// whatever it says, which is exactly the ghost acceptance issue #508
// needed and now satisfies unconditionally - but installs upgrading
// from v0.25.x can still carry one: the ServiceAccount survives an
// uninstall, and SSA re-arming it does not remove a foreign annotation.
// Clearing is opportunistic housekeeping: a broken read or write is
// one quiet line, retried next pass, and never a reason to fail the
// pass or to hold the plugin down - or up.  The GET here decides only
// whether a write is due, never what the enabler does; that is the
// whole point of #517.
func clearStaleConsoleIntegrationMarker(ctx context.Context, cl client.Client, namespace string) {
	logger := log.FromContext(ctx)
	sa := &corev1.ServiceAccount{}
	key := client.ObjectKey{Namespace: namespace, Name: consoleIntegrationMarkerName}
	if err := cl.Get(ctx, key, sa); err != nil {
		if !apierrors.IsNotFound(err) {
			logger.V(1).Info("stale console-integration marker unreadable; leaving it for the next pass",
				"error", err.Error())
		}
		return
	}
	value, stale := sa.Annotations[consoleIntegrationAnnotation]
	if !stale {
		return
	}
	original := sa.DeepCopy()
	delete(sa.Annotations, consoleIntegrationAnnotation)
	if err := cl.Patch(ctx, sa, client.MergeFrom(original)); err != nil {
		logger.V(1).Info("stale console-integration marker could not be cleared; retrying next pass",
			"error", err.Error(), "value", value)
		return
	}
	logger.Info("cleared the stale console-integration release marker of the reversed issue #469 semantics; "+
		"the console integration stays armed as long as the operator is installed",
		"value", value)
}

// releaseConsoleIntegration deletes the ConsolePlugin CR and the
// console dashboard ConfigMap and removes the plugin name from the
// Console operator's spec.plugins activation list. All steps treat
// "already gone" as success - the end state is what counts - and the
// activation write keeps the surgical patch discipline of
// ensureEnabledInConsole: only our own name leaves the list, foreign
// entries and their order survive untouched. On clusters without the
// console.openshift.io API every write reads as "nothing to release"
// (NoKindMatch), which keeps this callable from the storage-side
// teardown without a discovery round trip.
func releaseConsoleIntegration(ctx context.Context, cl client.Client, logger logr.Logger) error {
	cr := &unstructured.Unstructured{}
	cr.SetAPIVersion(consoleAPIGroupVersion)
	cr.SetKind("ConsolePlugin")
	cr.SetName(consolePluginCRName)
	if err := cl.Delete(ctx, cr); err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return fmt.Errorf("deleting ConsolePlugin %s: %w", consolePluginCRName, err)
	}
	// The dashboard ConfigMap is the console integration's other
	// out-of-namespace satellite (issue #495): the dashboard enabler
	// creates it wherever the console API exists, so releasing the
	// integration removes it here too - a released integration must
	// not leave Observe -> Dashboards advertising a product that is no
	// longer installed (docs/5 "Removing it" carried this as deliberate
	// admin cleanup precisely because nothing created it either; now
	// the same owner creates and releases it). The core v1 ConfigMap
	// always resolves, so "already gone" is NotFound, as everywhere.
	dashboard := &corev1.ConfigMap{}
	dashboard.SetNamespace(consoleDashboardNamespace)
	dashboard.SetName(consoleDashboardConfigMapName)
	if err := cl.Delete(ctx, dashboard); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting dashboard ConfigMap %s/%s: %w",
			consoleDashboardNamespace, consoleDashboardConfigMapName, err)
	}

	console := &unstructured.Unstructured{}
	console.SetAPIVersion(consoleOperatorAPIVersion)
	console.SetKind(consoleOperatorKind)
	key := client.ObjectKey{Name: consoleOperatorCRName}
	if err := cl.Get(ctx, key, console); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil // no activation record exists (or survives)
		}
		return fmt.Errorf("reading %s %s for plugin de-activation: %w",
			consoleOperatorAPIVersion, consoleOperatorCRName, err)
	}
	plugins, found, err := unstructured.NestedStringSlice(console.Object, "spec", "plugins")
	if err != nil {
		return fmt.Errorf("reading spec.plugins of %s %s: %w",
			consoleOperatorKind, consoleOperatorCRName, err)
	}
	if !found || !slices.Contains(plugins, consolePluginCRName) {
		return nil
	}
	original := console.DeepCopy()
	remaining := make([]string, 0, len(plugins))
	for _, p := range plugins {
		if p != consolePluginCRName {
			remaining = append(remaining, p)
		}
	}
	if err := unstructured.SetNestedStringSlice(console.Object, remaining, "spec", "plugins"); err != nil {
		return fmt.Errorf("building spec.plugins release patch: %w", err)
	}
	if err := cl.Patch(ctx, console, client.MergeFrom(original)); err != nil {
		return fmt.Errorf("removing %q from spec.plugins of %s %s: %w",
			consolePluginCRName, consoleOperatorAPIVersion, consoleOperatorCRName, err)
	}
	logger.Info("released console plugin: deleted ConsolePlugin CR and dashboard ConfigMap, "+
		"removed name from console operator spec.plugins",
		"plugin", consolePluginCRName)
	return nil
}

func toAnyMap(in map[string]string) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
