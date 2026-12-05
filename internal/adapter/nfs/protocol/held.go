package protocol

import (
	"errors"
	"fmt"
	"net"
	"slices"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/cb"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
)

// The calls a back channel holds past their first send: recalls overtaken by
// their grant's reply, calls carried to another connection or session, and the
// placing of a held call on a free slot.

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
