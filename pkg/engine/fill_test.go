package engine_test

import (
	"bytes"
	"context"
	"errors"
	"iter"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
)

// fillChunk is the chunk the fill rows carve whose bound they count in: a
// quarter of the share's 4 MiB of fills in flight.
const fillChunk = 1 << 20

// fills is engine_fills_total by result, and its declines by reason.
func (r *remoteRig) fills() (byResult, declined map[string]int64) {
	st := r.e.Stats()
	return st.Fills, st.FillDeclines
}

// waitFills waits until the engine has counted done fills and refused ones,
// and names the counts it last saw when it gives up.
func (r *remoteRig) waitFills(t *testing.T, done, refused int64) {
	t.Helper()
	var got, declined map[string]int64
	for deadline := time.Now().Add(bound); ; time.Sleep(time.Millisecond) { // a polling loop's pause: the counts are the condition
		if got, declined = r.fills(); got["done"] == done && got["refused"] == refused {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("after %v: fills %v, declines %v; want %d done and %d refused", bound, got, declined, done, refused)
		}
	}
}

// read reads [off, off+n) of f of the rig's share and fails the test unless it
// answers want whole.
func (r *remoteRig) read(t *testing.T, f entity.FileID, off int64, want []byte) {
	t.Helper()
	dst := make([]byte, len(want))
	if n, err := r.e.Read(t.Context(), r.share.ID, f, off, dst); n != len(want) || err != nil || !bytes.Equal(dst, want) {
		t.Fatalf("Read [%d, %d) = %d, %v, bytes equal %t; want its %d bytes", off, off+int64(len(want)), n, err, bytes.Equal(dst, want), len(want))
	}
}

// A fill that fails is answered to no one: the cold read returns the fetched
// bytes and no error, and the fill counts refused.
func TestAFailedFillLeavesTheReadWhole(t *testing.T) {
	r := newRemote(t, rigOpts{fills: true})
	f, want, _, _ := r.carvedFile(t, "failed", payload(4*kib, 40))
	fired := r.fillFaults[0].FailNext(errors.New("an injected fill failure"))

	r.read(t, f, 0, want)
	within(t, "the fill was never tried", fired)
	r.waitFills(t, 0, 1)
}

// A write landing between a read's fetch and its fill survives: the fill,
// held before it reaches the journal while the extent is written, counts
// refused once released, and the next read answers the write. The read itself
// answered the fetched bytes while its fill was held, never waiting on it nor
// reading them back from the journal.
func TestAWriteBetweenAFetchAndItsFillSurvives(t *testing.T) {
	r := newRemote(t, rigOpts{fills: true})
	f, want, _, _ := r.carvedFile(t, "raced", payload(4*kib, 41))
	arrived, release := r.fillFaults[0].Hold()
	t.Cleanup(release)

	r.read(t, f, 0, want)
	within(t, "the fill never reached the journal's hold", arrived)
	wrote := fill(4*kib, 'w')
	r.write(t, f, 0, wrote)
	release()
	r.waitFills(t, 0, 1)
	r.read(t, f, 0, wrote)
}

