package metadata

import (
	"context"
	"errors"
	"iter"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
)

const mib = 1 << 20

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }

// storeTimeLead bounds how far store time runs ahead of a clock that does
// not move: a nanosecond per transaction, so each one's time is later.
const storeTimeLead = time.Microsecond

// storeTimeAt reports whether got is the store time a transaction took when
// the clock read want, plus any duration added to both.
func storeTimeAt(got, want time.Time) bool {
	return !got.Before(want) && got.Sub(want) < storeTimeLead
}

// cfix is one share with a namespace, on a store whose clock the test moves.
type cfix struct {
	t     testing.TB
	s     *Store
	clk   *clock
	share entity.ShareID
	ns    entity.NamespaceID
	seq   byte
}

func newContentFix(t testing.TB, wrap func(kv.KV) kv.KV) *cfix {
	return newContentFixWith(t, badgerkv.Options{}, wrap)
}

// newContentFixWith is newContentFix over a store opened with opts, its
// clock the fixture's.
func newContentFixWith(t testing.TB, opts badgerkv.Options, wrap func(kv.KV) kv.KV) *cfix {
	clk := &clock{t: time.Unix(1_800_000_000, 0)}
	opts.Clock = clk.now
	db, err := badgerkv.Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return newContentFixOver(t, db, clk, wrap)
}

// newContentFixOver is newContentFix over db, whose clock is clk's.
func newContentFixOver(t testing.TB, db kv.KV, clk *clock, wrap func(kv.KV) kv.KV) *cfix {
	store := db
	if wrap != nil {
		store = wrap(db)
	}
	return newContentFixOn(t, store, clk)
}

