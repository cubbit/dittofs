package engine_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
)

// The figures of the read-ahead rows.
const (
	// minAheadSlack is prof's default heap slack, room for the runtime's and
	// the testing package's own allocations: a rig of few chunks never sets
	// less.
	minAheadSlack = 16 << 20
	aheadChunk    = 1 << 20                            // a chunk of the rows: the syncer's Max
	aheadChunks   = engine.ReadaheadBlock / aheadChunk // the chunks one block of them carries
)

// newAhead is a remote rig whose fetched bytes fill the journal and whose
// chunks are aheadChunk bytes, leaving room on the heap for chunks chunks in
// the store, the journal and the reads.
func newAhead(t *testing.T, chunks int, o rigOpts) *remoteRig {
	t.Helper()
	o.fills, o.maxChunk = true, aheadChunk
	o.heapSlack = uint64(max(heapCopies*chunks*aheadChunk, minAheadSlack))
	return newRemote(t, o)
}

// seg is one part of a read-ahead row's file: chunks chunks of aheadChunk
// bytes, held by the journal through the engine's writes, or carved into one
// block of their own that the journal never held.
type seg struct {
	held   bool
	chunks int
}

// layout creates file name of segs in file order, its chunks seeded from
// seed up, and answers it, its bytes, and each carved block's name in file
// order. The carved blocks are committed before the held parts are written.
func (r *remoteRig) layout(t *testing.T, name string, seed byte, segs ...seg) (entity.FileID, []byte, []entity.BlockName) {
	t.Helper()
	f := r.x.Create(t, name)
	var want []byte
	type part struct {
		off    int64
		chunks [][]byte
		held   bool
	}
	var parts []part
	for _, s := range segs {
		p := part{off: int64(len(want)), held: s.held}
		for range s.chunks {
			c := payload(aheadChunk, seed)
			seed++
			p.chunks = append(p.chunks, c)
			want = append(want, c...)
		}
		parts = append(parts, p)
	}
	r.exist(t, r.share.ID, f, 0, int64(len(want)))
	var blocks []entity.BlockName
	for _, p := range parts {
		if p.held {
			continue
		}
		var refs []cref
		for i := range p.chunks {
			refs = append(refs, cref{off: p.off + int64(i)*aheadChunk, n: aheadChunk, c: i})
		}
		name, _ := r.carve(t, r.share.ID, f, p.chunks, refs...)
		blocks = append(blocks, name)
	}
	for _, p := range parts {
		if p.held {
			r.write(t, f, p.off, slices.Concat(p.chunks...))
		}
	}
	return f, want, blocks
}

// settle waits until the share has no hint queued and no consumer running,
// and the engine no fill in flight, and names what it waited for when it
// gives up.
func (r *remoteRig) settle(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(bound); !r.e.SpeculationIdleForTest(r.share.ID); time.Sleep(time.Millisecond) { // a polling loop's pause: idleness is the condition
		if time.Now().After(deadline) {
			t.Fatalf("after %v the share's read-ahead or a fill still runs", bound)
		}
	}
}

// readChunks reads chunks [from, to) of f one chunk at a time, in order,
// each answering its bytes of want, and settles after each.
func (r *remoteRig) readChunks(t *testing.T, f entity.FileID, want []byte, from, to int) {
	t.Helper()
	for i := from; i < to; i++ {
		r.read(t, f, int64(i)*aheadChunk, want[i*aheadChunk:(i+1)*aheadChunk])
		r.settle(t)
	}
}

// prefetchedBlocks is the block of each Prefetch the rig's flow was asked
// for, in order, and whether each asked for the whole block.
func (r *remoteRig) prefetchedBlocks() (names []entity.BlockName, whole []bool) {
	for _, c := range r.flow.prefetched() {
		names = append(names, entity.BlockName(c.name))
		whole = append(whole, len(c.want) == 0)
	}
	return names, whole
}

// A file read sequentially is read ahead through Prefetch once its second
// read continues the first: the reads that follow are answered by the
// journal, so only the two reads before the window opened fetch.
func TestASequentialReaderIsReadAhead(t *testing.T) {
	const blocks = 3
	r := newAhead(t, blocks*aheadChunks, rigOpts{})
	f, want, names := r.layout(t, "sequential", 1, seg{chunks: aheadChunks}, seg{chunks: aheadChunks}, seg{chunks: aheadChunks})

	r.readChunks(t, f, want, 0, blocks*aheadChunks)
	if got := r.fetches(); got != 2 {
		t.Errorf("demand fetches after a sequential read of the file = %d, want 2: the reads before the window opened", got)
	}
	got, _ := r.prefetchedBlocks()
	for _, n := range names[1:] {
		if !slices.Contains(got, n) {
			t.Errorf("prefetched blocks %v, want block %v among them", got, n)
		}
	}
	if r.e.Stats().SpeculationBytes == 0 {
		t.Error("engine_speculation_bytes_total = 0 after prefetches")
	}
}

