package offload_test

import (
	"bytes"
	"context"
	"errors"
	"iter"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/engine/offload"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

// commitFaults is the metadata store's content view counting its Commits,
// with a fault set on one, the at'th from 1: fault runs in that call's
// place, over the store.
type commitFaults struct {
	offload.Store
	at    int
	fault func(ctx context.Context, s offload.Store, bc entity.BlockCommit) (entity.CommitResult, error)
	mu    sync.Mutex
	n     int
}

func (s *commitFaults) Commit(ctx context.Context, bc entity.BlockCommit) (entity.CommitResult, error) {
	s.mu.Lock()
	s.n++
	fire := s.n == s.at
	s.mu.Unlock()
	if fire {
		return s.fault(ctx, s.Store, bc)
	}
	return s.Store.Commit(ctx, bc)
}

var (
	errCommit     = errors.New("an injected failed commit")
	errCommitLost = errors.New("an injected lost commit reply")
	errReport     = errors.New("an injected failed report")
	errPass       = errors.New("an injected pass failure")
)

// failCommit fails the commit before it reaches the store.
func failCommit(context.Context, offload.Store, entity.BlockCommit) (entity.CommitResult, error) {
	return entity.CommitResult{}, errCommit
}

// loseCommitReply applies the commit and loses its reply.
func loseCommitReply(ctx context.Context, s offload.Store, bc entity.BlockCommit) (entity.CommitResult, error) {
	if _, err := s.Commit(ctx, bc); err != nil {
		return entity.CommitResult{}, err
	}
	return entity.CommitResult{}, errCommitLost
}

// abandonFirst abandons the block's intent, as another abandonment landing
// between the put and the commit would, and then commits.
func abandonFirst(ctx context.Context, s offload.Store, bc entity.BlockCommit) (entity.CommitResult, error) {
	if err := s.Abandon(ctx, bc.Namespace, []entity.BlockName{bc.Name}); err != nil {
		return entity.CommitResult{}, err
	}
	return s.Commit(ctx, bc)
}

// reportFaults is a share's journal handle whose first fail reports fail
// before they reach the journal. A pass reports from one goroutine, so fail
// needs no lock.
type reportFaults struct {
	offload.Offers
	fail int
}

func (o *reportFaults) OffloadMany(ctx context.Context, files []journal.Capture, limit, widen int64, fn func(ctx context.Context, offers []journal.Offer, report func(id journal.FileID, offloaded []journal.Extent) error) error) error {
	return o.Offers.OffloadMany(ctx, files, limit, widen, func(ctx context.Context, offers []journal.Offer, report func(journal.FileID, []journal.Extent) error) error {
		return fn(ctx, offers, func(id journal.FileID, xs []journal.Extent) error {
			if o.fail > 0 {
				o.fail--
				return errReport
			}
			return report(id, xs)
		})
	})
}

// whole is the one extent of a file of size bytes.
func whole(size int64) []entity.Extent { return []entity.Extent{{Length: size}} }

// spans is the covering lookup of file id over [0, size).
func spans(t *testing.T, f *enginetest.Fixture, id entity.FileID, size int64) []entity.Span {
	t.Helper()
	var out []entity.Span
	for s, err := range f.FS.Store.Content().Covering(t.Context(), f.Share.ID, id, 0, size) {
		if err != nil {
			t.Fatalf("covering lookup of %s: %v", id, err)
		}
		out = append(out, s)
	}
	return out
}

// planExtents is the merged extents of plans' refs of file id.
func planExtents(plans []carver.BlockPlan, id entity.FileID) []entity.Extent {
	var out []entity.Extent
	for _, pl := range plans {
		for _, r := range pl.Refs {
			if r.File == id {
				out = append(out, entity.Extent{Offset: r.Offset, Length: int64(r.Length)})
			}
		}
	}
	return entity.MergeExtents(out)
}

// RFC 8 §6.3 (Commit, Mark), §6.8: a pass commits each block it put and
// reports, as each lands, exactly the extents committed: every byte of the
// file is offloaded, each a carved ref of the block named by its put, the
// file is Done and no intent is left. A pass that put and did not commit, or
// committed and did not report, leaves the file Dirty.
func TestCommitReportsEveryCommittedExtent(t *testing.T) {
	f, c, id, content := agedPass(t, enginetest.PutsOptions{}, 80, 2*carver.MinBlockTarget+shortFile)
	rs := offload.Run(t.Context(), c.d, c.p)

	if len(rs) != 1 || rs[0].Outcome != workqueue.Done || rs[0].Err != nil {
		t.Fatalf("results %v, want the file Done", rs)
	}
	size := int64(len(content))
	if got := f.Offloaded(id); !slices.Equal(got, whole(size)) {
		t.Errorf("Offloaded %v, want the whole file %v", got, whole(size))
	}
	names := c.puts.Flow.Names()
	for _, s := range spans(t, f, id, size) {
		if s.Class != entity.Carved || !slices.Contains(names, remote.Name(s.Loc.Block)) {
			t.Errorf("span [%d, +%d) %v in block %x, want carved in one of the put blocks %x", s.Offset, s.Length, s.Class, s.Loc.Block, names)
		}
	}
	for _, n := range names {
		if intent, block := f.BlockRecords(entity.BlockName(n)); intent || !block {
			t.Errorf("block %x: intent %v, record %v; want its intent consumed and its record written", n, intent, block)
		}
	}
}

// RFC 8 §6.3, §6.8: the second of three blocks' commits fails, and the first
// and third are reported all the same, each as its commit lands, the
// second's extents left Dirty and its intent abandoned at once. A report held
// back for the pass's end, or a failed block that stopped the blocks after
// it, fails a check.
func TestCommitFailureHoldsBackNoOtherBlock(t *testing.T) {
	f, c, id, _ := agedPass(t, enginetest.PutsOptions{}, 81, 3*carver.MinBlockTarget)
	c.d.Store = &commitFaults{Store: c.d.Store, at: 2, fault: failCommit}
	// Each plan is planned once the plans before it landed: the third's
	// moment shows what the first's commit had reported by then.
	var before []entity.Extent
	plans := new([]carver.BlockPlan)
	offload.OnPlanned(&c.p, func(pl carver.BlockPlan) error {
		if len(*plans) == 2 {
			before = f.Offloaded(id)
		}
		*plans = append(*plans, pl)
		return nil
	})
	rs := offload.Run(t.Context(), c.d, c.p)

	if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, errCommit) {
		t.Fatalf("results %v, want the file Retry with the failed commit", rs)
	}
	if len(*plans) < 3 {
		t.Fatalf("%d plans, want three blocks or more", len(*plans))
	}
	if got, want := before, planExtents((*plans)[:1], id); !slices.Equal(got, want) {
		t.Errorf("Offloaded when the third block was planned %v, want the first block's extents %v", got, want)
	}
	others := slices.Concat((*plans)[:1], (*plans)[2:])
	if got, want := f.Offloaded(id), planExtents(others, id); !slices.Equal(got, want) {
		t.Errorf("Offloaded %v, want every block's extents but the second's, %v", got, want)
	}
	second := entity.BlockName(c.puts.Flow.Names()[1])
	if intent, block := f.BlockRecords(second); intent || !block {
		t.Errorf("the failed block %x: intent %v, record %v; want its intent abandoned into a retired record", second, intent, block)
	}
}

