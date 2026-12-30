package offload_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/carver/assembler"
	"github.com/cubbit/dittofs/pkg/carver/carve"
	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/engine/offload"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

// The fixture's carver cuts at enginetest.Target: chunks of Min to Max bytes.
const (
	minChunk = enginetest.Target / 4
	maxChunk = 4 * enginetest.Target
	maxAge   = time.Minute // the passes' offload.max_age
	// budgetReplaced is the keys a commit spends on each ref a chunk
	// replaces, the store's Budget().Replaced: a row sizes K by it before
	// it has a store, and checks the K it gets.
	budgetReplaced = 7
	// floorSpare is the keys K's floor holds past a chunk with one replaced
	// ref, its block and its file: the store's charge for a repointed
	// chunk's old block, which a plan does not spend.
	floorSpare = 2
)

// allOfIt is a Through above every version the journal issues: the capture
// commits the files' whole existence first, so all their content may be
// offered.
var allOfIt = journal.Version{Epoch: math.MaxUint64, Counter: math.MaxUint64}

// carving is one pass over the fixture's share, as Run takes it, with every
// chunk Carve handed on recorded, and the put ports its blocks go through.
type carving struct {
	f      *enginetest.Fixture
	d      offload.Deps
	p      offload.Pass
	puts   *enginetest.Puts
	chunks []carver.ChunkInfo
}

// cutter is the carver's cut and fold, as a pass calls them.
type cutter struct{}

func (cutter) Cut(r io.Reader, base int64, s carver.Settings, buf []byte, realEnd bool, emit func(carver.Chunk, []byte) error) (int64, error) {
	return carve.Cut(r, base, s, buf, realEnd, emit)
}

func (cutter) ChunkID(s carver.Settings, p []byte) entity.ChunkHash { return carve.ChunkID(s, p) }

func (cutter) BlockName(scope entity.NamespaceID, nonce [16]byte, chain [32]byte, ids []entity.ChunkHash) entity.BlockName {
	return carve.BlockName(scope, nonce, chain, ids)
}

func (cutter) NewFold(c carver.AssemblerConfig) (offload.Fold, error) {
	f, err := assembler.New(c)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// newCarving is a pass over files at limit, each file's oldest dirty write
// now on the fixture's clock, cut at enginetest.Target under the chunk-ID key
// of the namespace's configuration, its blocks put through enginetest's put
// ports composed with o. Its capture commits each file's existence and offers
// all of its content; it registers nothing and nothing is removed.
//
// ponytail: the capture and the commit take no guard and the capture offers
// every version, as the engine's capture and guard are reachable only from
// the engine's own tests. So no
// write lands above Through: no row reaches an end at dirty bytes the offer
// left out other than the limit, nor a ref taken for carved under a write
// not yet committed. Run these over the engine's capture once the offload
// source exposes it.
func newCarving(t *testing.T, f *enginetest.Fixture, limit int64, files ...entity.FileID) *carving {
	t.Helper()
	return newCarvingWith(t, f, enginetest.PutsOptions{}, limit, files...)
}

// newCarvingWith is newCarving with its put ports composed with o.
func newCarvingWith(t *testing.T, f *enginetest.Fixture, o enginetest.PutsOptions, limit int64, files ...entity.FileID) *carving {
	t.Helper()
	c := &carving{f: f, puts: enginetest.NewPuts(t, f.FS.Store, f.Share.Namespace, o)}
	pf := make([]offload.File, len(files))
	for i, id := range files {
		pf[i] = offload.File{ID: id, Oldest: f.Clock.Now()}
	}
	c.d = offload.Deps{Offers: f.Handle(), Store: f.FS.Store.Content(), Carver: cutter{}, Clock: f.Clock, Tracer: unsampled}
	c.p = offload.Pass{
		Share: f.Share.ID, Files: pf, Limit: limit,
		Namespace: f.Share.Namespace, MaxAge: maxAge, BlockTarget: carver.MinBlockTarget,
		Stats: offload.NewStats(), Failures: offload.NewFailures(),
		Capture: func(ctx context.Context, ids []entity.FileID) ([]journal.Capture, func(), error) {
			var out []journal.Capture
			for _, id := range ids {
				if err := f.E.CommitExistence(ctx, f.Share.ID, id); err != nil {
					return nil, nil, err
				}
				out = append(out, journal.Capture{ID: journal.NewFileID(id), Through: allOfIt})
			}
			return out, func() {}, nil
		},
		Guard:    func(context.Context, []entity.FileID) (func(), error) { return func() {}, nil },
		Register: func([]journal.Offer) func() { return func() {} },
		Removed:  func() bool { return false },
	}
	c.puts.Fill(&c.d, &c.p)
	offload.OnCarved(&c.p, func(ci carver.ChunkInfo) error {
		c.chunks = append(c.chunks, ci)
		return nil
	})
	return c
}

// run runs the pass, failing the test unless every file ends with no error:
// Done once all it was offered committed, Retry with what a limit held.
func (c *carving) run(t *testing.T) {
	t.Helper()
	rs := offload.Run(t.Context(), c.d, c.p)
	if len(rs) != len(c.p.Files) {
		t.Fatalf("%d results, want one per file, %d", len(rs), len(c.p.Files))
	}
	for i, r := range rs {
		if r.Outcome == workqueue.Throttled || r.Err != nil {
			t.Fatalf("file %d: %v, %v; want Done or Retry with no error", i, r.Outcome, r.Err)
		}
	}
}

// carver is the pass's carver_ series of the share's namespace.
func (c *carving) carver() offload.CarverStats { return c.p.Stats.Carver()[c.f.Share.Namespace] }

// write writes p to file id at off through the engine.
func write(t *testing.T, f *enginetest.Fixture, id entity.FileID, off int64, p []byte) {
	t.Helper()
	if _, err := f.E.Write(t.Context(), f.Share.ID, id, off, p, engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatalf("write [%d, %d): %v", off, off+int64(len(p)), err)
	}
}

// random is n bytes from a source seeded with seed.
func random(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, seed))
	p := make([]byte, n)
	for i := range p {
		p[i] = byte(r.Uint32())
	}
	return p
}

