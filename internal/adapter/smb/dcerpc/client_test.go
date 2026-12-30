package dcerpc

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// A client's side of the protocol, written from C706 12.6 with none of the
// package's constants or codecs, so a layout read wrong there fails here.

var le = binary.LittleEndian

const (
	first, last, didNotExecute, objectUUID = 0x01, 0x02, 0x20, 0x80
	whole                                  = first | last

	typeRequest, typeResponse, typeFault, typeBind, typeBindAck, typeBindNak = 0, 2, 3, 11, 12, 13
	typeAlter, typeAlterResp, typeAuth3, typeCancel, typeOrphaned            = 14, 15, 16, 18, 19
)

// Where a PDU's fields lie, from its first byte.
const (
	lengthAt, authLengthAt, callIDAt, headerSize = 8, 10, 12, 16
	// A request's and a response's; a fault's status follows, and a reserved word.
	hintAt, contextAt, stubAt, faultSize = 16, 20, 24, 32
	// A bind's, a bind_ack's and an alter_context's.
	maxXmitAt, maxRecvAt, groupAt = 16, 18, 20
	// A bind's or an alter_context's: how many contexts, and the first one's
	// count of transfer syntaxes, past the list's reserved bytes and its ID.
	contextCountAt, transferCountAt = 24, 24 + 4 + 2
	// An alter_context_resp's first result, past its empty address and count.
	alterResultAt = 24 + 4 + 4
)

// The syntaxes in the bytes a little-endian client sends: the UUID, then the
// version.
var (
	srvsvc = []byte{0xc8, 0x4f, 0x32, 0x4b, 0x70, 0x16, 0xd3, 0x01, 0x12, 0x78, 0x5a, 0x47, 0xbf, 0x6e, 0xe1, 0x88, 3, 0, 0, 0}
	wkssvc = []byte{0x98, 0xd0, 0xff, 0x6b, 0x12, 0xa1, 0x10, 0x36, 0x98, 0x33, 0x46, 0xc3, 0xf8, 0x7e, 0x34, 0x5a, 1, 0, 0, 0}
	ndr    = []byte{0x04, 0x5d, 0x88, 0x8a, 0xeb, 0x1c, 0xc9, 0x11, 0x9f, 0xe8, 0x08, 0x00, 0x2b, 0x10, 0x48, 0x60, 2, 0, 0, 0}
	ndr64  = []byte{0x33, 0x05, 0x71, 0x71, 0xba, 0xbe, 0x37, 0x49, 0x83, 0x19, 0xb5, 0xdb, 0xef, 0x9c, 0xcc, 0x36, 1, 0, 0, 0}
	// Bind time feature negotiation, asking for both features MS-RPCE defines.
	bothFeatures = []byte{0x2c, 0x1c, 0xb7, 0x6c, 0x12, 0x98, 0x40, 0x45, 3, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0}
	noSyntax     = make([]byte, 20)
)

// pdu is a whole PDU of body, with no authentication.
func pdu(ptype, flags byte, callID uint32, body []byte) []byte {
	b := []byte{5, 0, ptype, flags, 0x10, 0, 0, 0}
	b = le.AppendUint16(b, uint16(headerSize+len(body)))
	b = le.AppendUint16(b, 0)
	return append(le.AppendUint32(b, callID), body...)
}

// proposal is one context a bind proposes, of ID id.
func proposal(id uint16, abstract []byte, transfers ...[]byte) []byte {
	b := append(le.AppendUint16(nil, id), byte(len(transfers)), 0)
	return append(append(b, abstract...), bytes.Join(transfers, nil)...)
}

// bindBody is a bind's body offering fragments of frag bytes, in the group 7.
func bindBody(frag uint16, contexts ...[]byte) []byte {
	b := le.AppendUint32(le.AppendUint16(le.AppendUint16(nil, frag), frag), 7)
	return append(append(b, byte(len(contexts)), 0, 0, 0), bytes.Join(contexts, nil)...)
}