// RFC 8 §6.3 (Mark): a report that fails leaves its extents Dirty and fails
// the file, and the next pass's commit finds every ref already committed and
// reports it. A report error taken for success, or a commit refusing refs it
// finds committed, leaves a check failing.
func TestReportFailureLeavesTheExtentsDirty(t *testing.T) {
	f, c, id, content := agedPass(t, enginetest.PutsOptions{}, 82, shortFile)
	c.d.Offers = &reportFaults{Offers: c.d.Offers, fail: 1}
	rs := offload.Run(t.Context(), c.d, c.p)

	if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, errReport) {
		t.Fatalf("results %v, want the file Retry with the failed report", rs)
	}
	stillDirty(t, f, id, content)
	size := int64(len(content))
	for _, s := range spans(t, f, id, size) {
		if s.Class != entity.Carved {
			t.Errorf("span [%d, +%d) %v after the failed report, want carved: the commit landed", s.Offset, s.Length, s.Class)
		}
	}

	if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Done || rs[0].Err != nil {
		t.Fatalf("second pass: results %v, want the file Done", rs)
	}
	if got := f.Offloaded(id); !slices.Equal(got, whole(size)) {
		t.Errorf("Offloaded after the second pass %v, want the whole file", got)
	}
}

// RFC 8 §6.3 (Commit), RFC 6 §4.1: an all-zero stretch records no intent and
// puts nothing; its zero refs commit in one zero-ref commit, the file's
// extents are reported and read back as zero refs. A zero ref put as a
// block, or a zero-ref plan never committed, fails a check.
func TestAllZeroStretchCommitsZeroRefsAlone(t *testing.T) {
	f := enginetest.New(t)
	_, id := f.File("a")
	const size = shortFile
	write(t, f, id, 0, make([]byte, size))
	c := newCarving(t, f, 0, id)
	in := recordIntents(c)
	commits := &commitFaults{Store: c.d.Store} // no fault set: it only counts
	c.d.Store = commits
	f.Clock.Advance(maxAge)
	rs := offload.Run(t.Context(), c.d, c.p)

	if len(rs) != 1 || rs[0].Outcome != workqueue.Done || rs[0].Err != nil {
		t.Fatalf("results %v, want the file Done", rs)
	}
	if got := in.all(); len(got) != 0 {
		t.Errorf("%d intents recorded, want none for zero refs", len(got))
	}
	if got := c.puts.Flow.Names(); len(got) != 0 {
		t.Errorf("Upload called for %x, want nothing put", got)
	}
	if commits.n != 1 {
		t.Errorf("%d commits, want the one zero-ref commit", commits.n)
	}
	if got := f.Offloaded(id); !slices.Equal(got, whole(size)) {
		t.Errorf("Offloaded %v, want the whole file", got)
	}
	for _, s := range spans(t, f, id, size) {
		if s.Class != entity.Carved || !s.Ref.IsZeroRef() {
			t.Errorf("span [%d, +%d) %v, zero %v; want a carved zero ref", s.Offset, s.Length, s.Class, s.Ref.IsZeroRef())
		}
	}
}

