package segment

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"sync/atomic"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

// ErrDirSyncRefused is the sentinel a make's failed directory sync fails
// with: the device refused to make a finished spare's name durable, the one
// step of a make a device in this state answers every time, which the pool
// counts a refused segment for the read-only rule (the decision at the
// counter in refill states that rule's ceiling). Every other
// step of a make fails with its own error alone.
var ErrDirSyncRefused = errors.New("segment: the directory sync of a new spare failed")

// Maker makes spares: whole segments at the cap, reading as zeros end to
// end, durable under their final name, accounted at the cap in the ledger before any
// storage is touched. A spare is made whole or not at all — a crash leaves no
// `<id>.seg`, or a whole one — and whatever a failed making leaves behind is
// unlinked before the reservation it holds is returned.
type Maker struct {
	fs  storage.FS
	set *Set
	max int64
	log *slog.Logger

	// decision: last is the id allocator, a capacity-domain fact held in one
	// atomic: no lock of its own and none taken while an id is drawn, so ids
	// ascend in draw order across every caller. An id a make drew and then
	// lost — refused, or failed — is never drawn again: reuse would have a
	// crash-durable leftover and a later spare meet under one name. Gaps are
	// allowed; no rule asks the ids to be dense. Overturn only if one does —
	// then this becomes a ledger-owned range, under its lock.
	last atomic.Uint64 // the largest id drawn or named by the directory
}

