package nfs

import (
	"context"
	"encoding/binary"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The operations and statuses the ending rows answer through a socket (RFC 8881
// section 18 and section 15.1).
const (
	opBindConn        = 41
	opDestroySession  = 44
	opDestroyClientID = 57

	statusBadSession   = 10052 // NFS4ERR_BADSESSION
	statusConnNotBound = 10055 // NFS4ERR_CONN_NOT_BOUND_TO_SESSION

	bindForeOrBoth = 3 // CDFC4_FORE_OR_BOTH

	plainUID = 100 // the AUTH_SYS user whose client the plain rows make
)

// endingNode serves the node's own tables over a memory service, as nfs.New
// builds them, and answers the service, the node's sessions and the address to
// dial. The server is built over the handlers the test keeps, so the test can
// read the sessions.
func endingNode(t *testing.T) (*memory.Service, *protocol.Sessions, netip.AddrPort) {
	t.Helper()

	d := leakChecked(t)
	h := handlers(d)

	srv, err := core.NewServer(d, nfsSettings(only4), core.Listener{
		Services: []string{"nfs"},
		Network:  "tcp",
		Protocol: protocol.New(tables(d, h), d.Budgets, h.Sessions, hostClock{}),
	})
	if err != nil {
		t.Fatal(err)
	}

	start(t, srv)

	return d.VFS.(*memory.Service), h.Sessions, serving(t, srv)
}

// open makes the client of uid with EXCHANGE_ID and its session with
// CREATE_SESSION, over c, the connection the session is then bound to, and
// answers the session as the node holds it. The session's end is the test's:
// the node's sessions are ended when the test is.
func open(t *testing.T, c *nfsclient.Client, reg *protocol.Sessions, uid uint32) *protocol.Session {
	t.Helper()

	_, id := makeSession(t, c, uid)

	sess, ok := reg.Get(id)
	if !ok {
		t.Fatal("the node holds no session of the CREATE_SESSION answered")
	}

	t.Cleanup(func() {
		reg.EndClient(sess.Client)
	})

	return sess
}

// makeSession makes the client of uid and its session over c, and answers the
// client and the session's ID as CREATE_SESSION replied them.
func makeSession(t *testing.T, c *nfsclient.Client, uid uint32) (uint64, protocol.SessionID) {
	t.Helper()

	rep, err := c.Do(within(t), exchangeIDCall(t, uid))
	if err != nil {
		t.Fatal(err)
	}

	cl := binary.BigEndian.Uint64(rep.Body[replyClientID:])
	seq := binary.BigEndian.Uint32(rep.Body[replySeqID:])

	rep, err = c.Do(within(t), createSessionCall(uid, cl, seq))
	if err != nil {
		t.Fatal(err)
	}

	if len(rep.Body) != createReplyLen {
		t.Fatalf("CREATE_SESSION answered %x, want %d bytes", rep.Body, createReplyLen)
	}

	return cl, protocol.SessionID(rep.Body[replySession : replySession+16])
}

// loneCall is a COMPOUND of minor version 1 whose one operation is code with
// the argument bytes args: no SEQUENCE leads it.
func loneCall(code uint32, args []byte) nfsclient.Call {
	call := nfsclient.Call{
		Prog: progNFS, Vers: 4, Proc: procCompound, Cred: nfsclient.AuthSys(plainUID, plainUID),
	}

	call.Args = append(words(0, 1, 1, code), args...)

	return call
}

// endingCall is a COMPOUND of minor version 1 whose SEQUENCE names sess at
// slot 0 under sequence ID seq, and whose second operation is code with the
// argument bytes args.
func endingCall(sess *protocol.Session, seq, code uint32, args []byte) nfsclient.Call {
	call := sessionCall(sess, seq, 0, false, code)
	call.Cred = nfsclient.AuthSys(plainUID, plainUID)
	call.Args = append(call.Args, args...)

	return call
}

// compoundStatus is the status a COMPOUND's reply opens with, and the number
// of results it carries.
func compoundStatus(t *testing.T, rep nfsclient.Reply) (status, results uint32) {
	t.Helper()

	if len(rep.Body) < 12 {
		t.Fatalf("the reply holds %d bytes, too few for a COMPOUND's head", len(rep.Body))
	}

	return binary.BigEndian.Uint32(rep.Body), binary.BigEndian.Uint32(rep.Body[8:])
}

// wantCompound fails t unless the reply to call, sent on c, opens with status
// and holds results results.
func wantCompound(
	t *testing.T, name string, c *nfsclient.Client, call nfsclient.Call, status, results uint32,
) {
	t.Helper()

	rep, err := c.Do(within(t), call)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}

	if gotStatus, gotResults := compoundStatus(t, rep); gotStatus != status ||
		gotResults != results {
		t.Errorf("%s answered status %d with %d results, want %d with %d",
			name, gotStatus, gotResults, status, results)
	}
}

// wantEnded fails t unless the service saw the end of a client's last session
// and then the client's destruction, in that order, and nothing else that
// mutates: the Disconnect that says the node holds no session, then the one
// Destroy. A lease renewal, which every SEQUENCE of a live client makes, is not
// counted.
func wantEnded(t *testing.T, all []vfs.Op) {
	t.Helper()

	var ops []vfs.Op

	for _, op := range all {
		if op != vfs.OpRenew {
			ops = append(ops, op)
		}
	}

	if len(ops) != 2 || ops[0] != vfs.OpDisconnect || ops[1] != vfs.OpDestroy {
		t.Errorf("the service saw %v, want a Disconnect then a Destroy", ops)
	}
}

// A DESTROY_SESSION alone in its COMPOUND, from a connection the session is not
// bound to, is refused: a connection that never spoke for the session does not
// end it (RFC 8881 section 18.37.3). The session still serves its own
// connection afterwards. Catches a check that is not made, which lets any
// connection that learns a session ID end it.
func TestALoneDestroySessionFromAnUnboundConnectionIsRefused(t *testing.T) {
	_, reg, addr := endingNode(t)
	owner, other := client(t, addr), client(t, addr)
	sess := open(t, owner, reg, plainUID)

	wantCompound(t, "a lone DESTROY_SESSION from another connection", other,
		loneCall(opDestroySession, sess.ID[:]), statusConnNotBound, 1)

	if _, ok := reg.Get(sess.ID); !ok {
		t.Error("the registry lost the session the refused connection named")
	}

	wantCompound(t, "the SEQUENCE after the refusal", owner, plainSequence(sess, 1), 0, 1)
}

// plainSequence is a lone SEQUENCE of sess at slot 0 under sequence ID seq.
func plainSequence(sess *protocol.Session, seq uint32) nfsclient.Call {
	call := sessionCall(sess, seq, 0, false)
	call.Cred = nfsclient.AuthSys(plainUID, plainUID)

	return call
}

// A SEQUENCE binds the connection it comes on to the session, so a COMPOUND
// that opens with one and ends the session is served from a connection that
// never bound: the session ends, and the client, which holds no other, is then
// destroyed from the same connection, the service seeing the Disconnect before
// the Destroy. Catches a SEQUENCE that does not bind, which leaves a client
// unable to end its session from a connection it reconnected on.
func TestASequenceBindsTheConnectionThatEndsTheSession(t *testing.T) {
	mem, reg, addr := endingNode(t)
	owner, other := client(t, addr), client(t, addr)
	sess := open(t, owner, reg, plainUID)

	mem.Reset()

	wantCompound(t, "SEQUENCE and DESTROY_SESSION on another connection", other,
		endingCall(sess, 1, opDestroySession, sess.ID[:]), 0, 2)

	if _, ok := reg.Get(sess.ID); ok {
		t.Error("the registry holds the session after its end")
	}

	wantCompound(t, "a SEQUENCE over the ended session", owner,
		plainSequence(sess, 2), statusBadSession, 1)

	wantCompound(t, "DESTROY_CLIENTID of the client left with no session", other,
		loneCall(opDestroyClientID, binary.BigEndian.AppendUint64(nil, uint64(sess.Client))), 0, 1)

	wantEnded(t, mem.Ops())
}

// A connection binds a session with BIND_CONN_TO_SESSION and its SEQUENCE is
// then served; a connection that has begun to close binds nothing, so a bind
// that races the close leaves no entry on a connection that is gone (RFC 8881
// section 18.34). Catches a bind that outlives the connection's close.
func TestBindConnToSessionBindsAConnectionUntilItCloses(t *testing.T) {
	for _, closing := range []bool{false, true} {
		name := "open"
		if closing {
			name = "closing"
		}

		t.Run(name, func(t *testing.T) {
			var reg *protocol.Sessions

			mem, _, srv := replaying(t, allVersions, func(s *replayShape) {
				reg = s.reg
				if closing {
					s.wrap = func(p core.Protocol) core.Protocol {
						return closingProtocol{p}
					}
				}
			})
			sess := newSession(t, mem, reg)
			c := client(t, serving(t, srv))

			args := append(append([]byte(nil), sess.ID[:]...), words(bindForeOrBoth, 0)...)

			if closing {
				wantCompound(t, "BIND_CONN_TO_SESSION on a closing connection", c,
					loneCall(opBindConn, args), statusBadSession, 1)

				if got := reg.Conns(sess); got != 0 {
					t.Errorf(
						"a closing connection was bound: the session holds %d connections",
						got,
					)
				}

				return
			}

			wantCompound(t, "BIND_CONN_TO_SESSION", c, loneCall(opBindConn, args), 0, 1)

			if got := reg.Conns(sess); got != 1 {
				t.Errorf("the session holds %d connections after the bind, want 1", got)
			}

			wantCompound(t, "the SEQUENCE after the bind", c, plainSequence(sess, 1), 0, 1)
		})
	}
}

// serveSessions is an adapter over the fixture's service whose NFSv4 table is
// the node's own, with the sessions it keeps, for a test that makes sessions
// of its own; it answers them and the address to dial. The contexts the test
// leaves are swept when it ends.
func (f *gssFixture) serveSessions(t *testing.T) (*protocol.Sessions, netip.AddrPort) {
	t.Helper()

	d := adapter.Deps{VFS: f.faults, Budgets: f.b, Metrics: metrics.New("test", "test")}
	h := handlers(d)

	srv, err := core.NewServer(d, nfsSettings(allVersions), core.Listener{
		Services: []string{"nfs", "mount", "nlm", "nsm"}, Network: "tcp",
		Protocol: protocol.New(tables(d, h), f.b, h.Sessions, f.clock, protocol.SignIn(f.faults)),
	})
	if err != nil {
		t.Fatal(err)
	}

	start(t, srv)

	addr := srv.Addrs()[adapter.Socket{Service: "nfs", Network: "tcp"}][0]

	t.Cleanup(func() {
		f.sweep(t, &gssServer{b: f.b, addr: addr})
	})

	return h.Sessions, addr
}

// doEnding sends call on c under g at krb5i, the level the protected client's
// proof and protection must reach, and fails t unless the reply opens with
// status and holds results results.
func (f *gssFixture) doEnding(
	t *testing.T, name string, c *nfsclient.Client, g *nfsclient.GSS, call nfsclient.Call,
	status, results uint32,
) {
	t.Helper()

	rep, err := c.DoGSS(within(t), g, nfsclient.GSSSvcIntegrity, call)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}

	if gotStatus, gotResults := compoundStatus(t, rep); gotStatus != status ||
		gotResults != results {
		t.Errorf("%s answered status %d with %d results, want %d with %d",
			name, gotStatus, gotResults, status, results)
	}
}

