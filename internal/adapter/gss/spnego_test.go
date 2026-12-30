package gss_test

import (
	"bytes"
	"crypto/rand"
	"encoding/asn1"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/gss/gsstest"
	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

var (
	krb5First = []asn1.ObjectIdentifier{gsstest.OIDLegacyKerberos, gsstest.OIDKerberos, gsstest.OIDNTLM}
	ntlmAlone = []asn1.ObjectIdentifier{gsstest.OIDNTLM}
)

// negotiate runs init against m until one ends, and answers m's tokens and the
// error m ended in. A leg's buffer is written over once m has answered it, as a
// connection's is by its next request.
func negotiate(t *testing.T, m gss.Mechanism, init *gsstest.SPNEGOInitiator) ([]gsstest.NegToken, error) {
	t.Helper()
	tok, _, err := init.Step(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var replies []gsstest.NegToken
	for range 5 {
		buf := bytes.Clone(tok)
		out, done, err := m.Step(t.Context(), buf)
		clear(buf)
		if err != nil {
			if !errors.Is(err, vfs.ErrLogonFailure) || out != nil || done || m.Context() != nil {
				t.Errorf("a refusal = token %x, done %v, context %+v, %v; want the logon failure alone", out, done, m.Context(), err)
			}
			return replies, err
		}
		if (m.Context() != nil) != done {
			t.Fatalf("a leg = done %v with the context %+v", done, m.Context())
		}
		r, err := gsstest.ParseNegToken(out)
		if err != nil {
			t.Fatal(err)
		}
		replies = append(replies, r)
		next, over, err := init.Step(t.Context(), out)
		if err != nil {
			t.Fatalf("the client on reply %d, %+v: %v", len(replies), r, err)
		}
		if over != done {
			t.Fatalf("reply %d leaves the server done %v and the client done %v", len(replies), done, over)
		}
		if done {
			return replies, nil
		}
		tok = next
	}
	t.Fatal("the exchange has no end")
	return nil, nil
}

// states is what each reply says, and whether it carries a mechListMIC.
func states(replies []gsstest.NegToken) (s []int, mics []bool) {
	for _, r := range replies {
		s, mics = append(s, r.State), append(mics, r.MIC != nil)
	}
	return s, mics
}

// recordsRefusal checks what svc was asked in an exchange with smbStep's client:
// one SignIn and, if the user was refused after it, one record of that naming the
// user it accepted, by proof.
func recordsRefusal(t *testing.T, svc *memory.Service, refused bool, proof vfs.ProofKind) {
	t.Helper()
	var signIns, records int
	for _, c := range svc.Calls() {
		switch c.Op {
		case vfs.OpSignIn:
			signIns++
		case vfs.OpKeyless:
			records++
			want := vfs.KeylessSetup{Outcome: vfs.KeylessRefused, Name: c.Keyless.Name, Client: smbStep.Client, Principal: svc.Store.Admin.Principal, Proof: proof}
			if *c.Keyless != want || !strings.HasPrefix(c.Keyless.Name, "admin") {
				t.Errorf("the refusal is recorded as %+v, want %+v, of admin", *c.Keyless, want)
			}
		}
	}
	if signIns != 1 || (records == 1) != refused || records > 1 {
		t.Errorf("%d SignIns and %d records of a refusal, want one SignIn, and one record only if the user was refused after it: %v", signIns, records, refused)
	}
}

// The edits a test makes to a client's mechListMIC, on the path or by the client.
func alterMIC(t *gsstest.NegToken) {
	if t.MIC != nil {
		t.MIC[5] ^= 1
	}
}
func dropMIC(t *gsstest.NegToken) { t.MIC = nil }

// rewriteList leaves the client's list with NTLM alone, and its first token out.
func rewriteList(t *gsstest.NegToken) {
	if t.Mechs != nil {
		t.Mechs, t.Token = ntlmAlone, nil
	}
}

func both(a, b func(*gsstest.NegToken)) func(*gsstest.NegToken) {
	return func(t *gsstest.NegToken) { a(t); b(t) }
}

// NTLM inside SPNEGO signs a user in, and its mechListMIC is what RFC 22 §4.1
// asks: needed when the client marks its MICs or NTLM was not its first choice,
// checked whenever it is there, and answered with the server's own. The client
// checks that one, and refuses a session it never got one for when the server
// asked. Catches a MIC never asked for, one skipped because it was not needed,
// one accepted unverified, a list rewritten on the path, and a client that sends
// none refused.
func TestSPNEGOProtectsTheListOverNTLM(t *testing.T) {
	const (
		completed, incomplete, requestMIC = gsstest.StateCompleted, gsstest.StateIncomplete, gsstest.StateRequestMIC
	)
	svc := memory.WithPassword(t, password)
	for _, tc := range []struct {
		name    string
		first   asn1.ObjectIdentifier // offered before NTLM, with no token
		noMIC   bool
		edit    func(*gsstest.NegToken)
		refused bool
		states  []int
		mic     bool // the last reply carries the server's
	}{
		{name: "marked", states: []int{incomplete, completed}, mic: true},
		{name: "marked, the MIC altered", edit: alterMIC, refused: true, states: []int{incomplete}},
		{name: "marked, the MIC removed", edit: dropMIC, refused: true, states: []int{incomplete}},
		{name: "not marked, no MIC", noMIC: true, edit: dropMIC, states: []int{incomplete, completed}},
		{name: "not marked, a MIC", noMIC: true, states: []int{incomplete, completed}, mic: true},
		{name: "not marked, the MIC altered", noMIC: true, edit: alterMIC, refused: true, states: []int{incomplete}},
		{name: "not first", first: gsstest.OIDNegoEx, noMIC: true, states: []int{requestMIC, incomplete, completed}, mic: true},
		{name: "not first, no MIC", first: gsstest.OIDNegoEx, noMIC: true, edit: dropMIC, refused: true, states: []int{requestMIC, incomplete}},
		{name: "a list rewritten to NTLM alone", first: gsstest.OIDKerberos, edit: rewriteList, refused: true, states: []int{incomplete, incomplete}},
		{name: "a list rewritten and the MIC removed", first: gsstest.OIDKerberos, edit: both(rewriteList, dropMIC), refused: true, states: []int{incomplete, incomplete}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := gsstest.NTLM("admin", password, "DITTOFS")
			user.NoMIC = tc.noMIC
			offers := []gsstest.Offer{{OID: gsstest.OIDNTLM, Mechanism: user}}
			if tc.first != nil {
				offers = slices.Insert(offers, 0, gsstest.Offer{OID: tc.first})
			}
			m := gss.SPNEGO(svc, smbStep, rand.Reader)
			init := gsstest.SPNEGO(offers...)
			init.Edit = tc.edit
			svc.Reset()
			replies, err := negotiate(t, m, init)
			recordsRefusal(t, svc, tc.refused, vfs.ProofSecret)
			got, mics := states(replies)
			if !slices.Equal(got, tc.states) || (err != nil) != tc.refused {
				t.Fatalf("the replies say %v, then %v; want %v, refused %v", got, err, tc.states, tc.refused)
			}
			if slices.Contains(mics[:len(mics)-1], true) || mics[len(mics)-1] != tc.mic {
				t.Errorf("the replies with a mechListMIC = %v, want the last alone: %v", mics, tc.mic)
			}
			for i, r := range replies {
				if named := r.Mech.Equal(gsstest.OIDNTLM); named != (i == 0) {
					t.Errorf("reply %d names the mechanism %v; want NTLM's in the first alone", i, r.Mech)
				}
			}
			if tc.refused {
				return
			}
			c, client := m.Context(), init.Context()
			if c.Proof != vfs.ProofSecret || c.Evidence.Name != "admin" || !bytes.Equal(c.Keys.Session, client.Keys.Session) {
				t.Errorf("the context = %+v, want admin's by a secret under the client's key %x", c, client.Keys.Session)
			}
		})
	}
}

// newSMBFixture is newFixture for an SMB server: its keytab is for a cifs/ name,
// and its SignIn takes password for "admin" by NTLM too.
func newSMBFixture(t *testing.T) *fixture {
	t.Helper()
	const service = "cifs/nas.test"
	realm := identitytest.NewRealm(realmName, service)
	return &fixture{svc: memory.WithLogons(t, realm.Keytab(), password), realm: realm, service: service}
}

// Kerberos offered first signs in on its one token, answered under the OID the
// client put first, with no mechListMIC. Offered with no token, the server asks
// for it. Catches Microsoft's OID read as another mechanism, or answered with
// Kerberos's own, which Windows refuses, and an AP-REP left out.
func TestSPNEGOSignsInByKerberos(t *testing.T) {
	f := newSMBFixture(t)
	for _, tc := range []struct {
		name  string
		mechs []asn1.ObjectIdentifier
		late  bool // the first token leaves the AP-REQ out
		want  []int
	}{
		{name: "Microsoft's OID first", mechs: krb5First, want: []int{gsstest.StateCompleted}},
		{name: "Kerberos's OID first", mechs: krb5First[1:], want: []int{gsstest.StateCompleted}},
		{name: "no token", mechs: krb5First, late: true, want: []int{gsstest.StateIncomplete, gsstest.StateCompleted}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, session := f.initiator(t, identitytest.TicketOpts{Client: "admin", End: now.Add(8 * time.Hour)})
			var offers []gsstest.Offer
			for _, oid := range tc.mechs {
				offers = append(offers, gsstest.Offer{OID: oid, Mechanism: k})
			}
			m := gss.SPNEGO(f.svc, smbStep, rand.Reader)
			var replies []gsstest.NegToken
			if tc.late {
				replies = kerberosLate(t, m, k, tc.mechs)
			} else {
				init := gsstest.SPNEGO(offers...)
				var err error
				if replies, err = negotiate(t, m, init); err != nil {
					t.Fatal(err)
				}
			}
			if got, mics := states(replies); !slices.Equal(got, tc.want) || slices.Contains(mics, true) || !replies[0].Mech.Equal(tc.mechs[0]) {
				t.Errorf("the replies say %v, with a mechListMIC %v, naming %v; want %v, none, and the client's first, %v", got, mics, replies[0].Mech, tc.want, tc.mechs[0])
			}
			if c := m.Context(); c == nil || c.Proof != vfs.ProofTicket || c.Evidence.Name == "" || !bytes.Equal(c.Keys.Session, session.KeyValue) {
				t.Errorf("the context = %+v, want admin's by a ticket under its session key", c)
			}
		})
	}
}

