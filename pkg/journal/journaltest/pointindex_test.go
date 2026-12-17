package journaltest

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
)

func TestPointIndexLookup(t *testing.T) {
	const (
		extent = int64(64)
		stride = int64(128)
	)

	one := NewPointIndex(1, 3, extent, stride)
	for i := range 3 {
		off := int64(i) * stride
		asOf, placed, missing := one.Lookup(0, off, extent)
		if asOf.Counter != 3 || placed != 1 || missing != 0 {
			t.Errorf("one file, extent %d at %d: asOf=%+v placed=%d missing=%d, want 3, 1 and 0", i, off, asOf, placed, missing)
		}
	}
	if _, placed, missing := one.Lookup(0, extent, extent); placed != 0 || missing != 1 {
		t.Errorf("one file, gap at %d: placed=%d missing=%d, want 0 and 1", extent, placed, missing)
	}

	spread := NewPointIndex(3, 2, extent, stride)
	for f := range 3 {
		for e := range 2 {
			off := int64(e) * stride
			asOf, placed, missing := spread.Lookup(f, off, extent)
			want := core.Version{Counter: uint64((f + 1) * 2)}
			if asOf != want || placed != 1 || missing != 0 {
				t.Errorf("file %d, extent %d at %d: asOf=%+v placed=%d missing=%d, want %+v, 1 and 0", f, e, off, asOf, placed, missing, want)
			}
		}
	}

	ix := index.New(1)
	ids := []core.FileID{core.NewFileID(File(0).Bytes()), core.NewFileID(File(1).Bytes())}
	p := index.Placed{
		Extent:  core.Extent{Off: 0, Len: extent},
		Record:  index.RecordAt{Segment: 1},
		Version: core.Version{Counter: 7},
	}
	if _, err := ix.WriteRetain(1, ids[1], p, 1); err != nil {
		t.Fatalf("build a one-file index: %v", err)
	}
	only := &PointIndex{ix: ix, ids: ids}
	if asOf, placed, missing := only.Lookup(1, 0, extent); asOf.Counter != 7 || placed != 1 || missing != 0 {
		t.Errorf("populated file 1: asOf=%+v placed=%d missing=%d, want version 7, 1 and 0", asOf, placed, missing)
	}
	if _, placed, missing := only.Lookup(0, 0, extent); placed != 0 || missing != 1 {
		t.Errorf("empty file 0: placed=%d missing=%d, want 0 and 1", placed, missing)
	}
}
