package journal

import (
	"context"
	"iter"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/datapath"
)

// Handle is one share's view of the journal. Every call through it that names
// a file is refused with an OtherShareError, and serves, appends, changes and
// offers nothing of that file, when the file belongs to another share's tag;
// a call that appends a record of a file with no tag claims the file for the
// handle's tag. After Close, every call fails with ErrClosed.
//
// The lock domains named below are taken in this order and no other: file
// append, capacity, file index, segment append, storage guard. A handle's
// methods are safe for concurrent use.
type Handle struct {
	j *Journal
	s *datapath.Share

	// closing is set by the first Close, before it drains the calls in flight,
	// so a Reserve that already left the share cannot add a reservation the
	// close would never release. It is read by Reserve after it records one.
	closing atomic.Bool

	// closer is who claimed the close first: 0 nobody, 1 the handle's own Close,
	// 2 the journal's. The claim is made before the share is drained, so a
	// Close racing the journal's reads the winner whatever the drain's timing.
	// reported is set by the first Close of a handle the journal closed, which
	// answers nil as a first Close does; the later ones answer ErrClosed.
	closer   atomic.Int32
	reported atomic.Bool

	// resMu guards res, the handle's open reservations, so Close returns what
	// each still holds. It is taken with no lock domain held and never held
	// across one.
	//
	// decision: resMu is a leaf: only the reservations map's work and the
	// closing flag's read run under it, and each reservation's release
	// happens after it is let go.
	resMu sync.Mutex
	res   map[*Reservation]struct{}
}

// What a Change reports; see ChangeKind.
const (
	// ChangeWrite is a held extent, written or filled.
	ChangeWrite = core.ChangeWrite
	// ChangeTruncate is the marker of a Truncate.
	ChangeTruncate = core.ChangeTruncate
	// ChangeDeallocate is the marker of a Deallocate.
	ChangeDeallocate = core.ChangeDeallocate
	// ChangeDelete is the marker of a Delete.
	ChangeDelete = core.ChangeDelete
	// ChangeCloneTarget is the marker of a CloneTarget; Change.Clone is its
	// spec.
	ChangeCloneTarget = core.ChangeCloneTarget
	// ChangeLoss is a synced write the journal lost: the range reads as lost
	// rather than as the file was before the write.
	ChangeLoss = core.ChangeLoss
)

// WithSuspended returns ctx carrying m, the times a Truncate, Deallocate,
// Delete or CloneTarget called through it leaves alone, as the open the call
// came through suspended them. The call records m on its removal or clone
// record, so Since yields it and a restart applies it. A call whose ctx
// carries none records zero.
func WithSuspended(ctx context.Context, m TimeMask) context.Context {
	return core.WithSuspended(ctx, m)
}

// Suspended is the times ctx carries for a journal call to leave alone
// (WithSuspended), none when it carries none.
func Suspended(ctx context.Context) TimeMask {
	return core.Suspended(ctx)
}

// Close ends the handle. New calls through it fail with ErrClosed, and Close
// returns once every call already in flight on it has returned. The handle's
// extents stay held, and the reservations still open through it are released,
// so none of their bytes, entries, versions or spares outlives the handle. A
// second or concurrent Close, such as another owner's of a handle Share
// returned twice, also waits for those calls and then returns ErrClosed.
func (h *Handle) Close() error {
	// The closing flag is set before the share is drained, so a Reserve that
	// left the share already cannot add a reservation after the release below
	// walks them: it records its own, sees the flag and releases it.
	h.closing.Store(true)
	won := h.closer.CompareAndSwap(0, 1)
	err := h.s.Close()
	if !won {
		// Another close claimed the handle: the journal's answers this first
		// Close nil once, after the drain this call just waited for.
		if h.closer.Load() == 2 && h.reported.CompareAndSwap(false, true) {
			return nil
		}
		return ErrClosed
	}
	if err != nil {
		return err
	}
	h.releaseAll()
	h.j.handlesMu.Lock()
	delete(h.j.handles, h.s)
	h.j.handlesMu.Unlock()
	return nil
}

