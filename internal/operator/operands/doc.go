// SPDX-License-Identifier: Apache-2.0

// Package operands owns the KubuSAN workload and cluster objects that an
// OLM subscription cannot install from a bundle: the two node DaemonSets
// (OLM install strategies only support Deployments), the CSIDriver, the
// default VolumeSnapshotClass and the aggregated view ClusterRole
// (cluster-scoped).  The reconciler in this package makes the
// cluster-controller-manager create and maintain them itself, so a fresh
// subscription needs no manual application of deploy/operator/extras
// (docs/5-operator.md).
//
// Single source of truth: the manifest set is generated from
// deploy/kubernetes (config/operator overlay) by
// hack/generate-operands.sh into the embedded manifests.yaml; the CI
// bundle job fails on drift.
//
// Adoption rules (documented in docs/5-operator.md):
//
//   - The reconciler creates what is missing and stamps created objects
//     with the label kubusan.io/managed=true.
//   - Existing objects are updated only when they carry that marker.
//     Objects from a kustomize install or a manual "kubectl apply" of the
//     extras are left to their installer - no owner chaos either way.
//   - Everything is level-triggered: the pass runs at startup, after each
//     pass again (ReconcileInterval), and early after a failed pass
//     (RetryInterval), so manual repair converges without a restart.
//
// Beyond the embedded set, the reconciler also reconciles
// administrator-declared StorageClasses from the kubusan-storageclasses
// ConfigMap in the driver namespace (storageclasses.go, docs/5
// "Operator-managed storage classes"): the one cluster object class a
// released CSV cannot carry, folded into the same create/adopt/update
// contract so an upgrade re-creates a deleted class.  Where the CDI
// (OpenShift Virtualization) API exists, it additionally converges the
// StorageProfile of every StorageClass the driver serves so
// DataVolumes resolve their access modes (storageprofiles.go, docs/5
// "CDI StorageProfiles for KubuSAN StorageClasses", issue #570) -
// merged into CDI's objects, never owned or deleted by this operator.
package operands
