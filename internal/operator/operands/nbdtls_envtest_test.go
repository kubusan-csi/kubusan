// SPDX-License-Identifier: Apache-2.0

// envtest coverage for issue #555: the effective NBD TLS status may
// only report Enabled with current rollout evidence, and every failure
// (transient read failure, Secret write denial, malformed generated
// manifest, rollout prerequisite) must PRESERVE the live node template
// instead of converging it toward plaintext.  The real kube-apiserver
// of the shared suite proves the "leave the live object untouched"
// half — these are the scenarios where the old code wrote the
// plaintext base over a serving TLS DaemonSet.  envtest runs no
// DaemonSet controller, so the tests play its role with status writes
// (the same idiom markLockdCovered uses).

package operands_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/operator/operands"
)

// --- fixtures ------------------------------------------------------------

// nbdTLSCleanup removes the three objects an NBD TLS scenario touches
// and waits for the node workload to be gone, so each test starts and
// ends on a clean slate despite the shared API server.
func nbdTLSCleanup(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	for _, o := range []client.Object{
		&v1alpha1.KubuSanConfig{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.KubuSanConfigSingletonName}},
		&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "node-controller-manager"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: config.NbdTLSSecretName}},
	} {
		if err := apiClient.Delete(ctx, o); err != nil && !apierrors.IsNotFound(err) {
			t.Fatalf("cleaning %s: %v", o.GetName(), err)
		}
	}
	for i := 0; i < 100; i++ {
		err := apiClient.Get(ctx,
			client.ObjectKey{Namespace: testNamespace, Name: "node-controller-manager"}, &appsv1.DaemonSet{})
		if apierrors.IsNotFound(err) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("node-controller-manager did not go away")
}

// nodeWorkloadState reports whether the LIVE node DaemonSet's q-s-d
// command carries the TLS credentials object, plus its resourceVersion
// (the untouched-proof: a plaintext re-apply would change it).
func nodeWorkloadState(t *testing.T) (wired bool, rv string) {
	t.Helper()
	ds := &appsv1.DaemonSet{}
	if err := apiClient.Get(context.Background(),
		client.ObjectKey{Namespace: testNamespace, Name: "node-controller-manager"}, ds); err != nil {
		t.Fatal(err)
	}
	var command []string
	for _, c := range ds.Spec.Template.Spec.InitContainers {
		if c.Name == "qemu-storage-daemon" {
			command = c.Command
		}
	}
	return strings.Contains(strings.Join(command, " "), "id=nbdtls"), ds.ResourceVersion
}

// setNodeTLSRollout plays the DaemonSet controller for the node
// workload: either every desired pod is updated on an observed
// generation (the evidence the report demands) or none is.
func setNodeTLSRollout(t *testing.T, complete bool) {
	t.Helper()
	ctx := context.Background()
	ds := &appsv1.DaemonSet{}
	if err := apiClient.Get(ctx,
		client.ObjectKey{Namespace: testNamespace, Name: "node-controller-manager"}, ds); err != nil {
		t.Fatal(err)
	}
	ds.Status = appsv1.DaemonSetStatus{
		ObservedGeneration:     ds.Generation,
		DesiredNumberScheduled: 1,
		NumberReady:            1,
		NumberAvailable:        1,
	}
	if complete {
		ds.Status.UpdatedNumberScheduled = 1
	}
	if err := apiClient.Status().Update(ctx, ds); err != nil {
		t.Fatal(err)
	}
}

func singletonTLSStatus(t *testing.T) *v1alpha1.KubuSanConfig {
	t.Helper()
	got := &v1alpha1.KubuSanConfig{}
	if err := apiClient.Get(context.Background(),
		client.ObjectKey{Name: v1alpha1.KubuSanConfigSingletonName}, got); err != nil {
		t.Fatal(err)
	}
	return got
}

func wantTLSCondition(t *testing.T, cfg *v1alpha1.KubuSanConfig, condType string,
	status metav1.ConditionStatus, reason string) {
	t.Helper()
	c := meta.FindStatusCondition(cfg.Status.Conditions, condType)
	if c == nil {
		t.Errorf("condition %s missing; have %+v", condType, cfg.Status.Conditions)
		return
	}
	if c.Status != status || c.Reason != reason {
		t.Errorf("condition %s = %s/%s, want %s/%s", condType, c.Status, c.Reason, status, reason)
	}
}

