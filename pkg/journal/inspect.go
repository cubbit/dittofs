package journal

import (
	"context"
	"iter"

	"github.com/cubbit/dittofs/pkg/journal/internal/datapath"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
)

// Inspect returns a way to read out the journal's placement index, per file
// and in bulk, read its per-segment accounting, and verify the index against
// the segments. None of it mutates the journal or stops it.
func (j *Journal) Inspect() Inspector {
	return Inspector{c: j.core}
}

// Inspector reads out a journal's index and segments. Its methods are safe for
// concurrent use with every other operation on the journal. After the journal
// closes, File and Verify fail with ErrClosed, and All and Segments return
// nothing.
//
// decision: All and Segments have no error to return, so after Close they
// return nothing rather than a view of state the journal has released.
type Inspector struct{ c *datapath.Core }

// File returns the index entries of file id, in offset order.
func (in Inspector) File(id FileID) ([]IndexEntry, error) {
	if in.c.Closed() {
		return nil, ErrClosed
	}
	return entriesFrom(in.c.Index().FileEntries(id)), nil
}

// All yields the index entries of every file in the index, one file at a time.
func (in Inspector) All() iter.Seq2[FileID, []IndexEntry] {
	return func(yield func(FileID, []IndexEntry) bool) {
		if in.c.Closed() {
			return
		}
		for id, es := range in.c.Index().InspectAll() {
			if !yield(id, entriesFrom(es)) {
				return
			}
		}
	}
}

// entriesFrom maps the index's read-out of one file to the public shape. The
// copy is fresh, so the caller may keep and change it; a file holding no entry
// answers no slice rather than an empty one.
//
// decision: each entry reports its file's owner tag, so on a rivalled file —
// one the rebuild answered under two tags, whose every call is refused until
// one tag is forgotten — every entry names the owner, including the ones the
// rival's records back, because the index keeps one tag per file and no tag
// per piece. Overturned by the index keeping a tag per piece, or by recovery
// parking a rival's records out of the read-out until one tag is forgotten.
func entriesFrom(es []index.Entry) []IndexEntry {
	if len(es) == 0 {
		return nil
	}
	out := make([]IndexEntry, len(es))
	for i, e := range es {
		out[i] = IndexEntry{
			Kind:      EntryKind(e.Kind),
			Extent:    e.Extent,
			Version:   e.Version,
			Tag:       e.Tag,
			Location:  RecordRef{Segment: e.Record.Segment, Offset: int64(e.Record.Offset)},
			Offloaded: e.Offloaded,
			By:        e.By,
			Removal:   e.Removal,
			Clone:     e.Clone,
		}
	}
	return out
}

// dirtySeed derives the open's seed of a rebuilt index: one delta per file
// that holds or retains an extent, carrying the file's whole held, dirty and
// retained byte figures — the counters an open starts its journal-wide axes
// and per-share figures from, which rise from these deltas alone until writes
// land — and the became-dirty transition when the file holds or retains an
// extent whose offloaded bit is unset, the whole content of the list an open
// starts its dirty list from, so a file nothing seeded answers unlisted until
// a write of its own lands. Every delta carries the file's owner tag and the
// zero write time content a rebuild restores carries, which Stats counts at
// the journal's open time; a file a removal marker left holding nothing seeds
// nothing, for it accounts no bytes either. The axes follow the account
// path's own meanings: held every held extent's length, dirty the held bytes
// whose offloaded bit is unset, retained every retained extent's length —
// while the dirty-file list's membership counts a retained extent with the
// bit unset as dirty, exactly as the index's own deltas do. It reads the
// index and mutates nothing.
func dirtySeed(ix *index.Index) []index.HeldDelta {
	var out []index.HeldDelta
	for id, es := range ix.InspectAll() {
		var d index.HeldDelta
		for _, e := range es {
			switch e.Kind {
			case index.EntryHeld:
				d.Tag = e.Tag
				d.HeldBytes += e.Extent.Len
				if !e.Offloaded {
					d.DirtyBytes += e.Extent.Len
				}
			case index.EntryRetained:
				d.Tag = e.Tag
				d.RetainedBytes += e.Extent.Len
			}
		}
		if d == (index.HeldDelta{}) {
			continue // a file holding only markers accounts nothing and lists nothing
		}
		d.File = id
		for _, e := range es {
			if (e.Kind == index.EntryHeld || e.Kind == index.EntryRetained) && !e.Offloaded {
				d.Dirty = index.BecameDirty
				break
			}
		}
		out = append(out, d)
	}
	return out
}

