package engine

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// A prefetch is charged the larger of the encoded bytes it transfers and the
// plaintext its fills copy: chunks compressed four to one are charged their
// plaintext, so compressible data holds no more of the budget than its fills
// copy; a whole block is charged its size, not its wanted chunks'.
func TestSpecChargeIsTheLargerOfEncodedAndPlain(t *testing.T) {
	const (
		plainChunk = 64 * 1024 // a chunk's plaintext
		ratio      = 4         // the compression of the compressible rows
		block      = 1 << 20   // the block's encoded size
	)
	carved := []part{{off: 0, end: plainChunk}, {off: plainChunk, end: 2 * plainChunk}}
	for _, c := range []struct {
		name          string
		sh            shape
		missing, size int64
		want          int64
	}{
		{"chunks compressed four to one", shapeChunks, 2 * plainChunk / ratio, block, 2 * plainChunk},
		{"chunks that do not compress", shapeChunks, 2*plainChunk + 1, block, 2*plainChunk + 1},
		{"a whole block", shapeBlock, 2 * plainChunk, block, block},
		{"a whole block compressed below its fills", shapeBlock, 2 * plainChunk, 2 * plainChunk / ratio, 2 * plainChunk},
	} {
		g := &blockFetch{size: c.size, missing: c.missing, parts: []int{0, 1}}
		if got := specCharge(c.sh, g, carved); got != c.want {
			t.Errorf("%s: specCharge(%s, missing %d, size %d) = %d, want %d", c.name, c.sh, c.missing, c.size, got, c.want)
		}
	}
}

// A file's speculatively filled extents count once, each byte at the first
// read of it: the oldest bytes are dropped past the cap, a read counts its
// overlap with the rest, a read of the same bytes again counts nothing, and
// as it resets the window it forgets the rest.
func TestReadTableCountsFilledBytesOnce(t *testing.T) {
	const (
		unit     = 4096 // a fill's length
		half     = unit / 2
		capBytes = 4 * unit
	)
	var rt readTable
	f := fileIn(0, 0)
	rt.touch(f, 0, unit, capBytes, entity.ShareID{})
	gen := rt.touch(f, unit, unit, capBytes, entity.ShareID{}).gen
	for i := range 6 { // [2u, 8u), adjacent: the cap keeps [4u, 8u)
		rt.filled(f, gen, entity.Extent{Offset: int64(2+i) * unit, Length: unit}, capBytes)
	}
	for _, c := range []struct {
		name     string
		off, n   int64
		wantUsed int64
	}{
		{"bytes the cap dropped", 2 * unit, unit, 0},
		{"a read reaching into the kept fills", 3 * unit, unit + half, half},
		{"the next bytes", 4*unit + half, unit + half, unit + half},
		{"the same bytes again, resetting the window", 4*unit + half, unit + half, 0},
		{"bytes the reset forgot", 6 * unit, unit, 0},
	} {
		if got := rt.touch(f, c.off, c.n, capBytes, entity.ShareID{}).used; got != c.wantUsed {
			t.Errorf("%s: [%d, %d) counted %d used, want %d", c.name, c.off, c.off+c.n, got, c.wantUsed)
		}
	}
}

// A read inside a filled extent that reaches its end keeps the extent's part
// before it, which a read of it then counts; a fill of a generation the file
// no longer has is not recorded.
func TestReadTableFilledEdges(t *testing.T) {
	const unit = 4096 // a fill's length
	st := &readState{filled: []entity.Extent{{Offset: 0, Length: 4 * unit}}}
	if got := st.read(entity.Extent{Offset: 2 * unit, Length: 4 * unit}); got != 2*unit {
		t.Errorf("a read from inside to past the extent's end counted %d used, want %d", got, 2*unit)
	}
	if got := st.read(entity.Extent{Offset: 0, Length: 2 * unit}); got != 2*unit {
		t.Errorf("a read of the part before counted %d used, want %d", got, 2*unit)
	}

	var rt readTable
	f := fileIn(0, 0)
	rt.touch(f, 0, unit, 4*unit, entity.ShareID{})
	stale := rt.touch(f, unit, unit, 4*unit, entity.ShareID{}).gen
	rt.reset(f, stale)
	rt.filled(f, stale, entity.Extent{Offset: 2 * unit, Length: unit}, 4*unit)
	if got := rt.touch(f, 2*unit, unit, 4*unit, entity.ShareID{}).used; got != 0 {
		t.Errorf("a fill of a stale generation counted %d used, want 0: it is not recorded", got)
	}

	// Two fills of the same bytes, as two hints fetching one block's tail
	// place them, count those bytes once.
	gen := rt.touch(f, 3*unit, unit, 4*unit, entity.ShareID{}).gen
	rt.filled(f, gen, entity.Extent{Offset: 4 * unit, Length: unit}, 4*unit)
	rt.filled(f, gen, entity.Extent{Offset: 4 * unit, Length: 2 * unit}, 4*unit)
	if got := rt.touch(f, 4*unit, 2*unit, 4*unit, entity.ShareID{}).used; got != 2*unit {
		t.Errorf("overlapping fills read once counted %d used, want %d", got, 2*unit)
	}

	// A fill bridging two extents joins all three into one.
	gen = rt.touch(f, 6*unit, unit, 4*unit, entity.ShareID{}).gen
	for _, x := range []entity.Extent{{Offset: 7 * unit, Length: unit}, {Offset: 9 * unit, Length: unit}, {Offset: 7 * unit, Length: 3 * unit}} {
		rt.filled(f, gen, x, 4*unit)
	}
	if got := rt.touch(f, 7*unit, 3*unit, 4*unit, entity.ShareID{}).used; got != 3*unit {
		t.Errorf("a fill bridging two extents read once counted %d used, want %d", got, 3*unit)
	}
}
