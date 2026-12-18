// SPDX-License-Identifier: Apache-2.0

// relatedimages_test.go pins the operand-image contract of the
// committed CSV (issue #506).  The operand re-renders its node
// DaemonSets from the manifests embedded in its image; the ONLY
// supported redirect is the RELATED_IMAGE_KUBUSAN environment OLM
// injects from the CSV's spec.relatedImages (see
// internal/operator/operands/imageoverride.go).  A prerelease bundle
// built against a differently-taged operand without this entry sends
// every node pod to the embedded release tag — the v0.25.0-rc1 live
// ErrImagePull, with the CSV itself reporting Succeeded.  The
// generator emits relatedImages unconditionally for every cut; this
// test pins that on the committed bundle and keeps the three names of
// the same reference in sync: the relatedImages entry, the
// containerImage annotation (docs/6 operand-mirror rule) and the
// images the install Deployments actually run.  The generated-side of
// the invariant (final AND prerelease modes) is pinned in
// hack/test_generate_bundle.py.

package csvpolicy_test

import (
	"os"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"kubusan.io/kubusan/internal/operator/operands"
)

// repoOf strips the tag (or digest) from an image reference, matching
// the repository comparison in operands.OverrideOperandImages.
func repoOf(image string) string {
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		return image[:i]
	}
	return image
}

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
		t.Fatal("the CSV carries no spec.relatedImages: without the kubusan entry OLM injects no " +
			"RELATED_IMAGE_KUBUSAN and the operand node DaemonSets stay pinned to the tag embedded " +
			"in the operator image (issue #506)")
	}
	var operandImage string
	seen := 0
	for _, e := range raw {
		entry, _ := e.(map[string]any)
		name, _ := entry["name"].(string)
		if name != "kubusan" {
			t.Errorf("relatedImages entry %q: the only supported name is kubusan", name)
			continue
		}
		seen++
		operandImage, _ = entry["image"].(string)
	}
	if seen != 1 {
		t.Fatalf("expected exactly one kubusan relatedImages entry, found %d", seen)
	}
	// OLM derives the injected env name from the entry name; the operand
	// reconciler reads the constant — the two cannot drift apart.
	if derived := "RELATED_IMAGE_" + strings.ToUpper("kubusan"); derived != operands.OperandImageOverrideEnv {
		t.Errorf("relatedImages name kubusan derives %s, but the operand reconciler reads %s",
			derived, operands.OperandImageOverrideEnv)
	}
	if operandImage != containerImage {
		t.Errorf("relatedImages kubusan image %q != containerImage annotation %q (docs/6 operand-mirror rule)",
			operandImage, containerImage)
	}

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
				if repoOf(image) != repoOf(containerImage) {
					continue // sidecar from another registry, by design
				}
				if image != operandImage {
					t.Errorf("%s/%s: container image %q != relatedImages kubusan image %q; "+
						"OLM's injected RELATED_IMAGE_KUBUSAN would contradict what the deployment runs",
						name, cname, image, operandImage)
				}
			}
		}
	}
}