// kerberosLate runs a client that names mechs in its first token, and sends k's
// AP-REQ once the server chose Kerberos.
func kerberosLate(t *testing.T, m gss.Mechanism, k *gsstest.KerberosInitiator, mechs []asn1.ObjectIdentifier) (replies []gsstest.NegToken) {
	t.Helper()
	apReq := firstToken(t, k)
	for i, tok := range [][]byte{encoded(t, gsstest.NegToken{Mechs: mechs}), encoded(t, gsstest.NegToken{Token: apReq})} {
		out, done, err := m.Step(t.Context(), tok)
		if err != nil || done != (i == 1) {
			t.Fatalf("leg %d = done %v, %v", i, done, err)
		}
		r, err := gsstest.ParseNegToken(out)
		if err != nil {
			t.Fatal(err)
		}
		replies = append(replies, r)
	}
	if _, done, err := k.Step(t.Context(), replies[1].Token); err != nil || !done {
		t.Errorf("the client on the AP-REP = done %v, %v", done, err)
	}
	return replies
}

// encoded is tok as its client sends it: with a list, its first.
func encoded(t testing.TB, tok gsstest.NegToken) []byte {
	t.Helper()
	as := gsstest.NegToken.Later
	if tok.Mechs != nil {
		as = gsstest.NegToken.First
	}
	b, err := as(tok)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Kerberos that is not the client's first choice needs one more leg: the server
// sends the AP-REP and its own MIC, and holds no context until the client's
// verifies. Catches a session set up before that leg, and a MIC accepted
// unverified.
func TestSPNEGOProtectsTheListOverKerberos(t *testing.T) {
	f := newSMBFixture(t)
	request, wait, completed := gsstest.StateRequestMIC, gsstest.StateIncomplete, gsstest.StateCompleted
	for _, tc := range []struct {
		name    string
		edit    func(*gsstest.NegToken)
		refused bool
	}{
		{name: "the MIC"},
		{name: "the MIC altered", edit: alterMIC, refused: true},
		{name: "the MIC removed", edit: dropMIC, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, _ := f.initiator(t, identitytest.TicketOpts{Client: "admin", End: now.Add(8 * time.Hour)})
			init := gsstest.SPNEGO(gsstest.Offer{OID: gsstest.OIDNegoEx}, gsstest.Offer{OID: gsstest.OIDKerberos, Mechanism: k})
			init.Edit = tc.edit
			m := gss.SPNEGO(f.svc, smbStep, rand.Reader)
			f.svc.Reset()
			replies, err := negotiate(t, m, init)
			recordsRefusal(t, f.svc, tc.refused, vfs.ProofTicket)
			want, wantMICs := []int{request, wait, completed}, []bool{false, true, false}
			if tc.refused {
				want, wantMICs = want[:2], wantMICs[:2]
			}
			got, mics := states(replies)
			if !slices.Equal(got, want) || !slices.Equal(mics, wantMICs) || (err != nil) != tc.refused {
				t.Fatalf("the replies say %v, with a mechListMIC %v, then %v; want %v, %v, refused %v", got, mics, err, want, wantMICs, tc.refused)
			}
			if !tc.refused && m.Context().Proof != vfs.ProofTicket {
				t.Errorf("the context = %+v, want a ticket's", m.Context())
			}
		})
	}
}

