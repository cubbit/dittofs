package model

import (
	"context"
	"errors"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// Reservation is what a step calls on a reservation a share's handle granted:
// the calls of *journal.Reservation the model-based test drives.
type Reservation interface {
	WriteAt(ctx context.Context, id journal.FileID, off int64, p []byte, mtime int64) (journal.Version, error)
	Close() error
}

// reservedPayload is the largest payload whose write the model decides
// against a reservation's bytes: its record, a header, the write's mtime and
// the payload to the record grid, lands whole in a segment of the sequences'
// size, which is the one case the bytes it can draw have a closed form for.
const reservedPayload = 1024

// recordBytes is what one write record of n payload bytes costs, as the
// journal's own segment package counts it. A write whose bytes straddle a
// segment's end is two records, and costs recordBytes(0) more.
func recordBytes(n int64) int64 { return segment.RecordBytes(n) }

type reservedState uint8

const (
	// reservedLive is a reservation its share's handle granted and nothing
	// closed.
	reservedLive reservedState = iota
	// reservedClosed is one its own Close released while its handle stayed
	// open.
	reservedClosed
	// reservedGone is one whose handle closed: a crash, a reopen or a forget
	// of its share released it, as every call of it then answers.
	reservedGone
)

// Reserved is the model's record of one reservation: its share, the writes it
// still holds, and what is known of the record bytes it still holds.
//
// The journal charges each write the most its records can take and returns
// the part they did not land, so the record bytes left after a write are
// known only to within one record header and mtime: lo and hi bound them.
//
// ponytail: the leftover is known only to within one record header because
// the model does not track the active segment's room, which decides whether a
// write is one record or two. Track that room to make the byte axis exact,
// and certainlyCovers and certainlyShort then agree, when the gap between lo
// and hi hides a refusal worth deciding.
type Reserved struct {
	tag      shareTag
	state    reservedState
	versions int
	// lo and hi bound the record bytes the reservation still holds.
	lo, hi int64
	// exact is whether the index entries it still holds are known to cover
	// every write it has left; a write past reservedPayload spends a count the
	// model does not follow.
	exact bool
}

// Lose records that the reservation's handle closed.
func (r *Reserved) Lose() { r.state = reservedGone }

// certainlyCovers is whether the reservation surely holds a write of n
// payload bytes: a version, and record bytes and entries for the write.
func (r *Reserved) certainlyCovers(n int64) bool {
	return r.exact && n <= reservedPayload && r.versions > 0 && recordBytes(n) <= r.lo
}

// certainlyShort is whether the reservation surely no longer holds a write of
// n payload bytes: no version left, or fewer record bytes than its smallest
// record.
func (r *Reserved) certainlyShort(n int64) bool {
	return r.versions == 0 || recordBytes(n) > r.hi
}

// draw takes a write of n payload bytes the journal accepted.
func (r *Reserved) draw(n int64) {
	r.versions--
	r.hi = max(r.hi-recordBytes(n), 0)
	if n > reservedPayload {
		r.exact, r.lo = false, 0
		return
	}
	r.lo = max(r.lo-recordBytes(n)-recordBytes(0), 0)
}

// Reserve applies a Reserve of n record bytes for writes writes through share
// tag, to which the journal returned err. It returns the reservation, nil
// when the journal refused.
//
// decision: the refusals the model has a rule for are an ask of nothing,
// ErrInvalidExtent, a cancelled context, and the version limit, decided
// against the versions the live reservations hold plus writes (the
// set_version_limit step draws it). The other limits' refusals are reported
// but not decided: the sequences' shares have no limit, the journal's maximum
// is a thousand times what a sequence appends, and the spare refusal is
// retried by the target as it is for any write, so none is reachable. Give the
// model each such limit's rule, with the share's tally and the held figures it
// reads, when a sequence's shares are given a limit or its maximum is made
// small.
func (m *Model) Reserve(tag shareTag, n int64, writes int, err error) (*Reserved, error) {
	const op = "reserve"
	if m.crashed {
		return nil, m.misuse(op, fileID{}, "called between Crash and Reopen")
	}
	switch {
	case cancelled(err):
		return nil, nil
	case n <= 0 || writes <= 0:
		if !errors.Is(err, journal.ErrInvalidExtent) {
			return nil, m.mismatch(op, fileID{}, "returned %v for an ask of %d bytes and %d writes, want ErrInvalidExtent", err, n, writes)
		}
		return nil, nil
	}
	if done, mis := m.readOnlyAnswer(op, fileID{}, err); done {
		return nil, mis
	}
	switch {
	case limitRefused(err):
		_, mis := m.versionAnswer(op, fileID{}, err, m.heldVersions(), uint64(writes))
		return nil, mis
	case err != nil:
		return nil, unexpected(m, op, fileID{}, err)
	}
	if _, mis := m.versionAnswer(op, fileID{}, nil, m.heldVersions(), uint64(writes)); mis != nil {
		return nil, mis
	}
	r := &Reserved{tag: tag, versions: writes, lo: n, hi: n, exact: true}
	m.reservations = append(slices.DeleteFunc(m.reservations, func(r *Reserved) bool { return r.state != reservedLive }), r)
	return r, nil
}

// ReservationWrite applies a write of p at off of file id through r, to which
// the journal returned v and err.
//
// A write the reservation's handle no longer has is refused ErrClosed before
// anything else. Otherwise it is a write through the reservation's share —
// refused ErrOtherShare as any is, a zero-length one accepted drawing
// nothing — and then the journal's own refusal comes first: a stopped
// stream's read-only journal refuses it before the reservation is asked,
// drawing nothing. Then the reservation's: ErrClosed once its own Close ran,
// and ErrReservationExhausted when it no longer holds a version or the record
// bytes of the write. Between what surely fits and what surely does not, the
// record's landing decides and either answer is the journal's.
//
// decision: an accepted write draws one held version, and so does an attempt
// the spare pool refuses after its draw: the draw takes the version from the
// reservation's own count and from the journal's held figure together, and the
// refusal gives back its bytes and entries but not the version. The target
// retries such an attempt and reports each as spent through ReservationSpent,
// which the model charges to the reservation before it judges the retry, so a
// reservation of one write whose first attempt was refused answers its retry
// ErrReservationExhausted. It relies on every spare refusal of a reservation
// write coming after its draw, as the journal's draw precedes its roll; withdraw
// it if a refusal can come before the draw, which would spend nothing.
func (m *Model) ReservationWrite(r *Reserved, id fileID, off int64, p []byte, mtime int64, v version, err error) error {
	const op = "reservation write"
	if cancelled(err) {
		return m.known(op, id)
	}
	other := false
	if f := m.files[id]; f != nil && f.tag != r.tag && f.holdsAnything() {
		other = true
	}
	n := int64(len(p))
	switch {
	case r.state == reservedGone:
		if !errors.Is(err, journal.ErrClosed) {
			return m.mismatch(op, id, "returned %v, want ErrClosed: the reservation's handle is closed", err)
		}
		return nil
	case errors.Is(err, journal.ErrClosed):
		if r.state != reservedClosed || n == 0 || other {
			return m.mismatch(op, id, "returned ErrClosed from a reservation not closed, or for a write that is refused or draws nothing first")
		}
		return nil
	case errors.Is(err, journal.ErrReservationExhausted):
		if r.state != reservedLive || n == 0 || other || r.certainlyCovers(n) {
			return m.mismatch(op, id, "returned ErrReservationExhausted for a write the reservation holds, or that is refused or draws nothing first")
		}
		return nil
	case limitRefused(err) && n > 0 && (r.state != reservedLive || r.certainlyShort(n)):
		// The journal judges the reservation's own state, bytes and versions
		// before it draws a version, so no limit refusal answers one of those.
		return m.mismatch(op, id, "refused for the version limit a write the reservation refuses first: state %d, %d versions, %d to %d record bytes left", r.state, r.versions, r.lo, r.hi)
	case err == nil && n > 0 && r.state == reservedClosed:
		return m.mismatch(op, id, "accepted a write through a reservation its Close released")
	case err == nil && n > 0 && r.certainlyShort(n):
		return m.mismatch(op, id, "accepted a write of %d bytes the reservation no longer holds: %d versions, %d to %d record bytes left", n, r.versions, r.lo, r.hi)
	}
	if err := m.writeAt(0, r.tag, id, off, p, mtime, v, err); err != nil {
		return err
	}
	if err == nil && n > 0 {
		r.draw(n)
	}
	return nil
}

// ReservationSpent applies n, how many versions refused attempts of the next
// write through r spent: each left the reservation one version fewer, and the
// versions the reservations hold with it, as the journal's twin ledgers are.
func (m *Model) ReservationSpent(r *Reserved, n int) {
	if r.state == reservedLive {
		r.versions = max(r.versions-n, 0)
	}
}

// ReservationClose applies a Close of r, to which the journal returned err:
// the first Close of a live reservation succeeds, every later one, and every
// one after its handle closed, is refused ErrClosed.
func (m *Model) ReservationClose(r *Reserved, err error) error {
	const op = "reservation close"
	if r.state != reservedLive {
		if !errors.Is(err, journal.ErrClosed) {
			return m.mismatch(op, fileID{}, "returned %v, want ErrClosed: the reservation is released", err)
		}
		return nil
	}
	if err != nil {
		return m.mismatch(op, fileID{}, "returned %v, want nil: the reservation is open", err)
	}
	r.state = reservedClosed
	return nil
}
