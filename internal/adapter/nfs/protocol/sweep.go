package protocol

import (
	"context"
	"slices"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/cb"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// SweepPeriod is how often the registry's sweep runs: the proposals past
// their lease, then each client's back channel steps.
const SweepPeriod = 5 * time.Second

// sweepDownWait bounds the ChannelDowns of one sweep together, as a closing
// connection's cleanup is bounded (RFC 20 section 4.7): a slow store holds a
// sweep at most this long past its steps in memory.
const sweepDownWait = 30 * time.Second

// Ticker is what the sweep waits on between its runs: the host's clock in
// production, a test's in a test.
type Ticker interface {
	After(d time.Duration) <-chan struct{}
}

// sweeper is the registry's periodic sweep: cancel ends it, a run's service
// calls included, and done is closed once its goroutine has returned.
type sweeper struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// Run starts the registry's sweep on t, one run every SweepPeriod, until
// Close ends it. It is called once, before Close.
func (s *Sessions) Run(t Ticker) {
	ctx, cancel := context.WithCancel(context.Background())
	w := &sweeper{cancel: cancel, done: make(chan struct{})}

	s.mu.Lock()
	s.sweeps = w
	s.mu.Unlock()

	go func() {
		defer close(w.done)

		for {
			select {
			case <-ctx.Done():
				return
			case <-t.After(SweepPeriod):
				s.tick(ctx)
			}
		}
	}()
}

// halt ends the sweep Run started, if any, and waits for it to return: a
// run in progress ends first, its ChannelDown in flight cancelled. Safe to
// call more than once.
func (s *Sessions) halt() {
	s.mu.Lock()
	w := s.sweeps
	s.mu.Unlock()

	if w == nil {
		return
	}

	w.cancel()
	<-w.done
}

// sweptClient is one client the sweep steps through: its limiter and the
// back channels of its sessions, collected under the registry's lock.
type sweptClient struct {
	id    vfs.ClientID
	lim   *limiter
	backs []*BackChannel
}

// tick is one run of the sweep, until ctx ends: the proposals past their lease first, so a
// slow store never delays them; then, for each client whose back-channel
// lock is free now, the steps in memory on each back channel (calls past
// their deadline dropped, held recalls sent again, a silent channel unbound
// and its client's ChannelDown made owed, the calls a silent channel holds
// carried, the calls an ended session left sent on the latest live channel);
// then the owed ChannelDowns, one at a time under one context, each under its
// client's lock as a close's is. The registry's lock is held only to collect
// the clients, never across a service call, and a client busy, a bind of it
// running, is left to the next run.
//
// decision: a silent client's path, a ChannelDown the service failed, or the
// one a failed back bind leaves owed, since its request makes no second call
// that changes state, reaches the record up to one sweep period late, and an
// OPEN in that window may be offered a delegation that is then revoked at its
// recall deadline. Overturned if that is seen: the owed mark would then be
// made before the OPEN, the silent check on the SEQUENCE and the rest by
// waking the sweep at once.
func (s *Sessions) tick(ctx context.Context) {
	s.Sweep()

	s.mu.Lock()

	cls := make([]sweptClient, 0, len(s.limits))

	for id, lim := range s.limits {
		c := sweptClient{id: id, lim: lim}

		for _, sess := range s.byClient[id] {
			if sess.Back != nil {
				c.backs = append(c.backs, sess.Back)
			}
		}

		cls = append(cls, c)
	}

	s.mu.Unlock()

	for _, c := range cls {
		if !c.lim.back.TryLock() {
			continue
		}

		for _, b := range c.backs {
			// A client marked already, whose silent channel a bind gave a
			// connection again, owes no second ChannelDown.
			if b.sweepLocked() && !c.lim.marked.Load() {
				c.lim.owed = true
			}

			// A silent channel sends nothing again, so the calls it holds,
			// those the sweep just took from its connections included, go
			// to the client's next live channel now, not at its session's
			// end.
			//
			// decision: a call in flight on the silenced channel is carried
			// though the client may have read it, since the sweep forgot its
			// XID and no answer to it can be applied; the cost is up to two
			// more CB_RECALLs on another session, the carried one and, when
			// the client answers it NFS4ERR_BAD_STATEID, the sweep's one
			// send again. Overturned if a client is seen mishandling them.
			if b.silentHolds() {
				s.carryLocked(c.id, c.lim, b)
			}
		}

		s.sendCarriedLocked(c.id, c.lim)

		c.lim.back.Unlock()
	}

	if s.down == nil {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, sweepDownWait)
	defer cancel()

	for _, c := range cls {
		if ctx.Err() != nil || s.stopping.Load() {
			return
		}

		if !c.lim.back.TryLock() {
			continue
		}

		if c.lim.owed {
			s.downLocked(ctx, c.id, c.lim)
		}

		c.lim.back.Unlock()
	}
}

// sweepLocked is the registry's sweep on the channel, with the client's
// back-channel lock held by the caller: every call past its deadline, held or
// in flight, is dropped with its slot retired (RFC 24 section 5.1), and so is
// every held recall past its own. A channel then silent is unbound from its
// connections without closing them, since a client may carry its fore
// channel on the same one, each pair's hold released and its calls held,
// and it reports whether it did: a silent channel is never sent on again, so
// the client's path is down. Otherwise each call held on its slot goes out
// again on its slot and sequence ID, as a bind sends it, and each held recall
// not yet sent again goes out once as a new call, on a slot free now, never
// waiting for one. A resend does not look the grant up first: a recall of a
// grant returned meanwhile costs one more round trip.
func (b *BackChannel) sweepLocked() (silenced bool) {
	b.mu.Lock()

	now := b.clk.Elapsed()

	for i := range b.tab {
		sl := &b.tab[i]
		if !sl.busy || sl.call == nil || now-sl.call.first < backCallDeadline {
			continue
		}

		if sl.call.w != nil {
			sl.call.w.forget(sl.call.xid)
		}

		sl.busy, sl.retired, sl.call = false, true, nil
	}

	b.overtaken = slices.DeleteFunc(b.overtaken, func(r heldRecall) bool {
		return now-r.first >= backCallDeadline
	})

	if b.silentLocked() {
		gone := b.conns
		b.conns = nil

		for i := range b.tab {
			if e := b.tab[i].call; e != nil && e.c != nil {
				e.w.forget(e.xid)
				e.c, e.w, e.xid = nil, nil, 0
			}
		}

		b.wakeLocked()
		b.mu.Unlock()

		for _, p := range gone {
			p.w.unlist(b)

			if p.rel != nil {
				p.rel()
			}
		}

		return len(gone) > 0
	}

	// A call held on its slot, one the client answered NFS4ERR_DELAY, goes
	// out again whole on the connection bound last, as a bind sends it.
	//
	// decision: it has no wait of its own: the next sweep, bind or close
	// sends it, at once or up to SweepPeriod after the DELAY, though RFC 8881
	// section 15.1.1.3 has a delayed request sent again after a period of
	// time. Overturned if a client is seen answering NFS4ERR_DELAY to an early
	// re-send and NFS4_OK only to a later one.
	var (
		msgs [][]byte
		p    backPair
	)

	if len(b.conns) > 0 {
		p = b.conns[len(b.conns)-1]
		msgs = b.resendLocked(b.retireHeldLocked(), p)
	}

	var out []placedCall

	for i := range b.overtaken {
		r := &b.overtaken[i]
		if r.sent || len(b.conns) == 0 {
			continue
		}

		idx, ok := b.takeLocked()
		if !ok {
			break
		}

		e, p, err := b.placeLocked(idx, []cb.Argop{{Op: cb.OpRecall, Recall: r.args}})
		if err == nil {
			r.sent = true
			e.first = r.first
			out = append(out, placedCall{
				idx: idx,
				e:   e,
				p:   p,
			})
		}
	}

	b.wakeLocked()
	b.mu.Unlock()

	for _, m := range msgs {
		// As a bind's re-send: the outcome is the connection's own.
		_ = p.c.Send(cbHead{}, &resources.Buf{B: m}, 0)
	}

	for _, x := range out {
		// As a bind's re-send: the outcome is the connection's own.
		_ = b.deliver(x.idx, x.e, x.p)
	}

	return false
}
