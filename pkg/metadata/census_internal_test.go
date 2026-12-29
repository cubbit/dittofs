package metadata

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/sim"
)

// sealedBy is what a put sealed under one data key reports: a transform
// without a material, then the encrypting one naming the key.
func sealedBy(key string) []entity.Encoding {
	return []entity.Encoding{
		{
			Transform: 1,
			Version:   1,
			Applied:   true,
		},
		{
			Transform: 2,
			Version:   1,
			Applied:   true,
			Material: []entity.MaterialRef{
				{
					Kind:        "data-key",
					ID:          key,
					Fingerprint: [32]byte{31: 7},
				},
			},
		},
	}
}

// wide is materials distinct materials of one transform, then plain
// transforms that take none: one census entry each.
func wide(materials, plain int) []entity.Encoding {
	out := []entity.Encoding{
		{
			Transform: 1000,
		},
	}

	for i := range materials {
		out[0].Material = append(out[0].Material, entity.MaterialRef{
			Kind: "data-key",
			ID:   string(rune('a' + i)),
		})
	}

	for i := range plain {
		out = append(out, entity.Encoding{Transform: uint16(i)})
	}

	return out
}

// encoded commits a block of one new chunk under encs, live under a ref of a
// file of its own, with a key record for each key encs name.
func (f *cfix) encoded(encs []entity.Encoding) (entity.BlockName, entity.FileID) {
	f.t.Helper()

	f.recordKeys(encs, "current")

	name, file := f.name(), f.file(mib)
	h := entity.ChunkHash(name)

	if _, err := f.tryCommitEncoded(name, file, encs, carry(h), ref(0, mib, h, 1, 1)); err != nil {
		f.t.Fatal(err)
	}

	return name, file
}

// prunable commits a block under encs, drops its last ref and takes it to
// deleted with its object gone, so Prune may remove it.
func (f *cfix) prunable(encs []entity.Encoding) entity.BlockName {
	f.t.Helper()

	name, file := f.encoded(encs)
	f.retire(file)
	f.expire(name)

	return name
}

// retire replaces a file's data ref with a zero ref, which retires the block
// it named.
func (f *cfix) retire(file entity.FileID) {
	f.t.Helper()

	if _, err := f.s.Content().Commit(context.Background(), BlockCommit{
		Namespace: f.ns,
		Files:     []FileCommit{f.fc(file, zeroRef(0, mib, 2))},
	}); err != nil {
		f.t.Fatal(err)
	}
}

// expire moves a retired block to deleted, its object gone.
func (f *cfix) expire(name entity.BlockName) {
	f.t.Helper()

	ctx, names := context.Background(), []entity.BlockName{name}

	f.due(name)

	if errs := f.s.Blocks(f.ns).MarkDeleted(ctx, names); errs[0] != nil {
		f.t.Fatal(errs[0])
	}

	if err := f.s.Blocks(f.ns).Deleted(ctx, names); err != nil {
		f.t.Fatal(err)
	}
}

// deltas and totals are how many rows of each the namespace holds.
func (f *cfix) deltas() int {
	return f.rows(censusDeltasPrefix(f.ns))
}

func (f *cfix) totals() int {
	return f.rows(censusTotalsPrefix(f.ns))
}

// trackingKV records every key and every prefix an Update reads or guards,
// and holds the first try of the two Updates after pairUp until both have
// run, so the two commit from snapshots that saw neither.
type trackingKV struct {
	kv.KV

	mu    sync.Mutex
	read  [][]byte
	after [][]byte // the key each Scan of an Update starts after
	tries int
	pair  *sync.WaitGroup
	free  int // the Updates the pair still waits for
}

func (k *trackingKV) pairUp() {
	k.mu.Lock()
	defer k.mu.Unlock()

	k.read, k.tries = nil, 0
	k.pair, k.free = &sync.WaitGroup{}, 2
	k.pair.Add(k.free)
}

func (k *trackingKV) note(keys ...[]byte) {
	k.mu.Lock()
	defer k.mu.Unlock()

	for _, key := range keys {
		k.read = append(k.read, bytes.Clone(key))
	}
}

func (k *trackingKV) Update(ctx context.Context, fn func(kv.Txn) error) error {
	k.mu.Lock()
	first := k.free > 0

	if first {
		k.free--
	}

	pair := k.pair
	k.mu.Unlock()

	return k.KV.Update(ctx, func(tx kv.Txn) error {
		k.mu.Lock()
		k.tries++
		k.mu.Unlock()

		err := fn(&trackingTxn{tx, k})

		if first {
			first = false

			pair.Done()
			pair.Wait()
		}

		return err
	})
}

type trackingTxn struct {
	kv.Txn

	k *trackingKV
}

func (t *trackingTxn) Get(key []byte) ([]byte, error) {
	t.k.note(key)

	return t.Txn.Get(key)
}

func (t *trackingTxn) GetMany(keys [][]byte) ([][]byte, error) {
	t.k.note(keys...)

	return t.Txn.GetMany(keys)
}

func (t *trackingTxn) Versions(keys [][]byte) ([]uint64, error) {
	t.k.note(keys...)

	return t.Txn.Versions(keys)
}

func (t *trackingTxn) Scan(prefix, after []byte) iter.Seq2[kv.KeyValue, error] {
	t.k.note(prefix)

	t.k.mu.Lock()
	t.k.after = append(t.k.after, bytes.Clone(after))
	t.k.mu.Unlock()

	return t.Txn.Scan(prefix, after)
}

func (t *trackingTxn) Before(prefix, key []byte) (kv.KeyValue, bool, error) {
	t.k.note(prefix)

	return t.Txn.Before(prefix, key)
}

func (t *trackingTxn) Guard(key []byte) error {
	t.k.note(key)

	return t.Txn.Guard(key)
}

func (t *trackingTxn) GuardRange(prefix []byte) error {
	t.k.note(prefix)

	return t.Txn.GuardRange(prefix)
}

