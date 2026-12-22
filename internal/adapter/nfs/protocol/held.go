package protocol

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/cb"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
)

// The calls a back channel holds past their first send: recalls overtaken by
// their grant's reply, calls carried to another connection or session, and the
// placing of a held call on a free slot.

// giveLocked gives the freed slot idx to the client's oldest carried call
// when the channel can send it, adding the call placed to out for the caller
// to deliver with the mutex released, and otherwise as offerLocked does: a
// carried call goes ahead of new calls as slots free, a Send waiting for a
// slot among them.
func (b *BackChannel) giveLocked(idx int, out *[]placedCall) {
	if uint32(idx) <= b.target && len(b.conns) > 0 && !b.silentLocked() {
		if x, took := b.carryOnLocked(idx); took {
			if x.e != nil {
				*out = append(*out, x)
			}

			return
		}
	}

	b.offerLocked(idx)
}

// placeLocked records the call of ops on the slot idx, on the connection
// bound last, under an XID that connection's allocator draws, and encodes its
// message: the call and the pair it goes on are answered for deliver to
// queue once the channel's mutex, which the caller holds, is released. An
// encoding fault gives the slot back.
func (b *BackChannel) placeLocked(idx int, ops []cb.Argop) (*backCall, backPair, error) {
	p := b.conns[len(b.conns)-1]

	xid := p.w.draw()

	e := &backCall{
		xid: xid,
		c:   p.c,
		w:   p.w,
		seq: b.tab[idx].seq,
		op:  ops[0],
	}

	e.first = b.clk.Elapsed()
	b.tab[idx].busy, b.tab[idx].call = true, e
	p.w.assume(xid, b)

	if err := b.encodeLocked(uint32(idx), xid, ops); err != nil {
		b.cancelLocked(idx)

		return nil, backPair{}, fmt.Errorf("nfs: encode the callback to send: %w", err)
	}

	return e, p, nil
}

// deliver queues the call e placed on slot idx on its pair p, with the
// channel's mutex released.
func (b *BackChannel) deliver(idx int, e *backCall, p backPair) error {
	switch err := p.c.Send(cbHead{}, &resources.Buf{B: e.args}, 0); {
	case err == nil:
		return nil
	case errors.Is(err, net.ErrClosed):
		return nil
	default:
		b.mu.Lock()

		defer b.mu.Unlock()

		// The close's cleanup did not take the call first: the write fault
		// is the sender's own, and the slot is free for the next call.
		if b.tab[idx].call == e && e.c == p.c {
			b.cancelLocked(idx)
		}

		return err
	}
}

// heldRecall is one recall the client answered NFS4ERR_DELAY or
// NFS4ERR_BAD_STATEID: its arguments, its first sending's reading on the
// sessions' clock, which its deadline counts from, and whether the sweep
// sent it again already.
type heldRecall struct {
	args  cb.RecallArgs
	first time.Duration
	sent  bool
}

// carriedCall is one call a session's end or a silent channel left held,
// kept by the client's limiter: the operation it carries past CB_SEQUENCE and
// its first sending's reading on the sessions' clock, which its deadline
// counts from.
type carriedCall struct {
	op    cb.Argop
	first time.Duration
}

// endCallsPerSlot is how many calls one slot of a channel can leave for its
// end to carry: one the client refused at the RPC level (keepRefusedLocked
// keeps one per slot), one in flight on the slot, and one overtaken recall
// held to send again (holdOvertakenLocked holds one per slot).
const endCallsPerSlot = 3

// carryList is the calls a client's ended or silent sessions left held,
// oldest first, for the client's live back channels to send as new calls. Its
// mutex is the last lock of all, taken under a channel's: a slot that frees
// on an answer takes from it there.
type carryList struct {
	mu    sync.Mutex
	calls []carriedCall

	// room is the most calls the end of any channel that put calls on the
	// list while it held any can hand over: endCallsPerSlot calls per slot
	// of the largest such channel.
	room int
}

// add carries calls beside those carried, oldest first, from a channel of
// slots slots, keeping at most room of them, the oldest dropped past it.
func (l *carryList) add(slots int, calls ...carriedCall) {
	l.mu.Lock()

	defer l.mu.Unlock()

	if len(l.calls) == 0 {
		l.room = 0
	}

	if len(calls) > 0 {
		l.room = max(l.room, endCallsPerSlot*slots)
	}

	l.calls = append(l.calls, calls...)
	slices.SortStableFunc(l.calls, func(x, y carriedCall) int {
		return cmp.Compare(x.first, y.first)
	})

	if over := len(l.calls) - l.room; over > 0 {
		l.calls = slices.Delete(l.calls, 0, over)
	}
}

// placedCall is one call recorded on a slot under the channel's mutex, for
// deliver to queue once it is released.
type placedCall struct {
	idx int
	e   *backCall
	p   backPair
}

