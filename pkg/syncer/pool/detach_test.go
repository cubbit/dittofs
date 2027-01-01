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
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
	"github.com/cubbit/dittofs/pkg/syncer/syncertest"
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

// A Prefetch caller holding a chunk a demand caller waits behind is detached
// once the watchdog finds it so at two ticks in a row, counted behind and
// preempted: the demand still waits with no time passed, is yielded every
// chunk two ticks on, well before the detach bound, and the guess's
// bytes stay chunk 0's (a guess cut at once ends a prefetch whose loop body
// merely runs second; one cut only at the detach bound holds the reader for
// it).
func TestAGuessHoldingADemandBackIsDetachedAtTheWatchdogStep(t *testing.T) {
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
		select {
		case <-demand:
			t.Fatal("the demand returned with no time passed since chunk 0, want it waiting for the guess's preemption")
		default:
		}
		time.Sleep(2 * pool.FloorSlot)
		synctest.Wait()
		if res := ready(t, demand, "the demand, two watchdog ticks on"); len(res.errs) != 0 || !sameChunks(res.cs, cs) {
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

// A demand joining a prefetch for its later chunks, both draining at once,
// cuts nothing: the guess is yielded every chunk and nothing is preempted (a
// guess cut the moment a demand waits ends almost every such prefetch).
func TestADemandJoiningAPrefetchThatKeepsUpCutsNothing(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, ranges := e.putBlock(t, 1)
		e.faults(t).Link(linkCall, 0)
		guess := fetchAsync(e.f.Prefetch(t.Context(), name, nil, nil))
		synctest.Wait()
		demand := fetchAsync(e.f.Fetch(t.Context(), name, ranges[1:], nil))
		if res := <-guess; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("the guess yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
		}
		if res := <-demand; len(res.errs) != 0 || !sameChunks(res.cs, cs[1:]) {
			t.Errorf("the demand yielded %x and %v, want chunks 1 on and no error", hashes(res.cs), res.errs)
		}
		if ss := e.storeStats(t); ss.SpeculationPreempted != 0 || ss.Detached.Behind != 0 {
			t.Errorf("SpeculationPreempted = %d and Detached.Behind = %d, want 0 and 0", ss.SpeculationPreempted, ss.Detached.Behind)
		}
		if got := gets(e.mem); len(got) != 1 {
			t.Errorf("%d gets reached the store, want 1, the demand joined to the prefetch", len(got))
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

// slowStep is how long the slow caller's loop body takes per chunk: under the
// detach bound, though its chunks together take longer.
const slowStep = 3 * time.Second

// A caller whose loop body takes slowStep a chunk beside a fast reader is
// never detached: the bound counts from each chunk, not from the fetch's
// first (a bound counted from the first chunk cuts a slow but steady client).
func TestASlowCallerThatKeepsMovingIsNeverDetached(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		e.faults(t).Link(linkCall, 0)
		reader := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		var got []remote.Chunk
		for c, err := range e.f.Fetch(t.Context(), name, nil, nil) {
			if err != nil {
				t.Fatalf("the slow caller yielded %v after %d chunks, want every chunk", err, len(got))
			}
			got = append(got, remote.Chunk{Hash: c.Hash, Bytes: bytes.Clone(c.Bytes)})
			time.Sleep(slowStep)
		}
		if !sameChunks(got, cs) {
			t.Errorf("the slow caller yielded %d chunks, want every chunk, %d", len(got), len(cs))
		}
		if res := <-reader; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("the reader yielded %x and %v, want every chunk", hashes(res.cs), res.errs)
		}
		if ss := e.storeStats(t); ss.Detached.Behind != 0 {
			t.Errorf("Detached.Behind = %d, want 0", ss.Detached.Behind)
		}
		noWaiters(t, e.s)
	})
}

// A ranged caller cut at the bound while it holds the last chunk it asked for
// ends with no error: it was handed every chunk it asked for, though the cut
// counts behind (a stream that reads the cut before the served caller yields
// it the detach error).
func TestACallerCutHoldingItsLastChunkEndsWithNoError(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, ranges := e.putBlock(t, 1)
		last := len(cs) - 1
		e.faults(t).Link(linkCall, 0)
		reader := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		_, goOn, stalled := stalledFetch(t, e.f.Fetch(t.Context(), name, ranges[last:], nil))
		synctest.Wait()
		time.Sleep(heldPast)
		synctest.Wait()
		if res := ready(t, reader, "the reader, past the detach bound"); len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("the reader yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
		}
		if ss := e.storeStats(t); ss.Detached.Behind != 1 {
			t.Errorf("Detached.Behind = %d, want 1, the ranged caller", ss.Detached.Behind)
		}
		goOn()
		if res := <-stalled; len(res.errs) != 0 || !sameChunks(res.cs, cs[last:]) {
			t.Errorf("the ranged caller yielded %x and %v, want chunk %d and no error", hashes(res.cs), res.errs, last)
		}
		noWaiters(t, e.s)
	})
}