// RFC 5 §5.3 counts a block's encodings in the transaction that creates or
// prunes it. Neither reads the census: a counter read there would make every
// two commits under one key conflict, so a busy namespace would retry its
// commits for ever.
func TestCensusCountingReadsNoCounter(t *testing.T) {
	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			var track *trackingKV

			f := b.open(t, func(db kv.KV) kv.KV {
				track = &trackingKV{KV: db}

				return track
			})
			blocks := f.s.Blocks(f.ns)
			ctx := t.Context()

			commit := func() func() error {
				name, file := f.name(), f.file(mib)
				h := entity.ChunkHash(name)

				f.intend(name)

				return func() error {
					_, err := f.s.Content().Commit(ctx, BlockCommit{
						Namespace: f.ns,
						Name:      name,
						Size:      mib,
						Chunks:    carry(h),
						Files:     []FileCommit{f.fc(file, ref(0, mib, h, 1, 1))},
						Encodings: sealedBy("k"),
					})

					return err
				}
			}
			prune := func() func() error {
				name := f.prunable(sealedBy("k"))

				return func() error {
					return blocks.Prune(ctx, []entity.BlockName{name})
				}
			}

			for _, c := range []struct {
				name   string
				first  func() error
				second func() error
			}{
				{
					name:   "two commits",
					first:  commit(),
					second: commit(),
				},
				{
					name:   "a prune and a commit",
					first:  prune(),
					second: commit(),
				},
				{
					name:   "two prunes",
					first:  prune(),
					second: prune(),
				},
			} {
				before := f.rows(censusDeltasPrefix(f.ns))

				track.pairUp()

				var (
					errs [2]error
					wg   sync.WaitGroup
				)

				for i, op := range []func() error{c.first, c.second} {
					wg.Go(func() {
						errs[i] = op()
					})
				}

				wg.Wait()

				track.mu.Lock()
				tries, read := track.tries, track.read
				track.mu.Unlock()

				if err := errors.Join(errs[:]...); err != nil {
					t.Fatalf("%s under one key: %v", c.name, err)
				}

				if tries != 2 {
					t.Errorf("%s under one key took %d tries, want 2, one each", c.name, tries)
				}

				census := [][]byte{censusDeltasPrefix(f.ns), censusTotalsPrefix(f.ns)}

				for _, key := range read {
					for _, census := range census {
						if bytes.HasPrefix(key, census) || bytes.HasPrefix(census, key) {
							t.Errorf("%s read %x, which reaches the census", c.name, key)
						}
					}
				}

				if n := f.rows(censusDeltasPrefix(f.ns)) - before; n != 2 {
					t.Errorf("%s wrote %d census deltas, want 2, one each", c.name, n)
				}
			}
		})
	}
}

// A block without encodings has nothing to count: neither its commit nor its
// prune, nor an abandoned name's record, writes a census key.
func TestCensusWritesNothingWithoutEncodings(t *testing.T) {
	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			f := b.open(t, nil)
			blocks := f.s.Blocks(f.ns)
			ctx := t.Context()

			pruned, abandoned := f.prunable(nil), f.name()

			if err := blocks.Prune(ctx, []entity.BlockName{pruned}); err != nil {
				t.Fatal(err)
			}

			if _, ok := f.block(pruned); ok {
				t.Fatalf("block %s after Prune: still recorded", pruned)
			}

			f.intend(abandoned)

			if err := blocks.Abandon(ctx, []entity.BlockName{abandoned}); err != nil {
				t.Fatal(err)
			}

			if _, ok := f.block(abandoned); !ok {
				t.Fatalf("abandoned block %s: no record", abandoned)
			}

			if d, n := f.deltas(), f.totals(); d+n != 0 {
				t.Errorf("blocks without encodings left %d deltas and %d totals, want none", d, n)
			}

			f.checkCounts()
		})
	}
}

// A block at a census bound commits: the most distinct entries, and the
// longest key ID. One past either is refused and writes nothing. A wider
// delta could never be folded within K at its floor.
func TestCensusBounds(t *testing.T) {
	keyed := func(id int) []entity.Encoding {
		return []entity.Encoding{
			{
				Transform: 2,
				Material: []entity.MaterialRef{
					{
						Kind: "data-key",
						ID:   strings.Repeat("\x00", id),
					},
				},
			},
		}
	}

	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			f := b.open(t, nil)

			for _, c := range []struct {
				name string
				encs []entity.Encoding
				ok   bool
			}{
				{
					name: "17 distinct entries",
					encs: wide(4, 13),
					ok:   true,
				},
				{
					name: "18 distinct entries",
					encs: wide(4, 14),
				},
				{
					name: "an ID of 255 bytes",
					encs: keyed(255),
					ok:   true,
				},
				{
					name: "an ID of 256 bytes",
					encs: keyed(256),
				},
			} {
				before := f.rows(censusDeltasPrefix(f.ns))
				name, file := f.name(), f.file(mib)
				h := entity.ChunkHash(name)

				// With its key recorded, a commit is refused by the bound alone.
				f.recordKeys(c.encs, "current")

				_, err := f.tryCommitEncoded(name, file, c.encs, carry(h), ref(0, mib, h, 1, 1))
				if c.ok && err != nil || !c.ok && !errors.Is(err, ErrInconsistent) {
					t.Errorf("commit naming %s: %v, want applied %v", c.name, err, c.ok)
				}

				want := 0
				if c.ok {
					want = 1
				}

				_, recorded := f.block(name)
				_, owned := f.chunkRec(h)
				deltas := f.rows(censusDeltasPrefix(f.ns)) - before

				if recorded != c.ok || owned != c.ok || deltas != want {
					t.Errorf("commit naming %s: block %v, chunk %v, %d deltas, want %v, %v, %d",
						c.name, recorded, owned, deltas, c.ok, c.ok, want)
				}
			}

			f.s.SetKeyBudget(floorKeys)
			f.wantCensus("the blocks within the bounds", f.walk())

			if n := f.deltas(); n != 0 {
				t.Errorf("%d deltas no fold took, want none", n)
			}

			f.checkCounts()
		})
	}
}

// A block record naming a key kind of 32 bytes is written, one of 33 is
// refused. No commit gets this far with either: a kind no provider records is
// refused before, so the bound holds for a longer kind named later.
func TestCensusBoundsAKind(t *testing.T) {
	f := newContentFix(t, nil)
	undo := errors.New("undo")

	for kind, want := range map[int]error{32: undo, 33: ErrInconsistent} {
		err := f.s.kv.Update(t.Context(), func(tx kv.Txn) error {
			if err := newBlockRecord(tx, f.ns, entity.Block{
				Name: f.name(),
				Encodings: []entity.Encoding{
					{Material: []entity.MaterialRef{{Kind: strings.Repeat("k", kind)}}},
				},
			}); err != nil {
				return err
			}

			return undo
		})
		if !errors.Is(err, want) {
			t.Errorf("a block record naming a kind of %d bytes: %v, want %v", kind, err, want)
		}
	}
}

