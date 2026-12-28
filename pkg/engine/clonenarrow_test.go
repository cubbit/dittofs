package engine_test

import (
	"context"
	"errors"
	"iter"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// narrowChunk is the chunk the narrowing rows carve a file's bytes into.
const narrowChunk = 4 * kib

// cloneBound is how long a narrowing row's clone may run before it fails.
const cloneBound = 30 * time.Second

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

// cloneReserving clones x of src onto dst and answers the bytes the clone's
// reservation held at its journal step.
func (r *remoteRig) cloneReserving(t *testing.T, src, dst entity.FileID, x vfserr.Extent) int64 {
	t.Helper()
	return r.cloneAcross(t, src, dst, x, func() {})
}

// cloneAcross clones x of src onto dst, runs between once the clone's
// journal step is staged and before the clone goes on, and answers the bytes
// the clone's reservation held there.
func (r *remoteRig) cloneAcross(t *testing.T, src, dst entity.FileID, x vfserr.Extent, between func()) int64 {
	t.Helper()
	staged, release := r.j.PauseClone()
	t.Cleanup(release)
	ctx, cancel := context.WithTimeout(t.Context(), cloneBound)
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- r.e.Clone(ctx, r.share.ID, src, r.share.ID, dst, x) }()
	within(t, "the clone never reached its journal step", staged)
	reserved := r.j.Stats().ReservedBytes
	between()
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
			reserved := r.cloneReserving(t, src, dst, vfserr.Extent{Len: n})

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

// A ref over a held run whose chunk record is gone leaves the run to the
// journal's copy: the destination reads its bytes, never Lost.
func TestAHeldRunOverAGoneChunkIsCopied(t *testing.T) {
	r := newRemote(t, rigOpts{clones: true})
	p := payload(2*narrowChunk, 7)
	src, v := r.heldFile(t, "src", p)
	block := r.carveHeld(t, src, 0, p, v)
	for _, c := range [][]byte{p[:narrowChunk], p[narrowChunk:]} {
		r.dropChunk(t, entity.ChunkHash(chunkID(c)), block)
	}
	dst := r.create(t, "dst")
	reserved := r.cloneReserving(t, src, dst, vfserr.Extent{Len: int64(len(p))})

	whole := journal.Extent{Len: int64(len(p))}
	if got := r.copiedTo(t, dst); !slices.Equal(got, []journal.Extent{whole}) {
		t.Errorf("copies %v, want the whole held run %v", got, whole)
	}
	if w := r.charges(whole); reserved != w {
		t.Errorf("reserved %d bytes, want %d", reserved, w)
	}
	r.read(t, dst, 0, p)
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

	if reserved := r.cloneReserving(t, src, dst, vfserr.Extent{Len: int64(len(p))}); reserved != 0 {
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
// first adoption batch is safe: the batch reads the ref the commit wrote,
// which carries the same bytes, and the destination reads them.
func TestAnOffloadBetweenSizingAndAdoptionReadsTheSourcesBytes(t *testing.T) {
	r := newRemote(t, rigOpts{clones: true})
	p := payload(2*narrowChunk, 9)
	src, v := r.heldFile(t, "src", p)
	r.carveHeld(t, src, 0, p, v)
	dst := r.create(t, "dst")

	reserved := r.cloneAcross(t, src, dst, vfserr.Extent{Len: int64(len(p))}, func() {
		r.carveHeld(t, src, 0, p, v) // a second offload of the same bytes, in a block of its own
	})
	if reserved != 0 {
		t.Errorf("reserved %d bytes, want none: the refs at sizing covered the run", reserved)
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
	r.cloneReserving(t, src, dst, vfserr.Extent{Len: n})

	want := []coveringCall{{src, 0, window}, {src, window, window}, {src, 2 * window, narrowChunk}}
	if got := calls.of(src); !slices.Equal(got, want) {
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
	r.cloneReserving(t, src, dst, vfserr.Extent{Len: int64(len(p))})

	whole := journal.Extent{Len: int64(len(p))}
	if got := r.copiedTo(t, dst); !slices.Equal(got, []journal.Extent{whole}) {
		t.Errorf("copies %v, want the whole held run %v", got, whole)
	}
	if got := calls.of(src); len(got) != 0 {
		t.Errorf("covering lookups of the source %v, want none", got)
	}
}

// The missing-chunk backstop: a source ref the journal does not hold, whose
// chunk record is gone, is carried into the destination as Lost, never
// zeros, and logged once at Error with the running count.
func TestACloneCarriesARefWithNoChunkAsLost(t *testing.T) {
	r := newRemote(t, rigOpts{clones: true})
	src, want, block, at := r.carvedFile(t, "src", payload(narrowChunk, 12))
	r.dropChunk(t, at[0].Hash, block)
	dst := r.create(t, "dst")
	if reserved := r.cloneReserving(t, src, dst, vfserr.Extent{Len: int64(len(want))}); reserved != 0 {
		t.Errorf("reserved %d bytes, want none: the journal holds nothing of the source", reserved)
	}

	got := within(t, "the read of the destination did not return", r.readAsync(t, dst, 0, make([]byte, len(want))))
	if got.n != 0 || !errors.Is(got.err, vfserr.ErrLost) {
		t.Fatalf("Read = %d, %v; want 0 and ErrLost", got.n, got.err)
	}
	var lines []string
	for l := range strings.Lines(r.logs.String()) {
		if strings.Contains(l, "a clone carried a source ref with no chunk as lost") {
			lines = append(lines, l)
		}
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "level=ERROR") || !strings.Contains(lines[0], "lost=1") || !strings.Contains(lines[0], "file="+dst.String()) {
		t.Errorf("backstop log lines %q, want one at ERROR naming %v with lost=1", lines, dst)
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

	r.cloneReserving(t, src, dst, vfserr.Extent{Len: int64(len(p))})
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

	r.cloneReserving(t, src, f, x)
	release()
	r.settle(t)
	if got, _ := r.fills(); got["done"] != 0 || got["refused"] != engine.HintConsumers {
		t.Errorf("fills %v, want %d refused and none done", got, engine.HintConsumers)
	}
	r.read(t, f, x.DstOff, p)
}
