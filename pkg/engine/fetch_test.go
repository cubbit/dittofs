package engine_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/codec"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	_ "github.com/cubbit/dittofs/pkg/transform/encrypt/aesgcm" // registers aes-gcm
	tkeys "github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// The figures of the remote rig's codec and syncer.
const (
	rigMaxChunk     = 64 * kib // the codec's largest chunk
	rigPoolMax      = 1 << 20  // the syncer's chunk Max, floored at 1 MiB
	rigBlockTarget  = 4 << 20  // the default block target
	rigMaxChunks    = 1024     // the block format's count cap at that target
	rigFormat       = 1        // the block format version the codec writes
	rigFetchWorkers = 4        // enough for every fetch one test runs at once
	nonceLen        = 16       // a block's nonce
	nonceCounterAt  = 8        // where the rig's put counter sits in it
	dataKeyLen      = 32       // the aes-gcm data key
	hashLen         = 32       // a chunk ID and a block name

	// rigTick is how far advancing moves the syncer's clock per poll.
	rigTick = 100 * time.Millisecond
)

// rigVersion is the version the rig commits existence and refs at: below
// every version the fake journal answers, so a read never asks again for it.
var rigVersion = entity.VersionOf(1)

// remoteRig is a unit whose share fetches through RFC 3's syncer over the
// codec over RFC 4's in-memory store under its fault wrapper, as production
// composes them. The flow is set on the share per instance, as offload's
// attach will set it.
type remoteRig struct {
	*unit
	w     *memory.Wrapper
	codec *codec.Store
	pin   transform.Attempt
	keys  *keystest.Memory
	clock *sim.TestClock // the syncer's, which only the retry rows advance
	sy    syncer.Syncer
	store syncer.StoreID
	flow  *recFlow
	db    kv.KV
	logs  *lockedBuffer
	spans *spanSink
	ns    entity.NamespaceID
	nonce atomic.Uint64
	// fillFaults is each handle the fake journal opened, in order, the
	// rig's share's first, under a fault wrapper of its Fill.
	fillFaults []*enginetest.FillFaults
	deps       engine.Deps // the engine's, as New was handed them
}

// rigOpts is what a test asks of newRemote.
type rigOpts struct {
	encrypt bool                                // the chain encrypts under RFC 5's in-memory provider
	content func(engine.Content) engine.Content // wraps the engine's content view
	// fills lets fetched bytes fill the journal; without it every Fill is
	// refused as stale, so a read of an extent fetched before fetches again.
	fills bool
	// maxChunk is the codec's largest chunk and the syncer's chunk Max, at
	// least rigPoolMax; zero is rigMaxChunk and rigPoolMax.
	maxChunk int
	// heapSlack is the live heap growth the test may leave, 0 for the
	// default: a test whose blocks and fills stay in the store and the
	// journal until it ends gives room for both.
	heapSlack uint64
	// fetchWorkers is the syncer's fetch workers; zero is rigFetchWorkers.
	fetchWorkers int
	// second adds a second journal device, rigSecond, whose journal is a
	// fake of its own: the rig's share stays on the first, and a share
	// placeOn places lives on the device it names. Only the first device's
	// journal is the rig's j, wrapped, with its faults and refusals.
	second bool
	// clones holds clones' sources in the real open-state table, so a
	// clone's batches run.
	clones bool
}

// The rig's journal identities and second device, when rigOpts.second asks
// for one.
const (
	rigFirst  = "unit" // the unit's own device, enginetest's default: renamed with it
	rigSecond = "second"
)

var rigJournals = [...]journal.JournalID{{1}, {2}} // the first device's, then the second's

