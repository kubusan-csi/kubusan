// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	client "sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

// Issue #469, storage side: deleting the LAST KubuSanStorage CR is the
// guaranteed console release (documented uninstall step 1 always runs
// while the operator and its RBAC are alive); a live sibling keeps the
// integration, and an ordinary pass over a live CR re-enables it.

func deletingStorage(name string) *v1alpha1.KubuSanStorage {
	cr := &v1alpha1.KubuSanStorage{}
	cr.Name = name
	cr.Namespace = config.Namespace
	cr.Spec.VgName = "vg-" + name
	cr.Finalizers = []string{config.UninstallGuardFinalizer}
	now := metav1.Now()
	cr.DeletionTimestamp = &now
	return cr
}

func liveStorage(name string) *v1alpha1.KubuSanStorage {
	cr := &v1alpha1.KubuSanStorage{}
	cr.Name = name
	cr.Namespace = config.Namespace
	cr.Spec.VgName = "vg-" + name
	return cr
}

func markerServiceAccount(annotations map[string]string) *corev1.ServiceAccount {
	return &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:        consoleIntegrationMarkerName,
			Namespace:   config.Namespace,
			Annotations: annotations,
		},
	}
}

//nolint:paralleltest // config.Scheme registration in consoleOperatorTypes is process-global
func TestUninstallReleasesConsoleForLastStorage(t *testing.T) {
	consoleOperatorTypes()
	ctx := context.Background()

	// Direct-side cluster: marker SA, live plugin, plugin in the
	// activation list behind two foreign entries.
	direct := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(
		markerServiceAccount(nil),
		consolePluginCRObj(config.Namespace),
		consoleOperatorCR("kubevirt-plugin", consolePluginCRName, "acm"),
	).Build()
	r := &KubuSanStorageReconciler{
		Client: crfake.NewClientBuilder().WithScheme(config.Scheme).
			WithObjects(deletingStorage("kubusan-vg")).Build(),
		DirectClient: direct,
	}

	deleting := &v1alpha1.KubuSanStorage{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: "kubusan-vg"}, deleting); err != nil {
		t.Fatalf("get deleting CR: %v", err)
	}
	if _, err := r.reconcileUninstall(ctx, deleting); err != nil {
		t.Fatalf("reconcileUninstall: %v", err)
	}

	sa := &corev1.ServiceAccount{}
	if err := direct.Get(ctx, client.ObjectKey{
		Namespace: config.Namespace, Name: consoleIntegrationMarkerName,
	}, sa); err != nil {
		t.Fatalf("marker SA: %v", err)
	}
	if got := sa.Annotations[consoleIntegrationAnnotation]; got != consoleIntegrationReleased {
		t.Fatalf("marker = %q, want %q", got, consoleIntegrationReleased)
	}
	plugin := &unstructured.Unstructured{}
	plugin.SetAPIVersion(consoleAPIGroupVersion)
	plugin.SetKind("ConsolePlugin")
	if err := direct.Get(ctx, client.ObjectKey{Name: consolePluginCRName}, plugin); !apierrors.IsNotFound(err) {
		t.Fatalf("ConsolePlugin after last-CR uninstall: %v, want NotFound", err)
	}
	if got := getConsolePlugins(t, direct); !slices.Equal(got, []string{"kubevirt-plugin", "acm"}) {
		t.Fatalf("spec.plugins = %v, want the foreign entries in order", got)
	}
}

//nolint:paralleltest // config.Scheme registration in consoleOperatorTypes is process-global
func TestUninstallKeepsConsoleWithLiveSibling(t *testing.T) {
	consoleOperatorTypes()
	ctx := context.Background()

	direct := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(
		markerServiceAccount(nil),
		consolePluginCRObj(config.Namespace),
		consoleOperatorCR(consolePluginCRName),
	).Build()
	r := &KubuSanStorageReconciler{
		Client: crfake.NewClientBuilder().WithScheme(config.Scheme).
			WithObjects(deletingStorage("kubusan-vg"), liveStorage("kubusan-vg2")).Build(),
		DirectClient: direct,
	}

	deleting := &v1alpha1.KubuSanStorage{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: "kubusan-vg"}, deleting); err != nil {
		t.Fatalf("get deleting CR: %v", err)
	}
	if _, err := r.reconcileUninstall(ctx, deleting); err != nil {
		t.Fatalf("reconcileUninstall: %v", err)
	}

	sa := &corev1.ServiceAccount{}
	if err := direct.Get(ctx, client.ObjectKey{
		Namespace: config.Namespace, Name: consoleIntegrationMarkerName,
	}, sa); err != nil {
		t.Fatalf("marker SA: %v", err)
	}
	if got := sa.Annotations[consoleIntegrationAnnotation]; got != "" {
		t.Fatalf("marker = %q, want untouched (live sibling)", got)
	}
	cr := &unstructured.Unstructured{}
	cr.SetAPIVersion(consoleAPIGroupVersion)
	cr.SetKind("ConsolePlugin")
	if err := direct.Get(ctx, client.ObjectKey{Name: consolePluginCRName}, cr); err != nil {
		t.Fatalf("ConsolePlugin with live sibling: %v, want kept", err)
	}
}

//nolint:paralleltest // config.Scheme registration in consoleOperatorTypes is process-global
func TestReenableConsoleIntegration(t *testing.T) {
	ctx := context.Background()
	direct := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(
		markerServiceAccount(map[string]string{consoleIntegrationAnnotation: consoleIntegrationReleased}),
	).Build()
	r := &KubuSanStorageReconciler{DirectClient: direct}

	if err := r.reenableConsoleIntegration(ctx); err != nil {
		t.Fatalf("reenable: %v", err)
	}
	sa := &corev1.ServiceAccount{}
	if err := direct.Get(ctx, client.ObjectKey{
		Namespace: config.Namespace, Name: consoleIntegrationMarkerName,
	}, sa); err != nil {
		t.Fatalf("marker SA: %v", err)
	}
	if got := sa.Annotations[consoleIntegrationAnnotation]; got != consoleIntegrationEnabled {
		t.Fatalf("marker = %q, want %q", got, consoleIntegrationEnabled)
	}

	// Idempotent and silent when already enabled.
	if err := r.reenableConsoleIntegration(ctx); err != nil {
		t.Fatalf("reenable (second pass): %v", err)
	}
}
