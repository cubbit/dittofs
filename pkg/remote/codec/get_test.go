package codec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// records is the census of each block the test's puts stored, as their
// Stored calls returned it: an input derived from the code's output, which a
// get is handed as the content wiring hands it a block record's census.
type records struct {
	m map[remote.Name][]transform.Encoded
}

// getRig is a rig that keeps the census each of its puts stored.
type getRig struct {
	*rig
	recs *records
	pin  transform.Attempt
}

func newGetRig(t testing.TB, names []string, edit func(*Config)) *getRig {
	t.Helper()
	r := newRig(t, names, nil, edit)
	return &getRig{rig: r, recs: &records{m: map[remote.Name][]transform.Encoded{}}, pin: r.pin(t)}
}

// put stores cs as one block and records its census, returning its name and
// its chunks' ranges.
func (g *getRig) put(t testing.TB, cs []remote.Chunk) (remote.Name, []remote.ChunkRange) {
	t.Helper()
	name := nameOf(g.pin, cs)
	p := g.s.NewPut(name, testNonce, g.pin, seq(cs))
	if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
		t.Fatalf("Attempt: %v", err)
	}
	ranges, census := p.Stored()
	g.recs.m[name] = census
	return name, ranges
}

// replace stores b under name in place of what is there.
func (g *getRig) replace(t testing.TB, name remote.Name, b []byte) {
	t.Helper()
	if err := g.mem.Put(t.Context(), name, bytes.NewReader(b), int64(len(b)), nil); err != nil {
		t.Fatal(err)
	}
}

// result is what one Get yielded.
type result struct {
	chunks []remote.Chunk // the chunks yielded verified, their bytes copied
	errs   []error        // every error yielded, in order
	hashes [][32]byte     // the hash each error was yielded with
}

func collect(seq func(func(remote.Chunk, error) bool)) result {
	var r result
	for c, err := range seq {
		if err != nil {
			r.errs = append(r.errs, err)
			r.hashes = append(r.hashes, c.Hash)
			continue
		}
		r.chunks = append(r.chunks, remote.Chunk{Hash: c.Hash, Bytes: bytes.Clone(c.Bytes)})
	}
	return r
}

func (g *getRig) get(t testing.TB, name remote.Name, want []remote.ChunkRange) result {
	t.Helper()
	return collect(g.s.Get(t.Context(), name, want, g.census(name), remote.Meter{}))
}

// census is the census name's put stored, as a get is handed it.
func (g *getRig) census(name remote.Name) remote.Census { return g.s.censusFor(g.recs.m[name]) }

// gets is the number of gets of name that reached the store.
func (g *getRig) gets(name remote.Name) int {
	n := 0
	for _, c := range g.mem.Load().Calls {
		if c.Op == "get" && c.Name == name {
			n++
		}
	}
	return n
}

func (s *series) snapshot() (verified int, failed []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.verified, slices.Clone(s.failed)
}

// A whole-block read under the empty chain and under encryption yields every
// chunk, verified, in order; counts each verified, records one Took(DirGet)
// and logs nothing.
func TestGetWholeBlock(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, chain := range [][]string{nil, {aesGCM}} {
		g := newGetRig(t, chain, nil)
		cs := chunks(4, 500)
		name, _ := g.put(t, cs)
		var moved int64
		r := collect(g.s.Get(t.Context(), name, nil, g.census(name), remote.Meter{Moved: func(n int64) { moved += n }}))
		if obj := g.object(t, name); moved != int64(len(obj)) {
			t.Errorf("chain %q: Moved summed to %d, the block holds %d", chain, moved, len(obj))
		}
		if len(r.errs) != 0 {
			t.Fatalf("chain %q: Get yielded errors %v", chain, r.errs)
		}
		if !slices.EqualFunc(r.chunks, cs, func(a, b remote.Chunk) bool { return a.Hash == b.Hash && bytes.Equal(a.Bytes, b.Bytes) }) {
			t.Errorf("chain %q: Get yielded %d chunks, not the %d put, in order", chain, len(r.chunks), len(cs))
		}
		if v, f := g.rec.snapshot(); v != len(cs) || len(f) != 0 {
			t.Errorf("chain %q: Verified %d and failures %q, want %d and none", chain, v, f, len(cs))
		}
		if got := g.rec.tooks(); !slices.Equal(got, []remote.Direction{remote.DirPut, remote.DirGet}) {
			t.Errorf("chain %q: Took calls %v, want the put's and one DirGet", chain, got)
		}
		if lines := g.logLines(); len(lines) != 0 {
			t.Errorf("chain %q: a clean read logged %q", chain, lines)
		}
	}
}

// Flip every byte of a 4-chunk block in turn: every read fails or yields only
// chunks whose bytes match their hash, whole and ranged.
func TestGetFlipEveryByte(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, chain := range [][]string{nil, {aesGCM}} {
		g := newGetRig(t, chain, nil)
		cs := chunks(4, 40)
		name, ranges := g.put(t, cs)
		obj := g.object(t, name)
		for i := range obj {
			bad := bytes.Clone(obj)
			bad[i] ^= 0x40
			g.replace(t, name, bad)
			for _, want := range [][]remote.ChunkRange{nil, ranges} {
				r := g.get(t, name, want)
				for _, c := range r.chunks {
					if testChunkID(c.Bytes) != c.Hash || !slices.ContainsFunc(cs, func(w remote.Chunk) bool { return w.Hash == c.Hash }) {
						t.Fatalf("chain %q, byte %d flipped, ranged %v: Get yielded a chunk that does not match its hash", chain, i, want != nil)
					}
				}
				if len(r.errs) == 0 && len(r.chunks) != len(cs) {
					t.Fatalf("chain %q, byte %d flipped: Get yielded %d chunks and no error", chain, i, len(r.chunks))
				}
			}
		}
	}
}

