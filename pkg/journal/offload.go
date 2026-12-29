package journal

import (
	"context"
	"fmt"
	"io"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/datapath"
)

// Offer is a frozen view of one file's dirty content, taken when an offload
// call starts. A write or a removal while the call's callback runs changes what
// ReadAt returns, never what the offer returns: the offered records stay in
// their segments, unmoved, until the callback returns. They are synced before
// the callback is called.
type Offer struct {
	ID         FileID
	Dirty      []OfferedExtent // the extents offered, each with its version and stamp
	Neighbours []Held          // offloaded held extents contiguous with Dirty, offered on request (widen)
	Superseded []OfferedExtent // superseded versions the journal still retains for offload
	Oldest     Version         // the oldest content version among the offered records, neighbours included
	Newest     Version         // the newest

	// Offered reads the offered bytes at file offsets, for as long as the
	// callback runs. A read outside the offered extents fails with
	// ErrNotOffered, and one after the callback returns with ErrOfferEnded,
	// rather than returning other bytes. It returns no byte it has not
	// verified: before it returns any byte of a record it verifies the
	// record's whole payload, and a record that does not verify fails the
	// read with ErrCorrupt.
	Offered io.ReaderAt
}

// OfferedExtent is one extent of an offer, with the content version of its
// bytes and the stamp of that version: the cut its existence commit read,
// which the offload commit copies into the ref as born. One offer can hold
// several versions of one file side by side, and born is decided per extent,
// so the offer's Oldest and Newest alone cannot say which bytes are which.
//
// Stamped is false only for a version whose stamp was lost, refused or
// failed to append; it is offered all the same, and the offload commit
// gives it the zero cut until snapshots create cuts to rebuild it from (the
// decision at the engine's fileCommits). A neighbour carries no
// stamp: its born is the one on the ref it comes from.
type OfferedExtent struct {
	Extent  Extent
	Version Version
	Cut     SnapshotCut // the cut its existence commit read; valid only when Stamped
	Stamped bool        // false: the stamp was lost; see the comment above for its born
}

// Capture names one file to offload and Through, the version the caller's own
// existence commit for it covered. Nothing above Through is offered.
type Capture struct {
	ID      FileID
	Through Version
}

// Offload offers the dirty content of file id at or below through, and marks
// exactly the extents reported offloaded. It is OffloadMany over one Capture.
// A file gated by an unread content record above through answers ErrUnreadable
// and its callback is never called, as Sync naming it does: no offload of the
// file is made until the record reads (RFC 28 section 3.3).
func (h *Handle) Offload(ctx context.Context, id FileID, through Version, limit, widen int64, fn func(ctx context.Context, o Offer, report func(offloaded []Extent) error) error) error {
	return h.OffloadMany(ctx, []Capture{{ID: id, Through: through}}, limit, widen, func(ctx context.Context, offers []Offer, report func(id FileID, offloaded []Extent) error) error {
		if len(offers) == 0 {
			// The one captured file was gated whole: nothing was offered,
			// so fn has no offer to run over.
			return fmt.Errorf("%w: file %x holds an unread record", ErrUnreadable, id.Bytes())
		}
		o := offers[0]
		return fn(ctx, o, func(offloaded []Extent) error {
			return report(o.ID, offloaded)
		})
	})
}