// RFC 8 §6.3 (Commit), §6.6: an intent abandoned between the put and the
// commit refuses the commit as ErrNoIntent; the attempt is abandoned, its
// content left Dirty, and the next pass offloads it under a new name. A
// commit that recorded the block with no intent would leave a block an
// abandonment already made deletable.
func TestCommitWithItsIntentGoneIsReoffered(t *testing.T) {
	f, c, id, content := agedPass(t, enginetest.PutsOptions{}, 83, shortFile)
	store := c.d.Store
	c.d.Store = &commitFaults{Store: store, at: 1, fault: abandonFirst}
	rs := offload.Run(t.Context(), c.d, c.p)

	if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, metadata.ErrNoIntent) {
		t.Fatalf("results %v, want the file Retry with ErrNoIntent", rs)
	}
	stillDirty(t, f, id, content)

	if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Done || rs[0].Err != nil {
		t.Fatalf("second pass: results %v, want the file Done", rs)
	}
	names := c.puts.Flow.Names()
	if len(names) != 2 || names[0] == names[1] {
		t.Fatalf("Upload called for %x, want two attempts under two names", names)
	}
	for _, s := range spans(t, f, id, int64(len(content))) {
		if s.Loc.Block != entity.BlockName(names[1]) {
			t.Errorf("span [%d, +%d) in block %x, want the second attempt's %x", s.Offset, s.Length, s.Loc.Block, names[1])
		}
	}
}

// RFC 8 §6.3, RFC 6 §7.6: an attempt given up past its put bound, every
// try's reply lost after the store kept the object, has its intent abandoned
// at once, with the shard's epoch unchanged: the intent is gone and the
// block's record is retired, so its object is due for deletion. An intent
// left for the epoch to supersede keeps the object for the primary's tenure.
func TestAbandonedAttemptAbandonsItsIntent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, c, id, content := agedPass(t, enginetest.PutsOptions{}, 84, shortFile)
		c.puts.Remote.Inject(memory.Rule{Op: "put"}, memory.Lose())
		rs := offload.Run(t.Context(), c.d, c.p)

		if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || rs[0].Err == nil {
			t.Fatalf("results %v, want the file Retry with the failed put", rs)
		}
		stillDirty(t, f, id, content)
		names := c.puts.Flow.Names()
		if len(names) != 1 || len(objects(t, c.puts.Remote)) != 1 {
			t.Fatalf("Upload called for %x, store holds %d; want one attempt whose object landed", names, len(objects(t, c.puts.Remote)))
		}
		name := entity.BlockName(names[0])
		if intent, block := f.BlockRecords(name); intent || !block {
			t.Fatalf("block %x: intent %v, record %v; want its intent abandoned into a retired record", name, intent, block)
		}
		due := false
		const pastPutBound = 24 * time.Hour // longer than any put bound the store applies
		for n, err := range f.FS.Store.Blocks(f.Share.Namespace).Due(t.Context(), time.Now().Add(pastPutBound)) {
			if err != nil {
				t.Fatalf("Due: %v", err)
			}
			due = due || n == name
		}
		if !due {
			t.Errorf("block %x is not due for deletion once its put bound passes", name)
		}
	})
}