// extents is each chunk's file extent.
func extents(chunks []carver.ChunkInfo) []entity.Extent {
	out := make([]entity.Extent, len(chunks))
	for i, c := range chunks {
		out[i] = entity.Extent{Offset: c.Offset, Length: int64(c.Length)}
	}
	return out
}

// tile checks that chunks, in order, tile [off, end) exactly, each holding
// the bytes of content there under set, content's first byte at offset 0.
func tile(t *testing.T, chunks []carver.ChunkInfo, set carver.Settings, content []byte, off, end int64) {
	t.Helper()
	at := off
	for _, c := range chunks {
		if c.Offset != at {
			t.Fatalf("chunk at %d, want one at %d: chunks %v tile [%d, %d) with no gap or overlap", c.Offset, at, extents(chunks), off, end)
		}
		at += int64(c.Length)
		if at > end {
			t.Fatalf("chunk [%d, %d) passes %d", c.Offset, at, end)
		}
		if want := carve.ChunkID(set, content[c.Offset:at]); c.Hash != want {
			t.Errorf("chunk [%d, %d) hash %x, want the ID of its bytes under the pass's settings %x", c.Offset, at, c.Hash, want)
		}
	}
	if at != end {
		t.Errorf("chunks %v end at %d, want %d", extents(chunks), at, end)
	}
}

// in is the chunks inside [off, end).
func in(chunks []carver.ChunkInfo, off, end int64) []carver.ChunkInfo {
	return slices.DeleteFunc(slices.Clone(chunks), func(c carver.ChunkInfo) bool {
		return c.Offset < off || c.Offset+int64(c.Length) > end
	})
}

// RFC 8 §6.7, RFC 2 §2.1, §2.3: each maximal dirty stretch is its own Cut,
// and a hole ends it for good: a file of four stretches between three holes
// is cut in four calls, no chunk crosses a hole, and each stretch is tiled to
// its end. Each chunk's ID is its bytes' under the settings the pass carried,
// its age is its file's oldest dirty write, and the carver_ series count the
// chunks Cut handed back. Joining the stretches would cut a chunk across a
// hole.
func TestCarveCutsEachStretchAloneUpToItsHole(t *testing.T) {
	f := enginetest.New(t)
	_, id := f.File("a")
	// The last stretch is zeros, which hold no boundary, so Cut cuts it at
	// Max twice and its 3 bytes left at the file's end.
	const zeros, size = 6 << 20, 6<<20 + 2*maxChunk + 3
	content := random(1, size)
	clear(content[zeros:])
	stretches := []entity.Extent{entity.ExtentOf(0, 1<<20+5), entity.ExtentOf(2<<20, 3<<20+77), entity.ExtentOf(4<<20, 5<<20), entity.ExtentOf(zeros, size)}
	// The first stretch in two writes: touching extents of two versions
	// are one stretch.
	const seam = 512<<10 + 3
	write(t, f, id, 0, content[:seam])
	for i, s := range stretches {
		if i == 0 {
			s = entity.ExtentOf(seam, s.End())
		}
		write(t, f, id, s.Offset, content[s.Offset:s.End()])
	}
	for _, h := range []entity.Extent{entity.ExtentOf(1<<20+5, 2<<20), entity.ExtentOf(3<<20+77, 4<<20), entity.ExtentOf(5<<20, zeros)} {
		clear(content[h.Offset:h.End()])
	}
	c := newCarving(t, f, 0, id)
	// Aged, so the file's end is settled and the last stretch is cut to it.
	f.Clock.Advance(maxAge)
	c.run(t)

	for _, s := range stretches {
		tile(t, in(c.chunks, s.Offset, s.End()), c.p.Settings, content, s.Offset, s.End())
	}
	if n := len(in(c.chunks, 0, size)); n != len(c.chunks) {
		t.Errorf("%d of %d chunks lie inside one stretch, want all: %v", n, len(c.chunks), extents(c.chunks))
	}
	var want offload.CarverStats
	want.Stretches = int64(len(stretches))
	for _, ci := range c.chunks {
		n := int(ci.Length)
		want.Chunks++
		want.Bytes += int64(n)
		want.MaxChunks += count(n == maxChunk)
		want.ShortChunks += count(n < minChunk)
		want.UpToMin += count(n <= minChunk)
		want.UpToTarget += count(n <= enginetest.Target)
	}
	if got := c.carver(); got != want {
		t.Errorf("carver_ series %+v, want %+v, from the chunks Cut handed back", got, want)
	}
	if want.ShortChunks == 0 || want.UpToTarget == 0 || want.MaxChunks != 2 {
		t.Errorf("chunks %v: %d short, %d up to Target, %d of Max, want some short and up to Target and 2 of Max, or the series' buckets go unchecked",
			extents(c.chunks), want.ShortChunks, want.UpToTarget, want.MaxChunks)
	}
	oldest := c.p.Files[0].Oldest
	if oldest.Equal(f.Clock.Now()) {
		t.Fatalf("the file's oldest write %v is the pass's now: an age read from the clock would go unseen", oldest)
	}
	for _, ci := range c.chunks {
		if z := ci.Offset >= zeros; ci.File != id || ci.Zero != z || !ci.Oldest.Equal(oldest) {
			t.Errorf("chunk [%d, +%d): file %v, zero %v, oldest %v; want file %v, zero %v, oldest %v",
				ci.Offset, ci.Length, ci.File, ci.Zero, ci.Oldest, id, z, oldest)
		}
	}
}

