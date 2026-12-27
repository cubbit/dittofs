// Package protocol adapts SMB2's codecs to core: the framer, the header stage
// that decodes a request's header and encodes its reply's, and the router
// that hands every request to SMB's one table, joined in Protocol (RFC 20
// §4.7, §4.8).
package protocol

import (
	"errors"
	"fmt"
	"net/netip"
	"sync/atomic"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

var (
	_ core.HeaderCodec = headerStage{}
	_ core.Header      = (*header)(nil)
	_ core.Router      = (*router)(nil)
)

var errForeign = errors.New("smb: a header this stage did not decode")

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
	h    *wire.Header
	conn *Conn
	off  int // where it lies in its record
	next int // the record's offset of the next member: 0 for the last, pastEnd for a refused step

	sealed  bool  // it came encrypted, in a record Unwrap has opened
	flaw    error // what is wrong with it, for Unwrap to refuse
	granted bool  // its reply was encoded once, and grant is what it grants
	grant   uint16
	owed    uint16 // what its interim withheld, for its final reply to grant
	async   uint64 // the AsyncId of a request put off, in its final reply's header alone

	preauth Preauth // on 3.1.1, the hash up to a NEGOTIATE or a SESSION_SETUP, that one taken in; zero for any other header

	session uint64  // the session it runs under: a related member's is that of the member before it
	held    *Held   // what the connection held of that session at Unwrap; nil for none
	tree    *Tree   // the tree Unwrap checked it against: nil where it names none, or none the session has
	signer  *Signer // signs its reply: nil where the client signed nothing or the server holds no key
	sealer  *Sealer // encrypts its reply, which is then not signed; nil for a plain one

	// made is what a SESSION_SETUP's handler makes of it, nil for any other
	// header: a pointer the handler swaps, since the request's interim may be
	// encoded and wrapped meanwhile, on another goroutine.
	made *atomic.Pointer[made]
}

// made is the session a SESSION_SETUP starts or goes on with, which its reply and
// a related member after it name, and what signs that reply: nil until the
// session is set up, and for one with no key.
type made struct {
	session uint64
	signer  *Signer
}

// under is the ID of the session v runs under: what its handler made of it, or
// what Unwrap found.
func (v *header) under() uint64 {
	if v.made != nil {
		if m := v.made.Load(); m != nil {
			return m.session
		}
	}
	return v.session
}

// name writes the session v runs under into its reply's header, which opens
// reply: a SESSION_SETUP's names the session it made, and a related member's the
// one of the member before it, where the request's own names neither.
func (v *header) name(reply []byte) {
	if id := v.under(); id != 0 {
		(*wire.Header)(reply).SetSessionID(id)
	}
}