// releaseAll releases every reservation the handle still holds open.
func (h *Handle) releaseAll() {
	h.resMu.Lock()
	open := make([]*Reservation, 0, len(h.res))
	for r := range h.res {
		open = append(open, r)
	}
	clear(h.res)
	h.resMu.Unlock()
	for _, r := range open {
		r.r.Release()
	}
}

// release returns whether it released r, which it registers under the handle
// for Close to find. It answers false for a reservation already released by
// its own Close, by this handle's or by the journal's.
func (h *Handle) release(r *Reservation) bool {
	h.resMu.Lock()
	if _, open := h.res[r]; !open {
		h.resMu.Unlock()
		return false
	}
	delete(h.res, r)
	h.resMu.Unlock()
	r.r.Release()
	return true
}

// track records r as one of the handle's open reservations. It answers false,
// releasing r, when the handle's close has begun: the reservation was taken
// through the share before it closed, and Close's releaseAll has either
// already run or runs before it finds this one.
func (h *Handle) track(r *Reservation) bool {
	h.resMu.Lock()
	defer h.resMu.Unlock()
	if h.closing.Load() {
		return false
	}
	if h.res == nil {
		h.res = make(map[*Reservation]struct{})
	}
	h.res[r] = struct{}{}
	return true
}

// Reserve takes, at once, everything needed by the given number of writes
// carrying n record bytes in total, so an operation that must not fail
// part-way finds every refusal before it changes anything: the bytes against
// the share's limit and the journal's maximum, index entries against the
// extent limit, one version per write below the version limit, and the spare
// segments its bytes roll into. The reservation
// holds them until its Close.
//
// n is record bytes: what the writes append — each record's header, body,
// padding and payload — not the payload bytes alone. A caller that sizes n by
// the payload it copies is short of each write's record overhead, and its last
// write is refused ErrReservationExhausted rather than the ask covering it.
//
// A refusal is a NoSpaceError naming LimitShare, LimitJournal, LimitIndex,
// LimitVersion or LimitSpare, returned at once, without waiting and without
// I/O. Reserve takes the capacity domain. A reservation is kept in memory: a
// restart drops it.
//
// An ask of no bytes or no writes names no operation that could exist, so it
// is refused with ErrInvalidExtent, holding nothing. A handle whose close began
// refuses Reserve with ErrClosed, and one in flight holds that close back; a
// reservation open through the handle when it closes is released, and its later
// calls fail with ErrClosed.
func (h *Handle) Reserve(n int64, writes int) (*Reservation, error) {
	// decision: a zero Handle, built by a test over a zero Journal, refuses
	// Reserve with ErrNotImplemented instead of panicking on the core it does
	// not have. That is Share's guard one method over, and holds for the same
	// reason: no caller holds a zero value past building it, and the engine's
	// tests build one to see a refusal answer a nil reservation. Overturned by
	// any caller that calls Reserve on a zero value for another reason, or by
	// Open making zero values unreachable, when the guard can go.
	if h.j == nil || h.j.core == nil || h.s == nil {
		return nil, ErrNotImplemented
	}
	res := &Reservation{h: h}
	if err := h.j.core.ReserveInto(context.Background(), h.s, n, writes, &res.r); err != nil {
		return nil, err
	}
	if !h.track(res) {
		res.r.Release()
		return nil, ErrClosed
	}
	return res, nil
}

// WriteAt stages p at offset off of file id, with mtime, the modification time
// the write sets in nanoseconds since the Unix epoch, or 0 when it is
// suspended. On success the extent is held and dirty, and every later read
// serves it wherever its version is newer than what was held. It is written
// before WriteAt returns but durable only once a Sync names the file, or
// within SyncBound, whichever comes first.
//
// WriteAt draws a new content version and returns it. It reserves its record
// bytes before accepting them; a refusal is a NoSpaceError naming LimitShare,
// LimitJournal, LimitIndex, LimitVersion or LimitSpare, returned at once with
// no byte written. It does not draw on the headroom, but once less than half
// the headroom remains it is refused with a NoSpaceError naming
// LimitHeadroom, so what remains serves the records that return space. A
// write through a Reservation is exempt. A write whose stream another write is
// opening waits for that opening write to finish before it takes its file's
// append domain; once a refusal is reached, it is still returned at once.
//
// It waits for the opening write of a fresh stream first, then takes the file
// append domain, in which its version is assigned, then capacity, the file
// index and the segment's append domain.
func (h *Handle) WriteAt(ctx context.Context, id FileID, off int64, p []byte, mtime int64) (Version, error) {
	return h.j.core.WriteAt(ctx, h.s, id, off, p, mtime)
}

