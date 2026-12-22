package datapath

import (
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// coalesce sorts by offset and joins extents that touch, overlap, repeat or
// nest, so a drop listed twice, or in parts, is one extent.
func TestCoalesceJoinsTouchingAndOverlappingExtents(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []core.Extent
		want []core.Extent
	}{
		{"apart", []core.Extent{{Off: 32, Len: 8}, {Off: 0, Len: 16}}, []core.Extent{{Off: 0, Len: 16}, {Off: 32, Len: 8}}},
		{"touching", []core.Extent{{Off: 8, Len: 8}, {Off: 0, Len: 8}}, []core.Extent{{Off: 0, Len: 16}}},
		{"repeated", []core.Extent{{Off: 0, Len: 16}, {Off: 0, Len: 16}}, []core.Extent{{Off: 0, Len: 16}}},
		{"overlapping", []core.Extent{{Off: 0, Len: 8}, {Off: 4, Len: 8}}, []core.Extent{{Off: 0, Len: 12}}},
		{"nested", []core.Extent{{Off: 0, Len: 16}, {Off: 0, Len: 4}}, []core.Extent{{Off: 0, Len: 16}}},
	} {
		if got := coalesce(slices.Clone(tc.in)); !slices.Equal(got, tc.want) {
			t.Errorf("coalesce(%s %v) = %v, want %v", tc.name, tc.in, got, tc.want)
		}
	}
}
