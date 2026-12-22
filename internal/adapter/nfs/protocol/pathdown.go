package protocol

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// SessionsOption sets an optional part of the registry NewSessions builds.
type SessionsOption func(*Sessions)

// MarkDown has the registry tell svc, through ChannelDown, that a client has
// no back channel left on this node. log gets a refusal of it and the back
// channels' Debug lines, and discards when nil.
func MarkDown(svc vfs.Service, log *slog.Logger) SessionsOption {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	return func(s *Sessions) {
		s.down = svc
		s.log = log
	}
}

// Stopping has the closes that follow, those of the adapter's own stop, mark
// no client's back channel down.
func (s *Sessions) Stopping() {
	s.stopping.Store(true)
}

// UnbindBack takes c off ch, for a closing connection's cleanup, and marks the
// client's back channel down where no session of the client keeps a
// connection bound. All of it holds the client's back-channel lock, so the
// client's next bind waits for the mark and its own Connect, after, clears it.
func (s *Sessions) UnbindBack(ctx context.Context, ch *BackChannel, c *core.Conn) {
	ch.cl.Lock()

	defer ch.cl.Unlock()

	if sess := s.unbound(ch, c); sess != nil {
		s.downLocked(ctx, sess.Client, sess.lim)
	}
}

// UnbindFailed takes c off ch for a back bind whose registration failed, and
// where no session of the client keeps a connection bound leaves the client's
// ChannelDown owed to the sweep: the bind's request makes no second call
// that changes state. A bind of the client before the sweep makes the owed
// call moot, and the sweep drops it.
func (s *Sessions) UnbindFailed(ch *BackChannel, c *core.Conn) {
	ch.cl.Lock()

	defer ch.cl.Unlock()

	if sess := s.unbound(ch, c); sess != nil && !s.anyBound(sess.Client) {
		sess.lim.owed = true
	}
}

// unbound takes c off ch and answers the session ch belongs to, or nil
// where no mark is to follow: the registry marks nothing, it is stopping, or
// the session is gone. The caller holds the client's back-channel lock.
func (s *Sessions) unbound(ch *BackChannel, c *core.Conn) *Session {
	ch.unbindLocked(c)

	if s.down == nil || s.stopping.Load() {
		return nil
	}

	s.mu.Lock()
	sess := s.sessions[ch.ID]
	s.mu.Unlock()

	return sess
}

// Destroy ends the session id names as End does, for DESTROY_SESSION, and
// where it was not the client's last on this node and held the client's only
// bound back channel, marks the channel down. The last session's end makes
// no mark: its handler disconnects the client instead. The calls the session
// held go to the client's limiter, sent at once on the client's latest live
// back channel, or as a live channel's slots free, or by the sweep once one is
// bound.
func (s *Sessions) Destroy(ctx context.Context, id SessionID) (last bool) {
	s.mu.Lock()
	sess, ok := s.sessions[id]
	s.mu.Unlock()

	if !ok {
		return false
	}

	sess.lim.back.Lock()

	defer sess.lim.back.Unlock()

	// Another Destroy of the session may have ended it, and carried its
	// calls, while this one waited for the lock: only the call that ends
	// the session carries them.
	s.mu.Lock()
	_, ok = s.sessions[id]
	s.mu.Unlock()

	if !ok {
		return false
	}

	bound := sess.Back != nil && sess.Back.Conns() > 0

	last = s.End(id)

	if sess.Back != nil {
		// decision: the calls the client refused at the RPC level are carried
		// only here, at the end of a session whose channel is not silent,
		// never by the sweep of a channel the refusals silenced, nor sent
		// again on the session, whose freed slot goes to whatever waits for
		// it: a client that refuses a call and then destroys the session, as
		// pynfs DSESS9003 does, receives it on its next one. A silent
		// channel so still drops its refused calls, and their delegations
		// are revoked at the recall's deadline. Overturned if a client is
		// seen refusing calls until silence and then making a new session.
		//
		// The refused and the held calls are taken in one step, since an
		// answer on the channel can still move a call from one to the other,
		// then kept and sent as carryLocked keeps and sends a channel's.
		sess.lim.carried.add(len(sess.Back.tab), sess.Back.endedLocked()...)
		s.sendCarriedLocked(sess.Client, sess.lim)
	}

	if !last && bound && s.down != nil {
		s.downLocked(ctx, sess.Client, sess.lim)
	}

	return last
}

