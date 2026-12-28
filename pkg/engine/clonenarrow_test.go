package engine_test

import (
	"cmp"
	"context"
	"errors"
	"iter"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// narrowChunk is the chunk the narrowing rows carve a file's bytes into.
const narrowChunk = 4 * kib

// heldFile creates file name holding p at 0 through the engine's writes, its
// existence committed, and answers it with the version the journal holds
// it at.
func (r *remoteRig) heldFile(t *testing.T, name string, p []byte) (entity.FileID, entity.JournalVersion) {
	t.Helper()
	f := r.create(t, name)
	return f, r.writeHeld(t, f, 0, p)
}

// writeHeld writes p at off of f through the engine, commits its existence,
// and answers the version the journal holds it at.
func (r *remoteRig) writeHeld(t *testing.T, f entity.FileID, off int64, p []byte) entity.JournalVersion {
	t.Helper()
	r.write(t, f, off, p)
	vs := heldIn(t, r.h, f, off, int64(len(p)))
	if len(vs) == 0 {
		t.Fatalf("the journal holds no write of %v at [%d, %d)", f, off, off+int64(len(p)))
	}
	r.commit(t, f)
	return entity.JournalVersion(vs[len(vs)-1].Bytes())
}

// carveHeld carves [off, off+len(p)) of f, whose bytes are p, into one block
// of narrowChunk chunks, its refs at version v, as an offload of held bytes
// commits them.
func (r *remoteRig) carveHeld(t *testing.T, f entity.FileID, off int64, p []byte, v entity.JournalVersion) entity.BlockName {
	t.Helper()
	var chunks [][]byte
	var refs []cref
	for at := 0; at < len(p); at += narrowChunk {
		c := p[at:min(at+narrowChunk, len(p))]
		refs = append(refs, cref{off: off + int64(at), n: int64(len(c)), c: len(chunks), v: v})
		chunks = append(chunks, c)
	}
	name, _ := r.carve(t, r.share.ID, f, chunks, refs...)
	return name
}

// cloneReserving clones x of src onto dst, runs between, unless nil, once
// the clone's journal step is staged and before the clone goes on, and
// answers the bytes the clone's reservation held there.
func (r *remoteRig) cloneReserving(t *testing.T, src, dst entity.FileID, x vfserr.Extent, between func()) int64 {
	t.Helper()
	staged, release := r.j.PauseClone()
	t.Cleanup(release)
	ctx := bounded(t)
	errc := make(chan error, 1)
	go func() { errc <- r.e.Clone(ctx, r.share.ID, src, r.share.ID, dst, x) }()
	within(t, "the clone never reached its journal step", staged)
	reserved := r.j.Stats().ReservedBytes
	if between != nil {
		between()
	}
	release()
	if err := within(t, "the clone never answered", errc); err != nil {
		t.Fatalf("Clone: %v", err)
	}
	return reserved
}

// copiedTo is the extents of the writes the journal holds for f, a clone's
// copies when f was written by nothing else, in version order.
func (r *remoteRig) copiedTo(t *testing.T, f entity.FileID) []journal.Extent {
	t.Helper()
	var xs []journal.Extent
	for c, err := range r.h.Since(t.Context(), journal.NewFileID(f), journal.Version{}) {
		if err != nil {
			t.Fatal(err)
		}
		if c.Kind == journal.ChangeWrite {
			xs = append(xs, c.Extent)
		}
	}
	return xs
}

// charges is what the journal reserves for copies of xs, one write each.
func (r *remoteRig) charges(xs ...journal.Extent) int64 {
	var n int64
	for _, x := range xs {
		n += r.j.WriteCharge(x.Len)
	}
	return n
}

// A clone adopts each piece of a held source run that a ref at or above the
// run's version covers, its chunk located, and copies only the rest through
// the journal: a source held and offloaded whole copies nothing, one held
// newer than its ref copies exactly that run, a ref over the run whose chunk
// record is gone covers nothing, a ref over half the run leaves the other
// half to copy, and a run straddling a qualifying ref and a stale one copies
// the stale part. The reservation holds exactly the copies' charge, and the
// destination reads the source's bytes over the whole extent, the copied
// parts from the journal.
func TestACloneCopiesOnlyWhatNoQualifyingRefCovers(t *testing.T) {
	const n = 2 * narrowChunk
	half := journal.Extent{Off: narrowChunk, Len: narrowChunk}
	for _, c := range []struct {
		name string
		// lay writes the source, held at 0 to n, and carves what it carves,
		// answering the source's bytes.
		lay  func(t *testing.T, r *remoteRig, src entity.FileID) []byte
		want []journal.Extent // the destination extents copied
	}{
		{"held and offloaded whole", func(t *testing.T, r *remoteRig, src entity.FileID) []byte {
			p := payload(n, 1)
			r.carveHeld(t, src, 0, p, r.writeHeld(t, src, 0, p))
			return p
		}, nil},
		{"held newer than its ref", func(t *testing.T, r *remoteRig, src entity.FileID) []byte {
			p := payload(n, 2)
			r.carveHeld(t, src, 0, p, r.writeHeld(t, src, 0, p))
			newer := payload(narrowChunk, 3)
			r.writeHeld(t, src, 0, newer)
			return slices.Concat(newer, p[narrowChunk:])
		}, []journal.Extent{{Len: narrowChunk}}},
		{"half under a qualifying ref", func(t *testing.T, r *remoteRig, src entity.FileID) []byte {
			p := payload(n, 5)
			r.carveHeld(t, src, 0, p[:narrowChunk], r.writeHeld(t, src, 0, p))
			return p
		}, []journal.Extent{half}},
		{"straddling a qualifying ref and a stale one", func(t *testing.T, r *remoteRig, src entity.FileID) []byte {
			p := payload(n, 6)
			v := r.writeHeld(t, src, 0, p)
			r.carveHeld(t, src, 0, p[:narrowChunk], v)
			r.carveHeld(t, src, narrowChunk, p[narrowChunk:], rigVersion) // below the run's version
			return p
		}, []journal.Extent{half}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRemote(t, rigOpts{clones: true})
			src, dst := r.create(t, "src"), r.create(t, "dst")
			want := c.lay(t, r, src)
			reserved := r.cloneReserving(t, src, dst, vfserr.Extent{Len: n}, nil)

			if got := r.copiedTo(t, dst); !slices.Equal(got, c.want) {
				t.Errorf("copies %v, want %v", got, c.want)
			}
			if w := r.charges(c.want...); reserved != w {
				t.Errorf("reserved %d bytes, want %d for the copies %v", reserved, w, c.want)
			}
			r.read(t, dst, 0, want)
		})
	}
}