// The twin of the plain rows for a client under SP4_MACH_CRED, over two
// Kerberos connections of the client's machine: a SEQUENCE from a connection
// not bound to the session is refused, since a protected session binds only
// with BIND_CONN_TO_SESSION (RFC 8881 section 2.10.3.1); the bind is served to
// the machine; then the connection ends the session and destroys the client.
// Catches a SEQUENCE that binds past the protection. The refusal of a caller
// that is not the machine is the unit tests' (the fixture's one principal is
// the machine).
func TestAProtectedSessionIsBoundThenEndedOverTwoConnections(t *testing.T) {
	f := newGSSFixture(t, 1<<20)
	reg, addr := f.serveSessions(t)

	owner, other := client(t, addr), client(t, addr)
	og, tg := f.setUp(t, owner, "admin"), f.setUp(t, other, "admin")
	sess := f.openProtected(t, owner, og, reg)

	bind := loneCall(
		opBindConn,
		append(append([]byte(nil), sess.ID[:]...), words(bindForeOrBoth, 0)...),
	)

	f.doEnding(t, "a SEQUENCE before any bind", other, tg, sessionCall(sess, 1, 0, false),
		statusConnNotBound, 1)
	f.doEnding(t, "BIND_CONN_TO_SESSION", other, tg, bind, 0, 1)

	f.svc.Reset()

	f.doEnding(t, "SEQUENCE and DESTROY_SESSION", other, tg,
		endingCall(sess, 1, opDestroySession, sess.ID[:]), 0, 2)
	f.doEnding(t, "DESTROY_CLIENTID", other, tg,
		loneCall(opDestroyClientID, binary.BigEndian.AppendUint64(nil, uint64(sess.Client))), 0, 1)

	wantEnded(t, f.svc.Ops())

	f.destroy(t, owner, og)
	f.destroy(t, other, tg)
}