// An exchange that waits for the client's MIC has its ticket's context already, and
// is charged it: what any context takes, and the SIDs of a user in 300 groups, which
// grant or only deny. Catches a context, or one kind of its SIDs, kept uncharged.
func TestSPNEGOIsChargedTheContextItKeeps(t *testing.T) {
	const (
		domain  = "S-1-5-21-1-2-3"
		userRID = 1105
		sidLen  = 28      // a domain's SID with a RID (MS-DTYP 2.4.2), the least one takes
		own     = 4 << 10 // what a context takes before its SIDs
	)
	for name, c := range map[string]struct {
		groups     uint32
		attributes uint32
	}{"mandatory, default and enabled": {300, 0x07}, "for deny only": {300, 0x10}, "in no group": {}} {
		t.Run(name, func(t *testing.T) {
			f := newSMBFixture(t)
			f.svc.AddDomainUser(t, "carol", "carol@"+realmName, fmt.Sprintf("%s-%d", domain, userRID))
			logon := identitytest.LogonInfo{Name: "carol", Domain: "TEST", DomainSID: domain, UserRID: userRID}
			for i := range c.groups {
				logon.Groups = append(logon.Groups, identitytest.GroupRID{RID: 2000 + i, Attributes: c.attributes})
			}
			pac := f.realm.PAC(identitytest.PACOpts{Service: f.service, Client: "carol", AuthTime: now, Logon: []identitytest.LogonInfo{logon}})
			k, _ := f.initiator(t, identitytest.TicketOpts{Client: "carol", End: now.Add(8 * time.Hour), PAC: pac})
			init := gsstest.SPNEGO(gsstest.Offer{OID: gsstest.OIDNegoEx}, gsstest.Offer{OID: gsstest.OIDKerberos, Mechanism: k})
			m := gss.SPNEGO(f.svc, smbStep, rand.Reader)
			var in []byte
			var before int64
			for leg := range 2 {
				before = m.Size()
				tok, _, err := init.Step(t.Context(), in)
				if err != nil {
					t.Fatal(err)
				}
				var done bool
				if in, done, err = m.Step(t.Context(), tok); err != nil || done {
					t.Fatalf("leg %d = done %v, %v; want one before the client's MIC", leg, done, err)
				}
			}
			sids := int64(c.groups) + 1
			if grew, want := m.Size()-before, own+sids*sidLen; grew < want {
				t.Errorf("the accepted ticket adds %d bytes to what the exchange is charged, want a context's and its %d SIDs' at least, %d", grew, sids, want)
			}
		})
	}
}