// carryLocked keeps the calls the ended channel held on lim, the
// client's limiter, oldest first, then sends what lim carries. The caller
// holds the client's back-channel lock.
//
// decision: the limiter carries at most as many calls as the end of the
// largest channel that put calls on it while it held any can hand over,
// endCallsPerSlot per slot: the calls refused at the RPC level, those in
// flight and the overtaken recalls, each kept to one per slot. So a session
// whose end finds no other end's calls carried, a freed slot having just
// taken the last of them included, has every call it hands over kept. They
// are kept past the session that held them, until each one's deadline or the
// client's end. The calls of several ends past that bound still drop the
// oldest, within its deadline, and the service then revokes that recall's
// delegation despite a live back channel. Overturned if a client is seen
// ending sessions faster than its calls' deadline with more calls held than
// one channel's end hands over.
func (s *Sessions) carryLocked(cl vfs.ClientID, lim *limiter, ended *BackChannel) {
	lim.carried.add(len(ended.tab), ended.heldLocked()...)

	s.sendCarriedLocked(cl, lim)
}

// sendCarriedLocked sends the calls lim carries on the latest live back
// channel of client cl, if any, as new calls on its free slots; those past
// their deadline are dropped as they come to be sent. The caller holds the
// client's back-channel lock.
//
// decision: a carried call is sent by the session's end or the sweep that
// finds a channel silent, where another back channel of the client is live,
// by a slot of a live channel freeing, and otherwise by the first sweep after
// a bind, never by the bind itself: CREATE_SESSION binds its back channel
// before the client reads the reply naming the session, so a call queued then
// names a session the client does not know yet. That window is narrowed, not
// closed: a sweep that runs between the CREATE_SESSION's bind and the
// client's read of its reply, while its Connect runs, sends the call into it
// all the same. Nor is the sweep's period a hard bound on the wait, since the
// sweep skips a client whose bind holds its back-channel lock, so the wait can
// run to two periods, 10 s, or more. A client that answers such a call
// NFS4ERR_BADSESSION faults the new channel, which its next SEQUENCE reports,
// and the call is carried again, within its deadline from its first sending,
// for the client's next back channel. Overturned if a client is seen
// answering a carried call so on a session it goes on using: the first
// SEQUENCE on the new session would then send the carried calls instead.
func (s *Sessions) sendCarriedLocked(cl vfs.ClientID, lim *limiter) {
	lim.carried.mu.Lock()
	n := len(lim.carried.calls)
	lim.carried.mu.Unlock()

	if n == 0 {
		return
	}

	if b := s.Latest(cl); b != nil {
		b.sendCarried()
	}
}

// downLocked marks the back channel of client cl, whose limiter is lim,
// down unless another of its sessions on this node still has a connection
// bound, and drops the status the client kept, which showed the channel up.
// The caller holds the client's back-channel lock. A mark the service fails
// is logged and left owed to the sweep, which calls this again; one it
// answers with a stale client is dropped, since the client is gone, and so is
// one a bound connection makes moot, a bind of the client's since included.
func (s *Sessions) downLocked(ctx context.Context, cl vfs.ClientID, lim *limiter) {
	lim.owed = false

	if s.anyBound(cl) {
		return
	}

	err := s.down.ChannelDown(ctx, vfs.Call{Client: cl}, cl)

	switch {
	case err == nil:
		lim.marked.Store(true)
		s.forget(lim)
	case errors.Is(err, &vfs.StateError{Kind: vfs.StateStaleClient}):
		s.log.Debug("nfs: the client marked down is gone", "client", cl)
	default:
		lim.owed = true

		s.log.Warn("nfs: marking the back channel down failed", "client", cl, "error", err)
	}
}

// anyBound reports whether a session of client cl on this node still has a
// connection bound to its back channel.
func (s *Sessions) anyBound(cl vfs.ClientID) bool {
	s.mu.Lock()
	others := slices.Clone(s.byClient[cl])
	s.mu.Unlock()

	for _, o := range others {
		if o.Back != nil && o.Back.Conns() > 0 {
			return true
		}
	}

	return false
}

// Rebound drops the status the client of sess kept where this node marked
// its back channel down since its last registration, or where that status
// shows the channel down, both of which a registration through Connect, just
// made, has cleared. A mark that lands between the Connect and this call is
// taken here, and the status a renewal keeps after it shows the channel down,
// so the next registration drops it all the same. On one node only this node
// marks the client, so a client never marked keeps a status the registration
// left as it was.
func (s *Sessions) Rebound(sess *Session) {
	marked := sess.lim.marked.Swap(false)
	if kept := sess.lim.kept.Load(); marked || kept != nil && kept.ChannelDown {
		s.ForgetStatus(sess)
	}
}
