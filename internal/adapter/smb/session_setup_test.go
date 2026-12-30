package smb_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"net/netip"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/gss/gsstest"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

const (
	cmdSessionSetup      = 0x0001
	flagSigned           = 0x00000008
	flagBinding          = 0x01 // of a SESSION_SETUP request (MS-SMB2 2.2.5)
	flagIsGuest          = 0x01 // of its response (MS-SMB2 2.2.6)
	flagIsNull           = 0x02
	statusMoreProcessing = 0xC0000016
	statusAccessDenied   = 0xC0000022
	statusLogonFailure   = 0xC000006D
)

const password = "Passw0rd!"

// withPassword is newDeps whose service lets admin sign in with password. The test
// is checked for leaks once that service has stopped.
func withPassword(t *testing.T) (adapter.Deps, *memory.Service) {
	t.Helper()
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	svc := memory.WithPassword(t, password)
	d.VFS = svc
	return d, svc
}

// client is an SMB client's session on a connection of its own, whose failures end
// the test. It has the one session at a time.
type client struct{ *smbclient.Session }

// on311 is a client whose connection negotiated 3.1.1 as the captured one did.
func on311(t *testing.T, a netip.AddrPort) *client {
	t.Helper()
	return negotiates(t, a, captured(t, "samba-session-negotiate311-request"))
}

// negotiates is a client whose connection to a negotiated by msg, which asks for
// credits enough for every test here.
func negotiates(t *testing.T, a netip.AddrPort, msg []byte) *client {
	t.Helper()
	binary.LittleEndian.PutUint16(msg[14:], 128)
	c := dial(t, a)
	if r, err := c.Negotiate(within(t), msg); err != nil || r.Status != 0 {
		t.Fatalf("a NEGOTIATE was answered %+v, %v, want a success", r, err)
	}
	return &client{c.NewSession()}
}

// within is a context that ends once a test has waited long enough for a reply.
func within(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	t.Cleanup(cancel)
	return ctx
}

// again gives c a session that has not signed in, on the same connection.
func (c *client) again() { c.Session = c.NewSession() }

