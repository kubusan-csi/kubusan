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

// Issue #517, storage side: deleting the LAST KubuSanStorage CR keeps
// the console integration exactly as it is.  The pre-#517 release that
// used to ride on this moment (issue #469, install-stamped by #508)
// removed the very UX - the KubuSAN page and its wizard - that an
// admin needs to build a replacement setup, so the deletion path now
// coordinates the guard finalizer ONLY: no ConsolePlugin write, no
// activation-list write, and not even a read of the retired marker
// annotation.  The enabler's own tests pin that a leftover marker
// neither suppresses it nor survives it.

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

func markerServiceAccount(annotations map[string]string) *corev1.ServiceAccount {
	return &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:        consoleIntegrationMarkerName,
			Namespace:   config.Namespace,
			Annotations: annotations,
		},
	}
}

// The last CR of the namespace deletes cleanly (guard finalizer gone)
// while the full console integration stays armed behind it: the empty
// storage state is the page's create-CTA state, not a teardown.  The
// seeded leftover marker is the exact stamped value a pre-#517 install
// would have written here; the deletion path must leave it untouched
// for the enabler to ignore and clear - writing to it from this path
// in either direction is precisely what #517 removed.
//
//nolint:paralleltest // config.Scheme registration in consoleOperatorTypes is process-global
func TestUninstallLastStorageKeepsConsoleIntegration(t *testing.T) {
	consoleOperatorTypes()
	ctx := context.Background()

	direct := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(
		markerServiceAccount(map[string]string{
			consoleIntegrationAnnotation: "released/" + string(installUID),
		}),
		operatorDeployment(),
		consolePluginCRObj(config.Namespace),
		consoleOperatorCR("kubevirt-plugin", consolePluginCRName, "acm"),
	).Build()
	r := &KubuSanStorageReconciler{
		Client: crfake.NewClientBuilder().WithScheme(config.Scheme).
			WithObjects(deletingStorage("kubusan-vg")).Build(),
	}

	deleting := &v1alpha1.KubuSanStorage{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: "kubusan-vg"}, deleting); err != nil {
		t.Fatalf("get deleting CR: %v", err)
	}
	res, err := r.reconcileUninstall(ctx, deleting)
	if err != nil {
		t.Fatalf("reconcileUninstall: %v", err)
	}
	if res.RequeueAfter != 0 {
		t.Fatalf("result = %+v, want a plain release of the guard", res)
	}

	// The guard finalizer went away: with the fake client's finalizer
	// semantics that means the CR itself is gone - the documented
	// deletion still runs through untouched by #517.
	gone := &v1alpha1.KubuSanStorage{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: "kubusan-vg"}, gone); !apierrors.IsNotFound(err) {
		t.Fatalf("deleting CR after unblocked uninstall: %v, want NotFound (guard released)", err)
	}

	plugin := &unstructured.Unstructured{}
	plugin.SetAPIVersion(consoleAPIGroupVersion)
	plugin.SetKind("ConsolePlugin")
	if err := direct.Get(ctx, client.ObjectKey{Name: consolePluginCRName}, plugin); err != nil {
		t.Fatalf("ConsolePlugin after last-CR deletion: %v, want it kept", err)
	}
	if got := getConsolePlugins(t, direct); !slices.Equal(got, []string{"kubevirt-plugin", consolePluginCRName, "acm"}) {
		t.Fatalf("spec.plugins = %v, want kubusan still activated between the foreign entries", got)
	}
	sa := &corev1.ServiceAccount{}
	if err := direct.Get(ctx, client.ObjectKey{
		Namespace: config.Namespace, Name: consoleIntegrationMarkerName,
	}, sa); err != nil {
		t.Fatalf("marker SA: %v", err)
	}
	if got := sa.Annotations[consoleIntegrationAnnotation]; got != "released/"+string(installUID) {
		t.Fatalf("marker = %q, want the untouched leftover (the enabler ignores and clears it)", got)
	}
}
