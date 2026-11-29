package codec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform"
)

// records is the census lookup the content wiring builds over block records,
// here over the censuses the test's own Stored calls returned: an input
// derived from the code's output. It counts its lookups.
type records struct {
	mu    sync.Mutex
	m     map[remote.Name][]transform.Encoded
	calls int
	err   error // answered instead, when set
}

func (r *records) lookup(_ context.Context, name remote.Name) ([]transform.Encoded, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if r.err != nil {
		return nil, r.err
	}
	c, ok := r.m[name]
	if !ok {
		return nil, fmt.Errorf("no block record for %x: %w", name, remote.ErrNotFound)
	}
	return c, nil
}

// getRig is a rig whose census lookup reads what its puts stored.
type getRig struct {
	*rig
	recs *records
	pin  transform.Attempt
}

func newGetRig(t *testing.T, names []string, edit func(*Config)) *getRig {
	t.Helper()
	recs := &records{m: map[remote.Name][]transform.Encoded{}}
	r := newRig(t, names, nil, func(c *Config) {
		c.Census = recs.lookup
		if edit != nil {
			edit(c)
		}
	})
	return &getRig{rig: r, recs: recs, pin: r.pin(t)}
}

// put stores cs as one block and records its census, returning its name and
// its chunks' ranges.
func (g *getRig) put(t *testing.T, cs []remote.Chunk) (remote.Name, []remote.ChunkRange) {
	t.Helper()
	name := nameOf(g.pin, cs)
	p := g.s.NewPut(name, testNonce, g.pin, seq(cs))
	if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
		t.Fatalf("Attempt: %v", err)
	}
	ranges, census := p.Stored()
	g.recs.mu.Lock()
	g.recs.m[name] = census
	g.recs.mu.Unlock()
	return name, ranges
}

