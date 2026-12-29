package protocol

import (
	"errors"
	"fmt"
	"sync"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

var _ core.Security = security{}

var (
	// errEarly is a command on a connection that has no dialect. It is not
	// answered and the connection closes (MS-SMB2 3.3.5.2.2).
	errEarly = errors.New("smb: a command before NEGOTIATE")
	// errSignature is a request whose signature is not its session's, and
	// errUnsigned one with no signature on a session that has a key.
	errSignature = fmt.Errorf("smb: a signature that does not verify: %w", vfs.ErrAccess)
	errUnsigned  = fmt.Errorf("smb: an unsigned request on a session that signs: %w", vfs.ErrAccess)
	// errRoom is a reply too long for its buffer to hold in one piece.
	errRoom = errors.New("smb: a reply whose lent segments its own room cannot hold to sign")
)

// Sessions finds the sessions one connection holds: those set up on it, and
// those it is bound to. It is safe for concurrent use.
type Sessions interface {
	// Held is what the connection holds of session: nil where it holds no such
	// session, as for ID 0.
	Held(session uint64) *Held
}

// Held is what a connection holds of one session. It never changes: a session
// that changes is held anew. What it points at goes on working once the session
// is gone, so the reply to a LOGOFF is signed.
type Held struct {
	// Signer signs the session's messages on this connection. It is nil while
	// the session is being set up, and for good on an anonymous or a guest one,
	// which has no key (RFC 22 §4.1).
	Signer *Signer
}

// security is SMB's core.Security on one connection: it takes each request's
// message IDs from the connection's window, checks its signature and signs its
// reply, and takes a 3.1.1 connection's NEGOTIATE and the reply into its
// preauthentication hash. It decrypts and encrypts nothing yet.
type security struct{ conn *Conn }

// Unwrap returns no header, which closes the connection, for a command before
// NEGOTIATE and for a request outside the window. The window comes before the
// signature: a refusal is signed under its request's message ID, which then
// signs no other message, since AES-GMAC's nonce is made of it (RFC 22 §4.1).
// Every request that reaches the server is unwrapped once, a related one that
// is answered the failure before it included, so no ID is left behind for the
// window to wait on. A CANCEL spends none: it carries its target's ID, or in
// the async form any (MS-SMB2 3.3.5.2.3).
//
// A malformed header is refused once its ID is taken, and under no key, since
// nothing has proved the session it names. A malformed CANCEL closes the
// connection: its answer would go out under its target's message ID. A second
// NEGOTIATE closes it too, whatever became of the first (RFC 22 §4.1).
func (s security) Unwrap(h core.Header, rec *resources.Buf, prev core.Header) (core.Header, error) {
	v, ok := h.(*header)
	if !ok {
		return nil, errForeign
	}
	// Set whatever becomes of v, since a related member after it takes it on.
	v.session = v.h.SessionID()
	if p, ok := prev.(*header); ok { // the one before a related member
		v.session = p.session
	}
	op := v.Op()
	cancel, hello := op == wire.CommandCancel, op == wire.CommandNegotiate || op == OpMultiProtocol
	switch {
	case !hello && s.conn.dialect() == 0:
		return nil, errEarly
	case cancel && v.flaw != nil:
		return nil, v.flaw
	case !cancel && !s.conn.credits.take(v.h.MessageID(), v.charge()):
		return nil, errMessageID
	case op == wire.CommandNegotiate && s.conn.negotiating.Swap(true):
		return nil, errNegotiated
	case v.flaw != nil:
		return v, fmt.Errorf("%w: %v", core.ErrDecode, v.flaw)
	case hello:
		return v, s.negotiate(v, rec)
	}
	return s.verify(v, rec)
}

// negotiate hashes a record that the connection's NEGOTIATE opens, and keeps the
// hash with the request, whose reply Wrap adds. No session is there to sign a
// NEGOTIATE, so a signed one is refused (MS-SMB2 3.3.5.2.4).
//
// decision: what follows the NEGOTIATE in its record is hashed with it, and the
// replies that follow its own: MS-SMB2 3.3.5.4 hashes to the last byte received.
// A NEGOTIATE later in a chain is not hashed, which bounds the work to the
// record's bytes, and its 3.1.1 connection, with no hash, sets up no session.
// Nor is a reply hashed that core sends in a record after the first. Hash either
// if a client is seen to send such a chain.
func (s security) negotiate(v *header, rec *resources.Buf) error {
	if v.signed() {
		return fmt.Errorf("%w: a signed NEGOTIATE", core.ErrDecode)
	}
	if v.off == 0 && v.Op() == wire.CommandNegotiate {
		v.preauth = Preauth{}.Add(rec.B)
	}
	return nil
}

// verify checks a request's signature against its session's key, and refuses
// one that a session with a key was sent unsigned (RFC 22 §4.1, MS-SMB2
// 3.3.5.2.4). The refusal is signed only where the client signed and the server
// has the key, a wrong signature's included, without which the client would
// drop it and wait. A CANCEL whose signature does not verify is never answered:
// its message ID is its target's, whose own reply would then share an AES-GMAC
// nonce with the refusal.
//
// decision: a SESSION_SETUP that names a session this connection does not hold
// goes on to its handler unchecked: it is a bind, whose session, dialect and
// signature are checked in an order of their own (RFC 22 §4.2), or it names a
// session that is gone. Overturned if a bind is ever told apart here.
//
// decision: an unsigned CANCEL that names no session the connection holds goes on
// too, and ends the request it names, that of a session with a key included. MS-SMB2
// 3.3.5.16 finds the request on the connection alone, so a client with no key yet
// can cancel its SESSION_SETUP. Whoever can put one on the connection can cut the
// connection as well. Overturned if a CANCEL comes to do more than end a wait.
func (s security) verify(v *header, rec *resources.Buf) (core.Header, error) {
	held := s.conn.held(v.session)
	switch {
	case !v.signed() && held != nil && held.Signer != nil:
		return v, errUnsigned
	case !v.signed(), held == nil && v.Op() == wire.CommandSessionSetup:
		return v, nil
	case held == nil:
		return v, core.ErrNoSession
	case held.Signer == nil: // no key, or none yet, as MS-SMB2 3.3.5.2.4 answers it
		return v, core.ErrNotSupported
	}
	ok, cancel := held.Signer.Check(v.message(rec)), v.Op() == wire.CommandCancel
	if !ok && cancel {
		return nil, errSignature
	}
	v.signer = held.Signer
	if v.inChain() && !cancel { // which has no reply to sign
		s.conn.chained.add(v.h.MessageID(), held.Signer)
	}
	if !ok {
		return v, errSignature
	}
	return v, nil
}

// signed reports SMB2_FLAGS_SIGNED.
func (v *header) signed() bool { return v.h.Flags()&wire.FlagSigned != 0 }

// inChain reports whether its record has another message.
func (v *header) inChain() bool { return v.off != 0 || v.next != 0 }

// Wrap signs the replies in reply where the client signed the request. It is
// also where a NEGOTIATE's reply is taken into the connection's hash: before it
// is sent, so the hash is there for the client's next request, and after sign
// pads it, since the client hashes the bytes that it receives.
func (s security) Wrap(h core.Header, reply *resources.Buf) error {
	v, ok := h.(*header)
	if !ok {
		return nil
	}
	if err := s.sign(v, reply); err != nil {
		return err
	}
	if v.preauth != (Preauth{}) && s.conn.dialect() == wire.Dialect311 {
		sum := v.preauth.Add(reply.B)
		s.conn.preauth.Store(&sum)
	}
	return nil
}

// sign signs the replies in reply, each over its own bytes, where the client
// signed the request (MS-SMB2 3.3.4.1.1). core passes a chain's record once,
// under the header of its first reply, so the others are signed as chained has
// them.
func (s security) sign(v *header, reply *resources.Buf) error {
	if v.signer == nil && !v.inChain() {
		return nil
	}
	// ponytail: a READ's data, lent to the reply in the segments it was read
	// to, is copied into the reply's own buffer to be signed: Go's GCM takes
	// what it authenticates in one piece. The row that lends counts the data in
	// its Bound, so the reply has the room. Checksum the segments where they lie,
	// with a GHASH that takes parts, if a profile of large signed READs shows the
	// copy.
	if !reply.Join() {
		return errRoom
	}
	for at := 0; ; {
		r := (*wire.Header)(reply.B[at:])
		next := int(r.NextCommand())
		signer := v.signer
		// An interim is not signed (MS-SMB2 3.3.4.1.1), nor is the refusal of an
		// unsigned CANCEL. Each shares its message ID, and so its AES-GMAC nonce,
		// with a reply still to come, whose signer stays.
		if r.Status() == wire.StatusPending || r.Command() == wire.CommandCancel {
			signer = nil
		} else if v.inChain() {
			if s := s.conn.chained.take(r.MessageID()); at != 0 {
				signer = s
			}
		}
		end := at + next
		if next == 0 {
			if at != 0 { // a chain's last reply is padded too, before it is signed
				var err error
				if reply.B, err = wire.Chain(reply.B, at, false); err != nil {
					return err
				}
			}
			end = len(reply.B)
		}
		if signer != nil {
			signer.Sign(reply.B[at:end])
		}
		if next == 0 {
			return nil
		}
		at = end
	}
}

// chained is what signs the reply to each signed member of a connection's
// chains, by its message ID, until that reply is sent.
type chained struct {
	mu   sync.Mutex
	keys map[uint64]*Signer
}

func (c *chained) add(id uint64, s *Signer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.keys == nil {
		c.keys = map[uint64]*Signer{}
	}
	c.keys[id] = s
}

// take is id's signer, nil where its request was not signed, and forgets it.
func (c *chained) take(id uint64) *Signer {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.keys[id]
	delete(c.keys, id)
	return s
}