func newRemote(t *testing.T, o rigOpts) *remoteRig {
	t.Helper()
	r := &remoteRig{logs: &lockedBuffer{}, spans: &spanSink{}}
	deps := []func(*engine.Deps){func(d *engine.Deps) {
		d.Logger = slog.New(slog.NewTextHandler(r.logs, nil))
		c, ok := d.Content.(metadata.Content)
		if !ok {
			t.Fatalf("the unit's content view is %T, want the store's to give the rig's logger", d.Content)
		}
		d.Content = c.WithLogger(d.Logger) // the rig's logger in place of the unit's
		d.Tracer = r.spans.tracer
		if o.content != nil {
			d.Content = o.content(d.Content)
		}
		r.deps = *d
	}}
	wrap := func(h engine.Handle) engine.Handle {
		ff := enginetest.NewFillFaults(h)
		if !o.fills {
			ff.FailEvery(journal.ErrStaleFill)
		}
		r.fillFaults = append(r.fillFaults, ff)
		return ff
	}
	if o.second {
		deps = append(deps, func(d *engine.Deps) {
			d.Devices, d.JournalPerDevice = append(d.Devices, rigSecond), true
			open := d.Open
			d.Open = func(ctx context.Context, dir string, floor journal.Version, expect journal.JournalID, marks []entity.SyncMark) (engine.Journal, error) {
				if dir == rigSecond {
					return enginetest.NewFakeJournal(), nil
				}
				return open(ctx, dir, floor, expect, marks)
			}
		})
	}
	r.unit = newUnitWith(t, unitConfig{deps: deps, wrap: wrap, heapSlack: o.heapSlack, openState: o.clones, kv: func(db kv.KV) kv.KV { r.db = db; return db }, unstarted: o.second})
	if o.second {
		r.startOnTwoDevices(t)
	}
	r.ns = r.nsOf(t, r.share.ID)
	ctx := t.Context()

	r.keys = keystest.NewMemory()
	var cfg []transform.Config
	if o.encrypt {
		r.keys.Give(r.ns, tkeys.KindDataKey, "data-key-1", bytes.Repeat([]byte{9}, dataKeyLen))
		cfg = []transform.Config{{Name: "aes-gcm"}}
	}
	discard := slog.New(slog.DiscardHandler)
	c, err := chain.NewChain(ctx, cfg, r.keys, chain.Deps{Logger: discard, Recorder: noRecorder{}, Encrypts: func(entity.NamespaceID) bool { return o.encrypt }})
	if err != nil {
		t.Fatalf("NewChain: %v", err)
	}
	if r.pin, err = c.Pin(ctx, r.ns); err != nil {
		t.Fatalf("Pin: %v", err)
	}
	t.Cleanup(r.pin.Release)

	r.w = memory.Wrap(memory.New(time.Now, remote.ChecksumNone))
	maxChunk, poolMax := rigMaxChunk, rigPoolMax
	if o.maxChunk > 0 {
		maxChunk, poolMax = o.maxChunk, max(o.maxChunk, rigPoolMax)
	}
	r.codec, err = codec.New(r.w, codec.Config{
		Namespace: r.ns, Chain: c, ChunkID: chunkID, Name: blockName, MaxChunk: maxChunk, Version: rigFormat,
	}, codec.Deps{Logger: discard, Recorder: noRecorder{}, CPU: freeCPU{}})
	if err != nil {
		t.Fatalf("codec.New: %v", err)
	}
	hdr, ok := codec.WriteHeaderLen(rigFormat)
	if !ok {
		t.Fatalf("WriteHeaderLen(%d): unknown version", rigFormat)
	}
	r.clock = sim.NewTestClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	r.sy, err = pool.New(pool.Config{
		UploadWorkers: 1, FetchWorkers: cmp.Or(o.fetchWorkers, rigFetchWorkers),
		Max: int64(poolMax), MaxDecodeLen: int64(c.MaxDecodeLen(poolMax)), HeaderCap: int64(hdr),
		BlockTarget: rigBlockTarget, MaxChunks: rigMaxChunks, Clock: r.clock, Logger: discard,
	})
	if err != nil {
		t.Fatalf("pool.New: %v", err)
	}
	t.Cleanup(func() {
		if err := r.sy.Close(); err != nil {
			t.Errorf("syncer Close: %v", err)
		}
	})
	if r.store, err = r.sy.Register("a", r.codec, syncer.ProbeKey{}, syncer.Probes{PutProbe: true, GetProbe: true}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	r.flow = r.openFlow(t, r.share.ID)
	return r
}

// startOnTwoDevices records the rig's two journals, places its share on the
// first, and starts the engine and binds the share there, as newUnitWith does
// for a unit of one device.
func (r *remoteRig) startOnTwoDevices(t *testing.T) {
	t.Helper()
	for i, dir := range []string{rigFirst, rigSecond} {
		if err := r.fs.Store.RecordJournal(t.Context(), rigJournals[i], entity.NodeID{1}, entity.JournalDir(dir)); err != nil {
			t.Fatalf("RecordJournal of %s: %v", dir, err)
		}
	}
	r.placeOn(t, r.share, 0)
	if err := r.e.Start(t.Context(), []engine.Share{r.share}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := r.e.Bind(t.Context(), r.share); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	r.h = r.rec.raw(0)
	r.limit = r.j.Stats().VersionLimit.Counter
}

// placeOn places share s on the rig's i-th device, before its Bind.
func (r *remoteRig) placeOn(t *testing.T, s engine.Share, i int) {
	t.Helper()
	if err := metadatatest.PlaceShard(t.Context(), r.fs.Counts, r.fs.Store, s.ID, s.Shard, rigJournals[i]); err != nil {
		t.Fatalf("PlaceShard: %v", err)
	}
}

// openFlow opens a flow on the rig's store and sets it on share s.
func (r *remoteRig) openFlow(t *testing.T, s entity.ShareID) *recFlow {
	t.Helper()
	f, err := r.sy.OpenFlow(r.store, false)
	if err != nil {
		t.Fatalf("OpenFlow: %v", err)
	}
	rf := &recFlow{Flow: f}
	r.e.SetFlowForTest(s, rf)
	return rf
}

// put stores chunks as one block through the codec, and answers its name,
// where each chunk's body is, its encoded size, and its encodings as its
// block record keeps them.
func (r *remoteRig) put(t *testing.T, chunks [][]byte) (entity.BlockName, []metadata.ChunkAt, int64, []entity.Encoding) {
	t.Helper()
	cs := make([]remote.Chunk, len(chunks))
	ids := make([][hashLen]byte, len(chunks))
	for i, b := range chunks {
		ids[i] = chunkID(b)
		cs[i] = remote.Chunk{Hash: ids[i], Bytes: b}
	}
	var nonce [nonceLen]byte
	binary.BigEndian.PutUint64(nonce[nonceCounterAt:], r.nonce.Add(1))
	name := blockName(nonce, r.pin.ID(), ids)
	p := r.codec.NewPut(name, nonce, r.pin, func(yield func(remote.Chunk, error) bool) {
		for _, c := range cs {
			if !yield(remote.Chunk{Hash: c.Hash, Bytes: slices.Clone(c.Bytes)}, nil) {
				return
			}
		}
	})
	if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
		t.Fatalf("put Attempt: %v", err)
	}
	ranges, census := p.Stored()
	var encs []entity.Encoding
	for _, e := range census {
		enc := entity.Encoding{Transform: uint16(e.ID), Version: e.Version, Applied: e.Applied}
		for _, m := range e.Material {
			enc.Material = append(enc.Material, entity.MaterialRef{Kind: m.Kind, ID: m.ID, Fingerprint: m.Fingerprint})
		}
		encs = append(encs, enc)
	}
	at := make([]metadata.ChunkAt, len(ranges))
	var size int64
	for i, rg := range ranges {
		at[i] = metadata.ChunkAt{Hash: entity.ChunkHash(rg.Hash), Position: rg.Range.Off, Length: rg.Range.Len}
		size = max(size, rg.Range.Off+rg.Range.Len)
	}
	return entity.BlockName(name), at, size, encs
}

// exist commits file f's existence over [off, off+n) at rigVersion, written by
// another node, so the journal holds none of it.
func (r *remoteRig) exist(t *testing.T, s entity.ShareID, f entity.FileID, off, n int64) {
	t.Helper()
	r.existAt(t, s, f, off, n, rigVersion)
}

func (r *remoteRig) existAt(t *testing.T, s entity.ShareID, f entity.FileID, off, n int64, v entity.JournalVersion) {
	t.Helper()
	failed, err := r.fs.Store.Existence().Commit(t.Context(), []metadata.PendingExistence{{
		Share: s, File: f,
		Ops: []metadata.PendingOp{{Version: v, Kind: metadata.OpWrite, Extent: entity.Extent{Offset: off, Length: n}}},
	}}, nil)
	if err != nil || failed[f] != nil {
		t.Fatalf("commit the existence of %v [%d, %d): %v, %v", f, off, off+n, err, failed[f])
	}
}

// cref is a ref of a carved file: [off, off+n) of the file reads chunk c of
// its block from skip bytes in, written at v, zero for rigVersion.
type cref struct {
	off, n, skip int64
	c            int
	v            entity.JournalVersion
}

// carve stores chunks as one block and commits refs of file f of share s
// over it through block metadata, as offload commits a block: the journal
// never held the bytes. It answers the block's chunk records.
func (r *remoteRig) carve(t *testing.T, s entity.ShareID, f entity.FileID, chunks [][]byte, refs ...cref) (entity.BlockName, []metadata.ChunkAt) {
	t.Helper()
	return r.carveAs(t, s, f, chunks, nil, refs...)
}

// carveAs is carve with the block's commit changed by edit before it is
// committed, as a store holding wrong records would answer.
func (r *remoteRig) carveAs(t *testing.T, s entity.ShareID, f entity.FileID, chunks [][]byte, edit func(*metadata.BlockCommit), refs ...cref) (entity.BlockName, []metadata.ChunkAt) {
	t.Helper()
	name, at, size, encs := r.put(t, chunks)
	r.commitBlock(t, s, f, name, at, size, encs, edit, refs...)
	return name, at
}

// commitBlock commits refs of file f of share s over block name, which put
// stored, as carveAs does once the block is stored.
func (r *remoteRig) commitBlock(t *testing.T, s entity.ShareID, f entity.FileID, name entity.BlockName, at []metadata.ChunkAt, size int64, encs []entity.Encoding, edit func(*metadata.BlockCommit), refs ...cref) {
	t.Helper()
	ctx := t.Context()
	ns := r.nsOf(t, s)
	if err := r.fs.Store.Content().Intend(ctx, ns, name, metadata.Intent{Domain: metadata.DomainShard}); err != nil {
		t.Fatalf("Intend: %v", err)
	}
	var crs []entity.ChunkRef
	for _, c := range refs {
		v := cmp.Or(c.v, rigVersion)
		crs = append(crs, entity.ChunkRef{Offset: c.off, Length: c.n, Skip: c.skip, Chunk: at[c.c].Hash, Oldest: v, Newest: v})
	}
	var uniq []metadata.ChunkAt
	for _, a := range at {
		if !slices.ContainsFunc(uniq, func(u metadata.ChunkAt) bool { return u.Hash == a.Hash }) {
			uniq = append(uniq, a)
		}
	}
	bc := metadata.BlockCommit{
		Namespace: ns, Name: name, Size: size, Chunks: uniq, Encodings: encs,
		Files: []metadata.FileCommit{{Share: s, File: f, Refs: crs}},
	}
	if edit != nil {
		edit(&bc)
	}
	res, err := r.fs.Store.Content().Commit(ctx, bc)
	if err != nil || len(res[f]) == 0 {
		t.Fatalf("Commit the refs of %v: %v, %v", f, res, err)
	}
}

// nsOf is share s's write namespace in the control plane, which its blocks
// are committed in.
func (r *remoteRig) nsOf(t *testing.T, s entity.ShareID) entity.NamespaceID {
	t.Helper()
	for sh, err := range r.fs.Store.ControlPlane().Shares(t.Context()) {
		if err != nil {
			t.Fatal(err)
		}
		if sh.ID == s && len(sh.Namespaces) > 0 {
			return sh.Namespaces[0].Namespace
		}
	}
	t.Fatalf("share %v has no namespace in the control plane", s)
	return entity.NamespaceID{}
}

// carvedFile creates a file whose [0, sum of chunks) is carved, chunk by
// chunk, into one block, and answers it with its bytes and chunk records.
func (r *remoteRig) carvedFile(t *testing.T, name string, chunks ...[]byte) (entity.FileID, []byte, entity.BlockName, []metadata.ChunkAt) {
	t.Helper()
	f := r.x.Create(t, name)
	var want []byte
	var refs []cref
	for i, c := range chunks {
		refs = append(refs, cref{off: int64(len(want)), n: int64(len(c)), c: i})
		want = append(want, c...)
	}
	r.exist(t, r.share.ID, f, 0, int64(len(want)))
	block, at := r.carve(t, r.share.ID, f, chunks, refs...)
	return f, want, block, at
}

// shareFile creates a file in share s whose [0, len(c)) is carved into one
// chunk c.
func (r *remoteRig) shareFile(t *testing.T, s entity.ShareID, c []byte) entity.FileID {
	t.Helper()
	_, made := r.fs.Create(t, r.fs.Admin, r.rootOf(t, s), "carved", metadata.Regular(0o644))
	r.exist(t, s, made.ID, 0, int64(len(c)))
	r.carve(t, s, made.ID, [][]byte{c}, cref{n: int64(len(c))})
	return made.ID
}

// createIn creates an empty file name in share s.
func (r *remoteRig) createIn(t *testing.T, s entity.ShareID, name string) entity.FileID {
	t.Helper()
	_, made := r.fs.Create(t, r.fs.Admin, r.rootOf(t, s), name, metadata.Regular(0o644))
	return made.ID
}

// rootOf is share s's root directory, the store's admin granted on s, as the
// fixture grants it on the rig's share.
func (r *remoteRig) rootOf(t *testing.T, s entity.ShareID) entity.Handle {
	t.Helper()
	if s != r.share.ID {
		grant := entity.ShareGrant{Share: s, Principal: r.fs.Admin.Principal, Access: entity.AccessAdmin}
		if _, err := r.fs.Store.ControlPlane().SetGrant(t.Context(), grant, 0); err != nil {
			t.Fatal(err)
		}
	}
	root, _, err := r.fs.Store.Files().Root(t.Context(), r.fs.Admin, s)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// fillerLen is the length of the chunk chunkedFile puts first in its block:
// the largest chunk, so a few small chunks after it stay below a quarter of
// the block.
const fillerLen = rigMaxChunk

// chunkedFile is carvedFile with a filler chunk of fillerLen bytes first in
// the block and in the file, so the chunks start at fillerLen. A read from
// there continues the file's run in the block, and while the chunks are at
// most a quarter of the filler it asks for its chunks only, never the block.
func (r *remoteRig) chunkedFile(t *testing.T, name string, chunks ...[]byte) (entity.FileID, []byte, entity.BlockName, []metadata.ChunkAt) {
	t.Helper()
	f, all, block, at := r.carvedFile(t, name, slices.Insert(chunks, 0, payload(fillerLen, 0x7F))...)
	return f, all[fillerLen:], block, at
}

// dropChunk deletes chunk h's record and its block's, as a block retired
// under a wrong count and then pruned leaves them, the file's refs still
// naming the chunk.
func (r *remoteRig) dropChunk(t *testing.T, h entity.ChunkHash, block entity.BlockName) {
	t.Helper()
	chunk := keys.ID(keys.ID([]byte{keys.KindC}, r.ns[:]), h[:])
	blk := keys.ID(keys.ID([]byte{keys.KindB}, r.ns[:]), block[:])
	if err := r.db.Update(t.Context(), func(tx kv.Txn) error {
		return errors.Join(tx.Delete(chunk), tx.Delete(blk))
	}); err != nil {
		t.Fatalf("drop chunk %v's record and its block's: %v", h, err)
	}
}

// fetches is engine_fetches_total, both shapes.
func (r *remoteRig) fetches() int64 {
	st := r.e.Stats()
	return st.Fetches["chunks"] + st.Fetches["block"]
}

// holdGet holds every get of block name, every block's when name is zero,
// until release closes; held closes once the first such get arrives. The
// hold ends at the test's end too, as its context does.
func (r *remoteRig) holdGet(name remote.Name) (held <-chan struct{}, release chan struct{}) {
	h, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	r.w.Inject(memory.Rule{Op: "get", Name: name, When: func(memory.Match) bool { once.Do(func() { close(h) }); return true }}, memory.Hold(0, release))
	return h, release
}

// advancing runs read while it advances the syncer's clock, so the syncer's
// backoffs between retries elapse, and answers read's result once it returns.
func (r *remoteRig) advancing(t *testing.T, read func() (int, error)) (int, error) {
	t.Helper()
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		n, err := read()
		done <- result{n, err}
	}()
	stop := time.After(bound)
	for {
		select {
		case res := <-done:
			return res.n, res.err
		case <-stop:
			t.Fatalf("the read did not return within %v of the syncer's clock moving", bound)
		default:
		}
		r.clock.Advance(rigTick)
		time.Sleep(time.Millisecond) // a polling loop's pause: the read's return is the condition
	}
}

// payload is n bytes that differ from every other seed's below 128 and are
// never zero.
func payload(n int, seed byte) []byte {
	p := make([]byte, n)
	for i := range p {
		p[i] = byte(i*7+i>>12<<1) ^ seed<<1 | 1 // each 4 KiB differs, so a read from the wrong offset shows
	}
	return p
}

func chunkID(plain []byte) [hashLen]byte { return sha256.Sum256(plain) }

func blockName(nonce [nonceLen]byte, chainID [hashLen]byte, ids [][hashLen]byte) remote.Name {
	h := sha256.New()
	h.Write(nonce[:])
	h.Write(chainID[:])
	for _, id := range ids {
		h.Write(id[:])
	}
	return remote.Name(h.Sum(nil))
}

// recFlow passes every call through to its flow and records each Fetch's
// want and census, since which chunks a read asks for, and the census it
// decodes them under, are themselves the requirement.
type recFlow struct {
	syncer.Flow
	mu       sync.Mutex
	wants    [][]remote.ChunkRange
	censuses []remote.Census
	pre      []prefetchCall // each Prefetch, in the order it was called
}

// prefetchCall is one Prefetch a flow was asked for: the block, and the
// chunks wanted, none for the whole block.
type prefetchCall struct {
	name remote.Name
	want []remote.ChunkRange
}

func (f *recFlow) Prefetch(ctx context.Context, name remote.Name, want []remote.ChunkRange, census remote.Census) iter.Seq2[remote.Chunk, error] {
	f.mu.Lock()
	f.pre = append(f.pre, prefetchCall{name: name, want: slices.Clone(want)})
	f.mu.Unlock()
	return f.Flow.Prefetch(ctx, name, want, census)
}

// prefetched is every Prefetch the flow was asked for, in order.
func (f *recFlow) prefetched() []prefetchCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.pre)
}

