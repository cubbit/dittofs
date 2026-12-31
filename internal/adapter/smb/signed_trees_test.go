package smb_test

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"net"
	"net/netip"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/gss/gsstest"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// Fields of an SMB2 header (MS-SMB2 2.2.1.2), of a NEGOTIATE request's body
// (2.2.3) and of its response's (2.2.4).
const (
	messageIDAt = 24
	treeIDAt    = 36
	sessionIDAt = 40
	signatureAt = 48

	askedCapabilitiesAt = headerLen + 8
	capEncryption       = 0x40 // SMB2_GLOBAL_CAP_ENCRYPTION

	securityModeAt  = 2
	signingRequired = 0x02 // SMB2_NEGOTIATE_SIGNING_REQUIRED
)

const statusNetworkNameDeleted = 0xC00000C9 // STATUS_NETWORK_NAME_DELETED

// shareEncrypts is SMB2_SHAREFLAG_ENCRYPT_DATA (MS-SMB2 2.2.10).
const shareEncrypts = 0x00008000

// The transform header in front of an encrypted message (MS-SMB2 2.2.41). What
// lies past its signature is authenticated with the message.
const (
	transformSignatureAt = 4
	transformNonceAt     = 20
	transformSizeAt      = 36
	transformFlagsAt     = 42
	transformSessionAt   = 44
	transformLen         = 52

	transformEncrypted = 1
)

const (
	aes128GCM    = 2 // MS-SMB2 2.2.3.1.2
	aes128KeyLen = 16
)

var treeDisconnect = message{cmdTreeDisconnect, []byte{4, 0, 0, 0}} // MS-SMB2 2.2.11

// shareFlags is a TREE_CONNECT response's ShareFlags (MS-SMB2 2.2.10).
func shareFlags(r reply) uint32 {
	const at = 4
	return binary.LittleEndian.Uint32(r.body[at:])
}

// treeOf is the tree a reply in the sync form names.
func treeOf(r reply) uint32 { return binary.LittleEndian.Uint32(r.msg[treeIDAt:]) }

// on is c's request of m on tree, 0 for none.
func (c *client) on(tree uint32, m message) []byte {
	msg := c.asks(m.cmd, 0, 0, m.body...)
	binary.LittleEndian.PutUint32(msg[treeIDAt:], tree)
	return msg
}

// signs is msg, signed with c's key where its session has one.
func (c *client) signs(msg []byte) []byte {
	if c.by != nil {
		c.by.Sign(msg)
	}
	return msg
}

// one sends msg and returns its one reply, which has to come in the clear under
// msg's message ID.
func (c *client) one(t *testing.T, msg []byte) reply {
	t.Helper()
	send(t, c, msg)
	rs := recv(t, c)
	if id := binary.LittleEndian.Uint64(msg[messageIDAt:]); len(rs) != 1 || rs[0].id != id {
		t.Fatalf("message ID %d was answered %+v, want one reply", id, rs)
	}
	return rs[0]
}

// taped is a connection that keeps what crossed it, in the order it did.
type taped struct {
	net.Conn
	tape []byte
}

func (c *taped) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.tape = append(c.tape, b[:n]...)
	return n, err
}

func (c *taped) Write(b []byte) (int, error) {
	c.tape = append(c.tape, b...)
	return c.Conn.Write(b)
}

// sealing is a client signed in on 3.1.1 that can encrypt too. It encrypts by
// code of its own, written from MS-SMB2 3.1.4.2 and 3.1.4.3, as a Sealer does so
// from the server's end alone.
type sealing struct {
	*client
	toServer, toClient cipher.AEAD
	sent               uint64
}

// offering is a captured 3.1.1 NEGOTIATE whose list of ciphers, four of them (MS-SMB2
// 2.2.3.1.2), names cipher first and then three that do not exist.
func offering(t *testing.T, cipher uint16) []byte {
	t.Helper()
	msg := signingCMAC(t, captured(t, "samba-session-negotiate311-request"))
	was := []byte{4, 0, 2, 0, 1, 0, 4, 0, 3, 0} // the count, then the ciphers
	if bytes.Count(msg, was) != 1 {
		t.Fatal("the captured NEGOTIATE names other ciphers")
	}
	now := binary.LittleEndian.AppendUint16([]byte{4, 0}, cipher)
	return bytes.Replace(msg, was, append(now, 0xf1, 0, 0xf2, 0, 0xf3, 0), 1)
}

