// SPDX-License-Identifier: Apache-2.0

package operands

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Field ownership for retired fields (issue #556).
//
// equality.go compares what a manifest DECLARES: fields the stored
// object carries beyond the declaration are deliberately not drift,
// because API defaulting and administrator additions live in that set
// and cannot be told apart from generated content locally.  The one
// thing that mechanism cannot see is the release boundary itself: when
// a new release DROPS a field its predecessors shipped, the stale
// field survives on every existing operand — and is silently removed
// the moment some unrelated drift forces a full-object Update.
// Removal by coincidence is worse than removal declared: it is
// non-deterministic per cluster and invisible to the pass that
// changed the manifest.
//
// The fix is explicit retirement.  An operand manifest annotates the
// fields a previous release declared and this release no longer owns:
//
//	kubusan.io/retired-fields: "spec.someField,spec.nested.path"
//
// apply() treats the presence of such a field on the live object as
// drift (one deterministic write, which replaces the object and drops
// it), and convergeSCC removes it from the merge-patched SCC shape
// (the patch spells the removal as null).  The annotation stays on the
// object as the audit trail of why the field vanished.
//
// Prune paths must name fields the API can actually drop: a path whose
// zero value the API stores explicitly (rather than omitting) would
// re-trigger the write every pass, since Update cannot make such a
// field absent.  Nothing in the shipped set retires a field today;
// the mechanism exists so the first real removal converges in one
// pass instead of waiting for unrelated drift.

const (
	// retiredFieldsAnnotation lists, comma-separated and
	// dot-delimited, the fields earlier releases of this operator
	// declared for this operand and a later release dropped.
	retiredFieldsAnnotation = "kubusan.io/retired-fields"
)

// retiredFields parses the annotation into field paths.  A malformed
// path is an error rather than a skip: the manifests are generated
// content, so a typo is a build bug that must surface on every pass
// (and in CI against a fixture), not a silent loss of the retirement.
func retiredFields(desired *unstructured.Unstructured) ([][]string, error) {
	raw := desired.GetAnnotations()[retiredFieldsAnnotation]
	if raw == "" {
		return nil, nil
	}
	var paths [][]string
	for _, p := range strings.Split(raw, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			return nil, fmt.Errorf("%s: empty path in %q", retiredFieldsAnnotation, raw)
		}
		segments := strings.Split(p, ".")
		for _, s := range segments {
			if s == "" {
				return nil, fmt.Errorf("%s: malformed path %q", retiredFieldsAnnotation, p)
			}
		}
		paths = append(paths, segments)
	}
	return paths, nil
}

// retiredPresent reports whether existing still carries any retired
// field with a stored value.  The two spellings of "unset" fold to
// absent exactly like equality.go (empty map/list), so a defaulted
// empty field does not hold the operand in a write loop.
func retiredPresent(desired, existing *unstructured.Unstructured) (bool, error) {
	paths, err := retiredFields(desired)
	if err != nil {
		return false, err
	}
	for _, path := range paths {
		v, found, err := unstructured.NestedFieldNoCopy(existing.Object, path...)
		if err != nil {
			return false, fmt.Errorf("retired field %q: %w", strings.Join(path, "."), err)
		}
		if found && unsetToNil(v) != nil {
			return true, nil
		}
	}
	return false, nil
}

// pruneRetired removes the retired fields from updated so a
// merge-patched write (the SCC convergence) spells them as null and
// the API server actually deletes them.  The generic apply path does
// not need this: its full-object Update already omits every field the
// manifest no longer declares.
func pruneRetired(desired, updated *unstructured.Unstructured) error {
	paths, err := retiredFields(desired)
	if err != nil {
		return err
	}
	for _, path := range paths {
		unstructured.RemoveNestedField(updated.Object, path...)
	}
	return nil
}
