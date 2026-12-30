package pool_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
)

// linkCall is the Link's wait before a get's first byte in the detach tests:
// long enough for a second call to join the get before its first chunk.
const linkCall = time.Millisecond

// heldPast is how long a holder holds a chunk before the tests read it
// detached: the detach bound, and two of the watchdog's one-second steps.
const heldPast = pool.DetachBound + 2*pool.FloorSlot

// stalledFetch ranges seq on its own goroutine, holding chunk 0 in its loop
// body: it sends that chunk's Bytes, the slice itself rather than a copy, on
// held, and returns from the body only once goOn is called, which t's cleanup
// also does, so a test that fails first leaves no goroutine blocked in its
// bubble. done gets what the loop yielded once it ends, each chunk's bytes
// copied.
func stalledFetch(t *testing.T, seq iter.Seq2[remote.Chunk, error]) (held <-chan []byte, goOn func(), done <-chan result) {
	h, g, d := make(chan []byte, 1), make(chan struct{}), make(chan result, 1)
	goOn = sync.OnceFunc(func() { close(g) })
	t.Cleanup(goOn)
	go func() {
		var res result
		for c, err := range seq {
			if err != nil {
				res.errs = append(res.errs, err)
				continue
			}
			res.cs = append(res.cs, remote.Chunk{Hash: c.Hash, Bytes: slices.Clone(c.Bytes)})
			if len(res.cs) == 1 {
				h <- c.Bytes
				<-g
			}
		}
		d <- res
	}()
	return h, goOn, d
}

// detachedOnce reports whether res is chunk 0 alone and one error wrapping
// remote.ErrTransient that names the store and why: what a caller detached
// holding chunk 0 is yielded.
func detachedOnce(res result, cs []remote.Chunk) bool {
	return sameChunks(res.cs, cs[:1]) && len(res.errs) == 1 && errors.Is(res.errs[0], remote.ErrTransient) && strings.Contains(res.errs[0].Error(), behindText)
}

// behindText is what a detached caller's error says of its store and why.
const behindText = `store "a": detached: it fell behind the fetch it joined`

// ready returns what ch holds, failing t at once if it holds nothing yet.
func ready(t *testing.T, ch <-chan result, what string) result {
	t.Helper()
	select {
	case res := <-ch:
		return res
	default:
		t.Fatalf("%s has not returned", what)
	}
	return result{}
}

// Of two callers of one fetch, the one that holds chunk 0 for the detach
// bound while the other waits is detached: the other is yielded every chunk,
// the detached caller's bytes stay chunk 0's while the fetch decodes on, and
// its stream ends with one error wrapping remote.ErrTransient once it
// iterates, its detached buffer then released (a buffer reused under the
// detached caller changes its bytes; a detach that fails the transfer fails
// the reader; no detach at all leaves the reader waiting).
func TestACallerHoldingTheOthersBackIsDetachedAtTheBound(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		e.faults(t).Link(linkCall, 0)
		reader := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		held, goOn, stalled := stalledFetch(t, e.f.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		b := <-held

		time.Sleep(pool.DetachBound - pool.FloorSlot)
		synctest.Wait()
		if ss := e.storeStats(t); ss.Detached.Behind != 0 {
			t.Fatalf("Detached.Behind = %d before the detach bound, want 0", ss.Detached.Behind)
		}
		time.Sleep(heldPast - pool.DetachBound + pool.FloorSlot)
		synctest.Wait()
		if res := ready(t, reader, "the reader, past the detach bound"); len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("the reader yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
		}
		if ss, d := e.storeStats(t), e.s.Stats().Fetch.DetachedBuffers; ss.Detached.Behind != 1 || d != 1 {
			t.Errorf("Detached.Behind = %d and DetachedBuffers = %d with the detached caller holding chunk 0, want 1 and 1", ss.Detached.Behind, d)
		}
		if !bytes.Equal(b, cs[0].Bytes) {
			t.Errorf("the detached caller's chunk 0 hashes to %x once the fetch decoded on, want chunk 0's, %x", sha256.Sum256(b), cs[0].Hash)
		}

		goOn()
		if res := <-stalled; !detachedOnce(res, cs) {
			t.Errorf("the detached caller yielded %x and %v, want chunk 0 and one error wrapping remote.ErrTransient", hashes(res.cs), res.errs)
		}
		if d := e.s.Stats().Fetch.DetachedBuffers; d != 0 {
			t.Errorf("DetachedBuffers = %d once the detached caller iterated, want 0", d)
		}
		if got := gets(e.mem); len(got) != 1 {
			t.Errorf("%d gets reached the store, want 1", len(got))
		}
		noWaiters(t, e.s)
	})
}