// RFC 16 §4.1, RFC 8 §6.3 (Commit): a commit applied with its reply lost
// leaves its refs and its object both present, whatever the pass then does:
// its abandon finds the intent consumed, and the next pass's commit finds the
// refs committed and reports them. An abandon that retired the block under
// live refs would lose the file's content.
func TestCommitWithItsReplyLostKeepsRefAndObject(t *testing.T) {
	f, c, id, content := agedPass(t, enginetest.PutsOptions{}, 85, shortFile)
	c.d.Store = &commitFaults{Store: c.d.Store, at: 1, fault: loseCommitReply}
	rs := offload.Run(t.Context(), c.d, c.p)

	if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, errCommitLost) {
		t.Fatalf("results %v, want the file Retry with the lost reply", rs)
	}
	first := entity.BlockName(c.puts.Flow.Names()[0])
	check := func(when string) {
		t.Helper()
		if !slices.Contains(objects(t, c.puts.Remote), remote.Name(first)) {
			t.Errorf("%s: the store lost block %x", when, first)
		}
		for _, s := range spans(t, f, id, int64(len(content))) {
			if s.Class != entity.Carved || s.Loc.Block != first {
				t.Errorf("%s: span [%d, +%d) %v in block %x, want carved in %x", when, s.Offset, s.Length, s.Class, s.Loc.Block, first)
			}
		}
	}
	check("after the lost reply")

	if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Done || rs[0].Err != nil {
		t.Fatalf("second pass: results %v, want the file Done", rs)
	}
	check("after the next pass")
	if got := f.Offloaded(id); !slices.Equal(got, whole(int64(len(content)))) {
		t.Errorf("Offloaded %v, want the whole file", got)
	}
}

// RFC 8 §6.3 (Commit), §6.8: one block carrying two files' chunks commits
// once and reports each file's share at that commit. A report of the first
// file alone leaves the second Dirty.
func TestBlockOfTwoFilesReportsBoth(t *testing.T) {
	f := enginetest.New(t)
	_, a := f.File("a")
	_, b := f.File("b")
	const size = shortFile / 2
	write(t, f, a, 0, random(86, size))
	write(t, f, b, 0, random(87, size))
	c := newCarving(t, f, 0, a, b)
	f.Clock.Advance(maxAge)
	rs := offload.Run(t.Context(), c.d, c.p)

	if len(rs) != 2 {
		t.Fatalf("%d results, want one per file", len(rs))
	}
	if names := c.puts.Flow.Names(); len(names) != 1 {
		t.Fatalf("Upload called for %x, want one block for both files", names)
	}
	for i, id := range []entity.FileID{a, b} {
		if rs[i].Outcome != workqueue.Done || rs[i].Err != nil {
			t.Errorf("file %d: %v, %v; want Done", i, rs[i].Outcome, rs[i].Err)
		}
		if got := f.Offloaded(id); !slices.Equal(got, whole(size)) {
			t.Errorf("file %d: Offloaded %v, want the whole file", i, got)
		}
	}
}

// recordedPuts is the put ports keeping each put they build.
type recordedPuts struct {
	offload.Puts
	mu  sync.Mutex
	got []offload.Put
}

func (p *recordedPuts) NewPut(ns entity.NamespaceID, store syncer.StoreID, name remote.Name, nonce [16]byte,
	pin transform.Attempt, src iter.Seq2[remote.Chunk, error]) (offload.Put, error) {
	put, err := p.Puts.NewPut(ns, store, name, nonce, pin, src)
	if err == nil {
		p.mu.Lock()
		p.got = append(p.got, put)
		p.mu.Unlock()
	}
	return put, err
}