func count(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// last is the end of the last chunk, 0 with none.
func last(chunks []carver.ChunkInfo) int64 {
	if len(chunks) == 0 {
		return 0
	}
	c := chunks[len(chunks)-1]
	return c.Offset + int64(c.Length)
}

// offloadAndRef marks [off, end) of file id offloaded in the journal and
// commits a zero ref over it, as an offload commit would have: the journal's
// bit and the store's ref agree, so the bytes are an offloaded neighbour.
func offloadAndRef(t *testing.T, f *enginetest.Fixture, id entity.FileID, off, end int64) {
	t.Helper()
	markOffloaded(t, f, id, off, end)
	zeroRefs(t, f, id, entity.ExtentOf(off, end))
}

// markOffloaded marks [off, end) of file id offloaded in the journal, its
// existence committed first; the test commits the refs over it.
func markOffloaded(t *testing.T, f *enginetest.Fixture, id entity.FileID, off, end int64) {
	t.Helper()
	if err := f.E.CommitExistence(t.Context(), f.Share.ID, id); err != nil {
		t.Fatalf("commit existence: %v", err)
	}
	jid := journal.NewFileID(id)
	err := f.Handle().OffloadMany(t.Context(), []journal.Capture{{ID: jid, Through: allOfIt}}, 0, 0,
		func(_ context.Context, _ []journal.Offer, report func(journal.FileID, []journal.Extent) error) error {
			return report(jid, []journal.Extent{{Off: off, Len: end - off}})
		})
	if err != nil {
		t.Fatalf("mark [%d, %d) offloaded: %v", off, end, err)
	}
}

// zeroRecords commits each ref as a zero ref record of its own, at version
// 1, in one commit: refs whose skips run on adjoin as a clone's records do.
func zeroRecords(t *testing.T, f *enginetest.Fixture, id entity.FileID, refs ...entity.ChunkRef) {
	t.Helper()
	for i := range refs {
		refs[i].Oldest, refs[i].Newest = entity.VersionOf(1), entity.VersionOf(1)
	}
	res, err := f.FS.Store.Content().Commit(t.Context(), metadata.BlockCommit{Namespace: f.Share.Namespace,
		Files: []metadata.FileCommit{{Share: f.Share.ID, File: id, Refs: refs}}})
	if err != nil || len(res.Files[id]) == 0 {
		t.Fatalf("commit %d zero records: %v, applied %v", len(refs), err, res.Files[id])
	}
}

// zeroRefs commits a zero ref over each extent of file id, in as many
// zero-ref commits as K needs, each at version 1, older than any write.
func zeroRefs(t *testing.T, f *enginetest.Fixture, id entity.FileID, es ...entity.Extent) {
	t.Helper()
	zeroRefsAt(t, f, id, entity.VersionOf(1), es...)
}

// zeroRefsAt is zeroRefs with the refs at version v.
func zeroRefsAt(t *testing.T, f *enginetest.Fixture, id entity.FileID, v entity.JournalVersion, es ...entity.Extent) {
	t.Helper()
	b := f.FS.Store.Content().Budget()
	per := (b.K - b.File) / b.NewRef
	for len(es) > 0 {
		n := min(per, len(es))
		refs := make([]entity.ChunkRef, n)
		for i, e := range es[:n] {
			refs[i] = entity.ChunkRef{Offset: e.Offset, Length: e.Length, Oldest: v, Newest: v}
		}
		res, err := f.FS.Store.Content().Commit(t.Context(), metadata.BlockCommit{Namespace: f.Share.Namespace,
			Files: []metadata.FileCommit{{Share: f.Share.ID, File: id, Refs: refs}}})
		if err != nil || len(res.Files[id]) == 0 {
			t.Fatalf("commit %d zero refs from %d: %v, applied %v", n, es[0].Offset, err, res.Files[id])
		}
		es = es[n:]
	}
}

// RFC 8 §6.7, RFC 2 §2.4: a stretch's end is real at a hole, at the file's
// settled end and at an offloaded neighbour, so Cut cuts its tail; it is
// artificial at the file's end before the tail's oldest byte reaches the
// maximum age and where the offer's limit cut it, so the tail is held, until
// the age forces it. Each row's end is read from where the chunks Cut
// emitted stop. An end passed the wrong way cuts a held tail or holds a cut
// one.
func TestCarveEndsAStretchAsItsEndSays(t *testing.T) {
	const s = 3 * maxChunk / 2 // where each row's stretch ends: past Max, so a held tail leaves chunks before it
	for _, c := range []struct {
		name  string
		size  int64 // bytes written from 0
		limit int64
		aged  time.Duration // how long the clock runs before the pass
		setup func(t *testing.T, f *enginetest.Fixture, id entity.FileID)
		real  bool
	}{
		{name: "hole", size: 2 * s, real: true, setup: func(t *testing.T, f *enginetest.Fixture, id entity.FileID) {
			if err := f.E.Deallocate(t.Context(), f.Share.ID, id, s, s); err != nil {
				t.Fatalf("deallocate: %v", err)
			}
		}},
		{name: "unsettled end", size: s},
		{name: "end just short of the age", size: s, aged: maxAge - time.Nanosecond},
		{name: "settled end", size: s, aged: maxAge, real: true},
		{name: "offloaded neighbour", size: 2 * s, real: true, setup: func(t *testing.T, f *enginetest.Fixture, id entity.FileID) {
			offloadAndRef(t, f, id, s, 2*s)
		}},
		{name: "limit", size: 2 * s, limit: s},
		{name: "limit, aged", size: 2 * s, limit: s, aged: maxAge, real: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := enginetest.New(t)
			_, id := f.File("a")
			content := random(2, int(c.size))
			write(t, f, id, 0, content)
			if c.setup != nil {
				c.setup(t, f, id)
			}
			p := newCarving(t, f, c.limit, id)
			f.Clock.Advance(c.aged)
			p.run(t)

			chunks := in(p.chunks, 0, s)
			if len(chunks) != len(p.chunks) {
				t.Errorf("chunks %v, want none past the stretch's end %d", extents(p.chunks), s)
			}
			if got := last(chunks) == s; got != c.real {
				t.Errorf("chunks end at %d, stretch at %d: cut to the end %v, want %v", last(chunks), s, got, c.real)
			}
			if !c.real && (last(chunks) == 0 || s-last(chunks) >= maxChunk) {
				t.Errorf("held tail [%d, %d), want under Max %d bytes held after a chunk", last(chunks), s, maxChunk)
			}
			tile(t, chunks, p.p.Settings, content, 0, last(chunks))
			if held := p.carver().HeldBytes; held != s-last(chunks) {
				t.Errorf("carver_held_bytes_total %d, want the tail's %d", held, s-last(chunks))
			}
		})
	}
}

