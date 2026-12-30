package smbclient_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
	"github.com/cubbit/dittofs/internal/adapter/gss/gsstest"
	"github.com/cubbit/dittofs/internal/adapter/smb"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The commands, flags and statuses the tests use, written from MS-SMB2 2.2.1.2 and
// 2.2.1.1 and MS-ERREF 2.3.1.
const (
	cmdLogoff            = 0x0002
	cmdCancel            = 0x000C
	cmdEcho              = 0x000D
	flagAsync            = 0x00000002
	flagRelated          = 0x00000004
	flagIsGuest          = 0x0001
	capEncryption        = 0x00000040
	statusAccessDenied   = 0xC0000022
	statusSessionDeleted = 0xC0000203
)

const password = "Passw0rd!"

// empty is an ECHO's body, and a LOGOFF's.
var empty = []byte{4, 0, 0, 0}

// asUser is the sign-in of the service's one user.
func asUser() smbclient.Initiator {
	return gsstest.SPNEGO(gsstest.Offer{OID: gsstest.OIDNTLM, Mechanism: gsstest.NTLM("admin", password, "")})
}

func asGuest() smbclient.Initiator { return gsstest.NTLM("Guest", "", "") }

// serve starts SMB on loopback for the test, with handshake for a client to sign in
// in, and returns its address.
func serve(t *testing.T, handshake time.Duration) netip.AddrPort {
	t.Helper()
	b := &resources.Budgets{
		Receive:    resources.NewWaitBudget("receive", 16<<20),
		Reply:      resources.NewWaitBudget("reply", 8<<20),
		Connection: resources.NewBudget("connection", 1<<20),
		Hold:       resources.NewBudget("hold", 1<<20),
		Conns:      resources.NewConnLimit(64),
	}
	adaptertest.CheckLeaks(t, b)
	s := settings.DefaultSMB()
	s.Addrs, s.Port = []netip.Addr{netip.MustParseAddr("127.0.0.1")}, 0
	s.HandshakeTimeout = handshake
	srv, err := smb.New(adapter.Deps{VFS: memory.WithPassword(t, password), Budgets: b}, s)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := srv.Stop(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return srv.Addrs()[adapter.Socket{Service: "smb", Network: "tcp"}][0]
}

// within is a context that ends once a test has waited long enough.
func within(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// connected is a new connection to a that has negotiated o, with credits for the
// client to spend.
func connected(t *testing.T, a netip.AddrPort, o smbclient.Offer, credits uint16) *smbclient.Client {
	t.Helper()
	c, err := smbclient.Dial(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	o.GUID = [16]byte{1, 15: 2}
	if m, err := c.Negotiate(within(t), smbclient.Encode(o.Request(credits))); err != nil || m.Status != 0 {
		t.Fatalf("the NEGOTIATE was answered %+v, %v, want a success", m, err)
	}
	return c
}

// on311 is what a client of 3.1.1 offers.
var on311 = smbclient.Offer{
	Dialects:     []uint16{0x0311},
	Capabilities: capEncryption,
	Ciphers:      []protocol.Cipher{protocol.CipherAES128GCM},
	Signing:      []protocol.SigningAlg{protocol.SigningAESGMAC},
}

// signedIn is a session of init's on c.
func signedIn(t *testing.T, c *smbclient.Client, init smbclient.Initiator) *smbclient.Session {
	t.Helper()
	s := c.NewSession()
	if m, err := s.SignIn(within(t), init); err != nil || m.Status != 0 {
		t.Fatalf("the sign-in was answered %+v, %v, want a success", m, err)
	}
	return s
}

// does is s.Do, which must be answered.
func does(t *testing.T, s *smbclient.Session, cmd uint16, body ...byte) smbclient.Message {
	t.Helper()
	m, err := s.Do(within(t), cmd, body...)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// A request's fields lie where MS-SMB2 2.2.1 puts them, and each member of a chain
// starts at a multiple of 8 that the one before it names. The messages of a record
// are read from the same places. Catches a field a server ignores today sent in
// another's place, which no handshake shows.
func TestAMessagesFieldsAreWhereTheSpecificationPutsThem(t *testing.T) {
	first := "fe534d42 4000 0201 00000000 0403 0605 08000000 48000000 100f0e0d0c0b0a09 00000000 14131211 1c1b1a1918171615" + strings.Repeat("00", 16) + "a1a2a3 0000000000"
	second := "fe534d42 4000 0000 00000000 0c00 0000 02000000 00000000 0000000000000000 2827262524232221 0000000000000000" + strings.Repeat("00", 16) + "b1"
	want, err := hex.DecodeString(strings.ReplaceAll(first+second, " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	got := smbclient.Encode(
		smbclient.Request{Command: 0x0304, Flags: 8, Charge: 0x0102, Credits: 0x0506, ID: 0x090a0b0c0d0e0f10, Async: 1, Tree: 0x11121314, Session: 0x15161718191a1b1c, Body: []byte{0xa1, 0xa2, 0xa3}},
		smbclient.Request{Command: cmdCancel, Flags: flagAsync, Async: 0x2122232425262728, Tree: 1, Body: []byte{0xb1}},
	)
	if !bytes.Equal(got, want) {
		t.Fatalf("encoded as\n%x\nwant\n%x", got, want)
	}
	copy(got[8:], []byte{0xd1, 0xd2, 0xd3, 0xd4}) // Status
	ms, err := smbclient.Decode(got)
	if err != nil {
		t.Fatal(err)
	}
	read := []smbclient.Message{
		{Status: 0xd4d3d2d1, Command: 0x0304, Credits: 0x0506, Flags: 8, ID: 0x090a0b0c0d0e0f10, Tree: 0x11121314, Session: 0x15161718191a1b1c, Raw: got[:72], Body: got[64:72]},
		{Command: cmdCancel, Flags: flagAsync, Async: 0x2122232425262728, Raw: got[72:], Body: got[136:]},
	}
	if !reflect.DeepEqual(ms, read) {
		t.Errorf("decoded as\n%+v\nwant\n%+v", ms, read)
	}
}

// An offer's fields and contexts lie where MS-SMB2 2.2.3 puts them, each context at a
// multiple of 8, and there is none where it has no 3.1.1. Catches an algorithm the
// client offers and does not send: the server settles for another, and every test
// passes on that one.
func TestAnOfferIsSentWhole(t *testing.T) {
	o := smbclient.Offer{
		GUID:         [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		Dialects:     []uint16{0x0300, 0x0302, 0x0311},
		Capabilities: capEncryption,
		Ciphers:      []protocol.Cipher{protocol.CipherAES128GCM, protocol.CipherAES128CCM},
		Signing:      []protocol.SigningAlg{protocol.SigningAESGMAC, protocol.SigningAESCMAC},
	}
	fields := func(count, contexts string) string {
		return "2400" + count + "0100 0000 40000000 0102030405060708090a0b0c0d0e0f10" + contexts + "0000"
	}
	hash := "0100 2600 00000000 0100 2000 0100" + strings.Repeat("00", 32)
	ciphers, signing := "0200 0600 00000000 0200 0200 0100", "0800 0600 00000000 0200 0200 0100"
	with := fields("0300", "70000000 0300") + "0003 0203 1103 000000000000" + hash + "0000" + ciphers + "0000" + signing
	without := fields("0200", "00000000 0000") + "0003 0203"
	for _, body := range []string{with, without} {
		want, err := hex.DecodeString(strings.ReplaceAll(body, " ", ""))
		if err != nil {
			t.Fatal(err)
		}
		if got := o.Request(31); got.Credits != 31 || !bytes.Equal(got.Body, want) {
			t.Errorf("an offer of %#x asks for %d credits and is sent as\n%x\nwant 31 and\n%x", o.Dialects, got.Credits, got.Body, want)
		}
		o.Dialects = o.Dialects[:2]
	}
}

// A record whose messages do not lie in it is an error. Catches a client that reads
// past a broken reply, or takes one for a shorter chain.
func TestABrokenRecordIsRefused(t *testing.T) {
	whole := smbclient.Encode(smbclient.Request{Body: make([]byte, 8)}, smbclient.Request{})
	for name, next := range map[string]uint32{"inside its own header": 56, "off its alignment": 68, "at the record's end": 136, "past it": 144} {
		rec := bytes.Clone(whole)
		copy(rec[min(int(next), len(rec)):], whole[72:]) // a header there, so that its place alone is wrong
		binary.LittleEndian.PutUint32(rec[20:], next)
		if ms, err := smbclient.Decode(rec); err == nil {
			t.Errorf("a first message whose next is %s was read as %+v", name, ms)
		}
	}
	if ms, err := smbclient.Decode(whole[:63]); err == nil {
		t.Errorf("63 bytes were read as %+v", ms)
	}
	whole[0] = 0xff
	if ms, err := smbclient.Decode(whole); err == nil {
		t.Errorf("another protocol's message was read as %+v", ms)
	}
}

// A user and a guest sign in at each dialect the server speaks, with each algorithm
// that signs and each that encrypts there. The user's messages are signed both ways,
// and then encrypted both ways, one that waits its turn in a chain and a second
// sign-in included. Catches keys that agree in the vectors and not on a connection, an
// end that takes the other's key or nonce, and a reply sent in the clear to a request
// that was not.
func TestAClientSignsInAtEachDialect(t *testing.T) {
	a := serve(t, 30*time.Second)
	offers := map[string]smbclient.Offer{
		"2.1":   {Dialects: []uint16{0x0210}},
		"3.0":   {Dialects: []uint16{0x0210, 0x0300}, Capabilities: capEncryption},
		"3.0.2": {Dialects: []uint16{0x0210, 0x0300, 0x0302}, Capabilities: capEncryption},
		"3.1.1": {Dialects: []uint16{0x0311}},
	}
	for alg, signing := range map[string]protocol.SigningAlg{"AES-CMAC": protocol.SigningAESCMAC, "AES-GMAC": protocol.SigningAESGMAC} {
		for name, cipher := range map[string]protocol.Cipher{
			"AES-128-CCM": protocol.CipherAES128CCM, "AES-128-GCM": protocol.CipherAES128GCM,
			"AES-256-CCM": protocol.CipherAES256CCM, "AES-256-GCM": protocol.CipherAES256GCM,
		} {
			offers["3.1.1, "+alg+", "+name] = smbclient.Offer{
				Dialects: []uint16{0x0302, 0x0311}, Capabilities: capEncryption,
				Ciphers: []protocol.Cipher{cipher}, Signing: []protocol.SigningAlg{signing},
			}
		}
	}
	for name, o := range offers {
		t.Run(name, func(t *testing.T) {
			c := connected(t, a, o, 32)
			guest := signedIn(t, c, asGuest())
			if m := does(t, guest, cmdEcho, empty...); guest.Flags != flagIsGuest || guest.Signer != nil || m.Status != 0 || m.Session != guest.ID {
				t.Errorf("a guest's session is flagged %#x and its request was answered %+v, want a guest's and a success", guest.Flags, m)
			}
			s := c.NewSession()
			if m, err := s.SignIn(within(t), asUser()); err != nil || m.Status != 0 || s.Flags != 0 || !s.Signed(m) {
				t.Fatalf("the sign-in was answered %+v, %v, want a signed success", m, err)
			}
			if s.Token != nil {
				t.Errorf("a session that is signed in holds the token % x for its next sign-in", s.Token)
			}
			if m := does(t, s, cmdEcho, empty...); m.Status != 0 || m.Sealed || !s.Signed(m) {
				t.Errorf("a signed request was answered %+v, want a signed success", m)
			}
			if can := o.Capabilities&capEncryption != 0; (s.Sealer != nil) != can {
				t.Fatalf("the session encrypts: %v, want %v", s.Sealer != nil, can)
			} else if !can {
				return
			}
			s.Seal = true
			then := s.Request(cmdEcho, empty...)
			then.Flags, then.Session = flagRelated, ^uint64(0)
			if err := s.Send(s.Encode(s.Request(cmdEcho, empty...), then)); err != nil {
				t.Fatal(err)
			}
			ms, err := s.Read(within(t))
			if err != nil || len(ms) != 2 {
				t.Fatalf("an encrypted chain of two was answered %+v, %v, want one record of two", ms, err)
			}
			for _, m := range ms {
				if m.Status != 0 || !m.Sealed || m.Session != s.ID {
					t.Errorf("an encrypted request was answered %+v, want an encrypted success", m)
				}
			}
			if m, err := s.SignIn(within(t), asUser()); err != nil || m.Status != 0 || !m.Sealed {
				t.Fatalf("the sign-in renewed was answered %+v, %v, want an encrypted success", m, err)
			}
			if m := does(t, s, cmdEcho, empty...); m.Status != 0 || !m.Sealed {
				t.Errorf("the request after it was answered %+v, want an encrypted success", m)
			}
		})
	}
}

// Before anyone has signed in on a connection the server runs no request on it but a
// NEGOTIATE's and what needs no session. After that a request needs a session of the
// connection's and the signature its user owes, but for an ECHO that names none, and
// a CANCEL that names none is answered nothing. Catches a command served with no
// sign-in, and a session one client can use because another has it.
func TestARequestNeedsItsSession(t *testing.T) {
	a := serve(t, 30*time.Second)
	c := connected(t, a, on311, 32)
	nobody := c.NewSession()
	if m := does(t, nobody, cmdLogoff, empty...); m.Status != statusSessionDeleted {
		t.Errorf("a LOGOFF before a sign-in was answered %+v, want STATUS_USER_SESSION_DELETED", m)
	}
	s, elsewhere := signedIn(t, c, asUser()), signedIn(t, connected(t, a, on311, 32), asUser())
	if m := does(t, nobody, cmdLogoff, empty...); m.Status != statusSessionDeleted {
		t.Errorf("a LOGOFF that names no session was answered %+v, want STATUS_USER_SESSION_DELETED", m)
	}
	if m := does(t, nobody, cmdEcho, empty...); m.Status != 0 || m.Session != 0 {
		t.Errorf("an ECHO that names no session was answered %+v, want a success", m)
	}
	for name, id := range map[string]uint64{"never started": 1 << 62, "of another connection's": elsewhere.ID} {
		nobody.ID = id
		if m := does(t, nobody, cmdEcho, empty...); m.Status != statusSessionDeleted {
			t.Errorf("an ECHO on a session %s was answered %+v, want STATUS_USER_SESSION_DELETED", name, m)
		}
	}
	nobody.ID = s.ID
	if m := does(t, nobody, cmdEcho, empty...); m.Status != statusAccessDenied {
		t.Errorf("an unsigned ECHO on a user's session was answered %+v, want STATUS_ACCESS_DENIED", m)
	}
	cancel := smbclient.Encode(smbclient.Request{Command: cmdCancel, ID: 1 << 20, Body: empty})
	if err := c.Send(cancel); err != nil {
		t.Fatal(err)
	}
	if m := does(t, s, cmdEcho, empty...); m.Status != 0 {
		t.Errorf("the request after a CANCEL that names no session was answered %+v, want a success", m)
	}
}

// A request that is changed on its way is not run: a signed one is answered
// STATUS_ACCESS_DENIED, and an encrypted one closes its connection. Nor does a reply
// that is changed carry the session's signature. Catches a signature or a tag that is
// not looked at, on either side.
func TestAChangedRequestIsRefused(t *testing.T) {
	a := serve(t, 30*time.Second)
	c := connected(t, a, on311, 32)
	s := signedIn(t, c, asUser())
	msg := s.Encode(s.Request(cmdEcho, empty...))
	msg[len(msg)-1] ^= 1
	if err := s.Send(msg); err != nil {
		t.Fatal(err)
	}
	ms, err := s.Read(within(t))
	if err != nil || ms[0].Status != statusAccessDenied || !s.Signed(ms[0]) {
		t.Fatalf("a signed request changed on its way was answered %+v, %v, want STATUS_ACCESS_DENIED, signed", ms, err)
	}
	ms[0].Raw[len(ms[0].Raw)-1] ^= 1
	if s.Signed(ms[0]) {
		t.Error("a reply changed on its way is taken for a signed one")
	}
	s.Seal = true
	if msg = s.Encode(s.Request(cmdEcho, empty...)); bytes.Contains(msg, []byte("\xfeSMB")) {
		t.Fatalf("an encrypted request shows its header: % x", msg)
	}
	msg[len(msg)-1] ^= 1
	if err := s.Send(msg); err != nil {
		t.Fatal(err)
	}
	if ms, err := s.Read(within(t)); !errors.Is(err, io.EOF) {
		t.Errorf("an encrypted request changed on its way was answered %+v, %v, want the connection closed", ms, err)
	}
}

// A connection on which nobody has signed in is closed at the handshake's deadline,
// and one with a guest's session alone is not. Catches a deadline that a session with
// no user does not end, and a client that holds a connection without signing in.
func TestTheHandshakesDeadline(t *testing.T) {
	a := serve(t, 250*time.Millisecond)
	guest := signedIn(t, connected(t, a, on311, 32), asGuest())
	idle := connected(t, a, on311, 32) // whose deadline comes after the guest's would
	if ms, err := idle.Read(within(t)); !errors.Is(err, io.EOF) {
		t.Fatalf("a connection with no session read %+v, %v, want it closed", ms, err)
	}
	if m := does(t, guest, cmdEcho, empty...); m.Status != 0 {
		t.Errorf("a guest's request past the deadline was answered %+v, want a success", m)
	}
}

// A client keeps 16 requests in flight for as long as it likes, sending one for each
// reply, whatever their order. Catches a server that runs out of credits or of
// message IDs to grant, and a client that takes one reply for another's.
func TestAClientHoldsRequestsInFlight(t *testing.T) {
	const inFlight, all = 16, 2000
	s := signedIn(t, connected(t, serve(t, 30*time.Second), on311, 32), asUser())
	waiting := map[uint64]bool{}
	next := func() {
		r := s.Request(cmdEcho, empty...)
		waiting[r.ID] = true
		if err := s.Send(s.Encode(r)); err != nil {
			t.Fatal(err)
		}
	}
	for range inFlight {
		next()
	}
	ctx := within(t)
	for sent := inFlight; len(waiting) > 0; {
		ms, err := s.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range ms {
			if !waiting[m.ID] || m.Status != 0 || !s.Signed(m) {
				t.Fatalf("with %d requests in flight the client was sent %+v, want a signed success of one", len(waiting), m)
			}
			delete(waiting, m.ID)
			if sent < all {
				next()
				sent++
			}
		}
	}
}

// answering accepts one connection of a client and sends it each of msgs, one record
// after another, once the client has sent a byte.
func answering(t *testing.T, msgs ...[]byte) *smbclient.Client {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	c, err := smbclient.Dial(t.Context(), l.Addr().(*net.TCPAddr).AddrPort())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	server, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	go func() {
		if _, err := server.Read(make([]byte, 1)); err != nil {
			return
		}
		for _, msg := range msgs {
			_, _ = server.Write(append([]byte{0, 0, 0, byte(len(msg))}, msg...))
		}
	}()
	return c
}

// A request that is put off has its final reply returned, and one that gets another
// request's reply an error. Catches a test that takes an interim reply for a success.
func TestARequestsReplyIsItsLast(t *testing.T) {
	const statusPending = 0x00000103
	reply := func(id uint64, flags, status uint32) []byte {
		msg := smbclient.Encode(smbclient.Request{Command: cmdEcho, Flags: flags, ID: id, Async: 7, Body: empty})
		binary.LittleEndian.PutUint32(msg[8:], status)
		return msg
	}
	put := answering(t, reply(0, flagAsync, statusPending), reply(0, flagAsync, statusAccessDenied))
	if m, err := put.NewSession().Do(within(t), cmdEcho, empty...); err != nil || m.Status != statusAccessDenied || m.Async != 7 {
		t.Errorf("a request that was put off returned %+v, %v, want its final reply", m, err)
	}
	if m, err := answering(t, reply(3, 0, 0)).NewSession().Do(within(t), cmdEcho, empty...); err == nil {
		t.Errorf("message 0 was answered message 3's reply, %+v, with no error", m)
	}
}

// What a client reads of a server that breaks off or says nonsense: the stream's end
// after a whole record alone is io.EOF, and a read ends with its context. Catches a
// reply cut short that a test takes for a connection closed in good order, and a
// client that waits for ever.
func TestAReadThatHasNoMessage(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	a := l.Addr().(*net.TCPAddr).AddrPort()
	sealed := make([]byte, 4+52+64)
	sealed[3] = byte(len(sealed) - 4)
	copy(sealed[4:], "\xfdSMB")
	sealed[4+36], sealed[4+42], sealed[4+44] = 64, 1, 9 // OriginalMessageSize, Flags, SessionId
	for _, tc := range []struct {
		name  string
		sends []byte
		want  error // nil: any but io.EOF
	}{
		{"nothing", nil, io.EOF},
		{"half a header", []byte{0, 0}, io.ErrUnexpectedEOF},
		{"a header with no record", []byte{0, 0, 0, 64}, io.ErrUnexpectedEOF},
		{"half a record", []byte{0, 0, 0, 64, 0xfe}, io.ErrUnexpectedEOF},
		{"a record of another transport", append([]byte{0x85, 0, 0, 64}, smbclient.Encode(smbclient.Request{})...), nil},
		{"a record of a session the client does not have", sealed, nil},
	} {
		c, err := smbclient.Dial(t.Context(), a)
		if err != nil {
			t.Fatal(err)
		}
		server, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := server.Write(tc.sends); err != nil {
			t.Fatal(err)
		}
		_ = server.Close()
		if ms, err := c.Read(within(t)); err == nil || tc.want != nil && !errors.Is(err, tc.want) || tc.want == nil && errors.Is(err, io.EOF) {
			t.Errorf("a server that sent %s was read as %+v, %v; want the error %v", tc.name, ms, err, tc.want)
		}
		_ = c.Close()
	}
	c, err := smbclient.Dial(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(time.Millisecond, cancel)
	if ms, err := c.Read(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("a read whose context ended returned %+v, %v, want context.Canceled", ms, err)
	}
}