// openProtected makes a client under SP4_MACH_CRED over c under g, at krb5i,
// with an EXCHANGE_ID and a CREATE_SESSION, and answers the session as reg
// holds it. The client's end is the test's: reg ends it when the test does.
func (f *gssFixture) openProtected(
	t *testing.T, c *nfsclient.Client, g *nfsclient.GSS, reg *protocol.Sessions,
) *protocol.Session {
	t.Helper()

	args := append([]byte("11223344"), words(8)...)
	args = append(args, []byte("client-a")...)
	args = append(args, words(0)...)                // no eia_flags
	args = append(args, words(1, 1, 0, 1, 0, 0)...) // SP4_MACH_CRED, no implementation id

	call := nfsclient.Call{Prog: progNFS, Vers: 4, Proc: procCompound}

	call.Args = append(words(0, 1, 1, opExchangeID), args...)

	rep, err := c.DoGSS(within(t), g, nfsclient.GSSSvcIntegrity, call)
	if err != nil {
		t.Fatal(err)
	}

	cl := binary.BigEndian.Uint64(rep.Body[replyClientID:])
	seq := binary.BigEndian.Uint32(rep.Body[replySeqID:])

	create := createSessionCall(plainUID, cl, seq)

	rep, err = c.DoGSS(within(t), g, nfsclient.GSSSvcIntegrity, create)
	if err != nil {
		t.Fatal(err)
	}

	if len(rep.Body) != createReplyLen {
		t.Fatalf("CREATE_SESSION answered %x, want %d bytes", rep.Body, createReplyLen)
	}

	sess, ok := reg.Get(protocol.SessionID(rep.Body[replySession : replySession+16]))
	if !ok {
		t.Fatal("the node holds no session of the CREATE_SESSION answered")
	}

	t.Cleanup(func() {
		reg.EndClient(sess.Client)
	})

	return sess
}

