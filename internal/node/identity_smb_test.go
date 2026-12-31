package node_test

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/jcmturner/gokrb5/v8/iana/etypeID"

	"github.com/cubbit/dittofs/internal/adapter/gss/gsstest"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/identity/directory"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The fields these rows write and read of an SMB2 header (MS-SMB2 2.2.1.2),
// by offset, and of the bodies after it, from the body's start.
const (
	smbStructureSizeAt = 4
	smbCreditChargeAt  = 6
	smbCommandAt       = 12
	smbCreditsAt       = 14
	smbMessageIDAt     = 24

	negotiateSize           = 36 // NEGOTIATE's fixed part, its StructureSize too (2.2.3)
	negotiateDialectCountAt = 2
	negotiateSecurityModeAt = 4
	negotiateClientGUIDAt   = 12

	setupFixed        = 24 // SESSION_SETUP's request before its token (2.2.5)
	setupSecurityMode = 3
	setupTokenAt      = 12 // SecurityBufferOffset, then SecurityBufferLength
	setupReplyTokenAt = 4  // the same two of its response (2.2.6)
	setupReplyFixed   = 8  // that response before its token

	treeFixed      = 8  // TREE_CONNECT's request before its path (2.2.9)
	treePathAt     = 4  // PathOffset, then PathLength
	treeAccessAt   = 12 // MaximalAccess of its response (2.2.10)
	treeReplyFixed = 16 // that response

	smbReadData  = 0x1 // FILE_READ_DATA and FILE_WRITE_DATA of an access mask (2.2.13.1.1)
	smbWriteData = 0x2

	smbLengthAfter    = 2 // from an offset field to the length that follows it
	smbVariable       = 1 // what a StructureSize counts of a variable part
	smbSigningEnabled = 1 // SecurityMode
	smbCreditsAsked   = 8 // more than the requests a row sends at once
	smbStatusOK       = 0 // STATUS_SUCCESS
)

// smbWait bounds a client's whole exchange with the node.
const smbWait = 30 * time.Second

// newSMBNode is newMachine serving SMB on loopback, at the address it returns,
// with a local user alice whose password is alicePW, set through the API. The
// directory holds a CORP\alice of its own, so alice with no domain is the
// local one.
func newSMBNode(t *testing.T) (*machine, netip.AddrPort) {
	t.Helper()
	m := newMachine(t, false)
	s := &authNode{h: m.h}
	s.addr, _ = m.h.Node().Addrs()
	alice, _ := s.createUser(t, "", `{"spec":{"name":"alice","uid":5001}}`, "k-alice")
	if r := s.setPassword(t, "", alice, alicePW); r.status != http.StatusOK {
		t.Fatalf("alice's :set-password: answered %d %s, want 200", r.status, r.body)
	}
	writeRows(t, m.h, adapterRows("adapters.smb", true, 0))
	return m, smbAt(t, m.h)
}

// smbAt is nfsAt for SMB.
func smbAt(t *testing.T, h *nodetest.Harness) netip.AddrPort {
	t.Helper()
	port := h.Node().SMBPort()
	if port == 0 {
		t.Fatalf("SMB serves on no port; refused: %+v", h.Node().Refused())
	}
	return netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), port)
}

// smbSession is one connection of a client and the session it asked for.
//
// ponytail: it speaks 2.1 alone and sends one request at a time, what a
// sign-in and a tree connect need. Replace it with a scripted SMB client shared
// with the adapter's own tests once adaptertest has one.
type smbSession struct {
	conn    net.Conn
	next    uint64           // the next request's message ID
	session uint64           // the ID the server's last SESSION_SETUP reply named
	signer  *protocol.Signer // nil until signed in
	access  uint32           // the MaximalAccess the last TREE_CONNECT answered, 0 for a refused one
}

// ntlmSession is newSMBSession for user of domain with password over NTLMv2.
func ntlmSession(t *testing.T, addr netip.AddrPort, user, domain, password string) (*smbSession, uint32) {
	t.Helper()
	return newSMBSession(t, addr, user, gsstest.NTLM(user, password, domain))
}