// A lone caller holding a chunk for a minute is never detached, nor are two
// callers that both hold it: nobody waits behind them (a detach bound applied
// to every holder ends both streams with an error).
func TestCallersHoldingNobodyBackAreNeverDetached(t *testing.T) {
	for _, n := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d callers", n), func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				e := newFetchEnv(t, 1)
				name, cs, _ := e.putBlock(t, 1)
				e.faults(t).Link(linkCall, 0)
				var helds []<-chan []byte
				var goOns []func()
				var dones []<-chan result
				for range n {
					held, goOn, done := stalledFetch(t, e.f.Fetch(t.Context(), name, nil, nil))
					synctest.Wait()
					helds, goOns, dones = append(helds, held), append(goOns, goOn), append(dones, done)
				}
				for _, h := range helds {
					<-h
				}
				time.Sleep(time.Minute)
				synctest.Wait()
				if ss := e.storeStats(t); ss.Detached.Behind != 0 {
					t.Errorf("Detached.Behind = %d after a minute held, want 0", ss.Detached.Behind)
				}
				for _, g := range goOns {
					g()
				}
				for i, d := range dones {
					if res := <-d; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
						t.Errorf("caller %d yielded %x and %v, want every chunk and no error", i, hashes(res.cs), res.errs)
					}
				}
				noWaiters(t, e.s)
			})
		})
	}
}

// A loop body holding chunk 0 that fetches chunk 3 of the same block joins
// the fetch it holds back (RFC 3 §1.3): at the detach bound the outer caller
// is detached, the inner call is yielded chunk 3, the outer stream then ends
// with an error wrapping remote.ErrTransient, and one get is made (a fetch
// that never detaches its starter waits on itself).
func TestANestedFetchOfTheSameBlockDetachesTheOuterCaller(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, ranges := e.putBlock(t, 1)
		last := chunksPerBlock - 1
		var inner result
		outer := make(chan result, 1)
		go func() {
			var res result
			for c, err := range e.f.Fetch(t.Context(), name, ranges, nil) {
				if err != nil {
					res.errs = append(res.errs, err)
					continue
				}
				res.cs = append(res.cs, remote.Chunk{Hash: c.Hash, Bytes: slices.Clone(c.Bytes)})
				if len(res.cs) == 1 {
					inner.cs, inner.errs = drain(e.f.Fetch(t.Context(), name, ranges[last:], nil))
				}
			}
			outer <- res
		}()
		select {
		case res := <-outer:
			if !detachedOnce(res, cs) {
				t.Errorf("the outer caller yielded %x and %v, want chunk 0 and one error wrapping remote.ErrTransient", hashes(res.cs), res.errs)
			}
		case <-time.After(joinBackstop):
			t.Fatalf("the outer caller has not returned within %v, want it detached at the detach bound", joinBackstop)
		}
		if len(inner.errs) != 0 || !sameChunks(inner.cs, cs[last:]) {
			t.Errorf("the inner call yielded %x and %v, want chunk %d and no error", hashes(inner.cs), inner.errs, last)
		}
		if ss := e.storeStats(t); ss.Detached.Behind != 1 {
			t.Errorf("Detached.Behind = %d, want 1, the outer caller", ss.Detached.Behind)
		}
		if got := gets(e.mem); len(got) != 1 {
			t.Errorf("%d gets reached the store, want 1", len(got))
		}
		noWaiters(t, e.s)
	})
}