// A whole-block prefetch fills each of the file's spans with its own chunk's
// bytes at its ref's Newest, and never the block's other chunk, which no span
// of the file names.
func TestAWholeBlockPrefetchFillsOnlyTheFilesSpans(t *testing.T) {
	r := newAhead(t, 5, rigOpts{})
	f := r.x.Create(t, "neighbour")
	held := slices.Concat(payload(aheadChunk, 1), payload(aheadChunk, 2))
	a, other, b := payload(aheadChunk, 3), payload(aheadChunk, 4), payload(aheadChunk, 5)
	r.exist(t, r.share.ID, f, 0, 4*aheadChunk)
	block, _ := r.carve(t, r.share.ID, f, [][]byte{a, other, b}, cref{off: 2 * aheadChunk, n: aheadChunk}, cref{off: 3 * aheadChunk, n: aheadChunk, c: 2})
	r.write(t, f, 0, held)

	r.readChunks(t, f, held, 0, 2)
	names, whole := r.prefetchedBlocks()
	if !slices.Equal(names, []entity.BlockName{block}) || !whole[0] {
		t.Fatalf("prefetches %v, whole %v; want one whole prefetch of block %v", names, whole, block)
	}
	dst := make([]byte, 2*aheadChunk)
	_, missing, hd, _, err := r.h.ReadAt(t.Context(), journal.NewFileID(f), 2*aheadChunk, dst)
	if err != nil || len(missing) != 0 || !bytes.Equal(dst, slices.Concat(a, b)) {
		t.Fatalf("the journal's ReadAt of the prefetched spans: missing %v, %v, bytes equal %t; want none missing and the two chunks' bytes", missing, err, bytes.Equal(dst, slices.Concat(a, b)))
	}
	for _, h := range hd {
		if h.Version != journal.VersionFromBytes(rigVersion) {
			t.Errorf("held %+v at version %v, want its ref's Newest %v", h, h.Version, journal.VersionFromBytes(rigVersion))
		}
	}
	ext, err := r.h.Extents(journal.NewFileID(f))
	at := int64(0) // where the extents held so far reach, with no gap
	for _, x := range ext {
		if x.Off == at {
			at = x.Off + x.Len
		}
	}
	if err != nil || at != 4*aheadChunk || ext[len(ext)-1].Off+ext[len(ext)-1].Len != at {
		t.Errorf("the journal holds %v, %v of the file; want exactly [0, %d)", ext, err, 4*aheadChunk)
	}
}

// A file the journal holds whole, its first chunks read sequentially twice,
// costs the remote nothing and block metadata no lookup: each hint finds its
// bytes held in the journal's Extents first. With one block only carved,
// exactly that block is prefetched, once, and its reads are the journal's.
func TestReadAheadFetchesOnlyWhatTheJournalDoesNotHold(t *testing.T) {
	var lookups atomic.Int64
	r := newAhead(t, 6*aheadChunks, rigOpts{content: func(c engine.Content) engine.Content { return lookupsOf{Content: c, calls: &lookups} }})
	f, want, _ := r.layout(t, "held", 1, seg{held: true, chunks: 3 * aheadChunks})
	for range 2 {
		r.readChunks(t, f, want, 0, 3)
	}
	if w, _ := r.e.ReadWindowForTest(f); w == 0 {
		t.Fatal("the window never opened: no hint was planned")
	}
	if n, pre, got := lookups.Load(), r.flow.prefetched(), r.fetches(); n != 0 || len(pre) != 0 || got != 0 {
		t.Errorf("a held file read sequentially twice: %d covering lookups, prefetches %v, %d fetches; want none", n, pre, got)
	}

	g, want, blocks := r.layout(t, "one carved", 20, seg{held: true, chunks: aheadChunks}, seg{chunks: aheadChunks}, seg{held: true, chunks: aheadChunks})
	r.readChunks(t, g, want, 0, 2*aheadChunks)
	if names, _ := r.prefetchedBlocks(); !slices.Equal(names, blocks) {
		t.Errorf("prefetches %v, want exactly the carved block %v", names, blocks)
	}
	if got := r.fetches(); got != 0 {
		t.Errorf("demand fetches = %d, want 0: the carved block's reads are the journal's", got)
	}
}

// A sequential scan past the read-ahead cap plans no more hints: the reads
// after it change no speculation bytes, and the reads of what was not read
// ahead each fetch only their own chunk, once, never the whole block.
func TestAScanPastTheReadAheadCapIsNotReadAhead(t *testing.T) {
	const blocks = 3
	r := newAhead(t, blocks*aheadChunks, rigOpts{})
	share := r.share
	share.Settings.ReadaheadBlocks = 2 // the cap is two blocks
	if err := r.e.Bind(t.Context(), share); err != nil {
		t.Fatal(err)
	}
	f, want, _ := r.layout(t, "scan", 1, seg{chunks: aheadChunks}, seg{chunks: aheadChunks}, seg{chunks: aheadChunks})

	r.readChunks(t, f, want, 0, aheadChunks)
	spec := r.e.Stats().SpeculationBytes
	if spec == 0 {
		t.Fatal("nothing was read ahead before the scan reached the cap")
	}
	read := r.fetches()
	r.readChunks(t, f, want, aheadChunks, 2*aheadChunks) // the scan reaches the cap
	if got := r.fetches() - read; got != 0 {
		t.Errorf("fetches reading the block read ahead = %d, want 0: the journal holds it", got)
	}
	before := r.e.Stats()
	r.readChunks(t, f, want, 2*aheadChunks, 2*aheadChunks+1)
	one := r.e.Stats().FetchBytes - before.FetchBytes // one chunk's encoded bytes
	r.readChunks(t, f, want, 2*aheadChunks+1, blocks*aheadChunks)
	after := r.e.Stats()
	if after.SpeculationBytes != spec {
		t.Errorf("speculation bytes %d after the scan passed the cap, want %d: unchanged", after.SpeculationBytes, spec)
	}
	if d := after.Fetches["block"] - before.Fetches["block"]; d != 0 {
		t.Errorf("whole-block fetches past the cap = %d, want 0", d)
	}
	if d := after.Fetches["chunks"] - before.Fetches["chunks"]; d != aheadChunks {
		t.Errorf("chunk fetches past the cap = %d, want %d, one per read", d, aheadChunks)
	}
	if d := after.FetchBytes - before.FetchBytes; one < aheadChunk || d != aheadChunks*one {
		t.Errorf("fetch bytes past the cap = %d, one chunk's %d; want the last block's %d chunks each once", d, one, aheadChunks)
	}
}