// A block stored under another name, or whose header's name field names
// another, fails the name check before any chunk is yielded, counted once as
// kind name and logged at Warn with the block.
func TestGetRefusesABlockUnderAnotherName(t *testing.T) {
	prof.Watch(t, prof.Options{})

	g := newGetRig(t, nil, nil)
	cs := chunks(4, 100)
	name, _ := g.put(t, cs)
	other := name
	other[31] ^= 1
	g.replace(t, other, g.object(t, name))
	g.recs.m[other] = g.recs.m[name]

	field := g.object(t, name)
	field[13] ^= 1 // the header's name field
	g.replace(t, name, field)
	if r := g.get(t, name, nil); len(r.chunks) != 0 || len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrCorrupt) {
		t.Errorf("Get of a header naming another block yielded %d chunks and %v, want no chunk and one ErrCorrupt", len(r.chunks), r.errs)
	}
	g.rec.failed, g.logs = nil, &bytes.Buffer{}
	g.s.log = slog.New(slog.NewTextHandler(g.logs, nil)).With("component", "codec")

	r := g.get(t, other, nil)
	if len(r.chunks) != 0 || len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrCorrupt) {
		t.Fatalf("Get under another name yielded %d chunks and errors %v, want no chunk and one ErrCorrupt", len(r.chunks), r.errs)
	}
	if _, f := g.rec.snapshot(); !slices.Equal(f, []string{"name"}) {
		t.Errorf("failures %q, want one name", f)
	}
	lines := g.logLines()
	if len(lines) != 1 || !strings.Contains(lines[0], "level=WARN") || !strings.Contains(lines[0], fmt.Sprintf("%x", other)) {
		t.Errorf("the log %q, want one Warn line naming block %x", lines, other)
	}
}

// A header of an unknown version fails as kind version, its message naming
// the version.
func TestGetUnknownVersion(t *testing.T) {
	prof.Watch(t, prof.Options{})

	g := newGetRig(t, nil, nil)
	name, _ := g.put(t, chunks(2, 100))
	bad := g.object(t, name)
	bad[4] = 2
	g.replace(t, name, bad)

	r := g.get(t, name, nil)
	if len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrCorrupt) || !strings.Contains(r.errs[0].Error(), "version 2") {
		t.Fatalf("Get of a version 2 block yielded %v, want one ErrCorrupt naming version 2", r.errs)
	}
	if _, f := g.rec.snapshot(); !slices.Equal(f, []string{"version"}) {
		t.Errorf("failures %q, want one version", f)
	}
}

// A codec whose write version is unknown refuses to write and still reads a
// version 1 block.
func TestGetReadsWithAnUnknownWriteVersion(t *testing.T) {
	prof.Watch(t, prof.Options{})

	g := newGetRig(t, nil, nil)
	cs := chunks(2, 100)
	name, _ := g.put(t, cs)
	cfg := g.s.cfg
	cfg.Version = 9
	s, err := New(g.st, cfg, Deps{Logger: slog.New(slog.DiscardHandler), Recorder: &series{}, CPU: tokens{&trace{}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.NewPut(name, testNonce, g.pin, seq(cs)).Attempt(t.Context(), remote.Meter{}); !errors.Is(err, remote.ErrInvalid) {
		t.Errorf("Attempt at write version 9 = %v, want remote.ErrInvalid", err)
	}
	if r := collect(s.Get(t.Context(), name, nil, g.census(name), remote.Meter{})); len(r.errs) != 0 || len(r.chunks) != len(cs) {
		t.Errorf("Get at write version 9 yielded %d chunks and %v, want %d and no error", len(r.chunks), r.errs, len(cs))
	}
}

// One corrupt body fails its chunk only, with that chunk's hash; two corrupt
// bodies are two hash failures. A body read by its range alone decodes
// without the header.
func TestGetOneCorruptBodyLosesOneChunk(t *testing.T) {
	prof.Watch(t, prof.Options{})

	g := newGetRig(t, nil, nil)
	cs := chunks(4, 100)
	name, ranges := g.put(t, cs)
	bad := g.object(t, name)
	for _, i := range []int{1, 3} {
		bad[ranges[i].Range.Off+ranges[i].Range.Len-1] ^= 1 // past the envelope
	}
	g.replace(t, name, bad)

	r := g.get(t, name, nil)
	if len(r.chunks) != 2 || r.chunks[0].Hash != cs[0].Hash || r.chunks[1].Hash != cs[2].Hash {
		t.Errorf("Get yielded %d chunks, want chunks 0 and 2", len(r.chunks))
	}
	if !slices.Equal(r.hashes, [][32]byte{cs[1].Hash, cs[3].Hash}) {
		t.Errorf("errors yielded with hashes %x, want chunks 1 and 3's", r.hashes)
	}
	for _, err := range r.errs {
		if !errors.Is(err, remote.ErrCorrupt) {
			t.Errorf("a corrupt body's error %v is not ErrCorrupt", err)
		}
	}
	if _, f := g.rec.snapshot(); !slices.Equal(f, []string{"hash", "hash"}) {
		t.Errorf("failures %q, want two hash", f)
	}

	g.st.gets = nil
	if r := g.get(t, name, ranges[2:3]); len(r.errs) != 0 || len(r.chunks) != 1 || !bytes.Equal(r.chunks[0].Bytes, cs[2].Bytes) {
		t.Errorf("a ranged get of body 2 yielded %d chunks and %v, want chunk 2", len(r.chunks), r.errs)
	}
	if !slices.Equal(g.st.gets, []remote.Range{ranges[2].Range}) {
		t.Errorf("a ranged get of body 2 asked the store for %v, want its range alone, the header unread", g.st.gets)
	}
}

// A body longer than the chain's bound, in the index or in want, is refused
// before the allocator is asked for it.
func TestGetBoundsABodyBeforeAllocating(t *testing.T) {
	prof.Watch(t, prof.Options{})

	g := newGetRig(t, nil, nil)
	cs := chunks(2, 100)
	name, ranges := g.put(t, cs)
	bound := g.s.cfg.Chain.MaxDecodeLen(g.s.cfg.MaxChunk)

	obj := g.object(t, name)
	h, err := parseHeader(bytes.NewReader(obj), makeBuf)
	if err != nil {
		t.Fatal(err)
	}
	h.index[1].length = uint32(bound + 1)
	g.replace(t, name, append(encodeHeader(nil, h), obj[h.size():]...))

	rec := &allocRecord{}
	g.s.alloc = rec.alloc
	r := g.get(t, name, nil)
	if len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrCorrupt) {
		t.Errorf("Get of an index past the bound yielded %v, want one ErrCorrupt", r.errs)
	}
	if !slices.Equal(rec.sizes, []int{h.size()}) {
		t.Errorf("the allocator was asked for %v, want only the header's %d", rec.sizes, h.size())
	}

	rec.sizes = nil
	long := slices.Clone(ranges)
	long[0].Range.Len = int64(bound + 1)
	before := g.gets(name)
	if r := g.get(t, name, long); len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrCorrupt) || r.hashes[0] != ([32]byte{}) {
		t.Errorf("Get of two ranges, one past the bound, yielded %v with hashes %x, want one ErrCorrupt with no chunk's hash", r.errs, r.hashes)
	}
	if r := g.get(t, name, long[:1]); len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrCorrupt) || r.hashes[0] != long[0].Hash {
		t.Errorf("Get of one range past the bound yielded %v with hashes %x, want one ErrCorrupt with its chunk's hash", r.errs, r.hashes)
	}
	if len(rec.sizes) != 0 || g.gets(name) != before {
		t.Errorf("a range past the bound asked the allocator for %v and made %d gets, want neither", rec.sizes, g.gets(name)-before)
	}
}