// A Prefetch caller holding a chunk a demand caller has moved past is
// detached at once, counted behind and preempted: the demand is yielded every
// chunk with no time passing, and the guess's bytes stay chunk 0's (a guess
// detached only at the detach bound holds the reader for it).
func TestAGuessHoldingADemandBackIsDetachedAtOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		e.faults(t).Link(linkCall, 0)
		held, goOn, guess := stalledFetch(t, e.f.Prefetch(t.Context(), name, nil, nil))
		synctest.Wait()
		demand := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		b := <-held
		synctest.Wait()
		if res := ready(t, demand, "the demand, with no time passed since chunk 0"); len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("the demand yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
		}
		if ss := e.storeStats(t); ss.Detached.Behind != 1 || ss.SpeculationPreempted != 1 {
			t.Errorf("Detached.Behind = %d and SpeculationPreempted = %d, want 1 and 1", ss.Detached.Behind, ss.SpeculationPreempted)
		}
		if !bytes.Equal(b, cs[0].Bytes) {
			t.Errorf("the guess's chunk 0 hashes to %x once the fetch decoded on, want chunk 0's, %x", sha256.Sum256(b), cs[0].Hash)
		}
		goOn()
		if res := <-guess; !detachedOnce(res, cs) {
			t.Errorf("the guess yielded %x and %v, want chunk 0 and one error wrapping remote.ErrTransient", hashes(res.cs), res.errs)
		}
		noWaiters(t, e.s)
	})
}

// detachedPair starts a stalled caller of block name on ctx and a reader of
// it beside it, both through flow f's Fetch, the stalled one joining.
type detachedPair struct {
	held            <-chan []byte
	goOn            func()
	cancel          context.CancelFunc
	stalled, reader <-chan result
}

func startPair(t *testing.T, fetch func(context.Context, remote.Name, []remote.ChunkRange, remote.Census) iter.Seq2[remote.Chunk, error], name remote.Name) detachedPair {
	t.Helper()
	var p detachedPair
	p.reader = fetchAsync(fetch(t.Context(), name, nil, nil))
	synctest.Wait()
	ctx, cancel := context.WithCancel(t.Context())
	p.cancel = cancel
	p.held, p.goOn, p.stalled = stalledFetch(t, fetch(ctx, name, nil, nil))
	synctest.Wait()
	<-p.held
	return p
}

