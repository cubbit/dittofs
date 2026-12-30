package dcerpc

import (
	"errors"

	"github.com/cubbit/dittofs/pkg/resources"
)

// The protocol's version, 5.0, and the highest minor version a peer may
// state: 5.1 adds only authentication verifiers too long for one fragment (C706
// 12.4), and none is accepted here.
const (
	rpcVersion      = 5
	rpcVersionMinor = 0
	rpcMinorMax     = 1
)

// The packet types of the connection-oriented protocol (C706 12.6.4)
// that the endpoint reads or writes.
const (
	ptypeRequest      = 0
	ptypeResponse     = 2
	ptypeFault        = 3
	ptypeBind         = 11
	ptypeBindAck      = 12
	ptypeBindNak      = 13
	ptypeAlterContext = 14
	ptypeAlterResp    = 15
	ptypeCancel       = 18
	ptypeOrphaned     = 19
)

// Flags of pfc_flags (C706 12.6.3.1).
const (
	flagFirst         = 0x01
	flagLast          = 0x02
	flagDidNotExecute = 0x20 // a fault's: the call never ran
	flagObjectUUID    = 0x80 // a request's: an object UUID precedes the stub
)

// drepLittleEndian is the first byte of the data representation label of a
// little-endian, ASCII peer (C706 14.1).
const drepLittleEndian = 0x10

// The widths of what a PDU is laid out from (C706 12.6.3.1).
const (
	uuidLen        = 16
	drepLen        = 4
	headerLen      = 4*1 + drepLen + 2*uint16Len + uint32Len          // version, minor, type and flags; label; two lengths; call ID
	responseLen    = headerLen + uint32Len + uint16Len + 2*1          // alloc_hint, context, cancel_count, reserved
	faultLen       = responseLen + uint32Len + uint32Len              // status, reserved
	syntaxLen      = uuidLen + uint32Len                              // UUID, version
	resultLen      = uint16Len + uint16Len + syntaxLen                // result, reason, transfer syntax
	fragLenAt      = 4*1 + drepLen                                    // where a header states its fragment's length
	stubAlign      = 8                                                // a stub's fragments are multiples of it but the last
	maxFragment    = 4280                                             // the longest fragment offered, Samba's and Windows' over a pipe
	mustReceive    = 1432                                             // MustRecvFragSize, the fragment every peer accepts (C706 appendix K)
	bindNakLen     = headerLen + uint16Len + 1 + 2*1 + bindNakPadding // reason, one version of two bytes
	bindNakPadding = 3
)

// The results of a proposed presentation context (C706 12.6.3.1), and the
// answer to a feature negotiation (MS-RPCE 2.2.2.4).
const (
	resultAcceptance        = 0
	resultProviderRejection = 2
	resultNegotiateAck      = 3
)

// The reasons of a rejected presentation context (C706 12.6.3.1).
const (
	reasonAbstractSyntax   = 1
	reasonTransferSyntaxes = 2
	reasonLocalLimit       = 3
)

// The reasons of a bind_nak (C706 12.6.3.1, MS-RPCE 2.2.2.5).
const (
	nakNotSpecified      = 0
	nakVersion           = 4 // PROTOCOL_VERSION_NOT_SUPPORTED
	nakAuthNotRecognized = 8
)

// The statuses of a fault (C706 appendix E, MS-RPCE 2.2.2.8's Win32 codes).
const (
	faultAccessDenied = 0x00000005
	faultBadStub      = 0x000006F7 // RPC_X_BAD_STUB_DATA
	faultOpRange      = 0x1C010002 // nca_op_rng_error
	faultUnknownIf    = 0x1C010003 // nca_unk_if
	faultProtocol     = 0x1C01000B // nca_proto_error
	faultReplyTooBig  = 0x1C010013 // nca_out_args_too_big
	faultUnspecified  = 0x1C000012 // nca_s_fault_unspec
)

// UUID is an interface's or a syntax's identifier in the fields its text form
// and NDR share.
type UUID struct {
	D1     uint32
	D2, D3 uint16
	D4     [8]byte
}

// syntax is an abstract or a transfer syntax: an interface or an encoding,
// and its version.
type syntax struct {
	id           UUID
	major, minor uint16
}

// ndr32 is NDR's transfer syntax (C706 appendix I), at the version clients
// propose, 2.0.
var ndr32 = syntax{id: UUID{0x8A885D04, 0x1CEB, 0x11C9, [8]byte{0x9F, 0xE8, 0x08, 0x00, 0x2B, 0x10, 0x48, 0x60}}, major: 2}

// features reports whether s asks for bind time feature negotiation, which a
// transfer syntax of this prefix stands for, and the features it names (MS-RPCE
// 3.3.1.5.3).
func (s syntax) features() (asked uint16, ok bool) {
	ok = s.id.D1 == 0x6CB71C2C && s.id.D2 == 0x9812 && s.id.D3 == 0x4540 && s.major == 1 && s.minor == 0
	return uint16(s.id.D4[0]), ok
}

