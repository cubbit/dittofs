package dcerpc

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// captured is the RPC bytes of an IOCTL Samba's member server exchanged with
// Samba's client: the n bytes at offset at of the SMB2 message in the capture
// corpus's file name (MS-SMB2 2.2.31, 2.2.32's offset and count).
func captured(t testing.TB, name string, at, n int) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "wire", "testdata", "golden", name))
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
		t.Fatal(err)
	}
	if len(b) != at+n {
		t.Fatalf("%s holds %d bytes, want its RPC bytes to end it at %d", name, len(b), at+n)
	}
	return b[at:]
}

// Where the captured transceive's two messages hold their RPC bytes.
const (
	capturedBindAt, capturedBindLen = 0x78, 0x74
	capturedAckAt, capturedAckLen   = 0x70, 0x5c
)

func capturedBind(t testing.TB) []byte {
	return captured(t, "samba-tree-pipetransceive-request.hex", capturedBindAt, capturedBindLen)
}

// Samba's client binds to srvsvc as it does to Samba, and is answered Samba's
// bytes but for two fields: the association group, which each server makes
// up, and the feature this server does not grant.
func TestCapturedBindIsAnsweredAsSambaDoes(t *testing.T) {
	const features = 24 + 16 + 4 + 24 + 2 // the second result's reason, past the address, the count and the first
	ack := captured(t, "samba-tree-pipetransceive-reply.hex", capturedAckAt, capturedAckLen)
	p := pipe{t, newEndpoint(t, testInterface("srvsvc", nil))}
	got := p.send(capturedBind(t))
	if len(got) != len(ack) {
		t.Fatalf("answered %d bytes, want Samba's %d:\n  %x\n  %x", len(got), len(ack), got, ack)
	}
	if le.Uint32(got[groupAt:]) == 0 {
		t.Error("the association group is 0, which names none")
	}
	copy(ack[groupAt:], got[groupAt:groupAt+4])
	if ack[features] != 3 {
		t.Fatalf("the capture grants features %#x, want both, 3", ack[features])
	}
	ack[features] = 2
	want(t, "Samba's bind", got, ack)

	// A second pipe of its client is another connection.
	q := pipe{t, newEndpoint(t, testInterface("srvsvc", nil))}
	if again := q.send(capturedBind(t)); bytes.Equal(again[groupAt:groupAt+4], got[groupAt:groupAt+4]) {
		t.Errorf("two connections are given one association group, %x", again[groupAt:groupAt+4])
	}
}

// A bind's contexts are each answered in their place, whatever the others are,
// and only an accepted one takes calls.
func TestBindAnswersEachContext(t *testing.T) {
	accepted, noAbstract, noTransfer := answer(0, 0, ndr), answer(2, 1, noSyntax), answer(2, 2, noSyntax)
	version := func(s []byte, major, minor byte) []byte {
		s = bytes.Clone(s)
		s[16], s[18] = major, minor
		return s
	}
	for _, c := range []struct {
		name     string
		contexts [][]byte
		results  [][]byte
	}{
		{"NDR, NDR64 and features, as Windows binds", [][]byte{
			proposal(0, srvsvc, ndr), proposal(1, srvsvc, ndr64), proposal(2, srvsvc, bothFeatures),
		}, [][]byte{accepted, noTransfer, answer(3, 2, noSyntax)}},
		{"NDR64 before NDR in one context", [][]byte{proposal(0, srvsvc, ndr64, ndr)}, [][]byte{accepted}},
		{"NDR64 alone", [][]byte{proposal(0, srvsvc, ndr64)}, [][]byte{noTransfer}},
		{"another interface", [][]byte{proposal(0, wkssvc, ndr), proposal(1, srvsvc, ndr)}, [][]byte{noAbstract, accepted}},
		{"another interface at this one's version", [][]byte{proposal(0, version(wkssvc, 3, 0), ndr)}, [][]byte{noAbstract}},
		{"another major version", [][]byte{proposal(0, version(srvsvc, 2, 0), ndr)}, [][]byte{noAbstract}},
		{"a later minor version", [][]byte{proposal(0, version(srvsvc, 3, 1), ndr)}, [][]byte{noAbstract}},
		{"another version of NDR", [][]byte{proposal(0, srvsvc, version(ndr, 1, 0))}, [][]byte{noTransfer}},
		{"no transfer syntax", [][]byte{proposal(0, srvsvc)}, [][]byte{noTransfer}},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := open(t)
			got := p.send(pdu(typeBind, whole, 3, bindBody(4280, c.contexts...)))
			want(t, "the bind", got, pdu(typeBindAck, whole, 3, ackBody(4280, addressTest, c.results...)))
			for i, r := range c.results {
				id := uint16(i)
				got := p.send(call(whole, 9, id, opEcho, echo([]byte("x"))))
				if r[0] != 0 {
					want(t, "a call on a rejected context", got, fault(whole|didNotExecute, 9, id, 0x1C010003))
				} else if got[2] != typeResponse {
					t.Errorf("a call on the accepted context %d is answered %x, want a response", id, got)
				}
			}
		})
	}
}

