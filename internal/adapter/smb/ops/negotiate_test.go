package ops

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// Statuses NEGOTIATE is refused with, written from MS-ERREF 2.3 and MS-SMB2
// 3.3.5.4, not from wire.
const statusNoPreauthOverlap core.Status = 0xC05D0000

var allDialects = settings.VersionRange{Min: "2.1", Max: "3.1.1"}

// withKeytab is a service that holds a key for an SMB service name.
func withKeytab(t *testing.T) *memory.Service {
	t.Helper()
	svc, _ := memory.WithRealm(t, "TEST.REALM", "cifs/nas.test")
	return svc
}

// node is the handlers of a node of installation 1, 2, …, 16, whose clock
// stands at 100 ns past 1970.
func node() *Handlers {
	h := &Handlers{Now: func() time.Time { return time.Unix(0, 100) }}
	for i := range h.Installation {
		h.Installation[i] = byte(i + 1)
	}
	return h
}

// nodeOver is node over rn's service, which a NEGOTIATE asks for the server's
// mechanisms.
func nodeOver(rn *adaptertest.Runner) *Handlers {
	h := node()
	h.VFS = rn.Rec
	return h
}

// negotiate runs a on a connection that serves r, and returns its status, its
// reply where it was answered one, read back by the codec, and the
// connection. The runner is told the dialect a reply is encoded at, which a
// served connection has from its handler.
func negotiate(t *testing.T, rn *adaptertest.Runner, r settings.VersionRange, a negotiateRequest) (core.Status, *negotiateResponse, *protocol.Conn) {
	t.Helper()
	c := protocol.NewConn(r)
	return send(t, rn, c, c.Highest(a.Dialects), message(t, a))
}

// message is a behind an SMB2 header.
func message(t *testing.T, a negotiateRequest) []byte {
	t.Helper()
	msg := &resources.Buf{B: append([]byte{0xFE, 'S', 'M', 'B', 64}, make([]byte, 59)...)}
	if err := a.EncodeWire(0, msg); err != nil {
		t.Fatal(err)
	}
	return msg.B
}

// send is negotiate of a message's bytes, on c, answered at dialect.
func send(t *testing.T, rn *adaptertest.Runner, c *protocol.Conn, dialect uint16, msg []byte) (core.Status, *negotiateResponse, *protocol.Conn) {
	t.Helper()
	rep := smbharness.Row(t, rn, Table(nodeOver(rn)), smbharness.Request{
		Msg: msg, Version: core.Version(dialect), State: &protocol.State{Conn: c},
	})
	if rep.Status != 0 {
		if c.Negotiated.Load() != nil {
			t.Errorf("a NEGOTIATE refused %#x left its connection negotiated", uint32(rep.Status))
		}
		return rep.Status, nil, c
	}
	return 0, readReply(t, rep.Msg[64:]), c
}

// readReply is body as a client reads it: at the dialect it states.
func readReply(t *testing.T, body []byte) *negotiateResponse {
	t.Helper()
	res := new(negotiateResponse)
	if n, err := res.DecodeWire(body, uint32(body[4])|uint32(body[5])<<8); err != nil || n != len(body) {
		t.Fatalf("the reply % x decodes %d of %d bytes: %v", body, n, len(body), err)
	}
	return res
}

// preauth and the contexts after it are what a 3.1.1 client sends.
func preauth(hashes ...uint16) negotiateContext {
	return negotiateContext{ContextType: 1, Preauth: preauthCapabilities{HashAlgorithms: hashes, Salt: []byte("salt")}}
}

func encryption(ciphers ...uint16) negotiateContext {
	return negotiateContext{ContextType: 2, Encryption: encryptionCapabilities{Ciphers: ciphers}}
}

func signing(algorithms ...uint16) negotiateContext {
	return negotiateContext{ContextType: 8, Signing: signingCapabilities{Algorithms: algorithms}}
}

func other(typ uint16, data string) negotiateContext {
	return negotiateContext{ContextType: typ, Data: []byte(data)}
}