// Sync returns once every operation on the named files that returned before
// the call is durable, and reports the marks that prove it: per stream, one
// SyncMark covering the newest named record the stream holds outside a
// sealed segment -- the stream's number, the segment, its synced-through
// offset, and that record's end and sequence number -- ordered by stream
// number (RFC 1 §3.1). A stream holding no named record returns no mark.
// A named file with nothing unsynced is marked all the same, from its newest
// record the index names: the clause carries no unsynced qualifier, and a
// call naming such a file issues no sync. A content record whose segment is
// sealed -- or a segment gone from the journal's registry -- returns no mark,
// the seal being the proof and no mark being better than one that would
// replace the stream's recorded proof with nothing; a removal record is
// marked over a sealed segment, since its effect lives in its own bytes
// rather than in a sealed footer, and returns no mark once its segment is
// gone, or once it is sealed and the stream's mark in Stats.SyncMarks is in a
// later one. A failure returns no marks with its error, since a mark
// would prove records the sync lost. The caller
// owns the marks it is handed: it keeps each stream's latest and hands the
// ones a committed metadata transaction recorded to Open.
//
// A failed sync window returns a SyncError naming the files whose writes it
// lost; a later successful sync never stands in for them. Sync holds no
// lock across the sync itself.
//
// A done ctx is refused first with its error, and a file of another share
// with an OtherShareError; either refusal syncs nothing, clears no file's
// report and returns no marks. A Sync cancelled while it waits returns ctx's
// error and leaves the sync running for the other writes it covers, and its
// outcome to the next Sync of the file.
func (h *Handle) Sync(ctx context.Context, ids ...FileID) ([]SyncMark, error) {
	return h.j.core.Sync(ctx, h.s, ids...)
}

// ReadAt fills p from the extents of file id the journal holds, starting at
// off. Every part of (off, len(p)) the journal does not hold is reported in
// missing, exactly, and the matching bytes of p are left as they were or
// zeroed: they are never content, and a missing extent never shows as a short
// read. The journal
// does not say why an extent is missing. held names the content version of
// each extent served, and asOf is the file's change version at the read,
// which a Fill of a missing extent passes back.
//
// ReadAt draws no version and appends nothing. It resolves asOf and the
// extents together under the file index domain held shared, taking no append
// domain for the resolve, and reads from storage with neither held. A record that does not
// verify goes to the corruption rule: it is served from a copy that verifies,
// or dropped and its extents reported missing, whether its payload, its
// header, or the record its header names is what fails. An I/O error is
// returned wrapped. On an error n and held still describe what was copied
// into p.
func (h *Handle) ReadAt(ctx context.Context, id FileID, off int64, p []byte) (n int, missing []Extent, held []Held, asOf Version, err error) {
	return h.j.core.ReadAt(ctx, h.s, id, off, p)
}

// Fill places bytes fetched from the remote tier into the parts of
// (off, len(p)) of file id the journal does not hold, and never overwrites a
// held extent. The filled extents are marked offloaded, since the bytes came
// from the remote tier, so the caller passes only bytes it fetched for exactly
// that extent of that file. v is the content version of the ref the bytes were
// fetched from; Fill draws no version.
//
// Fill is not a write path, and it is a separate method from WriteAt so that
// neither can be taken for the other: a write is newer than what is held and
// owes an offload, a fill is older and is offloaded already.
//
// Fill is refused with ErrStaleFill, writing nothing, when the file changed
// after asOf, the change version ReadAt returned. It reserves its record bytes
// as WriteAt does, refused by a NoSpaceError naming LimitShare, LimitJournal,
// LimitIndex or LimitSpare, and, like WriteAt, by one naming LimitHeadroom
// once less than half the headroom remains. A fill whose stream another write
// is opening waits for that opening write to finish before it checks for gaps
// and reserves, as WriteAt does. Its absence check and its write are one step
// in the file append domain, atomic with respect to WriteAt on the same file.
func (h *Handle) Fill(ctx context.Context, id FileID, off int64, p []byte, asOf Version, v Version) error {
	return h.j.core.Fill(ctx, h.s, id, off, p, asOf, v)
}