// tlsFaultClient wraps the envtest admin client with the failure
// injections issue #555 needs: a denial on creating the NBD TLS
// Secret, a counted transient Get failure on the singleton, and a
// concurrent spec write performed on the Nth singleton Get (the race
// between gate resolution and reporting).
type tlsFaultClient struct {
	client.Client
	denySecretCreate bool
	configGetFaults  int
	bumpOnGetN       int // 0 = never; otherwise a 1-based singleton-Get counter
	gets             int
}

func (f *tlsFaultClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if f.denySecretCreate && obj.GetName() == config.NbdTLSSecretName {
		return apierrors.NewForbidden(corev1.Resource("secrets"), config.NbdTLSSecretName,
			errors.New("denied by test"))
	}
	return f.Client.Create(ctx, obj, opts...)
}

func (f *tlsFaultClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*v1alpha1.KubuSanConfig); ok {
		if f.configGetFaults > 0 {
			f.configGetFaults--
			return apierrors.NewInternalError(errors.New("etcdserver: request timed out (test injection)"))
		}
		if f.bumpOnGetN > 0 {
			f.gets++
			if f.gets == f.bumpOnGetN {
				// A concurrent GUI write lands between the gate read
				// (Get #1) and the report (Get #2).
				cur := &v1alpha1.KubuSanConfig{}
				if err := f.Client.Get(ctx, key, cur); err != nil {
					return err
				}
				cur.Spec.NBDTLS = v1alpha1.NBDTLSxDisabled
				if err := f.Client.Update(ctx, cur); err != nil {
					return err
				}
			}
		}
	}
	return f.Client.Get(ctx, key, obj, opts...)
}

func newTLSFaultReconciler(faults *tlsFaultClient) *operands.Reconciler {
	r := newReconciler()
	r.Client = faults
	return r
}

// nbdTLSEnableBaseline drives the namespace through the enable until
// the singleton reports effective=enabled, and returns the pass that
// got there.  Preconditions: nbdTLSCleanup ran first.
func nbdTLSEnableBaseline(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	cfg := &v1alpha1.KubuSanConfig{
		ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.KubuSanConfigSingletonName},
		Spec:       v1alpha1.KubuSanConfigSpec{NBDTLS: v1alpha1.NBDTLSxEnabled},
	}
	if err := apiClient.Create(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	r := newReconciler()
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("enable pass: %v", err)
	}
	wired, _ := nodeWorkloadState(t)
	if !wired {
		t.Fatal("the enable pass must converge the node workload onto the TLS transport")
	}
	// The DaemonSet cannot have rolled out yet (nothing updated its
	// status) — reporting Enabled here is exactly the #555 bug.
	if s := singletonTLSStatus(t); s.Status.EffectiveNBDTLS == v1alpha1.NBDTLSxEnabled {
		t.Error("effectiveNBDTLS reported Enabled without rollout evidence")
	}
	markLockdCovered(t)
	setNodeTLSRollout(t, true)
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("evidence pass: %v", err)
	}
	if s := singletonTLSStatus(t); s.Status.EffectiveNBDTLS != v1alpha1.NBDTLSxEnabled {
		t.Errorf("effectiveNBDTLS = %q, want enabled once the rollout is proven", s.Status.EffectiveNBDTLS)
	}
}

// --- scenarios -----------------------------------------------------------