// A ref over a held run whose chunk is gone leaves the run to the journal's
// copy: the destination reads its bytes, never Lost.
func TestAHeldRunOverAGoneChunkIsCopied(t *testing.T) {
	for _, g := range gone {
		t.Run(g.name, func(t *testing.T) {
			r := newRemote(t, rigOpts{clones: true})
			p := payload(2*narrowChunk, 7)
			src, v := r.heldFile(t, "src", p)
			block := r.carveHeld(t, src, 0, p, v)
			for at := 0; at < len(p); at += narrowChunk {
				g.lose(t, r, entity.ChunkHash(chunkID(p[at:at+narrowChunk])), block)
			}
			dst := r.create(t, "dst")
			reserved := r.cloneReserving(t, src, dst, vfserr.Extent{Len: int64(len(p))}, nil)

			whole := journal.Extent{Len: int64(len(p))}
			if got := r.copiedTo(t, dst); !slices.Equal(got, []journal.Extent{whole}) {
				t.Errorf("copies %v, want the whole held run %v", got, whole)
			}
			if w := r.charges(whole); reserved != w {
				t.Errorf("reserved %d bytes, want %d", reserved, w)
			}
			r.read(t, dst, 0, p)
			// The adoption still carries the two refs with no chunk, the store's
			// fault, and logs each, though the destination reads its copy there.
			if got := strings.Count(r.logs.String(), lostLine+`" share=`+r.share.ID.String()+" file="+dst.String()); got != 2 {
				t.Errorf("logged %d lines of a ref with no chunk, want 2:\n%s", got, r.logs.String())
			}
		})
	}
}

