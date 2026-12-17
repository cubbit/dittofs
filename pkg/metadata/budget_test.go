package metadata

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
)

// costs is b, the worst cost of one key, and F, the fixed bytes of a batch,
// as keyBudget sums them.
func costs() (b, F int) {
	perKey, fixed, reads := worstCosts()
	for _, c := range perKey {
		b = max(b, c.bytes())
	}
	for _, c := range append(fixed, reads...) {
		F += c.bytes()
	}
	return b, F
}

func TestKeyBudget(t *testing.T) {
	b, F := costs()
	_, fixed, _ := worstCosts()
	base := kv.TxnLimits{Key: 1 << 16, Value: 1 << 20, TxnBytes: 8 << 20, TxnEntries: 0}
	k, err := keyBudget(base)
	if err != nil || k != (base.TxnBytes-F)/b {
		t.Fatalf("bytes-bound K = %d, %v; want %d", k, err, (base.TxnBytes-F)/b)
	}
	// A batch of K worst-case keys fits; one more does not.
	if F+k*b > base.TxnBytes || F+(k+1)*b <= base.TxnBytes {
		t.Errorf("K %d is not the largest batch that fits", k)
	}
	entries := base
	entries.TxnEntries = 50
	if k, _ := keyBudget(entries); k != 50-len(fixed) {
		t.Errorf("entry-bound K = %d, want %d", k, 50-len(fixed))
	}
	// A read writes no entry: the entry floor is the fixed records and the
	// floor's keys.
	entries.TxnEntries = len(fixed) + floorKeys - 1
	if _, err := keyBudget(entries); !errors.Is(err, ErrLimits) {
		t.Errorf("an entry limit one key below the floor: %v, want ErrLimits", err)
	}
	entries.TxnEntries++
	if k, err := keyBudget(entries); err != nil || k != floorKeys {
		t.Errorf("an entry limit at the floor: K = %d, %v; want %d", k, err, floorKeys)
	}
	small := base
	small.Value = 1 << 10 // a block record with its carried list does not fit
	if _, err := keyBudget(small); !errors.Is(err, ErrLimits) {
		t.Errorf("value limit below a record: %v", err)
	}
}

func TestOpenComputesKeyBudget(t *testing.T) {
	s := openStore(t)
	if got := s.Content().Budget().K; got != s.k || got < floorKeys {
		t.Fatalf("Budget().K = %d, store K %d, floor %d", got, s.k, floorKeys)
	}
	t.Logf("K on badger in memory: %d", s.k)
}

// The floor and the per-item counts over Badger in memory and on disk.
// TestKeyFloorFDB runs them on FoundationDB.
func TestKeyFloor(t *testing.T) {
	for _, c := range []struct {
		name string
		opts func(t testing.TB) badgerkv.Options
	}{
		{"memory", func(testing.TB) badgerkv.Options { return badgerkv.Options{} }},
		{"badger", func(t testing.TB) badgerkv.Options { return badgerkv.Options{Dir: t.TempDir()} }},
	} {
		t.Run(c.name, func(t *testing.T) {
			runKeyFloor(t, func(tb testing.TB) kv.KV {
				db, err := badgerkv.Open(c.opts(tb))
				if err != nil {
					tb.Fatal(err)
				}
				tb.Cleanup(func() {
					if err := db.Close(); err != nil {
						tb.Error(err)
					}
				})
				return db
			})
		})
	}
}

// floorReads is what an offload commit's tracked reads cost beside the
// fence, as RFC 6 §5.2 names them, built here rather than by the store: its
// put intent, the primary's node record, and one key record per material
// at the longest ID the provider mints, every byte one that the key
// encoding escapes. A read's cost is its key and its conflict range.
func floorReads() (keys [][]byte, cost int) {
	var ns entity.NamespaceID
	keys = [][]byte{intentKey(ns, entity.BlockName{}), nodeKey(entity.NodeID{})}
	for range maxBlockMaterials {
		keys = append(keys, keyRecordKeyOf(ns, bytes.Repeat([]byte{0}, maxKeyRecordID)))
	}
	for _, k := range keys {
		cost += 2 * len(k)
	}
	return keys, cost
}

