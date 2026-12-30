package smb_test

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/smb"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
)

// captured is a message the reference server's client sent, from wire's
// golden files, its SMB2 or SMB1 header first.
func captured(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("wire/testdata/golden/" + name + ".hex")
	if err != nil {
		t.Fatal(err)
	}
	var digits strings.Builder
	for line := range strings.Lines(string(data)) {
		line, _, _ = strings.Cut(line, "#")
		digits.WriteString(strings.Join(strings.Fields(line), ""))
	}
	b, err := hex.DecodeString(digits.String())
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return b
}

// The fields of a NEGOTIATE response's body (MS-SMB2 2.2.4).
func revision(r reply) uint16     { return binary.LittleEndian.Uint16(r.body[4:]) }
func contexts(r reply) uint16     { return binary.LittleEndian.Uint16(r.body[6:]) }
func guid(r reply) string         { return string(r.body[8:24]) }
func capabilities(r reply) uint32 { return binary.LittleEndian.Uint32(r.body[24:]) }
func mechanisms(r reply) []byte {
	const lengthAt, bufferAt = 58, 64 // SecurityBufferLength's place, and the buffer's, after the fixed part
	return r.body[bufferAt:][:binary.LittleEndian.Uint16(r.body[lengthAt:])]
}

// withID is a captured message under message ID id.
func withID(msg []byte, id uint64) []byte {
	msg = bytes.Clone(msg)
	binary.LittleEndian.PutUint64(msg[24:], id)
	return msg
}

// negotiated sends msg on c and returns its one reply, a success with a body
// that grants the credits msg asks, and one to SMB1's, which cannot ask.
func negotiated(t *testing.T, c net.Conn, msg []byte) reply {
	t.Helper()
	asked := uint16(1)
	if msg[0] == 0xFE {
		asked = binary.LittleEndian.Uint16(msg[14:])
	}
	send(t, c, msg)
	rs := recv(t, c)
	if len(rs) != 1 || rs[0].status != 0 || rs[0].credits != asked || rs[0].flags != flagServerToRedir || len(rs[0].body) < 64 {
		t.Fatalf("a NEGOTIATE was answered %+v; want one success of %d credits, flagged a response, with a body", rs, asked)
	}
	return rs[0]
}

// A client of each dialect is answered it over the wire, with its contexts on
// 3.1.1 alone, and the command after it runs on the same connection. A client
// is held to the operator's range, the one its connection was accepted with.
func TestNegotiateOverTheWire(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	_, a := serve(t, d)
	for _, c := range []struct {
		request  string
		revision uint16
		contexts uint16
		caps     uint32
	}{
		{"samba-session-negotiate210-request", 0x0210, 0, 0x06},
		{"samba-session-negotiate300-request", 0x0300, 0, 0x5E},
		{"samba-session-negotiate302-request", 0x0302, 0, 0x5E},
		{"samba-session-negotiate311-request", 0x0311, 3, 0x1E},
	} {
		conn := dial(t, a)
		r := negotiated(t, conn, captured(t, c.request))
		if revision(r) != c.revision || contexts(r) != c.contexts || capabilities(r) != c.caps {
			t.Errorf("%s: answered revision %#x, %d contexts, capabilities %#x; want %#x, %d, %#x", c.request, revision(r), contexts(r), capabilities(r), c.revision, c.contexts, c.caps)
		}
		send(t, conn, request(cmdUnserved, 0, 0, 1))
		if rs := recv(t, conn); len(rs) != 1 || rs[0].status != statusNotSupported || rs[0].id != 1 {
			t.Errorf("%s: the command after it was answered %+v, want STATUS_NOT_SUPPORTED under message ID 1", c.request, rs)
		}
	}

	s := loopback()
	s.Dialects = settings.VersionRange{Min: "2.1", Max: "3.0"}
	srv, err := smb.New(d, s)
	if err != nil {
		t.Fatal(err)
	}
	if r := negotiated(t, dial(t, start(t, srv)), captured(t, "samba-session-negotiate311-request")); revision(r) != 0x0300 || contexts(r) != 0 {
		t.Errorf("a 3.1.1 client of a server that ends at 3.0 was answered %#x with %d contexts, want 0x300 and none", revision(r), contexts(r))
	}

	// A range lowered while the server serves holds the clients accepted after
	// it. One accepted before keeps the range it came to, though it negotiates
	// only now (RFC 20 section 3.6).
	live, a := serve(t, d)
	before := dial(t, a)
	for end := time.Now().Add(10 * time.Second); len(slices.Collect(live.Connections())) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the server lists no connection 10 s after a client's dial")
		}
	}
	if err := live.Reconfigure(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		accepted string
		conn     net.Conn
		revision uint16
		contexts uint16
	}{
		{"after", dial(t, a), 0x0300, 0},
		{"before", before, 0x0311, 3},
	} {
		if r := negotiated(t, c.conn, captured(t, "samba-session-negotiate311-request")); revision(r) != c.revision || contexts(r) != c.contexts {
			t.Errorf("a 3.1.1 client accepted %s the range ended at 3.0 was answered %#x with %d contexts, want %#x and %d", c.accepted, revision(r), contexts(r), c.revision, c.contexts)
		}
	}
}

