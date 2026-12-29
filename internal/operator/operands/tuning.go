// SPDX-License-Identifier: Apache-2.0

package operands

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

// The storage wizard's tuning section (issue #131) makes the runtime
// knobs that used to be environment-only reachable through the CR:
// spec.tuning fields are injected as the KUBUSAN_* environment
// variables the workloads already read.  The injection happens here,
// in the operand pass, because that pass owns the workload specs (a
// full Update toward the generated truth): an injected value is
// therefore protected the same way every other operand field is, and
// REMOVING a field from the CR removes the variable on the next pass
// - the workloads re-converge to their built-in defaults without an
// administrator touching the DaemonSet.
//
// Targets: the node-controller-manager DaemonSet (the autoextend
// watcher and every host command run there) and the
// csi-controller-plugin Deployment's csi-plugin container, which
// since issues #641/#652 reads the capacity reserve knobs for its
// CreateVolume admission (issue #663 extends the tuning section with
// exactly those three).  The lock-manager pods read none of these.
// The CRD being absent (fresh install before CRDs land) or listing
// failing is never fatal for the operand pass - the untuned pass
// proceeds and the next pass retries.

const (
	// Autoextend knob variables, matching the parser in
	// internal/manager/node/autoextend (ConfigFromEnv).
	autoextendDisabledEnv  = "KUBUSAN_AUTOEXTEND_DISABLED"
	autoextendIntervalEnv  = "KUBUSAN_AUTOEXTEND_INTERVAL"
	autoextendThresholdEnv = "KUBUSAN_AUTOEXTEND_THRESHOLD"
	autoextendPercentEnv   = "KUBUSAN_AUTOEXTEND_PERCENT"

	// tuningContainerName is the operand container running the node
	// controller manager binary (deploy/kubernetes/manager/node.yaml).
	tuningContainerName = "manager"

	// The CSI controller workload carrying the capacity admission
	// (deploy/kubernetes/csi/controller-plugin.yaml); issue #663
	// routes spec.tuning.reserveFloorGB/reservePct/forecastWindow to
	// it, because that is where CreateVolume consults them.
	controllerDeploymentKind = "Deployment"
	controllerTuningName     = "csi-controller-plugin"
	csiPluginContainerName   = "csi-plugin"
)

// tuningTarget is one operand container that receives the managed
// environment.  A knob read by several workloads simply has several
// targets; knobs only one workload reads travel to every target
// anyway (the parsers live per binary and ignore what they do not
// know), which keeps the injection byte-stable regardless of which
// CR set produced it.
type tuningTarget struct {
	kind      string
	name      string
	container string
}

// tuningTargets lists every workload the tuning section owns.
var tuningTargets = []tuningTarget{
	{daemonSetKind, nodeDaemonSetName, tuningContainerName},
	{controllerDeploymentKind, controllerTuningName, csiPluginContainerName},
}

// tuningEnvNames is the COMPLETE managed environment set: these names
// are exclusively owned by the tuning injection - removed from the
// workload when the CR does not set them (and never otherwise), so an
// administrator's own variables in the same container are untouched.
var tuningEnvNames = []string{
	autoextendDisabledEnv,
	autoextendIntervalEnv,
	autoextendThresholdEnv,
	autoextendPercentEnv,
	config.HostCmdTimeoutEnvVar,
	config.ReserveFloorEnvVar,
	config.ReservePctEnvVar,
	config.ForecastWindowEnvVar,
}

