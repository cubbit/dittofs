package v4

import (
	"bytes"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// backBuilds is a build whose back channel makes the second Connect.
var backBuilds = adaptertest.Expect{Completes: true, Call: vfs.OpConnect}

// connectOnly is a replay that registers the callbacks again, and nothing
// else.
var connectOnly = adaptertest.Expect{Call: vfs.OpConnect}

// backAsk asks a back channel the client can be called on under AUTH_SYS.
func backAsk(cl vfs.ClientID, seq uint32) ask {
	a := plainAsk(cl, seq)
	a.flags = flagConnBackChan
	a.sec = [][]byte{secSys(1000)}

	return a
}

// countCallbacks counts the callbacks values the node asks for, one for each
// Connect the adapter makes for a session.
func (n *node) countCallbacks() *int {
	var count int

	next := n.h.Callbacks
	n.h.Callbacks = func(cl vfs.ClientID, p vfs.Protocol, minor uint32) vfs.Callbacks {
		count++

		return next(cl, p, minor)
	}

	return &count
}

// onNewConn is a request of call on a connection of its own, with an open
// list of its own.
func onNewConn(call vfs.Call) (*core.Request, *core.Conn, *protocol.Bound) {
	bound := new(protocol.Bound)
	r := request(call, bound)

	return r, r.Conn, bound
}

// storedReply is the CREATE_SESSION4res the client's record holds.
func storedReply(t *testing.T, rn *adaptertest.Runner, cl vfs.ClientID) []byte {
	t.Helper()

	rec, err := rn.Mem.Record(t.Context(), plain(rn), cl)
	if err != nil {
		t.Fatal(err)
	}

	return decodeRecord(t, cl, rec.Adapter).NFS4.SessionReply
}

// storedSession is the session the client's stored reply names.
func storedSession(t *testing.T, rn *adaptertest.Runner, cl vfs.ClientID) protocol.SessionID {
	t.Helper()

	return sessionOf(append(make([]byte, headLen), storedReply(t, rn, cl)...))
}

// wantStatusIs fails t unless got is a CREATE_SESSION result of status want.
func wantStatusIs(t *testing.T, got []byte, want uint32) {
	t.Helper()

	if len(got) < headLen || status(got) != want {
		t.Fatalf("CREATE_SESSION answered %x, want status %d", got, want)
	}
}

// failedBuild builds the session of a client confirmed before, asked as mk
// asks, whose Connect fails after AddSession: the record holds the reply, and
// the session is held, on first. It answers the client, its ask, the reply and
// the connection of the build.
func (n *node) failedBuild(
	t *testing.T,
	rn *adaptertest.Runner,
	owner string,
	mk func(vfs.ClientID, uint32) ask,
) (vfs.ClientID, ask, []byte, *core.Conn) {
	t.Helper()

	cl := n.confirmed(t, plain(rn), owner, 5)
	a := mk(cl, 6)
	r, first, _ := onNewConn(plain(rn))

	rn.Faults.Fail(vfs.OpConnect, &vfs.Delay{Cause: vfs.DelayResources})
	wantStatusIs(t, n.createOn(t, r, a, builds), statusDelay)

	return cl, a, storedReply(t, rn, cl), first
}

// failedBack is failedBuild for a back channel session.
func (n *node) failedBack(
	t *testing.T,
	rn *adaptertest.Runner,
	owner string,
) (vfs.ClientID, ask, []byte, *core.Conn) {
	t.Helper()

	return n.failedBuild(t, rn, owner, backAsk)
}

// namedCallbacks is a callbacks value that records the client ID the node
// asked it for, and passes every callback on to the value the node made.
type namedCallbacks struct {
	vfs.Callbacks
	client vfs.ClientID
}

// recordingCallbacks makes the node hand namedCallbacks values over the ones
// it made before, and answers every one it handed, in order.
func (n *node) recordingCallbacks() *[]vfs.Callbacks {
	var made []vfs.Callbacks

	next := n.h.Callbacks
	n.h.Callbacks = func(cl vfs.ClientID, p vfs.Protocol, minor uint32) vfs.Callbacks {
		cb := &namedCallbacks{Callbacks: next(cl, p, minor), client: cl}
		made = append(made, cb)

		return cb
	}

	return &made
}

// A resend of a CREATE_SESSION that asked for no back channel, for a session
// this node holds and a client it knows, registers the client's callbacks:
// the first Connect failed after AddSession, and nothing else would, so a
// recall or a lease expiry would never reach the client. The connection is
// bound to the session, the stored reply answers byte for byte, and the
// record's adapter bytes (the replay) are not changed.
func TestCreateSessionReplayRegistersAKnownClientsCallbacks(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	asked := n.recordingCallbacks()
	cl, a, reply, _ := n.failedBuild(t, rn, "c1", plainAsk)
	id := storedSession(t, rn, cl)
	built, before := len(*asked), rewritten(t, rn, cl)

	r, _, bound := onNewConn(plain(rn))

	got := n.createOn(t, r, a, connectOnly)
	wantCreated(t, got)

	if !bytes.Equal(got[headLen:], reply) {
		t.Errorf("the resend answered %x, want the stored reply %x", got[headLen:], reply)
	}

	n.sawOps(t, vfs.OpConnect)

	if ids := bound.IDs(); len(ids) != 1 || ids[0] != id {
		t.Errorf("the resend bound the connection to %x, want [%x]", ids, id)
	}

	if len(*asked) != built+1 {
		t.Fatalf("%d callbacks asked for, want %d", len(*asked), built+1)
	}

	if !bytes.Equal(rewritten(t, rn, cl), before) {
		t.Error("the resend changed the record's adapter bytes")
	}

	if got := (*asked)[built].(*namedCallbacks).client; got != cl {
		t.Errorf("the resend asked for the callbacks of client %x, want %x", got, cl)
	}
}

// A resend of a CREATE_SESSION whose stored reply set CONN_BACK_CHAN, for a
// session this node holds, binds the connection it comes on to the session and
// calls Connect again before it answers the stored reply, as many times as the
// client resends: the first Connect failed after AddSession, and nothing else
// would register the callbacks of the back channel.
func TestCreateSessionReplayReattachesTheBackChannel(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	callbacks := n.countCallbacks()
	cl, a, reply, first := n.failedBack(t, rn, "c1")
	id := storedSession(t, rn, cl)
	built := *callbacks

	before, err := rn.Mem.Record(t.Context(), plain(rn), cl)
	if err != nil {
		t.Fatal(err)
	}

	for resend := range 2 {
		r, _, bound := onNewConn(plain(rn))

		got := n.createOn(t, r, a, connectOnly)
		wantCreated(t, got)

		if !bytes.Equal(got[headLen:], reply) {
			t.Errorf(
				"resend %d answered %x, want the stored reply %x",
				resend,
				got[headLen:],
				reply,
			)
		}

		n.sawOps(t, vfs.OpConnect)

		if ids := bound.IDs(); len(ids) != 1 || ids[0] != id {
			t.Errorf("resend %d bound the connection to %x, want [%x]", resend, ids, id)
		}

		if want := built + resend + 1; *callbacks != want {
			t.Errorf("resend %d: %d callbacks asked for, want %d", resend, *callbacks, want)
		}
	}

	sess, ok := n.sessions.Get(id)
	if !ok {
		t.Fatalf("the session %x is not held", id)
	}

	if sess.Back.Unbind(first) {
		t.Error("the first connection was the last on the back channel, want the resends' too")
	}

	after, err := rn.Mem.Record(t.Context(), plain(rn), cl)
	if err != nil {
		t.Fatal(err)
	}

	if after.ID != before.ID || after.Boot != before.Boot {
		t.Errorf("the record is %x boot %x, want %x boot %x",
			after.ID, after.Boot, before.ID, before.Boot)
	}
}

// A Connect of the replay that fails answers its error, not the stored reply
// that says the callbacks are registered; the session stays held, and the next
// resend, whose Connect works, is answered. It holds with a back channel and
// with none.
func TestCreateSessionReplayConnectFailureComesBack(t *testing.T) {
	for _, tc := range []struct {
		name string
		mk   func(vfs.ClientID, uint32) ask
	}{
		{"back channel", backAsk},
		{"no back channel", plainAsk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rn := adaptertest.NewRunner(t)
			n := newNode(t, rn, 7)
			cl, a, reply, _ := n.failedBuild(t, rn, "c1", tc.mk)
			id := storedSession(t, rn, cl)

			r, _, _ := onNewConn(plain(rn))

			rn.Faults.Fail(vfs.OpConnect, &vfs.Delay{Cause: vfs.DelayResources})

			refused := n.createOn(t, r, a, connectOnly)
			wantStatusIs(t, refused, statusDelay)

			if len(refused) != headLen {
				t.Errorf("a failed replay answered %x, want the status alone", refused)
			}

			n.sawOps(t, vfs.OpConnect)

			if _, ok := n.sessions.Get(id); !ok {
				t.Fatalf("the session %x is gone after a failed replay", id)
			}

			r, _, _ = onNewConn(plain(rn))

			got := n.createOn(t, r, a, connectOnly)
			wantCreated(t, got)

			if !bytes.Equal(got[headLen:], reply) {
				t.Errorf(
					"the next resend answered %x, want the stored reply %x",
					got[headLen:],
					reply,
				)
			}

			n.sawOps(t, vfs.OpConnect)
		})
	}
}