// A holder of another flow that a close marked, then cut at the bound,
// fetches its rest again with no error: the close's outcome stands, counted
// under FlowClosed, not behind (a bound cut that overwrites the close's mark
// ends it with the detach error).
func TestAHolderAClosedFlowMarkedRefetchesWhenTheBoundCutsIt(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		a := openFlow(t, e.s, e.id)
		e.faults(t).Link(linkCall, 0)
		starter := fetchAsync(a.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		held, goOn, joiner := stalledFetch(t, e.f.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		<-held
		if err := a.Close(); err != nil {
			t.Fatalf("Close = %v, want nil", err)
		}
		time.Sleep(heldPast)
		synctest.Wait()
		if res := ready(t, starter, "the closed flow's own caller, past the detach bound"); len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("the closed flow's own caller yielded %x and %v, want every chunk", hashes(res.cs), res.errs)
		}
		goOn()
		if res := <-joiner; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("the marked holder yielded %x and %v, want every chunk once and no error", hashes(res.cs), res.errs)
		}
		if ss := e.storeStats(t); ss.Detached.FlowClosed != 1 || ss.Detached.Behind != 0 {
			t.Errorf("Detached = %+v, want FlowClosed 1 and Behind 0", ss.Detached)
		}
		noWaiters(t, e.s)
	})
}

// A caller that joins a fetch already marked behind, while the flight waits
// at a full detached-buffer cap with nobody else waiting, wakes it: once a
// slot is free the holder is cut and the joiner is yielded its chunks (a join
// that does not wake the flight leaves it asleep, the mark already set, until
// the holder moves on).
func TestAJoinWakesAFlightAlreadyMarkedBehind(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		x, _, _ := e.putBlock(t, 0)
		y, ys, yr := e.putBlock(t, 1)
		e.faults(t).Link(linkCall, 0)
		first := startPair(t, e.f.Fetch, x)
		time.Sleep(heldPast)
		synctest.Wait()
		if d := e.s.Stats().Fetch.DetachedBuffers; d != 1 {
			t.Fatalf("DetachedBuffers = %d with the first holder detached, want 1, the cap", d)
		}
		wctx, leave := context.WithCancel(t.Context())
		waiter := fetchAsync(e.f.Fetch(wctx, y, yr, nil))
		synctest.Wait()
		held, goOn, holder := stalledFetch(t, e.f.Fetch(t.Context(), y, yr, nil))
		synctest.Wait()
		<-held
		time.Sleep(heldPast)
		synctest.Wait() // marked behind, the flight waits for a slot
		leave()
		<-waiter
		synctest.Wait() // nobody waits: the flight sleeps
		joiner := fetchAsync(e.f.Fetch(t.Context(), y, yr[1:], nil))
		synctest.Wait()
		first.goOn()
		<-first.stalled
		synctest.Wait()
		if res := ready(t, joiner, "the joiner, a slot free"); len(res.errs) != 0 || !sameChunks(res.cs, ys[1:]) {
			t.Errorf("the joiner yielded %x and %v, want chunks 1 on and no error", hashes(res.cs), res.errs)
		}
		goOn()
		if res := <-holder; !detachedOnce(res, ys) {
			t.Errorf("the holder yielded %x and %v, want chunk 0 and one error wrapping remote.ErrTransient", hashes(res.cs), res.errs)
		}
		<-first.reader
		first.cancel()
		noWaiters(t, e.s)
	})
}

// A detached caller whose loop body panics as it goes on gives its detached
// buffer back as it leaves, its ctx still live (a buffer let go only at the
// caller's next iteration or its ctx's end stays taken).
func TestADetachedCallerThatPanicsGivesItsBufferBack(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, _, _ := e.putBlock(t, 1)
		e.faults(t).Link(linkCall, 0)
		reader := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		held, goOn, panicked := make(chan struct{}), make(chan struct{}), make(chan any, 1)
		go func() {
			defer func() { panicked <- recover() }()
			for _, err := range e.f.Fetch(t.Context(), name, nil, nil) {
				if err != nil {
					continue
				}
				close(held)
				<-goOn
				panic("the loop body panics")
			}
		}()
		synctest.Wait()
		<-held
		time.Sleep(heldPast)
		synctest.Wait()
		if d := e.s.Stats().Fetch.DetachedBuffers; d != 1 {
			t.Fatalf("DetachedBuffers = %d with the caller detached, want 1", d)
		}
		close(goOn)
		if p := <-panicked; p == nil {
			t.Fatal("the loop body's panic did not reach the caller")
		}
		if d := e.s.Stats().Fetch.DetachedBuffers; d != 0 {
			t.Errorf("DetachedBuffers = %d once the detached caller panicked out of its loop, want 0", d)
		}
		<-reader
		noWaiters(t, e.s)
	})
}

