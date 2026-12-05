package v4

import (
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// newDownSeqNode is newSeqNode, one slot and no protection, whose registry
// marks a client's back channel down through the runner's record, so the
// one-call verdict of every request sees a ChannelDown a handler makes.
func newDownSeqNode(t *testing.T) *seqNode {
	t.Helper()

	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	b := resources.NewBudget("sessions", 1<<30)
	n.sessions = protocol.NewSessions(
		&resources.Budgets{Connection: b}, &clock{}, &counter{}, protocol.MarkDown(rn.Rec, nil),
	)
	n.h.Sessions = n.sessions

	s := &seqNode{node: n, pool: b, foreign: new(resources.Buf)}
	s.call = plain(rn)
	cl, seq := n.propose(t, s.call, "c1")

	a := plainAsk(cl, seq)
	a.fore = chanArgs(1<<20, 1<<20, 4096, 8, 1)

	got := n.createOn(t, request(s.call, new(protocol.Bound)), a, builds)
	wantCreated(t, got)

	sess, ok := n.sessions.Get(sessionOf(got))
	if !ok {
		t.Fatal("the registry does not hold the session just made")
	}

	s.sess = sess
	s.cl, s.seq = cl, seq

	return s
}

// A back bind whose registration fails, leaving the client with no back
// connection, makes its Connect alone and leaves the ChannelDown to the
// registry's sweep: a handler makes at most one call that changes state (RFC
// 20 section 4.3), and the connection is taken off again.
func TestFailedBackBindMakesOneCall(t *testing.T) {
	s := newDownSeqNode(t)
	sess, r := backSession(t, s)
	sess.Back.Unbind(r.Conn)

	conn, b := new(core.Conn), new(protocol.Bound)

	s.rn.Faults.Fail(vfs.OpConnect, &vfs.Delay{Cause: vfs.DelayResources})

	got := s.bindOn(t, s.call, b, conn, sess.ID, dirBack, connects)
	if len(got) < headLen || status(got) != statusDelay {
		t.Fatalf("BIND_CONN_TO_SESSION over a failed Connect answered %x, want status %d",
			got, statusDelay)
	}

	if sess.Back.Has(conn) {
		t.Error("the failed back bind left its connection on the back channel")
	}
}

// DESTROY_SESSION of a session that is not the client's last and holds its
// only back connection makes the ChannelDown, its one call that changes state
// (RFC 20 section 4.3; RFC 21 section 3.4).
func TestDestroySessionNotLastMakesOneCall(t *testing.T) {
	s := newDownSeqNode(t)
	second, _ := backSession(t, s)

	b := s.bound(t, s.sess)
	s.sessions.Bind(second, b)

	got := s.member(t, opDestroySession, s.lone(s.call, b), destroyArgs(second.ID, false),
		adaptertest.Expect{Call: vfs.OpChannelDown})
	wantStatus(t, got, statusOK)
}
