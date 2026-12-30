package protocol

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"net/netip"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/gss/gsstest"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

var update = flag.Bool("update", false, "rewrite testdata/identity.golden from the router")

// anonymous is a null sign-in: the client, and what makes the server's side, which
// asks nothing of the service.
func anonymous() (*gsstest.NTLMInitiator, func() gss.Mechanism) {
	init := gsstest.NTLM("", "", "")
	init.Edit = func(a *gsstest.NTLMAuthenticate) { a.LM, a.NT, a.SessionKey, a.MIC = nil, nil, nil, nil }
	return init, func() gss.Mechanism { return gss.NTLM(vfstest.Null{}, vfs.SignInStep{}, rand.Reader) }
}

// begun is a sign-in whose first leg ran on c, and the client's next token.
func begun(t *testing.T, c *ConnSessions) (*Session, []byte) {
	t.Helper()
	init, newMech := anonymous()
	tok, _, err := init.Step(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	s, out, done, err := c.SignIn(t.Context(), 0, newMech, tok)
	if err != nil || done != nil || s == nil || len(out) == 0 {
		t.Fatalf("a first leg = session %+v, token % x, done %+v, %v; want a session and a token alone", s, out, done, err)
	}
	if tok, _, err = init.Step(t.Context(), out); err != nil {
		t.Fatal(err)
	}
	return s, tok
}

// A session in setup waits 60 s for its next leg, from the last one: a leg just
// before that ends the sign-in, and just after it the session is gone with all it
// was charged, so a leg finds none and another sign-in may start. A session that
// was set up in time stays. Catches a wait of another length, a slot and a charge
// kept by a client that left, one that only a later leg takes back, and a session
// ended by the wait of a sign-in it has finished.
func TestASessionInSetupWaitsAMinute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		room := resources.NewBudget("connection", 1<<20)
		var ended endings
		r := NewRegistry(new(atomic.Uint64), func() uint64 { return 0 }, room, ended.end)
		c := r.Connect(netip.Addr{})
		in, tok := begun(t, c)
		time.Sleep(time.Minute - time.Nanosecond)
		if s, _, done, err := c.SignIn(t.Context(), in.ID, nil, tok); err != nil || done == nil || s != in {
			t.Fatalf("a leg just before 60 s = session %+v, done %+v, %v; want the sign-in over", s, done, err)
		}
		in.Kind = SessionNull
		if !c.SetUp(Held{Session: in}) {
			t.Fatal("the session is not set up")
		}
		one := room.Reserved()

		var left []*Session
		var last []byte
		for range maxSetups {
			var s *Session
			s, last = begun(t, c)
			left = append(left, s)
		}
		_, newMech := anonymous()
		if s, _, _, err := c.SignIn(t.Context(), 0, newMech, nil); !errors.Is(err, gss.ErrTooManyExchanges) || s != nil {
			t.Fatalf("a first leg past 64 = session %+v, %v; want ErrTooManyExchanges", s, err)
		}
		time.Sleep(time.Minute - time.Nanosecond)
		synctest.Wait()
		if c.Held(left[0].ID) == nil {
			t.Fatal("a session in setup is gone before 60 s")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		for _, s := range left {
			if _, ok := r.Find(s.ID); ok || c.Held(s.ID) != nil {
				t.Fatalf("session %d is still in setup after 60 s", s.ID)
			}
		}
		if got := room.Reserved(); got != one {
			t.Errorf("%d bytes are charged after 60 s, want %d for the session set up", got, one)
		}
		if _, _, _, err := c.SignIn(t.Context(), left[len(left)-1].ID, nil, last); !errors.Is(err, core.ErrNoSession) {
			t.Errorf("a leg after 60 s = %v, want ErrNoSession", err)
		}
		if c.Held(in.ID) == nil {
			t.Error("the session set up is gone with them")
		}

		begun(t, c)
		ended.are(t, "before the close")
		c.Close(t.Context())
		ended.are(t, "after it", ending{in.ID, false})
		if got := room.Reserved(); got != 0 {
			t.Errorf("%d bytes are charged once the connection closed, want 0", got)
		}
		if _, _, _, err := c.SignIn(t.Context(), 0, newMech, nil); !errors.Is(err, core.ErrNoSession) {
			t.Errorf("a first leg on a closed connection = %v, want ErrNoSession", err)
		}
	})
}