// A read-ahead cap below one block, the one enginetest's
// WithoutReadahead binds, reads nothing ahead of a sequential reader.
func TestACapBelowOneBlockReadsNothingAhead(t *testing.T) {
	r := newAhead(t, 2*aheadChunks, rigOpts{})
	share := r.share
	share.Settings.ReadaheadBytes = enginetest.NoReadaheadBytes
	if err := r.e.Bind(t.Context(), share); err != nil {
		t.Fatal(err)
	}
	f, want, _ := r.layout(t, "off", 1, seg{held: true, chunks: aheadChunks}, seg{chunks: aheadChunks})
	r.readChunks(t, f, want, 0, aheadChunks)
	if pre := r.flow.prefetched(); len(pre) != 0 {
		t.Errorf("prefetches %v under a cap below one block, want none", pre)
	}
	if w, ok := r.e.ReadWindowForTest(f); !ok || w != 0 {
		t.Errorf("window %d, remembered %v under a cap below one block; want 0, true", w, ok)
	}
}

// holdConsumers reads the held chunks of a file laid out as two held blocks
// and six carved ones, under a window capped at eight blocks, so every
// consumer of the share takes a hint of carved bytes and holds at its first
// fill, and answers the release of the fills. The reads plan two hints of
// held bytes, which fill nothing, and six of carved ones, the cap ending
// them at the file's end: engine.HintConsumers carved ones hold at a fill
// and queuedHints stay queued.
func (r *remoteRig) holdConsumers(t *testing.T, name string) (entity.FileID, []byte, func()) {
	t.Helper()
	share := r.share
	share.Settings.ReadaheadBlocks, share.Settings.ReadaheadBytes = 8, 8*engine.ReadaheadBlock
	if err := r.e.Bind(t.Context(), share); err != nil {
		t.Fatal(err)
	}
	segs := []seg{{held: true, chunks: 2 * aheadChunks}}
	for range carvedBlocks {
		segs = append(segs, seg{chunks: aheadChunks})
	}
	f, want, _ := r.layout(t, name, 1, segs...)
	arrived, release := r.fillFaults[0].Hold()
	t.Cleanup(release)
	for i := range 2 * aheadChunks {
		r.read(t, f, int64(i)*aheadChunk, want[i*aheadChunk:(i+1)*aheadChunk])
	}
	for range engine.HintConsumers {
		within(t, "a consumer never reached its fill", arrived)
	}
	return f, want, release
}

// The carved blocks of holdConsumers' file, and how many of their hints it
// leaves queued: one per block, the cap ending them at the file's end.
const (
	carvedBlocks = 6
	queuedHints  = carvedBlocks - engine.HintConsumers
)

// A hint held between its covering lookup and its fill while the file is
// written fills nothing: its fill counts refused, the file's queued hints are
// not issued, and its window is reset.
func TestAStaleSpeculativeFillResetsTheWindow(t *testing.T) {
	r := newAhead(t, 8*aheadChunks, rigOpts{})
	f, _, release := r.holdConsumers(t, "appended")
	if got := r.e.QueuedHintsForTest(r.share.ID); got != queuedHints {
		t.Fatalf("queued hints = %d with every consumer held, want %d", got, queuedHints)
	}
	issued := len(r.flow.prefetched())
	r.write(t, f, 0, []byte("w"))
	release()
	r.settle(t)

	if got, _ := r.fills(); got["done"] != 0 || got["refused"] != engine.HintConsumers {
		t.Errorf("fills %v, want %d refused and none done", got, engine.HintConsumers)
	}
	if got := len(r.flow.prefetched()); got != issued || issued != engine.HintConsumers {
		t.Errorf("prefetches %d, %d of them before the refusal; want %d, none after it", got, issued, engine.HintConsumers)
	}
	if w, ok := r.e.ReadWindowForTest(f); !ok || w != 0 {
		t.Errorf("window %d, remembered %v after the refusal; want 0, true", w, ok)
	}
	if got, _ := r.inflight(r.share.ID); got != 0 {
		t.Errorf("speculation in flight %d once the refused prefetches ended, want 0", got)
	}
}

// A read that continues nothing discards its file's queued hints at once,
// unissued.
func TestARandomReadCancelsQueuedHints(t *testing.T) {
	r := newAhead(t, 8*aheadChunks, rigOpts{})
	f, want, release := r.holdConsumers(t, "random")
	r.read(t, f, 0, want[:aheadChunk])
	if got := r.e.QueuedHintsForTest(r.share.ID); got != 0 {
		t.Errorf("queued hints = %d after a read that continues nothing, want 0", got)
	}
	release()
	r.settle(t)
	if got := len(r.flow.prefetched()); got != engine.HintConsumers {
		t.Errorf("prefetches = %d, want %d: only the hints already taken", got, engine.HintConsumers)
	}
}

// Read-ahead keeps nothing in the store: the reads, prefetches and fills of
// a sequential read leave its key count unchanged.
func TestReadAheadPersistsNothing(t *testing.T) {
	r := newAhead(t, 2*aheadChunks, rigOpts{})
	f, want, _ := r.layout(t, "memory", 1, seg{held: true, chunks: aheadChunks}, seg{chunks: aheadChunks})
	keys := r.keyCount(t)
	r.readChunks(t, f, want, 0, 2*aheadChunks)
	if names, _ := r.prefetchedBlocks(); len(names) == 0 {
		t.Fatal("nothing was prefetched")
	}
	if got := r.keyCount(t); got != keys {
		t.Errorf("the store holds %d keys after the read-ahead, want %d: speculation persists nothing", got, keys)
	}
}

// After a restart a file's window starts at zero, and opens on the first
// read that continues the last.
func TestARestartRelearnsTheWindow(t *testing.T) {
	r := newAhead(t, aheadChunks, rigOpts{})
	f, want, _ := r.layout(t, "restart", 1, seg{held: true, chunks: aheadChunks})
	r.readChunks(t, f, want, 0, 2)
	if w, _ := r.e.ReadWindowForTest(f); w == 0 {
		t.Fatal("the window never opened before the restart")
	}

	r.restart(t)
	if w, ok := r.e.ReadWindowForTest(f); ok || w != 0 {
		t.Errorf("window %d, remembered %v after the restart; want 0, false", w, ok)
	}
	for i, w := range []int64{0, 1} {
		r.readChunks(t, f, want, 2+i, 3+i)
		if got, ok := r.e.ReadWindowForTest(f); !ok || got != w {
			t.Errorf("window %d, remembered %v after read %d since the restart; want %d, true", got, ok, i+1, w)
		}
	}
}