// NewMaker returns a Maker drawing spares over fs into the ledger set,
// reserving each spare's cap against the journal maximum max, and drawing its
// first id above last. A nil fs or set, or a maximum that is not a size, is a
// caller bug and panics, as NewSet panics on its cap. A nil logger keeps the
// Maker silent.
func NewMaker(fsys storage.FS, set *Set, max int64, last core.SegmentID, log *slog.Logger) *Maker {
	if fsys == nil {
		panic("segment: a Maker needs its storage")
	}
	if set == nil {
		panic("segment: a Maker needs its ledger")
	}
	if max <= 0 {
		panic(fmt.Sprintf("segment: the journal maximum %d is not a size spares can be reserved against", max))
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	m := &Maker{fs: fsys, set: set, max: max, log: log}
	m.last.Store(uint64(last))
	return m
}

// HighestID returns the largest id over the names of the segments and spares
// a journal directory holds, or 0 over none: the id a fresh Maker resumes
// drawing above, so the first spare a restart makes is above every name the
// directory already holds. Names the format refuses count for nothing,
// however large a number they carry, and so do the format's own files.
func HighestID(names []string) core.SegmentID {
	var top core.SegmentID
	for _, name := range names {
		switch kind, id := format.ClassifyName(name); kind {
		case format.NameSegment, format.NameSpare:
			if id > top {
				top = id
			}
		}
	}
	return top
}

// drawID returns the next id. It is Maker's own, but the recycle draws from
// the same counter.
func (m *Maker) drawID() core.SegmentID {
	return core.SegmentID(m.last.Add(1))
}

// Make makes one spare and returns its id. On every failure it returns an id
// of 0 and an error naming the id and the step that failed, wrapping the
// step's own error — so errors.Is still holds for the caller reading its
// class out of it — and the spare is never taken: a failed make leaves no
// spare in the ledger, or one its retirement, not a stream, unlinks.
func (m *Maker) Make() (core.SegmentID, error) {
	return m.makeUnder(context.Background(), m.max, false)
}

// makeConditioned is Make with zeros written over the whole cap, and synced,
// before the spare is named: a spare of the conditioned grade, as the pool
// makes its initial stock. Once halt is done during the fill, the fill
// writes no further chunk and starts no further sync, and the make fails with
// halt's error, cleaned up as any failed make is, though every zero may have
// been written. A halt that lands after the fill's last check leaves the make
// to sync, rename and name its spare as any make does.
func (m *Maker) makeConditioned(halt context.Context) (core.SegmentID, error) {
	return m.makeUnder(halt, m.max, true)
}

// MakeOverMax is Make with one segment cap of room past the maximum: the
// read-only probe's one spare, kept as the reopen's first, which a journal
// filled to its maximum must still be able to make.
//
// decision: the probe's spare may take the footprint one cap past the
// maximum. That departs on purpose from RFC 1 §6, where creating a segment,
// a spare included, reserves its cap against the maximum: §5.4 says only that
// the probe "tries to make a spare" and does not cover a full journal, which
// lives off recycling, which a read-only journal does not run, so a spare
// held to the maximum is never made and the journal stays read-only after its
// device recovers. This fills that gap and is an open question for the RFC's
// owner. The probe holds at most one spare, so the overshoot is one cap,
// carried into the reopen, where the admission refuses content until
// retirement brings the footprint back under. Its ceiling: one failed make
// whose cleanup unlink also fails leaves its reservation standing until
// something retires the leftover, which a read-only journal may never do, so
// every later probe is refused at max plus a cap and logs a warning every
// probe interval, and the journal stays read-only until something outside it
// reopens it. Overturned by the RFC owner's ruling, by a reopen over the
// maximum seen to refuse what it must serve, or by such a stranded
// reservation seen in the field, either of which would take the spare from a
// reserve held inside the maximum instead.
func (m *Maker) MakeOverMax() (core.SegmentID, error) {
	return m.makeUnder(context.Background(), m.max+m.set.cap, false)
}

// MakeOutsideLimits is Make with no maximum ceiling: the open's emptying copy
// makes a spare outside every limit when the repack reserve and headroom
// cannot serve one, as the open's re-appends make theirs ([RFC 1 §6]). The
// copy writes into it and the source's unlink frees the source's accounted
// bytes; the copy retries once in another spare, so an open makes at most two.
// A make the device refuses answers its own error, and a context ended before
// the make answers its own error and removes a spare the cancellation caught
// after it was made.
//
// decision: the emptying copy's spare is not bounded against the footprint,
// because the directory may already stand above a maximum lowered after its
// files were written, or left so by a probe spare, and the open must still
// empty its ended segments. Overturned by an RFC ruling that the emptying
// copy must refuse at the maximum instead, or by a past-limit copy seen to
// leave the directory past its maximum after the source's unlink where the
// source was not early-sealed.
func (m *Maker) MakeOutsideLimits(ctx context.Context) (core.SegmentID, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	id, err := m.makeUnder(ctx, math.MaxInt64, false)
	if err != nil {
		return 0, err
	}
	if cerr := ctx.Err(); cerr != nil {
		return 0, errors.Join(cerr, m.Discard(id))
	}
	return id, nil
}

// Discard removes a spare the caller cannot take: its file is unlinked and
// its ledger row dropped, as a failed make's cleanup does. A removal the
// device refuses leaves the spare accounted on disk for the next open to
// re-adopt.
func (m *Maker) Discard(id core.SegmentID) error {
	if err := m.fs.Remove(format.SegmentName(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	_, err := m.set.DropSpare(id)
	return err
}

// makeUnder makes one spare, reserving it against max, its zeros written
// where fill is set, until halt is done.
func (m *Maker) makeUnder(halt context.Context, max int64, fill bool) (core.SegmentID, error) {
	// The reservation sits before any storage is touched, so a refusal owns
	// no I/O at all, and it is the ledger's own critical section that decides
	// against the maximum, so two makes near it never both pass.
	id := m.drawID()
	if err := m.set.AddSpare(id, max); err != nil {
		return 0, fmt.Errorf("segment: making %d: reserve: %w", id, err)
	}
	if err := m.make(halt, id, fill); err != nil {
		return 0, err
	}
	return id, nil
}

// make performs one spare's making, with the reservation already held. Its
// steps are ordered so the spare appears under its final name only once it
// is whole and durable: create under the temporary name, allocate the whole
// cap, sync, close, rename into place, sync the directory. A failure at any
// of them is cleaned up by fail, which names the failing step in the error
// it returns. The file is closed before fail runs, whatever failed, so no
// descriptor of this attempt outlives the making; a close error joins the
// step's own error rather than replacing it.
func (m *Maker) make(halt context.Context, id core.SegmentID, fill bool) error {
	spare := format.SpareName(id)
	name := format.SegmentName(id)

	// The step that failed, for the error fail names: whichever call first
	// broke the sequence keeps its label, a close that fails after it cannot
	// claim it.
	step := "create"
	var err error

	// Make writes no zeros unless fill asks, and makes a spare of the
	// allocated grade where the platform's Allocate leaves its extents
	// unwritten (RFC 28 §2.2): the pool's conditioning writes them later, off
	// the write path, or never. Such a spare is whole — its size and
	// allocation durable by the file sync before the rename, its name by the
	// directory sync — and every byte of it reads as zeros, so the zero-slot
	// rule holds as on a filled one, and a crash while it is conditioned
	// leaves it so. A filled spare's zeros are made durable by the same sync.
	zeros := int64(0)
	if fill {
		zeros = m.set.cap
	}
	if f, cerr := m.fs.Create(spare); cerr == nil {
		if aerr := f.Allocate(0, m.set.cap); aerr != nil {
			step, err = "allocate", aerr
		} else if werr := fillZeros(halt, f, zeros); werr != nil {
			step, err = "fill", werr
		} else if serr := f.Sync(); serr != nil {
			step, err = "sync", serr
		}
		// decision: the sync runs before the close, so no descriptor that
		// wrote into the file is ever closed over unsynced writes.
		if clerr := f.Close(); clerr != nil {
			if err == nil {
				step = "close"
			}
			err = errors.Join(err, clerr)
		}
	} else {
		step, err = "create", cerr
	}

	if err != nil {
		return m.fail(id, step, err)
	}
	if rerr := m.fs.Rename(spare, name); rerr != nil {
		return m.fail(id, "rename", rerr)
	}
	if derr := m.fs.SyncDir(); derr != nil {
		return m.fail(id, "sync_dir", fmt.Errorf("%w: %w", ErrDirSyncRefused, derr))
	}
	return nil
}

// fillPiece is how many bytes of a conditioned make's zeros are written
// between two syncs of the spare, and so the most a halt arriving during the
// fill waits to reach the device: a sync cannot be cut short, and one over a
// whole cap of dirty zeros runs for as long as the device takes to write it.
//
// decision: the bound holds where Allocate reserves the cap without writing
// it, as fallocate does. On a Linux filesystem without fallocate, Allocate
// writes the cap's zeros itself, so the first piece's sync flushes a whole
// cap and a halt landing in it waits for all of it, as before pieces; the
// fill then also rewrites zeros Allocate wrote. RFC 28 Appendix A lists no
// such filesystem. Skip the fill where Allocate wrote the zeros once a
// journal is seen serving from one.
const fillPiece = 16 << 20

// fillZeros writes zeros over the first size bytes of f, syncing after every
// fillPiece bytes but the last, which the make's own sync covers. It checks
// halt before each chunk's write and after each piece, and returns halt's
// error once it is done, the spare then filled only in part.
//
// ponytail: a sync per piece costs size/fillPiece data syncs per conditioned
// spare where one would do. Sync less often, or start the writeback of each
// piece without waiting for it, once a profile shows the initial stock's
// making bound by those syncs.
func fillZeros(halt context.Context, f storage.File, size int64) error {
	for off := int64(0); off < size; {
		n := min(size-off, fillPiece)
		if err := writeZerosAt(halt, f, off, n); err != nil {
			return err
		}
		off += n
		if err := halt.Err(); err != nil {
			return err
		}
		if off < size {
			if err := f.Sync(); err != nil {
				return err
			}
		}
	}
	return nil
}

// fail cleans up after a failed step of one spare's making and returns the
// step's error, named with the step that failed. A spare whose making fails
// is never taken, so whatever the attempt left is unlinked and only after
// the unlink has happened is the reservation returned. A leftover that
// cannot be unlinked stays in the set, End-ed and accounted at its cap,
// until a retirement unlinks it — under both of the id's format names, for
// the ledger keeps no name.
func (m *Maker) fail(id core.SegmentID, step string, stepErr error) error {
	spare := format.SpareName(id)
	name := format.SegmentName(id)

	// The names this attempt may have put a file under: the spare's own,
	// always, and the segment's only from the rename on — a failure before
	// it, or at it, may still find the file under the old name alone, while
	// a `.seg` that exists by then is one this make either renamed into
	// place or replaced, both of which it may unlink. A rename that failed
	// may have left the file under either name; only storage knows which.
	//
	// decision: an id collision is trusted to the seed (R16): Make neither
	// checks nor protects a name above the id it was seeded with. Every id
	// the seed hands over names a file nothing of this Maker's owns, but a
	// seed that skips one breaks R16 on its own — the first spare a restart
	// makes would meet a leftover under its name whatever Make did about
	// it. A bad seed replaces or unlinks a live segment here. Withdraw if
	// anything but a directory scan of every name the directory holds ever
	// seeds a Maker.
	names := []string{spare}
	if step == "rename" || step == "sync_dir" {
		names = append(names, name)
	}

	// decision: no SyncDir after the cleanup, whichever way the cleanup ends.
	// No record depends on the unlink's durability; a crash before it leaves
	// a `.spare.tmp`, which open unlinks, or a `.seg` that is whole (a `.seg`
	// exists only after a successful file sync), which open may re-adopt.
	// Adding one here would pay a second directory sync on the failure path
	// of every step, and hold Make's return on the durability of a removal
	// the ledger has already returned.
	var remErr error
	for _, remove := range names {
		if err := m.fs.Remove(remove); err != nil && !errors.Is(err, fs.ErrNotExist) {
			remErr = errors.Join(remErr, err)
		}
	}

	if remErr == nil {
		// Only after the removals have returned is the reservation given
		// back: the footprint never runs below the storage in use.
		_, err := m.set.DropSpare(id)
		return fmt.Errorf("segment: making %d: %s: %w", id, step, errors.Join(stepErr, remErr, err))
	}

	// A leftover that could not be unlinked stays in the set, in the segment
	// half (Take moves the spare there, holding the cap) marked Ended, until
	// a retirement unlinks it. The ledger keeps no name, so its unlink of
	// this leftover must try both format.SpareName(id) and format.SegmentName(id),
	// treating fs.ErrNotExist as gone, whichever of the two the file sits
	// under.
	if err := m.set.Take(id); err != nil {
		remErr = errors.Join(remErr, err)
	}
	if err := m.set.End(id); err != nil {
		remErr = errors.Join(remErr, err)
	}
	// The Warn names the names the cleanup actually tried: a name the
	// operator is sent to look under must be one a file can be under.
	m.log.Warn("segment: a failed make left a spare the unlink could not remove",
		"id", uint64(id), "names", names, "err", remErr)

	return fmt.Errorf("segment: making %d: %s: %w", id, step, errors.Join(stepErr, remErr))
}