// A range whose end overflows an offset is the caller's mistake, ErrInvalid,
// and reaches no store.
func TestGetRefusesARangePastTheLargestOffset(t *testing.T) {
	prof.Watch(t, prof.Options{})

	g := newGetRig(t, nil, nil)
	name, ranges := g.put(t, chunks(1, 100))
	g.st.gets = nil
	r := g.get(t, name, []remote.ChunkRange{{Hash: ranges[0].Hash, Range: remote.Range{Off: math.MaxInt64 - 5, Len: 10}}})
	if len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrInvalid) || errors.Is(r.errs[0], remote.ErrCorrupt) {
		t.Errorf("Get of an overflowing range yielded %v, want one ErrInvalid", r.errs)
	}
	if len(g.st.gets) != 0 {
		t.Errorf("an overflowing range reached the store as %v", g.st.gets)
	}
	r = g.get(t, name, []remote.ChunkRange{ranges[0], {Hash: ranges[0].Hash, Range: remote.Range{Off: -1, Len: 10}}})
	if len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrInvalid) || r.hashes[0] != ([32]byte{}) {
		t.Errorf("Get of two ranges, one negative, yielded %v with hashes %x, want one ErrInvalid with no chunk's hash", r.errs, r.hashes)
	}
}

// A ranged read one byte off, or one byte short, is ErrCorrupt from one get:
// the codec reads nothing else to find the chunk.
func TestGetWrongRangeIsCorrupt(t *testing.T) {
	prof.Watch(t, prof.Options{})

	g := newGetRig(t, nil, nil)
	cs := chunks(3, 100)
	name, ranges := g.put(t, cs)
	for _, w := range []remote.ChunkRange{
		{Hash: ranges[1].Hash, Range: remote.Range{Off: ranges[1].Range.Off + 1, Len: ranges[1].Range.Len}},
		{Hash: ranges[1].Hash, Range: remote.Range{Off: ranges[1].Range.Off, Len: ranges[1].Range.Len - 1}},
	} {
		g.st.gets = nil
		r := g.get(t, name, []remote.ChunkRange{w})
		if len(r.chunks) != 0 || len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrCorrupt) {
			t.Errorf("range %+v: Get yielded %d chunks and %v, want one ErrCorrupt", w.Range, len(r.chunks), r.errs)
		}
		if !slices.Equal(g.st.gets, []remote.Range{w.Range}) {
			t.Errorf("range %+v: the store was asked for %v, want that range alone", w.Range, g.st.gets)
		}
	}
}

// A recorded range past the end of the stored block is ErrMalformed, which is
// ErrCorrupt, counted as malformed.
func TestGetRangePastTheEndIsMalformed(t *testing.T) {
	prof.Watch(t, prof.Options{})

	g := newGetRig(t, nil, nil)
	name, ranges := g.put(t, chunks(2, 100))
	past := ranges[1]
	past.Range.Off += 10
	r := g.get(t, name, []remote.ChunkRange{past})
	if len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrMalformed) || !errors.Is(r.errs[0], remote.ErrCorrupt) {
		t.Fatalf("Get past the end yielded %v, want one remote.ErrMalformed", r.errs)
	}
	if _, f := g.rec.snapshot(); !slices.Equal(f, []string{"malformed"}) {
		t.Errorf("failures %q, want one malformed", f)
	}

	// A run of adjacent ranges whose last runs past the end is the run's
	// failure, pinned on none of its chunks.
	r = g.get(t, name, []remote.ChunkRange{ranges[0], {Hash: ranges[1].Hash, Range: remote.Range{Off: ranges[1].Range.Off, Len: ranges[1].Range.Len + 1}}})
	if len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrMalformed) || r.hashes[0] != ([32]byte{}) {
		t.Errorf("a run past the end yielded %v with hashes %x, want one ErrMalformed with no chunk's hash", r.errs, r.hashes)
	}
}

