// SPDX-License-Identifier: Apache-2.0

package operands

import (
	"context"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
)

// tuningPresence answers kubusanstorages presence per test.
type tuningPresence struct{ haveCRD bool }

func (p tuningPresence) ServerResourcesForGroupVersion(gv string) (*metav1.APIResourceList, error) {
	if gv != "kubusan.io/v1alpha1" {
		return &metav1.APIResourceList{}, nil
	}
	if !p.haveCRD {
		// The real shape: discovery of an unknown group answers a
		// NotFound StatusError (what resourcePresent tolerates).
		return nil, apierrors.NewNotFound(schema.GroupResource{Group: "kubusan.io", Resource: "kubusanstorages"}, "")
	}
	return &metav1.APIResourceList{APIResources: []metav1.APIResource{{Name: "kubusanstorages"}}}, nil
}

func tuningReconciler(t *testing.T, crds bool, crs ...runtime.Object) *Reconciler {
	t.Helper()
	return &Reconciler{
		Client:      fakeclient.NewClientBuilder().WithScheme(config.Scheme).WithRuntimeObjects(crs...).Build(),
		APIPresence: tuningPresence{haveCRD: crds},
		Namespace:   "kubusan-system",
	}
}

func storageCR(name string, created time.Time, tuning *v1alpha1.StorageTuning) *v1alpha1.KubuSanStorage {
	cr := &v1alpha1.KubuSanStorage{}
	cr.Name = name
	cr.Namespace = "kubusan-system"
	cr.CreationTimestamp = metav1.NewTime(created)
	cr.Spec.VgName = "kubusan-vg"
	cr.Spec.Tuning = tuning
	return cr
}

// nodeDS builds the tuning target operand plus returns it next to a
// bystander object.
func nodeDS(env ...[2]string) *unstructured.Unstructured {
	ds := &unstructured.Unstructured{}
	ds.SetKind("DaemonSet")
	ds.SetAPIVersion("apps/v1")
	ds.SetName(nodeDaemonSetName)
	ds.SetNamespace("kubusan-system")
	container := map[string]any{"name": tuningContainerName, "image": "op"}
	if len(env) > 0 {
		envList := make([]any, 0, len(env))
		for _, kv := range env {
			envList = append(envList, map[string]any{"name": kv[0], "value": kv[1]})
		}
		container["env"] = envList
	}
	if err := unstructured.SetNestedSlice(ds.Object, []any{container}, "spec", "template", "spec", "containers"); err != nil {
		panic(err)
	}
	return ds
}

func bystander() *unstructured.Unstructured {
	cm := &unstructured.Unstructured{}
	cm.SetKind("ConfigMap")
	cm.SetAPIVersion("v1")
	cm.SetName("bystander")
	cm.SetNamespace("kubusan-system")
	return cm
}

func containerEnv(t *testing.T, ds *unstructured.Unstructured) map[string]string {
	t.Helper()
	containers, _, err := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "containers")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, item := range containers {
		c := item.(map[string]any)
		raw, _, _ := unstructured.NestedSlice(c, "env")
		for _, e := range raw {
			m := e.(map[string]any)
			out[m["name"].(string)] = m["value"].(string)
		}
	}
	return out
}

func dur(s string) *metav1.Duration {
	d, err := time.ParseDuration(s)
	if err != nil {
		panic(err)
	}
	return &metav1.Duration{Duration: d}
}

func i32(v int32) *int32 { return &v }