// A block is not created, nor pruned, when the store refuses its delta: one
// that went on without it would leave the census wrong for good.
func TestCensusRefusedDeltaRefusesItsBlock(t *testing.T) {
	injected := errors.New("injected")

	var faults *kvtest.FaultKV

	f := newContentFix(t, func(db kv.KV) kv.KV {
		faults = kvtest.NewFaultKV(db)

		return faults
	})
	pruned := f.prunable(sealedBy("k"))
	created, file := f.name(), f.file(mib)
	h := entity.ChunkHash(created)
	before := f.rows(censusDeltasPrefix(f.ns))

	sched, err := sim.NewSchedule(1, nil, sim.Rule{
		Op:     kvtest.OpSet,
		Key:    keys.Describe(censusDeltasPrefix(f.ns)) + "*",
		Action: sim.FaultAction{Err: injected},
	})
	if err != nil {
		t.Fatal(err)
	}

	faults.SetFault(sched)

	_, err = f.tryCommitEncoded(created, file, sealedBy("k"), carry(h), ref(0, mib, h, 1, 1))
	if !errors.Is(err, injected) {
		t.Errorf("commit of a block = %v, want the injected failure", err)
	}

	err = f.s.Blocks(f.ns).Prune(t.Context(), []entity.BlockName{pruned})
	if !errors.Is(err, injected) {
		t.Errorf("Prune = %v, want the injected failure", err)
	}

	faults.SetFault(nil)

	if _, ok := f.block(created); ok {
		t.Error("the block whose delta was refused is recorded")
	}

	if _, ok := f.block(pruned); !ok {
		t.Error("the block whose delta was refused is pruned")
	}

	if n := f.rows(censusDeltasPrefix(f.ns)); n != before {
		t.Errorf("%d deltas, want %d", n, before)
	}
}

// censusCounts is a census by entry, each key's Blocks left at zero.
type censusCounts map[entity.EncodingCount]int64

func entryOf(transform uint16, version uint8, m entity.MaterialRef) entity.EncodingCount {
	return entity.EncodingCount{
		Transform: transform,
		Version:   version,
		Material:  m,
	}
}

// keyEntry is the entry sealedBy(name) counts beside its plain transform.
func keyEntry(name string) entity.EncodingCount {
	return entryOf(2, 1, sealedBy(name)[1].Material[0])
}

// plainEntry is the entry of sealedBy's transform without a material.
var plainEntry = entryOf(1, 1, entity.MaterialRef{})

// census reads the namespace's census, refusing a row of no block or an
// entry yielded twice.
func (f *cfix) census() (censusCounts, error) {
	f.t.Helper()

	return f.censusIn(context.Background())
}

// censusIn is census under ctx.
func (f *cfix) censusIn(ctx context.Context) (censusCounts, error) {
	f.t.Helper()

	got := censusCounts{}

	for c, err := range f.s.Blocks(f.ns).Census(ctx) {
		if err != nil {
			return nil, err
		}

		n := c.Blocks
		c.Blocks = 0

		if _, twice := got[c]; twice || n <= 0 {
			f.t.Errorf("Census yielded %+v with %d blocks, repeated %v", c, n, twice)
		}

		got[c] = n
	}

	return got, nil
}

// wantCensus fails unless the census is want.
func (f *cfix) wantCensus(what string, want censusCounts) {
	f.t.Helper()

	got, err := f.census()
	if err != nil {
		f.t.Fatalf("%s: Census: %v", what, err)
	}

	if !maps.Equal(got, want) {
		f.t.Errorf("%s: Census = %v, want %v", what, got, want)
	}
}

// walk counts the entries of every block record, the census's definition.
func (f *cfix) walk() censusCounts {
	f.t.Helper()

	out := censusCounts{}

	if err := f.s.kv.View(context.Background(), func(r kv.Reader) error {
		clear(out)

		prefix := append([]byte{keys.KindB}, f.ns[:]...)

		for row, err := range r.Scan(prefix, nil) {
			if err != nil {
				return err
			}

			blk, err := decodeBlock(entity.BlockName(row.Key[len(prefix):]), row.Value)
			if err != nil {
				return err
			}

			names := map[entity.EncodingCount]bool{}

			for _, e := range blk.Encodings {
				if len(e.Material) == 0 {
					names[entryOf(e.Transform, e.Version, entity.MaterialRef{})] = true
				}

				for _, m := range e.Material {
					names[entryOf(e.Transform, e.Version, m)] = true
				}
			}

			for n := range names {
				out[n]++
			}
		}

		return nil
	}); err != nil {
		f.t.Fatal(err)
	}

	return out
}

func (f *cfix) prune(names ...entity.BlockName) {
	f.t.Helper()

	if err := f.s.Blocks(f.ns).Prune(context.Background(), names); err != nil {
		f.t.Fatal(err)
	}
}

// hookKV runs a hook right before each View, one before each Update, one at
// the end of each try of an Update, before it commits, and one after each View
// and Update has returned. A hook's own calls run none. With rerun set, each
// View runs its function a second time, as a store does when it retries a read.
type hookKV struct {
	kv.KV

	view, update, tried, after func()
	rerun                      bool
}

func hooked(k **hookKV) func(kv.KV) kv.KV {
	return func(db kv.KV) kv.KV {
		*k = &hookKV{KV: db}

		return *k
	}
}

func (k *hookKV) run(hook func()) {
	if hook == nil {
		return
	}

	view, update, tried, after := k.view, k.update, k.tried, k.after
	k.view, k.update, k.tried, k.after = nil, nil, nil, nil

	hook()

	k.view, k.update, k.tried, k.after = view, update, tried, after
}

func (k *hookKV) View(ctx context.Context, fn func(kv.Reader) error) error {
	k.run(k.view)
	defer func() { k.run(k.after) }()

	if k.rerun {
		if err := k.KV.View(ctx, fn); err != nil {
			return err
		}
	}

	return k.KV.View(ctx, fn)
}

func (k *hookKV) Update(ctx context.Context, fn func(kv.Txn) error) error {
	k.run(k.update)
	defer func() { k.run(k.after) }()

	return k.KV.Update(ctx, func(tx kv.Txn) error {
		err := fn(tx)

		k.run(k.tried)

		return err
	})
}

// beforeLastView runs hook before the second of a Census's two views, the
// one that sums, once its fold is over.
func (k *hookKV) beforeLastView(hook func()) {
	views := 0
	k.view = func() {
		if views++; views == 2 {
			hook()
		}
	}
}