// applyStorageTuning returns objs with the effective CR tuning
// injected into the tuning-target workloads (node DaemonSet + CSI
// controller Deployment).  The returned slice may share the
// untouched objects of objs; a mutated workload is replaced by a deep
// copy so the cached embedded manifests stay pristine for the next
// pass (the values change at runtime, unlike the template-hash stamp,
// and mutating the cache would leak one CR generation's values into
// later passes).
func (r *Reconciler) applyStorageTuning(ctx context.Context, objs []*unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	present, err := resourcePresent(r.APIPresence, v1alpha1.GroupVersion.String(), "kubusanstorages")
	if err != nil || !present {
		return objs, err
	}
	var list v1alpha1.KubuSanStorageList
	if err := r.Client.List(ctx, &list, client.InNamespace(r.Namespace)); err != nil {
		return objs, err
	}
	env, conflicts := effectiveStorageTuning(list.Items)
	logger := log.FromContext(ctx).WithName("operand-reconciler")
	for _, c := range conflicts {
		// Loud on purpose: silently dropping one admin's tuning value
		// is exactly the kind of surprise this driver documents away.
		logger.Info("storage tuning conflict: older CR wins",
			"knob", c.knob, "winner", c.winner, "ignored", c.ignored)
	}
	if len(env) == 0 && !hasTuningEnv(objs) {
		// Nothing to inject and nothing to remove: return the very
		// same objects so the pass stays byte-identical to the
		// untuned one (no spurious Update, no pod-template churn).
		return objs, nil
	}
	return injectTuningEnv(objs, env), nil
}

// tuningConflict describes one dropped tuning value for the log.
type tuningConflict struct {
	knob    string
	winner  string
	ignored string
}

// effectiveStorageTuning maps the CRs' tuning sections onto the
// environment.  Deterministic precedence where several CRs (the API
// allows more than one) set the same knob: the CR with the oldest
// creationTimestamp (ties broken by name) wins - "the storage the
// cluster has served longest is the one whose tuning the cluster has
// been living with".  Every dropped value is reported.
func effectiveStorageTuning(items []v1alpha1.KubuSanStorage) (map[string]string, []tuningConflict) {
	sorted := make([]v1alpha1.KubuSanStorage, len(items))
	copy(sorted, items)
	sort.SliceStable(sorted, func(i, j int) bool {
		ti, tj := sorted[i].GetCreationTimestamp(), sorted[j].GetCreationTimestamp()
		if !ti.Equal(&tj) {
			return ti.Before(&tj)
		}
		return sorted[i].GetName() < sorted[j].GetName()
	})

	env := map[string]string{}
	owner := map[string]string{}
	var conflicts []tuningConflict
	set := func(knob, value, from string) {
		if prev, taken := owner[knob]; taken {
			if env[knob] != value {
				conflicts = append(conflicts, tuningConflict{knob: knob, winner: prev, ignored: from})
			}
			return
		}
		owner[knob] = from
		env[knob] = value
	}

	for _, cr := range sorted {
		t := cr.Spec.Tuning
		if t == nil {
			continue
		}
		from := cr.GetName()
		if t.AutoextendDisabled {
			set(autoextendDisabledEnv, "true", from)
		}
		if t.AutoextendInterval != nil {
			set(autoextendIntervalEnv, t.AutoextendInterval.Duration.String(), from)
		}
		if t.AutoextendThreshold != nil {
			set(autoextendThresholdEnv, strconv.Itoa(int(*t.AutoextendThreshold)), from)
		}
		if t.AutoextendPercent != nil {
			set(autoextendPercentEnv, strconv.Itoa(int(*t.AutoextendPercent)), from)
		}
		if t.HostCmdTimeout != nil {
			set(config.HostCmdTimeoutEnvVar, t.HostCmdTimeout.Duration.String(), from)
		}
		if t.ReserveFloorGB != nil {
			set(config.ReserveFloorEnvVar, strconv.Itoa(int(*t.ReserveFloorGB)), from)
		}
		if t.ReservePct != nil {
			set(config.ReservePctEnvVar, strconv.Itoa(int(*t.ReservePct)), from)
		}
		if t.ForecastWindow != nil {
			set(config.ForecastWindowEnvVar, t.ForecastWindow.Duration.String(), from)
		}
	}
	return env, conflicts
}

// hasTuningEnv reports whether any tuning-target container still
// carries a managed variable (the removal-convergence check: an
// emptied tuning section must still visit the container to strip the
// variables its earlier generation injected).
func hasTuningEnv(objs []*unstructured.Unstructured) bool {
	for _, obj := range objs {
		if !isTuningTarget(obj) {
			continue
		}
		if eachTuningContainer(obj, func(env []any) bool {
			for _, item := range env {
				if e, ok := item.(map[string]any); ok && isTuningEnvName(e["name"]) {
					return true
				}
			}
			return false
		}) {
			return true
		}
	}
	return false
}

