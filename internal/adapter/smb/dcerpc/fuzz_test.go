package dcerpc

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/resources"
)

// encodeSyntax and the encoders below write what the package only reads, as
// the client's side of C706 12.6 does.
func encodeSyntax(s syntax) []byte {
	b := le.AppendUint32(nil, s.id.D1)
	b = le.AppendUint16(le.AppendUint16(b, s.id.D2), s.id.D3)
	b = append(b, s.id.D4[:]...)
	return le.AppendUint16(le.AppendUint16(b, s.major), s.minor)
}

func encodeBind(h header, b bind) []byte {
	var contexts [][]byte
	for _, p := range b.contexts {
		var transfers [][]byte
		for _, s := range p.transfers {
			transfers = append(transfers, encodeSyntax(s))
		}
		contexts = append(contexts, proposal(p.id, encodeSyntax(p.abstract), transfers...))
	}
	body := bindBody(b.maxXmit, contexts...)
	p := pdu(h.ptype, h.flags, h.callID, body)
	le.PutUint16(p[maxRecvAt:], b.maxRecv)
	le.PutUint32(p[groupAt:], b.group)
	return p
}

func encodeRequest(h header, q request) []byte {
	return call(h.flags&^objectUUID, h.callID, q.context, q.opnum, q.stub)
}

// seedPDUs are a client's PDUs of every type the endpoint reads.
func seedPDUs(t testing.TB) [][]byte {
	bind := bindBody(4280, proposal(0, srvsvc, ndr), proposal(1, srvsvc, ndr64), proposal(2, srvsvc, bothFeatures))
	return [][]byte{
		capturedBind(t),
		pdu(typeBind, whole, 1, bind),
		pdu(typeAlter, whole, 2, bindBody(4280, proposal(7, srvsvc, ndr64, ndr))),
		authenticated(pdu(typeBind, whole, 1, bind)),
		call(whole, 3, 0, opEcho, echo([]byte("seed"))),
		call(whole|objectUUID, 3, 0, opEcho, slices.Concat(pattern(16), echo(nil))),
		call(first, 4, 0, opEcho, echo([]byte("cut"))[:5]),
		call(last, 4, 0, opEcho, echo([]byte("cut"))[5:]),
		call(whole, 5, 0, opFill, u32(9000)),
		call(whole, 6, 0, opNone, nil),
		pdu(typeOrphaned, whole, 4, nil),
		pdu(typeCancel, whole, 4, nil),
	}
}

// FuzzPDU decodes a PDU's header and its body as the type it states: what
// decodes, encoded again by the client's side, decodes to the same value. It
// then writes the bytes to a pipe, whole and cut in two: both are answered the
// same PDUs, each whole and of a server's types, and what is held stays within
// the bounds.
func FuzzPDU(f *testing.F) {
	seeds := seedPDUs(f)
	f.Add(slices.Concat(seeds[1:]...), uint16(100))
	for _, p := range seeds {
		f.Add(p, uint16(20))
		f.Add(slices.Concat(seeds[1], p), uint16(130))
	}
	for _, p := range [][]byte{call(whole, 5, 0, opCaller, nil), call(whole, 5, 0, opFill, u32(1<<32-1))} {
		f.Add(slices.Concat(seeds[1], p), uint16(130))
	}
	f.Fuzz(func(t *testing.T, b []byte, cut uint16) {
		roundTrip(t, b)
		at := min(int(cut), len(b))
		one, two := answered(t, b), answered(t, b[:at], b[at:])
		if !bytes.Equal(one, two) {
			t.Errorf("one write is answered\n  %x\nand two\n  %x", one, two)
		}
	})
}

// roundTrip checks the PDU b begins with, if it does with one.
func roundTrip(t *testing.T, b []byte) {
	h, v, err := decodePDU(b)
	if err != nil || h.authLen != 0 {
		return
	}
	var again []byte
	switch v := v.(type) {
	case request:
		again = encodeRequest(h, v)
	case bind:
		again = encodeBind(h, v)
	}
	h2, v2, err := decodePDU(again)
	if err != nil {
		t.Fatalf("%+v encodes to %x, which is refused: %v", v, again, err)
	}
	if h2.ptype != h.ptype || h2.callID != h.callID || !reflect.DeepEqual(v, v2) {
		t.Errorf("decoded %+v %+v, and encoded and decoded again %+v %+v", h, v, h2, v2)
	}
}