// Truncate stops holding every extent of file id at or beyond size, and
// narrows an extent straddling it. It draws a new version, leaves a removal
// marker until the caller settles it, and is durable on return. A removal
// whose durability wait fails returns no version, as a failed write does: a
// read-only journal undoes the unsynced record, so the removal did not happen.
//
// Its record draws on the reserved headroom and is never refused by the
// share's limit or the journal's maximum. It is refused by a NoSpaceError
// naming LimitHeadroom once the headroom is exhausted — the ledger is never
// credited back before repack, so the refusal can reach a removal of held
// content too — or naming LimitVersion. A negative size is refused with
// ErrInvalidExtent before anything is drawn or appended. It takes the file
// append domain.
func (h *Handle) Truncate(ctx context.Context, id FileID, size int64) (Version, error) {
	return h.j.core.Truncate(ctx, h.s, id, size)
}

// Deallocate stops holding extent e of file id, whatever its offloaded bit. It
// draws a new version, leaves a removal marker until the caller settles it,
// and is durable on return; a failed durability wait returns no version. A
// zero-length e is refused with ErrZeroLength and appends nothing; a negative
// offset or length, or an end that overflows, with ErrInvalidExtent, likewise
// before anything is drawn or appended.
//
// It draws on the headroom as Truncate does, and is refused as Truncate is or
// by a NoSpaceError naming LimitIndex when splitting a held extent would pass
// the index's cap on what removals add. It takes the file append domain.
func (h *Handle) Deallocate(ctx context.Context, id FileID, e Extent) (Version, error) {
	return h.j.core.Deallocate(ctx, h.s, id, e)
}

// Delete stops holding every extent of file id. It draws a new version, leaves
// a removal marker until the caller settles it, and is durable on return; a
// failed durability wait returns no version. It draws on the headroom and is
// refused as Truncate is. It takes the file append domain.
func (h *Handle) Delete(ctx context.Context, id FileID) (Version, error) {
	return h.j.core.Delete(ctx, h.s, id)
}

// CloneTarget stops holding (spec.DstOff, spec.Len) of file id as Deallocate
// does, and its record and marker carry spec, so a restart that finds the
// marker resumes the clone rather than leaving the range reading as a hole. A
// zero-length spec is refused with ErrZeroLength and appends nothing, and one
// whose source or destination cannot be named with ErrInvalidExtent: a
// negative destination offset or length, or an end that overflows; a negative
// SrcOff or one whose end overflows Len; or an AsOf carrying an epoch. Nothing
// is drawn or appended for either.
//
// It draws a new version and is durable on return; a failed durability wait
// returns no version. Its record frees nothing, so besides Deallocate's
// refusals it is refused with a NoSpaceError naming LimitHeadroom once less
// than half the headroom remains. It takes the file append domain.
func (h *Handle) CloneTarget(ctx context.Context, id FileID, spec CloneSpec) (Version, error) {
	return h.j.core.CloneTarget(ctx, h.s, id, spec)
}