// Each dialect's response to a client that asks every capability holds RFC
// 22's fixed values, whatever the dialect: signing enabled and required, the
// three sizes of 8 MiB, the installation's ID as the server's GUID, the
// node's time, no start time, and the mechanisms of a server with no keytab.
// The connection keeps what the client said of itself.
func TestNegotiateAnswersEachDialect(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	guid := [16]byte{0xA0, 15: 0xAF}
	for _, c := range []struct {
		offered []uint16
		dialect uint16
		caps    uint32
	}{
		{[]uint16{0x0210, 0x0202}, 0x0210, 0x06},
		{[]uint16{0x0202, 0x0210, 0x0300}, 0x0300, 0x5E},
		{[]uint16{0x0302, 0x0300}, 0x0302, 0x5E},
		{[]uint16{0x0311, 0x0302, 0x0210}, 0x0311, 0x1E},
	} {
		req := negotiateRequest{SecurityMode: 1, Capabilities: 0xFFFFFFFF, ClientGUID: guid, Dialects: c.offered}
		if c.dialect == 0x0311 {
			req.Contexts = []negotiateContext{preauth(1)}
		}
		status, got, conn := negotiate(t, rn, allDialects, req)
		if status != 0 {
			t.Errorf("offered %#x: status %#x", c.offered, uint32(status))
			continue
		}
		got.Contexts = nil
		want := negotiateResponse{
			SecurityMode: 3, DialectRevision: c.dialect, Capabilities: c.caps, ServerGUID: node().Installation,
			MaxTransactSize: 8388608, MaxReadSize: 8388608, MaxWriteSize: 8388608, SystemTime: 116444736000000001,
			SecurityBuffer: gss.Mechanisms(false),
		}
		if g, w := encoded(t, got), encoded(t, &want); !bytes.Equal(g, w) {
			t.Errorf("offered %#x: answered\n%+v\nwant\n%+v", c.offered, *got, want)
		}
		client := protocol.Client{GUID: guid, SecurityMode: 1, Capabilities: 0xFFFFFFFF, Dialects: c.offered}
		if n := conn.Negotiated.Load(); n == nil || !reflect.DeepEqual(n.Client, client) || n.Capabilities() != c.caps {
			t.Errorf("offered %#x: the connection keeps %+v, want the client %+v and capabilities %#x", c.offered, n, client, c.caps)
		}
	}
}

func encoded(t *testing.T, r *negotiateResponse) []byte {
	t.Helper()
	var out resources.Buf
	if err := r.EncodeWire(0, &out); err != nil {
		t.Fatal(err)
	}
	return out.B
}

// A NEGOTIATE is refused by MS-SMB2 3.3.5.4's rules, and leaves the
// connection with nothing negotiated.
func TestNegotiateRefuses(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	v311 := func(cs ...negotiateContext) negotiateRequest {
		return negotiateRequest{Dialects: []uint16{0x0311}, Contexts: cs}
	}
	for _, c := range []struct {
		name string
		r    settings.VersionRange
		req  negotiateRequest
		want core.Status
	}{
		{"no dialect", allDialects, negotiateRequest{}, statusInvalidParameter},
		{"2.0.2 alone", allDialects, negotiateRequest{Dialects: []uint16{0x0202}}, statusNotSupported},
		{"the wildcard, which is no dialect to offer", allDialects, negotiateRequest{Dialects: []uint16{0x02FF}}, statusNotSupported},
		{"dialects below the operator's range", settings.VersionRange{Min: "3.0", Max: "3.1.1"}, negotiateRequest{Dialects: []uint16{0x0210}}, statusNotSupported},
		{"no context", allDialects, v311(), statusInvalidParameter},
		{"no preauthentication context", allDialects, v311(encryption(1), signing(1)), statusInvalidParameter},
		{"two preauthentication contexts", allDialects, v311(preauth(1), preauth(1)), statusInvalidParameter},
		{"two encryption contexts", allDialects, v311(preauth(1), encryption(1), encryption(1)), statusInvalidParameter},
		{"two signing contexts", allDialects, v311(preauth(1), signing(1), signing(1)), statusInvalidParameter},
		{"two compression contexts", allDialects, v311(preauth(1), other(3, "a"), other(3, "a")), statusInvalidParameter},
		{"two RDMA transform contexts", allDialects, v311(other(7, "a"), preauth(1), other(7, "a")), statusInvalidParameter},
		{"a signing context of no algorithm", allDialects, v311(preauth(1), signing()), statusInvalidParameter},
		{"no SHA-512", allDialects, v311(preauth(2, 3)), statusNoPreauthOverlap},
		{"no hash", allDialects, v311(preauth()), statusNoPreauthOverlap},
	} {
		if status, _, _ := negotiate(t, rn, c.r, c.req); status != c.want {
			t.Errorf("%s: status %#x, want %#x", c.name, uint32(status), uint32(c.want))
		}
	}
}