// RFC 8 §6.7, RFC 2 §2.4: an offer cut by the limit holds its tail,
// cuts as one pass over the whole file would up to it, and counts the bytes it
// cut and the tail it held; it reports a prefix of its chunks, at least its
// first block's, never the tail,
// which stays Dirty, so the file is Retry. Once the file ages, the next pass
// starts at the first byte left Dirty, one of the whole file's chunk
// boundaries, and cuts as one pass over the whole file would from there. A
// tail cut at the limit before then would start the next pass off every
// content boundary; one reported would never be offered again.
func TestCarveHoldsATailAtTheLimitUntilItAges(t *testing.T) {
	const size, limit = 3 << 20, 2 << 20
	content := random(3, size)
	// One pass over the whole aged file, on a fixture of its own.
	var full *carving
	if !t.Run("whole", func(t *testing.T) {
		wf := enginetest.New(t)
		_, wid := wf.File("a")
		write(t, wf, wid, 0, content)
		full = newCarving(t, wf, 0, wid)
		wf.Clock.Advance(maxAge)
		full.run(t)
	}) {
		t.FailNow()
	}

	f := enginetest.New(t)
	_, id := f.File("a")
	write(t, f, id, 0, content)
	cut := newCarving(t, f, limit, id)
	rs := offload.Run(t.Context(), cut.d, cut.p)
	if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || rs[0].Err != nil {
		t.Fatalf("results %v, want the file Retry with no error: its tail at the limit is unreported", rs)
	}
	held := last(cut.chunks)
	if held >= limit || limit-held >= maxChunk {
		t.Fatalf("chunks under the limit end at %d, want a tail of under Max %d bytes held before %d", held, maxChunk, limit)
	}
	if len(cut.chunks) > len(full.chunks) {
		t.Fatalf("%d chunks under the limit, want no more than one pass over the whole file's %d", len(cut.chunks), len(full.chunks))
	}
	if !slices.Equal(cuts(cut.chunks), cuts(full.chunks[:len(cut.chunks)])) {
		t.Errorf("chunks under the limit %v, want the first %d of one pass over the whole file %v", extents(cut.chunks), len(cut.chunks), extents(full.chunks))
	}
	if st := cut.carver(); st.Bytes != held || st.HeldBytes != limit-held || st.Chunks != int64(len(cut.chunks)) {
		t.Errorf("carver_ bytes %d, held %d, chunks %d; want %d offered less the tail, the tail %d, %d",
			st.Bytes, st.HeldBytes, st.Chunks, held, limit-held, len(cut.chunks))
	}
	got := f.Offloaded(id)
	if len(got) != 1 || got[0].Offset != 0 {
		t.Fatalf("Offloaded after the pass = %v, want a prefix of the file", got)
	}
	from := got[0].End() // the first byte the pass left Dirty
	if from > held {
		t.Fatalf("offloaded up to %d, want nothing past the held tail at %d", from, held)
	}
	k := slices.IndexFunc(full.chunks, func(c carver.ChunkInfo) bool { return c.Offset == from })
	if k < 0 {
		t.Fatalf("offloaded up to %d, want one of the whole file's chunk boundaries %v", from, extents(full.chunks))
	}

	// The aged pass adds to the same binding's series.
	next := newCarving(t, f, 0, id)
	next.p.Stats = cut.p.Stats
	f.Clock.Advance(maxAge)
	next.run(t)
	if !slices.Equal(cuts(next.chunks), cuts(full.chunks[k:])) {
		t.Errorf("chunks of the aged pass %v, want one pass over the whole file's from %d, %v", extents(next.chunks), from, extents(full.chunks[k:]))
	}
	if got := f.Offloaded(id); !slices.Equal(got, whole(size)) {
		t.Errorf("Offloaded after the aged pass = %v, want the whole file", got)
	}
	if st := next.carver(); st.HeldBytes != limit-held || st.Bytes != held+size-from {
		t.Errorf("after the aged pass: carver_ bytes %d, held %d; want both passes' sums, %d and %d", st.Bytes, st.HeldBytes, held+size-from, limit-held)
	}
}

// cuts is each chunk's offset, length and ID, whichever file it is of.
func cuts(chunks []carver.ChunkInfo) []carver.Chunk {
	out := make([]carver.Chunk, len(chunks))
	for i, c := range chunks {
		out[i] = c.Chunk
	}
	return out
}