// authenticated is p with an NTLMSSP verifier after it: type 10, level 6, no
// padding, context 1 and eight bytes of credentials.
func authenticated(p []byte) []byte {
	p = append(bytes.Clone(p), 10, 6, 0, 0, 1, 0, 0, 0, 'N', 'T', 'L', 'M', 'S', 'S', 'P', 0)
	le.PutUint16(p[lengthAt:], uint16(len(p)))
	le.PutUint16(p[authLengthAt:], 8)
	return p
}

// call is one fragment of a request on context.
func call(flags byte, callID uint32, context, opnum uint16, stub []byte) []byte {
	b := le.AppendUint32(nil, uint32(len(stub)))
	b = le.AppendUint16(le.AppendUint16(b, context), opnum)
	return pdu(typeRequest, flags, callID, append(b, stub...))
}

// fault is the fault a client reads.
func fault(flags byte, callID uint32, context uint16, status uint32) []byte {
	b := le.AppendUint16(make([]byte, 4), context)
	b = le.AppendUint32(append(b, 0, 0), status)
	return pdu(typeFault, flags, callID, append(b, 0, 0, 0, 0))
}

// nak is the bind_nak a client reads.
func nak(callID uint32, reason byte) []byte {
	return pdu(typeBindNak, whole, callID, []byte{reason, 0, 1, 5, 0, 0, 0, 0})
}

// answer is the result of one proposed context.
func answer(result, reason byte, transfer []byte) []byte {
	return append([]byte{result, 0, reason, 0}, transfer...)
}

// ackBody is the body of a bind_ack or an alter_context_resp, whose address
// and the padding after it are given as they lie on the wire.
func ackBody(frag uint16, address []byte, results ...[]byte) []byte {
	b := le.AppendUint32(le.AppendUint16(le.AppendUint16(nil, frag), frag), 7)
	return append(append(append(b, address...), byte(len(results)), 0, 0, 0), bytes.Join(results, nil)...)
}

// addressTest is the secondary address \pipe\test: its length with its null,
// it, and the padding that aligns the results to four.
var addressTest = append([]byte{11, 0}, "\\pipe\\test\x00\x00\x00\x00"...)

// noAddress is an alter_context_resp's: an empty one, and its padding.
var noAddress = []byte{0, 0, 0, 0}

// split cuts what an endpoint answered into PDUs, by their stated lengths.
func split(t testing.TB, b []byte) [][]byte {
	t.Helper()
	var out [][]byte
	for len(b) > 0 {
		if len(b) < headerSize {
			t.Fatalf("%d bytes after the last PDU, fewer than a header: %x", len(b), b)
		}
		n := int(le.Uint16(b[lengthAt:]))
		if n < headerSize || n > len(b) {
			t.Fatalf("a PDU of %d bytes with %d left: %x", n, len(b), b[:headerSize])
		}
		out, b = append(out, b[:n]), b[n:]
	}
	return out
}

// response checks that p is the whole response to callID on context 0, in
// fragments of at most frag bytes, and returns its stub.
func response(t testing.TB, p []byte, callID uint32, frag int) []byte {
	t.Helper()
	pdus := split(t, p)
	if len(pdus) == 0 {
		t.Fatal("no response")
	}
	total := 0
	for _, p := range pdus {
		total += len(p) - stubAt
	}
	var stub []byte
	for i, p := range pdus {
		want := byte(0)
		if i == 0 {
			want |= first
		}
		if i == len(pdus)-1 {
			want |= last
		}
		if p[2] != typeResponse || p[3] != want {
			t.Fatalf("PDU %d of %d has type %d and flags %#x, want a response's, %d, and %#x: %x", i, len(pdus), p[2], p[3], typeResponse, want, p[:min(len(p), faultSize)])
		}
		if got := le.Uint32(p[callIDAt:]); got != callID {
			t.Fatalf("PDU %d answers call %d, want %d", i, got, callID)
		}
		if len(p) > frag {
			t.Fatalf("PDU %d has %d bytes, past the client's %d", i, len(p), frag)
		}
		if i < len(pdus)-1 && len(p)%8 != 0 {
			t.Fatalf("PDU %d, not the last, leaves its stub off a multiple of 8: %d bytes", i, len(p))
		}
		if got := int(le.Uint32(p[hintAt:])); got != total-len(stub) {
			t.Fatalf("PDU %d hints %d bytes left, want %d", i, got, total-len(stub))
		}
		stub = append(stub, p[stubAt:]...)
	}
	return stub
}