// A second NEGOTIATE closes the connection with nothing sent, whatever became
// of the first, and whatever the second is: SMB2, SMB1, or one whose body does
// not decode (MS-SMB2 3.3.5.3, 3.3.5.4). Catches a first one that was refused
// before the connection counted it.
func TestASecondNegotiateClosesTheConnection(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	_, a := serve(t, d)
	first := captured(t, "samba-session-negotiate311-request")
	refused := request(cmdNegotiate, 0, 0, 0) // no body, so STATUS_INVALID_PARAMETER
	signed, malformed := bytes.Clone(first), bytes.Clone(first)
	signed[16] |= wire.FlagSigned
	malformed[4]++ // its StructureSize
	smb1 := captured(t, "multi-protocol-negotiate-request")
	for _, c := range []struct {
		name          string
		first, second []byte
	}{
		{"the same again", first, withID(first, 1)},
		{"another dialect", first, withID(captured(t, "samba-session-negotiate210-request"), 1)},
		{"one that does not decode", first, request(cmdNegotiate, 0, 0, 1)},
		{"an SMB1 one", first, smb1},
		{"after a refused one", refused, withID(first, 1)},
		{"an SMB1 one after a refused one", refused, smb1},
		{"after a signed one", signed, withID(first, 1)},
		{"a signed one after a refused one", refused, withID(signed, 1)},
		{"after one with a malformed header", malformed, withID(first, 1)},
	} {
		conn := dial(t, a)
		send(t, conn, c.first)
		recv(t, conn)
		send(t, conn, c.second)
		if err := closed(conn); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// charging is an unserved command under message ID id that spends charge
// credits and asks for one.
func charging(id uint64, charge uint16) []byte {
	b := request(cmdUnserved, 0, 0, id)
	binary.LittleEndian.PutUint16(b[6:], charge)
	binary.LittleEndian.PutUint16(b[14:], 1)
	return b
}

// A request takes the message IDs its CreditCharge covers from those the
// connection granted: one under an ID never granted, received before, or
// covered by an earlier charge closes the connection with nothing sent, and a
// CANCEL takes none (MS-SMB2 3.3.5.2.3, 3.3.5.16).
func TestAMessageIDIsReceivedOnce(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	_, a := serve(t, d)
	first := captured(t, "samba-session-negotiate311-request")
	binary.LittleEndian.PutUint16(first[14:], 4) // so IDs 1 to 4 are granted
	for _, c := range []struct {
		name     string
		answered [][]byte
		last     []byte
	}{
		{"one never granted", nil, charging(5, 1)},
		{"the NEGOTIATE's again", nil, charging(0, 1)},
		{"one received before", [][]byte{charging(2, 1)}, charging(2, 1)},
		{"a charge past the last", nil, charging(3, 3)},
		{"one an earlier charge covered", [][]byte{charging(1, 3)}, charging(3, 1)},
		{"past what a charge of 3 was granted", [][]byte{charging(1, 3), charging(4, 1), charging(5, 1), charging(6, 1)}, charging(9, 1)},
	} {
		conn := dial(t, a)
		negotiated(t, conn, first)
		for _, msg := range c.answered {
			send(t, conn, request(cmdCancel, 0, 0, binary.LittleEndian.Uint64(msg[24:])), msg)
			if rs := recv(t, conn); len(rs) != 1 || rs[0].status != statusNotSupported || rs[0].credits != 1 {
				t.Fatalf("%s: a message ID granted and not received was answered %+v, want STATUS_NOT_SUPPORTED granting one credit", c.name, rs)
			}
		}
		send(t, conn, c.last)
		if err := closed(conn); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// A malformed header takes its message ID before it is answered, as any other
// request's does: under an ID never granted or received before, it closes the
// connection with nothing sent. So does a malformed CANCEL, whose answer would
// go out under its target's message ID.
func TestAMalformedHeaderTakesItsMessageID(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	_, a := serve(t, d)
	malformed := func(cmd uint16, id uint64) []byte {
		b := request(cmd, 0, 0, id)
		binary.LittleEndian.PutUint16(b[4:], 65) // StructureSize
		return b
	}
	first := captured(t, "samba-session-negotiate311-request")
	binary.LittleEndian.PutUint16(first[14:], 4) // so IDs 1 to 4 are granted
	for _, c := range []struct {
		name     string
		answered []byte
		status   uint32
		last     []byte
	}{
		{"sent twice", malformed(cmdUnserved, 1), statusInvalidParameter, malformed(cmdUnserved, 1)},
		{"under the ID of one before it", request(cmdUnserved, 0, 0, 1), statusNotSupported, malformed(cmdUnserved, 1)},
		{"whose ID the next one uses", malformed(cmdUnserved, 1), statusInvalidParameter, request(cmdUnserved, 0, 0, 1)},
		{"under an ID never granted", malformed(cmdUnserved, 4), statusInvalidParameter, malformed(cmdUnserved, 100)},
		{"a CANCEL", malformed(cmdUnserved, 1), statusInvalidParameter, malformed(cmdCancel, 2)},
	} {
		conn := dial(t, a)
		negotiated(t, conn, first)
		send(t, conn, c.answered)
		if rs := recv(t, conn); len(rs) != 1 || rs[0].status != c.status {
			t.Fatalf("%s: the request before it was answered %+v, want status %#x", c.name, rs, c.status)
		}
		send(t, conn, c.last)
		if err := closed(conn); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// A chain spends the message ID of each member, one that is answered the failure
// before it with no call included: sent again, either closes the connection. An
// ID left unspent would hold the window, which then stops granting.
func TestAChainSpendsEachMembersMessageID(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	_, a := serve(t, d)
	for id := uint64(1); id <= 2; id++ {
		conn := dial(t, a)
		negotiated(t, conn, captured(t, "samba-session-negotiate311-request"))
		send(t, conn, append(request(cmdUnserved, 0, 64, 1), request(cmdUnserved, flagRelated, 0, 2)...))
		if rs := recv(t, conn); len(rs) != 2 || rs[0].status != statusNotSupported || rs[1].status != statusNotSupported {
			t.Fatalf("a chain of two commands the table lacks was answered %+v, want STATUS_NOT_SUPPORTED twice", rs)
		}
		send(t, conn, request(cmdUnserved, 0, 0, id))
		if err := closed(conn); err != nil {
			t.Errorf("message ID %d a second time: %v", id, err)
		}
	}
}

// An SMB1 NEGOTIATE naming "SMB 2.???" is answered the wildcard revision
// under message ID 0, with the capabilities every dialect has and the server's
// mechanisms, and the client's SMB2 NEGOTIATE then runs on the same connection; a
// second SMB1 one closes it. An SMB1 NEGOTIATE naming no SMB2 dialect, or
// 2.0.2's alone, is closed on with nothing sent (RFC 22 section 3.1).
func TestAnSMB1Negotiate(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	_, a := serve(t, d)
	smb1 := captured(t, "multi-protocol-negotiate-request")

	conn := dial(t, a)
	r := negotiated(t, conn, smb1)
	if revision(r) != 0x02FF || r.id != 0 || contexts(r) != 0 || capabilities(r) != 0x06 || !bytes.Equal(mechanisms(r), gss.Mechanisms(false)) {
		t.Errorf("answered revision %#x under message ID %d with %d contexts, capabilities %#x and mechanisms %x; want 0x2ff, 0, 0, 0x6 and NTLM", revision(r), r.id, contexts(r), capabilities(r), mechanisms(r))
	}
	if r := negotiated(t, conn, withID(captured(t, "samba-session-negotiate311-request"), 1)); revision(r) != 0x0311 {
		t.Errorf("the SMB2 NEGOTIATE after it was answered revision %#x, want 0x311", revision(r))
	}

	conn = dial(t, a)
	negotiated(t, conn, smb1)
	send(t, conn, smb1)
	if err := closed(conn); err != nil {
		t.Errorf("a second SMB1 NEGOTIATE: %v", err)
	}

	// Each has the length of the capture's, whose dialects end in "SMB 2.002"
	// and "SMB 2.???", so its counts still hold.
	for name, dialects := range map[string][2]string{
		"no SMB2 dialect": {"SMB 0.002", "SMB 0.???"},
		"2.0.2 alone":     {"SMB 2.002", "SMB 0.???"},
	} {
		msg := strings.Replace(string(smb1), "SMB 2.002", dialects[0], 1)
		msg = strings.Replace(msg, "SMB 2.???", dialects[1], 1)
		conn := dial(t, a)
		send(t, conn, []byte(msg))
		if err := closed(conn); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Every node of an installation answers one ServerGuid, its ID, and so does a
// node built again; another installation's is its own (RFC 22 section 3.1).
func TestServerGuidIsTheInstallations(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	ask := func(s adapter.Server) string {
		d := d
		d.Server = s
		_, a := serve(t, d)
		c := dial(t, a)
		defer func() { _ = c.Close() }()
		return guid(negotiated(t, c, captured(t, "samba-session-negotiate302-request")))
	}
	one, two := [16]byte{1, 15: 1}, [16]byte{2, 15: 2}
	if g := ask(adapter.Server{Installation: one, Node: one}); g != string(one[:]) {
		t.Errorf("a node answers % x, want its installation's ID % x", g, one)
	}
	if g := ask(adapter.Server{Installation: one, Node: two}); g != string(one[:]) {
		t.Errorf("a second node answers % x, want the installation's ID % x", g, one)
	}
	if g := ask(adapter.Server{Installation: two, Node: one}); g != string(two[:]) {
		t.Errorf("another installation's node answers % x, want % x", g, two)
	}
}
