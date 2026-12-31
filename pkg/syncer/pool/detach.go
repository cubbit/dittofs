package pool

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer/pool/internal/sched"
)

// Detaching (RFC 3 §4.3): a caller that holds the others of its flight back
// is cut from it and keeps the chunk it holds, and closing a flow cuts the
// other flows' callers from the fetches it started.

// detachedBuf is one detached buffer (RFC 3 §2.2): a chunk the callers cut at
// it still hold while the codec decodes on into a fresh buffer, holding one
// slot of the half's detached-buffer semaphore, which the last of them to
// let go returns. The flight holds a reference of its own until the chunk is
// handed, so a caller cut and letting go at once never returns a slot another
// caller cut at the same chunk is about to share.
type detachedBuf struct {
	sem  chan struct{}
	refs atomic.Int32
}

// release lets go of one reference, returning the slot with the last.
func (b *detachedBuf) release() {
	if b.refs.Add(-1) == 0 {
		<-b.sem
	}
}

// hold waits until no caller of fl still holds the chunk just handed,
// cutting those that hold the others back, and reports whether it called
// keep, the chunk's Keep, for them (RFC 3 §4.3). A chunk held past the detach
// bound, as the watchdog finds it, has its holders cut while another caller
// waits; one only guesses hold while a demand waits is cut once the watchdog
// finds it so at two ticks in a row, or at the first when the chunk was held
// past the detach bound already, counted both behind and preempted. Before it cuts, the flight takes a
// slot of the half's detached-buffer semaphore, holding no lock and waiting
// while every slot is taken (RFC 3 §2.2); every caller cut at one chunk shares
// that slot and the buffer Keep leaves them. A holder that moves past the
// chunk while the flight waits for a slot is not cut.
//
// decision: the detach bound runs only where another caller waits, since
// RFC 3 §2.10 states it for a joined caller and nobody else is held back: a
// lone caller is never cut, and neither are callers that all hold the chunk,
// which cut together would leave the flight with nobody and have each fetch
// again. The bound is read by the floor's watchdog, once a second, so no
// timer is made per chunk. Cut slow callers that hold nobody back too if a
// stalled reader is seen holding a worker past its use.
//
// decision: the slot is a channel of the fetch pool's size, not a weighted
// semaphore, since every detached buffer counts one (RFC 3 §2.10). A fetch
// at the cap takes the first slot any release returns, which comes no later
// than the oldest buffer's release RFC 3 §2.2 has it wait for, and fetches
// waiting together take slots in no set order. Order them if a fetch is seen
// starved at the cap while others take slots.
func (fl *flight) hold(keep func()) (kept bool) {
	var b *detachedBuf
	for {
		fl.mu.Lock()
		holding, waits, guesses, demand := fl.tally()
		behind, stale := fl.chunk.behind, fl.chunk.stale
		fl.mu.Unlock()
		if !holding {
			break
		}
		preempt := guesses && demand && stale
		cut := preempt || waits && behind
		if !cut {
			if b != nil {
				// The cut it was taken for no longer holds.
				b.release()
				b = nil
			}
			<-fl.wake
			continue
		}
		if b == nil {
			select {
			case fl.h.bufs <- struct{}{}:
				b = &detachedBuf{sem: fl.h.bufs}
				b.refs.Store(1)
			case <-fl.wake:
			}
			continue // judge the cut again: a wait at the cap can be long
		}
		if fl.h.cutHook != nil {
			fl.h.cutHook()
		}
		if fl.h.cutHolders(fl, b, preempt) > 0 && !kept {
			kept = true
			if keep != nil {
				keep()
			}
		}
	}
	if b != nil {
		b.release()
	}
	return kept
}

// tally reports whether a caller of fl holds the chunk being handed, whether
// one waits, whether every holder is a guess, and whether a demand waits. A
// caller waits once it moved past the chunk or wants a later one, until it
// was handed every chunk it joined for, and unless it was cut. The caller
// holds fl.mu.
//
// decision: a whole-block caller that moved past the block's last chunk
// counts as waiting until the stream's end, since nothing before the end says
// it was the last, so a whole-block caller holding the last chunk past the
// detach bound is cut though it was handed every byte. Stop counting such a
// waiter once the index says the last chunk was handed, if whole-block
// readers are seen failed at their end.
//
// decision: a guess holds a demand back, for RFC 3 §4.3's "as soon as", once
// the watchdog finds it alone holding a waiting demand's chunk at two ticks in
// a row, between one and two seconds, not the moment the demand waits: a
// demand that joins wanting a later chunk, or moves past the chunk first,
// waits before the guess's loop body has had its turn, and cutting then ends
// almost every prefetch a demand joins. Use a timer per flight if a demand's
// wait behind a guess shows in a read's latency.
func (fl *flight) tally() (holding, waits, guesses, demand bool) {
	guesses = true
	for _, cr := range fl.callers {
		switch {
		case cr.held:
			holding = true
			guesses = guesses && cr.class == sched.Speculation
		case cr.cut:
			// Cut and moved past its chunk, it is leaving.
		case cr.wants == nil || cr.wi < len(cr.wants):
			// One handed every chunk it joined for is leaving, and waits
			// on nothing.
			waits = true
			demand = demand || cr.class == sched.Demand
		}
	}
	return holding, waits, guesses, demand
}

