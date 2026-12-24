// SPDX-License-Identifier: Apache-2.0

package operands

import (
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func allImages(t *testing.T, objs []*unstructured.Unstructured) []string {
	t.Helper()
	var imgs []string
	for _, obj := range objs {
		for _, key := range []string{"containers", "initContainers"} {
			list, _, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", key)
			for _, item := range list {
				c, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if image, ok := c["image"].(string); ok {
					imgs = append(imgs, image)
				}
			}
		}
	}
	return imgs
}

func TestOverrideOperandImagesEmbedded(t *testing.T) {
	objs, err := Manifests()
	if err != nil {
		t.Fatalf("Manifests: %v", err)
	}
	before := allImages(t, objs)
	embedded := 0
	for _, img := range before {
		if strings.HasPrefix(img, "ghcr.io/kubusan-csi/kubusan:") {
			embedded++
		}
	}
	if embedded == 0 {
		t.Fatal("embedded manifests carry no ghcr.io/kubusan-csi/kubusan image; anchor assumption broken")
	}

	n, err := OverrideOperandImages(objs, "registry.example.com/dev/kubusan:fix-999")
	if err != nil {
		t.Fatalf("OverrideOperandImages: %v", err)
	}
	if n != embedded {
		t.Errorf("replaced %d references, want %d", n, embedded)
	}
	for _, img := range allImages(t, objs) {
		if strings.HasPrefix(img, "ghcr.io/kubusan-csi/kubusan:") {
			t.Errorf("embedded image survived override: %s", img)
		}
		// Sidecars from other repositories must be untouched.
		if strings.Contains(img, "sig-storage") && !strings.HasPrefix(img, "registry.k8s.io/") {
			t.Errorf("sidecar image was modified: %s", img)
		}
	}
}

func TestOverrideOperandImagesRepoMatching(t *testing.T) {
	mk := func(images ...string) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "DaemonSet",
			"metadata": map[string]any{
				"name": "node-controller-manager",
			},
		}}
		containers := make([]any, 0, len(images))
		for i, image := range images {
			name := "manager"
			if i > 0 {
				name = fmt.Sprintf("c%d", i)
			}
			containers = append(containers, map[string]any{"name": name, "image": image})
		}
		if err := unstructured.SetNestedSlice(obj.Object, containers, "spec", "template", "spec", "containers"); err != nil {
			t.Fatal(err)
		}
		return obj
	}

	// Same repo, different tags/digests: all replaced. A different repo
	// that merely shares a string prefix ("kubusan-backend") is NOT.
	objs := []*unstructured.Unstructured{mk(
		"reg.example/kubusan:v1.0.0",
		"reg.example/kubusan:dev",
		"reg.example/kubusan@sha256:0000000000000000000000000000000000000000000000000000000000000000",
		"reg.example/kubusan-backend:v1",
		"other.io/kubusan:v1",
	)}
	n, err := OverrideOperandImages(objs, "reg.example/kubusan:hotfix")
	if err != nil {
		t.Fatalf("OverrideOperandImages: %v", err)
	}
	if n != 3 {
		t.Errorf("replaced %d, want 3", n)
	}
	want := []string{
		"reg.example/kubusan:hotfix",
		"reg.example/kubusan:hotfix",
		"reg.example/kubusan:hotfix",
		"reg.example/kubusan-backend:v1",
		"other.io/kubusan:v1",
	}
	for i, img := range allImages(t, objs) {
		if img != want[i] {
			t.Errorf("container %d image = %s, want %s", i, img, want[i])
		}
	}
}

func TestRepoOf(t *testing.T) {
	// OCI reference semantics (issue #552): the tag is what follows the
	// last ":" after the last "/"; a colon before the last slash is a
	// registry port; everything after the first "@" is the digest.
	cases := []struct{ ref, want string }{
		{"ghcr.io/kubusan-csi/kubusan:v0.25.11", "ghcr.io/kubusan-csi/kubusan"},
		{"registry:5000/team/repo:v1", "registry:5000/team/repo"},
		{"registry:5000/team/repo", "registry:5000/team/repo"},
		{"repo@sha256:0000000000000000000000000000000000000000000000000000000000000000", "repo"},
		{"reg.io/team/repo:tag@sha256:0000000000000000000000000000000000000000000000000000000000000000", "reg.io/team/repo"},
		{"kubusan:latest", "kubusan"},
		{"bare", "bare"},
	}
	for _, c := range cases {
		if got := RepoOf(c.ref); got != c.want {
			t.Errorf("RepoOf(%q) = %q, want %q", c.ref, got, c.want)
		}
	}
}