// An absent block is the store's ErrNotFound, whole or ranged, and counts
// as no verification failure and no decode.
func TestGetNotFound(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, ranged := range []bool{false, true} {
		t.Run(fmt.Sprintf("ranged %v", ranged), func(t *testing.T) {
			g := newGetRig(t, nil, nil)
			name, ranges := g.put(t, chunks(2, 100))
			census := g.census(name)
			name[0] ^= 1
			var w []remote.ChunkRange
			if ranged {
				w = ranges
			}
			r := collect(g.s.Get(t.Context(), name, w, census, remote.Meter{}))
			if len(r.errs) != 1 || len(r.chunks) != 0 || !errors.Is(r.errs[0], remote.ErrNotFound) {
				t.Errorf("Get yielded %d chunks and %v, want one remote.ErrNotFound", len(r.chunks), r.errs)
			}
			if _, f := g.rec.snapshot(); len(f) != 0 {
				t.Errorf("failures %q, want none", f)
			}
			if got := g.rec.tooks(); slices.Contains(got, remote.DirGet) {
				t.Errorf("Took calls %v, want no DirGet for a Get that decoded nothing", got)
			}
		})
	}
}

// Three adjacent ranges are one store request, and the Meter's Moved sums to
// the bytes read; a zero Meter reads too.
func TestGetAdjacentRangesAreOneRequest(t *testing.T) {
	prof.Watch(t, prof.Options{})

	g := newGetRig(t, nil, nil)
	cs := chunks(5, 100)
	name, ranges := g.put(t, cs)
	before := g.gets(name)
	var moved int64
	r := collect(g.s.Get(t.Context(), name, ranges[1:4], g.census(name), remote.Meter{Moved: func(n int64) { moved += n }}))
	if len(r.errs) != 0 || len(r.chunks) != 3 {
		t.Fatalf("Get of ranges 1 to 3 yielded %d chunks and %v", len(r.chunks), r.errs)
	}
	if n := g.gets(name) - before; n != 1 {
		t.Errorf("three adjacent ranges took %d gets, want 1", n)
	}
	if got := g.rec.tooks(); !slices.Equal(got, []remote.Direction{remote.DirPut, remote.DirGet}) {
		t.Errorf("Took calls %v, want the put's and one DirGet", got)
	}
	if want := ranges[3].Range.Off + ranges[3].Range.Len - ranges[1].Range.Off; moved != want {
		t.Errorf("Moved summed to %d, want the %d bytes read", moved, want)
	}

	before = g.gets(name)
	if r := g.get(t, name, []remote.ChunkRange{ranges[0], ranges[2], ranges[4]}); len(r.errs) != 0 || len(r.chunks) != 3 {
		t.Errorf("Get of ranges 0, 2, 4 yielded %d chunks and %v", len(r.chunks), r.errs)
	}
	if n := g.gets(name) - before; n != 3 {
		t.Errorf("three ranges apart took %d gets, want 3", n)
	}
}

// A header whose census drops the entry a body names, or holds it under
// another fingerprint or version, its name still matching, fails each body as
// malformed, and the read asks the provider nothing.
func TestGetChecksTheHeaderCensus(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, tc := range []struct {
		name string
		edit func(*header)
	}{
		{"the entry dropped", func(h *header) { h.census = nil }},
		{"another fingerprint", func(h *header) { h.census[0].fingerprint[0] ^= 1 }},
		{"another version", func(h *header) { h.census[0].version++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGetRig(t, []string{aesGCM}, nil)
			cs := chunks(2, 100)
			name, _ := g.put(t, cs)
			obj := g.object(t, name)
			h, err := parseHeader(bytes.NewReader(obj), makeBuf)
			if err != nil {
				t.Fatal(err)
			}
			if len(h.census) != 1 {
				t.Fatalf("the header's census has %d entries, want 1", len(h.census))
			}
			bodies := obj[h.size():]
			tc.edit(h)
			at := uint32(h.size())
			for i := range h.index {
				h.index[i].off = at
				at += h.index[i].length
			}
			g.replace(t, name, append(encodeHeader(nil, h), bodies...))

			calls := g.keys.Calls()
			r := g.get(t, name, nil)
			if len(r.chunks) != 0 || len(r.errs) != len(cs) {
				t.Fatalf("Get yielded %d chunks and %v, want an error per chunk", len(r.chunks), r.errs)
			}
			if _, f := g.rec.snapshot(); !slices.Equal(f, []string{"malformed", "malformed"}) {
				t.Errorf("failures %q, want two malformed", f)
			}
			if n := g.keys.Calls() - calls; n != 0 {
				t.Errorf("the read asked the provider %d times, want none", n)
			}
		})
	}
}

// A transform's ErrMalformed, from a body whose envelope is flipped, is
// ErrCorrupt, and the transform's error is not reachable through it.
func TestGetTransformErrorIsCorrupt(t *testing.T) {
	prof.Watch(t, prof.Options{})

	g := newGetRig(t, nil, nil)
	name, ranges := g.put(t, chunks(2, 100))
	bad := g.object(t, name)
	bad[ranges[0].Range.Off] ^= 0xff // the envelope's version
	g.replace(t, name, bad)

	for _, want := range [][]remote.ChunkRange{nil, ranges[:1]} {
		r := g.get(t, name, want)
		if len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrCorrupt) || errors.Is(r.errs[0], transform.ErrMalformed) {
			t.Errorf("ranged %v: Get yielded %v, want ErrCorrupt and no transform.ErrMalformed", want != nil, r.errs)
		}
	}
}

// A block longer than its index, ending inside its last body, or whose index
// does not tile it, is malformed.
func TestGetRefusesAStreamThatDoesNotTile(t *testing.T) {
	prof.Watch(t, prof.Options{})

	g := newGetRig(t, nil, nil)
	cs := chunks(2, 100)
	name, _ := g.put(t, cs)
	obj := g.object(t, name)
	for _, tc := range []struct {
		what  string
		bytes []byte
	}{
		{"a byte past the last body", append(bytes.Clone(obj), 0)},
		{"a byte short", obj[:len(obj)-1]},
		{"an offset one past where the last body ended", func() []byte {
			h, err := parseHeader(bytes.NewReader(obj), makeBuf)
			if err != nil {
				t.Fatal(err)
			}
			h.index[1].off++
			return append(encodeHeader(nil, h), obj[h.size():]...)
		}()},
	} {
		t.Run(tc.what, func(t *testing.T) {
			g.rec.failed = nil
			g.replace(t, name, tc.bytes)
			r := g.get(t, name, nil)
			if len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrCorrupt) || r.hashes[0] != ([32]byte{}) {
				t.Errorf("Get yielded %v with hashes %x, want one ErrCorrupt with no chunk's hash", r.errs, r.hashes)
			}
			if _, f := g.rec.snapshot(); !slices.Equal(f, []string{"malformed"}) {
				t.Errorf("failures %q, want one malformed", f)
			}
		})
	}
}