// RFC 5 §5.3: the census counts every block record until it is pruned. Over
// random commits, retirements, resurrections, abandons and prunes, a name
// given twice and pruned again included, it equals a walk of the records
// after every step.
func TestCensusEqualsAWalk(t *testing.T) {
	const (
		steps = 60
		seed  = 1
	)

	type held struct {
		name  entity.BlockName
		chunk entity.ChunkHash
		file  entity.FileID
	}

	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			f := b.open(t, nil)
			ctx := t.Context()
			rng := rand.New(rand.NewPCG(seed, 0))
			chains := [][]entity.Encoding{sealedBy("k1"), sealedBy("k2"), nil}

			var live, retired []held

			take := func(from *[]held) held {
				i := rng.IntN(len(*from))
				h := (*from)[i]
				*from = slices.Delete(*from, i, i+1)

				return h
			}

			ran := map[string]int{}

			for step := range steps {
				encs := chains[rng.IntN(len(chains))]

				var what string

				switch op := rng.IntN(6); {
				case op == 1 && len(live) > 0:
					what = "retire"
					h := take(&live)
					f.retire(h.file)
					retired = append(retired, h)
				case op == 2 && len(retired) > 0:
					what = "resurrect"
					h := take(&retired)
					h.file = f.file(mib)

					// A block that does not carry the chunk names it, so the
					// chunk's own block is live again.
					by := held{
						name: f.name(),
						file: f.file(mib),
					}
					by.chunk = entity.ChunkHash(by.name)

					f.intend(by.name)

					if _, err := f.s.Content().Commit(ctx, BlockCommit{
						Namespace: f.ns,
						Name:      by.name,
						Size:      mib,
						Chunks:    carry(by.chunk),
						Files: []FileCommit{
							f.fc(by.file, ref(0, mib, by.chunk, 1, 1)),
							f.fc(h.file, ref(0, mib, h.chunk, 1, 1)),
						},
						Encodings: encs,
					}); err != nil {
						t.Fatal(err)
					}

					if blk, _ := f.block(h.name); blk.State != entity.BlockLive {
						t.Fatalf("block %s after a new ref: %+v, want live", h.name, blk)
					}

					live = append(live, h, by)
				case op == 3 && len(retired) > 0:
					what = "prune"
					h := take(&retired)
					f.expire(h.name)
					f.prune(h.name, h.name)
					f.prune(h.name)
				case op == 4:
					what = "born retired"
					h := held{name: f.name()}
					h.chunk = entity.ChunkHash(h.name)

					// The file is gone, so the commit applies no ref.
					gone := entity.NewFileID()

					_, err := f.tryCommitEncoded(
						h.name,
						gone,
						encs,
						carry(h.chunk),
						ref(0, mib, h.chunk, 1, 1),
					)
					if err != nil {
						t.Fatal(err)
					}

					if blk, _ := f.block(h.name); blk.State != entity.BlockRetired {
						t.Fatalf("block %s of no ref: %+v, want retired", h.name, blk)
					}

					retired = append(retired, h)
				case op == 5:
					what = "abandon"
					name := f.name()

					f.intend(name)

					if err := f.s.Blocks(f.ns).Abandon(ctx, []entity.BlockName{name}); err != nil {
						t.Fatal(err)
					}
				default:
					what = "commit"
					h := held{}
					h.name, h.file = f.encoded(encs)
					h.chunk = entity.ChunkHash(h.name)
					live = append(live, h)
				}

				ran[what]++

				f.wantCensus(fmt.Sprintf("step %d, %s", step, what), f.walk())

				if t.Failed() {
					return
				}
			}

			if len(ran) != 6 {
				t.Errorf("the steps ran only %v", ran)
			}

			f.checkCounts()
		})
	}
}

// A block that takes over another's chunk is counted on its own: once the
// first is pruned the key it shared is still named by one block, so the key
// must not read as unused.
func TestCensusKeepsAKeyItsRepointedBlockNames(t *testing.T) {
	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			f := b.open(t, nil)
			first, second, h := f.name(), f.name(), chunk(1)
			f.recordKeys(sealedBy("k"), "current")

			for _, name := range []entity.BlockName{first, second} {
				file := f.file(mib)

				_, err := f.tryCommitEncoded(
					name,
					file,
					sealedBy("k"),
					carry(h),
					ref(0, mib, h, 1, 1),
				)
				if err != nil {
					t.Fatal(err)
				}

				if name == first { // a chunk leaves only a block that is not live
					f.retire(file)
				}
			}

			if rec, ok := f.chunkRec(h); !ok || rec.Block != second {
				t.Fatalf("chunk after the second commit = %+v, want owned by block %s", rec, second)
			}

			f.wantCensus("both recorded", censusCounts{plainEntry: 2, keyEntry("k"): 2})
			f.expire(first)
			f.prune(first)
			f.wantCensus("the first pruned", censusCounts{plainEntry: 1, keyEntry("k"): 1})
			f.checkCounts()
		})
	}
}

// A block naming one entry in several encodings, or twice in one, counts
// once, and nothing is left of it once it is pruned.
func TestCensusCountsABlockOncePerEntry(t *testing.T) {
	m := entity.MaterialRef{
		Kind: "data-key",
		ID:   "k",
	}
	encs := []entity.Encoding{
		{
			Transform: 2,
			Version:   1,
			Applied:   true,
			Material:  []entity.MaterialRef{m, m},
		},
		{
			Transform: 2,
			Version:   1,
			Material:  []entity.MaterialRef{m},
		},
		{
			Transform: 1,
			Version:   1,
			Applied:   true,
		},
		{
			Transform: 1,
			Version:   1,
		},
	}

	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			f := b.open(t, nil)
			name := f.prunable(encs)

			f.wantCensus("deleted, not pruned", censusCounts{plainEntry: 1, entryOf(2, 1, m): 1})
			f.prune(name)
			f.wantCensus("pruned", censusCounts{})

			if n := f.totals(); n != 0 {
				t.Errorf("%d totals left once their only block is pruned, want none", n)
			}
		})
	}
}

// Entries that differ in one field alone, or that split one byte string
// differently between a kind and an ID, are counted apart: two keys taken
// for one would hide the last block of either. The records are written
// without a commit, which refuses a kind no provider records.
func TestCensusCountsEachEntryApart(t *testing.T) {
	m := entity.MaterialRef{
		Kind:        "ab",
		ID:          "c",
		Fingerprint: [32]byte{1},
	}
	kind, id, print := m, m, m
	kind.Kind = "a"
	id.ID = "c\x00"
	print.Fingerprint[31] = 1

	moved := m
	moved.Kind, moved.ID = "a", "bc"

	entries := []entity.EncodingCount{
		entryOf(2, 1, m),
		entryOf(3, 1, m),
		entryOf(2, 2, m),
		entryOf(2, 1, kind),
		entryOf(2, 1, id),
		entryOf(2, 1, print),
		entryOf(2, 1, moved),
	}

	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			f := b.open(t, nil)
			want := censusCounts{}

			for i, e := range entries {
				for range i + 1 {
					err := f.s.kv.Update(t.Context(), func(tx kv.Txn) error {
						return newBlockRecord(tx, f.ns, entity.Block{
							Name: f.name(),
							Encodings: []entity.Encoding{
								{
									Transform: e.Transform,
									Version:   e.Version,
									Material:  []entity.MaterialRef{e.Material},
								},
							},
						})
					})
					if err != nil {
						t.Fatal(err)
					}
				}

				want[e] = int64(i + 1)
			}

			f.wantCensus("one entry a field apart", want)

			if n := f.totals(); n != len(entries) {
				t.Errorf("%d totals stored, want %d", n, len(entries))
			}
		})
	}
}