// A done fill makes the next read of its extent local, and the journal holds
// each filled span at its own ref's Newest with the chunk's bytes: an extent
// of two refs written at different versions fills as two spans.
func TestADoneFillMakesTheNextReadLocal(t *testing.T) {
	r := newRemote(t, rigOpts{fills: true})
	f := r.x.Create(t, "local")
	c0, c1 := payload(4*kib, 42), payload(4*kib, 43)
	v0, v1 := entity.VersionOf(2), entity.VersionOf(3)
	r.exist(t, r.share.ID, f, 0, 8*kib)
	r.carve(t, r.share.ID, f, [][]byte{c0, c1}, cref{n: 4 * kib, c: 0, v: v0}, cref{off: 4 * kib, n: 4 * kib, c: 1, v: v1})
	want := slices.Concat(c0, c1)

	r.read(t, f, 0, want)
	r.waitFills(t, 2, 0)
	fetched := r.fetches()
	r.read(t, f, 0, want)
	if got := r.fetches(); got != fetched {
		t.Errorf("fetches after a read of the filled extent = %d, want %d unchanged", got, fetched)
	}

	got := make([]byte, 8*kib)
	_, missing, held, _, err := r.h.ReadAt(t.Context(), journal.NewFileID(f), 0, got)
	wantHeld := []journal.Held{
		{Extent: journal.Extent{Off: 0, Len: 4 * kib}, Version: journal.VersionFromBytes(v0)},
		{Extent: journal.Extent{Off: 4 * kib, Len: 4 * kib}, Version: journal.VersionFromBytes(v1)},
	}
	if err != nil || len(missing) != 0 || !slices.Equal(held, wantHeld) || !bytes.Equal(got, want) {
		t.Errorf("the journal's ReadAt of the filled extent = held %+v, missing %v, %v, bytes equal %t; want held %+v, the chunks' bytes", held, missing, err, bytes.Equal(got, want), wantHeld)
	}
}

// Each share holds at most 4 MiB of fills in flight: an 8 MiB cold read of
// 1 MiB chunks, its fills held, fills the four spans that reach the bound
// first and declines the other four under the bound reason, never waiting
// for room.
func TestFillsPastTheShareBoundAreDeclined(t *testing.T) {
	r := newRemote(t, rigOpts{fills: true, maxChunk: fillChunk})
	var chunks [][]byte
	for i := range 8 {
		chunks = append(chunks, payload(fillChunk, byte(50+i)))
	}
	f, want, _, _ := r.carvedFile(t, "bound", chunks...)
	arrived, release := r.fillFaults[0].Hold()
	t.Cleanup(release)

	r.read(t, f, 0, want)
	for range 4 {
		within(t, "a fill within the bound never reached the journal's hold", arrived)
	}
	release()
	r.waitFills(t, 4, 0)
	if byResult, declined := r.fills(); byResult["declined"] != 4 || declined["bound"] != 4 {
		t.Errorf("fills %v, declines %v; want four declined, each under the bound reason", byResult, declined)
	}
}

// A span larger than the bound fills alone: one 16 MiB chunk, as a carver Max
// of 16 MiB cuts, is filled with nothing declined.
func TestAChunkLargerThanTheBoundFillsAlone(t *testing.T) {
	const big = 16 << 20
	r := newRemote(t, rigOpts{fills: true, maxChunk: big})
	f, want, _, _ := r.carvedFile(t, "big", payload(big, 60))

	r.read(t, f, 0, want)
	r.waitFills(t, 1, 0)
	if _, declined := r.fills(); declined["bound"] != 0 {
		t.Errorf("declines %v, want none under the bound reason", declined)
	}
}

// afterCovering runs hook once, the first time a covering lookup has yielded
// its whole answer, before the reader goes on: after the lookup, as the
// asOf row holds the read, where hookContent runs before it.
type afterCovering struct {
	engine.Content
	once sync.Once
	hook func()
}

func (c *afterCovering) Covering(ctx context.Context, s entity.ShareID, f entity.FileID, off, n int64) iter.Seq2[entity.Span, error] {
	return func(yield func(entity.Span, error) bool) {
		for sp, err := range c.Content.Covering(ctx, s, f, off, n) {
			if !yield(sp, err) {
				return
			}
		}
		c.once.Do(c.hook)
	}
}

// A fill is refused when its file changed after the journal's answer that
// came before the covering lookup, though the change lands after the lookup
// and outside the read's extent: the fill names the asOf of the journal step,
// never one read after the lookup.
func TestAFillNamesTheAsOfBeforeTheLookup(t *testing.T) {
	var r *remoteRig
	var f entity.FileID
	r = newRemote(t, rigOpts{fills: true, content: func(inner engine.Content) engine.Content {
		return &afterCovering{Content: inner, hook: func() { r.write(t, f, 64*kib, []byte("after")) }}
	}})
	var want []byte
	f, want, _, _ = r.carvedFile(t, "asof", payload(4*kib, 61))

	r.read(t, f, 0, want)
	r.waitFills(t, 0, 1)
}

