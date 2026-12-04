package protocol

import (
	"context"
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

	ch.unbindLocked(c)

	if s.down == nil || s.stopping.Load() {
		return
	}

	s.mu.Lock()
	sess, ok := s.sessions[ch.ID]
	s.mu.Unlock()

	if ok {
		s.downLocked(ctx, sess)
	}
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
		s.downLocked(ctx, sess)
	}

	return last
}

// downLocked marks the back channel of sess's client down unless another of
// its sessions on this node still has a connection bound, and drops the
// status the client kept, which showed the channel up. The caller holds the
// client's back-channel lock. A refused mark is logged and changes nothing.
func (s *Sessions) downLocked(ctx context.Context, sess *Session) {
	s.mu.Lock()
	others := slices.Clone(s.byClient[sess.Client])
	s.mu.Unlock()

	for _, o := range others {
		if o.Back != nil && o.Back.Conns() > 0 {
			return
		}
	}

	if err := s.down.ChannelDown(ctx, vfs.Call{Client: sess.Client}, sess.Client); err != nil {
		s.log.Warn("nfs: marking the back channel down failed", "client", sess.Client, "error", err)

		return
	}

	sess.lim.marked.Store(true)
	s.ForgetStatus(sess)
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
