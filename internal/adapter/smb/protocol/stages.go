// Package protocol adapts SMB2's codecs to core: the framer, the header stage
// that decodes a request's header and encodes its reply's, and the router
// that hands every request to SMB's one table, joined in Protocol (RFC 20
// §4.7, §4.8).
package protocol

import (
	"errors"
	"sync/atomic"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
)

var (
	_ core.HeaderCodec = headerStage{}
	_ core.Header      = (*header)(nil)
	_ core.Router      = (*router)(nil)
)

var (
	errForeign = errors.New("smb: a header this stage did not decode")

	// ErrCancel is a CANCEL, which is answered nothing (MS-SMB2 3.3.5.16): the
	// router refuses it, and the stages' table maps this to a row with no reply.
	ErrCancel = errors.New("smb: a CANCEL is answered nothing")
)

// header is a request's SMB2 header, where it lies in its record and the
// connection it came on.
//
// decision: a header is a view of its record, a pointer to its 64 bytes. It is
// valid while the record's Buf is retained, which core does for a request's
// life but a park's: that it releases once the handler returns ErrParked,
// having taken Final's header, which must not point into the record (RFC 20
// section 4.7). Its offsets are kept beside it, since NextCommand counts from
// its own header and Next from the record's start; writing them into the
// protocol ID, already checked, would change bytes a signature covers.
// Withdraw the view, and copy the fields out, if core ever reads a header
// after it releases the record.
//
// ponytail: each header allocates once. Make it with the request and State
// Route allocates, or one array for a record, if a profile shows it.
type header struct {
	h     *wire.Header
	conn  *Conn
	state *State // its request's, once Route set it; nil for one refused before
	off   int    // where it lies in its record
	next  int    // the record's offset of the next member: 0 for the last, pastEnd for a refused step

	flaw    error // what is wrong with it, for Unwrap to refuse
	granted bool  // its reply was encoded once, and grant is what it grants
	grant   uint16

	preauth Preauth // a NEGOTIATE's record, hashed for the connection's hash; zero for any other header
}

// Op is the header's command, or OpMultiProtocol for an SMB1 NEGOTIATE's.
func (v *header) Op() uint32 {
	if v.h == &multiProtocol {
		return OpMultiProtocol
	}
	return uint32(v.h.Command())
}

// Version is the connection's negotiated dialect (RFC 20 §4.7), 0 until it
// has one. It is read at each call, so the reply to the NEGOTIATE that fixes
// the dialect is encoded at it. So is one routed before it and encoded after,
// whose room was reckoned at 0: a reply that grows with the dialect must bound
// itself at the highest, as NEGOTIATE's does.
func (v *header) Version() core.Version { return core.Version(v.conn.dialect()) }

// Next is the record's offset of the next member; 0 for the last.
func (v *header) Next() int { return v.next }

// Related reports SMB2_FLAGS_RELATED_OPERATIONS: the member takes its
// session, tree and file from the one before it (MS-SMB2 2.2.1.2, 3.3.5.2.7.2).
func (v *header) Related() bool { return v.h.Flags()&wire.FlagRelatedOperations != 0 }

// pastEnd is an offset past the end of every record: a Direct TCP header
// counts at most MaxRecord bytes. It is the Next of a header refused for its
// NextCommand, a step the walk refuses, so the chain ends there and the
// replies before it go out before the connection closes (RFC 20 §4.7, RFC 22
// §16.5).
const pastEnd = wire.MaxRecord + 1

// multiProtocol stands for the header of an SMB1 NEGOTIATE, which has none of
// SMB2's: a NEGOTIATE's with every other field 0, whose reply is the one
// MS-SMB2 3.3.5.3.1 describes. Nothing writes it.
var multiProtocol = wire.Header{0xFE, 'S', 'M', 'B', wire.HeaderLen}

// headerStage is SMB2's core.HeaderCodec on one connection.
type headerStage struct{ conn *Conn }

