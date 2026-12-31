package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// sealedVector is a message another implementation encrypted.
type sealedVector struct {
	name   string
	n      *Negotiated // of a connection whose client offers its cipher alone
	server bool        // sent by the server
	key    SessionKey
	hash   Preauth
	msg    []byte
}

func sealedVectors(t testing.TB) []sealedVector {
	t.Helper()
	data, err := os.ReadFile("testdata/encryption.txt")
	if err != nil {
		t.Fatal(err)
	}
	var vs []sealedVector
	for line := range strings.Lines(string(data)) {
		if strings.HasPrefix(line, "#") {
			continue
		}
		name, rest, _ := strings.Cut(strings.TrimSpace(line), ": ")
		var dialect uint16
		var cipher Cipher
		var sender, key, hash, msg string
		if _, err := fmt.Sscanf(rest, "%x %d %s %s %s %s", &dialect, &cipher, &sender, &key, &hash, &msg); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		v := sealedVector{name: name, n: encrypting(dialect, cipher), server: sender == "server", key: NewSessionKey(unhex(t, key)), msg: unhex(t, msg)}
		if v.n.Caps.Encryption != cipher {
			t.Fatalf("%s: the connection encrypts with cipher %d, want %d", name, v.n.Caps.Encryption, cipher)
		}
		v.hash = hashOf(t, strings.Trim(hash, "-"))
		vs = append(vs, v)
	}
	return vs
}

// encrypting is what a connection on dialect negotiates with a client that can
// encrypt and, on 3.1.1, offers cipher.
func encrypting(dialect uint16, cipher Cipher) *Negotiated {
	return NewNegotiated(dialect, Client{Capabilities: capEncryption}, []Cipher{cipher}, nil)
}

// mirror is s from the other end: it opens what s's server seals, and seals what
// its client does.
func mirror(s *Sealer) *Sealer { return &Sealer{server: s.client, client: s.server} }

// Each cipher of each dialect opens what Windows' and Samba's clients encrypted,
// and encrypts what their servers did as they did, from the session key on.
// Catches a wrong range of additional data, the client's key taken for the
// server's, a tag or a nonce put or read at the wrong place, and a cipher fed
// its message in the wrong order.
func TestEncryptedMessagesAreTheirs(t *testing.T) {
	opened, sealed := map[string]bool{}, map[string]bool{}
	for _, v := range sealedVectors(t) {
		s := v.key.Sealer(v.n, v.hash)
		by := s
		if v.server {
			by = mirror(s)
		}
		is := fmt.Sprintf("%x %d", v.n.dialect, v.n.Caps.Encryption)
		var text []byte
		for _, spare := range []int{wire.SignatureLen, 0} { // room past the record, and none
			rec := append(make([]byte, 0, len(v.msg)+spare), v.msg...)
			h, err := wire.DecodeTransform(rec)
			if err != nil {
				t.Fatalf("%s: %v", v.name, err)
			}
			if !by.Open(rec, h) {
				t.Errorf("%s: it does not open, with %d bytes of room", v.name, spare)
				continue
			}
			if !bytes.Equal(rec[:wire.TransformLen], v.msg[:wire.TransformLen]) {
				t.Errorf("%s: opening it changed its transform header", v.name)
			}
			if text = rec[wire.TransformLen:]; !bytes.HasPrefix(text, []byte("\xfeSMB")) {
				t.Errorf("%s: opened, with %d bytes of room, it starts with %x", v.name, spare, text[:4])
			}
			opened[is] = true
		}
		for _, at := range []int{4, 20, 44, len(v.msg) - 1} { // the tag, the nonce, the session, the message
			rec := append(make([]byte, 0, len(v.msg)+wire.SignatureLen), v.msg...)
			rec[at] ^= 1
			if by.Open(rec, (*wire.Transform)(rec)) {
				t.Errorf("%s: it opens with byte %d changed", v.name, at)
			}
		}
		// Only a nonce that ends in zeros, as this server's do, is one it could
		// have taken.
		nonce := (*wire.Transform)(v.msg).Nonce()
		if size := s.server.NonceSize(); v.server && bytes.Equal(nonce[size:], make([]byte, 16-size)) && text != nil {
			copy(s.fill[:], nonce[8:size])
			s.sent.Store(binary.LittleEndian.Uint64(nonce) - 1)
			rec := append(make([]byte, wire.TransformLen, len(v.msg)+wire.SignatureLen), text...)
			if !s.Seal(rec, (*wire.Transform)(v.msg).SessionID()) || !bytes.Equal(rec, v.msg) {
				t.Errorf("%s: sealed as\n%x, want\n%x", v.name, rec, v.msg)
			}
			sealed[is] = true
		}
	}
	for _, want := range []string{"300 1", "302 1", "311 1", "311 2", "311 3", "311 4"} {
		if !opened[want] {
			t.Errorf("no message of dialect and cipher %s was opened", want)
		}
	}
	for _, want := range []string{"311 1", "311 2", "311 3", "311 4"} {
		if !sealed[want] {
			t.Errorf("no message of dialect and cipher %s was sealed", want)
		}
	}
}

