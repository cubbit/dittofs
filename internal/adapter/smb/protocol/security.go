package protocol

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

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
	// errSealed is an encrypted record that is not its session's client's, errKeyless
	// one of a session with no key here to open it, and errInner a message that its
	// record's session cannot answer: each closes the connection.
	errSealed  = errors.New("smb: an encrypted message that its session's key does not open")
	errKeyless = errors.New("smb: an encrypted message of a session that the connection has no key for")
	errInner   = errors.New("smb: an encrypted message out of place in its record")
	// errPlain is a request that came plain on a tree that requires encryption.
	errPlain = fmt.Errorf("smb: a plain request on a tree that requires encryption: %w", vfs.ErrAccess)
	// errRoom is a reply too long for its buffer to hold in one piece.
	errRoom = errors.New("smb: a reply its own room cannot hold in one piece to sign or encrypt")
)

// Held is what a connection holds of one session. It never changes: a session
// that changes is held anew. What it points at goes on working once the session
// is gone, so the reply to a LOGOFF is signed.
type Held struct {
	// Signer signs the session's messages on this connection. It is nil while
	// the session is being set up, and for good on an anonymous or a guest one,
	// which has no key (RFC 22 §4.1).
	Signer *Signer
	// Sealer encrypts the session's messages, the same one on every connection
	// that holds it. It is nil where Signer is, and where the connection
	// negotiated no cipher.
	Sealer *Sealer
	// Session is the session as its handlers read it, nil while it is being set
	// up. Files is its opens.
	Session *Session
	Files   *FileIDs
	setup   *setup // its sign-in, nil once it is set up
}

// setup is what a connection keeps of a session it is setting up.
type setup struct {
	session *Session
	hash    atomic.Pointer[Preauth] // on 3.1.1, the session's hash up to the last reply; nil before the first
}

// tree is the session's tree of this ID, nil where it has none.
func (h *Held) tree(id uint32) *Tree {
	if h == nil || h.Session == nil {
		return nil
	}
	t, _ := h.Session.Trees.Get(id)
	return t
}

// security is SMB's core.Security on one connection: it decrypts a request, takes
// its message IDs from the connection's window, checks its signature and what
// its tree requires, and signs or encrypts its reply. It takes a 3.1.1
// connection's NEGOTIATE and the reply into its preauthentication hash.
type security struct{ conn *Conn }

// Unwrap returns no header, which closes the connection, for a command before
// NEGOTIATE, for a request outside the window and for what unseal cannot open or
// place. The window comes before every refusal that is answered: a refusal is
// signed under its request's message ID, which then signs no other message,
// since AES-GMAC's nonce is made of it (RFC 22 §4.1). Every request that reaches
// the server is unwrapped once, a related one that is answered the failure
// before it included, so no ID is left behind for the window to wait on. A
// CANCEL spends none: it carries its target's ID, or in the async form any
// (MS-SMB2 3.3.5.2.3).
//
// A malformed header is refused once its ID is taken: under no key where it
// came plain, since nothing has proved the session it names, and encrypted where
// it came encrypted. A malformed CANCEL closes the connection: its answer would
// go out under its target's message ID. A second NEGOTIATE closes it too,
// whatever became of the first (RFC 22 §4.1).
func (s security) Unwrap(h core.Header, rec *resources.Buf, prev core.Header) (core.Header, error) {
	v, ok := h.(*header)
	if !ok {
		return nil, errForeign
	}
	p, _ := prev.(*header) // the one before a related member
	if v.h == &transform || v.sealed {
		var err error
		if v, err = s.unseal(v, rec, p); err != nil {
			return nil, err
		}
	}
	// Whatever becomes of v, since a related member after it takes these on.
	s.place(v, p)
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
	if v.sealed { // which proves it, so it needs no signature (MS-SMB2 3.3.5.2.4)
		return v, nil
	}
	if !v.served() {
		return v, core.ErrNoSession
	}
	if err := s.verify(v, rec); err != nil {
		if err == errSignature && op == wire.CommandCancel {
			return nil, err
		}
		return v, err
	}
	// A tree that requires encryption refuses a request that came plain, under
	// encryption, which MS-SMB2 3.3.4.1.4 asks of every reply on it.
	switch {
	case op == wire.CommandSessionSetup: // which names no tree
		return v, s.hash(v, rec)
	case v.tree == nil || !v.tree.Encrypt || !v.needsTree():
		return v, nil
	}
	v.sealer = v.held.Sealer
	return v, errPlain
}

// hash takes a SESSION_SETUP that signs a session in on 3.1.1 into that session's
// hash, which goes on from its connection's and, past the first leg, over the
// session's own replies (MS-SMB2 3.3.5.5). The session's keys derive from it. Wrap
// adds the reply. A session that is set up keeps its keys, so its own is over.
//
// decision: one that does not open its record is refused, as is one that comes
// before the reply to the leg before it has gone out, or on a connection whose
// NEGOTIATE was not hashed. Wrap has one header a record, the first's, so the
// hash would miss the reply and the client's keys would not be the server's.
// Overturned by a client that signs in further on in a chain.
func (s security) hash(v *header, rec *resources.Buf) error {
	if s.conn.dialect() != wire.Dialect311 || v.held != nil && v.held.setup == nil {
		return nil
	}
	from := s.conn.preauth.Load()
	if v.held != nil {
		from = v.held.setup.hash.Load()
	}
	if from == nil || v.off != 0 {
		return fmt.Errorf("%w: a SESSION_SETUP out of its place in the sign-in", core.ErrDecode)
	}
	v.preauth = from.Add(v.message(rec))
	return nil
}

