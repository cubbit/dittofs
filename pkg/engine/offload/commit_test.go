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

// commitFaults is the metadata store's content view with a fault set on one
// Commit, the at'th from 1: fault runs in that call's place, over the store.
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
)

// failCommit fails the commit before it reaches the store.
func failCommit(context.Context, offload.Store, entity.BlockCommit) (entity.CommitResult, error) {
	return nil, errCommit
}

// loseCommitReply applies the commit and loses its reply.
func loseCommitReply(ctx context.Context, s offload.Store, bc entity.BlockCommit) (entity.CommitResult, error) {
	if _, err := s.Commit(ctx, bc); err != nil {
		return nil, err
	}
	return nil, errCommitLost
}

// abandonFirst abandons the block's intent, as another abandonment landing
// between the put and the commit would, and then commits.
func abandonFirst(ctx context.Context, s offload.Store, bc entity.BlockCommit) (entity.CommitResult, error) {
	if err := s.Abandon(ctx, bc.Namespace, []entity.BlockName{bc.Name}); err != nil {
		return nil, err
	}
	return s.Commit(ctx, bc)
}

// reportFaults is a share's journal handle whose first fail reports fail
// before they reach the journal.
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

// RFC 8 §6.3 (Commit, Mark), §6.8, E4: a pass commits each block it put and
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

// RFC 8 §6.3 O5, §6.8: the second of three blocks' commits fails, and the
// first and third are reported all the same, the second's extents left Dirty
// and its intent abandoned at once (O4). A report held back for the pass's
// end, or a failed block that stopped the blocks after it, fails a check.
func TestCommitFailureHoldsBackNoOtherBlock(t *testing.T) {
	f, c, id, _ := agedPass(t, enginetest.PutsOptions{}, 81, 3*carver.MinBlockTarget)
	plans := planning(c)
	c.d.Store = &commitFaults{Store: c.d.Store, at: 2, fault: failCommit}
	rs := offload.Run(t.Context(), c.d, c.p)

	if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, errCommit) {
		t.Fatalf("results %v, want the file Retry with the failed commit", rs)
	}
	if len(*plans) < 3 {
		t.Fatalf("%d plans, want three blocks or more", len(*plans))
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

// RFC 8 §6.3 O4, RFC 6 §7.6: an attempt given up past its put bound, every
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
		for n, err := range f.FS.Store.Blocks(f.Share.Namespace).Due(t.Context(), time.Now().Add(24*time.Hour)) {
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
// fingerprint, and each chunk's place in the block. A census dropped or cut
// at the conversion fails a field.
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
		if r := at[s.Ref.Chunk]; s.Loc.Position != r.Off || s.Loc.Length != r.Len {
			t.Errorf("chunk %x at [%d, +%d), want the stored range [%d, +%d)", s.Ref.Chunk, s.Loc.Position, s.Loc.Length, r.Off, r.Len)
		}
	}
}

// stampedOffers is a share's journal handle stamping each offered extent with
// a cut of its own, k+1 for the file's k'th, every other one unstamped, as
// snapshots would; it keeps what it offered.
type stampedOffers struct {
	offload.Offers
	offered []journal.Offer
}

func (o *stampedOffers) OffloadMany(ctx context.Context, files []journal.Capture, limit, widen int64, fn func(ctx context.Context, offers []journal.Offer, report func(id journal.FileID, offloaded []journal.Extent) error) error) error {
	return o.Offers.OffloadMany(ctx, files, limit, widen, func(ctx context.Context, offers []journal.Offer, report func(journal.FileID, []journal.Extent) error) error {
		for i := range offers {
			d := slices.Clone(offers[i].Dirty)
			for k := range d {
				d[k].Cut, d[k].Stamped = journal.SnapshotCut(k+1), k%2 == 0
			}
			offers[i].Dirty = d
		}
		o.offered = slices.Clone(offers)
		return fn(ctx, offers, report)
	})
}

