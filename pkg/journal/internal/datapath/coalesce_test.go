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

// An acknowledgement's result keeps a byte listed both lost and repairable
// as lost only, and leaves a repairable byte no lost listing covers.
func TestAckResultListsAByteListedBothWaysAsLost(t *testing.T) {
	a := ackRun{dropped: map[core.FileID]*core.AckDrop{}}
	var id core.FileID
	a.list(id, core.Extent{Off: 0, Len: 16}, true)
	a.list(id, core.Extent{Off: 8, Len: 16}, false)
	r := a.result()
	if len(r.Dropped) != 1 {
		t.Fatalf("result().Dropped = %+v, want one file", r.Dropped)
	}
	d := r.Dropped[0]
	if want := []core.Extent{{Off: 8, Len: 16}}; !slices.Equal(d.Extents, want) {
		t.Errorf("Extents = %v, want %v", d.Extents, want)
	}
	if want := []core.Extent{{Off: 0, Len: 8}}; !slices.Equal(d.Repairable, want) {
		t.Errorf("Repairable = %v, want %v: the bytes [8,16) listed lost too stay lost only", d.Repairable, want)
	}
}
