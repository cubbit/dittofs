package smb_test

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
)

const (
	cmdIoctl          = 0x000B
	validateNegotiate = 0x00140204

	headerLen = 64 // a message's body follows it (MS-SMB2 2.2.1.2)
	ioctlLen  = 56 // an IOCTL's fields, which its input follows (2.2.31)

	statusFsDriverRequired = 0xC000019C
)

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
func established(t *testing.T, a netip.AddrPort, neg []byte) (*smbclient.Client, reply) {
	t.Helper()
	c := dial(t, a)
	return c, negotiated(t, c, neg)
}

// joined is admin, signed in and on a tree of the share, on a new connection to a
// that sent neg, and the reply to neg.
func joined(t *testing.T, a netip.AddrPort, share string, neg []byte) (c *client, tree uint32, r reply) {
	t.Helper()
	conn := dial(t, a)
	r, err := conn.Negotiate(within(t), neg)
	if err != nil || r.Status != 0 {
		t.Fatalf("a NEGOTIATE was answered %+v, %v, want a success", r, err)
	}
	c = &client{conn.NewSession()}
	if in := c.signsIn(t, wrapped(bare())); in.Status != 0 {
		t.Fatalf("the sign-in was answered %+v, want a success", in)
	}
	return c, c.connects(t, share), r
}

// A client that repeats its NEGOTIATE is answered what the NEGOTIATE was, on
// every dialect before 3.1.1, and the connection stays (MS-SMB2 3.3.5.15.12).
func TestAValidateIsAnsweredWhatTheNegotiateWas(t *testing.T) {
	d, svc := withPassword(t)
	d.Server.Installation = [16]byte{'i', 'd', 15: 'z'}
	_, a := serve(t, d)
	for _, name := range []string{"samba-session-negotiate210-request", "samba-session-negotiate300-request", "samba-session-negotiate302-request"} {
		neg := captured(t, name)
		c, tree, r := joined(t, a, svc.Store.Share.Name, neg)
		// The response's Capabilities, Guid, SecurityMode and Dialect (2.2.32.6), from the NEGOTIATE response's (2.2.4).
		want := bytes.Join([][]byte{r.Body[24:28], r.Body[8:24], r.Body[2:4], r.Body[4:6]}, nil)
		for i := range 2 {
			got := c.asks(t, cmdIoctl, tree, ioctl(validateNegotiate, 0xFF, 24, 1, repeats(neg)))
			if got.Status != 0 || len(got.Body) != 48+24 || !bytes.Equal(got.Body[48:], want) {
				t.Fatalf("%s: validate %d was answered %+v, want a success with % x", name, i+1, got, want)
			}
		}
	}
}

// A validate that does not say what the connection's NEGOTIATE did, that comes
// on 3.1.1, or that takes less than its answer closes the connection with
// nothing sent (MS-SMB2 3.3.5.15.12).
func TestAValidateThatClosesTheConnection(t *testing.T) {
	d, svc := withPassword(t)
	_, a := serve(t, d)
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
		admin, tree, _ := joined(t, a, svc.Store.Share.Name, c.neg)
		ask := admin.Request(cmdIoctl, ioctl(validateNegotiate, 0xFF, c.room, 1, c.input)...)
		ask.Tree = tree
		send(t, admin.Client, admin.Encode(ask))
		if err := closed(admin.Client); err != nil {
			t.Errorf("a validate that says %s: %v", c.name, err)
		}
	}
}

// An IOCTL refused before its control code runs leaves the connection open,
// one that would close it once run included (MS-SMB2 3.3.5.15, RFC 22 §10).
func TestARefusedIoctlKeepsTheConnection(t *testing.T) {
	d, svc := withPassword(t)
	_, a := serve(t, d)
	neg := captured(t, "samba-session-negotiate302-request")
	admin, tree, _ := joined(t, a, svc.Store.Share.Name, neg)
	for _, c := range []struct {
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
		if r := admin.asks(t, cmdIoctl, tree, c.body); r.Status != c.status || !bytes.Equal(r.Body, errorBody) {
			t.Errorf("an IOCTL %s was answered %+v, want status %#x alone", c.name, r, c.status)
		}
	}
}

// An IOCTL of no session is answered that its session is gone. One before
// NEGOTIATE closes its connection, and nothing is answered (MS-SMB2 3.3.5.2.2).
func TestAnIoctlNeedsASession(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	_, a := serve(t, d)
	neg := captured(t, "samba-session-negotiate302-request")
	validate := ioctl(validateNegotiate, 0xFF, 24, 1, repeats(neg))
	conn, _ := established(t, a, neg)
	send(t, conn, request(cmdIoctl, 0, 0, 1, validate...))
	if rs := recv(t, conn); len(rs) != 1 || rs[0].Status != statusSessionDeleted {
		t.Errorf("an IOCTL with no session was answered %+v, want STATUS_USER_SESSION_DELETED", rs)
	}
	conn = dial(t, a)
	send(t, conn, request(cmdIoctl, 0, 0, 0, validate...))
	if err := closed(conn); err != nil {
		t.Errorf("after an IOCTL before NEGOTIATE: %v", err)
	}
}

