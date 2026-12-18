// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"errors"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"kubusan.io/kubusan/internal/common/config"
)

// The console plugin enabler's ensure path is unit-tested against the
// fake client (the envtest apiserver carries no console.openshift.io
// CRD, and the gate under test is precisely "does the API exist").

// fakeConsoleAPI answers ServerResourcesForGroupVersion like the
// discovery client: a resource list when the group serves, a
// "not found" error when it does not.
type fakeConsoleAPI struct {
	present bool
	err     error
}

func (f fakeConsoleAPI) ServerResourcesForGroupVersion(groupVersion string) (*metav1.APIResourceList, error) {
	if groupVersion != consoleAPIGroupVersion {
		return nil, apierrors.NewNotFound(
			schema.GroupResource{Group: "other.io", Resource: "things"}, "v1")
	}
	if f.err != nil {
		return nil, f.err
	}
	if !f.present {
		// What the discovery client answers for a group the cluster
		// does not serve: a NotFound status.
		return nil, apierrors.NewNotFound(
			schema.GroupResource{Group: "console.openshift.io", Resource: consolePluginResource},
			consolePluginCRName)
	}
	return &metav1.APIResourceList{
		GroupVersion: consoleAPIGroupVersion,
		APIResources: []metav1.APIResource{
			{Name: consolePluginResource, Kind: "ConsolePlugin", Namespaced: false},
			{Name: "consolelinkcomponents", Kind: "ConsoleLinkComponent", Namespaced: false},
		},
	}, nil
}

// installUID is the UID the shared operatorDeployment() carries: the
// identity of "this install" in the console-integration marker tests
// (issue #508 - the released marker is stamped with it and only matches
// while the same Deployment object lives).
const installUID = types.UID("install-uid-current")

func operatorDeployment() *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      consoleOperatorDeploymentName,
			Namespace: config.Namespace,
			UID:       installUID,
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"a": "b"}},
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "manager", Image: "example.test/kubusan:v9.9.9"}},
				},
			},
		},
	}
}

// consoleOperatorTypes registers the cluster Console operator config
// as unstructured aliases so the fake client can serve it without a
// vendored openshift/api dependency (same pattern as the SCC helper in
// internal/operator/operands/reconciler_test.go).
func consoleOperatorTypes() {
	config.Scheme.AddKnownTypeWithName(
		schema.GroupVersionKind{Group: "operator.openshift.io", Version: "v1", Kind: "Console"},
		&unstructured.Unstructured{})
	config.Scheme.AddKnownTypeWithName(
		schema.GroupVersionKind{Group: "operator.openshift.io", Version: "v1", Kind: "ConsoleList"},
		&unstructured.UnstructuredList{})
}

// consoleOperatorCR seeds the cluster Console operator config with the
// given activation list (nil leaves spec without a plugins key).
func consoleOperatorCR(plugins ...string) *unstructured.Unstructured {
	c := &unstructured.Unstructured{}
	c.SetAPIVersion(consoleOperatorAPIVersion)
	c.SetKind(consoleOperatorKind)
	c.SetName(consoleOperatorCRName)
	if plugins != nil {
		if err := unstructured.SetNestedStringSlice(c.Object, plugins, "spec", "plugins"); err != nil {
			panic(err)
		}
	}
	return c
}

// getConsolePlugins reads spec.plugins back off the fake cluster.
func getConsolePlugins(t *testing.T, c client.Client) []string {
	t.Helper()
	console := &unstructured.Unstructured{}
	console.SetAPIVersion(consoleOperatorAPIVersion)
	console.SetKind(consoleOperatorKind)
	if err := c.Get(context.Background(),
		client.ObjectKey{Name: consoleOperatorCRName}, console); err != nil {
		t.Fatalf("reading console operator CR: %v", err)
	}
	plugins, found, err := unstructured.NestedStringSlice(console.Object, "spec", "plugins")
	if err != nil {
		t.Fatalf("reading spec.plugins: %v", err)
	}
	if !found {
		return nil
	}
	return plugins
}

