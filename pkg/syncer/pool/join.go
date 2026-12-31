package pool

import (
	"context"
	"errors"
	"slices"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool/internal/sched"
)

// Single flight (RFC 3 §4.3): a call joins a fetch in flight that will bring
// the chunks it wants rather than start another get.
//
// decision: a call reads its want for each chunk's hash, beyond the lengths
// RFC 3 §1.3 lets it sum, since joining is keyed by chunk: a chunk is matched
// to a flight's by its hash alone, the bytes a hash names being one, wherever
// in the block the call found it.

// errCapped is join's answer to a close's refetch refused at its flow's cap of
// joined callers: attach starts it a fetch of its whole run instead.
var errCapped = errors.New("pool: a close's refetch at its flow's cap of joined callers")

// flightKey names the flights of one block on one store: one name can exist
// on two stores.
type flightKey struct {
	store syncer.StoreID
	name  remote.Name
}

// fetch serves a call of class c on f, of name and want: it walks want in
// order as runs, each joined to one flight that will still bring all of it
// or fetched as one get of its own, served one after the other. A run whose
// flight ended whole without every chunk it wanted, or with an error that is
// not the run's (see foreign), goes on from the first missing one, fetched
// again: on its own after a failure it may not read (another chunk's
// corruption, its own chunk's at another range, or a corruption or invalid
// range naming no chunk), and joining one another's after another flow's
// close. After that close the rest of the call, unless a guess's, is admitted
// past its queue's length and the waiter bound, and through a direction
// turned unhealthy when served (see gate; RFC 3 §4.3): it was let in once,
// and a close detaches it without failing it, save a call cut from a fetch
// still queued in a turned direction, refused as that fetch would have
// been; a refused guess fails no reader. Any other error or refusal is
// yielded once and ends the call.
//
// decision: past the queue's length and the half's waiter bound alike, as the
// caller it replaces rode the closed flow's fetch (RFC 3 §2.9, S20 amended):
// one refetch at a time for each caller a close cut, and no bound past that.
// Queued, the refetch counts against its flow's cap of joined callers, so its
// flow joins no more while it waits; but a cut caller leaves its join at the
// cut and is added again only once its reader moves on, and a starter whose
// fetch another flow's demand moved held no join at all, so repeated closes
// can stack refetches past the cap. The pass holds for the rest of the call,
// however attach splits it and through a later failure, so a close fails no
// reader for the queue, the bound or a direction that turned under its get;
// past the chunks the cut run wanted, that rest is one get at a time the
// closed flow's fetch would not have made. Narrow the pass to the cut run's
// chunks if cut calls are seen spending a turned store's retry budget. Keep
// the cut caller's join, or the starter's entry, until its refetch takes it
// over if closes are seen holding halves past the bound.
//
// ponytail: a call spanning several flights pays one latency per run, each
// run looked up only once the run before it ended, so a flight may pass a
// later run's chunks meanwhile and that run is fetched again. Attach every
// run at call time if a profile of mixed reads shows it.
func (h *half) fetch(ctx context.Context, f *flow, c sched.Class, name remote.Name, want []remote.ChunkRange, census remote.Census, yield func(remote.Chunk, error) bool) {
	// past and served are set once a close cut the call: its rest is
	// admitted past, and when served through a turned direction (see the
	// decision and gate).
	own, past, served := false, false, false
	for {
		cr := &caller{flow: f, class: c, ctx: ctx, ch: make(chan remote.Chunk), gone: make(chan struct{}), past: past, served: served}
		fl, run, err := h.attach(ctx, cr, name, want, census, own)
		if err != nil {
			yield(remote.Chunk{}, err)
			return
		}
		if !fl.stream(ctx, cr, yield) {
			return
		}
		switch {
		case cr.again:
			// The flight's error was not this run's, or the run was cut
			// by the close of the flow that owns the flight: what it was
			// not handed is fetched again. After another flow's close it
			// may join the fetch another caller of the closed one starts.
			//
			// decision: after a failure it may not read (see foreign:
			// another chunk's corruption or invalid range, its own chunk's at
			// another range, or one naming no chunk), it fetches on its own,
			// so it never joins one failing fetch after another; N such callers of one
			// flight then make N gets of their rests, not one shared get. Let
			// them join a fresh flight that brings none of the failed bytes if a
			// corrupt block's many readers are seen multiplying gets.
			if len(want) == 0 && cr.got > 0 {
				// A whole-block run goes on by the block's index (see
				// foreign), reported before any chunk was handed.
				want = fl.index
			}
			// Sticky: a pass a close gave holds for the call's rest.
			want, own, past, served = want[cr.got:], cr.alone, past || cr.past, served || cr.served
			if len(want) == 0 && cr.got > 0 {
				return // all handed: an empty want would ask for the whole block
			}
			continue
		case len(want) == 0:
			return
		case cr.wants == nil:
			// Its own flight, ended whole: the run is served.
			want = want[run:]
		default:
			want = want[cr.got:]
		}
		if len(want) == 0 {
			return
		}
		// A joined run that got nothing is fetched on its own, so a flight
		// that never brings its chunk is not joined again and again.
		own = cr.wants != nil && cr.got == 0
	}
}