// A bind refused whole says why, and the pipe can be bound after it.
func TestBindRefusals(t *testing.T) {
	good := pdu(typeBind, whole, 2, bindBody(4280, proposal(0, srvsvc, ndr)))
	for _, c := range []struct {
		name   string
		bind   []byte
		reason byte
	}{
		{"asks for authentication", authenticated(good), 8},
		{"proposes no context", pdu(typeBind, whole, 2, bindBody(4280)), 0},
		{"ends inside a context", pdu(typeBind, whole, 2, good[headerSize:len(good)-1]), 0},
		{"counts more contexts than it holds", func() []byte { b := bytes.Clone(good); b[contextCountAt] = 255; return b }(), 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := open(t)
			want(t, "the bind", p.send(c.bind), nak(2, c.reason))
			want(t, "a call after it", p.send(call(whole, 3, 0, opEcho, echo(nil))), fault(whole|didNotExecute, 3, 0, 0x1C010003))
			p.bindTo(4280)
		})
	}
	t.Run("a second bind", func(t *testing.T) {
		p := bound(t, 4280)
		want(t, "a second bind", p.send(good), nak(2, 0))
		response(t, p.send(call(whole, 3, 0, opEcho, echo(nil))), 3, 4280)
	})
}

// A request before any bind faults and runs nothing.
func TestRequestBeforeABindRunsNothing(t *testing.T) {
	svc := vfstest.Faults(memory.New(t))
	p := pipe{t, newEndpoint(t, testInterface("test", svc))}
	svc.Fail(vfs.OpListShares, errTest) // fires on a call that reaches the service
	want(t, "a request before a bind", p.send(call(whole, 5, 0, opCaller, nil)), fault(whole|didNotExecute, 5, 0, 0x1C010003))
	if got := svc.Disarm(); !slices.Equal(got, []vfs.Op{vfs.OpListShares}) {
		t.Errorf("the faults left armed are %v, want ListShares's: the call reached the service", got)
	}
}

// An alter_context adds a context to a binding; one that cannot is a fault,
// which leaves the binding as it was.
func TestAlterContext(t *testing.T) {
	alter := pdu(typeAlter, whole, 6, bindBody(2048, proposal(4, srvsvc, ndr), proposal(5, srvsvc, bothFeatures)))
	p := open(t)
	want(t, "an alter_context before a bind", p.send(alter), fault(whole|didNotExecute, 6, 0, 0x1C01000B))
	p.bindTo(4280)
	want(t, "an alter_context asking for authentication", p.send(authenticated(alter)), fault(whole|didNotExecute, 6, 0, 0x00000005))
	want(t, "a call on its context", p.send(call(whole, 7, 4, opEcho, echo(nil))), fault(whole|didNotExecute, 7, 4, 0x1C010003))
	want(t, "an alter_context of no context", p.send(pdu(typeAlter, whole, 6, bindBody(4280))), fault(whole|didNotExecute, 6, 0, 0x1C01000B))
	// The fragments stay the bind's, and features are a bind's to negotiate.
	want(t, "an alter_context", p.send(alter), pdu(typeAlterResp, whole, 6, ackBody(4280, noAddress, answer(0, 0, ndr), answer(2, 2, noSyntax))))
	got := p.send(call(whole, 8, 4, opEcho, echo([]byte("on four"))))
	if got[2] != typeResponse || le.Uint16(got[contextAt:]) != 4 {
		t.Errorf("a call on the context added is answered %x, want a response on context 4", got)
	}
	response(t, p.send(call(whole, 9, 0, opEcho, echo(nil))), 9, 4280)
}