// unseal returns a header of an encrypted record with the sealer its reply goes
// out under. The record's own opens the record first, in place, and returns the
// header of the first message in it. An error closes the connection (MS-SMB2
// 3.3.5.2.1.1, RFC 22 §4.1): a record that its session's client did not encrypt
// on this connection, a header in it that no reply can be addressed to, a chain
// that opens related, and an unrelated message of another session than the
// record's.
//
// decision: an unrelated message after a LOGOFF in its record closes the
// connection too, and the LOGOFF's reply, which waits for the record's others, is
// not sent: the session's key has gone, and the answer to an encrypted message is
// not sent in the clear. In a plain record both are answered. Keep the record's
// key for its later messages if a client is seen to send such a chain.
//
// decision: the nonces a client seals its records with are not kept, as Windows and
// Samba keep none: what refuses a record that comes twice is its message IDs, which
// a connection takes once each. Overturned if a session is found to need more than
// each of its connections' own window.
func (s security) unseal(v *header, rec *resources.Buf, p *header) (*header, error) {
	var sealer *Sealer
	switch {
	case v.h == &transform:
		t, err := wire.DecodeTransform(rec.B)
		if err != nil {
			return nil, err
		}
		held := s.conn.held(t.SessionID())
		if held == nil || held.Sealer == nil {
			return nil, errKeyless
		}
		if !held.Sealer.Open(rec.B, t) {
			return nil, errSealed
		}
		h, err := headerStage(s).Decode(rec, wire.TransformLen)
		if h == nil {
			return nil, err
		}
		if v = h.(*header); v.Related() {
			return nil, errInner
		}
		sealer = held.Sealer
	case p != nil:
		sealer = p.sealer
	default:
		if held := s.conn.held((*wire.Transform)(rec.B).SessionID()); held != nil {
			sealer = held.Sealer
		}
	}
	v.session = (*wire.Transform)(rec.B).SessionID()
	if sealer == nil || !v.Related() && v.h.SessionID() != v.session {
		return nil, errInner
	}
	v.sealer = sealer
	return v, nil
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

// place finds the session and the tree v runs under: those of p, the one before
// a related member, and else those its header names. A TREE_CONNECT names no tree,
// nor does a header in the async form, which has no field for one. A session that
// has ended has no tree, whatever the one before a related member ran under.
//
// decision: a request in the async form that is no CANCEL is not refused for its
// form. It runs under no tree, so every row that needs one refuses it, and the check
// that a tree's requests come encrypted has nothing to check. That holds while a row
// that needs no tree reads no open of the session's; overturned by one that does.
func (s security) place(v, p *header) {
	switch {
	case v.sealed: // unseal has its session
	case p != nil:
		v.session = p.session
	default:
		v.session = v.h.SessionID()
	}
	v.held = s.conn.held(v.session)
	switch {
	case v.held == nil:
	case p != nil:
		v.tree = p.tree
	case v.Op() != wire.CommandTreeConnect && v.h.Flags()&wire.FlagAsyncCommand == 0:
		v.tree = v.held.tree(v.h.TreeID())
	}
}

// served reports whether the session v runs under takes its command. One still
// being set up takes LOGOFF, CLOSE and LOCK alone, besides what needs no session: a
// SESSION_SETUP and a CANCEL that is not signed (MS-SMB2 3.3.5.2.9, 3.3.5.16). An
// ECHO needs none either, but any it names is one the connection set up
// (3.3.5.17). For every other command a session the connection does not hold is
// refused where its row's level is checked.
func (v *header) served() bool {
	switch v.Op() {
	case wire.CommandSessionSetup, wire.CommandLogoff, wire.CommandClose, wire.CommandLock:
		return true
	case wire.CommandCancel:
		if !v.signed() {
			return true
		}
	case wire.CommandEcho:
		if v.held == nil {
			return v.session == 0
		}
	}
	return v.held == nil || v.held.setup == nil
}

// verify checks a request's signature against its session's key, and refuses
// one that a session with a key was sent unsigned (RFC 22 §4.1, MS-SMB2
// 3.3.5.2.4). The refusal is signed only where the client signed and the server
// has the key, a wrong signature's included, without which the client would
// drop it and wait. A CANCEL whose signature does not verify is never answered:
// its message ID is its target's, whose own reply would then share an AES-GMAC
// nonce with the refusal.
//
// decision: a refusal of the signature goes out plain on a tree that requires
// encryption too, where MS-SMB2 3.3.4.1.4 encrypts every reply on the tree. The
// signature is judged before the tree, and a refusal carries no file data.
// Encrypt it if a client is found that drops a plain one.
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
func (s security) verify(v *header, rec *resources.Buf) error {
	switch {
	case !v.signed() && v.held != nil && v.held.Signer != nil:
		return errUnsigned
	case !v.signed(), v.held == nil && v.Op() == wire.CommandSessionSetup:
		return nil
	case v.held == nil:
		return core.ErrNoSession
	case v.held.Signer == nil: // no key, or none yet, as MS-SMB2 3.3.5.2.4 answers it
		return core.ErrNotSupported
	}
	ok := v.held.Signer.Check(v.message(rec))
	v.signer = v.held.Signer
	if v.inChain() && v.Op() != wire.CommandCancel { // which has no reply to sign
		s.conn.chained.add(v.h.MessageID(), v.signer)
	}
	if !ok {
		return errSignature
	}
	return nil
}

// signed reports SMB2_FLAGS_SIGNED.
func (v *header) signed() bool { return v.h.Flags()&wire.FlagSigned != 0 }

// inChain reports whether its record has another message. A later one lies past
// the first, and the first at 0 or behind a transform header.
func (v *header) inChain() bool { return v.off >= wire.HeaderLen || v.next != 0 }

// needsTree reports whether its command runs on a tree (MS-SMB2 3.3.5.2.11).
func (v *header) needsTree() bool {
	switch v.Op() {
	case wire.CommandNegotiate, wire.CommandSessionSetup, wire.CommandLogoff,
		wire.CommandTreeConnect, wire.CommandEcho, wire.CommandCancel:
		return false
	}
	return true
}

// Wrap encrypts reply where its request came encrypted, or was refused for not
// having. Otherwise it signs the replies in it where the client signed the
// request. It is also where a reply is taken into the hash its request is in: a
// NEGOTIATE's into the connection's, and that of a SESSION_SETUP that takes
// another leg into its session's. That is before it is sent, so the hash is there
// for the client's next request, and after sign pads it, since the client hashes
// the bytes that it receives.
func (s security) Wrap(h core.Header, reply *resources.Buf) error {
	v, ok := h.(*header)
	if !ok {
		return nil
	}
	front := 0
	if v.sealer != nil {
		front = wire.TransformLen
	}
	if err := s.sign(v, reply, front); err != nil {
		return err
	}
	if v.preauth != (Preauth{}) && s.conn.dialect() == wire.Dialect311 {
		s.hashReply(v, reply.B)
	}
	if v.sealer != nil && !v.sealer.Seal(reply.B, v.session) {
		return errRoom
	}
	return nil
}

// sign leaves front bytes free before the replies in reply, pads a chain's last
// one, and signs each over its own bytes where the client signed the request and
// reply is not to be encrypted (MS-SMB2 3.3.4.1.1). core passes a chain's record
// once, under the header of its first reply: an encrypted one is of one session,
// and the others of a signed one are signed as chained has them.
func (s security) sign(v *header, reply *resources.Buf, front int) error {
	if v.signer == nil && v.sealer == nil && !v.inChain() {
		return nil
	}
	// ponytail: a READ's data, lent to the reply in the segments it was read
	// to, is copied into the reply's own buffer to be signed or encrypted: Go's
	// GCM takes a message in one piece. The row that lends counts the data in
	// its Bound, so the reply has the room. Checksum the segments where they lie,
	// with a GHASH that takes parts, if a profile of large signed READs shows the
	// copy.
	if !reply.Join(front) {
		return errRoom
	}
	for at := front; ; {
		r := (*wire.Header)(reply.B[at:])
		next := int(r.NextCommand())
		signer := v.signer
		// An interim is not signed (MS-SMB2 3.3.4.1.1), nor is the refusal of an
		// unsigned CANCEL. Each shares its message ID, and so its AES-GMAC nonce,
		// with a reply still to come, whose signer stays.
		if r.Status() == wire.StatusPending || r.Command() == wire.CommandCancel {
			signer = nil
		} else if v.inChain() {
			if s := s.conn.chained.take(r.MessageID()); at != front {
				signer = s
			}
		}
		end := at + next
		if next == 0 {
			if at != front { // a chain's last reply is padded too, before it is signed
				var err error
				if reply.B, err = wire.Chain(reply.B, at, false); err != nil {
					return err
				}
			}
			end = len(reply.B)
		}
		if signer != nil && v.sealer == nil {
			signer.Sign(reply.B[at:end])
		}
		if next == 0 {
			return nil
		}
		at = end
	}
}

// hashReply takes the reply to v, which opens reply, into the hash v is in.
func (s security) hashReply(v *header, reply []byte) {
	if v.Op() == wire.CommandNegotiate {
		sum := v.preauth.Add(reply)
		s.conn.preauth.Store(&sum)
		return
	}
	r := (*wire.Header)(reply)
	held := s.conn.held(v.session)
	if r.Status() != wire.StatusMoreProcessingRequired || held == nil || held.setup == nil {
		return
	}
	if next := r.NextCommand(); next != 0 {
		reply = reply[:next]
	}
	sum := v.preauth.Add(reply)
	held.setup.hash.Store(&sum)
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
