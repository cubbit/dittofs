package metadata

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/codec"
)

// contentFixOpener opens the content fixture over one backend, its store
// wrapped by wrap when that is set.
type contentFixOpener func(t testing.TB, wrap func(kv.KV) kv.KV) *cfix

// contentBackends are the backends the content tests run over here:
// Badger in memory and on disk. The foundationdb build adds FoundationDB.
type contentBackend struct {
	name string
	open contentFixOpener
}

// The join's reads beyond the lookup's own: the namespaces record, then the
// chunk records and the block records, each in one call.
const (
	namespaceRecords = 1
	joinReads        = 3
)

var contentBackends = []contentBackend{
	{"memory", newContentFix},
	{"disk", func(t testing.TB, wrap func(kv.KV) kv.KV) *cfix {
		return newContentFixWith(t, badgerkv.Options{Dir: t.TempDir()}, wrap)
	}},
}

func TestCoveringLocation(t *testing.T) {
	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) { testCoveringLocation(t, b.open) })
	}
}

func TestCoveringLocationCost(t *testing.T) {
	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) { testCoveringLocationCost(t, b.open) })
	}
}

// A lookup over spans that name no chunk, a file never offloaded, reads
// nothing more and allocates nothing for the join.
func TestCoveringLocationNoChunkFree(t *testing.T) {
	var c *kv.Counting
	f := newContentFix(t, countingWrap(&c))
	file := f.file(mib)
	f.commit(file, nil, ref(0, mib/2, entity.ChunkHash{}, 1, 1)) // a zero ref, then uncarved
	spans := f.spans(file, 0, mib)
	if len(spans) != 2 || spans[0].Class != entity.Carved || !spans[0].Ref.IsZeroRef() || spans[1].Class != entity.Uncarved {
		t.Fatalf("Covering(0, %d) = %+v, want a zero ref and an uncarved run", mib, spans)
	}
	c.TakeReads()
	if err := c.View(context.Background(), func(r kv.Reader) error {
		var err error
		if allocs := testing.AllocsPerRun(100, func() { err = locate(r, f.share, spans) }); allocs != 0 {
			t.Errorf("locate over spans naming no chunk: %v allocations per call, want 0", allocs)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if reads := c.TakeReads(); reads != 0 {
		t.Errorf("locate over spans naming no chunk: %d reads, want 0", reads)
	}
}

func TestCoveringLocationTwoBlocks(t *testing.T) {
	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) { testCoveringLocationTwoBlocks(t, b.open) })
	}
}

// A lookup over chunks of two blocks reads both chunk records in one call and
// both block records in one more, as a lookup over one block does.
func testCoveringLocationTwoBlocks(t *testing.T, open contentFixOpener) {
	var c *kv.Counting
	f := open(t, countingWrap(&c))
	const fileSize = 3 * mib // a chunk of each block, then an uncarved tail
	file := f.file(fileSize)
	a, b := chunk(1), chunk(2)
	nameA, _ := f.commit(file, carry(a), ref(0, mib, a, 1, 1))
	nameB, _ := f.commit(file, carry(b), ref(mib, mib, b, 1, 1))

	c.Take()
	c.TakeReads()
	f.spans(file, 2*mib, mib)
	base, baseReads := c.Take(), c.TakeReads()
	spans := f.spans(file, 0, 2*mib)
	got, reads := c.Take(), c.TakeReads()

	want := []entity.Location{
		{Block: nameA, Position: 0, Length: mib, BlockSize: 4 * mib}, // tryCommit's size
		{Block: nameB, Position: 0, Length: mib, BlockSize: 4 * mib},
	}
	if len(spans) != len(want) {
		t.Fatalf("Covering(0, %d): %d spans %+v, want %d", 2*mib, len(spans), spans, len(want))
	}
	for i, s := range spans {
		if !reflect.DeepEqual(s.Loc, want[i]) {
			t.Errorf("Covering(0, %d): span %d Loc = %+v, want %+v", 2*mib, i, s.Loc, want[i])
		}
	}
	const chunkRecords, blockRecords = 2, 2
	if wantGets := base.Gets + namespaceRecords + chunkRecords + blockRecords; got.Gets != wantGets || reads != baseReads+joinReads {
		t.Errorf("Covering(0, %d) join over two blocks: %d gets in %d reads, want %d gets in %d reads",
			2*mib, got.Gets, reads, wantGets, baseReads+joinReads)
	}
}