// A sign-in anew that its client leaves off is given up 60 s after its last leg, and
// its session serves on as it was. The leg that comes then has no sign-in to go on
// with and fails. It takes no room from the 64 sessions in setup, and what it holds is
// given back at once with its session, wherever that ends. Catches a session cut off
// from a client that is slow to renew it, one the client cannot renew while others
// sign in, and an exchange kept for a session that is gone.
func TestASignInAnewThatIsLeftOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		room := resources.NewBudget("connection", 1<<20)
		var ended endings
		r := NewRegistry(new(atomic.Uint64), func() uint64 { return 0 }, room, ended.end)
		c := r.Connect(netip.Addr{})
		s, tok := begun(t, c)
		if _, _, _, err := c.SignIn(t.Context(), s.ID, nil, tok); err != nil {
			t.Fatal(err)
		}
		s.Kind = SessionNull
		if !c.SetUp(Held{Session: s}) {
			t.Fatal("the session is not set up")
		}
		one := room.Reserved()
		for range maxSetups {
			begun(t, c)
		}
		// first is the client's token after a first leg on s.
		first := func() []byte {
			t.Helper()
			init, newMech := anonymous()
			tok, _, err := init.Step(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			out, done, err := c.SignInAnew(t.Context(), s.ID, newMech, tok)
			if err != nil || done != nil {
				t.Fatalf("a first leg = done %+v, %v; want another leg", done, err)
			}
			if tok, _, err = init.Step(t.Context(), out); err != nil {
				t.Fatal(err)
			}
			return tok
		}
		_, newMech := anonymous()
		late := first()
		time.Sleep(time.Minute - time.Nanosecond)
		if _, done, err := c.SignInAnew(t.Context(), s.ID, newMech, late); err != nil || done == nil {
			t.Fatalf("a leg just before 60 s = done %+v, %v; want the sign-in over", done, err)
		}
		late = first()
		time.Sleep(time.Minute)
		synctest.Wait()
		if h := c.Held(s.ID); h == nil || h.Session != s {
			t.Fatalf("the session is held as %+v once its sign-in anew was left off, want as it was", h)
		}
		if got := room.Reserved(); got != one {
			t.Errorf("%d bytes are charged after 60 s, want the session's %d", got, one)
		}
		if _, done, err := c.SignInAnew(t.Context(), s.ID, newMech, late); !errors.Is(err, vfs.ErrLogonFailure) {
			t.Errorf("a leg after 60 s = done %+v, %v; want ErrLogonFailure", done, err)
		}
		first()
		if err := r.End(t.Context(), s.ID, false); err != nil {
			t.Error(err)
		}
		if got := room.Reserved(); got != 0 {
			t.Errorf("%d bytes are charged once the session ended, want 0", got)
		}
		ended.are(t, "by then", ending{s.ID, false})
		c.Close(t.Context())
	})
}