// With a fetch pool of 2 and two detached buffers held, a third detach waits
// until one is released, by the caller's iteration or by its ctx ending, and
// DetachedBuffers never passes 2 (detached buffers counted per caller rather
// than capped reach 3).
func TestDetachedBuffersNeverPassTheFetchPool(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const workers = 2
		e := newFetchEnv(t, workers)
		var names [4]remote.Name
		var cs [4][]remote.Chunk
		for i := range names {
			names[i], cs[i], _ = e.putBlock(t, i)
		}
		e.faults(t).Link(linkCall, 0)
		bufsAre := func(when string, want int) {
			t.Helper()
			if d := e.s.Stats().Fetch.DetachedBuffers; d != want {
				t.Fatalf("DetachedBuffers = %d %s, want %d", d, when, want)
			}
		}
		var pairs []detachedPair
		for i := range workers {
			pairs = append(pairs, startPair(t, e.f.Fetch, names[i]))
		}
		time.Sleep(heldPast)
		synctest.Wait()
		bufsAre("with two callers detached", workers)

		// A third detach waits at the cap, its reader with it, until an
		// iteration releases a buffer.
		third := startPair(t, e.f.Fetch, names[2])
		time.Sleep(heldPast)
		synctest.Wait()
		bufsAre("with a third detach waiting", workers)
		select {
		case <-third.reader:
			t.Fatal("the third reader returned with the cap reached, want it waiting for a released buffer")
		default:
		}
		pairs[0].goOn()
		synctest.Wait()
		if res := ready(t, third.reader, "the third reader, a buffer released by an iteration"); len(res.errs) != 0 || !sameChunks(res.cs, cs[2]) {
			t.Errorf("the third reader yielded %x and %v, want every chunk", hashes(res.cs), res.errs)
		}
		bufsAre("with the first buffer released and the third taken", workers)

		// A fourth waits likewise until a ctx ends under a detached caller.
		fourth := startPair(t, e.f.Fetch, names[3])
		time.Sleep(heldPast)
		synctest.Wait()
		bufsAre("with a fourth detach waiting", workers)
		pairs[1].cancel()
		synctest.Wait()
		if res := ready(t, fourth.reader, "the fourth reader, a buffer released by a ctx ending"); len(res.errs) != 0 || !sameChunks(res.cs, cs[3]) {
			t.Errorf("the fourth reader yielded %x and %v, want every chunk", hashes(res.cs), res.errs)
		}
		bufsAre("with the second buffer released and the fourth taken", workers)

		all := append(pairs, third, fourth)
		for i, p := range all {
			if i != 0 {
				p.goOn()
			}
			if res := <-p.stalled; !detachedOnce(res, cs[i]) {
				t.Errorf("detached caller %d yielded %x and %v, want chunk 0 and one error wrapping remote.ErrTransient", i, hashes(res.cs), res.errs)
			}
			if i < workers {
				if res := <-p.reader; len(res.errs) != 0 || !sameChunks(res.cs, cs[i]) {
					t.Errorf("reader %d yielded %x and %v, want every chunk", i, hashes(res.cs), res.errs)
				}
			}
			p.cancel()
		}
		bufsAre("once every detached caller iterated", 0)
		if ss := e.storeStats(t); ss.Detached.Behind != uint64(len(all)) {
			t.Errorf("Detached.Behind = %d, want %d", ss.Detached.Behind, len(all))
		}
		noWaiters(t, e.s)
	})
}

// Two callers detached at one chunk share one detached buffer: once the first
// iterates DetachedBuffers is still 1, and a detach at the full cap of a pool
// of one waits until the second iterates (a shared buffer returned by its
// first caller drops the count to 0 and lets the waiting detach through).
func TestCallersDetachedAtOneChunkShareItsBuffer(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		x, xs, _ := e.putBlock(t, 0)
		y, ys, _ := e.putBlock(t, 1)
		e.faults(t).Link(linkCall, 0)
		reader := fetchAsync(e.f.Fetch(t.Context(), x, nil, nil))
		synctest.Wait()
		var helds []<-chan []byte
		var goOns []func()
		var stalled []<-chan result
		for range 2 {
			held, goOn, done := stalledFetch(t, e.f.Fetch(t.Context(), x, nil, nil))
			synctest.Wait()
			helds, goOns, stalled = append(helds, held), append(goOns, goOn), append(stalled, done)
		}
		for _, h := range helds {
			<-h
		}
		time.Sleep(heldPast)
		synctest.Wait()
		if res := ready(t, reader, "the reader, past the detach bound"); len(res.errs) != 0 || !sameChunks(res.cs, xs) {
			t.Errorf("the reader yielded %x and %v, want every chunk", hashes(res.cs), res.errs)
		}
		if ss, d := e.storeStats(t), e.s.Stats().Fetch.DetachedBuffers; ss.Detached.Behind != 2 || d != 1 {
			t.Fatalf("Detached.Behind = %d and DetachedBuffers = %d, want 2 callers sharing 1 buffer", ss.Detached.Behind, d)
		}
		goOns[0]()
		if res := <-stalled[0]; !detachedOnce(res, xs) {
			t.Errorf("the first detached caller yielded %x and %v, want chunk 0 and one error wrapping remote.ErrTransient", hashes(res.cs), res.errs)
		}
		if d := e.s.Stats().Fetch.DetachedBuffers; d != 1 {
			t.Errorf("DetachedBuffers = %d once the first of the two iterated, want 1: the second still reads it", d)
		}

		next := startPair(t, e.f.Fetch, y)
		time.Sleep(heldPast)
		synctest.Wait()
		select {
		case <-next.reader:
			t.Fatal("a reader of the next fetch returned with the shared buffer still held, want it waiting at the cap")
		default:
		}
		goOns[1]()
		synctest.Wait()
		if res := ready(t, next.reader, "the next fetch's reader, the shared buffer released"); len(res.errs) != 0 || !sameChunks(res.cs, ys) {
			t.Errorf("the next fetch's reader yielded %x and %v, want every chunk", hashes(res.cs), res.errs)
		}
		if res := <-stalled[1]; !detachedOnce(res, xs) {
			t.Errorf("the second detached caller yielded %x and %v, want chunk 0 and one error wrapping remote.ErrTransient", hashes(res.cs), res.errs)
		}
		next.goOn()
		<-next.stalled
		next.cancel()
		if d := e.s.Stats().Fetch.DetachedBuffers; d != 0 {
			t.Errorf("DetachedBuffers = %d once every detached caller iterated, want 0", d)
		}
		noWaiters(t, e.s)
	})
}

