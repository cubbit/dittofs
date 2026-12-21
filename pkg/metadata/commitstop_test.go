package metadata

import (
	"context"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// zeroRef is a zero ref over [off, off+length) at version v.
func zeroRef(off, length int64, v uint64) entity.ChunkRef {
	return entity.ChunkRef{Offset: off, Length: length, Oldest: entity.VersionOf(v), Newest: entity.VersionOf(v)}
}

// A zero-ref commit replaces a file's data ref with a zero ref: no intent,
// no block or chunk record of its own, the replaced chunk's count dropped
// and its block retired, the file's fence written.
func TestZeroRefCommit(t *testing.T) {
	f := newContentFix(t, nil)
	ctx := context.Background()
	file := f.file(mib)
	a := chunk(1)
	k1, _ := f.commit(file, carry(a), ref(0, mib, a, 1, 1))
	counts := &kv.Counting{KV: f.s.kv}
	s := &Store{kv: counts, k: f.s.k}

	res, err := s.Content().Commit(ctx, BlockCommit{Namespace: f.ns, Files: []FileCommit{{Share: f.share, File: file, Refs: []entity.ChunkRef{zeroRef(0, mib, 2)}}}})
	if err != nil {
		t.Fatalf("zero-ref commit: %v", err)
	}
	if got := res[file]; len(got) != 1 || got[0] != entity.ExtentOf(0, mib) {
		t.Errorf("zero-ref commit reported %v, want [0, 1 MiB)", got)
	}
	// The fence, the old ref and its reverse key deleted, the zero ref, A's
	// record, K1's record and its GC index key: no intent delete, no block or
	// chunk record of its own.
	if w := counts.TakeUpdates().MostWrites; w != 7 {
		t.Errorf("zero-ref commit wrote %d keys, want 7", w)
	}
	if sp := f.spans(file, 0, mib); len(sp) != 1 || sp[0].Class != entity.Carved || !sp[0].Ref.IsZeroRef() || sp[0].Extent != entity.ExtentOf(0, mib) {
		t.Errorf("Covering after the zero-ref commit = %+v, want one carved zero ref over [0, 1 MiB)", sp)
	}
	if rec, _ := f.chunkRec(a); rec.Refcount != 0 || rec.Block != k1 {
		t.Errorf("A after the zero-ref commit = %+v, want count 0, owned by K1", rec)
	}
	if blk, _ := f.block(k1); blk.State != entity.BlockRetired {
		t.Errorf("K1 after its last ref went = %+v, want retired", blk)
	}
	if _, ok := f.block(entity.BlockName{}); ok {
		t.Error("the zero-ref commit wrote a block record under the zero name")
	}
	f.checkCounts()

	if _, err := f.s.Content().Commit(ctx, BlockCommit{Namespace: f.ns, Chunks: carry(chunk(2)),
		Files: []FileCommit{{Share: f.share, File: file, Refs: []entity.ChunkRef{zeroRef(0, mib, 3)}}}}); !errors.Is(err, ErrInconsistent) {
		t.Errorf("zero-ref commit carrying a chunk: %v, want ErrInconsistent", err)
	}

	// Abandon through the content view consumes the intent: its commit is
	// refused.
	name := f.name()
	if err := f.s.Content().Intend(ctx, f.ns, name, Intent{Domain: DomainShard}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Content().Abandon(ctx, f.ns, []entity.BlockName{name}); err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	if _, err := f.s.Content().Commit(ctx, BlockCommit{Namespace: f.ns, Name: name, Chunks: carry(chunk(3)),
		Files: []FileCommit{{Share: f.share, File: file, Refs: []entity.ChunkRef{ref(0, mib, chunk(3), 4, 4)}}}}); !errors.Is(err, ErrNoIntent) {
		t.Errorf("commit after Abandon: %v, want ErrNoIntent", err)
	}
}

// A commit planned within K against refs a later commit split applies only
// the leading files that still fit, names only those, and writes at most K
// keys; a zero-ref commit stops the same way.
func TestCommitStopsAtK(t *testing.T) {
	const k = 18 // a block and three files of one new ref each: 3 + 3 × (1 + 4)
	_, fixed, _ := worstCosts()
	var counts *kv.Counting
	f := newContentFix(t, func(db kv.KV) kv.KV {
		lim := db.Limits()
		lim.TxnEntries = len(fixed) + k
		counts = &kv.Counting{KV: limitsKV{KV: db, lim: lim}}
		return counts
	})
	ctx := context.Background()
	b := f.s.Content().Budget()
	if b.K != k {
		t.Fatalf("Budget().K = %d, want %d", b.K, k)
	}
	if plan := b.Block + 3*(b.File+b.NewRef); plan != k {
		t.Fatalf("the three files' plan charges %d keys, want K %d", plan, k)
	}

	f1, f2, f3 := f.file(mib), f.file(mib), f.file(mib)
	// After the plan, a commit lands a ref under the second file, which the
	// planned ref now replaces.
	x := chunk(9)
	f.commit(f2, carry(x), ref(0, mib, x, 1, 1))

	c1, c2, c3 := chunk(1), chunk(2), chunk(3)
	name := f.name()
	if err := f.s.Content().Intend(ctx, f.ns, name, Intent{Domain: DomainShard}); err != nil {
		t.Fatal(err)
	}
	counts.TakeUpdates()
	res, err := f.s.Content().Commit(ctx, BlockCommit{Namespace: f.ns, Name: name, Size: 3 * mib, Chunks: carry(c1, c2, c3), Files: []FileCommit{
		{Share: f.share, File: f1, Refs: []entity.ChunkRef{ref(0, mib, c1, 2, 2)}},
		{Share: f.share, File: f2, Refs: []entity.ChunkRef{ref(0, mib, c2, 2, 2)}},
		{Share: f.share, File: f3, Refs: []entity.ChunkRef{ref(0, mib, c3, 2, 2)}},
	}})
	if err != nil {
		t.Fatalf("commit over K: %v", err)
	}
	if w := counts.TakeUpdates().MostWrites; w > k {
		t.Errorf("commit over K wrote %d keys, want at most K %d", w, k)
	}
	if len(res) != 1 || len(res[f1]) != 1 {
		t.Errorf("commit over K reported %v, want the first file only", res)
	}
	if r := f.refs(f1); len(r) != 1 || r[0].Chunk != c1 {
		t.Errorf("first file's refs = %+v, want C1's", r)
	}
	if r := f.refs(f2); len(r) != 1 || r[0].Chunk != x {
		t.Errorf("second file's refs = %+v, want X's, untouched", r)
	}
	if r := f.refs(f3); len(r) != 0 {
		t.Errorf("third file's refs = %+v, want none: it follows a file that did not fit", r)
	}
	f.checkCounts()

	// Zero refs over three files with a data ref each: one file costs
	// File + NewRef + Replaced, 12 keys, so only the first fits K.
	z := []entity.FileID{f.file(mib), f.file(mib), f.file(mib)}
	var files []FileCommit
	for i, id := range z {
		h := chunk(byte(20 + i))
		f.commit(id, carry(h), ref(0, mib, h, 1, 1))
		files = append(files, FileCommit{Share: f.share, File: id, Refs: []entity.ChunkRef{zeroRef(0, mib, 2)}})
	}
	counts.TakeUpdates()
	res, err = f.s.Content().Commit(ctx, BlockCommit{Namespace: f.ns, Files: files})
	if err != nil {
		t.Fatalf("zero-ref commit over K: %v", err)
	}
	if w := counts.TakeUpdates().MostWrites; w > k {
		t.Errorf("zero-ref commit over K wrote %d keys, want at most K %d", w, k)
	}
	if len(res) != 1 || len(res[z[0]]) != 1 {
		t.Errorf("zero-ref commit over K reported %v, want the first file only", res)
	}
	if r := f.refs(z[1]); len(r) != 1 || r[0].IsZeroRef() {
		t.Errorf("second file's refs after the zero-ref commit = %+v, want its data ref", r)
	}
	f.checkCounts()
}