// RFC 8 §6.3 (Commit), RFC 6 §2.3: the block's record carries the census its
// stored put answered, each transform's ID, version and material with its
// fingerprint, each chunk's place in the block, and the block's size, the
// stored object's. A census dropped or cut at the conversion, or a size
// short of the object, fails a field.
func TestCommitRecordsTheStoredCensus(t *testing.T) {
	f, c, id, content := agedPass(t, enginetest.PutsOptions{Encrypt: true}, 88, shortFile)
	puts := &recordedPuts{Puts: c.d.Puts}
	c.d.Puts = puts
	if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Done {
		t.Fatalf("results %v, want the file Done", rs)
	}
	if len(puts.got) != 1 {
		t.Fatalf("%d puts built, want one", len(puts.got))
	}
	ranges, census := puts.got[0].Stored()
	if len(census) == 0 || len(census[0].Material) == 0 {
		t.Fatalf("census %+v, want the data key's encryption", census)
	}
	at := map[entity.ChunkHash]remote.Range{}
	for _, r := range ranges {
		at[r.Hash] = r.Range
	}
	var start remote.Cursor
	const listed = 2 // the one block, and room to see a second
	objs, _, _, err := c.puts.Remote.List(t.Context(), start, listed)
	if err != nil || len(objs) != 1 {
		t.Fatalf("objects %v, %v; want the one block", objs, err)
	}
	for _, s := range spans(t, f, id, int64(len(content))) {
		encs := s.Loc.Encodings
		if len(encs) != len(census) {
			t.Fatalf("span [%d, +%d): %d encodings, want the census's %d", s.Offset, s.Length, len(encs), len(census))
		}
		for i, e := range census {
			g := encs[i]
			if g.Transform != uint16(e.ID) || g.Version != e.Version || g.Applied != e.Applied || len(g.Material) != len(e.Material) {
				t.Fatalf("encoding %d %+v, want the census's %+v", i, g, e)
			}
			for k, m := range e.Material {
				if g.Material[k] != (entity.MaterialRef{Kind: m.Kind, ID: m.ID, Fingerprint: m.Fingerprint}) {
					t.Errorf("encoding %d material %d %+v, want %+v", i, k, g.Material[k], m)
				}
			}
		}
		if s.Loc.BlockSize != objs[0].Size {
			t.Errorf("a block of %d bytes recorded, want the %d stored", s.Loc.BlockSize, objs[0].Size)
		}
		if r := at[s.Ref.Chunk]; s.Loc.Position != r.Off || s.Loc.Length != r.Len {
			t.Errorf("chunk %x at [%d, +%d), want the stored range [%d, +%d)", s.Ref.Chunk, s.Loc.Position, s.Loc.Length, r.Off, r.Len)
		}
	}
}

// RFC 8 §6.3, §6.1.1, RFC 2 §5.4: a young file under a block target leaves
// its chunks in the held last plan and its tail held at its end, and is Done,
// nothing put or reported and every byte Dirty; once it ages, the next pass
// offloads it whole. A held plan or tail read as a failure would back the
// file off and count it.
func TestHeldLastPlanLeavesTheFileDone(t *testing.T) {
	f := enginetest.New(t)
	_, id := f.File("a")
	const size = maxChunk + maxChunk/4 // past Max, so chunks are cut before the held tail
	content := random(90, size)
	write(t, f, id, 0, content)
	c := newCarving(t, f, 0, id)
	rs := offload.Run(t.Context(), c.d, c.p)

	if len(rs) != 1 || rs[0].Outcome != workqueue.Done || rs[0].Err != nil {
		t.Fatalf("young: results %v, want the file Done with its last plan and tail held", rs)
	}
	if len(c.chunks) == 0 || last(c.chunks) == size {
		t.Fatalf("young: chunks %v, want some cut and a tail held before %d", extents(c.chunks), size)
	}
	if got := c.puts.Flow.Names(); len(got) != 0 {
		t.Errorf("young: Upload called for %x, want nothing put: every chunk is in the held plan", got)
	}
	stillDirty(t, f, id, content)

	f.Clock.Advance(maxAge)
	if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Done || rs[0].Err != nil {
		t.Fatalf("aged: results %v, want the file Done", rs)
	}
	if got := f.Offloaded(id); !slices.Equal(got, whole(size)) {
		t.Errorf("aged: Offloaded %v, want the whole file", got)
	}
}