// A clone never waits on the remote tier: with every get held, a source held
// and offloaded whole clones, nothing fetched, and the destination reads the
// source's bytes from the adopted refs once the remote answers again.
func TestACloneOfAnOffloadedSourceNeverFetches(t *testing.T) {
	r := newRemote(t, rigOpts{clones: true})
	p := payload(2*narrowChunk, 8)
	src, v := r.heldFile(t, "src", p)
	r.carveHeld(t, src, 0, p, v)
	dst := r.create(t, "dst")
	held, release := r.holdGet(remote.Name{})
	fetched := r.fetches()

	if reserved := r.cloneReserving(t, src, dst, vfserr.Extent{Len: int64(len(p))}, nil); reserved != 0 {
		t.Errorf("reserved %d bytes, want none: nothing is copied", reserved)
	}
	select {
	case <-held:
		t.Error("the clone fetched from the remote tier")
	default:
	}
	if got := r.fetches(); got != fetched {
		t.Errorf("fetches %d after the clone, want %d", got, fetched)
	}
	if got := r.copiedTo(t, dst); len(got) != 0 {
		t.Errorf("copies %v, want none", got)
	}
	close(release)
	r.read(t, dst, 0, p)
}

// An offload committing over the source between the clone's sizing and its
// first adoption batch is safe: sizing left the half a ref covered to the
// adoption and copied the other half; the offload's ref over the whole run,
// at the run's version, leaves the first ref in place and adds one over the
// copied half; the batch carves the destination from the refs it reads then,
// and the destination reads the source's bytes.
func TestAnOffloadBetweenSizingAndAdoptionReadsTheSourcesBytes(t *testing.T) {
	r := newRemote(t, rigOpts{clones: true})
	p := payload(2*narrowChunk, 9)
	src, v := r.heldFile(t, "src", p)
	r.carveHeld(t, src, 0, p[:narrowChunk], v)
	dst := r.create(t, "dst")

	reserved := r.cloneReserving(t, src, dst, vfserr.Extent{Len: int64(len(p))}, func() {
		r.carve(t, r.share.ID, src, [][]byte{p}, cref{n: int64(len(p)), v: v}) // one chunk of a block of its own
	})
	half := journal.Extent{Off: narrowChunk, Len: narrowChunk}
	if got := r.copiedTo(t, dst); !slices.Equal(got, []journal.Extent{half}) {
		t.Errorf("copies %v, want the half no ref covered at sizing, %v", got, half)
	}
	if w := r.charges(half); reserved != w {
		t.Errorf("reserved %d bytes, want %d", reserved, w)
	}
	var carved int64
	for sp, err := range r.fs.Store.Content().Covering(t.Context(), r.share.ID, dst, 0, int64(len(p))) {
		if err != nil {
			t.Fatal(err)
		}
		if sp.Class == entity.Carved && sp.Loc.Block != (entity.BlockName{}) {
			carved += sp.Length
		}
	}
	if carved != int64(len(p)) {
		t.Errorf("destination carved %d bytes from located refs, want all %d", carved, len(p))
	}
	r.read(t, dst, 0, p)
}

// coveringCalls is each covering lookup of the engine's content view, the
// file and the extent it asked for, passed through to the store.
type coveringCalls struct {
	engine.Content
	mu    sync.Mutex
	calls []coveringCall
}

type coveringCall struct {
	f   entity.FileID
	off int64
	n   int64
}

func (c *coveringCalls) Covering(ctx context.Context, s entity.ShareID, f entity.FileID, off, n int64) iter.Seq2[entity.Span, error] {
	c.mu.Lock()
	c.calls = append(c.calls, coveringCall{f, off, n})
	c.mu.Unlock()
	return c.Content.Covering(ctx, s, f, off, n)
}

func (c *coveringCalls) of(f entity.FileID) []coveringCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(c.calls), func(k coveringCall) bool { return k.f != f })
}

// A source of several copy windows is narrowed by one covering lookup per
// window, each over its window, never one over the whole source.
func TestACloneLooksUpItsSourceOncePerCopyWindow(t *testing.T) {
	var calls *coveringCalls
	r := newRemote(t, rigOpts{clones: true, content: func(c engine.Content) engine.Content { calls = &coveringCalls{Content: c}; return calls }})
	const window = engine.CopyBuf
	n := int64(2*window + narrowChunk)
	src, _ := r.heldFile(t, "src", payload(int(n), 10))
	dst := r.create(t, "dst")
	before := len(calls.of(src))
	r.cloneReserving(t, src, dst, vfserr.Extent{Len: n}, nil)

	want := []coveringCall{{src, 0, window}, {src, window, window}, {src, 2 * window, narrowChunk}}
	if got := calls.of(src)[before:]; !slices.Equal(got, want) {
		t.Errorf("covering lookups of the source %v, want one per window %v", got, want)
	}
}