// newSMBSession connects to addr and signs user in with init. It returns the
// client, holding the session ID the server gave it whether or not the sign-in
// succeeded, and the last SESSION_SETUP's status.
func newSMBSession(t *testing.T, addr netip.AddrPort, user string, init gsstest.Initiator) (*smbSession, uint32) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr.String(), smbWait)
	if err != nil {
		t.Fatalf("dial the node's SMB port: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(smbWait)); err != nil {
		t.Fatal(err)
	}
	c := &smbSession{conn: conn}

	neg := make([]byte, negotiateSize)
	binary.LittleEndian.PutUint16(neg, negotiateSize)
	binary.LittleEndian.PutUint16(neg[negotiateDialectCountAt:], 1)
	binary.LittleEndian.PutUint16(neg[negotiateSecurityModeAt:], smbSigningEnabled)
	copy(neg[negotiateClientGUIDAt:], "a client's GUID.")
	if status, _ := c.ask(t, wire.CommandNegotiate, binary.LittleEndian.AppendUint16(neg, wire.Dialect210)); status != smbStatusOK {
		t.Fatalf("NEGOTIATE of 2.1: status %#x, want success", status)
	}

	var token []byte
	for {
		if token, _, err = init.Step(t.Context(), token); err != nil {
			t.Fatalf("%s's initiator: %v", user, err)
		}
		req := make([]byte, setupFixed)
		binary.LittleEndian.PutUint16(req, setupFixed+smbVariable)
		req[setupSecurityMode] = smbSigningEnabled
		binary.LittleEndian.PutUint16(req[setupTokenAt:], wire.HeaderLen+setupFixed)
		binary.LittleEndian.PutUint16(req[setupTokenAt+smbLengthAfter:], uint16(len(token)))
		status, msg := c.ask(t, wire.CommandSessionSetup, append(req, token...))
		if status != smbStatusOK && status != wire.StatusMoreProcessingRequired {
			return c, status
		}
		c.session = (*wire.Header)(msg).SessionID()
		at := msg[wire.HeaderLen:]
		if len(at) < setupReplyFixed {
			t.Fatalf("a SESSION_SETUP reply of %d bytes, want %d or more", len(msg), wire.HeaderLen+setupReplyFixed)
		}
		from := int(binary.LittleEndian.Uint16(at[setupReplyTokenAt:]))
		to := from + int(binary.LittleEndian.Uint16(at[setupReplyTokenAt+smbLengthAfter:]))
		if to > len(msg) {
			t.Fatalf("a SESSION_SETUP reply of %d bytes says its token ends at %d", len(msg), to)
		}
		token = msg[from:to]
		if status == wire.StatusMoreProcessingRequired {
			continue
		}
		if len(token) > 0 { // SPNEGO's last, which the initiator's context waits for
			if _, done, err := init.Step(t.Context(), token); err != nil || !done {
				t.Fatalf("%s's initiator on the last token: done %v, %v", user, done, err)
			}
		}
		c.signer = protocol.NewSessionKey(init.Context().Keys.Session).
			Signer(protocol.NewNegotiated(wire.Dialect210, protocol.Client{}, nil, nil), protocol.Preauth{})
		return c, status
	}
}

