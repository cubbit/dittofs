package engine_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	tkeys "github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// shapes is engine_fetches_total by shape: chunks, then block.
func (r *remoteRig) shapes() (chunks, block int64) {
	st := r.e.Stats()
	return st.Fetches["chunks"], st.Fetches["block"]
}

// readAt reads n bytes of f at off and fails the test unless the read
// answers them all.
func (r *remoteRig) readAt(t *testing.T, f entity.FileID, off int64, n int) []byte {
	t.Helper()
	dst := make([]byte, n)
	if got, err := r.e.Read(t.Context(), r.share.ID, f, off, dst); got != n || err != nil {
		t.Fatalf("Read(%d, %d) = %d, %v; want %d, nil", off, n, got, err, n)
	}
	return dst
}

// A read of a file the journal holds nothing of asks for its chunks when it
// misses at most a quarter of the block and is not sequential, and for the
// whole block when it continues the file's last read or misses more than a
// quarter. A chunks fetch counts its chunk's encoded bytes, a block fetch the
// block's. The file has no entry, so its reads are remembered apart from the
// file table.
func TestAReadAsksForChunksOrTheBlockByWhereItIs(t *testing.T) {
	r := newRemote(t, rigOpts{})
	a, b := payload(4*kib, 1), payload(4*kib, 2)
	f, want, _, at := r.chunkedFile(t, "pair", a, b)
	size := at[2].Position + at[2].Length // the block's encoded size

	steps := []struct {
		what          string
		off           int64
		chunks, block int64 // the counters after the read
		bytes         int64 // engine_fetch_bytes_total after the read
		span          int64 // the bytes its fetch's span names
	}{
		{"a random read inside the block", fillerLen, 1, 0, at[1].Length, at[1].Length},
		{"a read continuing the last", fillerLen + 4*kib, 1, 1, at[1].Length + size, size},
		{"a read elsewhere again", fillerLen, 2, 1, 2*at[1].Length + size, at[1].Length},
		{"a read of the filler, past a quarter", 0, 2, 2, 2*at[1].Length + 2*size, size},
	}
	for _, s := range steps {
		got := r.readAt(t, f, s.off, 4*kib)
		if s.off >= fillerLen && !bytes.Equal(got, want[s.off-fillerLen:s.off-fillerLen+4*kib]) {
			t.Errorf("%s: its bytes differ from the file's", s.what)
		}
		if c, bl := r.shapes(); c != s.chunks || bl != s.block {
			t.Errorf("after %s: fetches chunks %d, block %d; want %d, %d", s.what, c, bl, s.chunks, s.block)
		}
		if got := r.e.Stats().FetchBytes; got != s.bytes {
			t.Errorf("after %s: fetch bytes %d, want %d", s.what, got, s.bytes)
		}
		if spans := r.spans.named("engine.fetch"); len(spans) == 0 || spans[len(spans)-1].attrs["bytes"] != fmt.Sprint(s.span) {
			t.Errorf("after %s: engine.fetch spans %+v, the last want %d bytes", s.what, spans, s.span)
		}
	}
}

// A read at a block's first byte, whose byte before is in another block,
// asks for the whole block, though it misses little of it and continues no
// read. One whose byte before is in its own block asks for its chunks.
func TestAReadStartingTheFilesRunInABlockAsksForTheBlock(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f := r.x.Create(t, "two blocks")
	c0, c1 := payload(4*kib, 3), payload(4*kib, 4)
	r.exist(t, r.share.ID, f, 0, 2*fillerLen+8*kib)
	r.carve(t, r.share.ID, f, [][]byte{payload(fillerLen, 0x7F), c0}, cref{off: 0, n: fillerLen}, cref{off: fillerLen, n: 4 * kib, c: 1})
	r.carve(t, r.share.ID, f, [][]byte{c1, payload(fillerLen, 0x7E)}, cref{off: fillerLen + 4*kib, n: 4 * kib}, cref{off: fillerLen + 8*kib, n: fillerLen, c: 1})

	if got := r.readAt(t, f, fillerLen+4*kib, 4*kib); !bytes.Equal(got, c1) {
		t.Error("the second block's first chunk reads other bytes")
	}
	if c, bl := r.shapes(); c != 0 || bl != 1 {
		t.Errorf("a read starting the second block: fetches chunks %d, block %d; want 0, 1", c, bl)
	}
	if got := r.readAt(t, f, fillerLen, 4*kib); !bytes.Equal(got, c0) {
		t.Error("the first block's second chunk reads other bytes")
	}
	if c, bl := r.shapes(); c != 1 || bl != 1 {
		t.Errorf("a read after its block's first chunk: fetches chunks %d, block %d; want 1, 1", c, bl)
	}
}