func (f *recFlow) Fetch(ctx context.Context, name remote.Name, want []remote.ChunkRange, census remote.Census) iter.Seq2[remote.Chunk, error] {
	f.mu.Lock()
	f.wants = append(f.wants, slices.Clone(want))
	f.censuses = append(f.censuses, slices.Clone(census))
	f.mu.Unlock()
	return f.Flow.Fetch(ctx, name, want, census)
}

func (f *recFlow) given() []remote.Census {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.censuses)
}

func (f *recFlow) asked() [][]remote.ChunkRange {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.wants)
}

// span is one span the engine's tracer ended: its name, attributes and error.
type span struct {
	op    string
	attrs map[string]string
	err   error
}

// spanSink keeps every span the engine ended.
type spanSink struct {
	mu    sync.Mutex
	spans []span
}

func (s *spanSink) tracer(ctx context.Context, op string, attrs ...slog.Attr) (context.Context, func(error)) {
	m := map[string]string{}
	for _, a := range attrs {
		m[a.Key] = a.Value.String()
	}
	return ctx, func(err error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.spans = append(s.spans, span{op, m, err})
	}
}

func (s *spanSink) named(op string) []span {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []span
	for _, sp := range s.spans {
		if sp.op == op {
			out = append(out, sp)
		}
	}
	return out
}