// The calls of the test's interface.
const (
	opEcho   = 0 // answers its bytes
	opCaller = 1 // lists the shares, then answers its caller's uid
	opFill   = 2 // answers as many bytes as asked, and is not called for more than its room
	opRoom   = 3 // answers the room its reply had
	opFail   = 4 // fails with errTest
	opNone   = 5 // no call has it
	opPast   = 6 // answers past any room
)

// errTest is an error of the test interface, with a status of its own, and
// errUnmapped one no row maps.
var (
	errTest     = errors.New("test: a call's own error")
	errUnmapped = errors.New("test: an error no row maps")
)

const testStatus = 0x1C00001A

// blob is a conformant array of bytes, the request and the reply of opEcho.
type blob struct{ b []byte }

func (m *blob) DecodeWire(b []byte, _ core.Version) (int, error) {
	r := NewReader(b)
	m.b = r.Bytes(r.Count(1))
	return r.Len(), r.Err()
}

func (m *blob) EncodeWire(_ core.Version, out *resources.Buf) error {
	w := NewWriter(out)
	w.Count(len(m.b))
	w.Bytes(m.b...)
	return w.Err()
}
func (*blob) MaxWire(core.Version) int { return 0 }
func (m *blob) IsZero() bool           { return m.b == nil }

// number is one integer.
type number struct{ n uint32 }

func (m *number) DecodeWire(b []byte, _ core.Version) (int, error) {
	r := NewReader(b)
	m.n = r.Uint32()
	return r.Len(), r.Err()
}

func (m *number) EncodeWire(_ core.Version, out *resources.Buf) error {
	w := NewWriter(out)
	w.Uint32(m.n)
	return w.Err()
}
func (*number) MaxWire(core.Version) int { return 4 }
func (m *number) IsZero() bool           { return m.n == 0 }

// raw is bytes as they are, the whole of a reply's stub.
type raw struct{ b []byte }

func (m *raw) EncodeWire(_ core.Version, out *resources.Buf) error {
	w := NewWriter(out)
	w.Bytes(m.b...)
	return w.Err()
}
func (*raw) MaxWire(core.Version) int { return 0 }
func (m *raw) IsZero() bool           { return m.b == nil }

// pattern is n bytes no two neighbouring fragments of which look alike.
func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

// testInterface is srvsvc's identifier over calls of the test's own, served
// on the pipe name.
func testInterface(name string, svc vfs.Service) Interface {
	return Interface{
		Pipe:  name,
		ID:    UUID{0x4b324fc8, 0x1670, 0x01d3, [8]byte{0x12, 0x78, 0x5a, 0x47, 0xbf, 0x6e, 0xe1, 0x88}},
		Major: 3,
		Table: core.NewOpTable(ErrorTable(core.ErrorRow{Err: errTest, Status: testStatus}), false,
			core.Row(opEcho, "Echo", core.NeedsNothing, func(_ context.Context, _ *core.Request, q blob) (blob, error) { return q, nil }),
			core.Row(opCaller, "Caller", core.NeedsNothing, func(ctx context.Context, r *core.Request, _ raws) (number, error) {
				if _, err := svc.ListShares(ctx, r.Call, ""); err != nil {
					return number{}, err
				}
				return number{r.Call.Identity.Claims.UID}, nil
			}),
			core.Row(opFill, "Fill", core.NeedsNothing, func(_ context.Context, _ *core.Request, q number) (raw, error) {
				return raw{pattern(int(q.n))}, nil
			},
				core.Hooks[number]{Bound: func(_ *core.Request, q *number, room int) (int, bool) {
					return int(q.n), int64(q.n) <= int64(room)
				}}),
			core.Row(opPast, "Past", core.NeedsNothing, func(context.Context, *core.Request, raws) (raw, error) {
				return raw{pattern(maxReply)}, nil
			}),
			core.Row(opRoom, "Room", core.NeedsNothing, func(_ context.Context, _ *core.Request, q number) (number, error) { return q, nil },
				core.Hooks[number]{Bound: func(_ *core.Request, q *number, room int) (int, bool) {
					q.n = uint32(room)
					return 4, room >= 4
				}}),
			core.Row(opFail, "Fail", core.NeedsNothing, func(_ context.Context, _ *core.Request, q number) (number, error) {
				if q.n == 0 {
					return number{}, errTest
				}
				return number{}, errUnmapped
			}),
		),
	}
}

