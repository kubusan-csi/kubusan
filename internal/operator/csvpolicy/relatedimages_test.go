// SPDX-License-Identifier: Apache-2.0

// relatedimages_test.go pins the operand-image contract of the
// committed CSV (issues #506 and #551).  The operand re-renders its
// node DaemonSets from the manifests embedded in its image; the ONLY
// supported redirect is the RELATED_IMAGE_KUBUSAN environment variable
// (see internal/operator/operands/imageoverride.go).  OLM does NOT
// inject it from spec.relatedImages - that field is catalog metadata
// for mirroring/discovery tooling only, and the old assumption is
// exactly what let RC bundles strand node workloads on the tag
// embedded in the operator image while the CSV reported Succeeded
// (issue #551).  The generator therefore writes the variable
// EXPLICITLY onto every reading container of the install strategy,
// and this test pins that on the committed bundle: the entry exists,
// is exactly one per reader, and names the same reference as the
// relatedImages entry, the containerImage annotation (docs/6
// operand-mirror rule) and the images the install Deployments actually
// run.  The generated-side of the invariant (final AND prerelease
// modes) is pinned in hack/test_generate_bundle.py.

package csvpolicy_test

import (
	"os"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"kubusan.io/kubusan/internal/operator/operands"
)

func TestCSVRelatedImagesMatchDeploymentImages(t *testing.T) {
	data, err := os.ReadFile(csvPath) //nolint:gosec // fixed fixture path, as in csvpolicy_test.go
	if err != nil {
		t.Fatalf("reading the committed bundle CSV: %v", err)
	}
	var csv map[string]any
	if err := yaml.Unmarshal(data, &csv); err != nil {
		t.Fatalf("parsing the CSV: %v", err)
	}

	meta, _ := csv["metadata"].(map[string]any)
	annotations, _ := meta["annotations"].(map[string]any)
	containerImage, _ := annotations["containerImage"].(string)
	if containerImage == "" {
		t.Fatal("the CSV carries no containerImage annotation; docs/6 pins it byte-identical to the operand image")
	}

	spec, _ := csv["spec"].(map[string]any)
	raw, _ := spec["relatedImages"].([]any)
	if len(raw) == 0 {
		t.Fatal("the CSV carries no spec.relatedImages: mirroring and discovery tooling " +
			"would miss the operand reference, and the docs/6 operand-mirror rule pins it " +
			"next to the explicit RELATED_IMAGE_KUBUSAN env entry (issues #506, #551)")
	}
	var operandImage string
	seen := 0
	related := map[string]bool{}
	for _, e := range raw {
		entry, _ := e.(map[string]any)
		name, _ := entry["name"].(string)
		image, _ := entry["image"].(string)
		related[image] = true
		if name != "kubusan" {
			// Sidecar entry (issue #552): the disconnected-install
			// inventory carries one entry per image the install runs,
			// named after the repository tail.
			continue
		}
		seen++
		operandImage = image
	}
	if seen != 1 {
		t.Fatalf("expected exactly one kubusan relatedImages entry, found %d", seen)
	}
	// The explicit env entry follows the RELATED_IMAGE_<NAME uppercased>
	// naming of the relatedImages entry; the operand reconciler reads the
	// constant - the two cannot drift apart.
	if derived := "RELATED_IMAGE_" + strings.ToUpper("kubusan"); derived != operands.OperandImageOverrideEnv {
		t.Errorf("relatedImages name kubusan derives %s, but the operand reconciler reads %s",
			derived, operands.OperandImageOverrideEnv)
	}
	if operandImage != containerImage {
		t.Errorf("relatedImages kubusan image %q != containerImage annotation %q (docs/6 operand-mirror rule)",
			operandImage, containerImage)
	}

	// The effective catalog image list must equal the effective runtime
	// image set (issue #552 - disconnected-install qualification mirrors
	// exactly spec.relatedImages): every image an install-strategy
	// Deployment OR a reconciled node workload runs is listed, and the
	// list invents no image nothing runs.  The node DaemonSets are not
	// CSV objects, but the operand reconciler creates them from the
	// embedded manifest set (operands.Manifests), so their sidecars are
	// runtime images the mirror needs too.
	runtime := map[string]bool{}
	for _, dep := range csvDeployments(t) {
		name, _ := dep["name"].(string)
		depSpec, _ := dep["spec"].(map[string]any)
		template, _ := depSpec["template"].(map[string]any)
		podSpec, _ := template["spec"].(map[string]any)
		if podSpec == nil {
			t.Fatalf("deployment %q has no pod spec", name)
		}
		for _, key := range []string{"containers", "initContainers"} {
			list, _ := podSpec[key].([]any)
			for _, item := range list {
				cm, _ := item.(map[string]any)
				image, _ := cm["image"].(string)
				cname, _ := cm["name"].(string)
				runtime[image] = true
				if operands.RepoOf(image) != operands.RepoOf(containerImage) {
					continue // sidecar from another registry, by design
				}
				if image != operandImage {
					t.Errorf("%s/%s: container image %q != relatedImages kubusan image %q; the CSV's "+
						"explicit RELATED_IMAGE_KUBUSAN would contradict what the deployment runs",
						name, cname, image, operandImage)
				}
			}
		}
	}

	objs, err := operands.Manifests()
	if err != nil {
		t.Fatalf("embedded operand manifests: %v", err)
	}
	for _, obj := range objs {
		for _, key := range []string{"containers", "initContainers"} {
			list, _, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", key)
			for _, item := range list {
				cm, _ := item.(map[string]any)
				if image, _ := cm["image"].(string); image != "" {
					runtime[image] = true
				}
			}
		}
	}
	for image := range runtime {
		if !related[image] {
			t.Errorf("runtime image %s missing from spec.relatedImages; a disconnected install mirrors only "+
				"what the CSV lists (issue #552)", image)
		}
	}
	for image := range related {
		if !runtime[image] {
			t.Errorf("spec.relatedImages names %s, which no install workload runs (issue #552)", image)
		}
	}
}