// noRecorder records none of the chain's and the codec's series.
type noRecorder struct{}

func (noRecorder) For(string) chain.TransformRecorder    { return noRecorder{} }
func (noRecorder) Encoded(bool, int, int, time.Duration) {}
func (noRecorder) Decoded(int, int, time.Duration)       {}
func (noRecorder) DecodeFailed(chain.FailureReason)      {}
func (noRecorder) Verified(int)                          {}
func (noRecorder) MeasuringPass()                        {}
func (noRecorder) VerifyFailed(string)                   {}
func (noRecorder) Took(remote.Direction, time.Duration)  {}

// freeCPU is the codec's CPU token as a load: it grants at once.
type freeCPU struct{}

func (freeCPU) Acquire(context.Context) (func(), error) { return func() {}, nil }

// A read spanning held, hole and carved parts returns each in file order:
// the journal's bytes, zeros, then the carved chunks, fetched in one fetch
// of the whole block, since they are more than a quarter of it, and
// verified. The read counts as remote, the fetch once as a block, its bytes
// as the block's encoded size, and an engine.fetch span names the share, the
// file and the bytes.
func TestAMixedReadReturnsEachPartInFileOrder(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f := r.x.Create(t, "mixed")
	c0, c1 := payload(4*kib, 1), payload(4*kib, 2)
	r.exist(t, r.share.ID, f, 8*kib, 8*kib) // [0, 8 KiB) is a hole in the store
	_, at := r.carve(t, r.share.ID, f, [][]byte{c0, c1}, cref{off: 8 * kib, n: 4 * kib, c: 0}, cref{off: 12 * kib, n: 4 * kib, c: 1})
	held := fill(4*kib, 'h')
	r.write(t, f, 0, held)

	dst := fill(16*kib, 0xFF)
	n, err := r.e.Read(t.Context(), r.share.ID, f, 0, dst)
	if n != 16*kib || err != nil {
		t.Fatalf("Read = %d, %v; want 16 KiB", n, err)
	}
	want := slices.Concat(held, make([]byte, 4*kib), c0, c1)
	for _, part := range []struct {
		what     string
		off, end int
	}{{"held", 0, 4 * kib}, {"hole", 4 * kib, 8 * kib}, {"carved", 8 * kib, 16 * kib}} {
		if !bytes.Equal(dst[part.off:part.end], want[part.off:part.end]) {
			t.Errorf("the %s part [%d, %d) differs from what was written", part.what, part.off, part.end)
		}
	}
	st := r.e.Stats()
	if st.Reads["remote"] != 1 || st.Reads["hole"] != 0 || st.Reads["journal"] != 0 {
		t.Errorf("reads by class %v, want the one read counted remote", st.Reads)
	}
	size := at[1].Position + at[1].Length // the block's encoded size
	if got := st.FetchBytes; st.Fetches["block"] != 1 || st.Fetches["chunks"] != 0 || got != size {
		t.Errorf("fetches %v, fetch bytes %d; want one block fetch of %d encoded bytes", st.Fetches, got, size)
	}
	spans := r.spans.named("engine.fetch")
	if len(spans) != 1 || spans[0].err != nil || spans[0].attrs["share"] != fmt.Sprint(r.share.ID) ||
		spans[0].attrs["file"] != fmt.Sprint(f) || spans[0].attrs["bytes"] != fmt.Sprint(size) {
		t.Errorf("engine.fetch spans %+v, want one naming share %v, file %v and %d bytes, ended clean", spans, r.share.ID, f, size)
	}
}

// Reads that start and end inside carved chunks of two blocks return exactly
// their bytes, and one that starts inside the first chunk and fails at the
// second answers the first chunk's tail.
func TestAReadInsideCarvedChunksReturnsTheirBytes(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f := r.x.Create(t, "inside")
	c0, c1 := payload(16*kib, 31), payload(16*kib, 32)
	r.exist(t, r.share.ID, f, 0, 32*kib)
	r.carve(t, r.share.ID, f, [][]byte{c0}, cref{off: 0, n: 16 * kib})
	block1, at1 := r.carve(t, r.share.ID, f, [][]byte{c1}, cref{off: 16 * kib, n: 16 * kib})
	want := slices.Concat(c0, c1)
	for _, w := range []struct{ off, n int }{{5000, 20000}, {1, 3}, {16*kib - 1, 2}, {20000, 8000}} {
		dst := fill(w.n, 0xFF)
		n, err := r.e.Read(t.Context(), r.share.ID, f, int64(w.off), dst)
		if eq := bytes.Equal(dst, want[w.off:w.off+w.n]); n != w.n || err != nil || !eq {
			t.Errorf("Read [%d, %d) = %d, %v, bytes equal %t; want its %d bytes, nil", w.off, w.off+w.n, n, err, eq, w.n)
		}
	}
	r.w.Inject(memory.Rule{Op: "get", Name: remote.Name(block1)}, memory.Flip(at1[0].Position+at1[0].Length/2))
	const off, length = 5000, 20000
	dst := fill(length, 0xFF)
	n, err := r.e.Read(t.Context(), r.share.ID, f, off, dst)
	if n != 16*kib-off || !errors.Is(err, vfserr.ErrCorrupt) {
		t.Fatalf("Read [%d, %d) with the second chunk corrupt = %d, %v; want %d and ErrCorrupt", off, off+length, n, err, 16*kib-off)
	}
	if !bytes.Equal(dst[:n], want[off:16*kib]) {
		t.Errorf("Read [%d, %d) with the second chunk corrupt: the %d bytes answered differ from the first chunk's tail", off, off+length, n)
	}
}