// treeConnect sends a TREE_CONNECT to share under the client's session ID,
// signed if it signed in, and returns its status.
func (c *smbSession) treeConnect(t *testing.T, share string) uint32 {
	t.Helper()
	var path []byte
	for _, u := range utf16.Encode([]rune(`\\nas\` + share)) {
		path = binary.LittleEndian.AppendUint16(path, u)
	}
	req := make([]byte, treeFixed)
	binary.LittleEndian.PutUint16(req, treeFixed+smbVariable)
	binary.LittleEndian.PutUint16(req[treePathAt:], wire.HeaderLen+treeFixed)
	binary.LittleEndian.PutUint16(req[treePathAt+smbLengthAfter:], uint16(len(path)))
	status, msg := c.ask(t, wire.CommandTreeConnect, append(req, path...))
	c.access = 0
	if status == smbStatusOK {
		if len(msg) < wire.HeaderLen+treeReplyFixed {
			t.Fatalf("a TREE_CONNECT reply of %d bytes, want %d", len(msg), wire.HeaderLen+treeReplyFixed)
		}
		c.access = binary.LittleEndian.Uint32(msg[wire.HeaderLen+treeAccessAt:])
	}
	return status
}

// ask sends a request of command and body and returns its reply's status and
// the whole reply, its header first.
func (c *smbSession) ask(t *testing.T, command uint16, body []byte) (uint32, []byte) {
	t.Helper()
	msg := make([]byte, wire.HeaderLen, wire.HeaderLen+len(body))
	copy(msg, "\xfeSMB")
	binary.LittleEndian.PutUint16(msg[smbStructureSizeAt:], wire.HeaderLen)
	binary.LittleEndian.PutUint16(msg[smbCreditChargeAt:], 1)
	binary.LittleEndian.PutUint16(msg[smbCommandAt:], command)
	binary.LittleEndian.PutUint16(msg[smbCreditsAt:], smbCreditsAsked)
	binary.LittleEndian.PutUint64(msg[smbMessageIDAt:], c.next)
	(*wire.Header)(msg).SetSessionID(c.session)
	msg = append(msg, body...)
	if c.signer != nil {
		c.signer.Sign(msg)
	}
	if _, err := c.conn.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(msg))), msg...)); err != nil {
		t.Fatalf("send command %#x: %v", command, err)
	}
	record := make([]byte, wire.FrameHeaderLen)
	if _, err := io.ReadFull(c.conn, record); err != nil {
		t.Fatalf("command %#x's reply: %v", command, err)
	}
	reply := make([]byte, binary.BigEndian.Uint32(record))
	if _, err := io.ReadFull(c.conn, reply); err != nil {
		t.Fatalf("command %#x's reply of %d bytes: %v", command, len(reply), err)
	}
	if len(reply) < wire.HeaderLen || (*wire.Header)(reply).MessageID() != c.next {
		t.Fatalf("command %#x under message ID %d is answered % x, want its reply", command, c.next, reply)
	}
	c.next++
	return (*wire.Header)(reply).Status(), reply
}

// RFC 18 section 10's "no map to guest" over SMB on the composed node: alice,
// with her right password while the store fails the read of her NT hash, is
// answered STATUS_LOGON_FAILURE, and the session ID her sign-in was given
// reaches nothing, IPC$ included, which a guest's or an anonymous session
// would connect to. The same sign-in once the store answers connects.
// Catches a store error answered with a guest or an anonymous session
// anywhere between SignIn and the session table.
func TestSMBStoreErrorLeavesNoSession(t *testing.T) {
	m, addr := newSMBNode(t)
	alice, found, err := m.h.Store().ControlPlane().UserNamed(t.Context(), "alice")
	if err != nil || !found {
		t.Fatalf("read alice: found %v, %v", found, err)
	}
	fails, err := sim.NewSchedule(1, nil, sim.Rule{
		Op: kvtest.OpBefore, Key: keys.Describe(keys.ID([]byte{keys.KindSEC}, alice.NTHash[:])) + "*",
		Action: sim.FaultAction{Err: errors.New("the NT hash could not be read")},
	})
	if err != nil {
		t.Fatal(err)
	}

	m.kv.SetFault(fails)
	c, status := ntlmSession(t, addr, "alice", "", alicePW)
	m.kv.SetFault(nil)
	if status != wire.StatusLogonFailure {
		t.Errorf("alice's sign-in while her NT hash cannot be read: status %#x, want STATUS_LOGON_FAILURE %#x", status, uint32(wire.StatusLogonFailure))
	}
	if c.session == 0 {
		t.Fatal("alice's first SESSION_SETUP leg named no session, so the next request would test nothing")
	}
	if got := c.treeConnect(t, "IPC$"); got != wire.StatusUserSessionDeleted {
		t.Errorf("TREE_CONNECT to IPC$ under the failed sign-in's session ID: status %#x, want STATUS_USER_SESSION_DELETED %#x", got, uint32(wire.StatusUserSessionDeleted))
	}

	c, status = ntlmSession(t, addr, "alice", "", alicePW)
	if status != smbStatusOK {
		t.Fatalf("alice's sign-in once the store answers: status %#x, want success", status)
	}
	if got := c.treeConnect(t, "IPC$"); got != smbStatusOK {
		t.Errorf("TREE_CONNECT to IPC$ on alice's session: status %#x, want success", got)
	}
}

const (
	localRealm = "LOCAL.EXAMPLE" // the keytab's realm that is not the directory's
	pacBobRID  = pacAliceRID + 1

	keytabVersionLen = 2 // the version a keytab file starts with, before its entries
)

// smbKrbNode is a krbNode serving SMB on loopback too. Its identity.keytab holds
// two realms: krbRealm, the directory's, where a ticket must carry a PAC, and
// local.
type smbKrbNode struct {
	*krbNode
	local *identitytest.Realm
	smb   netip.AddrPort
}

// newSMBKrbNode starts the node, its directory holding seedPAC's alice and
// Finance, and bob.
func newSMBKrbNode(t *testing.T) *smbKrbNode {
	t.Helper()
	corp, local := identitytest.NewRealm(krbRealm, machineSvc), identitytest.NewRealm(localRealm, machineSvc)
	n := newIDNodeKeytab(t, func(d *identitytest.Directory) {
		seedPAC(t, d)
		bob := uidNumber(5001)
		bob["objectSid"] = [][]byte{directory.WithRID(d.DomainSID(), pacBobRID)}
		d.AddUser(t, "bob", bob)
	}, append(corp.Keytab(), local.Keytab()[keytabVersionLen:]...))
	writeRows(t, n.h, adapterRows("adapters.smb", true, 0))
	return &smbKrbNode{krbNode: &krbNode{idNode: n, realm: corp}, local: local, smb: smbAt(t, n.h)}
}

// kerberosSession signs client in over SPNEGO with a ticket of realm for the
// node's cifs service, carrying a PAC whose logon information is logon, or none
// for nil.
func (n *smbKrbNode) kerberosSession(t *testing.T, realm *identitytest.Realm, client string, logon *identitytest.LogonInfo) *smbSession {
	t.Helper()
	o := identitytest.TicketOpts{Client: client, Service: machineSvc, Now: n.h.Clock().Now(), Session: identitytest.NewKey(etypeID.AES256_CTS_HMAC_SHA1_96)}
	if logon != nil {
		o.PAC = realm.PAC(identitytest.PACOpts{Service: machineSvc, Client: client, AuthTime: o.Now, Logon: []identitytest.LogonInfo{*logon}})
	}
	krb, err := gsstest.Kerberos(realm.Ticket(o), o.Session)
	if err != nil {
		t.Fatal(err)
	}
	c, status := newSMBSession(t, n.smb, client, gsstest.SPNEGO(gsstest.Offer{OID: gsstest.OIDKerberos, Mechanism: krb}))
	if status != smbStatusOK {
		t.Fatalf("%s's sign-in with a ticket of %s: status %#x, want success", client, realm.Name, status)
	}
	return c
}

// wantAccess connects c to the node's share, and wants the MaximalAccess
// answered, c's rights at the share's root, to hold the data rights want alone.
func (n *smbKrbNode) wantAccess(t *testing.T, c *smbSession, want uint32, who string) {
	t.Helper()
	if status := c.treeConnect(t, n.share.Name); status != smbStatusOK {
		t.Fatalf("%s: TREE_CONNECT's status %#x, want success", who, status)
	}
	if got := c.access & (smbReadData | smbWriteData); got != want {
		t.Errorf("%s: the data rights at the share's root %#x, want %#x", who, got, want)
	}
}

// rootACL gives the share's root an ACL of entries alone.
func (n *smbKrbNode) rootACL(t *testing.T, entries ...entity.ACE) {
	t.Helper()
	if _, err := n.h.Node().Service().SetACL(t.Context(), rootCall(), vfs.Target{H: n.root}, entity.ACL{Entries: entries}); err != nil {
		t.Fatalf("set the root's ACL: %v", err)
	}
}

// Two realms share the node's one keytab, and each has an alice: the
// directory's, in krbRealm, and a local user's, in the realm the directory does
// not hold, whose ticket carries no PAC. Each signs in over SMB and has at the
// share's root the rights its ACL gives her and not the other. Catches a
// ticket's realm dropped between the keytab and the principal, which would make
// one of them the other.
func TestSMBKerberosSessionsOfTwoRealms(t *testing.T) {
	n := newSMBKrbNode(t)
	local := entity.User{Principal: entity.NewUser(), Name: "alice", IDs: entity.ProtocolIDs{{Scheme: entity.SchemeUID, Value: "60010"}}}
	if _, err := n.h.Store().ControlPlane().PutUser(t.Context(), local, 0, entity.Alloc{RID: true}); err != nil {
		t.Fatalf("write the local alice: %v", err)
	}
	n.rootACL(t,
		entity.ACE{Type: entity.ACEAllow, Mask: entity.ReadData, Who: n.find(t, "alice")},
		entity.ACE{Type: entity.ACEAllow, Mask: entity.WriteData, Who: local.Principal})
	caughtUp(t, n.h)

	n.wantAccess(t, n.kerberosSession(t, n.realm, "alice", n.pacLogon(t)), smbReadData, "the directory's alice, whom the root's ACL lets read")
	n.wantAccess(t, n.kerberosSession(t, n.local, "alice", nil), smbWriteData, "the local alice, whom the root's ACL lets write")
}

// RFC 18 section 10's "squash drops SIDs" over SMB on the composed node, at the
// share's root: alice's ticket carries a PAC listing Finance, a group the
// directory does not put her in, and the root's ACL lets Finance read and
// everyone write. The rights her TREE_CONNECT answers hold both with Squash
// none, so the PAC's SID reached the file decision, and on a fresh session with
// Squash all everyone's alone. Catches a PAC's SIDs dropped before the file
// decision, or kept by a squash.
func TestSMBSquashDropsSIDs(t *testing.T) {
	n := newSMBKrbNode(t)
	n.rootACL(t,
		entity.ACE{Type: entity.ACEAllow, Mask: entity.ReadData, Who: n.find(t, "Finance")},
		entity.ACE{Type: entity.ACEAllow, Mask: entity.WriteData, Who: entity.Everyone})
	caughtUp(t, n.h)
	logon := n.pacLogon(t, seGroupMember)

	n.wantAccess(t, n.kerberosSession(t, n.realm, "alice", logon), smbReadData|smbWriteData, "alice, Finance by her PAC, with Squash none")
	n.policy(t, func(p *entity.ExportPolicy) { p.Squash = entity.SquashAll })
	n.wantAccess(t, n.kerberosSession(t, n.realm, "alice", logon), smbWriteData, "alice, Finance by her PAC, with Squash all")
}

// RFC 18 section 10's "squash order follows the proof", its Kerberos half, over
// SMB on the composed node, at the share: Squash all, alice granted read-write,
// bob none and everyone read. The root's ACL lets the anonymous principal alone
// read and write, so the rights alice's TREE_CONNECT answers hold both only if
// her own grant admits the write and the squash makes her that principal. Bob's
// TREE_CONNECT is STATUS_ACCESS_DENIED though everyone may read. Catches a
// proven principal's grant ignored on a squashed share, her own principal kept
// for files, and none read as no grant.
func TestSMBSquashOrderFollowsTheProof(t *testing.T) {
	n := newSMBKrbNode(t)
	n.rootACL(t, entity.ACE{Type: entity.ACEAllow, Mask: entity.ReadData | entity.WriteData, Who: entity.AnonymousPrincipal})
	n.grant(t, map[entity.Principal]entity.ShareAccess{
		entity.Everyone:    entity.AccessRead,
		n.find(t, "alice"): entity.AccessReadWrite,
		n.find(t, "bob"):   entity.AccessNone,
	})
	n.policy(t, func(p *entity.ExportPolicy) { p.Squash = entity.SquashAll })

	logon := n.pacLogon(t)
	n.wantAccess(t, n.kerberosSession(t, n.realm, "alice", logon), smbReadData|smbWriteData, "alice, granted read-write, with Squash all")

	logon.Name, logon.UserRID = "bob", pacBobRID
	if status := n.kerberosSession(t, n.realm, "bob", logon).treeConnect(t, n.share.Name); status != wire.StatusAccessDenied {
		t.Errorf("bob, granted none, connecting to a share everyone may read: status %#x, want STATUS_ACCESS_DENIED %#x", status, uint32(wire.StatusAccessDenied))
	}
}