// A sign-in that proves a user and agrees no key with the client fails, and leaves
// no session: the null service answers every SignIn that way. Catches a session
// whose keys derive from nothing, which anyone can sign for.
func TestASignInWithNoKeyFails(t *testing.T) {
	room := resources.NewBudget("connection", 1<<20)
	c := NewRegistry(new(atomic.Uint64), func() uint64 { return 0 }, room, func(context.Context, *Session, bool) {}).Connect(netip.Addr{})
	init := gsstest.NTLM("admin", "secret", "")
	newMech := func() gss.Mechanism { return gss.NTLM(vfstest.Null{}, vfs.SignInStep{}, rand.Reader) }
	tok, _, err := init.Step(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	s, out, _, err := c.SignIn(t.Context(), 0, newMech, tok)
	if err != nil {
		t.Fatal(err)
	}
	if tok, _, err = init.Step(t.Context(), out); err != nil {
		t.Fatal(err)
	}
	if _, _, done, err := c.SignIn(t.Context(), s.ID, nil, tok); err == nil || done != nil {
		t.Errorf("the last leg = done %+v, %v; want it refused", done, err)
	}
	if c.Held(s.ID) != nil || room.Reserved() != 0 {
		t.Errorf("the session is held as %+v, with %d bytes charged; want neither", c.Held(s.ID), room.Reserved())
	}
}

// panics is a mechanism whose leg after the first legs panics.
type panics struct {
	gss.Mechanism
	legs int
}

func (m *panics) Step(ctx context.Context, in []byte) ([]byte, bool, error) {
	if m.legs == 0 {
		panic("a leg")
	}
	m.legs--
	return m.Mechanism.Step(ctx, in)
}

// A leg whose mechanism panics ends its session, whichever leg it is. Catches a
// session ended only where the leg returns.
func TestASignInThatPanicsLeavesNoSession(t *testing.T) {
	for legs := range 2 {
		room := resources.NewBudget("connection", 1<<20)
		c := NewRegistry(new(atomic.Uint64), func() uint64 { return 0 }, room, func(context.Context, *Session, bool) {}).Connect(netip.Addr{})
		init, newMech := anonymous()
		tok, _, err := init.Step(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var id uint64
		for leg := range legs + 1 {
			func() {
				defer func() {
					if got := recover() != nil; got != (leg == legs) {
						t.Fatalf("leg %d panicked: %v, want leg %d alone to", leg, got, legs)
					}
				}()
				s, out, _, err := c.SignIn(t.Context(), id, func() gss.Mechanism { return &panics{newMech(), legs} }, tok)
				if err != nil {
					t.Fatal(err)
				}
				if id = s.ID; id == 0 {
					t.Fatal("a session of ID 0")
				}
				if tok, _, err = init.Step(t.Context(), out); err != nil {
					t.Fatal(err)
				}
			}()
		}
		if got := room.Reserved(); got != 0 || len(c.r.byID) != 0 {
			t.Errorf("after leg %d panicked there are %d sessions, with %d bytes charged; want none", legs, len(c.r.byID), got)
		}
	}
}

// A leg more than its sign-in takes is refused and changes nothing, before the
// session is set up and after: the handler looks at the session before it asks, so
// of two last legs sent at once, one comes here late. Catches one that begins
// another sign-in under the session's ID, and one that ends the session.
func TestALegTooManyChangesNothing(t *testing.T) {
	var ended endings
	r := endingWith(ended.end)
	c := r.Connect(netip.Addr{})
	s, tok := begun(t, c)
	if _, _, done, err := c.SignIn(t.Context(), s.ID, nil, tok); err != nil || done == nil {
		t.Fatalf("the last leg = done %+v, %v; want the sign-in over", done, err)
	}
	init, newMech := anonymous()
	first, _, err := init.Step(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	refused := func(when string) {
		t.Helper()
		if got, _, _, err := c.SignIn(t.Context(), s.ID, newMech, first); !errors.Is(err, core.ErrNoSession) || got != nil {
			t.Errorf("a leg %s = session %+v, %v; want ErrNoSession", when, got, err)
		}
	}
	refused("before the session is set up")
	if !c.SetUp(Held{Session: s}) {
		t.Fatal("the session is not set up after it")
	}
	refused("once it is set up")
	if got, _ := r.Find(s.ID); got != s {
		t.Errorf("the session is found as %+v after them, want it as it was", got)
	}
	ended.are(t, "after them")
}

// On 3.1.1 a SESSION_SETUP is served only where it opens its record, since the hash
// its keys derive from takes the record's first reply; the earlier dialects have no
// such hash. Catches one served further on, whose client signs with another key.
func TestASessionSetupOpensItsRecord(t *testing.T) {
	for dialect, want := range map[uint16]error{0x0311: core.ErrDecode, 0x0302: nil} {
		conn := talking(dialect)
		conn.preauth.Store(&Preauth{}) // as NEGOTIATE leaves one
		conn.Sessions = serving{noSessions()}.connect()
		conn.credits.grant(8)
		echo := asked(wire.CommandEcho, 0, 72, 0, 0, nil)
		rec := &resources.Buf{B: append(echo, asked(wire.CommandSessionSetup, 0, 0, 1, 0, nil)...)}
		h, err := headerStage{conn}.Decode(rec, len(echo))
		if err != nil {
			t.Fatal(err)
		}
		if h, err = (security{conn}).Unwrap(h, rec, nil); h == nil || !errors.Is(err, want) {
			t.Errorf("dialect %#x: a SESSION_SETUP behind an ECHO = header %v, %v; want %v, answered", dialect, h, err, want)
		}
	}
}

// An interim names the session its request runs under, as the final reply does: a
// related one's is that of the member before it, which its own header does not
// say. Catches a client told STATUS_PENDING on a session it does not have.
func TestAnInterimNamesItsSession(t *testing.T) {
	const keyless = 2
	e := newEnds()
	e.grants(8)
	create := asked(cmdCreate, 0, 72, 0, keyless, nil)
	rec := &resources.Buf{B: append(create, asked(cmdRead, related, 0, 1, ^uint64(0), nil)...)}
	var h core.Header
	for _, at := range []int{0, len(create)} {
		next, err := headerStage{e.Conn}.Decode(rec, at)
		if err != nil {
			t.Fatal(err)
		}
		if h, err = (security{e.Conn}).Unwrap(next, rec, h); err != nil {
			t.Fatal(err)
		}
	}
	if got := binary.LittleEndian.Uint64(interim(t, h, true)[40:]); got != keyless {
		t.Errorf("the interim of a related READ names session %#x, want %#x", got, keyless)
	}
}

// from is the client's address of the calls below.
var from = netip.MustParseAddr("192.0.2.9")

// calls is the Call the router makes of msg, a request of e's client, in an
// encrypted record if inside is set, and the reply to it, decrypted.
func (e ends) calls(t *testing.T, msg []byte, inside bool) (vfs.Call, []byte) {
	t.Helper()
	rec := &resources.Buf{B: bytes.Clone(msg)}
	if inside {
		rec.B = sealed(t, e.sealer, 1, msg)
	}
	h, err := e.takes(t, rec)
	if err != nil {
		t.Fatal(err)
	}
	_, q, err := (&router{table: newRouter().table, conn: &core.Conn{}, smb: e.Conn, client: from}).Route(h, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := &resources.Buf{B: make([]byte, 0, headerStage{e.Conn}.ReplyLen(h)+64)} // room for the body, as a row's bound gives it
	if err := (headerStage{e.Conn}).Encode(h, 0, out); err != nil {
		t.Fatal(err)
	}
	out.B = append(out.B, 4, 0, 0, 0)
	if err := (security{e.Conn}).Wrap(h, out); err != nil {
		t.Fatal(err)
	}
	if inside {
		return q.Call, unsealed(t, e.sealer, 1, out.B)
	}
	return q.Call, out.B
}

// The Call and the reply of a request, by who its session is and how it came, as
// testdata/identity.golden has them byte for byte (RFC 22 §16.1). Catches a proof,
// a protection, an address, a capability or a session's name that drifts, and a
// key that reaches an Identity. Rewrite the file with -update after changing one
// on purpose.
func TestIdentityGolden(t *testing.T) {
	const file = "testdata/identity.golden"
	evidence := vfs.Evidence{Name: "CORP\\alice", Expires: time.Unix(1<<31, 0).UTC()}
	var got strings.Builder
	got.WriteString("# A session, how its request came, the request, the Call it makes, and the reply, an encrypted one's decrypted.\n")
	for _, c := range []struct {
		name          string
		kind          SessionKind
		proof         *gss.Context
		sign, encrypt bool
	}{
		{name: "null, plain", kind: SessionNull, proof: &gss.Context{}},
		{name: "guest, plain", kind: SessionGuest, proof: &gss.Context{Guest: "guest"}},
		{name: "NTLM, signed", kind: SessionAuthenticated, proof: &gss.Context{Proof: vfs.ProofSecret, Evidence: evidence}, sign: true},
		{name: "NTLM, encrypted", kind: SessionAuthenticated, proof: &gss.Context{Proof: vfs.ProofSecret, Evidence: evidence}, encrypt: true},
		{name: "Kerberos, signed", kind: SessionAuthenticated, proof: &gss.Context{Proof: vfs.ProofTicket, Evidence: evidence}, sign: true},
		{name: "Kerberos, encrypted", kind: SessionAuthenticated, proof: &gss.Context{Proof: vfs.ProofTicket, Evidence: evidence}, encrypt: true},
	} {
		e := newEnds()
		id := uint64(2) // which has no key
		if c.sign || c.encrypt {
			id = 1
		}
		if e.ss.Renew(&Session{ID: id, Kind: c.kind, Proof: c.proof, Client: 6}) != nil {
			t.Fatal("the session is not set up")
		}
		msg := asked(wire.CommandEcho, 0, 0, 0, id, nil)
		if c.sign {
			e.signs(msg)
		}
		call, reply := e.calls(t, msg, c.encrypt)
		fmt.Fprintf(&got, "\n%s\n  request %x\n  call    %+v\n  reply   %x\n", c.name, msg, call, reply)
	}
	if *update {
		if err := os.WriteFile(file, []byte(got.String()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != string(want) {
		t.Errorf("the translations are\n%s\nwant %s's\n%s", got.String(), file, want)
	}
}

// Each request's Identity is its session's as that request starts: a session signed
// in anew between two changes the second's and leaves the first's as it was. Catches
// an Identity kept from the first request, and one that changes under a request.
func TestAnIdentityIsBuiltForEachRequest(t *testing.T) {
	e := newEnds()
	e.grants(8)
	was := *e.held(1).Session
	call := func(id uint64) vfs.Call {
		c, _ := e.calls(t, e.signs(asked(wire.CommandEcho, 0, 0, id, 1, nil)), false)
		return c
	}
	first := call(0)
	before := first
	now := was
	now.Proof = &gss.Context{Proof: vfs.ProofTicket, Evidence: vfs.Evidence{Name: "alice@CORP.EXAMPLE"}}
	if e.ss.Renew(&now) != nil {
		t.Fatal("the session is not set up")
	}
	second := call(1)
	want := first
	want.Identity.Proof, want.Identity.Evidence = vfs.ProofTicket, now.Proof.Evidence
	if !reflect.DeepEqual(second, want) || !reflect.DeepEqual(first, before) {
		t.Errorf("the Calls before and after a sign-in anew are %+v and %+v; want %+v and %+v", first, second, before, want)
	}
}

// Which commands a session in setup takes, and whether an ECHO's session is one the
// connection holds (MS-SMB2 3.3.5.2.9, 3.3.5.16, 3.3.5.17). Catches a request
// served to a client that has proved nothing, a client that cannot end or cancel
// what it started, and an ECHO that tells a session is there which is not.
func TestWhatRunsWithNoSessionSetUp(t *testing.T) {
	const inSetup, none = 3, 99
	for _, c := range []struct {
		name    string
		cmd     uint16
		flags   uint32
		session uint64
		refused bool
	}{
		{name: "LOGOFF in setup", cmd: wire.CommandLogoff, session: inSetup},
		{name: "CLOSE in setup", cmd: wire.CommandClose, session: inSetup},
		{name: "LOCK in setup", cmd: wire.CommandLock, session: inSetup},
		{name: "SESSION_SETUP in setup", cmd: wire.CommandSessionSetup, session: inSetup},
		{name: "CANCEL in setup", cmd: wire.CommandCancel, session: inSetup},
		{name: "a signed CANCEL in setup", cmd: wire.CommandCancel, flags: wire.FlagSigned, session: inSetup, refused: true},
		{name: "TREE_CONNECT in setup", cmd: wire.CommandTreeConnect, session: inSetup, refused: true},
		{name: "CREATE in setup", cmd: wire.CommandCreate, session: inSetup, refused: true},
		{name: "ECHO in setup", cmd: wire.CommandEcho, session: inSetup, refused: true},
		{name: "an ECHO of no session", cmd: wire.CommandEcho},
		{name: "a signed ECHO of no session", cmd: wire.CommandEcho, flags: wire.FlagSigned, refused: true},
		{name: "an ECHO of a session not held", cmd: wire.CommandEcho, session: none, refused: true},
		{name: "an ECHO of a session with no key", cmd: wire.CommandEcho, session: 2},
	} {
		conn := talking(0x0302)
		ss := serving{noSessions()}
		conn.Sessions = ss.connect()
		ss.setUp(conn.Sessions, Held{Signer: signers()["HMAC-SHA256"]})
		ss.setUp(conn.Sessions, Held{})
		if s := started(t, conn.Sessions); s.ID != inSetup {
			t.Fatalf("the session in setup is %d", s.ID)
		}
		rec := &resources.Buf{B: asked(c.cmd, c.flags, 0, 0, c.session, nil)}
		h, err := (security{conn}).Unwrap(decoded(t, conn, rec.B), rec, nil)
		if h == nil || errors.Is(err, core.ErrNoSession) != c.refused || (err != nil) != c.refused {
			t.Errorf("%s = header %v, %v; want it refused ErrNoSession: %v", c.name, h, err, c.refused)
		}
	}
}
