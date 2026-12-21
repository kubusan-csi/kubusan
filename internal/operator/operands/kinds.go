// SPDX-License-Identifier: Apache-2.0

package operands

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// sccGVK is the OpenShift SecurityContextConstraints kind.  Handled as
// unstructured on purpose: the operator must run on plain Kubernetes too,
// where the type does not exist and a typed dependency (openshift/api)
// would force the CRD into every scheme.
var sccGVK = schema.GroupVersionKind{
	Group: "security.openshift.io", Version: "v1", Kind: "SecurityContextConstraints",
}

func newSCC() *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(sccGVK)
	return obj
}

// newStorageProfile returns an empty CDI StorageProfile, the shape
// ensureCdiStorageProfiles gets and merges (issue #570).
func newStorageProfile() *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(storageProfileGVK())
	return obj
}

func coreNamespaceGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}
}

// configMapGVK backs the administrator-declared StorageClasses feed
// (storageclasses.go): the declaration ConfigMap in the driver
// namespace, read unstructured like the rest of the operand state.
func configMapGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
}

// daemonSetGVK and podListGVK back the lockd migration gate and the
// planned-rollout step (reconciler.go) on unstructured clients.
func daemonSetGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "DaemonSet"}
}

// storageProfileGVK is CDI's StorageProfile kind (issue #570), handled
// unstructured on purpose: cdi.kubevirt.io is an external CRD the
// operator may never see (plain Kubernetes), so a typed dependency
// (kubevirt CDI api) would force that CRD into every scheme and every
// cluster — same reasoning as the SCC handling above.
func storageProfileGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "StorageProfile"}
}

// storageClassListGVK backs the provisioner-scoped walk of
// ensureCdiStorageProfiles (storageprofiles.go): the classes are read
// unstructured like the rest of the operand state, so the walk costs
// no typed storage import.
func storageClassListGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{Group: "storage.k8s.io", Version: "v1", Kind: "StorageClassList"}
}

func podListGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{Version: "v1", Kind: "PodList"}
}

// isNamespacedKind decides which embedded operands land in the driver
// namespace.  The node DaemonSets and the metrics trio (Service plus
// its ServiceMonitor and the recording-rule PrometheusRule) are the
// namespaced members - the monitoring objects belong next to the
// Service they select; cluster-scoped kinds (CSIDriver, ClusterRole,
// ClusterRoleBinding, VolumeSnapshotClass, PriorityClass) must keep an
// empty namespace.
func isNamespacedKind(kind string) bool {
	return kind == daemonSetKind || kind == serviceKind ||
		kind == serviceMonitorKind || kind == prometheusRuleKind ||
		// The NBD containment policy (issue #317) selects the node
		// DaemonSet pods, so it lives where they live.
		kind == networkPolicyKind ||
		// The metrics scrape Role/RoleBinding ride the extras
		// (foreign-subject bindings are not CSV-expressible;
		// hack/generate_bundle.py sa_bindings) and land in the driver
		// namespace like every other namespaced operand.
		kind == roleKind || kind == roleBindingKind
}