// A read that misses more than a quarter of its block asks for the whole
// block, though it is not sequential; what it misses is its chunks' encoded
// bytes, so a small read inside a big chunk misses the whole chunk.
func TestAReadMissingMoreThanAQuarterAsksForTheBlock(t *testing.T) {
	r := newRemote(t, rigOpts{})
	big := payload(fillerLen/2, 5) // a third of the block
	f, want, _, _ := r.chunkedFile(t, "big", big)

	if got := r.readAt(t, f, fillerLen, len(big)); !bytes.Equal(got, want) {
		t.Error("the read's bytes differ from the chunk's")
	}
	if c, bl := r.shapes(); c != 0 || bl != 1 {
		t.Errorf("a read of the whole chunk: fetches chunks %d, block %d; want 0, 1", c, bl)
	}
	if got := r.readAt(t, f, fillerLen+kib, 4*kib); !bytes.Equal(got, want[kib:kib+4*kib]) {
		t.Error("the small read's bytes differ from the chunk's")
	}
	if c, bl := r.shapes(); c != 0 || bl != 2 {
		t.Errorf("a 4 KiB read inside the chunk: fetches chunks %d, block %d; want 0, 2", c, bl)
	}
}

// A whole-block fetch copies each chunk only to the spans that name it: the
// chunk between the file's two, another file's, never reaches dst, and every
// chunk, decoded into the codec's reused buffer, reads right once the stream
// has moved past it.
func TestAWholeBlockFetchCopiesOnlyTheReadsChunks(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f := r.x.Create(t, "sparse")
	c0, other, c2 := payload(4*kib, 6), payload(4*kib, 7), payload(4*kib, 8)
	r.exist(t, r.share.ID, f, 0, 8*kib)
	r.carve(t, r.share.ID, f, [][]byte{c0, other, c2}, cref{off: 0, n: 4 * kib}, cref{off: 4 * kib, n: 4 * kib, c: 2})

	if got := r.readAt(t, f, 0, 8*kib); !bytes.Equal(got, slices.Concat(c0, c2)) {
		t.Error("the read's bytes differ from its two chunks in file order: a chunk it does not name was copied")
	}
	if c, bl := r.shapes(); c != 0 || bl != 1 {
		t.Errorf("fetches chunks %d, block %d; want 0, 1", c, bl)
	}
	if asked := r.flow.asked(); len(asked) != 1 || len(asked[0]) != 0 {
		t.Errorf("fetches asking %v, want one asking for the whole block", asked)
	}
}

// A whole-block fetch failing on a chunk the read does not want fetches the
// read's chunks once more, by range, and returns their bytes.
func TestAWholeBlockFetchFailingOnAnUnwantedChunkFetchesByRange(t *testing.T) {
	r := newRemote(t, rigOpts{})
	bad, good := payload(4*kib, 9), payload(4*kib, 10)
	f := r.x.Create(t, "unwanted")
	r.exist(t, r.share.ID, f, 0, 8*kib)
	block, at := r.carve(t, r.share.ID, f, [][]byte{bad, good}, cref{off: 0, n: 4 * kib}, cref{off: 4 * kib, n: 4 * kib, c: 1})
	// Only the whole-block get covers the bad chunk; the ranged get of the
	// good one does not, so it reads clean.
	r.w.Inject(memory.Rule{Op: "get", Name: remote.Name(block)}, memory.Flip(at[0].Position+at[0].Length/2))

	if got := r.readAt(t, f, 4*kib, 4*kib); !bytes.Equal(got, good) {
		t.Error("the read's bytes differ from its chunk's")
	}
	if c, bl := r.shapes(); c != 1 || bl != 1 {
		t.Errorf("fetches chunks %d, block %d; want one block fetch then one by range", c, bl)
	}
	if asked := r.flow.asked(); len(asked) != 2 || len(asked[1]) != 1 || asked[1][0].Hash != [hashLen]byte(at[1].Hash) {
		t.Errorf("fetches asking %v, want the block, then the read's chunk alone", asked)
	}
}

// A read of five spans naming one chunk counts the chunk's bytes once
// against the quarter, so it asks for the chunk alone, and every span reads
// right; counted per span the read would miss more than a quarter of the
// block.
func TestAChunkManySpansNameCountsOnceAgainstTheQuarter(t *testing.T) {
	r := newRemote(t, rigOpts{})
	const spans = 5
	c := payload(4*kib, 11)
	f := r.x.Create(t, "repeated")
	r.exist(t, r.share.ID, f, 0, fillerLen+spans*4*kib)
	refs := []cref{{off: 0, n: fillerLen}}
	for i := range int64(spans) {
		refs = append(refs, cref{off: fillerLen + i*4*kib, n: 4 * kib, c: 1})
	}
	_, at := r.carve(t, r.share.ID, f, [][]byte{payload(fillerLen, 0x7F), c}, refs...)
	if size := at[1].Position + at[1].Length; spans*at[1].Length <= size/engine.Quarter {
		t.Fatalf("%d spans of %d encoded bytes fit a quarter of the %d-byte block: the row cannot tell a count per span", spans, at[1].Length, size)
	}

	if got := r.readAt(t, f, fillerLen, spans*4*kib); !bytes.Equal(got, bytes.Repeat(c, spans)) {
		t.Error("a span's bytes differ from the chunk")
	}
	if ch, bl := r.shapes(); ch != 1 || bl != 0 {
		t.Errorf("fetches chunks %d, block %d; want 1, 0", ch, bl)
	}
}