// The contexts one client may have accepted are bounded, and one it has is
// accepted again there.
func TestContextsAreBounded(t *testing.T) {
	p := bound(t, 4280)
	for id := uint16(1); id < 16; id++ {
		if got := p.send(pdu(typeAlter, whole, 2, bindBody(4280, proposal(id, srvsvc, ndr)))); got[alterResultAt] != 0 {
			t.Fatalf("context %d is answered result %d, want 0, accepted", id, got[alterResultAt])
		}
	}
	got := p.send(pdu(typeAlter, whole, 2, bindBody(4280, proposal(16, srvsvc, ndr), proposal(15, srvsvc, ndr))))
	want(t, "a context past the bound, then one accepted before", got,
		pdu(typeAlterResp, whole, 2, ackBody(4280, noAddress, answer(2, 3, noSyntax), answer(0, 0, ndr))))
}

// A request arrives cut anywhere: in two writes at any byte, a byte a write,
// or in two fragments at any byte of its stub.
func TestRequestCutAnywhere(t *testing.T) {
	stub := echo([]byte("a request cut anywhere"))
	one := call(whole, 5, 0, opEcho, stub)
	p := bound(t, 4280)
	check := func(what string, at int, writes ...[]byte) {
		t.Helper()
		if got := response(t, p.send(writes...), 5, 4280); !bytes.Equal(got, stub) {
			t.Fatalf("%s at %d answers %x, want %x", what, at, got, stub)
		}
	}
	for at := range len(one) + 1 {
		check("a request in two writes, cut", at, one[:at], one[at:])
	}
	for at := range len(stub) + 1 {
		check("a request in two fragments, cut", at, call(first, 5, 0, opEcho, stub[:at]), call(last, 5, 0, opEcho, stub[at:]))
	}
	check("a request a byte a write", 0, slices.Collect(slices.Chunk(one, 1))...)
	check("a request in three fragments of one write", 0, slices.Concat(
		call(first, 5, 0, opEcho, stub[:3]), call(0, 5, 0, opEcho, stub[3:4]), call(last, 5, 0, opEcho, stub[4:])))

	// Two requests of one write are answered in their order.
	got := split(t, p.send(slices.Concat(one, call(whole, 6, 0, opEcho, echo(nil)))))
	if len(got) != 2 || le.Uint32(got[0][callIDAt:]) != 5 || le.Uint32(got[1][callIDAt:]) != 6 {
		t.Errorf("two requests of one write are answered %x, want calls 5 and 6", got)
	}
}

// An object UUID before the stub, and a verification trailer after the
// arguments, are passed over.
func TestRequestPassesOverWhatNoCallReads(t *testing.T) {
	p := bound(t, 4280)
	stub := echo([]byte("args"))
	object := call(whole|objectUUID, 5, 0, opEcho, slices.Concat(pattern(16), stub))
	if got := response(t, p.send(object), 5, 4280); !bytes.Equal(got, stub) {
		t.Errorf("a request with an object answers %x, want %x", got, stub)
	}
	trailer := slices.Concat(stub, []byte{0x8a, 0xe3, 0x13, 0x71, 0x02, 0xf4, 0x36, 0x71})
	if got := response(t, p.send(call(whole, 6, 0, opEcho, trailer)), 6, 4280); !bytes.Equal(got, stub) {
		t.Errorf("a request with a trailer answers %x, want %x", got, stub)
	}
}

// fragments is stub as a request of opnum in fragments of frag bytes.
func fragments(callID uint32, opnum uint16, stub []byte, frag int) []byte {
	var b []byte
	flags := byte(first)
	for {
		n := min(len(stub), frag-stubAt)
		if n == len(stub) {
			flags |= last
		}
		b = append(b, call(flags, callID, 0, opnum, stub[:n])...)
		if flags&last != 0 {
			return b
		}
		stub, flags = stub[n:], 0
	}
}

// A request of 256 KiB is served, and one a byte longer refused with none of
// its bytes kept, whichever fragment passes the bound.
func TestRequestBound(t *testing.T) {
	const bound256 = 256 << 10
	p := bound(t, 4280)
	stub := echo(pattern(bound256 - 4))
	if got := response(t, p.send(fragments(5, opEcho, stub, 4280)), 5, 4280); !bytes.Equal(got, stub) {
		t.Fatalf("a request of %d bytes is answered %d bytes, want its own", len(stub), len(got))
	}

	long := fragments(6, opEcho, echo(pattern(bound256-3)), 4280)
	if err := p.Write(t.Context(), as(0), long); !errors.Is(err, ErrLimit) {
		t.Fatalf("a request of %d bytes: %v, want %v", bound256+1, err, ErrLimit)
	}
	if got := p.drain(); len(got) != 0 {
		t.Errorf("a refused request is answered %x, want nothing", got)
	}
	if n := p.held(); n != 0 {
		t.Errorf("a refused request leaves %d bytes held, want none", n)
	}

	// Refused at a fragment in its middle, the rest of it is dropped as it
	// comes, and the next request served.
	middle := fragments(7, opEcho, echo(pattern(bound256+3*4280)), 4280)
	cut := len(middle) - 4280
	if err := p.Write(t.Context(), as(0), middle[:cut]); !errors.Is(err, ErrLimit) {
		t.Fatalf("a request past its bound before its last fragment: %v, want %v", err, ErrLimit)
	}
	if n := p.held(); n >= 4280 {
		t.Errorf("a request refused in its middle leaves %d bytes held, want less than a fragment", n)
	}
	got := p.send(middle[cut:], call(whole, 8, 0, opEcho, echo([]byte("next"))))
	if s := response(t, got, 8, 4280); !bytes.Equal(s, echo([]byte("next"))) {
		t.Errorf("the request after a refused one answers %x", s)
	}
}