// A resend whose Connect answers stale client, as it does for a client whose
// lease lapsed, is answered stale client alone, and the node ends the
// client's sessions, which returns their pool charge: no session of a client
// the service forgot stays. Another client's session is left as it was.
func TestCreateSessionReplayStaleClientEndsItsSessions(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	pool := n.withPool(1 << 30)

	other := n.confirmed(t, plain(rn), "other", 5)
	made := n.create(t, plain(rn), plainAsk(other, 6), builds)
	wantCreated(t, made)

	otherID, held := sessionOf(made), pool.Reserved()

	cl, a, _, _ := n.failedBuild(t, rn, "c1", plainAsk)
	id := storedSession(t, rn, cl)

	if pool.Reserved() == held {
		t.Fatal("the build charged the pool nothing")
	}

	r, _, _ := onNewConn(plain(rn))

	rn.Faults.Fail(vfs.OpConnect, &vfs.StateError{Kind: vfs.StateStaleClient})
	got := n.createOn(t, r, a, connectOnly)
	wantStatusIs(t, got, statusStaleClient)

	if len(got) != headLen {
		t.Errorf("the replay answered %x, want the status alone", got)
	}

	if _, ok := n.sessions.Get(id); ok {
		t.Errorf("the session %x of the gone client is still held", id)
	}

	if pool.Reserved() != held {
		t.Errorf("the pool holds %d, want %d", pool.Reserved(), held)
	}

	if _, ok := n.sessions.Get(otherID); !ok {
		t.Errorf("the other client's session %x is gone", otherID)
	}
}