// A source share with no flow, offload off, is not narrowed: the clone looks
// nothing up and copies every held run, as before offload.
func TestACloneWithoutAFlowCopiesEveryHeldRun(t *testing.T) {
	var calls *coveringCalls
	r := newRemote(t, rigOpts{clones: true, content: func(c engine.Content) engine.Content { calls = &coveringCalls{Content: c}; return calls }})
	r.e.SetFlowForTest(r.share.ID, nil)
	p := payload(2*narrowChunk, 11)
	src, v := r.heldFile(t, "src", p)
	r.carveHeld(t, src, 0, p, v)
	dst := r.create(t, "dst")
	r.cloneReserving(t, src, dst, vfserr.Extent{Len: int64(len(p))}, nil)

	whole := journal.Extent{Len: int64(len(p))}
	if got := r.copiedTo(t, dst); !slices.Equal(got, []journal.Extent{whole}) {
		t.Errorf("copies %v, want the whole held run %v", got, whole)
	}
	if got := calls.of(src); len(got) != 0 {
		t.Errorf("covering lookups of the source %v, want none", got)
	}
}

// A clone at a source offset, onto another destination offset, over
// several copy windows is narrowed by each window's own lookup, at the
// window's source offsets: a qualifying ref that only the second window
// reaches is left to the adoption, and every other held byte is copied to
// its destination offset.
func TestACloneAtOffsetsAcrossWindowsIsNarrowedPerWindow(t *testing.T) {
	r := newRemote(t, rigOpts{clones: true})
	const (
		window = engine.CopyBuf
		srcOff = 4 * narrowChunk
		dstOff = 9 * narrowChunk
		n      = 2 * window
		refAt  = 2 * window // in the second window, past the first's reach
		refLen = 2 * narrowChunk
	)
	p := payload(n+2*srcOff, 18)
	src, v := r.heldFile(t, "src", p)
	r.carveHeld(t, src, refAt, p[refAt:refAt+refLen], v)
	dst := r.create(t, "dst")
	r.cloneReserving(t, src, dst, vfserr.Extent{SrcOff: srcOff, DstOff: dstOff, Len: n}, nil)

	shift := int64(dstOff - srcOff)
	want := []journal.Extent{
		{Off: srcOff + shift, Len: refAt - srcOff},
		{Off: refAt + refLen + shift, Len: srcOff + n - refAt - refLen},
	}
	if got := merged(r.copiedTo(t, dst)); !slices.Equal(got, want) {
		t.Errorf("copies %v, want every held byte but the ref's, at destination offsets, %v", got, want)
	}
	r.read(t, dst, dstOff, p[srcOff:srcOff+n])
}

// merged is xs, sorted, with touching extents joined.
func merged(xs []journal.Extent) []journal.Extent {
	slices.SortFunc(xs, func(a, b journal.Extent) int { return cmp.Compare(a.Off, b.Off) })
	var out []journal.Extent
	for _, x := range xs {
		if k := len(out) - 1; k >= 0 && out[k].Off+out[k].Len == x.Off {
			out[k].Len += x.Len
			continue
		}
		out = append(out, x)
	}
	return out
}

// A clone from a share with no flow into one with a flow is not narrowed:
// with offload off at the source, every held run is copied, as before
// offload, and the source is never looked up.
func TestACloneFromAShareWithoutAFlowIsNotNarrowed(t *testing.T) {
	var calls *coveringCalls
	r := newRemote(t, rigOpts{clones: true, content: func(c engine.Content) engine.Content { calls = &coveringCalls{Content: c}; return calls }})
	other := r.shareInNamespace(t, "other")
	r.openFlow(t, other)
	p := payload(2*narrowChunk, 19)
	src, v := r.heldFile(t, "src", p)
	r.carveHeld(t, src, 0, p, v)
	r.e.SetFlowForTest(r.share.ID, nil)
	dst := r.createIn(t, other, "dst")
	before := len(calls.of(src))
	if err := r.e.Clone(bounded(t), r.share.ID, src, other, dst, vfserr.Extent{Len: int64(len(p))}); err != nil {
		t.Fatalf("Clone from the share with no flow: %v", err)
	}
	if got := calls.of(src)[before:]; len(got) != 0 {
		t.Errorf("covering lookups of the source %v, want none", got)
	}
	r.readIn(t, other, dst, 0, p)
}