// Decode returns the header at off in rec, as a view of its bytes: nil with
// wire's error for a header no reply can be addressed to, which closes the
// connection (RFC 20 §4.7). A malformed one that can be answered comes back
// with no error: Unwrap refuses it, once it has taken its message ID. An SMB1
// NEGOTIATE naming "SMB 2.???" is a record of its own, and every other SMB1
// message is closed on (RFC 22 §3.1).
func (s headerStage) Decode(rec *resources.Buf, off int) (core.Header, error) {
	h, err := wire.DecodeHeader(rec.B, off)
	if h == nil {
		if off == 0 && wire.IsMultiProtocolNegotiate(rec.B) {
			return &header{h: &multiProtocol, conn: s.conn}, nil
		}
		return nil, err
	}
	v := &header{h: h, conn: s.conn, off: off, flaw: err}
	switch {
	case errors.Is(err, wire.ErrNextCommand):
		v.next = pastEnd
	case h.NextCommand() != 0:
		v.next = off + int(h.NextCommand())
	}
	return v, nil
}

// Encode appends the reply's header for s and, for a status other than
// success, the ERROR response's body, which a refusal answered with a status
// alone needs (RFC 22 §16.5, MS-SMB2 3.3.4.4). A success's body is its
// command's. A TREE_CONNECT's success names the tree it made, which its
// request could not (MS-SMB2 3.3.5.7).
func (headerStage) Encode(h core.Header, s core.Status, out *resources.Buf) error {
	v, ok := h.(*header)
	if !ok {
		return errForeign
	}
	// decision: a header is granted its credits once, by the first reply
	// encoded under it: a reply whose results do not encode is encoded again
	// with a status alone, and the client reads only the second. Overturned if
	// core comes to send two replies under one header.
	if !v.granted {
		v.grant, v.granted = v.conn.credits.grant(v.h.Credits()), true
	}
	at := len(out.B)
	out.B = wire.AppendReply(out.B, v.h, uint32(s), v.grant)
	if s == 0 && v.h.Command() == wire.CommandTreeConnect && v.state != nil && v.state.Tree != nil {
		(*wire.Header)(out.B[at:]).SetTreeID(v.state.Tree.ID)
	}
	// decision: every status but success gets the ERROR body here, though RFC
	// 22 §16.5 leaves its exceptions to the command's encoder: the (command,
	// status) pairs MS-SMB2 3.3.4.4 does not count as failures, such as
	// STATUS_MORE_PROCESSING_REQUIRED on SESSION_SETUP, and an error response
	// carrying the command's error data, as STATUS_STOPPED_ON_SYMLINK's on
	// CREATE. No command served here answers one. Overturned by the first that
	// does: this codec then leaves that pair's body to the command's encoder.
	if s != 0 {
		out.B = wire.AppendError(out.B)
	}
	return nil
}

// Chain pads out to the reply at prev plus a multiple of 8 and points that
// reply's NextCommand at the one appended after it. core calls it between
// the members of a chain only, so a member always follows. The last
// member's pad (MS-SMB2 3.3.4.1.3, a SHOULD) is this stage's own once the
// record is complete, written by SMB's Wrap before it signs, as RFC 20
// section 4.7 calls Wrap once on the joined record.
//
// ponytail: a chain's last reply goes out unpadded, since no reply is signed
// yet. The Wrap that signs pads it first, with wire.Chain's more false, before
// it hashes a NEGOTIATE's reply, whose hash covers the bytes as sent.
func (headerStage) Chain(out *resources.Buf, prev int) error {
	var err error
	out.B, err = wire.Chain(out.B, prev, true)
	return err
}

// Args is the bytes of h's message past its 64-byte header, to the next
// member or the record's end; nil for a header this stage did not decode and
// for an SMB1 NEGOTIATE, which Decode read whole.
func (headerStage) Args(rec *resources.Buf, h core.Header) []byte {
	v, ok := h.(*header)
	if !ok || v.h == &multiProtocol {
		return nil
	}
	end := v.next
	if end == 0 || end > len(rec.B) {
		end = len(rec.B)
	}
	return rec.B[v.off+wire.HeaderLen : end]
}