// seals signs a client in as the administrator on a new connection to a, and
// derives the keys of AES-128-GCM, the one cipher it offers.
func seals(t *testing.T, a netip.AddrPort) *sealing {
	t.Helper()
	const creditRequestAt, credits, directTCPLen = 14, 128, 4
	msg := offering(t, aes128GCM)
	binary.LittleEndian.PutUint16(msg[creditRequestAt:], credits)
	tape := &taped{Conn: dial(t, a)}
	c := &client{Conn: tape, id: 1}
	r := negotiated(t, tape, msg)
	c.n = protocol.NewNegotiated(revision(r), protocol.Client{}, nil, []protocol.SigningAlg{protocol.SigningAESCMAC})
	c.hash = c.hash.Add(msg).Add(r.msg)
	init := wrapped(bare())
	if r := c.signsIn(t, init); r.status != statusOK {
		t.Fatalf("the sign-in was answered %+v, want a success", r)
	}

	// The keys derive from every message up to the last request, so not from the
	// reply that ends the tape.
	var records [][]byte
	for rest := tape.tape; len(rest) > 0; {
		n := directTCPLen + int(binary.BigEndian.Uint32(rest))
		records, rest = append(records, rest[directTCPLen:n]), rest[n:]
	}
	var hash [sha512.Size]byte
	for _, m := range records[:len(records)-1] {
		hash = sha512.Sum512(slices.Concat(hash[:], m))
	}
	key := func(label string) cipher.AEAD {
		h := hmac.New(sha256.New, init.Context().Keys.Session)
		h.Write([]byte{0, 0, 0, 1}) // the counter
		h.Write([]byte(label + "\x00\x00"))
		h.Write(hash[:])
		h.Write([]byte{0, 0, 0, aes128KeyLen * 8}) // the key's length in bits
		block, err := aes.NewCipher(h.Sum(nil)[:aes128KeyLen])
		if err != nil {
			t.Fatalf("the key of %s: %v", label, err)
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			t.Fatalf("the cipher of %s: %v", label, err)
		}
		return gcm
	}
	return &sealing{client: c, toServer: key("SMBC2SCipherKey"), toClient: key("SMBS2CCipherKey")}
}

// sealed sends msg encrypted and returns the replies, which have to come
// encrypted in one record.
func (c *sealing) sealed(t *testing.T, msg []byte) []reply {
	t.Helper()
	b := make([]byte, transformLen, transformLen+len(msg)+c.toServer.Overhead())
	copy(b, "\xfdSMB")
	c.sent++
	binary.LittleEndian.PutUint64(b[transformNonceAt:], c.sent)
	binary.LittleEndian.PutUint32(b[transformSizeAt:], uint32(len(msg))) //nolint:gosec // a test's message, of a few hundred bytes
	binary.LittleEndian.PutUint16(b[transformFlagsAt:], transformEncrypted)
	binary.LittleEndian.PutUint64(b[transformSessionAt:], c.session)
	nonce := b[transformNonceAt:][:c.toServer.NonceSize()]
	text := c.toServer.Seal(nil, nonce, msg, b[transformNonceAt:])
	copy(b[transformSignatureAt:], text[len(msg):])
	send(t, c, append(b, text[:len(msg)]...))
	return c.opens(t)
}

// opens reads one record, which has to be encrypted, and returns the replies in it.
func (c *sealing) opens(t *testing.T) []reply {
	t.Helper()
	rec := record(t, c)
	if len(rec) < transformLen || string(rec[:4]) != "\xfdSMB" {
		t.Fatalf("the record % x came in the clear, want it encrypted", rec)
	}
	if id := binary.LittleEndian.Uint64(rec[transformSessionAt:]); id != c.session {
		t.Fatalf("a record encrypted for session %d, want %d", id, c.session)
	}
	head, nonce := rec[transformNonceAt:transformLen], rec[transformNonceAt:][:c.toClient.NonceSize()]
	msg, err := c.toClient.Open(nil, nonce, slices.Concat(rec[transformLen:], rec[transformSignatureAt:transformNonceAt]), head)
	if err != nil {
		t.Fatalf("a record does not open with the client's key: %v", err)
	}
	return replies(t, msg)
}

