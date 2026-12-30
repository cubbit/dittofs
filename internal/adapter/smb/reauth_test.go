package smb_test

import (
	"bytes"
	"net/netip"
	"reflect"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
	"github.com/cubbit/dittofs/internal/adapter/gss/gsstest"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

const statusSessionExpired = 0xC000035C

// proves edits what c's session has proven: an input, for what no NTLM sign-in of the
// test's one user proves, such as an end.
func (c *client) proves(t *testing.T, sessions *protocol.Registry, edit func(*vfs.Evidence)) {
	t.Helper()
	was, _ := sessions.Find(c.ID)
	if was == nil {
		t.Fatalf("session %d is not set up", c.ID)
	}
	now, proof := *was, *was.Proof
	edit(&proof.Evidence)
	now.Proof = &proof
	if err := sessions.Renew(&now); err != nil {
		t.Fatalf("session %d: %v", c.ID, err)
	}
}

// until is an edit of proves: a proof that ends at end.
func until(end time.Time) func(*vfs.Evidence) {
	return func(e *vfs.Evidence) { e.Expires = end }
}

// A user signs in anew on its session, inside SPNEGO or bare. The reply is signed
// with the key the session has had since its setup, and its requests run from then
// on as the new proof says, and as before in all else. The service is told what the
// session had proven, and of no other client, record or end. Catches keys made anew,
// which the client does not have, an identity kept from the setup, one that loses the
// client or the session's name, keys kept that nothing needs, and a second Connect for
// a session it has listed.
func TestAUserSignsInAnew(t *testing.T) {
	for name, init := range map[string]func() gsstest.Initiator{
		"in SPNEGO": func() gsstest.Initiator { return wrapped(bare()) },
		"bare":      bare,
	} {
		t.Run(name, func(t *testing.T) {
			d, svc := withPassword(t)
			a, calls, sessions := callingOn(t, d)
			c := adminOn(t, a)
			if first := svc.Calls()[0]; first.Op != vfs.OpSignIn || first.SignIn.Context != nil {
				t.Errorf("the setup's first call was %+v, want a SignIn that names nothing proven before", first)
			}
			c.proves(t, sessions, until(time.Now().Add(time.Hour)))
			if r := c.echoes(t, c.Signer); r.Status != 0 {
				t.Fatalf("a request before it was answered %+v, want a success", r)
			}
			want := <-calls
			had := want.Identity.Evidence
			svc.Reset()
			session := c.ID
			r := c.signsIn(t, init())
			if r.Status != 0 || sessionFlags(r) != 0 || r.Session != session || !c.Signed(r) {
				t.Fatalf("the sign-in anew was answered %+v, want a signed success with no flag on session %d", r, session)
			}
			got := svc.Calls()
			if len(got) != 1 || got[0].Op != vfs.OpSignIn || got[0].SignIn.Context == nil || !reflect.DeepEqual(*got[0].SignIn.Context, had) {
				t.Errorf("the service was called %+v, want one SignIn that names what the session had proven, %+v", got, had)
			}
			if r := c.echoes(t, c.Signer); r.Status != 0 || !c.Signed(r) {
				t.Fatalf("a request after it was answered %+v, want a signed success", r)
			}
			want.Identity.Evidence.Expires = time.Time{}
			if got := <-calls; !reflect.DeepEqual(got, want) {
				t.Errorf("the request after it is %+v, want %+v", got, want)
			}
			if s, _ := sessions.Find(session); !reflect.DeepEqual(s.Proof.Keys, vfs.Keys{}) {
				t.Error("the session keeps the keys of its sign-in anew")
			}
		})
	}
}

// A guest and an anonymous client may sign in anew as what they are: the reply is
// flagged as the first one was, and the sign-in is reported once, as that kind.
// Catches one refused for a proof it cannot have, and one left unrecorded.
func TestASessionWithNoKeySignsInAnew(t *testing.T) {
	from := netip.MustParseAddr("127.0.0.1")
	for name, tc := range map[string]struct {
		init   func() gsstest.Initiator
		flags  uint16
		report vfs.KeylessSetup
	}{
		"a guest":   {asGuest, flagIsGuest, vfs.KeylessSetup{Outcome: vfs.KeylessGuest, Name: "Guest", Client: from}},
		"anonymous": {asNobody, flagIsNull, vfs.KeylessSetup{Outcome: vfs.KeylessAnonymous, Client: from}},
	} {
		t.Run(name, func(t *testing.T) {
			d, svc := withPassword(t)
			_, a := serve(t, d)
			c := on311(t, a)
			for range 2 {
				svc.Reset()
				if r := c.signsIn(t, tc.init()); r.Status != 0 || sessionFlags(r) != tc.flags || r.Flags&flagSigned != 0 {
					t.Fatalf("the sign-in was answered %+v, want an unsigned success flagged %#x", r, tc.flags)
				}
			}
			if got := svc.Calls(); len(got) != 1 || got[0].Op != vfs.OpKeyless || *got[0].Keyless != tc.report {
				t.Errorf("the second sign-in called the service %+v, want one report %+v", got, tc.report)
			}
			if r := c.echoes(t, nil); r.Status != 0 {
				t.Errorf("a request after it was answered %+v, want a success", r)
			}
		})
	}
}

// A sign-in anew that fails, or that proves another user or another kind of session,
// ends the session as a LOGOFF does, whoever's it was, in a reply the session signs:
// its files are closed and its record gone by the answer. One that failed after no
// SignIn, or after one that accepted its user, is recorded as refused. Catches a
// session that outlives a password that was changed, one that
// passes to another user with its files, a client recorded for a session that has
// none, and a refusal nobody can see.
func TestAFailedSignInAnewEndsTheSession(t *testing.T) {
	wrong := func() gsstest.Initiator { return wrapped(gsstest.NTLM("admin", "wrong", "")) }
	for _, tc := range []struct {
		name    string
		was     func() gsstest.Initiator
		edit    func(*vfs.Evidence) // of what the session has proven; nil: none
		fault   error               // SignIn's; nil: none
		init    func() gsstest.Initiator
		status  uint32
		refused bool // recorded as a refusal
	}{
		{name: "a wrong password", was: bare, init: wrong, status: statusLogonFailure},
		{name: "a service that cannot judge", was: bare, fault: vfs.ErrUnavailable, init: bare, status: statusLogonFailure},
		{name: "a service that asks for time", was: bare, fault: &vfs.Delay{Cause: vfs.DelayResources}, init: bare, status: statusLogonFailure},
		{name: "a response with no user name", was: bare, init: func() gsstest.Initiator { return gsstest.NTLM("", password, "") }, status: statusLogonFailure, refused: true},
		{name: "another user", was: bare, edit: func(e *vfs.Evidence) { e.Principal.ID[0] ^= 1 }, init: bare, status: statusAccessDenied, refused: true},
		{name: "a guest on a user's session", was: bare, init: asGuest, status: statusAccessDenied, refused: true},
		{name: "nobody on a user's session", was: bare, init: asNobody, status: statusAccessDenied, refused: true},
		{name: "a user on a guest's session", was: asGuest, init: bare, status: statusAccessDenied, refused: true},
		{name: "nobody on a guest's session", was: asGuest, init: asNobody, status: statusAccessDenied, refused: true},
		{name: "a user on an anonymous session", was: asNobody, init: bare, status: statusAccessDenied, refused: true},
		{name: "a guest on an anonymous session", was: asNobody, init: asGuest, status: statusAccessDenied, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, svc := withPassword(t)
			faults := vfstest.Faults(svc)
			d.VFS = faults
			a, _, sessions := callingOn(t, d)
			c := on311(t, a)
			empty := d.Budgets.Connection.Reserved()
			if r := c.signsIn(t, tc.was()); r.Status != 0 {
				t.Fatalf("the sign-in was answered %+v, want a success", r)
			}
			if tc.edit != nil {
				c.proves(t, sessions, tc.edit)
			}
			if tc.fault != nil {
				faults.Fail(vfs.OpSignIn, tc.fault)
			}
			session, _ := sessions.Find(c.ID)
			svc.Reset()
			r := c.signsIn(t, tc.init())
			if r.Status != tc.status || !bytes.Equal(r.Body, errorBody) {
				t.Errorf("the sign-in anew was answered %+v, want %#x with an ERROR's body", r, tc.status)
			}
			if c.Signer != nil && !c.Signed(r) {
				t.Errorf("the refusal is not signed with the session's key: % x", r.Raw)
			}
			var ended []vfstest.Mutation
			want := vfs.KeylessSetup{Outcome: vfs.KeylessInvalid, Client: netip.MustParseAddr("127.0.0.1"), Proof: vfs.ProofSecret}
			for _, m := range svc.Calls() {
				switch m.Op {
				case vfs.OpDisconnect:
					ended = append(ended, m)
				case vfs.OpKeyless:
					if !tc.refused || *m.Keyless != want {
						t.Errorf("the service was told %+v, want %+v: %v", *m.Keyless, want, tc.refused)
					}
					tc.refused = false
				case vfs.OpSignIn: // which accepted the user, where a record follows it
					want = adminRefused(svc)
				default:
					t.Errorf("the service was called %v", m.Op)
				}
			}
			if tc.refused {
				t.Error("the refusal is not recorded")
			}
			if session.Kind == protocol.SessionNull {
				if len(ended) != 0 {
					t.Errorf("the service was told of the ends %+v, want none for a session it has no client for", ended)
				}
			} else if len(ended) != 1 || ended[0].Session.ID != c.ID || !ended[0].End.Logoff || !ended[0].End.Last {
				t.Errorf("by the answer the service was told of the ends %+v, want session %d's as a LOGOFF, its client's last", ended, c.ID)
			}
			if r := c.echoes(t, c.Signer); r.Status != statusSessionDeleted {
				t.Errorf("a request after it was answered %+v, want STATUS_USER_SESSION_DELETED", r)
			}
			if _, ok := recordOf(t, svc, machineOf(t)); ok {
				t.Error("the machine's record is there with no session")
			}
			if held := d.Budgets.Connection.Reserved(); held != empty {
				t.Errorf("%d bytes are charged after it, want the connection's %d", held, empty)
			}
		})
	}
}

