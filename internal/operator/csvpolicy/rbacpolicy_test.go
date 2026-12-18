// SPDX-License-Identifier: Apache-2.0

// rbacpolicy is the static least-privilege net for the operand
// bootstrap RBAC.  The behavioral proof lives in
// internal/operator/operands/rbac_envtest_test.go (a restricted
// reconciler pass against the real RBAC authorizer); this test is the
// complementary whitelist check because envtest cannot cover the OLM
// half: the CSV is generated from the same YAMLs and OLM re-shapes
// them (RoleBindings into install.spec.permissions, ClusterRoles into
// clusterPermissions), and no envtest runs OLM.  Together the two
// tests pin: nothing cluster-mutating without a resourceNames pin,
// daemonsets never cluster-wide, the owned-role rule exactly as
// designed, and the CSV shape matching.

package csvpolicy_test

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

const rbacDir = "../../../deploy/kubernetes/rbac"

// splitDocs splits a multi-document YAML file the way kubectl does.
func splitDocs(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // fixed test fixture paths, not user input
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	var out []map[string]any
	for _, doc := range strings.Split(string(data), "\n---") {
		if strings.TrimSpace(doc) == "" {
			continue
		}
		var obj map[string]any
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			t.Fatalf("parsing %s: %v", path, err)
		}
		if len(obj) > 0 {
			out = append(out, obj)
		}
	}
	return out
}

func asType[T any](t *testing.T, obj map[string]any) T {
	t.Helper()
	var out T
	encoded, err := yaml.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.UnmarshalStrict(encoded, &out); err != nil {
		t.Fatalf("decoding %T: %v", out, err)
	}
	return out
}

var mutationVerbs = []string{
	"create", "update", "patch", "delete", "deletecollection", "escalate", "bind",
}

// escalationResources are the resources on which a verb IS a
// privilege — they are how a grant turns into someone else's power,
// which is exactly the privilege-escalation risk.  The reconciler's other
// cluster-scoped operands (CSIDriver, VolumeSnapshotClass, namespace
// Pod-security labels, PriorityClass) are product configuration:
// mutating them is what the operator is for, and none of them can
// hand privileges to a third party.
var escalationResources = map[string]bool{
	"roles":                      true,
	"clusterroles":               true,
	"rolebindings":               true,
	"clusterrolebindings":        true,
	"securitycontextconstraints": true,
}

// isCreateEscapeHatch recognizes the documented name-free mutating
// rules.  RBAC cannot restrict create by resourceNames (a create is a
// collection request whose resource name is unknown at authorization
// time), so a pinned rule silently starves fresh installs — the OCP
// 4.22 field finding.  Two creates qualify, each with its own bound:
//
//   - clusterroles create: the API server's escalation protection caps
//     what a create may contain at the actor's own permission set
//     (no `escalate` is granted near roles/clusterroles).
//     internal/operator/operands/rbac_envtest_test.go proves both
//     halves against the real authorizer.
//   - securitycontextconstraints create (KSA-14): the operator owns
//     kubusan-node and must be able to create it on a fresh cluster —
//     the standard OpenShift operator pattern for self-managed SCCs.
//     There is no generic subset check to cap an SCC create, so the
//     bound here is different: an SCC binds no workload until a
//     principal joins it, and every path that adds principals —
//     the reconciler's grant, `oc adm policy add-scc-to-user` — rides
//     the grant guard ("use yourself or escalate"), whose escalate is
//     pinned to the single name kubusan-node.  The built-in platform
//     SCCs are therefore untouchable by a stolen operand token; only
//     the operand set's own SCC can be created or edited.
func isCreateEscapeHatch(rule rbacv1.PolicyRule) bool {
	if slices.Equal(rule.APIGroups, []string{rbacv1.GroupName}) &&
		slices.Equal(rule.Resources, []string{"clusterroles"}) &&
		slices.Equal(rule.Verbs, []string{"create"}) &&
		len(rule.ResourceNames) == 0 {
		return true
	}
	return slices.Equal(rule.APIGroups, []string{"security.openshift.io"}) &&
		slices.Equal(rule.Resources, []string{"securitycontextconstraints"}) &&
		slices.Equal(rule.Verbs, []string{"create"}) &&
		len(rule.ResourceNames) == 0
}