// held is how many bytes the endpoint keeps, whatever it keeps them for.
func (p pipe) held() int {
	n := cap(p.in) + cap(p.out)
	if p.call != nil {
		n += cap(p.call.stub)
	}
	return n
}

// A call that faults leaves its binding as it was.
func TestFaultsLeaveTheBinding(t *testing.T) {
	const ran = whole
	for _, c := range []struct {
		name   string
		opnum  uint16
		stub   []byte
		flags  byte
		status uint32
	}{
		{"an unknown opnum", opNone, nil, whole | didNotExecute, 0x1C010002},
		{"arguments cut short", opEcho, echo([]byte("cut"))[:6], whole | didNotExecute, 0x000006F7},
		{"a call's own error", opFail, u32(0), ran, testStatus},
		{"an error no row maps", opFail, u32(1), ran, 0x1C000012},
		{"a reply past its room", opPast, nil, ran, 0x1C010013},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := bound(t, 4280)
			want(t, "the call", p.send(call(whole, 5, 0, c.opnum, c.stub)), fault(c.flags, 5, 0, c.status))
			known := echo([]byte("known"))
			if got := response(t, p.send(call(whole, 6, 0, opEcho, known)), 6, 4280); !bytes.Equal(got, known) {
				t.Errorf("a known call after it answers %x, want %x", got, known)
			}
		})
	}
}

// PDUs that break the protocol's order fault, take the request they belong to
// with them, and leave the binding.
func TestProtocolErrors(t *testing.T) {
	const protocolError = 0x1C01000B
	unordered := func(callID uint32) []byte { return fault(whole|didNotExecute, callID, 0, protocolError) }
	for _, c := range []struct {
		name string
		sent [][]byte
		want []byte
	}{
		{"a fragment of no request", [][]byte{call(last, 5, 0, opEcho, nil)}, unordered(5)},
		{"a fragment of another call", [][]byte{call(first, 5, 0, opEcho, nil), call(last, 6, 0, opEcho, nil)}, unordered(6)},
		{"a request inside another", [][]byte{call(first, 5, 0, opEcho, nil), call(first, 6, 0, opEcho, nil), call(last, 6, 0, opEcho, nil)}, unordered(6)},
		{"a request inside itself", [][]byte{call(first, 5, 0, opEcho, nil), call(first, 5, 0, opEcho, nil), call(last, 5, 0, opEcho, nil)}, unordered(5)},
		{"a rejected context's fragments", [][]byte{call(first, 5, 9, opEcho, nil), call(0, 5, 9, opEcho, nil), call(last, 5, 9, opEcho, nil)}, fault(whole|didNotExecute, 5, 9, 0x1C010003)},
		{"a refused request whose last fragment never comes", [][]byte{call(first, 5, 9, opEcho, nil)}, fault(whole|didNotExecute, 5, 9, 0x1C010003)},
		{"a request with authentication", [][]byte{authenticated(call(whole, 5, 0, opEcho, echo(nil)))}, fault(whole|didNotExecute, 5, 0, 0x00000005)},
		{"a request shorter than its fields", [][]byte{pdu(typeRequest, whole, 5, make([]byte, 7))}, unordered(5)},
		{"a server's PDU", [][]byte{pdu(typeResponse, whole, 5, make([]byte, 8))}, unordered(5)},
		{"authentication's third leg", [][]byte{pdu(typeAuth3, whole, 5, make([]byte, 4))}, unordered(5)},
		{"a cancel", [][]byte{pdu(typeCancel, whole, 5, nil)}, nil},
		{"an orphaned request's last fragment", [][]byte{call(first, 5, 0, opEcho, nil), pdu(typeOrphaned, whole, 5, nil), call(last, 5, 0, opEcho, nil)}, unordered(5)},
		{"an orphaned request, then another", [][]byte{call(first, 5, 0, opEcho, nil), pdu(typeOrphaned, whole, 5, nil)}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := bound(t, 4280)
			want(t, c.name, p.send(c.sent...), c.want)
			response(t, p.send(call(first, 7, 0, opEcho, nil), call(last, 7, 0, opEcho, echo(nil))), 7, 4280)
		})
	}

	// An orphan of another call leaves the one arriving.
	p := bound(t, 4280)
	stub := echo([]byte("stays"))
	got := p.send(call(first, 5, 0, opEcho, stub[:4]), pdu(typeOrphaned, whole, 4, nil), pdu(typeCancel, whole, 5, nil), call(last, 5, 0, opEcho, stub[4:]))
	if got := response(t, got, 5, 4280); !bytes.Equal(got, stub) {
		t.Errorf("a request another's orphan came inside answers %x, want %x", got, stub)
	}
}

