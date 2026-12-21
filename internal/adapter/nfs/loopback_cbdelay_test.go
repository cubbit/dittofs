package nfs

import (
	"context"
	"encoding/binary"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// A recall whose CB_SEQUENCE the client answers NFS4ERR_DELAY is sent
// again by the next sweep, in full, on the same slot and sequence ID under a
// new XID, and nothing before it; once answered NFS4_OK, the slot's next call
// carries the next sequence ID (RFC 8881 sections 2.10.6.2 and 15.1.1.3).
func TestRecallAnsweredSequenceDelayIsSentAgain(t *testing.T) {
	n := newDownNode(t)
	c, p, v := n.peer(t, 1)
	g, h := n.grant(t, p.sess, "f")

	mustRecall(t, v, g, h)

	first := readCall(t, c)
	answer(t, c, statusReply(t, first, cbDelay))
	p.sequence(t, c)
	nothingRead(t, c)

	n.tick(t, protocol.SweepPeriod)

	again := readCall(t, c)
	recalled(t, again, h)
	wantSlotSeq(t, "the recall sent again", again, 0, 1)

	if x, y := xidOf(first), xidOf(again); x == y {
		t.Errorf("the recall was sent again under XID %d, the first sending's, want a new one", y)
	}

	answer(t, c, recallReply(t, again, 0))
	p.sequence(t, c)

	other, oh := n.grant(t, p.sess, "other")
	mustRecall(t, v, other, oh)

	rec := readCall(t, c)
	recalled(t, rec, oh)
	wantSlotSeq(t, "the next recall", rec, 0, 2)
}

// While a recall answered NFS4ERR_DELAY by CB_SEQUENCE waits to be sent
// again, its slot stays its own: a second recall finds no slot, so no other
// call takes the slot and sequence ID the first is sent again under, and it
// goes on that slot at the next sequence ID once the first is answered
// (RFC 8881 section 15.1.1.3, its SEQUENCE case).
func TestSequenceDelayedRecallHoldsItsSlot(t *testing.T) {
	n := newDownNode(t)
	c, p, v := n.peer(t, 1)
	g, h := n.grant(t, p.sess, "f")
	other, oh := n.grant(t, p.sess, "other")

	mustRecall(t, v, g, h)
	answer(t, c, statusReply(t, readCall(t, c), cbDelay))
	p.sequence(t, c)

	// A context already ended: the recall takes a slot only if one is free.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	sent, err := v.RecallGrant(ctx, vfs.SessionRef{}, nil, other, oh, vfs.GrantNone)
	if sent || err != nil {
		t.Errorf(
			"the second recall answered %t, %v, want not sent and no error: the slot is held",
			sent,
			err,
		)
	}

	n.tick(t, protocol.SweepPeriod)

	rec := readCall(t, c)
	recalled(t, rec, h)
	wantSlotSeq(t, "the delayed recall sent again", rec, 0, 1)
	answer(t, c, recallReply(t, rec, 0))
	p.sequence(t, c)

	mustRecall(t, v, other, oh)

	rec = readCall(t, c)
	recalled(t, rec, oh)
	wantSlotSeq(t, "the second recall", rec, 0, 2)
}

// A recall the client answers NFS4ERR_DELAY by CB_SEQUENCE every time is sent
// again by each sweep inside the deadline of its first sending, six times
// for a 35 second deadline and a 5 second sweep, and not after it: the sweep
// past it drops the call and retires its slot. With a second slot the next
// recall goes on it; with one slot the channel turns silent, and the same
// sweep takes its connection, makes the ChannelDown and leaves SEQUENCE
// asking for a new session (RFC 8881 sections 15.1.1.3 and 18.46.3; RFC 24
// section 5.1).
func TestSequenceDelayedRecallStopsAtItsDeadline(t *testing.T) {
	const resends = int(callDeadline/protocol.SweepPeriod) - 1

	for _, tc := range []struct {
		name  string
		slots uint32
	}{
		{"two slots", 2},
		{"one slot", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newDownNode(t)
			c, p, v := n.peer(t, tc.slots)
			g, h := n.grant(t, p.sess, "f")

			mustRecall(t, v, g, h)

			rec := readCall(t, c)

			for i := range resends {
				answer(t, c, statusReply(t, rec, cbDelay))
				p.sequence(t, c)

				n.tick(t, protocol.SweepPeriod)

				rec = readCall(t, c)
				recalled(t, rec, h)
				wantSlotSeq(t, "a resend", rec, 0, 1)

				if t.Failed() {
					t.Fatalf("resend %d of %d", i+1, resends)
				}
			}

			answer(t, c, statusReply(t, rec, cbDelay))
			p.sequence(t, c)

			n.tick(t, protocol.SweepPeriod)

			nothingRead(t, c)

			if tc.slots == 1 {
				if d := downs(n.rec); len(d) != 1 || d[0].Client != p.sess.Client {
					t.Errorf("the sweep past the deadline made the ChannelDowns %+v, "+
						"want one of client %v", d, p.sess.Client)
				}

				if conns := p.sess.Back.Conns(); conns != 0 {
					t.Errorf("the silent back channel holds %d connections, want none", conns)
				}

				const both = backchannelFault | cbPathDownClient
				if got := p.sequence(t, c); got&both != both {
					t.Errorf("SEQUENCE past the deadline answered flags %#x, want %#x set", got, both)
				}

				return
			}

			other, oh := n.grant(t, p.sess, "other")
			mustRecall(t, v, other, oh)

			rec = readCall(t, c)
			recalled(t, rec, oh)
			wantSlotSeq(t, "the recall after the deadline", rec, 1, 1)
		})
	}
}