// HasResult is true: a row's reply follows every SMB2 header, its error
// response among them.
func (headerStage) HasResult(core.Status) bool { return true }

// replyLen is the most Encode writes, with Chain's padding: the reply's
// 64-byte header, the ERROR response's 9-byte body (MS-SMB2 2.2.2), and at
// most 7 bytes of padding to 8.
const replyLen = wire.HeaderLen + wire.ErrorLen + 7

// ReplyLen is the most Encode writes for any header, with Chain's padding
// (RFC 20 §4.7). No transform is added in place: none is served yet.
func (headerStage) ReplyLen(core.Header) int { return replyLen }

// router is SMB's core.Router for one connection: SMB has one table for every
// dialect (RFC 20 §4.8), and the connection's Conn, which every State it
// builds shares.
type router struct {
	table *core.OpTable
	conn  *core.Conn
	smb   *Conn
	// negotiated is set by the connection's first SMB2 NEGOTIATE. Requests are
	// routed each on a goroutine of its own, and core routes each once. An SMB1
	// NEGOTIATE needs no mark: its message ID is 0, which the window grants
	// once, so it is the connection's first message or closes it.
	//
	// decision: an SMB2 NEGOTIATE that was refused counts as the connection's
	// one, where MS-SMB2 3.3.5.4 lets another follow until a dialect is chosen:
	// RFC 22 §4.1 closes on any second one, and which of two runs first would
	// otherwise be a race. A client refused a dialect connects again. The close
	// also drops the replies a chain still holds, so a chain of two is answered
	// nothing, its first included. Overturned if a client is seen to send its
	// second offer on the connection, or in the chain, of the first.
	negotiated atomic.Bool
}

// routed is a request and its State, allocated together, so routing a request
// allocates once. A related member after it shares the State, which keeps the
// allocation alive as long as either request is.
type routed struct {
	req   core.Request
	state State
}

// Route returns the table and a Request of the request's own, whose State is
// prev's for a related member and a new one on the router's Conn for every
// other request, a related member with no prev included (RFC 20 §4.7). The
// request's version is its connection's dialect, 0 until NEGOTIATE fixes one.
//
// decision: a request is routed at level NeedsNegotiated once its connection
// has a dialect and at NeedsNothing before, and a new State holds no session,
// tree or open. A request's level past that is what its session and tree
// reach; no stage keeps either yet, so none has one, and a row that needs a
// session or a tree is refused before its handler runs, core.ErrNoSession.
// Withdrawn once a request's session and tree are resolved here. A CANCEL is
// refused here, ErrCancel, which the table maps to a row with no reply, so
// every CANCEL counts in adapter_refusals_total{protocol="smb",stage="route"}
// until CANCEL gets its own row. A CANCEL inside a compound ends the chain
// there, as any refusal with no reply does: the members before it are
// answered, and the members after it neither run nor are answered, a case
// MS-SMB2 leaves undefined.
func (r *router) Route(h core.Header, prev *core.Request) (*core.OpTable, *core.Request, error) {
	switch h.Op() {
	case wire.CommandCancel: // answered nothing (MS-SMB2 3.3.5.16)
		return r.table, nil, ErrCancel
	case wire.CommandNegotiate:
		if r.negotiated.Swap(true) {
			r.conn.Close(ErrNegotiated)
			return r.table, nil, ErrNegotiated
		}
	}
	q := &routed{req: core.Request{Version: h.Version(), Level: core.NeedsNothing, Conn: r.conn}}
	if q.req.Version != 0 {
		q.req.Level = core.NeedsNegotiated
	}
	s := stateOf(prev)
	if s == nil {
		s = &q.state
		s.Conn = r.smb
	}
	if v, ok := h.(*header); ok {
		s.Charge = v.h.CreditCharge()
		v.state = s
	}
	q.req.State = s
	return r.table, &q.req, nil
}

// stateOf is prev's State; nil with no prev, or with one no router of SMB
// built.
func stateOf(prev *core.Request) *State {
	if prev == nil {
		return nil
	}
	s, _ := prev.State.(*State)
	return s
}
