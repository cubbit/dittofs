package smb_test

import (
	"bytes"
	"encoding/binary"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/adapter"
)

const (
	cmdIoctl          = 0x000B
	validateNegotiate = 0x00140204

	headerLen = 64 // a message's body follows it (MS-SMB2 2.2.1.2)
	ioctlLen  = 56 // an IOCTL's fields, which its input follows (2.2.31)

	statusFsDriverRequired = 0xC000019C
)

// connected is SMB over the server's own stages, with every request's level
// raised to what a client that signed in and connected a tree reaches.
// Withdraw it, and sign in, once a client can.
type connected struct{ core.Protocol }

func (p connected) NewConn(c *core.Conn) core.Stages {
	s := p.Protocol.NewConn(c)
	s.Router = connectedRouter{s.Router}
	return s
}

type connectedRouter struct{ core.Router }

func (r connectedRouter) Route(h core.Header, prev *core.Request) (*core.OpTable, *core.Request, error) {
	t, q, err := r.Router.Route(h, prev)
	if q != nil {
		q.Level = core.NeedsTree
	}
	return t, q, err
}

// serveConnected starts a server over d whose every request has a tree.
func serveConnected(t *testing.T, d adapter.Deps) netip.AddrPort {
	t.Helper()
	table := ops.Table(&ops.Handlers{VFS: d.VFS, Installation: [16]byte{'i', 'd', 15: 'z'}, Now: time.Now})
	srv, err := core.NewServer(d, loopback(), core.Listener{Services: []string{"smb"}, Network: "tcp", Protocol: connected{protocol.New(table)}})
	if err != nil {
		t.Fatal(err)
	}
	return start(t, srv)
}

// ioctl is an IOCTL's body, written from MS-SMB2 2.2.31, whose FileId is
// sixteen bytes of file.
func ioctl(code uint32, file byte, room, flags uint32, input []byte) []byte {
	b := make([]byte, ioctlLen)
	binary.LittleEndian.PutUint16(b, 57)
	binary.LittleEndian.PutUint32(b[4:], code)
	copy(b[8:], bytes.Repeat([]byte{file}, 16))
	binary.LittleEndian.PutUint32(b[24:], headerLen+ioctlLen) // InputOffset
	binary.LittleEndian.PutUint32(b[28:], uint32(len(input)))
	binary.LittleEndian.PutUint32(b[44:], room) // MaxOutputResponse
	binary.LittleEndian.PutUint32(b[48:], flags)
	return append(b, input...)
}

// repeats is the VALIDATE_NEGOTIATE_INFO request (MS-SMB2 2.2.31.4) that says
// what neg, a NEGOTIATE (2.2.3), said.
func repeats(neg []byte) []byte {
	body := neg[headerLen:]
	b := bytes.Clone(body[8:28]) // Capabilities, ClientGuid
	b = append(b, body[4:6]...)  // SecurityMode
	b = append(b, body[2:4]...)  // DialectCount
	n := int(binary.LittleEndian.Uint16(body[2:]))
	return append(b, body[36:36+2*n]...)
}

// established is a new connection to a that sent neg, and the reply.
func established(t *testing.T, a netip.AddrPort, neg []byte) (net.Conn, reply) {
	t.Helper()
	c := dial(t, a)
	return c, negotiated(t, c, neg)
}

// A client that repeats its NEGOTIATE is answered what the NEGOTIATE was, on
// every dialect before 3.1.1, and the connection stays (MS-SMB2 3.3.5.15.12).
func TestAValidateIsAnsweredWhatTheNegotiateWas(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	a := serveConnected(t, d)
	for _, name := range []string{"samba-session-negotiate210-request", "samba-session-negotiate300-request", "samba-session-negotiate302-request"} {
		neg := captured(t, name)
		c, r := established(t, a, neg)
		// The response's Capabilities, Guid, SecurityMode and Dialect (2.2.32.6), from the NEGOTIATE response's (2.2.4).
		want := bytes.Join([][]byte{r.body[24:28], r.body[8:24], r.body[2:4], r.body[4:6]}, nil)
		for id := range uint64(2) {
			send(t, c, request(cmdIoctl, 0, 0, id+1, ioctl(validateNegotiate, 0xFF, 24, 1, repeats(neg))...))
			rs := recv(t, c)
			if len(rs) != 1 || rs[0].status != 0 || rs[0].id != id+1 || len(rs[0].body) != 48+24 || !bytes.Equal(rs[0].body[48:], want) {
				t.Fatalf("%s: validate %d was answered %+v, want a success with % x", name, id+1, rs, want)
			}
		}
	}
}