// Closing the flow that owns a running fetch detaches another flow's caller
// as flow_closed rather than failing it: waiting for a chunk or holding one,
// it fetches the rest on its own flow and is yielded every chunk once, while
// the closing flow's own caller is served by the fetch, which runs on (a
// close that leaves the other flow's caller attached counts no detach and
// makes one get; one that fails it yields an error).
func TestClosingAFlowDetachesAnotherFlowsCallerOfItsRunningFetch(t *testing.T) {
	for _, holding := range []bool{false, true} {
		t.Run(fmt.Sprintf("holding a chunk %v", holding), func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			synctest.Test(t, func(t *testing.T) {
				e := newFetchEnv(t, 2)
				name, cs, _ := e.putBlock(t, 1)
				a, b := openFlow(t, e.s, e.id), openFlow(t, e.s, e.id)
				release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
				starter := fetchAsync(a.Fetch(t.Context(), name, nil, nil))
				synctest.Wait()
				var joiner <-chan result
				goOn := func() {}
				if holding {
					var held <-chan []byte
					held, goOn, joiner = stalledFetch(t, b.Fetch(t.Context(), name, nil, nil))
					synctest.Wait()
					release()
					<-held
				} else {
					joiner = fetchAsync(b.Fetch(t.Context(), name, nil, nil))
					synctest.Wait()
				}
				if err := a.Close(); err != nil {
					t.Fatalf("Close = %v, want nil", err)
				}
				if d := e.s.Stats().Fetch.DetachedBuffers; d != 0 {
					t.Errorf("DetachedBuffers = %d once flow %d closed, want 0: a caller a close cuts keeps no buffer", d, a.ID())
				}
				release()
				goOn()
				if res := <-joiner; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
					t.Errorf("flow %d's caller yielded %x and %v once flow %d closed, want every chunk once and no error", b.ID(), hashes(res.cs), res.errs, a.ID())
				}
				if res := <-starter; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
					t.Errorf("the closed flow's caller of its running fetch yielded %x and %v, want every chunk: the fetch runs on", hashes(res.cs), res.errs)
				}
				if ss := e.storeStats(t); ss.Detached.FlowClosed != 1 {
					t.Errorf("Detached.FlowClosed = %d, want 1", ss.Detached.FlowClosed)
				}
				if got := gets(e.mem); len(got) != 2 {
					t.Errorf("%d gets reached the store, want 2: the closed flow's, and the other's on its own", len(got))
				}
				noWaiters(t, e.s)
			})
		})
	}
}