// featureKeepOnOrphan is the one feature granted: the connection outlives a
// call its client orphans (MS-RPCE 2.2.2.14).
//
// decision: the other one MS-RPCE defines, security context multiplexing, is
// left clear though Samba grants it, since a bind that asks for RPC security is
// refused, so there is no security context to multiplex. Withdraw it with that
// refusal.
const featureKeepOnOrphan = 0x02

var (
	errVersion = errors.New("dcerpc: a protocol version other than 5.0 and 5.1")
	errDrep    = errors.New("dcerpc: a data representation other than little-endian")
	errLength  = errors.New("dcerpc: a fragment shorter than its header")
)

// header is the fields every PDU begins with (C706 12.6.3.1).
type header struct {
	ptype, flags uint8
	fragLen      uint16 // the whole PDU's
	authLen      uint16
	callID       uint32
}

// readHeader reads a PDU's header. A refused one leaves its length unknown, so
// nothing after it can be told apart; its type and, but for another data
// representation, its call are still answered.
//
// decision: a big-endian label is refused, though C706 14.1 has a receiver
// convert, since every supported client is little-endian. Withdraw it if one
// is found that is not.
func readHeader(r *Reader) (header, error) {
	v := r.Bytes(4 * 1)
	if v == nil {
		return header{}, r.Err()
	}
	h := header{ptype: v[2], flags: v[3]}
	drep := r.Bytes(drepLen)
	h.fragLen, h.authLen, h.callID = r.Uint16(), r.Uint16(), r.Uint32()
	switch {
	case r.Err() != nil:
		return h, r.Err()
	case v[0] != rpcVersion || v[1] > rpcMinorMax:
		return h, errVersion
	case drep[0] != drepLittleEndian:
		h.callID = 0
		return h, errDrep
	case h.fragLen < headerLen:
		return h, errLength
	}
	return h, nil
}

// presentation is one context a bind or an alter_context proposes: an
// interface, and the encodings the client would use for it.
type presentation struct {
	id        uint16
	abstract  syntax
	transfers []syntax
}

// bind is a bind's or an alter_context's body (C706 12.6.4.3, 12.6.4.1).
type bind struct {
	maxXmit, maxRecv uint16
	group            uint32
	contexts         []presentation
}

// readBind reads what follows a bind's header. Its lists grow as their
// elements are read, never to the counts before them.
func readBind(r *Reader) (bind, error) {
	b := bind{maxXmit: r.Uint16(), maxRecv: r.Uint16(), group: r.Uint32()}
	for range readListCount(r) {
		p := presentation{id: r.Uint16()}
		n := readCount8(r)
		p.abstract = readSyntax(r)
		for range n {
			s := readSyntax(r)
			if r.Err() != nil {
				return bind{}, r.Err()
			}
			p.transfers = append(p.transfers, s)
		}
		if r.Err() != nil {
			return bind{}, r.Err()
		}
		b.contexts = append(b.contexts, p)
	}
	return b, r.Err()
}

// readListCount reads the count of a context or result list and the three
// reserved bytes after it.
func readListCount(r *Reader) int {
	n := readCount8(r)
	r.Bytes(uint16Len)
	return n
}

// readCount8 reads a one-byte count and the reserved byte after it.
func readCount8(r *Reader) int {
	if b := r.Bytes(2 * 1); b != nil {
		return int(b[0])
	}
	return 0
}

func readSyntax(r *Reader) syntax {
	s := syntax{id: UUID{D1: r.Uint32(), D2: r.Uint16(), D3: r.Uint16()}}
	copy(s.id.D4[:], r.Bytes(len(s.id.D4)))
	s.major, s.minor = r.Uint16(), r.Uint16()
	return s
}

// request is one fragment of a request (C706 12.6.4.9).
type request struct {
	context, opnum uint16
	stub           []byte
}

// readRequest reads what follows the header h of a request that carries no
// authentication. Its alloc_hint, which a client may set to anything, and its
// object, which no interface here has, are passed over.
func readRequest(r *Reader, h header) (request, error) {
	r.Uint32()
	q := request{context: r.Uint16(), opnum: r.Uint16()}
	if h.flags&flagObjectUUID != 0 {
		r.Bytes(uuidLen)
	}
	q.stub = r.Bytes(int(h.fragLen) - r.Len())
	return q, r.Err()
}

// writeHeader writes a header over a PDU of n bytes.
func writeHeader(w *Writer, ptype, flags uint8, n int, callID uint32) {
	w.Bytes(rpcVersion, rpcVersionMinor, ptype, flags, drepLittleEndian, 0, 0, 0)
	w.Uint16(uint16(n)) //nolint:gosec // a fragment at most maxFragment long, or an ack of at most 255 results
	w.Uint16(0)
	w.Uint32(callID)
}