// A 3.0 and a 3.0.2 connection encrypt with AES-128-CCM, the one cipher they
// have, and a connection that negotiated none has no sealer. Catches the head of
// the server's own order taken where nothing is offered.
func TestAConnectionEncryptsWithItsCipher(t *testing.T) {
	k := NewSessionKey(bytes.Repeat([]byte{7}, aes128))
	for _, dialect := range []uint16{0x0300, 0x0302} {
		n := NewNegotiated(dialect, Client{Capabilities: capEncryption}, nil, nil)
		s := k.Sealer(n, Preauth{})
		if s == nil {
			t.Fatalf("%#x: no sealer", dialect)
		}
		if _, ok := s.server.(ccm); !ok || n.Caps.Encryption != CipherAES128CCM {
			t.Errorf("%#x: cipher %d is a %T, want AES-128-CCM", dialect, n.Caps.Encryption, s.server)
		}
	}
	for name, n := range map[string]*Negotiated{
		"2.1":                                    NewNegotiated(0x0210, Client{Capabilities: capEncryption}, nil, nil),
		"3.0, from a client that cannot encrypt": NewNegotiated(0x0300, Client{}, nil, nil),
		"3.1.1, from a client that offers no cipher here": NewNegotiated(0x0311, Client{Capabilities: capEncryption}, nil, nil),
	} {
		if s := k.Sealer(n, Preauth{}); s != nil {
			t.Errorf("%s: a sealer of %T, want none", name, s.server)
		}
	}
}

// sealers is a Sealer of each cipher.
func sealers() map[string]*Sealer {
	server, client := bytes.Repeat([]byte{1}, aes256), bytes.Repeat([]byte{2}, aes256)
	return map[string]*Sealer{
		"AES-128-CCM": newSealer(CipherAES128CCM, server[:aes128], client[:aes128]),
		"AES-128-GCM": newSealer(CipherAES128GCM, server[:aes128], client[:aes128]),
		"AES-256-CCM": newSealer(CipherAES256CCM, server, client),
		"AES-256-GCM": newSealer(CipherAES256GCM, server, client),
	}
}

// sealed is msg as s's client encrypts it for session.
func sealed(t testing.TB, s *Sealer, session uint64, msg []byte) []byte {
	t.Helper()
	rec := append(make([]byte, wire.TransformLen, sealRoom+len(msg)), msg...)
	if !mirror(s).Seal(rec, session) {
		t.Fatal("no room to seal")
	}
	return rec
}

// unsealed is the message in rec, which s's server encrypted for session.
func unsealed(t testing.TB, s *Sealer, session uint64, rec []byte) []byte {
	t.Helper()
	h, err := wire.DecodeTransform(rec)
	if err != nil {
		t.Fatalf("a reply that should be encrypted: %v: %x", err, rec)
	}
	if h.SessionID() != session {
		t.Errorf("a reply is encrypted for session %d, want %d", h.SessionID(), session)
	}
	if !mirror(s).Open(rec, h) {
		t.Fatal("a reply does not open")
	}
	return rec[wire.TransformLen:]
}

// Messages of every length around a block's open to what was sealed, wherever
// they end in their buffer. Catches a last block padded or cut wrong, which the
// published messages' few lengths would miss.
func TestSealedMessagesOfAnyLengthOpen(t *testing.T) {
	for name, s := range sealers() {
		for n := 1; n <= 3*16+1; n++ {
			msg := make([]byte, n)
			for i := range msg {
				msg[i] = byte(i + n)
			}
			for spare := range wire.SignatureLen + 1 {
				rec := slices.Clip(sealed(t, s, 7, msg))
				if bytes.Contains(rec, msg) && n > 3 {
					t.Fatalf("%s: a message of %d bytes is sealed as it is", name, n)
				}
				rec = append(make([]byte, 0, len(rec)+spare), rec...)
				if !s.Open(rec, (*wire.Transform)(rec)) || !bytes.Equal(rec[wire.TransformLen:], msg) {
					t.Fatalf("%s: a message of %d bytes, with %d of room, opens as %x, want %x", name, n, spare, rec[wire.TransformLen:], msg)
				}
			}
		}
	}
}

// A message with no room past it for the tag is not sealed, and is left as it
// was. Catches a tag that lands in another array.
func TestSealRefusesWithNoRoomForTheTag(t *testing.T) {
	for name, s := range sealers() {
		rec := bytes.Repeat([]byte{3}, wire.TransformLen+20)
		was, sent := bytes.Clone(rec), s.sent.Load()
		if s.Seal(slices.Grow(rec, wire.SignatureLen)[:len(rec):len(rec)+wire.SignatureLen-1], 7) {
			t.Errorf("%s: a message with 15 bytes of room is sealed", name)
		}
		if !bytes.Equal(rec, was) || s.sent.Load() != sent {
			t.Errorf("%s: a message refused is changed, or has taken a nonce", name)
		}
	}
}