// Segments returns the accounting of every segment the journal owns, in
// segment order, and after them the damaged segments already retired, each
// kept until the journal closes. Stats gives the totals; this is the
// breakdown behind them.
//
// decision: the per-segment unreclaimed figure is kept off the rows. RFC 1
// §4.4 does not list it, so the engine reads a share's figure through Stats.
// Overturned when §4.4 names it, and then SegmentInfo exports it.
func (in Inspector) Segments() []SegmentInfo {
	if in.c.Closed() {
		return nil
	}
	rows := in.c.Segments()
	out := make([]SegmentInfo, len(rows))
	for i, r := range rows {
		out[i] = SegmentInfo{
			ID: r.ID, Stream: r.Stream, Sealed: r.Sealed, Failed: r.Failed,
			Allocated: r.Allocated, HeldBytes: r.Held, RetainedBytes: r.Retained,
			Damaged: r.Damaged, Retired: r.Retired, Suspect: r.Suspect, UnreadRanges: r.Unread,
			UnreadFiles:   r.UnreadFiles,
			SyncedThrough: in.c.Durability().SyncedThrough(r.Stream, r.ID),
		}
	}
	return out
}

// Verify checks the index against the segments and reports what does not
// agree. It reports and never repairs: repair is a separate, explicit action.
//
// Verify checks each file against a stable view of that file, so a write in
// flight during the pass is never reported as a disagreement. It reads every
// segment, so it takes a context, honoured as the package doc states.
//
// One half may be withheld: a pass that races a reclamation, or whose
// comparison could not read some aside record whole, draws no Unindexed
// rows and says so with UnindexedWithheld, for an answer drawn over such a
// pass would name placements the journal rightly lacks.
func (in Inspector) Verify(ctx context.Context) (VerifyReport, error) {
	r, err := in.c.Verify(ctx)
	if err != nil {
		return VerifyReport{}, err
	}
	out := VerifyReport{
		FootprintMismatch: r.FootprintMismatch,
		BadFooters:        r.BadFooters,
		UnindexedWithheld: r.UnindexedWithheld,
		Unindexed:         make([]UnindexedRecord, 0, len(r.Unindexed)),
	}
	for _, u := range r.Unindexed {
		out.Unindexed = append(out.Unindexed, UnindexedRecord{
			File:    u.File,
			Extent:  u.Extent,
			Version: u.Version,
			Record:  RecordRef{Segment: u.Record.Segment, Offset: int64(u.Record.Offset)},
		})
	}
	if len(r.Unsupported) > 0 {
		out.Unsupported = make(map[FileID][]IndexEntry, len(r.Unsupported))
	}
	for id, es := range r.Unsupported {
		out.Unsupported[id] = entriesFrom(es)
	}
	return out, nil
}

// EntryKind is what an index entry records about its extent.
type EntryKind uint8

// The entry kinds.
const (
	// EntryHeld is an extent the journal holds: a read serves it.
	EntryHeld EntryKind = iota + 1

	// EntryRetained is superseded content kept until its superseding write is
	// synced, or until its successor's existence commits, or while a snapshot
	// hold keeps it. A read does not serve it.
	EntryRetained

	// EntryMarker is a removal not yet settled: a truncate, deallocate or
	// delete the caller has not settled.
	EntryMarker
)

// IndexEntry is one entry of a file's placement index.
type IndexEntry struct {
	Kind    EntryKind
	Extent  Extent
	Version Version

	// Tag is the tag of the share owning the file: the index keeps one owner
	// tag per file, so every entry of a file reports the same tag, and a
	// rivalled file — one rebuilt under two tags, whose every call is refused
	// until one tag is forgotten — reports its owner's on every entry.
	Tag ShareTag

	// Location is the record holding the entry's bytes; zero for a marker.
	//
	// decision: an entry is one contiguous piece of one record, so its
	// location is that record's, the same RecordRef Verify reports.
	Location RecordRef

	// Offloaded is the entry's offloaded bit. It is never an answer about
	// whether the content is offloaded: the journal is not authoritative for
	// that.
	Offloaded bool

	// By is retained: the version of the record that superseded the entry's;
	// zero for every other kind.
	By Version

	// Removal is a marker: the removal that left it; zero for every other
	// kind.
	Removal ChangeKind

	// Clone is a clone target's marker: the copy of the spec the entry keeps,
	// which the caller may change; nil for every other kind.
	Clone *CloneSpec
}