// healthFaults wraps the in-memory store, answering each direction's Health
// with its own error, a fault on cue.
type healthFaults struct {
	*tap
	errs map[remote.Direction]error
}

func (h healthFaults) Health(_ context.Context, d remote.Direction) error { return h.errs[d] }

// Health is the store's probe of each direction, passed straight through.
func TestHealthPassesThrough(t *testing.T) {
	prof.Watch(t, prof.Options{})

	g := newGetRig(t, nil, nil)
	put, get := errors.New("put direction down"), errors.New("get direction down")
	s, err := New(healthFaults{g.st, map[remote.Direction]error{remote.DirPut: put, remote.DirGet: get}}, g.s.cfg, Deps{Logger: slog.New(slog.DiscardHandler), Recorder: &series{}, CPU: tokens{&trace{}}})
	if err != nil {
		t.Fatal(err)
	}
	for d, want := range map[remote.Direction]error{remote.DirPut: put, remote.DirGet: get} {
		if err := s.Health(t.Context(), d); err != want {
			t.Errorf("Health(%v) = %v, want %v unchanged", d, err, want)
		}
	}
}

// cutStore wraps the tapped store, a fault on cue: each get's body ends with
// err once after bytes have been read, calling cancel first when it is set.
type cutStore struct {
	*tap
	after  int64
	err    error
	cancel context.CancelFunc
}

// cut is the end of a cutStore's body.
type cut struct {
	err    error
	cancel context.CancelFunc
}

func (c cut) Read([]byte) (int, error) {
	if c.cancel != nil {
		c.cancel()
	}
	return 0, c.err
}

func (c cutStore) Get(ctx context.Context, name remote.Name, r remote.Range) (io.ReadCloser, remote.StoredSum, error) {
	rc, sum, err := c.tap.Get(ctx, name, r)
	if err != nil {
		return nil, sum, err
	}
	return struct {
		io.Reader
		io.Closer
	}{io.MultiReader(io.LimitReader(rc, c.after), cut{c.err, c.cancel}), rc}, sum, nil
}

// A transfer that fails inside a body with io.ErrUnexpectedEOF, bare or
// wrapped, is the transfer's failure, yielded as itself and not as a
// malformed block, and counted as no verification failure; it carries a
// chunk's hash only when the request was for that chunk alone.
func TestGetTransferFailureInsideABodyIsNotMalformed(t *testing.T) {
	prof.Watch(t, prof.Options{})

	g := newGetRig(t, nil, nil)
	cs := chunks(4, 100)
	name, ranges := g.put(t, cs)
	blip := fmt.Errorf("body ended early: %w: %w", remote.ErrTransient, io.ErrUnexpectedEOF)
	for _, fail := range []error{blip, io.ErrUnexpectedEOF} {
		for _, tc := range []struct {
			what  string
			want  []remote.ChunkRange
			after int64 // bytes the get serves before it fails
			hash  [32]byte
		}{
			{"whole, inside body 2", nil, ranges[2].Range.Off + 10, [32]byte{}},
			{"a run of four, inside body 2", ranges, ranges[2].Range.Off - ranges[0].Range.Off + 10, [32]byte{}},
			{"one range", ranges[1:2], 10, ranges[1].Hash},
			{"two ranges apart", []remote.ChunkRange{ranges[0], ranges[2]}, 10, [32]byte{}},
		} {
			t.Run(fmt.Sprintf("%s, %v", tc.what, fail), func(t *testing.T) {
				rec := &series{}
				s, err := New(cutStore{g.st, tc.after, fail, nil}, g.s.cfg, Deps{Logger: slog.New(slog.DiscardHandler), Recorder: rec, CPU: tokens{&trace{}}})
				if err != nil {
					t.Fatal(err)
				}
				r := collect(s.Get(t.Context(), name, tc.want, g.census(name), remote.Meter{}))
				if len(r.errs) != 1 || !errors.Is(r.errs[0], fail) || errors.Is(r.errs[0], remote.ErrCorrupt) {
					t.Fatalf("Get yielded %v, want one %v and no ErrCorrupt", r.errs, fail)
				}
				if r.hashes[0] != tc.hash {
					t.Errorf("the failure carried hash %x, want %x", r.hashes[0], tc.hash)
				}
				if _, f := rec.snapshot(); len(f) != 0 {
					t.Errorf("failures %q, want none", f)
				}
			})
		}
	}
}

