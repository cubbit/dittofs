package gss_test

import (
	"crypto/rand"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/gss/gsstest"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// noResponses takes both responses, the key and the MIC out of an
// AUTHENTICATE, as a client with no password to prove sends it.
func noResponses(a *gsstest.NTLMAuthenticate) { a.LM, a.NT, a.SessionKey, a.MIC = nil, nil, nil, nil }

// A null and a guest sign-in end in a context with no proof, no evidence and no
// key, and make no SignIn, so turning NTLM off changes neither; the guest's
// alone names its user. Every other AUTHENTICATE goes to SignIn, which refuses
// each of these, but a response with no user name, which is refused and
// recorded here. Catches a mistyped password turned guest, a guest given a null
// session's reach or the reverse, a refusal that is neither logged nor
// throttled, a name folded past ASCII, and a session recorded before it is one.
func TestNTLMTellsKeylessSignInsApart(t *testing.T) {
	svc := memory.WithPassword(t, password)
	const signIn, refused = "a SignIn", "the adapter's own refusal"
	for _, tc := range []struct {
		name                   string
		user, password, domain string
		edit                   func(*gsstest.NTLMAuthenticate)
		want                   string // signIn, refused, or the context's Guest
	}{
		{name: "nothing at all", edit: noResponses},
		{name: "an LM response of one zero byte", edit: func(a *gsstest.NTLMAuthenticate) { noResponses(a); a.LM = []byte{0} }},
		{name: "no responses, but a session key", edit: func(a *gsstest.NTLMAuthenticate) { a.LM, a.NT, a.MIC = nil, nil, nil }},
		{name: "guest with the empty password", user: "guest", want: "guest"},
		{name: "guest with the empty password, under a domain", user: "Guest", domain: "CORP", want: "Guest"},
		{name: "guest with the empty password, under a domain in mixed case", user: "guest", domain: "Corp", want: "guest"},
		{name: "guest with no response, under a domain", user: "GUEST", domain: "CORP", edit: noResponses, want: "GUEST"},
		{name: "guest with an LM response alone", user: "guest", edit: func(a *gsstest.NTLMAuthenticate) { noResponses(a); a.LM = make([]byte, 24) }, want: "guest"},

		{name: "an LM response of one byte that is not zero", edit: func(a *gsstest.NTLMAuthenticate) { noResponses(a); a.LM = []byte{1} }, want: refused},
		{name: "an LM response of 24 zero bytes", edit: func(a *gsstest.NTLMAuthenticate) { noResponses(a); a.LM = make([]byte, 24) }, want: refused},
		{name: "a response with no user name", password: password, want: refused},
		{name: "a response with no user name and no LM response", password: password, edit: func(a *gsstest.NTLMAuthenticate) { a.LM = nil }, want: refused},

		{name: "guest with a password", user: "guest", password: password, want: signIn},
		{name: "guest with the empty password's response changed", user: "guest", edit: func(a *gsstest.NTLMAuthenticate) { a.NT[len(a.NT)-1] ^= 1 }, want: signIn},
		{name: "guest with the last byte of the proof changed", user: "guest", edit: func(a *gsstest.NTLMAuthenticate) { a.NT[15] ^= 1 }, want: signIn},
		{name: "guest with a response cut short", user: "guest", edit: func(a *gsstest.NTLMAuthenticate) { a.NT = a.NT[:15] }, want: signIn},
		{name: "guest with the response of another domain", user: "guest", domain: "CORP", edit: func(a *gsstest.NTLMAuthenticate) { a.Domain = "LAB" }, want: signIn},
		{name: "guest spelled with a long s", user: "gue\u017ft", want: signIn},
		{name: "another name with no response", user: "admin", edit: noResponses, want: signIn},
		{name: "another name with the empty password", user: "admin", want: signIn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := gss.NTLM(svc, smbStep, rand.Reader)
			init := gsstest.NTLM(tc.user, tc.password, tc.domain)
			init.Edit = tc.edit
			tok := challenged(t, m, init)
			svc.Reset()
			out, done, err := m.Step(t.Context(), tok)
			calls := svc.Calls()
			if tc.want == signIn || tc.want == refused {
				if !errors.Is(err, vfs.ErrLogonFailure) || out != nil || done || m.Context() != nil {
					t.Errorf("the AUTHENTICATE = token %x, done %v, context %+v, %v; want the logon failure alone", out, done, m.Context(), err)
				}
				want := []vfs.Op{vfs.OpSignIn}
				if tc.want == refused {
					want[0] = vfs.OpKeyless
				}
				if !slices.Equal(svc.Ops(), want) {
					t.Errorf("the calls made = %v, want %v alone", svc.Ops(), want)
				} else if got := (vfs.KeylessSetup{Outcome: vfs.KeylessInvalid, Client: smbStep.Client}); tc.want == refused && *calls[0].Keyless != got {
					t.Errorf("the refusal is recorded as %+v, want %+v", calls[0].Keyless, got)
				}
				return
			}
			if err != nil || !done || out != nil {
				t.Fatalf("the AUTHENTICATE = token %x, done %v, %v; want done", out, done, err)
			}
			if got, want := *m.Context(), (gss.Context{Guest: tc.want}); !reflect.DeepEqual(got, want) {
				t.Errorf("the context = %+v, want %+v", got, want)
			}
			if got, err := gss.Identity(m.Context(), clientAddr); err != nil || !reflect.DeepEqual(got, vfs.Identity{Proof: vfs.ProofNone, Client: clientAddr}) {
				t.Errorf("Identity = %+v, %v; want one that proves nothing", got, err)
			}
			if len(calls) != 0 {
				t.Errorf("the calls made = %v, want none", svc.Ops())
			}
		})
	}
}

// An outage and a message SignIn cannot read leave a guest's password without a
// context, as they do any user's. Catches either turned into a guest session.
func TestNTLMMakesNoGuestOfAFailure(t *testing.T) {
	faults := vfstest.Faults(memory.New(t))
	for _, cause := range []error{vfs.ErrUnavailable, vfs.ErrInvalid} {
		m := gss.NTLM(faults, smbStep, rand.Reader)
		tok := challenged(t, m, gsstest.NTLM("guest", password, ""))
		faults.Fail(vfs.OpSignIn, cause)
		if _, done, err := m.Step(t.Context(), tok); !errors.Is(err, vfs.ErrLogonFailure) || !errors.Is(err, cause) || done || m.Context() != nil {
			t.Errorf("SignIn answering %v = done %v, context %+v, %v; want the logon failure over it alone", cause, done, m.Context(), err)
		}
	}
}
