package gss_test

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/jcmturner/gokrb5/v8/iana/etypeID"
	"github.com/jcmturner/gokrb5/v8/types"

	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/gss/gsstest"
	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// smbclientKeytab holds the captured server's cifs keys, committed beside the
// capture, and smbclientSent is the time the capture has on the ticket's frame.
const smbclientKeytab = "../../../test/pcap-corpus/smb/session/cifs.keytab"

var smbclientSent = time.Date(2026, time.December, 23, 22, 9, 32, 0, time.UTC)

// The keys tshark 4.6.4 reads in the captured AP-REQ, decrypted with the
// committed keytab: the ticket's session key and the authenticator's subkey.
const (
	smbclientSession = "d2218cb565367dc4b3b0988e0b536c907edc35cca8129c794158c46f29dfb2bb"
	smbclientSubkey  = "446a84326c5685dba51527e69c96fe317958a7691e087911d13af21c8f572e39"
	smbclientSID     = "S-1-5-21-2162306365-4241046161-22344159-1105" // alice's, which the ticket's PAC names
)

// The ticket Samba's client sent Samba's server signs its user in: on one token,
// under the mechanism's OID as the client wrote it, with an AP-REP the client's
// checks take, and with the authenticator's AES-256 subkey, whole, as the context
// key. Catches what only the test initiator produces: a framing, an
// authenticator checksum or a PAC no real client sends so.
func TestSPNEGOAcceptsSmbclientsTicket(t *testing.T) {
	keytab, err := os.ReadFile(smbclientKeytab)
	if err != nil {
		t.Fatal(err)
	}
	// Its first key alone, the AES-256 one the ticket is under: the last is RC4's,
	// and a keytab with one of those is refused whole.
	const versionSize, lengthSize = 2, 4 // of the format, and of an entry's length
	keytab = keytab[:versionSize+lengthSize+int(binary.BigEndian.Uint32(keytab[versionSize:]))]
	svc := memory.WithKeytabAt(t, keytab, smbclientSent)
	alice := svc.AddDomainUser(t, "alice", "alice@DITTOFS.AD", smbclientSID)
	m := gss.SPNEGO(svc, smbStep, rand.Reader)
	const token, apReq = 1434, 1363 // the security buffer, and the AP-REQ it ends with
	out, done, err := m.Step(t.Context(), gss.CapturedToken(t, "kerberos-request", token))
	if err != nil || !done {
		t.Fatalf("Step = done %v, %v; want done", done, err)
	}
	rep, err := gsstest.ParseNegToken(out)
	if err != nil {
		t.Fatal(err)
	}
	if rep.State != gsstest.StateCompleted || !rep.Mech.Equal(gsstest.OIDLegacyKerberos) || rep.MIC != nil {
		t.Errorf("the reply = %+v, want it completed under Microsoft's OID, with no mechListMIC", rep)
	}
	client, err := gsstest.Kerberos(gss.CapturedToken(t, "kerberos-request", apReq),
		types.EncryptionKey{KeyType: etypeID.AES256_CTS_HMAC_SHA1_96, KeyValue: gss.Unhex(t, smbclientSession)})
	if err != nil {
		t.Fatal(err)
	}
	firstToken(t, client)
	if _, done, err := client.Step(t.Context(), rep.Token); err != nil || !done {
		t.Errorf("the client on the AP-REP = done %v, %v; want done", done, err)
	}
	c := m.Context()
	if c.Proof != vfs.ProofTicket || c.Evidence.Principal != alice || c.Evidence.Name != "alice@DITTOFS.AD" {
		t.Errorf("the context is of %+v by proof %v, want alice %v by a ticket", c.Evidence, c.Proof, alice)
	}
	if want := gss.Unhex(t, smbclientSubkey); !bytes.Equal(c.Keys.Session, want) {
		t.Errorf("the context key = %x, want the authenticator's subkey %x", c.Keys.Session, want)
	}
}

// SignIn is handed the connection's address, SMB as the transport and cifs as
// the service: a ticket that lists addresses is taken from one of them alone, and
// one for a service the same keytab also holds, not at all. Catches a step whose
// address, transport or service is dropped on its way through SPNEGO.
func TestSPNEGOHandsSignInItsStep(t *testing.T) {
	const cifs, nfs = "cifs/nas.test", "nfs/nas.test"
	realm := identitytest.NewRealm(realmName, cifs, nfs)
	f := &fixture{svc: memory.WithLogons(t, realm.Keytab(), password), realm: realm}
	for _, tc := range []struct {
		name    string
		service string
		from    []netip.Addr
		ok      bool
	}{
		{"from anywhere", cifs, nil, true},
		{"from the client's address", cifs, []netip.Addr{smbStep.Client}, true},
		{"from another address", cifs, []netip.Addr{smbStep.Client.Next()}, false},
		{"from an IPv6 address the client doesn't have", cifs, []netip.Addr{netip.MustParseAddr("2001:db8::1")}, false},
		{"for NFS", nfs, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.service = tc.service
			k, _ := f.initiator(t, identitytest.TicketOpts{Client: "admin", Addresses: tc.from})
			m := gss.SPNEGO(f.svc, smbStep, rand.Reader)
			_, done, err := m.Step(t.Context(), encoded(t, gsstest.NegToken{Mechs: krb5First, Token: firstToken(t, k)}))
			if done != tc.ok || errors.Is(err, vfs.ErrLogonFailure) == tc.ok || (m.Context() != nil) != tc.ok {
				t.Errorf("Step = done %v, %v, with context %+v; want it signed in: %v", done, err, m.Context(), tc.ok)
			}
		})
	}
}

// A client that asks for no mutual authentication gets no AP-REP, and the reply
// that completes its sign-in has no token. Catches an empty token sent for one.
func TestSPNEGOAnswersNoTokenWithoutMutual(t *testing.T) {
	f := newSMBFixture(t)
	k, _ := f.initiator(t, identitytest.TicketOpts{Client: "admin", NoMutual: true})
	m := gss.SPNEGO(f.svc, smbStep, rand.Reader)
	out, done, err := m.Step(t.Context(), encoded(t, gsstest.NegToken{Mechs: krb5First, Token: firstToken(t, k)}))
	if err != nil || !done {
		t.Fatalf("Step = done %v, %v; want done", done, err)
	}
	rep, err := gsstest.ParseNegToken(out)
	if err != nil {
		t.Fatal(err)
	}
	if rep.State != gsstest.StateCompleted || rep.Token != nil || len(m.Context().Keys.APRep) != 0 {
		t.Errorf("the reply = %+v beside the AP-REP %x, want it completed with neither", rep, m.Context().Keys.APRep)
	}
}