// A message that is not its session's client's leaves none of its text behind,
// with room for the tag or without. Catches the text left in the record's buffer,
// which goes back to its pool.
func TestAMessageThatDoesNotOpenLeavesNoText(t *testing.T) {
	for name, s := range sealers() {
		for _, spare := range []int{0, wire.SignatureLen} {
			msg := bytes.Repeat([]byte("text"), 10)
			rec := slices.Clip(sealed(t, s, 7, msg))
			rec = append(make([]byte, 0, len(rec)+spare), rec...)
			h := (*wire.Transform)(rec)
			h.Signature()[0] ^= 1
			if s.Open(rec, h) {
				t.Fatalf("%s: a message whose signature is wrong opens", name)
			}
			if left := rec[wire.TransformLen:]; !bytes.Equal(left, make([]byte, len(msg))) {
				t.Errorf("%s: with %d of room, a message whose signature is wrong leaves %q", name, spare, left)
			}
		}
	}
}

// Every nonce of a session carries one fill, and the counts make one unbroken
// run with none twice, from two connections at once and across a sign-in anew.
// Catches a count kept for each connection or restarted, and two seals that
// share scratch.
func TestASessionsNoncesNeverRepeat(t *testing.T) {
	const each = 200
	for name, s := range sealers() {
		ss := serving{noSessions()}
		conns := []*Conn{talking(0x0311), talking(0x0311)}
		for _, c := range conns {
			c.Sessions = ss.connect()
		}
		signer := newSigner(SigningAESGMAC, make([]byte, aes128))
		id := ss.setUp(conns[0].Sessions, Held{Signer: signer, Sealer: s})
		ss.bind(conns[1].Sessions, id, signer)
		var mu sync.Mutex
		var counts []uint64
		fills := map[string]bool{}
		for range 2 { // before the sign-in anew and after it
			var wg sync.WaitGroup
			for i := range 8 {
				by := conns[i%2].held(id).Sealer
				wg.Go(func() {
					msg := request(cmdRead, wire.FlagServerToRedir, 0, uint64(i), 100+i, byte(i))
					for range each {
						rec := append(make([]byte, wire.TransformLen, sealRoom+len(msg)), msg...)
						by.Seal(rec, id)
						nonce := (*wire.Transform)(rec).Nonce()
						mu.Lock()
						counts = append(counts, binary.LittleEndian.Uint64(nonce))
						fills[string(nonce[8:])] = true
						mu.Unlock()
						if got := unsealed(t, s, id, rec); !bytes.Equal(got, msg) {
							t.Errorf("%s: a message opens as another", name)
							return
						}
					}
				})
			}
			wg.Wait()
			ss.signInAgain(id, SessionAuthenticated)
		}
		if len(fills) != 1 {
			t.Errorf("%s: the nonces carry %d fills, want one", name, len(fills))
		}
		slices.Sort(counts)
		for i := 1; i < len(counts); i++ {
			if counts[i] != counts[i-1]+1 {
				t.Fatalf("%s: counts %d and %d follow each other, want one unbroken run", name, counts[i-1], counts[i])
			}
		}
	}
}

// Two 3.0 sessions given one session key encrypt under one key, so their nonces
// start apart. Catches a count that starts at a fixed value.
func TestSessionsOfOneKeyStartTheirNoncesApart(t *testing.T) {
	k, n := NewSessionKey(bytes.Repeat([]byte{7}, aes128)), encrypting(0x0300, CipherAES128CCM)
	if a, b := k.Sealer(n, Preauth{}), k.Sealer(n, Preauth{}); a.sent.Load() == b.sent.Load() || a.fill == b.fill {
		t.Errorf("two sessions of one key count from %d and %d with the fills %x and %x, want them apart", a.sent.Load(), b.sent.Load(), a.fill, b.fill)
	}
}

// A session's sealer prints and logs as redacted, and a connection that holds
// one shows none of its bytes.
func TestASealerIsNotPrinted(t *testing.T) {
	secret := []byte("zqjk456789abcdef") // letters first: the time in a log line can hold any digits
	conn := talking(0x0311)
	ss := serving{noSessions()}
	conn.Sessions = ss.connect()
	s := NewSessionKey(secret).Sealer(encrypting(0x0311, CipherAES128GCM), Preauth{})
	ss.setUp(conn.Sessions, Held{Sealer: s})
	isNotPrinted(t, s, secret, conn)
}

// Sealing and opening a message take no memory that grows with it. Catches a
// message copied to be encrypted.
func TestSealingCopiesNoMessage(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector changes allocation counts")
	}
	const size, runs = 1 << 20, 20
	for name, s := range sealers() {
		rec := make([]byte, wire.TransformLen+size, sealRoom+size)
		full := slices.Clip(slices.Clone(rec)) // which opens with no room past it
		for what, f := range map[string]func(){
			"sealing":                      func() { s.Seal(rec, 7) },
			"opening":                      func() { s.Open(rec, (*wire.Transform)(rec)) },
			"opening with no room past it": func() { s.Open(full, (*wire.Transform)(full)) },
		} {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			for range runs {
				f()
			}
			runtime.ReadMemStats(&after)
			if n := (after.TotalAlloc - before.TotalAlloc) / runs; n > size/16 {
				t.Errorf("%s: %s 1 MiB takes %d bytes of memory", name, what, n)
			}
		}
	}
}