// OffloadMany offers the dirty content of the captured files in one callback,
// so the caller can pack several files into one block, and marks exactly the
// extents reported offloaded. Offloading is how dirty content becomes
// evictable; the journal itself uploads nothing.
//
// Each file is offered only up to its Capture's Through, the version the
// caller's existence commit covered: an extent above it stays dirty for a
// later call, since a version whose existence has not committed has no stamp
// and so no correct born. Where a version above Through overwrote one at or
// below it, the older one is still offered, retained, as the file's live
// content. A version at or below Through whose stamp was lost is offered with
// Stamped false, never skipped: skipping it would keep it from ever being
// released, and the headroom whose exhaustion refused the stamp would never
// come back. A file an unread content record above its Through gates carries
// no offer: its offload stops alone (RFC 28 section 3.3) while the call
// offers and syncs the rest, so a caller must handle a capture its offers do
// not name — as Offload answers the same gate with ErrUnreadable.
//
// What is offered: extents whose offloaded bit is unset, in offset order,
// until the next would pass limit, the bound on the dirty bytes offered across
// all the files; an extent larger than what remains is offered as a prefix
// ending at the limit. Files are offered in the order of files, each filled
// before the next, and a superseded version spends the limit as a dirty
// extent does, so once it is spent no later file is offered an extent. With
// widen above zero, each offer also carries the
// offloaded held extents contiguous with an offered one, up to widen bytes on
// each side, frozen like the dirty bytes. An offer stops adding extents once
// the segments it pins would pass a fixed per-call bound, or the segments all
// running offers pin together would pass a journal-wide bound; the bounds
// apply to the whole call, and the call's first extent always fits. An offer
// takes no extent from a segment a running repack pass has selected.
//
// report marks the extents it names as offloaded at once, so they become
// evictable without waiting for the rest of the call. It may be called any
// number of times while fn runs, and costs O(k log n) for k reported extents
// of a file holding n, never scanning the file's other extents. It intersects
// what it is given with what was offered and nothing more: an extent not
// offered is rejected with ErrNotOffered; a neighbour, or an extent superseded
// or removed meanwhile, marks nothing. It appends one offloaded record per
// mark it will make — marks that touch stay separate, marks of one list
// that overlap merge into one — and returns that append's error, marking
// nothing on failure; below half the reserved headroom, and on a read-only
// journal, it appends none and marks in memory alone. After fn returns,
// report fails with ErrOfferEnded.
//
// Once fn has been called, the call returns fn's error, possibly wrapped, or
// nil: every append happened inside report.
//
// fn receives a context derived from ctx, so the work fn does under it, such
// as an upload, ends with the call's deadline. report ignores ctx: what it
// records has already committed, and refusing it would cost a second upload.
//
// Partial success is honoured: every extent reported before fn returns stays
// marked, whatever fn returns, and the error fn returns covers only what was
// not reported. No lock is held while fn runs.
func (h *Handle) OffloadMany(ctx context.Context, files []Capture, limit, widen int64, fn func(ctx context.Context, offers []Offer, report func(id FileID, offloaded []Extent) error) error) error {
	caps := make([]datapath.Capture, len(files))
	for i, f := range files {
		caps[i] = datapath.Capture{ID: f.ID, Through: f.Through}
	}
	return h.j.core.OffloadMany(ctx, h.s, caps, limit, widen, func(ctx context.Context, offers []datapath.Offer, report func(id core.FileID, offloaded []core.Extent) error) error {
		pubs := make([]Offer, len(offers))
		for i, o := range offers {
			pubs[i] = offerFrom(o)
		}
		return fn(ctx, pubs, report)
	})
}

// offerFrom is the core's offer as the public shape carries it: the value
// fields are one type through the aliases this package re-exports, so only
// the extents carry over element by element.
func offerFrom(o datapath.Offer) Offer {
	pub := Offer{
		ID: o.ID, Neighbours: o.Neighbours,
		Oldest: o.Oldest, Newest: o.Newest, Offered: o.Offered,
	}
	for _, d := range o.Dirty {
		pub.Dirty = append(pub.Dirty, OfferedExtent{Extent: d.Extent, Version: d.Version, Cut: d.Cut, Stamped: d.Stamped})
	}
	for _, s := range o.Superseded {
		pub.Superseded = append(pub.Superseded, OfferedExtent{Extent: s.Extent, Version: s.Version, Cut: s.Cut, Stamped: s.Stamped})
	}
	return pub
}