// TestOperandBootstrapNoUnscopedEscalation is the whitelist over
// every ClusterRole in operand_bootstrap.yaml.
func TestOperandBootstrapNoUnscopedEscalation(t *testing.T) {
	for _, obj := range splitDocs(t, rbacDir+"/operand_bootstrap.yaml") {
		if obj["kind"] != "ClusterRole" {
			continue
		}
		cr := asType[rbacv1.ClusterRole](t, obj)
		for i, rule := range cr.Rules {
			mutating := slices.ContainsFunc(rule.Verbs,
				func(v string) bool { return slices.Contains(mutationVerbs, v) })
			if slices.Contains(rule.Verbs, "*") {
				t.Errorf("%s rule %d: wildcard verb", cr.Name, i)
			}
			if mutating && len(rule.ResourceNames) == 0 && !isCreateEscapeHatch(rule) &&
				slices.ContainsFunc(rule.Resources, func(r string) bool { return escalationResources[r] }) {
				t.Errorf("%s rule %d mutates an escalation-capable resource without "+
					"resourceNames: %v", cr.Name, i, rule)
			}
			// `escalate` may only appear name-pinned on KubuSAN's own
			// node SCC (the grant guard documented in the file).  It
			// must NOT appear on roles/clusterroles: the operand
			// reconciler passes the escalation check through its own
			// permission set instead (see the kubusan.io read rule in
			// the same ClusterRole), so an aggregate-label ladder is
			// structurally impossible.  And it must NOT reach the
			// built-in `privileged` SCC — pinning it to kubusan-node
			// is the whole KSA-14 fix.
			if slices.Contains(rule.Verbs, "escalate") {
				if slices.Contains(rule.Resources, "clusterroles") ||
					slices.Contains(rule.Resources, "roles") {
					t.Errorf("%s rule %d grants escalate on roles/clusterroles; "+
						"the escalate-free design must not regress", cr.Name, i)
				}
				if !slices.Equal(rule.ResourceNames, []string{"kubusan-node"}) {
					t.Errorf("%s rule %d: escalate must be pinned to the "+
						"operator-owned kubusan-node SCC, got resourceNames %v", cr.Name, i, rule.ResourceNames)
				}
			}
			// DaemonSets must not appear cluster-wide in this file.
			if slices.Contains(rule.Resources, "daemonsets") {
				t.Errorf("%s rule %d: daemonsets must live in the namespaced "+
					"Role (operand_daemonsets.yaml), not in a ClusterRole", cr.Name, i)
			}
		}
	}
}

// TestOperandDaemonSetRoleScoped pins the namespaced half: exactly the
// DaemonSet verbs plus the read-only configmaps rule of the
// declaration feed, bound to the reconciler's own service account, in
// the installation-namespace idiom of this directory.
func TestOperandDaemonSetRoleScoped(t *testing.T) {
	var roles []rbacv1.Role
	var bindings []rbacv1.RoleBinding
	for _, obj := range splitDocs(t, rbacDir+"/operand_daemonsets.yaml") {
		switch obj["kind"] {
		case "Role":
			roles = append(roles, asType[rbacv1.Role](t, obj))
		case "RoleBinding":
			bindings = append(bindings, asType[rbacv1.RoleBinding](t, obj))
		default:
			t.Fatalf("unexpected kind %v in operand_daemonsets.yaml", obj["kind"])
		}
	}
	if len(roles) != 1 || len(bindings) != 1 {
		t.Fatalf("want one Role and one RoleBinding, got %d and %d", len(roles), len(bindings))
	}
	role, binding := roles[0], bindings[0]
	want := []rbacv1.PolicyRule{
		{
			APIGroups: []string{"apps"}, Resources: []string{"daemonsets"},
			Verbs: []string{"get", "list", "watch", "create", "update", "patch"},
		},
		// The OnDelete lockd rollout deletes one old-
		// template pod per pass; no create/edit on pods.
		{
			APIGroups: []string{""}, Resources: []string{"pods"},
			Verbs: []string{"get", "list", "watch", "delete"},
		},
		// Read-only access to the kubusan-storageclasses
		// declaration ConfigMap (storageclasses.go); the
		// operator never writes ConfigMaps.
		{
			APIGroups: []string{""}, Resources: []string{"configmaps"},
			Verbs: []string{"get"},
		},
		// NBD TLS key material (issue #374): create is the
		// collection verb of the generated kubusan-nbd-tls
		// Secret (RBAC cannot pin a name on create); the read
		// AND the #441 self-heal rewrite (rehomeLegacyClient
		// re-signs a legacy-subject client leaf under the
		// existing CA) are pinned to that one name, so no other
		// Secret in the namespace opens up.  update became
		// load-bearing in #446: without it the heal is denied
		// and a legacy Secret keeps qemu's authz-list denying
		// every NBD connection.  CA rotation stays a
		// delete-and-regenerate runbook: no delete verb.
		{
			APIGroups: []string{""}, Resources: []string{"secrets"},
			Verbs: []string{"create"},
		},
		{
			APIGroups: []string{""}, Resources: []string{"secrets"},
			ResourceNames: []string{"kubusan-nbd-tls"},
			Verbs:         []string{"get", "update"},
		},
		// Read-only access to the storage wizard CRs for
		// the spec.tuning -> ENV injection (tuning.go,
		// issue #131); the operand pass never writes them.
		{
			APIGroups: []string{"kubusan.io"}, Resources: []string{"kubusanstorages"},
			Verbs: []string{"get", "list", "watch"},
		},
		// Metrics surface (issue #285): the scrape Service and the
		// monitoring.coreos.com pair, gated on API presence in the
		// reconciler.  Namespaced scope bounds them to the install
		// namespace by construction.
		{
			APIGroups: []string{""}, Resources: []string{"services"},
			Verbs: []string{"get", "list", "watch", "create", "update", "patch"},
		},
		// NBD containment (issue #317): the kubusan-nbd-restrict
		// NetworkPolicy operand, gated on the networking API's
		// presence; namespaced scope bounds it to the install
		// namespace.
		{
			APIGroups: []string{"networking.k8s.io"}, Resources: []string{"networkpolicies"},
			Verbs: []string{"get", "list", "watch", "create", "update", "patch"},
		},
		{
			APIGroups: []string{"monitoring.coreos.com"},
			Resources: []string{"servicemonitors", "prometheusrules"},
			Verbs:     []string{"get", "list", "watch", "create", "update", "patch"},
		},
		// The scrape Role/RoleBinding pair (issue #285).  NOT
		// resourceName-pinned - live proof on OCP 4.22: the RBAC
		// authorizer evaluates `create` (and server-side applies that
		// create) without the object name, so a name-pinned rule
		// never matches and reconciliation starves.  Least privilege
		// takes the escalate-free route instead: the operator holds
		// exactly the rules the scrape Role will grant (endpoints
		// read below; services and pods read it already carries), so
		// the API server's escalation and bind checks pass against
		// the operator's own permission set.  The blast radius of
		// roles-create is bounded by that same mechanism: a created
		// Role can never outgrant the operator itself, and this Role
		// is namespaced.
		{
			APIGroups: []string{""}, Resources: []string{"endpoints"},
			Verbs: []string{"get", "list", "watch"},
		},
		{
			APIGroups: []string{"rbac.authorization.k8s.io"},
			Resources: []string{"roles", "rolebindings"},
			Verbs:     []string{"get", "list", "watch", "create", "update", "patch"},
		},
	}
	if !reflect.DeepEqual(role.Rules, want) {
		t.Errorf("unexpected rules: %+v", role.Rules)
	}
	// Class guard (OCP 4.22 field finding): `create` and
	// resourceNames together is a rule that can never match - it
	// silently starves reconciliation.  No shipped rule may combine
	// them; name-pinning belongs on get/update/delete/escalate/bind.
	for i, rule := range role.Rules {
		if slices.Contains(rule.Verbs, "create") && len(rule.ResourceNames) > 0 {
			t.Errorf("rule %d combines create with resourceNames %v, which the "+
				"authorizer can never match: %v", i, rule.ResourceNames, rule)
		}
	}
	if binding.RoleRef.Kind != "Role" || binding.RoleRef.Name != role.Name {
		t.Errorf("binding references %s/%s, want Role/%s",
			binding.RoleRef.Kind, binding.RoleRef.Name, role.Name)
	}
	if len(binding.Subjects) != 1 ||
		binding.Subjects[0].Kind != rbacv1.ServiceAccountKind ||
		binding.Subjects[0].Name != "cluster-controller-manager" {
		t.Errorf("unexpected subjects: %v", binding.Subjects)
	}
}