func BenchmarkSeal(b *testing.B) {
	for name, s := range sealers() {
		for _, size := range []int{128, 64 << 10, 1 << 20} {
			b.Run(fmt.Sprintf("%s/%d", name, size), func(b *testing.B) {
				rec := make([]byte, wire.TransformLen+size, sealRoom+size)
				b.SetBytes(int64(size))
				b.ReportAllocs()
				for b.Loop() {
					s.Seal(rec, 7)
				}
			})
		}
	}
}

func BenchmarkOpen(b *testing.B) {
	for name, s := range sealers() {
		for _, size := range []int{128, 64 << 10, 1 << 20} {
			b.Run(fmt.Sprintf("%s/%d", name, size), func(b *testing.B) {
				msg := sealed(b, s, 7, make([]byte, size))
				rec := make([]byte, len(msg), len(msg)+wire.SignatureLen)
				b.SetBytes(int64(size))
				b.ReportAllocs()
				for b.Loop() {
					copy(rec, msg)
					if !s.Open(rec, (*wire.Transform)(rec)) {
						b.Fatal("it does not open")
					}
				}
			})
		}
	}
}

// ends is a 3.1.1 connection that holds session 1, whose keys are signer and
// sealer, with a tree 5 that requires encryption and a tree 6 that does not, and
// session 2, which has no key. Each request names tree 5 unless onto moves it.
type ends struct {
	*Conn
	ss     serving
	signer *Signer
	sealer *Sealer
}

const encryptingTree, plainTree = 5, 6

func newEnds() ends {
	e := ends{Conn: talking(0x0311), ss: serving{noSessions()}, signer: newSigner(SigningAESGMAC, make([]byte, aes128)), sealer: sealers()["AES-128-GCM"]}
	e.Sessions = e.ss.connect()
	e.ss.setUp(e.Sessions, Held{Signer: e.signer, Sealer: e.sealer})
	trees := e.held(1).Session.Trees
	trees.last = encryptingTree - 1 // so that no tree has its session's ID
	for _, t := range []Tree{{Encrypt: true}, {}} {
		if _, err := trees.Add(t); err != nil {
			panic(err) // the test's own mistake: its table has no room
		}
	}
	e.ss.setUp(e.Sessions, Held{})
	return e
}

// asks is a request on session 1, not signed, with tree where the sync form has
// its TreeId and the async one the high half of its AsyncId.
func asks(cmd uint16, flags, next uint32, id uint64, tree uint32) []byte {
	msg := asked(cmd, flags, next, id, 1, nil)
	binary.LittleEndian.PutUint32(msg[36:], tree)
	return msg
}

// signs is msg signed by e's client.
func (e ends) signs(msg []byte) []byte {
	msg[flagsAt] |= flagSigned
	sig := e.signer.signature(msg, senderClient)
	copy(msg[48:], sig[:])
	return msg
}

// takes is what the header and the security stages make of rec's first message.
func (e ends) takes(t *testing.T, rec *resources.Buf) (core.Header, error) {
	t.Helper()
	h, err := headerStage{e.Conn}.Decode(rec, 0)
	if err != nil {
		t.Fatal(err)
	}
	return security{e.Conn}.Unwrap(h, rec, nil)
}