// A sign-in anew of which nothing was judged leaves the session as it was: a leg the
// session's client did not sign, and one the server has no room to hold for the
// next. Catches a session anyone on its connection can end, and a busy server that
// closes the files of every client whose proof runs out meanwhile.
func TestASignInAnewThatNeverBegan(t *testing.T) {
	d, svc := withPassword(t)
	_, a := serve(t, d)
	c := adminOn(t, a)
	by := c.Signer
	svc.Reset()
	c.Signer = nil
	if r := c.signsIn(t, wrapped(bare())); r.Status != statusAccessDenied {
		t.Errorf("an unsigned leg was answered %+v, want STATUS_ACCESS_DENIED", r)
	}
	c.Signer = by
	if r := c.echoes(t, by); r.Status != 0 {
		t.Errorf("a request after an unsigned leg was answered %+v, want a success", r)
	}
	rest, err := d.Budgets.Connection.Reserve(connectionRoom - d.Budgets.Connection.Reserved())
	if err != nil {
		t.Fatal(err)
	}
	if r := c.signsIn(t, wrapped(bare())); r.Status != statusInsufficientResources || !c.Signed(r) {
		t.Errorf("a leg with no room for it was answered %+v, want STATUS_INSUFFICIENT_RESOURCES, signed", r)
	}
	rest.Release()
	if r := c.echoes(t, by); r.Status != 0 {
		t.Errorf("a request after a leg with no room was answered %+v, want a success", r)
	}
	if ops := svc.Ops(); len(ops) != 0 {
		t.Errorf("the service was called %v, want nothing", ops)
	}
	if r := c.signsIn(t, wrapped(bare())); r.Status != 0 {
		t.Errorf("a sign-in anew after them was answered %+v, want a success", r)
	}
}