// A lone holder is not cut when the last caller waiting behind it leaves
// after the flight judged the cut and before it cut: the cut is judged again
// under the locks (a cut on the judgement read before them cuts a caller
// holding nobody back).
func TestAHolderLeftAloneBeforeItsCutIsNotCut(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		wctx, leave := context.WithCancel(t.Context())
		var waiter <-chan result
		fired := make(chan struct{})
		pool.SetCutHook(e.s, pool.FetchHalf, sync.OnceFunc(func() {
			leave()
			<-waiter
			close(fired)
		}))
		e.faults(t).Link(linkCall, 0)
		waiter = fetchAsync(e.f.Fetch(wctx, name, nil, nil))
		synctest.Wait()
		held, goOn, holder := stalledFetch(t, e.f.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		<-held
		time.Sleep(heldPast)
		synctest.Wait()
		select {
		case <-fired:
		default:
			t.Fatal("the cut hook never ran: the flight judged no cut while the waiter waited")
		}
		if ss := e.storeStats(t); ss.Detached.Behind != 0 {
			t.Errorf("Detached.Behind = %d once the waiter left before the cut, want 0", ss.Detached.Behind)
		}
		goOn()
		if res := <-holder; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("the lone holder yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
		}
		noWaiters(t, e.s)
	})
}

// A caller of flow B joined to flow A's running fetch, cut by A's close while
// B's demand queue is full, fetches again past the queue's length: it is
// yielded every chunk with no error (a refetch refused for the queue's length
// fails another flow's read as queue_full).
func TestCloseBesideAFullQueueFailsNoOtherFlowsRead(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const workers = 1
		e := newFetchEnv(t, workers)
		name, cs, _ := e.putBlock(t, 0)
		a := openFlow(t, e.s, e.id)
		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		starter := fetchAsync(a.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		joiner := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		var queued []<-chan result
		for i := range pool.QueueMultiple * workers {
			other, _, _ := e.putBlock(t, i+1)
			queued = append(queued, fetchAsync(e.f.Fetch(t.Context(), other, nil, nil)))
			synctest.Wait()
		}
		if err := a.Close(); err != nil {
			t.Fatalf("Close = %v, want nil", err)
		}
		synctest.Wait()
		release()
		if res := <-joiner; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("B's caller yielded %d chunks and %v once flow A closed, want every chunk and no error", len(res.cs), res.errs)
		}
		<-starter
		for i, q := range queued {
			if res := <-q; len(res.errs) != 0 {
				t.Errorf("B's queued fetch %d yielded %v, want no error", i, res.errs)
			}
		}
		noWaiters(t, e.s)
	})
}

// A close of flow A beside a half at its waiter bound fails no read of flow
// B: B's caller cut from A's fetch, its flow at its share of the bound, its
// queue and another flow's full, fetches again past both and is yielded every
// chunk (a refetch held to the bound is refused as waiters_full).
func TestCloseAtAFullWaiterBoundFailsNoOtherFlowsRead(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const workers = 1
		e := newFetchEnv(t, workers)
		name, cs, _ := e.putBlock(t, 0)
		a := openFlow(t, e.s, e.id)
		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		starter := fetchAsync(a.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		joiner := fetchAsync(e.f.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		var queued []<-chan result
		block := 1
		for _, f := range []syncer.Flow{e.f, openFlow(t, e.s, e.id)} {
			for range pool.QueueMultiple * workers {
				other, _, _ := e.putBlock(t, block)
				block++
				queued = append(queued, fetchAsync(f.Fetch(t.Context(), other, nil, nil)))
				synctest.Wait()
			}
		}
		if q := e.storeStats(t).QueueDepth.Demand; q != pool.WaiterMultiple*workers {
			t.Fatalf("QueueDepth.Demand = %d before the close, want the waiter bound, %d", q, pool.WaiterMultiple*workers)
		}
		if err := a.Close(); err != nil {
			t.Fatalf("Close = %v, want nil", err)
		}
		synctest.Wait()
		release()
		if res := <-joiner; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("B's caller yielded %d chunks and %v once flow A closed at the waiter bound, want every chunk and no error", len(res.cs), res.errs)
		}
		<-starter
		for i, q := range queued {
			if res := <-q; len(res.errs) != 0 {
				t.Errorf("queued fetch %d yielded %v, want no error", i, res.errs)
			}
		}
		noWaiters(t, e.s)
	})
}