// A whole-block fetch of a block lacking a chunk the read's ref names ends
// cleanly without it, and the read fails corrupt at that span, the bytes
// before it answered and the tail of dst as the caller left it.
func TestAWholeBlockFetchEndingWithoutAWantedChunkIsCorrupt(t *testing.T) {
	r := newRemote(t, rigOpts{})
	c0, c1 := payload(4*kib, 12), payload(4*kib, 13)
	f := r.x.Create(t, "missing")
	r.exist(t, r.share.ID, f, 0, 8*kib)
	absent := entity.ChunkHash(chunkID(payload(4*kib, 14)))
	r.carveAs(t, r.share.ID, f, [][]byte{c0, c1}, func(bc *metadata.BlockCommit) {
		bc.Chunks[1].Hash = absent
		bc.Files[0].Refs[1].Chunk = absent
	}, cref{off: 0, n: 4 * kib}, cref{off: 4 * kib, n: 4 * kib, c: 1})

	dst := fill(8*kib, 0xFF)
	n, err := r.e.Read(t.Context(), r.share.ID, f, 0, dst)
	if n != 4*kib || !errors.Is(err, vfserr.ErrCorrupt) {
		t.Fatalf("Read = %d, %v; want %d and ErrCorrupt", n, err, 4*kib)
	}
	if !bytes.Equal(dst[:n], c0) || !bytes.Equal(dst[n:], fill(4*kib, 0xFF)) {
		t.Error("dst differs from the first chunk then the caller's bytes")
	}
	if c, bl := r.shapes(); c != 0 || bl != 1 {
		t.Errorf("fetches chunks %d, block %d; want one block fetch and no retry", c, bl)
	}
}

// A read of a small chunk at the file's start asks for the whole block when
// its span starts the chunk, and for its chunks when the span starts inside
// it; a read over two blocks decides each block by its own first span.
func TestAReadAtTheFilesStartAsksByItsFirstSpan(t *testing.T) {
	const skip = kib
	for _, c := range []struct {
		name          string
		skip          int64
		chunks, block int64
	}{
		{"the span starts its chunk", 0, 0, 1},
		{"the span starts inside its chunk", skip, 1, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRemote(t, rigOpts{})
			chunk := payload(4*kib, 15)
			f := r.x.Create(t, "start")
			r.exist(t, r.share.ID, f, 0, 4*kib-c.skip)
			r.carve(t, r.share.ID, f, [][]byte{chunk, payload(fillerLen, 0x7F)}, cref{off: 0, n: 4*kib - c.skip, skip: c.skip})

			if got := r.readAt(t, f, 0, int(4*kib-c.skip)); !bytes.Equal(got, chunk[c.skip:]) {
				t.Error("the read's bytes differ from the chunk's past its skip")
			}
			if ch, bl := r.shapes(); ch != c.chunks || bl != c.block {
				t.Errorf("fetches chunks %d, block %d; want %d, %d", ch, bl, c.chunks, c.block)
			}
		})
	}
	t.Run("over two blocks", func(t *testing.T) {
		r := newRemote(t, rigOpts{})
		x, y := payload(4*kib, 16), payload(4*kib, 17)
		f := r.x.Create(t, "two")
		r.exist(t, r.share.ID, f, 0, 8*kib-skip)
		// x starts the file and its block; y's span starts inside y.
		r.carve(t, r.share.ID, f, [][]byte{x, payload(fillerLen, 0x7F)}, cref{off: 0, n: 4 * kib})
		r.carve(t, r.share.ID, f, [][]byte{y, payload(fillerLen, 0x7E)}, cref{off: 4 * kib, n: 4*kib - skip, skip: skip})

		if got := r.readAt(t, f, 0, 8*kib-skip); !bytes.Equal(got, slices.Concat(x, y[skip:])) {
			t.Error("the read's bytes differ from x then y past its skip")
		}
		if ch, bl := r.shapes(); ch != 1 || bl != 1 {
			t.Errorf("fetches chunks %d, block %d; want 1, 1: x's block whole, y's chunk alone", ch, bl)
		}
	})
}