// keylessClients is a client signed in with no key of each kind, on connections
// of their own to a.
func keylessClients(t *testing.T, a netip.AddrPort) (null, guest *client) {
	t.Helper()
	nobody := gsstest.NTLM("", "", "")
	nobody.Edit = noResponse
	null, guest = on311(t, a), on311(t, a)
	if r := null.signsIn(t, nobody); r.status != statusOK || sessionFlags(r) != flagIsNull {
		t.Fatalf("a null sign-in was answered %+v, want a success flagged null", r)
	}
	if r := guest.signsIn(t, gsstest.NTLM("guest", "", "")); r.status != statusOK || sessionFlags(r) != flagIsGuest {
		t.Fatalf("a guest sign-in was answered %+v, want a success flagged guest", r)
	}
	null.by, guest.by = nil, nil // signsIn makes one of no key
	return null, guest
}

// A session with no key connects, unsigned, to IPC$ whatever it is, and a guest's
// also to a share while that admits guests and does not encrypt. Each answer
// follows the share's policy as it is at the request. Catches a null session or an
// uninvited guest that reaches data, and a guest let in once the share encrypts.
func TestTreesOfASessionWithNoKey(t *testing.T) {
	d, svc := withPassword(t)
	svc.OpenToEveryone(t) // so what refuses is the adapter, not a grant
	_, a := serve(t, d)
	null, guest := keylessClients(t, a)
	share := svc.Store.Share
	for _, c := range []struct {
		name        string
		share       string
		flags       vfs.SMBFlags
		null, guest uint32
	}{
		{"IPC$", "IPC$", 0, statusOK, statusOK},
		{"a share with no flag", share.Name, 0, statusAccessDenied, statusAccessDenied},
		{"a share for guests", share.Name, vfs.SMBGuest, statusAccessDenied, statusOK},
		{"the same once it encrypts", share.Name, vfs.SMBGuest | vfs.SMBEncrypt, statusAccessDenied, statusAccessDenied},
		{"the same once it does not", share.Name, vfs.SMBGuest, statusAccessDenied, statusOK},
	} {
		svc.SMBFlags(t, share.ID, c.flags)
		for _, k := range []struct {
			name string
			*client
			want uint32
		}{{"a null session", null, c.null}, {"a guest", guest, c.guest}} {
			r := k.one(t, k.on(0, treeConnect(c.share)))
			if r.status != k.want || r.flags&flagSigned != 0 {
				t.Errorf("%s's TREE_CONNECT to %s was answered %#x, flags %#x; want %#x, not signed", k.name, c.name, r.status, r.flags, k.want)
			}
			if r.status != statusOK {
				continue
			}
			if r := k.one(t, k.on(treeOf(r), treeDisconnect)); r.status != statusOK {
				t.Errorf("%s's TREE_DISCONNECT from %s was answered %#x, want a success", k.name, c.name, r.status)
			}
		}
	}
}

