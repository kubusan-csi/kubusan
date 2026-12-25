// SPDX-License-Identifier: Apache-2.0

package operands

import (
	"bytes"
	"encoding/json"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Every marked operand used to be Update()'d on every pass (issue #326),
// which is a full write plus a full admission chain per operand per
// 60 s for content that is almost always already current.  The helpers
// below decide whether a write would actually change anything.
//
// What "would change anything" means here (the design choice, issue
// #326): the stored object must already carry every field the operand
// DECLARES, with the declared value.  Fields the stored object has
// BEYOND the declaration are not compared — that set is exactly the
// noise the comparison cannot judge locally:
//
//   - API-server defaulting (a Service gains ipFamilies, a DaemonSet an
//     updateStrategy, a declared StorageClass a reclaimPolicy).  The
//     write would add them back, so it is a no-op by definition;
//   - fields an administrator or another controller added to an object
//     we own.
//
// The consequence, stated plainly: drift that touches a declared field
// (an edited image, a changed command flag, a removed label, a resized
// list) converges within one pass exactly as before; a field nobody
// declared any more is left alone — unless the operand manifest
// explicitly RETIRES it, which turns the stale field's presence back
// into deterministic drift (see fieldownership.go and issue #556).
// That covers both directions of the
// usual worry — API defaults survive (they must), and an administrator
// who wants the object back to the pristine generated shape deletes it:
// the adoption matrix already makes deletion the rewrite path, and the
// next pass recreates from the embedded or declared manifest.
//
// Why not the obvious alternatives:
//
//   - reflect.DeepEqual / apiequality.Semantic on the whole objects:
//     the desired manifests come out of YAML (numbers are float64)
//     while the API server hands back int64, and every defaulted field
//     is a difference — the comparison would never skip anything, in
//     production, which is the failure mode this issue is about.
//   - comparing the typed Go structs: the defaulting functions
//     (SetDefaults_*) live in k8s.io/kubernetes, not in the published
//     k8s.io/api types, so the target cannot be defaulted locally.
//
// json.Marshal is the comparison's normalizer: it spells int64(30),
// float64(30) and json.Number("30") identically, sorts map keys, and
// fails loudly (an error, treated as "differs") on anything that is not
// JSON-representable, so a weird value can never cause a silent skip.

// operandUpToDate reports whether updating `updated` (the object apply()
// would send, resourceVersion and merged metadata included) into the
// cluster would be a no-op, i.e. whether `existing` already carries
// everything it declares.
func operandUpToDate(existing, updated *unstructured.Unstructured) bool {
	return declaredIn(updated.Object, existing.Object)
}

// declaredIn reports whether actual satisfies the declaration want:
//
//   - a declaration of null carries no intent, so it is satisfied by
//     anything — generated manifests ship `creationTimestamp: null` and
//     the API server owns that field;
//   - a declared zero value (false, 0, "") is satisfied by an absent
//     field: the API server's own encoding omits zero values, so
//     `globalDefault: false` comes back as no field at all and a write
//     would store nothing new;
//   - maps are compared key by key over the declared keys only (see the
//     package comment); a key actual lacks is compared against null;
//   - lists must have the same length and match element-wise: an Update
//     replaces a list whole, so a missing or added element is a
//     difference even though the surrounding shape is the same;
//   - everything else compares as canonical JSON.
//
// nil, an empty map and an empty list all spell "unset" here, for the
// same omitempty reason.
func declaredIn(want, actual any) bool {
	want = unsetToNil(want)
	actual = unsetToNil(actual)
	if want == nil {
		return true
	}
	if actual == nil {
		// A declared zero value and an absent field are the same
		// stored thing: the API server's own encoding omits zero
		// values (omitempty), which is why a manifest's
		// `globalDefault: false` comes back as no field at all.
		// Writing it again would change nothing.
		return isZeroDeclaration(want)
	}
	switch w := want.(type) {
	case map[string]any:
		a, ok := actual.(map[string]any)
		if !ok {
			return false
		}
		for key, wv := range w {
			if !declaredIn(wv, a[key]) {
				return false
			}
		}
		return true
	case []any:
		a, ok := actual.([]any)
		if !ok || len(a) != len(w) {
			return false
		}
		for i := range w {
			if !declaredIn(w[i], a[i]) {
				return false
			}
		}
		return true
	default:
		return jsonEqual(want, actual)
	}
}

// isZeroDeclaration reports whether v is a scalar zero — the values the
// API server omits instead of storing.
func isZeroDeclaration(v any) bool {
	switch t := v.(type) {
	case bool:
		return !t
	case string:
		return t == ""
	case int:
		return t == 0
	case int64:
		return t == 0
	case float64:
		return t == 0
	case json.Number:
		f, err := t.Float64()
		return err == nil && f == 0
	}
	return false
}

// unsetToNil folds the two spellings of "unset" into nil.
func unsetToNil(v any) any {
	switch t := v.(type) {
	case map[string]any:
		if len(t) == 0 {
			return nil
		}
	case []any:
		if len(t) == 0 {
			return nil
		}
	}
	return v
}

// jsonEqual compares two JSON-representable values by their canonical
// JSON; a value that cannot be marshalled is never equal to anything
// (fail toward writing, never toward skipping).
func jsonEqual(a, b any) bool {
	ab, err := json.Marshal(a)
	if err != nil {
		return false
	}
	bb, err := json.Marshal(b)
	if err != nil {
		return false
	}
	return bytes.Equal(ab, bb)
}
