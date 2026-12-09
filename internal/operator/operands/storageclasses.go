// SPDX-License-Identifier: Apache-2.0

package operands

import (
	"context"
	"errors"
	"fmt"
	"sort"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"
)

const (
	// StorageClassConfigMapName is the operator-namespaced ConfigMap
	// through which an administrator delegates StorageClass ownership
	// to the operand reconciler.  Each data key holds one complete
	// StorageClass manifest (any key name; the class is named by the
	// manifest's metadata.name).  Absent ConfigMap = feature off: the
	// reconciler creates no StorageClass, exactly as before the
	// feature existed (docs/5-operator.md, "Operator-managed storage
	// classes").
	//
	// The point is restore-on-upgrade.  A released CSV carries the
	// embedded operand set, so an upgrade re-creates the extras after
	// an accident; StorageClasses were the one cluster object left
	// outside that contract (docs/1 Step 3 was pure handwork).  With
	// the ConfigMap they converge like everything else: the startup
	// pass of a new operator version re-creates a deleted class, and
	// an operator pod restart repairs drift with no human in the loop.
	StorageClassConfigMapName = "kubusan-storageclasses"

	storageClassKind = "StorageClass"
)

// declaredStorageClasses reads and validates the administrator's
// StorageClass declarations.  It returns nil (no error) when the
// ConfigMap or its data is absent.  Every entry must parse as a
// StorageClass with a metadata.name; a wrong kind or a nameless
// object is an error naming the key, because silently skipping it
// would recreate the silent-loss failure this feature closes.
func (r *Reconciler) declaredStorageClasses(ctx context.Context) ([]*unstructured.Unstructured, error) {
	cm := &unstructured.Unstructured{}
	cm.SetGroupVersionKind(configMapGVK())
	err := r.Client.Get(ctx,
		client.ObjectKey{Namespace: r.Namespace, Name: StorageClassConfigMapName}, cm)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	data, found, err := unstructured.NestedStringMap(cm.Object, "data")
	if err != nil {
		return nil, fmt.Errorf("reading %s data: %w", StorageClassConfigMapName, err)
	}
	if !found || len(data) == 0 {
		return nil, nil
	}

	keys := make([]string, 0, len(data))
	for key := range data {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var objs []*unstructured.Unstructured
	for _, key := range keys {
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal([]byte(data[key]), obj); err != nil {
			return nil, fmt.Errorf("%s key %q: not valid YAML/JSON: %w",
				StorageClassConfigMapName, key, err)
		}
		if obj.GetKind() != storageClassKind {
			return nil, fmt.Errorf("%s key %q declares %q; only %s objects are accepted",
				StorageClassConfigMapName, key, obj.GetKind(), storageClassKind)
		}
		if obj.GetName() == "" {
			return nil, fmt.Errorf("%s key %q: the StorageClass declares no metadata.name",
				StorageClassConfigMapName, key)
		}
		// Cluster-scoped regardless of what the declaration says.
		obj.SetNamespace("")
		objs = append(objs, obj)
	}
	return objs, nil
}

// ensureDeclaredStorageClasses applies the administrator's declared
// classes with the standard adoption semantics (apply): missing →
// create + marker, marked → move toward the declaration, present
// without marker → leave to its owner.  It runs after the embedded
// operand loop, so the CSIDriver the classes reference exists before
// a provisioner first consults them.
func (r *Reconciler) ensureDeclaredStorageClasses(ctx context.Context) error {
	objs, err := r.declaredStorageClasses(ctx)
	if err != nil {
		return err
	}
	if len(objs) == 0 {
		return nil
	}
	logger := log.FromContext(ctx).WithName("operand-reconciler")
	logger.V(1).Info("reconciling administrator-declared storage classes",
		"count", len(objs), "configMap", StorageClassConfigMapName)
	var errs []error
	for _, obj := range objs {
		if err := r.apply(ctx, obj); err != nil {
			errs = append(errs, fmt.Errorf("StorageClass %q: %w", obj.GetName(), err))
		}
	}
	return errors.Join(errs...)
}
