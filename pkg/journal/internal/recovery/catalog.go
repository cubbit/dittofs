package recovery

import (
	"errors"
	"fmt"
	"io"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
)

// droppedRecord is one catalogue entry the tail's proof will judge: the
// entry the footer named, the header this rebuild read for it — the record's
// decoded header where one verified, zero where none did — the error its
// read failed with, and whether the record it names was synced. The
// catalogue's own read fills it for every record it confines, and the
// tail's classing owns what it carries.
type droppedRecord struct {
	Entry  format.CatalogEntry
	Header format.RecordHeader
	Err    error
	Synced bool
	// fromKinds marks a drop the payload fold appended, so a second rebuild
	// pass replaces the first pass's fold drops with its own rather than
	// duplicating them.
	fromKinds bool
	// recordLen is the original record's payload length when a partial-run
	// drop's header carries only one held run's extent.
	recordLen int64
	// markProven marks a corrupt drop the tail proof found below a mark's
	// Through, re-judged by the second pass's copy subtraction.
	markProven bool
	// fromMarks marks a corrupt drop the marks raise appended, re-judged by
	// the second pass's liveness and copy subtraction.
	fromMarks bool
	// Offloaded is the bit markCorruptOffloaded computes for a write or fill
	// drop once the tail proof has collected every corrupt drop.
	Offloaded bool
}

// headerFromEntry is the header a catalogue entry claims for its record:
// every column the entry carries, the header's own offset the entry says the
// record sits at, and a SyncedThrough of zero — an entry has no
// synced-through column, so a footer read may claim nothing of one. It is the
// header the kinds whose record is not read back at open feed through.
func headerFromEntry(segID core.SegmentID, e format.CatalogEntry) format.RecordHeader {
	return format.RecordHeader{
		Kind:    e.Kind,
		Segment: segID,
		File:    e.File,
		Extent:  e.Extent,
		Seq:     e.Seq,
		Version: e.Version,
		Tag:     e.Tag,
		Suspend: e.Suspend,
		Layout:  e.Layout,
		Offset:  e.RecordOffset,
	}
}

