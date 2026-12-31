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

	"github.com/cubbit/dittofs/internal/adapter/gss/gsstest"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/sim"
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

	treeFixed  = 8 // TREE_CONNECT's request before its path (2.2.9)
	treePathAt = 4 // PathOffset, then PathLength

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
	port := m.h.Node().SMBPort()
	if port == 0 {
		t.Fatalf("SMB serves on no port; refused: %+v", m.h.Node().Refused())
	}
	return m, netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), port)
}

// smbSession is one connection of a client and the session it asked for.
//
// ponytail: it speaks 2.1 alone and sends one request at a time, what an NTLM
// sign-in and a tree connect need. Replace it with a scripted SMB client shared
// with the adapter's own tests once adaptertest has one.
type smbSession struct {
	conn    net.Conn
	next    uint64           // the next request's message ID
	session uint64           // the ID the server's last SESSION_SETUP reply named
	signer  *protocol.Signer // nil until signed in
}

// ntlmSession connects to addr and signs user of domain in with password over
// NTLMv2. It returns the client, holding the session ID the server gave it
// whether or not the sign-in succeeded, and the last SESSION_SETUP's status.
func ntlmSession(t *testing.T, addr netip.AddrPort, user, domain, password string) (*smbSession, uint32) {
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

	init := gsstest.NTLM(user, password, domain)
	var token []byte
	for {
		if token, _, err = init.Step(t.Context(), token); err != nil {
			t.Fatalf("%s's NTLM initiator: %v", user, err)
		}
		req := make([]byte, setupFixed)
		binary.LittleEndian.PutUint16(req, setupFixed+smbVariable)
		req[setupSecurityMode] = smbSigningEnabled
		binary.LittleEndian.PutUint16(req[setupTokenAt:], wire.HeaderLen+setupFixed)
		binary.LittleEndian.PutUint16(req[setupTokenAt+smbLengthAfter:], uint16(len(token)))
		status, msg := c.ask(t, wire.CommandSessionSetup, append(req, token...))
		switch status {
		case wire.StatusMoreProcessingRequired:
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
			continue
		case smbStatusOK:
			c.signer = protocol.NewSessionKey(init.Context().Keys.Session).
				Signer(protocol.NewNegotiated(wire.Dialect210, protocol.Client{}, nil, nil), protocol.Preauth{})
		}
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
	status, _ := c.ask(t, wire.CommandTreeConnect, append(req, path...))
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
