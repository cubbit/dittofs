package nfs

import (
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// silentPair is a client's older session, one back slot with its back
// connection a, and its newer session, two back slots with its back
// connection b and a fore connection f.
type silentPair struct {
	a, b, f      *nfsclient.Client
	older, newer *protocol.Session
}

// silentPair makes the client's two sessions, the newer bound last.
func (n *downNode) silentPair(t *testing.T) silentPair {
	t.Helper()

	a := client(t, n.addr)
	older := n.session(t, a, nil)

	b := client(t, n.addr)
	newer := n.twoSlotSessionOf(t, b, older)

	f := client(t, n.addr)
	bindOK(t, f, newer, bindFore)

	return silentPair{a: a, b: b, f: f, older: older, newer: newer}
}

// silence makes the newer session's back channel silent.
func (n *downNode) silence(t *testing.T, w silentPair) {
	t.Helper()

	n.silenceBack(t, w.newer, w.b, 1)
}

// silenceBack makes sess's back channel silent: two recalls on its free
// slot, each refused at the RPC level on c with no answer between, c's
// SEQUENCEs numbered from seq.
func (n *downNode) silenceBack(
	t *testing.T,
	sess *protocol.Session,
	c *nfsclient.Client,
	seq uint32,
) {
	t.Helper()

	p := &peer{
		sess: sess,
		seq:  seq,
		recv: n.recv,
	}

	for range 2 {
		p.mustSend(t)
		answer(t, c, unavailReply(t, readCall(t, c)))
		p.sequence(t, c)
	}

	if !sess.Back.Silent() {
		t.Fatal("two refused calls left the back channel not silent")
	}
}

// inFlight is a recall of a fresh grant on the newer session's slot 0, read
// on its back connection, and its handle.
func (n *downNode) inFlight(t *testing.T, w silentPair) vfs.Handle {
	t.Helper()

	g, h := n.grant(t, w.newer, "f")
	mustRecall(t, n.last(t), g, h)
	readCall(t, w.b)

	return h
}

// answered answers the recall rec read on c and waits for the node to apply
// it.
func (n *downNode) answered(t *testing.T, c *nfsclient.Client, rec []byte, sess *protocol.Session) {
	t.Helper()

	answer(t, c, recallReply(t, rec, 0))

	(&peer{sess: sess, recv: n.recv}).applied(t)
}

// A recall in flight on a back channel two refusals made silent is carried
// by the next sweep to the client's older session, whose back channel works:
// it goes on that session's first slot at sequence ID 1, not left to wait for
// the silent session's end or its deadline (RFC 8881 section 2.10.6.1; RFC 21
// section 3.4).
func TestSilencedRecallReachesTheOlderSession(t *testing.T) {
	n := newDownNode(t)
	w := n.silentPair(t)
	h := n.inFlight(t, w)

	n.silence(t, w)
	n.tick(t, protocol.SweepPeriod)

	rec := callOn(t, w.a, "A, the older session's back connection")
	recalled(t, rec, h)
	wantSlotSeq(t, "the carried recall", rec, 0, 1)
	n.answered(t, w.a, rec, w.older)
}

// The recall the sweep carried is not carried a second time when the client
// destroys the silent session: its next session gets none.
func TestSilencedRecallIsCarriedOnce(t *testing.T) {
	n := newDownNode(t)
	w := n.silentPair(t)
	h := n.inFlight(t, w)

	n.silence(t, w)
	n.tick(t, protocol.SweepPeriod)

	rec := callOn(t, w.a, "A, the older session's back connection")
	recalled(t, rec, h)
	n.answered(t, w.a, rec, w.older)

	wantCompound(t, "DESTROY_SESSION", w.f, loneCall(opDestroySession, w.newer.ID[:]), 0, 1)

	nothingRead(t, w.a)
}

// A silent channel whose connection closed before the sweep is carried too:
// the sweep finds nothing to unbind there, and still sends its held recall on
// the older session.
func TestSilencedRecallOfAClosedConnectionReachesTheOlderSession(t *testing.T) {
	n := newDownNode(t)
	w := n.silentPair(t)
	h := n.inFlight(t, w)

	n.silence(t, w)

	_ = w.b.Close()

	unbound(t, w.newer)
	n.closeMarked(t, 0)

	n.tick(t, protocol.SweepPeriod)

	rec := callOn(t, w.a, "A, the older session's back connection")
	recalled(t, rec, h)
	wantSlotSeq(t, "the carried recall", rec, 0, 1)
	n.answered(t, w.a, rec, w.older)
}

// A recall carried from a silenced channel keeps the deadline of its first
// sending: the sweep past it drops it from the older session's slot, which
// that session then retires, instead of counting 35 seconds from the carry
// (RFC 24 section 5.1).
func TestSilencedRecallKeepsItsDeadline(t *testing.T) {
	n := newDownNode(t)
	w := n.silentPair(t)
	h := n.inFlight(t, w)

	n.tick(t, 4*protocol.SweepPeriod)
	n.silence(t, w)
	n.tick(t, protocol.SweepPeriod)

	recalled(t, callOn(t, w.a, "A, the older session's back connection"), h)

	if w.older.Back.Silent() {
		t.Fatal("the older back channel is silent before the carried recall's deadline")
	}

	n.tick(t, 3*protocol.SweepPeriod)

	if !w.older.Back.Silent() {
		t.Error("the sweep past the recall's first sending left its slot, want it dropped")
	}
}

// A client's newest back channel being silent, a recall made before the
// sweep unbinds it goes to the older session's working channel: the first
// slot at sequence ID 1, reported sent (RFC 21 section 3.4).
func TestRecallGrantSkipsASilentNewestChannel(t *testing.T) {
	n := newDownNode(t)
	w := n.silentPair(t)

	n.silence(t, w)

	g, h := n.grant(t, w.newer, "g")

	sent, err := n.last(t).RecallGrant(within(t), vfs.SessionRef{}, nil, g, h, vfs.GrantNone)
	if !sent || err != nil {
		t.Fatalf("RecallGrant answered %t, %v, want sent", sent, err)
	}

	rec := callOn(t, w.a, "A, the older session's back connection")
	recalled(t, rec, h)
	wantSlotSeq(t, "the recall", rec, 0, 1)
	n.answered(t, w.a, rec, w.older)
}

// Latest is the working channel of a client with a silent one bound last,
// and the silent one only when it is the client's only channel with a
// connection.
func TestLatestPrefersAWorkingChannel(t *testing.T) {
	n := newDownNode(t)
	w := n.silentPair(t)

	n.silence(t, w)

	if got := n.reg.Latest(w.older.Client); got != w.older.Back {
		t.Errorf("Latest answered %p, want the older session's channel %p", got, w.older.Back)
	}

	_ = w.a.Close()

	unbound(t, w.older)

	if got := n.reg.Latest(w.older.Client); got != w.newer.Back {
		t.Errorf(
			"Latest answered %p, want the only channel with a connection %p",
			got,
			w.newer.Back,
		)
	}
}

// A recall a client's ended session held is carried, on the session's end,
// to the older session's working channel, not to the silent one bound after
// it: the silent one sends nothing (RFC 8881 section 2.10.6.1).
func TestCarriedRecallSkipsASilentChannel(t *testing.T) {
	n := newDownNode(t)
	w := n.silentPair(t)

	c := client(t, n.addr)
	ended := n.session(t, c, w.older)

	fc := client(t, n.addr)
	bindOK(t, fc, ended, bindFore)

	g, h := n.grant(t, ended, "c")
	mustRecall(t, n.last(t), g, h)
	readCall(t, c)

	_ = c.Close()

	unbound(t, ended)
	n.closeMarked(t, 0)

	n.silence(t, w)

	wantCompound(t, "DESTROY_SESSION", fc, loneCall(opDestroySession, ended.ID[:]), 0, 1)

	rec := callOn(t, w.a, "A, the older session's back connection")
	recalled(t, rec, h)
	wantSlotSeq(t, "the carried recall", rec, 0, 1)
	n.answered(t, w.a, rec, w.older)
}

// A recall the client answered NFS4ERR_DELAY, held for the sweep to send
// again, on a channel then made silent before that sweep is carried like a
// call in flight: the older session's first slot at sequence ID 1 (RFC 8881
// section 20.2.4; RFC 21 section 3.4).
func TestSilencedHeldRecallReachesTheOlderSession(t *testing.T) {
	n := newDownNode(t)
	w := n.silentPair(t)

	g, h := n.grant(t, w.newer, "d")
	mustRecall(t, n.last(t), g, h)
	answer(t, w.b, recallReply(t, readCall(t, w.b), cbDelay))
	heldN(t, w.newer.Back, 1)

	n.silence(t, w)
	n.tick(t, protocol.SweepPeriod)

	rec := callOn(t, w.a, "A, the older session's back connection")
	recalled(t, rec, h)
	wantSlotSeq(t, "the carried recall", rec, 0, 1)
	n.answered(t, w.a, rec, w.older)
}

// A client whose every back channel is silent has the recall carried from
// one of them sent on neither, and its path down all the same: one
// ChannelDown, and both SEQ4_STATUS_CB_PATH_DOWN and
// SEQ4_STATUS_BACKCHANNEL_FAULT on each session's SEQUENCE, with no second
// ChannelDown at the next sweep (RFC 8881 section 18.46.3; RFC 21 section
// 3.4).
func TestEverySilentChannelStillDownsThePath(t *testing.T) {
	n := newDownNode(t)
	w := n.silentPair(t)
	n.inFlight(t, w)

	n.silence(t, w)
	n.silenceBack(t, w.older, w.a, 2)
	n.tick(t, protocol.SweepPeriod)

	if d := downs(n.rec); len(d) != 1 || d[0].Client != w.older.Client {
		t.Fatalf("the sweep made the ChannelDowns %+v, want one of client %v", d, w.older.Client)
	}

	const both = backchannelFault | cbPathDownClient

	newer := &peer{sess: w.newer, seq: 3, recv: n.recv}
	if got := newer.sequence(t, w.f); got != both {
		t.Errorf("SEQUENCE on the newer session answered flags %#x, want %#x", got, both)
	}

	older := &peer{sess: w.older, seq: 4, recv: n.recv}
	if got := older.sequence(t, w.a); got != both {
		t.Errorf("SEQUENCE on the older session answered flags %#x, want %#x", got, both)
	}

	nothingRead(t, w.a)
	nothingRead(t, w.b)

	n.tick(t, protocol.SweepPeriod)

	if d := downs(n.rec); len(d) != 1 {
		t.Errorf("a second sweep left the ChannelDowns %+v, want one", d)
	}
}

// A recall waiting for a slot of the client's newest back channel, which then
// loses its last connection, is reported sent nowhere and with no error,
// since nothing was sent, so the caller asks again; asked again, it goes to
// the older session's working channel, on its first slot at sequence ID 1,
// with no new registration of the client (RFC 21 section 3.4).
func TestRecallSentNowhereReachesTheOtherSession(t *testing.T) {
	n := newDownNode(t)
	w := n.silentPair(t)
	v := n.last(t)

	for _, name := range []string{"f", "g"} {
		g, h := n.grant(t, w.newer, name)
		mustRecall(t, v, g, h)
		readCall(t, w.b)
	}

	g, h := n.grant(t, w.newer, "late")

	type result struct {
		sent bool
		err  error
	}

	done := make(chan result, 1)

	go func() {
		sent, err := v.RecallGrant(within(t), vfs.SessionRef{}, nil, g, h, vfs.GrantNone)
		done <- result{sent: sent, err: err}
	}()

	sendWaits(t)

	_ = w.b.Close()

	select {
	case r := <-done:
		if r.sent || r.err != nil {
			t.Errorf(
				"the recall whose channel lost its connection answered %t, %v, "+
					"want not sent and no error",
				r.sent,
				r.err,
			)
		}
	case <-within(t).Done():
		t.Fatal("the recall waiting for a slot never returned")
	}

	mustRecall(t, v, g, h)

	rec := callOn(t, w.a, "A, the older session's back connection")
	recalled(t, rec, h)
	wantSlotSeq(t, "the recall asked again", rec, 0, 1)
	n.answered(t, w.a, rec, w.older)
}
