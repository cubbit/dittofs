package gss_test

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/jcmturner/gokrb5/v8/iana/etypeID"
	"github.com/jcmturner/gokrb5/v8/types"

	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/gss/gsstest"
	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

const (
	realmName = "TEST.REALM"
	service   = "nfs/nas.test"
)

// now is the time the memory service's identity clock reads.
var now = time.Unix(0, 0)

// nfsStep is the step an NFS adapter hands the mechanism.
var nfsStep = vfs.SignInStep{Service: vfs.ServiceNFS, Transport: vfs.TransportNFS, Client: netip.MustParseAddr("192.0.2.9")}

// fixture is memory's service holding a test realm's keytab for service.
type fixture struct {
	svc     *memory.Service
	realm   *identitytest.Realm
	service string
	cusec   int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	realm := identitytest.NewRealm(realmName, service)
	return &fixture{svc: memory.WithKeytab(t, realm.Keytab()), realm: realm, service: service}
}

// initiator is gsstest's initiator of a fresh AP-REQ for f's service under o, its
// authenticator's microseconds new to the replay cache.
func (f *fixture) initiator(t *testing.T, o identitytest.TicketOpts) (*gsstest.KerberosInitiator, types.EncryptionKey) {
	t.Helper()
	f.cusec++
	o.Service, o.Now, o.Cusec = f.service, now, f.cusec
	if o.Session.KeyType == 0 {
		o.Session = identitytest.NewKey(etypeID.AES256_CTS_HMAC_SHA1_96)
	}
	init, err := gsstest.Kerberos(f.realm.Ticket(o), o.Session)
	if err != nil {
		t.Fatal(err)
	}
	return init, o.Session
}

// firstToken is the initiator's initial context token.
func firstToken(t *testing.T, init gss.Mechanism) []byte {
	t.Helper()
	tok, done, err := init.Step(context.Background(), nil)
	if err != nil || done {
		t.Fatalf("initiator's first Step = done %v, %v; want a token", done, err)
	}
	return tok
}

// An AP-REQ that leaves mutual-required clear, as rpc.gssd's does, completes
// in one Step with no token out and a context under the ticket's session key:
// RFC 4120 §3.2.4 returns an AP-REP only when mutual authentication is
// required, and an initiator that asked for none holds its context complete
// and refuses a reply token. Catches an AP-REP sent regardless.
func TestKerberosAnswersNoTokenWithoutMutual(t *testing.T) {
	f := newFixture(t)
	init, session := f.initiator(t, identitytest.TicketOpts{Client: "admin", End: now.Add(8 * time.Hour), NoMutual: true})
	mech := gss.Kerberos(f.svc, nfsStep)
	out, done, err := mech.Step(t.Context(), firstToken(t, init))
	if err != nil || !done {
		t.Fatalf("Step = done %v, %v; want done", done, err)
	}
	if len(out) != 0 {
		t.Errorf("the token out = %x, want none: the initiator asked for no mutual authentication", out)
	}
	c := mech.Context()
	if c == nil || !bytes.Equal(c.Keys.Session, session.KeyValue) || len(c.Keys.APRep) != 0 {
		t.Fatalf("Context = %+v, want the ticket's session key %x and no AP-REP", c, session.KeyValue)
	}
}