// A read of no bytes continues nothing: at the last read's end it opens no
// window.
func TestAnEmptyReadOpensNoWindow(t *testing.T) {
	r := newAhead(t, aheadChunks, rigOpts{})
	f, want, _ := r.layout(t, "empty", 1, seg{held: true, chunks: aheadChunks})
	r.readChunks(t, f, want, 0, 1)
	r.read(t, f, aheadChunk, nil)
	if w, ok := r.e.ReadWindowForTest(f); !ok || w != 0 {
		t.Errorf("window %d, remembered %v after an empty read at the last read's end; want 0, true", w, ok)
	}
}

// A hint that finds the file's end stops its window planning more: a held
// file read to its end costs one covering lookup, the first hint's past the
// end, however wide its window grows.
func TestReadAheadStopsAtTheFilesEnd(t *testing.T) {
	var lookups atomic.Int64
	r := newAhead(t, aheadChunks, rigOpts{content: func(c engine.Content) engine.Content { return lookupsOf{Content: c, calls: &lookups} }})
	f, want, _ := r.layout(t, "end", 1, seg{held: true, chunks: aheadChunks})
	r.readChunks(t, f, want, 0, aheadChunks)
	if n := lookups.Load(); n != 1 {
		t.Errorf("covering lookups reading a held file to its end = %d, want 1: the first hint past the end", n)
	}
}

// A read that fails once the journal answered still reads ahead; one the
// journal never answered shuts its file's window, as the table moved past
// bytes it planned no hint of.
func TestAFailedReadsHints(t *testing.T) {
	t.Run("answered", func(t *testing.T) {
		r := newAhead(t, 2*aheadChunks, rigOpts{})
		f, want, blocks := r.layout(t, "fetch fails", 1, seg{chunks: aheadChunks}, seg{chunks: aheadChunks})
		r.readChunks(t, f, want, 0, 1)
		r.w.Inject(memory.Rule{Op: "get", Name: remote.Name(blocks[0])}, memory.Fail(errors.New("injected get failure")))
		if _, err := r.e.Read(t.Context(), r.share.ID, f, aheadChunk, make([]byte, aheadChunk)); err == nil {
			t.Fatal("the read whose block's get fails answered no error")
		}
		r.settle(t)
		if names, _ := r.prefetchedBlocks(); !slices.Contains(names, blocks[0]) {
			t.Errorf("prefetches %v after a read failed past the journal, want its window's block %v among them", names, blocks[0])
		}
	})
	t.Run("never answered", func(t *testing.T) {
		r := newAhead(t, 2*aheadChunks, rigOpts{})
		f, want, _ := r.layout(t, "read fails", 1, seg{held: true, chunks: 2 * aheadChunks}) // the failed read plans bytes before the end
		r.readChunks(t, f, want, 0, 2)
		r.fillFaults[0].FailNextReadAt(errors.New("injected ReadAt failure"))
		if _, err := r.e.Read(t.Context(), r.share.ID, f, 2*aheadChunk, make([]byte, aheadChunk)); err == nil {
			t.Fatal("the read whose ReadAt fails answered no error")
		}
		if w, ok := r.e.ReadWindowForTest(f); !ok || w != 0 {
			t.Errorf("window %d, remembered %v after a read the journal never answered; want 0, true", w, ok)
		}
	})
}

// The fill rule's cap counts in read-ahead blocks, as the window does: a
// continuing read whose scan passes its own block's size but not one
// read-ahead block fills.
func TestFillsScanCapCountsInReadaheadBlocks(t *testing.T) {
	r := newAhead(t, 2, rigOpts{})
	share := r.share
	share.Settings.ReadaheadBlocks, share.Settings.ReadaheadBytes = 1, 1<<30
	if err := r.e.Bind(t.Context(), share); err != nil {
		t.Fatal(err)
	}
	f, want, _ := r.layout(t, "two blocks", 1, seg{chunks: 1}, seg{chunks: 1}) // two blocks of one chunk
	r.readChunks(t, f, want, 0, 2)
	if got, declined := r.fills(); got["declined"] != 0 || got["done"] != 2 {
		t.Errorf("fills %v, declines %v; want both reads' chunks filled, none declined", got, declined)
	}
}

// restart stops the engine's group commits, reopens the journal as a new
// process finds it, and builds, starts and binds a new engine over the same
// store, with a new flow on the rig's syncer.
func (r *remoteRig) restart(t *testing.T) {
	t.Helper()
	r.e.CloseGroupCommits()
	r.j.Reopen()
	e, err := engine.New(r.deps)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.CloseGroupCommits)
	if err := e.Apply(enginetest.Settings); err != nil {
		t.Fatal(err)
	}
	if err := e.Start(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if err := e.Bind(t.Context(), r.share); err != nil {
		t.Fatal(err)
	}
	r.e = e
	r.flow = r.openFlow(t, r.share.ID)
}

// Only a sequential reader is read ahead: a random and a strided replay of a
// carved file prefetch nothing, and leave its window shut, after every read.
func TestOnlyASequentialReaderIsReadAhead(t *testing.T) {
	for _, c := range []struct {
		name   string
		chunks []int // the chunks read, in order
	}{
		{"random", []int{5, 1, 9, 3, 11, 0, 7}},
		{"strided", []int{0, 2, 4, 6, 8, 10}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newAhead(t, 3*aheadChunks, rigOpts{})
			f, want, _ := r.layout(t, c.name, 1, seg{chunks: aheadChunks}, seg{chunks: aheadChunks}, seg{chunks: aheadChunks})
			for _, i := range c.chunks {
				r.readChunks(t, f, want, i, i+1)
				if pre := r.flow.prefetched(); len(pre) != 0 {
					t.Fatalf("prefetches %v after reading chunk %d, want none", pre, i)
				}
				if w, _ := r.e.ReadWindowForTest(f); w != 0 {
					t.Fatalf("window %d after reading chunk %d, want 0", w, i)
				}
			}
		})
	}
}