// On 3.1.1 the response answers the preauthentication context, and the
// encryption and signing contexts where the client sent them, by the server's
// own order; a netname naming another server, two contexts of a type it does
// not know, and what it does not offer are answered nothing. Contexts sent to
// a server whose range ends below 3.1.1 are decoded and answered nothing.
func TestNegotiateAnswersContexts(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	for _, c := range []struct {
		name string
		cs   []negotiateContext
		want []negotiateContext // the salt apart
	}{
		{"the hash alone", []negotiateContext{preauth(9, 1)}, []negotiateContext{preauth(1)}},
		{"every context a client sends", []negotiateContext{
			signing(0, 1, 2), other(5, "o\x00t\x00h\x00e\x00r\x00"), encryption(1, 2, 3, 4), other(3, "compression"),
			other(6, "tls"), other(7, "rdma"), preauth(1), other(0x0100, "posix"), other(0x0100, "posix"),
		}, []negotiateContext{preauth(1), encryption(2), signing(2)}},
		{"a cipher and an algorithm the server prefers less", []negotiateContext{preauth(1), encryption(3, 1), signing(0, 1)}, []negotiateContext{preauth(1), encryption(1), signing(1)}},
		{"nothing in common but the hash", []negotiateContext{preauth(1), encryption(0x0104, 9), signing(0, 0x0102)}, []negotiateContext{preauth(1), encryption(0), signing(1)}},
		{"no cipher named", []negotiateContext{preauth(1), encryption()}, []negotiateContext{preauth(1), encryption(0)}},
		{"a netname of 1044 bytes", []negotiateContext{preauth(1), other(5, string(make([]byte, 1044)))}, []negotiateContext{preauth(1)}},
	} {
		status, got, _ := negotiate(t, rn, allDialects, negotiateRequest{Dialects: []uint16{0x0311}, Contexts: c.cs})
		if status != 0 {
			t.Errorf("%s: status %#x", c.name, uint32(status))
			continue
		}
		if len(got.Contexts) == 0 || len(got.Contexts[0].Preauth.Salt) != 32 {
			t.Errorf("%s: answered %+v, want a preauthentication context first with a salt of 32 bytes", c.name, got.Contexts)
			continue
		}
		got.Contexts[0].Preauth.Salt = []byte("salt")
		g, w := &negotiateResponse{Contexts: got.Contexts}, &negotiateResponse{Contexts: c.want}
		var gb, wb resources.Buf
		if err := g.EncodeWire(0x0311, &gb); err != nil {
			t.Fatal(err)
		}
		if err := w.EncodeWire(0x0311, &wb); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gb.B, wb.B) {
			t.Errorf("%s: answered\n%+v\nwant\n%+v", c.name, got.Contexts, c.want)
		}
	}

	status, got, _ := negotiate(t, rn, settings.VersionRange{Min: "2.1", Max: "3.0.2"}, negotiateRequest{
		Dialects: []uint16{0x0302, 0x0311}, Contexts: []negotiateContext{encryption(1), encryption(1)},
	})
	if status != 0 || got.DialectRevision != 0x0302 {
		t.Errorf("3.1.1 offered to a server that ends at 3.0.2: status %#x, %+v; want 3.0.2, its contexts answered nothing", uint32(status), got)
	}
}