// A store error, or the ctx's, after the last body of a whole block is not
// yielded: every chunk verified leaves the read a success counting no
// verification failure, and a body that failed alone yields only its failure.
func TestGetVerifiedBlockOutlastsAStoreErrorAfterIt(t *testing.T) {
	prof.Watch(t, prof.Options{})

	g := newGetRig(t, nil, nil)
	cs := chunks(3, 100)
	name, _ := g.put(t, cs)
	end := int64(len(g.object(t, name)))
	for _, cancelled := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		cut := cutStore{g.st, end, fmt.Errorf("whole-object sum mismatch: %w", remote.ErrTransient), nil}
		if cancelled {
			cut.err, cut.cancel = io.ErrUnexpectedEOF, cancel
		}
		rec := &series{}
		s, err := New(cut, g.s.cfg, Deps{Logger: slog.New(slog.DiscardHandler), Recorder: rec, CPU: tokens{&trace{}}})
		if err != nil {
			t.Fatal(err)
		}
		if r := collect(s.Get(ctx, name, nil, g.census(name), remote.Meter{})); len(r.errs) != 0 || len(r.chunks) != len(cs) {
			t.Errorf("cancelled %v: Get yielded %d chunks and %v, want all %d chunks and no error", cancelled, len(r.chunks), r.errs, len(cs))
		}
		if _, f := rec.snapshot(); len(f) != 0 {
			t.Errorf("cancelled %v: failures %q, want none", cancelled, f)
		}
		cancel()
	}
	// A body that failed only its own chunk still ends at the last body: the
	// store's error past it is not yielded beside the chunk's failure.
	name, ranges := g.put(t, chunks(3, 99))
	bad := g.object(t, name)
	bad[ranges[1].Range.Off+ranges[1].Range.Len-1] ^= 1
	g.replace(t, name, bad)
	rec := &series{}
	s, err := New(cutStore{g.st, int64(len(bad)), fmt.Errorf("whole-object sum mismatch: %w", remote.ErrTransient), nil}, g.s.cfg, Deps{Logger: slog.New(slog.DiscardHandler), Recorder: rec, CPU: tokens{&trace{}}})
	if err != nil {
		t.Fatal(err)
	}
	if r := collect(s.Get(t.Context(), name, nil, g.census(name), remote.Meter{})); len(r.chunks) != 2 || len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrCorrupt) || r.hashes[0] != ranges[1].Hash {
		t.Errorf("Get of a block with body 1 corrupt yielded %d chunks and %v with hashes %x, want 2 chunks and body 1's ErrCorrupt alone", len(r.chunks), r.errs, r.hashes)
	}
	if _, f := rec.snapshot(); !slices.Equal(f, []string{"hash"}) {
		t.Errorf("failures %q, want body 1's hash alone", f)
	}
}

// fuzzBlock is one chain's stored block for FuzzGet.
type fuzzBlock struct {
	chain  []string
	cs     []remote.Chunk
	name   remote.Name
	ranges []remote.ChunkRange
	census []transform.Encoded
}

// FuzzGet: under the empty chain, encryption, zstd, and zstd then
// encryption, the last two of whose lengths are measured rather than
// declared, a whole-block and a ranged read, at the put's ranges, of any
// stored bytes never panic; ask the codec's allocator first for no more than
// the header's bound and then for nothing past the chain's body bound, a
// ranged read for nothing past the body bound at all; and yield only chunks
// that match their hash and the block's index. Each chain's seeds include a
// header length past the header's bound and a last body one byte past the
// body bound. A transform's decoded size is its own fuzz target's to bound
// (FuzzZstdDecode for zstd): an over-long decode here only fails its chunk's
// hash, which this target accepts.
func FuzzGet(f *testing.F) {
	var blocks []fuzzBlock
	for i, chain := range [][]string{nil, {aesGCM}, {zstd}, {zstd, aesGCM}} {
		g := newGetRig(f, chain, nil)
		cs := chunks(3, 100)
		if slices.Contains(chain, zstd) {
			cs = mixed(3, 3000) // zstd declines body 0 and compresses body 1, an undeclared length each
		}
		name, ranges := g.put(f, cs)
		for _, want := range [][]remote.ChunkRange{nil, ranges} {
			if r := g.get(f, name, want); len(r.chunks) != len(cs) || len(r.errs) != 0 {
				f.Fatalf("chain %q, ranged %v: the stored block yielded %d chunks and %v, want all %d", chain, want != nil, len(r.chunks), r.errs, len(cs))
			}
		}
		blocks = append(blocks, fuzzBlock{chain, cs, name, ranges, g.recs.m[name]})

		obj := g.object(f, name)
		h, err := parseHeader(bytes.NewReader(obj), makeBuf)
		if err != nil {
			f.Fatal(err)
		}
		h.index[len(h.index)-1].length = uint32(g.s.cfg.Chain.MaxDecodeLen(g.s.cfg.MaxChunk) + 1)
		long := append(encodeHeader(nil, h), obj[h.size():]...)
		which := uint8(i)
		f.Add(which, obj)
		f.Add(which, long)
		f.Add(which, obj[:len(obj)-1])
		f.Add(which, append(slices.Clone(obj), 0))
		f.Add(which, obj[:ranges[1].Range.Off])
		for _, at := range []int64{5, 7, 9, 11, ranges[0].Range.Off - 1, ranges[1].Range.Off, ranges[1].Range.Off + ranges[1].Range.Len - 1} {
			bad := slices.Clone(obj)
			bad[at] ^= 0xff
			f.Add(which, bad)
		}
	}

	f.Fuzz(func(t *testing.T, which uint8, data []byte) {
		b := blocks[int(which)%len(blocks)]
		g := newGetRig(t, b.chain, nil)
		g.recs.m[b.name] = b.census
		g.replace(t, b.name, data)
		var rec allocRecord
		g.s.alloc = rec.alloc
		body := g.s.cfg.Chain.MaxDecodeLen(g.s.cfg.MaxChunk)
		for _, want := range [][]remote.ChunkRange{nil, b.ranges} {
			rec.sizes = nil
			r := g.get(t, b.name, want)
			for i, n := range rec.sizes {
				bound := body
				if i == 0 && want == nil {
					bound = maxHeaderLenV1
				}
				if n > bound {
					t.Fatalf("chain %q, ranged %v: allocation %d asked for %d bytes, past its bound of %d", b.chain, want != nil, i, n, bound)
				}
			}
			for _, c := range r.chunks {
				if testChunkID(c.Bytes) != c.Hash || !slices.ContainsFunc(b.cs, func(w remote.Chunk) bool { return w.Hash == c.Hash }) {
					t.Fatalf("chain %q, ranged %v: yielded a chunk that does not match its hash or the block's index", b.chain, want != nil)
				}
			}
		}
	})
}