// MarkOffloaded sets the offloaded bit of the held extents of file id that
// extents names, for content whose versions lie between oldest and newest,
// the versions recorded on the ref that covers it. It never clears a bit. It
// appends a record so the bits can survive a restart, except below half the
// reserved headroom, where it sets the bits and appends none, so a crash
// loses them. It returns before the record is durable: durability arrives
// with the file's later Sync, whose marks are the proof a reopen needs to
// see the record, and an unproven one is a torn tail the open treats as never
// written. It may be called on any file at any time.
//
// decision: a read-only journal refuses MarkOffloaded with ErrJournalReadOnly,
// as RFC 1 §5.4 refuses every call that would append a record, though its
// below-half rule, like report's on a read-only journal, could set the bits
// in memory instead. Overturned if the engine's reseed is seen to need the
// bits set on a read-only journal, which would take the report's in-memory
// path.
func (h *Handle) MarkOffloaded(ctx context.Context, id FileID, extents []Extent, oldest, newest Version) error {
	if err := h.readOnly(); err != nil {
		return err
	}
	return h.j.core.MarkOffloaded(ctx, h.s, id, extents, oldest, newest)
}

// Unmark clears the offloaded bit of the held extents of file id that extents
// names, appends a record for each extent it cleared, and waits until those
// records are durable before returning. A nil return therefore survives a
// crash; an error leaves the bits clear in memory and the caller must retry,
// which re-clears the extents the failed call cleared and writes fresh
// records for them. It may be called on any file at any time.
func (h *Handle) Unmark(ctx context.Context, id FileID, extents []Extent) error {
	if err := h.readOnly(); err != nil {
		return err
	}
	return h.j.core.Unmark(ctx, h.s, id, extents)
}

// DropSuperseded drops the held extents of file id that extents names whose
// content version is at or below through, so a write made after the caller
// chose them is kept, each as a loss of reason acknowledged whose record
// carries the synced flag (RFC 1 section 3.3). The engine calls it after an
// operator acknowledges a range nothing names, for the held extents metadata
// cannot show current (RFC 28 section 3.3).
//
// Where extents names only part of a record, the part kept is first copied,
// as a repack of the record's segment, and the copy made durable; only then
// is the loss record of the dropped part written, by the copy that retires
// the segment, before the unlink. The drop works one source segment at a
// time, so each segment gives back the repack reserve its copies spent.
//
// It returns in pending what it has not dropped: the extents of a call an
// error interrupted — those whose loss is registered and not yet written
// among them — and those in a segment an unread record pins, which is not
// repacked. Each file with a pending extent is made unread — every read of
// it fails — until a later call drops those extents, whether or not the
// pinning record has read meanwhile. A repeat of a drop already done changes
// nothing.
//
// The unread state is the file's, set and cleared by each call over the
// extents that call names, and it lives in this process alone. So the caller
// passes a file's whole pending set in one call — a call over part of it
// clears the state while the rest is still pending — and, after any restart,
// repeats that call before the file serves.
func (h *Handle) DropSuperseded(ctx context.Context, id FileID, extents []Extent, through Version) (pending []Extent, err error) {
	if err := h.readOnly(); err != nil {
		return extents, err
	}
	return h.j.core.DropSuperseded(ctx, h.s, id, extents, through)
}

// Release stops holding extents of file id. It is how content is evicted, and
// it is all or nothing: if any named extent's offloaded bit is unset, it fails
// with a NotOffloadedError listing them, and releases nothing. The caller
// releases only content whose offload commit has itself committed; the journal
// cannot check that ordering.
//
// Release frees no storage: the released bytes become unreclaimed, still
// allocated in their segment, until repack or the segment's retirement returns
// the space. It appends one release record per extent, drawn on the reserved
// headroom, and leaves no removal marker. It is refused by a NoSpaceError
// naming LimitHeadroom when the headroom is exhausted, or LimitIndex when
// splitting a held extent would pass the index's cap on what removals add. It
// takes the file append domain.
func (h *Handle) Release(ctx context.Context, id FileID, extents []Extent) error {
	return h.j.core.Release(ctx, h.s, id, extents)
}

// readOnly is the core's read-only refusal (see Core.ReadOnlyRefusal for
// when it goes), or nil. Offload and OffloadMany do not ask it: offload goes
// on uploading on a read-only journal, its report setting bits in memory
// only. A zero Handle, which a test builds over a zero Journal, answers nil.
func (h *Handle) readOnly() error {
	if h.j == nil || h.j.core == nil {
		return nil
	}
	return h.j.core.ReadOnlyRefusal()
}