// heldLocked takes the calls of the ended channel the client has not
// answered, within their deadline, for the client's next back channel: those
// held on their slot or held to be sent again, and those in flight on a
// connection, whose XID it forgets. The session's end leaves no way to retry
// them over it (RFC 8881 section 2.10.6.2), and the delegation a recall
// names outlives the session (RFC 8881 section 18.37.3). Each slot it takes
// is retired, so a call is carried once; a slot whose call is past its
// deadline is retired as the sweep retires it. The caller holds the client's
// back-channel lock.
//
// decision: a call in flight at the session's end is carried though the
// client may have read it, since a client that destroys the session leaves
// the call unanswered there, and its answer could no longer be applied once
// the XID is forgotten; as the sweep's carry of a silenced channel's calls,
// the cost is up to two more CB_RECALLs on the next session, the carried one
// and, when the client answers it NFS4ERR_BAD_STATEID, one send again.
// Overturned if a client is seen mishandling a recall of a delegation it
// returned meanwhile.
func (b *BackChannel) heldLocked() []carriedCall {
	b.mu.Lock()

	defer b.mu.Unlock()

	return b.takeHeldLocked()
}

// takeHeldLocked is heldLocked with the channel's mutex held by the caller.
func (b *BackChannel) takeHeldLocked() []carriedCall {
	now := b.clk.Elapsed()

	var out []carriedCall

	for i := range b.tab {
		s := &b.tab[i]

		e := s.call
		if !s.busy || e == nil {
			continue
		}

		if now-e.first >= backCallDeadline {
			b.retireLocked(i)

			continue
		}

		if e.w != nil {
			e.w.forget(e.xid)
		}

		out = append(out, carriedCall{
			op:    e.op,
			first: e.first,
		})

		s.busy, s.retired, s.call = false, true, nil
	}

	b.expireOvertakenLocked(now)

	for _, r := range b.overtaken {
		if carriable(r, now) {
			out = append(out, carriedCall{
				op:    cb.Argop{Op: cb.OpRecall, Recall: r.args},
				first: r.first,
			})
		}
	}

	b.overtaken = nil

	return out
}

// endedLocked takes the calls a session's end carries from the channel for
// the client's next back channel: those the client refused at the RPC level,
// then those heldLocked takes, under one hold of the channel's mutex. An
// answer applied concurrently, which moves a call in flight to the refused
// calls, lands wholly before or after the take, so the call is taken once,
// as one or the other, and never falls between the two. The refused calls are
// taken first: the held take retires every slot it empties, which can leave
// the channel silent, and a silent channel's refused calls are dropped. The
// caller holds the client's back-channel lock.
func (b *BackChannel) endedLocked() []carriedCall {
	b.mu.Lock()

	defer b.mu.Unlock()

	return append(b.takeRefusedLocked(), b.takeHeldLocked()...)
}

// takeRefusedLocked takes the calls the client refused at the RPC level,
// within their deadline; none once the channel is silent. The caller holds
// the channel's mutex.
func (b *BackChannel) takeRefusedLocked() []carriedCall {
	refused := b.refused
	b.refused = nil

	if b.silentLocked() {
		return nil
	}

	return b.unexpiredLocked("refused", refused, b.clk.Elapsed())
}

// unexpiredLocked is calls, reusing its array, without those past their
// deadline at now, which it reports as dropped from the list named from. The
// caller holds the channel's mutex.
func (b *BackChannel) unexpiredLocked(from string, calls []carriedCall, now time.Duration) []carriedCall {
	all := len(calls)
	calls = slices.DeleteFunc(calls, func(c carriedCall) bool {
		return now-c.first >= backCallDeadline
	})
	b.expiredLocked(from, all-len(calls))

	return calls
}

// expireOvertakenLocked drops the held recalls past their deadline at now. It
// reports those not sent again: the call of one sent again is on a slot, or
// was answered. The caller holds the channel's mutex.
func (b *BackChannel) expireOvertakenLocked(now time.Duration) {
	unsent := 0
	b.overtaken = slices.DeleteFunc(b.overtaken, func(r heldRecall) bool {
		over := now-r.first >= backCallDeadline
		if over && !r.sent {
			unsent++
		}

		return over
	})
	b.expiredLocked("overtaken", unsent)
}

// keepRefusedLocked keeps c, a call the client refused at the RPC level,
// among those the session's end carries, dropping those past their deadline
// and, past one per slot, the oldest. The caller holds the channel's mutex.
func (b *BackChannel) keepRefusedLocked(c carriedCall) {
	b.refused = append(b.unexpiredLocked("refused", b.refused, b.clk.Elapsed()), c)

	if over := len(b.refused) - len(b.tab); over > 0 {
		b.refused = slices.Delete(b.refused, 0, over)
	}
}

// silentHolds reports whether the channel is silent and holds a call
// heldLocked would take.
func (b *BackChannel) silentHolds() bool {
	b.mu.Lock()

	defer b.mu.Unlock()

	if !b.silentLocked() {
		return false
	}

	now := b.clk.Elapsed()

	for i := range b.tab {
		if b.heldSlotLocked(i, now) {
			return true
		}
	}

	return slices.ContainsFunc(b.overtaken, func(r heldRecall) bool {
		return carriable(r, now)
	})
}