// A lookup reads its spans and their locations in one transaction, so a
// reader comparing two answers never sees a chunk moved between two reads.
func TestCoveringLocationOneView(t *testing.T) {
	var v *viewCounting
	f := newContentFix(t, func(db kv.KV) kv.KV { v = &viewCounting{KV: db}; return v })
	file, a := f.file(mib), chunk(1)
	f.commit(file, carry(a), ref(0, mib, a, 1, 1))
	v.views.Store(0)
	if s := f.spans(file, 0, mib); len(s) != 1 || s[0].Loc.Length != mib {
		t.Fatalf("Covering(0, %d) = %+v, want one span with its chunk's location", mib, s)
	}
	if n := v.views.Load(); n != 1 {
		t.Errorf("Covering(0, %d) with locations: %d transactions, want 1", mib, n)
	}
}

// viewCounting passes every call through to its store and counts the Views.
type viewCounting struct {
	kv.KV
	views atomic.Int64
}

func (v *viewCounting) View(ctx context.Context, fn func(kv.Reader) error) error {
	v.views.Add(1)
	return v.KV.View(ctx, fn)
}

// A chunk or block record that does not decode fails the lookup: the span
// never reads as if its chunk were gone.
func TestCoveringRefusesACorruptLocation(t *testing.T) {
	for _, c := range []string{"chunk", "block"} {
		t.Run(c, func(t *testing.T) {
			f := newContentFix(t, nil)
			file, a := f.file(mib), chunk(1)
			name, _ := f.commit(file, carry(a), ref(0, mib, a, 1, 1))
			key := chunkKey(f.ns, a)
			if c == "block" {
				key = blockKey(f.ns, name)
			}
			rows(t, f.s, key, []byte{1, 0}) // cut inside the first fields
			var err error
			for _, e := range f.s.Content().Covering(context.Background(), f.share, file, 0, mib) {
				err = e
			}
			if !errors.Is(err, codec.ErrTruncated) {
				t.Errorf("Covering over a truncated %s record: error %v, want %v", c, err, codec.ErrTruncated)
			}
		})
	}
}

// countingWrap wraps the fixture's store in a counter it hands back.
func countingWrap(c **kv.Counting) func(kv.KV) kv.KV {
	return func(db kv.KV) kv.KV { *c = &kv.Counting{KV: db}; return *c }
}

