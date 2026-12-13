// SPDX-License-Identifier: Apache-2.0

// Least-privilege proof for the operand bootstrap RBAC:
// the reconciler must complete a full create+update pass with NOTHING
// but the roles deploy/kubernetes/rbac ships for it, and each role
// must refuse exactly the escalation attempts a stolen operator token
// would attempt.  envtest runs the real kube-apiserver with
// --authorization-mode=RBAC (controller-runtime's control-plane
// defaults), so these requests are authorized by production code, not
// a mock: the ClusterRole/Role YAMLs are applied verbatim and the
// reconciler runs against a client authenticated as the operand
// service account (envtest signs a client certificate for the user;
// the RBAC authorizer matches the ServiceAccount principal and its
// groups exactly like a real token would).
//
// What envtest cannot cover: the SCC API itself (no security.openshift.io
// in the control plane) and the CSV form of the same rules (no OLM here).
// The SCC name pins are still proven below — a SubjectAccessReview is
// answered by the real RBAC authorizer from the rules alone, with or
// without the kind existing; the CSV shape is pinned by the YAML policy
// test in internal/operator/csvpolicy (rbacpolicy_test.go).

package operands_test

import (
	"context"
	"os"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/operator/operands"
)

// operandRBACFiles are the role definitions an operand reconciler
// relies on, applied verbatim from the repository.
var operandRBACFiles = []string{
	"../../../deploy/kubernetes/rbac/operand_bootstrap.yaml",
	"../../../deploy/kubernetes/rbac/operand_daemonsets.yaml",
}

func applyRBACFiles(t *testing.T, ctx context.Context, paths []string) {
	t.Helper()
	for _, path := range paths {
		data, err := os.ReadFile(path) //nolint:gosec // fixed fixture paths from the repo tree
		if err != nil {
			t.Fatalf("reading %s: %v", path, err)
		}
		for _, doc := range strings.Split(string(data), "\n---") {
			if strings.TrimSpace(doc) == "" {
				continue
			}
			obj := &unstructured.Unstructured{}
			if err := yaml.Unmarshal([]byte(doc), obj); err != nil {
				t.Fatalf("parsing %s: %v", path, err)
			}
			if obj.GetKind() == "" {
				continue
			}
			if err := apiClient.Create(ctx, obj); err != nil {
				t.Fatalf("applying %s/%s from %s: %v",
					obj.GetKind(), obj.GetName(), path, err)
			}
			t.Cleanup(func() {
				_ = apiClient.Delete(context.Background(), obj)
			})
		}
	}
}

func corev1PodTemplate(name string) corev1.PodTemplateSpec {
	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"a": "b"}},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: name, Image: "example.com/nope:v1"}},
		},
	}
}