// With the fifth of eight chunks corrupt in transit, the read answers the
// first four chunks exactly and fails corrupt. No byte of the fifth reaches
// dst; the chunks after it may, whether or not the stream goes on. A
// corrupt chunk is never re-resolved.
func TestACorruptChunkStopsTheReadAtItsStart(t *testing.T) {
	r := newRemote(t, rigOpts{})
	const chunkLen, chunks, corrupt = 4 * kib, 8, 4
	var cs [][]byte
	for i := range chunks {
		cs = append(cs, payload(chunkLen, byte(i)))
	}
	f, want, block, at := r.carvedFile(t, "corrupt", cs...)
	r.w.Inject(memory.Rule{Op: "get", Name: remote.Name(block)}, memory.Flip(at[corrupt].Position+at[corrupt].Length/2))

	dst := fill(len(want), 0xFF)
	n, err := r.e.Read(t.Context(), r.share.ID, f, 0, dst)
	if n != corrupt*chunkLen || !errors.Is(err, vfserr.ErrCorrupt) {
		t.Fatalf("Read = %d, %v; want %d and ErrCorrupt", n, err, corrupt*chunkLen)
	}
	if !bytes.Equal(dst[:n], want[:n]) {
		t.Errorf("the %d bytes answered differ from the first four chunks", n)
	}
	if !bytes.Equal(dst[n:n+chunkLen], fill(chunkLen, 0xFF)) {
		t.Errorf("the corrupt chunk's bytes reached dst")
	}
	if got := r.e.Stats().Reads["corrupt"]; got != 1 {
		t.Errorf("reads counted corrupt: %d, want 1", got)
	}
	if got := r.e.Stats().Reresolves; got != 0 {
		t.Errorf("Reresolves = %d, want 0: a corrupt chunk was re-resolved", got)
	}
	// The stream ends at the corrupt chunk, so the whole-block fetch ends
	// corrupt and the chunks after it are fetched again by range.
	if spans := r.spans.named("engine.fetch"); len(spans) != 2 || !errors.Is(spans[0].err, vfserr.ErrCorrupt) || spans[1].err != nil {
		t.Errorf("engine.fetch spans %+v, want two, the first ended corrupt and the second clean", spans)
	}
}

// A stale ref under a committed overwrite reads lost and fetches nothing: the
// overwrite's bytes were the journal's and are gone, and the ref's chunk is
// older than them.
func TestAStaleRefUnderAnOverwriteReadsLostWithNoFetch(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f, _, _, _ := r.carvedFile(t, "stale", payload(4*kib, 1))
	r.existAt(t, r.share.ID, f, 0, 4*kib, entity.VersionOf(2))

	if _, err := r.e.Read(t.Context(), r.share.ID, f, 0, make([]byte, 4*kib)); !errors.Is(err, vfserr.ErrLost) {
		t.Errorf("Read of a ref under an overwrite = %v, want ErrLost", err)
	}
	if got := r.fetches(); got != 0 {
		t.Errorf("fetches = %d, want 0: a superseded chunk was fetched", got)
	}
}

// A hole then a carved run whose chunk record is gone answers the hole's
// bytes and lost, with no fetch, the loss logged once however often the
// extent is read.
func TestACarvedSpanWithNoChunkRecordReadsLostWithNoFetch(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f := r.x.Create(t, "pruned")
	r.exist(t, r.share.ID, f, 4*kib, 4*kib)
	block, at := r.carve(t, r.share.ID, f, [][]byte{payload(4*kib, 1)}, cref{off: 4 * kib, n: 4 * kib})
	r.dropChunk(t, at[0].Hash, block)

	for range 2 {
		dst := fill(8*kib, 0xFF)
		n, err := r.e.Read(t.Context(), r.share.ID, f, 0, dst)
		if n != 4*kib || !errors.Is(err, vfserr.ErrLost) || !zeros(dst[:n]) {
			t.Fatalf("Read = %d, %v; want the hole's 4 KiB of zeros and ErrLost", n, err)
		}
	}
	if got := r.fetches(); got != 0 {
		t.Errorf("fetches = %d, want 0", got)
	}
	if got := strings.Count(r.logs.String(), "read failed: content lost"); got != 1 {
		t.Errorf("the loss was logged %d times, want once: %q", got, r.logs.String())
	}
}

// A share with no flow, as every share of a node that does not offload,
// answers a carved run unavailable whatever its span holds, as the engine
// answered every carved run before it could fetch: no fetch, no loss logged and no read counted
// lost, even for a span with no chunk location.
func TestAShareWithNoFlowAnswersACarvedRunUnavailable(t *testing.T) {
	for _, pruned := range []bool{false, true} {
		t.Run(fmt.Sprintf("chunk record pruned %v", pruned), func(t *testing.T) {
			r := newRemote(t, rigOpts{})
			f := r.x.Create(t, "no-flow")
			r.exist(t, r.share.ID, f, 4*kib, 4*kib)
			block, at := r.carve(t, r.share.ID, f, [][]byte{payload(4*kib, 1)}, cref{off: 4 * kib, n: 4 * kib})
			if pruned {
				r.dropChunk(t, at[0].Hash, block)
			}
			r.e.SetFlowForTest(r.share.ID, nil)

			n, err := r.e.Read(t.Context(), r.share.ID, f, 0, make([]byte, 8*kib))
			if n != 4*kib || !errors.Is(err, vfserr.ErrUnavailable) {
				t.Fatalf("Read = %d, %v; want the hole's 4 KiB and ErrUnavailable", n, err)
			}
			if got := r.fetches(); got != 0 {
				t.Errorf("fetches = %d, want 0", got)
			}
			if got := r.e.Stats().Reads["lost"]; got != 0 {
				t.Errorf("reads counted lost: %d, want 0", got)
			}
			if got := r.e.ReadStateFilesForTest(); got != 0 {
				t.Errorf("the read table holds %d files, want none: a share with no flow keeps no read state", got)
			}
			if st := r.e.Stats(); st.Fills != nil || st.FillDeclines != nil {
				t.Errorf("fills %v, declines %v; want none counted: a share with no flow fills nothing", st.Fills, st.FillDeclines)
			}
			if logs := r.logs.String(); strings.Contains(logs, "read failed") {
				t.Errorf("a loss was logged: %q, want none", logs)
			}
		})
	}
}

// A carved run split by an uncommitted deallocate reads each piece from its own
// offset in the chunk, and the deallocated piece as zeros.
func TestACarvedRunSplitByADeallocateReadsEachPieceFromItsOffset(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f, want, _, _ := r.carvedFile(t, "split", payload(12*kib, 3))
	v, err := r.h.Deallocate(t.Context(), journal.NewFileID(f), journal.Extent{Off: 4 * kib, Len: 4 * kib})
	if err != nil {
		t.Fatalf("Deallocate: %v", err)
	}
	r.e.AddOp(f, v.Counter, false, 4*kib, 4*kib) // pending, so the read splits the run itself
	clear(want[4*kib : 8*kib])

	dst := fill(12*kib, 0xFF)
	if n, err := r.e.Read(t.Context(), r.share.ID, f, 0, dst); n != 12*kib || err != nil {
		t.Fatalf("Read = %d, %v; want 12 KiB", n, err)
	}
	for _, piece := range [][2]int{{0, 4 * kib}, {4 * kib, 8 * kib}, {8 * kib, 12 * kib}} {
		if !bytes.Equal(dst[piece[0]:piece[1]], want[piece[0]:piece[1]]) {
			t.Errorf("[%d, %d) differs from the chunk's bytes there", piece[0], piece[1])
		}
	}
}