// Once its proof has run out a session serves a sign-in anew, which renews it, and a
// LOGOFF, and refuses anything else STATUS_NETWORK_SESSION_EXPIRED, signed. What a
// client chains to a leg runs as who the session is by then: as before behind the
// first, and as the new proof says behind the last. Catches a session that serves on
// under a ticket that ended, one its client can neither renew nor leave, and a chain
// judged by the proof that the leg before it replaced.
func TestAnExpiredSession(t *testing.T) {
	now := time.Now()
	for name, tc := range map[string]struct {
		end       time.Time
		meanwhile uint32
	}{
		"valid":   {now.Add(time.Hour), 0},
		"expired": {now.Add(-time.Second), statusSessionExpired},
	} {
		t.Run(name, func(t *testing.T) {
			d, _ := withPassword(t)
			a, calls, sessions := callingOn(t, d)
			c, leaving := adminOn(t, a), adminOn(t, a)
			c.proves(t, sessions, until(tc.end))
			leaving.proves(t, sessions, until(tc.end))
			if r := c.echoes(t, c.Signer); r.Status != tc.meanwhile || !c.Signed(r) {
				t.Errorf("a request was answered %+v, want %#x, signed", r, tc.meanwhile)
			}
			if r := leaving.sends(t, cmdLogoff, leaving.Signer); r.Status != 0 {
				t.Errorf("a LOGOFF was answered %+v, want a success", r)
			}

			init := bare()
			if rs := c.step(t, init, c.related(cmdEcho)); rs[0].Status != statusMoreProcessing || !c.Signed(rs[0]) || rs[1].Status != tc.meanwhile {
				t.Fatalf("a first leg and an ECHO behind it were answered %+v, want STATUS_MORE_PROCESSING_REQUIRED, signed, and %#x", rs, tc.meanwhile)
			}
			for len(calls) > 0 {
				if got := <-calls; !got.Identity.Evidence.Expires.Equal(tc.end) {
					t.Errorf("a request before the last leg ran as %+v, want what the session had proven", got.Identity)
				}
			}
			if rs := c.step(t, init, c.related(cmdEcho)); rs[0].Status != 0 || !c.Signed(rs[0]) || rs[1].Status != 0 {
				t.Fatalf("the last leg and an ECHO behind it were answered %+v, want two successes, signed", rs)
			}
			if got := <-calls; !got.Identity.Evidence.Expires.IsZero() {
				t.Errorf("the request behind the last leg ran as %+v, want what that leg proved", got.Identity)
			}
			if r := c.echoes(t, c.Signer); r.Status != 0 {
				t.Errorf("a request after it was answered %+v, want a success", r)
			}
		})
	}
}

