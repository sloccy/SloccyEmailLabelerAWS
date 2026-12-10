package main

import (
	"slices"
	"testing"
)

func TestMergeOrder(t *testing.T) {
	all := []int64{1, 2, 3, 4, 5}
	for _, tc := range []struct {
		name        string
		moved, want []int64
	}{
		{"full list", []int64{5, 4, 3, 2, 1}, []int64{5, 4, 3, 2, 1}},
		{"filtered subset keeps hidden rules in place", []int64{4, 1}, []int64{4, 2, 3, 1, 5}},
		{"unknown and repeated ids ignored", []int64{3, 99, 3, 1}, []int64{3, 2, 1, 4, 5}},
		{"empty", nil, []int64{1, 2, 3, 4, 5}},
	} {
		if got := mergeOrder(all, tc.moved); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