// A request at each ceiling the server sets is served, and one past it refused.
// The message is built here byte by byte, since the codec writes none past a
// ceiling. Catches a ceiling lowered under what a client may send, and a list
// read without one.
func TestNegotiateServesItsCeilings(t *testing.T) {
	entry := func(typ uint16, data ...uint16) []byte { // its data given as 16-bit words
		b := binary.LittleEndian.AppendUint16(nil, typ)
		b = binary.LittleEndian.AppendUint16(b, uint16(2*len(data)))
		b = append(b, 0, 0, 0, 0)
		for _, w := range data {
			b = binary.LittleEndian.AppendUint16(b, w)
		}
		return b
	}
	list := func(n int, first ...uint16) []uint16 { return append(first, make([]uint16, n-len(first))...) }
	build := func(dialects []uint16, contexts ...[]byte) []byte {
		b := append([]byte{0xFE, 'S', 'M', 'B', 64}, make([]byte, 59)...)
		b = append(b, 36, 0, byte(len(dialects)), 0)
		b = append(b, make([]byte, 24)...)
		b = binary.LittleEndian.AppendUint32(b, uint32((len(b)+8+2*len(dialects)+7)&^7))
		b = append(b, byte(len(contexts)), 0, 0, 0)
		for _, d := range dialects {
			b = binary.LittleEndian.AppendUint16(b, d)
		}
		for _, c := range contexts {
			b = append(append(b, make([]byte, -len(b)&7)...), c...)
		}
		return b
	}
	hash := entry(contextPreauth, 1, 0, 1)
	rn := adaptertest.NewRunner(t)
	for _, c := range []struct {
		name    string
		ceiling int
		request func(n int) []byte
	}{
		{"dialects", 64, func(n int) []byte { return build(list(n, 0x0311), hash) }},
		{"contexts", 16, func(n int) []byte {
			cs := [][]byte{hash}
			for len(cs) < n {
				cs = append(cs, entry(0x0100))
			}
			return build([]uint16{0x0311}, cs...)
		}},
		{"hashes", 8, func(n int) []byte {
			return build([]uint16{0x0311}, entry(contextPreauth, list(n+2, uint16(n), 0, 1)...))
		}},
		{"ciphers", 8, func(n int) []byte {
			return build([]uint16{0x0311}, hash, entry(contextEncryption, list(n+1, uint16(n))...))
		}},
		{"signing algorithms", 8, func(n int) []byte {
			return build([]uint16{0x0311}, hash, entry(contextSigning, list(n+1, uint16(n))...))
		}},
		{"words of salt", 512, func(n int) []byte {
			return build([]uint16{0x0311}, entry(contextPreauth, list(n+3, 1, uint16(2*n), 1)...))
		}},
	} {
		for n, want := range map[int]core.Status{c.ceiling: 0, c.ceiling + 1: statusInvalidParameter} {
			if status, _, _ := send(t, rn, protocol.NewConn(allDialects), 0x0311, c.request(n)); status != want {
				t.Errorf("%d %s: status %#x, want %#x", n, c.name, uint32(status), uint32(want))
			}
		}
	}
}

// A netname longer than the server keeps does not refuse its client, which is
// answered as one that sends none. The codec writes no context as long, so
// the last one's DataLength is raised by hand over bytes added to the message.
func TestALongNetnameIsServed(t *testing.T) {
	const longest = 1044
	msg := message(t, negotiateRequest{Dialects: []uint16{0x0311}, Contexts: []negotiateContext{preauth(1), other(5, string(make([]byte, longest)))}})
	dataLength := len(msg) - longest - 6 // behind it, 4 reserved bytes, then the data
	if got := binary.LittleEndian.Uint16(msg[dataLength:]); got != longest {
		t.Fatalf("the netname's DataLength reads %d, want %d", got, longest)
	}
	rn := adaptertest.NewRunner(t)
	for _, more := range []int{1, 60000 - longest} {
		long := append(bytes.Clone(msg), make([]byte, more)...)
		binary.LittleEndian.PutUint16(long[dataLength:], uint16(longest+more))
		status, got, _ := send(t, rn, protocol.NewConn(allDialects), 0x0311, long)
		if status != 0 || len(got.Contexts) != 1 || got.Contexts[0].ContextType != 1 {
			t.Errorf("a netname of %d bytes: status %#x, %+v; want the preauthentication context alone", longest+more, uint32(status), got)
		}
	}
}

// The room a NEGOTIATE's reply is given holds the largest one coded: its
// buffer and each of its contexts at their limits, on 3.1.1, though the request is
// routed before its connection has a dialect.
func TestNegotiatesBoundHoldsItsLargestReply(t *testing.T) {
	full := negotiateContext{ContextType: contextPreauth, Preauth: preauthCapabilities{HashAlgorithms: make([]uint16, 8), Salt: make([]byte, 1024)}}
	res := negotiateResponse{SecurityBuffer: make([]byte, 1024), Contexts: []negotiateContext{full, full, full, full}}
	var out resources.Buf
	if err := res.EncodeWire(0x0311, &out); err != nil {
		t.Fatal(err)
	}
	if n, ok := negotiateBound(&core.Request{}, &negotiateRequest{}, 0); !ok || n < len(out.B) {
		t.Errorf("a NEGOTIATE's reply is given %d bytes, %v; its largest takes %d", n, ok, len(out.B))
	}
}

