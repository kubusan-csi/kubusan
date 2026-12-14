// SPDX-License-Identifier: Apache-2.0

package operands

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"

	"kubusan.io/kubusan/internal/common/config"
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

	// storageClassAPIVersion is the canonical GVK half of the
	// declaration check below.  Requiring it keeps a typo like
	// "storage.k8s.io/v1beta1" from being applied as an object the
	// API server would reject later (or, worse on an older server,
	// accept with different semantics).
	storageClassAPIVersion = "storage.k8s.io/v1"
)

// declaredStorageClasses reads and validates the administrator's
// StorageClass declarations.  It returns nil (no error) when the
// ConfigMap or its data is absent.  Every entry must parse as a
// canonical (storage.k8s.io/v1) StorageClass with a metadata.name and
// the KubuSAN driver as provisioner; a wrong kind, a nameless object,
// a foreign apiVersion or a provisioner the driver does not serve is an
// error naming the key, because silently skipping it would recreate the
// silent-loss failure this feature closes.
//
// The provisioner check (KSA-14) is what bounds the operator's
// unrestricted storageclasses RBAC: the bootstrap role cannot pin
// StorageClass names (administrators declare them), but a stolen
// operand token still cannot make this operator write StorageClasses
// for foreign drivers — every declaration is rejected before apply().
//
// Error handling is PER ENTRY (issue #326).  A single bad key used to
// abort the whole set: one typo in one class silently held every other
// declared class back — including the restore-on-upgrade the feature
// exists for, because the pass returned before applying anything.  Now
// every key is parsed and validated on its own; the errors of the
// rejected entries are joined and returned ALONGSIDE the valid objects,
// which the caller applies.  Loud is preserved (the joined error names
// each offending key, Reconcile reports it and retries in 10 s), the
// blast radius is not.
//
// Duplicate names (issue #326): two keys declaring the same
// metadata.name used to be resolved by the sorted-key walk, so the
// alphabetically last entry won and the other declaration was ignored
// without a word.  Sorted order is deterministic but nobody's intent:
// whichever of the two the operator picked, the administrator learned
// nothing about the other half of their ConfigMap.  Neither "last wins"
// nor "first wins" is defensible, so an ambiguous name is not applied
// at all: every key involved is named in one error and NO entry with
// that name is applied, until the administrator resolves the clash.
// Everything else in the ConfigMap still converges — the same
// per-entry rule as a malformed entry, and the same "bad declarations
// fail loudly, they never guess" contract as the provisioner pin.
//
// Returns the objects to apply (in sorted key order, so the pass is
// reproducible) and the joined per-entry errors, either of which may be
// empty.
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

	// First pass: parse and validate each entry on its own, remembering
	// which keys declare which name so the second pass can judge
	// ambiguity without a second parse.
	var errs []error
	parsed := make(map[string]*unstructured.Unstructured, len(data))
	byName := make(map[string][]string, len(data))
	for _, key := range keys {
		obj, err := parseDeclaredStorageClass(key, data[key])
		if err != nil {
			errs = append(errs, err)
			continue
		}
		name := obj.GetName()
		parsed[key] = obj
		byName[name] = append(byName[name], key)
	}

	// Second pass, again in sorted key order: apply what is declared
	// exactly once, and report every ambiguous name once (at its first
	// key), naming all keys involved.
	objs := make([]*unstructured.Unstructured, 0, len(parsed))
	for _, key := range keys {
		obj, ok := parsed[key]
		if !ok {
			continue
		}
		declaredBy := byName[obj.GetName()]
		if len(declaredBy) > 1 {
			if declaredBy[0] == key {
				errs = append(errs, duplicateClassError(obj.GetName(), declaredBy))
			}
			continue
		}
		objs = append(objs, obj)
	}
	return objs, errors.Join(errs...)
}

// duplicateClassError is the per-entry report for a StorageClass name
// declared by more than one key; it names every key involved so the
// administrator knows which entries to reconcile, and says what the
// operator did about it (apply none of them).
func duplicateClassError(name string, keys []string) error {
	quoted := make([]string, 0, len(keys))
	for _, key := range keys {
		quoted = append(quoted, strconv.Quote(key))
	}
	return fmt.Errorf("%s keys %s all declare the StorageClass %q; the declaration is ambiguous, so none of them is applied — keep one of them (or give them distinct metadata.name values)",
		StorageClassConfigMapName, strings.Join(quoted, ", "), name)
}

// parseDeclaredStorageClass validates one ConfigMap entry: it must parse
// as a canonical (storage.k8s.io/v1) StorageClass with a metadata.name
// and the driver's own provisioner.  Errors name the key — a rejected
// entry is reported as that key's problem, never as a mystery.
func parseDeclaredStorageClass(key, manifest string) (*unstructured.Unstructured, error) {
	obj := &unstructured.Unstructured{}
	if err := yaml.Unmarshal([]byte(manifest), obj); err != nil {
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
	if obj.GetAPIVersion() != storageClassAPIVersion {
		return nil, fmt.Errorf("%s key %q: apiVersion %q is not the canonical %s",
			StorageClassConfigMapName, key, obj.GetAPIVersion(), storageClassAPIVersion)
	}
	provisioner, found, err := unstructured.NestedString(obj.Object, "provisioner")
	if err != nil {
		return nil, fmt.Errorf("%s key %q: reading provisioner: %w",
			StorageClassConfigMapName, key, err)
	}
	if !found || provisioner != config.Domain {
		return nil, fmt.Errorf("%s key %q declares provisioner %q; only KubuSAN's own driver %q is accepted",
			StorageClassConfigMapName, key, provisioner, config.Domain)
	}
	// Cluster-scoped regardless of what the declaration says.
	obj.SetNamespace("")
	return obj, nil
}

// ensureDeclaredStorageClasses applies the administrator's declared
// classes with the standard adoption semantics (apply): missing →
// create + marker, marked → move toward the declaration, present
// without marker → leave to its owner.  It runs after the embedded
// operand loop, so the CSIDriver the classes reference exists before
// a provisioner first consults them.
//
// Rejected declarations (malformed, ambiguous) never hold the valid
// ones back (issue #326): their per-entry errors are reported with the
// result of the apply run, after everything applicable has converged.
func (r *Reconciler) ensureDeclaredStorageClasses(ctx context.Context) error {
	objs, err := r.declaredStorageClasses(ctx)
	if len(objs) == 0 {
		return err
	}
	logger := log.FromContext(ctx).WithName("operand-reconciler")
	logger.V(1).Info("reconciling administrator-declared storage classes",
		"count", len(objs), "configMap", StorageClassConfigMapName)
	var errs []error
	if err != nil {
		errs = append(errs, err)
	}
	for _, obj := range objs {
		if err := r.apply(ctx, obj); err != nil {
			errs = append(errs, fmt.Errorf("StorageClass %q: %w", obj.GetName(), err))
		}
	}
	return errors.Join(errs...)
}
