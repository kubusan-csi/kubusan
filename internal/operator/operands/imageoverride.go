// SPDX-License-Identifier: Apache-2.0

package operands

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// OperandImageOverrideEnv names the operator-environment variable that
// redirects every operand container image built from this repository
// (issue #226).  The bundle generator writes it onto the
// cluster-controller-manager container with the release's resolved
// image reference: OLM does NOT inject RELATED_IMAGE_* variables from
// the CSV's relatedImages, which is catalog metadata for
// mirroring/discovery tooling only (issue #551).  An operator admin
// points the operand reconciler at an emergency or development build
// by overriding the value, without removing the kubusan.io/managed
// markers: on OLM installs through the Subscription's spec.config.env
// (appended after the CSV's own entry, so it wins), on kustomize
// installs directly on the cluster-controller-manager deployment.
// Removing the Subscription override falls back to the reference the
// CSV pins; removing the variable entirely (kustomize installs) makes
// the next pass converge back to the image embedded at build time.
const OperandImageOverrideEnv = "RELATED_IMAGE_KUBUSAN"

// OverrideOperandImages replaces, in objs, every container and
// initContainer image whose repository part matches the repository of
// anchor (the reference embedded at build time) with override.  Sidecar
// images from other repositories (registry.k8s.io/sig-storage/...) are
// never touched.  It returns the number of replaced references.
//
// The anchor reference is read from the node-controller-manager
// DaemonSet's "manager" container: that workload ships the operator's
// operand binary and is present in every operand set (csvpolicy pins
// the same anchor shape).
func OverrideOperandImages(objs []*unstructured.Unstructured, override string) (int, error) {
	if strings.TrimSpace(override) == "" {
		return 0, errors.New("operand image override must not be empty")
	}
	if strings.ContainsAny(override, " \t\n") {
		return 0, fmt.Errorf("operand image override %q contains whitespace", override)
	}
	anchor, err := anchorOperandImage(objs)
	if err != nil {
		return 0, err
	}
	repo := anchor
	if i := strings.LastIndex(anchor, ":"); i > strings.LastIndex(anchor, "/") {
		repo = anchor[:i]
	}
	n := 0
	for _, obj := range objs {
		for _, key := range []string{"containers", "initContainers"} {
			// NestedSlice returns a deep copy; the edited slice must be
			// written back with SetNestedSlice for the change to stick.
			list, found, err := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", key)
			if err != nil || !found {
				continue
			}
			changed := false
			for _, item := range list {
				c, ok := item.(map[string]any)
				if !ok {
					continue
				}
				image, ok := c["image"].(string)
				if !ok {
					continue
				}
				if image == repo || strings.HasPrefix(image, repo+":") || strings.HasPrefix(image, repo+"@") {
					c["image"] = override
					n++
					changed = true
				}
			}
			if changed {
				if err := unstructured.SetNestedSlice(obj.Object, list, "spec", "template", "spec", key); err != nil {
					return n, fmt.Errorf("writing back %s after image override: %w", key, err)
				}
			}
		}
	}
	return n, nil
}

// anchorOperandImage returns the embedded operand image of the
// node-controller-manager "manager" container.
func anchorOperandImage(objs []*unstructured.Unstructured) (string, error) {
	for _, obj := range objs {
		if obj.GetKind() != daemonSetKind || obj.GetName() != "node-controller-manager" {
			continue
		}
		raw, found, err := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "containers")
		if err != nil || !found {
			break
		}
		for _, item := range raw {
			c, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if c["name"] == "manager" {
				if image, ok := c["image"].(string); ok && image != "" {
					return image, nil
				}
			}
		}
	}
	return "", fmt.Errorf("anchor container %s/%s (container %q) not found in operand manifests",
		daemonSetKind, "node-controller-manager", "manager")
}

// applyOperandImageOverride reads OperandImageOverrideEnv and applies it
// to objs; it is a no-op (without touching objs) when the variable is
// unset or empty.  Called once at setup, so logging uses the background
// logger.
func applyOperandImageOverride(objs []*unstructured.Unstructured) error {
	override := os.Getenv(OperandImageOverrideEnv)
	if override == "" {
		return nil
	}
	n, err := OverrideOperandImages(objs, override)
	if err != nil {
		return err
	}
	log.Log.WithName("operand-reconciler").Info("operand image override active",
		"var", OperandImageOverrideEnv, "image", override, "containers", n)
	return nil
}