// countConsolePatches counts Patch calls aimed at the Console operator
// config specifically - the enabler's other writes (SSA applies for
// typed objects without TypeMeta, the unstructured ConsolePlugin)
// resolve to other groups and are not counted.
func countConsolePatches(n *int) interceptor.Funcs {
	return interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object,
			patch client.Patch, opts ...client.PatchOption) error {
			if obj.GetObjectKind().GroupVersionKind().Group == "operator.openshift.io" {
				*n++
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}
}

//nolint:gocyclo // one linear ensure-and-inspect script: every branch is one field expectation on the ensured objects, splitting the assertions out would scatter the object review
func TestConsolePluginEnablerPassEnsuresTheFullObjectSet(t *testing.T) {
	c := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(operatorDeployment()).
		Build()
	e := &ConsolePluginEnabler{
		Client:      c,
		APIPresence: fakeConsoleAPI{present: true},
		Namespace:   config.Namespace,
	}
	ctx := context.Background()

	applied, err := e.pass(ctx)
	if err != nil {
		t.Fatalf("pass: %v", err)
	}
	if !applied {
		t.Fatal("pass reported the console API absent although it was present")
	}

	// Subtests keep the per-object assertion blocks individually
	// reportable (and the parent function's complexity honest).
	t.Run("service account", func(t *testing.T) {
		// Created with zero RBAC by design.
		sa := &corev1.ServiceAccount{}
		if err := c.Get(ctx, client.ObjectKey{
			Namespace: config.Namespace, Name: consolePluginServiceAccount,
		}, sa); err != nil {
			t.Fatalf("service account: %v", err)
		}
	})

	t.Run("service", func(t *testing.T) {
		// The port the console dials, the target the flavor listens
		// on, and the serving-cert injection annotation.
		svc := &corev1.Service{}
		if err := c.Get(ctx, client.ObjectKey{
			Namespace: config.Namespace, Name: consolePluginComponentName,
		}, svc); err != nil {
			t.Fatalf("service: %v", err)
		}
		if len(svc.Spec.Ports) != 1 {
			t.Fatalf("service ports = %v, want exactly one", svc.Spec.Ports)
		}
		if got := svc.Spec.Ports[0]; got.Port != consolePluginServicePort ||
			got.TargetPort != intstr.FromInt32(consolePluginListenPort) {
			t.Fatalf("service port = %+v, want %d -> %d",
				got, consolePluginServicePort, consolePluginListenPort)
		}
		if ann := svc.Annotations[servingCertSecretNameAnnotation]; ann != consolePluginServingCertName {
			t.Fatalf("serving-cert annotation = %q, want %q", ann, consolePluginServingCertName)
		}
	})

	t.Run("deployment", func(t *testing.T) {
		// Operator's own image (resolved from the operator Deployment),
		// the console-plugin flavor as the only argument, the serving
		// secret mounted, HTTPS readiness on the listen port.
		dep := &appsv1.Deployment{}
		if err := c.Get(ctx, client.ObjectKey{
			Namespace: config.Namespace, Name: consolePluginComponentName,
		}, dep); err != nil {
			t.Fatalf("deployment: %v", err)
		}
		containers := dep.Spec.Template.Spec.Containers
		if len(containers) != 1 {
			t.Fatalf("want one plugin container, got %d", len(containers))
		}
		ctr := containers[0]
		if ctr.Image != "example.test/kubusan:v9.9.9" {
			t.Fatalf("plugin image = %q, want the operator's own image", ctr.Image)
		}
		if len(ctr.Args) != 1 || ctr.Args[0] != "console-plugin" {
			t.Fatalf("plugin args = %v, want [console-plugin]", ctr.Args)
		}
		if dep.Spec.Template.Spec.ServiceAccountName != consolePluginServiceAccount {
			t.Fatalf("service account name = %q, want %q",
				dep.Spec.Template.Spec.ServiceAccountName, consolePluginServiceAccount)
		}
		if len(ctr.VolumeMounts) != 1 || ctr.VolumeMounts[0].MountPath != "/var/serving-cert" {
			t.Fatalf("volume mounts = %v, want the serving cert at /var/serving-cert", ctr.VolumeMounts)
		}
		if len(dep.Spec.Template.Spec.Volumes) != 1 ||
			dep.Spec.Template.Spec.Volumes[0].Secret == nil ||
			dep.Spec.Template.Spec.Volumes[0].Secret.SecretName != consolePluginServingCertName {
			t.Fatalf("volumes = %v, want the injected serving-cert secret", dep.Spec.Template.Spec.Volumes)
		}
		probe := ctr.ReadinessProbe
		if probe == nil || probe.HTTPGet == nil ||
			probe.HTTPGet.Path != "/healthz" ||
			probe.HTTPGet.Port != intstr.FromInt32(consolePluginListenPort) ||
			probe.HTTPGet.Scheme != corev1.URISchemeHTTPS {
			t.Fatalf("readiness probe = %+v, want HTTPS GET /healthz on %d", probe, consolePluginListenPort)
		}
	})

	t.Run("consoleplugin resource", func(t *testing.T) {
		// The verified 4.22 shape — existence activates,
		// backend.service.port is the SERVICE port, manifest at basePath "/".
		cr := &unstructured.Unstructured{}
		cr.SetAPIVersion(consoleAPIGroupVersion)
		cr.SetKind("ConsolePlugin")
		if err := c.Get(ctx, client.ObjectKey{Name: consolePluginCRName}, cr); err != nil {
			t.Fatalf("consoleplugin: %v", err)
		}
		serviceSpec, found, err := unstructured.NestedMap(cr.Object, "spec", "backend", "service")
		if err != nil || !found {
			t.Fatalf("consoleplugin backend.service missing (found=%v err=%v)", found, err)
		}
		if serviceSpec["name"] != consolePluginComponentName || serviceSpec["namespace"] != config.Namespace {
			t.Fatalf("consoleplugin backend.service = %v, want %s in %s",
				serviceSpec, consolePluginComponentName, config.Namespace)
		}
		if serviceSpec["port"] != int64(consolePluginServicePort) {
			t.Fatalf("consoleplugin backend.service.port = %v, want %d (the service port)",
				serviceSpec["port"], consolePluginServicePort)
		}
		if serviceSpec["basePath"] != "/" {
			t.Fatalf("consoleplugin basePath = %v, want /", serviceSpec["basePath"])
		}
		if lt, _, _ := unstructured.NestedString(cr.Object, "spec", "i18n", "loadType"); lt != "Preload" {
			t.Fatalf("consoleplugin i18n.loadType = %q, want Preload", lt)
		}
	})

	// Level-triggered: a second pass over live objects must be clean
	// (SSA idempotency under the same field owner).
	if _, err := e.pass(ctx); err != nil {
		t.Fatalf("second pass: %v", err)
	}
}