// RFC 8 §6.3 ("commit within K"), RFC 6 §5.2: over 10⁴ 4 KiB refs an
// overwrite hides, with K forced small, the pass closes a block per chunk
// and no transaction writes more than K keys. A commit landing between the
// first plan and its commit splits a ref under it, so that commit meets more
// than it planned for: it applies nothing of the file, which stays Dirty
// there, and the next pass carves those bytes again from a new covering
// lookup, within K, and offloads them. A commit past K, or a file reported
// for refs the commit left out, fails a check.
func TestCommitWithinKReoffersWhatAPlanCannotFit(t *testing.T) {
	const most = 16 // the refs one chunk's commit may replace
	f, counts := enginetest.NewWithCountedBatches(t, enginetest.FloorEntries+(most-1)*budgetReplaced, enginetest.WithHeapSlack(64<<20))
	_, id := f.File("a")
	const refs, refLen = 10_000, 4 << 10
	const size = refs * refLen
	write(t, f, id, 0, random(91, size))
	if err := f.E.CommitExistence(t.Context(), f.Share.ID, id); err != nil {
		t.Fatalf("commit existence: %v", err)
	}
	ones := make([]entity.Extent, refs)
	for i := range ones {
		ones[i] = entity.ExtentOf(int64(i*refLen), int64((i+1)*refLen))
	}
	zeroRefs(t, f, id, ones...)
	write(t, f, id, 0, random(92, size))

	c := newCarving(t, f, 0, id)
	b := c.d.Store.Budget()
	if got := (b.K - b.NewRef - b.Block - b.File) / b.Replaced; got != most {
		t.Fatalf("K %d lets a chunk replace %d refs, want %d", b.K, got, most)
	}
	var split entity.Extent
	offload.OnPlanned(&c.p, func(pl carver.BlockPlan) error {
		if !split.IsEmpty() {
			return nil
		}
		// A newer commit cuts the first ref under the plan into pieces.
		const pieces = 64
		at := pl.Refs[0].Offset / refLen * refLen
		split = entity.ExtentOf(at, at+refLen)
		es := make([]entity.Extent, pieces)
		for i := range es {
			es[i] = entity.ExtentOf(at+int64(i*refLen/pieces), at+int64((i+1)*refLen/pieces))
		}
		for i := 0; i < pieces; i += 2 { // two a commit, each cutting the ref
			zeroRefsAt(t, f, id, entity.VersionOf(2), es[i:i+2]...)
		}
		return nil
	})
	f.Clock.Advance(maxAge)
	counts.TakeUpdates()
	rs := offload.Run(t.Context(), c.d, c.p)

	if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || rs[0].Err != nil {
		t.Fatalf("first pass: results %v, want the file Retry with no error: the plan it could not fit is unreported", rs)
	}
	if u := counts.TakeUpdates(); u.MostWrites > b.K {
		t.Errorf("first pass: a transaction wrote %d keys, over K %d", u.MostWrites, b.K)
	}
	got := f.Offloaded(id)
	for _, e := range got {
		if e.Overlaps(split) {
			t.Fatalf("Offloaded %v covers the split ref %v, want the plan over it left Dirty", got, split)
		}
	}
	if len(got) == 0 {
		t.Fatalf("nothing offloaded, want every plan but the one over the split ref")
	}

	offload.OnPlanned(&c.p, nil)
	c.chunks = nil
	if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Done || rs[0].Err != nil {
		t.Fatalf("second pass: results %v, want the file Done", rs)
	}
	if u := counts.TakeUpdates(); u.MostWrites > b.K {
		t.Errorf("second pass: a transaction wrote %d keys, over K %d", u.MostWrites, b.K)
	}
	for _, ch := range c.chunks {
		if keys := ch.Keys + b.Block + b.File; keys > b.K {
			t.Errorf("re-offered chunk [%d, +%d) commits %d keys, over K %d", ch.Offset, ch.Length, keys, b.K)
		}
	}
	if got := f.Offloaded(id); !slices.Equal(got, whole(size)) {
		t.Errorf("Offloaded after the second pass %v, want the whole file", got)
	}
}

// RFC 8 §6.3 (Mark), §2.5, RFC 1 §1.3: a process crash right after a pass,
// over the real journal on a real directory, keeping no write it had not
// synced, loses no byte: every byte either stays marked offloaded or is
// Dirty again and reads back, and a re-offer's commit finds the refs the
// pass committed and reports them. A crash that kept a write it had not
// synced, or a re-offer that left refs it found committed unreported, fails
// a check.
func TestCrashAfterThePassLosesNoByte(t *testing.T) {
	f, c, id, content := agedPass(t, enginetest.PutsOptions{}, 95, shortFile)
	if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Done {
		t.Fatalf("results %v, want the file Done", rs)
	}
	first := entity.BlockName(c.puts.Flow.Names()[0])
	f.Crash()

	// The journal syncs no mark inside the pass, so the crash loses them all
	// and the re-offer below has the committed refs to find.
	if got := f.Offloaded(id); len(got) != 0 {
		t.Fatalf("precondition: Offloaded after the crash %v, want every mark lost with the unsynced writes, so the re-offer has refs to find", got)
	}
	size := int64(len(content))
	got := make([]byte, size)
	if n, err := f.E.Read(t.Context(), f.Share.ID, id, 0, got); err != nil || !bytes.Equal(got[:n], content) {
		t.Fatalf("read back after the crash %d bytes, %v; want the %d bytes written", n, err, size)
	}
	again := newCarving(t, f, 0, id) // over the restarted process's handle
	f.Clock.Advance(maxAge)
	if rs := offload.Run(t.Context(), again.d, again.p); len(rs) != 1 || rs[0].Outcome != workqueue.Done || rs[0].Err != nil {
		t.Fatalf("after the restart: results %v, want the file Done", rs)
	}
	if got := f.Offloaded(id); !slices.Equal(got, whole(size)) {
		t.Errorf("Offloaded after the re-offer %v, want the whole file", got)
	}
	for _, s := range spans(t, f, id, size) {
		if s.Class != entity.Carved || s.Loc.Block != first {
			t.Errorf("span [%d, +%d) %v in block %x, want carved in the first block %x, committed before the crash", s.Offset, s.Length, s.Class, s.Loc.Block, first)
		}
	}
}