// A file of four identical chunks, read for its chunks, asks for the chunk
// once, and every ref's bytes are right.
func TestAChunkSeveralRefsNameIsAskedOnce(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f := r.x.Create(t, "same")
	c := payload(4*kib, 4)
	r.exist(t, r.share.ID, f, 0, fillerLen+16*kib)
	r.carve(t, r.share.ID, f, [][]byte{payload(fillerLen, 0x7F), c}, cref{off: 0, n: fillerLen},
		cref{off: fillerLen, n: 4 * kib, c: 1}, cref{off: fillerLen + 4*kib, n: 4 * kib, c: 1},
		cref{off: fillerLen + 8*kib, n: 4 * kib, c: 1}, cref{off: fillerLen + 12*kib, n: 4 * kib, c: 1})

	dst := make([]byte, 16*kib)
	if n, err := r.e.Read(t.Context(), r.share.ID, f, fillerLen, dst); n != 16*kib || err != nil {
		t.Fatalf("Read = %d, %v", n, err)
	}
	if !bytes.Equal(dst, bytes.Repeat(c, 4)) {
		t.Error("a ref's bytes differ from the chunk: it was copied to fewer spans than name it")
	}
	if got := r.flow.asked(); r.fetches() != 1 || len(got) != 1 || len(got[0]) != 1 {
		t.Errorf("%d fetches asking %v, want one fetch asking for the chunk once", r.fetches(), got)
	}
}

// A block's chunks a file names out of block order, read for its chunks, are
// asked for in block order, so the codec reads the adjacent ones with one
// request to the store.
func TestAFetchAsksForItsChunksInBlockOrder(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f := r.x.Create(t, "reversed")
	c0, c1 := payload(4*kib, 5), payload(4*kib, 6)
	r.exist(t, r.share.ID, f, 0, fillerLen+8*kib)
	block, at := r.carve(t, r.share.ID, f, [][]byte{payload(fillerLen, 0x7F), c0, c1}, cref{off: 0, n: fillerLen},
		cref{off: fillerLen, n: 4 * kib, c: 2}, cref{off: fillerLen + 4*kib, n: 4 * kib, c: 1})

	dst := make([]byte, 8*kib)
	if n, err := r.e.Read(t.Context(), r.share.ID, f, fillerLen, dst); n != 8*kib || err != nil {
		t.Fatalf("Read = %d, %v; want %d, nil", n, err, 8*kib)
	}
	if !bytes.Equal(dst, slices.Concat(c1, c0)) {
		t.Error("the read's bytes differ from the chunks in the file's order")
	}
	got := r.flow.asked()
	if len(got) != 1 || len(got[0]) != 2 || got[0][0].Range.Off > got[0][1].Range.Off {
		t.Fatalf("fetches asking %v, want one fetch asking for both chunks in block order", got)
	}
	for i, w := range got[0] {
		if c := at[i+1]; w.Hash != [hashLen]byte(c.Hash) || w.Range != (remote.Range{Off: c.Position, Len: c.Length}) {
			t.Errorf("range %d asked = %x at %+v, want chunk %x at its location [%d, +%d)", i, w.Hash, w.Range, c.Hash, c.Position, c.Length)
		}
	}
	gets := 0
	for _, c := range r.w.Load().Calls {
		if c.Op == "get" && c.Name == remote.Name(block) {
			gets++
		}
	}
	if gets != 1 {
		t.Errorf("the store served %d gets of the block, want one for both adjacent chunks", gets)
	}
}

// A ref whose skip and length pass its verified chunk fails the read corrupt,
// with nothing copied, and the engine still serves a read after it.
func TestARefPastItsChunkIsCorrupt(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f := r.x.Create(t, "short")
	r.exist(t, r.share.ID, f, 0, 4*kib)
	r.carve(t, r.share.ID, f, [][]byte{payload(4*kib, 5)}, cref{off: 0, n: 4 * kib, skip: 2 * kib})

	dst := fill(4*kib, 0xFF)
	if n, err := r.e.Read(t.Context(), r.share.ID, f, 0, dst); n != 0 || !errors.Is(err, vfserr.ErrCorrupt) {
		t.Errorf("Read = %d, %v; want 0 and ErrCorrupt", n, err)
	}
	if !bytes.Equal(dst, fill(4*kib, 0xFF)) {
		t.Error("a byte of the short chunk reached dst")
	}
	g, want, _, _ := r.carvedFile(t, "good", payload(4*kib, 6))
	got := make([]byte, len(want))
	if n, err := r.e.Read(t.Context(), r.share.ID, g, 0, got); n != len(want) || err != nil || !bytes.Equal(got, want) {
		t.Errorf("a read after the corrupt one = %d, %v; want its bytes", n, err)
	}
}

// The two blocks a cold read spans are fetched at once: each get is held
// until both have arrived, which a read fetching one block after the other
// never reaches.
func TestTheFetchesOfOneReadRunAtOnce(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f := r.x.Create(t, "two")
	c0, c1 := payload(4*kib, 7), payload(4*kib, 8)
	r.exist(t, r.share.ID, f, 0, 8*kib)
	r.carve(t, r.share.ID, f, [][]byte{c0}, cref{off: 0, n: 4 * kib})
	r.carve(t, r.share.ID, f, [][]byte{c1}, cref{off: 4 * kib, n: 4 * kib})
	var arrived atomic.Int32
	both, release := make(chan struct{}), make(chan struct{})
	r.w.Inject(memory.Rule{Op: "get", When: func(memory.Match) bool {
		if arrived.Add(1) == 2 {
			close(both)
		}
		return true
	}}, memory.Hold(0, release))

	done := make(chan error, 1)
	dst := make([]byte, 8*kib)
	go func() {
		_, err := r.e.Read(t.Context(), r.share.ID, f, 0, dst)
		done <- err
	}()
	within(t, "the second block's get did not arrive while the first was held: the fetches ran one after another", both)
	close(release)
	if err := within(t, "the read did not return once released", done); err != nil || !bytes.Equal(dst, slices.Concat(c0, c1)) {
		t.Errorf("Read = %v; want both blocks' bytes", err)
	}
}

// A read cancelled while its get is held answers the cancel, never
// unavailable.
func TestAReadCancelledDuringItsFetchAnswersCanceled(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f, _, block, _ := r.carvedFile(t, "cancel", payload(4*kib, 9))
	held, release := r.holdGet(remote.Name(block))
	defer close(release)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := r.e.Read(ctx, r.share.ID, f, 0, make([]byte, 4*kib))
		done <- err
	}()
	within(t, "the read's get did not arrive", held)
	cancel()
	if err := within(t, "the cancelled read did not return", done); !errors.Is(err, context.Canceled) || errors.Is(err, vfserr.ErrUnavailable) {
		t.Errorf("Read = %v, want context.Canceled and never ErrUnavailable", err)
	}
}