// Unbind does not wait on the remote for a consumer held mid-stream: it
// ends the consumer's prefetch, and returns while the store still holds its
// get.
func TestUnbindEndsAConsumerMidStream(t *testing.T) {
	r := newAhead(t, 2*aheadChunks, rigOpts{})
	f, want, blocks := r.layout(t, "unbind", 1, seg{held: true, chunks: aheadChunks}, seg{chunks: aheadChunks})
	held, releaseGet := r.holdGet(remote.Name(blocks[0]))
	t.Cleanup(func() { close(releaseGet) })
	for i := range 3 { // the third read's window reaches the carved block
		r.read(t, f, int64(i)*aheadChunk, want[i*aheadChunk:(i+1)*aheadChunk])
	}
	within(t, "the prefetch never reached the store", held)

	unbound := make(chan error, 1)
	go func() { unbound <- r.e.Unbind(context.Background(), r.share.ID, false) }()
	if err := within(t, "Unbind waited on the held get", unbound); err != nil {
		t.Errorf("Unbind = %v, want nil", err)
	}
	if !r.e.FillingIdleForTest() {
		t.Error("a read-ahead consumer still runs once Unbind returned")
	}
	ext, err := r.h.Extents(journal.NewFileID(f))
	if got, _ := r.fills(); err != nil || got["done"] != 0 || len(ext) == 0 || ext[len(ext)-1].Off+ext[len(ext)-1].Len != aheadChunks*aheadChunk {
		t.Errorf("fills %v, the journal holds %v, %v; want none done and only the held block", got, ext, err)
	}
}

// Unbind waits for the consumers held at their fills, and discards the
// hints still queued, unissued: once the fills are released, only the held
// consumers' prefetches were made. Drop runs only once Unbind has.
func TestUnbindWaitsForConsumersAtTheirFills(t *testing.T) {
	r := newAhead(t, 8*aheadChunks, rigOpts{})
	_, _, release := r.holdConsumers(t, "unbind")
	joining := joins(r.e)
	unbound := make(chan error, 1)
	go func() { unbound <- r.e.Unbind(context.Background(), r.share.ID, false) }()
	waitJoin(t, joining, "work in flight")
	select {
	case err := <-unbound:
		t.Fatalf("Unbind returned %v while consumers were held at their fills", err)
	default:
	}
	release()
	if err := within(t, "Unbind did not return once the fills were released", unbound); err != nil {
		t.Errorf("Unbind = %v, want nil", err)
	}
	if got := len(r.flow.prefetched()); got != engine.HintConsumers {
		t.Errorf("prefetches = %d after Unbind, want %d: the queued hints discarded unissued", got, engine.HintConsumers)
	}
	if got, _ := r.fills(); got["done"] > engine.HintConsumers {
		t.Errorf("fills %v after Unbind, want at most %d done: each consumer's held fill, none after it", got, engine.HintConsumers)
	}
}

// A quiesced share issues none of its queued hints: once the held fills are
// released, only the held consumers' prefetches were made.
func TestAQuiescedShareIssuesNoHint(t *testing.T) {
	r := newAhead(t, 8*aheadChunks, rigOpts{})
	_, _, release := r.holdConsumers(t, "quiesced")
	share := r.share
	share.State = engine.Quiesced
	if err := r.e.Bind(t.Context(), share); err != nil {
		t.Fatal(err)
	}
	release()
	r.settle(t)
	if got := len(r.flow.prefetched()); got != engine.HintConsumers {
		t.Errorf("prefetches = %d after the share quiesced, want %d: its queued hints never issued", got, engine.HintConsumers)
	}
}

// A block fetched whole for a hint fills the file's parts it carries past
// the hint's end too, so the next hint finds them held and prefetches it
// no more.
func TestAWholeBlockFillsItsTailPastTheHint(t *testing.T) {
	const held, carved = aheadChunks + aheadChunks/2, aheadChunks // the block runs from mid-block across a block's edge
	r := newAhead(t, held+carved, rigOpts{})
	f, want, blocks := r.layout(t, "tail", 1, seg{held: true, chunks: held}, seg{chunks: carved})
	r.readChunks(t, f, want, 0, held)
	names, whole := r.prefetchedBlocks()
	if !slices.Equal(names, blocks) || !whole[0] {
		t.Errorf("prefetches %v, whole %v; want one whole prefetch of block %v", names, whole, blocks)
	}
	ext, err := r.h.Extents(journal.NewFileID(f))
	if size := int64(held+carved) * aheadChunk; err != nil || len(ext) == 0 || ext[len(ext)-1].Off+ext[len(ext)-1].Len != size {
		t.Errorf("the journal holds %v, %v of the file; want it to reach the file's end, %d", ext, err, size)
	}
}