// One share's fills hold only its own bound: share A's read, its fills held
// and its bound full, declines a fifth span under the bound reason, while
// share B's read fills.
func TestAShareBoundHoldsOnlyItsOwnFills(t *testing.T) {
	r := newRemote(t, rigOpts{fills: true, maxChunk: fillChunk})
	var chunks [][]byte
	for i := range 5 {
		chunks = append(chunks, payload(fillChunk, byte(70+i)))
	}
	fa, want, _, _ := r.carvedFile(t, "a", chunks...)
	b := r.x.BindShare(t, "b", r.ns)
	r.openFlow(t, b)
	wantB := payload(4*kib, 79)
	fb := r.shareFile(t, b, wantB)
	arrived, release := r.fillFaults[0].Hold()
	t.Cleanup(release)

	r.read(t, fa, 0, want)
	for range 4 {
		within(t, "a fill of share A never reached the journal's hold", arrived)
	}
	dst := make([]byte, len(wantB))
	if n, err := r.e.Read(t.Context(), b, fb, 0, dst); n != len(wantB) || err != nil || !bytes.Equal(dst, wantB) {
		t.Fatalf("share B's Read = %d, %v; want its bytes", n, err)
	}
	r.waitFills(t, 1, 0)
	if _, declined := r.fills(); declined["bound"] != 1 {
		t.Errorf("declines %v, want share A's fifth span alone under the bound reason", declined)
	}
	release()
	r.waitFills(t, 5, 0)
}

// joiningWork closes the channel it answers the first time Unbind has to
// wait for the work in its share.
func joiningWork(e *engine.Engine) <-chan struct{} {
	joining := make(chan struct{})
	var once sync.Once
	e.OnJoining(func(what string) {
		if what == "work in flight" {
			once.Do(func() { close(joining) })
		}
	})
	return joining
}

// A share unbound while one of its fills is held returns only once the fill
// has, and the fill reached the share's journal handle while it served: it is
// counted done by the time Unbind returns.
func TestUnbindWaitsForAHeldFill(t *testing.T) {
	r := newRemote(t, rigOpts{fills: true})
	f, want, _, _ := r.carvedFile(t, "unbind", payload(4*kib, 80))
	arrived, release := r.fillFaults[0].Hold()
	t.Cleanup(release)
	r.read(t, f, 0, want)
	within(t, "the fill never reached the journal's hold", arrived)

	joining := joiningWork(r.e)
	unbound := make(chan error, 1)
	go func() { unbound <- r.e.Unbind(context.Background(), r.share.ID, false) }()
	within(t, "Unbind never waited for the work in its share", joining)
	select {
	case err := <-unbound:
		t.Fatalf("Unbind returned %v while the share's fill was held", err)
	default:
	}
	release()
	if err := within(t, "Unbind did not return once the fill was released", unbound); err != nil {
		t.Errorf("Unbind = %v", err)
	}
	if got, _ := r.fills(); got["done"] != 1 || got["refused"] != 0 {
		t.Errorf("fills once Unbind returned = %v, want the one fill done", got)
	}
}