// A replay whose stored reply names another client's session is answered the
// stored reply and binds nothing: the session is not the replaying client's to
// bind, and its back channel stays where its owner put it.
func TestCreateSessionReplayOfAnotherClientsSession(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	callbacks := n.countCallbacks()

	owner := n.confirmed(t, plain(rn), "a", 5)
	ra, connA, _ := onNewConn(plain(rn))

	wantCreated(t, n.createOn(t, ra, backAsk(owner, 6), backBuilds))

	reply := storedReply(t, rn, owner)
	id := storedSession(t, rn, owner)

	// b's record holds a's reply, as a record can only by hand
	adapter, err := wire.AppendClientRec(nil, &wire.ClientRec{
		Kind: wire.ClientRecKindNFS4,
		NFS4: wire.ClientRecNFS4{Minor: 1, SessionSeq: 6, SessionReply: reply},
	})
	if err != nil {
		t.Fatal(err)
	}

	other := seed(t, rn, plain(rn), "b", boot2Minor1, adapter)
	built := *callbacks

	r, _, bound := onNewConn(plain(rn))

	got := n.createOn(t, r, plainAsk(other, 6), refuse)
	wantCreated(t, got)

	if !bytes.Equal(got[headLen:], reply) {
		t.Errorf("b was answered %x, want the stored reply %x", got[headLen:], reply)
	}

	n.sawOps(t)

	if ids := bound.IDs(); len(ids) != 0 {
		t.Errorf("b's connection is bound to %x, want none", ids)
	}

	sess, ok := n.sessions.Get(id)
	if !ok {
		t.Fatalf("a's session %x is not held", id)
	}

	if !sess.Back.Unbind(connA) {
		t.Error("a's back channel holds a connection besides a's own, want only a's")
	}

	if *callbacks != built {
		t.Errorf("%d callbacks asked for, want %d", *callbacks, built)
	}
}