// RFC 8 §6.3 ("Snapshot holds"), RFC 6 §6.5: each ref is born at the newest
// cut among the stamped extents under it, and an unstamped extent gives the
// zero cut. A born taken from the first extent alone, or from an unstamped
// one's cut, fails a ref.
func TestCommitBornIsTheOfferedCut(t *testing.T) {
	f := enginetest.New(t)
	_, id := f.File("a")
	const writes, each = 6, 128 << 10 // several extents under most chunks
	content := random(89, writes*each)
	for i := range writes {
		write(t, f, id, int64(i*each), content[i*each:(i+1)*each])
	}
	c := newCarving(t, f, 0, id)
	stamped := &stampedOffers{Offers: c.d.Offers}
	c.d.Offers = stamped
	f.Clock.Advance(maxAge)
	if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Done {
		t.Fatalf("results %v, want the file Done", rs)
	}
	if len(stamped.offered) != 1 || len(stamped.offered[0].Dirty) < 2 {
		t.Fatalf("offers %+v, want one file offered in several extents", stamped.offered)
	}
	dirty := stamped.offered[0].Dirty
	for _, s := range spans(t, f, id, int64(len(content))) {
		var want entity.SnapshotCut
		for _, d := range dirty {
			if d.Stamped && d.Extent.Off < s.Ref.End() && s.Ref.Offset < d.Extent.Off+d.Extent.Len {
				want = max(want, entity.SnapshotCut(d.Cut))
			}
		}
		if s.Ref.Born != want {
			t.Errorf("ref [%d, +%d) born %d, want the newest stamped cut under it, %d", s.Ref.Offset, s.Ref.Length, s.Ref.Born, want)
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

// RFC 8 §6.3 ("commit within K"), RFC 6 §5.2, E40: over 10⁴ 4 KiB refs an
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

// eventStore is the metadata store's content view adding "commit" to events
// at each Commit it passes through.
type eventStore struct {
	offload.Store
	events *[]string
}

func (s eventStore) Commit(ctx context.Context, bc entity.BlockCommit) (entity.CommitResult, error) {
	*s.events = append(*s.events, "commit")
	return s.Store.Commit(ctx, bc)
}

// RFC 8 §6.4: a block's commit runs under the guards of its files, taken in
// file-identity order and released once it lands, whatever order the pass
// lists them in. A commit outside the guards, or guards taken in the pass's
// order, fails a check.
func TestCommitHoldsTheFilesGuards(t *testing.T) {
	f := enginetest.New(t)
	_, a := f.File("a")
	_, b := f.File("b")
	const size = shortFile / 2
	write(t, f, a, 0, random(93, size))
	write(t, f, b, 0, random(94, size))
	ids := []entity.FileID{a, b}
	slices.SortFunc(ids, func(x, y entity.FileID) int { return -bytes.Compare(x[:], y[:]) })
	c := newCarving(t, f, 0, ids...) // listed against identity order
	var events []string
	c.d.Store = eventStore{Store: c.d.Store, events: &events}
	c.p.Guard = func(_ context.Context, files []entity.FileID) (func(), error) {
		if !slices.IsSortedFunc(files, func(x, y entity.FileID) int { return bytes.Compare(x[:], y[:]) }) || len(files) != 2 {
			t.Errorf("guards taken over %v, want both files in identity order", files)
		}
		events = append(events, "guard")
		return func() { events = append(events, "unlock") }, nil
	}
	f.Clock.Advance(maxAge)
	if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 2 || rs[0].Outcome != workqueue.Done || rs[1].Outcome != workqueue.Done {
		t.Fatalf("results %v, want both files Done", rs)
	}
	if want := []string{"guard", "commit", "unlock"}; !slices.Equal(events, want) {
		t.Errorf("events %v, want %v: the one block's commit under its files' guards", events, want)
	}
}

// RFC 8 §6.3 (Mark), §2.5, RFC 1 §1.3: a process crash between a block's
// commit and its report, over the real journal on a real directory, loses
// only the report: after the restart every byte is still Dirty and reads
// back, and a re-offer's commit finds every ref committed and reports it. A
// commit the crash undid, or a re-offer that left refs it found committed
// unreported, fails a check.
func TestCrashBetweenCommitAndMarkIsRecoveredByAReoffer(t *testing.T) {
	f, c, id, content := agedPass(t, enginetest.PutsOptions{}, 95, shortFile)
	c.d.Offers = &reportFaults{Offers: c.d.Offers, fail: 1} // the crash comes before the report reaches the journal
	if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || !errors.Is(rs[0].Err, errReport) {
		t.Fatalf("results %v, want the file Retry with its report lost", rs)
	}
	first := entity.BlockName(c.puts.Flow.Names()[0])
	f.Crash()
	stillDirty(t, f, id, content)

	again := newCarving(t, f, 0, id) // over the restarted process's handle
	f.Clock.Advance(maxAge)
	if rs := offload.Run(t.Context(), again.d, again.p); len(rs) != 1 || rs[0].Outcome != workqueue.Done || rs[0].Err != nil {
		t.Fatalf("after the restart: results %v, want the file Done", rs)
	}
	if got := f.Offloaded(id); !slices.Equal(got, whole(int64(len(content)))) {
		t.Errorf("Offloaded after the re-offer %v, want the whole file", got)
	}
	for _, s := range spans(t, f, id, int64(len(content))) {
		if s.Class != entity.Carved || s.Loc.Block != first {
			t.Errorf("span [%d, +%d) %v in block %x, want carved in the first block %x, committed before the crash", s.Offset, s.Length, s.Class, s.Loc.Block, first)
		}
	}
}