// staleCovering is the engine's content view with each covering lookup of
// file f failing with the store's ErrStale, as for a file gone.
type staleCovering struct {
	engine.Content
	f atomic.Pointer[entity.FileID]
}

func (c *staleCovering) Covering(ctx context.Context, s entity.ShareID, f entity.FileID, off, n int64) iter.Seq2[entity.Span, error] {
	if p := c.f.Load(); p == nil || *p != f {
		return c.Content.Covering(ctx, s, f, off, n)
	}
	return func(yield func(entity.Span, error) bool) { yield(entity.Span{}, entity.ErrStale) }
}

// A source the store answers stale for at the clone's narrowing is answered
// ErrStale, the store's answer, never a journal failure, and copies nothing.
func TestACloneOfASourceTheStoreCallsStaleIsStale(t *testing.T) {
	stale := &staleCovering{}
	r := newRemote(t, rigOpts{clones: true, content: func(c engine.Content) engine.Content { stale.Content = c; return stale }})
	p := payload(narrowChunk, 17)
	src, _ := r.heldFile(t, "src", p)
	dst := r.create(t, "dst")
	stale.f.Store(&src)
	if err := r.e.Clone(bounded(t), r.share.ID, src, r.share.ID, dst, vfserr.Extent{Len: int64(len(p))}); !errors.Is(err, vfserr.ErrStale) {
		t.Fatalf("Clone of a source the store calls stale = %v, want ErrStale", err)
	}
	if got := r.copiedTo(t, dst); len(got) != 0 {
		t.Errorf("copies %v, want none from a clone refused before its journal step", got)
	}
}