// A ctx cancelled while the header or a body is read, the stream then ending
// early, or while a body decodes, is the ctx's error, not a malformed block,
// carries no chunk's hash, and counts as no verification failure.
func TestGetCancelledIsTheCtxs(t *testing.T) {
	prof.Watch(t, prof.Options{})

	g := newGetRig(t, nil, nil)
	cs := chunks(3, 100)
	name, ranges := g.put(t, cs)
	for _, tc := range []struct {
		what  string
		after int64 // bytes the get serves before the ctx is cancelled and the stream ends
	}{
		{"inside the header", 5},
		{"inside body 1", ranges[1].Range.Off + 10},
		{"once chunk 0 is yielded, body 1 then decoding", math.MaxInt64},
	} {
		t.Run(tc.what, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			rec := &series{}
			s, err := New(cutStore{g.st, tc.after, io.EOF, cancel}, g.s.cfg, Deps{Logger: slog.New(slog.DiscardHandler), Recorder: rec, CPU: tokens{&trace{}}})
			if err != nil {
				t.Fatal(err)
			}
			var errs []error
			var hashes [][32]byte
			for c, err := range s.Get(ctx, name, nil, g.census(name), remote.Meter{}) {
				if err != nil {
					errs, hashes = append(errs, err), append(hashes, c.Hash)
					continue
				}
				if c.Hash == cs[0].Hash {
					cancel()
				}
			}
			if len(errs) != 1 || !errors.Is(errs[0], context.Canceled) || errors.Is(errs[0], remote.ErrCorrupt) {
				t.Fatalf("Get yielded %v, want one context.Canceled and no ErrCorrupt", errs)
			}
			if hashes[0] != ([32]byte{}) {
				t.Errorf("the ctx's error carried hash %x, want none", hashes[0])
			}
			if _, f := rec.snapshot(); len(f) != 0 {
				t.Errorf("failures %q, want none", f)
			}
		})
	}
}

// New with every field set builds a codec whose Get reads back what its put
// stored, and whose Health answers the store's own probe.
func TestNewBuildsAWorkingCodec(t *testing.T) {
	prof.Watch(t, prof.Options{})

	// The rig builds through newStore, so only the New below is under test.
	r := newRig(t, nil, []uint8{1}, nil)
	g := &getRig{rig: r, recs: &records{m: map[remote.Name][]transform.Encoded{}}, pin: r.pin(t)}
	cs := chunks(2, 100)
	name, _ := g.put(t, cs)
	s, err := New(g.st, g.s.cfg, Deps{Logger: slog.New(slog.DiscardHandler), Recorder: &series{}, CPU: tokens{&trace{}}})
	if err != nil {
		t.Fatalf("New with every field set: %v, want a codec", err)
	}
	got := collect(s.Get(t.Context(), name, nil, g.census(name), remote.Meter{}))
	if len(got.errs) != 0 || len(got.chunks) != len(cs) || !bytes.Equal(got.chunks[0].Bytes, cs[0].Bytes) || !bytes.Equal(got.chunks[1].Bytes, cs[1].Bytes) {
		t.Errorf("Get through New's codec yielded %d chunks and %v, want both chunks", len(got.chunks), got.errs)
	}
	if err := s.Health(t.Context(), remote.DirGet); err != nil {
		t.Errorf("Health(DirGet) through New's codec = %v, want the in-memory store's nil", err)
	}
}

// Every chunk of a whole and of a ranged read, kept during its yield, still
// holds its own bytes once the read has yielded every later chunk, under the
// empty chain and under encryption. Catches a kept buffer the get decodes
// into again.
func TestGetKeptChunksKeepTheirBytes(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, chain := range [][]string{nil, {aesGCM}} {
		g := newGetRig(t, chain, nil)
		cs := chunks(4, 500)
		name, ranges := g.put(t, cs)
		for _, want := range [][]remote.ChunkRange{nil, ranges} {
			var kept [][]byte
			for c, err := range g.s.Get(t.Context(), name, want, g.census(name), remote.Meter{}) {
				if err != nil {
					t.Fatalf("chain %q, ranged %v: Get: %v", chain, want != nil, err)
				}
				if c.Keep == nil {
					t.Fatalf("chain %q, ranged %v: chunk %d yielded with no Keep", chain, want != nil, len(kept))
				}
				c.Keep()
				kept = append(kept, c.Bytes)
			}
			if len(kept) != len(cs) {
				t.Fatalf("chain %q, ranged %v: Get yielded %d chunks, want %d", chain, want != nil, len(kept), len(cs))
			}
			for i := range kept {
				if !bytes.Equal(kept[i], cs[i].Bytes) {
					t.Errorf("chain %q, ranged %v: kept chunk %d's bytes changed after the read went on", chain, want != nil, i)
				}
			}
		}
	}
}