// A node's adapter that has stopped does not decide again at a newer Gen, which
// the service answers to its Disconnect once a Connect listed the client again:
// the adapter built by New learns it has stopped, so the second Disconnect, at
// a session another adapter holds, is not sent. Catches a Stopped that New does
// not wire, which leaves the rule off in production.
func TestANewAdapterThatStoppedEndsARepeatAtANewerGen(t *testing.T) {
	d := leakChecked(t)
	mem := d.VFS.(*memory.Service)
	faults := vfstest.Faults(mem)
	rec := vfstest.RecordMutations(faults)
	d.VFS = rec

	var (
		mu   sync.Mutex
		held []func(ctx context.Context) error
	)

	d.Retry = func(call func(ctx context.Context) error) {
		mu.Lock()
		defer mu.Unlock()

		held = append(held, call)
	}

	srv := serve(t, d, nfsSettings(only4))
	c := client(t, serving(t, srv))
	cl, id := makeSession(t, c, plainUID)

	faults.Fail(vfs.OpDisconnect, &vfs.Delay{Cause: vfs.DelayResources})
	wantCompound(t, "DESTROY_SESSION", c, loneCall(opDestroySession, id[:]), 0, 1)

	mu.Lock()
	retry := held[0]
	mu.Unlock()

	disconnects := func() []vfs.SessionEnd {
		var sent []vfs.SessionEnd

		for _, m := range rec.Calls() {
			if m.Op == vfs.OpDisconnect {
				sent = append(sent, m.End)
			}
		}

		return sent
	}

	before := len(disconnects())
	hold := faults.Hold(vfs.OpDisconnect)
	done := make(chan error, 1)

	go func() {
		done <- retry(t.Context())
	}()

	select {
	case <-hold.Reached():
	case <-time.After(10 * time.Second):
		t.Fatal("the repeat sent no Disconnect")
	}

	call := mem.Admin()

	record, err := mem.Record(t.Context(), call, vfs.ClientID(cl))
	if err != nil {
		t.Fatal(err)
	}

	owner, a := vfs.ClientID(cl), record.Adapter
	if _, err := mem.AddSession(t.Context(), call, owner, a, a); err != nil {
		t.Fatal(err)
	}

	if err := srv.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}

	hold.Release()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the repeat answered %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the repeat did not end")
	}

	if sent := disconnects()[before:]; len(sent) != 1 {
		t.Errorf(
			"the service saw %+v after the stop, want the one Disconnect at the first Gen",
			sent,
		)
	}
}