// TestOverrideOperandImagesDigestAndPortAnchor reproduces issue #552 on
// the runtime override: a digest-qualified anchor was truncated at the
// digest algorithm separator (repo@sha256:abc -> repo@sha256), and a
// registry-port anchor was never exercised at all; either one made
// every repo comparison miss and the override silently no-op.
func TestOverrideOperandImagesDigestAndPortAnchor(t *testing.T) {
	mk := func(anchor string, others ...string) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "DaemonSet",
			"metadata": map[string]any{
				"name": "node-controller-manager",
			},
		}}
		containers := make([]any, 0, 1+len(others))
		containers = append(containers, map[string]any{"name": "manager", "image": anchor})
		for i, image := range others {
			containers = append(containers, map[string]any{
				"name": fmt.Sprintf("c%d", i), "image": image})
		}
		if err := unstructured.SetNestedSlice(obj.Object, containers, "spec", "template", "spec", "containers"); err != nil {
			t.Fatal(err)
		}
		return obj
	}

	cuts := []struct {
		label    string
		anchor   string
		others   []string
		replaced int
		want     []string // images after the override
	}{
		{
			label:  "digest-qualified anchor",
			anchor: "mirror.example.com/kubusan/kubusan@sha256:1111111111111111111111111111111111111111111111111111111111111111",
			others: []string{
				"mirror.example.com/kubusan/kubusan:v0.25.0",
				"mirror.example.com/kubusan/kubusan@sha256:2222222222222222222222222222222222222222222222222222222222222222",
				"mirror.example.com/kubusan/kubusan-backend:v1",
			},
			want: []string{
				"registry.example.com/dev/kubusan:fix-999",
				"registry.example.com/dev/kubusan:fix-999",
				"registry.example.com/dev/kubusan:fix-999",
				"mirror.example.com/kubusan/kubusan-backend:v1",
			},
			replaced: 3,
		},
		{
			label:  "registry-port anchor",
			anchor: "registry:5000/kubusan/kubusan:v0.25.0",
			others: []string{
				"registry:5000/kubusan/kubusan@sha256:3333333333333333333333333333333333333333333333333333333333333333",
				"registry:5000/kubusan/kubusan-backend:v1",
			},
			want: []string{
				"registry:5000/dev/kubusan:hotfix",
				"registry:5000/dev/kubusan:hotfix",
				"registry:5000/kubusan/kubusan-backend:v1",
			},
			replaced: 2,
		},
	}
	for _, cut := range cuts {
		t.Run(cut.label, func(t *testing.T) {
			objs := []*unstructured.Unstructured{mk(cut.anchor, cut.others...)}
			n, err := OverrideOperandImages(objs, cut.want[0])
			if err != nil {
				t.Fatalf("OverrideOperandImages: %v", err)
			}
			if n != cut.replaced {
				t.Errorf("replaced %d, want %d", n, cut.replaced)
			}
			got := allImages(t, objs)
			if len(got) != len(cut.want) {
				t.Fatalf("got %d images, want %d", len(got), len(cut.want))
			}
			for i := range got {
				if got[i] != cut.want[i] {
					t.Errorf("container %d image = %s, want %s", i, got[i], cut.want[i])
				}
			}
		})
	}
}

func TestOverrideOperandImagesRejectsBadInput(t *testing.T) {
	objs, err := Manifests()
	if err != nil {
		t.Fatalf("Manifests: %v", err)
	}
	if _, err := OverrideOperandImages(objs, ""); err == nil {
		t.Error("empty override accepted")
	}
	if _, err := OverrideOperandImages(objs, "a b"); err == nil {
		t.Error("override with whitespace accepted")
	}
	// No anchor workload at all -> explicit error, not a silent no-op.
	if _, err := OverrideOperandImages(nil, "x/y:z"); err == nil {
		t.Error("override without anchor accepted")
	}
}

func TestApplyOperandImageOverrideNoopWithoutEnv(t *testing.T) {
	objs, err := Manifests()
	if err != nil {
		t.Fatalf("Manifests: %v", err)
	}
	before := allImages(t, objs)
	if err := applyOperandImageOverride(objs); err != nil {
		t.Fatalf("applyOperandImageOverride: %v", err)
	}
	after := allImages(t, objs)
	if strings.Join(before, ",") != strings.Join(after, ",") {
		t.Error("images changed without the override variable set")
	}
}