// A whole-block read calls Index once, before its first chunk, with the
// ranges Put.Stored returned; a ranged read and a read of a block stored
// under another name, or of one whose index does not tile it, never call it.
// Catches an index in another order or off by the header, and one reported
// before the name or the layout is checked.
func TestGetIndexReportsTheStoredRanges(t *testing.T) {
	prof.Watch(t, prof.Options{})

	g := newGetRig(t, nil, nil)
	cs := chunks(4, 100)
	name, ranges := g.put(t, cs)

	var events []string
	var got [][]remote.ChunkRange
	m := remote.Meter{Index: func(rs []remote.ChunkRange) {
		events = append(events, "index")
		got = append(got, slices.Clone(rs))
	}}
	for _, err := range g.s.Get(t.Context(), name, nil, g.census(name), m) {
		if err != nil {
			t.Fatalf("whole-block Get: %v", err)
		}
		events = append(events, "chunk")
	}
	if len(got) != 1 || !slices.Equal(got[0], ranges) {
		t.Errorf("whole-block Get: Index called with %v, want once with Put.Stored's %v", got, ranges)
	}
	if len(events) == 0 || events[0] != "index" {
		t.Errorf("whole-block Get: events %q, want the index before the first chunk", events)
	}
	// The ranges tile the stored block from the header's end to the object's.
	if len(got) == 1 {
		obj := g.object(t, name)
		h, err := parseHeader(bytes.NewReader(obj), makeBuf)
		if err != nil {
			t.Fatalf("parseHeader of the stored block: %v", err)
		}
		at, end := int64(h.size()), int64(len(obj))
		for i, rg := range got[0] {
			if rg.Range.Off != at || rg.Hash != cs[i].Hash {
				t.Errorf("whole-block Get: Index's chunk %d is %x at %d, want %x at %d", i, rg.Hash, rg.Range.Off, cs[i].Hash, at)
			}
			at = rg.Range.Off + rg.Range.Len
		}
		if at != end {
			t.Errorf("whole-block Get: Index's ranges end at %d, the stored block at %d", at, end)
		}
	}

	got = nil
	if r := collect(g.s.Get(t.Context(), name, ranges, g.census(name), m)); len(r.errs) != 0 || len(r.chunks) != len(cs) {
		t.Fatalf("ranged Get yielded %d chunks and errors %v, want %d and none", len(r.chunks), r.errs, len(cs))
	}
	if len(got) != 0 {
		t.Errorf("ranged Get: Index called %d times, want never", len(got))
	}

	other := name
	other[31] ^= 1
	g.replace(t, other, g.object(t, name))
	g.recs.m[other] = g.recs.m[name]
	got, g.rec.failed = nil, nil
	r := collect(g.s.Get(t.Context(), other, nil, g.census(other), m))
	if len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrCorrupt) {
		t.Fatalf("Get under another name yielded errors %v, want one ErrCorrupt", r.errs)
	}
	if _, f := g.rec.snapshot(); !slices.Equal(f, []string{"name"}) {
		t.Fatalf("Get under another name: failures %q, want one name: the read must reach the name check", f)
	}
	if len(got) != 0 {
		t.Errorf("Get under another name: Index called %d times, want never", len(got))
	}

	// A block whose last body ends short has reported its index before the
	// read fails, so a fetch cut short can resume from it.
	obj := g.object(t, name)
	g.replace(t, name, obj[:len(obj)-1])
	got = nil
	r = collect(g.s.Get(t.Context(), name, nil, g.census(name), m))
	if len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrCorrupt) || len(r.chunks) != len(cs)-1 {
		t.Fatalf("Get of a block cut short yielded %d chunks and errors %v, want %d and one ErrCorrupt", len(r.chunks), r.errs, len(cs)-1)
	}
	if len(got) != 1 || !slices.Equal(got[0], ranges) {
		t.Errorf("Get of a block cut short: Index called with %v, want once with Put.Stored's %v", got, ranges)
	}

	// A block whose header passes the name check but whose index leaves a
	// gap fails the layout check, and its ranges, which do not tile it, are
	// never reported.
	h, err := parseHeader(bytes.NewReader(obj), makeBuf)
	if err != nil {
		t.Fatal(err)
	}
	h.index[1].off++
	g.replace(t, name, append(encodeHeader(nil, h), obj[h.size():]...))
	got, g.rec.failed = nil, nil
	r = collect(g.s.Get(t.Context(), name, nil, g.census(name), m))
	if len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrCorrupt) || !strings.Contains(r.errs[0].Error(), "starts at") {
		t.Fatalf("Get of an index with a gap yielded errors %v, want one ErrCorrupt from the layout check", r.errs)
	}
	if _, f := g.rec.snapshot(); !slices.Equal(f, []string{"malformed"}) {
		t.Fatalf("Get of an index with a gap: failures %q, want one malformed: the read must pass the name check", f)
	}
	if len(got) != 0 {
		t.Errorf("Get of an index with a gap: Index called with %v, want never", got)
	}
}

// The census Get is handed converts to the encodings it decodes under
// without loss: the header's own census of what recordOf gives back holds
// the entries handed in, no more and no fewer, for every census a put stores
// and for seeded censuses of up to the entries a header holds, entries of
// one transform interleaved with another's and with no material among them.
func TestTheCensusRoundTripsToItsChain(t *testing.T) {
	const (
		seeded   = 200 // seeded censuses
		versions = 2   // format versions an entry draws from
	)
	transforms := []uint16{0x0101, 0x0201, 0x0301}
	kinds := []string{"", keys.KindDataKey, "other-kind"}
	ids := []string{"key-1", "key-2"}

	g := newGetRig(t, nil, nil)
	check := func(what string, c remote.Census) {
		t.Helper()
		want := make([]censusEntry, len(c))
		for i, e := range c {
			want[i] = censusEntry{transform: e.Transform, version: e.Version, fingerprint: e.Fingerprint, kind: []byte(e.Kind), id: []byte(e.ID)}
			if e.Kind == "" {
				want[i].kind, want[i].id = nil, nil
			}
		}
		want, err := canonical(want)
		if err != nil {
			t.Fatalf("%s: canonical: %v", what, err)
		}
		got, err := g.s.censusOf(g.s.recordOf(c))
		if err != nil {
			t.Fatalf("%s: censusOf(recordOf(%+v)): %v", what, c, err)
		}
		if !slices.EqualFunc(got, want, func(a, b censusEntry) bool { return compareCensus(&a, &b) == 0 }) {
			t.Errorf("%s: censusOf(recordOf(%+v)) = %+v, want %+v", what, c, got, want)
		}
	}

	for _, chain := range [][]string{nil, {aesGCM}, {zstd, aesGCM}} {
		pg := newGetRig(t, chain, nil)
		name, _ := pg.put(t, mixed(3, 3000))
		check(fmt.Sprintf("the census a put under %q stored", chain), pg.census(name))
	}

	rng := rand.New(rand.NewPCG(1, 2))
	for i := range seeded {
		c := make(remote.Census, rng.IntN(maxCensus+1))
		for j := range c {
			e := remote.CensusEntry{Transform: transforms[rng.IntN(len(transforms))], Version: uint8(1 + rng.IntN(versions))}
			if e.Kind = kinds[rng.IntN(len(kinds))]; e.Kind != "" {
				e.ID = ids[rng.IntN(len(ids))]
				e.Fingerprint[rng.IntN(len(e.Fingerprint))] = byte(rng.Uint32())
			}
			c[j] = e
		}
		check(fmt.Sprintf("seeded census %d", i), c)
	}
}