// catalogSegment builds one own segment's scan from the catalogue its
// trailer names: format.ReadFooter verifies the trailer, the seal marker
// just below the footer's entries, the entry count and every entry's checksum
// before any record is fed, and each entry feeds through the same conversion
// the header walk feeds. The content kinds an entry stands for feed from the
// header the entry claims, their bodies never read back — that is the
// point of the catalogue — but each record's header is read at the entry's
// offset and held to it. The header-only kinds whose bodies the index or
// the later phases need — a clone target's 56-byte spec, a loss's flags, a
// hold's, unhold's or stamp's cut — are read at the entry's own offset and
// verified whole, and the header each lands on is checked against the entry
// that named it: the segments win, the entry being only a summary a writer
// derived from the record.
//
// A record that does not verify — a header that decodes nowhere the entry
// names, a body its checksum refuses — confines to itself: it drops into
// the scan's Dropped, carried for the tail's classing, and every neighbour
// the footer names still attaches. An entry its own verified record
// contradicts is the footer's fault, not the record's: the entries cannot
// be trusted to bound the records, so the segment is demoted to the walk,
// which reads what the segments say. The refusals that stay the whole open's
// are the scan's own: a read the bound did not clear, a counter or sequence
// number this journal never issues, a format this binary does not read, and
// the reconcile kinds this journal cannot yet feed.
//
// A trailer that yields no verifying footer answers (zero scan over the
// segment's measured size, false, nil): the caller scans, and the two
// sources must give one answer. Any other error returns as itself, as the
// scan's own do — a read the bound did not clear is the open's refusal, and
// nothing here wraps it in a verdict.
//
// The scan it returns carries what the later phases read: Sealed, for a
// verifying footer implies its marker; SealedByCatalog, the source they must
// know; Size, the segment's own; and End at the marker, where the walk would
// have stopped. SyncedThrough stays zero: an entry carries no synced-through
// column, and every record the footer names sits below the marker that
// seals it — the tail's own classing owns whatever the seal hides.
//
// ponytail: a segment sealed without a footer — sealed at a crash — is
// scanned at every open until it is retired; upgrade to writing the footer
// once recovery shows those scans.
func catalogSegment(rd *reader, identity core.JournalID, info SegmentInfo) (segmentScan, bool, error) {
	// The size goes through the bound the same way the scan's does: an open
	// or a Size no bounded attempt completes is the open's own refusal, and
	// the unreadable range segSize collected answers the open, never a
	// catalogue-size verdict of bytes nobody measured.
	size, err := segSize(rd, info.ID)
	if err != nil {
		return segmentScan{ID: info.ID}, false, err
	}
	footer, ferr := format.ReadFooter(readerAt{rd: rd, name: format.SegmentName(info.ID)}, size, identity, info.ID)
	if ferr != nil {
		if errors.Is(ferr, format.ErrNoFooter) {
			return segmentScan{ID: info.ID, Size: size}, false, nil
		}
		return segmentScan{ID: info.ID, Size: size}, false, ferr
	}
	sc := segmentScan{
		ID:              info.ID,
		Sealed:          true,
		SealedByCatalog: true,
		End:             footer.Offset - format.SealMarkerSize,
		Size:            size,
	}
	for _, e := range footer.Entries {
		// The entry's numbers meet the largest-value rule first, exactly as
		// a decoded header's numbers would: whatever its kind does with
		// them, a counter or a sequence number the journal never issues
		// refuses the open here — never confined, never demoted, whatever
		// the record it names would have shown. This is the one place an
		// entry outranks the record it names: for the kinds whose record
		// is read back — a clone target, the asides — an entry carrying a
		// number this journal never issues refuses the whole open before
		// the record is ever read, as the scan's own rule does.
		if nerr := checkNumbers(headerFromEntry(info.ID, e)); nerr != nil {
			return sc, false, nerr
		}
		// confine answers one record that did not verify: the corruption
		// its own bytes showed — a header that decodes nowhere the entry
		// names, a body its checksum refuses — drops that record and carries it for the tail's
		// classing while the read goes on, and returns true. Anything
		// else is the open's own refusal and returns false.
		//
		// decision: confinement, where the scan over the same bytes
		// refuses the open, is deliberate. The entry names the record's
		// own offset, so its boundaries are known independently of its
		// bytes and a read that does not verify refuses that record
		// alone, never the open. The identical-index rule the two
		// sources are held to covers a segment whose records verify;
		// a segment holding one that does not is the tail's to judge,
		// not two indexes that must agree: the classing reports each
		// drop as corrupt and damages its segment.
		confine := func(h format.RecordHeader, err error) bool {
			if !errors.Is(err, core.ErrCorrupt) {
				return false
			}
			sc.drop(e, h, err)
			return true
		}
		switch {
		case e.Kind == format.KindCloneTarget:
			// A clone target is the one content kind an entry cannot stand
			// for: its 56-byte spec is the record's own body, and the
			// spec's checksum must be verified whole before anything feeds
			// it. The header is read and decoded at the entry's offset and
			// held to the entry's word; a spec that does not verify
			// confines to this record alone, never the open and never the
			// segment.
			h, herr := recordHeaderFor(rd, identity, info.ID, e)
			if herr != nil {
				if errors.Is(herr, errEntryMismatch) {
					return segmentScan{ID: info.ID, Size: size}, false, nil
				}
				if confine(h, herr) {
					continue
				}
				if !errors.Is(herr, core.ErrUnknownFormat) && !isContextErr(herr) {
					// A read no bounded attempt returned, over a record the
					// verified footer names: held as unread and skipped, the
					// scan resuming past it.
					catalogHold(rd, info.ID, e, true)
					continue
				}
				return sc, false, herr
			}
			rec, rerr := contentRecord(rd, identity, h)
			if rerr != nil {
				if errors.Is(rerr, errHeldUnread) {
					// The spec is one no read returned: the record is held
					// as unread — its header and the entry name it — and the
					// clone it names is applied nowhere until it reads.
					continue
				}
				if confine(h, rerr) {
					continue
				}
				return sc, false, rerr
			}
			sc.Records = append(sc.Records, rec)
			sc.keptLast(h)
		case e.Kind <= format.KindUnmark: // the remaining content kinds, 1-6, 8 and 9
			// The record's header is read at the entry's offset and held to
			// the entry's word, though its body is not: an entry is a summary
			// a writer derived from the record, and one naming another file
			// than its record's header would index what the walk over the
			// same bytes does not. The 96-byte header is the cost; the body
			// is the catalogue's saving. A header that does not verify has
			// no word to hold the entry to, so the entry stands in for it.
			//
			// ponytail: every content entry costs one 96-byte header read, the
			// price of holding each entry to its record's own word, so a
			// lying entry demotes rather than serving a wrong file, and it
			// gives back part of the catalogue's speed. Upgrade to checking a
			// sample, or trusting entries whose segment trailer and
			// neighbours all verified, once an open-time profile shows the
			// catalogue path paying for it.
			h, herr := readRecordHeaderAt(rd, identity, info.ID, e.RecordOffset)
			held := false
			switch {
			case herr == nil:
				if merr := entryMatchesHeader(e, h); merr != nil {
					return segmentScan{ID: info.ID, Size: size}, false, nil
				}
			case errors.Is(herr, core.ErrUnknownFormat), isContextErr(herr):
				return sc, false, herr
			case !errors.Is(herr, core.ErrCorrupt):
				// A read no bounded attempt returned, over a record the
				// verified footer names: held as unread. Only a header that
				// read is held to the entry; the record itself is fed on
				// the entry's word below, exactly as a rotted header's is,
				// for the index must hold the record the entry names — a
				// held write's extent reads ErrUnreadable, never the older
				// record it superseded; a held removal's cut waits instead
				// for the record to read or be acknowledged.
				catalogHold(rd, info.ID, e, !unreadContentUnfed(e.Kind))
				held = true
			}
			rec, rerr := contentRecord(rd, identity, headerFromEntry(info.ID, e))
			if rerr != nil {
				return sc, false, rerr
			}
			if held && unreadContentUnfed(e.Kind) {
				sc.UnreadRecords = append(sc.UnreadRecords, rec)
				continue
			}
			sc.Records = append(sc.Records, rec)
			// A content record whose header rotted — or was held as
			// unread — is fed on its entry's word, so the scan names its
			// end by the entry's summary alone and keeps the pair only
			// where a header's own bytes verified — a segment whose last
			// entry's header rotted reports the record before it, never a
			// boundary its own bytes never proved.
			if !held && herr == nil {
				sc.keptLast(h)
			}
		case e.Kind <= format.KindStamp: // the aside kinds whose bodies carry facts, 10-13
			// A loss's flags and a hold's, unhold's or stamp's cut live only
			// in the record's body, so the record is read at the entry's
			// offset and verified whole, and the verified header is what
			// the aside carries — never the entry's claim of it.
			h, herr := recordHeaderFor(rd, identity, info.ID, e)
			if herr != nil {
				if errors.Is(herr, errEntryMismatch) {
					return segmentScan{ID: info.ID, Size: size}, false, nil
				}
				if confine(h, herr) {
					continue
				}
				if !errors.Is(herr, core.ErrUnknownFormat) && !isContextErr(herr) {
					// A read no bounded attempt returned, over a record the
					// verified footer names: held as unread and skipped.
					catalogHold(rd, info.ID, e, true)
					continue
				}
				return sc, false, herr
			}
			// A read the bound did not clear is the open's refusal, answered
			// as itself — save where the body is one no read returned, which
			// the record's verified header names: that body is held as unread
			// and the record skipped, its effect decided nowhere until it
			// reads. None of these kinds carries a version in its body,
			// so every other failure is the record's own damage.
			vb, verr := asideBody(rd, identity, h)
			if verr != nil {
				if errors.Is(verr, errHeldUnread) {
					continue
				}
				if !errors.Is(verr, core.ErrCorrupt) {
					return sc, false, verr
				}
				sc.drop(e, h, verr)
				continue
			}
			sc.Aside = append(sc.Aside, asideRecord{Header: h, Body: vb})
			sc.keptLast(h)
		case e.Kind == format.KindForget:
			// decision: a forget record is carried as the header its entry
			// claims, its record not read back at open. A forget names only
			// its share tag, and its body is empty, so the read-back the
			// kinds above take would buy only the header's own checksum
			// over fields the entry already mirrored and the trailer's
			// checksum covered. The ceiling is what the footer's word
			// buys: a forget record whose bytes disagree with its entry is
			// caught by no read of this open — widened when a later phase
			// reads the forget record back for its own rules.
			h := headerFromEntry(info.ID, e)
			sc.Aside = append(sc.Aside, asideRecord{Header: h})
			sc.keptLast(h)
		default: // the reconcile kinds, 15 and 16
			// A reconcile record's facts are headerborne alone, and a
			// reconciled's are read and verified at its entry's offset as
			// any fixed-body aside's, the two sources agreeing on a record
			// whose body rotted. A hold's body failing reads as a corrupt
			// drop below; a reconciled's failing does the same, so the open
			// re-counts its range and keeps the reconcile owed, the safe
			// direction an unread one takes too.
			if e.Kind == format.KindReconcile {
				h := headerFromEntry(info.ID, e)
				sc.Aside = append(sc.Aside, asideRecord{Header: h})
				sc.keptLast(h)
				break
			}
			h, herr := recordHeaderFor(rd, identity, info.ID, e)
			if herr != nil {
				if errors.Is(herr, errEntryMismatch) {
					return segmentScan{ID: info.ID, Size: size}, false, nil
				}
				if confine(h, herr) {
					continue
				}
				if !errors.Is(herr, core.ErrUnknownFormat) && !isContextErr(herr) {
					// A read no bounded attempt returned, over a record the
					// verified footer names: held as unread and skipped,
					// its range counted nowhere until it reads.
					catalogHold(rd, info.ID, e, true)
					continue
				}
				return sc, false, herr
			}
			vb, verr := asideBody(rd, identity, h)
			if verr != nil {
				if errors.Is(verr, errHeldUnread) {
					continue
				}
				if !errors.Is(verr, core.ErrCorrupt) {
					return sc, false, verr
				}
				sc.drop(e, h, verr)
				continue
			}
			sc.Aside = append(sc.Aside, asideRecord{Header: h, Body: vb})
			sc.keptLast(h)
		}
	}
	return sc, true, nil
}