// A close of flow A after the get direction turned unhealthy fails no read of
// flow B: B's caller cut from A's running fetch fetches again through the
// turned direction and is yielded the block (a refetch the health gate judges
// is refused with Flow.Health's error).
func TestCloseInATurnedDirectionFailsNoOtherFlowsRead(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		b := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
		se := b.suite(t)
		p := blockOf(se, 1, 1, 100)
		if err := b.f.Upload(t.Context(), p.Name, 1, p.Attempt); err != nil {
			t.Fatalf("Upload of the block = %v, want nil", err)
		}
		release, ok := se.Faults.Hold(remote.DirGet, 0, 1)
		if !ok {
			t.Fatal("Hold of a get refused")
		}
		a := openFlow(t, r.s, b.id)
		starter := fetchAsync(a.Fetch(t.Context(), p.Name, nil, p.Census()))
		synctest.Wait()
		joiner := fetchAsync(b.f.Fetch(t.Context(), p.Name, nil, p.Census()))
		synctest.Wait()
		failHealth(b, remote.DirGet, remote.ErrTransient)
		r.turnedAt(t, b, remote.DirGet, 2*interval)
		if err := a.Close(); err != nil {
			t.Fatalf("Close = %v, want nil", err)
		}
		synctest.Wait()
		release()
		if res := <-joiner; len(res.errs) != 0 || len(res.cs) != 1 {
			t.Errorf("B's caller yielded %d chunks and %v once flow A closed in a turned direction, want its chunk and no error", len(res.cs), res.errs)
		}
		<-starter
		closedCuts(t, r, b, 1)
		noWaiters(t, r.s)
	})
}

// A whole-block caller of flow B holding chunk 0 of flow A's fetch, cut as it
// moves on by A's close in a get direction turned unhealthy, fetches the
// rest of the block by its index through the turned direction and is yielded
// every chunk (a refetch judged at the turned direction refuses the rest with
// Flow.Health's error). The census reports the index before any chunk, so
// the refetch names the rest by it.
func TestAWholeBlockHolderCutByACloseFetchesItsRestPast(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const chunks = 4
		r := newProbeRig(t, 1)
		b := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
		se := b.suite(t)
		p := blockOf(se, 1, chunks, 100)
		if err := b.f.Upload(t.Context(), p.Name, 1, p.Attempt); err != nil {
			t.Fatalf("Upload of the block = %v, want nil", err)
		}
		release, ok := se.Faults.Hold(remote.DirGet, 0, 1)
		if !ok {
			t.Fatal("Hold of a get refused")
		}
		a := openFlow(t, r.s, b.id)
		starter := fetchAsync(a.Fetch(t.Context(), p.Name, nil, p.Census()))
		synctest.Wait()
		held, goOn, joiner := stalledFetch(t, b.f.Fetch(t.Context(), p.Name, nil, p.Census()))
		synctest.Wait()
		failHealth(b, remote.DirGet, remote.ErrTransient)
		r.turnedAt(t, b, remote.DirGet, 2*interval)
		release()
		<-held
		if err := a.Close(); err != nil {
			t.Fatalf("Close = %v, want nil", err)
		}
		synctest.Wait()
		goOn()
		want := make([][32]byte, 0, chunks)
		for _, cr := range p.Stored() {
			want = append(want, cr.Hash)
		}
		if res := <-joiner; len(res.errs) != 0 || !slices.Equal(hashes(res.cs), want) {
			t.Errorf("the whole-block holder yielded %x and %v once flow A closed in a turned direction, want the block's chunks %x and no error", hashes(res.cs), res.errs, want)
		}
		<-starter
		closedCuts(t, r, b, 1)
		noWaiters(t, r.s)
	})
}