// Two censuses read at once fold each delta once: their first folds start
// from one snapshot, and the one that commits second must find the deltas
// gone, and end there.
func TestCensusFoldedByTwoReadersCountsOnce(t *testing.T) {
	const (
		blocks   = 3 * floorKeys
		backstop = time.Minute // the two censuses take milliseconds
	)

	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			var track *trackingKV

			f := b.open(t, func(db kv.KV) kv.KV {
				track = &trackingKV{KV: db}

				return track
			})
			f.s.SetKeyBudget(floorKeys)

			for range blocks {
				f.encoded(sealedBy("k"))
			}

			track.pairUp()

			ctx, cancel := context.WithTimeout(t.Context(), backstop)
			defer cancel()

			var (
				got  [2]censusCounts
				errs [2]error
				wg   sync.WaitGroup
			)

			for i := range got {
				wg.Go(func() {
					got[i], errs[i] = f.censusIn(ctx)
				})
			}

			wg.Wait()

			want := censusCounts{plainEntry: blocks, keyEntry("k"): blocks}

			for i := range got {
				if errors.Is(errs[i], context.DeadlineExceeded) {
					t.Fatalf("census %d of two still folding after %v, want it to end once "+
						"the other took the deltas: %v", i+1, backstop, errs[i])
				}

				if errs[i] != nil || !maps.Equal(got[i], want) {
					t.Errorf("census %d of two = %v, %v, want %v", i+1, got[i], errs[i], want)
				}
			}

			f.wantCensus("after both", want)

			if n := f.deltas(); n != 0 {
				t.Errorf("%d deltas left after the last census, want none", n)
			}
		})
	}
}

// A block committed after a census's fold and before it sums is counted. The
// fold had just taken the key's total to zero, so a sum of the totals alone
// would call a key in use unused, and erasing it loses the block.
func TestCensusSeesABlockCommittedAfterItsFold(t *testing.T) {
	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			var hook *hookKV

			f := b.open(t, hooked(&hook))
			name := f.prunable(sealedBy("k"))
			f.wantCensus("one block", censusCounts{plainEntry: 1, keyEntry("k"): 1})
			f.prune(name)

			committed := false

			hook.beforeLastView(func() {
				if n := f.deltas() + f.totals(); n != 0 {
					t.Errorf("%d census rows after the fold of a pruned block, want none", n)
				}

				f.encoded(sealedBy("k"))

				committed = true
			})
			f.wantCensus("a commit after the fold", censusCounts{plainEntry: 1, keyEntry("k"): 1})

			if !committed {
				t.Error("no block was committed before the census summed")
			}
		})
	}
}

// At K's floor every fold transaction writes at most K keys, whether many
// narrow deltas fill it or one of the widest a block may write. Each round's
// deltas are alike, so the order their random keys fold in changes nothing.
func TestCensusFoldsWithinK(t *testing.T) {
	const blocks = 20

	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			var writes *kv.Counting

			f := b.open(t, countingWrap(&writes))

			for _, c := range []struct {
				name string
				encs []entity.Encoding
			}{
				{
					name: "narrow deltas",
					encs: sealedBy("k"),
				},
				{
					name: "the widest deltas",
					encs: wide(4, maxCensusEntries-4),
				},
			} {
				for range blocks {
					f.encoded(c.encs)
				}

				f.s.SetKeyBudget(floorKeys)
				writes.TakeUpdates()

				got, err := f.census()
				if err != nil {
					t.Fatal(err)
				}

				if w := writes.TakeUpdates().MostWrites; w != floorKeys {
					t.Errorf("%s: the largest fold wrote %d keys, want K %d", c.name, w, floorKeys)
				}

				if want := f.walk(); !maps.Equal(got, want) {
					t.Errorf("%s: Census = %v, want %v", c.name, got, want)
				}

				if n := f.deltas(); n != 0 {
					t.Errorf("%s: %d deltas left, want none", c.name, n)
				}
			}
		})
	}
}

// Check compares the census with the block records both ways and names the
// entry that differs, one the census cannot see itself included: a block
// never counted whose prune was, beside a live one, sums to zero.
func TestCheckNamesACensusMismatch(t *testing.T) {
	m := entity.MaterialRef{
		Kind: "data-key",
		ID:   "k",
	}
	entry := censusEntry{
		transform: 2,
		version:   1,
		material:  m,
	}
	encs := []entity.Encoding{
		{
			Transform: 2,
			Version:   1,
			Material:  []entity.MaterialRef{m},
		},
	}
	delta := func(f *cfix, pruned bool) {
		d := censusDelta{
			pruned:  pruned,
			entries: []censusEntry{entry},
		}
		rows(f.t, f.s, censusDeltaKey(f.ns, nextUnique()), encodeCensusDelta(d))
	}

	for _, c := range []struct {
		name  string
		plant func(f *cfix)
		want  string
	}{
		{
			name: "a block never counted",
			plant: func(f *cfix) {
				blk := entity.Block{
					Name:      f.name(),
					State:     entity.BlockRetired,
					Encodings: encs,
				}
				rows(f.t, f.s, blockKey(f.ns, blk.Name), encodeBlock(blk))
			},
			want: "0 blocks under " + entry.String() + ", 1 records name it",
		},
		{
			name: "a delta of no block",
			plant: func(f *cfix) {
				delta(f, false)
			},
			want: "1 blocks under " + entry.String() + ", no record names it",
		},
		{
			name: "a total of no block",
			plant: func(f *cfix) {
				rows(f.t, f.s, censusTotalKey(f.ns, entry), encodeCensusTotal(5))
			},
			want: "5 blocks under " + entry.String() + ", no record names it",
		},
		{
			name: "a total one too many",
			plant: func(f *cfix) {
				f.encoded(encs)
				rows(f.t, f.s, censusTotalKey(f.ns, entry), encodeCensusTotal(1))
			},
			want: "2 blocks under " + entry.String() + ", 1 records name it",
		},
		{
			name: "the prune of a block never counted, beside a live one",
			plant: func(f *cfix) {
				f.encoded(encs)
				delta(f, true)
				f.wantCensus("the two", censusCounts{})
			},
			want: "0 blocks under " + entry.String() + ", 1 records name it",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newContentFix(t, nil)
			f.checkCounts()
			c.plant(f)

			if err := f.s.Check(t.Context()); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("Check = %v, want it to say %q", err, c.want)
			}
		})
	}
}