// RFC 8 §6.7, RFC 2 §5.2's P2: over refs dense enough that one chunk's commit
// replacing them would pass K, the run ends, as real, where a chunk could
// take one ref more than K holds, and the rest is cut as runs of their own:
// 10⁴ 1-byte refs an overwrite hides, with K at the floor, so one chunk may
// replace one ref. The first run ends one byte into them, every later run
// starts under a ref and ends one byte past its start, and no chunk's keys,
// with a block's and a file's, pass K. A run that ignored the refs would cut
// chunks replacing thousands of refs; one ended before its first byte would
// never end.
func TestCarveEndsARunBeforeRefsThatWouldPassK(t *testing.T) {
	// Each of the 10⁴ runs commits a block of its own, which the store's
	// memtables and the journal's reclaim index still hold when the check runs.
	f := enginetest.NewWithSmallBatches(t, enginetest.FloorEntries, enginetest.WithHeapSlack(64<<20))
	_, id := f.File("a")
	const at, refs, tail = 1<<20 + 3, 10_000, 512 << 10
	const size = at + refs + tail
	write(t, f, id, 0, random(4, size))
	if err := f.E.CommitExistence(t.Context(), f.Share.ID, id); err != nil {
		t.Fatalf("commit existence: %v", err)
	}
	ones := make([]entity.Extent, refs)
	for i := range ones {
		ones[i] = entity.ExtentOf(at+int64(i), at+int64(i)+1)
	}
	zeroRefs(t, f, id, ones...)
	// A newer write over the refs hides them under an overwrite record.
	content := random(5, size)
	write(t, f, id, 0, content)

	p := newCarving(t, f, 0, id)
	b := p.d.Store.Budget()
	if most := (b.K - b.NewRef - b.Block - b.File) / b.Replaced; most != 1 {
		t.Fatalf("K %d at the floor lets a chunk replace %d refs, want 1", b.K, most)
	}
	f.Clock.Advance(maxAge)
	p.run(t)

	tile(t, p.chunks, p.p.Settings, content, 0, size)
	cut := map[entity.Extent]bool{}
	for _, c := range p.chunks {
		cut[entity.Extent{Offset: c.Offset, Length: int64(c.Length)}] = true
		// The refs under the chunk, each one byte of [at, at+refs).
		under := max(0, min(c.Offset+int64(c.Length), at+refs)-max(c.Offset, at))
		if want := b.NewRef + int(under)*b.Replaced; c.Keys != want {
			t.Errorf("chunk [%d, +%d) Keys %d, want %d for the %d refs under it", c.Offset, c.Length, c.Keys, want, under)
		}
		if keys := c.Keys + b.Block + b.File; keys > b.K {
			t.Errorf("chunk [%d, +%d) commits %d keys, want at most K %d", c.Offset, c.Length, keys, b.K)
		}
	}
	if got := last(in(p.chunks, 0, at+1)); got != at+1 {
		t.Errorf("the first run ends at %d, want %d, one byte into the refs", got, at+1)
	}
	for i := int64(1); i < refs-1; i++ {
		if !cut[entity.ExtentOf(at+i, at+i+1)] {
			t.Fatalf("no chunk [%d, %d): a run starting under ref %d ends one byte past its start", at+i, at+i+1, i)
		}
	}
	if got := p.carver().Stretches; got != refs {
		t.Errorf("carver_stretches_total %d, want %d runs", got, refs)
	}
}

// RFC 8 §6.7, RFC 2 §5.2's P2: a key-budget end falls only where a window of
// Max bytes would hold one ref more than a chunk may replace. At K's floor,
// refs farther apart than Max end no run; with K room for two refs a chunk,
// three adjacent refs end the first run two bytes into them. Two refs whose
// bytes from one's last to the other's first are exactly Max end a run at
// the second; one byte more ends none. A budget end at every ref, one
// counting a ref fewer or more than K holds, or one off by a byte at Max,
// fails a row.
func TestCarveEndsARunOnlyWhereAWindowPassesK(t *testing.T) {
	const at = 1<<20 + 3 // where the refs start
	for _, c := range []struct {
		name    string
		entries int     // the store's transaction entry limit
		most    int     // the refs one chunk may replace under it
		refs    []int64 // each a 1-byte ref, from at
		runs    int64   // the Cut calls the pass makes
		end     int64   // where the first run ends, 0 for anywhere
	}{
		{"refs farther apart than Max", enginetest.FloorEntries, 1, []int64{0, 2 * maxChunk, 4 * maxChunk}, 1, 0},
		{"two refs spanning Max", enginetest.FloorEntries, 1, []int64{0, maxChunk - 1}, 2, at + maxChunk - 1},
		{"two refs spanning one byte past Max", enginetest.FloorEntries, 1, []int64{0, maxChunk}, 1, 0},
		{"three adjacent refs, two a chunk", enginetest.FloorEntries + budgetReplaced - floorSpare, 2, []int64{0, 1, 2}, 2, at + 2},
		{"three adjacent refs, one key short of two a chunk", enginetest.FloorEntries + budgetReplaced - floorSpare - 1, 1, []int64{0, 1, 2}, 3, at + 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			size := at + c.refs[len(c.refs)-1] + maxChunk
			content := random(5, int(size))
			// A fixture each for the young pass and the aged one, as the
			// young pass commits the runs it ends at the key budget.
			setup := func(t *testing.T) (*enginetest.Fixture, entity.FileID) {
				f := enginetest.NewWithSmallBatches(t, c.entries)
				_, id := f.File("a")
				write(t, f, id, 0, random(4, int(size)))
				if err := f.E.CommitExistence(t.Context(), f.Share.ID, id); err != nil {
					t.Fatalf("commit existence: %v", err)
				}
				ones := make([]entity.Extent, len(c.refs))
				for i, r := range c.refs {
					ones[i] = entity.ExtentOf(at+r, at+r+1)
				}
				zeroRefs(t, f, id, ones...)
				write(t, f, id, 0, content)
				return f, id
			}

			// A budget end is real before the file ages too.
			t.Run("young", func(t *testing.T) {
				f, id := setup(t)
				p := newCarving(t, f, 0, id)
				b := p.d.Store.Budget()
				if most := (b.K - b.NewRef - b.Block - b.File) / b.Replaced; most != c.most {
					t.Fatalf("K %d lets a chunk replace %d refs, want %d", b.K, most, c.most)
				}
				p.run(t)
				if got := last(in(p.chunks, 0, c.end)); c.end != 0 && got != c.end {
					t.Errorf("before the file ages the first run ends at %d, want %d", got, c.end)
				}
			})
			t.Run("aged", func(t *testing.T) {
				f, id := setup(t)
				p := newCarving(t, f, 0, id)
				b := p.d.Store.Budget()
				f.Clock.Advance(maxAge)
				p.run(t)

				tile(t, p.chunks, p.p.Settings, content, 0, size)
				if got := p.carver().Stretches; got != c.runs {
					t.Errorf("%d Cut calls, want %d", got, c.runs)
				}
				if got := last(in(p.chunks, 0, c.end)); c.end != 0 && got != c.end {
					t.Errorf("the first run ends at %d, want %d", got, c.end)
				}
				for _, ch := range p.chunks {
					if keys := ch.Keys + b.Block + b.File; keys > b.K {
						t.Errorf("chunk [%d, +%d) commits %d keys, want at most K %d", ch.Offset, ch.Length, keys, b.K)
					}
				}
			})
		})
	}
}