// A whole block whose tail would charge it past the speculation budget is
// still issued, and the reads find its bytes held: the block's file parts
// past the hint read its chunks a second time, so its plaintext outgrows its
// encoded size, and a tail taken whole would charge the hint past the budget
// and drop it, leaving its bytes to demand fetches. Where in the tail the
// first hint stops is not pinned: later hints prefetch the rest.
func TestAWholeBlockFillsItsTailWithinTheBudget(t *testing.T) {
	const (
		held     = aheadChunks + aheadChunks/2 // the file's run in the block starts mid-block
		distinct = aheadChunks / 2             // the block's chunks: the hint's, which the tail reads again
		carved   = 2 * distinct                // the file's chunks the block serves
	)
	r := newAhead(t, held+carved, rigOpts{})
	f := r.x.Create(t, "tail budget")
	chunks := make([][]byte, distinct)
	for i := range chunks {
		chunks[i] = payload(aheadChunk, byte(100+i))
	}
	want := payload(held*aheadChunk, 1)
	var refs []cref
	for i := range carved {
		refs = append(refs, cref{off: int64(held+i) * aheadChunk, n: aheadChunk, c: i % distinct})
		want = append(want, chunks[i%distinct]...)
	}
	r.exist(t, r.share.ID, f, 0, int64(len(want)))
	block, at := r.carve(t, r.share.ID, f, chunks, refs...)
	r.write(t, f, 0, want[:held*aheadChunk])
	var size int64
	for _, a := range at {
		size = max(size, a.Position+a.Length)
	}
	// The block and the hint's own plaintext fit, and half the tail with
	// them; the whole tail does not.
	share := r.share
	share.Settings.SpeculationBudget = size + aheadChunk*distinct/2
	if err := r.e.Bind(t.Context(), share); err != nil {
		t.Fatal(err)
	}
	r.readChunks(t, f, want, 0, held+carved)
	if names, whole := r.prefetchedBlocks(); len(names) == 0 || names[0] != block || !whole[0] {
		t.Errorf("prefetches %v, whole %v; want the first a whole prefetch of block %v", names, whole, block)
	}
	if got := r.fetches(); got != 0 {
		t.Errorf("demand fetches after a sequential read of the file = %d, want 0: read-ahead held every carved byte", got)
	}
}

// A whole block's tail is not filled past where the scan crosses the cap,
// though the hint ends on a block's edge: fill would decline those bytes.
func TestAWholeBlockFillsNoTailPastTheCap(t *testing.T) {
	const held, carved = aheadChunks + aheadChunks/2, aheadChunks // the block straddles the cap's edge
	r := newAhead(t, held+carved, rigOpts{})
	share := r.share
	share.Settings.ReadaheadBlocks = 2 // the cap's edge is the second block's end
	if err := r.e.Bind(t.Context(), share); err != nil {
		t.Fatal(err)
	}
	f, want, blocks := r.layout(t, "cap edge", 1, seg{held: true, chunks: held}, seg{chunks: carved})
	r.readChunks(t, f, want, 0, held)
	if names, _ := r.prefetchedBlocks(); !slices.Equal(names, blocks) {
		t.Fatalf("prefetches %v, want block %v", names, blocks)
	}
	ext, err := r.h.Extents(journal.NewFileID(f))
	if limit := int64(2 * engine.ReadaheadBlock); err != nil || len(ext) == 0 || ext[len(ext)-1].Off+ext[len(ext)-1].Len != limit {
		t.Errorf("the journal holds %v, %v of the file; want it to end at the cap's edge, %d", ext, err, limit)
	}
}

// A hint asks for a block's chunks only when it misses a quarter of the
// block or less, even where its bytes start the file's run in the block: the
// hint resolved every byte it reads ahead, and the block's other chunks are
// no span's of the file.
func TestAHintAsksAPartlyNeededBlockForItsChunks(t *testing.T) {
	r := newAhead(t, 2*aheadChunks+aheadChunks, rigOpts{})
	f := r.x.Create(t, "one chunk")
	size := int64(2*aheadChunks) * aheadChunk
	held := payload(int(size)-aheadChunk, 1)
	chunks := make([][]byte, aheadChunks)
	for i := range chunks {
		chunks[i] = payload(aheadChunk, byte(10+i))
	}
	r.exist(t, r.share.ID, f, 0, size)
	last := aheadChunks - 1
	block, _ := r.carve(t, r.share.ID, f, chunks, cref{off: size - aheadChunk, n: aheadChunk, c: last}) // only the block's last chunk is the file's
	r.write(t, f, 0, held)
	r.readChunks(t, f, held, 0, 3) // the third read's window reaches the carved chunk
	names, whole := r.prefetchedBlocks()
	if !slices.Equal(names, []entity.BlockName{block}) || whole[0] {
		t.Errorf("prefetches %v, whole %v; want one prefetch of block %v asking the file's chunk only", names, whole, block)
	}
}

// getOrder records the block of every get that reaches the store, in order,
// and passes each through.
type getOrder struct {
	mu    sync.Mutex
	names []remote.Name
	got   chan struct{} // one value per get, never blocking
}

func (o *getOrder) record(m memory.Match) bool {
	o.mu.Lock()
	o.names = append(o.names, m.Name)
	o.mu.Unlock()
	select {
	case o.got <- struct{}{}:
	default:
	}
	return true
}

func (o *getOrder) list() []remote.Name {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.names)
}

// A demand read is not held behind read-ahead: with the fetch workers busy
// with prefetches and more prefetches waiting in the syncer, the next get to
// reach the store once one worker frees is the demand read's.
func TestADemandReadIsNotHeldBehindReadAhead(t *testing.T) {
	const workers, aheadFiles = 2, 4 // aheadFiles files each read ahead past the workers
	r := newAhead(t, 5*(aheadChunks+2), rigOpts{fetchWorkers: workers})
	var files []entity.FileID
	var wants [][]byte
	var blocks []entity.BlockName
	for i := range aheadFiles {
		f, want, bs := r.layout(t, "ahead"+string(rune('a'+i)), byte(1+i*8), seg{held: true, chunks: 2}, seg{chunks: aheadChunks})
		files, wants, blocks = append(files, f), append(wants, want), append(blocks, bs[0])
	}
	demand, _, _, _ := r.carvedFile(t, "demand", payload(4*kib, 100))

	order := &getOrder{got: make(chan struct{}, aheadFiles+1)} // the most gets that reach the store
	r.w.Inject(memory.Rule{Op: "get", When: order.record}, memory.Hold(0, closedChan()))
	releases := map[remote.Name]chan struct{}{}
	for _, b := range blocks {
		rel := make(chan struct{})
		releases[remote.Name(b)] = rel
		r.w.Inject(memory.Rule{Op: "get", Name: remote.Name(b)}, memory.Hold(0, rel))
	}
	releaseAll := func() {
		for _, rel := range releases {
			select {
			case <-rel:
			default:
				close(rel)
			}
		}
	}
	t.Cleanup(releaseAll)

	for i, f := range files {
		for c := range 2 {
			r.read(t, f, int64(c)*aheadChunk, wants[i][c*aheadChunk:(c+1)*aheadChunk])
		}
	}
	for range workers {
		within(t, "a prefetch never reached the store", order.got)
	}
	r.waitQueued(t, func(st queueDepth) bool { return st.demand+st.speculation >= aheadFiles-workers }) // whatever class they queue as
	answered := r.readAsync(t, demand, 0, make([]byte, 4*kib))
	r.waitQueued(t, func(st queueDepth) bool { return st.demand+st.speculation >= aheadFiles-workers+1 })

	first := order.list()[0]
	close(releases[first])
	within(t, "no get reached the store once a worker freed", order.got)
	if got := order.list(); slices.Contains(blocks, entity.BlockName(got[workers])) {
		t.Errorf("gets reached the store in order %v; want the demand read's after the %d prefetches", got, workers)
	}
	releaseAll()
	if a := within(t, "the demand read never answered", answered); a.err != nil {
		t.Errorf("the demand read = %d, %v; want its bytes", a.n, a.err)
	}
	r.settle(t)
}

