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
// does, and reports through Spent the versions its retried attempts drew; a
// draw step checks it against the journal's NextVersion.
func (m *Model) Issued() version {
	return maxVersion(maxVersion(m.issued, m.onDisk()), m.floor)
}

// Spent applies v, the highest version the target reports its retried
// attempts drew and spent: the journal issued it to no file, so the counter
// stands above it and the version limit counts from there. A v at or below
// the versions already issued changes nothing.
//
// Provenance: model-agreement, with RFC 1 §4.3's version limit and §6's
// reserved-write spend. A version at or above the limit is refused because
// RFC 1 §4.3 forbids issuing one there; the spend itself is the journal's
// documented behaviour for a spare refusal after the draw, so the model takes
// the target's word for it. The rule's single independent guard is the retry
// target's at-most-one-spend check, which fails any attempt that draws more
// than one version, successful or refused.
//
// decision: a spent version is taken on the target's word, read from the
// counter around the refused attempt, and only bounded by the limit: the
// journal draws a write's version before the spare pool may refuse its roll
// and does not give it back, and the target's retry hides that refusal, so
// nothing the model sees could tell the versions apart. A journal that spends
// extra versions inside one call is caught by the retry target's
// at-most-one-spend check; one that draws outside a retried call is caught by
// the draw step's check of NextVersion only while no spare refusal comes
// between the two, since the target's word covers every version below the
// counter after the refusal. Withdraw it if the journal ever gives a refused
// write's version back.
func (m *Model) Spent(v version) error {
	if v.Compare(m.Issued()) <= 0 {
		return nil
	}
	if m.limited && v.Compare(m.limit) >= 0 {
		return m.mismatch("spent version", fileID{}, "drew version %v in a refused attempt, at or above the version limit %v: no version is issued there", v, m.limit)
	}
	m.issued = v
	return nil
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