// attach joins cr to a flight of the block that will bring want's first
// chunks, unless own, or starts one for the longest run no flight brings,
// and returns it with the length of the run cr is attached for. An empty
// want joins only a whole-block flight that has handed nothing yet.
//
// decision: a joiner's census is dropped, the flight reading the starter's,
// since a block's census is the same for every caller. Carry the joiner's if
// one block's census can ever differ between callers.
func (h *half) attach(ctx context.Context, cr *caller, name remote.Name, want []remote.ChunkRange, census remote.Census, own bool) (*flight, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	key := flightKey{store: cr.flow.store.id, name: name}
	run := len(want)
	// One critical section from the search to the new flight's listing, so
	// calls arriving together on one block make one get.
	h.mu.Lock()
	defer h.mu.Unlock()
	if !own {
		for _, fl := range h.flights[key] {
			n, err := h.join(fl, cr, want)
			if err == errCapped {
				own = true // every flight's join would meet the same cap
				break
			}
			if err != nil {
				return nil, 0, cr.flow.refusal(err)
			}
			if n > 0 {
				return fl, n, nil
			}
		}
	}
	if !own {
		// Its own run stops at the first chunk a flight brings: each of
		// want's hashes past the first maps to its lowest index, built at
		// the first ranged flight that may bring one, and the joinable
		// flights' positions still to come are looked up in it. A
		// whole-block flight adds none: the loop above joined any that
		// brings a chunk.
		var at map[[32]byte]int
		for _, fl := range h.flights[key] {
			if run <= 1 {
				break
			}
			if !h.joinable(fl, cr.class) {
				continue
			}
			fl.mu.Lock()
			if len(fl.callers) > 0 && len(fl.want) > 0 {
				if at == nil {
					at = make(map[[32]byte]int, run-1)
					for k := 1; k < run; k++ {
						if _, ok := at[want[k].Hash]; !ok {
							at[want[k].Hash] = k
						}
					}
				}
				for _, w := range fl.want[fl.handed:] {
					if k, ok := at[w.Hash]; ok && k < run {
						run = k
					}
				}
			}
			fl.mu.Unlock()
		}
	}
	if h.startHook != nil {
		h.startHook()
	}
	fl, err := h.startFlight(ctx, cr, name, want[:run], census)
	return fl, run, err
}

// joinable reports whether a caller of class c may join fl at all: its entry
// is queued or holds a worker, the flow that started it is open, since its
// close cuts the other flows' callers (see cutClosed), and a background caller
// never joins a queued guess. The caller holds the lock.
//
// decision: only a demand re-homes or promotes, so a background caller
// joining a queued speculative fetch would wait in the speculation class: it
// queues its own fetch instead. It joins a running one, which is not
// promoted. RFC 3 §4.3 names the demand alone, and background is
// deferrable (§2.9). Let background re-home too if relocation reads are seen
// waiting behind guesses of the blocks they copy.
func (h *half) joinable(fl *flight, c sched.Class) bool {
	e := &fl.cl.e
	if !e.Busy() || fl.starter.flow.closed.Load() {
		return false
	}
	_, queued := h.waiting[e]
	return c != sched.Background || e.Class != sched.Speculation || !queued
}