func closedChan() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

// queueDepth is the syncer's queued transfers by class.
type queueDepth struct{ demand, speculation int }

// waitQueued waits until the syncer's queue depth satisfies ok.
func (r *remoteRig) waitQueued(t *testing.T, ok func(queueDepth) bool) {
	t.Helper()
	var q queueDepth
	for deadline := time.Now().Add(bound); ; time.Sleep(time.Millisecond) { // a polling loop's pause: the queue's depth is the condition
		q = queueDepth{}
		for _, st := range r.sy.Stats().Fetch.Stores {
			q.demand += st.QueueDepth.Demand
			q.speculation += st.QueueDepth.Speculation
		}
		if ok(q) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("after %v the syncer's queue is %+v", bound, q)
		}
	}
}

// joined is how many callers have joined a fetch in flight, over every store.
func (r *remoteRig) joined() uint64 {
	var n uint64
	for _, st := range r.sy.Stats().Fetch.Stores {
		n += st.Joined
	}
	return n
}

// waitJoined waits until n callers in all have joined a fetch in flight.
func (r *remoteRig) waitJoined(t *testing.T, n uint64) {
	t.Helper()
	var joined uint64
	for deadline := time.Now().Add(bound); ; time.Sleep(time.Millisecond) { // a polling loop's pause: the joined count is the condition
		if joined = r.joined(); joined >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("after %v %d callers joined a fetch, want %d", bound, joined, n)
		}
	}
}