// RFC 2 §2.2, §5.1: a chunk's all-zero flag comes from its bytes: a chunk of
// zeros but its last byte is not zero, and one of zeros alone is. A flag
// read from anything but the last byte, or from the length, gets one wrong.
func TestCarveSetsZeroFromTheBytes(t *testing.T) {
	f := enginetest.New(t)
	_, nearly := f.File("nearly")
	_, zeros := f.File("zeros")
	const size = 2 * minChunk // under Max: one chunk each
	p := make([]byte, size)
	write(t, f, zeros, 0, p)
	p[size-1] = 1
	write(t, f, nearly, 0, p)
	c := newCarving(t, f, 0, nearly, zeros)
	f.Clock.Advance(maxAge)
	c.run(t)

	if len(c.chunks) != 2 {
		t.Fatalf("chunks %v, want one per file", extents(c.chunks))
	}
	for i, want := range []struct {
		file entity.FileID
		zero bool
	}{{nearly, false}, {zeros, true}} {
		if got := c.chunks[i]; got.File != want.file || got.Zero != want.zero || got.Length != size {
			t.Errorf("chunk %d: file %v, zero %v, length %d; want file %v, zero %v, length %d", i, got.File, got.Zero, got.Length, want.file, want.zero, size)
		}
	}
}

var errFault = errors.New("fault: the store fails")

// RFC 8 §6.3 (Carve): a covering lookup that fails ends the pass with its
// error, each file Retry, and nothing is carved or reported; a chunk that
// cannot be handed on ends it the same way, counted as an emit error. A
// carve that went on past either would hand on chunks the pass cannot plan.
func TestCarveEndsThePassOnAFailure(t *testing.T) {
	f := enginetest.New(t)
	_, id := f.File("a")
	write(t, f, id, 0, random(6, 2<<20))

	c := newCarving(t, f, 0, id)
	c.p.Register = func([]journal.Offer) func() {
		// After the capture, which reads the store too.
		schedule, err := sim.NewSchedule(1, f.Clock, sim.Rule{Op: kvtest.OpView, Key: "*", Action: sim.FaultAction{Err: errFault}})
		if err != nil {
			t.Fatalf("fault schedule: %v", err)
		}
		f.FaultStore(schedule)
		return func() {}
	}
	rs := offload.Run(t.Context(), c.d, c.p)
	f.Heal()
	if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, errFault) {
		t.Errorf("a pass whose lookup failed: %+v, want Retry with %v", rs, errFault)
	}
	if len(c.chunks) != 0 {
		t.Errorf("a pass whose lookup failed carved %v, want nothing", extents(c.chunks))
	}
	if st := c.carver(); st != (offload.CarverStats{}) {
		t.Errorf("a pass whose lookup failed: carver_ series %+v, want none: no Cut ran", st)
	}

	errEmit := errors.New("emit fails")
	c = newCarving(t, f, 0, id)
	offload.OnCarved(&c.p, func(carver.ChunkInfo) error { return errEmit })
	rs = offload.Run(t.Context(), c.d, c.p)
	if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, errEmit) {
		t.Errorf("a pass whose emit failed: %+v, want Retry with %v", rs, errEmit)
	}
	if st := c.carver(); st.EmitErrors != 1 || st.ReaderErrors != 0 || st.Chunks != 0 || st.Stretches != 1 {
		t.Errorf("a pass whose emit failed: carver_ errors emit %d reader %d, chunks %d, stretches %d; want 1, 0, 0, 1",
			st.EmitErrors, st.ReaderErrors, st.Chunks, st.Stretches)
	}

	ctx, cancel := context.WithCancel(t.Context())
	c = newCarving(t, f, 0, id)
	offload.OnCarved(&c.p, func(carver.ChunkInfo) error { cancel(); return nil })
	rs = offload.Run(ctx, c.d, c.p)
	if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, context.Canceled) {
		t.Errorf("a pass cancelled while it carves: %+v, want Retry with %v", rs, context.Canceled)
	}
	if st := c.carver(); st.ReaderErrors != 1 || st.EmitErrors != 0 || st.Chunks != 1 {
		t.Errorf("a pass cancelled while it carves: carver_ errors reader %d emit %d, chunks %d; want 1, 0, 1", st.ReaderErrors, st.EmitErrors, st.Chunks)
	}
	// Nothing reports until the pass commits, so this holds whatever Carve
	// does; it guards the failed pass once Assemble and Commit report.
	if got := f.Offloaded(id); got != nil {
		t.Errorf("Offloaded after the failed passes = %v, want nothing reported", got)
	}
}