// catalogHold holds the record a verified footer entry names as unread, its
// header read failing with no attempt returning its bytes: the entry names
// its file and extent, so the record's extents stay held and its segment
// suspect, and a header-only or aside kind makes its file serve no read
// until the record reads. No range is collected — the entry names it.
func catalogHold(rd *reader, seg core.SegmentID, e format.CatalogEntry, openFed bool) {
	// OpenFed names the record the open fed itself: a removal read on its
	// entry's word is one whose liveness the feed's own Rec registration
	// already covers, and a runtime re-apply of it must not register a
	// second unit over the same record. A record held without its effect
	// leaves its runtime apply to register its liveness.
	rd.hold(unread.Ref{
		SegmentRange: core.SegmentRange{Segment: seg, Off: e.RecordOffset, Len: format.RecordSizeForLayout(e.Layout, e.Kind, e.Extent.Len)},
		Kind:         unreadKindFor(e.Kind),
		File:         e.File,
		Tag:          e.Tag,
		OpenFed:      openFed,
		Record:       e.Kind,
		Seq:          e.Seq,
		Version:      e.Version,
	})
}

// unreadContentUnfed reports whether a content-kind record held unread
// applies no effect at the open: its cut, mark or unmark waits for the
// record to read or be acknowledged, while the unread ref gates its file.
//
// decision: a content record held unread applies no effect from its catalog
// entry, so an acknowledged removal still finds and drops every lower-version
// piece the journal holds rather than only pieces its marker left. The
// unread ref gates the file until the record reads or is acknowledged, so
// nothing the removal superseded serves meanwhile. Overturned by an unread
// content effect a gated file cannot defer.
func unreadContentUnfed(k format.Kind) bool {
	switch k {
	case format.KindRelease, format.KindTruncate, format.KindDeallocate, format.KindDelete,
		format.KindOffloaded, format.KindUnmark:
		return true
	}
	return false
}