// Bytes that are no PDU are answered once, and the pipe takes nothing after
// them, since where the next PDU begins is lost.
func TestBytesThatAreNoPDUBreakThePipe(t *testing.T) {
	change := func(b []byte, at int, v ...byte) []byte {
		b = bytes.Clone(b)
		copy(b[at:], v)
		return b
	}
	bind := pdu(typeBind, whole, 5, bindBody(4280, proposal(0, srvsvc, ndr)))
	request := call(whole, 5, 0, opEcho, echo(nil))
	refused := fault(whole|didNotExecute, 5, 0, 0x1C01000B)
	for _, c := range []struct {
		name       string
		sent, want []byte
	}{
		{"a bind of another major version", change(bind, 0, 4), nak(5, 4)},
		{"a bind of a later minor version", change(bind, 1, 2), nak(5, 4)},
		{"a request of another version", change(request, 0, 4), refused},
		{"a big-endian request", change(request, 4, 0), fault(whole|didNotExecute, 0, 0, 0x1C01000B)},
		{"a length shorter than a header", change(request, lengthAt, headerSize-1, 0), refused},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := open(t)
			want(t, c.name, p.send(c.sent), c.want)
			if err := p.Write(t.Context(), as(0), bind); !errors.Is(err, ErrBroken) {
				t.Errorf("a bind after it: %v, want %v", err, ErrBroken)
			}
			if got := p.drain(); len(got) != 0 {
				t.Errorf("a bind after it is answered %x, want nothing", got)
			}
		})
	}
	// Minor version 1 is served.
	if got := open(t).send(change(bind, 1, 1)); got[2] != typeBindAck {
		t.Errorf("a bind of version 5.1 is answered %x, want a bind_ack", got)
	}
}

// A reply is cut into fragments the client can take, flagged first and last
// where they are.
func TestReplyFragments(t *testing.T) {
	for _, c := range []struct {
		name        string
		offer, frag uint16
	}{
		{"what this side offers", 4280, 4280},
		{"more than this side offers", 65535, 4280},
		{"less", 2048, 2048},
		{"off a multiple of eight", 2047, 2040},
		{"less than every peer takes", 100, 1432},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := open(t)
			got := p.send(pdu(typeBind, whole, 1, bindBody(c.offer, proposal(0, srvsvc, ndr))))
			want(t, "the bind", got, pdu(typeBindAck, whole, 1, ackBody(c.frag, addressTest, answer(0, 0, ndr))))
			full := int(c.frag) - stubAt
			for _, n := range []int{0, 1, full - 1, full, full + 1, 2 * full, 5*full + 3} {
				got := p.send(call(whole, 5, 0, opFill, u32(uint32(n))))
				if pdus, want := len(split(t, got)), max(1, (n+full-1)/full); pdus != want {
					t.Errorf("a reply of %d bytes takes %d fragments, want %d", n, pdus, want)
				}
				if got := response(t, got, 5, int(c.frag)); !bytes.Equal(got, pattern(n)) {
					t.Errorf("a reply of %d bytes is answered %d others", n, len(got))
				}
			}
		})
	}
	// The smaller of the two sizes a client offers is the one used.
	for _, c := range []struct {
		does string
		at   int
	}{{"sends", maxXmitAt}, {"receives", maxRecvAt}} {
		b := pdu(typeBind, whole, 1, bindBody(4280, proposal(0, srvsvc, ndr)))
		le.PutUint16(b[c.at:], 2048)
		want(t, "a client that "+c.does+" 2048 bytes", open(t).send(b), pdu(typeBindAck, whole, 1, ackBody(2048, addressTest, answer(0, 0, ndr))))
	}
}