// RFC 8 §6.7, RFC 1 §3.3: a run that partly replaces a ref is widened over
// the offloaded neighbours the offer carries, to re-tile the ref whole, and
// reads them through the offer, frozen, even once they are released
// meanwhile. It is not widened with no ref it partly replaces, nor over
// neighbours that do not hold the rest of the ref, and two stretches under
// one ref never both take the neighbour between them. A run widened up to
// the file's next stretch ends real there, so its tail is cut before the
// file ages. Each row's chunks tile exactly its want ranges, so widening
// always, never, past what re-tiles the ref, or twice over one neighbour, or
// holding a tail at the next stretch, fails a row. At K's floor a chunk may
// replace one ref piece, and the rest of a ref beside the part the stretch
// replaces is a piece of its own, so the run is not widened: widened, it
// would end inside the neighbours, in a second Cut, and fail its row.
func TestCarveWidensOnlyToRetileARef(t *testing.T) {
	const s = maxChunk // the unit each row's extents are counted in
	x := func(off, end int64) entity.Extent { return entity.ExtentOf(off*s, end*s) }
	for _, c := range []struct {
		name  string
		refs  []entity.Extent // offloaded, each under one ref
		dirty []entity.Extent // written after
		want  []entity.Extent // the ranges the chunks tile, in order
		fresh bool            // the pass runs before the file ages: the last stretch's tail is held, unchecked
		floor bool            // K at its floor
	}{
		{"a ref partly replaced", []entity.Extent{x(0, 3)}, []entity.Extent{x(1, 2)}, []entity.Extent{x(0, 3)}, false, false},
		{"no ref", []entity.Extent{x(0, 1), x(2, 3)}, []entity.Extent{x(1, 2)}, []entity.Extent{x(1, 2)}, false, false},
		{"a ref going on past the neighbours", []entity.Extent{x(0, 4)}, []entity.Extent{x(1, 2)}, []entity.Extent{x(0, 2)}, false, false},
		{"two stretches under one ref", []entity.Extent{x(0, 5)}, []entity.Extent{x(1, 2), x(3, 4)}, []entity.Extent{x(0, 2), x(3, 5)}, false, false},
		{"a ref going on past the neighbours before it", []entity.Extent{x(0, 4)}, []entity.Extent{x(2, 3)}, []entity.Extent{x(2, 4)}, false, false},
		{"a whole ref between two more", []entity.Extent{x(0, 1), x(1, 2), x(2, 3)}, []entity.Extent{x(1, 2)}, []entity.Extent{x(1, 2)}, false, false},
		{"a ref ending at the next stretch", []entity.Extent{x(0, 2)}, []entity.Extent{x(0, 1), x(2, 3)}, []entity.Extent{x(0, 2)}, true, false},
		{"a ref partly replaced, K at its floor", []entity.Extent{x(0, 3)}, []entity.Extent{x(1, 2)}, []entity.Extent{x(1, 2)}, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var f *enginetest.Fixture
			if c.floor {
				f = enginetest.NewWithSmallBatches(t, enginetest.FloorEntries)
			} else {
				f = enginetest.New(t)
			}
			_, id := f.File("a")
			size := max(c.refs[len(c.refs)-1].End(), c.dirty[len(c.dirty)-1].End())
			content := random(7, int(size))
			// Half a unit a write, so each neighbour is several held extents.
			for off := int64(0); off < size; off += s / 2 {
				write(t, f, id, off, content[off:off+s/2])
			}
			for _, r := range c.refs {
				offloadAndRef(t, f, id, r.Offset, r.End())
			}
			for i, d := range c.dirty {
				fresh := random(8+uint64(i), int(d.Length))
				write(t, f, id, d.Offset, fresh)
				copy(content[d.Offset:], fresh)
			}

			p := newCarving(t, f, 0, id)
			p.p.Widen = s
			p.p.Register = func(offers []journal.Offer) func() {
				if len(offers) != 1 || len(offers[0].Neighbours) == 0 {
					t.Errorf("offers %+v, want the file's with its neighbours", offers)
				}
				if f.Offloaded(id) == nil {
					t.Error("no offloaded neighbour to release during the offer")
				}
				if err := f.Evict(id); err != nil {
					t.Errorf("release the neighbours during the offer: %v", err)
				}
				if got := f.Offloaded(id); got != nil {
					t.Errorf("Offloaded after the release = %v, want the neighbours released", got)
				}
				return func() {}
			}
			if !c.fresh {
				f.Clock.Advance(maxAge)
			}
			p.run(t)
			n := 0
			for _, w := range c.want {
				got := in(p.chunks, w.Offset, w.End())
				n += len(got)
				tile(t, got, p.p.Settings, content, w.Offset, w.End())
			}
			if c.fresh {
				n += len(in(p.chunks, c.dirty[len(c.dirty)-1].Offset, size))
			}
			// No row's refs pass K, so each stretch is one Cut.
			if got := p.carver().Stretches; got != int64(len(c.dirty)) {
				t.Errorf("%d Cut calls, want one per stretch, %d: a key-budget end where no chunk passes K", got, len(c.dirty))
			}
			if n != len(p.chunks) {
				t.Errorf("chunks %v, want them only in %v", extents(p.chunks), c.want)
			}
		})
	}
}

// RFC 8 §6.7, RFC 6 §8.1: each stored record a chunk's commit cuts costs
// Replaced, records of one chunk that adjoin, as a clone leaves them,
// included. Three such records, with a stretch over the second's end and
// the whole third: the run does not widen over the first two, which a
// widened run would count as one ref, and each chunk's Keys counts every
// record it overlaps, a chunk across the seam of the last two counting both.
// Spans or hidden refs that joined adjoining records undercount a chunk.
// The run not widening to the second record's start pins the decision on
// adjoins at run: once spans name their records, it widens to [s, 3s).
func TestCarveCountsEachRecordOfAChunk(t *testing.T) {
	const s = maxChunk // one record's length
	// split: a second write of the same bytes over the third record alone, so the
	// two records meet where two overwrite records do.
	for _, split := range []bool{false, true} {
		t.Run(fmt.Sprintf("split %t", split), func(t *testing.T) {
			f := enginetest.New(t)
			_, id := f.File("a")
			content := random(9, 3*s)
			write(t, f, id, 0, content)
			markOffloaded(t, f, id, 0, 3*s)
			recs := []entity.ChunkRef{{Offset: 0, Length: s}, {Offset: s, Length: s, Skip: s}, {Offset: 2 * s, Length: s, Skip: 2 * s}}
			zeroRecords(t, f, id, recs...)
			fresh := random(10, 3*s/2)
			write(t, f, id, 3*s/2, fresh)
			if split {
				write(t, f, id, 2*s, fresh[s/2:])
			}
			copy(content[3*s/2:], fresh)

			p := newCarving(t, f, 0, id)
			p.p.Widen = 3 * s
			f.Clock.Advance(maxAge)
			p.run(t)
			tile(t, p.chunks, p.p.Settings, content, 3*s/2, 3*s)
			b := p.d.Store.Budget()
			across := false
			for _, c := range p.chunks {
				end := c.Offset + int64(c.Length)
				n := 0
				for _, r := range recs {
					if r.Offset < end && c.Offset < r.End() {
						n++
					}
				}
				across = across || n == 2
				if want := b.NewRef + n*b.Replaced; c.Keys != want {
					t.Errorf("chunk [%d, %d) Keys %d, want %d for the %d records it overlaps", c.Offset, end, c.Keys, want, n)
				}
			}
			if !across {
				t.Errorf("chunks %v: none crosses the seam at %d, so two records under one chunk go unchecked", extents(p.chunks), 2*s)
			}
		})
	}
}