// readRecordHeaderAt reads and decodes one record header at the offset a
// catalogue entry names, whole through the open's bound: an entry carries
// no checksum of the record it names, so the header is the record's own
// word wherever the two disagree. A read error the bound did not clear
// returns as itself and collects nothing — the entry names the record, so its
// caller holds it unread rather than refusing on an unnamed range; a header
// that does not verify, was written somewhere else, or names a kind of
// another format refuses as the scan's own refusals do, and a version of a
// later epoch as a format this binary does not read.
func readRecordHeaderAt(rd *reader, identity core.JournalID, segID core.SegmentID, off int64) (format.RecordHeader, error) {
	b := make([]byte, format.RecordHeaderSize)
	n, rerr := rd.readBody(format.SegmentName(segID), b, off)
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		// A read the bound did not clear is the caller's error, answered as
		// itself: the caller holds the record unread, or answers with the
		// context's own error for a cancellation.
		return format.RecordHeader{}, rerr
	}
	if int64(n) < format.RecordHeaderSize {
		return format.RecordHeader{}, fmt.Errorf("%w: segment %d: the record at %d holds %d of its %d header bytes",
			core.ErrCorrupt, segID, off, n, format.RecordHeaderSize)
	}
	h, derr := format.DecodeRecordHeader(b, identity, segID, off)
	switch {
	case derr == nil:
		return h, nil
	case errors.Is(derr, format.ErrNonZeroEpoch), errors.Is(derr, format.ErrUnknownKind):
		// A version of a later epoch and a kind this format version does
		// not define are formats this binary does not read, as a header
		// carrying one is, not damage — the same triage the scan gives.
		return format.RecordHeader{}, fmt.Errorf("%w: segment %d: the record at %d: %v",
			core.ErrUnknownFormat, segID, off, derr)
	default:
		return format.RecordHeader{}, fmt.Errorf("%w: segment %d: the record at %d: %v",
			core.ErrCorrupt, segID, off, derr)
	}
}