// A client's genuine MIC is over the list it sent. When that is not the list the
// server got, each refuses the other's. Catches the MIC made or checked over a
// list the server wrote itself.
func TestSPNEGORefusesAGenuineMICOverAnotherList(t *testing.T) {
	f := newSMBFixture(t)
	k, _ := f.initiator(t, identitytest.TicketOpts{Client: "admin", End: now.Add(8 * time.Hour)})
	init := gsstest.SPNEGO(gsstest.Offer{OID: gsstest.OIDNegoEx}, gsstest.Offer{OID: gsstest.OIDKerberos, Mechanism: k})
	init.Edit = func(t *gsstest.NegToken) {
		if t.Mechs != nil {
			t.Mechs = append(slices.Clone(t.Mechs), gsstest.OIDNTLM)
		}
	}
	m := gss.SPNEGO(f.svc, smbStep, rand.Reader)
	tok, _, err := init.Step(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for leg := range 2 {
		out, done, err := m.Step(t.Context(), tok)
		if err != nil || done {
			t.Fatalf("leg %d = done %v, %v; want one before the client's MIC", leg, done, err)
		}
		if tok, _, err = init.Step(t.Context(), out); (err != nil) != (leg == 1) {
			t.Fatalf("the client on reply %d = %v; want the server's MIC refused, over a list it did not send", leg, err)
		}
	}
	list, err := asn1.Marshal([]asn1.ObjectIdentifier{gsstest.OIDNegoEx, gsstest.OIDKerberos})
	if err != nil {
		t.Fatal(err)
	}
	mic, err := k.Context().MIC(list)
	if err != nil {
		t.Fatal(err)
	}
	if _, done, err := m.Step(t.Context(), encoded(t, gsstest.NegToken{MIC: mic})); !errors.Is(err, vfs.ErrLogonFailure) || done || m.Context() != nil {
		t.Errorf("a genuine MIC over another list = done %v, context %+v, %v; want the logon failure", done, m.Context(), err)
	}
}

// A MIC the client sends with a Kerberos token that is also its last is checked
// though nothing asked for it, and answered. Catches one skipped.
func TestSPNEGOChecksAMICNothingAskedFor(t *testing.T) {
	f := newSMBFixture(t)
	for _, altered := range []bool{false, true} {
		k, session := f.initiator(t, identitytest.TicketOpts{Client: "admin", End: now.Add(8 * time.Hour), NoMutual: true})
		client, err := gss.KerberosContext(vfs.Evidence{}, vfs.Keys{Session: session.KeyValue}, true)
		if err != nil {
			t.Fatal(err)
		}
		list, err := asn1.Marshal(krb5First)
		if err != nil {
			t.Fatal(err)
		}
		tok := gsstest.NegToken{Mechs: krb5First, Token: firstToken(t, k)}
		if tok.MIC, err = client.MIC(list); err != nil {
			t.Fatal(err)
		}
		if altered {
			alterMIC(&tok)
		}
		m := gss.SPNEGO(f.svc, smbStep, rand.Reader)
		out, done, err := m.Step(t.Context(), encoded(t, tok))
		if altered {
			if !errors.Is(err, vfs.ErrLogonFailure) || done || m.Context() != nil {
				t.Errorf("the MIC altered = done %v, context %+v, %v; want the logon failure", done, m.Context(), err)
			}
			continue
		}
		if err != nil || !done {
			t.Fatalf("the MIC = done %v, %v", done, err)
		}
		r, err := gsstest.ParseNegToken(out)
		if err != nil {
			t.Fatal(err)
		}
		if err := client.VerifyMIC(list, r.MIC); err != nil || r.State != gsstest.StateCompleted || r.Token != nil {
			t.Errorf("the reply = %+v, its MIC %v; want completed with the server's MIC and no AP-REP", r, err)
		}
	}
}

// A server with no key for a cifs/ name does not have Kerberos: it answers a client
// that offers it first with NTLM, wherever the client sends its ticket, and the
// client must then prove its list. A server with one judges the ticket, and
// nothing SignIn answers is followed by NTLM. Catches a client whose ticket comes
// second refused with no keytab, one with no MIC asked, NTLM chosen over a ticket
// whatever SignIn answered, and a key for nfs/ taken for one.
func TestSPNEGOFallsBackToNTLM(t *testing.T) {
	noKeytab := memory.WithPassword(t, password)
	f := newSMBFixture(t)
	unavailable := vfstest.Faults(f.svc)
	otherKey := make([]byte, 32)
	_, _ = rand.Read(otherKey)
	noToken := func(t *gsstest.NegToken) {
		if t.Mechs != nil {
			t.Token = nil
		}
	}
	negoexToken := func(t *gsstest.NegToken) {
		if t.Mechs != nil {
			t.Token = []byte("NEGOEX's own")
		}
	}
	fellBack := []int{gsstest.StateRequestMIC, gsstest.StateIncomplete, gsstest.StateCompleted}
	for _, tc := range []struct {
		name   string
		svc    vfs.Service
		key    []byte // the ticket's, when not the realm's
		offers int    // of krb5First
		negoex bool   // NEGOEX in the place of its first
		edit   func(*gsstest.NegToken)
		fault  error // of the first SignIn
		want   []int
		cause  error // beside the logon failure, nil for a sign-in
	}{
		{name: "no keytab", svc: noKeytab, offers: 3, want: fellBack},
		{name: "no keytab, the ticket not sent yet", svc: noKeytab, offers: 3, edit: noToken, want: fellBack},
		{name: "no keytab, NEGOEX first", svc: noKeytab, offers: 3, negoex: true, edit: negoexToken, want: fellBack},
		{name: "a keytab for nfs alone", svc: memory.WithLogons(t, identitytest.NewRealm(realmName, service).Keytab(), password), offers: 3, want: fellBack},
		{name: "no keytab, no MIC", svc: noKeytab, offers: 3, edit: dropMIC, want: fellBack[:2], cause: vfs.ErrLogonFailure},
		{name: "no keytab, Kerberos alone", svc: noKeytab, offers: 2, cause: vfs.ErrUnavailable},
		{name: "a ticket under another key", svc: f.svc, key: otherKey, offers: 3, cause: vfs.ErrLogonFailure},
		{name: "a ticket that cannot be judged now", svc: unavailable, offers: 3, fault: vfs.ErrUnavailable, cause: vfs.ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, _ := f.initiator(t, identitytest.TicketOpts{Client: "admin", End: now.Add(8 * time.Hour), Key: tc.key})
			user := gsstest.NTLM("admin", password, "")
			user.NoMIC = true
			offers := []gsstest.Offer{{OID: krb5First[0], Mechanism: k}, {OID: krb5First[1], Mechanism: k}, {OID: krb5First[2], Mechanism: user}}
			if tc.negoex {
				offers[0] = gsstest.Offer{OID: gsstest.OIDNegoEx}
			}
			init := gsstest.SPNEGO(offers[:tc.offers]...)
			init.Edit = tc.edit
			if tc.fault != nil {
				unavailable.Fail(vfs.OpSignIn, tc.fault)
			}
			m := gss.SPNEGO(tc.svc, smbStep, rand.Reader)
			replies, err := negotiate(t, m, init)
			if got, _ := states(replies); !slices.Equal(got, tc.want) || !errors.Is(err, tc.cause) {
				t.Fatalf("the replies say %v, then %v; want %v, then %v", got, err, tc.want, tc.cause)
			}
			if len(replies) > 0 && !replies[0].Mech.Equal(gsstest.OIDNTLM) {
				t.Errorf("the server chose %v, want NTLM", replies[0].Mech)
			}
			if tc.cause == nil && (m.Context().Proof != vfs.ProofSecret || m.Context().Evidence.Name != "admin") {
				t.Errorf("the context = %+v, want admin's by a secret", m.Context())
			}
		})
	}
}