// A carved span names its chunk's block, the body's position and length the
// commit recorded and the block's size, read in the namespace its ref's
// generation names; a zero ref's names none, and so does one whose block is
// deleted, pruned or without a record. Two spans of one chunk read its
// record once.
func testCoveringLocation(t *testing.T, open contentFixOpener) {
	ctx := context.Background()
	var c *kv.Counting
	f := open(t, countingWrap(&c))
	// The refs are committed at the share's second generation, then a third
	// becomes the write one: a location read in any namespace but the one the
	// refs' generation names finds no chunk record.
	gens := []entity.NamespaceGen{{Generation: 0, Namespace: entity.NamespaceID{0xEE}}, {Generation: 1, Namespace: f.ns}}
	rows(t, f.s, namespacesKey(f.share), encodeNamespaces(shareNamespaces{Namespaces: gens, Write: 1}))

	const (
		blockSize = 4 * mib
		posA      = 64 // A's body starts past the block's header
		lenA      = mib
		posB      = posA + lenA
		lenB      = mib / 2
		fileSize  = 4 * mib
		againOff  = 3 * mib
		againLen  = mib / 2
		tail      = againOff + againLen // past the last ref: uncarved
	)
	file := f.file(fileSize)
	a, b := chunk(1), chunk(2)
	again := ref(againOff, againLen, a, 1, 1) // A's second half, a second span of A
	again.Skip = mib - againLen               // into A's 1 MiB of file bytes
	name := f.name()
	if err := f.s.Content().Intend(ctx, f.ns, name, Intent{Domain: DomainShard}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Content().Commit(ctx, BlockCommit{Namespace: f.ns, Name: name, Size: blockSize,
		Chunks: []ChunkAt{{Hash: a, Position: posA, Length: lenA}, {Hash: b, Position: posB, Length: lenB}},
		Files: []FileCommit{{Share: f.share, File: file, Refs: []entity.ChunkRef{
			ref(0, mib, a, 1, 1), ref(mib, mib, b, 1, 1), ref(2*mib, mib, entity.ChunkHash{}, 1, 1), again}}}}); err != nil {
		t.Fatal(err)
	}

	rows(t, f.s, namespacesKey(f.share), encodeNamespaces(shareNamespaces{
		Namespaces: append(gens, entity.NamespaceGen{Generation: 2, Namespace: entity.NamespaceID{0xEF}}), Write: 2,
	}))

	locA := entity.Location{Block: name, Position: posA, Length: lenA, BlockSize: blockSize}
	locB := entity.Location{Block: name, Position: posB, Length: lenB, BlockSize: blockSize}
	none := entity.Location{}
	check := func(when string, want ...entity.Location) {
		t.Helper()
		spans := f.spans(file, 0, tail)
		if len(spans) != len(want) {
			t.Fatalf("%s: %d spans %+v, want %d", when, len(spans), spans, len(want))
		}
		for i, s := range spans {
			if s.Class != entity.Carved {
				t.Fatalf("%s: span %d is %v, want carved", when, i, s.Class)
			}
			if !reflect.DeepEqual(s.Loc, want[i]) {
				t.Errorf("%s: span %d at %d Loc = %+v, want %+v", when, i, s.Offset, s.Loc, want[i])
			}
		}
	}

	// The lookup over the uncarved tail reads what any lookup does; over the
	// carved runs it adds the namespaces, one read of A and B's records
	// together and one of their block's.
	c.Take()
	c.TakeReads()
	f.spans(file, tail, fileSize-tail)
	base, baseReads := c.Take(), c.TakeReads()
	check("committed", locA, locB, none, locA)
	const chunkRecords, blockRecords = 2, 1
	if got, reads := c.Take(), c.TakeReads(); got.Gets != base.Gets+namespaceRecords+chunkRecords+blockRecords || reads != baseReads+joinReads {
		t.Errorf("join cost: %d gets in %d reads, want %d gets in %d reads",
			got.Gets, reads, base.Gets+namespaceRecords+chunkRecords+blockRecords, baseReads+joinReads)
	}

	// The block is retired with its refs still live, as only a wrong count
	// lets it, and its reverse keys are gone, so the deleter's check passes
	// when it moves the block to deleted next.
	blk, ok := f.block(name)
	if !ok {
		t.Fatal("the committed block has no record")
	}
	blk.State, blk.NotBefore = entity.BlockRetired, f.clk.now().AddDate(0, 0, -1)
	rows(t, f.s, blockKey(f.ns, name), encodeBlock(blk), retiredKey(f.ns, blk.NotBefore, name), encodeEmpty())
	for _, h := range []entity.ChunkHash{a, b} {
		f.deleteUnder(reversePrefix(f.ns, h))
	}
	check("block retired", locA, locB, none, locA) // its object is still there
	blocks := f.s.Blocks(f.ns)
	if errs := blocks.MarkDeleted(ctx, []entity.BlockName{name}); errs[0] != nil {
		t.Fatalf("MarkDeleted: %v", errs[0])
	}
	check("block deleted", none, none, none, none)
	if err := blocks.Deleted(ctx, []entity.BlockName{name}); err != nil {
		t.Fatal(err)
	}
	if err := blocks.Prune(ctx, []entity.BlockName{name}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.chunkRec(a); ok {
		t.Fatal("A's chunk record survived its block's prune")
	}
	check("block pruned", none, none, none, none)

	// A chunk record naming a block with no record names no location.
	other := f.file(mib)
	cName, _ := f.commit(other, carry(chunk(3)), ref(0, mib, chunk(3), 1, 1))
	f.deleteUnder(blockKey(f.ns, cName))
	if s := f.spans(other, 0, mib); len(s) != 1 || s[0].Class != entity.Carved || !reflect.DeepEqual(s[0].Loc, none) {
		t.Errorf("a chunk in a block with no record: %+v, want one carved span with no Loc", s)
	}

	// A block whose record carries its encodings names its chunks' location
	// like any other, with those encodings. A decoder that refused the
	// record's version fails in f.block, before the check.
	encoded, eName, d := f.file(mib), f.name(), chunk(4)
	f.recordKeys(census(), "current")
	if _, err := f.tryCommitEncoded(eName, encoded, census(), carry(d), ref(0, mib, d, 1, 1)); err != nil {
		t.Fatal(err)
	}
	if eBlk, ok := f.block(eName); !ok || len(eBlk.Encodings) == 0 {
		t.Fatalf("the encoded block's record = %+v, %v; want one carrying its encodings", eBlk, ok)
	}
	wantE := entity.Location{Block: eName, Position: 0, Length: mib, BlockSize: blockSize, Encodings: census()} // tryCommitEncoded's size
	if s := f.spans(encoded, 0, mib); len(s) != 1 || s[0].Class != entity.Carved || !reflect.DeepEqual(s[0].Loc, wantE) {
		t.Errorf("a chunk in an encoded block: %+v, want one carved span with Loc %+v", s, wantE)
	}
}

// The join's reads grow with the lookup's results, never with the file's
// refs or the namespace's chunk records: a 4-ref extent of a 10⁴-ref file
// reads its refs and one record per chunk and block it names.
func testCoveringLocationCost(t *testing.T, open contentFixOpener) {
	var c *kv.Counting
	f := open(t, countingWrap(&c))
	const (
		nRefs    = 10_000
		nChunks  = 8         // each ref names the next chunk, so no two adjacent refs merge; one commit of 8 new refs fits every backend's K
		unit     = 64        // each ref's length
		chunkLen = 128 << 10 // holds the ref of the largest Skip, nRefs/nChunks units in
		extent   = 4         // refs the lookup reads
		at       = nRefs / 2
	)
	file := f.file(nRefs*unit + mib)
	chunks := make([]ChunkAt, nChunks)
	for i := range chunks {
		chunks[i] = ChunkAt{Hash: chunk(byte(i + 1)), Position: int64(i) * chunkLen, Length: chunkLen}
	}
	refs := make([]entity.ChunkRef, nRefs)
	for i := range refs {
		refs[i] = ref(int64(i)*unit, unit, chunks[i%nChunks].Hash, 1, 1)
		refs[i].Skip = int64(i/nChunks) * unit
	}
	// The commit records the chunks with the first ref of each; the rest are
	// written as the ref records the lookup reads, since a commit of 10⁴
	// refs costs more than the lookup it sets up.
	f.commit(file, chunks, refs[:nChunks]...)
	gen := f.refs(file)[0].NSGen
	const perTxn = 1_000
	for i := nChunks; i < nRefs; i += perTxn {
		var kvs [][]byte
		for _, r := range refs[i:min(i+perTxn, nRefs)] {
			r.File, r.NSGen = file, gen
			kvs = append(kvs, refKey(f.share, file, r.Offset), encodeRef(r))
		}
		rows(t, f.s, kvs...)
	}

	c.Take()
	c.TakeReads()
	f.spans(file, nRefs*unit, mib) // the uncarved tail: the lookup without the join
	base, baseReads := c.Take(), c.TakeReads()
	spans := f.spans(file, at*unit, extent*unit)
	got, reads := c.Take(), c.TakeReads()
	if len(spans) != extent {
		t.Fatalf("Covering(%d, %d): %d spans, want %d", at*unit, extent*unit, len(spans), extent)
	}
	for i, s := range spans {
		if s.Loc.Length != chunkLen {
			t.Errorf("span %d Loc = %+v, want a %d-byte chunk", i, s.Loc, chunkLen)
		}
	}
	// The namespaces, the extent's distinct chunks, their one block.
	const blockRecords = 1 // every chunk is in the one block
	if want := base.Gets + namespaceRecords + extent + blockRecords; got.Gets != want {
		t.Errorf("Covering(%d, %d) join: gets = %d, want %d", at*unit, extent*unit, got.Gets, want)
	}
	if reads != baseReads+joinReads {
		t.Errorf("Covering(%d, %d) join: reads = %d, want %d", at*unit, extent*unit, reads, baseReads+joinReads)
	}
	// Each kind's scan reads at most one record past the extent.
	const kinds = 3
	if want := base.Scanned + extent + kinds; got.Scanned > want {
		t.Errorf("scanned %d records, want at most %d", got.Scanned, want)
	}
}

// deleteUnder deletes every key with the given prefix.
func (f *cfix) deleteUnder(prefix []byte) {
	f.t.Helper()
	if err := f.s.kv.Update(context.Background(), func(tx kv.Txn) error {
		var del [][]byte
		for row, err := range tx.Scan(prefix, nil) {
			if err != nil {
				return err
			}
			del = append(del, row.Key)
		}
		for _, k := range del {
			if err := tx.Delete(k); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		f.t.Fatal(err)
	}
}