// errEntryMismatch marks an entry the record it names contradicts, whose
// own header verified: the footer is what is wrong, so the caller demotes
// the segment to the walk rather than dropping a record that is whole.
var errEntryMismatch = errors.New("a catalogue entry its record contradicts")

// recordHeaderFor is the fact-check over the header of the record one
// header-only kind's entry names: the header is read at the entry's own
// offset and decoded, then held to the entry's word and to the
// largest-value rule, returning the record's verified header. An error
// wrapping core.ErrCorrupt — the header does not verify where the entry
// put it — is the record's own corruption, and the caller drops that
// record and reads on, confined to it. One wrapping errEntryMismatch — the
// header verified and claims what the entry does not — demotes the segment.
// Any other error refuses the open exactly as the scan's own reads do:
// a read the bound did not clear, a version of a later epoch. A number this
// journal never issues never reaches the check below as a refusal: the
// largest-value rule has already run over the entry at the loop top, and
// entryMatchesHeader pins the record's numbers to the entry's, so the
// checkNumbers call stands only as the backstop for a day that pinning ends.
func recordHeaderFor(rd *reader, identity core.JournalID, segID core.SegmentID, e format.CatalogEntry) (format.RecordHeader, error) {
	h, herr := readRecordHeaderAt(rd, identity, segID, e.RecordOffset)
	if herr != nil {
		return h, herr
	}
	if merr := entryMatchesHeader(e, h); merr != nil {
		return h, merr
	}
	if nerr := checkNumbers(h); nerr != nil {
		return h, nerr
	}
	return h, nil
}