// raws is a request with no arguments.
type raws struct{}

func (*raws) DecodeWire([]byte, core.Version) (int, error) { return 0, nil }

// pipe is an endpoint and the test's hold on it.
type pipe struct {
	t testing.TB
	*Endpoint
}

// newEndpoint is a pipe on a connection of its own, which has to be charged for
// itself and exactly the bytes it holds when the test ends, and for nothing once
// it is closed.
func newEndpoint(t testing.TB, i Interface) *Endpoint {
	pool := resources.NewBudget("connection", 64<<20)
	e, err := new(Pipes).Open(i, Client{Pool: pool})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		holds := len(e.in) + len(e.out)
		if e.call != nil {
			holds += len(e.call.stub)
		}
		if got := pool.Reserved() - pipeCharge; got != int64(holds) {
			t.Errorf("a pipe that holds %d bytes is charged %d", holds, got)
		}
		if first, again := e.Close(), e.Close(); !first || again || pool.Reserved() != 0 {
			t.Errorf("closing the pipe twice reports %t and %t and leaves %d bytes charged, want one close and none", first, again, pool.Reserved())
		}
	})
	return e
}

// open is a pipe with no client bound, for calls that reach no service.
func open(t testing.TB) pipe { return pipe{t, newEndpoint(t, testInterface("test", nil))} }

// as is the call of a client claiming uid.
func as(uid uint32) vfs.Call {
	return vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofClaimed, Claims: vfs.Claims{UID: uid}}}
}

// send writes b, which must be taken, and returns every byte answered.
func (p pipe) send(b ...[]byte) []byte {
	p.t.Helper()
	for _, b := range b {
		if err := p.Write(p.t.Context(), as(0), b); err != nil {
			p.t.Fatalf("write of %d bytes: %v", len(b), err)
		}
	}
	return p.drain()
}

func (p pipe) drain() []byte {
	b := make([]byte, len(p.out)-p.read)
	n, left := p.Read(b)
	if left != 0 {
		p.t.Fatalf("a read of %d bytes left %d", n, left)
	}
	return b[:n]
}

// bound is a pipe whose client bound context 0 with fragments of frag bytes.
func bound(t testing.TB, frag uint16) pipe {
	p := open(t)
	p.bindTo(frag)
	return p
}

func (p pipe) bindTo(frag uint16) {
	p.t.Helper()
	got := p.send(pdu(typeBind, whole, 1, bindBody(frag, proposal(0, srvsvc, ndr))))
	if len(got) < headerSize || got[2] != typeBindAck {
		p.t.Fatalf("a bind is answered %x, want a bind_ack", got)
	}
}

// want fails unless got is exactly want.
func want(t testing.TB, what string, got, want []byte) {
	t.Helper()
	if !bytes.Equal(got, want) {
		t.Errorf("%s: answered\n  %x\nwant\n  %x", what, got, want)
	}
}

// echo is opEcho's stub carrying b.
func echo(b []byte) []byte { return append(le.AppendUint32(nil, uint32(len(b))), b...) }

func u32(n uint32) []byte { return le.AppendUint32(nil, n) }