// keyCount is the keys the rig's store holds.
func (r *remoteRig) keyCount(t *testing.T) int {
	t.Helper()
	n := 0
	if err := r.db.View(t.Context(), func(tx kv.Reader) error {
		n = 0
		for _, err := range tx.Scan(nil, nil) {
			if err != nil {
				return err
			}
			n++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

// A hint asks again before each block after its first, as the reader may
// pass the hint's blocks by demand while its first prefetch is held at the
// store: a block the journal came to hold whole is skipped, and one it holds
// only in part is still asked for.
//
// decision: the reads of the block held at the store wait for its release;
// only the reads past it must not. A demand joins a fetch in flight that will
// bring its chunk, a speculative one included, which it promotes (RFC 3 §4.3);
// RFC 8's S1 keeps speculation from delaying demand by its class alone. Let
// those reads pass by a get of their own if RFC 3 lets a demand leave a
// dispatched guess, or a held guess is seen delaying demand past its
// transfer's own bound (RFC 3 §2.4).
func TestAHintAsksAgainForABlockFilledSinceItResolved(t *testing.T) {
	for _, c := range []struct {
		name string
		segs []seg // the carved blocks after the held one
		want []int // the indexes of the carved blocks prefetched
		why  string
	}{
		{"held whole", []seg{{chunks: 1}, {chunks: 1}, {chunks: 1}, {chunks: 1}}, []int{0, 3}, "the journal held the others whole"},
		{"held in part", []seg{{chunks: 2}, {chunks: 2}}, []int{0, 1}, "the journal held only half the second"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newAhead(t, 2*aheadChunks, rigOpts{})
			share := r.share
			share.Settings.ReadaheadBlocks = 2 // the cap's edge is the file's end: one hint of carved bytes
			if err := r.e.Bind(t.Context(), share); err != nil {
				t.Fatal(err)
			}
			f, want, blocks := r.layout(t, c.name, 1, append([]seg{{held: true, chunks: aheadChunks}}, c.segs...)...)
			arrived, hold := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(hold) })
			t.Cleanup(release)
			first := sync.OnceFunc(func() { close(arrived) })
			r.w.Inject(memory.Rule{Op: "get", Name: remote.Name(blocks[0]), Count: 1, When: func(memory.Match) bool { first(); return true }}, memory.Hold(0, hold))

			const (
				reached = 3 // the read at this index comes after the hint's first prefetch, which the third read queued
				passed  = 3 // the carved chunks the reader passes by demand, short of the hint's last chunk
			)
			stalled := c.segs[0].chunks // the chunks of the block held at the store, read joined to its fetch
			type joinedRead struct {
				i   int
				dst []byte
				out <-chan answer
			}
			var joined []joinedRead
			for i := range aheadChunks + passed {
				if i == reached {
					within(t, "the hint's first prefetch never reached the store", arrived)
				}
				if i >= aheadChunks && i < aheadChunks+stalled {
					dst, before := make([]byte, aheadChunk), r.joined()
					joined = append(joined, joinedRead{i, dst, r.readAsync(t, f, int64(i)*aheadChunk, dst)})
					r.waitJoined(t, before+1) // observed, and joined, before the next read
					continue
				}
				r.read(t, f, int64(i)*aheadChunk, want[i*aheadChunk:(i+1)*aheadChunk])
			}
			r.waitFills(t, int64(passed-stalled), 0)
			release()
			for _, j := range joined {
				a := within(t, "a read of the block held at the store did not answer once it was released", j.out)
				if a.n != aheadChunk || a.err != nil {
					t.Errorf("read of chunk %d = %d bytes and %v, want %d bytes and no error", j.i, a.n, a.err, aheadChunk)
				} else if !bytes.Equal(j.dst, want[j.i*aheadChunk:(j.i+1)*aheadChunk]) {
					t.Errorf("read of chunk %d answered bytes that differ from the file's", j.i)
				}
			}
			r.settle(t)
			var wantNames []entity.BlockName
			for _, i := range c.want {
				wantNames = append(wantNames, blocks[i])
			}
			if names, _ := r.prefetchedBlocks(); !slices.Equal(names, wantNames) {
				t.Errorf("prefetches %v, want %v of the hint's blocks %v: %s", names, wantNames, blocks, c.why)
			}
		})
	}
}

// A hint's fill is refused when its file changed after the journal answered
// the read that queued it, though the change lands after the hint's covering
// lookup and outside its extent: the fill names that read's asOf, never one
// read after the lookup.
func TestAHintFillsAtTheAsOfBeforeItsLookup(t *testing.T) {
	var r *remoteRig
	var f entity.FileID
	wrote := make(chan error, 1) // the hook runs on a consumer's goroutine
	r = newAhead(t, 2*aheadChunks, rigOpts{content: func(inner engine.Content) engine.Content {
		return &afterCovering{Content: inner, hook: func() {
			_, err := r.e.Write(context.Background(), r.share.ID, f, 0, []byte("after"), engine.WriteOpts{})
			wrote <- err
		}}
	}})
	var want []byte
	f, want, _ = r.layout(t, "asof", 1, seg{held: true, chunks: aheadChunks}, seg{chunks: aheadChunks})
	for i := range 3 { // held bytes, so the first lookup is the hint the third read queues
		r.read(t, f, int64(i)*aheadChunk, want[i*aheadChunk:(i+1)*aheadChunk])
	}
	if err := within(t, "the hint never looked its block up", wrote); err != nil {
		t.Fatalf("the write after the lookup = %v, want nil", err)
	}
	r.settle(t)
	if got, _ := r.fills(); got["done"] != 0 || got["refused"] != 1 {
		t.Errorf("fills %v, want none done and 1 refused: the file changed after the read's asOf", got)
	}
}

// A hint applies the file's pending operations as a read does: a carved block
// under a deallocate the store has not committed yet is a hole, so its old
// bytes are neither fetched nor filled over it.
func TestAHintSeesAPendingDeallocate(t *testing.T) {
	const carved = aheadChunks * aheadChunk // the carved block's offset, and its length
	r := newAhead(t, 2*aheadChunks, rigOpts{})
	f, want, _ := r.layout(t, "pending", 1, seg{held: true, chunks: aheadChunks}, seg{chunks: aheadChunks})
	v, err := r.h.Deallocate(t.Context(), journal.NewFileID(f), journal.Extent{Off: carved, Len: carved})
	if err != nil {
		t.Fatal(err)
	}
	r.e.AddOp(f, v.Counter, false, carved, carved)
	r.readChunks(t, f, want, 0, aheadChunks)
	if pre := r.flow.prefetched(); len(pre) != 0 {
		t.Errorf("prefetches %v of a deallocated block, want none", pre)
	}
	r.read(t, f, carved, make([]byte, aheadChunk))
}

// A hint fills a ref that starts inside its chunk from that byte on, as an
// overwrite of a chunk's first half leaves it: never from the chunk's start.
func TestAHintFillsFromInsideAChunk(t *testing.T) {
	const half = aheadChunk / 2
	r := newAhead(t, 4, rigOpts{})
	f := r.x.Create(t, "inside")
	held, c := slices.Concat(payload(aheadChunk, 1), payload(aheadChunk, 2)), slices.Concat(payload(half, 3), payload(half, 4))
	r.exist(t, r.share.ID, f, 0, 2*aheadChunk+half)
	r.carve(t, r.share.ID, f, [][]byte{c}, cref{off: 2 * aheadChunk, n: half, skip: half})
	r.write(t, f, 0, held)

	r.readChunks(t, f, held, 0, 2)
	if got, _ := r.fills(); got["done"] != 1 {
		t.Fatalf("fills %v, want the hint's one done", got)
	}
	r.read(t, f, 2*aheadChunk, c[half:])
	if n := r.fetches(); n != 0 {
		t.Errorf("demand fetches = %d, want 0: the hint filled the bytes read", n)
	}
}

// Close does not wait on the remote for a consumer held mid-stream: it ends
// the consumer's prefetch, and returns while the store still holds its get.
func TestCloseEndsAConsumerMidStream(t *testing.T) {
	r := newAhead(t, 2*aheadChunks, rigOpts{})
	f, want, blocks := r.layout(t, "close", 1, seg{held: true, chunks: aheadChunks}, seg{chunks: aheadChunks})
	held, releaseGet := r.holdGet(remote.Name(blocks[0]))
	t.Cleanup(func() { close(releaseGet) })
	for i := range 3 { // the third read's window reaches the carved block
		r.read(t, f, int64(i)*aheadChunk, want[i*aheadChunk:(i+1)*aheadChunk])
	}
	within(t, "the prefetch never reached the store", held)

	closed := make(chan error, 1)
	go func() { closed <- r.e.Close(context.Background()) }()
	if err := within(t, "Close waited on the held get", closed); err != nil {
		t.Errorf("Close = %v, want nil", err)
	}
	if !r.e.FillingIdleForTest() {
		t.Error("a read-ahead consumer still runs once Close returned")
	}
}
