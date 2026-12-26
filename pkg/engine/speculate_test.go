package engine_test

import (
	"bytes"
	"context"
	"iter"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
)

// The figures of the read-ahead rows.
const (
	aheadChunk  = 1 << 20                            // a chunk of the rows: the syncer's Max
	aheadChunks = engine.ReadaheadBlock / aheadChunk // the chunks one block of them carries
)

// newAhead is a remote rig whose fetched bytes fill the journal and whose
// chunks are aheadChunk bytes, leaving room on the heap for chunks chunks in
// the store, the journal and the reads.
func newAhead(t *testing.T, chunks int, o rigOpts) *remoteRig {
	t.Helper()
	o.fills, o.maxChunk = true, aheadChunk
	o.heapSlack = uint64(heapCopies * chunks * aheadChunk)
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

// coveringCalls counts every covering lookup, and passes each through.
type coveringCalls struct {
	engine.Content
	calls *atomic.Int64
}

func (c coveringCalls) Covering(ctx context.Context, s entity.ShareID, f entity.FileID, off, n int64) iter.Seq2[entity.Span, error] {
	c.calls.Add(1)
	return c.Content.Covering(ctx, s, f, off, n)
}

// A file the journal holds whole, read sequentially twice, costs the remote
// nothing and block metadata no lookup: each hint finds its bytes held in the
// journal's Extents first. With one block only carved, exactly that block is
// prefetched, once, and its reads are the journal's.
func TestReadAheadFetchesOnlyWhatTheJournalDoesNotHold(t *testing.T) {
	var lookups atomic.Int64
	r := newAhead(t, 6*aheadChunks, rigOpts{content: func(c engine.Content) engine.Content { return coveringCalls{Content: c, calls: &lookups} }})
	f, want, _ := r.layout(t, "held", 1, seg{held: true, chunks: 3 * aheadChunks})
	for range 2 {
		r.readChunks(t, f, want, 0, 3)
	}
	if w, _ := r.e.ReadWindowForTest(f); w == 0 {
		t.Fatal("the window never opened: no hint was planned")
	}
	if n, pre := lookups.Load(), r.flow.prefetched(); n != 0 || len(pre) != 0 {
		t.Errorf("a held file read sequentially twice: %d covering lookups, prefetches %v; want none", n, pre)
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

// A sequential scan past the window's cap plans no more hints: the reads
// after it change no speculation bytes, and the reads of what was not read
// ahead each fetch only their own chunk, once, never the whole block.
func TestAScanPastTheWindowsCapIsNotReadAhead(t *testing.T) {
	const blocks = 3
	r := newAhead(t, blocks*aheadChunks, rigOpts{})
	share := r.share
	share.Settings.ReadaheadBlocks = 1 // the cap is one block
	if err := r.e.Bind(t.Context(), share); err != nil {
		t.Fatal(err)
	}
	f, want, _ := r.layout(t, "scan", 1, seg{chunks: aheadChunks}, seg{chunks: aheadChunks}, seg{chunks: aheadChunks})

	r.readChunks(t, f, want, 0, aheadChunks) // the scan reaches the cap
	spec := r.e.Stats().SpeculationBytes
	r.readChunks(t, f, want, aheadChunks, 2*aheadChunks)
	before := r.e.Stats()
	r.readChunks(t, f, want, 2*aheadChunks, blocks*aheadChunks)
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
	if d := after.FetchBytes - before.FetchBytes; d < aheadChunks*aheadChunk || d >= 2*aheadChunks*aheadChunk {
		t.Errorf("fetch bytes past the cap = %d, want the last block's chunks each once, at least %d and below twice that", d, aheadChunks*aheadChunk)
	}
}

// A read-ahead cap below one block, as enginetest's WithoutReadahead binds,
// reads nothing ahead of a sequential reader.
func TestACapBelowOneBlockReadsNothingAhead(t *testing.T) {
	r := newAhead(t, 2*aheadChunks, rigOpts{})
	share := r.share
	share.Settings.ReadaheadBytes = engine.ReadaheadBlock - 1
	if err := r.e.Bind(t.Context(), share); err != nil {
		t.Fatal(err)
	}
	f, want, _ := r.layout(t, "off", 1, seg{held: true, chunks: aheadChunks}, seg{chunks: aheadChunks})
	r.readChunks(t, f, want, 0, aheadChunks)
	if pre := r.flow.prefetched(); len(pre) != 0 {
		t.Errorf("prefetches %v under a cap below one block, want none", pre)
	}
}

// A hint held between its covering lookup and its fill while the file is
// written fills nothing: its fill counts refused, the file's queued hints are
// cancelled unissued, and its window is reset.
func TestAStaleSpeculativeFillResetsTheWindow(t *testing.T) {
	r := newAhead(t, 5*aheadChunks, rigOpts{})
	f, want, _ := r.layout(t, "appended", 1, seg{held: true, chunks: aheadChunks},
		seg{chunks: aheadChunks}, seg{chunks: aheadChunks}, seg{chunks: aheadChunks}, seg{chunks: aheadChunks})
	arrived, release := r.fillFaults[0].Hold()
	t.Cleanup(release)

	// Four reads of the held part plan six hints: four consumers take one
	// each and hold at their fill, two stay queued.
	for i := range aheadChunks {
		r.read(t, f, int64(i)*aheadChunk, want[i*aheadChunk:(i+1)*aheadChunk])
	}
	for range 4 {
		within(t, "a consumer never reached its fill", arrived)
	}
	issued := len(r.flow.prefetched())
	r.write(t, f, 0, []byte("w"))
	release()
	r.settle(t)

	if got, _ := r.fills(); got["done"] != 0 || got["refused"] != 4 {
		t.Errorf("fills %v, want 4 refused and none done", got)
	}
	if got := len(r.flow.prefetched()); got != issued || issued != 4 {
		t.Errorf("prefetches %d, %d of them before the refusal; want 4, none after it", got, issued)
	}
	if w, ok := r.e.ReadWindowForTest(f); !ok || w != 0 {
		t.Errorf("window %d, remembered %v after the refusal; want 0, true", w, ok)
	}
}

// Read-ahead keeps nothing in the store: the reads, prefetches and fills of
// a sequential read leave its key count unchanged, so a restart finds no
// window and relearns it from the next reads.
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

// Unbind waits for a consumer held mid-stream, and returns once it has.
func TestUnbindWaitsForAConsumerMidStream(t *testing.T) {
	r := newAhead(t, 2*aheadChunks, rigOpts{})
	f, want, blocks := r.layout(t, "unbind", 1, seg{held: true, chunks: aheadChunks}, seg{chunks: aheadChunks})
	held, releaseGet := r.holdGet(remote.Name(blocks[0]))
	for i := range 2 {
		r.read(t, f, int64(i)*aheadChunk, want[i*aheadChunk:(i+1)*aheadChunk])
	}
	within(t, "the prefetch never reached the store", held)

	joining := joins(r.e)
	unbound := make(chan error, 1)
	go func() { unbound <- r.e.Unbind(context.Background(), r.share.ID, false) }()
	waitJoin(t, joining, "work in flight")
	select {
	case err := <-unbound:
		t.Fatalf("Unbind returned %v while a consumer's prefetch was held", err)
	default:
	}
	close(releaseGet)
	if err := within(t, "Unbind did not return once the prefetch was released", unbound); err != nil {
		t.Errorf("Unbind = %v, want nil", err)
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
	const workers = 2
	r := newAhead(t, 5*(aheadChunks+2), rigOpts{fetchWorkers: workers})
	var files []entity.FileID
	var wants [][]byte
	var blocks []entity.BlockName
	for i := range 4 {
		f, want, bs := r.layout(t, "ahead"+string(rune('a'+i)), byte(1+i*8), seg{held: true, chunks: 2}, seg{chunks: aheadChunks})
		files, wants, blocks = append(files, f), append(wants, want), append(blocks, bs[0])
	}
	demand, _, _, _ := r.carvedFile(t, "demand", payload(4*kib, 100))

	order := &getOrder{got: make(chan struct{}, 16)}
	r.w.Inject(memory.Rule{Op: "get", When: order.record}, memory.Hold(0, closedChan()))
	releases := map[remote.Name]chan struct{}{}
	for _, b := range blocks {
		rel := make(chan struct{})
		releases[remote.Name(b)] = rel
		r.w.Inject(memory.Rule{Op: "get", Name: remote.Name(b)}, memory.Hold(0, rel))
	}
	t.Cleanup(func() {
		for _, rel := range releases {
			select {
			case <-rel:
			default:
				close(rel)
			}
		}
	})

	for i, f := range files {
		for c := range 2 {
			r.read(t, f, int64(c)*aheadChunk, wants[i][c*aheadChunk:(c+1)*aheadChunk])
		}
	}
	for range workers {
		within(t, "a prefetch never reached the store", order.got)
	}
	r.waitQueued(t, func(st queueDepth) bool { return st.speculation >= 4-workers })
	answered := r.readAsync(t, demand, 0, make([]byte, 4*kib))
	r.waitQueued(t, func(st queueDepth) bool { return st.demand >= 1 })

	first := order.list()[0]
	close(releases[first])
	within(t, "no get reached the store once a worker freed", order.got)
	if got := order.list(); got[workers] == first || slices.Contains(blocks, entity.BlockName(got[workers])) {
		t.Errorf("gets reached the store in order %v; want the demand read's after the %d prefetches", got, workers)
	}
	for _, rel := range releases {
		select {
		case <-rel:
		default:
			close(rel)
		}
	}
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