func TestOperandBootstrapLeastPrivilege(t *testing.T) {
	ctx := context.Background()
	applyRBACFiles(t, ctx, operandRBACFiles)

	au, err := testEnv.AddUser(envtest.User{
		Name: "system:serviceaccount:" + testNamespace + ":cluster-controller-manager",
		Groups: []string{
			"system:serviceaccounts",
			"system:serviceaccounts:" + testNamespace,
		},
	}, nil)
	if err != nil {
		t.Fatalf("AddUser: %v", err)
	}
	restricted, err := client.New(au.Config(), client.Options{Scheme: config.Scheme})
	if err != nil {
		t.Fatalf("client as the operand service account: %v", err)
	}

	// Wipe the operands earlier tests created, so this pass runs the
	// CREATE path (and the second pass the UPDATE path with `escalate`)
	// under the restricted identity.
	for _, o := range []client.Object{
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "aggregate-kubusan-view"}},
		&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "csi-node-plugin"}},
		&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "kubusan-lockd"}},
		&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "node-controller-manager"}},
	} {
		if err := apiClient.Delete(ctx, o); err != nil && !apierrors.IsNotFound(err) {
			t.Fatalf("clearing %s: %v", o.GetName(), err)
		}
	}

	r := &operands.Reconciler{Client: restricted, APIPresence: apiPresence, Namespace: testNamespace}
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("operand pass with the shipped (narrowed) roles: %v", err)
	}
	// envtest runs no DaemonSet controller: report the freshly created
	// lockd operand covered, or the lockd migration gate would
	// defer the second pass for the wrong reason.
	markLockdCovered(t)
	if err := r.Reconcile(ctx); err != nil {
		t.Fatalf("second operand pass (update path, named escalate): %v", err)
	}

	cr := &rbacv1.ClusterRole{}
	if err := apiClient.Get(ctx, client.ObjectKey{Name: "aggregate-kubusan-view"}, cr); err != nil {
		t.Errorf("aggregate ClusterRole after the restricted pass: %v", err)
	}
	ds := &appsv1.DaemonSet{}
	if err := apiClient.Get(ctx,
		client.ObjectKey{Namespace: testNamespace, Name: "node-controller-manager"}, ds); err != nil {
		t.Errorf("DaemonSet after the restricted pass: %v", err)
	}

	// The metrics scrape pair (#285) rode the very same restricted
	// create.  Regression pin for the OCP 4.22 field finding: the old
	// resourceName-pinned grant never matched the create (the
	// authorizer has no object name on a collection request), so the
	// pass starved on a real cluster while can-i - which evaluates a
	// name-bearing SAR - said yes.
	scrapeRole := &rbacv1.Role{}
	if err := apiClient.Get(ctx,
		client.ObjectKey{Namespace: testNamespace, Name: "kubusan-metrics-scrape"}, scrapeRole); err != nil {
		t.Errorf("scrape Role after the restricted pass: %v", err)
	}
	scrapeBinding := &rbacv1.RoleBinding{}
	if err := apiClient.Get(ctx,
		client.ObjectKey{Namespace: testNamespace, Name: "kubusan-metrics-scrape"}, scrapeBinding); err != nil {
		t.Errorf("scrape RoleBinding after the restricted pass: %v", err)
	}

	// The unrestricted roles-create stays escalation-capped: a Role
	// granting secrets - which the operator itself does not hold - is
	// refused even though the create verb matches.
	if err := restricted.Create(ctx, &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "overgrant"},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"},
		}},
	}); !apierrors.IsForbidden(err) {
		t.Errorf("creating a Role granting secrets (beyond the operator's own set): got %v, want Forbidden", err)
	}

	// --- what the SAME identity must NOT be able to do ---------------

	// 1. Create an aggregated wildcard ClusterRole.  RBAC cannot name-
	//    restrict create, so the create rule is unrestricted — the API
	//    server's escalation protection is what makes that safe, and
	//    `escalate` is name-pinned.  If this create succeeded, the
	//    narrowed roles would NOT contain the reported escalation hole.
	evil := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{
			Name: "evil-aggregator",
			Labels: map[string]string{
				"rbac.authorization.k8s.io/aggregate-to-admin": "true",
			},
		},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{"*"}, Resources: []string{"*"}, Verbs: []string{"*"},
		}},
	}
	if err := restricted.Create(ctx, evil); !apierrors.IsForbidden(err) {
		t.Errorf("creating an aggregated wildcard ClusterRole: got %v, want Forbidden", err)
	}
	t.Cleanup(func() {
		_ = apiClient.Delete(context.Background(), evil)
	})

	// 2. Read or edit any ClusterRole the reconciler does not own.
	victim := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "victim-role"},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{""}, Resources: []string{"secrets"},
			Verbs: []string{"get", "list"},
		}},
	}
	if err := apiClient.Create(ctx, victim); err != nil {
		t.Fatalf("creating the fixture role: %v", err)
	}
	t.Cleanup(func() { _ = apiClient.Delete(context.Background(), victim) })
	if err := restricted.Get(ctx, client.ObjectKey{Name: "victim-role"}, &rbacv1.ClusterRole{}); !apierrors.IsForbidden(err) {
		t.Errorf("reading an unowned ClusterRole: got %v, want Forbidden", err)
	}
	victimCopy := victim.DeepCopy()
	victimCopy.Rules[0].Verbs = []string{"get", "list", "watch", "delete"}
	if err := restricted.Update(ctx, victimCopy); !apierrors.IsForbidden(err) {
		t.Errorf("editing an unowned ClusterRole: got %v, want Forbidden", err)
	}

	// 2b. Even the OWNED role may not be edited beyond the operator's
	//     permission set: with no `escalate` granted, the escalation
	//     protection caps every write to the subset — the aggregate
	//     label cannot be turned into a ladder.
	agg := &rbacv1.ClusterRole{}
	if err := restricted.Get(ctx, client.ObjectKey{Name: "aggregate-kubusan-view"}, agg); err != nil {
		t.Fatalf("reading the owned role must work: %v", err)
	}
	ladder := agg.DeepCopy()
	ladder.Rules = append(ladder.Rules, rbacv1.PolicyRule{
		APIGroups: []string{"*"}, Resources: []string{"secrets"}, Verbs: []string{"get"},
	})
	if err := restricted.Update(ctx, ladder); !apierrors.IsForbidden(err) {
		t.Errorf("adding out-of-set rules to the owned aggregated role: got %v, want Forbidden", err)
	}

	// 3. Plant workloads in namespaces other than the install namespace
	//    (the daemonsets grant is the namespaced Role from
	//    operand_daemonsets.yaml).
	if err := restricted.Create(ctx, &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "squatter"},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"a": "b"}},
			Template: corev1PodTemplate("squatter"),
		},
	}); !apierrors.IsForbidden(err) {
		t.Errorf("creating a DaemonSet in another namespace: got %v, want Forbidden", err)
	}

	// 4. Bind anything (no rolebindings/clusterrolebindings rights).
	if err := restricted.Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "evil-binding"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "victim-role"},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "squatter", Namespace: "default"}},
	}); !apierrors.IsForbidden(err) {
		t.Errorf("creating a ClusterRoleBinding: got %v, want Forbidden", err)
	}

	// Positive control inside the install namespace: the namespaced
	// Role really does grant the reconciler's daemonset traffic.
	if err := restricted.List(ctx,
		&appsv1.DaemonSetList{}, client.InNamespace(testNamespace)); err != nil {
		t.Errorf("listing DaemonSets in the install namespace must work: %v", err)
	}

	// The lockd rollout traffic: pods may be listed and deleted in
	// the install namespace (and nowhere else), but never planted.
	if err := restricted.List(ctx, &corev1.PodList{},
		client.InNamespace(testNamespace)); err != nil {
		t.Errorf("listing pods in the install namespace must work (lockd rollout): %v", err)
	}
	if err := restricted.Delete(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "does-not-exist"},
	}); apierrors.IsForbidden(err) {
		t.Errorf("deleting a pod in the install namespace must be allowed (404 is fine, Forbidden is not): %v", err)
	}
	if err := restricted.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "squatter-pod"},
		Spec:       corev1PodTemplate("squatter").Spec,
	}); !apierrors.IsForbidden(err) {
		t.Errorf("creating a pod: got %v, want Forbidden", err)
	}
	if err := restricted.List(ctx, &corev1.PodList{},
		client.InNamespace("default")); !apierrors.IsForbidden(err) {
		t.Errorf("listing pods in another namespace: got %v, want Forbidden", err)
	}

	// --- resourceNames pins (KSA-14) ------------------------------------

	// The namespace grant must reach exactly the install namespaces:
	// a real patch attempt against an unrelated one is Forbidden.
	foreignNS := &unstructured.Unstructured{}
	foreignNS.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Namespace"))
	foreignNS.SetName("default")
	if err := restricted.Patch(ctx, foreignNS, client.RawPatch(types.MergePatchType,
		[]byte(`{"metadata":{"labels":{"kubusan.io/pwned":"true"}}}`))); !apierrors.IsForbidden(err) {
		t.Errorf("patching an unrelated namespace: got %v, want Forbidden", err)
	}

	// The name pins for every pinned cluster-scoped kind, evaluated as
	// SubjectAccessReviews for the operand identity: the authorizer
	// answers from the very rules under test (and unlike real requests
	// this also covers kinds envtest does not serve, which the SCC
	// additions in the same table rely on).
	operandSA := "system:serviceaccount:" + testNamespace + ":cluster-controller-manager"
	operandGroups := []string{"system:serviceaccounts", "system:serviceaccounts:" + testNamespace}
	for _, tc := range []struct {
		what, group, resource, name, namespace, verb string
		want                                         bool
	}{
		{"own CSIDriver readable", "storage.k8s.io", "csidrivers", "kubusan.io", "", "get", true},
		{"own CSIDriver writable", "storage.k8s.io", "csidrivers", "kubusan.io", "", "update", true},
		{"foreign CSIDriver readable", "storage.k8s.io", "csidrivers", "ebs.csi.aws.com", "", "get", false},
		{"foreign CSIDriver writable", "storage.k8s.io", "csidrivers", "ebs.csi.aws.com", "", "update", false},
		{"own PriorityClass writable", "scheduling.k8s.io", "priorityclasses", "kubusan-node-critical", "", "patch", true},
		{"foreign PriorityClass writable", "scheduling.k8s.io", "priorityclasses", "user-critical", "", "patch", false},
		{"own VolumeSnapshotClass writable", "snapshot.storage.k8s.io", "volumesnapshotclasses", "kubusan.io", "", "patch", true},
		{"foreign VolumeSnapshotClass writable", "snapshot.storage.k8s.io", "volumesnapshotclasses", "cloud-vsc", "", "patch", false},
		// StorageClass names are declared by administrators, so the
		// grant stays name-free by design; the parser pins the
		// provisioner instead (storageclasses.go).
		{"declared StorageClass writable", "storage.k8s.io", "storageclasses", "site-class", "", "update", true},
		{"install namespace patchable", "", "namespaces", "kubusan-system", "", "patch", true},
		{"overlay namespace patchable", "", "namespaces", "kubusan-storage", "", "patch", true},
		// The overlay moved out of the shared openshift-storage
		// (issue #319): the operator must not be able to relabel it
		// any more — that namespace's PSA policy is nobody else's.
		{"shared openshift-storage patchable", "", "namespaces", "openshift-storage", "", "patch", false},
		{"unrelated namespace patchable", "", "namespaces", "kube-node-lease", "", "patch", false},
		// SCC pins (KSA-14): envtest does not serve security.openshift.io,
		// so real requests cannot reach it — the SubjectAccessReview is
		// answered by the same RBAC authorizer from the rules alone, which
		// is exactly what the name pins must prove, for a kind the
		// control plane does not even have.
		{"built-in privileged SCC readable", "security.openshift.io", "securitycontextconstraints", "privileged", "", "get", false},
		{"built-in privileged SCC writable", "security.openshift.io", "securitycontextconstraints", "privileged", "", "update", false},
		{"built-in privileged SCC patchable", "security.openshift.io", "securitycontextconstraints", "privileged", "", "patch", false},
		{"built-in privileged SCC escalating", "security.openshift.io", "securitycontextconstraints", "privileged", "", "escalate", false},
		{"own node SCC readable", "security.openshift.io", "securitycontextconstraints", "kubusan-node", "", "get", true},
		{"own node SCC writable", "security.openshift.io", "securitycontextconstraints", "kubusan-node", "", "update", true},
		{"own node SCC grantable", "security.openshift.io", "securitycontextconstraints", "kubusan-node", "", "patch", true},
		{"own node SCC escalating", "security.openshift.io", "securitycontextconstraints", "kubusan-node", "", "escalate", true},
		// Even its OWN SCC the operator token may only escalate grants
		// into, never USE: SCC admission picks the most privileged SCC a
		// service account can use, so a `use` grant would re-privilege
		// the restricted operator pod (the proof pinned in docs/5).
		{"operator may not use its own SCC", "security.openshift.io", "securitycontextconstraints", "kubusan-node", "", "use", false},
		// SCC create is the documented collection exception: it binds
		// nobody until a principal joins, and every grant path rides the
		// name-pinned guard above (see the bootstrap yaml + csvpolicy).
		{"SCC create is name-free by design", "security.openshift.io", "securitycontextconstraints", "whatever", "", "create", true},
	} {
		got := accessAllowed(ctx, t, operandSA, operandGroups, tc.group, tc.resource, tc.name, tc.namespace, tc.verb)
		if got != tc.want {
			t.Errorf("%s (%s %s/%s %q): allowed=%v, want %v",
				tc.what, tc.verb, tc.group, tc.resource, tc.name, got, tc.want)
		}
	}
}

// accessAllowed asks the API server's authorizer (via SubjectAccessReview,
// created by the admin client, evaluated against the same RBAC) whether
// the given principal may perform the verb on the named resource.
func accessAllowed(ctx context.Context, t *testing.T, user string, groups []string,
	group, resource, name, namespace, verb string) bool {
	t.Helper()
	sar := &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   user,
			Groups: groups,
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Group:     group,
				Version:   "v1",
				Resource:  resource,
				Namespace: namespace,
				Name:      name,
				Verb:      verb,
			},
		},
	}
	if err := apiClient.Create(ctx, sar); err != nil {
		t.Fatalf("SubjectAccessReview %s %s/%s %q in %q: %v",
			verb, group, resource, name, namespace, err)
	}
	return sar.Status.Allowed
}