// operandImageEnvReaders names the CSV install-strategy containers that
// read operands.OperandImageOverrideEnv.  Exactly one: SetUpOperandReconciler
// registers only in RunClusterControllers (internal/manager/manager.go),
// i.e. the "cluster-controller-manager" flavor.  The csi-controller-plugin
// deployment runs the CSI driver (cmd/main.go), which never reads the
// override, and the operand node DaemonSets are what an override
// REDIRECTS, not what reads it (issue #551).
var operandImageEnvReaders = map[string]string{
	"cluster-controller-manager": "manager",
}

// TestCSVCarriesOperandImageEnv pins the actual delivery channel of the
// operand image (issue #551): an explicit RELATED_IMAGE_KUBUSAN env entry
// on every reading container, value = the resolved release reference.
// OLM never injected this variable from spec.relatedImages, so a CSV
// without it - the pre-#551 state every released bundle through v0.25.9
// shipped with - silently keeps node workloads on the tag embedded in
// the operator image.  A generator regression dropping the entry fails
// here (generated bundles are pinned in hack/test_generate_bundle.py).
func TestCSVCarriesOperandImageEnv(t *testing.T) {
	data, err := os.ReadFile(csvPath) //nolint:gosec // fixed fixture path, as in csvpolicy_test.go
	if err != nil {
		t.Fatalf("reading the committed bundle CSV: %v", err)
	}
	var csv map[string]any
	if err := yaml.Unmarshal(data, &csv); err != nil {
		t.Fatalf("parsing the CSV: %v", err)
	}
	meta, _ := csv["metadata"].(map[string]any)
	annotations, _ := meta["annotations"].(map[string]any)
	containerImage, _ := annotations["containerImage"].(string)
	if containerImage == "" {
		t.Fatal("the CSV carries no containerImage annotation; docs/6 pins it byte-identical to the operand image")
	}

	// Collect every RELATED_IMAGE_KUBUSAN entry in the install strategy.
	seen := map[string]int{} // "deployment/container" -> occurrence count
	for _, dep := range csvDeployments(t) {
		name, _ := dep["name"].(string)
		depSpec, _ := dep["spec"].(map[string]any)
		template, _ := depSpec["template"].(map[string]any)
		podSpec, _ := template["spec"].(map[string]any)
		if podSpec == nil {
			t.Fatalf("deployment %q has no pod spec", name)
		}
		for _, key := range []string{"containers", "initContainers"} {
			list, _ := podSpec[key].([]any)
			for _, item := range list {
				cm, _ := item.(map[string]any)
				cname, _ := cm["name"].(string)
				env, _ := cm["env"].([]any)
				for _, e := range env {
					em, _ := e.(map[string]any)
					if em["name"] != operands.OperandImageOverrideEnv {
						continue
					}
					key := name + "/" + cname
					seen[key]++
					if value, _ := em["value"].(string); value != containerImage {
						t.Errorf("%s: %s=%q != containerImage annotation %q (docs/6 operand-mirror rule)",
							key, operands.OperandImageOverrideEnv, value, containerImage)
					}
				}
			}
		}
	}

	// Every reader carries exactly one entry...
	for dep, cname := range operandImageEnvReaders {
		key := dep + "/" + cname
		if seen[key] != 1 {
			t.Errorf("install deployment %s: expected exactly one %s env entry on container %q, found %d; "+
				"without it the operand reconciler has no release reference and node workloads stay on the "+
				"tag embedded in the operator image (issue #551 - OLM injects NOTHING from relatedImages)",
				dep, operands.OperandImageOverrideEnv, cname, seen[key])
		}
	}
	// ...and no container that does not read the override carries one
	//(issue #551 acceptance: ONE entry per reader; spraying would hide
	// a future consumer's absence).
	for key, n := range seen {
		dep, cname, _ := strings.Cut(key, "/")
		if want, ok := operandImageEnvReaders[dep]; !ok || want != cname {
			t.Errorf("%s: carries %d %s entries but never reads the override",
				key, n, operands.OperandImageOverrideEnv)
		}
	}
}