// A read whose deadline has passed on the engine's clock fails unavailable
// with no fetch, or answers its cancel if it was also cancelled; one whose
// deadline ends while its get is held fails unavailable too; neither is lost.
func TestAReadPastItsDeadlineFailsUnavailable(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f, _, block, _ := r.carvedFile(t, "deadline", payload(4*kib, 10))

	ctx := enginetest.ClockDeadline{Context: t.Context(), At: r.unit.clock.Now()}
	_, err := r.e.Read(ctx, r.share.ID, f, 0, make([]byte, 4*kib))
	if !errors.Is(err, vfserr.ErrUnavailable) || errors.Is(err, vfserr.ErrLost) || r.fetches() != 0 {
		t.Errorf("Read past its deadline = %v after %d fetches, want ErrUnavailable with none", err, r.fetches())
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = r.e.Read(enginetest.ClockDeadline{Context: cancelled, At: r.unit.clock.Now()}, r.share.ID, f, 0, make([]byte, 4*kib))
	if !errors.Is(err, context.Canceled) || errors.Is(err, vfserr.ErrUnavailable) || r.fetches() != 0 {
		t.Errorf("Read cancelled and past its deadline = %v after %d fetches, want context.Canceled with none", err, r.fetches())
	}

	held, release := r.holdGet(remote.Name(block))
	defer close(release)
	ec := &endingCtx{Context: t.Context(), done: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		_, err := r.e.Read(ec, r.share.ID, f, 0, make([]byte, 4*kib))
		done <- err
	}()
	within(t, "the read's get did not arrive", held)
	ec.end(context.DeadlineExceeded)
	if err := within(t, "the read whose deadline ended did not return", done); !errors.Is(err, vfserr.ErrUnavailable) || errors.Is(err, vfserr.ErrLost) {
		t.Errorf("Read whose deadline ended during its get = %v, want ErrUnavailable, not ErrLost", err)
	}
	if got := r.e.Stats().Reresolves; got != 0 {
		t.Errorf("Reresolves = %d, want 0: a timeout was re-resolved", got)
	}
}

// Every get of a block failing past the syncer's retry bound fails the read
// unavailable, never lost, after exactly two fetches: the second for the
// chunks the first did not yield, and no third.
func TestAnUnreachableStoreFailsUnavailableAfterTwoFetches(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f, _, _, _ := r.carvedFile(t, "down", payload(4*kib, 11))
	r.w.Inject(memory.Rule{Op: "get"}, memory.Fail(fmt.Errorf("dial: %w", remote.ErrTransient)))

	_, err := r.advancing(t, func() (int, error) { return r.e.Read(t.Context(), r.share.ID, f, 0, make([]byte, 4*kib)) })
	if !errors.Is(err, vfserr.ErrUnavailable) || errors.Is(err, vfserr.ErrLost) {
		t.Errorf("Read with the store down = %v, want ErrUnavailable, not ErrLost", err)
	}
	if got := r.fetches(); got != 2 {
		t.Errorf("fetches = %d, want exactly 2", got)
	}
	if got := r.e.Stats().Reresolves; got != 0 {
		t.Errorf("Reresolves = %d, want 0: a transport error was re-resolved", got)
	}
}

// Every get throttled past the syncer's bound fails the read unavailable
// after one fetch: throttling, which wraps a transient end, is never fetched
// again.
func TestAThrottledFetchIsNotFetchedAgain(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f, _, _, _ := r.carvedFile(t, "throttled", payload(4*kib, 12))
	r.w.Inject(memory.Rule{Op: "get"}, memory.Fail(fmt.Errorf("slow down: %w", remote.ErrThrottled)))

	_, err := r.advancing(t, func() (int, error) { return r.e.Read(t.Context(), r.share.ID, f, 0, make([]byte, 4*kib)) })
	if !errors.Is(err, vfserr.ErrUnavailable) {
		t.Errorf("Read throttled = %v, want ErrUnavailable", err)
	}
	if got := r.e.Stats().FetchBytes; got != 0 {
		t.Errorf("FetchBytes = %d, want 0: a block fetch that yielded no chunk counted its bytes", got)
	}
	if got := r.fetches(); got != 1 {
		t.Errorf("fetches = %d, want exactly 1", got)
	}
}

// A get of a read's chunks failing with an error that wraps both a transient
// end and corruption fails the read corrupt, with no second fetch.
func TestATransientCorruptFetchIsCorrupt(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f, _, _, _ := r.chunkedFile(t, "both", payload(4*kib, 13))
	r.w.Inject(memory.Rule{Op: "get"}, memory.Fail(errors.Join(remote.ErrTransient, remote.ErrCorrupt)))

	_, err := r.advancing(t, func() (int, error) { return r.e.Read(t.Context(), r.share.ID, f, fillerLen, make([]byte, 4*kib)) })
	if !errors.Is(err, vfserr.ErrCorrupt) {
		t.Errorf("Read = %v, want ErrCorrupt", err)
	}
	if got := r.fetches(); got != 1 {
		t.Errorf("fetches = %d, want exactly 1", got)
	}
}

// A fetch of a read's chunks that ends transient after yielding its first
// chunk, here once the syncer's resumed tries ran out, is fetched once more
// for the chunk it did not yield, and the read returns every byte. A yielding
// try counts as an attempt, so the cut and three failed resumes spend them.
func TestAFetchEndedTransientIsFetchedOnceMoreForWhatItDidNotYield(t *testing.T) {
	// The syncer's error attempts per fetch transfer, pool's maxErrorAttempts
	// (RFC 3 §2.4); the rig's fetch workers give the budget a token for each
	// retry. A change to either fails the asked check or the read.
	const syncerTries = 4
	r := newRemote(t, rigOpts{})
	f, want, block, at := r.chunkedFile(t, "cut", payload(4*kib, 14), payload(4*kib, 15))
	r.w.Inject(memory.Rule{Op: "get", Name: remote.Name(block), Count: 1}, memory.Cut(at[1].Length+at[2].Length/2))
	r.w.Inject(memory.Rule{Op: "get", Name: remote.Name(block), From: 2, Count: syncerTries - 1}, memory.Fail(remote.ErrTransient))

	dst := make([]byte, len(want))
	if n, err := r.advancing(t, func() (int, error) { return r.e.Read(t.Context(), r.share.ID, f, fillerLen, dst) }); n != len(want) || err != nil || !bytes.Equal(dst, want) {
		t.Fatalf("Read = %d, %v; want every byte", n, err)
	}
	asked := r.flow.asked()
	if len(asked) != 2 || len(asked[0]) != 2 || len(asked[1]) != 1 || asked[1][0].Hash != [32]byte(at[2].Hash) {
		t.Errorf("fetched %v, want a fetch of both chunks, then of the second chunk alone", asked)
	}
}

// A chunk that fails verification on every get is final once the syncer's
// one re-get of it fails too: when the fetch then ends transient, the second
// fetch asks for the chunk it did not yield alone, and the read fails corrupt
// at the first chunk.
func TestACorruptChunkIsNotFetchedAgain(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f, want, block, at := r.carvedFile(t, "corrupt-cut", payload(4*kib, 17), payload(4*kib, 18))
	r.w.Inject(memory.Rule{Op: "get", Name: remote.Name(block)}, memory.Flip(at[0].Position+at[0].Length/2))
	r.w.Inject(memory.Rule{Op: "get", Name: remote.Name(block), Count: 1}, memory.Cut(at[0].Length+at[1].Length/2))

	if n, err := r.e.Read(t.Context(), r.share.ID, f, 0, make([]byte, len(want))); n != 0 || !errors.Is(err, vfserr.ErrCorrupt) {
		t.Fatalf("Read = %d, %v; want 0 and ErrCorrupt", n, err)
	}
	asked := r.flow.asked()
	if len(asked) != 2 || len(asked[1]) != 1 || asked[1][0].Hash != [32]byte(at[1].Hash) {
		t.Errorf("fetched %v, want a second fetch of the second chunk alone", asked)
	}
	if spans := r.spans.named("engine.fetch"); len(spans) != 2 || spans[1].err != nil {
		t.Errorf("engine.fetch spans %+v, want two, the second ended clean", spans)
	}
}

// A carved chunk before a lost one is fetched: the read answers its bytes
// and lost at the second chunk's start.
func TestACarvedPartBeforeALostOneIsFetched(t *testing.T) {
	r := newRemote(t, rigOpts{})
	f := r.x.Create(t, "then-lost")
	r.exist(t, r.share.ID, f, 0, 8*kib)
	c0 := payload(4*kib, 19)
	r.carve(t, r.share.ID, f, [][]byte{c0}, cref{off: 0, n: 4 * kib})
	block, at := r.carve(t, r.share.ID, f, [][]byte{payload(4*kib, 20)}, cref{off: 4 * kib, n: 4 * kib})
	r.dropChunk(t, at[0].Hash, block)

	dst := fill(8*kib, 0xFF)
	if n, err := r.e.Read(t.Context(), r.share.ID, f, 0, dst); n != 4*kib || !errors.Is(err, vfserr.ErrLost) || !bytes.Equal(dst[:n], c0) {
		t.Fatalf("Read = %d, %v; want the first chunk's 4 KiB, those bytes in dst, and ErrLost", n, err)
	}
}

// A destroyed material reads lost, never corrupt; an unavailable one reads
// unavailable.
func TestMaterialErrorsAtARead(t *testing.T) {
	for _, c := range []struct {
		name string
		lose func(*keystest.Memory, tkeys.MaterialID)
		want error
	}{
		{"destroyed", func(m *keystest.Memory, id tkeys.MaterialID) { m.Destroy(id) }, vfserr.ErrLost},
		{"unavailable", func(m *keystest.Memory, id tkeys.MaterialID) { m.Replace(id, bytes.Repeat([]byte{8}, dataKeyLen)) }, vfserr.ErrUnavailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRemote(t, rigOpts{encrypt: true})
			f, _, _, _ := r.carvedFile(t, "sealed", payload(4*kib, 16))
			id, err := r.keys.Current(t.Context(), r.ns, tkeys.KindDataKey)
			if err != nil {
				t.Fatal(err)
			}
			c.lose(r.keys, id)

			_, err = r.advancing(t, func() (int, error) { return r.e.Read(t.Context(), r.share.ID, f, 0, make([]byte, 4*kib)) })
			if !errors.Is(err, c.want) || errors.Is(err, vfserr.ErrCorrupt) {
				t.Errorf("Read = %v, want %v and never ErrCorrupt", err, c.want)
			}
		})
	}
}

