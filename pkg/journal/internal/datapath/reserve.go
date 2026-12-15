package datapath

import (
	"context"
	"math"

	"github.com/cubbit/dittofs/pkg/journal/internal/capacity"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// Reserve takes, at once, everything writes writes of bytes record bytes in
// all will need, as the admission takes it: the bytes against the share's
// limit and the journal's maximum, a footer entry and an index entry per
// piece, one version per write below the version limit, and the spares the
// bytes roll into from the pool. A reservation is taken once and its writes
// draw on it through WriteReserved, so an operation that must not fail
// part-way — a clone's copies — finds every refusal before it changes
// anything.
//
// A cancelled ctx and a handle whose close began are refused as WriteAt
// refuses them; a request of negative bytes or non-positive writes is a
// caller bug, core.ErrInvalidExtent.
func (c *Core) Reserve(ctx context.Context, s *Share, bytes int64, writes int) (*capacity.Reservation, error) {
	r := new(capacity.Reservation)
	if err := c.ReserveInto(ctx, s, bytes, writes, r); err != nil {
		return nil, err
	}
	return r, nil
}

// ReserveInto is Reserve storing the reservation in caller-owned dst.
func (c *Core) ReserveInto(ctx context.Context, s *Share, bytes int64, writes int, dst *capacity.Reservation) error {
	exit, err := beginCall(ctx, s)
	if err != nil {
		return err
	}
	defer exit()
	if bytes <= 0 || writes <= 0 {
		return core.ErrInvalidExtent
	}
	return c.cap.ReserveInto(ctx, capacity.ReserveRequest{
		Tag:        s.Tag,
		Bytes:      bytes,
		Writes:     writes,
		ShareLimit: s.Limit(),
	}, dst)
}

// WriteCharge is capacity.WriteCharge at the core's segment cap: the record
// bytes a write of payload bytes can append into any room its stream's active
// segment has, the split at the cap and the one record a split straddling a
// partly filled segment appends included.
func (c *Core) WriteCharge(payload int64) int64 {
	return capacity.WriteCharge(payload, c.segCap)
}

// WriteReserved appends p at off of file id as a write record drawn from the
// reservation r, under s's tag, and returns the version it carries. A
// reservation is owned by one goroutine at a time — its draws, its writes and
// its Release — so a caller never runs two WriteReserved of one r at once; see
// capacity.Reservation. It is
// WriteAt with the reservation's grant in place of the admission's: the tag
// check, the append domain, the publish and the counters are the same, and no
// limit of the journal refuses it while r holds enough. A write r no longer
// holds enough for is refused with core.ErrReservationExhausted before any
// version is drawn or byte written. A cancelled ctx and a zero-length or
// invalid write are refused as WriteAt refuses them, drawing nothing. A
// valid write of any bytes on a read-only journal is refused with
// core.ErrJournalReadOnly, drawing nothing either.
func (c *Core) WriteReserved(ctx context.Context, s *Share, r *capacity.Reservation, id core.FileID, off int64, p []byte, mtime int64) (core.Version, error) {
	exit, err := beginCall(ctx, s)
	if err != nil {
		return core.Version{}, err
	}
	defer exit()
	if err := c.checkTag(s, id); err != nil {
		return core.Version{}, err
	}
	if len(p) == 0 {
		return core.Version{}, nil
	}
	if off < 0 || off > math.MaxInt64-int64(len(p)) {
		return core.Version{}, core.ErrInvalidExtent
	}
	// A reservation is only the share's that took it: its bytes and entries
	// were charged there, and another share's write would spend them under the
	// wrong tag. That is a caller bug, refused before anything is drawn.
	if s.Tag != r.Tag() {
		return core.Version{}, core.ErrInvalidSetting
	}
	// A reserved write appends a record, so a read-only journal refuses it at
	// once, drawing nothing from the reservation (RFC 1 §5.4). The plain
	// write's check runs inside the admission's Take, which a reserved write
	// never reaches, so this is its only one.
	//
	// decision: the check runs once, before the append domain, as Take's
	// does for a plain write, so it leaves the window every append path's
	// check leaves: a write already past it when the journal turns read-only
	// draws its version and goes on. On the stream whose stop turned the
	// journal read-only it answers the stream's stopped error; on any other
	// stream it appends as it would have a moment before. The window holds
	// only the writes past the check at the entry; every later one is
	// refused here. Close it for every write path at once if a caller must
	// see ErrJournalReadOnly for every write after the entry: a stopped
	// append can answer the read-only refusal instead, since the stream
	// fires its stop consumer, which enters the state, under the lock its
	// appends read the stop under, and an append on another stream would
	// need the check under that stream's own append lock. A stop whose
	// cause chains fs.ErrClosed enters nothing — the journal's own close,
	// which every later call answers its own way — so for that cause alone
	// this gate holds nothing to refuse.
	if err := c.dur.Admit(); err != nil {
		return core.Version{}, err
	}
	// The append loop draws this write's version from the reservation, under
	// the file's append domain, exactly where a plain write's Take draws its
	// own: the versions of one file are appended in the order they were
	// assigned, so a reserved write parked before the domain can never carry an
	// older version than a plain write that took the domain first.
	v, n, err := c.appendAndPublish(ctx, s, id, off, p, mtime, r)
	c.writtenBytes.Add(uint64(n))
	return v, err
}