// keyRecordKeyOf is a data key's record key, NS‖ns‖key‖kind‖keyID, as
// RFC 16 §4.2 lays it out.
func keyRecordKeyOf(ns entity.NamespaceID, id []byte) []byte {
	return keys.String(append(keys.ID([]byte{keys.KindNS}, ns[:]), keys.NSKey, keys.KeyData), id)
}

// runKeyFloor is RFC 6 §11.2's "K floor" row over the backend open builds,
// with the limits lowered by limitsKV, which enforces them: limits giving K
// one below the floor are refused, naming both; at the floor the store opens
// and one chunk's commit, its tracked reads made, commits within them. Then
// each Budget count is held to the keys kv.Counting sees the commit write.
func runKeyFloor(t *testing.T, open func(testing.TB) kv.KV) {
	ctx := context.Background()
	b, _ := costs()
	_, fixed, _ := worstCosts()
	Fw := 0
	for _, c := range fixed {
		Fw += c.bytes()
	}
	reads, readCost := floorReads()
	db := open(t)
	at := db.Limits()
	at.TxnEntries, at.TxnBytes = 0, Fw+readCost+floorKeys*b

	below := at
	below.TxnBytes--
	if err := Init(ctx, db, [16]byte{1}); err != nil {
		t.Fatal(err)
	}
	_, err := Open(ctx, limitsKV{KV: db, lim: below})
	if !errors.Is(err, ErrLimits) {
		t.Fatalf("Open one byte below the floor's limits: %v, want ErrLimits", err)
	}
	for _, want := range []string{fmt.Sprintf("K is %d keys", floorKeys-1), fmt.Sprintf("floor of %d", floorKeys)} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Open's refusal %q does not name %q", err, want)
		}
	}

	counts := &kv.Counting{KV: limitsKV{KV: open(t), lim: at}}
	f := newContentFixOn(t, counts, nil)
	if got := f.s.Content().Budget(); got.K != floorKeys {
		t.Fatalf("Budget().K at the floor's limits = %d, want %d", got.K, floorKeys)
	}
	budget := f.s.Content().Budget()

	// commit intends name, then commits bc after the tracked reads, in one
	// transaction, and returns the most keys an Update of the commit wrote.
	commit := func(bc BlockCommit, tracked ...[]byte) int {
		t.Helper()
		bc.Namespace = f.ns
		if err := f.s.Content().Intend(ctx, f.ns, bc.Name, Intent{Domain: DomainShard}); err != nil {
			t.Fatal(err)
		}
		counts.TakeUpdates()
		err := f.s.kv.Update(ctx, func(tx kv.Txn) error {
			for _, k := range tracked {
				if _, _, err := get(tx, k); err != nil {
					return err
				}
			}
			_, err := commitBlock(tx, bc)
			return err
		})
		if err != nil {
			t.Fatalf("commit of %s within the floor's limits: %v", bc.Name, err)
		}
		return counts.TakeUpdates().MostWrites
	}
	one := func(file entity.FileID, refs ...entity.ChunkRef) FileCommit {
		return FileCommit{Share: f.share, File: file, Refs: refs}
	}

	// A block of a new chunk with one ref and two files with none: the chunk
	// record repointed and then counted, and a fence per file.
	f1, f2, f3 := f.file(mib), f.file(mib), f.file(mib)
	e := chunk(5)
	if got, want := commit(BlockCommit{Name: f.name(), Chunks: carry(e), Files: []FileCommit{one(f1, ref(0, mib, e, 1, 1)), one(f2), one(f3)}}),
		budget.Block+3*budget.File+budget.NewRef; got > want {
		t.Errorf("a block, a new chunk's ref and three files wrote %d keys, over the Budget's %d", got, want)
	}

	// X carries A, under a ref of file, and C, under none: C's record names
	// live X with no count.
	file := f.file(3 * mib)
	a, c := chunk(1), chunk(2)
	x, _ := f.commit(file, carry(a, c), ref(0, 3*mib, a, 1, 1))

	// A ref of C on another file adopts it: its record counted, and X's
	// record with it; the block, owning no record, is born retired.
	if got, want := commit(BlockCommit{Name: f.name(), Chunks: carry(c), Files: []FileCommit{one(f2, ref(0, mib, c, 2, 2))}}),
		budget.Block+budget.File+budget.NewRef; got > want {
		t.Errorf("one ref adopting a chunk wrote %d keys, over the Budget's %d", got, want)
	}

	// The floor's commit: one chunk's ref inside A's, which it splits, with
	// every tracked read RFC 6 §5.2 counts.
	d := chunk(3)
	if got := commit(BlockCommit{Name: f.name(), Chunks: carry(d), Files: []FileCommit{one(file, ref(mib, mib, d, 2, 2))}}, reads...); got > floorKeys {
		t.Errorf("one chunk's commit splitting a ref wrote %d keys, over the floor's %d", got, floorKeys)
	}
	if refs := f.refs(file); len(refs) != 3 || refs[1].Chunk != d {
		t.Errorf("file's refs after the floor's commit = %+v, want A's split around D's", refs)
	}
	if rec, _ := f.chunkRec(c); rec.Block != x || rec.Refcount != 1 {
		t.Errorf("C after its adoption = %+v, want owned by X, counted once", rec)
	}
}

