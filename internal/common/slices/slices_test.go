// SPDX-License-Identifier: Apache-2.0

package slices

import (
	"errors"
	"strconv"
	"testing"
)

func TestAny(t *testing.T) {
	t.Parallel()

	if Any([]int{2, 4, 6}, func(v int) bool { return v%2 == 1 }) {
		t.Error("Any() = true, want false for list without match")
	}
	if !Any([]int{2, 3}, func(v int) bool { return v%2 == 1 }) {
		t.Error("Any() = false, want true for list with match")
	}
	if Any(nil, func(v int) bool { return true }) {
		t.Error("Any() = true, want false for empty list")
	}
}

func TestFilter(t *testing.T) {
	t.Parallel()

	got := Filter([]int{1, 2, 3, 4, 5}, func(v int) bool { return v%2 == 0 })
	if len(got) != 2 || got[0] != 2 || got[1] != 4 {
		t.Errorf("Filter() = %v, want [2 4]", got)
	}
	if got := Filter([]int{1}, func(v int) bool { return false }); got != nil {
		t.Errorf("Filter() = %#v, want nil for no matches", got)
	}
	if got := Filter(nil, func(v int) bool { return true }); got != nil {
		t.Errorf("Filter() = %#v, want nil for empty input", got)
	}
}

func TestMap(t *testing.T) {
	t.Parallel()

	got := Map([]int{1, 2, 3}, strconv.Itoa)
	want := []string{"1", "2", "3"}
	if len(got) != len(want) {
		t.Fatalf("Map() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Map()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	if got := Map(nil, strconv.Itoa); len(got) != 0 {
		t.Errorf("Map() = %v, want empty for empty input", got)
	}
}

func TestTryMap(t *testing.T) {
	t.Parallel()

	got, err := TryMap([]string{"1", "2"}, strconv.Atoi)
	if err != nil {
		t.Fatalf("TryMap() unexpected error: %v", err)
	}
	if len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Errorf("TryMap() = %v, want [1 2]", got)
	}

	wantErr := errors.New("boom")
	got, err = TryMap([]string{"1", "x", "3"}, func(s string) (int, error) {
		if s == "x" {
			return 0, wantErr
		}
		return 1, nil
	})
	if !errors.Is(err, wantErr) {
		t.Errorf("TryMap() error = %v, want %v", err, wantErr)
	}
	if got != nil {
		t.Errorf("TryMap() = %v, want nil on error", got)
	}
}

func TestAppendUnique(t *testing.T) {
	t.Parallel()

	list := AppendUnique([]string{"a", "b"}, "c")
	if len(list) != 3 {
		t.Fatalf("AppendUnique() = %v, want element appended", list)
	}
	list = AppendUnique(list, "a")
	if len(list) != 3 {
		t.Errorf("AppendUnique() = %v, want duplicate ignored", list)
	}
	if list := AppendUnique(nil, "x"); len(list) != 1 || list[0] != "x" {
		t.Errorf("AppendUnique(nil, x) = %v, want [x]", list)
	}
}

func TestRemoveAll(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   []int
		elem int
		want []int
	}{
		{"remove some", []int{1, 2, 2, 3}, 2, []int{1, 3}},
		{"remove none", []int{1, 2}, 9, []int{1, 2}},
		{"remove all", []int{7, 7}, 7, []int{}},
		{"remove from empty", nil, 1, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := RemoveAll(tc.in, tc.elem)
			if len(got) != len(tc.want) {
				t.Fatalf("RemoveAll(%v, %d) = %v, want %v", tc.in, tc.elem, got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("RemoveAll(%v, %d)[%d] = %d, want %d", tc.in, tc.elem, i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestSetsEqual(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		a, b []string
		want bool
	}{
		{"equal", []string{"a", "b"}, []string{"b", "a"}, true},
		{"both empty", nil, nil, true},
		{"different order same elements", []string{"x"}, []string{"x"}, true},
		{"missing element", []string{"a", "b"}, []string{"a"}, false},
		{"extra element", []string{"a"}, []string{"a", "b"}, false},
		{"disjoint", []string{"a"}, []string{"b"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := SetsEqual(tc.a, tc.b); got != tc.want {
				t.Errorf("SetsEqual(%v, %v) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
		})
	}
}

func TestDeduplicate(t *testing.T) {
	t.Parallel()

	got := Deduplicate([]int{3, 1, 3, 2, 1})
	want := []int{3, 1, 2} // first occurrences, in original order
	if len(got) != len(want) {
		t.Fatalf("Deduplicate() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Deduplicate()[%d] = %d, want %d", i, got[i], want[i])
		}
	}
	if got := Deduplicate[int](nil); got != nil {
		t.Errorf("Deduplicate(nil) = %#v, want nil", got)
	}
}

func TestCountNonNil(t *testing.T) {
	t.Parallel()

	type s struct{}
	var nilPtr *s
	var nilIface interface{}

	// Note: callers must pass nilable values (pointers, maps, ...);
	// reflect.Value.IsNil panics on other kinds (this matches how
	// CountNonNil is used on the optional members of union structs).
	// A nil pointer stored in an interface is "nil" for our purposes,
	// even though interface != nil.
	if got := CountNonNil(nilPtr, nilIface); got != 0 {
		t.Errorf("CountNonNil(nil ptr, nil iface) = %d, want 0", got)
	}
	if got := CountNonNil(&s{}, nilPtr, &s{}); got != 2 {
		t.Errorf("CountNonNil(&s{}, nilPtr, &s{}) = %d, want 2", got)
	}
	if got := CountNonNil(); got != 0 {
		t.Errorf("CountNonNil() = %d, want 0", got)
	}
}