// RecordRef locates a record: the segment holding it and its offset there.
type RecordRef struct {
	Segment SegmentID
	Offset  int64
}

// SegmentInfo is one segment's accounting.
type SegmentInfo struct {
	ID     SegmentID
	Stream uint32
	Sealed bool

	// Failed reports that a sync or an append into the segment failed, so it
	// takes no further append.
	Failed bool

	// Allocated is the storage the segment is accounted at, in bytes.
	Allocated int64

	// HeldBytes is the bytes of held extents in the segment, and
	// RetainedBytes the bytes of retained ones; neither includes the other.
	HeldBytes     int64
	RetainedBytes int64

	// Damaged reports that the segment holds records that do not verify.
	Damaged bool

	// Retired reports a damaged segment that was retired. Its row stays until
	// the journal closes, so the damage stays counted; it reports nothing
	// else.
	Retired bool

	// Suspect reports that a read of the segment failed and has not read
	// since, and UnreadRanges are the ranges that failed, each an offset and
	// a length, in offset order; the length is 0 when the failed read learned
	// none, and the range then names the record at its offset. Both clear
	// when a read of the range returns bytes that verify.
	Suspect      bool
	UnreadRanges []SegmentRange

	// UnreadFiles is the file each of UnreadRanges belongs to, index for
	// index: the zero FileID where the journal knows none, as for a record
	// naming no file of its own (a forget names a share) or a range the open
	// found with no header or catalog entry naming its record.
	UnreadFiles []FileID

	// SyncedThrough is the offset the segment's stream has synced it through
	// while the stream still owes a sync to one of its records: a record that
	// starts below it is durable, and one at or above it is failed if the
	// journal turns read-only. It is -1 when the stream owes none of the
	// segment's records a sync — which a sealed segment may still owe, until
	// its ledger entries complete — so no failure can take one of them.
	//
	// decision: the per-segment synced point is exposed although Stats'
	// SyncMarks already names one per stream, because SyncMarks follows the
	// marks Sync returns and a timer's sync raises nothing there, while a
	// read-only journal fails exactly the records past their segment's synced
	// point on every stream (RFC 1 section 5.4), after the call that met the
	// failure returned. A caller checking that every such record was reported
	// lost must compute the same set, and this is the figure the read-only
	// pass reads. Overturned if turning read-only ever fails every stream's
	// records before that call returns, which would make the field redundant.
	SyncedThrough int64
}

// VerifyReport is what Verify found.
type VerifyReport struct {
	// Unsupported holds, per file, the index entries no record on the
	// segments supports.
	Unsupported map[FileID][]IndexEntry

	// Unindexed are the records that need an index entry, held, retained or a
	// removal marker, but have none. A record nothing needs any more, such as
	// one superseded and past its retention or one released, is not one.
	Unindexed []UnindexedRecord

	// BadFooters are the segments whose footer did not verify.
	BadFooters []SegmentID

	// UnindexedWithheld says the Unindexed half was not drawn, and an
	// empty Unindexed list is not this pass's clean bill: a pass that met
	// reclamation, or one whose comparison could not read an aside
	// record whole, holds the comparison back, for the answer it would
	// draw names placements the journal rightly lacks. The other halves
	// stand; retry for the withheld one.
	UnindexedWithheld bool

	// FootprintMismatch is the accounted footprint minus the sum of the
	// segments' sizes, in bytes; zero when the two agree.
	FootprintMismatch int64
}

// UnindexedRecord is a record that needs an index entry but has none.
type UnindexedRecord struct {
	File    FileID
	Extent  Extent
	Version Version
	Record  RecordRef
}

// LiveRecords reports how many header-only record registrations the journal
// holds live. The count is the liveness itself, not an index figure: the
// conformance rows read it to prove a settle's relay or a release spent a
// registration, where the index's own counters — which drop the marker in the
// same call — cannot tell the registration's end from the marker's.
//
// decision: exported for those conformance rows; the count carries no
// production meaning yet. Withdrawn, or widened into a per-file read-out,
// when an inspection read-out of the registrations themselves lands.
func (in Inspector) LiveRecords() int { return in.c.LiveRecords() }