// cancelOnCommit is the metadata store's content view whose Commit ends the
// pass's context instead, as a deadline passing there would, and whose
// Abandon fails on an ended context, as a store reached over a network does:
// the local store reads the context only on a conflict, so without the fault
// an abandon under the ended context would pass unseen.
type cancelOnCommit struct {
	offload.Store
	cancel context.CancelFunc
}

func (s cancelOnCommit) Commit(ctx context.Context, _ entity.BlockCommit) (entity.CommitResult, error) {
	s.cancel()
	return entity.CommitResult{}, ctx.Err()
}

func (s cancelOnCommit) Abandon(ctx context.Context, ns entity.NamespaceID, names []entity.BlockName) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Store.Abandon(ctx, ns, names)
}

// RFC 8 §6.3: an attempt failed by its context's end is abandoned all the
// same, its intent gone and its block's record retired at once. An abandon
// run under the ended context fails with it and leaves the intent for the
// shard's epoch.
func TestAttemptEndedByItsContextIsAbandoned(t *testing.T) {
	f, c, id, content := agedPass(t, enginetest.PutsOptions{}, 96, shortFile)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.d.Store = cancelOnCommit{Store: c.d.Store, cancel: cancel}
	if rs := offload.Run(ctx, c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, context.Canceled) {
		t.Fatalf("results %v, want the file Retry with the ended context", rs)
	}
	stillDirty(t, f, id, content)
	name := entity.BlockName(c.puts.Flow.Names()[0])
	if intent, block := f.BlockRecords(name); intent || !block {
		t.Errorf("block %x: intent %v, record %v; want its intent abandoned into a retired record", name, intent, block)
	}
}

// RFC 8 §6.3: a pass that fails after a file's every block committed and was
// reported still ends that file Done; the file the failure caught is Retry
// with it. A pass failure handed to every file would back off a file whose
// content is all offloaded.
func TestPassFailureLeavesReportedFilesDone(t *testing.T) {
	f := enginetest.New(t)
	_, a := f.File("a")
	_, b := f.File("b")
	const size = 2 * carver.MinBlockTarget
	write(t, f, a, 0, random(97, size))
	write(t, f, b, 0, random(98, size))
	c := newCarving(t, f, 0, a, b)
	fired := false
	offload.OnPlanned(&c.p, func(pl carver.BlockPlan) error {
		if !slices.ContainsFunc(pl.Refs, func(r carver.ChunkInfo) bool { return r.File == a }) {
			fired = true
			return errPass // the first plan past a's last
		}
		return nil
	})
	f.Clock.Advance(maxAge)
	rs := offload.Run(t.Context(), c.d, c.p)

	if !fired || len(rs) != 2 {
		t.Fatalf("failure fired %v, %d results; want it fired on a plan of b alone, and 2 results", fired, len(rs))
	}
	if rs[0].Outcome != workqueue.Done || rs[0].Err != nil {
		t.Errorf("file a: %v, %v; want Done, all its blocks committed before the failure", rs[0].Outcome, rs[0].Err)
	}
	if got := f.Offloaded(a); !slices.Equal(got, whole(size)) {
		t.Errorf("file a: Offloaded %v, want the whole file", got)
	}
	if rs[1].Outcome != workqueue.Retry || !errors.Is(rs[1].Err, errPass) {
		t.Errorf("file b: %v, %v; want Retry with the pass's failure", rs[1].Outcome, rs[1].Err)
	}
}