func TestNbdTLSEnvtestEnableRolloutEvidenceAndSteadyState(t *testing.T) {
	t.Setenv(config.NbdTLSEnvVar, "")
	nbdTLSCleanup(t)
	t.Cleanup(func() { nbdTLSCleanup(t) })
	ctx := context.Background()

	nbdTLSEnableBaseline(t)

	cfg := singletonTLSStatus(t)
	wantTLSCondition(t, cfg, "Available", metav1.ConditionTrue, "Reconciled")
	wantTLSCondition(t, cfg, "NBDTLSApplied", metav1.ConditionTrue, "Applied")
	wantTLSCondition(t, cfg, "NBDTLSReady", metav1.ConditionTrue, "RolloutObserved")
	if cfg.Status.ObservedGeneration != cfg.Generation {
		t.Errorf("observedGeneration = %d, want %d", cfg.Status.ObservedGeneration, cfg.Generation)
	}

	// Steady state: neither the node workload nor the singleton status
	// is rewritten (no churn, no event spam).
	_, nodeRVBefore := nodeWorkloadState(t)
	statusRVBefore := singletonTLSStatus(t).ResourceVersion
	if err := newReconciler().Reconcile(ctx); err != nil {
		t.Fatalf("steady-state pass: %v", err)
	}
	wired, nodeRV := nodeWorkloadState(t)
	if !wired {
		t.Error("the steady-state pass must keep the TLS transport")
	}
	if nodeRV != nodeRVBefore {
		t.Errorf("steady state rewrote the node DaemonSet: %s -> %s", nodeRVBefore, nodeRV)
	}
	if rv := singletonTLSStatus(t).ResourceVersion; rv != statusRVBefore {
		t.Errorf("steady state rewrote the singleton status: %s -> %s", statusRVBefore, rv)
	}
}

func TestNbdTLSEnvtestDisablePendingKeepsLastConfirmed(t *testing.T) {
	t.Setenv(config.NbdTLSEnvVar, "")
	nbdTLSCleanup(t)
	t.Cleanup(func() { nbdTLSCleanup(t) })
	ctx := context.Background()

	nbdTLSEnableBaseline(t)

	// Flip off: the operand pass rewrites the template toward
	// plaintext, but the fleet still runs TLS pods until the rollout
	// completes — the effective status must keep its last confirmed
	// "enabled" through that window (issue #555).
	cfg := singletonTLSStatus(t)
	cfg.Spec.NBDTLS = v1alpha1.NBDTLSxDisabled
	if err := apiClient.Update(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if err := newReconciler().Reconcile(ctx); err != nil {
		t.Fatalf("disable pass: %v", err)
	}
	wired, _ := nodeWorkloadState(t)
	if wired {
		t.Error("the disable pass must apply the plaintext template")
	}
	got := singletonTLSStatus(t)
	if got.Status.EffectiveNBDTLS != v1alpha1.NBDTLSxEnabled {
		t.Errorf("effectiveNBDTLS = %q; TLS pods still serve, the last confirmed value must stand",
			got.Status.EffectiveNBDTLS)
	}
	wantTLSCondition(t, got, "NBDTLSApplied", metav1.ConditionTrue, "Applied")
	wantTLSCondition(t, got, "NBDTLSReady", metav1.ConditionFalse, "RolloutPending")

	// The controller catches up; only now does the effective
	// transport flip.
	setNodeTLSRollout(t, true)
	if err := newReconciler().Reconcile(ctx); err != nil {
		t.Fatalf("post-rollout pass: %v", err)
	}
	got = singletonTLSStatus(t)
	if got.Status.EffectiveNBDTLS != v1alpha1.NBDTLSxDisabled {
		t.Errorf("effectiveNBDTLS = %q, want disabled once the plaintext fleet is proven",
			got.Status.EffectiveNBDTLS)
	}
	wantTLSCondition(t, got, "NBDTLSReady", metav1.ConditionTrue, "RolloutObserved")
}

func TestNbdTLSEnvtestSecretDenialPreservesServingTLS(t *testing.T) {
	t.Setenv(config.NbdTLSEnvVar, "")
	nbdTLSCleanup(t)
	t.Cleanup(func() { nbdTLSCleanup(t) })
	ctx := context.Background()

	nbdTLSEnableBaseline(t)

	// The flagship #555 regression: a serving TLS node DaemonSet whose
	// Secret vanished and cannot be recreated.  The old code applied
	// the plaintext base over it while the status still said Enabled.
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Namespace: testNamespace, Name: config.NbdTLSSecretName,
	}}
	if err := apiClient.Delete(ctx, secret); err != nil {
		t.Fatal(err)
	}
	wiredBefore, rvBefore := nodeWorkloadState(t)
	if !wiredBefore {
		t.Fatal("baseline lost its TLS wiring")
	}

	r := newTLSFaultReconciler(&tlsFaultClient{Client: apiClient, denySecretCreate: true})
	err := r.Reconcile(ctx)
	if err == nil {
		t.Fatal("the Secret denial must fail the pass, not converge plaintext")
	}
	if !strings.Contains(err.Error(), "NBD TLS") {
		t.Errorf("the error must name the NBD TLS step: %v", err)
	}
	wired, rv := nodeWorkloadState(t)
	if !wired {
		t.Error("the failed pass reverted a serving TLS node workload to plaintext")
	}
	if rv != rvBefore {
		t.Errorf("the failed pass wrote the node DaemonSet anyway: %s -> %s", rvBefore, rv)
	}
	got := singletonTLSStatus(t)
	if got.Status.EffectiveNBDTLS != v1alpha1.NBDTLSxEnabled {
		t.Errorf("effectiveNBDTLS = %q, want the last confirmed enabled while TLS still serves",
			got.Status.EffectiveNBDTLS)
	}
	wantTLSCondition(t, got, "NBDTLSApplied", metav1.ConditionFalse, "SecretUnavailable")
	wantTLSCondition(t, got, "NBDTLSReady", metav1.ConditionFalse, "NotApplied")

	// The denial was transient: the retry recreates the Secret and the
	// steady reporting recovers.
	if err := newReconciler().Reconcile(ctx); err != nil {
		t.Fatalf("recovery pass: %v", err)
	}
	fresh := &corev1.Secret{}
	if err := apiClient.Get(ctx, client.ObjectKeyFromObject(secret), fresh); err != nil {
		t.Errorf("the retry must regenerate the key material: %v", err)
	}
	if err := newReconciler().Reconcile(ctx); err != nil {
		t.Fatalf("steady pass: %v", err)
	}
	got = singletonTLSStatus(t)
	wantTLSCondition(t, got, "NBDTLSApplied", metav1.ConditionTrue, "Applied")
	wantTLSCondition(t, got, "NBDTLSReady", metav1.ConditionTrue, "RolloutObserved")
	if got.Status.EffectiveNBDTLS != v1alpha1.NBDTLSxEnabled {
		t.Errorf("effectiveNBDTLS = %q, want enabled", got.Status.EffectiveNBDTLS)
	}
}