// message is h's message in its record, from its header to the next member or
// the record's end, its padding included.
func (v *header) message(rec *resources.Buf) []byte {
	end := v.next
	if end == 0 || end > len(rec.B) {
		end = len(rec.B)
	}
	return rec.B[v.off:end]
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

// transform stands for the header of an encrypted record, which says nothing of
// the messages in it until Unwrap opens it. Nothing reads or writes it.
var transform wire.Header

// headerStage is SMB2's core.HeaderCodec on one connection.
type headerStage struct{ conn *Conn }

// Decode returns the header at off in rec, as a view of its bytes: nil with
// wire's error for a header no reply can be addressed to, which closes the
// connection (RFC 20 §4.7). A malformed one that can be answered comes back
// with no error: Unwrap refuses it, once it has taken its message ID. An SMB1
// NEGOTIATE naming "SMB 2.???" is a record of its own, and every other SMB1
// message is closed on (RFC 22 §3.1).
//
// The header of an encrypted record is a stand-in, for Unwrap to open the record
// and return its first message's. One inside it whose NextCommand is no step
// closes the connection (RFC 22 §4.1).
func (s headerStage) Decode(rec *resources.Buf, off int) (core.Header, error) {
	sealed := wire.IsTransform(rec.B)
	if sealed && off == 0 {
		return &header{h: &transform, conn: s.conn}, nil
	}
	h, err := wire.DecodeHeader(rec.B, off)
	if h == nil {
		if off == 0 && wire.IsMultiProtocolNegotiate(rec.B) {
			return &header{h: &multiProtocol, conn: s.conn}, nil
		}
		return nil, err
	}
	if sealed && errors.Is(err, wire.ErrNextCommand) {
		return nil, err
	}
	v := &header{h: h, conn: s.conn, off: off, sealed: sealed, flaw: err}
	if h.Command() == wire.CommandSessionSetup {
		v.made = new(atomic.Pointer[made])
	}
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
// command's.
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
		if v.async != 0 {
			// Not before: a parked request has this header long before its
			// reply, and the client none of these credits until then.
			v.conn.credits.settle(v.owed)
			v.grant = v.owed
		} else {
			v.grant = v.conn.credits.grant(v.h.Credits())
		}
		v.granted = true
	}
	at := len(out.B)
	if v.async != 0 {
		out.B = wire.AppendAsyncReply(out.B, v.h, uint32(s), v.grant, v.async)
	} else {
		out.B = wire.AppendReply(out.B, v.h, uint32(s), v.grant)
	}
	v.name(out.B[at:])
	// decision: every status but success gets the ERROR body here, though RFC
	// 22 §16.5 leaves its exceptions to the command's encoder: the (command,
	// status) pairs MS-SMB2 3.3.4.4 does not count as failures, and an error
	// response carrying the command's error data, as STATUS_STOPPED_ON_SYMLINK's
	// on CREATE. A SESSION_SETUP that takes another leg is the one pair a command
	// served here answers. Overturned by the next that does, whose body this codec
	// then leaves to its encoder too.
	if s != 0 && (v.Op() != wire.CommandSessionSetup || s != wire.StatusMoreProcessingRequired) {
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
	return v.message(rec)[wire.HeaderLen:]
}

// HasResult is true: a row's reply follows every SMB2 header, its error
// response among them.
func (headerStage) HasResult(core.Status) bool { return true }

// replyLen is the most Encode writes, with Chain's padding: the reply's
// 64-byte header, the ERROR response's 9-byte body (MS-SMB2 2.2.2), and at
// most 7 bytes of padding to 8.
const replyLen = wire.HeaderLen + wire.ErrorLen + 7

// ReplyLen is the most Encode writes for any header, with Chain's padding, and
// what Wrap adds to encrypt the reply to h (RFC 20 §4.7).
func (headerStage) ReplyLen(h core.Header) int {
	if v, ok := h.(*header); ok && v.sealer != nil {
		return replyLen + sealRoom
	}
	return replyLen
}

// router is SMB's core.Router for one connection: SMB has one table for every
// dialect (RFC 20 §4.8), and the connection's Conn, which every State it
// builds shares.
type router struct {
	table  *core.OpTable
	conn   *core.Conn
	smb    *Conn
	client netip.Addr // the connection's client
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
// request's version is its connection's dialect, 0 until NEGOTIATE fixes one, and
// its level is what its State then holds, so a row that needs a session or a tree
// the State lacks is refused for it. Its Call is its own, built of the session its
// State holds and of how it came.
func (r *router) Route(h core.Header, prev *core.Request) (*core.OpTable, *core.Request, error) {
	if h.Op() == wire.CommandNegotiate && r.negotiated.Swap(true) {
		r.conn.Close(ErrNegotiated)
		return r.table, nil, ErrNegotiated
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
		s.Charge, s.header = v.h.CreditCharge(), v
		if err := s.settle(v); err != nil {
			return r.table, nil, err
		}
		var err error
		if q.req.Call, err = s.call(v, r.client); err != nil {
			return r.table, nil, err
		}
	}
	switch {
	case s.Tree != nil:
		q.req.Level = core.NeedsTree
	case s.Session != nil:
		q.req.Level = core.NeedsSession
	}
	q.req.State = s
	return r.table, &q.req, nil
}

// errState is a related member that would run under another session or tree than
// the one Unwrap checked it against.
var errState = fmt.Errorf("smb: a related request under a session or a tree it was not checked against: %w", vfs.ErrAccess)

// settle gives s, where it has no session, the session and the tree v was
// unwrapped under. For a related member it checks those the members before it
// left there (RFC 20 §5.5). Another session than v's is refused. So is another
// tree, unless the chain connected it, which Unwrap could not know: that one is
// refused only where it requires encryption, v came plain and v needs a tree. A
// tree disconnected since is no mismatch: s lets go of it, and a row that needs
// one says so.
func (s *State) settle(v *header) error {
	if s.Session == nil {
		if v.held == nil {
			return nil
		}
		s.Session, s.Files, s.Tree, s.TreeMade = v.held.Session, v.held.Files, v.tree, false
	} else if s.Session.ID != v.session {
		return errState
	}
	if s.Tree == nil {
		return nil
	}
	if s.Session.Trees == nil || s.Session.Trees.Get(s.Tree.ID) == nil {
		s.Tree, s.TreeMade = nil, false
		return nil
	}
	switch {
	case s.TreeMade:
		if s.Tree.Encrypt && !v.sealed && v.needsTree() {
			return errPlain
		}
	case v.tree == nil || v.tree.ID != s.Tree.ID:
		return errState
	}
	return nil
}

// call is what the request v heads calls the service as: with SMB's rules, and
// under a session as the client at from and what its sign-in proved, protected as v
// came (RFC 22 §16.1). It is built anew for each request, from the session the
// request runs under.
func (s *State) call(v *header, from netip.Addr) (vfs.Call, error) {
	c := vfs.Call{Caps: vfs.SMBCaps}
	if s.Session == nil {
		return c, nil
	}
	var err error
	if c.Identity, err = gss.Identity(s.Session.Proof, from); err != nil {
		return vfs.Call{}, err
	}
	switch {
	case v.sealed:
		c.Identity.Protection = vfs.ProtectionPrivacy
	case v.signer != nil:
		c.Identity.Protection = vfs.ProtectionIntegrity
	}
	c.Session, c.Client = s.Session.Ref(), s.Session.Client
	return c, nil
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