func decodePDU(b []byte) (header, any, error) {
	h, err := readHeader(NewReader(b))
	if err != nil {
		return h, nil, err
	}
	if int(h.fragLen) > len(b) {
		return h, nil, errShort
	}
	r := NewReader(b[:h.fragLen])
	r.Bytes(headerLen)
	if h.ptype == ptypeRequest {
		q, err := readRequest(r, h)
		return h, q, err
	}
	v, err := readBind(r)
	return h, v, err
}

// answered is what a new pipe answers to writes, but for the association group
// a bind that names none is given, which is made up.
func answered(t *testing.T, writes ...[]byte) []byte {
	p := open(t)
	delete(p.iface.Table.Ops, opCaller) // it reaches a service, and this pipe has none
	delete(p.iface.Table.Ops, opPast)   // each call of it builds 1 MiB and is refused
	for _, w := range writes {
		if err := p.Write(t.Context(), as(0), w); err != nil && !errors.Is(err, ErrLimit) && !errors.Is(err, ErrBroken) {
			t.Fatalf("a write is refused %v", err)
		}
	}
	if n := len(p.out) - p.read; n > maxReply {
		t.Fatalf("%d bytes of replies held, past %d", n, maxReply)
	}
	if p.call != nil && len(p.call.stub) > maxRequest {
		t.Fatalf("%d bytes of a request held, past %d", len(p.call.stub), maxRequest)
	}
	out := p.drain()
	for _, p := range split(t, out) {
		switch p[2] {
		case typeResponse, typeFault, typeBindNak:
		case typeBindAck, typeAlterResp:
			if le.Uint32(p[groupAt:]) == 0 {
				t.Fatal("answered the association group 0")
			}
			le.PutUint32(p[groupAt:], 0)
		default:
			t.Fatalf("answered a PDU of type %d", p[2])
		}
	}
	return out
}

// FuzzNDR reads data as the values shape names, one a byte, writes them with a
// Writer and reads them again: the same values, over no more bytes than the
// writer wrote, which are those it counted with no buffer.
func FuzzNDR(f *testing.F) {
	const kinds = 7
	f.Add([]byte{0, 2, 2, 2, 3, 4, 5, 6}, ndrVector)
	f.Add([]byte{4}, []byte{3, 0, 0, 0, 0, 0, 0, 0, 3, 0, 0, 0, 'a', 0, 'b', 0, 0, 0})
	f.Add([]byte{1, 6}, []byte{1, 0, 0, 0, 255, 255, 255, 255})
	read := func(r *Reader, shape []byte) []any {
		var vs []any
		for _, k := range shape {
			switch k % kinds {
			case 0:
				vs = append(vs, r.Uint16())
			case 1:
				vs = append(vs, r.Uint32())
			case 2:
				vs = append(vs, r.Pointer())
			case 3:
				vs = append(vs, r.Bytes(1))
			case 4:
				vs = append(vs, r.String())
			case 5:
				vs = append(vs, chars(r.Chars()))
			case 6:
				array := make([]uint16, r.Count(2))
				for i := range array {
					array[i] = r.Uint16()
				}
				vs = append(vs, array)
			}
			if r.Err() != nil {
				return nil
			}
		}
		return vs
	}
	f.Fuzz(func(t *testing.T, shape, data []byte) {
		r := NewReader(data)
		vs := read(r, shape)
		if r.Len() > len(data) {
			t.Fatalf("%d bytes read of %d", r.Len(), len(data))
		}
		if r.Err() != nil {
			return
		}
		write := func(out *resources.Buf) error {
			w := NewWriter(out)
			for _, v := range vs {
				switch v := v.(type) {
				case uint16:
					w.Uint16(v)
				case uint32:
					w.Uint32(v)
				case bool:
					w.Pointer(v)
				case []byte:
					w.Bytes(v...)
				case string:
					w.String(v)
				case chars:
					w.Chars(string(v))
				case []uint16:
					w.Count(len(v))
					for _, u := range v {
						w.Uint16(u)
					}
				}
			}
			return w.Err()
		}
		n, err := measure(write)
		if err != nil {
			t.Fatal(err)
		}
		out := resources.Buf{B: make([]byte, 0, n)}
		if err := write(&out); err != nil || len(out.B) != n {
			t.Fatalf("%d bytes counted, and then %d written, %v", n, len(out.B), err)
		}
		again := NewReader(out.B)
		if got := read(again, shape); again.Err() != nil || !reflect.DeepEqual(got, vs) || again.Len() != len(out.B) {
			t.Errorf("read %v, then of its own bytes %v, %v, %d of %d", describe(vs), describe(got), again.Err(), again.Len(), len(out.B))
		}
	})
}

// chars is a counted string, told from a [string].
type chars string

func describe(vs []any) string { return fmt.Sprintf("%#v", vs) }