// join attaches cr to fl for the chunks of want fl will still bring, and
// returns how many of want's first chunks that is, zero when fl brings none
// or cr may not join it. A join passes admission as a call does, the flow
// closed and the direction's health first, then its flow's cap of joined
// callers per class, the queue length, outside the half's waiter bound, so
// no flow's joins refuse another flow's call (RFC 3 §2.9); its refusal is
// returned with nothing attached, but a close's refetch at its flow's cap,
// answered errCapped. A demand joining a queued speculative or
// background entry re-homes it to its own flow in the demand class, and one
// joining a running one promotes it. The caller holds the lock.
func (h *half) join(fl *flight, cr *caller, want []remote.ChunkRange) (int, error) {
	if !h.joinable(fl, cr.class) {
		return 0, nil
	}
	fl.mu.Lock()
	n := fl.brings(want)
	if n == 0 {
		fl.mu.Unlock()
		return 0, nil
	}
	f, e := cr.flow, &fl.cl.e
	err := h.gate(f, cr.served)
	if err == nil {
		err = h.s.Join(sched.FlowKey(f.id), cr.class, e)
		if err == sched.QueueFull && cr.past {
			// It fetches its whole run on its own instead, past its
			// queue's length.
			fl.mu.Unlock()
			return 0, errCapped
		}
		if err != nil {
			err = h.refused(f, err)
		}
	}
	if err != nil {
		fl.mu.Unlock()
		return 0, err
	}
	if len(want) > 0 {
		cr.wants = want[:n]
	}
	cr.base = fl.handed
	fl.callers = append(fl.callers, cr)
	fl.mu.Unlock()
	fl.signal() // a demand waiting may preempt a guess holding a chunk (see hold)

	// A join that converts the entry leaves its starter among its flow's
	// callers waiting, in the entry's class, so the starter's flow's
	// waiters stay as they were.
	f.halves[h.i].waiters[cr.class].Add(1)
	f.store.halves[h.i].joined.Add(1)
	if cr.class == sched.Demand && e.Class != sched.Demand {
		if _, queued := h.waiting[e]; queued {
			h.rehome(fl.cl, f)
		} else {
			h.s.Promote(e)
		}
	}
	h.dispatch()
	return n, nil
}

// rehome moves cl, queued, to flow f's demand queue, its queue depth and
// any waiter of its own with it. The caller holds the lock.
//
// decision: its flow stays the starter's for its refusals and its retries'
// backoff, which read the same store, budget and health, so a close of the
// starter's flow cuts its callers of other flows at once, each fetching again
// on its own flow (see cutClosed): one more get for the chunks they share, and
// one for each run no other caller brings, against a fetch that moves whole
// to f (RFC 3 §4.3). The entry itself stays queued on f, or in its throttled
// backoff, for the starter's own callers, since the scheduler closes only the
// entries on the starter's flow and the backoff waits on its clock, its
// wake-up and its ctx; its dispatch or its next try refuses them. A guess not
// dispatched yet, its starter its one caller left once the cut ones leave, is
// refused at the close itself, as demote admits it again on the closed flow.
// Until then it holds f's demand queue, so the cut callers' own fetches on f wait behind
// it, up to the backoff's end. Move the flow with the entry if starters
// closing under re-homed fetches show in the get count, and refuse the entries
// the starter queued on other flows at its close if callers are seen waiting
// for that refusal.
//
// decision: what its throttled tries owed before the move, cl.owed, moves
// with it, so f pays at Done for the hold its starter's loop body took past
// the charges. The transfer, its queue place and its retries are f's from
// here on, and a guess is moved only by a demand that needs its chunks; the
// scheduler charges a flow only at a transfer's end, and the starter's flow
// may have nothing left to correct. Settle owed to the starter's flow here,
// through a charge of its own, if re-homed guesses are seen to put demand
// flows in debt for speculation.
func (h *half) rehome(cl *call, f *flow) {
	h.queued(cl, -1)
	h.s.Rehome(&cl.e, sched.FlowKey(f.id))
	cl.fh = &f.halves[h.i]
	h.queued(cl, 1)
	cl.sh.rehomed.Add(1)
}