// entryMatchesHeader holds one catalogue entry to the header of the record
// it names: the entry is a summary a writer derived from the record, so
// wherever the two disagree the record wins and the disagreement is an
// errEntryMismatch. The first disagreeing column names both sides; the header's
// own offset is never compared, for the header was decoded at the offset
// the entry names, and its checksums cover its own bytes alone.
func entryMatchesHeader(e format.CatalogEntry, h format.RecordHeader) error {
	if e.File != h.File {
		return fmt.Errorf("%w: segment %d: the record at %d names the FileID % x, the entry the FileID % x",
			errEntryMismatch, h.Segment, h.Offset, h.File.Bytes(), e.File.Bytes())
	}
	if e.Extent != h.Extent {
		return fmt.Errorf("%w: segment %d: the record at %d claims the extent %+v, the entry %+v",
			errEntryMismatch, h.Segment, h.Offset, h.Extent, e.Extent)
	}
	if e.Seq != h.Seq {
		return fmt.Errorf("%w: segment %d: the record at %d carries seq %d, the entry %d",
			errEntryMismatch, h.Segment, h.Offset, h.Seq, e.Seq)
	}
	if e.Version != h.Version {
		return fmt.Errorf("%w: segment %d: the record at %d carries version %+v, the entry %+v",
			errEntryMismatch, h.Segment, h.Offset, h.Version, e.Version)
	}
	if e.Kind != h.Kind {
		return fmt.Errorf("%w: segment %d: the record at %d is a %s record, the entry a %s",
			errEntryMismatch, h.Segment, h.Offset, h.Kind, e.Kind)
	}
	if e.Tag != h.Tag {
		return fmt.Errorf("%w: segment %d: the record at %d names the share tag %d, the entry %d",
			errEntryMismatch, h.Segment, h.Offset, h.Tag, e.Tag)
	}
	if e.Suspend != h.Suspend {
		return fmt.Errorf("%w: segment %d: the record at %d carries the suspended-times mask %#x, the entry %#x",
			errEntryMismatch, h.Segment, h.Offset, uint8(h.Suspend), uint8(e.Suspend))
	}
	if e.Layout != h.Layout {
		return fmt.Errorf("%w: segment %d: the record at %d carries record layout %d, the entry %d",
			errEntryMismatch, h.Segment, h.Offset, uint8(h.Layout), uint8(e.Layout))
	}
	return nil
}

// keptLast notes the last record the catalogue kept, by its verified header:
// the stream marks read the pair it maintains, and every neighbour of the
// entry whose record rotted still names what its own bytes proved.
func (sc *segmentScan) keptLast(h format.RecordHeader) {
	sc.LastSeq, sc.LastEnd = h.Seq, h.Offset+h.Size()
}

// drop confines one catalogue record this read could not feed: the entry
// that named it, the header its record verified — zero where none did —
// and the error it failed with, carried for the tail's classing while the
// read goes on. Every neighbour the footer names still attaches, and
// nothing here demotes the segment. Synced is true because the record sat
// below a seal marker that verifies — a seal is made durable only over
// records that were, and it is what makes the footer naming them readable
// at all.
func (sc *segmentScan) drop(e format.CatalogEntry, h format.RecordHeader, err error) {
	sc.Dropped = append(sc.Dropped, droppedRecord{Entry: e, Header: h, Err: err, Synced: true})
}