// A sign-in refused with no SignIn asked is recorded once: with its client, with the
// mechanism if one was agreed on, and as unavailable if the server is what failed. One
// that SignIn refused is on SignIn's own record alone. Catches a refusal that leaves no
// trace, a server with no key shown as a client that sends nonsense, a refusal under
// the wrong mechanism, and a wrong password recorded twice.
func TestSPNEGORecordsARefusalWithNoSignIn(t *testing.T) {
	noKeytab, keyed := memory.WithPassword(t, password), newSMBFixture(t).svc
	junk := []byte("NTLMSSP\x00 and nothing that follows it")
	list := func(tok gsstest.NegToken, mechs ...asn1.ObjectIdentifier) func(*testing.T, gss.Mechanism) []byte {
		tok.Mechs = mechs
		return func(t *testing.T, _ gss.Mechanism) []byte { return encoded(t, tok) }
	}
	answer := func(user, password string, edit func([]byte) []byte) func(*testing.T, gss.Mechanism) []byte {
		return func(t *testing.T, m gss.Mechanism) []byte {
			return edit(challenged(t, m, gsstest.NTLM(user, password, "")))
		}
	}
	whole := func(tok []byte) []byte { return tok }
	invalid, unavailable := vfs.KeylessInvalid, vfs.KeylessUnavailable
	for _, tc := range []struct {
		name  string
		svc   *memory.Service
		fault error                                  // of ServerNames
		last  func(*testing.T, gss.Mechanism) []byte // the token refused, the legs before it run
		want  vfs.KeylessOutcome
		proof vfs.ProofKind
	}{
		{name: "a token that is no negotiation", svc: noKeytab, last: func(*testing.T, gss.Mechanism) []byte { return []byte{0x60, 1, 0} }, want: invalid},
		{name: "no mechanism in common", svc: keyed, last: list(gsstest.NegToken{}, gsstest.OIDNegoEx), want: invalid},
		{name: "names that cannot be read", svc: keyed, fault: vfs.ErrUnavailable, last: list(gsstest.NegToken{}, krb5First...), want: unavailable},
		{name: "Kerberos alone and no key", svc: noKeytab, last: list(gsstest.NegToken{Token: []byte("a ticket")}, krb5First[:2]...), want: unavailable, proof: vfs.ProofTicket},
		{name: "a ticket in no framing", svc: keyed, last: list(gsstest.NegToken{Token: []byte("a ticket")}, krb5First...), want: invalid, proof: vfs.ProofTicket},
		{name: "a NEGOTIATE that cannot be read", svc: noKeytab, last: list(gsstest.NegToken{Token: junk}, ntlmAlone...), want: invalid, proof: vfs.ProofSecret},
		{name: "a bare one", svc: noKeytab, last: func(*testing.T, gss.Mechanism) []byte { return junk }, want: invalid, proof: vfs.ProofSecret},
		{name: "an AUTHENTICATE cut short", svc: noKeytab, last: answer("admin", password, func(tok []byte) []byte { return tok[:20] }), want: invalid, proof: vfs.ProofSecret},
		{name: "a response with no user name", svc: noKeytab, last: answer("", password, whole), want: invalid, proof: vfs.ProofSecret},
	} {
		t.Run(tc.name, func(t *testing.T) {
			faults := vfstest.Faults(tc.svc)
			if tc.fault != nil {
				faults.Fail(vfs.OpServerNames, tc.fault)
			}
			m := gss.SPNEGO(faults, smbStep, rand.Reader)
			tok := tc.last(t, m)
			tc.svc.Reset()
			if out, done, err := m.Step(t.Context(), tok); !errors.Is(err, vfs.ErrLogonFailure) || out != nil || done {
				t.Fatalf("the token = %x, done %v, %v; want the logon failure alone", out, done, err)
			}
			want := vfs.KeylessSetup{Outcome: tc.want, Client: smbStep.Client, Proof: tc.proof}
			if got := tc.svc.Calls(); len(got) != 1 || got[0].Op != vfs.OpKeyless || *got[0].Keyless != want {
				t.Errorf("the service was called %+v, want one record %+v", got, want)
			}
		})
	}
	for name, fault := range map[string]error{"a wrong password": nil, "a service that cannot judge": vfs.ErrUnavailable} {
		faults := vfstest.Faults(noKeytab)
		m := gss.SPNEGO(faults, smbStep, rand.Reader)
		tok := answer("admin", "wrong", whole)(t, m)
		if fault != nil {
			faults.Fail(vfs.OpSignIn, fault)
		}
		noKeytab.Reset()
		if _, _, err := m.Step(t.Context(), tok); !errors.Is(err, vfs.ErrLogonFailure) || slices.Contains(noKeytab.Ops(), vfs.OpKeyless) {
			t.Errorf("%s: %v, and the calls made %v; want the logon failure and no record but SignIn's", name, err, noKeytab.Ops())
		}
	}
}