func TestConsolePluginEnablerSkipsWithoutConsoleAPI(t *testing.T) {
	var touched int
	c := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(operatorDeployment()).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				touched++
				return nil
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				touched++
				return nil
			},
		}).
		Build()
	e := &ConsolePluginEnabler{
		Client:      c,
		APIPresence: fakeConsoleAPI{},
		Namespace:   config.Namespace,
	}

	applied, err := e.pass(context.Background())
	if err != nil {
		t.Fatalf("pass on a cluster without the console API: %v", err)
	}
	if applied {
		t.Fatal("pass claimed to have applied objects without the console API")
	}
	if touched != 0 {
		t.Fatalf("skipped pass still made %d client calls; the gate must precede all object traffic", touched)
	}
}

func TestConsoleAPIPresent(t *testing.T) {
	cases := []struct {
		name    string
		api     fakeConsoleAPI
		want    bool
		wantErr bool
	}{
		{"present", fakeConsoleAPI{present: true}, true, false},
		{"group absent", fakeConsoleAPI{}, false, false},
		{"group list failed, transient",
			fakeConsoleAPI{err: errors.New("connection refused")}, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := consoleAPIPresent(tc.api)
			if got != tc.want {
				t.Fatalf("consoleAPIPresent = %v, want %v (err %v)", got, tc.want, err)
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("consoleAPIPresent error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestConsolePluginEnablerResolvesImage(t *testing.T) {
	c := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(operatorDeployment()).
		Build()
	ctx := context.Background()

	e := &ConsolePluginEnabler{Client: c, Namespace: config.Namespace}
	image, err := e.resolveImage(ctx)
	if err != nil {
		t.Fatalf("resolveImage: %v", err)
	}
	if image != "example.test/kubusan:v9.9.9" {
		t.Fatalf("resolveImage = %q, want the operator deployment's manager image", image)
	}

	// Explicit override wins over the deployment lookup (and over a
	// deployment that is not there at all).
	e.Image = "example.test/dev-build"
	if image, err := e.resolveImage(ctx); err != nil || image != "example.test/dev-build" {
		t.Fatalf("override resolveImage = %q, err %v", image, err)
	}

	broken := &ConsolePluginEnabler{Client: c, Namespace: "elsewhere"}
	if _, err := broken.resolveImage(ctx); err == nil {
		t.Fatal("resolveImage must fail when the operator deployment is missing")
	}
}

// The activation list on the cluster Console operator config is the
// real switch (live 4.22 finding, issue #356 follow-up): the enabler
// must append its name, preserve foreign entries and their order, and
// never write when the name is already there.
func TestConsolePluginEnablerAppendsToConsoleOperatorPlugins(t *testing.T) {
	consoleOperatorTypes()
	seed := consoleOperatorCR("network-observability-plugin", "open-cost")
	// A foreign spec field proves the merge patch touches only
	// spec.plugins (and the CVO's fields stay intact).
	if err := unstructured.SetNestedField(seed.Object, "Normal", "spec", "logLevel"); err != nil {
		t.Fatal(err)
	}
	var consolePatches int
	c := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(operatorDeployment(), seed).
		WithInterceptorFuncs(countConsolePatches(&consolePatches)).
		Build()
	e := &ConsolePluginEnabler{
		Client:      c,
		APIPresence: fakeConsoleAPI{present: true},
		Namespace:   config.Namespace,
	}
	ctx := context.Background()

	if _, err := e.pass(ctx); err != nil {
		t.Fatalf("pass: %v", err)
	}
	want := []string{"network-observability-plugin", "open-cost", "kubusan"}
	if got := getConsolePlugins(t, c); !slices.Equal(got, want) {
		t.Fatalf("spec.plugins = %v, want %v (own name appended, foreign order kept)", got, want)
	}
	if consolePatches != 1 {
		t.Fatalf("console operator patches = %d, want exactly one append", consolePatches)
	}

	// Idempotency (two passes): the second pass must not patch again.
	if _, err := e.pass(ctx); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if consolePatches != 1 {
		t.Fatalf("console operator patches after second pass = %d, want still 1", consolePatches)
	}
	if got := getConsolePlugins(t, c); !slices.Equal(got, want) {
		t.Fatalf("spec.plugins after second pass = %v, want %v", got, want)
	}

	// The merge patch must not have clobbered the rest of spec.
	console := &unstructured.Unstructured{}
	console.SetAPIVersion(consoleOperatorAPIVersion)
	console.SetKind(consoleOperatorKind)
	if err := c.Get(ctx, client.ObjectKey{Name: consoleOperatorCRName}, console); err != nil {
		t.Fatalf("reading console operator CR: %v", err)
	}
	if lt, _, _ := unstructured.NestedString(console.Object, "spec", "logLevel"); lt != "Normal" {
		t.Fatalf("spec.logLevel = %q, want the untouched Normal (merge patch scope)", lt)
	}
}

func TestConsolePluginEnablerLeavesAnEnabledConsoleUntouched(t *testing.T) {
	consoleOperatorTypes()
	// Already enabled, with the name in the middle: no write, and the
	// list (order included) stays exactly as it was.
	want := []string{"dev-console", "kubusan", "open-cost"}
	var consolePatches int
	c := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(operatorDeployment(), consoleOperatorCR(want...)).
		WithInterceptorFuncs(countConsolePatches(&consolePatches)).
		Build()
	e := &ConsolePluginEnabler{
		Client:      c,
		APIPresence: fakeConsoleAPI{present: true},
		Namespace:   config.Namespace,
	}

	if _, err := e.pass(context.Background()); err != nil {
		t.Fatalf("pass: %v", err)
	}
	if consolePatches != 0 {
		t.Fatalf("console operator patches = %d, want 0 (already enabled: no write)", consolePatches)
	}
	if got := getConsolePlugins(t, c); !slices.Equal(got, want) {
		t.Fatalf("spec.plugins = %v, want the untouched %v", got, want)
	}
}

func TestConsolePluginEnablerWithoutConsoleOperatorCREnablesNothing(t *testing.T) {
	consoleOperatorTypes()
	// No consoles.operator.openshift.io "cluster" (non-OCP clusters
	// that still serve console.openshift.io, or a cluster mid-install):
	// the plugin stays disabled — one log line, no create, no error,
	// no patch attempts.
	var consolePatches int
	c := crfake.NewClientBuilder().
		WithScheme(config.Scheme).
		WithObjects(operatorDeployment()).
		WithInterceptorFuncs(countConsolePatches(&consolePatches)).
		Build()
	e := &ConsolePluginEnabler{
		Client:      c,
		APIPresence: fakeConsoleAPI{present: true},
		Namespace:   config.Namespace,
	}
	ctx := context.Background()

	applied, err := e.pass(ctx)
	if err != nil {
		t.Fatalf("pass without the console operator CR must not error: %v", err)
	}
	if !applied {
		t.Fatal("pass reported the console API absent although it was present")
	}
	if _, err := e.pass(ctx); err != nil {
		t.Fatalf("second pass without the console operator CR must not error: %v", err)
	}
	if consolePatches != 0 {
		t.Fatalf("console operator patches = %d, want 0 (the CR is never created)", consolePatches)
	}
}

// terminatingOperatorDeployment is the operator Deployment mid-
// deletion. The finalizer holds the object so the fake client keeps
// the deletionTimestamp visible (a bare timestamp without a finalizer
// is an object the tracker drops at Build).
func terminatingOperatorDeployment() *appsv1.Deployment {
	dep := operatorDeployment()
	dep.Finalizers = []string{"kubusan.io/test-hold"}
	dep.DeletionTimestamp = ptr.To(metav1.Now())
	return dep
}

//nolint:paralleltest // config.Scheme registration in consoleOperatorTypes is process-global
func TestConsolePluginEnablerReleaseOnShutdown(t *testing.T) {
	consoleOperatorTypes()

	newEnabler := func(t *testing.T, api fakeConsoleAPI, objs ...client.Object) (*ConsolePluginEnabler, client.Client) {
		t.Helper()
		c := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(objs...).Build()
		return &ConsolePluginEnabler{
			Client:      c,
			APIPresence: api,
			Namespace:   config.Namespace,
		}, c
	}
	getPluginErr := func(c client.Client) error {
		cr := &unstructured.Unstructured{}
		cr.SetAPIVersion(consoleAPIGroupVersion)
		cr.SetKind("ConsolePlugin")
		return c.Get(context.Background(), client.ObjectKey{Name: consolePluginCRName}, cr)
	}

	t.Run("deleted operator deployment releases both satellites", func(t *testing.T) {
		e, c := newEnabler(t, fakeConsoleAPI{present: true},
			consolePluginCRObj(config.Namespace),
			consoleOperatorCR("kubevirt-plugin", consolePluginCRName, "acm"))

		e.releaseOnShutdown(logr.Discard())

		if err := getPluginErr(c); !apierrors.IsNotFound(err) {
			t.Fatalf("ConsolePlugin after release: %v, want NotFound", err)
		}
		if got := getConsolePlugins(t, c); !slices.Equal(got, []string{"kubevirt-plugin", "acm"}) {
			t.Fatalf("spec.plugins = %v, want the foreign entries in their original order", got)
		}
	})

	t.Run("terminating operator deployment releases", func(t *testing.T) {
		e, c := newEnabler(t, fakeConsoleAPI{present: true},
			consolePluginCRObj(config.Namespace),
			consoleOperatorCR(consolePluginCRName),
			terminatingOperatorDeployment())

		e.releaseOnShutdown(logr.Discard())

		if err := getPluginErr(c); !apierrors.IsNotFound(err) {
			t.Fatalf("ConsolePlugin after release: %v, want NotFound", err)
		}
		if got := getConsolePlugins(t, c); len(got) != 0 {
			t.Fatalf("spec.plugins = %v, want empty", got)
		}
	})

	t.Run("live operator deployment keeps the integration (rollout)", func(t *testing.T) {
		e, c := newEnabler(t, fakeConsoleAPI{present: true},
			consolePluginCRObj(config.Namespace),
			consoleOperatorCR(consolePluginCRName),
			operatorDeployment())

		e.releaseOnShutdown(logr.Discard())

		if err := getPluginErr(c); err != nil {
			t.Fatalf("ConsolePlugin after rollout shutdown: %v, want it kept", err)
		}
		if got := getConsolePlugins(t, c); !slices.Equal(got, []string{consolePluginCRName}) {
			t.Fatalf("spec.plugins = %v, want untouched", got)
		}
	})

	t.Run("console API absent means nothing to release", func(t *testing.T) {
		e, c := newEnabler(t, fakeConsoleAPI{present: false},
			consolePluginCRObj(config.Namespace))

		e.releaseOnShutdown(logr.Discard())

		if err := getPluginErr(c); err != nil {
			t.Fatalf("ConsolePlugin on a plain-Kubernetes shutdown: %v, want untouched", err)
		}
	})

	t.Run("already-clean cluster releases without error", func(t *testing.T) {
		_, c := newEnabler(t, fakeConsoleAPI{present: true}, operatorDeployment())
		if err := releaseConsoleIntegration(context.Background(), c, logr.Discard()); err != nil {
			t.Fatalf("release over an empty cluster: %v, want nil", err)
		}
	})
}

//nolint:paralleltest // config.Scheme registration in consoleOperatorTypes is process-global
func TestConsolePluginEnablerReleasedMarker(t *testing.T) {
	consoleOperatorTypes()
	marker := func(value string) *corev1.ServiceAccount {
		return &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Name:        consoleIntegrationMarkerName,
				Namespace:   config.Namespace,
				Annotations: map[string]string{consoleIntegrationAnnotation: value},
			},
		}
	}

	t.Run("released marker stamped by this install stands the plugin down and skips ensure", func(t *testing.T) {
		c := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(
			marker(consoleIntegrationReleasedPrefix+string(installUID)),
			operatorDeployment(),
			consolePluginCRObj(config.Namespace),
			consoleOperatorCR("kubevirt-plugin", consolePluginCRName),
		).Build()
		e := &ConsolePluginEnabler{Client: c, APIPresence: fakeConsoleAPI{present: true}, Namespace: config.Namespace}
		ctx := context.Background()

		applied, err := e.pass(ctx)
		if err != nil || !applied {
			t.Fatalf("pass with released marker: applied=%v err=%v", applied, err)
		}
		cr := &unstructured.Unstructured{}
		cr.SetAPIVersion(consoleAPIGroupVersion)
		cr.SetKind("ConsolePlugin")
		if err := c.Get(ctx, client.ObjectKey{Name: consolePluginCRName}, cr); !apierrors.IsNotFound(err) {
			t.Fatalf("ConsolePlugin after released pass: %v, want NotFound", err)
		}
		if got := getConsolePlugins(t, c); !slices.Equal(got, []string{"kubevirt-plugin"}) {
			t.Fatalf("spec.plugins = %v, want only the foreign entry", got)
		}
		// Skip-ensure proof: the enabler's own objects (plugin
		// Deployment, plugin ServiceAccount) must never be built -
		// the pass ended at the marker, before the image lookup.
		dep := &appsv1.Deployment{}
		if err := c.Get(ctx, client.ObjectKey{
			Namespace: config.Namespace, Name: consolePluginComponentName,
		}, dep); !apierrors.IsNotFound(err) {
			t.Fatalf("plugin Deployment after released pass: %v, want it never ensured", err)
		}
		sa := &corev1.ServiceAccount{}
		if err := c.Get(ctx, client.ObjectKey{
			Namespace: config.Namespace, Name: consolePluginServiceAccount,
		}, sa); !apierrors.IsNotFound(err) {
			t.Fatalf("plugin ServiceAccount after released pass: %v, want it never ensured", err)
		}
	})

	// The #508 regression: uninstall leaves the marker SA in place
	// (proven live in the v0.25.0 acceptance round), so a fresh install
	// reads the previous install's stamp - and must treat it as a ghost
	// and bring the wizard back WITHOUT any KubuSanStorage CR.
	t.Run("a released marker stamped by a gone install re-arms the enabler", func(t *testing.T) {
		c := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(
			marker(consoleIntegrationReleasedPrefix+"uid-of-a-gone-install"),
			operatorDeployment(),
			consoleOperatorCR("kubevirt-plugin"),
		).Build()
		e := &ConsolePluginEnabler{Client: c, APIPresence: fakeConsoleAPI{present: true}, Namespace: config.Namespace}
		ctx := context.Background()

		applied, err := e.pass(ctx)
		if err != nil || !applied {
			t.Fatalf("pass with ghost marker: applied=%v err=%v", applied, err)
		}
		cr := &unstructured.Unstructured{}
		cr.SetAPIVersion(consoleAPIGroupVersion)
		cr.SetKind("ConsolePlugin")
		if err := c.Get(ctx, client.ObjectKey{Name: consolePluginCRName}, cr); err != nil {
			t.Fatalf("ConsolePlugin after ghost-marker pass: %v, want re-ensured", err)
		}
		if got := getConsolePlugins(t, c); !slices.Equal(got, []string{"kubevirt-plugin", consolePluginCRName}) {
			t.Fatalf("spec.plugins = %v, want kubusan activated again after the foreign entry", got)
		}
	})

	// The transition case the annotation comment spells out: v0.25.0
	// stamped nothing, and its bare "released" is indistinguishable
	// from the ghost of exactly the issue's reinstall - ghosts win, so
	// an upgraded operator re-arms once instead of staying down.
	t.Run("the bare unstamped released marker of an operator before #508 is a ghost too", func(t *testing.T) {
		c := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(
			marker(consoleIntegrationReleased),
			operatorDeployment(),
		).Build()
		e := &ConsolePluginEnabler{Client: c, APIPresence: fakeConsoleAPI{present: true}, Namespace: config.Namespace}

		applied, err := e.pass(context.Background())
		if err != nil || !applied {
			t.Fatalf("pass with legacy bare marker: applied=%v err=%v", applied, err)
		}
		cr := &unstructured.Unstructured{}
		cr.SetAPIVersion(consoleAPIGroupVersion)
		cr.SetKind("ConsolePlugin")
		if err := c.Get(context.Background(), client.ObjectKey{Name: consolePluginCRName}, cr); err != nil {
			t.Fatalf("ConsolePlugin with legacy bare marker: %v, want re-ensured", err)
		}
	})

	t.Run("enabled marker (or none) keeps the ordinary ensure path", func(t *testing.T) {
		c := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(
			marker(consoleIntegrationEnabled), operatorDeployment()).Build()
		e := &ConsolePluginEnabler{Client: c, APIPresence: fakeConsoleAPI{present: true}, Namespace: config.Namespace}

		applied, err := e.pass(context.Background())
		if err != nil || !applied {
			t.Fatalf("pass with enabled marker: applied=%v err=%v", applied, err)
		}
		cr := &unstructured.Unstructured{}
		cr.SetAPIVersion(consoleAPIGroupVersion)
		cr.SetKind("ConsolePlugin")
		if err := c.Get(context.Background(), client.ObjectKey{Name: consolePluginCRName}, cr); err != nil {
			t.Fatalf("ConsolePlugin with enabled marker: %v, want ensured", err)
		}
	})

	// Fail open: the released END state may only be enforced on a
	// verified stamp. Without the Deployment the stamp is unverifiable,
	// so the pass must neither release nor pretend to - it reports the
	// broken read (early retry) and leaves the plugin alone.
	t.Run("an unverifiable stamp fails open and never takes the plugin down", func(t *testing.T) {
		c := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(
			marker(consoleIntegrationReleasedPrefix+"whatever"),
			consolePluginCRObj(config.Namespace),
		).Build()
		e := &ConsolePluginEnabler{Client: c, APIPresence: fakeConsoleAPI{present: true}, Namespace: config.Namespace}

		applied, err := e.pass(context.Background())
		if !applied || err == nil {
			t.Fatalf("pass with unverifiable stamp: applied=%v err=%v, want applied with the broken read reported", applied, err)
		}
		cr := &unstructured.Unstructured{}
		cr.SetAPIVersion(consoleAPIGroupVersion)
		cr.SetKind("ConsolePlugin")
		if err := c.Get(context.Background(), client.ObjectKey{Name: consolePluginCRName}, cr); err != nil {
			t.Fatalf("ConsolePlugin after unverifiable pass: %v, want it kept warm", err)
		}
	})
}

// The marker grammar (issue #508): only "released/<running operator
// Deployment UID>" is released; everything else - armed, absent, foreign
// stamp, the pre-#508 bare value, garbage - reads as not released, and a
// released-looking value over an unreadable Deployment reports the error
// for the fail-open path instead of guessing.
func TestConsoleIntegrationIsReleasedGrammar(t *testing.T) {
	ctx := context.Background()
	sa := func(value string) *corev1.ServiceAccount {
		return &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Name:        consoleIntegrationMarkerName,
				Namespace:   config.Namespace,
				Annotations: map[string]string{consoleIntegrationAnnotation: value},
			},
		}
	}
	cases := []struct {
		name    string
		objs    []client.Object
		want    bool
		wantErr bool
	}{
		{"no marker SA at all", nil, false, false},
		{"armed value", []client.Object{
			sa(consoleIntegrationEnabled), operatorDeployment()}, false, false},
		{"released with this install's stamp", []client.Object{
			sa(consoleIntegrationReleasedPrefix + string(installUID)), operatorDeployment()}, true, false},
		{"released with a gone install's stamp", []client.Object{
			sa(consoleIntegrationReleasedPrefix + "uid-of-a-gone-install"), operatorDeployment()}, false, false},
		{"released unstamped (pre-#508)", []client.Object{
			sa(consoleIntegrationReleased), operatorDeployment()}, false, false},
		{"garbage value", []client.Object{
			sa("yes-actually"), operatorDeployment()}, false, false},
		{"released over an unreadable Deployment", []client.Object{
			sa(consoleIntegrationReleasedPrefix + string(installUID))}, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(tc.objs...).Build()
			got, err := consoleIntegrationIsReleased(ctx, c, config.Namespace)
			if got != tc.want {
				t.Fatalf("consoleIntegrationIsReleased = %v, want %v (err %v)", got, tc.want, err)
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("consoleIntegrationIsReleased error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