// What an encrypted record may hold, one record each on a connection of its own
// (MS-SMB2 3.3.5.2.1.1, RFC 22 §4.1). What cannot be answered closes the
// connection, and what can is answered encrypted. Catches a record let through
// under another session's key, an inner header answered that names no request,
// and a malformed one answered in the clear.
func TestAnEncryptedRecordIsOpened(t *testing.T) {
	patched := func(msg []byte, at int, v ...byte) []byte {
		copy(msg[at:], v)
		return msg
	}
	for _, c := range []struct {
		name    string
		msg     []byte
		session uint64 // the transform header's
		spoil   int    // a byte of the record to change; 0 for none
		err     error
		closes  bool
	}{
		{name: "a request", msg: asks(cmdRead, 0, 0, 0, encryptingTree), session: 1},
		{name: "a request whose signature is wrong, which is not looked at", msg: patched(asks(cmdRead, wire.FlagSigned, 0, 0, encryptingTree), 48, 1, 2, 3), session: 1},
		{name: "a TREE_CONNECT", msg: asks(wire.CommandTreeConnect, 0, 0, 0, 0), session: 1},
		{name: "StructureSize 65", msg: patched(asks(cmdRead, 0, 0, 0, encryptingTree), 4, 65), session: 1, err: core.ErrDecode},
		{name: "a byte changed", msg: asks(cmdRead, 0, 0, 0, encryptingTree), session: 1, spoil: 60, closes: true, err: errSealed},
		{name: "a transform header that counts another length", msg: asks(cmdRead, 0, 0, 0, encryptingTree), session: 1, spoil: 36, closes: true, err: wire.ErrUnaddressable},
		{name: "a session the connection does not hold", msg: asks(cmdRead, 0, 0, 0, encryptingTree), session: 9, closes: true, err: errKeyless},
		{name: "a session with no key", msg: asks(cmdRead, 0, 0, 0, encryptingTree), session: 2, closes: true, err: errKeyless},
		{name: "63 bytes", msg: asks(cmdRead, 0, 0, 0, encryptingTree)[:63], session: 1, closes: true, err: wire.ErrUnaddressable},
		{name: "another protocol ID", msg: patched(asks(cmdRead, 0, 0, 0, encryptingTree), 0, 0xff), session: 1, closes: true, err: wire.ErrUnaddressable},
		{name: "a command code no request carries", msg: patched(asks(cmdRead, 0, 0, 0, encryptingTree), 12, 0x13), session: 1, closes: true, err: wire.ErrUnaddressable},
		{name: "a NextCommand that is no step", msg: asks(cmdRead, 0, 68, 0, encryptingTree), session: 1, closes: true, err: wire.ErrNextCommand},
		{name: "another session named inside", msg: patched(asks(cmdRead, 0, 0, 0, encryptingTree), 40, 2), session: 1, closes: true, err: errInner},
		{name: "a first message that is related", msg: asks(cmdRead, related, 0, 0, encryptingTree), session: 1, closes: true, err: errInner},
		{name: "a message ID outside the window", msg: asks(cmdRead, 0, 0, 1, encryptingTree), session: 1, closes: true, err: errMessageID},
	} {
		e := newEnds()
		rec := &resources.Buf{B: sealed(t, e.sealer, c.session, c.msg)}
		if c.spoil != 0 {
			rec.B[c.spoil] ^= 1
		}
		h, err := e.takes(t, rec)
		if !errors.Is(err, c.err) || (err == nil) != (c.err == nil) || (h == nil) != c.closes {
			t.Errorf("%s: header %v, error %v; want the connection closed: %v, and error %v", c.name, h, err, c.closes, c.err)
			continue
		}
		if c.closes {
			continue
		}
		if e.credits.take(0, 1) {
			t.Errorf("%s: its message ID is left in the window", c.name)
		}
		if v := h.(*header); v.off != wire.TransformLen || v.Next() != 0 {
			t.Errorf("%s: its message lies at %d and the next at %d, want %d and 0", c.name, v.off, v.Next(), wire.TransformLen)
		}
		out := replyBuf(e.Conn, h)
		if err := (headerStage{e.Conn}).Encode(h, 0xC0000022, out); err != nil {
			t.Fatal(err)
		}
		if err := (security{e.Conn}).Wrap(h, out); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		reply := unsealed(t, e.sealer, 1, out.B)
		if id := (*wire.Header)(reply).MessageID(); id != 0 || reply[flagsAt]&flagSigned != 0 || len(reply) != wire.HeaderLen+wire.ErrorLen {
			t.Errorf("%s: its reply is under message ID %d, with flags %#x and %d bytes; want 0, unsigned and %d", c.name, id, reply[flagsAt], len(reply), wire.HeaderLen+wire.ErrorLen)
		}
	}
}

// replyBuf is a buffer as long as the header stage says the reply to h may need.
func replyBuf(conn *Conn, h core.Header) *resources.Buf {
	return &resources.Buf{B: make([]byte, 0, headerStage{conn}.ReplyLen(h))}
}

// member is one message of a chain as the stages gave it, and what they
// answered.
type member struct {
	h   core.Header
	err error
}

// walk takes rec's messages in turn as core does, each under the one before it
// where it is related, until one closes the connection: closed is why.
func (e ends) walk(rec *resources.Buf) (ms []member, closed error) {
	var before core.Header
	for off := 0; ; {
		h, err := headerStage{e.Conn}.Decode(rec, off)
		if h == nil {
			return ms, err
		}
		if err == nil {
			var prev core.Header
			if h.Related() {
				prev = before
			}
			if h, err = (security{e.Conn}).Unwrap(h, rec, prev); h == nil {
				return ms, err
			}
		}
		ms, before = append(ms, member{h, err}), h
		if off = h.Next(); off == 0 || off > len(rec.B) {
			return ms, nil
		}
	}
}

// grants gives e's client n credits more, for a chain to spend.
func (e ends) grants(n uint16) { e.credits.grant(n) }