// A client that offers Kerberos is not answered while the service cannot say
// whether it holds a key. Catches a server that takes the failure for no key, and
// asks for NTLM of a client whose ticket it could check.
func TestSPNEGOEndsWhenTheKeysCannotBeRead(t *testing.T) {
	f := newSMBFixture(t)
	faults := vfstest.Faults(f.svc)
	faults.Fail(vfs.OpServerNames, vfs.ErrUnavailable)
	k, _ := f.initiator(t, identitytest.TicketOpts{Client: "admin", End: now.Add(8 * time.Hour)})
	init := gsstest.SPNEGO(gsstest.Offer{OID: gsstest.OIDKerberos, Mechanism: k}, gsstest.Offer{OID: gsstest.OIDNTLM, Mechanism: gsstest.NTLM("admin", password, "")})
	if replies, err := negotiate(t, gss.SPNEGO(faults, smbStep, rand.Reader), init); len(replies) != 0 || !errors.Is(err, vfs.ErrUnavailable) {
		t.Errorf("the replies %+v, then %v; want none and ErrUnavailable", replies, err)
	}
}

// NTLM's messages with no SPNEGO around them are answered the same way, and need
// no mechListMIC though the client marks its MICs. Catches the Linux client
// refused, or answered in a wrapping it cannot read.
func TestSPNEGOAnswersBareNTLMBare(t *testing.T) {
	m := gss.SPNEGO(memory.WithPassword(t, password), smbStep, rand.Reader)
	tok := challenged(t, m, gsstest.NTLM("admin", password, ""))
	out, done, err := m.Step(t.Context(), tok)
	if err != nil || !done || out != nil {
		t.Fatalf("the AUTHENTICATE = token %x, done %v, %v; want done and no token", out, done, err)
	}
	if c := m.Context(); c.Proof != vfs.ProofSecret || c.Evidence.Name != "admin" {
		t.Errorf("the context = %+v, want admin's by a secret", c)
	}
}