// lookupsOf counts every covering lookup of n bytes, every lookup when n is
// zero, and fails each when fail is set, as a store failing that one query
// would.
type lookupsOf struct {
	engine.Content
	n     int64
	fail  bool
	calls *atomic.Int64
}

func (c lookupsOf) Covering(ctx context.Context, s entity.ShareID, f entity.FileID, off, n int64) iter.Seq2[entity.Span, error] {
	if c.n == 0 || n == c.n {
		c.calls.Add(1)
		if c.fail {
			return func(yield func(entity.Span, error) bool) { yield(entity.Span{}, errors.New("store unreachable")) }
		}
	}
	return c.Content.Covering(ctx, s, f, off, n)
}

// A read looks up the byte before it only when the answer can change its
// shape: never when it continues the last read or misses more than a
// quarter of its block.
func TestAReadLooksUpTheByteBeforeOnlyWhenItDecides(t *testing.T) {
	var calls atomic.Int64
	r := newRemote(t, rigOpts{content: func(c engine.Content) engine.Content { return lookupsOf{Content: c, n: 1, calls: &calls} }})
	big := payload(fillerLen/2, 24) // a third of the block
	f, _, _, _ := r.chunkedFile(t, "lookups", payload(4*kib, 22), payload(4*kib, 23), big)

	for _, s := range []struct {
		what    string
		off     int64
		lookups int64 // after the read
	}{
		{"a random read after its block's first chunk", fillerLen, 1},
		{"a read continuing the last", fillerLen + 4*kib, 1},
		{"a random read again", fillerLen, 2},
		{"a read starting the big chunk, past a quarter", fillerLen + 8*kib, 2},
	} {
		r.readAt(t, f, s.off, 4*kib)
		if got := calls.Load(); got != s.lookups {
			t.Errorf("after %s: %d lookups of the byte before, want %d", s.what, got, s.lookups)
		}
	}
}

// A read whose lookup of the byte before it fails asks for its chunks only,
// and still returns its bytes: the shape is never worth failing a read for.
func TestAFailedLookupOfTheByteBeforeAsksForChunks(t *testing.T) {
	var calls atomic.Int64
	r := newRemote(t, rigOpts{content: func(c engine.Content) engine.Content {
		return lookupsOf{Content: c, n: 1, fail: true, calls: &calls}
	}})
	f := r.x.Create(t, "lookup")
	c0, c1 := payload(4*kib, 18), payload(4*kib, 19)
	r.exist(t, r.share.ID, f, 0, fillerLen+8*kib)
	// c1 starts its block, after c0 in another, so a lookup that answered
	// would ask for c1's block whole.
	r.carve(t, r.share.ID, f, [][]byte{payload(fillerLen, 0x7F), c0}, cref{off: 0, n: fillerLen}, cref{off: fillerLen, n: 4 * kib, c: 1})
	r.carve(t, r.share.ID, f, [][]byte{c1, payload(fillerLen, 0x7E)}, cref{off: fillerLen + 4*kib, n: 4 * kib})

	if got := r.readAt(t, f, fillerLen+4*kib, 4*kib); !bytes.Equal(got, c1) {
		t.Error("the read's bytes differ from its chunk's")
	}
	if ch, bl := r.shapes(); ch != 1 || bl != 0 {
		t.Errorf("fetches chunks %d, block %d; want 1, 0", ch, bl)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("%d lookups of the byte before, want the one that failed", got)
	}
}

// A whole-block fetch ending with destroyed material on a chunk the read does
// not want fetches the read's chunk once more by range, whose own end then
// answers the read lost.
func TestAWholeBlockFetchEndingWithDestroyedMaterialFetchesByRange(t *testing.T) {
	r := newRemote(t, rigOpts{encrypt: true})
	f := r.x.Create(t, "destroyed")
	r.exist(t, r.share.ID, f, 0, 8*kib)
	r.carve(t, r.share.ID, f, [][]byte{payload(4*kib, 20), payload(4*kib, 21)}, cref{off: 0, n: 4 * kib}, cref{off: 4 * kib, n: 4 * kib, c: 1})
	id, err := r.keys.Current(t.Context(), r.ns, tkeys.KindDataKey)
	if err != nil {
		t.Fatal(err)
	}
	r.keys.Destroy(id)

	_, err = r.advancing(t, func() (int, error) { return r.e.Read(t.Context(), r.share.ID, f, 4*kib, make([]byte, 4*kib)) })
	if !errors.Is(err, vfserr.ErrLost) {
		t.Errorf("Read = %v, want ErrLost", err)
	}
	if ch, bl := r.shapes(); ch != 1 || bl != 1 {
		t.Errorf("fetches chunks %d, block %d; want one block fetch then one by range", ch, bl)
	}
}