// A sum below zero is an error that names the entry, never an absent row,
// which would read as a key no block uses. The fold stores it as it is, so
// the creation it lacks, still a delta when the fold ran, brings it back.
func TestCensusBelowZeroIsAnError(t *testing.T) {
	entry := censusEntry{
		transform: 2,
		version:   1,
	}
	total := func(f *cfix) int64 {
		f.t.Helper()

		var n int64

		if err := f.s.kv.View(context.Background(), func(r kv.Reader) error {
			v, err := r.Get(censusTotalKey(f.ns, entry))
			if err != nil {
				return err
			}

			n, err = decodeCensusTotal(v)

			return err
		}); err != nil {
			f.t.Fatalf("total of %v: %v", entry, err)
		}

		return n
	}
	plant := func(f *cfix, pruned bool) {
		d := censusDelta{
			pruned:  pruned,
			entries: []censusEntry{entry},
		}
		rows(f.t, f.s, censusDeltaKey(f.ns, nextUnique()), encodeCensusDelta(d))
	}

	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			var hook *hookKV

			f := b.open(t, hooked(&hook))
			plant(f, true)

			for range 2 { // folded, then read from the stored total
				got, err := f.census()
				if !errors.Is(err, ErrInconsistent) ||
					!strings.Contains(err.Error(), entry.String()) {
					t.Errorf(
						"one prune, no creation: Census = %v, %v, want ErrInconsistent naming %v",
						got,
						err,
						entry,
					)
				}

				if n := total(f); n != -1 {
					t.Errorf("stored total = %d, want -1", n)
				}
			}

			hook.beforeLastView(func() {
				plant(f, false)
			})
			f.wantCensus("the creation still a delta", censusCounts{})

			hook.view = nil

			f.wantCensus("both folded", censusCounts{})

			if n := f.totals(); n != 0 {
				t.Errorf("%d totals left at zero, want none", n)
			}
		})
	}
}

// A namespace's census is its own: a key of the same name in another
// namespace is another key, and folding one leaves the other's deltas.
func TestCensusKeepsNamespacesApart(t *testing.T) {
	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			f := b.open(t, nil)
			f.encoded(sealedBy("k"))

			// The next namespace in key order.
			other := *f
			other.ns[len(other.ns)-1]++

			blk := entity.Block{
				Name:      f.name(),
				State:     entity.BlockRetired,
				Encodings: sealedBy("k"),
			}
			if err := f.s.kv.Update(t.Context(), func(tx kv.Txn) error {
				if err := newBlockRecord(tx, other.ns, blk); err != nil {
					return err
				}

				blk.Name[0]++

				return newBlockRecord(tx, other.ns, blk)
			}); err != nil {
				t.Fatal(err)
			}

			f.wantCensus("the first namespace", censusCounts{plainEntry: 1, keyEntry("k"): 1})

			if n := other.deltas(); n != 2 {
				t.Errorf("%d deltas of the other namespace after a census of the first, want 2", n)
			}

			other.wantCensus("the other", censusCounts{plainEntry: 2, keyEntry("k"): 2})
			f.wantCensus("the first again", censusCounts{plainEntry: 1, keyEntry("k"): 1})
		})
	}
}

// Every read, write or decode that fails comes out of Census: a count taken
// from part of the rows would report keys in use as unused. A caller that
// stops early gets no more rows.
func TestCensusReportsEveryFailure(t *testing.T) {
	injected := errors.New("injected")

	for _, c := range []struct {
		name string
		rule sim.Rule
	}{
		{"counting the deltas", sim.Rule{Op: kvtest.OpScan, From: 1}},
		{"finding the last delta to count", sim.Rule{Op: kvtest.OpBefore}},
		{"scanning them to fold", sim.Rule{Op: kvtest.OpScan, From: 2}},
		{"deleting a folded delta", sim.Rule{Op: kvtest.OpDelete}},
		{"reading a total to fold", sim.Rule{Op: kvtest.OpGet}},
		{"writing a total", sim.Rule{Op: kvtest.OpSet}},
		{"scanning the totals", sim.Rule{Op: kvtest.OpScan, From: 3}},
		{"scanning the deltas left", sim.Rule{Op: kvtest.OpScan, From: 4}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var faults *kvtest.FaultKV

			f := newContentFix(t, func(db kv.KV) kv.KV {
				faults = kvtest.NewFaultKV(db)

				return faults
			})
			f.encoded(sealedBy("k"))

			c.rule.Key, c.rule.Count = "*", 1
			c.rule.Action.Err = injected

			sched, err := sim.NewSchedule(1, nil, c.rule)
			if err != nil {
				t.Fatal(err)
			}

			faults.SetFault(sched)

			got, err := f.census()
			if !errors.Is(err, injected) {
				t.Errorf("Census = %v, %v, want the injected failure", got, err)
			}

			faults.SetFault(nil)
			f.wantCensus("once the store answers", censusCounts{plainEntry: 1, keyEntry("k"): 1})
		})
	}

	for _, c := range []struct {
		name string
		key  func(f *cfix) []byte
	}{
		{
			name: "a damaged delta",
			key: func(f *cfix) []byte {
				return censusDeltaKey(f.ns, nextUnique())
			},
		},
		{
			name: "a damaged total",
			key: func(f *cfix) []byte {
				return censusTotalKey(f.ns, censusEntry{})
			},
		},
		{
			name: "a malformed total",
			key: func(f *cfix) []byte {
				return append(censusTotalsPrefix(f.ns), 1)
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newContentFix(t, nil)
			rows(t, f.s, c.key(f), []byte{0xff})

			if got, err := f.census(); err == nil {
				t.Errorf("Census over %s = %v, want an error", c.name, got)
			}

			if err := f.s.Check(t.Context()); err == nil {
				t.Errorf("Check over %s = nil, want an error", c.name)
			}
		})
	}

	t.Run("a damaged total under a fold", func(t *testing.T) {
		f := newContentFix(t, nil)
		rows(t, f.s, censusTotalKey(f.ns, censusEntries(sealedBy("k"))[1]), []byte{0xff})
		f.encoded(sealedBy("k"))

		// The second census finds the damage still there, not written over.
		for i := range 2 {
			if got, err := f.census(); err == nil {
				t.Errorf("census %d over a damaged total = %v, want an error", i+1, got)
			}
		}
	})

	t.Run("a scan Check makes", func(t *testing.T) {
		var faults *kvtest.FaultKV

		f := newContentFix(t, func(db kv.KV) kv.KV {
			faults = kvtest.NewFaultKV(db)

			return faults
		})

		sched, err := sim.NewSchedule(1, nil, sim.Rule{
			Op:     kvtest.OpScan,
			Key:    keys.Describe([]byte{keys.KindNS}),
			Count:  1,
			Action: sim.FaultAction{Err: injected},
		})
		if err != nil {
			t.Fatal(err)
		}

		faults.SetFault(sched)

		if err := f.s.Check(t.Context()); !errors.Is(err, injected) {
			t.Errorf("Check = %v, want the injected failure", err)
		}

		faults.SetFault(nil)
	})

	t.Run("a caller that stops", func(t *testing.T) {
		f := newContentFix(t, nil)
		f.encoded(sealedBy("k"))

		n := 0

		for _, err := range f.s.Blocks(f.ns).Census(t.Context()) {
			if err != nil {
				t.Fatal(err)
			}

			n++

			break
		}

		if n != 1 {
			t.Errorf("a caller that stopped at the first row got %d", n)
		}
	})
}