// A recall whose CB_SEQUENCE the client answered NFS4ERR_DELAY, held on its
// slot, is carried once when its session ends before the sweep sends it
// again: the client's next session gets it on its first slot at sequence ID
// 1, and no sweep after sends it a second time (RFC 8881 section 2.10.6.2).
func TestSequenceDelayedRecallIsCarriedAtSessionEnd(t *testing.T) {
	n := newDownNode(t)

	a := client(t, n.addr)
	sess := n.session(t, a, nil)

	f := client(t, n.addr)
	bindOK(t, f, sess, bindFore)

	g, h := n.grant(t, sess, "f")
	mustRecall(t, n.last(t), g, h)
	answer(t, a, statusReply(t, readCall(t, a), cbDelay))
	(&peer{sess: sess, seq: 2, recv: n.recv}).sequence(t, a)

	wantCompound(t, "DESTROY_SESSION", f, loneCall(opDestroySession, sess.ID[:]), 0, 1)

	c := client(t, n.addr)
	next := n.session(t, c, sess)

	n.tick(t, protocol.SweepPeriod)

	rec := callOn(t, c, "C, the next session's back connection")
	recalled(t, rec, h)
	wantSlotSeq(t, "the carried recall", rec, 0, 1)
	n.answered(t, c, rec, next)

	n.tick(t, protocol.SweepPeriod)

	nothingRead(t, c)
}

// A recall whose CB_SEQUENCE the client answered NFS4ERR_DELAY, held on its
// slot, on a channel then made silent before the sweep sends it again, is
// carried once by that sweep to the client's older session: its first slot at
// sequence ID 1, and nothing more on either connection after (RFC 8881
// section 2.10.6.2; RFC 21 section 3.4).
func TestSequenceDelayedRecallIsCarriedFromASilentChannel(t *testing.T) {
	n := newDownNode(t)
	w := n.silentPair(t)

	g, h := n.grant(t, w.newer, "d")
	mustRecall(t, n.last(t), g, h)
	answer(t, w.b, statusReply(t, readCall(t, w.b), cbDelay))
	(&peer{sess: w.newer, seq: 1, recv: n.recv}).sequence(t, w.b)

	n.silenceBack(t, w.newer, w.b, 2)
	n.tick(t, protocol.SweepPeriod)

	rec := callOn(t, w.a, "A, the older session's back connection")
	recalled(t, rec, h)
	wantSlotSeq(t, "the carried recall", rec, 0, 1)
	n.answered(t, w.a, rec, w.older)

	n.tick(t, protocol.SweepPeriod)

	nothingRead(t, w.a)
	nothingRead(t, w.b)
}

// xidOf is the XID of the call rec, its first word (RFC 5531 section 9).
func xidOf(rec []byte) uint32 {
	return binary.BigEndian.Uint32(rec[:wire.XIDLen])
}
