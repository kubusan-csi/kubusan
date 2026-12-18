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

	// consoleIntegrationAnnotation is the release marker written on
	// the operator's own ServiceAccount (named like its Deployment on
	// both install paths).  Deleting the LAST KubuSanStorage CR - the
	// documented first step of an uninstall, always taken while the
	// operator still runs - flips it to released (issue #469): the
	// enabler then stands the plugin down and stays down, because a
	// SIGTERM hook can never do that job itself: `kubectl delete -k`
	// tears the operator's RBAC down BEFORE its Deployment, so a hook
	// in the dying pod is Forbidden from every write.  Re-creating (or
	// ordinarily reconciling) any KubuSanStorage CR flips the marker
	// back to "enabled" and the enabler re-adds the plugin.
	//
	// Since issue #508 the released value carries the UID of the
	// operator's own cluster-controller-manager Deployment -
	// "released/<uid>", the identity of the install that wrote it.
	// The ServiceAccount is NOT install-scoped: the v0.25.0 acceptance
	// round proved that an uninstall can leave it in place with its
	// annotation (the marker was found on the ServiceAccount of the
	// REinstall, where it kept the enabler down until an admin
	// hand-bootstrapped a KubuSanStorage CR - the wizard simply did not
	// exist).  The Deployment is the honest scope, for the very reason
	// releaseOnShutdown reads it: a full reinstall deletes and
	// recreates it together with the CSV or the kustomize manifests
	// (new UID), while an upgrade rolls the pods under the live
	// Deployment (same UID - and with it a release that is still meant
	// to hold).  A marker whose stamp does not match the running
	// install is a ghost from an install that is gone and reads as
	// "not released", the bare unstamped "released" of every operator
	// before #508 included.  That is the deliberate bias for the
	// upgrade transition: honouring the unstamped value would keep the
	// bug alive for exactly the reinstall the issue reports, while
	// re-arming a released pre-#508 operator once on upgrade merely
	// shows the wizard - what a fresh install serves anyway, and
	// deleting the LAST CR releases again.
	consoleIntegrationAnnotation = "kubusan.io/console-integration" //nolint:gosec // G101: annotation key, not a credential
	consoleIntegrationReleased   = "released"
	consoleIntegrationEnabled    = "enabled"
	// consoleIntegrationReleasedPrefix separates the released keyword
	// from the install stamp in the marker value (issue #508; see the
	// annotation comment).  Only values of exactly this shape with the
	// running install's UID read as released.
	consoleIntegrationReleasedPrefix = consoleIntegrationReleased + "/"
	consoleIntegrationMarkerName     = "cluster-controller-manager"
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
// further to grant and no RBAC creation here.  get is for the console
// integration release marker (issue #469) on the operator's own
// ServiceAccount.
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
	// Release marker (issue #469, install-scoped since #508): the last
	// KubuSanStorage deletion of THIS install stands the plugin down,
	// and the enabler must not undo it on the next pass - while a
	// marker stamped by an install that is gone must not keep a fresh
	// install down.  While released it keeps the end state enforced (a
	// manual re-add of the CR is removed again) and touches nothing
	// else.
	released, err := consoleIntegrationIsReleased(ctx, e.Client, e.Namespace)
	if err != nil {
		// Fail open: a broken marker read must not take the plugin
		// down; the next pass re-reads.
		log.FromContext(ctx).V(1).Info("console integration marker unreadable, keeping the plugin warm",
			"error", err.Error())
	} else if released {
		return true, releaseConsoleIntegration(ctx, e.Client, log.FromContext(ctx))
	}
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
// The CR is CVO-managed and may be absent (non-OCP clusters where
// the discovery gate still passed): that reads as "plugin stays
// disabled" — one log line, never a create, never an error.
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
		return nil
	}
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
// being torn down because the OPERATOR itself is going away (issue
// #469). It is the belt: the guaranteed release rides on the deletion
// of the LAST KubuSanStorage CR (documented uninstall step 1, always
// taken while the operator still runs - see
// releaseConsoleIntegrationForLastStorage), because a teardown that
// starts at the manifests (`kubectl delete -k` without step 1) deletes
// the operator's own RBAC before its Deployment and leaves this hook
// nothing to write with. Where the RBAC outlives the pod - namespace
// cascade, an OLM order that keeps permissions, a bare
// `kubectl delete deployment` - the hook finishes the job anyway.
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
// fail, and no in-operator mechanism can win that race from beyond its
// own process; the docs/5-operator.md Uninstall walkthrough and the
// test deployer carry the manual belt.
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
			"remove the ConsolePlugin and the console operator spec.plugins entry manually "+
			"(docs/5-operator.md, Uninstall)")
	}
}