// A copy past the server's limits is answered them, and one refused with the same
// status for another reason is the ERROR response. The related CLOSE after either runs
// (RFC 22 §16.5). Catches a refused request that leaves its chain's file open.
func TestARelatedCloseAfterACopy(t *testing.T) {
	const (
		accessAt  = 24 // in a CREATE's body (MS-SMB2 2.2.13)
		openAt    = 64 // the FileId in the body of a CREATE's reply (2.2.14)
		outputAt  = 48 // in the body of an IOCTL's reply (2.2.32)
		keyLen    = 32 // a resume key's reply (2.2.32.3)
		fileIDAt  = 8  // in an IOCTL's body and in a CLOSE's (2.2.31, 2.2.15)
		fileIDLen = 16
		closeLen  = 24
	)
	d, svc := withPassword(t)
	put(t, svc, svc.Store.Root, "file", nil)
	_, a := serve(t, d)
	c := adminOn(t, a)
	tree := c.connects(t, svc.Store.Share.Name)
	// opens is the FileId of a new open of the file.
	opens := func() []byte {
		b := shares("file")
		binary.LittleEndian.PutUint32(b[accessAt:], readWrite)
		r := c.asks(t, cmdCreate, tree, b)
		if r.Status != 0 {
			t.Fatalf("a CREATE was answered %+v, want a success", r)
		}
		return r.Body[openAt:][:fileIDLen]
	}
	about := func(id []byte, code, room uint32, input []byte) smbclient.Request {
		b := ioctl(code, 0, room, 1, input)
		copy(b[fileIDAt:], id)
		r := c.Request(cmdIoctl, b...)
		r.Tree = tree
		return r
	}
	closes := make([]byte, closeLen)
	binary.LittleEndian.PutUint16(closes, closeLen)
	limits := []byte{0, 1, 0, 0, 0, 0, 0x10, 0, 0, 0, 0, 1} // 256 chunks, 1 MiB, 16 MiB
	for _, x := range []struct {
		name  string
		count uint32
		room  uint32
		body  []byte // past the IOCTL response's fields; nil: the ERROR response
	}{
		{"past the limits", 257, 12, limits},
		{"for 8 bytes", 257, 8, nil},
	} {
		id := opens()
		key := c.chain(t, about(id, resumeKey, keyLen, nil))[0]
		if key.Status != 0 || len(key.Body) != outputAt+keyLen {
			t.Fatalf("%s: a resume key was answered %+v", x.name, key)
		}
		input := binary.LittleEndian.AppendUint64(key.Body[outputAt:][:24:24], uint64(x.count))
		rs := c.chain(t, about(id, copychunk, x.room, input), c.inChain(wire.CommandClose, bytes.Clone(closes), fileIDAt))
		if rs[0].Status != statusInvalidParameter || rs[1].Status != 0 {
			t.Fatalf("a copy %s and a related CLOSE are answered %+v, want %#x and a success", x.name, rs, statusInvalidParameter)
		}
		got, want := rs[0].Body, errorBody
		if x.body != nil {
			got, want = got[min(outputAt, len(got)):], x.body
		}
		if !bytes.HasPrefix(got, want) || len(got)-len(want) >= 8 { // padded to the CLOSE's reply
			t.Errorf("a copy %s is answered with % x, want % x", x.name, got, want)
		}
		again := bytes.Clone(closes)
		copy(again[fileIDAt:], id)
		if r := c.asks(t, wire.CommandClose, tree, again); r.Status != uint32(wire.StatusFileClosed) {
			t.Errorf("a CLOSE after a copy %s and the related one is answered %#x, want %#x", x.name, r.Status, uint32(wire.StatusFileClosed))
		}
	}

	// The limits are the body of their own reply alone: a member after them
	// that fails is answered the ERROR response.
	rs := c.chain(t, about(opens(), copychunk, 12, make([]byte, 8)), // cut short of a copy's fixed part
		c.inChain(cmdIoctl, ioctl(resumeKey, 0xFF, 8, 1, nil), fileIDAt))
	if rs[0].Status != statusInvalidParameter || len(rs[0].Body) < outputAt || !bytes.HasPrefix(rs[0].Body[outputAt:], limits) {
		t.Fatalf("a copy past the limits and a related IOCTL are answered %+v, want the limits first", rs)
	}
	if rs[1].Status != statusInvalidParameter || !bytes.HasPrefix(rs[1].Body, errorBody) || len(rs[1].Body)-len(errorBody) >= 8 { // padded, as a chain's last reply is
		t.Errorf("the IOCTL that fails after the limits is answered %#x with % x, want %#x with % x", rs[1].Status, rs[1].Body, statusInvalidParameter, errorBody)
	}
}