func TestApplyStorageTuningFullInjection(t *testing.T) {
	r := tuningReconciler(t, true, storageCR("wizard", time.Unix(100, 0), &v1alpha1.StorageTuning{
		AutoextendDisabled:  true,
		AutoextendInterval:  dur("2m"),
		AutoextendThreshold: i32(90),
		AutoextendPercent:   i32(15),
		HostCmdTimeout:      dur("90s"),
		ReserveFloorGB:      i32(20),
		ReservePct:          i32(5),
		ForecastWindow:      dur("30m"),
	}))
	ds, cm := nodeDS(), bystander()

	out, err := r.applyStorageTuning(context.Background(), []*unstructured.Unstructured{ds, cm})
	if err != nil {
		t.Fatalf("applyStorageTuning: %v", err)
	}
	// Bystander untouched (identity), target replaced by a copy.
	if out[1] != cm {
		t.Error("non-target object must be passed through unchanged")
	}
	if out[0] == ds {
		t.Error("injection must deep-copy the workload, not mutate the cached manifest")
	}
	if e := containerEnv(t, ds); len(e) != 0 {
		t.Errorf("cached manifest mutated: %v", e)
	}

	got := containerEnv(t, out[0])
	want := map[string]string{
		"KUBUSAN_AUTOEXTEND_DISABLED":  "true",
		"KUBUSAN_AUTOEXTEND_INTERVAL":  "2m0s",
		"KUBUSAN_AUTOEXTEND_THRESHOLD": "90",
		"KUBUSAN_AUTOEXTEND_PERCENT":   "15",
		"KUBUSAN_HOST_CMD_TIMEOUT":     "1m30s",
		// Issue #663: the capacity reserve knobs travel with every
		// pass too - the node poller reads the forecast window, and
		// keeping the injection workload-agnostic keeps it stable.
		"KUBUSAN_RESERVE_FLOOR_GB": "20",
		"KUBUSAN_RESERVE_PCT":      "5",
		"KUBUSAN_FORECAST_WINDOW":  "30m0s",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("env %s = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
}

// csiDeployment builds the second tuning target (issue #663): the
// Deployment whose csi-plugin container runs the CreateVolume
// capacity admission.
func csiDeployment(env ...[2]string) *unstructured.Unstructured {
	d := &unstructured.Unstructured{}
	d.SetKind("Deployment")
	d.SetAPIVersion("apps/v1")
	d.SetName(controllerTuningName)
	d.SetNamespace("kubusan-system")
	container := map[string]any{"name": csiPluginContainerName, "image": "op"}
	if len(env) > 0 {
		envList := make([]any, 0, len(env))
		for _, kv := range env {
			envList = append(envList, map[string]any{"name": kv[0], "value": kv[1]})
		}
		container["env"] = envList
	}
	if err := unstructured.SetNestedSlice(d.Object, []any{container}, "spec", "template", "spec", "containers"); err != nil {
		panic(err)
	}
	return d
}

func TestApplyStorageTuningReachesCSIControllerAdmission(t *testing.T) {
	r := tuningReconciler(t, true, storageCR("wizard", time.Unix(100, 0), &v1alpha1.StorageTuning{
		ReserveFloorGB: i32(0),
		ForecastWindow: dur("15m"),
	}))
	csi, ds := csiDeployment([2]string{"NODE_NAME", "n1"}), nodeDS()

	out, err := r.applyStorageTuning(context.Background(), []*unstructured.Unstructured{csi, ds})
	if err != nil {
		t.Fatal(err)
	}
	got := containerEnv(t, out[0])
	if got["KUBUSAN_RESERVE_FLOOR_GB"] != "0" || got["KUBUSAN_FORECAST_WINDOW"] != "15m0s" {
		t.Errorf("admission knobs must reach csi-plugin: %v", got)
	}
	if got["NODE_NAME"] != "n1" {
		t.Errorf("foreign env must survive: %v", got)
	}
	// A zero floor is a REAL value (reserve nothing) - it must be
	// injected, not skipped as if unset.
	if len(got) != 3 {
		t.Errorf("exactly floor+window+foreign env, got %v", got)
	}
	// The node DS is a target too (same knobs, one mechanism).
	if e := containerEnv(t, out[1]); e["KUBUSAN_FORECAST_WINDOW"] != "15m0s" {
		t.Errorf("node workload must carry the same tuning: %v", e)
	}
}

func TestApplyStorageTuningRemovalConvergesOnCSIDeployment(t *testing.T) {
	r := tuningReconciler(t, true, storageCR("wizard", time.Unix(100, 0), nil))
	csi := csiDeployment(
		[2]string{"NODE_NAME", "n1"},
		[2]string{"KUBUSAN_RESERVE_FLOOR_GB", "30"},
		[2]string{"KUBUSAN_FORECAST_WINDOW", "30m0s"},
	)
	out, err := r.applyStorageTuning(context.Background(), []*unstructured.Unstructured{csi})
	if err != nil {
		t.Fatal(err)
	}
	got := containerEnv(t, out[0])
	if _, leaked := got["KUBUSAN_RESERVE_FLOOR_GB"]; leaked {
		t.Error("withdrew floor must vanish")
	}
	if _, leaked := got["KUBUSAN_FORECAST_WINDOW"]; leaked {
		t.Error("withdrew window must vanish")
	}
	if got["NODE_NAME"] != "n1" {
		t.Errorf("foreign env must survive removal: %v", got)
	}
}

func TestApplyStorageTuningForeignEnvSurvives(t *testing.T) {
	r := tuningReconciler(t, true, storageCR("wizard", time.Unix(100, 0), &v1alpha1.StorageTuning{
		AutoextendThreshold: i32(80),
	}))
	ds := nodeDS([2]string{"NODE_NAME", "n1"}, [2]string{"KUBUSAN_GROUP", "kubusan.io"})

	out, err := r.applyStorageTuning(context.Background(), []*unstructured.Unstructured{ds})
	if err != nil {
		t.Fatal(err)
	}
	got := containerEnv(t, out[0])
	if got["NODE_NAME"] != "n1" || got["KUBUSAN_GROUP"] != "kubusan.io" {
		t.Errorf("administrator env must survive: %v", got)
	}
	if got["KUBUSAN_AUTOEXTEND_THRESHOLD"] != "80" {
		t.Errorf("tuning not injected: %v", got)
	}
}

func TestApplyStorageTuningRemovalConverges(t *testing.T) {
	// The CR withdrew its tuning (fields deleted); the workload still
	// carries the variables the previous generation injected - the
	// pass must strip exactly the managed ones.
	r := tuningReconciler(t, true, storageCR("wizard", time.Unix(100, 0), nil))
	ds := nodeDS(
		[2]string{"NODE_NAME", "n1"},
		[2]string{"KUBUSAN_AUTOEXTEND_THRESHOLD", "70"},
		[2]string{"KUBUSAN_HOST_CMD_TIMEOUT", "5m0s"},
	)

	out, err := r.applyStorageTuning(context.Background(), []*unstructured.Unstructured{ds})
	if err != nil {
		t.Fatal(err)
	}
	got := containerEnv(t, out[0])
	if _, leaked := got["KUBUSAN_AUTOEXTEND_THRESHOLD"]; leaked {
		t.Error("withdrew tuning must vanish")
	}
	if _, leaked := got["KUBUSAN_HOST_CMD_TIMEOUT"]; leaked {
		t.Error("withdrew tuning must vanish")
	}
	if got["NODE_NAME"] != "n1" {
		t.Errorf("foreign env must survive removal: %v", got)
	}
}

func TestApplyStorageTuningNoCRNoTouch(t *testing.T) {
	r := tuningReconciler(t, true)
	ds, cm := nodeDS([2]string{"NODE_NAME", "n1"}), bystander()
	out, err := r.applyStorageTuning(context.Background(), []*unstructured.Unstructured{ds, cm})
	if err != nil {
		t.Fatal(err)
	}
	if out[0] != ds || out[1] != cm {
		t.Error("without CRs and without managed env the pass must be a no-op (identity)")
	}
}

func TestApplyStorageTuningCRDAbsent(t *testing.T) {
	r := tuningReconciler(t, false)
	ds := nodeDS()
	out, err := r.applyStorageTuning(context.Background(), []*unstructured.Unstructured{ds})
	if err != nil {
		t.Fatalf("absent CRD must not fail the operand pass: %v", err)
	}
	if out[0] != ds {
		t.Error("absent CRD must leave the operand untouched")
	}
}

func TestEffectiveStorageTuningOldestCRWins(t *testing.T) {
	base := time.Unix(1000, 0)
	older := storageCR("older", base, &v1alpha1.StorageTuning{AutoextendThreshold: i32(75)})
	newer := storageCR("newer", base.Add(time.Hour), &v1alpha1.StorageTuning{
		AutoextendThreshold: i32(95),
		AutoextendPercent:   i32(30),
	})

	env, conflicts := effectiveStorageTuning([]v1alpha1.KubuSanStorage{*newer, *older})
	if env["KUBUSAN_AUTOEXTEND_THRESHOLD"] != "75" {
		t.Errorf("oldest CR must win the knob, got %v", env)
	}
	// A knob only the newer CR sets still lands.
	if env["KUBUSAN_AUTOEXTEND_PERCENT"] != "30" {
		t.Errorf("uncontested knob must be taken: %v", env)
	}
	if len(conflicts) != 1 || conflicts[0].winner != "older" || conflicts[0].ignored != "newer" {
		t.Errorf("conflict must be reported with both names: %+v", conflicts)
	}
}

func TestEffectiveStorageTuningSameValueNoConflict(t *testing.T) {
	base := time.Unix(1000, 0)
	a := storageCR("a", base, &v1alpha1.StorageTuning{AutoextendThreshold: i32(80)})
	b := storageCR("b", base.Add(time.Hour), &v1alpha1.StorageTuning{AutoextendThreshold: i32(80)})
	env, conflicts := effectiveStorageTuning([]v1alpha1.KubuSanStorage{*a, *b})
	if env["KUBUSAN_AUTOEXTEND_THRESHOLD"] != "80" || len(conflicts) != 0 {
		t.Errorf("identical values must not report a conflict: %v %+v", env, conflicts)
	}
}

func TestInjectTuningEnvStableOrder(t *testing.T) {
	env := map[string]string{
		"KUBUSAN_HOST_CMD_TIMEOUT":     "90s",
		"KUBUSAN_AUTOEXTEND_DISABLED":  "true",
		"KUBUSAN_AUTOEXTEND_THRESHOLD": "70",
	}
	ds := nodeDS([2]string{"NODE_NAME", "n1"})
	out := injectTuningEnv([]*unstructured.Unstructured{ds}, env)

	containers, _, _ := unstructured.NestedSlice(out[0].Object, "spec", "template", "spec", "containers")
	c := containers[0].(map[string]any)
	raw, _, _ := unstructured.NestedSlice(c, "env")
	names := make([]string, 0, len(raw))
	for _, e := range raw {
		names = append(names, e.(map[string]any)["name"].(string))
	}
	got := strings.Join(names, ",")
	want := "NODE_NAME,KUBUSAN_AUTOEXTEND_DISABLED,KUBUSAN_AUTOEXTEND_THRESHOLD,KUBUSAN_HOST_CMD_TIMEOUT"
	if got != want {
		t.Errorf("env order = %s, want %s (stable, sorted after foreign vars)", got, want)
	}
}