func TestNbdTLSEnvtestTransientReadFailurePreservesTransport(t *testing.T) {
	t.Setenv(config.NbdTLSEnvVar, "")
	nbdTLSCleanup(t)
	t.Cleanup(func() { nbdTLSCleanup(t) })
	ctx := context.Background()

	nbdTLSEnableBaseline(t)

	// A transient failure to read the gate must NOT converge the
	// enabled installation toward plaintext (or claim anything about
	// the transport): the node workload stays untouched, the
	// conditions go Unknown, and effective keeps its last confirmed
	// value (issue #555).
	_, rvBefore := nodeWorkloadState(t)
	observedBefore := singletonTLSStatus(t).Status.ObservedGeneration

	r := newTLSFaultReconciler(&tlsFaultClient{Client: apiClient, configGetFaults: 1})
	err := r.Reconcile(ctx)
	if err == nil || !strings.Contains(err.Error(), "resolving the NBD TLS gate") {
		t.Fatalf("the read failure must surface as a reconciliation error, got %v", err)
	}
	wired, rv := nodeWorkloadState(t)
	if !wired {
		t.Error("a failed gate read reverted the serving TLS template")
	}
	if rv != rvBefore {
		t.Errorf("the uncertain pass wrote the node DaemonSet: %s -> %s", rvBefore, rv)
	}
	got := singletonTLSStatus(t)
	wantTLSCondition(t, got, "Available", metav1.ConditionUnknown, "InputUncertain")
	wantTLSCondition(t, got, "NBDTLSApplied", metav1.ConditionUnknown, "InputUncertain")
	wantTLSCondition(t, got, "NBDTLSReady", metav1.ConditionUnknown, "InputUncertain")
	if got.Status.EffectiveNBDTLS != v1alpha1.NBDTLSxEnabled {
		t.Errorf("effectiveNBDTLS = %q, want the last confirmed value preserved", got.Status.EffectiveNBDTLS)
	}
	if got.Status.ObservedGeneration != observedBefore {
		t.Errorf("observedGeneration = %d, want the previous stamp %d to stand",
			got.Status.ObservedGeneration, observedBefore)
	}

	// The uncertainty must not stick: the next readable pass resolves
	// the gate and restores the honest steady picture.
	if err := newReconciler().Reconcile(ctx); err != nil {
		t.Fatalf("recovery pass: %v", err)
	}
	got = singletonTLSStatus(t)
	wantTLSCondition(t, got, "Available", metav1.ConditionTrue, "Reconciled")
	wantTLSCondition(t, got, "NBDTLSApplied", metav1.ConditionTrue, "Applied")
	wantTLSCondition(t, got, "NBDTLSReady", metav1.ConditionTrue, "RolloutObserved")
}

