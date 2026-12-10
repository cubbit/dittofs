package protocol

import (
	"slices"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// Get is the session id names.
func (s *Sessions) Get(id SessionID) (*Session, bool) {
	s.mu.Lock()

	defer s.mu.Unlock()

	sess, ok := s.sessions[id]

	return sess, ok
}

// ByRef is the client's session the pair names, which the two stages lay on a
// request as the session its SEQUENCE ran: client and session reference, the
// pair a member's call is due, never an id alone, since references live only
// while the client's sessions do. nil: the pair names nothing this node holds.
func (s *Sessions) ByRef(cl vfs.ClientID, ref vfs.SessionRef) *Session {
	s.mu.Lock()

	defer s.mu.Unlock()

	for _, sess := range s.byClient[cl] {
		if sess.Ref == ref {
			return sess
		}
	}

	return nil
}

// Holds reports whether the node holds a session of cl: the decision a
// client's first and last session are made under.
func (s *Sessions) Holds(cl vfs.ClientID) bool {
	s.mu.Lock()

	defer s.mu.Unlock()

	return len(s.byClient[cl]) > 0
}

// Conns is the number of connections bound to sess's fore channel.
//
// decision: it has no caller in production: the tests of this package and of
// the NFS adapter read it to see a closed connection leave its sessions, and
// the second cannot reach a method in an export_test.go. Overturned if a test
// can read the list another way, or a metric reports it.
func (s *Sessions) Conns(sess *Session) int {
	s.mu.Lock()

	defer s.mu.Unlock()

	return len(sess.conns)
}

// Latest is the back channel of cl's sessions bound last that a connection
// is still bound to and that is not silent, nil when none is: where a
// callback of the client goes. A silent channel sends nothing, so it is the
// answer only when it is the client's one channel with a connection, which
// then refuses the call with its own error. The registry's lock is released
// before any channel's is taken.
func (s *Sessions) Latest(cl vfs.ClientID) *BackChannel {
	s.mu.Lock()
	sessions := slices.Clone(s.byClient[cl])
	s.mu.Unlock()

	var (
		latest, quiet *BackChannel
		high, quietAt uint64
	)

	for _, sess := range sessions {
		b := sess.Back
		if b == nil {
			continue
		}

		b.mu.Lock()
		stamp := b.stamp
		live := len(b.conns) > 0
		silent := b.silentLocked()
		b.mu.Unlock()

		switch {
		case !live:
		case silent && stamp > quietAt:
			quiet, quietAt = b, stamp
		case !silent && stamp > high:
			latest, high = b, stamp
		}
	}

	if latest == nil {
		return quiet
	}

	return latest
}

// Limiters is the number of clients whose limiter the registry holds.
//
// decision: it has no caller in production, as Conns has none: a limiter no
// session used is invisible on the wire (it reads as a fresh one), so the
// tests of the NFS adapter that a failed CREATE_SESSION leaves none behind can
// see it only here. Overturned if a metric reports the count.
func (s *Sessions) Limiters() int {
	s.mu.Lock()

	defer s.mu.Unlock()

	return len(s.limits)
}