// A chain is encrypted once, whole: each member is found by its offset in the
// record and runs under the transform header's session, and the replies go out
// in one record, padded and chained inside it, none signed. Catches offsets that
// do not count the transform header, a chain cut after its first message, and a
// reply encrypted member by member.
func TestAnEncryptedChainIsOneRecord(t *testing.T) {
	e := newEnds()
	e.grants(8)
	msg := slices.Concat(
		asks(cmdCreate, 0, 72, 0, encryptingTree),
		asks(cmdRead, related, 72, 1, ^uint32(0)),
		asks(cmdRead, 0, 0, 2, plainTree),
	)
	copy(msg[72+40:], bytes.Repeat([]byte{0xff}, 8)) // a related one's SessionId
	ms, closed := e.walk(&resources.Buf{B: sealed(t, e.sealer, 1, msg)})
	if closed != nil || len(ms) != 3 {
		t.Fatalf("%d messages are taken, and then %v; want 3", len(ms), closed)
	}
	out := &resources.Buf{B: make([]byte, 0, 1024)}
	last := 0
	for i, m := range ms {
		v := m.h.(*header)
		if m.err != nil || v.session != 1 || v.sealer != e.sealer || v.off != wire.TransformLen+72*i {
			t.Errorf("message %d: error %v, at %d, on session %d, encrypted: %v; want none, %d, 1 and encrypted", i, m.err, v.off, v.session, v.sealer != nil, wire.TransformLen+72*i)
		}
		if i > 0 {
			if err := (headerStage{e.Conn}).Chain(out, last); err != nil {
				t.Fatal(err)
			}
		}
		last = len(out.B)
		if err := (headerStage{e.Conn}).Encode(m.h, 0xC0000022, out); err != nil {
			t.Fatal(err)
		}
	}
	if err := (security{e.Conn}).Wrap(ms[0].h, out); err != nil {
		t.Fatal(err)
	}
	reply := unsealed(t, e.sealer, 1, out.B)
	if len(reply) != 3*80 {
		t.Fatalf("the replies are %d bytes, want three of 73, each padded to 80", len(reply))
	}
	for i := range 3 {
		r := (*wire.Header)(reply[80*i:])
		if next := r.NextCommand(); r.MessageID() != uint64(i) || next != 80 && i < 2 || next != 0 && i == 2 || r.Flags()&wire.FlagSigned != 0 {
			t.Errorf("reply %d: message ID %d, the next at %d, flags %#x", i, r.MessageID(), next, r.Flags())
		}
	}
}

// What a later message of an encrypted chain may not be. Catches one of another
// session answered under the record's key, one malformed that goes unanswered or
// is answered in the clear, and one whose session has gone answered under no key.
func TestALaterMessageOfAnEncryptedChain(t *testing.T) {
	first := func() []byte { return asks(cmdCreate, 0, 72, 0, encryptingTree) }
	patched := func(msg []byte, at int, v ...byte) []byte {
		copy(msg[at:], v)
		return msg
	}
	for _, c := range []struct {
		name   string
		later  []byte
		taken  int
		closed error // that closes the connection
		err    error // that answers the last taken
	}{
		{"of another session", patched(asks(cmdRead, 0, 0, 1, encryptingTree), 40, 2), 1, errInner, nil},
		{"with a NextCommand that is no step", asks(cmdRead, related, 68, 1, encryptingTree), 1, wire.ErrNextCommand, nil},
		{"with a command code no request carries", patched(asks(cmdRead, related, 0, 1, encryptingTree), 12, 0x13), 1, wire.ErrUnaddressable, nil},
		{"with StructureSize 65", patched(asks(cmdRead, related, 0, 1, encryptingTree), 4, 65), 2, nil, core.ErrDecode},
	} {
		e := newEnds()
		e.grants(8)
		ms, closed := e.walk(&resources.Buf{B: sealed(t, e.sealer, 1, slices.Concat(first(), c.later))})
		if len(ms) != c.taken || !errors.Is(closed, c.closed) || (closed == nil) != (c.closed == nil) {
			t.Errorf("%s: %d messages are taken, and then %v; want %d and then %v", c.name, len(ms), closed, c.taken, c.closed)
			continue
		}
		if m := ms[len(ms)-1]; !errors.Is(m.err, c.err) || m.h.(*header).sealer != e.sealer {
			t.Errorf("%s: the last message taken is answered %v, encrypted: %v; want %v, encrypted", c.name, m.err, m.h.(*header).sealer != nil, c.err)
		}
	}

	// A LOGOFF in the chain ends the session before the next message is read.
	for _, flags := range []uint32{related, 0} {
		e := newEnds()
		e.grants(8)
		rec := &resources.Buf{B: sealed(t, e.sealer, 1, slices.Concat(asks(wire.CommandLogoff, 0, 72, 0, 0), asks(cmdRead, flags, 0, 1, encryptingTree)))}
		h, err := e.takes(t, rec)
		if err != nil {
			t.Fatal(err)
		}
		e.ss.end(1)
		next, err := headerStage{e.Conn}.Decode(rec, h.Next())
		if err != nil {
			t.Fatal(err)
		}
		if flags == 0 {
			h = nil
		}
		u, err := security{e.Conn}.Unwrap(next, rec, h)
		if flags == related && (err != nil || u.(*header).sealer != e.sealer || u.(*header).held != nil) {
			t.Errorf("a related message after a LOGOFF: %v; want it taken, on no session, to be answered encrypted", err)
		}
		if flags == 0 && (u != nil || !errors.Is(err, errInner)) {
			t.Errorf("an unrelated message after a LOGOFF: header %v, error %v; want the connection closed, with no key left to answer it under", u, err)
		}
	}
}

