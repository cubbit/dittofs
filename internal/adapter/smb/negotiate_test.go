package smb_test

import (
	"encoding/binary"
	"encoding/hex"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/smb"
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

// negotiated sends msg on c and returns its one reply, a success with a body.
func negotiated(t *testing.T, c net.Conn, msg []byte) reply {
	t.Helper()
	send(t, c, msg)
	rs := recv(t, c)
	if len(rs) != 1 || rs[0].status != 0 || rs[0].credits != 1 || rs[0].flags != flagServerToRedir || len(rs[0].body) < 64 {
		t.Fatalf("a NEGOTIATE was answered %+v; want one success of one credit, flagged a response, with a body", rs)
	}
	return rs[0]
}

// A client of each dialect is answered it over the wire, with its contexts on
// 3.1.1 alone, and the command after it runs on the same connection. A client
// is held to the operator's range.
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
}

// A second NEGOTIATE closes the connection with nothing sent, whatever became
// of the first, and whatever the second is: SMB2, SMB1, or one whose body does
// not decode (MS-SMB2 3.3.5.3, 3.3.5.4).
func TestASecondNegotiateClosesTheConnection(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	_, a := serve(t, d)
	first := captured(t, "samba-session-negotiate311-request")
	refused := request(cmdNegotiate, 0, 0, 0) // no body, so STATUS_INVALID_PARAMETER
	smb1 := captured(t, "multi-protocol-negotiate-request")
	for _, c := range []struct {
		name          string
		first, second []byte
	}{
		{"the same again", first, first},
		{"another dialect", first, captured(t, "samba-session-negotiate210-request")},
		{"one that does not decode", first, request(cmdNegotiate, 0, 0, 1)},
		{"an SMB1 one", first, smb1},
		{"after a refused one", refused, first},
		{"an SMB1 one after a refused one", refused, smb1},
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

// An SMB1 NEGOTIATE naming "SMB 2.???" is answered the wildcard revision
// under message ID 0, with the capabilities every dialect has, and the
// client's SMB2 NEGOTIATE then runs on the same connection; a second SMB1 one
// closes it. An SMB1 NEGOTIATE naming no SMB2 dialect, or 2.0.2's alone, is
// closed on with nothing sent (RFC 22 section 3.1).
func TestAnSMB1Negotiate(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	_, a := serve(t, d)
	smb1 := captured(t, "multi-protocol-negotiate-request")

	conn := dial(t, a)
	r := negotiated(t, conn, smb1)
	if revision(r) != 0x02FF || r.id != 0 || contexts(r) != 0 || capabilities(r) != 0x06 {
		t.Errorf("answered revision %#x under message ID %d with %d contexts and capabilities %#x; want 0x2ff, 0, 0, 0x6", revision(r), r.id, contexts(r), capabilities(r))
	}
	if r := negotiated(t, conn, captured(t, "samba-session-negotiate311-request")); revision(r) != 0x0311 {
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