// On each dialect the server says that it requires signing, and a signed-in client
// connects a tree with a signed request alone. One not signed, or with a bit of its
// signature flipped, is STATUS_ACCESS_DENIED under its message ID, the second in a
// reply the client can check, and the next request is served. A message ID answered
// before closes the connection with nothing sent. A TREE_CONNECT on 3.1.1 is no
// exception: the check of a session that requires signing comes first (MS-SMB2
// 3.3.5.2.4), so the disconnect of 3.3.5.7 is never reached. Catches a dialect that does not
// ask for signatures, an unsigned request served, a wrong signature that goes
// unanswered, and a second reply signed under one message ID.
func TestATreeIsConnectedSigned(t *testing.T) {
	d, svc := withPassword(t)
	_, a := serve(t, d)
	connect := treeConnect(svc.Store.Share.Name)
	for _, c := range []struct {
		name string
		neg  []byte
	}{
		{"2.1", captured(t, "samba-session-negotiate210-request")},
		{"3.0", captured(t, "samba-session-negotiate300-request")},
		{"3.1.1", signingCMAC(t, captured(t, "samba-session-negotiate311-request"))},
	} {
		t.Run(c.name, func(t *testing.T) {
			if r := negotiated(t, dial(t, a), c.neg); r.body[securityModeAt]&signingRequired == 0 {
				t.Errorf("the NEGOTIATE was answered security mode %#x, want signing required", r.body[securityModeAt])
			}
			cl := negotiates(t, a, c.neg, protocol.SigningAESCMAC)
			if r := cl.signsIn(t, wrapped(bare())); r.status != statusOK {
				t.Fatalf("the sign-in was answered %+v, want a success", r)
			}
			if r := cl.one(t, cl.on(0, connect)); r.status != statusAccessDenied || r.flags&flagSigned != 0 {
				t.Errorf("an unsigned TREE_CONNECT was answered %#x, flags %#x; want STATUS_ACCESS_DENIED, not signed", r.status, r.flags)
			}
			wrong := cl.signs(cl.on(0, connect))
			wrong[signatureAt] ^= 1
			if r := cl.one(t, wrong); r.status != statusAccessDenied || !signed(cl.by, r) {
				t.Errorf("a TREE_CONNECT with a wrong signature was answered %+v, want STATUS_ACCESS_DENIED, signed", r)
			}
			r := cl.one(t, cl.signs(cl.on(0, connect)))
			if r.status != statusOK || !signed(cl.by, r) {
				t.Fatalf("a signed TREE_CONNECT was answered %+v, want a success, signed", r)
			}
			if r := cl.one(t, cl.signs(cl.on(treeOf(r), treeDisconnect))); r.status != statusOK || !signed(cl.by, r) {
				t.Errorf("a signed TREE_DISCONNECT was answered %+v, want a success, signed", r)
			}
			send(t, cl, wrong)
			if err := closed(cl); err != nil {
				t.Errorf("a wrong signature under a message ID answered before: %v", err)
			}
		})
	}
}

// A session that does not encrypt connects to a share that does, and learns so from
// a reply in the clear. A plain request on the tree is then STATUS_ACCESS_DENIED,
// encrypted, and does nothing, and an encrypted one is served. The TREE_CONNECT of
// a client that encrypts is answered encrypted. Catches the share's flag stored and
// not enforced, and a reply encrypted before its client knows it has to open it.
func TestATreeOfAnEncryptingShare(t *testing.T) {
	d, svc := withPassword(t)
	svc.SMBFlags(t, svc.Store.Share.ID, vfs.SMBEncrypt)
	_, a := serve(t, d)
	c := seals(t, a)
	connect := treeConnect(svc.Store.Share.Name)

	r := c.one(t, c.signs(c.on(0, connect)))
	if r.status != statusOK || !signed(c.by, r) || shareFlags(r)&shareEncrypts == 0 {
		t.Fatalf("a plain TREE_CONNECT was answered %+v, want a success, signed, that says the share encrypts", r)
	}
	send(t, c, c.signs(c.on(treeOf(r), treeDisconnect)))
	if rs := c.opens(t); len(rs) != 1 || rs[0].status != statusAccessDenied || rs[0].id != c.id-1 {
		t.Errorf("a plain TREE_DISCONNECT was answered %+v, want STATUS_ACCESS_DENIED", rs)
	}
	if rs := c.sealed(t, c.on(treeOf(r), treeDisconnect)); len(rs) != 1 || rs[0].status != statusOK {
		t.Errorf("an encrypted TREE_DISCONNECT was answered %+v, want a success", rs)
	}
	if rs := c.sealed(t, c.on(0, connect)); len(rs) != 1 || rs[0].status != statusOK || shareFlags(rs[0])&shareEncrypts == 0 {
		t.Errorf("an encrypted TREE_CONNECT was answered %+v, want a success that says the share encrypts", rs)
	}
}

// chained is a TREE_CONNECT to share and a TREE_DISCONNECT related to it, in one
// record, each signed over its own bytes where sign is set.
func (c *client) chained(share string, sign bool) []byte {
	m := treeConnect(share)
	body := append(m.body, make([]byte, -len(m.body)&7)...)
	first := c.asks(m.cmd, 0, uint32(headerLen+len(body)), body...) //nolint:gosec // a test's message, of a few hundred bytes
	then := c.asks(treeDisconnect.cmd, flagRelated, 0, treeDisconnect.body...)
	copy(then[treeIDAt:], bytes.Repeat([]byte{0xff}, signatureAt-treeIDAt)) // it names no tree and no session of its own
	if sign {
		c.by.Sign(first)
		c.by.Sign(then)
	}
	return append(first, then...)
}