// A NEGOTIATE that comes while the service cannot say what keys it holds is
// served, and names NTLM alone; the next one asks again, and names Kerberos.
// Catches a client refused for it, and a list kept from an earlier NEGOTIATE.
func TestNegotiateReadsItsMechanismsEachTime(t *testing.T) {
	rn := adaptertest.NewRunnerOver(t, withKeytab)
	h := nodeOver(rn)
	rn.Faults.Fail(vfs.OpServerNames, vfs.ErrUnavailable)
	for i, kerberos := range []bool{false, true} {
		got, err := h.negotiate(t.Context(), &core.Request{State: &protocol.State{Conn: protocol.NewConn(allDialects)}}, negotiateRequest{Dialects: []uint16{0x0302}})
		if want := gss.Mechanisms(kerberos); err != nil || !bytes.Equal(got.SecurityBuffer, want) {
			t.Errorf("NEGOTIATE %d names %x, %v; want %x", i+1, got.SecurityBuffer, err, want)
		}
	}
}

// A server whose one key is for nfs/ names NTLM alone. Catches any key taken for
// one that checks an SMB client's ticket.
func TestNegotiateNamesNoKerberosForAnNFSKey(t *testing.T) {
	rn := adaptertest.NewRunnerOver(t, func(t *testing.T) *memory.Service {
		svc, _ := memory.WithRealm(t, "TEST.REALM", "nfs/nas.test")
		return svc
	})
	_, got, _ := negotiate(t, rn, allDialects, negotiateRequest{Dialects: []uint16{0x0302}})
	if want := gss.Mechanisms(false); !bytes.Equal(got.SecurityBuffer, want) {
		t.Errorf("NEGOTIATE names %x, want NTLM alone, %x", got.SecurityBuffer, want)
	}
}

// Each response carries a salt of its own (MS-SMB2 3.3.5.4).
func TestEachResponsesSaltIsItsOwn(t *testing.T) {
	rn := adaptertest.NewRunner(t)
	seen := map[string]bool{}
	for range 4 {
		_, got, _ := negotiate(t, rn, allDialects, negotiateRequest{Dialects: []uint16{0x0311}, Contexts: []negotiateContext{preauth(1)}})
		salt := string(got.Contexts[0].Preauth.Salt)
		if seen[salt] || salt == string(make([]byte, 32)) {
			t.Fatalf("the salt % x is all zero or was sent before", salt)
		}
		seen[salt] = true
	}
}

// The reference server's client gets from this server what it got from that
// one, which holds a keytab too, but for what the two decide apart: the
// security mode, the GUID, the capabilities, the time, the credits, and on 3.1.1
// the salt and the cipher.
func TestNegotiateAgainstTheReferenceServer(t *testing.T) {
	rn := adaptertest.NewRunnerOver(t, withKeytab)
	for d, version := range map[string]core.Version{"210": 0x0210, "300": 0x0300, "302": 0x0302, "311": 0x0311} {
		c := protocol.NewConn(allDialects)
		rep := smbharness.Row(t, rn, Table(nodeOver(rn)), smbharness.Request{
			Msg: golden(t, "samba-session-negotiate"+d+"-request"), Version: version, State: &protocol.State{Conn: c},
		})
		want := golden(t, "samba-session-negotiate"+d+"-reply")
		if rep.Status != 0 {
			t.Errorf("%s: status %#x", d, uint32(rep.Status))
			continue
		}
		if diff := smbharness.Diff(rep.Msg[:64], want[:64], smbharness.At("CreditResponse", 14, 2)); diff != "" {
			t.Errorf("%s: the header: %s", d, diff)
		}
		got, ref := readReply(t, rep.Msg[64:]), readReply(t, want[64:])
		if got.DialectRevision != ref.DialectRevision || got.MaxReadSize != ref.MaxReadSize || got.MaxWriteSize != ref.MaxWriteSize ||
			got.MaxTransactSize != ref.MaxTransactSize || got.ServerStartTime != ref.ServerStartTime || !bytes.Equal(got.SecurityBuffer, ref.SecurityBuffer) || len(got.Contexts) != len(ref.Contexts) {
			t.Errorf("%s: answered\n%+v\nthe reference server\n%+v", d, *got, *ref)
			continue
		}
		for i := range got.Contexts {
			if got.Contexts[i].ContextType != ref.Contexts[i].ContextType {
				t.Errorf("%s: context %d is of type %d, the reference server's %d", d, i, got.Contexts[i].ContextType, ref.Contexts[i].ContextType)
			}
		}
	}
}