// An AP-REQ for nfs/ completes in one Step through memory's SignIn: done, an
// AP-REP the initiator accepts, and a Context naming the ticket's principal
// with SignIn's keys, the context key RFC 18 §3.1 names. Catches a context
// key chosen otherwise, an AP-REP the initiator refuses, and an Evidence or
// a Keys not SignIn's.
func TestKerberosCompletesInOneStep(t *testing.T) {
	f := newFixture(t)
	end := now.Add(8 * time.Hour)
	for _, tc := range []struct {
		name   string
		subkey types.EncryptionKey
	}{
		{name: "no subkey: the ticket's session key"},
		{name: "an aes128 authenticator subkey", subkey: identitytest.NewKey(etypeID.AES128_CTS_HMAC_SHA1_96)},
		{name: "an aes256 authenticator subkey", subkey: identitytest.NewKey(etypeID.AES256_CTS_HMAC_SHA1_96)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			init, session := f.initiator(t, identitytest.TicketOpts{Client: "admin", End: end, Subkey: tc.subkey})
			want := session.KeyValue
			if tc.subkey.KeyType != 0 {
				want = tc.subkey.KeyValue
			}
			mech := gss.Kerberos(f.svc, nfsStep)
			out, done, err := mech.Step(t.Context(), firstToken(t, init))
			if err != nil || !done {
				t.Fatalf("Step = done %v, %v; want done", done, err)
			}
			if _, idone, err := init.Step(t.Context(), out); err != nil || !idone {
				t.Fatalf("the initiator's check of the AP-REP = done %v, %v; want done", idone, err)
			}
			c := mech.Context()
			if c == nil {
				t.Fatal("Context once done = nil")
			}
			if c.Evidence.Principal != f.svc.Store.Admin.Principal || c.Evidence.Name != "admin@"+realmName {
				t.Errorf("Evidence = %v %q, want the administrator %v as admin@%s", c.Evidence.Principal, c.Evidence.Name, f.svc.Store.Admin.Principal, realmName)
			}
			if !c.Evidence.Expires.Equal(end) {
				t.Errorf("Evidence.Expires = %v, want the ticket's end %v", c.Evidence.Expires, end)
			}
			if !bytes.Equal(c.Keys.Session, want) {
				t.Errorf("Keys.Session = %x, want the context key %x", c.Keys.Session, want)
			}
			if ic := init.Context(); ic == nil || !bytes.Equal(ic.Keys.Session, c.Keys.Session) {
				t.Errorf("the initiator's context = %+v, want its context key equal to the acceptor's %x", ic, c.Keys.Session)
			}
			if len(c.Keys.APRep) == 0 || !bytes.HasSuffix(out, c.Keys.APRep) {
				t.Errorf("the token out does not end with SignIn's AP-REP %x:\n%x", c.Keys.APRep, out)
			}
			again, _ := f.initiator(t, identitytest.TicketOpts{Client: "admin"})

			_, _, err = mech.Step(t.Context(), firstToken(t, again))
			if !errors.Is(err, vfs.ErrLogonFailure) || errors.Is(err, vfs.ErrInvalid) ||
				mech.Context() != c {
				t.Errorf(
					"a second token once done = %v, context %p; want ErrLogonFailure, "+
						"not ErrInvalid, and the context %p kept",
					err,
					mech.Context(),
					c,
				)
			}
		})
	}
}