// Between the store's two free-space floors a prune, which frees space,
// commits its census delta, or a full store could never remove a block. The
// fold is refused there, and the census still answers from the deltas.
func TestCensusOnAFullStore(t *testing.T) {
	var free, seen atomic.Int64

	free.Store(1 << 50)

	var db *badgerkv.Store

	opts := badgerkv.Options{
		Dir: t.TempDir(),
		FreeSpace: func(string) (int64, error) {
			n := free.Load()
			seen.Store(n)

			return n, nil
		},
	}
	f := newContentFixWith(t, opts, func(s kv.KV) kv.KV {
		db = s.(*badgerkv.Store)

		return s
	})
	ctx := t.Context()
	name := f.prunable(sealedBy("k"))
	f.encoded(sealedBy("k"))

	floor, freeing := db.Floors()
	room := (floor + freeing) / 2
	free.Store(room)

	// The store reads its free space only on a commit, at most once a
	// period; a removal passes every floor, so one is committed until it has.
	probe := func(tx kv.Txn) error {
		return tx.Delete([]byte("probe"))
	}
	deadline := time.Now().Add(10 * time.Second)

	for ; seen.Load() != room; time.Sleep(10 * time.Millisecond) {
		if err := db.Update(ctx, probe); err != nil {
			t.Fatalf("a removal below the floor: %v", err)
		}

		if time.Now().After(deadline) {
			t.Fatalf("the store never read %d bytes free", room)
		}
	}

	if err := f.s.Blocks(f.ns).Prune(ctx, []entity.BlockName{name}); err != nil {
		t.Fatalf(
			"Prune with %d bytes free, between the floors %d and %d: %v",
			room,
			freeing,
			floor,
			err,
		)
	}

	f.wantCensus("a full store", censusCounts{plainEntry: 1, keyEntry("k"): 1})

	if d, n := f.deltas(), f.totals(); d != 3 || n != 0 {
		t.Errorf(
			"a full store holds %d deltas and %d totals after a census, want 3 and 0, no fold",
			d,
			n,
		)
	}

	f.checkCounts()
}

// A census folds as many deltas as it found and no more, so blocks committed
// as fast as it folds never keep it from answering, and it counts them all.
func TestCensusEndsUnderSteadyCommits(t *testing.T) {
	const (
		blocks = 3 * floorKeys
		most   = 50 // commits the hook makes at most, past which a fold that never ends would end
	)

	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			var hook *hookKV

			f := b.open(t, hooked(&hook))
			f.s.SetKeyBudget(floorKeys)

			for range blocks {
				f.encoded(sealedBy("k"))
			}

			steady := 0
			hook.update = func() {
				if steady < most {
					f.encoded(sealedBy("k"))

					steady++
				}
			}

			got, err := f.census()
			if err != nil {
				t.Fatal(err)
			}

			hook.update = nil

			if steady < 2 {
				t.Fatalf("%d blocks committed during the census, want one a fold", steady)
			}

			if n := f.deltas(); n != steady {
				t.Errorf(
					"%d deltas left after %d commits in the census, want as many, %d folded",
					n,
					steady,
					blocks,
				)
			}

			want := censusCounts{
				plainEntry:    int64(blocks + steady),
				keyEntry("k"): int64(blocks + steady),
			}
			if !maps.Equal(got, want) {
				t.Errorf("Census = %v, want %v", got, want)
			}
		})
	}
}

// plantDeltas writes n deltas of blocks created under sealedBy("k"), without
// the blocks, in one transaction.
func (f *cfix) plantDeltas(n int) {
	f.t.Helper()

	d := encodeCensusDelta(censusDelta{entries: censusEntries(sealedBy("k"))})

	var kvs [][]byte

	for range n {
		kvs = append(kvs, censusDeltaKey(f.ns, nextUnique()), d)
	}

	rows(f.t, f.s, kvs...)
}

// However many deltas wait, no read of a census whose fold runs crosses more
// than a page of them. One whose fold is refused for want of space sums them
// all in one read. A backend may refuse a read that lasts too long, and one that always
// did would leave a key impossible to retire.
func TestCensusReadsItsBacklogInPages(t *testing.T) {
	const blocks = 2*pageSize + pageSize/2

	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			var (
				reads *kv.Counting
				hook  *hookKV
			)

			f := b.open(t, func(db kv.KV) kv.KV {
				return hooked(&hook)(countingWrap(&reads)(db))
			})
			f.s.SetKeyBudget(floorKeys)
			f.plantDeltas(blocks)

			most := 0
			note := func() {
				most = max(most, reads.Take().Scanned)
			}

			reads.Take()

			hook.view, hook.update = note, note
			got, err := f.census()

			note()

			hook.view, hook.update = nil, nil

			if err != nil {
				t.Fatal(err)
			}

			if most > pageSize {
				t.Errorf("one read of the census crossed %d rows, want at most %d", most, pageSize)
			}

			if want := (censusCounts{plainEntry: blocks, keyEntry("k"): blocks}); !maps.Equal(
				got,
				want,
			) {
				t.Errorf("Census = %v, want %v", got, want)
			}

			if n := f.deltas(); n != 0 {
				t.Errorf("%d deltas left, want none", n)
			}
		})
	}
}

// deltaKeys returns the keys of the deltas no fold took, in order.
func (f *cfix) deltaKeys() [][]byte {
	f.t.Helper()

	var out [][]byte

	if err := f.s.kv.View(context.Background(), func(r kv.Reader) error {
		out = nil

		for row, err := range r.Scan(censusDeltasPrefix(f.ns), nil) {
			if err != nil {
				return err
			}

			out = append(out, bytes.Clone(row.Key))
		}

		return nil
	}); err != nil {
		f.t.Fatal(err)
	}

	return out
}

// foldedAtFloor is how many deltas of sealedBy one transaction folds at K's
// floor: a delete each, and the two totals they share.
const foldedAtFloor = floorKeys - 2