// consoleInstallStamp returns the identity of the running install: the UID
// of the operator's own cluster-controller-manager Deployment.  A full
// reinstall deletes and recreates that object (with the CSV under OLM,
// with the manifests under kustomize), so it mints a new UID per install,
// while an upgrade rolls the pods under the live object and keeps the UID
// - exactly the lifetime the console integration release marker must be
// scoped to (issue #508; see consoleIntegrationAnnotation).  The enabler
// already GETs this Deployment every pass for the image, so the RBAC is
// in place on both install paths.
func consoleInstallStamp(ctx context.Context, cl client.Client, namespace string) (string, error) {
	dep := &appsv1.Deployment{}
	key := client.ObjectKey{Namespace: namespace, Name: consoleOperatorDeploymentName}
	if err := cl.Get(ctx, key, dep); err != nil {
		return "", fmt.Errorf("reading operator deployment %s for the console-integration install stamp: %w", key, err)
	}
	return string(dep.UID), nil
}

// consoleIntegrationIsReleased reports the marker state from the
// operator's own ServiceAccount, honouring only the part of it that
// belongs to THIS install (issue #508): a released marker counts only
// when its stamp equals the running operator Deployment's UID.  A
// missing SA, a missing annotation or an "enabled" value reads as "not
// released" (fresh install, or an install that never went through a
// release) - and so does every other released value, be it the stamp of
// an install that is gone or the bare, unstamped "released" written by an
// operator before #508: an unmatchable stamp is a ghost, and a wizard
// coming back is the recoverable direction (deleting the LAST CR releases
// again; see the annotation comment for why ghosts must win).  Only the
// armed and unstamped paths skip the Deployment read; every value shaped
// like a stamp pays one GET to be believed.
func consoleIntegrationIsReleased(ctx context.Context, cl client.Client, namespace string) (bool, error) {
	sa := &corev1.ServiceAccount{}
	key := client.ObjectKey{Namespace: namespace, Name: consoleIntegrationMarkerName}
	if err := cl.Get(ctx, key, sa); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	value := sa.Annotations[consoleIntegrationAnnotation]
	if !strings.HasPrefix(value, consoleIntegrationReleasedPrefix) {
		return false, nil // enabled, absent, or a ghost stamp
	}
	stamp, err := consoleInstallStamp(ctx, cl, namespace)
	if err != nil {
		return false, err
	}
	return value == consoleIntegrationReleasedPrefix+stamp, nil
}

// setConsoleIntegrationMarker writes the release marker; value is the
// armed consoleIntegrationEnabled or the install-stamped
// consoleIntegrationReleasedPrefix + install UID the callers compose
// (issue #508; the grammar lives with consoleIntegrationIsReleased).  A
// missing ServiceAccount (nothing to mark, e.g. test rigs) is not an
// error.
func setConsoleIntegrationMarker(ctx context.Context, cl client.Client, namespace, value string) error {
	sa := &corev1.ServiceAccount{}
	key := client.ObjectKey{Namespace: namespace, Name: consoleIntegrationMarkerName}
	if err := cl.Get(ctx, key, sa); err != nil {
		return client.IgnoreNotFound(err)
	}
	if sa.Annotations[consoleIntegrationAnnotation] == value {
		return nil
	}
	original := sa.DeepCopy()
	if sa.Annotations == nil {
		sa.Annotations = map[string]string{}
	}
	sa.Annotations[consoleIntegrationAnnotation] = value
	return cl.Patch(ctx, sa, client.MergeFrom(original))
}

// releaseConsoleIntegration deletes the ConsolePlugin CR and removes
// the plugin name from the Console operator's spec.plugins activation
// list. Both steps treat "already gone" as success - the end state is
// what counts - and the activation write keeps the surgical patch
// discipline of ensureEnabledInConsole: only our own name leaves the
// list, foreign entries and their order survive untouched. On clusters
// without the console.openshift.io API every write reads as "nothing
// to release" (NoKindMatch), which keeps this callable from the
// storage-side teardown without a discovery round trip.
func releaseConsoleIntegration(ctx context.Context, cl client.Client, logger logr.Logger) error {
	cr := &unstructured.Unstructured{}
	cr.SetAPIVersion(consoleAPIGroupVersion)
	cr.SetKind("ConsolePlugin")
	cr.SetName(consolePluginCRName)
	if err := cl.Delete(ctx, cr); err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return fmt.Errorf("deleting ConsolePlugin %s: %w", consolePluginCRName, err)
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
	logger.Info("released console plugin: deleted ConsolePlugin CR and removed name from console operator spec.plugins",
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