// A validate that does not say what the connection's NEGOTIATE did, that comes
// on 3.1.1, or that takes less than its answer closes the connection with
// nothing sent (MS-SMB2 3.3.5.15.12).
func TestAValidateThatClosesTheConnection(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	a := serveConnected(t, d)
	neg, on311 := captured(t, "samba-session-negotiate302-request"), captured(t, "samba-session-negotiate311-request")
	// edited is what neg said, with the bytes at at replaced.
	edited := func(at int, v ...byte) []byte {
		b := repeats(neg)
		copy(b[at:], v)
		return b
	}
	whole := repeats(neg)
	for _, c := range []struct {
		name  string
		neg   []byte
		input []byte
		room  uint32
	}{
		{"one more dialect, 3.1.1", neg, append(edited(22, 5), 0x11, 0x03), 24},
		{"one dialect fewer", neg, edited(22, 3), 24},
		{"its dialects in another order", neg, edited(24, 0x10, 0x02, 0x02, 0x02), 24},
		{"other capabilities", neg, edited(0, 0x3f), 24},
		{"another GUID", neg, edited(19, whole[19]^1), 24},
		{"another security mode", neg, edited(20, 1), 24},
		{"no dialect", neg, edited(22, 0), 24},
		{"half its dialects", neg, whole[:len(whole)-4], 24},
		{"nothing", neg, nil, 24},
		{"all of it, for 23 bytes", neg, whole, 23},
		{"all of it, for no byte", neg, whole, 0},
		{"all of it, on 3.1.1", on311, repeats(on311), 24},
	} {
		conn, _ := established(t, a, c.neg)
		send(t, conn, request(cmdIoctl, 0, 0, 1, ioctl(validateNegotiate, 0xFF, c.room, 1, c.input)...))
		if err := closed(conn); err != nil {
			t.Errorf("a validate that says %s: %v", c.name, err)
		}
	}
}

// An IOCTL refused before its control code runs leaves the connection open,
// one that would close it once run included (MS-SMB2 3.3.5.15, RFC 22 §10).
func TestARefusedIoctlKeepsTheConnection(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	a := serveConnected(t, d)
	neg := captured(t, "samba-session-negotiate302-request")
	conn, _ := established(t, a, neg)
	for i, c := range []struct {
		name   string
		body   []byte
		status uint32
	}{
		{"flagged no FSCTL, for no byte", ioctl(validateNegotiate, 0xFF, 0, 0, nil), statusNotSupported},
		{"flagged no FSCTL, naming a file", ioctl(validateNegotiate, 1, 24, 0, repeats(neg)), statusNotSupported},
		{"that asks for a referral", ioctl(0x00060194, 0xFF, 24, 1, nil), statusFsDriverRequired},
		{"that asks for the network interfaces", ioctl(0x001401FC, 0xFF, 24, 1, nil), statusNotSupported},
		{"whose validate names a file", ioctl(validateNegotiate, 1, 24, 1, repeats(neg)), statusInvalidParameter},
	} {
		id := uint64(i + 1)
		send(t, conn, request(cmdIoctl, 0, 0, id, c.body...))
		if rs := recv(t, conn); len(rs) != 1 || rs[0].status != c.status || rs[0].id != id || !bytes.Equal(rs[0].body, errorBody) {
			t.Errorf("an IOCTL %s was answered %+v, want status %#x alone", c.name, rs, c.status)
		}
	}
}

// No client signs in yet, so an IOCTL is answered that its session is gone. One
// before NEGOTIATE closes its connection, and nothing is answered (MS-SMB2
// 3.3.5.2.2).
func TestAnIoctlNeedsASession(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	_, a := serve(t, d)
	neg := captured(t, "samba-session-negotiate302-request")
	validate := ioctl(validateNegotiate, 0xFF, 24, 1, repeats(neg))
	conn, _ := established(t, a, neg)
	send(t, conn, request(cmdIoctl, 0, 0, 1, validate...))
	if rs := recv(t, conn); len(rs) != 1 || rs[0].status != statusSessionDeleted {
		t.Errorf("an IOCTL with no session was answered %+v, want STATUS_USER_SESSION_DELETED", rs)
	}
	conn = dial(t, a)
	send(t, conn, request(cmdIoctl, 0, 0, 0, validate...))
	if err := closed(conn); err != nil {
		t.Errorf("after an IOCTL before NEGOTIATE: %v", err)
	}
}