// A plain chain that connects to an encrypting share and goes on to the tree is
// served its TREE_CONNECT alone, and the tree stays for an encrypted request to
// end. The same chain is served whole when it is encrypted, or the share does not
// encrypt. Catches a plain request let onto the tree by the chain that connected it.
func TestAChainOntoATree(t *testing.T) {
	d, svc := withPassword(t)
	_, a := serve(t, d)
	c := seals(t, a)
	share := svc.Store.Share
	for _, tc := range []struct {
		name    string
		flags   vfs.SMBFlags
		sealed  bool
		encrypt uint32
		then    uint32 // what the TREE_DISCONNECT is answered
	}{
		{"plain, to an encrypting share", vfs.SMBEncrypt, false, shareEncrypts, statusAccessDenied},
		{"encrypted, to an encrypting share", vfs.SMBEncrypt, true, shareEncrypts, statusOK},
		{"plain, to a share that does not encrypt", 0, false, 0, statusOK},
	} {
		svc.SMBFlags(t, share.ID, tc.flags)
		var rs []reply
		if tc.sealed {
			rs = c.sealed(t, c.chained(share.Name, false))
		} else {
			send(t, c, c.chained(share.Name, true))
			rs = recv(t, c)
		}
		if len(rs) != 2 || rs[0].status != statusOK || shareFlags(rs[0])&shareEncrypts != tc.encrypt || rs[1].status != tc.then {
			t.Fatalf("a chain %s was answered %+v, want a success with share flag %#x, then %#x", tc.name, rs, tc.encrypt, tc.then)
		}
		left := uint32(statusNetworkNameDeleted)
		if tc.then != statusOK {
			left = statusOK
		}
		if rs := c.sealed(t, c.on(treeOf(rs[0]), treeDisconnect)); len(rs) != 1 || rs[0].status != left {
			t.Errorf("after a chain %s, an encrypted TREE_DISCONNECT was answered %+v, want %#x", tc.name, rs, left)
		}
	}
}

// A client that cannot encrypt is refused by a share that does, and connects to it
// once it does not: one on 2.1, one on 3.0 or 3.0.2 that does not say it can, and one
// on 3.1.1 whose ciphers the server has none of. One on 3.0 that says so connects.
// Catches a client told to encrypt with no key to do it with, and one refused for
// not encrypting yet.
func TestAClientThatCannotEncrypt(t *testing.T) {
	d, svc := withPassword(t)
	_, a := serve(t, d)
	without := func(name string) []byte {
		msg := captured(t, name)
		if msg[askedCapabilitiesAt]&capEncryption == 0 {
			t.Fatalf("%s does not ask to encrypt", name)
		}
		msg[askedCapabilitiesAt] &^= capEncryption
		return msg
	}
	const noCipher = 0xf0
	share := svc.Store.Share
	connect := treeConnect(share.Name)
	for _, c := range []struct {
		name string
		neg  []byte
		want uint32
	}{
		{"2.1", captured(t, "samba-session-negotiate210-request"), statusAccessDenied},
		{"3.0 without the capability", without("samba-session-negotiate300-request"), statusAccessDenied},
		{"3.0 with it", captured(t, "samba-session-negotiate300-request"), statusOK},
		{"3.0.2 without the capability", without("samba-session-negotiate302-request"), statusAccessDenied},
		{"3.1.1 sharing no cipher", offering(t, noCipher), statusAccessDenied},
	} {
		cl := negotiates(t, a, c.neg, protocol.SigningAESCMAC)
		if r := cl.signsIn(t, wrapped(bare())); r.status != statusOK {
			t.Fatalf("%s: the sign-in was answered %+v, want a success", c.name, r)
		}
		svc.SMBFlags(t, share.ID, vfs.SMBEncrypt)
		if r := cl.one(t, cl.signs(cl.on(0, connect))); r.status != c.want || !signed(cl.by, r) {
			t.Errorf("%s: a TREE_CONNECT to an encrypting share was answered %+v, want %#x, signed", c.name, r, c.want)
		}
		svc.SMBFlags(t, share.ID, 0)
		if r := cl.one(t, cl.signs(cl.on(0, connect))); r.status != statusOK || shareFlags(r)&shareEncrypts != 0 {
			t.Errorf("%s: a TREE_CONNECT to the share once it does not encrypt was answered %+v, want a success", c.name, r)
		}
	}
}