// Since yields every held extent of file id, every unsettled removal marker
// and every synced loss whose version is strictly above from, in version
// order; of one version, markers come before extents, then extents in offset
// order. It reads a consistent view of the file and blocks writes to it no
// longer than a read does: the view is copied under the file's lock and the
// records are read after it is released. An unsynced loss is not yielded, and
// neither is a Forget or a loss that reports a superseded write.
//
// A write carries the modification time its record holds, read from the
// record and verified as a read verifies it, and the runs over which it
// superseded another write above from. A record that does not verify goes to
// the corruption rule: its extent is yielded when a copy serves it, and when
// the record is dropped a synced one is yielded as a loss in its place. A
// segment retired meanwhile, or a record found moved after it was dropped from
// its old place, sends the read on to the record the index now names for each
// piece of the extent, a bounded number of times, and leaves out a piece the
// index no longer holds; a record that keeps moving ends the
// iteration with an error rather than being skipped. A cancelled ctx ends the
// iteration with its error; an I/O error ends it with that error.
//
// A file holding an unread record, one no read returned the bytes of, is
// answered with one yield carrying ErrUnreadable and nothing else: the
// record's effect cannot be told without its bytes. Each call tests the gate
// again, so a record that reads by then clears it.
func (h *Handle) Since(ctx context.Context, id FileID, from Version) iter.Seq2[Change, error] {
	return h.j.core.Since(ctx, h.s, id, from)
}

// Settle states that metadata has recorded every removal and every synced loss
// of file id at or below v, and drops those markers and the superseded runs
// kept for them, so a write's Over at or below v is dropped too. It never drops
// a held extent, appends nothing and is not persisted: recovery rebuilds the
// markers, and the caller settles again. Settling before the change is
// recorded is the caller's error.
//
// v is also the caller's word that the existence of every version of id up
// to v has committed. The word ends the keep of an existence-committed
// version whose successor's Stamp was lost or refused: a version is kept
// until a stamp or this word reaches its successor (RFC 1 §3.11). The word
// is not persisted either: a reopen re-derives the keep from the stamps on
// disk, so after a restart the caller settles again (RFC 1 §3.10), a quiet
// file included, or the kept version stays retained until it does. A word
// never keeps anything.
func (h *Handle) Settle(id FileID, v Version) { h.j.core.Settle(h.s, id, v) }

// Extents returns the extents of file id the journal holds, in offset order.
// It says what the journal holds, not what exists: a caller answering where
// data or holes lie combines it with metadata, or it reports evicted content
// as a hole. Pieces of one record that differ only in their offloaded bit
// come back as one extent.
func (h *Handle) Extents(id FileID) ([]Extent, error) {
	return h.j.core.Extents(h.s, id)
}

// Files yields the share's files that hold an extent, an unsettled removal
// marker, an unsettled synced loss or a header-only record that is unread or
// waits for the next open to apply it, for which Since answers ErrUnreadable.
func (h *Handle) Files() iter.Seq[FileID] {
	return slices.Values(h.j.core.Files(h.s))
}

// Unsynced returns what of id no completed sync covers yet: From, the lowest
// version of its records a Sync of id would still wait for, every record
// below it being durable, and Owed, that such a Sync would answer something
// else too (a corrupt job, a failure not told yet, an undone or unread
// record). A record a sync covered counts until the journal has lifted the
// bytes it superseded, as Sync waits for that too. It reads memory only and
// never waits on a sync, so it takes no context. A closed handle answers the
// zero Unsynced, which says nothing of the file.
func (h *Handle) Unsynced(id FileID) Unsynced {
	return h.j.core.Unsynced(h.s, id)
}

// DirtyFiles yields the share's files holding a held or retained extent whose
// offloaded bit is unset — retained too: bytes a later write superseded stay
// listed until the durability worker lifts them, which can land after the
// remover that superseded them has returned — each with the write time of its
// oldest dirty byte. It is served from a list the journal maintains, costs
// O(dirty files), and neither walks the placement index nor reads a record.
// The order is unspecified.
//
// The iteration runs over a copy taken when DirtyFiles is called, so a caller
// may write or release while ranging and sees none of it. A file whose write
// time is not known, as after a rebuild, carries the zero time; Stats counts
// that time at the journal's open time.
func (h *Handle) DirtyFiles() iter.Seq2[FileID, time.Time] {
	files := h.j.core.DirtyFiles(h.s)
	return func(yield func(FileID, time.Time) bool) {
		for _, f := range files {
			if !yield(f.File, f.Oldest) {
				return
			}
		}
	}
}
