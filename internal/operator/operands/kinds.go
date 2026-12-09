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

func podListGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{Version: "v1", Kind: "PodList"}
}

// isNamespacedKind decides which embedded operands land in the driver
// namespace.  The generated set holds exactly one namespaced kind (the
// node DaemonSets); cluster-scoped kinds (CSIDriver, ClusterRole,
// VolumeSnapshotClass) must keep an empty namespace.
func isNamespacedKind(kind string) bool {
	return kind == daemonSetKind
}
