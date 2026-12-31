package memory

import (
	"bytes"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jcmturner/gokrb5/v8/iana/etypeID"
	"github.com/jcmturner/gokrb5/v8/types"

	"github.com/cubbit/dittofs/pkg/auth/sid"
	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// Realm is a test Kerberos realm whose keytab a Service holds, which mints
// the AP-REQs a client of that service presents, so a test of an adapter,
// which may not import the identity component, signs in for real.
type Realm struct {
	r *identitytest.Realm

	mu    sync.Mutex
	cusec int
}

// WithRealm is WithKeytab over a fresh realm named name holding a key for
// each service name, such as "nfs/nas.test", and the realm.
func WithRealm(t *testing.T, name string, services ...string) (*Service, *Realm) {
	t.Helper()
	r := identitytest.NewRealm(name, services...)
	return WithKeytab(t, r.Keytab()), &Realm{r: r}
}

// Ticket is what an AP-REQ the realm mints carries.
type Ticket struct {
	Client  string    // the client name, components split on "/": "admin" is the share's administrator
	Service string    // the service name the ticket is for
	End     time.Time // the ticket's end
	WeakKey bool      // the ticket is under RC4, a key no keytab holds
	UserSID string    // the user its PAC names, as AddDomainUser does; no PAC with none
	Groups  uint32    // how many groups of the user's domain the PAC names
}

// APReq is an AP-REQ carrying a ticket as tk says, issued at the identity
// clock's time, its authenticator's microseconds new to the replay cache,
// and the ticket's session key, which an initiator takes.
func (r *Realm) APReq(tk Ticket) (apReq []byte, session types.EncryptionKey) {
	r.mu.Lock()
	r.cusec++
	cusec := r.cusec
	r.mu.Unlock()
	o := identitytest.TicketOpts{
		Client: tk.Client, Service: tk.Service, End: tk.End, Now: time.Unix(0, 0), Cusec: cusec,
		Session: identitytest.NewKey(etypeID.AES256_CTS_HMAC_SHA1_96),
	}
	if tk.WeakKey {
		o.Etype = etypeID.RC4_HMAC
	}
	if tk.UserSID != "" {
		o.PAC = r.pac(tk, o.Now)
	}
	return r.r.Ticket(o), o.Session
}

// pac is the PAC of tk's user, in a ticket issued at now.
func (r *Realm) pac(tk Ticket, now time.Time) []byte {
	i := strings.LastIndex(tk.UserSID, "-")
	rid, err := strconv.ParseUint(tk.UserSID[i+1:], 10, 32)
	if err != nil {
		panic(err)
	}
	logon := identitytest.LogonInfo{Name: tk.Client, Domain: "TEST", DomainSID: tk.UserSID[:i], UserRID: uint32(rid)}
	for g := range tk.Groups {
		logon.Groups = append(logon.Groups, identitytest.GroupRID{RID: 2000 + g, Attributes: 0x07}) // mandatory, default and enabled
	}
	return r.r.PAC(identitytest.PACOpts{Service: tk.Service, Client: tk.Client, AuthTime: now, Logon: []identitytest.LogonInfo{logon}})
}

// AddKerberosUser adds a user record called name holding the Kerberos name
// krb, such as "carol@TEST.REALM", and answers its principal.
func (s *Service) AddKerberosUser(t *testing.T, name, krb string) vfs.Principal {
	t.Helper()
	return s.addKerberos(t, name, entity.ProtocolID{Scheme: entity.SchemeKerberos, Value: krb})
}

// AddDomainUser is AddKerberosUser for a user whose tickets carry a PAC, as a
// domain controller's do, which must name it by userSID, "S-1-5-21-1-2-3-1105".
func (s *Service) AddDomainUser(t *testing.T, name, krb, userSID string) vfs.Principal {
	t.Helper()
	parsed, err := sid.ParseSIDString(userSID)
	must(t, err)
	var linked bytes.Buffer
	sid.EncodeSID(&linked, parsed)
	return s.addKerberos(t, name, entity.ProtocolID{Scheme: entity.SchemeKerberos, Value: krb, Linked: linked.String()})
}

func (s *Service) addKerberos(t *testing.T, name string, krb entity.ProtocolID) vfs.Principal {
	t.Helper()
	u := entity.User{Principal: entity.NewUser(), Name: name, IDs: entity.ProtocolIDs{krb}}
	_, err := s.Store.Store.ControlPlane().PutUser(t.Context(), u, 0, entity.Alloc{})
	must(t, err)
	return u.Principal
}

// MoveKerberosName takes the Kerberos name krb off the record of from and
// adds a user record called to holding it, whose principal it answers.
func (s *Service) MoveKerberosName(t *testing.T, from vfs.Principal, krb, to string) vfs.Principal {
	t.Helper()
	cp := s.Store.Store.ControlPlane()
	u, err := s.Store.Store.Principals().User(t.Context(), from)
	must(t, err)
	gen := u.Generation
	u.IDs = nil
	_, err = cp.PutUser(t.Context(), u, gen, entity.Alloc{})
	must(t, err)
	return s.AddKerberosUser(t, to, krb)
}

// Anonymous is the principal the share's callers act as when nothing maps
// them, a machine principal's calls among them.
func (s *Service) Anonymous(t *testing.T) vfs.Principal {
	t.Helper()
	p, err := s.Store.Store.ControlPlane().ExportPolicy(t.Context(), s.Store.Share.ID)
	must(t, err)
	return p.Anonymous
}

// OpenToEveryone grants everyone writes to the share and makes its root
// writable by all, so a caller acting as the anonymous principal creates
// files there.
func (s *Service) OpenToEveryone(t *testing.T) {
	t.Helper()
	_, err := s.Store.Store.ControlPlane().SetGrant(t.Context(), entity.ShareGrant{Share: s.Store.Share.ID, Principal: entity.Everyone, Access: entity.AccessReadWrite}, 0)
	must(t, err)
	_, err = s.SetAttr(t.Context(), s.Admin(), vfs.Target{H: s.Store.Root}, vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o777)})
	must(t, err)
}