// Closing a flow refuses its caller joined to another flow's running fetch as
// closed, wrapping remote.ErrInvalid, while that fetch's own caller is
// yielded every chunk (a close that leaves its caller attached serves it).
func TestClosingAFlowRefusesItsCallerOfAnotherFlowsFetch(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		a := openFlow(t, e.s, e.id)
		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		starter := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		joiner := fetchAsync(a.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		if err := a.Close(); err != nil {
			t.Fatalf("Close = %v, want nil", err)
		}
		synctest.Wait()
		named := fmt.Sprintf("flow %d is closed", a.ID())
		if res := ready(t, joiner, "the closed flow's joined caller"); len(res.cs) != 0 || len(res.errs) != 1 || !errors.Is(res.errs[0], remote.ErrInvalid) || !strings.Contains(res.errs[0].Error(), named) {
			t.Errorf("the closed flow's joined caller yielded %d chunks and %v, want one error wrapping remote.ErrInvalid that says %q", len(res.cs), res.errs, named)
		}
		release()
		if res := <-starter; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("the open flow's caller yielded %x and %v, want every chunk", hashes(res.cs), res.errs)
		}
		if ss := e.storeStats(t); ss.Detached != (syncer.Detached{}) {
			t.Errorf("Detached = %+v, want none: a refused caller is not detached", ss.Detached)
		}
		noWaiters(t, e.s)
	})
}

// A guess holding a chunk beside a demand that was handed every chunk it
// joined for is not preempted: the demand, paused between its move past its
// last chunk and its leave, waits on nothing (a demand counted waiting until
// it leaves detaches a guess that holds nobody back).
func TestAGuessBesideAServedDemandIsNotPreempted(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, ranges := e.putBlock(t, 1)
		e.faults(t).Link(linkCall, 0)
		paused, resume := make(chan struct{}), make(chan struct{})
		pool.SetServedHook(e.s, pool.FetchHalf, func() {
			close(paused)
			<-resume
		})
		held, goOn, guess := stalledFetch(t, e.f.Prefetch(t.Context(), name, nil, nil))
		synctest.Wait()
		demand := fetchAsync(e.f.Fetch(t.Context(), name, ranges[:1], nil))
		synctest.Wait()
		<-held
		<-paused
		synctest.Wait()
		if ss := e.storeStats(t); ss.SpeculationPreempted != 0 || ss.Detached.Behind != 0 {
			t.Errorf("SpeculationPreempted = %d and Detached.Behind = %d with the demand served, want 0 and 0", ss.SpeculationPreempted, ss.Detached.Behind)
		}
		close(resume)
		if res := <-demand; len(res.errs) != 0 || !sameChunks(res.cs, cs[:1]) {
			t.Errorf("the demand yielded %x and %v, want chunk 0", hashes(res.cs), res.errs)
		}
		goOn()
		if res := <-guess; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("the guess yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
		}
		noWaiters(t, e.s)
	})
}

// The syncer's Close cuts no caller from a running fetch: another flow's
// caller joined to it is yielded every chunk as the fetch finishes, and
// counts no detach (a Close that cuts like Flow.Close sends that caller to a
// fetch of its own, which the closed syncer refuses).
func TestSyncerCloseDetachesNoCallerOfARunningFetch(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		a := openFlow(t, e.s, e.id)
		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		starter := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		joiner := fetchAsync(a.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		closed := make(chan error, 1)
		go func() { closed <- e.s.Close() }()
		synctest.Wait() // Close waits for the running fetch
		if ss := e.storeStats(t); ss.Detached != (syncer.Detached{}) {
			t.Errorf("Detached = %+v once Close began, want none", ss.Detached)
		}
		release()
		for _, who := range []struct {
			name string
			ch   <-chan result
		}{{"the starter", starter}, {"the other flow's joiner", joiner}} {
			if res := <-who.ch; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
				t.Errorf("%s yielded %x and %v across the syncer's Close, want every chunk and no error", who.name, hashes(res.cs), res.errs)
			}
		}
		if err := <-closed; err != nil {
			t.Errorf("Close = %v, want nil", err)
		}
	})
}