// The replies held unread are bounded at 1 MiB: a call is told the room left,
// a reply that fills it is held, and past it nothing runs until they are read.
func TestReplyBound(t *testing.T) {
	const bound1M, frag, full = 1 << 20, 4280, 4280 - stubAt
	svc := vfstest.Faults(memory.New(t))
	p := pipe{t, newEndpoint(t, testInterface("test", svc))}
	p.bindTo(frag)
	room := int(le.Uint32(response(t, p.send(call(whole, 5, 0, opRoom, u32(0))), 5, frag)))
	if want := bound1M/frag*full + bound1M%frag - stubAt; room != want {
		t.Fatalf("a call on an empty pipe has room for %d bytes, want %d", room, want)
	}

	write := func(b []byte) error { return p.Write(t.Context(), as(0), b) }
	if err := write(call(whole, 6, 0, opFill, u32(uint32(room)))); err != nil {
		t.Fatalf("a reply of %d bytes, the room there is: %v", room, err)
	}
	svc.Fail(vfs.OpListShares, errTest) // fires on a call that reaches the service
	for _, b := range [][]byte{
		call(whole, 7, 0, opCaller, nil),
		call(whole, 7, 0, opNone, nil),
		pdu(typeAlter, whole, 7, bindBody(frag, proposal(0, srvsvc, ndr))),
	} {
		if err := write(b); !errors.Is(err, ErrLimit) {
			t.Errorf("a PDU of type %d with no room for its answer: %v, want %v", b[2], err, ErrLimit)
		}
	}
	if got := svc.Disarm(); len(got) != 1 {
		t.Error("a call with no room for its answer reached the service")
	}
	b := make([]byte, bound1M+faultSize)
	n, left := p.Read(b[:100])
	if n != 100 || left != bound1M-100 {
		t.Errorf("a read of 100 bytes answers %d and leaves %d, want 100 and %d", n, left, bound1M-100)
	}
	if err := write(call(whole, 7, 0, opNone, nil)); err != nil {
		t.Errorf("a fault in the room a read made: %v", err)
	}
	n, left = p.Read(b[100:])
	if left != 0 {
		t.Errorf("a read of the rest leaves %d bytes, want none", left)
	}
	if got := response(t, b[:100+n-faultSize], 6, frag); !bytes.Equal(got, pattern(room)) {
		t.Errorf("the reply that filled the pipe is %d bytes others than sent", len(got))
	}
	response(t, p.send(call(whole, 8, 0, opEcho, echo(nil))), 8, frag)

	// A call whose reply is longer than the room left runs, and is answered a
	// fault in the reply's place.
	if err := write(call(whole, 9, 0, opFill, u32(uint32(room-faultSize)))); err != nil {
		t.Fatal(err)
	}
	if err := write(call(whole, 10, 0, opEcho, echo(pattern(64)))); err != nil {
		t.Fatalf("a call whose reply does not fit, where its fault does: %v", err)
	}
	b = b[:cap(b)]
	n, _ = p.Read(b)
	if n < faultSize {
		t.Fatalf("two calls are answered %d bytes, fewer than a fault", n)
	}
	if got := response(t, b[:n-faultSize], 9, frag); !bytes.Equal(got, pattern(room-faultSize)) {
		t.Errorf("the reply before it is %d bytes others than sent", len(got))
	}
	want(t, "a call whose reply does not fit", b[n-faultSize:n], fault(whole, 10, 0, 0x1C010013))
}