// Each transaction of a fold reads on from the last delta the one before it
// took, never again over the keys that one deleted. A delta another process
// adds behind it meanwhile stays, counted, for the next census to fold.
func TestCensusFoldReadsOnFromItsLastDelta(t *testing.T) {
	const blocks = 2*foldedAtFloor + 2

	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			var (
				track *trackingKV
				hook  *hookKV
			)

			f := b.open(t, func(db kv.KV) kv.KV {
				track = &trackingKV{KV: db}

				return hooked(&hook)(track)
			})
			f.s.SetKeyBudget(floorKeys)
			f.plantDeltas(blocks)

			var (
				planted = f.deltaKeys()
				behind  = censusDeltaKey(f.ns, [32]byte{})
				batches = 0
			)

			hook.update = func() {
				if batches++; batches == 2 {
					d := censusDelta{entries: censusEntries(sealedBy("k"))}
					rows(t, f.s, behind, encodeCensusDelta(d))
				}
			}
			track.after = nil

			want := censusCounts{plainEntry: blocks + 1, keyEntry("k"): blocks + 1}
			f.wantCensus("a delta added behind the fold", want)

			hook.update = nil

			starts := [][]byte{nil, planted[foldedAtFloor-1], planted[2*foldedAtFloor-1]}
			if !slices.EqualFunc(track.after, starts, bytes.Equal) {
				t.Errorf("the fold's scans start after %x, want %x", track.after, starts)
			}

			if left := f.deltaKeys(); !slices.EqualFunc(left, [][]byte{behind}, bytes.Equal) {
				t.Errorf("deltas left = %x, want the one added behind the fold, %x", left, behind)
			}

			f.wantCensus("the next census", want)

			if n := f.deltas(); n != 0 {
				t.Errorf("%d deltas left after the next census, want none", n)
			}
		})
	}
}

// A store may run a read's function again, so a read keeps nothing of the run
// before: the count of the deltas and the sum each answer the exact number.
func TestCensusReadRunTwiceCountsOnce(t *testing.T) {
	const deltas = pageSize + 3 // a full page, then one that is not

	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			var hook *hookKV

			f := b.open(t, hooked(&hook))
			f.plantDeltas(deltas)

			hook.rerun = true

			n, err := f.s.Blocks(f.ns).countCensusDeltas(t.Context())
			if n != deltas || err != nil {
				t.Errorf("counted %d deltas, %v, want %d", n, err, deltas)
			}

			f.wantCensus(
				"every delta folded",
				censusCounts{plainEntry: deltas, keyEntry("k"): deltas},
			)

			// One delta left to the sum, beside the totals.
			hook.beforeLastView(func() { f.plantDeltas(1) })

			f.wantCensus(
				"a delta not folded",
				censusCounts{plainEntry: deltas + 1, keyEntry("k"): deltas + 1},
			)

			hook.rerun = false

			if n := f.deltas(); n != 1 {
				t.Errorf("%d deltas left, want the 1 added after the fold", n)
			}
		})
	}
}

// A fold's transaction that loses to another reader's starts again where it
// first did: the deltas its lost try had read are still there to fold.
func TestCensusFoldRetriedMissesNoDelta(t *testing.T) {
	const (
		blocks = 2 * foldedAtFloor
		// The lost try, a full one, one short of the delta the other reader
		// took, and one that finds none left.
		wantTries = 4
	)

	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			var hook *hookKV

			f := b.open(t, hooked(&hook))
			f.s.SetKeyBudget(floorKeys)
			f.plantDeltas(blocks)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			tries := 0
			hook.tried = func() {
				tries++

				if tries > wantTries {
					cancel() // a fold that never ends fails below, on its tries
				}

				if tries > 1 {
					return
				}

				n, _, err := f.s.Blocks(f.ns).foldCensusBatch(t.Context(), nil, 1)
				if n != 1 || err != nil {
					t.Errorf("the other reader folded %d deltas, %v, want 1", n, err)
				}
			}

			got, err := f.censusIn(ctx)
			hook.tried = nil

			want := censusCounts{plainEntry: blocks, keyEntry("k"): blocks}
			if err != nil || !maps.Equal(got, want) {
				t.Errorf("Census after a lost try = %v, %v, want %v", got, err, want)
			}

			if tries != wantTries {
				t.Errorf("%d tries of the fold's transactions, want %d", tries, wantTries)
			}

			if n := f.deltas(); n != 0 {
				t.Errorf("%d deltas left, want none", n)
			}
		})
	}
}

// A census whose caller gives up ends there, with an error: at the next page of
// its count, the next transaction of its fold, or the next row of its sum. The
// transactions done stay, so the next census goes on.
//
// The caller gives up between two transactions: a backend may finish or abort
// one already open.
func TestCensusEndsWhenCancelled(t *testing.T) {
	const (
		blocks  = pageSize + pageSize/2 // two reads to count
		batches = (blocks + foldedAtFloor - 1) / foldedAtFloor
	)

	for _, b := range contentBackends {
		for _, tt := range []struct {
			name          string
			after         int // cancelled once this many transactions ended
			views, folded int // the reads made, the deltas folded
		}{
			{"in the count", 1, 1, 0},
			{"in the fold", 2 + 1, 2, foldedAtFloor},
			{"before the sum", 2 + batches, 3, blocks},
		} {
			t.Run(b.name+"/"+tt.name, func(t *testing.T) {
				var hook *hookKV

				f := b.open(t, hooked(&hook))
				f.s.SetKeyBudget(floorKeys)
				f.plantDeltas(blocks)

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				views, ended := 0, 0
				hook.view = func() { views++ }
				hook.after = func() {
					if ended++; ended == tt.after {
						cancel()
					}
				}

				got, err := f.censusIn(ctx)
				hook.view, hook.after = nil, nil

				// FoundationDB answers a cancelled transaction as a deadline.
				if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("Census = %v, %v, want the caller's cancellation", got, err)
				}

				if views != tt.views {
					t.Errorf("%d reads, want %d", views, tt.views)
				}

				if n := f.deltas(); n != blocks-tt.folded {
					t.Errorf("%d deltas left, want %d", n, blocks-tt.folded)
				}

				want := censusCounts{plainEntry: blocks, keyEntry("k"): blocks}
				f.wantCensus("the next census", want)
			})
		}
	}
}

// The count of the deltas to fold stops at the last one there when it
// started, so a page of new ones before each of its reads never keeps it
// going, and the census still counts them all.
func TestCensusCountEndsUnderSteadyCommits(t *testing.T) {
	const (
		blocks = pageSize + pageSize/2
		most   = 8 // pages the hook writes at most, past which a count that never ends would end
	)

	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			var hook *hookKV

			f := b.open(t, hooked(&hook))
			f.plantDeltas(blocks)

			views, steady := 0, 0
			hook.view = func() {
				if views++; views > 1 && steady < most*pageSize {
					f.plantDeltas(pageSize)

					steady += pageSize
				}
			}

			got, err := f.census()
			hook.view = nil

			if err != nil {
				t.Fatal(err)
			}

			if steady == 0 {
				t.Fatal("no delta was written during the census")
			}

			if steady == most*pageSize {
				t.Errorf(
					"the count read on until the writes stopped, %d deltas past the last to count",
					steady,
				)
			}

			if n := f.deltas(); n != steady {
				t.Errorf("%d deltas left after %d written in the census, want as many, %d folded",
					n, steady, blocks)
			}

			want := censusCounts{
				plainEntry:    int64(blocks + steady),
				keyEntry("k"): int64(blocks + steady),
			}
			if !maps.Equal(got, want) {
				t.Errorf("Census = %v, want %v", got, want)
			}
		})
	}
}