// Every error of the exchange, SignIn's and the mechanism's own, is the
// logon failure, with no Context and no token out, and keeps its cause:
// SignIn's sentinel, ErrInvalid for a token the framing refuses,
// ErrWrongMechanism for one naming another mechanism, and no other of the
// three. A token whose framing is refused never reaches SignIn. Catches a
// cause lost or invented, an error that leaves a context, and a framing left
// for SignIn to refuse.
func TestKerberosRefusals(t *testing.T) {
	f := newFixture(t)
	faults := vfstest.Faults(f.svc)
	token := func(t *testing.T, o identitytest.TicketOpts) []byte {
		init, _ := f.initiator(t, o)
		return firstToken(t, init)
	}
	admin := func(t *testing.T) []byte { return token(t, identitytest.TicketOpts{Client: "admin"}) }
	// altered is admin's token with b over its bytes from at. Its length
	// takes two bytes, so the OID starts at byte 4 and the token ID at 15.
	altered := func(at int, b ...byte) func(t *testing.T) []byte {
		return func(t *testing.T) []byte {
			tok := admin(t)
			if !bytes.Equal(tok[4:6], []byte{0x06, 0x09}) || tok[1] != 0x82 ||
				!bytes.Equal(tok[15:17], []byte{0x01, 0x00}) {
				t.Fatalf(
					"a token starting %x, want a 2-byte length, a 9-byte OID, token ID 0100",
					tok[:17],
				)
			}

			copy(tok[at:], b)

			return tok
		}
	}
	// literal is a token of these exact bytes.
	literal := func(b ...byte) func(t *testing.T) []byte {
		return func(*testing.T) []byte {
			return b
		}
	}
	for _, tc := range []struct {
		name    string
		signIn  error // SignIn's answer, through the fault wrapper; nil: memory's own
		framing bool  // refused by its framing, before SignIn
		cause   error // which of the three causes the error matches; nil: none
		tok     func(t *testing.T) []byte
	}{
		{name: "SignIn's ErrLogonFailure", signIn: vfs.ErrLogonFailure, tok: admin},
		{name: "SignIn's ErrInvalid", signIn: vfs.ErrInvalid, cause: vfs.ErrInvalid, tok: admin},
		{
			name:   "SignIn's ErrUnavailable",
			signIn: vfs.ErrUnavailable,
			cause:  vfs.ErrUnavailable,
			tok:    admin,
		},
		{name: "a principal with no record", tok: func(t *testing.T) []byte {
			return token(t, identitytest.TicketOpts{Client: "bob"})
		}},
		{name: "an RFC 8009 authenticator subkey", tok: func(t *testing.T) []byte {
			return token(t, identitytest.TicketOpts{Client: "admin", Subkey: identitytest.NewKey(etypeID.AES128_CTS_HMAC_SHA256_128)})
		}},
		// Microsoft's legacy Kerberos OID, 1.2.840.48018.1.2.2, as long as
		// Kerberos's, in its place.
		{
			name:    "another mechanism's OID",
			framing: true,
			cause:   gss.ErrWrongMechanism,
			tok:     altered(6, 0x2a, 0x86, 0x48, 0x82, 0xf7, 0x12, 0x01, 0x02, 0x02),
		},
		// SPNEGO's OID, 1.3.6.1.5.5.2, shorter than Kerberos's.
		{
			name:    "a shorter mechanism OID",
			framing: true,
			cause:   gss.ErrWrongMechanism,
			tok:     literal(0x60, 0x08, 0x06, 0x06, 0x2b, 0x06, 0x01, 0x05, 0x05, 0x02),
		},
		{
			name:    "no 0x60 tag",
			framing: true,
			cause:   vfs.ErrInvalid,
			tok:     altered(0, 0x30),
		},
		{
			name:    "an AP-REP's token ID",
			framing: true,
			cause:   vfs.ErrInvalid,
			tok:     altered(15, 0x02, 0x00),
		},
		{
			name:    "no OID where the mechanism's goes",
			framing: true,
			cause:   vfs.ErrInvalid,
			tok:     altered(4, 0x04),
		},
		{
			name:    "an OID that runs past the token",
			framing: true,
			cause:   vfs.ErrInvalid,
			tok:     literal(0x60, 0x03, 0x06, 0x09, 0x2a),
		},
		{
			name:    "no token ID",
			framing: true,
			cause:   vfs.ErrInvalid,
			tok: literal(
				0x60, 0x0b, 0x06, 0x09, 0x2a, 0x86, 0x48, 0x86, 0xf7, 0x12, 0x01, 0x02, 0x02,
			),
		},
		{
			name:    "a token whose framing runs past its bytes",
			framing: true,
			cause:   vfs.ErrInvalid,
			tok: func(t *testing.T) []byte {
				tok := admin(t)

				return tok[:len(tok)-1]
			},
		},
		{
			name:    "a byte after the token's length",
			framing: true,
			cause:   vfs.ErrInvalid,
			tok: func(t *testing.T) []byte {
				return append(admin(t), 0)
			},
		},
		{
			name:    "no token",
			framing: true,
			cause:   vfs.ErrInvalid,
			tok:     literal(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tok := tc.tok(t)
			armed := tc.signIn
			if tc.framing {
				armed = vfs.ErrUnavailable // fires only if the token reaches SignIn
			}
			if armed != nil {
				faults.Fail(vfs.OpSignIn, armed)
			}
			mech := gss.Kerberos(faults, nfsStep)
			out, done, err := mech.Step(t.Context(), tok)
			if !errors.Is(err, vfs.ErrLogonFailure) {
				t.Errorf("Step = %v, want ErrLogonFailure", err)
			}

			for _, c := range []error{vfs.ErrInvalid, vfs.ErrUnavailable, gss.ErrWrongMechanism} {
				if got, want := errors.Is(err, c), c == tc.cause; got != want {
					t.Errorf("errors.Is(%v, %v) = %v, want %v", err, c, got, want)
				}
			}
			if out != nil || done || mech.Context() != nil {
				t.Errorf("Step refused left token %x, done %v, context %+v; want none", out, done, mech.Context())
			}
			left := faults.Disarm()
			if tc.framing && len(left) != 1 {
				t.Errorf("a token refused by its framing reached SignIn")
			}
			if !tc.framing && len(left) != 0 {
				t.Errorf("SignIn's armed answer never fired: %v", left)
			}
		})
	}
}