// Closing a flow refuses its caller that holds a chunk of another flow's
// fetch as it moves past that chunk: it keeps the chunk it was yielded, takes
// no detached buffer and counts no detach, and its stream then ends with the
// closed refusal, while the fetch's own caller is yielded every chunk.
func TestClosingAFlowRefusesItsHoldingCallerAsItMovesOn(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		a := openFlow(t, e.s, e.id)
		e.faults(t).Link(linkCall, 0)
		starter := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		held, goOn, joiner := stalledFetch(t, a.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		<-held
		if err := a.Close(); err != nil {
			t.Fatalf("Close = %v, want nil", err)
		}
		synctest.Wait()
		if d := e.s.Stats().Fetch.DetachedBuffers; d != 0 {
			t.Errorf("DetachedBuffers = %d with the refused caller still holding chunk 0, want 0", d)
		}
		goOn()
		named := fmt.Sprintf("flow %d is closed", a.ID())
		if res := <-joiner; !sameChunks(res.cs, cs[:1]) || len(res.errs) != 1 || !errors.Is(res.errs[0], remote.ErrInvalid) || !strings.Contains(res.errs[0].Error(), named) {
			t.Errorf("the closed flow's holding caller yielded %x and %v, want chunk 0 and one error wrapping remote.ErrInvalid that says %q", hashes(res.cs), res.errs, named)
		}
		if res := <-starter; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("the open flow's caller yielded %x and %v, want every chunk", hashes(res.cs), res.errs)
		}
		if d := e.s.Stats().Fetch.DetachedBuffers; d != 0 {
			t.Errorf("DetachedBuffers = %d after the refused caller moved on, want 0", d)
		}
		if ss := e.storeStats(t); ss.Detached != (syncer.Detached{}) {
			t.Errorf("Detached = %+v after a refusal, want none", ss.Detached)
		}
		noWaiters(t, e.s)
	})
}

// A holder past the detach bound that moves past its chunk while the flight
// waits at a full detached-buffer cap is not cut: the flight wakes from its
// wait, the holder and the reader beside it are yielded every chunk with the
// cap still full, and no further detach is counted (a flight that waits only
// for a slot holds the reader until a buffer is released).
func TestAHolderMovingOnWhileTheCapIsFullIsNotCut(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		x, xs, _ := e.putBlock(t, 0)
		y, ys, _ := e.putBlock(t, 1)
		e.faults(t).Link(linkCall, 0)
		first := startPair(t, e.f.Fetch, x)
		time.Sleep(heldPast)
		synctest.Wait()
		if d := e.s.Stats().Fetch.DetachedBuffers; d != 1 {
			t.Fatalf("DetachedBuffers = %d with the first holder detached, want 1, the cap", d)
		}
		next := startPair(t, e.f.Fetch, y)
		time.Sleep(heldPast)
		synctest.Wait()
		select {
		case <-next.reader:
			t.Fatal("the reader returned while the flight waits for a slot, want it held")
		default:
		}
		next.goOn()
		synctest.Wait()
		if res := ready(t, next.stalled, "the holder that moved on at a full cap"); len(res.errs) != 0 || !sameChunks(res.cs, ys) {
			t.Errorf("the holder that moved on yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
		}
		if res := ready(t, next.reader, "the reader beside it"); len(res.errs) != 0 || !sameChunks(res.cs, ys) {
			t.Errorf("the reader yielded %x and %v, want every chunk", hashes(res.cs), res.errs)
		}
		if d := e.s.Stats().Fetch.DetachedBuffers; d != 1 {
			t.Errorf("DetachedBuffers = %d once the holder moved on, want 1, the cap still full", d)
		}
		if ss := e.storeStats(t); ss.Detached.Behind != 1 {
			t.Errorf("Detached.Behind = %d, want 1, the first holder alone", ss.Detached.Behind)
		}
		first.goOn()
		if res := <-first.stalled; !detachedOnce(res, xs) {
			t.Errorf("the first holder yielded %x and %v, want chunk 0 and one error wrapping remote.ErrTransient", hashes(res.cs), res.errs)
		}
		<-first.reader
		first.cancel()
		next.cancel()
		noWaiters(t, e.s)
	})
}