// RFC 8 §6.7: a run widened to re-tile a ref stays widened when a key-budget
// end falls strictly inside its dirty bytes: only an end inside the widened
// bytes drops a side. Three 1-byte refs just inside a stretch, with K room
// for two refs a chunk, end runs inside it; the run still takes the rest of
// each ref it partly replaces. Dropping the widening at any budget end fails
// it.
func TestCarveWidensPastABudgetEndInside(t *testing.T) {
	const s = maxChunk
	const near int64 = 7 // where the 1-byte refs start past the stretch's start
	f := enginetest.NewWithSmallBatches(t, enginetest.FloorEntries+budgetReplaced)
	_, id := f.File("a")
	content := random(11, 4*s)
	write(t, f, id, 0, content)
	markOffloaded(t, f, id, 0, 4*s)
	at := int64(s) + near
	zeroRecords(t, f, id,
		entity.ChunkRef{Offset: 0, Length: at},
		entity.ChunkRef{Offset: at, Length: 1}, entity.ChunkRef{Offset: at + 1, Length: 1}, entity.ChunkRef{Offset: at + 2, Length: 1},
		entity.ChunkRef{Offset: at + 3, Length: 4*int64(s) - at - 3})
	fresh := random(12, 2*s)
	write(t, f, id, s, fresh)
	copy(content[s:], fresh)

	p := newCarving(t, f, 0, id)
	b := p.d.Store.Budget()
	if most := (b.K - b.NewRef - b.Block - b.File) / b.Replaced; most != 2 {
		t.Fatalf("K %d lets a chunk replace %d refs, want 2", b.K, most)
	}
	p.p.Widen = s
	f.Clock.Advance(maxAge)
	p.run(t)
	tile(t, p.chunks, p.p.Settings, content, 0, 4*s)
	if got := p.carver().Stretches; got != 3 {
		t.Errorf("%d Cut calls, want 3: two key-budget ends inside the stretch", got)
	}
}

// RFC 8 §6.7: each file's tail is cut once its own oldest write reaches the
// maximum age, whichever file of the pass comes first. An age read from
// another file of the pass cuts both tails or none.
func TestCarveAgesEachFileByItself(t *testing.T) {
	const size = 2 * minChunk // under Max: one chunk, cut only at a real end
	for _, oldFirst := range []bool{true, false} {
		// A fixture each, as the first pass commits the aged file's chunk.
		t.Run(fmt.Sprintf("old first %v", oldFirst), func(t *testing.T) {
			f := enginetest.New(t)
			_, old := f.File("old")
			_, young := f.File("young")
			write(t, f, old, 0, random(13, size))
			write(t, f, young, 0, random(14, size))
			ids := []entity.FileID{old, young}
			if !oldFirst {
				ids = []entity.FileID{young, old}
			}
			c := newCarving(t, f, 0, ids...)
			aged := f.Clock.Now().Add(-maxAge)
			c.p.Files[slices.Index(ids, old)].Oldest = aged
			c.run(t)
			if len(c.chunks) != 1 || c.chunks[0].File != old || !c.chunks[0].Oldest.Equal(aged) {
				t.Errorf("files in order %v: %d chunks %+v, want one from the aged file %v, aged %v", ids, len(c.chunks), c.chunks, old, aged)
			}
		})
	}
}

// RFC 8 §6.7, RFC 6 §3.3: overwrite records of different versions never
// merge, so one ref overwritten by several writes lies under several, and
// the commit of a chunk over them still cuts it once: each chunk's Keys
// counts one ref, and no key-budget end falls in the stretch, whatever the
// size of the writes. Counting the ref once per overwrite record ends a run
// every few writes.
func TestCarveCountsARefOnceUnderSeveralWrites(t *testing.T) {
	for _, n := range []int{maxChunk, 64 << 10, 4 << 10, 1 << 10} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			f := enginetest.New(t)
			_, id := f.File("a")
			write(t, f, id, 0, random(15, maxChunk))
			offloadAndRef(t, f, id, 0, maxChunk)
			content := random(16, maxChunk)
			for off := 0; off < maxChunk; off += n {
				write(t, f, id, int64(off), content[off:off+n])
			}

			p := newCarving(t, f, 0, id)
			p.p.Files[0].Oldest = f.Clock.Now().Add(-maxAge)
			p.run(t)
			tile(t, p.chunks, p.p.Settings, content, 0, maxChunk)
			st, b := p.carver(), p.d.Store.Budget()
			if st.Stretches != 1 {
				t.Errorf("%d Cut calls, want 1: one ref lies under the stretch", st.Stretches)
			}
			for _, c := range p.chunks {
				if want := b.NewRef + b.Replaced; c.Keys != want {
					t.Fatalf("chunk [%d, +%d) Keys %d, want %d for the one ref under it", c.Offset, c.Length, c.Keys, want)
				}
			}
		})
	}
}