// A null and a guest sign-in need no mechListMIC though the first answer asked
// for one: the server sends none, and does not look at one it is sent. Catches a
// keyless sign-in refused, and one given a key's MIC.
func TestSPNEGOAsksNoMICOfAKeylessSession(t *testing.T) {
	svc := memory.New(t)
	for _, user := range []string{"", "guest"} {
		for _, mic := range [][]byte{nil, make([]byte, 16)} {
			m := gss.SPNEGO(svc, smbStep, rand.Reader)
			client := gsstest.NTLM(user, "", "")
			client.Edit = noResponses
			reply := func(tok gsstest.NegToken) (r gsstest.NegToken, done bool) {
				t.Helper()
				out, done, err := m.Step(t.Context(), encoded(t, tok))
				if err != nil {
					t.Fatalf("user %q, MIC %x: %v", user, mic, err)
				}
				if r, err = gsstest.ParseNegToken(out); err != nil {
					t.Fatal(err)
				}
				return r, done
			}
			next := func(in []byte) []byte {
				t.Helper()
				out, _, err := client.Step(t.Context(), in)
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			if r, _ := reply(gsstest.NegToken{Mechs: []asn1.ObjectIdentifier{gsstest.OIDNegoEx, gsstest.OIDNTLM}}); r.State != gsstest.StateRequestMIC {
				t.Fatalf("the first reply = %+v, want one that asks for the MIC", r)
			}
			r, _ := reply(gsstest.NegToken{Token: next(nil)})
			r, done := reply(gsstest.NegToken{Token: next(r.Token), MIC: mic})
			if !done || r.State != gsstest.StateCompleted || r.MIC != nil {
				t.Errorf("user %q, MIC %x: the last reply = %+v, done %v; want completed with no MIC", user, mic, r, done)
			}
			if got, want := m.Context(), (&gss.Context{Guest: user}); !reflect.DeepEqual(got, want) {
				t.Errorf("user %q: the context = %+v, want %+v", user, got, want)
			}
		}
	}
}

// A token is read up to the 65,535 bytes a SESSION_SETUP can carry, whatever a
// field it does not know holds, and refused past them before it is decoded. The
// exchange is charged the list it keeps, beside what NTLM does, and one refused at
// its first token nothing. Catches a bound never checked, one a byte off, a list
// kept uncharged, and a size asked of a mechanism never chosen.
func TestSPNEGOBoundsAToken(t *testing.T) {
	negotiate, _, err := gsstest.NTLM("admin", password, "").Step(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{65535, 65536} {
		tok := padded(t, gsstest.NegToken{Mechs: ntlmAlone, Token: negotiate}, size)
		m := gss.SPNEGO(memory.New(t), smbStep, rand.Reader)
		_, _, err := m.Step(t.Context(), tok)
		if refused := errors.Is(err, vfs.ErrInvalid); refused != (size == 65536) || err != nil && !refused {
			t.Errorf("a token of %d bytes = %v", size, err)
		} else if refused && m.Size() != 0 {
			t.Errorf("the refused exchange keeps %d bytes, want none", m.Size())
		}
		if size == 65535 {
			alone := gss.NTLM(memory.New(t), smbStep, rand.Reader)
			if _, _, err := alone.Step(t.Context(), negotiate); err != nil {
				t.Fatal(err)
			}
			if want := alone.Size() + 14; m.Size() != want {
				t.Errorf("the exchange keeps %d bytes, want NTLM's and the list's 14, %d", m.Size(), want)
			}
		}
	}
}

// padded is tok, a client's first, made size bytes long by a field [5] that no
// RFC defines.
func padded(t *testing.T, tok gsstest.NegToken, size int) []byte {
	t.Helper()
	type init struct {
		MechTypes []asn1.ObjectIdentifier `asn1:"explicit,tag:0"`
		MechToken []byte                  `asn1:"explicit,optional,tag:2"`
		Pad       []byte                  `asn1:"explicit,tag:5"`
	}
	pad := size - 256
	for range 4 {
		inner, err := asn1.MarshalWithParams(init{tok.Mechs, tok.Token, make([]byte, pad)}, "explicit,tag:0")
		if err != nil {
			t.Fatal(err)
		}
		b, err := asn1.Marshal(asn1.RawValue{Class: asn1.ClassApplication, IsCompound: true,
			Bytes: append([]byte{0x06, 0x06, 0x2b, 0x06, 0x01, 0x05, 0x05, 0x02}, inner...)})
		if err != nil {
			t.Fatal(err)
		}
		if len(b) == size {
			return b
		}
		pad += size - len(b)
	}
	t.Fatalf("no token of %d bytes", size)
	return nil
}

// A client's first token is its first mechanism's. Where the server has only the
// second, it leaves that token unread, names the second and asks for a MIC.
// Catches one mechanism's token handed to another, which fails a sign-in that
// would have gone on.
func TestSPNEGOLeavesAnotherMechanismsTokenUnread(t *testing.T) {
	m := gss.SPNEGO(memory.New(t), smbStep, rand.Reader)
	out, done, err := m.Step(t.Context(), encoded(t, gsstest.NegToken{
		Mechs: []asn1.ObjectIdentifier{gsstest.OIDNegoEx, gsstest.OIDNTLM}, Token: []byte("NEGOEX's own"),
	}))
	if err != nil || done {
		t.Fatalf("the first leg = done %v, %v; want it to go on", done, err)
	}
	r, err := gsstest.ParseNegToken(out)
	if err != nil {
		t.Fatal(err)
	}
	if want := (gsstest.NegToken{State: gsstest.StateRequestMIC, Mech: gsstest.OIDNTLM}); !reflect.DeepEqual(r, want) {
		t.Errorf("the reply = %+v, want %+v", r, want)
	}
}

// A first token is refused unless it is SPNEGO's framing around one
// NegTokenInit, its fields in order and nothing after it (RFC 4178 §4.2, X.690).
// Each case is the good token with one thing wrong. Catches a framing's OID, a
// field's order, a tag of many octets and bytes left over not checked.
func TestSPNEGORefusesAMalformedToken(t *testing.T) {
	der := func(tag byte, parts ...[]byte) []byte {
		b := bytes.Join(parts, nil)
		return append([]byte{tag, byte(len(b))}, b...) //nolint:gosec // every element here is under 128 bytes
	}
	spnego := []byte{0x06, 0x06, 0x2b, 0x06, 0x01, 0x05, 0x05, 0x02}
	other := []byte{0x06, 0x06, 0x2b, 0x06, 0x01, 0x05, 0x05, 0x03}
	mechs := der(0xa0, der(0x30, []byte{0x06, 0x0a, 0x2b, 0x06, 0x01, 0x04, 0x01, 0x82, 0x37, 0x02, 0x02, 0x0a}))
	flags := der(0xa1, []byte{0x03, 0x02, 0x00, 0x00})
	first := func(oid []byte, fields ...[]byte) []byte {
		return der(0x60, oid, der(0xa0, der(0x30, fields...)))
	}
	for _, tc := range []struct {
		name  string
		token []byte
		good  bool
	}{
		{"the good token", first(spnego, mechs, flags), true},
		{"another framing's OID", first(other, mechs, flags), false},
		{"no list", first(spnego, flags), false},
		{"its fields out of order", first(spnego, flags, mechs), false},
		{"a field twice", first(spnego, mechs, mechs), false},
		{"a tag of many octets", first(spnego, mechs, []byte{0xbf, 0x00}), false},
		{"a byte after the token", append(first(spnego, mechs, flags), 0), false},
		{"a byte after the list", first(spnego, der(0xa0, mechs[2:], []byte{0})), false},
	} {
		m := gss.SPNEGO(memory.New(t), smbStep, rand.Reader)
		_, _, err := m.Step(t.Context(), tc.token)
		if tc.good && err != nil || !tc.good && (!errors.Is(err, vfs.ErrLogonFailure) || !errors.Is(err, vfs.ErrInvalid)) {
			t.Errorf("%s = %v, want it taken %v", tc.name, err, tc.good)
		}
	}
}

// Each of these tokens ends the exchange, and so does any after the last.
// Catches a MIC taken before there is a key to check it with, a mechanism the
// server does not have, an exchange that goes on after it failed, and a bare
// message in the middle of a wrapped exchange.
func TestSPNEGORefuses(t *testing.T) {
	svc := memory.WithPassword(t, password)
	client := gsstest.NTLM("admin", password, "")
	negotiate, _, err := client.Step(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		token []byte
	}{
		{"nothing", nil},
		{"no mechanism the server has", encoded(t, gsstest.NegToken{Mechs: []asn1.ObjectIdentifier{gsstest.OIDNegoEx}, Token: negotiate})},
		{"an empty list", encoded(t, gsstest.NegToken{Mechs: []asn1.ObjectIdentifier{}, Token: negotiate})},
		{"a MIC with the first token", encoded(t, gsstest.NegToken{Mechs: ntlmAlone, Token: negotiate, MIC: make([]byte, 16)})},
		{"a later token first", encoded(t, gsstest.NegToken{Token: negotiate})},
	} {
		m := gss.SPNEGO(svc, smbStep, rand.Reader)
		for _, tok := range [][]byte{tc.token, encoded(t, gsstest.NegToken{Mechs: ntlmAlone, Token: negotiate})} {
			if out, done, err := m.Step(t.Context(), tok); !errors.Is(err, vfs.ErrLogonFailure) || out != nil || done || m.Context() != nil {
				t.Errorf("%s = token %x, done %v, context %+v, %v; want the logon failure alone", tc.name, out, done, m.Context(), err)
			}
		}
	}
	m := gss.SPNEGO(svc, smbStep, rand.Reader)
	out, _, err := m.Step(t.Context(), encoded(t, gsstest.NegToken{Mechs: ntlmAlone, Token: negotiate}))
	if err != nil {
		t.Fatal(err)
	}
	r, err := gsstest.ParseNegToken(out)
	if err != nil {
		t.Fatal(err)
	}
	authenticate, _, err := client.Step(t.Context(), r.Token)
	if err != nil {
		t.Fatal(err)
	}
	if _, done, err := m.Step(t.Context(), authenticate); !errors.Is(err, vfs.ErrLogonFailure) || done {
		t.Errorf("a bare AUTHENTICATE after a wrapped NEGOTIATE = done %v, %v; want the logon failure", done, err)
	}
}