// A caller of flow B cut by flow A's close from A's fetch still queued, in a
// get direction turned unhealthy, is refused as any call there: the fetch it
// rode would have been refused at its dispatch, and is refused at once, not
// at its own (a refetch that passes the turn reaches the store and yields
// the chunk).
func TestACloseOfAQueuedFetchInATurnedDirectionRefusesTheRefetch(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newProbeRig(t, 1)
		b := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
		se := b.suite(t)
		p, q := blockOf(se, 1, 1, 100), blockOf(se, 2, 1, 100)
		for _, put := range []syncertest.Put{p, q} {
			if err := b.f.Upload(t.Context(), put.Name, 1, put.Attempt); err != nil {
				t.Fatalf("Upload of %v = %v, want nil", put.Name, err)
			}
		}
		release, ok := se.Faults.Hold(remote.DirGet, 0, 1)
		if !ok {
			t.Fatal("Hold of a get refused")
		}
		// Another flow's fetch of block q holds the one worker; A's fetch of
		// p queues behind it, and B joins A's.
		other := fetchAsync(openFlow(t, r.s, b.id).Fetch(t.Context(), q.Name, nil, q.Census()))
		synctest.Wait()
		a := openFlow(t, r.s, b.id)
		starter := fetchAsync(a.Fetch(t.Context(), p.Name, nil, p.Census()))
		synctest.Wait()
		joiner := fetchAsync(b.f.Fetch(t.Context(), p.Name, nil, p.Census()))
		synctest.Wait()
		failHealth(b, remote.DirGet, remote.ErrTransient)
		r.turnedAt(t, b, remote.DirGet, 2*interval)
		if err := a.Close(); err != nil {
			t.Fatalf("Close = %v, want nil", err)
		}
		synctest.Wait()
		// Refused at once, with the one worker still held: not queued to be
		// refused at its dispatch.
		select {
		case res := <-joiner:
			if len(res.cs) != 0 || len(res.errs) != 1 || !strings.Contains(res.errs[0].Error(), "get-unhealthy") {
				t.Errorf("B's caller cut from a queued fetch yielded %d chunks and %v in a turned direction, want none and one get-unhealthy error", len(res.cs), res.errs)
			}
		default:
			t.Error("B's caller cut from a queued fetch in a turned direction has not returned with the worker held, want it refused at once")
		}
		release()
		<-starter
		<-other // held before the turn: not this row's
		closedCuts(t, r, b, 1)
		noWaiters(t, r.s)
	})
}

// A caller of flow B holding chunk 0 of flow A's running fetch, cut as it
// moves on by A's close in a get direction turned unhealthy, whose rest
// attach splits at the chunks another flow cut by the same close fetches
// again, is yielded every chunk: every run of the call's rest passes the
// health gate (a pass for the first run alone refuses the second with
// Flow.Health's error).
func TestACloseRefetchSplitIntoRunsPassesForEveryRun(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const chunks, split = 4, 2
		r := newProbeRig(t, 1)
		b := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
		se := b.suite(t)
		p := blockOf(se, 1, chunks, 100)
		if err := b.f.Upload(t.Context(), p.Name, 1, p.Attempt); err != nil {
			t.Fatalf("Upload of the block = %v, want nil", err)
		}
		ranges := p.Stored()
		release, ok := se.Faults.Hold(remote.DirGet, 0, 1)
		if !ok {
			t.Fatal("Hold of a get refused")
		}
		a := openFlow(t, r.s, b.id)
		starter := fetchAsync(a.Fetch(t.Context(), p.Name, nil, p.Census()))
		synctest.Wait()
		held, goOn, joiner := stalledFetch(t, b.f.Fetch(t.Context(), p.Name, ranges, p.Census()))
		synctest.Wait()
		// The other flow joins A's fetch for the later chunks; A's close
		// sends it to fetch them again at once, and B, moving on, splits its
		// rest at them.
		other := fetchAsync(openFlow(t, r.s, b.id).Fetch(t.Context(), p.Name, ranges[split:], p.Census()))
		synctest.Wait()
		failHealth(b, remote.DirGet, remote.ErrTransient)
		r.turnedAt(t, b, remote.DirGet, 2*interval)
		release()
		<-held
		if err := a.Close(); err != nil {
			t.Fatalf("Close = %v, want nil", err)
		}
		synctest.Wait()
		goOn()
		want := make([][32]byte, len(ranges))
		for i, cr := range ranges {
			want[i] = cr.Hash
		}
		if res := <-joiner; len(res.errs) != 0 || !slices.Equal(hashes(res.cs), want) {
			t.Errorf("B's caller yielded %x and %v once flow A closed in a turned direction, want the block's %d chunks %x in order and no error", hashes(res.cs), res.errs, chunks, want)
		}
		<-starter
		if res := <-other; len(res.errs) != 0 || !slices.Equal(hashes(res.cs), want[split:]) {
			t.Errorf("the other flow's fetch yielded %x and %v, want chunks %d on and no error", hashes(res.cs), res.errs, split)
		}
		closedCuts(t, r, b, 2)
		noWaiters(t, r.s)
	})
}

