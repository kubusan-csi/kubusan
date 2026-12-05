// SPDX-License-Identifier: Apache-2.0

// csvpolicy guards the premise of the self-service install
// (docs/5-operator.md): every pod the CSV itself deploys — the operator
// and the CSI controller plugin — must pass restricted admission in a
// namespace without privileged PSA labels.  Concretely: no privileged
// container, no host PID/IPC/network namespace, no hostPath volume, no
// host port; and the driver-built containers carry an explicit
// restricted-compatible securityContext.  This is a test, not a lint,
// because the CSV is generated from deploy/kubernetes and any regression
// there silently re-introduces the "pre-create the PSA labels"
// prerequisite this wave removed.

package csvpolicy_test

import (
	"os"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// from this package directory (internal/operator/csvpolicy) the repo
// root — and the committed bundle/ — is three levels up.
const csvPath = "../../../bundle/manifests/kubusan-operator.clusterserviceversion.yaml"

func csvDeployments(t *testing.T) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(csvPath)
	if err != nil {
		t.Fatalf("reading the committed bundle CSV: %v", err)
	}
	var csv map[string]any
	if err := yaml.Unmarshal(data, &csv); err != nil {
		t.Fatalf("parsing the CSV: %v", err)
	}
	spec, _ := csv["spec"].(map[string]any)
	install, _ := spec["install"].(map[string]any)
	strategy, _ := install["spec"].(map[string]any)
	raw, _ := strategy["deployments"].([]any)
	if len(raw) == 0 {
		t.Fatal("the CSV carries no deployments; the test proved nothing")
	}
	out := make([]map[string]any, 0, len(raw))
	for _, d := range raw {
		dep, ok := d.(map[string]any)
		if !ok {
			t.Fatalf("deployment entry not a map: %T", d)
		}
		out = append(out, dep)
	}
	return out
}

func securityContextOf(container map[string]any) map[string]any {
	sc, _ := container["securityContext"].(map[string]any)
	return sc
}

// nonzero treats a YAML-parsed numeric hostPort as forbidden only when it
// is not 0 (hostPort: 0 means "any" and is allowed by restricted).
func nonzero(v any) bool {
	switch n := v.(type) {
	case float64:
		return n != 0
	case int64:
		return n != 0
	case int:
		return n != 0
	}
	return v != nil
}

func TestCSVDeploymentsPassRestrictedAdmission(t *testing.T) {
	for _, dep := range csvDeployments(t) {
		name, _ := dep["name"].(string)
		depSpec, _ := dep["spec"].(map[string]any)
		template, _ := depSpec["template"].(map[string]any)
		podSpec, _ := template["spec"].(map[string]any)
		if podSpec == nil {
			t.Fatalf("deployment %q has no pod spec", name)
		}

		for _, field := range []string{"hostPID", "hostIPC", "hostNetwork"} {
			if v, ok := podSpec[field]; ok && v == true {
				t.Errorf("%s: pod spec sets %s=true; restricted admission forbids it", name, field)
			}
		}

		if volumes, _ := podSpec["volumes"].([]any); volumes != nil {
			for _, v := range volumes {
				vm, _ := v.(map[string]any)
				if hp, ok := vm["hostPath"]; ok && hp != nil {
					t.Errorf("%s: volume %q is a hostPath (%v); restricted admission forbids it",
						name, vm["name"], hp)
				}
			}
		}

		containers, _ := podSpec["containers"].([]any)
		if len(containers) == 0 {
			t.Fatalf("%s: no containers", name)
		}
		for _, c := range containers {
			cm, _ := c.(map[string]any)
			cname, _ := cm["name"].(string)
			sc := securityContextOf(cm)
			if sc != nil {
				if sc["privileged"] == true {
					t.Errorf("%s/%s: securityContext.privileged=true; restricted admission forbids it", name, cname)
				}
				if sc["allowPrivilegeEscalation"] == true {
					t.Errorf("%s/%s: allowPrivilegeEscalation=true", name, cname)
				}
			}
			if ports, _ := cm["ports"].([]any); ports != nil {
				for _, p := range ports {
					pm, _ := p.(map[string]any)
					if hp, ok := pm["hostPort"]; ok && nonzero(hp) {
						t.Errorf("%s/%s: hostPort %v; restricted admission forbids it", name, cname, hp)
					}
				}
			}
		}
	}
}

// TestDriverContainersCarryExplicitSecurityContext pins the explicit
// restricted posture on the containers built from the driver image
// (name "manager" for the operator, "csi-plugin" for the CSI controller):
// allowPrivilegeEscalation=false, ALL capabilities dropped, RuntimeDefault
// seccomp — the values OpenShift's restricted-v2 would enforce anyway,
// written down so the kustomize path matches and a reviewer sees intent.
func TestDriverContainersCarryExplicitSecurityContext(t *testing.T) {
	seen := 0
	for _, dep := range csvDeployments(t) {
		name, _ := dep["name"].(string)
		depSpec, _ := dep["spec"].(map[string]any)
		template, _ := depSpec["template"].(map[string]any)
		podSpec, _ := template["spec"].(map[string]any)
		containers, _ := podSpec["containers"].([]any)
		for _, c := range containers {
			cm, _ := c.(map[string]any)
			cname, _ := cm["name"].(string)
			if cname != "manager" && cname != "csi-plugin" {
				continue
			}
			seen++
			sc := securityContextOf(cm)
			if sc == nil {
				t.Errorf("%s/%s: missing securityContext", name, cname)
				continue
			}
			if sc["allowPrivilegeEscalation"] != false {
				t.Errorf("%s/%s: allowPrivilegeEscalation must be false, got %v", name, cname, sc["allowPrivilegeEscalation"])
			}
			scMap, _ := sc["capabilities"].(map[string]any)
			drop, _ := scMap["drop"].([]any)
			dropped := make([]string, 0, len(drop))
			for _, d := range drop {
				dropped = append(dropped, d.(string))
			}
			if !strings.EqualFold(strings.Join(dropped, ","), "ALL") {
				t.Errorf("%s/%s: capabilities.drop must be [ALL], got %v", name, cname, dropped)
			}
			seccomp, _ := sc["seccompProfile"].(map[string]any)
			if seccomp == nil || seccomp["type"] != "RuntimeDefault" {
				t.Errorf("%s/%s: seccompProfile must be RuntimeDefault, got %v", name, cname, seccomp)
			}
		}
	}
	if seen != 2 {
		t.Errorf("expected to check manager and csi-plugin, checked %d containers", seen)
	}
}
