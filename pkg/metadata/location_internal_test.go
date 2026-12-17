package metadata

import (
	"context"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
)

// contentFixOpener opens the content fixture over one backend, its store
// wrapped by wrap when that is set.
type contentFixOpener func(t testing.TB, wrap func(kv.KV) kv.KV) *cfix

// locationBackends are the backends the location tests run over here:
// Badger in memory and on disk. The foundationdb build adds FoundationDB.
var locationBackends = []struct {
	name string
	open contentFixOpener
}{
	{"memory", newContentFix},
	{"disk", func(t testing.TB, wrap func(kv.KV) kv.KV) *cfix {
		return newContentFixWith(t, badgerkv.Options{Dir: t.TempDir()}, wrap)
	}},
}

func TestCoveringLocation(t *testing.T) {
	for _, b := range locationBackends {
		t.Run(b.name, func(t *testing.T) { testCoveringLocation(t, b.open) })
	}
}

func TestCoveringLocationCost(t *testing.T) {
	for _, b := range locationBackends {
		t.Run(b.name, func(t *testing.T) { testCoveringLocationCost(t, b.open) })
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
		tail      = 7 * mib / 2 // past the last ref: uncarved
	)
	file := f.file(fileSize)
	a, b := chunk(1), chunk(2)
	again := ref(3*mib, mib/2, a, 1, 1) // A's second half, a second span of A
	again.Skip = mib / 2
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
			if s.Loc != want[i] {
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
	const chunkRecords, blockRecords, joinReads = 2, 1, 3
	if got, reads := c.Take(), c.TakeReads(); got.Gets != base.Gets+1+chunkRecords+blockRecords || reads != baseReads+joinReads {
		t.Errorf("join cost: %d gets in %d reads, want %d gets in %d reads",
			got.Gets, reads, base.Gets+1+chunkRecords+blockRecords, baseReads+joinReads)
	}

	// The block moves to deleted with its refs still live, as only a wrong
	// count lets it: its reverse keys are gone, so the deleter's check passes.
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
	if s := f.spans(other, 0, mib); len(s) != 1 || s[0].Class != entity.Carved || s[0].Loc != none {
		t.Errorf("a chunk in a block with no record: %+v, want one carved span with no Loc", s)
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
		nChunks  = 64 // each ref names the next chunk, so no two adjacent refs merge
		unit     = 64 // each ref's length
		chunkLen = 16 << 10
		extent   = 4 // refs the lookup reads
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
	if want := base.Gets + 1 + extent + 1; got.Gets != want {
		t.Errorf("gets = %d, want %d", got.Gets, want)
	}
	const joinReads = 3
	if reads != baseReads+joinReads {
		t.Errorf("reads = %d, want %d", reads, baseReads+joinReads)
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