// A caller of flow B holding chunk 0 of flow A's running fetch, cut as it
// moves on by A's close, whose rest joins flow C's fetch still queued, is
// cut again by C's close in a get direction turned since, and still passes:
// the pass the first close gave holds for the call's rest, so it is yielded
// every chunk (a pass judged by the last close alone refuses the rest with
// Flow.Health's error). A's own caller holds chunk 0 throughout, keeping A's
// fetch on the one worker so C's stays queued.
func TestARefetchCutAgainFromAQueuedFetchKeepsItsPass(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const chunks = 2
		r := newProbeRig(t, 1)
		b := r.join(t, "a", "a", syncer.ProbeKey{}, nil)
		se := b.suite(t)
		p := blockOf(se, 1, chunks, 100)
		if err := b.f.Upload(t.Context(), p.Name, 1, p.Attempt); err != nil {
			t.Fatalf("Upload of the block = %v, want nil", err)
		}
		ranges := p.Stored()
		release, ok := se.Faults.Hold(remote.DirGet, 0, 1)
		if !ok {
			t.Fatal("Hold of a get refused")
		}
		a := openFlow(t, r.s, b.id)
		aHeld, aGoOn, starter := stalledFetch(t, a.Fetch(t.Context(), p.Name, ranges, p.Census()))
		synctest.Wait()
		bHeld, bGoOn, joiner := stalledFetch(t, b.f.Fetch(t.Context(), p.Name, ranges, p.Census()))
		synctest.Wait()
		release()
		for who, h := range map[string]<-chan []byte{"A's caller": aHeld, "B's caller": bHeld} {
			select {
			case <-h:
			case <-time.After(joinBackstop):
				t.Fatalf("%s holds no chunk after %v", who, joinBackstop)
			}
		}
		if err := a.Close(); err != nil {
			t.Fatalf("Close of flow A = %v, want nil", err)
		}
		synctest.Wait()
		// A's fetch is no longer joinable, so C's call queues a fetch of
		// its own, which B's caller, moving on, joins for its rest.
		c := openFlow(t, r.s, b.id)
		queued := fetchAsync(c.Fetch(t.Context(), p.Name, ranges[1:], p.Census()))
		synctest.Wait()
		bGoOn()
		synctest.Wait()
		if n := storeStats(t, r.s, b.id, pool.FetchHalf).Joined; n != 2 {
			t.Fatalf("Joined = %d before C closes, want 2: B's caller to A's fetch, then its rest to C's", n)
		}
		failHealth(b, remote.DirGet, remote.ErrTransient)
		r.turnedAt(t, b, remote.DirGet, 2*interval)
		if err := c.Close(); err != nil {
			t.Fatalf("Close of flow C = %v, want nil", err)
		}
		synctest.Wait()
		aGoOn()
		synctest.Wait()
		want := make([][32]byte, len(ranges))
		for i, cr := range ranges {
			want[i] = cr.Hash
		}
		if res := ready(t, joiner, "B's caller"); len(res.errs) != 0 || !slices.Equal(hashes(res.cs), want) {
			t.Errorf("B's caller yielded %x and %v once flows A and C closed, the second in a turned direction, want the block's %d chunks %x in order and no error", hashes(res.cs), res.errs, chunks, want)
		}
		if res := ready(t, starter, "A's caller"); len(res.errs) != 0 || !slices.Equal(hashes(res.cs), want) {
			t.Errorf("A's caller yielded %x and %v, want the block's chunks and no error", hashes(res.cs), res.errs)
		}
		if res := ready(t, queued, "C's caller"); len(res.cs) != 0 || len(res.errs) != 1 {
			t.Errorf("C's caller yielded %d chunks and %v once its flow closed, want none and one error", len(res.cs), res.errs)
		}
		closedCuts(t, r, b, 2)
		noWaiters(t, r.s)
	})
}

