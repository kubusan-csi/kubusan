// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"errors"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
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

func operatorDeployment() *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      consoleOperatorDeploymentName,
			Namespace: config.Namespace,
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