// replace stores b under name in place of what is there, and records census
// for name when it has none.
func (g *getRig) replace(t *testing.T, name remote.Name, b []byte, census []transform.Encoded) {
	t.Helper()
	if err := g.mem.Put(t.Context(), name, bytes.NewReader(b), int64(len(b)), nil); err != nil {
		t.Fatal(err)
	}
	g.recs.mu.Lock()
	if _, ok := g.recs.m[name]; !ok {
		g.recs.m[name] = census
	}
	g.recs.mu.Unlock()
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

func (g *getRig) get(t *testing.T, name remote.Name, want []remote.ChunkRange) result {
	t.Helper()
	return collect(g.s.Get(t.Context(), name, want, remote.Meter{}))
}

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
		r := g.get(t, name, nil)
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
			g.replace(t, name, bad, nil)
			for _, want := range [][]remote.ChunkRange{nil, ranges} {
				r := g.get(t, name, want)
				for _, c := range r.chunks {
					if testChunkID(c.Bytes) != c.Hash {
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

// A block stored under another name fails the name check before any chunk is
// yielded, counted once as kind name and logged at Warn with the block.
func TestGetRefusesABlockUnderAnotherName(t *testing.T) {
	prof.Watch(t, prof.Options{})

	g := newGetRig(t, nil, nil)
	cs := chunks(4, 100)
	name, _ := g.put(t, cs)
	other := name
	other[31] ^= 1
	g.replace(t, other, g.object(t, name), g.recs.m[name])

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
	g.replace(t, name, bad, nil)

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
	if r := collect(s.Get(t.Context(), name, nil, remote.Meter{})); len(r.errs) != 0 || len(r.chunks) != len(cs) {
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
	g.replace(t, name, bad, nil)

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

	before := g.gets(name)
	if r := g.get(t, name, ranges[2:3]); len(r.errs) != 0 || len(r.chunks) != 1 || !bytes.Equal(r.chunks[0].Bytes, cs[2].Bytes) {
		t.Errorf("a ranged get of body 2 yielded %d chunks and %v, want chunk 2", len(r.chunks), r.errs)
	}
	if n := g.gets(name) - before; n != 1 {
		t.Errorf("a ranged get of one body made %d gets, want 1, the header unread", n)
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
	g.replace(t, name, append(encodeHeader(nil, h), obj[h.size():]...), nil)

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
	if r := g.get(t, name, long); len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrCorrupt) {
		t.Errorf("Get of a range past the bound yielded %v, want one ErrCorrupt", r.errs)
	}
	if len(rec.sizes) != 0 || g.gets(name) != before {
		t.Errorf("a range past the bound asked the allocator for %v and made %d gets, want neither", rec.sizes, g.gets(name)-before)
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
		before := g.gets(name)
		r := g.get(t, name, []remote.ChunkRange{w})
		if len(r.chunks) != 0 || len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrCorrupt) {
			t.Errorf("range %+v: Get yielded %d chunks and %v, want one ErrCorrupt", w.Range, len(r.chunks), r.errs)
		}
		if n := g.gets(name) - before; n != 1 {
			t.Errorf("range %+v: %d gets, want 1", w.Range, n)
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
}

// An absent block and a census lookup answering ErrNotFound are ErrNotFound
// unchanged; any other lookup error is returned as itself, and the lookup is
// called once per Get.
func TestGetNotFoundAndTheLookup(t *testing.T) {
	prof.Watch(t, prof.Options{})

	g := newGetRig(t, nil, nil)
	name, ranges := g.put(t, chunks(2, 100))
	absent := name
	absent[0] ^= 1
	boom := errors.New("the metadata store is down")
	for _, tc := range []struct {
		what  string
		name  remote.Name
		setup func()
		want  error
	}{
		{"no block record", absent, func() {}, remote.ErrNotFound},
		{"a record but no block", absent, func() { g.recs.m[absent] = nil }, remote.ErrNotFound},
		{"a lookup failure", name, func() { g.recs.err = boom }, boom},
	} {
		tc.setup()
		for _, want := range [][]remote.ChunkRange{nil, ranges} {
			calls := g.recs.calls
			r := g.get(t, tc.name, want)
			if len(r.errs) != 1 || !errors.Is(r.errs[0], tc.want) || len(r.chunks) != 0 {
				t.Errorf("%s, ranged %v: Get yielded %d chunks and %v, want one %v", tc.what, want != nil, len(r.chunks), r.errs, tc.want)
			}
			if n := g.recs.calls - calls; n != 1 {
				t.Errorf("%s, ranged %v: the lookup was called %d times, want 1", tc.what, want != nil, n)
			}
		}
	}
	if _, f := g.rec.snapshot(); len(f) != 0 {
		t.Errorf("failures %q, want none: an absent block is no verification failure", f)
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
	r := collect(g.s.Get(t.Context(), name, ranges[1:4], remote.Meter{Moved: func(n int64) { moved += n }}))
	if len(r.errs) != 0 || len(r.chunks) != 3 {
		t.Fatalf("Get of ranges 1 to 3 yielded %d chunks and %v", len(r.chunks), r.errs)
	}
	if n := g.gets(name) - before; n != 1 {
		t.Errorf("three adjacent ranges took %d gets, want 1", n)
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

// A header whose census drops the entry a body names, its name still
// matching, fails each body as malformed.
func TestGetChecksTheHeaderCensus(t *testing.T) {
	prof.Watch(t, prof.Options{})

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
	h.census = nil
	at := uint32(h.size())
	for i := range h.index {
		h.index[i].off = at
		at += h.index[i].length
	}
	g.replace(t, name, append(encodeHeader(nil, h), bodies...), nil)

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
}

// A transform's ErrMalformed, from a body whose envelope is flipped, is
// ErrCorrupt, and the transform's error is not reachable through it.
func TestGetTransformErrorIsCorrupt(t *testing.T) {
	prof.Watch(t, prof.Options{})

	g := newGetRig(t, nil, nil)
	name, ranges := g.put(t, chunks(2, 100))
	bad := g.object(t, name)
	bad[ranges[0].Range.Off] ^= 0xff // the envelope's version
	g.replace(t, name, bad, nil)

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
		g.replace(t, name, tc.bytes, nil)
		r := g.get(t, name, nil)
		if len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrCorrupt) {
			t.Errorf("%s: Get yielded %v, want one ErrCorrupt", tc.what, r.errs)
		}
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
