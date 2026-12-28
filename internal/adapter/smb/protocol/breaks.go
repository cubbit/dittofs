package protocol

import (
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

var (
	// errNoChannel is a break whose session is gone, or has no connection that
	// takes a message.
	errNoChannel = errors.New("smb: no connection of the session takes its break")
	// errShareMoved closes the connections to a continuously available share that
	// another node serves now.
	errShareMoved = errors.New("smb: a continuously available share of the connection moved")
)

// breakWait is how long a break waits here for its acknowledgement.
//
// decision: a minute, past the 35 s after which the service ends a break that is
// not acknowledged (RFC 22 §6.3), so none is forgotten while it is in flight.
// Raise it with that deadline.
const breakWait = time.Minute

// Break is a break the client has yet to acknowledge.
type Break struct {
	Grant   vfs.GrantID
	open    vfs.OpenID // the one an oplock is of; zero for a lease, whose acknowledgement names none
	session uint64     // the one it was sent to

	in    *breaks
	key   breakKey
	timer *time.Timer
}

// breakKey is what an acknowledgement says of its break, beside the client it
// comes from: the key of a lease, or the FileId of the open an oplock is of.
type breakKey struct {
	client vfs.ClientID
	lease  vfs.LeaseKey
	oplock wire.FileID
}

// breaks is the breaks not acknowledged yet, each for breakWait at most. Its zero
// value holds none. It is safe for concurrent use.
//
// decision: it is one table a server, by client: an acknowledgement may come on
// another session than the break's, or on another connection (RFC 22 §4.4), and
// says only a lease key. Overturned if the service comes to find a grant by its key.
type breaks struct {
	mu   sync.Mutex
	sent map[breakKey]*Break
}

// add enters the break of grant, an oplock's of open, sent to session under key, in
// the place of the one there, which is over: a grant is broken once at a time.
func (bs *breaks) add(key breakKey, grant vfs.GrantID, open vfs.OpenID, session uint64) *Break {
	b := &Break{Grant: grant, open: open, session: session, in: bs, key: key}
	bs.mu.Lock()
	defer bs.mu.Unlock()
	if old := bs.sent[key]; old != nil {
		old.timer.Stop()
	}
	if bs.sent == nil {
		bs.sent = map[breakKey]*Break{}
	}
	bs.sent[key], b.timer = b, time.AfterFunc(breakWait, b.End)
	return b
}

// find is the break under key, nil for none.
func (bs *breaks) find(key breakKey) *Break {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	return bs.sent[key]
}

// End forgets b, once it is over. It leaves one that has taken its place, as the
// next stage of a break in two does while the first is acknowledged.
func (b *Break) End() {
	b.in.mu.Lock()
	defer b.in.mu.Unlock()
	b.timer.Stop()
	if b.in.sent[b.key] == b {
		delete(b.in.sent, b.key)
	}
}

// LeaseBreak is the break in flight of the lease under key that the client of the
// request's session holds, nil for none.
func (s *State) LeaseBreak(key vfs.LeaseKey) *Break {
	return s.Conn.Sessions.r.breaks.find(breakKey{client: s.Session.Client, lease: key})
}

// OplockBreak is LeaseBreak for the oplock of the open that id names.
func (s *State) OplockBreak(id wire.FileID) *Break {
	return s.Conn.Sessions.r.breaks.find(breakKey{client: s.Session.Client, oplock: id})
}

// Breaking says whether a break is in flight of what o caches under: its lease's
// key, or its own oplock.
func (s *State) Breaking(o Open) bool {
	if o.Lease != (vfs.LeaseKey{}) {
		return s.LeaseBreak(o.Lease) != nil
	}
	return o.Oplock != (vfs.GrantID{}) && s.OplockBreak(o.ID) != nil
}

// CallFor is c, the request's call, as it acknowledges b: made as the session b was
// sent to where the connection holds that one, since the users of one machine share
// its connection and nothing says which of them answers (RFC 22 §4.4). On 3.x the
// acknowledgement of an oplock's break counts in the channel of the open it names
// (RFC 22 §6.5).
func (s *State) CallFor(b *Break, c vfs.Call) (_ vfs.Call, err error) {
	channel := c.Channel
	if s.Conn.dialect() >= wire.Dialect300 {
		channel.Open = b.open
	}
	if h := s.Conn.held(b.session); h != nil && h.Session != nil {
		c, err = h.Session.call(c.Identity.Client, c.Identity.Protection)
	}
	c.Channel = channel
	return c, err
}

// recipient is a session a callback is for, and the connections that hold it.
type recipient struct {
	session *Session
	files   *FileIDs
	on      []*ConnSessions
}

// recipient is e as one: false for none, one being set up and one that is ending.
// The caller holds the registry's lock.
func (e *registered) recipient() (recipient, bool) {
	if e == nil || e.session == nil || len(e.on) == 0 {
		return recipient{}, false
	}
	return recipient{e.session, e.on[0].Held(e.session.ID).Files, slices.Clone(e.on)}, true
}

// named is the session at names, false for none.
func (r *Registry) named(at vfs.SessionRef) (recipient, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	to, ok := r.byID[at.ID].recipient()
	return to, ok && to.session.Ref() == at
}

// sessionsOf is the sessions of client.
//
// ponytail: it walks every session of the server under the registry's lock, for a
// break with every open disconnected and for a share that is gone. Index them by
// client if a profile shows the walk.
func (r *Registry) sessionsOf(client vfs.ClientID) []recipient {
	r.mu.Lock()
	defer r.mu.Unlock()
	var of []recipient
	for _, e := range r.byID {
		if to, ok := e.recipient(); ok && to.session.Client == client {
			of = append(of, to)
		}
	}
	return of
}

// Break sends the client of g the break of g to the caching to: on session at,
// which holds an open g covers, or, where at is zero, on one session of the client
// that is signed in now as one of openers (RFC 17 §3.2). It returns once the
// message is queued on a connection.
//
// A session that is gone, or has no connection to send on, is an error, but for one
// that was picked here: the next is tried, and with none left the break is not sent.
// Nor is that of an oplock whose open has no FileId in the session, or of a lease
// that no open of the session named at asked for: its CREATE is not answered yet, or
// it is disconnected, and a client drops the break of a lease it was not told of
// (MS-SMB2 3.2.5.19.2). The service asks again for a break not sent (RFC 17 §3.2).
func (r *Registry) Break(at vfs.SessionRef, openers []vfs.Principal, g vfs.CachingGrant, to vfs.GrantKind) (sent bool, err error) {
	if at != (vfs.SessionRef{}) {
		s, ok := r.named(at)
		if !ok {
			return false, errNoChannel
		}
		if g.Key != (vfs.LeaseKey{}) && !s.files.leased(g.Key) {
			return false, nil
		}
		return r.sendBreak(s, g, to)
	}
	for _, s := range r.sessionsOf(g.Client) {
		if !slices.Contains(openers, s.session.Proof.Evidence.Principal) {
			continue
		}
		if sent, _ := r.sendBreak(s, g, to); sent {
			return true, nil
		}
	}
	return false, nil
}

// sendBreak is Break on s, on the first of its connections that takes it. A break
// that takes write or handle caching is to be acknowledged, and one from read
// caching to none is not (RFC 22 §6.3).
func (r *Registry) sendBreak(s recipient, g vfs.CachingGrant, to vfs.GrantKind) (bool, error) {
	acked := g.Kind&^to&(vfs.GrantWrite|vfs.GrantHandle) != 0
	key := breakKey{client: g.Client, lease: g.Key}
	var under uint64    // the session its header names, which a lease's break has none of
	var open vfs.OpenID // the open an oplock is of
	var note notification
	if g.Key == (vfs.LeaseKey{}) {
		o, ok := s.files.oplocked(g.ID)
		if !ok {
			return false, nil
		}
		id := o.ID
		key.oplock, under, open = id, s.session.ID, o.Ref.Open
		// The service breaks an oplock to Level II or to none (RFC 14 §2.4).
		n := &wire.OplockBreak{FileIDPersistent: id.Persistent, FileIDVolatile: id.Volatile}
		if to&vfs.GrantRead != 0 {
			n.OplockLevel = wire.OplockLevelII
		}
		note = n
	} else {
		n := &wire.LeaseBreakNotification{LeaseKey: g.Key, CurrentLeaseState: LeaseState(g.Kind), NewLeaseState: LeaseState(to)}
		if g.V2 {
			n.NewEpoch = g.Epoch
		}
		if acked {
			n.Flags = wire.LeaseBreakAckRequired
		}
		note = n
	}
	var b *Break
	if acked { // before it goes out, since the answer may come before Send returns
		b = r.breaks.add(key, g.ID, open, s.session.ID)
	}
	for _, c := range s.on {
		if c.notify(under, note) == nil {
			return true, nil
		}
	}
	if b != nil {
		b.End()
	}
	return false, errNoChannel
}

// LeaseState is k as a lease's context and its break name it.
func LeaseState(k vfs.GrantKind) wire.LeaseState {
	var s wire.LeaseState
	if k&vfs.GrantRead != 0 {
		s |= wire.LeaseReadCaching
	}
	if k&vfs.GrantHandle != 0 {
		s |= wire.LeaseHandleCaching
	}
	if k&vfs.GrantWrite != 0 {
		s |= wire.LeaseWriteCaching
	}
	return s
}

// notification is a break's body.
type notification interface {
	EncodeWire(v uint32, out *resources.Buf) error
}

// notify queues a break under session on the connection: ahead of no reply, and
// neither signed nor encrypted.
//
// decision: a break is sent in the clear, also to a session whose every request is
// encrypted. MS-SMB2 3.3.4.1.4 encrypts a reply to an encrypted request, and any
// message of a session or a tree marked for it: this server marks no session, only
// shares, and a break names no tree. A client drops a connection whose encrypted
// message names another session than its transform header (3.2.5.1.1.1), and a
// lease's break names none (3.3.4.7), so an encrypted one would cost it the
// connection. What the clear shows is a lease key or a FileId and the caching kept,
// and a break forged on the way only has a client cache less. Overturned if a client
// is found to refuse a plain break, or if the server comes to mark sessions.
func (c *ConnSessions) notify(session uint64, note notification) error {
	if c.conn == nil {
		return errNoChannel
	}
	msg := &resources.Buf{B: wire.AppendBreak(nil, session)}
	if err := note.EncodeWire(wire.Dialect210, msg); err != nil { // every dialect's form
		return err
	}
	return c.conn.Send(&header{h: (*wire.Header)(msg.B)}, msg, 0)
}

// EndShare ends the trees of share in every session of client, whose state on that
// share has ended, and answers what waits on one, a LOCK core.ErrNoTree. Where the
// share moved, a session with a continuously available tree of it has its
// connections closed instead, so that the client connects again, to where the share
// is now (RFC 22 §6.3).
func (r *Registry) EndShare(client vfs.ClientID, share vfs.ShareID, moved bool) {
	for _, s := range r.sessionsOf(client) {
		ended, reconnect := s.session.Trees.endShare(share, moved)
		for _, o := range ended {
			o.Ended(core.ErrNoTree)
		}
		if !reconnect {
			continue
		}
		for _, c := range s.on {
			if c.conn != nil {
				c.conn.Close(errShareMoved)
			}
		}
	}
}