// cutHolders cuts every caller of fl still holding the chunk being handed,
// each given a share of b, and returns how many it cut. A caller not cut yet
// is cut as behind, its stream ending with errDetached once it iterates; one
// a close marked keeps the close's outcome (see cutClosed). It runs on the
// flight's goroutine.
func (h *half) cutHolders(fl *flight, b *detachedBuf, preempt bool) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	fl.mu.Lock()
	// Judged again under both locks: the last waiter may have left since.
	if _, waits, guesses, demand := fl.tally(); !waits || preempt && (!guesses || !demand) {
		fl.mu.Unlock()
		return 0
	}
	fl.cuts = fl.cuts[:0]
	for _, cr := range fl.callers {
		if !cr.held {
			continue
		}
		if !cr.cut {
			cr.cut, cr.cutErr = true, cr.flow.errDetached("it fell behind the fetch it joined")
			fl.cl.sh.detachedBehind.Add(1)
			if preempt {
				fl.cl.sh.preempted.Add(1)
			}
		}
		cr.held = false
		b.refs.Add(1)
		stop := context.AfterFunc(cr.ctx, b.release)
		cr.letGo = func() {
			if stop() {
				b.release()
			}
		}
		fl.cuts = append(fl.cuts, cr)
	}
	fl.mu.Unlock()
	for _, cr := range fl.cuts {
		fl.detachLocked(cr)
	}
	return len(fl.cuts)
}

// cutEnd ends c's part in the flight it was cut from: it yields the cut's
// error once, or reports that c's run goes on to fetch what it was not handed
// again (see fetch), joining another flight or on its own flow.
func (fl *flight) cutEnd(c *caller, yield func(remote.Chunk, error) bool) bool {
	fl.mu.Lock()
	err := c.cutErr
	fl.mu.Unlock()
	if err == nil && !fl.restNamed(c) {
		err = c.flow.errDetached("the flow that started its fetch closed")
	}
	if err != nil {
		yield(remote.Chunk{}, err)
		return false
	}
	fl.mu.Lock() // past is the flight lock's (see mu)
	c.again, c.alone, c.past = true, false, c.class != sched.Speculation
	fl.mu.Unlock()
	return true
}

// errDetached ends the stream of a caller cut from its fetch, naming the
// store and why (RFC 3 §4.3). It wraps remote.ErrTransient: the caller is
// told to fetch again.
//
// decision: a cut hands health no outcome, since it says nothing about the
// store, and fails the transfer for no other caller. Count it toward health if
// a store is ever seen holding readers back.
func (f *flow) errDetached(why string) error {
	return fmt.Errorf("syncer: %w: store %q: detached: %s", remote.ErrTransient, f.store.name, why)
}

// overdue marks each flight whose chunk has been held for the detach bound
// while another caller waits as behind, or found held by guesses alone while
// a demand waits at this tick and the one before as stale, waking it to cut
// the holders (see hold). The watchdog calls it at each tick, so callers that all held the
// chunk past the bound and move past it between two ticks hold nobody back;
// the caller holds the lock.
//
// ponytail: a holder is cut up to a watchdog step past the detach bound. Give
// each flight a timer if a stalled reader's extra second shows in a read's
// latency.
func (h *half) overdue(now time.Duration) {
	for _, fls := range h.flights {
		for _, fl := range fls {
			fl.mu.Lock()
			holding, waits, guesses, demand := fl.tally()
			guessing := holding && guesses && demand
			switch {
			case !holding || !waits:
			case !fl.chunk.behind && now-fl.chunk.at >= detachBound:
				fl.chunk.behind, fl.chunk.stale = true, guessing
				fl.signal()
			case guessing && fl.chunk.suspect && !fl.chunk.stale:
				fl.chunk.stale = true
				fl.signal()
			}
			fl.chunk.suspect = guessing
			fl.mu.Unlock()
		}
	}
}

// cutClosed cuts, as f closes, the callers of other flows from the fetches f
// started, and f's callers from the fetches other flows started (RFC 3 §1.3,
// §4.3): the first fetch again what they were not handed, on their own flows,
// counted detached for a flow closed; the second are refused as closed, like
// f's queued calls. A caller holding a chunk is cut as it moves past it, so
// no buffer is kept for it unless the detach bound cuts it first; any other is
// cut at once. A fetch f started that a demand re-homed to another flow's
// queue stays there for f's callers, as RFC 3 §4.3 leaves a closed flow's
// read, and its dispatch refuses it, unless it is a guess not dispatched yet,
// which demote refuses as the cut callers leave (see rehome). The caller holds
// the lock.
//
// decision: a cut caller of another flow fetches again inside its call
// rather than being yielded errDetached, as it does when the close's refusal
// ends the fetch first, so a share's removal fails no read of another share
// (RFC 3 §4.3), and, a guess aside, past its queue length and the waiter
// bound, and through an unhealthy direction when served (see fetch and
// gate); its fetch is not joined again, since joinable passes over a closed
// flow's flights. A call not served is refused in a turned direction, as the
// queued fetch it rode would have been. Only a caller whose rest cannot be
// named, a whole-block caller handed chunks before the index was reported,
// is yielded errDetached; yield it to every one if the engine is to decide where such a
// read goes on.
func (h *half) cutClosed(f *flow) {
	var fls []*flight
	for _, l := range h.flights {
		fls = append(fls, l...)
	}
	var now []*caller
	for _, fl := range fls {
		owner := fl.starter.flow == f
		now = now[:0]
		fl.mu.Lock()
		for _, cr := range fl.callers {
			if cr.cut || owner == (cr.flow == f) {
				continue
			}
			cr.cut = true
			if owner {
				fl.cl.sh.detachedClosed.Add(1)
				cr.served = fl.ran && cr.class != sched.Speculation
			} else {
				cr.cutErr = f.refusal(sched.Closed)
				fl.cl.sh.refused[sched.Closed].Add(1)
			}
			if !cr.held {
				now = append(now, cr)
			}
		}
		fl.mu.Unlock()
		for _, cr := range now {
			fl.detachLocked(cr)
		}
	}
}