// A carved span in an encoded block, its record at version 2 with the
// encryption's encoding, reads back its plaintext through the fetch: the
// covering lookup's Location carries the record's encodings, and the fetch
// hands them to the codec as the block's census, which the chunk decrypts
// under.
func TestACarvedSpanInAnEncodedBlockReadsItsPlaintext(t *testing.T) {
	r := newRemote(t, rigOpts{encrypt: true})
	f, want, _, _ := r.carvedFile(t, "encoded", payload(4*kib, 17))
	key, err := r.keys.Current(t.Context(), r.ns, tkeys.KindDataKey)
	if err != nil {
		t.Fatal(err)
	}

	var spans []entity.Span
	for sp, err := range r.fs.Store.Content().Covering(t.Context(), r.share.ID, f, 0, int64(len(want))) {
		if err != nil {
			t.Fatalf("Covering: %v", err)
		}
		spans = append(spans, sp)
	}
	wantMat := entity.MaterialRef{Kind: key.Kind, ID: key.ID, Fingerprint: key.Fingerprint}
	if len(spans) != 1 || len(spans[0].Loc.Encodings) != 1 || !slices.Equal(spans[0].Loc.Encodings[0].Material, []entity.MaterialRef{wantMat}) {
		t.Fatalf("Covering = %+v, want one span whose Loc carries one encoding with material %+v", spans, wantMat)
	}
	enc := spans[0].Loc.Encodings[0]

	dst := make([]byte, len(want))
	if n, err := r.e.Read(t.Context(), r.share.ID, f, 0, dst); n != len(want) || err != nil {
		t.Fatalf("Read = %d, %v; want %d", n, err, len(want))
	}
	if !bytes.Equal(dst, want) {
		t.Errorf("the read's bytes differ from the plaintext written")
	}
	wantCensus := remote.Census{{Transform: enc.Transform, Version: enc.Version, Kind: wantMat.Kind, ID: wantMat.ID, Fingerprint: wantMat.Fingerprint}}
	if got := r.flow.given(); len(got) != 1 || !slices.Equal(got[0], wantCensus) {
		t.Errorf("fetch censuses %+v, want one fetch under %+v", got, wantCensus)
	}
}

// The journal is asked before block metadata: a ref committed over the
// extent between the two is read, with no loss, where metadata asked first
// would have found the run uncarved and lost.
func TestACarveBetweenTheJournalAndMetadataIsRead(t *testing.T) {
	var r *remoteRig
	var f entity.FileID
	c := payload(4*kib, 17)
	r = newRemote(t, rigOpts{content: func(inner engine.Content) engine.Content {
		return &hookContent{Content: inner, hook: func() { r.carve(t, r.share.ID, f, [][]byte{c}, cref{n: 4 * kib}) }}
	}})
	f = r.x.Create(t, "between")
	r.exist(t, r.share.ID, f, 0, 4*kib)

	dst := make([]byte, 4*kib)
	if n, err := r.e.Read(t.Context(), r.share.ID, f, 0, dst); n != 4*kib || err != nil || !bytes.Equal(dst, c) {
		t.Errorf("Read = %d, %v; want the chunk committed between the steps", n, err)
	}
}

// A share's cold read held at the store never holds another share's: share
// B's read returns while share A's get is held.
func TestAHeldColdReadDoesNotHoldAnotherShares(t *testing.T) {
	r := newRemote(t, rigOpts{})
	fa, _, blockA, _ := r.carvedFile(t, "a", payload(4*kib, 18))
	b := r.x.BindShare(t, "b", r.ns)
	r.openFlow(t, b)
	cb := payload(4*kib, 19)
	fb := r.shareFile(t, b, cb)

	held, release := r.holdGet(remote.Name(blockA))
	doneA := make(chan error, 1)
	go func() {
		_, err := r.e.Read(t.Context(), r.share.ID, fa, 0, make([]byte, 4*kib))
		doneA <- err
	}()
	within(t, "share A's get did not arrive", held)

	doneB := make(chan error, 1)
	dst := make([]byte, 4*kib)
	go func() {
		_, err := r.e.Read(t.Context(), b, fb, 0, dst)
		doneB <- err
	}()
	if err := within(t, "share B's read did not return while share A's get was held", doneB); err != nil || !bytes.Equal(dst, cb) {
		t.Errorf("share B's read = %v; want its bytes", err)
	}
	close(release)
	if err := within(t, "share A's read did not return once released", doneA); err != nil {
		t.Errorf("share A's read = %v once released", err)
	}
}

// A carved span whose chunk location cannot lie inside its block fails the
// read corrupt with no fetch: a negative position or length, a position and
// length that overflow, and a body past its block's encoded size, each as
// block metadata recorded it.
func TestABadChunkLocationIsCorruptWithNoFetch(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(*metadata.BlockCommit)
	}{
		{"negative position", func(bc *metadata.BlockCommit) { bc.Chunks[0].Position = -1 }},
		{"negative length", func(bc *metadata.BlockCommit) { bc.Chunks[0].Length = -1 }},
		{"overflow", func(bc *metadata.BlockCommit) { bc.Chunks[0].Position, bc.Chunks[0].Length = math.MaxInt64-1, 2 }},
		{"past the block", func(bc *metadata.BlockCommit) { bc.Size = bc.Chunks[0].Position + bc.Chunks[0].Length - 1 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRemote(t, rigOpts{})
			f := r.x.Create(t, "bad")
			r.exist(t, r.share.ID, f, 0, 4*kib)
			r.carveAs(t, r.share.ID, f, [][]byte{payload(4*kib, 20)}, c.edit, cref{n: 4 * kib})

			dst := fill(4*kib, 0xFF)
			if n, err := r.e.Read(t.Context(), r.share.ID, f, 0, dst); n != 0 || !errors.Is(err, vfserr.ErrCorrupt) {
				t.Errorf("Read = %d, %v; want 0 and ErrCorrupt", n, err)
			}
			if got := r.fetches(); got != 0 {
				t.Errorf("fetches = %d, want 0", got)
			}
		})
	}
}