// A replay of a session this node holds leaves the record's adapter bytes as
// they were and registers the client's callbacks with one Connect, whether or
// not the stored reply carries CONN_BACK_CHAN (asked for none, or cleared for
// want of an AUTH_SYS or AUTH_NONE callback flavour), and binds its connection
// to the session. A replay whose session is gone, or whose reply was kept over
// TLS and is resent in the clear, calls nothing and binds nothing (RFC 21
// section 3.5).
func TestCreateSessionReplayWithoutBackChannel(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	callbacks := n.countCallbacks()

	for _, tc := range []struct {
		name     string
		build    func(cl vfs.ClientID) (ask, adaptertest.Expect)
		then     func(t *testing.T, cl vfs.ClientID, id protocol.SessionID) uint32
		connects bool
	}{
		{
			"asked for none",
			func(cl vfs.ClientID) (ask, adaptertest.Expect) {
				return plainAsk(cl, 6), builds
			},
			nil,
			true,
		},
		{
			"gss alone clears the flag",
			func(cl vfs.ClientID) (ask, adaptertest.Expect) {
				a := backAsk(cl, 6)
				a.sec = [][]byte{secGSS()}

				return a, builds
			},
			nil,
			true,
		},
		{
			"session gone",
			func(cl vfs.ClientID) (ask, adaptertest.Expect) {
				return backAsk(cl, 6), backBuilds
			},
			func(t *testing.T, _ vfs.ClientID, id protocol.SessionID) uint32 {
				t.Helper()

				n.sessions.End(id)

				return statusOK
			},
			false,
		},
		{
			"reply kept over tls",
			func(cl vfs.ClientID) (ask, adaptertest.Expect) {
				return backAsk(cl, 6), backBuilds
			},
			func(t *testing.T, cl vfs.ClientID, _ protocol.SessionID) uint32 {
				t.Helper()

				rec, err := rn.Mem.Record(t.Context(), plain(rn), cl)
				if err != nil {
					t.Fatal(err)
				}

				kept := decodeRecord(t, cl, rec.Adapter)
				kept.NFS4.SessionTLS = true

				adapter, err := wire.AppendClientRec(nil, &kept)
				if err != nil {
					t.Fatal(err)
				}

				name := "reply kept over tls"

				if again := seed(t, rn, plain(rn), name, boot2Minor1, adapter); again != cl {
					t.Fatalf("the record was reseeded as client %x, want %x", again, cl)
				}

				if !decodeRecord(t, cl, rewritten(t, rn, cl)).NFS4.SessionTLS {
					t.Fatal("the record does not say its reply was kept over TLS")
				}

				return statusSeqMisordered
			},
			false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cl := n.confirmed(t, plain(rn), tc.name, 5)
			a, x := tc.build(cl)

			made := n.create(t, plain(rn), a, x)
			wantCreated(t, made)

			want := uint32(statusOK)
			if tc.then != nil {
				want = tc.then(t, cl, sessionOf(made))
			}

			built, before := *callbacks, rewritten(t, rn, cl)
			r, _, bound := onNewConn(plain(rn))

			x, wantCalls := refuse, built

			var wantBound []protocol.SessionID

			if tc.connects {
				x, wantCalls = connectOnly, built+1
				wantBound = []protocol.SessionID{sessionOf(made)}
			}

			got := n.createOn(t, r, a, x)
			wantStatusIs(t, got, want)

			if want == statusOK && !bytes.Equal(got[headLen:], made[headLen:]) {
				t.Errorf(
					"the replay answered %x, want the stored reply %x",
					got[headLen:],
					made[headLen:],
				)
			}

			if tc.connects {
				n.sawOps(t, vfs.OpConnect)
			} else {
				n.sawOps(t)
			}

			if ids := bound.IDs(); !slices.Equal(ids, wantBound) {
				t.Errorf("the replay bound %x, want %x", ids, wantBound)
			}

			if *callbacks != wantCalls {
				t.Errorf("%d callbacks asked for, want %d", *callbacks, wantCalls)
			}

			if !bytes.Equal(rewritten(t, rn, cl), before) {
				t.Error("the replay changed the record's adapter bytes")
			}
		})
	}
}