// limitsKV reports lim as its limits and enforces them as TxnLimits counts
// them: a transaction past TxnBytes or TxnEntries fails with
// kv.ErrTooLarge, from the call that took it there. Every call passes
// through to the backend, whose own limits are larger.
type limitsKV struct {
	kv.KV
	lim kv.TxnLimits
}

func (l limitsKV) Limits() kv.TxnLimits { return l.lim }

func (l limitsKV) Update(ctx context.Context, fn func(kv.Txn) error) error {
	return l.KV.Update(ctx, func(tx kv.Txn) error { return fn(&limitsTxn{Txn: tx, lim: l.lim}) })
}

type limitsTxn struct {
	kv.Txn
	lim            kv.TxnLimits
	bytes, entries int
}

func (t *limitsTxn) charge(n, entries int) error {
	t.bytes += n
	t.entries += entries
	if t.bytes > t.lim.TxnBytes || (t.lim.TxnEntries > 0 && t.entries > t.lim.TxnEntries) {
		return fmt.Errorf("%w: %d bytes, %d entries", kv.ErrTooLarge, t.bytes, t.entries)
	}
	return nil
}

func (t *limitsTxn) Get(key []byte) ([]byte, error) {
	if err := t.charge(len(key), 0); err != nil {
		return nil, err
	}
	return t.Txn.Get(key)
}

func (t *limitsTxn) GetMany(ks [][]byte) ([][]byte, error) {
	for _, k := range ks {
		if err := t.charge(len(k), 0); err != nil {
			return nil, err
		}
	}
	return t.Txn.GetMany(ks)
}

func (t *limitsTxn) Guard(key []byte) error {
	if err := t.charge(len(key), 0); err != nil {
		return err
	}
	return t.Txn.Guard(key)
}

func (t *limitsTxn) GuardRange(prefix []byte) error {
	if err := t.charge(len(prefix), 0); err != nil {
		return err
	}
	return t.Txn.GuardRange(prefix)
}

func (t *limitsTxn) Set(key, value []byte) error {
	if len(key) > t.lim.Key || len(value) > t.lim.Value {
		return fmt.Errorf("%w: a record of %d+%d bytes", kv.ErrTooLarge, len(key), len(value))
	}
	if err := t.charge(len(key)+len(value), 1); err != nil {
		return err
	}
	return t.Txn.Set(key, value)
}

func (t *limitsTxn) Delete(key []byte) error {
	if err := t.charge(len(key), 1); err != nil {
		return err
	}
	return t.Txn.Delete(key)
}