func isTuningEnvName(v any) bool {
	name, ok := v.(string)
	if !ok {
		return false
	}
	for _, n := range tuningEnvNames {
		if n == name {
			return true
		}
	}
	return false
}

// injectTuningEnv replaces the managed variables in every tuning
// target container with exactly `env` (sorted, so the pod-template
// hash is stable across passes and a steady CR causes no rollout).
func injectTuningEnv(objs []*unstructured.Unstructured, env map[string]string) []*unstructured.Unstructured {
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	sort.Strings(names)

	out := make([]*unstructured.Unstructured, len(objs))
	for i, obj := range objs {
		if !isTuningTarget(obj) {
			out[i] = obj
			continue
		}
		clone := obj.DeepCopy()
		if err := setTuningEnv(clone, names, env); err != nil {
			// The embedded manifest shape is generated; a container
			// without an env list is handled, so this can only be a
			// structural surprise - keep the operand as-is and loud.
			log.Log.WithName("operand-reconciler").Error(err,
				"could not inject storage tuning", "operand", obj.GetName())
			out[i] = obj
			continue
		}
		out[i] = clone
	}
	return out
}

// isTuningTarget: every workload in tuningTargets (node DaemonSet and
// CSI controller Deployment, issue #663).
func isTuningTarget(obj *unstructured.Unstructured) bool {
	return tuningContainerOf(obj) != ""
}

// tuningContainerOf returns the tuned container name of this workload,
// or "" when the object is no tuning target.
func tuningContainerOf(obj *unstructured.Unstructured) string {
	for _, t := range tuningTargets {
		if obj.GetKind() == t.kind && obj.GetName() == t.name {
			return t.container
		}
	}
	return ""
}

// setTuningEnv rewrites the tuned container's env (manager on the
// node DaemonSet, csi-plugin on the controller Deployment): foreign
// variables keep their place and value, managed names are dropped and
// re-appended from the effective set.
func setTuningEnv(obj *unstructured.Unstructured, sortedNames []string, env map[string]string) error {
	wanted := tuningContainerOf(obj)
	containers, found, err := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "containers")
	if err != nil {
		return fmt.Errorf("reading containers: %w", err)
	}
	if !found {
		return errors.New("workload has no pod containers")
	}
	changed := false
	for _, item := range containers {
		c, ok := item.(map[string]any)
		if !ok || c["name"] != wanted {
			continue
		}
		raw, _, err := unstructured.NestedSlice(c, "env")
		if err != nil {
			return fmt.Errorf("reading container env: %w", err)
		}
		kept := make([]any, 0, len(raw)+len(sortedNames))
		for _, e := range raw {
			if m, ok := e.(map[string]any); ok && isTuningEnvName(m["name"]) {
				changed = true
				continue // managed variable: rebuilt below
			}
			kept = append(kept, e)
		}
		for _, name := range sortedNames {
			kept = append(kept, map[string]any{"name": name, "value": env[name]})
			changed = true
		}
		if err := unstructured.SetNestedSlice(c, kept, "env"); err != nil {
			return fmt.Errorf("writing container env: %w", err)
		}
	}
	if !changed {
		return nil
	}
	return unstructured.SetNestedSlice(obj.Object, containers, "spec", "template", "spec", "containers")
}

// eachTuningContainer runs fn over the tuned containers' env lists of
// a tuning-target workload; fn's true answer short-circuits (has-style
// use).  Malformed shapes count as "no env".
func eachTuningContainer(obj *unstructured.Unstructured, fn func(env []any) bool) bool {
	wanted := tuningContainerOf(obj)
	containers, found, err := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "containers")
	if err != nil || !found {
		return false
	}
	for _, item := range containers {
		c, ok := item.(map[string]any)
		if !ok || c["name"] != wanted {
			continue
		}
		raw, _, err := unstructured.NestedSlice(c, "env")
		if err != nil {
			continue
		}
		if fn(raw) {
			return true
		}
	}
	return false
}