// heldSlotLocked reports whether slot i holds a call no connection sends,
// within its deadline: on a channel the sweep silenced, whose calls it
// unbound, every call heldLocked takes. The caller holds the channel's mutex.
func (b *BackChannel) heldSlotLocked(i int, now time.Duration) bool {
	e := b.tab[i].call

	return b.tab[i].busy && e != nil && e.c == nil && now-e.first < backCallDeadline
}

// carriable reports whether the held recall r is unsent and within its
// deadline: one heldLocked takes.
func carriable(r heldRecall, now time.Duration) bool {
	return !r.sent && now-r.first < backCallDeadline
}

// carryOnLocked puts the client's oldest carried call inside its deadline on
// the free slot idx, as a new call with the slot's own sequence ID that keeps
// its first sending's reading, so its deadline still counts from it, and
// drops the carried calls past theirs (RFC 24 section 5.1). It reports
// whether it took the slot: x is the call placed, for the caller to deliver
// with the mutex released, or holds none when its encoding failed, which gave
// the slot back. The caller holds the channel's mutex.
func (b *BackChannel) carryOnLocked(idx int) (x placedCall, took bool) {
	if b.carry == nil {
		return placedCall{}, false
	}

	now := b.clk.Elapsed()

	b.carry.mu.Lock()

	b.carry.calls = b.unexpiredLocked("carried", b.carry.calls, now)

	if len(b.carry.calls) == 0 {
		b.carry.mu.Unlock()

		return placedCall{}, false
	}

	c := b.carry.calls[0]
	b.carry.calls = slices.Delete(b.carry.calls, 0, 1)

	b.carry.mu.Unlock()

	e, p, err := b.placeLocked(idx, []cb.Argop{c.op})
	if err != nil {
		return placedCall{}, true
	}

	e.first = c.first

	return placedCall{
		idx: idx,
		e:   e,
		p:   p,
	}, true
}

// sendCarried sends the client's carried calls, oldest first, each on a slot
// free now, never waiting for one: a slot taken with none left to carry goes
// back. A silent channel, or one with no connection bound, sends none. The
// caller holds the client's back-channel lock.
func (b *BackChannel) sendCarried() {
	b.mu.Lock()

	if b.silentLocked() || len(b.conns) == 0 {
		b.mu.Unlock()

		return
	}

	var out []placedCall

	for {
		idx, ok := b.takeLocked()
		if !ok {
			break
		}

		x, took := b.carryOnLocked(idx)
		if !took {
			b.offerLocked(idx)

			break
		}

		if x.e != nil {
			out = append(out, x)
		}
	}

	b.mu.Unlock()

	for _, x := range out {
		// As a bind's re-send: the outcome is the connection's own.
		_ = b.deliver(x.idx, x.e, x.p)
	}
}

// holdOvertakenLocked holds the recall of e when the client's result for it,
// the first of rest, is NFS4ERR_DELAY or NFS4ERR_BAD_STATEID, for the sweep
// to send again as a new call: a recall answered NFS4ERR_DELAY is not
// complete (RFC 8881 section 20.2.4), and with no referring calls named,
// NFS4ERR_BAD_STATEID is most often a recall that overtook the reply
// granting the delegation. Any other result counts as delivered. The caller
// holds the channel's mutex.
//
// decision: a recall is held once however often the client answers it so,
// matched by its stateid, so the sweep sends it again once, and the channel
// holds at most one recall per slot, the slot count being the bound on a
// channel's calls; when full it drops the one held longest, in the order the
// client's answers arrived. Overturned if a re-send needs to know how many
// times a recall was answered so.
func (b *BackChannel) holdOvertakenLocked(e *backCall, rest []cb.Resop) {
	op := e.op
	if op.Op != cb.OpRecall || len(rest) == 0 || rest[0].Op != cb.OpRecall {
		return
	}

	if st := rest[0].Recall.Status; st != wire.NFS4ErrDelay && st != wire.NFS4ErrBadStateid {
		return
	}

	for _, r := range b.overtaken {
		if r.args.Stateid.Other == op.Recall.Stateid.Other {
			return
		}
	}

	b.overtaken = append(b.overtaken, heldRecall{args: op.Recall, first: e.first})
	if len(b.overtaken) > len(b.tab) {
		b.overtaken = slices.Delete(b.overtaken, 0, 1)
	}
}

// Overtaken is a copy of the recalls the channel holds to send again, in
// the order first held.
//
// decision: it has no caller in production, since the sweep reads the held
// recalls itself: the tests of the NFS adapter that a recall answered
// NFS4ERR_DELAY or NFS4ERR_BAD_STATEID is held can see it only here.
// Overturned if production code comes to need the list.
func (b *BackChannel) Overtaken() []cb.RecallArgs {
	b.mu.Lock()

	defer b.mu.Unlock()

	out := make([]cb.RecallArgs, len(b.overtaken))
	for i, r := range b.overtaken {
		out[i] = r.args
	}

	return out
}