// A holder of flow B cut from a closed flow's fetch, B then at its cap of
// joined callers on another flow's fetch of its rest, fetches that rest on
// its own in one get (a fallback that splits the run at the capped flight's
// chunks makes one get per chunk).
func TestARefetchAtItsFlowsJoinCapMakesOneGet(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const workers = 2
		e := newFetchEnv(t, workers)
		name, cs, ranges := e.putBlock(t, 1)
		a := openFlow(t, e.s, e.id)
		e.faults(t).Link(linkCall, 0)
		starter := fetchAsync(a.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		held, goOn, holder := stalledFetch(t, e.f.Fetch(t.Context(), name, ranges, nil))
		synctest.Wait()
		<-held
		if err := a.Close(); err != nil {
			t.Fatalf("Close = %v, want nil", err)
		}
		time.Sleep(heldPast) // the bound cuts the holder, which leaves its join
		synctest.Wait()
		<-starter
		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		rest := fetchAsync(openFlow(t, e.s, e.id).Fetch(t.Context(), name, ranges[1:], nil))
		synctest.Wait()
		var capped []<-chan result
		for range pool.QueueMultiple * workers {
			capped = append(capped, fetchAsync(e.f.Fetch(t.Context(), name, ranges[1:], nil)))
		}
		synctest.Wait()
		before := len(gets(e.mem))
		goOn()
		if res := <-holder; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("the holder yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
		}
		if n := len(gets(e.mem)) - before; n != 1 {
			t.Errorf("the holder's rest of %d chunks made %d gets at its flow's join cap, want 1", len(ranges)-1, n)
		}
		release()
		<-rest
		for i, c := range capped {
			if res := <-c; len(res.errs) != 0 || !sameChunks(res.cs, cs[1:]) {
				t.Errorf("joined caller %d yielded %x and %v, want chunks 1 on and no error", i, hashes(res.cs), res.errs)
			}
		}
		noWaiters(t, e.s)
	})
}

// A guess of flow B cut from a closed flow's fetch fetches again within its
// queue's length: at a full speculation queue it is refused as queue_full,
// which fails no reader (a guess let past its queue is yielded the block).
func TestAGuessCutByACloseStaysWithinItsQueue(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const workers = 1
		e := newFetchEnv(t, workers)
		name, _, _ := e.putBlock(t, 0)
		a := openFlow(t, e.s, e.id)
		release, _ := e.faults(t).Hold(remote.DirGet, 0, 1)
		starter := fetchAsync(a.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		guess := fetchAsync(e.f.Prefetch(t.Context(), name, nil, nil))
		synctest.Wait()
		var queued []<-chan result
		for i := range pool.QueueMultiple * workers {
			other, _, _ := e.putBlock(t, i+1)
			queued = append(queued, fetchAsync(e.f.Prefetch(t.Context(), other, nil, nil)))
			synctest.Wait()
		}
		if err := a.Close(); err != nil {
			t.Fatalf("Close = %v, want nil", err)
		}
		synctest.Wait()
		release()
		res := <-guess
		if len(res.cs) != 0 || len(res.errs) != 1 || !errors.Is(res.errs[0], remote.ErrThrottled) || !strings.Contains(res.errs[0].Error(), "queue_full") {
			t.Errorf("the cut guess yielded %d chunks and %v at a full queue, want one error wrapping remote.ErrThrottled that says queue_full", len(res.cs), res.errs)
		}
		<-starter
		for i, q := range queued {
			if res := <-q; len(res.errs) != 0 {
				t.Errorf("queued prefetch %d yielded %v, want no error", i, res.errs)
			}
		}
		noWaiters(t, e.s)
	})
}

// lateGet is a fault: its first Get, once its ctx ends, returns only late
// later on the clock, a store call that outlives its cancel; returned closes
// as it returns.
type lateGet struct {
	syncer.Store
	late     time.Duration
	first    atomic.Bool
	returned chan struct{}
}

func (s *lateGet) Get(ctx context.Context, name remote.Name, want []remote.ChunkRange, census remote.Census, m remote.Meter) iter.Seq2[remote.Chunk, error] {
	inner := s.Store.Get(ctx, name, want, census, m)
	if !s.first.CompareAndSwap(false, true) {
		return inner
	}
	return func(yield func(remote.Chunk, error) bool) {
		defer func() {
			<-ctx.Done()
			time.Sleep(s.late)
			close(s.returned)
		}()
		for c, err := range inner {
			if !yield(c, err) {
				return
			}
		}
	}
}

// lateBy is how long lateGet's first Get outlives its ctx.
const lateBy = time.Second

// The syncer's Close waits for a fetch every caller left, a close having cut
// the last, until its get returns from the store (a fetch counted only by its
// callers lets Close return with the get still in the store).
func TestSyncerCloseWaitsForAFetchItsCallersLeft(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, _, _ := e.putBlock(t, 1)
		st := &lateGet{Store: e.codec, late: lateBy, returned: make(chan struct{})}
		id := registerStore(t, e.s, "b", st)
		a, b := openFlow(t, e.s, id), openFlow(t, e.s, id)
		e.faults(t).Hold(remote.DirGet, 0, 1) // its wait ends with the get's ctx
		actx, leave := context.WithCancel(t.Context())
		starter := fetchAsync(a.Fetch(actx, name, nil, nil))
		synctest.Wait()
		joiner := fetchAsync(b.Fetch(t.Context(), name, nil, nil))
		synctest.Wait()
		leave()
		<-starter
		if err := a.Close(); err != nil {
			t.Fatalf("Close = %v, want nil", err)
		}
		synctest.Wait() // the cut caller left the fetch, cancelling its get
		closed := make(chan bool, 1)
		go func() {
			_ = e.s.Close()
			select {
			case <-st.returned:
				closed <- true
			default:
				closed <- false
			}
		}()
		if waited := <-closed; !waited {
			t.Error("the syncer's Close returned with the first get still in the store, want it waiting for that get")
		}
		<-joiner
	})
}

