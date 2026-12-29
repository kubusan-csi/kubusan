// SPDX-License-Identifier: Apache-2.0

package conditions

import "testing"

// TestCorrelationMapShape is the reverse pin of the documented table:
// the map's size is its row count in docs/15-alert-runbooks.md ("From
// conditions to metrics") and in correlations_test.go's documented
// list, so a new binding without a docs row (or a dropped one) fails
// here and forces map, table and test to move together.
func TestCorrelationMapShape(t *testing.T) {
	const wantBindings = 14 // the bound rows of the docs/15 table
	if len(correlations) != wantBindings {
		t.Errorf("correlations holds %d bindings, want %d; extend docs/15 and "+
			"correlations_test.go with any change here (or document the reason "+
			"as having no explanatory series)", len(correlations), wantBindings)
	}
	for key, b := range correlations {
		if b.series == "" || len(b.labels) == 0 {
			t.Errorf("%s: binding must name a series and its selector labels, got %+v", key, b)
		}
	}
}