// A bind or an alter_context whose answer there is no room for settles
// nothing: a call on its context does not run, and it is accepted when sent
// again.
func TestAnswerWithNoRoomBindsNothing(t *testing.T) {
	const bound1M = 1 << 20
	result := answer(0, 0, ndr)
	for _, c := range []struct {
		name      string
		bound     bool
		sent, ack []byte
	}{
		{"a bind", false, pdu(typeBind, whole, 5, bindBody(4280, proposal(4, srvsvc, ndr))),
			pdu(typeBindAck, whole, 5, ackBody(4280, addressTest, result))},
		{"an alter_context", true, pdu(typeAlter, whole, 5, bindBody(4280, proposal(4, srvsvc, ndr))),
			pdu(typeAlterResp, whole, 5, ackBody(4280, noAddress, result))},
	} {
		t.Run(c.name, func(t *testing.T) {
			svc := vfstest.Faults(memory.New(t))
			p := pipe{t, newEndpoint(t, testInterface("test", svc))}
			if c.bound {
				p.bindTo(4280)
			}
			// Faults fill the pipe up to the most room that is too little for
			// the answer: enough for a call to run in.
			free := (len(c.ack) - 1) / faultSize
			unknown := call(whole, 1, 9, opEcho, nil)
			if err := p.Write(t.Context(), as(0), bytes.Repeat(unknown, bound1M/faultSize-free)); err != nil {
				t.Fatal(err)
			}

			svc.Fail(vfs.OpListShares, errTest) // fires on a call that reaches the service
			request := call(whole, 6, 4, opCaller, nil)
			if err := p.Write(t.Context(), as(0), slices.Concat(c.sent, request)); !errors.Is(err, ErrLimit) {
				t.Errorf("%s with no room for its answer: %v, want %v", c.name, err, ErrLimit)
			}
			if got := svc.Disarm(); len(got) != 1 {
				t.Error("a call on a context never answered reached the service")
			}
			got := p.drain()
			want(t, "a call on a context never answered", got[len(got)-faultSize:], fault(whole|didNotExecute, 6, 4, 0x1C010003))

			want(t, c.name+" sent again", p.send(c.sent), c.ack)
			if got := p.send(request); got[2] != typeResponse {
				t.Errorf("a call on its context is answered %x, want a response", got)
			}
		})
	}
}

// A write whose context has ended is refused though its turn is free, with
// none of its bytes taken.
func TestEndedWriteTakesNothing(t *testing.T) {
	p := bound(t, 4280)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for i := range 100 { // a turn and an end both ready are picked between at random
		if err := p.Write(ctx, as(0), call(whole, 5, 0, opEcho, echo(nil))); !errors.Is(err, context.Canceled) {
			t.Fatalf("write %d after its context ended: %v, want %v", i, err, context.Canceled)
		}
	}
	if got := p.drain(); len(got) != 0 {
		t.Errorf("ended writes are answered %x, want nothing", got)
	}
}

// A read while a call runs in the service finds the pipe empty at once.
func TestReadDoesNotWaitForACall(t *testing.T) {
	svc := vfstest.Faults(memory.New(t))
	p := pipe{t, newEndpoint(t, testInterface("test", svc))}
	p.bindTo(4280)
	hold := svc.Hold(vfs.OpListShares)
	wrote := make(chan error, 1)
	go func() { wrote <- p.Write(t.Context(), as(1001), call(whole, 5, 0, opCaller, nil)) }()
	<-hold.Reached()
	read := make(chan [2]int, 1)
	go func() {
		n, left := p.Read(make([]byte, 100))
		read <- [2]int{n, left}
	}()
	select {
	case got := <-read:
		if got != [2]int{} {
			t.Errorf("a read while a call runs answers %d bytes and leaves %d, want none", got[0], got[1])
		}
	case <-time.After(10 * time.Second):
		t.Error("a read waits for the call that is running")
	}
	hold.Release()
	if err := <-wrote; err != nil {
		t.Errorf("the write: %v", err)
	}
	if got := response(t, p.drain(), 5, 4280); !bytes.Equal(got, u32(1001)) {
		t.Errorf("the call answers %x, want its caller, %x", got, u32(1001))
	}
}

// A request waits for the call before it to answer, or for its own deadline;
// each is run as its own caller.
func TestCallsTakeTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc := vfstest.Faults(memory.New(t))
		p := pipe{t, newEndpoint(t, testInterface("test", svc))}
		p.bindTo(4280)
		hold := svc.Hold(vfs.OpListShares)
		wrote := make(chan error, 2)
		write := func(ctx context.Context, uid, callID uint32) {
			wrote <- p.Write(ctx, as(uid), call(whole, callID, 0, opCaller, nil))
		}
		go write(t.Context(), 1001, 5)
		<-hold.Reached()
		go write(t.Context(), 1002, 6)
		synctest.Wait() // the second waits for its turn

		if len(wrote) != 0 {
			t.Error("a write returned while the first call runs")
		}

		// A third gives up at its own deadline, with nothing run.
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		third := make(chan error, 1)
		go func() { third <- p.Write(ctx, as(1003), call(whole, 7, 0, opCaller, nil)) }()
		<-ctx.Done()
		synctest.Wait()
		select {
		case err := <-third:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("a write whose turn does not come: %v, want %v", err, context.DeadlineExceeded)
			}
		default:
			t.Error("a write waits for its turn past its deadline")
		}

		hold.Release()
		for range 2 {
			if err := <-wrote; err != nil {
				t.Errorf("a write: %v", err)
			}
		}
		want(t, "the two calls", p.drain(), slices.Concat(
			pdu(typeResponse, whole, 5, slices.Concat(u32(4), u32(0), u32(1001))),
			pdu(typeResponse, whole, 6, slices.Concat(u32(4), u32(0), u32(1002)))))
	})
}