func TestNbdTLSEnvtestMalformedManifestDropsNodeWorkload(t *testing.T) {
	t.Setenv(config.NbdTLSEnvVar, "")
	nbdTLSCleanup(t)
	t.Cleanup(func() { nbdTLSCleanup(t) })
	ctx := context.Background()

	nbdTLSEnableBaseline(t)

	// A malformed generated node manifest (here: the q-s-d init
	// container gone) must not degrade into applying that base over
	// the serving TLS workload (issue #555): the injection failure
	// drops the operand and names itself in the conditions.
	objs, err := operands.Manifests()
	if err != nil {
		t.Fatal(err)
	}
	var broken bool
	for _, o := range objs {
		if o.GetKind() == "DaemonSet" && o.GetName() == "node-controller-manager" {
			unstructured.RemoveNestedField(o.Object, "spec", "template", "spec", "initContainers")
			broken = true
		}
	}
	if !broken {
		t.Fatal("the embedded operand set carries no node-controller-manager")
	}

	_, rvBefore := nodeWorkloadState(t)
	r := newReconciler()
	r.Manifests = objs
	err = r.Reconcile(ctx)
	if err == nil || !strings.Contains(err.Error(), "NBD TLS manifest injection failed") {
		t.Fatalf("the injection failure must reach the pass, got %v", err)
	}
	wired, rv := nodeWorkloadState(t)
	if !wired {
		t.Error("the malformed-manifest pass reverted the serving TLS template")
	}
	if rv != rvBefore {
		t.Errorf("the failed pass wrote the node DaemonSet anyway: %s -> %s", rvBefore, rv)
	}
	got := singletonTLSStatus(t)
	wantTLSCondition(t, got, "NBDTLSApplied", metav1.ConditionFalse, "ManifestInjectionFailed")
	if got.Status.EffectiveNBDTLS != v1alpha1.NBDTLSxEnabled {
		t.Errorf("effectiveNBDTLS = %q, want the last confirmed enabled while TLS still serves",
			got.Status.EffectiveNBDTLS)
	}
}

func TestNbdTLSEnvtestConcurrentGenerationChange(t *testing.T) {
	t.Setenv(config.NbdTLSEnvVar, "")
	nbdTLSCleanup(t)
	t.Cleanup(func() { nbdTLSCleanup(t) })
	ctx := context.Background()

	nbdTLSEnableBaseline(t)

	// A spec write lands between the gate resolution and the report
	// (issue #555 point 5): the report must stamp the generation it
	// RESOLVED, not whatever the re-read shows — otherwise the GUI
	// reads "converged" for a spec the pass never acted on.
	r := newTLSFaultReconciler(&tlsFaultClient{Client: apiClient, bumpOnGetN: 2})
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("pass with the mid-pass spec write: %v", err)
	}
	got := singletonTLSStatus(t)
	if got.Generation != 2 {
		t.Fatalf("the mid-pass write must bump the spec generation, got %d", got.Generation)
	}
	if got.Status.ObservedGeneration != 1 {
		t.Errorf("observedGeneration = %d, want the gate's generation 1, not the re-read 2",
			got.Status.ObservedGeneration)
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, "Available"); c == nil ||
		c.ObservedGeneration != 1 {
		t.Errorf("Available = %+v, want ObservedGeneration 1", c)
	}

	// The next pass picks the new generation up: the pending flip
	// converges on its own schedule.
	if err := newReconciler().Reconcile(ctx); err != nil {
		t.Fatalf("follow-up pass: %v", err)
	}
	got = singletonTLSStatus(t)
	if got.Status.ObservedGeneration != 2 {
		t.Errorf("observedGeneration = %d, want 2 once the pass acted on the new generation",
			got.Status.ObservedGeneration)
	}
}