// RFC 8 §6.3, RFC 1 §3.3: files whose offer the limit cut are Retry: the
// first file's offer ends at the limit, and the file after it, offered in
// capture order, is offered nothing, so every byte it was offered is
// reported. Read as Done, it would leave the queue with dirty bytes never
// offered. A pass that never reaches the limit ends its files Done.
func TestOfferCutByTheLimitIsRetry(t *testing.T) {
	f := enginetest.New(t)
	_, a := f.File("a")
	_, b := f.File("b")
	const size, limit = 3 * carver.MinBlockTarget, 2 * carver.MinBlockTarget
	write(t, f, a, 0, random(99, size))
	write(t, f, b, 0, random(100, shortFile))
	c := newCarving(t, f, limit, a, b)
	var offered []journal.Offer
	c.p.Register = func(offers []journal.Offer) func() {
		offered = slices.Clone(offers)
		return func() {}
	}
	f.Clock.Advance(maxAge)
	rs := offload.Run(t.Context(), c.d, c.p)

	if len(offered) != 2 || offered[0].ID != journal.NewFileID(a) || offered[1].ID != journal.NewFileID(b) || len(offered[1].Dirty) != 0 {
		t.Fatalf("offers %+v, want a's then b's, b's with no dirty extent: the limit was spent on a", offered)
	}

	if len(rs) != 2 {
		t.Fatalf("%d results, want 2", len(rs))
	}
	for i, r := range rs {
		if r.Outcome != workqueue.Retry || r.Err != nil {
			t.Errorf("file %d: %v, %v; want Retry with no error: its offer was cut at the limit", i, r.Outcome, r.Err)
		}
	}
	if got := f.Offloaded(a); len(got) != 1 || got[0].Offset != 0 || got[0].End() > limit {
		t.Errorf("file a: Offloaded %v, want a prefix within the limit %d", got, limit)
	}
	if got := f.Offloaded(b); len(got) != 0 {
		t.Errorf("file b: Offloaded %v, want nothing: the limit was spent before it", got)
	}
}

// RFC 8 §6.3: a pass whose offered bytes stay under the limit ends each file
// Done once every byte is reported. A limit read as spent below it would end
// every limited pass Retry.
func TestOfferUnderTheLimitIsDone(t *testing.T) {
	const size, limit = 2 * carver.MinBlockTarget, 4 * carver.MinBlockTarget
	f := enginetest.New(t)
	_, id := f.File("a")
	write(t, f, id, 0, random(101, size))
	c := newCarving(t, f, limit, id)
	f.Clock.Advance(maxAge)
	if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Done || rs[0].Err != nil {
		t.Fatalf("results %v, want the file Done: its bytes never reached the limit %d", rs, limit)
	}
	if got := f.Offloaded(id); !slices.Equal(got, whole(size)) {
		t.Errorf("Offloaded %v, want the whole file", got)
	}
}

// hangingAbandon is the metadata store's content view whose Commit fails and
// whose Abandon answers only once its context ends, as a store a partition
// cut off does, or once the test gives up and closes release.
type hangingAbandon struct {
	offload.Store
	release chan struct{}
}

func (hangingAbandon) Commit(context.Context, entity.BlockCommit) (entity.CommitResult, error) {
	return entity.CommitResult{}, errCommit
}

func (h hangingAbandon) Abandon(ctx context.Context, _ entity.NamespaceID, _ []entity.BlockName) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-h.release:
		return errAbandonReleased
	}
}

var errAbandonReleased = errors.New("an abandon the test released past its backstop")

// RFC 8 §6.3 O1: an abandon over a store that answers nothing ends at its
// own bound, and the pass returns Retry with both failures. An abandon with no bound past the pass's context never
// returns, and the pass is still running at the backstop.
func TestAbandonEndsAtItsBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, c, _, _ := agedPass(t, enginetest.PutsOptions{}, 102, shortFile)
		release := make(chan struct{})
		c.d.Store = hangingAbandon{Store: c.d.Store, release: release}
		done := make(chan []workqueue.Result, 1)
		go func() { done <- offload.Run(t.Context(), c.d, c.p) }()
		var rs []workqueue.Result
		const backstop = time.Minute // on the bubble's clock, past any bound the abandon has
		select {
		case rs = <-done:
		case <-time.After(backstop):
			close(release) // so the pass ends and the fixture can close
			<-done
			t.Fatalf("the pass still waits on its abandon after %v", backstop)
		}

		if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, errCommit) || !errors.Is(rs[0].Err, context.DeadlineExceeded) {
			t.Fatalf("results %v, want the file Retry with the failed commit and the abandon's bound", rs)
		}
	})
}