// step runs one leg of a sign-in and returns the reply to it and to each of behind.
func (c *client) step(t *testing.T, init gsstest.Initiator, behind ...smbclient.Request) []reply {
	t.Helper()
	rs, err := c.Step(within(t), init, behind...)
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

// signsIn runs the whole sign-in of init and returns the last reply.
func (c *client) signsIn(t *testing.T, init gsstest.Initiator) reply {
	t.Helper()
	r, err := c.SignIn(within(t), init)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// chain sends rs in one message and returns the reply to each.
func (c *client) chain(t *testing.T, rs ...smbclient.Request) []reply {
	t.Helper()
	send(t, c.Client, c.Encode(rs...))
	var got []reply
	for len(got) < len(rs) {
		got = append(got, recv(t, c.Client)...)
	}
	if len(got) != len(rs) || got[0].ID != rs[0].ID {
		t.Fatalf("a chain of %d was answered %+v, want a reply to each", len(rs), got)
	}
	return got
}

// empty is the body of an ECHO and of a LOGOFF.
var empty = []byte{4, 0, 0, 0}

// related is a request of cmd to chain behind another, on whose session it runs: its
// own header names none (MS-SMB2 3.3.5.2.7.2).
func (c *client) related(cmd uint16) smbclient.Request {
	r := c.Request(cmd, empty...)
	r.Flags, r.Session = flagRelated, ^uint64(0)
	return r
}

// sessionFlags is a SESSION_SETUP response's SessionFlags.
func sessionFlags(r reply) uint16 { return binary.LittleEndian.Uint16(r.Body[2:]) }

// echoes sends an ECHO on c's session, signed by by unless it is nil, and returns
// the reply.
func (c *client) echoes(t *testing.T, by *protocol.Signer) reply {
	t.Helper()
	return c.sends(t, cmdEcho, by)
}

// sends is echoes for cmd, whose body is an ECHO's.
func (c *client) sends(t *testing.T, cmd uint16, by *protocol.Signer) reply {
	t.Helper()
	s := *c.Session
	s.Signer = by
	r, err := s.Do(within(t), cmd, empty...)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// calling serves SMB over d with an ECHO that records the Call it is given, and
// fails if its session holds a key that only its sign-in needed.
func calling(t *testing.T, d adapter.Deps) (netip.AddrPort, <-chan vfs.Call) {
	t.Helper()
	a, calls, _ := callingOn(t, d)
	return a, calls
}

// callingOn is calling, and the server's sessions.
func callingOn(t *testing.T, d adapter.Deps) (netip.AddrPort, <-chan vfs.Call, *protocol.Registry) {
	t.Helper()
	calls := make(chan vfs.Call, 64)
	srv, sessions := echoServer(t, d, func(_ context.Context, r *core.Request, _ echoRequest) (echoResponse, error) {
		if p := r.State.(*protocol.State).Session.Proof; !reflect.DeepEqual(p.Keys, vfs.Keys{}) || p.MIC != nil {
			t.Error("a session holds its sign-in's keys once it is set up")
		}
		calls <- r.Call
		return echoResponse{}, nil
	})
	return start(t, srv), calls, sessions
}

// guidOf is the ClientGuid of neg, a NEGOTIATE (MS-SMB2 2.2.3).
func guidOf(neg []byte) []byte { return neg[64+12:][:16] }

// recordOf is the client record named name, and whether there is one.
func recordOf(t *testing.T, svc *memory.Service, name []byte) (vfs.ClientRecord, bool) {
	t.Helper()
	rec, found, _, err := svc.ClientByName(t.Context(), svc.Admin(), vfs.ProtocolSMB, name)
	if err != nil {
		t.Fatal(err)
	}
	return rec, found
}

func bare() gsstest.Initiator { return gsstest.NTLM("admin", password, "") }

func wrapped(m gsstest.Initiator) gsstest.Initiator {
	return gsstest.SPNEGO(gsstest.Offer{OID: gsstest.OIDNTLM, Mechanism: m})
}

// proven is what the service answers a sign-in of init, made with no SMB around
// it.
func proven(t *testing.T, svc vfs.Service, init gsstest.Initiator) vfs.Evidence {
	t.Helper()
	m := gss.SPNEGO(svc, vfs.SignInStep{Service: vfs.ServiceCIFS, Transport: vfs.TransportSMB, Client: netip.MustParseAddr("127.0.0.1")}, rand.Reader)
	var out []byte
	for range 4 {
		in, _, err := init.Step(t.Context(), out)
		if err != nil {
			t.Fatal(err)
		}
		var done bool
		if out, done, err = m.Step(t.Context(), in); err != nil {
			t.Fatal(err)
		}
		if done {
			return m.Context().Evidence
		}
	}
	t.Fatal("the sign-in has no end")
	return vfs.Evidence{}
}

// A user signs in by NTLMv2 on every dialect, with SPNEGO around it and without,
// and the last reply is signed with the key the client derives, on 3.1.1 from the
// hash of what the two said. From then on a request is served signed alone, as
// who SignIn said it is, from the client's address and with SMB's rules. Catches
// a session whose ID the client is not told, a key derived from other bytes than
// it saw, an unsigned success, which it drops, an identity that says more or less
// than was proven, and a SignIn for another service, transport or client than
// this one, which would take a ticket issued for NFS.
func TestAUserSignsIn(t *testing.T) {
	d, svc := withPassword(t)
	evidence := proven(t, svc, bare())
	if evidence.Principal != svc.Store.Admin.Principal {
		t.Fatalf("the service signs %+v in, want its administrator", evidence)
	}
	svc.Reset()
	a, calls := calling(t, d)
	for _, c := range []struct {
		name, neg string
		init      gsstest.Initiator
	}{
		{"2.1", "samba-session-negotiate210-request", wrapped(bare())},
		{"2.1, bare", "samba-session-negotiate210-request", bare()},
		{"3.0", "samba-session-negotiate300-request", wrapped(bare())},
		{"3.0.2", "samba-session-negotiate302-request", wrapped(bare())},
		{"3.1.1", "samba-session-negotiate311-request", wrapped(bare())},
		{"3.1.1, bare", "samba-session-negotiate311-request", bare()},
	} {
		t.Run(c.name, func(t *testing.T) {
			cl := negotiates(t, a, captured(t, c.neg))
			r := cl.signsIn(t, c.init)
			if r.Status != 0 || sessionFlags(r) != 0 {
				t.Fatalf("the sign-in was answered %+v, want a success with no flag", r)
			}
			if !cl.Signed(r) {
				t.Fatalf("the success is not signed with the client's key: % x", r.Raw)
			}
			if r := cl.echoes(t, nil); r.Status != statusAccessDenied || r.Flags&flagSigned != 0 {
				t.Errorf("an unsigned request was answered %+v, want STATUS_ACCESS_DENIED, not signed", r)
			}
			if r := cl.echoes(t, cl.Signer); r.Status != 0 || !cl.Signed(r) || r.Session != cl.ID {
				t.Fatalf("a signed request was answered %+v, want a signed success on session %d", r, cl.ID)
			}
			rec, _ := recordOf(t, svc, guidOf(captured(t, c.neg)))
			want := vfs.Call{
				Caps:     vfs.SMBCaps,
				Client:   rec.ID,
				Identity: vfs.Identity{Proof: vfs.ProofSecret, Protection: vfs.ProtectionIntegrity, Evidence: evidence, Client: netip.MustParseAddr("127.0.0.1")},
				Session:  vfs.SessionRef{NodeEpoch: nodeEpoch, ID: cl.ID},
			}
			if got := <-calls; !reflect.DeepEqual(got, want) || got.Client == 0 {
				t.Errorf("the request's Call is %+v, want %+v, of the machine's client", got, want)
			}
		})
	}
	for _, m := range svc.Calls() {
		switch m.Op {
		case vfs.OpConnect, vfs.OpDisconnect:
			continue
		case vfs.OpSignIn:
		default:
			t.Errorf("signing in called %v at the service, want SignIn and the client's record alone", m.Op)
			continue
		}
		if s := m.SignIn; s.Service != vfs.ServiceCIFS || s.Transport != vfs.TransportSMB || s.Client != netip.MustParseAddr("127.0.0.1") {
			t.Errorf("SignIn was called for service %v over transport %v from %v, want CIFS over SMB from 127.0.0.1", s.Service, s.Transport, s.Client)
		}
	}
}

// A user signs in with a Kerberos ticket, in the one leg a ticket takes: the reply
// names the session, brings the AP-REP the client knows the server by, and is signed
// with the ticket's key, on 3.1.1 from the hash of that one request. A request after
// it runs as who the ticket names, by proof of a ticket. One issued for NFS signs
// nobody in. Catches an AP-REP or a key lost on the way, and a sign-in that counts on
// a second leg.
func TestAUserSignsInWithATicket(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	const cifs, nfs = "cifs/nas.test", "nfs/nas.test"
	svc, realm := memory.WithRealm(t, "TEST.REALM", cifs, nfs)
	d.VFS = svc
	end := time.Now().Add(time.Hour)
	holding := func(service string) gsstest.Initiator {
		k, err := gsstest.Kerberos(realm.APReq(memory.Ticket{Client: "admin", Service: service, End: end}))
		if err != nil {
			t.Fatal(err)
		}
		return gsstest.SPNEGO(gsstest.Offer{OID: gsstest.OIDKerberos, Mechanism: k}, gsstest.Offer{OID: gsstest.OIDNTLM})
	}
	evidence := proven(t, svc, holding(cifs))
	if evidence.Principal != svc.Store.Admin.Principal {
		t.Fatalf("the service signs %+v in, want its administrator", evidence)
	}
	a, calls := calling(t, d)
	for _, dialect := range []string{"210", "311"} {
		t.Run(dialect, func(t *testing.T) {
			cl := negotiates(t, a, captured(t, "samba-session-negotiate"+dialect+"-request"))
			r := cl.step(t, holding(cifs))[0]
			if r.Status != 0 || sessionFlags(r) != 0 || !cl.Signed(r) {
				t.Fatalf("the first leg was answered %+v, want a success with no flag, signed with the ticket's key", r)
			}
			if r := cl.echoes(t, cl.Signer); r.Status != 0 || !cl.Signed(r) {
				t.Fatalf("a signed request was answered %+v, want a signed success", r)
			}
			want := vfs.Identity{Proof: vfs.ProofTicket, Protection: vfs.ProtectionIntegrity, Evidence: evidence, Client: netip.MustParseAddr("127.0.0.1")}
			if got := (<-calls).Identity; !reflect.DeepEqual(got, want) {
				t.Errorf("the request runs as %+v, want %+v", got, want)
			}
		})
	}
	if r := on311(t, a).signsIn(t, holding(nfs)); r.Status != statusLogonFailure {
		t.Errorf("a ticket for NFS was answered %+v, want STATUS_LOGON_FAILURE", r)
	}
}

// The reply to a sign-in's first leg is the reference server's but for the token,
// the session's ID and what follows from them: its success's body, not an ERROR's,
// under STATUS_MORE_PROCESSING_REQUIRED. Catches a field out of its place, which a
// test that reads replies with the offsets it wrote them by cannot.
func TestAFirstLegIsAnsweredAsTheReferenceServerDoes(t *testing.T) {
	d, _ := withPassword(t)
	_, a := serve(t, d)
	want := captured(t, "samba-session-setup-ntlmnegotiate-reply")
	c := on311(t, a)
	r := c.step(t, wrapped(bare()))[0]
	got := bytes.Clone(r.Raw[:72])
	for _, f := range [][2]int{{14, 2}, {40, 8}, {70, 2}} { // CreditResponse, SessionId, SecurityBufferLength
		copy(got[f[0]:][:f[1]], want[f[0]:])
	}
	if !bytes.Equal(got, want[:72]) {
		t.Errorf("a first leg was answered\n% x\nwant\n% x", got, want[:72])
	}
	if _, err := gsstest.ParseNegToken(c.Token); err != nil {
		t.Error(err)
	}
}

// noResponse is an AUTHENTICATE with nothing proven in it.
func noResponse(a *gsstest.NTLMAuthenticate) { a.LM, a.NT, a.SessionKey, a.MIC = nil, nil, nil, nil }

// A null and a guest sign-in end in a session with no key, flagged as what it is
// in a reply that is not signed, and its unsigned requests are served as nobody's.
// Each is reported once, once it is set up, and makes no SignIn. A guest's has a
// client of its own, and a null one none. Catches one taken for a user, one the reply
// does not tell apart, one held to a signature it cannot make, one reported before it
// is a session or never, and a client for a session that can open no file.
func TestASessionWithNoKey(t *testing.T) {
	d, svc := withPassword(t)
	d.Metrics = metrics.New("v", "c")
	a, calls := calling(t, d)
	from := netip.MustParseAddr("127.0.0.1")
	for _, c := range []struct {
		name   string
		user   string
		edit   func(*gsstest.NTLMAuthenticate)
		flags  uint16
		report vfs.KeylessSetup
	}{
		{"null", "", noResponse, flagIsNull, vfs.KeylessSetup{Outcome: vfs.KeylessAnonymous, Client: from}},
		{"guest", "Guest", nil, flagIsGuest, vfs.KeylessSetup{Outcome: vfs.KeylessGuest, Name: "Guest", Client: from}},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, spnego := range []bool{false, true} {
				svc.Reset()
				ntlm := gsstest.NTLM(c.user, "", "")
				ntlm.Edit = c.edit
				var init gsstest.Initiator = ntlm
				if spnego {
					sp := gsstest.SPNEGO(gsstest.Offer{OID: gsstest.OIDNTLM, Mechanism: ntlm})
					sp.Edit = func(n *gsstest.NegToken) { n.MIC = nil } // it has no key to make one with
					init = sp
				}
				cl := on311(t, a)
				r := cl.signsIn(t, init)
				if r.Status != 0 || sessionFlags(r) != c.flags || r.Flags&flagSigned != 0 {
					t.Fatalf("in SPNEGO: %v: the sign-in was answered %+v, want an unsigned success flagged %#x", spnego, r, c.flags)
				}
				ops := []vfs.Op{vfs.OpConnect, vfs.OpKeyless}
				if c.flags == flagIsNull {
					ops = ops[1:]
				}
				if got := svc.Calls(); !slices.Equal(svc.Ops(), ops) || *got[len(got)-1].Keyless != c.report {
					t.Errorf("in SPNEGO: %v: the service was called %+v, want %v, reporting %+v", spnego, got, ops, c.report)
				}
				if r := cl.echoes(t, nil); r.Status != 0 || r.Flags&flagSigned != 0 {
					t.Fatalf("in SPNEGO: %v: a request on it was answered %+v, want an unsigned success", spnego, r)
				}
				want := vfs.Call{
					Caps:     vfs.SMBCaps,
					Identity: vfs.Identity{Client: from},
					Session:  vfs.SessionRef{NodeEpoch: nodeEpoch, ID: cl.ID},
				}
				got := <-calls
				if (got.Client != 0) != (c.flags == flagIsGuest) {
					t.Errorf("in SPNEGO: %v: the request is client %d's, want one for a guest alone", spnego, got.Client)
				}
				if got.Client = 0; !reflect.DeepEqual(got, want) {
					t.Errorf("in SPNEGO: %v: the request's Call is %+v, want %+v", spnego, got, want)
				}
			}
		})
	}
}

// A sign-in that fails is STATUS_LOGON_FAILURE with an ERROR's body and leaves no
// session: a wrong password, a user the service does not know, a service that
// cannot judge and one that asks for time alike. None is made a guest's, none is
// reported as one, and the next sign-in on the connection succeeds. Catches a
// mistyped password that becomes a guest session, one whose session stays, and a
// delay that has the leg run again on a mechanism that is over.
func TestAFailedSignInLeavesNoSession(t *testing.T) {
	d, svc := withPassword(t)
	faults := vfstest.Faults(svc)
	d.VFS = faults
	_, a := serve(t, d)
	c := on311(t, a)
	before := d.Budgets.Connection.Reserved()
	for _, tc := range []struct {
		name  string
		init  gsstest.Initiator
		fault error
	}{
		{"a wrong password", wrapped(gsstest.NTLM("admin", "wrong", "")), nil},
		{"a wrong password, bare", gsstest.NTLM("admin", "wrong", ""), nil},
		{"a guest with a password", wrapped(gsstest.NTLM("guest", password, "")), nil},
		{"an unknown user", wrapped(gsstest.NTLM("nobody", password, "")), nil},
		{"a service that cannot judge", wrapped(bare()), vfs.ErrUnavailable},
		{"a service that asks for time", wrapped(bare()), &vfs.Delay{Cause: vfs.DelayResources}},
	} {
		svc.Reset()
		if tc.fault != nil {
			faults.Fail(vfs.OpSignIn, tc.fault)
		}
		c.again()
		r := c.signsIn(t, tc.init)
		if r.Status != statusLogonFailure || r.Flags&flagSigned != 0 || !bytes.Equal(r.Body, errorBody) {
			t.Errorf("%s was answered %+v, want STATUS_LOGON_FAILURE, not signed, with an ERROR's body", tc.name, r)
		}
		if slices.Contains(svc.Ops(), vfs.OpKeyless) {
			t.Errorf("%s was reported as a session with no key", tc.name)
		}
		if n := faults.Disarm(); len(n) != 0 {
			t.Errorf("%s made no SignIn", tc.name)
		}
		if r := c.echoes(t, nil); r.Status != statusSessionDeleted {
			t.Errorf("%s: a request on its session was answered %+v, want STATUS_USER_SESSION_DELETED", tc.name, r)
		}
		if held := d.Budgets.Connection.Reserved(); held != before {
			t.Errorf("%s: %d bytes are charged after it, want the connection's %d", tc.name, held, before)
		}
	}
	c.again()
	if r := c.signsIn(t, wrapped(bare())); r.Status != 0 || !c.Signed(r) {
		t.Errorf("a sign-in after them was answered %+v, want a signed success", r)
	}
}

// A connection that holds a signed-in session holds 64 more in setup, and refuses
// the 65th STATUS_INSUFFICIENT_RESOURCES. One that ends makes room for one. Every
// one goes with the connection. Catches no cap, one off by one or that counts the
// sessions set up, and a refused session's charge kept.
func TestAConnectionHolds64SignInsAtOnce(t *testing.T) {
	d, _ := withPassword(t)
	_, a := serve(t, d)
	c := on311(t, a)
	if r := c.signsIn(t, wrapped(bare())); r.Status != 0 {
		t.Fatalf("the sign-in was answered %+v, want a success", r)
	}
	first := func() reply {
		c.again()
		return c.step(t, bare())[0]
	}
	var last uint64
	for i := range 64 {
		r := first()
		if r.Status != statusMoreProcessing || r.Session <= last {
			t.Fatalf("first leg %d was answered %+v, want STATUS_MORE_PROCESSING_REQUIRED on a session of its own", i+1, r)
		}
		last = r.Session
	}
	held := d.Budgets.Connection.Reserved()
	for range 2 {
		if r := first(); r.Status != statusInsufficientResources || !bytes.Equal(r.Body, errorBody) {
			t.Fatalf("the 65th first leg was answered %+v, want STATUS_INSUFFICIENT_RESOURCES", r)
		}
	}
	if now := d.Budgets.Connection.Reserved(); now != held {
		t.Errorf("%d bytes are charged after the refusals, want %d as before them", now, held)
	}
	c.again()
	c.ID = last
	if r := c.chain(t, c.Setup([]byte("NTLMSSP\x00junk")))[0]; r.Status != statusLogonFailure {
		t.Fatalf("a leg that is no AUTHENTICATE was answered %+v, want STATUS_LOGON_FAILURE", r)
	}
	if r := first(); r.Status != statusMoreProcessing {
		t.Errorf("a first leg once one ended was answered %+v, want STATUS_MORE_PROCESSING_REQUIRED", r)
	}
}

// A first leg the connection-state budget has no room for is
// STATUS_INSUFFICIENT_RESOURCES, whether all of the budget is taken or the
// client's address holds its quarter, and the client signs in once there is some.
// Catches a full server that says it is broken or that the password is wrong, one
// that keeps a session it refused, and a session or a sign-in charged for no
// address.
func TestASignInWithNoRoomSaysSo(t *testing.T) {
	const session = 4 << 10 // what a session is charged
	d, _ := withPassword(t)
	_, a := serve(t, d) // on the address its client connects from
	c := on311(t, a)
	before, room := d.Budgets.Connection.Reserved(), d.Budgets.Connection
	for _, tc := range []struct {
		name string
		fill func() (resources.Reservation, error)
	}{
		{"with the budget full", func() (resources.Reservation, error) { return room.Reserve(connectionRoom - before) }},
		{"with its address's quarter full", func() (resources.Reservation, error) { return room.ReserveFor(a.Addr(), connectionRoom/4) }},
		{"with room for the session alone", func() (resources.Reservation, error) { return room.ReserveFor(a.Addr(), connectionRoom/4-session) }},
	} {
		rest, err := tc.fill()
		if err != nil {
			t.Fatal(err)
		}
		if r := c.step(t, wrapped(bare()))[0]; r.Status != statusInsufficientResources || !bytes.Equal(r.Body, errorBody) {
			t.Errorf("a first leg %s was answered %+v, want STATUS_INSUFFICIENT_RESOURCES with an ERROR's body", tc.name, r)
		}
		rest.Release()
		if held := room.Reserved(); held != before {
			t.Errorf("%d bytes are charged after a first leg %s, want the connection's %d", held, tc.name, before)
		}
		c.again()
	}
	if r := c.signsIn(t, wrapped(bare())); r.Status != 0 {
		t.Errorf("a sign-in once there is room was answered %+v, want a success", r)
	}
}

// A session is charged for the user and the groups its ticket names, beside its
// fixed cost, until it ends. One whose groups there is no room for is refused with
// STATUS_INSUFFICIENT_RESOURCES, and leaves nothing. Catches a session that costs
// the same whatever its user is in, and one that is set up, or keeps its charge,
// though its groups found no room.
func TestASessionIsChargedForItsUsersGroups(t *testing.T) {
	const (
		cifs    = "cifs/nas.test"
		carol   = "S-1-5-21-1-2-3-1105"
		groups  = 300
		sidLen  = 28      // a domain's SID with a RID (MS-DTYP 2.4.2), the least one takes
		session = 4 << 10 // the fixed cost
		needs   = session + (groups+1)*sidLen
	)
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	svc, realm := memory.WithRealm(t, "TEST.REALM", cifs)
	svc.AddDomainUser(t, "carol", "carol@TEST.REALM", carol)
	d.VFS = svc
	_, a := serve(t, d)
	c := on311(t, a)
	before, room := d.Budgets.Connection.Reserved(), d.Budgets.Connection
	signsIn := func() reply {
		t.Helper()
		k, err := gsstest.Kerberos(realm.APReq(memory.Ticket{Client: "carol", Service: cifs, End: time.Now().Add(time.Hour), UserSID: carol, Groups: groups}))
		if err != nil {
			t.Fatal(err)
		}
		return c.signsIn(t, gsstest.SPNEGO(gsstest.Offer{OID: gsstest.OIDKerberos, Mechanism: k}))
	}
	rest, err := room.ReserveFor(a.Addr(), connectionRoom/4-needs+1)
	if err != nil {
		t.Fatal(err)
	}
	if r := signsIn(); r.Status != statusInsufficientResources {
		t.Errorf("a sign-in whose groups there is no room for was answered %+v, want STATUS_INSUFFICIENT_RESOURCES", r)
	}
	rest.Release()
	c.again()
	if held := room.Reserved(); held != before {
		t.Errorf("%d bytes are charged after it, want the connection's %d", held, before)
	}
	if r := signsIn(); r.Status != 0 {
		t.Fatalf("a sign-in with room for them was answered %+v, want a success", r)
	}
	if held := room.Reserved() - before; held < needs {
		t.Errorf("a session of a user in %d groups is charged %d bytes, want %d at least", groups, held, needs)
	}
}

// A session in setup serves none of what a client chains to its first leg or asks
// on its own, whether or not that needs a session: each is
// STATUS_USER_SESSION_DELETED, and the sign-in goes on as if none had come.
// Catches a chain that reaches a share before the user is known, and one that ends
// or restarts the sign-in it follows.
func TestASessionInSetupServesNothing(t *testing.T) {
	d, _ := withPassword(t)
	_, a := serve(t, d)
	for _, cmd := range []uint16{cmdTreeConnect, cmdEcho} {
		c, init := on311(t, a), bare()
		rs := c.step(t, init, c.related(cmd))
		if rs[0].Status != statusMoreProcessing || rs[1].Status != statusSessionDeleted || rs[1].Session != c.ID {
			t.Fatalf("a first leg and command %#x behind it were answered %+v, want STATUS_MORE_PROCESSING_REQUIRED, and STATUS_USER_SESSION_DELETED on session %d", cmd, rs, c.ID)
		}
		if r := c.echoes(t, nil); r.Status != statusSessionDeleted {
			t.Errorf("an ECHO on a session in setup was answered %+v, want STATUS_USER_SESSION_DELETED", r)
		}
		if r := c.step(t, init)[0]; r.Status != 0 || !c.Signed(r) {
			t.Errorf("the leg after command %#x was answered %+v, want a signed success", cmd, r)
		}
	}
}

// A related request behind the leg that signs the client in runs on the new
// session, whose ID its header could not name, and its reply is signed as that
// session's. Catches one refused for a session made after its header was read.
func TestARelatedRequestRunsOnTheSessionBeforeIt(t *testing.T) {
	d, _ := withPassword(t)
	a, calls := calling(t, d)
	c, init := on311(t, a), bare()
	c.step(t, init)
	rs := c.step(t, init, c.related(cmdEcho))
	if rs[0].Status != 0 || rs[1].Status != 0 || rs[1].Session != c.ID {
		t.Fatalf("an ECHO behind the last leg was answered %+v, want two successes on session %d", rs, c.ID)
	}
	if !c.Signed(rs[0]) || !c.Signed(rs[1]) {
		t.Error("the last leg's reply or the ECHO's is not signed with the session's key")
	}
	if got := (<-calls).Session.ID; got != c.ID {
		t.Errorf("the ECHO ran on session %d, want %d", got, c.ID)
	}
}

// A node that builds its adapter again, as when its settings change, names no
// session as it named one before: both are of one node epoch. Catches IDs counted
// from 1 by each, with which the end of an old session ends a new one's opens.
func TestAnAdapterBuiltAgainNamesNoSessionTwice(t *testing.T) {
	d, _ := withPassword(t)
	var last uint64
	for range 2 {
		_, a := serve(t, d)
		c := on311(t, a)
		if r := c.signsIn(t, wrapped(bare())); r.Status != 0 || c.ID <= last {
			t.Fatalf("the sign-in was answered %+v, want a success on a session above %d", r, last)
		}
		last = c.ID
	}
}

// What a leg that no sign-in is waiting for is answered: a session the connection
// never set up, or one another connection is setting up, is
// STATUS_USER_SESSION_DELETED, and one that binds a session is refused with nothing
// done to it. Catches a sign-in another connection's client can finish.
func TestALegOfNoSignIn(t *testing.T) {
	d, _ := withPassword(t)
	_, a := serve(t, d)
	c, other := on311(t, a), on311(t, a)
	other.step(t, bare())
	for name, session := range map[string]uint64{"no session's": 1 << 62, "another connection's": other.ID} {
		c.again()
		c.ID = session
		if r := c.step(t, bare())[0]; r.Status != statusSessionDeleted {
			t.Errorf("a leg of %s was answered %+v, want STATUS_USER_SESSION_DELETED", name, r)
		}
	}
	c.again()
	if r := c.signsIn(t, wrapped(bare())); r.Status != 0 {
		t.Fatalf("the sign-in was answered %+v, want a success", r)
	}
	bind := c.Setup([]byte("a token"))
	bind.Body[2] = flagBinding
	if r := c.chain(t, bind)[0]; r.Status != statusNotSupported || !c.Signed(r) {
		t.Errorf("a bind was answered %+v, want STATUS_NOT_SUPPORTED, signed", r)
	}
	if r := c.echoes(t, c.Signer); r.Status != 0 {
		t.Errorf("a request on the session after it was answered %+v, want a success", r)
	}
}

// Every value of the two fields of a SESSION_SETUP the server reads or ignores is
// answered a status MS-SMB2 names: SecurityMode and every flag but BINDING change
// nothing. Catches a value that is the server's fault to its client.
func TestASessionSetupReadsEveryFlag(t *testing.T) {
	d, _ := withPassword(t)
	_, a := serve(t, d)
	c := on311(t, a)
	for v := range 256 {
		want := uint32(statusLogonFailure)
		if v&flagBinding != 0 {
			want = statusNotSupported
		}
		for _, at := range []int{2, 3} { // Flags, SecurityMode
			if at == 3 {
				want = statusLogonFailure
			}
			leg := c.Setup([]byte("no token"))
			leg.Body[at] = byte(v)
			if r := c.chain(t, leg)[0]; r.Status != want {
				t.Errorf("a SESSION_SETUP with byte %d at %#x was answered %+v, want %#x", at, v, r, want)
			}
		}
	}
}

// gauge is the value of the smb connections in state.
func gauge(t *testing.T, m *metrics.Registry, state string) float64 {
	t.Helper()
	mfs, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "dittofs_adapter_connections" {
			continue
		}
		for _, mt := range mf.GetMetric() {
			for _, lp := range mt.GetLabel() {
				if lp.GetName() == "state" && lp.GetValue() == state {
					return mt.GetGauge().GetValue()
				}
			}
		}
	}
	return 0
}

// A connection is past its handshake at its first session, one with no key
// included, and not at a first leg or a refusal. Catches a client that never signs
// in held as one that did, and an anonymous one closed at the handshake's deadline.
func TestAConnectionIsEstablishedByItsFirstSession(t *testing.T) {
	for name, init := range map[string]func() gsstest.Initiator{"a user's": bare, "a null one": asNobody} {
		t.Run(name, func(t *testing.T) {
			d, _ := withPassword(t)
			d.Metrics = metrics.New("v", "c")
			_, a := serve(t, d)
			c := on311(t, a)
			c.signsIn(t, wrapped(gsstest.NTLM("admin", "wrong", "")))
			if n := gauge(t, d.Metrics, "established"); n != 0 {
				t.Errorf("%v connections are established after a refused sign-in, want 0", n)
			}
			c.again()
			if r := c.signsIn(t, init()); r.Status != 0 {
				t.Fatalf("the sign-in was answered %+v, want a success", r)
			}
			if n := gauge(t, d.Metrics, "established"); n != 1 {
				t.Errorf("%v connections are established after its sign-in, want 1", n)
			}
		})
	}
}