// A replay registers the client's callbacks with a Connect either way, but
// only one that binds a back channel clears the client's lost back channel
// mark: RFC 8881 section 18.46.3 keeps SEQ4_STATUS_CB_PATH_DOWN set until a
// back channel is available, and a replay of a session with no back channel
// makes none available (RFC 17 section 3.2; RFC 21 section 3.4).
func TestCreateSessionReplayClearsALostMarkOnlyWithABackChannel(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mk    func(vfs.ClientID, uint32) ask
		clear bool
	}{
		{"no back channel", plainAsk, false},
		{"back channel", backAsk, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rn := adaptertest.NewRunner(t)
			n := newNode(t, rn, 7)
			cl, a, _, _ := n.failedBuild(t, rn, "c1", tc.mk)

			lost := func() bool {
				rec, err := rn.Mem.Record(t.Context(), plain(rn), cl)
				if err != nil {
					t.Fatal(err)
				}

				return rec.Reach.Down
			}

			r, _, _ := onNewConn(plain(rn))
			wantCreated(t, n.createOn(t, r, a, connectOnly))

			if err := rn.Rec.ChannelDown(t.Context(), plain(rn), cl); err != nil {
				t.Fatal(err)
			}

			if !lost() {
				t.Fatal("ChannelDown did not mark the back channel lost")
			}

			r, _, _ = onNewConn(plain(rn))
			wantCreated(t, n.createOn(t, r, a, connectOnly))

			if got := lost(); got == tc.clear {
				t.Errorf("the replay left the lost mark %v, want %v", got, !tc.clear)
			}
		})
	}
}

// rewritten returns the record's adapter bytes, the one-slot replay. Equal
// bytes before and after prove the adapter wrote no new replay; they do not
// see the record's Reach, which the service's Connect writes when it binds a
// back channel the record does not already show up on this node; the test of
// a lost mark reads that write.
func rewritten(t *testing.T, rn *adaptertest.Runner, cl vfs.ClientID) []byte {
	t.Helper()

	rec, err := rn.Mem.Record(t.Context(), plain(rn), cl)
	if err != nil {
		t.Fatal(err)
	}

	return rec.Adapter
}

// A client that asked for machine credential protection is served no
// CREATE_SESSION, new or replayed, for a caller that does not prove the machine
// or is not the principal that made the client: the refusal is
// NFS4ERR_CLID_INUSE with no stored reply, and nothing is bound, called or
// written (RFC 21 section 3.5). The owner's at the next sequence ID then gets a
// new session.
func TestCreateSessionReplayOfProtectedClientRefused(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	n := newNode(t, rn, 7)
	callbacks := n.countCallbacks()
	owner := protected(rn, vfs.ProtectionIntegrity)

	got := n.do(t, owner, args("c1", verifier2, 0, spMach([]uint32{0}, []uint32{0})))
	wantStatus(t, got, statusOK)

	cl, seq := clientID(got), field(got, offSeq)

	wantCreated(t, n.create(t, owner, backAsk(cl, seq), backBuilds))

	other := alice(t, rn)
	other.Identity.Protection = vfs.ProtectionIntegrity

	for who, call := range map[string]vfs.Call{"no proof": plain(rn), "another principal": other} {
		for path, a := range map[string]ask{"replay": backAsk(cl, seq), "new": backAsk(cl, seq+1)} {
			t.Run(who+" "+path, func(t *testing.T) {
				built, before := *callbacks, rewritten(t, rn, cl)
				r, _, bound := onNewConn(call)

				got := n.createOn(t, r, a, refuse)
				if len(got) != headLen || status(got) != statusInUse {
					t.Errorf("answered %x, want status %d alone", got, statusInUse)
				}

				if ids := bound.IDs(); len(ids) != 0 {
					t.Errorf("the refused call bound %x, want none", ids)
				}

				if *callbacks != built {
					t.Errorf("%d callbacks asked for, want %d", *callbacks, built)
				}

				if !bytes.Equal(rewritten(t, rn, cl), before) {
					t.Error("the refused call changed the record's adapter bytes")
				}
			})
		}
	}

	// an owner check the service could not make is answered its own error
	for path, a := range map[string]ask{"replay": backAsk(cl, seq), "new": backAsk(cl, seq+1)} {
		rn.Faults.Fail(vfs.OpOwns, &vfs.Delay{Cause: vfs.DelayResources})

		if got := n.create(t, owner, a, refuse); status(got) != statusDelay {
			t.Errorf("%s: a failed owner check answered %x, want status %d", path, got, statusDelay)
		}
	}

	// the owner proved is still served its replay, and a new session at the
	// sequence ID the others were refused
	wantCreated(t, n.create(t, owner, backAsk(cl, seq), connectOnly))

	next := n.create(t, owner, backAsk(cl, seq+1), backBuilds)
	wantCreated(t, next)

	if sess, ok := n.sessions.Get(sessionOf(next)); !ok || sess.Client != cl {
		t.Errorf("the owner's CREATE_SESSION at %d holds session %v (%v), want a new one of %v",
			seq+1, sess, ok, cl)
	}
}
