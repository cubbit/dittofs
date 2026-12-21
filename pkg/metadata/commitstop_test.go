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

func TestZeroRefCommit(t *testing.T) { localBackends(t, runZeroRefCommit) }

// A zero-ref commit replaces a file's data ref with a zero ref: no intent,
// no block or chunk record of its own, the replaced chunk's count dropped
// and its block retired, the file's fence written.
func runZeroRefCommit(t *testing.T, open func(testing.TB) kv.KV) {
	counts := &kv.Counting{KV: open(t)}
	f := newContentFixOn(t, counts, nil)
	ctx := context.Background()
	file := f.file(mib)
	a := chunk(1)
	k1, _ := f.commit(file, carry(a), ref(0, mib, a, 1, 1))
	zero := func(files ...FileCommit) (CommitResult, error) {
		return f.s.Content().Commit(ctx, BlockCommit{Namespace: f.ns, Files: files})
	}
	one := func(file entity.FileID, refs ...entity.ChunkRef) FileCommit {
		return FileCommit{Share: f.share, File: file, Refs: refs}
	}

	counts.TakeUpdates()
	res, err := zero(one(file, zeroRef(0, mib, 2)))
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

	for _, c := range []struct {
		what string
		bc   BlockCommit
	}{
		{"carrying a chunk", BlockCommit{Namespace: f.ns, Chunks: carry(chunk(2)), Files: []FileCommit{one(file, zeroRef(0, mib, 3))}}},
		{"carrying a data ref", BlockCommit{Namespace: f.ns, Files: []FileCommit{one(file, ref(0, mib, a, 3, 3))}}},
		{"naming a file twice", BlockCommit{Namespace: f.ns, Files: []FileCommit{one(file, zeroRef(0, 1, 3)), one(file, zeroRef(1, 1, 3))}}},
	} {
		if _, err := f.s.Content().Commit(ctx, c.bc); !errors.Is(err, ErrInconsistent) {
			t.Errorf("zero-ref commit %s: %v, want ErrInconsistent", c.what, err)
		}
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
		Files: []FileCommit{one(file, ref(0, mib, chunk(3), 4, 4))}}); !errors.Is(err, ErrNoIntent) {
		t.Errorf("commit after Abandon: %v, want ErrNoIntent", err)
	}
}

func TestCommitStopsAtK(t *testing.T) { localBackends(t, runCommitStopsAtK) }