// A plain request of a chain whose session has ended runs on no session and on no
// tree, whichever the one before it ran on, and is answered plain and unsigned: the
// session of a LOGOFF before it, which leaves the chain none, and one that another
// connection ended meanwhile. Catches one judged by a tree of the session that has
// ended, and one that runs under it.
func TestAPlainRequestOfAnEndedSession(t *testing.T) {
	for _, c := range []struct {
		first uint16
		tree  uint32
	}{
		{wire.CommandLogoff, encryptingTree},
		{wire.CommandLogoff, plainTree},
		{cmdRead, plainTree},
	} {
		e := newEnds()
		e.grants(8)
		rec := &resources.Buf{B: append(e.signs(asks(c.first, 0, 72, 0, c.tree)), asks(cmdRead, related, 0, 1, ^uint32(0))...)}
		first, err := e.takes(t, rec)
		if err != nil {
			t.Fatal(err)
		}
		r := &router{table: newRouter().table, conn: &core.Conn{}, smb: e.Conn}
		_, before, err := r.Route(first, nil)
		if err != nil {
			t.Fatal(err)
		}
		e.ss.end(1)
		if c.first == wire.CommandLogoff {
			*before.State.(*State) = State{Conn: e.Conn} // as its handler leaves it
		}
		h, err := headerStage{e.Conn}.Decode(rec, first.Next())
		if err != nil {
			t.Fatal(err)
		}
		h, err = security{e.Conn}.Unwrap(h, rec, first)
		if h == nil {
			t.Fatalf("after command %#x on tree %d: %v; want it answered", c.first, c.tree, err)
		}
		if err != nil {
			t.Errorf("after command %#x on tree %d: refused with %v before it is routed, want it judged as one of no tree", c.first, c.tree, err)
		} else if _, req, err := r.Route(h, before); c.first == wire.CommandLogoff && (err != nil || req.Level >= core.NeedsSession) {
			t.Errorf("after a LOGOFF on tree %d: it runs at level %v, %v; want one below a session's", c.tree, req, err)
		} else if c.first != wire.CommandLogoff && !errors.Is(err, core.ErrNoSession) {
			t.Errorf("after another connection ended the session: %v, want core.ErrNoSession", err)
		}
		if v := h.(*header); v.sealer != nil || v.signer != nil {
			t.Errorf("after command %#x on tree %d: its answer has a key of the session that has ended", c.first, c.tree)
		}
	}
}

// A tree that requires encryption refuses a request that comes plain, under
// encryption, and no other (MS-SMB2 3.3.5.2.11, RFC 22 §4.1). Catches a
// requirement read from a header that names no tree, one applied to a CANCEL or
// to a command that runs on none, and a refusal sent in the clear.
func TestATreeThatRequiresEncryptionRefusesAPlainRequest(t *testing.T) {
	for _, c := range []struct {
		name    string
		msg     []byte
		refused bool
	}{
		{"a READ", asks(cmdRead, 0, 0, 0, encryptingTree), true},
		{"a TREE_DISCONNECT", asks(0x0004, 0, 0, 0, encryptingTree), true},
		{"a READ on another tree", asks(cmdRead, 0, 0, 0, plainTree), false},
		{"a READ on no tree of the session's", asks(cmdRead, 0, 0, 0, 77), false},
		{"a TREE_CONNECT whose header names the tree", asks(wire.CommandTreeConnect, 0, 0, 0, encryptingTree), false},
		{"a LOGOFF whose header names the tree", asks(wire.CommandLogoff, 0, 0, 0, encryptingTree), false},
		{"an ECHO whose header names the tree", asks(wire.CommandEcho, 0, 0, 0, encryptingTree), false},
		{"a SESSION_SETUP whose header names the tree", asks(wire.CommandSessionSetup, 0, 0, 0, encryptingTree), false},
		{"a CANCEL", asks(cmdCancel, 0, 0, 9, encryptingTree), false},
		{"an async CANCEL whose AsyncId reads as the tree", asks(cmdCancel, wire.FlagAsyncCommand, 0, 9, encryptingTree), false},
		{"an async READ whose AsyncId reads as the tree", asks(cmdRead, wire.FlagAsyncCommand, 0, 0, encryptingTree), false},
	} {
		e := newEnds()
		h, err := e.takes(t, &resources.Buf{B: e.signs(bytes.Clone(c.msg))})
		if h == nil || (err != nil) != c.refused || err != nil && !errors.Is(err, vfs.ErrAccess) {
			t.Errorf("%s: header %v, error %v; want it refused vfs.ErrAccess: %v", c.name, h, err, c.refused)
			continue
		}
		if (h.(*header).sealer != nil) != c.refused {
			t.Errorf("%s: its reply is encrypted: %v, want %v", c.name, h.(*header).sealer != nil, c.refused)
		}
		if !c.refused {
			continue
		}
		out := replyBuf(e.Conn, h)
		if err := (headerStage{e.Conn}).Encode(h, 0xC0000022, out); err != nil {
			t.Fatal(err)
		}
		if err := (security{e.Conn}).Wrap(h, out); err != nil {
			t.Fatal(err)
		}
		if reply := unsealed(t, e.sealer, 1, out.B); (*wire.Header)(reply).Status() != 0xC0000022 {
			t.Errorf("%s: it is refused %#x", c.name, (*wire.Header)(reply).Status())
		}
		if e.credits.take(0, 1) {
			t.Errorf("%s: a refusal gives its message ID back", c.name)
		}
	}

	// The refusal of a chain's member goes out in one record with the answer to a
	// related one after it that needs no tree, whose signer is then forgotten.
	e := newEnds()
	e.grants(8)
	ms, closed := e.walk(&resources.Buf{B: slices.Concat(
		e.signs(asks(cmdCreate, 0, 72, 0, encryptingTree)),
		e.signs(asks(wire.CommandEcho, related, 0, 1, ^uint32(0))),
	)})
	if closed != nil || len(ms) != 2 {
		t.Fatalf("%d messages are taken, and then %v; want 2", len(ms), closed)
	}
	out := &resources.Buf{B: make([]byte, 0, 1024)}
	for i, m := range ms {
		if errors.Is(m.err, vfs.ErrAccess) != (i == 0) {
			t.Errorf("message %d of a plain chain on the tree: error %v; want the first alone refused", i, m.err)
		}
		if i > 0 {
			if err := (headerStage{e.Conn}).Chain(out, 0); err != nil {
				t.Fatal(err)
			}
		}
		if err := (headerStage{e.Conn}).Encode(m.h, 0xC0000022, out); err != nil {
			t.Fatal(err)
		}
	}
	if err := (security{e.Conn}).Wrap(ms[0].h, out); err != nil {
		t.Fatal(err)
	}
	if reply := unsealed(t, e.sealer, 1, out.B); len(reply) != 2*80 || reply[flagsAt]&flagSigned != 0 || reply[80+flagsAt]&flagSigned != 0 {
		t.Errorf("the refusals of a chain are %d bytes with flags %#x; want 160, unsigned", len(reply), reply[flagsAt])
	}
	if n := len(e.chained.keys); n != 0 {
		t.Errorf("%d signers are kept once the chain is answered, want none", n)
	}

	// What is related to a TREE_CONNECT runs on the tree it connects, and not on
	// one its header names.
	e = newEnds()
	e.grants(8)
	ms, closed = e.walk(&resources.Buf{B: slices.Concat(
		e.signs(asks(wire.CommandTreeConnect, 0, 72, 0, encryptingTree)),
		e.signs(asks(cmdCreate, related, 0, 1, ^uint32(0))),
	)})
	if closed != nil || len(ms) != 2 || ms[0].err != nil || ms[1].err != nil {
		t.Errorf("a TREE_CONNECT whose header names the tree and a CREATE related to it: %+v, and then %v; want both taken", ms, closed)
	}
}