// A COMPOUND without a SEQUENCE whose first operation is not the ending
// operation, as [CREATE_SESSION, X], is NFS4ERR_NOT_ONLY_OP for X: it is not
// the COMPOUND's sole operation, even though nothing follows it (RFC 8881
// sections 18.34.3, 18.37.3 and 18.50.3). CREATE_SESSION leads because it is
// the one operation that may open a COMPOUND without a SEQUENCE and be
// answered NFS4_OK beside others: EXCHANGE_ID there is NOT_ONLY_OP itself. Nothing is bound or ended and the
// service sees no ending call. Catches a check that asks whether X is the last
// operation and not whether it is the only one.
func TestAnEndingOperationBehindAnotherIsNotOnlyOp(t *testing.T) {
	const statusNotOnlyOp = 10081 // NFS4ERR_NOT_ONLY_OP

	for _, tc := range []struct {
		name string
		code uint32
		args func(*protocol.Session) []byte
	}{
		{"BIND_CONN_TO_SESSION", opBindConn, func(s *protocol.Session) []byte {
			return append(append([]byte(nil), s.ID[:]...), words(bindForeOrBoth, 0)...)
		}},
		{"DESTROY_SESSION", opDestroySession, func(s *protocol.Session) []byte {
			return s.ID[:]
		}},
		{"DESTROY_CLIENTID", opDestroyClientID, func(s *protocol.Session) []byte {
			return binary.BigEndian.AppendUint64(nil, uint64(s.Client))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mem, reg, addr := endingNode(t)
			owner := client(t, addr)

			rep, err := owner.Do(within(t), exchangeIDCall(t, plainUID))
			if err != nil {
				t.Fatal(err)
			}

			cl := binary.BigEndian.Uint64(rep.Body[replyClientID:])
			seq := binary.BigEndian.Uint32(rep.Body[replySeqID:])

			if rep, err = owner.Do(within(t), createSessionCall(plainUID, cl, seq)); err != nil {
				t.Fatal(err)
			}

			sess, ok := reg.Get(protocol.SessionID(rep.Body[replySession : replySession+16]))
			if !ok {
				t.Fatal("the node holds no session of the CREATE_SESSION answered")
			}

			t.Cleanup(func() { reg.EndClient(sess.Client) })

			bound := reg.Conns(sess)

			mem.Reset()

			// The next CREATE_SESSION of the client, a second session, then X.
			call := createSessionCall(plainUID, cl, seq+1)
			head := len(words(0, 1, 1, opCreateSession))
			call.Args = append(words(0, 1, 2, opCreateSession), call.Args[head:]...)
			call.Args = append(call.Args, words(tc.code)...)
			call.Args = append(call.Args, tc.args(sess)...)

			wantCompound(t, "[CREATE_SESSION, "+tc.name+"]", owner, call, statusNotOnlyOp, 2)

			if _, ok := reg.Get(sess.ID); !ok {
				t.Error("the registry lost the session")
			}

			if got := reg.Conns(sess); got != bound {
				t.Errorf("the session holds %d connections, want the %d it had", got, bound)
			}

			for _, op := range mem.Ops() {
				if op == vfs.OpDisconnect || op == vfs.OpDestroy {
					t.Errorf("the service saw %v, want no ending call", mem.Ops())
				}
			}
		})
	}
}
