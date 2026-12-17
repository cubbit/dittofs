package journaltest

import "testing"

func TestPointIndexLookup(t *testing.T) {
	const (
		extent = int64(64)
		stride = int64(128)
	)

	one := NewPointIndex(1, 3, extent, stride)
	for i := range 3 {
		off := int64(i) * stride
		placed, missing := one.Lookup(0, off, extent)
		if placed != 1 || missing != 0 {
			t.Errorf("one file, extent %d at %d: placed=%d, missing=%d, want 1 and 0", i, off, placed, missing)
		}
	}
	if placed, missing := one.Lookup(0, extent, extent); placed != 0 || missing != 1 {
		t.Errorf("one file, gap at %d: placed=%d, missing=%d, want 0 and 1", extent, placed, missing)
	}

	spread := NewPointIndex(3, 2, extent, stride)
	for f := range 3 {
		for e := range 2 {
			off := int64(e) * stride
			placed, missing := spread.Lookup(f, off, extent)
			if placed != 1 || missing != 0 {
				t.Errorf("file %d, extent %d at %d: placed=%d, missing=%d, want 1 and 0", f, e, off, placed, missing)
			}
		}
	}
}