// Requests sent around the legs of a sign-in anew, with no wait for any reply, each
// run under the old proof or the new one, whole, and those sent after its answer
// under the new one. Catches a session that changes under the requests it serves.
func TestRequestsBesideASignInAnew(t *testing.T) {
	const beside = 8
	d, _ := withPassword(t)
	a, calls, sessions := callingOn(t, d)
	c := adminOn(t, a)
	c.proves(t, sessions, func(e *vfs.Evidence) { e.Name, e.Expires = "before", time.Now().Add(time.Hour) })
	init := bare()
	tok, _, err := init.Step(t.Context(), nil)
	for range 2 {
		if err != nil {
			t.Fatal(err)
		}
		var msgs [][]byte
		echoes := func() {
			for range beside {
				msgs = append(msgs, c.Encode(c.Request(cmdEcho, empty...)))
			}
		}
		echoes()
		leg := c.Setup(tok)
		msgs = append(msgs, c.Encode(leg))
		echoes()
		send(t, c.Client, msgs...)
		var out []byte
		for n := 0; n < len(msgs); {
			for _, r := range recv(t, c.Client) {
				n++
				switch {
				case r.ID == leg.ID && (r.Status == 0 || r.Status == statusMoreProcessing):
					if out, err = smbclient.TokenOf(r); err != nil {
						t.Fatal(err)
					}
				case r.Status != 0:
					t.Errorf("message %d was answered %+v, want a success", r.ID, r)
				}
			}
		}
		for range 2 * beside {
			e := (<-calls).Identity.Evidence
			if (e.Name == "before") == e.Expires.IsZero() {
				t.Errorf("a request ran as %+v, half of one proof and half of another", e)
			}
		}
		tok, _, err = init.Step(t.Context(), out)
	}
	if r := c.echoes(t, c.Signer); r.Status != 0 {
		t.Fatalf("a request after it was answered %+v, want a success", r)
	}
	if e := (<-calls).Identity.Evidence; !e.Expires.IsZero() {
		t.Errorf("a request after the answer ran as %+v, want what the sign-in anew proved", e)
	}
}

// A sign-in anew ends the previous session it names, as a setup does, but never the
// one it renews. Catches a client that names its own session cut off by the answer to
// its own success.
func TestASignInAnewNamesAPreviousSession(t *testing.T) {
	d, _ := withPassword(t)
	_, a := serve(t, d)
	c, other := adminOn(t, a), adminOn(t, a)
	for _, previous := range []uint64{c.ID, other.ID} {
		c.Previous = previous
		if r := c.signsIn(t, wrapped(bare())); r.Status != 0 {
			t.Fatalf("a sign-in anew on session %d after %d was answered %+v, want a success", c.ID, previous, r)
		}
		if r := c.echoes(t, c.Signer); r.Status != 0 {
			t.Errorf("a request after it was answered %+v, want a success", r)
		}
	}
	if r := other.echoes(t, other.Signer); r.Status != statusSessionDeleted {
		t.Errorf("a request on the previous session was answered %+v, want STATUS_USER_SESSION_DELETED", r)
	}
}