// A commit planned within K against refs a later commit split applies only
// the leading files that still fit, names only those, and writes at most K
// keys; a zero-ref commit stops the same way.
func runCommitStopsAtK(t *testing.T, open func(testing.TB) kv.KV) {
	const k = 18 // a block and three files of one new ref each: 3 + 3 × (1 + 4)
	_, fixed, _ := worstCosts()
	db := open(t)
	lim := db.Limits()
	lim.TxnEntries = len(fixed) + k
	counts := &kv.Counting{KV: limitsKV{KV: db, lim: lim}}
	f := newContentFixOn(t, counts, nil)
	ctx := context.Background()
	b := f.s.Content().Budget()
	if b.K != k {
		t.Fatalf("Budget().K = %d, want %d", b.K, k)
	}
	if plan := b.Block + 3*(b.File+b.NewRef); plan != k {
		t.Fatalf("the three files' plan charges %d keys, want K %d", plan, k)
	}
	one := func(file entity.FileID, refs ...entity.ChunkRef) FileCommit {
		return FileCommit{Share: f.share, File: file, Refs: refs}
	}
	// commit intends a block carrying chunks and commits it with files,
	// returning its result and the most keys its transaction wrote.
	commit := func(what string, chunks []ChunkAt, files ...FileCommit) (CommitResult, int, error) {
		t.Helper()
		name := f.name()
		if err := f.s.Content().Intend(ctx, f.ns, name, Intent{Domain: DomainShard}); err != nil {
			t.Fatal(err)
		}
		counts.TakeUpdates()
		res, err := f.s.Content().Commit(ctx, BlockCommit{Namespace: f.ns, Name: name, Size: mib, Chunks: chunks, Files: files})
		w := counts.TakeUpdates().MostWrites
		if err == nil && w > k {
			t.Errorf("%s wrote %d keys, want at most K %d", what, w, k)
		}
		return res, w, err
	}

	f1, f2, f3 := f.file(mib), f.file(mib), f.file(mib)
	// After the plan, a commit lands a ref under the second file, which the
	// planned ref now replaces.
	x := chunk(9)
	f.commit(f2, carry(x), ref(0, mib, x, 1, 1))

	c1, c2, c3 := chunk(1), chunk(2), chunk(3)
	res, _, err := commit("a commit over K", carry(c1, c2, c3),
		one(f1, ref(0, mib, c1, 2, 2)), one(f2, ref(0, mib, c2, 2, 2)), one(f3, ref(0, mib, c3, 2, 2)))
	if err != nil {
		t.Fatalf("commit over K: %v", err)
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

	// Pending removals newer than a ref leave its cut more pieces than two:
	// three holes in the left side of M's ref make the split keep five, 13
	// keys for the cut, and the file passes K.
	fm, m := f.file(mib), chunk(30)
	f.commit(fm, carry(m), ref(0, mib, m, 1, 1))
	if err := f.s.kv.Update(ctx, func(tx kv.Txn) error {
		for i, off := range []int64{100, 300, 500} {
			hole := entity.Removal{Version: entity.VersionOf(uint64(5 + i)), Extent: entity.ExtentOf(off, off+100), Kind: entity.RemoveDeallocate}
			if err := putRemoval(tx, f.share, fm, hole); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	nc := chunk(31)
	res, _, err = commit("a cut of many pieces", carry(nc), one(fm, ref(mib/2, 1, nc, 8, 8)))
	if err != nil {
		t.Fatalf("commit of a cut of many pieces: %v", err)
	}
	if len(res) != 0 {
		t.Errorf("commit of a cut of many pieces reported %v, want none: the file passes K", res)
	}
	if r := f.refs(fm); len(r) != 1 || r[0].Chunk != m {
		t.Errorf("refs of the file with removals = %+v, want M's, untouched", r)
	}

	// A block whose own keys pass K is refused before it writes anything.
	var many []entity.ChunkHash
	for i := range k - b.Block + 1 {
		many = append(many, chunk(byte(40+i)))
	}
	if _, w, err := commit("a block over K", carry(many...)); !errors.Is(err, ErrLimits) || w != 0 {
		t.Errorf("commit of a block of %d chunks: %v, %d keys written, want ErrLimits and none", len(many), err, w)
	}

	// Zero refs over three files with a data ref each: one file costs
	// File + NewRef + Replaced, 12 keys, so only the first fits K.
	z := []entity.FileID{f.file(mib), f.file(mib), f.file(mib)}
	var files []FileCommit
	for i, id := range z {
		h := chunk(byte(20 + i))
		f.commit(id, carry(h), ref(0, mib, h, 1, 1))
		files = append(files, one(id, zeroRef(0, mib, 2)))
	}
	counts.TakeUpdates()
	res, err = f.s.Content().Commit(ctx, BlockCommit{Namespace: f.ns, Files: files})
	if err != nil {
		t.Fatalf("zero-ref commit over K: %v", err)
	}
	if w := counts.TakeUpdates().MostWrites; w > k {
		t.Errorf("zero-ref commit over K wrote %d keys, want at most K %d", w, k)
	}
	if len(res) != 1 || len(res[z[0]]) != 1 || res[z[0]][0] != entity.ExtentOf(0, mib) {
		t.Errorf("zero-ref commit over K reported %v, want the first file's [0, 1 MiB) only", res)
	}
	for _, id := range z[1:] {
		if r := f.refs(id); len(r) != 1 || r[0].IsZeroRef() {
			t.Errorf("refs of file %v after the zero-ref commit = %+v, want its data ref", id, r)
		}
	}
	f.checkCounts()
}
