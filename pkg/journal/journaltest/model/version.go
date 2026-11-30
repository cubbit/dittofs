package model

import (
	"errors"

	"github.com/cubbit/dittofs/pkg/journal"
)

// Issued returns the highest version the journal's counter stands at: every
// version it issues next exceeds it. It is the highest issued, on disk or in
// the floor of the last reopen.
//
// decision: the counter is taken to stand at that maximum, which holds while
// the target opens with a floor above every version on disk, as the fixture
// does; a draw step checks it against the journal's NextVersion.
//
// ponytail: reservations are pruned only when Reserve grants one, so the list
// is as long as the run's reserves. Prune on close if a run reserves without
// bound.
func (m *Model) Issued() version {
	return maxVersion(maxVersion(m.issued, m.onDisk()), m.floor)
}

// heldVersions is how many versions the live reservations still hold.
func (m *Model) heldVersions() uint64 {
	var n uint64
	for _, r := range m.reservations {
		if r.state == reservedLive {
			n += uint64(r.versions)
		}
	}
	return n
}

// limitRefused reports whether err is a refusal for the version limit.
func limitRefused(err error) bool {
	var ns *journal.NoSpaceError
	return errors.As(err, &ns) && ns.Limit == journal.LimitVersion
}

// owed reports whether the version limit refuses a call that needs versions
// versions, beside the held ones the call may not spend: the versions left
// below the limit are fewer than held plus needed. No limit set by the run
// refuses nothing: the target's own window is more than a sequence draws.
func (m *Model) owed(held, needed uint64) bool {
	if !m.limited {
		return false
	}
	next := m.Issued().Counter + 1
	var left uint64
	if m.limit.Counter > next {
		left = m.limit.Counter - next
	}
	return left < held+needed
}

// versionAnswer judges the version limit's part of the answer of a call that
// draws one version beside held versions that are not its own: a refusal for
// the limit is right exactly when owed, and so is no acceptance. It returns
// whether the call was refused for the limit.
func (m *Model) versionAnswer(op string, id fileID, err error, held, needed uint64) (bool, error) {
	owed := m.owed(held, needed)
	switch {
	case limitRefused(err) && !owed:
		return true, m.mismatch(op, id, "refused for the version limit %v, which leaves versions for it: the highest issued is %v", m.limit, m.Issued())
	case limitRefused(err):
		return true, nil
	case err == nil && owed:
		return false, m.mismatch(op, id, "accepted, but the version limit %v leaves no version for it: the highest issued is %v", m.limit, m.Issued())
	}
	return false, nil
}

// Draw applies a Draw of the journal, to which it returned v and err. A draw
// issues a version like a write's and appends nothing, so no file holds it.
//
// It is refused for the version limit exactly when the next version, beside
// the ones an open reservation holds, would reach it.
func (m *Model) Draw(v version, err error) error {
	const op = "draw"
	if m.crashed {
		return m.misuse(op, fileID{}, "called between Crash and Reopen")
	}
	refused, mis := m.versionAnswer(op, fileID{}, err, m.heldVersions(), 1)
	switch {
	case mis != nil:
		return mis
	case refused:
		return nil
	case err != nil:
		return unexpected(m, op, fileID{}, err)
	}
	return m.issue(op, fileID{}, v)
}

// SetVersionLimit applies a SetVersionLimit of mark, to which the journal
// returned err. The limit is set, not raised, so a mark below the versions
// already issued is accepted and refuses every draw from then on. A mark with
// an epoch is refused with ErrUnknownFormat and the limit stays.
//
// decision: the limit is the run's, kept in memory: a restart drops it, as
// the journal opens with none and its caller raises one before serving. The
// target re-raises a window no sequence draws, so the model expects no limit
// after a restart until the sequence sets one again. Withdraw it if a target
// keeps the limit across a restart.
func (m *Model) SetVersionLimit(mark version, err error) error {
	const op = "set version limit"
	if m.crashed {
		return m.misuse(op, fileID{}, "called between Crash and Reopen")
	}
	if mark.Epoch != 0 {
		if !errors.Is(err, journal.ErrUnknownFormat) {
			return m.mismatch(op, fileID{}, "returned %v for a mark with an epoch, want ErrUnknownFormat", err)
		}
		return nil
	}
	if err != nil {
		return m.mismatch(op, fileID{}, "returned %v, want nil: any mark without an epoch is accepted", err)
	}
	m.limit, m.limited = mark, true
	return nil
}