// A call that panics gives its turn back, so the pipe is not held for ever by
// a request its connection has recovered.
func TestPanicGivesTheTurnBack(t *testing.T) {
	p := bound(t, 4280)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("a write whose service is nil did not panic")
			}
		}()
		q := pipe{t, newEndpoint(t, testInterface("test", nil))}
		q.bindTo(4280)
		p = q
		q.send(call(whole, 5, 0, opCaller, nil))
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := p.Write(ctx, as(0), call(whole, 6, 0, opEcho, echo(nil))); err != nil {
		t.Fatalf("a write after a panic: %v", err)
	}
	response(t, p.drain(), 6, 4280)
}

// A length or a count a client states takes no memory: only the bytes it sent
// do.
func TestStatedLengthsAllocateNothing(t *testing.T) {
	const slack = 4 << 10 // what serving any small PDU takes
	longest := call(first, 5, 0, opEcho, nil)
	le.PutUint16(longest[lengthAt:], 65535)
	hint := call(first, 5, 0, opEcho, nil)
	le.PutUint32(hint[hintAt:], 1<<32-1)
	contexts := pdu(typeAlter, whole, 5, bindBody(4280, proposal(0, srvsvc)))
	contexts[contextCountAt], contexts[transferCountAt] = 255, 255
	for _, c := range []struct {
		name string
		sent []byte
	}{
		{"a fragment of 64 KiB, its header alone", longest},
		{"an alloc_hint of 4 GiB", hint},
		{"255 contexts of 255 syntaxes", contexts},
		{"an array of 4 GiB", call(whole, 5, 0, opEcho, u32(1<<32-1))},
	} {
		t.Run(c.name, func(t *testing.T) {
			n, err := allocs(func() pipe { return bound(t, 4280) }, c.sent)
			if err != nil {
				t.Fatal(err)
			}
			if n > slack {
				t.Errorf("%d bytes sent allocate %d, want at most %d", len(c.sent), n, slack)
			}
		})
	}
}

// Of the answers refused for want of room, only the first may copy the replies
// held before them: the rest cost what they take themselves.
func TestRefusedRepliesCopyNothingHeld(t *testing.T) {
	const bound1M, pdus = 1 << 20, 4096
	full := func() pipe {
		p := bound(t, 4280)
		unknown := call(whole, 1, 9, opEcho, nil)
		if err := p.Write(t.Context(), as(0), bytes.Repeat(unknown, bound1M/faultSize)); err != nil {
			t.Fatal(err)
		}
		p.out = slices.Clip(p.out) // no room to spare, as replies of some sizes leave it
		return p
	}
	n, err := allocs(full, bytes.Repeat(pdu(typeAuth3, whole, 5, nil), pdus))
	if !errors.Is(err, ErrLimit) {
		t.Fatalf("PDUs with no room for their answers: %v, want %v", err, ErrLimit)
	}
	if n > 4*bound1M {
		t.Errorf("%d refused answers beside %d bytes held allocate %d, want at most %d", pdus, bound1M, n, 4*bound1M)
	}
}

// A read lets go of what was read: a few bytes left hold no buffer the size of
// the replies before them.
func TestReadLetsGoOfItsBytes(t *testing.T) {
	const reply, left = 256 << 10, 100
	p := bound(t, 4280)
	if err := p.Write(t.Context(), as(0), call(whole, 5, 0, opFill, u32(reply))); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, len(p.out)-left)
	if n, l := p.Read(b); n != len(b) || l != left {
		t.Fatalf("a read of %d bytes answers %d and leaves %d, want %d left", len(b), n, l, left)
	}
	if n := p.held(); n > 2*left {
		t.Errorf("%d bytes left unread hold %d, want at most %d", left, n, 2*left)
	}
}

// allocs is what writing sent to a pipe open makes allocates, in bytes, and
// what the write answers: the least of three writes, since the count is the
// whole process's.
func allocs(open func() pipe, sent []byte) (least uint64, err error) {
	least = math.MaxUint64
	for range 3 {
		p := open()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		err = p.Write(p.t.Context(), as(0), sent)
		runtime.ReadMemStats(&after)
		least = min(least, after.TotalAlloc-before.TotalAlloc)
	}
	return least, err
}