// demandStep and guessStep are the loop bodies' times per chunk in the
// trailing-guess test: both over a watchdog step, the guess's longer by less
// than one, so a tick finds the guess alone holding a chunk the demand has
// moved past, and the next finds it moved on.
const (
	demandStep = pool.FloorSlot * 5 / 2
	guessStep  = demandStep + pool.FloorSlot*7/10
)

// A guess whose loop body trails a slow demand's by less than a watchdog step
// is never preempted, though a tick finds it alone holding a chunk the demand
// waits behind: the grace runs from the first tick that finds it so, not from
// the chunk's hand-out (a grace counted from the hand-out cuts it at the
// first such tick).
func TestAGuessTrailingASlowDemandByLessThanATickIsNotPreempted(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, _ := e.putBlock(t, 1)
		e.faults(t).Link(linkCall, 0)
		slowly := func(seq iter.Seq2[remote.Chunk, error], step time.Duration) <-chan result {
			out := make(chan result, 1)
			go func() {
				var res result
				for c, err := range seq {
					if err != nil {
						res.errs = append(res.errs, err)
						continue
					}
					res.cs = append(res.cs, remote.Chunk{Hash: c.Hash, Bytes: slices.Clone(c.Bytes)})
					time.Sleep(step)
				}
				out <- res
			}()
			return out
		}
		guess := slowly(e.f.Prefetch(t.Context(), name, nil, nil), guessStep)
		synctest.Wait()
		demand := slowly(e.f.Fetch(t.Context(), name, nil, nil), demandStep)
		if res := <-guess; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("the trailing guess yielded %x and %v, want every chunk and no error", hashes(res.cs), res.errs)
		}
		if res := <-demand; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("the demand yielded %x and %v, want every chunk", hashes(res.cs), res.errs)
		}
		if ss := e.storeStats(t); ss.SpeculationPreempted != 0 {
			t.Errorf("SpeculationPreempted = %d, want 0", ss.SpeculationPreempted)
		}
		noWaiters(t, e.s)
	})
}

// A guess that has held a chunk past the detach bound alone, when a demand
// then joins for a later chunk, is cut at the next tick and counted both
// behind and preempted (a cut marked by the detach bound alone counts no
// preemption).
func TestAGuessHeldLongBeforeADemandJoinsCountsPreempted(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newFetchEnv(t, 1)
		name, cs, ranges := e.putBlock(t, 1)
		e.faults(t).Link(linkCall, 0)
		held, goOn, guess := stalledFetch(t, e.f.Prefetch(t.Context(), name, ranges, nil))
		synctest.Wait()
		<-held
		time.Sleep(heldPast)
		synctest.Wait()
		demand := fetchAsync(e.f.Fetch(t.Context(), name, ranges[1:], nil))
		synctest.Wait()
		time.Sleep(pool.FloorSlot)
		synctest.Wait()
		if res := ready(t, demand, "the demand, a tick after it joined"); len(res.errs) != 0 || !sameChunks(res.cs, cs[1:]) {
			t.Errorf("the demand yielded %x and %v, want chunks 1 on and no error", hashes(res.cs), res.errs)
		}
		if ss := e.storeStats(t); ss.Detached.Behind != 1 || ss.SpeculationPreempted != 1 {
			t.Errorf("Detached.Behind = %d and SpeculationPreempted = %d, want 1 and 1", ss.Detached.Behind, ss.SpeculationPreempted)
		}
		goOn()
		if res := <-guess; !detachedOnce(res, cs) {
			t.Errorf("the guess yielded %x and %v, want chunk 0 and one error wrapping remote.ErrTransient", hashes(res.cs), res.errs)
		}
		noWaiters(t, e.s)
	})
}

// closedCuts checks that member b's get half detached want callers for another
// flow's close and none as behind, so a row's reader reached its path.
func closedCuts(t *testing.T, r *probeRig, b member, want uint64) {
	t.Helper()
	if ss := storeStats(t, r.s, b.id, pool.FetchHalf); ss.Detached.FlowClosed != want || ss.Detached.Behind != 0 {
		t.Errorf("Detached = %d for a close and %d behind, want %d and 0", ss.Detached.FlowClosed, ss.Detached.Behind, want)
	}
}