// newContentFixOn is newContentFix over store, whose clock is clk's, nil
// when the test never moves it.
func newContentFixOn(t testing.TB, store kv.KV, clk *clock) *cfix {
	ctx := context.Background()
	if err := Init(ctx, store, uuid.New()); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	f := &cfix{t: t, s: s, clk: clk, share: newShare(t, s)}
	if err := s.kv.View(ctx, func(r kv.Reader) error {
		b, err := r.Get(namespacesKey(f.share))
		if err != nil {
			return err
		}
		n, err := decodeNamespaces(b)
		f.ns = n.Namespaces[0].Namespace
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

// file writes a regular file of the given size directly, with its one
// entry in the share's root: the existence commit that would set the size
// is the write path's.
func (f *cfix) file(size int64) entity.FileID {
	id := entity.NewFileID()
	x := entity.File{ID: id, Share: f.share, Type: entity.Regular, Number: 99, Size: size, Nlink: 1, Version: entity.VersionOf(1)}
	if err := f.s.kv.Update(context.Background(), func(tx kv.Txn) error {
		if err := putFile(tx, entity.JournalVersion{}, x); err != nil {
			return err
		}
		key, root, err := f.entryOf(tx, id)
		if err != nil {
			return err
		}
		if err := tx.Set(key, encodeEntry(entity.Entry{Parent: root, Name: []byte(id.String()), Child: id, Type: x.Type, Number: x.Number})); err != nil {
			return err
		}
		return chargeFile(tx, f.share, nil, &x)
	}); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// entryOf is the key of the entry file writes for id, named by the ID, in
// the share's root, and the root's ID.
func (f *cfix) entryOf(r kv.Reader, id entity.FileID) ([]byte, entity.FileID, error) {
	sh, err := shareIn(r, f.share)
	if err != nil {
		return nil, sh.Root, err
	}
	b, err := f.s.bound(r, f.share)
	if err != nil {
		return nil, sh.Root, err
	}
	key, err := b.entryKeyFor(f.share, sh.Root, []byte(id.String()))
	return key, sh.Root, err
}

func (f *cfix) name() entity.BlockName {
	f.seq++
	return entity.BlockName{0: 0xB1, 31: f.seq}
}

// refs reads every ref of a file, in offset order, and fails the test if
// any two overlap: refs of one file tile what is carved.
func (f *cfix) refs(file entity.FileID) []entity.ChunkRef {
	f.t.Helper()
	var out []entity.ChunkRef
	_ = f.s.kv.View(context.Background(), func(r kv.Reader) error {
		pre := refsPrefix(f.share, file)
		for row, err := range r.Scan(pre, nil) {
			if err != nil {
				return err
			}
			off, _ := startOf(pre, row.Key)
			c, err := decodeRef(file, off, row.Value)
			if err != nil {
				return err
			}
			if n := len(out); n > 0 && out[n-1].End() > c.Offset {
				f.t.Errorf("refs overlap: %+v and %+v", out[n-1], c)
			}
			out = append(out, c)
		}
		return nil
	})
	return out
}

// due moves a retired block's trash time to now.
func (f *cfix) due(name entity.BlockName) {
	f.t.Helper()
	blk, _ := f.block(name)
	old := blk.NotBefore
	blk.NotBefore = f.clk.now().Add(-time.Second)
	rows(f.t, f.s, blockKey(f.ns, name), encodeBlock(blk), retiredKey(f.ns, blk.NotBefore, name), encodeEmpty())
	if err := f.s.kv.Update(context.Background(), func(tx kv.Txn) error { return tx.Delete(retiredKey(f.ns, old, name)) }); err != nil {
		f.t.Fatal(err)
	}
}

func chunk(b byte) entity.ChunkHash { return entity.ChunkHash{0: 0xC0, 31: b} }

func ref(off, length int64, h entity.ChunkHash, oldest, newest uint64) entity.ChunkRef {
	return entity.ChunkRef{Offset: off, Length: length, Chunk: h, Oldest: entity.VersionOf(oldest), Newest: entity.VersionOf(newest)}
}

// checkRefsRead fails when a commit accepted a ref that reads refuse: decodeRef
// must accept every ref a commit accepts, since a commit writes a ref before any
// read of it.
func (f *cfix) checkRefsRead(file entity.FileID, refs []entity.ChunkRef) {
	f.t.Helper()
	for _, r := range refs {
		if _, err := decodeRef(file, r.Offset, encodeRef(r)); err != nil {
			f.t.Errorf("commit accepted a ref that reads refuse: offset %d skip %d length %d: %v", r.Offset, r.Skip, r.Length, err)
		}
	}
}

// commit records a put intent and commits a block carrying chunks, with
// refs for one file, failing unless the commit applied them: a commit left
// out at a small K would leave the test with no refs to check.
func (f *cfix) commit(file entity.FileID, chunks []ChunkAt, refs ...entity.ChunkRef) (entity.BlockName, CommitResult) {
	f.t.Helper()
	name := f.name()
	res, err := f.tryCommit(name, file, chunks, refs...)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, applied := res.Files[file]; len(refs) > 0 && !applied {
		f.t.Fatalf("commit of %d refs reported nothing for file %s: left out at K %d, refused or released", len(refs), file, f.s.k)
	}
	return name, res
}

func (f *cfix) tryCommit(name entity.BlockName, file entity.FileID, chunks []ChunkAt, refs ...entity.ChunkRef) (CommitResult, error) {
	return f.tryCommitEncoded(name, file, nil, chunks, refs...)
}

// tryCommitEncoded is tryCommit of a block whose put reported encs.
func (f *cfix) tryCommitEncoded(name entity.BlockName, file entity.FileID, encs []entity.Encoding, chunks []ChunkAt, refs ...entity.ChunkRef) (CommitResult, error) {
	ctx := context.Background()
	c := f.s.Content()
	if err := c.Intend(ctx, f.ns, name, Intent{Domain: DomainShard}); err != nil && !errors.Is(err, ErrInconsistent) {
		return CommitResult{}, err
	}
	res, err := c.Commit(ctx, BlockCommit{Namespace: f.ns, Name: name, Size: 4 * mib, Chunks: chunks,
		Files: []FileCommit{{Share: f.share, File: file, Refs: refs}}, Encodings: encs})
	if err == nil {
		f.checkRefsRead(file, refs)
	}
	return res, err
}

// recordKeys writes, through the key-record view the provider writes
// through, a key record in state for each material encs name, as the
// provider does before it hands any out.
func (f *cfix) recordKeys(encs []entity.Encoding, state string) {
	f.t.Helper()
	var rows []keyRow
	for _, e := range encs {
		for _, m := range e.Material {
			rows = append(rows, keyRow{Kind: m.Kind, ID: m.ID, State: state})
		}
	}
	if err := f.s.KeyRecords().Update(context.Background(), f.ns, func(seq uint64, _ []keyRow) (uint64, []keyRow, error) {
		return seq, rows, nil
	}); err != nil {
		f.t.Fatalf("record keys %+v as %s: %v", rows, state, err)
	}
}

func carry(hs ...entity.ChunkHash) []ChunkAt {
	out := make([]ChunkAt, len(hs))
	for i, h := range hs {
		out[i] = ChunkAt{Hash: h, Position: int64(i) * mib, Length: mib}
	}
	return out
}

func (f *cfix) spans(file entity.FileID, off, n int64) []entity.Span {
	f.t.Helper()
	return f.collect(f.s.Content().Covering(context.Background(), f.share, file, off, n))
}

// recordSpans is spans as an offload plan asks the lookup.
func (f *cfix) recordSpans(file entity.FileID, off, n int64) []entity.Span {
	f.t.Helper()
	return f.collect(f.s.Content().CoveringRecords(context.Background(), f.share, file, off, n))
}

func (f *cfix) collect(seq iter.Seq2[entity.Span, error]) []entity.Span {
	f.t.Helper()
	var out []entity.Span
	for s, err := range seq {
		if err != nil {
			f.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func (f *cfix) chunkRec(h entity.ChunkHash) (chunkRecord, bool) {
	var rec chunkRecord
	var ok bool
	_ = f.s.kv.View(context.Background(), func(r kv.Reader) error {
		b, found, err := get(r, chunkKey(f.ns, h))
		if err != nil || !found {
			return err
		}
		ok = true
		rec, err = decodeChunk(h, b)
		return err
	})
	return rec, ok
}

func (f *cfix) block(name entity.BlockName) (entity.Block, bool) {
	var blk entity.Block
	var ok bool
	if err := f.s.kv.View(context.Background(), func(r kv.Reader) error {
		b, found, err := get(r, blockKey(f.ns, name))
		if err != nil || !found {
			return err
		}
		ok = true
		blk, err = decodeBlock(name, b)
		return err
	}); err != nil {
		f.t.Fatalf("block %s: %v", name, err)
	}
	return blk, ok
}

// checkCounts asserts RFC 6 §6.1 over the whole namespace: every refcount
// equals its reverse keys and the refs naming it, and every block's live is
// the chunk records naming it with a nonzero count, retired exactly at zero.
func (f *cfix) checkCounts() {
	f.t.Helper()
	if err := f.s.Check(context.Background()); err != nil {
		f.t.Error(err)
	}
}

// RFC 6 §8.1: a span stands for one stored record. Two records of one chunk
// that adjoin, as a clone's batches leave, are two carved spans and two
// hidden refs, so an offload plan counts the two cuts its commit makes; one
// record under two overwrite records of one version is one hidden ref.
// Merging the two records, or splitting the one, fails it.
func TestCoveringKeepsEachRecordApart(t *testing.T) {
	f := newContentFix(t, nil)
	file := f.file(8 * mib)
	a, b := chunk(1), chunk(2)
	r1, r2, r3 := ref(0, mib, a, 1, 1), ref(mib, mib, a, 1, 1), ref(4*mib, 2*mib, b, 1, 1)
	r2.Skip = mib
	f.commit(file, carry(a, b), r1, r2, r3)
	carved := f.recordSpans(file, 0, 2*mib)
	if len(carved) != 2 || carved[0].Ref.Length != mib || carved[1].Ref.Length != mib {
		t.Errorf("spans over two adjoining records %+v, want two carved spans of 1 MiB", carved)
	}
	for _, o := range []overwrite{
		{Extent: entity.ExtentOf(mib/2, 3*mib/2), Version: entity.VersionOf(2)},
		{Extent: entity.ExtentOf(4*mib, 5*mib), Version: entity.VersionOf(2)},
		{Extent: entity.ExtentOf(5*mib, 6*mib), Version: entity.VersionOf(2)},
	} {
		rows(t, f.s, overwriteKey(f.share, file, o.Offset), encodeOverwrite(o))
	}
	for _, c := range []struct {
		at, end int64
		want    []entity.Extent
	}{
		{0, 2 * mib, []entity.Extent{entity.ExtentOf(mib/2, mib), entity.ExtentOf(mib, 3*mib/2)}},
		{4 * mib, 6 * mib, []entity.Extent{entity.ExtentOf(4*mib, 6*mib)}},
	} {
		var got []entity.Extent
		for _, sp := range f.recordSpans(file, c.at, c.end-c.at) {
			for _, h := range sp.Hidden {
				got = append(got, h.Extent())
			}
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("refs hidden in [%d, %d) %v, want %v, one per record", c.at, c.end, got, c.want)
		}
	}
}

// An overwrite record over refs makes one uncarved span that names each ref
// it hides, clipped to the span, so an offload plan counts every ref its
// commit cuts: two refs under one record, each only in part, a part of the
// record over no ref, and a ref past the record, which no span names hidden.
func TestCoveringNamesTheRefsAnOverwriteHides(t *testing.T) {
	f := newContentFix(t, nil)
	file := f.file(8 * mib)
	a, b, c := chunk(1), chunk(2), chunk(3)
	// c lies past the overwrite: no span it covers is hidden.
	f.commit(file, carry(a, b, c), ref(0, 2*mib, a, 1, 1), ref(4*mib, 2*mib, b, 1, 1), ref(6*mib, mib, c, 1, 1))
	rows(t, f.s, overwriteKey(f.share, file, mib), encodeOverwrite(overwrite{Extent: entity.ExtentOf(mib, 5*mib), Version: entity.VersionOf(2)}))
	got := f.recordSpans(file, 0, 8*mib)
	if len(got) < 3 || got[1].Class != entity.Uncarved || got[1].Extent != entity.ExtentOf(mib, 5*mib) {
		t.Fatalf("spans %+v, want carved, one uncarved [1 MiB, 5 MiB), then the rest", got)
	}
	// Each ref clipped to the overwrite: a at its start, b at its end. Both
	// carry the generation the carved span either side does.
	want := []entity.ChunkRef{
		ref(0, 2*mib, a, 1, 1).Clip(entity.ExtentOf(mib, 2*mib)),
		ref(4*mib, 2*mib, b, 1, 1).Clip(entity.ExtentOf(4*mib, 5*mib)),
	}
	for i := range want {
		want[i].File, want[i].NSGen = file, got[0].Ref.NSGen
	}
	if !slices.Equal(got[1].Hidden, want) {
		t.Errorf("the overwrite's span hides %+v, want %+v", got[1].Hidden, want)
	}
	for i, sp := range got {
		if i != 1 && sp.Hidden != nil {
			t.Errorf("span %d %v, which no overwrite hides, names refs %+v", i, sp.Extent, sp.Hidden)
		}
	}
}

// RFC 6 §8.1: the read path's lookup is unchanged by the offload plan's.
// Two records of one chunk that adjoin, as a clone's batches leave, come back
// as one carved span; two that differ in either version, in chunk, or
// whose skips do not run on stay two; overwrite records of two versions over them make two uncarved
// spans that name no ref. Each answer is compared whole but for Loc, which
// the location tests check, and Applied, so splitting the records, merging what must stay apart, or filling Hidden or
// Continues on this lookup fails it.
func TestCoveringMergesAdjoiningRecordsForARead(t *testing.T) {
	f := newContentFix(t, nil)
	file := f.file(10 * mib)
	a, b, c, d, e, g := chunk(1), chunk(2), chunk(3), chunk(4), chunk(5), chunk(6)
	r1, r2 := ref(0, mib, a, 1, 1), ref(mib, mib, a, 1, 1) // a clone's two batches
	r2.Skip = mib
	r3, r4 := ref(2*mib, mib, b, 1, 1), ref(3*mib, mib, b, 1, 2) // r4 one version newer
	r4.Skip = mib
	r5, r6 := ref(4*mib, mib, c, 1, 1), ref(5*mib, mib, c, 1, 1) // r6's skip leaves a gap
	r6.Skip = 2 * mib
	r7, r8 := ref(6*mib, mib, d, 1, 2), ref(7*mib, mib, d, 2, 2) // r8 one version older at its oldest
	r8.Skip = mib
	r9, r10 := ref(8*mib, mib, e, 1, 1), ref(9*mib, mib, g, 1, 1) // two chunks, skips running on
	r10.Skip = mib
	f.commit(file, carry(a, b, c, d, e, g), r1, r2, r3, r4, r5, r6, r7, r8, r9, r10)
	carved := func(r entity.ChunkRef, off, end int64) entity.Span {
		r.File = file
		r = r.Clip(entity.ExtentOf(off, end))
		return entity.Span{Extent: r.Extent(), Class: entity.Carved, Ref: r}
	}
	whole := r1
	whole.Length = 2 * mib
	check := func(what string, got, want []entity.Span) {
		t.Helper()
		for i := range got {
			got[i].Loc, got[i].Applied, got[i].Ref.NSGen = entity.Location{}, entity.JournalVersion{}, 0
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: read spans\n%+v\nwant\n%+v", what, got, want)
		}
	}
	check("adjoining records", f.spans(file, 0, 10*mib), []entity.Span{
		carved(whole, 0, 2*mib), carved(r3, 2*mib, 3*mib), carved(r4, 3*mib, 4*mib),
		carved(r5, 4*mib, 5*mib), carved(r6, 5*mib, 6*mib), carved(r7, 6*mib, 7*mib),
		carved(r8, 7*mib, 8*mib), carved(r9, 8*mib, 9*mib), carved(r10, 9*mib, 10*mib),
	})
	v2 := overwrite{Extent: entity.ExtentOf(mib/4, 3*mib/4), Version: entity.VersionOf(2)}
	v3 := overwrite{Extent: entity.ExtentOf(3*mib/4, 5*mib/4), Version: entity.VersionOf(3)}
	rows(t, f.s, overwriteKey(f.share, file, v2.Offset), encodeOverwrite(v2), overwriteKey(f.share, file, v3.Offset), encodeOverwrite(v3))
	check("under overwrites of two versions", f.spans(file, 0, 2*mib), []entity.Span{
		carved(whole, 0, mib/4),
		{Extent: v2.Extent, Class: entity.Uncarved, Overwrite: v2.Version},
		{Extent: v3.Extent, Class: entity.Uncarved, Overwrite: v3.Version},
		carved(whole, 5*mib/4, 2*mib),
	})
}

// RFC 6 §3.3, §8.1: overwrite records of two versions over one ref make two
// uncarved spans; the offload plan's lookup names the ref in each, and marks
// the second as going on in the record the first ended in, so a plan counts
// the ref once. Not marking it, or marking a span that starts a record, fails
// it.
func TestCoveringRecordsMarksARecordGoingOn(t *testing.T) {
	f := newContentFix(t, nil)
	file := f.file(4 * mib)
	a, b := chunk(1), chunk(2)
	ra, rb := ref(0, 2*mib, a, 1, 1), ref(2*mib, mib, b, 1, 1)
	f.commit(file, carry(a, b), ra, rb)
	hid := func(r entity.ChunkRef, off, end int64) entity.ChunkRef {
		r.File = file
		return r.Clip(entity.ExtentOf(off, end))
	}
	for _, o := range []overwrite{
		{Extent: entity.ExtentOf(0, mib), Version: entity.VersionOf(2)},
		{Extent: entity.ExtentOf(mib, 5*mib/2), Version: entity.VersionOf(3)},
	} {
		rows(t, f.s, overwriteKey(f.share, file, o.Offset), encodeOverwrite(o))
	}
	got := f.recordSpans(file, 0, 3*mib)
	want := []struct {
		e         entity.Extent
		hidden    []entity.ChunkRef
		continues bool
	}{
		{entity.ExtentOf(0, mib), []entity.ChunkRef{hid(ra, 0, mib)}, false},
		{entity.ExtentOf(mib, 5*mib/2), []entity.ChunkRef{hid(ra, mib, 2*mib), hid(rb, 2*mib, 5*mib/2)}, true},
		{entity.ExtentOf(5*mib/2, 3*mib), nil, true},
	}
	if len(got) != len(want) {
		t.Fatalf("%d spans %+v, want %d", len(got), got, len(want))
	}
	for i, w := range want {
		var hidden []entity.ChunkRef
		for _, h := range got[i].Hidden {
			h.NSGen = 0
			hidden = append(hidden, h)
		}
		if got[i].Extent != w.e || !slices.Equal(hidden, w.hidden) || got[i].Continues != w.continues {
			t.Errorf("span %d: %v, hidden %v, continues %v; want %v, %v, %v", i, got[i].Extent, hidden, got[i].Continues, w.e, w.hidden, w.continues)
		}
	}
}

func TestCoveringClasses(t *testing.T) {
	f := newContentFix(t, nil)
	file := f.file(16 * mib)
	a, b := chunk(1), chunk(2)
	f.commit(file, carry(a, b), ref(0, 4*mib, a, 1, 2), ref(10*mib, mib, b, 1, 2))
	rows(t, f.s,
		holeKey(f.share, file, 4*mib), encodeHole(hole{Extent: entity.ExtentOf(4*mib, 10*mib), Version: entity.VersionOf(2)}),
		overwriteKey(f.share, file, mib), encodeOverwrite(overwrite{Extent: entity.ExtentOf(mib, 2*mib), Version: entity.VersionOf(3)}))
	got := f.spans(file, 0, 32*mib) // past the size: clamped to it
	want := []struct {
		e     entity.Extent
		class entity.Class
		skip  int64
	}{
		{entity.ExtentOf(0, mib), entity.Carved, 0},
		{entity.ExtentOf(mib, 2*mib), entity.Uncarved, 0},
		{entity.ExtentOf(2*mib, 4*mib), entity.Carved, 2 * mib},
		{entity.ExtentOf(4*mib, 10*mib), entity.Hole, 0},
		{entity.ExtentOf(10*mib, 11*mib), entity.Carved, 0},
		{entity.ExtentOf(11*mib, 16*mib), entity.Uncarved, 0},
	}
	if len(got) != len(want) {
		t.Fatalf("%d spans: %+v", len(got), got)
	}
	for i, w := range want {
		s := got[i]
		if s.Extent != w.e || s.Class != w.class || (s.Class == entity.Carved && (s.Ref.Skip != w.skip || s.Ref.Offset != w.e.Offset)) {
			t.Errorf("span %d: %+v, want %v %v skip %d", i, s, w.e, w.class, w.skip)
		}
	}
	if got[1].Overwrite != entity.VersionOf(3) || got[5].Overwrite != (entity.JournalVersion{}) {
		t.Error("an uncarved run made by an overwrite record does not carry its version")
	}
	// A ref at or above the overwrite's version makes the run carved again.
	c := chunk(3)
	f.commit(file, carry(c), ref(mib, mib, c, 3, 3))
	if s := f.spans(file, mib, mib); len(s) != 1 || s[0].Class != entity.Carved || s[0].Ref.Chunk != c {
		t.Errorf("after the overwrite's offload: %+v", s)
	}
	// The lookup seeks, whatever the offset: one Before per record kind.
	cnt := &kv.Counting{KV: f.s.kv}
	(&Store{kv: cnt}).Content()
	var spans []entity.Span
	_ = cnt.View(context.Background(), func(r kv.Reader) (err error) {
		spans, err = covering(r, f.share, file, entity.ExtentOf(10*mib+5, 10*mib+6), false)
		return err
	})
	if n := cnt.Take(); n.Befores != 3 || n.Scanned > 3 || len(spans) != 1 {
		t.Errorf("a one-byte lookup read %+v and returned %+v", n, spans)
	}
	f.checkCounts()
}

// RFC 6 §11.1's commit order row.
func TestCommitOrder(t *testing.T) {
	f := newContentFix(t, nil)
	file := f.file(4 * mib)
	a, b := chunk(1), chunk(2)
	f.commit(file, carry(b), ref(0, 4*mib, b, 4, 5))
	// An older pass's commit lands after: its ref is refused, B survives.
	res, err := f.tryCommit(f.name(), file, carry(a), ref(0, 4*mib, a, 1, 3))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files[file]) != 0 {
		t.Errorf("an older ref was reported offloaded: %v", res.Files[file])
	}
	if s := f.spans(file, 0, 4*mib); len(s) != 1 || s[0].Ref.Chunk != b {
		t.Fatalf("after the older commit: %+v", s)
	}
	// A commit whose newest falls in B's range is already committed:
	// nothing changes, and the extent is reported offloaded.
	c := chunk(3)
	_, res = f.commit(file, carry(c), ref(0, 4*mib, c, 4, 4))
	if len(res.Files[file]) != 1 || res.Files[file][0] != entity.ExtentOf(0, 4*mib) {
		t.Errorf("already committed: reported %v", res.Files[file])
	}
	if s := f.spans(file, 0, 4*mib); len(s) != 1 || s[0].Ref.Chunk != b {
		t.Fatalf("after the in-range commit: %+v", s)
	}
	f.checkCounts()
}

func TestCommitSplitsAndCounts(t *testing.T) {
	f := newContentFix(t, nil)
	file := f.file(4 * mib)
	a, c := chunk(1), chunk(2)
	k1, _ := f.commit(file, carry(a), ref(0, 4*mib, a, 1, 2))
	// An overwrite of the middle splits A's ref in two pieces.
	f.commit(file, carry(c), ref(mib, mib, c, 3, 3))
	if rec, _ := f.chunkRec(a); rec.Refcount != 2 {
		t.Errorf("A refcount %d after a split, want 2", rec.Refcount)
	}
	if blk, _ := f.block(k1); blk.Live != 1 || blk.State != entity.BlockLive {
		t.Errorf("K1 %+v", blk)
	}
	f.checkCounts()
	// Replacing all of A's bytes retires K1, into the trash.
	d := chunk(4)
	f.commit(file, carry(d), ref(0, 4*mib, d, 4, 4))
	if rec, _ := f.chunkRec(a); rec.Refcount != 0 || rec.Block != k1 {
		t.Errorf("A after replacement: %+v", rec)
	}
	blk, _ := f.block(k1)
	if blk.State != entity.BlockRetired || !storeTimeAt(blk.NotBefore, f.clk.now().Add(trashRetention)) {
		t.Errorf("K1 after its last ref: %+v", blk)
	}
	f.checkCounts()
}

// RFC 6 §11.1's two writers, one chunk list row.
func TestSecondCarrierBornDead(t *testing.T) {
	f := newContentFix(t, nil)
	f1, f2 := f.file(mib), f.file(mib)
	x := chunk(9)
	k1, _ := f.commit(f1, carry(x), ref(0, mib, x, 1, 1))
	k2, res := f.commit(f2, carry(x), ref(0, mib, x, 1, 1))
	if len(res.Files[f2]) != 1 {
		t.Errorf("the second file's ref was not applied: %v", res)
	}
	if rec, _ := f.chunkRec(x); rec.Block != k1 || rec.Refcount != 2 {
		t.Errorf("X %+v: want owned by K1, counted twice", rec)
	}
	blk, _ := f.block(k2)
	if blk.Live != 0 || blk.State != entity.BlockRetired || !storeTimeAt(blk.NotBefore, f.clk.now()) {
		t.Errorf("K2 %+v: want born retired, due at once", blk)
	}
	var due []entity.BlockName
	for n, err := range f.s.Blocks(f.ns).Due(context.Background(), f.clk.now().Add(storeTimeLead)) {
		if err != nil {
			t.Fatal(err)
		}
		due = append(due, n)
	}
	if len(due) != 1 || due[0] != k2 {
		t.Errorf("due %v, want K2", due)
	}
	f.checkCounts()
}

func TestCommitRefusals(t *testing.T) {
	f := newContentFix(t, nil)
	file := f.file(mib)
	a := chunk(1)
	ctx := context.Background()
	if _, err := f.s.Content().Commit(ctx, BlockCommit{Namespace: f.ns, Name: f.name(), Chunks: carry(a),
		Files: []FileCommit{{Share: f.share, File: file, Refs: []entity.ChunkRef{ref(0, mib, a, 1, 1)}}}}); !errors.Is(err, ErrNoIntent) {
		t.Errorf("commit with no intent: %v", err)
	}
	name, _ := f.commit(file, carry(a), ref(0, mib, a, 1, 1))
	// The commit's own refusal, under an intent written directly: Intend
	// refuses one for a committed name.
	if err := f.s.kv.Update(ctx, func(tx kv.Txn) error {
		return tx.Set(intentKey(f.ns, name), encodeIntent(Intent{Domain: DomainShard}))
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Content().Commit(ctx, BlockCommit{Namespace: f.ns, Name: name, Size: 4 * mib, Chunks: carry(a),
		Files: []FileCommit{{Share: f.share, File: file, Refs: []entity.ChunkRef{ref(0, mib, a, 2, 2)}}}}); !errors.Is(err, ErrInconsistent) || !strings.Contains(err.Error(), "already recorded") {
		t.Errorf("a second commit of one name: %v, want ErrInconsistent for a block already recorded", err)
	}
	// A released file's refs are dropped, and not reported.
	gone := entity.NewFileID()
	res, err := f.tryCommit(f.name(), gone, carry(chunk(2)), ref(0, mib, chunk(2), 1, 1))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) != 0 {
		t.Errorf("a released file's refs were applied: %v", res)
	}
	_ = f.s.kv.View(ctx, func(r kv.Reader) error {
		for row, err := range r.Scan(fileKey(f.share, gone), nil) {
			if err == nil {
				t.Errorf("a released file's commit wrote %x", row.Key)
			}
		}
		return nil
	})
	// A ref every read would refuse is never written.
	epoch := entity.JournalVersion{7: 1, 15: 2}
	for _, tc := range []struct {
		name string
		harm func(*entity.ChunkRef)
	}{
		{"a negative skip", func(c *entity.ChunkRef) { c.Skip = -1 }},
		{"a skip past the largest offset", func(c *entity.ChunkRef) { c.Skip = entity.EndOfFile - mib + 1 }},
		{"a negative offset", func(c *entity.ChunkRef) { c.Offset = -1 }},
		{"an end past the largest offset", func(c *entity.ChunkRef) { c.Offset, c.Length = 500, entity.EndOfFile-499 }},
		{"an oldest version with an epoch", func(c *entity.ChunkRef) { c.Oldest = epoch }},
		{"a newest version with an epoch", func(c *entity.ChunkRef) { c.Newest = epoch }},
	} {
		bad := ref(0, mib, chunk(3), 2, 2)
		tc.harm(&bad)
		if _, err := f.tryCommit(f.name(), file, carry(chunk(3)), bad); !errors.Is(err, ErrInconsistent) || !strings.Contains(err.Error(), "a commit's ref at") {
			t.Errorf("a ref with %s: %v, want ErrInconsistent naming the ref", tc.name, err)
		}
	}
	other := entity.NamespaceID{1}
	if err := f.s.Content().Intend(ctx, other, f.name(), Intent{}); err != nil {
		t.Fatal(err)
	}
	f.checkCounts()
}

// A ref whose skip and end reach the largest offset, and no further, commits
// and reads back.
func TestCommitRefAtLargestOffset(t *testing.T) {
	f := newContentFix(t, nil)
	last := ref(entity.EndOfFile-mib, mib, chunk(1), 1, 1)
	last.Skip = entity.EndOfFile - mib
	f.commit(f.file(entity.EndOfFile), carry(chunk(1)), last)
	if err := f.s.Check(context.Background()); err != nil {
		t.Error(err)
	}
}

// TestCommitRefsReadBack commits refs at the edges of the offsets, skips
// and lengths a commit accepts, and generated ones, and reads each back:
// decodeRef must accept every ref a commit accepts.
func TestCommitRefsReadBack(t *testing.T) {
	f := newContentFix(t, nil)
	edges := []entity.ChunkRef{
		ref(0, 1, chunk(1), 1, 1),
		ref(0, entity.EndOfFile, chunk(1), 1, 1),
		ref(entity.EndOfFile-1, 1, chunk(1), 1, 1),
		ref(entity.EndOfFile-mib, mib, chunk(1), 1, 1),
	}
	edges[0].Skip = entity.EndOfFile - 1
	edges[2].Skip = entity.EndOfFile - 1
	edges[3].Skip = entity.EndOfFile - mib
	for _, r := range edges {
		f.commit(f.file(entity.EndOfFile), carry(chunk(1)), r)
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for range 200 {
		length := int64(rng.Uint64N(uint64(entity.EndOfFile))) + 1
		r := ref(0, length, chunk(1), rng.Uint64(), rng.Uint64())
		r.Offset = int64(rng.Uint64N(uint64(entity.EndOfFile-length) + 1))
		r.Skip = int64(rng.Uint64N(uint64(entity.EndOfFile-length) + 1))
		f.commit(f.file(entity.EndOfFile), carry(chunk(1)), r)
	}
}

// RFC 6 §3.5: an all-zero chunk is a zero ref, never stored or counted.
func TestZeroRef(t *testing.T) {
	f := newContentFix(t, nil)
	file := f.file(mib)
	f.commit(file, nil, ref(0, mib, entity.ChunkHash{}, 1, 1))
	s := f.spans(file, 0, mib)
	if len(s) != 1 || s[0].Class != entity.Carved || !s[0].Ref.IsZeroRef() {
		t.Fatalf("zero region: %+v", s)
	}
	if _, ok := f.chunkRec(entity.ChunkHash{}); ok {
		t.Error("a zero chunk has a record")
	}
	f.checkCounts()
}

// RFC 6 §11.1's verified delete and offload-never-resurrects rows, and the
// deleter's path to prune.
func TestDeleterLifecycle(t *testing.T) {
	f := newContentFix(t, nil)
	ctx := context.Background()
	f1, f2 := f.file(mib), f.file(mib)
	a, z := chunk(1), chunk(2)
	k1, _ := f.commit(f1, carry(a), ref(0, mib, a, 1, 1))
	f.commit(f1, carry(z), ref(0, mib, z, 2, 2)) // A's last ref goes: K1 retires
	blocks := f.s.Blocks(f.ns)
	if errs := blocks.MarkDeleted(ctx, []entity.BlockName{k1}); errs[0] == nil {
		t.Fatal("deleted before the trash time")
	}
	// Offload of another file carrying A repoints A to the new block and
	// leaves K1 retired.
	k3, _ := f.commit(f2, carry(a), ref(0, mib, a, 1, 1))
	if rec, _ := f.chunkRec(a); rec.Block != k3 || rec.Refcount != 1 {
		t.Errorf("A after a carrying commit: %+v", rec)
	}
	if blk, _ := f.block(k1); blk.State != entity.BlockRetired || !blk.MarkedAt.IsZero() {
		t.Errorf("K1 resurrected by an offload: %+v", blk)
	}
	f.checkCounts()
	// Its trash time passes. Store time is held under the backend's clock
	// ceiling, so the test moves the block's due time rather than the clock.
	f.due(k1)
	if errs := blocks.MarkDeleted(ctx, []entity.BlockName{k1}); errs[0] != nil {
		t.Fatalf("MarkDeleted(K1): %v", errs[0])
	}
	if blk, _ := f.block(k1); blk.State != entity.BlockDeleted || !storeTimeAt(blk.MarkedAt, f.clk.now()) {
		t.Errorf("K1 after MarkDeleted: %+v, want deleted and marked at %v", blk, f.clk.now())
	}
	if err := blocks.Prune(ctx, []entity.BlockName{k1}); err == nil {
		t.Error("pruned before the object's delete was recorded")
	}
	if err := blocks.Deleted(ctx, []entity.BlockName{k1}); err != nil {
		t.Fatal(err)
	}
	if err := blocks.Prune(ctx, []entity.BlockName{k1}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.block(k1); ok {
		t.Error("K1's record survived its prune")
	}
	// Pruning only its own: A's record names K3 and stays.
	if rec, ok := f.chunkRec(a); !ok || rec.Block != k3 {
		t.Errorf("A's record after K1's prune: %+v, %v", rec, ok)
	}
	f.checkCounts()
}

// RFC 6 §11.1's verified delete: a count wrongly at zero leaves the block
// retired, and the deleter's check of the reverse index refuses it.
func TestVerifiedDelete(t *testing.T) {
	f := newContentFix(t, nil)
	ctx := context.Background()
	file := f.file(mib)
	a := chunk(1)
	k1, _ := f.commit(file, carry(a), ref(0, mib, a, 1, 1))
	rec, _ := f.chunkRec(a)
	rec.Refcount = 0
	blk, _ := f.block(k1)
	blk.Live, blk.State, blk.NotBefore = 0, entity.BlockRetired, f.clk.now().Add(-time.Second)
	rows(t, f.s, chunkKey(f.ns, a), encodeChunk(rec), blockKey(f.ns, k1), encodeBlock(blk),
		retiredKey(f.ns, blk.NotBefore, k1), encodeEmpty())
	if errs := f.s.Blocks(f.ns).MarkDeleted(ctx, []entity.BlockName{k1}); !errors.Is(errs[0], ErrReferenced) {
		t.Fatalf("MarkDeleted of a referenced block: %v", errs[0])
	}
	if blk, _ := f.block(k1); blk.State != entity.BlockLive || blk.Live != 1 {
		t.Errorf("K1 after the refused delete: %+v", blk)
	}
	if rec, _ := f.chunkRec(a); rec.Refcount != 1 {
		t.Errorf("A's count after the refused delete: %d", rec.Refcount)
	}
	f.checkCounts()
}

// RFC 6 §11.1's put intent and single-node restart rows.
func TestIntents(t *testing.T) {
	f := newContentFix(t, nil)
	ctx := context.Background()
	file := f.file(mib)
	a := chunk(1)
	name := f.name()
	if err := f.s.Content().Intend(ctx, f.ns, name, Intent{Domain: DomainShard, Epoch: 41}); err != nil {
		t.Fatal(err)
	}
	gc := f.name()
	if err := f.s.Content().Intend(ctx, f.ns, gc, Intent{Domain: DomainGC, Epoch: 50}); err != nil {
		t.Fatal(err)
	}
	// A restart abandons the node's own shard intents, and no other.
	if n, err := f.s.Blocks(f.ns).AbandonShardIntents(ctx); err != nil || n != 1 {
		t.Fatalf("abandoned %d, %v", n, err)
	}
	if _, err := f.s.Content().Commit(ctx, BlockCommit{Namespace: f.ns, Name: name, Chunks: carry(a),
		Files: []FileCommit{{Share: f.share, File: file, Refs: []entity.ChunkRef{ref(0, mib, a, 1, 1)}}}}); !errors.Is(err, ErrNoIntent) {
		t.Errorf("commit after abandonment: %v", err)
	}
	blk, ok := f.block(name)
	if !ok || blk.State != entity.BlockRetired || !storeTimeAt(blk.NotBefore, f.clk.now().Add(putBound)) || len(blk.Carried) != 0 {
		t.Errorf("abandoned name's record: %+v, %v", blk, ok)
	}
	var left []entity.BlockName
	if err := f.s.kv.View(ctx, func(r kv.Reader) error {
		for row, err := range r.Scan(intentsPrefix(f.ns), nil) {
			if err != nil {
				return err
			}
			left = append(left, entity.BlockName(row.Key[len(intentsPrefix(f.ns)):]))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0] != gc {
		t.Errorf("intents left %v, want the GC partition's", left)
	}
}

func TestRecountRaises(t *testing.T) {
	f := newContentFix(t, nil)
	ctx := context.Background()
	file := f.file(mib)
	a := chunk(1)
	f.commit(file, carry(a), ref(0, mib, a, 1, 1))
	rec, _ := f.chunkRec(a)
	rec.Refcount = 5 // high: a recount never lowers
	rows(t, f.s, chunkKey(f.ns, a), encodeChunk(rec))
	if err := f.s.Blocks(f.ns).Recount(ctx, a); err != nil {
		t.Fatal(err)
	}
	if rec, _ := f.chunkRec(a); rec.Refcount != 5 {
		t.Errorf("a recount lowered a count to %d", rec.Refcount)
	}
	var hs []Holder
	for h, err := range f.s.Blocks(f.ns).Holders(ctx, a) {
		if err != nil {
			t.Fatal(err)
		}
		hs = append(hs, h)
	}
	if len(hs) != 1 || hs[0].File != file || hs[0].Offset != 0 || hs[0].Share != f.share {
		t.Errorf("holders %+v", hs)
	}
}

// holdKV runs a hook once, inside the next Update, after its function and
// before its commit, so the hook's own Update commits between them.
type holdKV struct {
	kv.KV
	mu   sync.Mutex
	hook func()
}

func (h *holdKV) Update(ctx context.Context, fn func(kv.Txn) error) error {
	h.mu.Lock()
	hook := h.hook
	h.hook = nil
	h.mu.Unlock()
	return h.KV.Update(ctx, func(tx kv.Txn) error {
		err := fn(tx)
		if hook != nil {
			hook()
			hook = nil
		}
		return err
	})
}

// RFC 6 §11.1's commits-serialise-without-the-guard row: two offload
// commits of one file over overlapping extents, the older committing last,
// share no key but the file's offload fence. The fence makes the older one
// retry, find the newer ref and refuse its own; without the fence write
// both commit and their refs overlap.
func TestCommitsSerialiseOnTheFence(t *testing.T) {
	var h *holdKV
	f := newContentFix(t, func(db kv.KV) kv.KV { h = &holdKV{KV: db}; return h })
	file := f.file(4 * mib)
	older, newer := chunk(1), chunk(2)
	oldName, newName := f.name(), f.name()
	ctx := context.Background()
	for _, n := range []entity.BlockName{oldName, newName} {
		if err := f.s.Content().Intend(ctx, f.ns, n, Intent{Domain: DomainShard}); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(name entity.BlockName, h entity.ChunkHash, r entity.ChunkRef) error {
		_, err := f.s.Content().Commit(ctx, BlockCommit{Namespace: f.ns, Name: name, Chunks: carry(h),
			Files: []FileCommit{{Share: f.share, File: file, Refs: []entity.ChunkRef{r}}}})
		if err == nil {
			f.checkRefsRead(file, []entity.ChunkRef{r})
		}
		return err
	}
	var innerErr error
	h.mu.Lock()
	h.hook = func() { innerErr = commit(newName, newer, ref(0, 4*mib, newer, 5, 5)) }
	h.mu.Unlock()
	if err := commit(oldName, older, ref(mib, mib, older, 2, 2)); err != nil {
		t.Fatal(err)
	}
	if innerErr != nil {
		t.Fatal(innerErr)
	}
	refs := f.refs(file)
	if len(refs) != 1 || refs[0].Chunk != newer || refs[0].Extent() != entity.ExtentOf(0, 4*mib) {
		t.Fatalf("refs after both commits: %+v; want only the newer one", refs)
	}
	f.checkCounts()
}