// A read whose share is unbound while its fetch is held hands nothing to the
// journal once its share's gate is shut: Unbind waits for the read, and the
// read's span is neither filled nor counted, so no Fill reaches the handle of
// a share that is going, by the time Close has joined every fill.
func TestAShareUnbindingDeclinesItsReadsFills(t *testing.T) {
	r := newRemote(t, rigOpts{fills: true})
	f, want, block, _ := r.carvedFile(t, "going", payload(4*kib, 85))
	held, releaseGet := r.holdGet(remote.Name(block))
	read := make(chan error, 1)
	dst := make([]byte, len(want))
	go func() {
		_, err := r.e.Read(t.Context(), r.share.ID, f, 0, dst)
		read <- err
	}()
	within(t, "the read's get never reached the store", held)

	joining := joiningWork(r.e)
	unbound := make(chan error, 1)
	go func() { unbound <- r.e.Unbind(context.Background(), r.share.ID, false) }()
	within(t, "Unbind never waited for the read", joining)
	close(releaseGet)
	if err := within(t, "the read did not return once its get was released", read); err != nil || !bytes.Equal(dst, want) {
		t.Errorf("Read = %v, bytes equal %t; want the chunk's bytes", err, bytes.Equal(dst, want))
	}
	if err := within(t, "Unbind did not return once the read had", unbound); err != nil {
		t.Errorf("Unbind = %v", err)
	}
	if err := r.e.Close(context.Background()); err != nil { // joins every fill handed off, so none is still on its way
		t.Fatalf("Close = %v", err)
	}
	if st := r.e.Stats(); st.Fills != nil {
		t.Errorf("fills %v, declines %v; want none: a share that is going fills nothing", st.Fills, st.FillDeclines)
	}
}

// Close waits for a fill in flight before it closes the journal under it.
func TestCloseWaitsForAHeldFill(t *testing.T) {
	r := newRemote(t, rigOpts{fills: true})
	f, want, _, _ := r.carvedFile(t, "close", payload(4*kib, 81))
	arrived, release := r.fillFaults[0].Hold()
	t.Cleanup(release)
	r.read(t, f, 0, want)
	within(t, "the fill never reached the journal's hold", arrived)

	joining := make(chan string, 1)
	r.e.OnJoining(func(what string) {
		if what == "a fill" {
			joining <- what
		}
	})
	closed := make(chan error, 1)
	go func() { closed <- r.e.Close(context.Background()) }()
	within(t, "Close never waited for the fill", joining)
	release()
	if err := within(t, "Close did not return once the fill was released", closed); err != nil {
		t.Errorf("Close = %v", err)
	}
	r.waitFills(t, 1, 0)
}

// Below the low-water mark a demanded extent is declined under the low_water
// reason, and in a sequential scan past the window's cap under the scan
// reason; neither reaches the journal.
func TestADeclinedFillCountsItsReason(t *testing.T) {
	t.Run("low water", func(t *testing.T) {
		r := newRemote(t, rigOpts{fills: true})
		f, want, _, _ := r.carvedFile(t, "low", payload(4*kib, 82))
		const seg, segs = 4 * kib, 10
		r.j.SegmentCap(seg, segs*seg)
		other := r.x.Create(t, "full")
		for i := range segs { // every segment the journal may allocate, so none of it is free
			r.write(t, other, int64(i)*seg, fill(seg, 'f'))
		}

		r.read(t, f, 0, want)
		if byResult, declined := r.fills(); byResult["declined"] != 1 || declined["low_water"] != 1 || byResult["done"]+byResult["refused"] != 0 {
			t.Errorf("fills %v, declines %v; want the one span declined under the low_water reason", byResult, declined)
		}
	})
	t.Run("scan", func(t *testing.T) {
		r := newRemote(t, rigOpts{fills: true})
		s := r.share
		s.Settings.ReadaheadBytes = 4 * kib
		if err := r.e.Bind(t.Context(), s); err != nil {
			t.Fatal(err)
		}
		r.e.SetFlowForTest(s.ID, r.flow)
		f, want, _, _ := r.carvedFile(t, "scan", payload(4*kib, 83), payload(4*kib, 84))

		r.read(t, f, 0, want[:4*kib])
		r.waitFills(t, 1, 0)
		r.read(t, f, 4*kib, want[4*kib:]) // continues the first: a scan of 8 KiB, past the 4 KiB window
		if byResult, declined := r.fills(); byResult["declined"] != 1 || declined["scan"] != 1 {
			t.Errorf("fills %v, declines %v; want the second read's span declined under the scan reason", byResult, declined)
		}
	})
}