// result is the answer to one proposed context: accepted with syntax NDR, or
// refused for reason with none.
type result struct {
	result, reason uint16
	transfer       syntax
}

// ack is a bind_ack's or an alter_context_resp's body (C706 12.6.4.4, 12.6.4.2).
type ack struct {
	frag    uint16 // the longest fragment either side sends
	group   uint32
	address string // the pipe, on a bind_ack; empty on an alter_context_resp
	results []result
}

func appendAck(out *resources.Buf, ptype uint8, callID uint32, a ack) error {
	address := 0
	if a.address != "" {
		address = len(a.address) + 1 // its null
	}
	list := aligned(headerLen+2*uint16Len+uint32Len+uint16Len+address, uint32Len)
	w := NewWriter(out)
	writeHeader(w, ptype, flagFirst|flagLast, list+uint32Len+len(a.results)*resultLen, callID)
	w.Uint16(a.frag)
	w.Uint16(a.frag)
	w.Uint32(a.group)
	w.Uint16(uint16(address)) //nolint:gosec // a pipe's name, one of the adapter's own
	if address != 0 {
		w.Bytes([]byte(a.address)...)
		w.Bytes(0)
	}
	w.align(uint32Len)
	w.Bytes(uint8(len(a.results)), 0, 0, 0) //nolint:gosec // one for each context, whose count was a byte
	for _, r := range a.results {
		w.Uint16(r.result)
		w.Uint16(r.reason)
		w.Uint32(r.transfer.id.D1)
		w.Uint16(r.transfer.id.D2)
		w.Uint16(r.transfer.id.D3)
		w.Bytes(r.transfer.id.D4[:]...)
		w.Uint16(r.transfer.major)
		w.Uint16(r.transfer.minor)
	}
	return w.Err()
}

// appendBindNak appends the refusal of a bind, with the one version served
// (C706 12.6.4.5), padded as Samba pads it.
func appendBindNak(out *resources.Buf, callID uint32, reason uint16) error {
	w := NewWriter(out)
	writeHeader(w, ptypeBindNak, flagFirst|flagLast, bindNakLen, callID)
	w.Uint16(reason)
	w.Bytes(1, rpcVersion, rpcVersionMinor)
	w.Bytes(make([]byte, bindNakPadding)...)
	return w.Err()
}

// appendFault appends a fault (C706 12.6.4.7), flagged as one whose call never
// ran unless ran.
func appendFault(out *resources.Buf, callID uint32, context uint16, status uint32, ran bool) error {
	flags := uint8(flagFirst | flagLast)
	if !ran {
		flags |= flagDidNotExecute
	}
	w := NewWriter(out)
	writeHeader(w, ptypeFault, flags, faultLen, callID)
	w.Uint32(0) // alloc_hint: no hint
	w.Uint16(context)
	w.Bytes(0, 0) // cancel_count, reserved
	w.Uint32(status)
	w.Uint32(0)
	return w.Err()
}

// responseSize is the bytes of the response that carries a stub of n bytes in
// fragments of at most frag, one if it is empty.
func responseSize(n, frag int) int {
	full := frag - responseLen
	return n + max(1, (n+full-1)/full)*responseLen
}

// frameResponse makes b, of responseSize bytes, a call's response (C706
// 12.6.4.10) in fragments of at most frag bytes. The stub is b's last n bytes,
// and each part of it moves to its place, never past where it lay, so no other
// buffer is needed.
func frameResponse(b []byte, callID uint32, context uint16, n, frag int) {
	stub, flags := b[len(b)-n:], uint8(flagFirst)
	for {
		part := min(len(stub), frag-responseLen)
		if part == len(stub) {
			flags |= flagLast
		}
		w := NewWriter(&resources.Buf{B: b[:0:responseLen]})
		writeHeader(w, ptypeResponse, flags, responseLen+part, callID)
		w.Uint32(uint32(len(stub))) //nolint:gosec // alloc_hint, what is left of a reply held to maxReply
		w.Uint16(context)
		w.Bytes(0, 0) // cancel_count, reserved
		copy(b[responseLen:], stub[:part])
		if flags&flagLast != 0 {
			return
		}
		b, stub, flags = b[responseLen+part:], stub[part:], 0
	}
}

// fragment is the longest fragment either side sends after b: what the client
// offers, within this side's, and never below what every peer accepts. A
// multiple of stubAlign, it leaves every fragment's stub but the last one so
// too, a response's header being one.
func (b bind) fragment() uint16 {
	return max(min(b.maxXmit, b.maxRecv, maxFragment), mustReceive) &^ (stubAlign - 1)
}