// shareInNamespace creates share name in the rig's share's namespace, and
// binds it with no flow, as a share offload has not attached.
func (r *remoteRig) shareInNamespace(t *testing.T, name string) entity.ShareID {
	t.Helper()
	one, _, err := r.fs.Store.ShareIndex().Share(t.Context(), r.share.ID)
	if err != nil {
		t.Fatal(err)
	}
	sh := entity.Share{ID: entity.NewShareID(), Name: name, Path: "/" + name, Root: entity.NewFileID(), Namespaces: one.Namespaces}
	if _, err := r.fs.Store.ControlPlane().PutShare(t.Context(), sh, 0); err != nil {
		t.Fatalf("create share %s: %v", name, err)
	}
	s := enginetest.ShareOf(t, r.fs.Store, sh.ID, 1<<30)
	s.Namespace = r.share.Namespace
	if err := r.e.Bind(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	return sh.ID
}

// A clone into a share with no flow is not narrowed, though its source's
// share has one: the destination could not read an adopted ref, so the held
// run is copied and the destination reads the source's bytes.
func TestACloneIntoAShareWithoutAFlowIsNotNarrowed(t *testing.T) {
	var calls *coveringCalls
	r := newRemote(t, rigOpts{clones: true, content: func(c engine.Content) engine.Content { calls = &coveringCalls{Content: c}; return calls }})
	other := r.shareInNamespace(t, "other")
	p := payload(2*narrowChunk, 16)
	src, v := r.heldFile(t, "src", p)
	r.carveHeld(t, src, 0, p, v)
	dst := r.createIn(t, other, "dst")
	before := len(calls.of(src))
	if err := r.e.Clone(bounded(t), r.share.ID, src, other, dst, vfserr.Extent{Len: int64(len(p))}); err != nil {
		t.Fatalf("Clone into the other share: %v", err)
	}
	if got := calls.of(src)[before:]; len(got) != 0 {
		t.Errorf("covering lookups of the source %v, want none", got)
	}
	r.readIn(t, other, dst, 0, p)
}

// lostLine is the store's log line for a source ref a clone carries with no
// chunk.
const lostLine = "a clone carried a source ref with no chunk as lost"

// gone is how a carved row loses its chunk: the record gone with its block's,
// as a block pruned under a wrong count leaves them, or only the block's
// record gone, its chunk record still naming it.
var gone = []struct {
	name string
	lose func(t *testing.T, r *remoteRig, h entity.ChunkHash, block entity.BlockName)
}{
	{"record gone", func(t *testing.T, r *remoteRig, h entity.ChunkHash, block entity.BlockName) { r.dropChunk(t, h, block) }},
	{"block record gone", func(t *testing.T, r *remoteRig, _ entity.ChunkHash, block entity.BlockName) {
		r.dropBlockRecord(t, block)
	}},
}

// dropBlockRecord deletes block name's record, its chunk records left naming
// it.
func (r *remoteRig) dropBlockRecord(t *testing.T, name entity.BlockName) {
	t.Helper()
	blk := keys.ID(keys.ID([]byte{keys.KindB}, r.ns[:]), name[:])
	if err := r.db.Update(t.Context(), func(tx kv.Txn) error { return tx.Delete(blk) }); err != nil {
		t.Fatalf("drop block %v's record: %v", name, err)
	}
}

// The missing-chunk backstop: a source ref the journal does not hold, whose
// chunk is gone, is carried into the destination as Lost, never zeros, and
// logged once at Error with the running count.
func TestACloneCarriesARefWithNoChunkAsLost(t *testing.T) {
	for _, g := range gone {
		t.Run(g.name, func(t *testing.T) {
			r := newRemote(t, rigOpts{clones: true})
			src, want, block, at := r.carvedFile(t, "src", payload(narrowChunk, 12))
			g.lose(t, r, at[0].Hash, block)
			dst := r.create(t, "dst")
			if reserved := r.cloneReserving(t, src, dst, vfserr.Extent{Len: int64(len(want))}, nil); reserved != 0 {
				t.Errorf("reserved %d bytes, want none: the journal holds nothing of the source", reserved)
			}

			got := within(t, "the read of the destination did not return", r.readAsync(t, dst, 0, make([]byte, len(want))))
			if got.n != 0 || !errors.Is(got.err, vfserr.ErrLost) {
				t.Fatalf("Read = %d, %v; want 0 and ErrLost", got.n, got.err)
			}
			var lines []string
			for l := range strings.Lines(r.logs.String()) {
				if strings.Contains(l, lostLine) {
					lines = append(lines, l)
				}
			}
			if len(lines) != 1 || !strings.Contains(lines[0], "level=ERROR") || !strings.HasSuffix(lines[0], " lost=1\n") || !strings.Contains(lines[0], "file="+dst.String()) {
				t.Errorf("backstop log lines %q, want one at ERROR naming %v with lost=1", lines, dst)
			}
		})
	}
}

// A demand read's fill of the destination, held between its fetch and the
// journal across the clone's journal step and released after, installs
// nothing: it counts refused and the destination reads the source's bytes.
func TestADemandFillAcrossACloneInstallsNothing(t *testing.T) {
	r := newRemote(t, rigOpts{fills: true, clones: true})
	dst, old, _, _ := r.carvedFile(t, "dst", payload(narrowChunk, 13))
	p := payload(narrowChunk, 14)
	src, _ := r.heldFile(t, "src", p)
	arrived, release := r.fillFaults[0].Hold()
	t.Cleanup(release)
	r.read(t, dst, 0, old)
	within(t, "the fill never reached the journal's hold", arrived)

	r.cloneReserving(t, src, dst, vfserr.Extent{Len: int64(len(p))}, nil)
	release()
	r.waitFills(t, 0, 1)
	r.read(t, dst, 0, p)
}

// A speculative fill of the destination, its hint held between its covering
// lookup and its fill across the clone's journal step, installs nothing: it
// counts refused and the destination reads the source's bytes.
func TestASpeculativeFillAcrossACloneInstallsNothing(t *testing.T) {
	r := newAhead(t, 8*aheadChunks, rigOpts{clones: true})
	f, _, release := r.holdConsumers(t, "ahead")
	// The first carved block, which a held consumer fills.
	x := vfserr.Extent{DstOff: 2 * engine.ReadaheadBlock, Len: engine.ReadaheadBlock}
	p := payload(int(x.Len), 15)
	src, _ := r.heldFile(t, "src", p)

	r.cloneReserving(t, src, f, x, nil)
	release()
	r.settle(t)
	if got, _ := r.fills(); got["done"] != 0 || got["refused"] != engine.HintConsumers {
		t.Errorf("fills %v, want %d refused and none done", got, engine.HintConsumers)
	}
	r.read(t, f, x.DstOff, p)
}
