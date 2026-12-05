package v4

import (
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The directions BIND_CONN_TO_SESSION asks for, and the ones it answers (RFC
// 8881 section 18.34.1 and section 18.34.2), written out so no test reads them
// back from the code.
const (
	dirFore       = 1 // CDFC4_FORE, and CDFS4_FORE
	dirBack       = 2 // CDFC4_BACK, and CDFS4_BACK
	dirForeOrBoth = 3 // CDFC4_FORE_OR_BOTH, and CDFS4_BOTH as an answer
	dirBackOrBoth = 7 // CDFC4_BACK_OR_BOTH

	offBindDir = 24 // the answer's bctsr_dir: head 8 and the session ID 16
	bindOKLen  = 32 // a success: head 8, the session ID 16, the direction and RDMA's word
)

// bindArgs is BIND_CONN_TO_SESSION4args.
func bindArgs(id protocol.SessionID, dir uint32) []byte {
	return append(append([]byte(nil), id[:]...), words(dir, 0)...)
}

// backSession makes a second session of the node's client, which asks to be
// called back, and answers it with the connection its CREATE_SESSION came on,
// bound to its back channel.
func backSession(t *testing.T, s *seqNode) (*protocol.Session, *core.Request) {
	t.Helper()

	a := plainAsk(s.cl, s.seq+1)
	a.flags = flagConnBackChan
	a.sec = [][]byte{secSys(1000)}

	r := request(s.call, new(protocol.Bound))
	got := s.createOn(t, r, a, adaptertest.Expect{Completes: true, Call: vfs.OpConnect})
	wantCreated(t, got)

	sess, ok := s.sessions.Get(sessionOf(got))
	if !ok || sess.Back == nil {
		t.Fatal("the registry holds no session with a back channel")
	}

	return sess, r
}

// bindOn runs BIND_CONN_TO_SESSION over a fresh connection whose list is b, as
// the one operation of its COMPOUND.
func (s *seqNode) bindOn(
	t *testing.T,
	call vfs.Call,
	b *protocol.Bound,
	conn *core.Conn,
	id protocol.SessionID,
	dir uint32,
	e adaptertest.Expect,
) []byte {
	t.Helper()

	r := s.lone(call, b)
	r.Conn = conn

	return s.member(t, opBindConnToSession, r, bindArgs(id, dir), e)
}

// BIND_CONN_TO_SESSION binds a connection to the channels the client asks for
// and answers the ones it is bound to: a FORE_OR_BOTH is the fore channel, a
// BACK_OR_BOTH the back. On a connection already bound to the session, a request
// for the channels it holds changes nothing and is NFS4_OK; any request that
// would change them, the other channel demanded or one added, is NFS4ERR_INVAL
// with nothing changed (RFC 8881 section 18.34.3). A back bind registers the
// callbacks with one Connect; a bind that changes no back channel makes none.
func TestBindConnToSessionDirections(t *testing.T) {
	const (
		foreBound = 1 << iota
		backBound
		bothBound = foreBound | backBound
	)

	for _, c := range []struct {
		name    string
		before  int
		dir     uint32
		want    uint32 // the status
		reply   uint32 // the direction answered, where the status is OK
		connect bool
	}{
		{"fore", 0, dirFore, statusOK, dirFore, false},
		{"back", 0, dirBack, statusOK, dirBack, true},
		{"fore or both", 0, dirForeOrBoth, statusOK, dirFore, false},
		{"back or both", 0, dirBackOrBoth, statusOK, dirBack, true},
		{"back or both over fore", foreBound, dirBackOrBoth, statusInval, 0, false},
		{"fore or both over back", backBound, dirForeOrBoth, statusInval, 0, false},
		{"fore or both over fore", foreBound, dirForeOrBoth, statusOK, dirFore, false},
		{"back or both over back", backBound, dirBackOrBoth, statusOK, dirBack, false},
		{"fore or both over both", bothBound, dirForeOrBoth, statusOK, dirForeOrBoth, false},
		{"back or both over both", bothBound, dirBackOrBoth, statusOK, dirForeOrBoth, false},
		{"fore over both", bothBound, dirFore, statusInval, 0, false},
		{"back over both", bothBound, dirBack, statusInval, 0, false},
		{"back over fore", foreBound, dirBack, statusInval, 0, false},
		{"fore over back", backBound, dirFore, statusInval, 0, false},
		{"fore over fore", foreBound, dirFore, statusOK, dirFore, false},
		{"back over back", backBound, dirBack, statusOK, dirBack, false},
		{"a direction that is none", 0, 5, statusInval, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSeqNode(t, 1, false)
			sess, _ := backSession(t, s)
			conn, b := new(core.Conn), new(protocol.Bound)

			if c.before&foreBound != 0 {
				s.sessions.Bind(sess, b)
			}

			if c.before&backBound != 0 {
				_ = sess.Back.Bind(conn, b)
			}

			e := refuse
			if c.connect {
				e = connects
			}

			got := s.bindOn(t, s.call, b, conn, sess.ID, c.dir, e)
			if len(got) < headLen || status(got) != c.want {
				t.Fatalf("answered %x, want status %d", got, c.want)
			}

			fore, back := b.Has(sess.ID), sess.Back.Has(conn)

			if c.want != statusOK {
				if fore != (c.before&foreBound != 0) || back != (c.before&backBound != 0) {
					t.Errorf("a refusal left the connection on fore %v, back %v", fore, back)
				}

				return
			}

			if len(got) != bindOKLen {
				t.Fatalf("answered %d bytes, %x, want %d", len(got), got, bindOKLen)
			}

			if r := field(got, offBindDir); r != c.reply {
				t.Errorf("answered direction %d, want %d", r, c.reply)
			}

			wantFore := c.before&foreBound != 0
			wantBack := c.before&backBound != 0

			if c.before == 0 {
				wantFore = c.dir == dirFore || c.dir == dirForeOrBoth
				wantBack = c.dir == dirBack || c.dir == dirBackOrBoth
			}

			if fore != wantFore || back != wantBack {
				t.Errorf(
					"the connection is on fore %v, back %v, want %v and %v",
					fore,
					back,
					wantFore,
					wantBack,
				)
			}
		})
	}
}

// A session with no back channel cannot take a connection on one: the bind
// asks the client to try again (NFS4ERR_DELAY), as it may create the channel
// with a new session, and binds nothing; the fore channel binds as ever.
func TestBindConnToSessionWithoutABackChannel(t *testing.T) {
	s := newSeqNode(t, 1, false)

	for _, dir := range []uint32{dirBack, dirBackOrBoth} {
		b := new(protocol.Bound)

		got := s.bindOn(t, s.call, b, new(core.Conn), s.sess.ID, dir, refuse)
		if len(got) < headLen || status(got) != statusDelay {
			t.Errorf("direction %d answered %x, want status %d", dir, got, statusDelay)
		}

		if b.Has(s.sess.ID) {
			t.Errorf("direction %d bound the fore channel", dir)
		}
	}

	b := new(protocol.Bound)
	got := s.bindOn(t, s.call, b, new(core.Conn), s.sess.ID, dirFore, refuse)
	wantStatus(t, got, statusOK)

	if !b.Has(s.sess.ID) {
		t.Error("the fore bind bound nothing")
	}
}

// A back bind whose Connect fails leaves the connection off the back channel,
// so the client's retry registers the callbacks and is not answered as already
// bound.
func TestBindConnToSessionRegistersAgainAfterAFailedConnect(t *testing.T) {
	s := newSeqNode(t, 1, false)
	sess, _ := backSession(t, s)
	conn, b := new(core.Conn), new(protocol.Bound)

	s.rn.Faults.Fail(vfs.OpConnect, &vfs.Delay{Cause: vfs.DelayResources})

	got := s.bindOn(t, s.call, b, conn, sess.ID, dirBack, connects)
	if len(got) < headLen || status(got) != statusDelay {
		t.Fatalf("a failed Connect answered %x, want status %d", got, statusDelay)
	}

	if sess.Back.Has(conn) {
		t.Error("a failed bind left the connection on the back channel")
	}

	wantStatus(t, s.bindOn(t, s.call, b, conn, sess.ID, dirBack, connects), statusOK)

	if !sess.Back.Has(conn) {
		t.Error("the retry bound nothing")
	}
}

// A session this node does not hold, and one that ended with its connection's
// list closed, bind nothing: NFS4ERR_BADSESSION, with the session's
// connections as they were.
func TestBindConnToSessionRefusesWhatCannotBeBound(t *testing.T) {
	s := newSeqNode(t, 1, false)

	got := s.bindOn(
		t,
		s.call,
		new(protocol.Bound),
		new(core.Conn),
		protocol.SessionID{9},
		dirFore,
		refuse,
	)
	if len(got) < headLen || status(got) != statusBadSession {
		t.Errorf("an unknown session answered %x, want status %d", got, statusBadSession)
	}

	closed := new(protocol.Bound)
	s.sessions.Unbound(closed)

	before := s.sessions.Conns(s.sess)
	got = s.bindOn(t, s.call, closed, new(core.Conn), s.sess.ID, dirFore, refuse)

	if len(got) < headLen || status(got) != statusBadSession {
		t.Errorf("a closed connection answered %x, want status %d", got, statusBadSession)
	}

	if after := s.sessions.Conns(s.sess); after != before || closed.Has(s.sess.ID) {
		t.Errorf(
			"a closed connection's bind left %d connections, want %d and none listed",
			after,
			before,
		)
	}
}

// BIND_CONN_TO_SESSION is the only operation of its COMPOUND: one after it, or
// a SEQUENCE before it, is NFS4ERR_NOT_ONLY_OP and binds nothing (RFC 8881
// section 18.34.3).
func TestBindConnToSessionMustBeAlone(t *testing.T) {
	s := newSeqNode(t, 1, false)
	b := new(protocol.Bound)

	got := s.member(
		t,
		opBindConnToSession,
		s.behind(s.call, b),
		bindArgs(s.sess.ID, dirFore),
		refuse,
	)
	wantStatus(t, got, statusNotOnlyOp)

	got = s.member(
		t,
		opBindConnToSession,
		s.named(s.call, b, s.sess),
		bindArgs(s.sess.ID, dirFore),
		refuse,
	)
	wantStatus(t, got, statusNotOnlyOp)

	if b.Has(s.sess.ID) {
		t.Error("a misplaced bind bound the connection")
	}
}

// Under SP4_MACH_CRED only the machine that made the client binds a connection:
// another principal, and the owner's call that does not prove the machine, are
// NFS4ERR_WRONG_CRED; a client with no protection binds for any principal.
func TestBindConnToSessionUnderMachineCredentials(t *testing.T) {
	s := newSeqNode(t, 1, true)

	other := alice(t, s.rn)
	other.Identity.Protection = vfs.ProtectionIntegrity

	unproved := s.call
	unproved.Identity.Proof = vfs.ProofNone

	for who, call := range map[string]vfs.Call{"another principal": other, "no proof": unproved} {
		b := new(protocol.Bound)

		got := s.bindOn(t, call, b, new(core.Conn), s.sess.ID, dirFore, refuse)
		if len(got) < headLen || status(got) != statusWrongCred {
			t.Errorf("%s: answered %x, want status %d", who, got, statusWrongCred)
		}

		if b.Has(s.sess.ID) {
			t.Errorf("%s: bound the connection", who)
		}
	}

	b := new(protocol.Bound)
	wantStatus(t, s.bindOn(t, s.call, b, new(core.Conn), s.sess.ID, dirFore, refuse), statusOK)

	if !b.Has(s.sess.ID) {
		t.Error("the owner proved was not bound")
	}
}

// Only a refusal of the principal is NFS4ERR_WRONG_CRED: a service that asks to try
// again where it is asked who made the client is answered as itself, with
// nothing bound, so the client tries again and does not give the session up.
func TestBindConnToSessionAnswersAServiceFailureAsItself(t *testing.T) {
	s := newSeqNode(t, 1, true)
	b := new(protocol.Bound)

	s.rn.Faults.Fail(vfs.OpOwns, &vfs.Delay{Cause: vfs.DelayResources})

	got := s.bindOn(t, s.call, b, new(core.Conn), s.sess.ID, dirFore, refuse)
	if len(got) < headLen || status(got) != statusDelay {
		t.Errorf("answered %x, want status %d", got, statusDelay)
	}

	if b.Has(s.sess.ID) {
		t.Error("a failed check bound the connection")
	}
}

// Without SP4_MACH_CRED any principal binds, as nothing names a machine.
func TestBindConnToSessionWithoutProtectionAnyPrincipal(t *testing.T) {
	open := newSeqNode(t, 1, false)
	b := new(protocol.Bound)

	wantStatus(
		t,
		open.bindOn(t, alice(t, open.rn), b, new(core.Conn), open.sess.ID, dirFore, refuse),
		statusOK,
	)
}

// The back channel's connection is listed before Connect runs, as CREATE_SESSION
// does: the connection that closes meanwhile is not the last one the session's
// back channel had, so the callbacks the Connect registers have a connection
// to be sent on.
func TestBindConnToSessionListsTheConnectionBeforeConnect(t *testing.T) {
	s := newSeqNode(t, 1, false)
	sess, first := backSession(t, s)

	conn := new(core.Conn)
	b := new(protocol.Bound)

	hold := s.rn.Faults.Hold(vfs.OpConnect)
	done := make(chan error, 1)

	go func() {
		r := s.lone(s.call, b)
		r.Conn = conn
		r.State.(*protocol.State).Last = true

		_, err := s.h.BindConnToSession(
			t.Context(),
			r,
			bindConnToSessionArgs{SessionID: sess.ID, Dir: dirBack},
		)
		done <- err
	}()

	waitReached(t, hold)

	last := sess.Back.Unbind(first.Conn)

	hold.Release()

	if err := waitDone(t, done, "BIND_CONN_TO_SESSION"); err != nil {
		t.Fatal(err)
	}

	if last {
		t.Error(
			"the first connection's close was the last of the back channel while a bind was coming",
		)
	}
}