// TestCSVInstallModes pins the install modes: OwnNamespace-only.  A
// SingleNamespace=true alongside OwnNamespace made the OpenShift console
// force a namespace pick on every OperatorHub install although the
// operator adapts to whatever namespace it lands in (issue #485).
// AllNamespaces would make OLM turn the namespaced permissions
// (including the operand daemonsets Role) into cluster-wide grants,
// which contradicts both the OperatorGroup documented install and the
// narrowed RBAC.
func TestCSVInstallModes(t *testing.T) {
	data, err := os.ReadFile(csvPath)
	if err != nil {
		t.Fatalf("reading the committed bundle CSV: %v", err)
	}
	var csv map[string]any
	if err := yaml.Unmarshal(data, &csv); err != nil {
		t.Fatal(err)
	}
	spec, _ := csv["spec"].(map[string]any)
	raw, _ := spec["installModes"].([]any)
	if len(raw) == 0 {
		t.Fatal("CSV carries no installModes; the test proved nothing")
	}
	supported := map[string]bool{}
	for _, m := range raw {
		mm, _ := m.(map[string]any)
		s, _ := mm["type"].(string)
		ok, _ := mm["supported"].(bool)
		supported[s] = ok
	}
	if !supported["OwnNamespace"] || supported["SingleNamespace"] {
		t.Errorf("install modes must be OwnNamespace-only (issue #485): %v", supported)
	}
	if supported["AllNamespaces"] {
		t.Error("AllNamespaces must be false: an AllNamespaces install widens the " +
			"namespaced permissions cluster-wide while the operand " +
			"RBAC is scoped to the install namespace on purpose " +
			"(docs/5-operator.md: installation is per namespace)")
	}
	if supported["MultiNamespace"] {
		t.Error("MultiNamespace must stay false")
	}
	// OwnNamespace-only alone does NOT pre-select a namespace in the
	// console (live UAT for issue #485): the install page needs the CSV
	// annotation operatorframework.io/suggested-namespace, or the admin
	// faces an empty dropdown and a manual "Create Project".
	annotations, _ := csv["metadata"].(map[string]any)["annotations"].(map[string]any)
	if got := annotations["operatorframework.io/suggested-namespace"]; got != "kubusan-system" {
		t.Errorf("suggested-namespace must be kubusan-system (issue #485), got %v", got)
	}
}
