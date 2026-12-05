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
// no back channel left on this node, and log a refusal of it on log, which
// discards when nil.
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
// no mark: its handler disconnects the client instead.
func (s *Sessions) Destroy(ctx context.Context, id SessionID) (last bool) {
	s.mu.Lock()
	sess, ok := s.sessions[id]
	s.mu.Unlock()

	if !ok {
		return false
	}

	sess.lim.back.Lock()

	defer sess.lim.back.Unlock()

	bound := sess.Back != nil && sess.Back.Conns() > 0

	last = s.End(id)
	if !last && bound && s.down != nil {
		s.downLocked(ctx, sess.Client, sess.lim)
	}

	return last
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