// demote moves fl's entry, moved to the demand class by a demand that joined
// it, back to its starter's flow and class once no demand caller is left, so a
// demand queue holds no entry past its demands (RFC 3 §4.3). A background read,
// queued fresh or again after a throttled try, re-homed or promoted, is
// returned to its own background queue past the queue's length, never refused,
// since a refusal would fail a read admitted and still wanted because another
// flow's demand left (RFC 3 §4.3: one reader's timeout fails no other); its
// flow's next background call is refused until the queue drains. Its join marks
// stay, so its other callers keep it from displacement. A guess not dispatched
// yet is admitted again as a fresh call once its starter is its one caller
// left, so speculation stays bounded by its own queue (RFC 8 §7.4): at its
// queue's tail, as the youngest guess, its wait counted from there, and a full
// waiter bound may displace another flow's entry for it. Its starter's queue
// may refuse it, and the starter is then yielded that refusal, as a guess's
// caller can be. A running entry is not moved, and a background read is judged
// again once a throttled try requeues it; it goes to its starter's flow even
// once its starter left, as the fetch stays that flow's (RFC 3 §4.3). The
// caller holds the lock, not fl's.
//
// decision: a background read whose starter's flow has closed stays where it
// is, since that flow has left the scheduler and its starter is ended by the
// close's refusal once the entry runs. Remove it and refuse its starter at once if
// such reads are seen holding demand queues.
//
// decision: a guess its loop requeued after a dispatch stays where it is,
// since its wait and backoff belong to that loop, not to the queue; and one
// any other caller still waits on stays too, since the re-add clears its
// join marks and would leave those callers' entry displaceable. Move these
// too, through a move to the speculation queue that keeps the marks, as
// Return moves a background read, if guesses are seen holding demand queues
// past their demands.
func (h *half) demote(fl *flight) {
	e, st := &fl.cl.e, fl.starter
	fl.mu.Lock()
	alone := len(fl.callers) == 1 && fl.callers[0] == st
	fl.mu.Unlock()
	if fl.demanded() || e.Class == st.class {
		return
	}
	if st.class == sched.Background {
		if _, queued := h.waiting[e]; !queued || st.flow.closed.Load() {
			return
		}
		h.queued(fl.cl, -1)
		h.s.Return(e, sched.FlowKey(st.flow.id))
		fl.cl.fh = &st.flow.halves[h.i]
		h.queued(fl.cl, 1)
		h.dispatch()
		return
	}
	// A dispatched entry is never moved: dispatch clears fl.cl.fl.
	if !alone || fl.cl.fl == nil || !h.s.Remove(e) {
		return
	}
	h.unqueue(fl.cl)
	h.unlist(fl) // admitLocked lists it again
	converted := e.Converted()
	e.Flow, e.Class = sched.FlowKey(st.flow.id), st.class
	fl.cl.fh = &st.flow.halves[h.i]
	if err := h.admitLocked(fl.cl); err != nil {
		// Still converted: the starter's leave drops its waiter.
		fl.cl.fl = nil
		fl.endLocked(st.flow.refusal(err))
		return
	}
	if converted {
		// The starter waits on its own entry again, counted by its queue.
		st.flow.halves[h.i].waiters[st.class].Add(-1)
	}
}

// brings returns how many of want's first chunks fl will still bring, in
// order, matched by hash against the positions it has not handed yet. A
// whole-block flight brings every chunk until it hands its first, and is the
// only flight an empty want joins, which this reports as 1. A flight with no
// caller left brings nothing: it is being cancelled. The caller holds fl.mu.
//
// ponytail: a whole-block flight is joined only before it hands a chunk,
// since nothing says which chunks it passed before its index is known, and
// a chunk is matched by a scan of the flight's positions, O(n) for the
// format's cap of chunks, each join under the half's lock. Join a whole-block
// flight past its start by its index once a whole-block get reports it, and
// index positions by hash if a profile of a read storm on one block shows
// the scan.
func (fl *flight) brings(want []remote.ChunkRange) int {
	if len(fl.callers) == 0 {
		return 0
	}
	if len(fl.want) == 0 {
		if fl.handed > 0 {
			return 0
		}
		return max(len(want), 1)
	}
	n := 0
	for i := fl.handed; n < len(want); i++ {
		for i < len(fl.want) && fl.want[i].Hash != want[n].Hash {
			i++
		}
		if i == len(fl.want) {
			break
		}
		n++
	}
	return n
}

// unlist takes fl out of the half's flights, so no call joins it from here
// on. The caller holds the lock.
func (h *half) unlist(fl *flight) {
	fs := h.flights[fl.key]
	i := slices.Index(fs, fl)
	if i < 0 {
		return
	}
	if fs = slices.Delete(fs, i, i+1); len(fs) == 0 {
		delete(h.flights, fl.key)
	} else {
		h.flights[fl.key] = fs
	}
}