// An interim is encrypted, and so is the final reply once the record is let go
// of (RFC 22 §4.1). Catches a reply put off sent in the clear.
func TestAnInterimIsEncrypted(t *testing.T) {
	e := newEnds()
	rec := &resources.Buf{B: sealed(t, e.sealer, 1, asks(cmdRead, 0, 0, 0, encryptingTree))}
	h, err := e.takes(t, rec)
	if err != nil {
		t.Fatal(err)
	}
	b := interim(t, h, true)
	out := &resources.Buf{B: append(make([]byte, 0, len(b)+sealRoom), b...)}
	if err := (security{e.Conn}).Wrap(h, out); err != nil {
		t.Fatal(err)
	}
	if r := (*wire.Header)(unsealed(t, e.sealer, 1, out.B)); r.Status() != wire.StatusPending {
		t.Errorf("the interim's status is %#x, want STATUS_PENDING", r.Status())
	}
	final := hold{}.Final(h, true)
	clear(rec.B) // which core releases
	out = replyBuf(e.Conn, final)
	if err := (headerStage{e.Conn}).Encode(final, 0, out); err != nil {
		t.Fatal(err)
	}
	if err := (security{e.Conn}).Wrap(final, out); err != nil {
		t.Fatal(err)
	}
	if r := (*wire.Header)(unsealed(t, e.sealer, 1, out.B)); r.Status() != 0 || r.MessageID() != 0 {
		t.Errorf("the final reply is %#x under message ID %d, want 0 under 0", r.Status(), r.MessageID())
	}
}

// A reply that lends its data in a segment is encrypted whole, in the room its
// own buffer has, the segment left as it was; with a byte of room too few it is
// not sent. Catches a lent buffer encrypted where it lies, and a segment sent in
// the clear.
func TestALentReplyIsEncryptedWhole(t *testing.T) {
	for _, short := range []int{0, 1} {
		e := newEnds()
		h, err := e.takes(t, &resources.Buf{B: sealed(t, e.sealer, 1, asks(cmdRead, 0, 0, 0, encryptingTree))})
		if err != nil {
			t.Fatal(err)
		}
		own := request(cmdRead, wire.FlagServerToRedir, 0, 0, 16, 1)
		data := bytes.Repeat([]byte{2}, 500)
		out := &resources.Buf{B: append(make([]byte, 0, len(own)+len(data)+sealRoom-short), own...)}
		out.Attach(&resources.Buf{B: data})
		err = (security{e.Conn}).Wrap(h, out)
		if short != 0 {
			if !errors.Is(err, errRoom) {
				t.Errorf("with a byte of room too few: error %v, want errRoom", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(data, bytes.Repeat([]byte{2}, 500)) {
			t.Error("the lent segment is changed")
		}
		sent := bytes.Join(out.AppendBuffers(nil), nil)
		if got := unsealed(t, e.sealer, 1, sent); !bytes.Equal(got, append(own, data...)) {
			t.Errorf("the reply opens as %d bytes, want its own %d and then the segment's 500", len(got), len(own))
		}
	}
}
