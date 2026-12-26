package gss_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"maps"
	"net/netip"
	"testing"
	"testing/iotest"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/gss/gsstest"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

const password = "a test user's Password"

// smbStep is the step an SMB adapter hands the mechanism.
var smbStep = vfs.SignInStep{Service: vfs.ServiceCIFS, Transport: vfs.TransportSMB, Client: netip.MustParseAddr("192.0.2.9")}

// challenged runs init's NEGOTIATE through m and answers its AUTHENTICATE. The
// NEGOTIATE's buffer is written over once m has answered, as a connection's is
// by its next request.
func challenged(t *testing.T, m gss.Mechanism, init *gsstest.NTLMInitiator) []byte {
	t.Helper()
	negotiate, _, err := init.Step(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	buf := bytes.Clone(negotiate)
	challenge, done, err := m.Step(t.Context(), buf)
	if err != nil || done || m.Context() != nil {
		t.Fatalf("the NEGOTIATE = done %v, %v, context %+v; want a CHALLENGE and no context yet", done, err, m.Context())
	}
	clear(buf)
	authenticate, _, err := init.Step(t.Context(), challenge)
	if err != nil {
		t.Fatalf("the client on the CHALLENGE %x: %v", challenge, err)
	}
	return authenticate
}

// A user of the in-memory service signs in by NTLM through a held exchange:
// the context names the user, its proof is a secret's and no ticket's, both
// sides hold one session key, and nothing stays charged. The client marks a
// MIC, so the service accepts it only if it was handed the three messages as
// they crossed the wire. Catches a message re-encoded or kept in a buffer its
// connection writes over, NTLM reported as a ticket, and a key of one side's.
func TestNTLMSignsIn(t *testing.T) {
	svc := memory.WithPassword(t, password)
	x, b := held(setupMax)
	m := gss.NTLM(svc, smbStep, rand.Reader)
	init := gsstest.NTLM("admin", password, "DITTOFS")
	marked := false
	init.Edit = func(a *gsstest.NTLMAuthenticate) { marked = a.MIC != nil }

	negotiate, _, err := init.Step(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	buf := bytes.Clone(negotiate)
	challenge, c, err := x.Step(t.Context(), handle, makes(m), buf)
	if err != nil || c != nil {
		t.Fatalf("the NEGOTIATE = context %+v, %v; want a CHALLENGE and no context yet", c, err)
	}
	clear(buf)
	if got, want := m.Size(), int64(len(negotiate)+len(challenge)); got != want || b.Reserved() < want {
		t.Errorf("the exchange keeps %d bytes and is charged %d while it waits, want its two messages' %d charged", got, b.Reserved(), want)
	}
	authenticate, _, err := init.Step(t.Context(), challenge)
	if err != nil {
		t.Fatalf("the client on the CHALLENGE %x: %v", challenge, err)
	}
	if !marked {
		t.Error("the client sent no MIC, want one: the CHALLENGE carries no time")
	}
	out, c, err := x.Step(t.Context(), handle, nil, authenticate)
	if err != nil || c == nil || out != nil {
		t.Fatalf("the AUTHENTICATE = token %x, context %+v, %v; want a context alone", out, c, err)
	}
	if got, want := c.Evidence.Principal, svc.Store.Admin.Principal; got != want {
		t.Errorf("the context's principal = %v, want the user's %v", got, want)
	}
	if got, want := c.Keys.Session, init.Context().Keys.Session; !bytes.Equal(got, want) {
		t.Errorf("the session key = %x, want the client's %x", got, want)
	}
	if id, err := gss.Identity(c, clientAddr); err != nil || id.Proof != vfs.ProofSecret {
		t.Errorf("Identity = proof %v, %v; want ProofSecret", id.Proof, err)
	}
	empty(t, "after the sign-in", b)
}

// A client's sign-in that is wrong in any way is the logon failure and leaves
// no context, and nor does a token after it. Catches an old response let
// through, a MIC that never reaches the check, a client with no user name let
// in, a wrong password told from an unknown user, and a failed exchange that
// goes on.
func TestNTLMRefusesASignIn(t *testing.T) {
	svc := memory.WithPassword(t, password)
	var told []string // what a wrong password and an unknown user are answered
	for n, tc := range []struct {
		name           string
		user, password string
		edit           func(*gsstest.NTLMAuthenticate)
		tells          bool
		invalid        bool
	}{
		{name: "a wrong password", user: "admin", password: password + "x", tells: true},
		{name: "an unknown user", user: "nobody", password: password, tells: true},
		{name: "an NTLMv1 response", user: "admin", password: password, edit: func(a *gsstest.NTLMAuthenticate) { a.NT = a.NT[:24] }},
		{name: "an LM response alone", user: "admin", password: password, edit: func(a *gsstest.NTLMAuthenticate) { a.LM, a.NT = a.NT[:24], nil }},
		{name: "a MIC with a bit changed", user: "admin", password: password, edit: func(a *gsstest.NTLMAuthenticate) { a.MIC[0] ^= 1 }},
		{name: "a MIC of zeros", user: "admin", password: password, edit: func(a *gsstest.NTLMAuthenticate) { clear(a.MIC) }},
		{name: "a MIC taken out", user: "admin", password: password, edit: func(a *gsstest.NTLMAuthenticate) { a.MIC = nil }},
		{name: "a response with no user name", user: "", password: password, invalid: true},
		{name: "neither a user name nor a response, as an anonymous client sends", user: "", password: password, edit: func(a *gsstest.NTLMAuthenticate) { a.LM, a.NT, a.MIC = []byte{0}, nil, nil }, invalid: true},
		{name: "a session key cut short", user: "admin", password: password, edit: func(a *gsstest.NTLMAuthenticate) { a.SessionKey = a.SessionKey[:8] }, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := smbStep
			step.Client = netip.AddrFrom4([4]byte{192, 0, 2, byte(n)}) // so no case's failures throttle another's
			m := gss.NTLM(svc, step, rand.Reader)
			init := gsstest.NTLM(tc.user, tc.password, "")
			init.Edit = tc.edit
			tok := challenged(t, m, init)
			out, done, err := m.Step(t.Context(), tok)
			if !errors.Is(err, vfs.ErrLogonFailure) || out != nil || done || m.Context() != nil {
				t.Errorf("the AUTHENTICATE = token %x, done %v, context %+v, %v; want the logon failure alone", out, done, m.Context(), err)
			}
			if got := errors.Is(err, vfs.ErrInvalid); got != tc.invalid {
				t.Errorf("%v is ErrInvalid: %v, want %v", err, got, tc.invalid)
			}
			if tc.tells && err != nil {
				told = append(told, err.Error())
			}
			if _, _, err := m.Step(t.Context(), tok); !errors.Is(err, vfs.ErrLogonFailure) || m.Context() != nil {
				t.Errorf("a token after the failure = context %+v, %v; want the logon failure", m.Context(), err)
			}
		})
	}
	if len(told) == 2 && told[0] != told[1] {
		t.Errorf("a wrong password is answered %q and an unknown user %q, want one answer", told[0], told[1])
	}
}

// A sign-in is counted against the address its step names: ten wrong passwords
// from one client refuse that client the right one, and no other. Catches an
// address left out of SignIn's step, under which one guesser locks a user out
// everywhere.
func TestNTLMCountsAFailureAgainstItsClient(t *testing.T) {
	svc := memory.WithPassword(t, password)
	signIn := func(last byte, password string) error {
		step := smbStep
		step.Client = netip.AddrFrom4([4]byte{198, 51, 100, last})
		m := gss.NTLM(svc, step, rand.Reader)
		_, _, err := m.Step(t.Context(), challenged(t, m, gsstest.NTLM("admin", password, "")))
		return err
	}
	for range 10 {
		if err := signIn(1, "wrong"); !errors.Is(err, vfs.ErrLogonFailure) {
			t.Fatalf("a wrong password = %v, want the logon failure", err)
		}
	}
	if err := signIn(1, password); !errors.Is(err, vfs.ErrLogonFailure) {
		t.Errorf("the right password from the client that failed ten times = %v, want the logon failure", err)
	}
	if err := signIn(2, password); err != nil {
		t.Errorf("the right password from another client = %v, want a sign-in", err)
	}
}

// A finished sign-in takes no more tokens: the AUTHENTICATE sent again is the
// logon failure, and the context it left stands. Catches a second sign-in run
// on a nonce already used.
func TestNTLMTakesNoTokenAfterTheLast(t *testing.T) {
	m := gss.NTLM(memory.WithPassword(t, password), smbStep, rand.Reader)
	tok := challenged(t, m, gsstest.NTLM("admin", password, ""))
	if _, done, err := m.Step(t.Context(), tok); err != nil || !done {
		t.Fatalf("the AUTHENTICATE = done %v, %v; want done", done, err)
	}
	if _, done, err := m.Step(t.Context(), tok); !errors.Is(err, vfs.ErrLogonFailure) || done || m.Context() == nil {
		t.Errorf("the AUTHENTICATE again = done %v, context %+v, %v; want the logon failure and the context kept", done, m.Context(), err)
	}
}

// A token longer than SESSION_SETUP can carry is refused as one that cannot be
// read, and the longest it can is not. Catches a bound never checked, or off by
// one.
func TestNTLMBoundsItsTokens(t *testing.T) {
	svc := memory.WithPassword(t, password)
	const longest = 1<<16 - 1
	padded := func(tok []byte, size int) []byte { return append(tok, make([]byte, size-len(tok))...) }
	negotiate, _, err := gsstest.NTLM("admin", password, "").Step(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := gss.NTLM(svc, smbStep, rand.Reader).Step(t.Context(), padded(negotiate, longest)); err != nil {
		t.Errorf("a NEGOTIATE of %d bytes = %v, want a CHALLENGE", longest, err)
	}
	if _, _, err := gss.NTLM(svc, smbStep, rand.Reader).Step(t.Context(), padded(negotiate, longest+1)); !errors.Is(err, vfs.ErrInvalid) {
		t.Errorf("a NEGOTIATE of %d bytes = %v, want ErrInvalid", longest+1, err)
	}
	m := gss.NTLM(svc, smbStep, rand.Reader)
	tok := challenged(t, m, gsstest.NTLM("admin", password, ""))
	if _, _, err := m.Step(t.Context(), padded(tok, longest+1)); !errors.Is(err, vfs.ErrInvalid) {
		t.Errorf("an AUTHENTICATE of %d bytes = %v, want ErrInvalid", longest+1, err)
	}
}

// Each exchange's CHALLENGE carries eight bytes of its source's own, and a
// source that fails or runs out yields no CHALLENGE. Catches a nonce used
// twice, and one of zeros sent when the source could not fill it.
func TestNTLMChallengesAreFresh(t *testing.T) {
	svc := memory.WithPassword(t, password)
	offer := func(src io.Reader) ([]byte, error) {
		negotiate, _, err := gsstest.NTLM("admin", password, "").Step(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		out, _, err := gss.NTLM(svc, smbStep, src).Step(t.Context(), negotiate)
		return out, err
	}
	src := bytes.NewReader([]byte("nonce #1nonce #2short"))
	for _, want := range []string{"nonce #1", "nonce #2"} {
		out, err := offer(src)
		if err != nil {
			t.Fatal(err)
		}
		if c, err := gsstest.ParseNTLMChallenge(out); err != nil || string(c.Nonce[:]) != want {
			t.Errorf("the CHALLENGE = %+v, %v; want the source's next bytes %q in it", c, err, want)
		}
	}
	for what, src := range map[string]io.Reader{"a source run short": src, "a failing source": iotest.ErrReader(errors.New("no entropy"))} {
		if out, err := offer(src); !errors.Is(err, vfs.ErrLogonFailure) || out != nil {
			t.Errorf("%s = token %x, %v; want the logon failure and no CHALLENGE", what, out, err)
		}
	}
}

// A CHALLENGE names the server as the service does, with the time it is sent.
// Catches names the mechanism makes up, and a time no client would take.
func TestNTLMChallengeNamesTheServer(t *testing.T) {
	svc := memory.WithPassword(t, password)
	names, err := svc.ServerNames(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	negotiate, _, err := gsstest.NTLM("admin", password, "").Step(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	out, _, err := gss.NTLM(svc, smbStep, bytes.NewReader(make([]byte, 8))).Step(t.Context(), negotiate)
	if err != nil {
		t.Fatal(err)
	}
	after := time.Now()
	c, err := gsstest.ParseNTLMChallenge(out)
	if err != nil {
		t.Fatal(err)
	}
	at := c.Time()
	if at.Before(before.Truncate(100)) || at.After(after) {
		t.Errorf("MsvAvTimestamp = %v, want between %v and %v", at, before, after)
	}
	if want := gss.EncodeChallenge(c.Flags, c.Nonce, names, at); !bytes.Equal(out, want) {
		t.Errorf("the CHALLENGE =\n%x, want the service's names %+v in it:\n%x", out, names, want)
	}
}

// The CHALLENGE's AV pairs and its target are the server's names, the target a
// domain when it is joined to one and a server when not. Catches a name under
// another's id, a DNS domain of no bytes sent for one the host has not, and a
// target type that sends a client to the wrong account.
func TestNTLMChallengeNames(t *testing.T) {
	const isDomain, isServer = 0x00010000, 0x00020000
	for _, tc := range []struct {
		name   string
		names  vfs.ServerNames
		target string
		kind   uint32
		pairs  map[uint16]string
	}{
		{"joined", vfs.ServerNames{Computer: "NAS", Domain: "CORP", DNSComputer: "nas01.lab.example", DNSDomain: "corp.example", Joined: true},
			"CORP", isDomain, map[uint16]string{1: "NAS", 2: "CORP", 3: "nas01.lab.example", 4: "corp.example"}},
		{"not joined", vfs.ServerNames{Computer: "NAS", Domain: "NAS", DNSComputer: "nas01.lab.example", DNSDomain: "lab.example"},
			"NAS", isServer, map[uint16]string{1: "NAS", 2: "NAS", 3: "nas01.lab.example", 4: "lab.example"}},
		{"a host with no domain", vfs.ServerNames{Computer: "NAS", Domain: "NAS", DNSComputer: "nas"},
			"NAS", isServer, map[uint16]string{1: "NAS", 2: "NAS", 3: "nas"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Date(2026, 1, 2, 3, 4, 5, 600, time.UTC)
			c, err := gsstest.ParseNTLMChallenge(gss.EncodeChallenge(0, [8]byte{}, tc.names, at))
			if err != nil {
				t.Fatal(err)
			}
			got := map[uint16]string{}
			for id := range c.Pairs {
				got[id] = c.Name(id)
			}
			delete(got, 7)
			if !maps.Equal(got, tc.pairs) {
				t.Errorf("the names = %v, want %v", got, tc.pairs)
			}
			if c.TargetName != tc.target || c.Flags&(isDomain|isServer) != tc.kind {
				t.Errorf("the target = %q, flags %#08x; want %q, a target type of %#08x", c.TargetName, c.Flags, tc.target, tc.kind)
			}
			if !c.Time().Equal(at) {
				t.Errorf("MsvAvTimestamp = %v, want %v", c.Time(), at)
			}
		})
	}
}

// The version is in a CHALLENGE that negotiates one, and zero in one that does
// not. Catches a zero version, which Windows refuses.
func TestNTLMChallengeVersion(t *testing.T) {
	const asksVersion = 0x02000000
	for flags, want := range map[uint32][8]byte{asksVersion: {6, 1, 0, 0, 0, 0, 0, 15}, 0: {}} {
		c, err := gsstest.ParseNTLMChallenge(gss.EncodeChallenge(flags, [8]byte{}, vfs.ServerNames{}, time.Unix(0, 0)))
		if err != nil {
			t.Fatal(err)
		}
		if c.Version != want || c.Flags&asksVersion != flags {
			t.Errorf("asked %#08x, the CHALLENGE's version = %x, flags %#08x; want %x", flags, c.Version, c.Flags, want)
		}
	}
}

// An outage in the service fails the exchange as a logon failure that keeps
// its cause: the names' on the NEGOTIATE, with no CHALLENGE sent, and the
// sign-in's on the AUTHENTICATE alone. Catches a made-up name, an outage
// turned into a session, and a NEGOTIATE handed to the sign-in.
func TestNTLMKeepsAnOutagesCause(t *testing.T) {
	faults := vfstest.Faults(memory.WithPassword(t, password))
	faults.Fail(vfs.OpServerNames, vfs.ErrUnavailable)
	negotiate, _, err := gsstest.NTLM("admin", password, "").Step(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	unavailable := func(what string, m gss.Mechanism, tok []byte) {
		t.Helper()
		out, done, err := m.Step(context.Background(), tok)
		if !errors.Is(err, vfs.ErrLogonFailure) || !errors.Is(err, vfs.ErrUnavailable) || out != nil || done || m.Context() != nil {
			t.Errorf("%s = token %x, done %v, context %+v, %v; want the logon failure over ErrUnavailable alone", what, out, done, m.Context(), err)
		}
	}
	unavailable("a NEGOTIATE with no names to give", gss.NTLM(faults, smbStep, rand.Reader), negotiate)
	faults.Fail(vfs.OpSignIn, vfs.ErrUnavailable)
	m := gss.NTLM(faults, smbStep, rand.Reader)
	unavailable("an AUTHENTICATE no one can check", m, challenged(t, m, gsstest.NTLM("admin", password, "")))
}
