package recovery

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"slices"
	"sync"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/durability"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/readretry"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
)

// asideRecord is one record the rebuild does not feed — a loss, hold,
// unhold, stamp or forget record — kept for the phase that applies those
// kinds' own rules, with the header the walk verified and the body the
// same read decoded: a loss's flags, a hold's, unhold's or stamp's cut.
// A record whose body did not verify never becomes one — the read that
// fails confines it as a corrupt drop — and a forget has no body, its
// facts headerborne alone.
type asideRecord struct {
	Header format.RecordHeader
	Body   format.RecordBody
}

// segmentScan is what one own segment's walk found: the index records its
// content kinds map to, the aside kinds' headers, the tail facts the later
// phases judge by — whether the walk resynchronised past a bad range, the
// highest synced-through offset any verifying record names, the seal
// marker — and where it ended. Size is the segment file's own size.
type segmentScan struct {
	ID      core.SegmentID
	Records []index.Record
	// UnreadRecords are content-kind records held unread whose effect the
	// open does not apply: they are charged and noted for liveness, never
	// fed to the index, so their cuts wait for a read or acknowledgement.
	UnreadRecords []index.Record
	Aside         []asideRecord

	// Gone marks a segment whose file answered gone at its first read —
	// retired, recycled or unlinked between its listing and its scan. A
	// fold beside a running journal reads one; an open cannot, for the
	// attach pass is the directory's only linker. A gone scan holds no
	// facts, and every later phase skips it: nothing it reads exists.
	Gone bool

	// Resynced is the walk's resync count contribution: a RangeBad range
	// directly followed by an attached record counts the scan once, however
	// many ranges it crossed.
	Resynced bool

	// SyncedThrough is the highest SyncedThrough any verifying record named.
	SyncedThrough int64

	Sealed bool
	// SealedByCatalog is set only when the scan was built from the
	// segment's verified footer rather than the header walk: the later
	// phases read it to know which source a segment's facts came from, and
	// the rebuild counts it.
	SealedByCatalog bool
	// End is where the walk stopped: the seal marker's offset, the failing
	// slot's offset, or the file's size.
	End int64
	// RecordsEnd is where the last verifying record ends:
	// format.SegmentHeaderSize when the segment holds none, End for a sealed
	// scan, whose last record ends at the seal marker. A catalogued scan
	// leaves it, and VerifiedEnd, zero: it is always of a named, sealed
	// segment, which the classing never reads them of.
	RecordsEnd int64
	// Ranges holds the byte ranges the walk attached nothing from, as the
	// walk reported them, ascending; a catalogued scan has none.
	Ranges []format.ScanRange
	// Size is the segment file's own size, as its storage reported.
	Size int64

	// VerifiedEnd is where the last record whose header verified ends, a clone
	// target whose body failed excluded: format.SegmentHeaderSize when none
	// did. The walk never reads a content payload, so a record whose payload
	// is torn still counts here; it is not proof of a payload. It is the line
	// the classing draws between a torn drop at the tail and one a later
	// record follows.
	VerifiedEnd int64

	// Newest says no verified own header names this segment a predecessor: it
	// is the newest of its stream, the one segment per stream whose records
	// past the synced-through the tail proof reads. A scanned segment's live
	// payloads are verified at open whether it is newest or a named
	// predecessor (recovery/kinds.go).
	Newest bool

	// LastSeq is the sequence number of the last record the scan kept —
	// one it fed, an aside whose body verified, or a forget — and LastEnd
	// where that record's whole on-disk bytes end. Zero seq names a scan
	// that kept none. The pair is the mark recovery reports a stream from:
	// the numbers of the segment's last verifying record, named where it
	// sits. A catalogued scan fills them the same way, its own RecordsEnd
	// staying zero.
	LastSeq core.Seq
	LastEnd int64

	// Dropped holds the entries the tail's classing will judge: the catalogue
	// read fills it for each record it confines, with Synced set, and the walk
	// fills it for each clone target whose body did not verify, with Entry
	// zero and Synced unset. What it carries is the tail's to own.
	Dropped []droppedRecord

	// TailContent holds the unproven-tail write, fill, release and removal
	// records the scan attached, so cross-segment tail liveness can order
	// their coverers before any proof read.
	TailContent []index.Record
}

// noteTailContent records the scan's unproven tail content records.
func (sc *segmentScan) noteTailContent() {
	if !sc.Newest {
		return
	}
	for _, rec := range sc.Records {
		if !coversContent(rec.Kind) {
			continue
		}
		end := int64(rec.At) + format.RecordSizeForLayout(rec.Layout, fedFormatKind(rec.Kind), rec.Len)
		if end > sc.SyncedThrough {
			sc.TailContent = append(sc.TailContent, rec)
		}
	}
}

// readerAt adapts the open's reader to io.ReaderAt for one file name, so
// every byte the scan walks goes through the retry bound the open's other
// reads take. A read the bound did not clear comes back as itself: the
// range the reader collected answers the open, never a verdict these bytes
// never earned.
//
// scan marks the adapter the scan's record walk reads through: its windows
// are refused on by the run they fail in (reader.ScanAt), where the footer
// and trailer reads of the same segment name the one structure they read.
type readerAt struct {
	rd   *reader
	name string
	scan bool
}

// ReadAt reads len(p) bytes at off through the bound, as io.ReaderAt.
func (a readerAt) ReadAt(p []byte, off int64) (int, error) {
	if a.scan {
		return a.rd.ScanAt(a.name, p, off)
	}
	return a.rd.ReadAt(a.name, p, off)
}

// scanSegment walks one attached own segment by its record headers alone
// and turns each verifying record into what the rebuild consumes: content
// kinds into index records, loss, hold, unhold, stamp and forget headers
// into the aside list, and the tail facts — resync, synced-through, seal —
// into the scan. identity is the journal the segment headers must name;
// info is the segment as the attach pass classed it.
//
// Every read the walk makes goes through the open's bound, so an error the
// bound did not clear returns as itself and the open refuses on the range
// the reader collected; a cancellation the open itself caused returns as
// the context's error, collected nowhere. The walk's own stops — a header
// of an unknown kind, a record whose version carries a non-zero epoch —
// fail the scan naming the segment, as does a record whose version counter
// or sequence number is the largest 64-bit value, which this journal never
// issues: each comes from damage or another writer, and none may be
// stepped over or served.
//
// A segment too short to hold the first record slot scans empty: its bytes
// are the tail phases' to judge, and nothing here fails the open.
//
// skip holds placements the tail proof excluded — torn records treated as
// never written and mark-proven corrupt records confined from the index —
// and the walk leaves them out of its records, asides, verified end and
// stream mark alike, so an excluded record contributes no record and no
// stream mark; its verified header still folds its synced-through proof for
// the records below it, and RecordsEnd stays the last verifying header's end.
//
// decision: a reconcile or reconciled record fails the scan with
// ErrNotImplemented, which the engine never retries, rather than being fed,
// skipped or set aside: the metadata reconcile that record names is not
// built, so no retry of the open clears it, and an open that dropped it would serve without knowing a reconcile was owed. The
// ceiling is an open that cannot serve such a segment at all — no
// reconcile record may be read past until the reconcile work lands, which
// is what withdraws this marker.
func scanSegment(rd *reader, identity core.JournalID, info SegmentInfo, skip map[index.RecordAt]bool) (segmentScan, error) {
	// The size goes through the same bound every byte read takes: an open
	// or a Size the device does not answer is retried on the bound's own
	// gates, and one no bounded attempt completes is collected as the
	// segment's range rather than answered with a scan over bytes nobody
	// measured.
	size, err := segSize(rd, info.ID)
	if err != nil {
		return segmentScan{ID: info.ID}, err
	}

	sc := segmentScan{ID: info.ID, Size: size, End: size, RecordsEnd: format.SegmentHeaderSize,
		VerifiedEnd: format.SegmentHeaderSize}
	if size < format.SegmentHeaderSize {
		// Only an unverified-header segment can be this short: no record
		// slot exists, so the scan is empty and the tail phases judge it.
		return sc, nil
	}
	walk, werr := format.ScanSegmentHeaders(readerAt{rd: rd, name: format.SegmentName(info.ID), scan: true},
		size, identity, info.ID)
	sc.End = walk.End
	sc.Sealed = walk.Sealed
	sc.Resynced = walk.Resynced
	sc.Ranges = walk.Ranges
	if walk.Sealed {
		sc.RecordsEnd = walk.End
	} else if n := len(walk.Records); n > 0 {
		last := walk.Records[n-1].Header
		sc.RecordsEnd = last.Offset + last.Size()
	}

	for _, rec := range walk.Records {
		h := rec.Header
		// A verified header carries the sync point the writer had reached
		// when it wrote the record, so a torn record's header still proves
		// the bytes of the records below it synced.
		if h.SyncedThrough > sc.SyncedThrough {
			sc.SyncedThrough = h.SyncedThrough
		}
		if skip[index.RecordAt{Segment: info.ID, Offset: uint32(h.Offset)}] {
			continue // torn: treated as never written
		}
		// Every kind meets the largest-value rule, content or aside: the
		// numbers a record carries are refused whatever its kind's own
		// rules do with them.
		if err := checkNumbers(h); err != nil {
			return sc, err
		}
		switch {
		case h.Kind <= format.KindUnmark: // the content kinds, 1–9
			r, cerr := contentRecord(rd, identity, h)
			if errors.Is(cerr, core.ErrCorrupt) {
				// Only a clone target's body can fail this way: the
				// record's header names it, so the tail's classing
				// decides it, torn or corrupt.
				sc.Dropped = append(sc.Dropped, droppedRecord{Header: h, Err: cerr})
				continue
			}
			if cerr != nil {
				// A record whose body no read returned is held as unread
				// (contentRecord's own hold) and kept off the feed: the
				// clone's spec is exactly the body the read could not
				// return, so the record's effect cannot be spelled from
				// its header alone, and a fed marker would apply a clone
				// whose source is unknown. The hold's gate refuses the
				// file, so the clone's pre-image never serves under it; a
				// later read answers and the runtime re-apply — or the
				// next open's kinds pass — consumes the record.
				if !errors.Is(cerr, errHeldUnread) {
					return sc, cerr
				}
			} else {
				sc.Records = append(sc.Records, r)
			}
		case h.Kind <= format.KindForget: // the aside kinds, 10–14
			// The fixed-body kinds are verified here as the catalogue verifies
			// them, so the two sources agree on a record whose body rotted;
			// a forget has no body. A drop carries no Synced: the classing
			// proves it, torn or corrupt.
			if h.Kind != format.KindForget {
				vb, verr := asideBody(rd, identity, h)
				if verr != nil {
					if errors.Is(verr, errHeldUnread) {
						// The aside's body is held unread (asideBody's own
						// hold): the record is kept off the aside list, its
						// effect decided nowhere until it reads, its header
						// counting below like any verified record's.
					} else if errors.Is(verr, core.ErrCorrupt) {
						// Only the record whose body did not verify stays out
						// of the verified end, whatever the tail's classing
						// then makes of it: a verified aside's bytes are
						// durable like any record's, and a tail cut that
						// reached before one would take the loss record off
						// with it, and the next open would serve the record
						// it names again.
						sc.Dropped = append(sc.Dropped, droppedRecord{Header: h, Err: verr})
						continue
					} else {
						return sc, verr
					}
				} else {
					sc.Aside = append(sc.Aside, asideRecord{Header: h, Body: vb})
				}
			} else {
				sc.Aside = append(sc.Aside, asideRecord{Header: h})
			}
		default: // the reconcile kinds, 15 and 16
			// A reconcile record carries no body and names no file — its
			// effect is the reconcile it owes — and a reconciled one's
			// 16-byte body is the range it marks counted, read here as the
			// catalogue reads it, so the two sources agree on a record
			// whose body rotted. A reconciled whose body did not verify
			// confines as a corrupt drop like an aside's, never settling
			// the reconcile it would have and never marking its range
			// counted until a read returns its bytes: an unread one
			// neither settles nor counts, so the open re-counts the range
			// and keeps the reconcile owed, the safe direction.
			if h.Kind == format.KindReconcile {
				sc.Aside = append(sc.Aside, asideRecord{Header: h})
				break
			}
			vb, verr := asideBody(rd, identity, h)
			if verr != nil {
				if errors.Is(verr, errHeldUnread) {
					// Held unread (asideBody's own hold): the record stays
					// off the aside list, its range counted nowhere until
					// it reads.
				} else if errors.Is(verr, core.ErrCorrupt) {
					sc.Dropped = append(sc.Dropped, droppedRecord{Header: h, Err: verr})
					continue
				} else {
					return sc, verr
				}
			} else {
				sc.Aside = append(sc.Aside, asideRecord{Header: h, Body: vb})
			}
		}
		sc.VerifiedEnd = h.Offset + h.Size()
		// The pair the recovery's stream marks read, kept for every record
		// the scan kept — a body the walk could not verify, or a torn
		// placement left out above, reaches none of this.
		sc.LastSeq, sc.LastEnd = h.Seq, h.Offset+h.Size()
	}
	if werr != nil {
		// The walk's stop: an unknown kind or a non-zero epoch — the
		// format's own errors, wrapped here with the segment the open must
		// refuse. A read error the bound did not clear never takes this
		// branch's verdicts: it is returned as itself below, and the open
		// refuses on the collected range.
		if errors.Is(werr, format.ErrUnknownKind) || errors.Is(werr, format.ErrNonZeroEpoch) {
			return sc, fmt.Errorf("%w: segment %d: %v", core.ErrUnknownFormat, info.ID, werr)
		}
		return sc, werr
	}
	return sc, nil
}

// readSegment reads one attached segment the way the rebuild and the torn
// tail's second pass both do, so the two can never disagree on a segment's
// source: a named segment with a verified header takes the catalogue its
// trailer names — the source the rebuild indexed it by — and falls back to
// the walk where the trailer holds nothing it verifies with or an entry its
// record contradicts. A no-stream segment takes the same catalogue path
// unnamed, its verified footer proving the copy target's seal, while every
// other unnamed or unverified-header segment takes the walk, never offered a
// catalogue. The newest segment of a stream — the one no verified own header
// names as predecessor, the same claim the classing's corrupt arm reads —
// walks with Newest set, so its records past the synced-through stay for the
// tail proof rather than the kinds pass's payload fold. forceScan turns the
// catalogue off, the test-only switch a source-compare check needs. skip
// holds placements the tail proof judged torn, handed to the walk: a segment
// read by its catalogue is a sealed predecessor the proof never judges, so
// no skipped placement lies there.
func readSegment(rd *reader, identity core.JournalID, info SegmentInfo, named map[core.SegmentID]bool, forceScan bool, skip map[index.RecordAt]bool) (segmentScan, error) {
	newest := !named[info.ID]
	// A copy target carries no stream: its catalog is its seal's proof, so
	// it takes the catalog path unnamed and a verified footer seals it
	// without a marker proof on the next open.
	//
	// decision: a no-stream segment with a verifying catalog is sealed
	// without a marker proof. Its records were synced before the marker was
	// written, so a marker lost later leaves durable records for a scan to
	// recover. Overturned by a no-stream segment sealed over unsynced
	// records.
	catalogued := named[info.ID] || info.Header.Stream == format.NoStream
	if forceScan || info.Unverified || !catalogued {
		sc, err := scanSegment(rd, identity, info, skip)
		sc.Newest = newest
		sc.noteTailContent()
		return sc, err
	}
	sc, byCatalog, err := catalogSegment(rd, identity, info)
	if err != nil || byCatalog {
		sc.noteTailContent()
		return sc, err
	}
	// The demotion: a named or no-stream segment whose trailer holds no
	// verifying footer — a segment sealed at a crash holds a marker but no
	// trailer — falls back to the walk, whose answer the catalogued one
	// must match.
	sc, err = scanSegment(rd, identity, info, skip)
	sc.Newest = newest
	sc.noteTailContent()
	return sc, err
}

// largestCounter is the largest 64-bit value, the number this journal never
// issues: its version limit is exclusive above one below the top, so a
// record carrying it — as a version counter or a sequence number — comes
// from damage or another writer and fails the open.
const largestCounter = math.MaxUint64

// checkNumbers refuses a record whose version counter or sequence number is
// the largest 64-bit value, or whose sequence number is zero — a number the
// journal's writer never issues, whatever the record's kind — naming the
// segment and the record's offset. A non-zero epoch needs no check here: the
// walk's header decode stops on it.
func checkNumbers(h format.RecordHeader) error {
	if h.Version.Counter == largestCounter || h.Seq == 0 || h.Seq == core.Seq(largestCounter) {
		return fmt.Errorf("%w: segment %d: the record at %d carries version %v, seq %d",
			core.ErrUnknownFormat, h.Segment, h.Offset, h.Version, h.Seq)
	}
	return nil
}

// contentRecord converts one content-kind record header into the index
// record the rebuild feeds, reading a clone target's 56-byte spec at the
// record's own offset through the bound — the one body the walk left
// unread that the index record needs, verified whole before it is used.
func contentRecord(rd *reader, identity core.JournalID, h format.RecordHeader) (index.Record, error) {

	r := index.Record{
		File:    h.File,
		Tag:     h.Tag,
		Numbers: index.Numbers{Version: h.Version, Seq: h.Seq},
		Suspend: h.Suspend,
		Layout:  h.Layout,
	}
	switch h.Kind {
	case format.KindWrite:
		r.Kind = index.RecWrite
	case format.KindFill:
		r.Kind = index.RecFill
	case format.KindRelease:
		r.Kind = index.RecRelease
	case format.KindTruncate:
		// Off is the new size and Len is 0: the removal runs to the file's
		// end.
		r.Kind = index.RecTruncate
		r.Off, r.Len = h.Extent.Off, 0
	case format.KindDeallocate:
		r.Kind = index.RecDeallocate
		r.Off, r.Len = h.Extent.Off, h.Extent.Len
	case format.KindDelete:
		// Both 0: the removal runs to the file's end.
		r.Kind = index.RecDelete
	case format.KindCloneTarget:
		// The extent is the spec's DstOff and Len; the spec itself is the
		// body the walk did not read, fetched and verified whole here so
		// no part of a record that does not verify is used.
		r.Kind = index.RecCloneTarget
		r.Off, r.Len = h.Extent.Off, h.Extent.Len
		spec, err := cloneSpec(rd, identity, h)
		if err != nil {
			return index.Record{}, err
		}
		r.Clone = spec
	case format.KindOffloaded:
		r.Kind = index.RecOffloaded
	case format.KindUnmark:
		r.Kind = index.RecUnmark
	}
	if r.Kind != index.RecTruncate && r.Kind != index.RecDelete && r.Kind != index.RecCloneTarget {
		r.Off, r.Len = h.Extent.Off, h.Extent.Len
	}
	r.Segment = h.Segment
	r.At = uint32(h.Offset)
	return r, nil
}

// asideBody reads a loss, hold, unhold or stamp record's fixed body at the
// record's own offset through the bound, verifies it whole and decodes it:
// the body when it verifies — a loss record's flags, a hold's, unhold's or
// stamp's cut — an error wrapping core.ErrCorrupt naming the segment and
// offset when it does not or the file ends inside it, a read the bound did
// not clear as itself. It is the one read of an aside body the open makes:
// the header walk and the catalogue both take it, and the phase that
// applies the aside kinds' own rules consumes the body it read, so a loss
// record's body is read once whatever its segment's source.
//
// A read no attempt returns holds the record unread instead: the header that
// read verified, so the record is one the open keeps — its file serves no
// read until it reads — and the answer is errHeldUnread, which the callers
// skip the record by.
func asideBody(rd *reader, identity core.JournalID, h format.RecordHeader) (format.RecordBody, error) {
	body := make([]byte, h.DataSize())
	n, rerr := rd.readBody(format.SegmentName(h.Segment), body, h.Offset+format.RecordHeaderSize)
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		if isContextErr(rerr) {
			return format.RecordBody{}, rerr
		}
		// A hold is for a device fault: a caller-side refusal — a segment
		// gone — answers as itself, held by nobody, for the caller whose
		// fold raced a reclamation reads the refusal and its own
		// withholder, rather than a record the seam never returned.
		// Anything the device did refuse holds the record unread below,
		// as the open's rule does.
		if segmentGoneClass(rerr) {
			return format.RecordBody{}, rerr
		}
		rd.hold(asideUnread(h))
		return format.RecordBody{}, errHeldUnread
	}
	vb, verr := format.VerifyRecordBody(body[:n], identity, h)
	if verr != nil {
		return format.RecordBody{}, fmt.Errorf("%w: segment %d: the %s at %d: %v", core.ErrCorrupt, h.Segment, h.Kind, h.Offset, verr)
	}
	return vb, nil
}

// asideUnread spells the unread ref of an aside record's body: a record
// whose effect lives only in its body, so the file it names serves no read
// until the body reads.
func asideUnread(h format.RecordHeader) unread.Ref {
	return unread.Ref{
		SegmentRange: core.SegmentRange{Segment: h.Segment, Off: h.Offset, Len: h.Size()},
		Kind:         unreadKindFor(h.Kind),
		File:         h.File,
		Tag:          h.Tag,
		Record:       h.Kind,
		Seq:          h.Seq,
		Version:      h.Version,
	}
}

// cloneSpec reads a clone target record's 56-byte body at the record's own
// offset through the bound and verifies it whole, so no part of a record
// that does not verify is used. A body that does not verify returns an error
// wrapping core.ErrCorrupt naming the segment and the record's offset. A
// read no attempt returns holds the record unread — the header that read
// verified and names the record — and answers errHeldUnread, which its
// caller skips the record by: the clone it names is not applied until the
// body reads, a read of the file's place failing until then.
//
// A clone target whose body does not verify is confined to that record:
// the caller records it as dropped and the tail's classing decides whether
// it is a crash's tear or damage.
func cloneSpec(rd *reader, identity core.JournalID, h format.RecordHeader) (*core.CloneSpec, error) {
	body := make([]byte, h.DataSize())
	n, rerr := rd.readBody(format.SegmentName(h.Segment), body, h.Offset+format.RecordHeaderSize)
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		// A read the bound did not clear holds the record unread — the
		// cancellation's own error alone is returned, for it is the
		// caller's, never a verdict over bytes the bound never returned,
		// held or judged. A caller-side refusal — a segment gone — answers
		// as itself the same way asideBody's does, held by nobody.
		if isContextErr(rerr) {
			return nil, rerr
		}
		if segmentGoneClass(rerr) {
			return nil, rerr
		}
		rd.hold(asideUnread(h))
		return nil, errHeldUnread
	}
	if int64(n) < h.DataSize() {
		return nil, fmt.Errorf("%w: segment %d: the clone target at %d holds %d of its %d body bytes",
			core.ErrCorrupt, h.Segment, h.Offset, n, h.DataSize())
	}
	verified, verr := format.VerifyRecordBody(body[:min(int64(len(body)), h.DataSize())], identity, h)
	if errors.Is(verr, format.ErrNonZeroEpoch) {
		// A version of a later epoch is a format this binary does not read,
		// as a header carrying one is, not damage.
		return nil, fmt.Errorf("%w: segment %d: the clone target at %d: %v",
			core.ErrUnknownFormat, h.Segment, h.Offset, verr)
	}
	if verr != nil {
		return nil, fmt.Errorf("%w: segment %d: the clone target at %d: %v",
			core.ErrCorrupt, h.Segment, h.Offset, verr)
	}
	return &core.CloneSpec{
		SrcShare: verified.Clone.Share,
		Src:      verified.Clone.File,
		SrcOff:   verified.Clone.Off,
		DstOff:   h.Extent.Off,
		Len:      h.Extent.Len,
		AsOf:     verified.Clone.AsOf,
	}, nil
}

// segSize returns the segment file's size, its open and its Size taken
// through the same bound every byte read of the open takes: the bound's
// gates decide whether the storage is asked again, and an open or a Size
// the device does not answer comes back as the error the open refuses on.
// A size names no byte range of its own — what the bound did not learn is
// the file's whole shape — so the refusal collects the file whole: every
// byte of a segment whose length no bounded attempt answered, the smallest
// honest name for "a size that could not be read".
func segSize(rd *reader, id core.SegmentID) (int64, error) {
	name := format.SegmentName(id)
	var size int64
	_, err := readretry.Do(rd.ctx, rd.clk, readretry.Attempts, func() error {
		f, ferr := rd.fs.Open(name)
		if ferr != nil {
			return ferr
		}
		// The close's own error is dropped: the size the attempt existed
		// for has already been asked for, and a close that failed releases
		// nothing the caller still needs.
		var serr error
		size, serr = f.Size()
		_ = f.Close()
		return serr
	})
	switch {
	case err == nil:
		return size, nil
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return 0, err
	}
	rd.warnUnreadable(name, err)
	rd.unread = append(rd.unread, core.SegmentRange{Segment: id, Off: 0, Len: math.MaxInt64})
	return 0, err
}

// rebuilt is the rebuild phase's answer: the index the records on disk
// rebuilt into with the counters they raised, the scan of every own
// segment — aside kinds carried for the phases that apply their rules, the
// tail facts for the phases that judge them — and the number of scans that
// resynchronised past a bad range.
type rebuilt struct {
	Index       *index.Index
	Counters    *index.Counters
	Scans       []segmentScan
	ScanResyncs int

	// ByCatalog counts the scans a segment's verified footer built: one per
	// own segment a verified successor named and whose trailer held a
	// verifying catalogue.
	ByCatalog int
}

// rebuildIndex rebuilds the index over every own segment the attach pass
// found, floor the version floor the journal was opened with — Finish takes
// it, refusing one with a non-zero epoch the same error a record of that
// shape takes. The workers only scan: the records they convert stay buffered
// on their scans, and once the last one has returned the rest of the phase
// runs serially in one fixed order — the aside kinds' bodies are decoded and
// decided against their own rules (the losses collected for the open's
// wiring), the
// tails are classed, then the buffered records are fed into a fresh index,
// segments in ascending-id order and each scan's records in their walk
// order, and Finish closes the builder. The kinds pass's collected answer
// and the classing's come back with the rebuilt state, for the State fields
// the phase owns: the maps the kinds pass builds are the feed's to filter
// by, and no aside is ever fed — the aside kinds are carried for the phases
// that own their rules, the decode's confinements landing on the same scans
// the classing reads.
//
// Each segment is read from one of two sources: the catalogue its trailer
// names, offered to a segment only when another own segment's verified
// header names it as predecessor, or the header walk, which every other
// segment takes. A named segment whose trailer holds no verifying footer, or
// one of whose footer entries its own record contradicts, is demoted to
// the walk, and the two sources must give the same answer — the
// catalogue is an accelerator, not a second opinion. forceScan turns the
// catalogue off, the test-only switch that makes every segment take the
// walk so a check can compare the sources' answers.
//
// order reorders the segments before the dispatch — nil keeps the listing
// order — and is the one seam the order check drives: the workers' answer
// is scanned in whatever order it lands, but the feed is the one order
// above, so the index must come out identical whatever order the segments
// are walked in. extentLimit bounds the index the way the journal's
// settings do.
//
// Every segment is scanned by its own reader, at most readers at a time
// (the open passes GOMAXPROCS; a value below one runs one):
// the work per segment is one file's walk, and the bound costs nothing a
// file read costs. The first error stops the dispatch — the workers that
// are running answer their current read at the context's error and their
// segments are no longer started — and the whole phase returns it, the
// index discarded unbuilt, so a refused open returns no half-built state.
// A read no bounded attempt completed is collected by its worker's reader
// and merged into rd here, so the open refuses on every range the phase
// could not read, as the attach pass's own are. failed is the directory's
// failed list the pass withholds by, plain data from Deps; att is the
// attach pass's answer for the segments in own, which the classing reads
// for what a segment's fate depends on. marks are the caller's sync marks,
// whose sequence numbers the pass seeds into the kinds' answer so the
// feed's own pass over the attached records raises the presence the
// lost-tail check reads.
//
// Nothing is written: the phase reads, feeds and finishes; the phases after
// it own every change the open makes.
//
// skip holds placements the tail proof excluded — torn records treated as
// never written and mark-proven corrupt records confined from the index —
// handed to the walk, which leaves them out of its records, asides,
// verified end and stream mark while still folding an excluded header's
// synced-through proof: an excluded record is never noted, never charged,
// never fed and raises no copy, exactly a record the rebuild never saw; it
// is the input the proof's second pass hands the rebuild, and nil is the
// rebuild phase's own call, where every scanned record feeds. settled, where not
// nil, is the tail classing the second pass settled its fates in: the
// classing of the fresh scans answers the verdicts the pre-proof disk
// earned, while the fates the proof settled are the homes the open keeps,
// and the repoint's placement rules must read the settled ones — so no
// classing runs for a caller that owns one. The fresh kinds pass's corrupt
// drops still fold into the settled tails, replacing the first pass's, so a
// record an excluded placement uncovered is reported and withdrawn.
//
// ponytail: one goroutine per segment, so a lone huge segment is walked by
// one reader while the others idle behind the bound. Split a scan at
// catalogued offsets — walking the two halves of one segment on two
// readers, merging the scans — when a start-up profile of a journal with
// huge segments shows the rebuild bound by one.
func rebuildIndex(ctx context.Context, rd *reader, identity core.JournalID, own []SegmentInfo, named map[core.SegmentID]bool, floor core.Version, extentLimit int64, readers int, order func([]SegmentInfo), onScanStart func(core.SegmentID), forceScan bool, failed []durability.Failed, att Attached, skip map[index.RecordAt]bool, settled *tails, marks []core.SyncMark) (rebuilt, kindResults, tails, error) {
	ix := index.New(extentLimit)
	ctr := &index.Counters{}
	b := ix.Rebuilder(ctr)

	if order != nil && len(own) > 0 {
		// The seam works on a copy, so the listing the caller holds is not
		// reordered under it: the listing is State's, and a check that
		// reshuffles it would change what later phases see.
		shuffled := slices.Clone(own)
		order(shuffled)
		own = shuffled
	}

	// named is the successor set the run built once (successorSet), the
	// same one the tail's classing reads. The catalogue a named segment's
	// trailer may hold is the only thing this buys — a segment nobody names
	// takes the walk, its trailer never read — and the dispatch naming that
	// is readSegment's, the same function the tail proof's second pass
	// reads every segment by, so the two rebuilds can never read one
	// segment two ways.
	//
	// decision: only a verified own header's claim counts. The attach pass
	// read and verified every own header before this dispatch, so the
	// predecessor column read here was itself covered by a checksum; a
	// successor the attach pass rejected — a foreign or damaged one —
	// claims nothing, for its predecessor column is not trusted. The
	// newest segment of a stream, which no own header names, is therefore
	// scanned whatever its trailer says, so a recycled segment's old
	// trailer is never read as its catalogue; the trailer's own defence
	// stays beside it — the footer's seal marker is seeded with the
	// journal's identity and the segment's own id, so no other segment's
	// footer verifies as a named segment's.

	wctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		wg   sync.WaitGroup
		slot = make(chan struct{}, max(readers, 1))
		// Each worker writes only its own index, and every read of these
		// follows wg.Wait, so no lock guards them.
		scans   = make([]segmentScan, len(own))
		workers = make([]*reader, len(own))
		errs    = make([]error, len(own))
	)
	for i := range own {
		slot <- struct{}{} // a reader slot, held until the segment is done
		if wctx.Err() != nil {
			// An error or a cancellation stops the dispatch, checked once the
			// slot is held — the slot a failure frees is the one a waiting
			// dispatch takes: the workers running answer at their next read,
			// and none after this is started.
			<-slot
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slot }()

			if onScanStart != nil {
				onScanStart(own[i].ID)
			}
			srd := newReader(wctx, rd.fs, rd.clk, rd.log)
			srd.acked = rd.acked
			defer func() { _ = srd.Close() }()
			workers[i] = srd
			scans[i], errs[i] = readSegment(srd, identity, own[i], named, forceScan, skip)
			if segmentGoneErr(errs[i]) {
				// The segment left the set under the fold: no facts of it
				// exist anywhere a later phase reads, so its answer is a
				// gone scan, never the open's refusal of a file that is
				// nobody's to read. The reads the failing scans made
				// collected nothing — a gone file is no unreadable range,
				// and a range naming a retired segment would answer a
				// later error path with an id nothing holds — so the
				// reader's collections of the attempt are dropped with it.
				srd.unread = nil
				srd.held = nil
				scans[i], errs[i] = segmentScan{ID: own[i].ID, Gone: true}, nil
			}
			if errs[i] != nil {
				cancel() // the running workers answer their next read at the context's error
			}
		}()
	}
	wg.Wait()

	// Every worker's unreadable ranges and held records merge into rd, in
	// the dispatch's order, so the open's end check refuses on the whole
	// phase's, the attach pass's among them, and the unread records the
	// workers' body reads held reach the journal the open serves.
	for _, srd := range workers {
		if srd == nil {
			// A segment the dispatch never started: its reader read
			// nothing, so it has nothing to merge.
			continue
		}
		rd.unread = append(rd.unread, srd.Unreadable()...)
		rd.held = append(rd.held, srd.Held()...)
		rd.ackedHit = append(rd.ackedHit, srd.AckedUnnamed()...)
	}

	// A segment's refusal or the context's error answers the phase: nothing
	// is fed and no index is returned, every worker having returned by the
	// wait above. The worker errors reach Run raw — wrapped only where
	// scanSegment named the segment — so errors.Is answers the caller's own
	// sentinel. A refusal that is not a read's own is answered as the
	// unreadable ranges when any range was collected, the attach pass's
	// included, because the ranges are the unknown the operator must clear
	// first; a cancellation is always answered as itself.
	if first := firstFailure(ctx, own, errs); first != nil {
		if len(rd.unread) > 0 && !isContextErr(first) {
			return rebuilt{}, kindResults{}, tails{}, &core.UnreadableRangesError{Ranges: slices.Clone(rd.unread)}
		}
		return rebuilt{}, kindResults{}, tails{}, first
	}

	// The kinds pass reads the bodies the workers set aside — every loss,
	// hold, unhold, stamp and forget record the scans carry — and decides
	// them against their own rules, before the tail's classing judges the
	// corrupt drops the decode confines onto the same scans.
	ks, kerr := decodeAsides(rd, identity, failed, scans)
	if kerr != nil {
		// The aside the pass refuses on can sit beside a range no bound
		// cleared — the pass decides what its scans show, and an unread
		// record is the operator's unknown to clear first, over any
		// verdict over the half the pass could read — so the refusal
		// answers the ranges when any were collected, the pass's own
		// error otherwise, exactly as the feed's does.
		if len(rd.unread) > 0 && !isContextErr(kerr) {
			return rebuilt{}, kindResults{}, tails{}, &core.UnreadableRangesError{Ranges: slices.Clone(rd.unread)}
		}
		return rebuilt{}, kindResults{}, tails{}, kerr
	}
	// The scanned segments' live write and fill payloads verify before the
	// classing, after the kinds pass has said which records its rules own,
	// so a live payload the open itself found rotten reaches the classing as
	// the corrupt drop it is. The tail proof's second pass hands over the
	// first pass's verdicts, so it reads only candidates the exclusions
	// exposed.
	var knownPayload map[index.RecordAt]bool
	if settled != nil {
		knownPayload = settled.payloadKnown
	}
	if verr := ks.verifyPayloads(rd, identity, scans, knownPayload); verr != nil {
		return rebuilt{}, kindResults{}, tails{}, verr
	}
	ks.collectOffloadedMarks(scans)
	// The classing reads the scans only after the kinds pass has confined
	// every unread aside body onto them, so a lost loss record reaches the
	// classing as the corrupt drop it is. A caller handing settled fates
	// owns its classing's verdicts — the tail proof's second pass, whose
	// fresh scans' classing would answer the pre-proof disk the first
	// classing already judged — and skips the classing while keeping the
	// fresh kinds pass's corrupt drops and copy subtraction over them.
	var tl tails
	if settled != nil {
		tl = mergeKindsDrops(*settled, scans, &ks)
		sortTails(&tl)
	} else {
		var terr error
		tl, terr = classifyTails(rd, identity, named, unverifiedSet(att), ks.Ranges, scans)
		if terr != nil {
			return rebuilt{}, kindResults{}, tails{}, terr
		}
		// The subtraction reads the classing's answer over the scans, before
		// a record feeds: the drops it leaves are the ones the tail's append
		// phase will report, and every one of them named a copy that never
		// feeds.
		tl.Corrupt, tl.removed = ks.removeDeadContentDrops(scans, tl.Corrupt)
		tl.Corrupt = ks.subtractCopies(scans, tl)
		tl.Covered = ks.subtracted
		tl.removed = append(tl.removed, ks.removedCorrupt...)
	}
	// The marks' own numbers seed the kinds' answer before the feed: each
	// entry the feed raises stands for a walk-attached copy carrying the
	// number, and the lost-tail check reads the map as the answer to whether
	// the mark's record verifies anywhere.
	ks.MarkedOnDisk = markedSeqs(marks)

	// The workers did not feed — the scans hold every converted record —
	// because the feed must wait for the kinds pass and the classing over
	// all of them, so this is where the buffered records go.
	//
	// ponytail: records of every segment stay in memory until the kinds pass
	// has decided what the loss and forget records withhold, so the rebuild
	// peaks at about twice the builder's own buffer, which index/rebuild.go's
	// note already prices; upgrade to a two-pass header walk (asides first,
	// then a filtered scan) when J6's time-to-first-read profile shows the
	// peak or the open span mattering.
	//
	// decision: the feed is serial because the withhold set is global — a loss
	// record anywhere names a record anywhere — overturnable by a rebuilder
	// that can un-feed a sequence number. This amends the builder's own
	// concurrent-feeder note (index/rebuild.go): the builder still takes
	// concurrent feeders, and what it builds is order-independent, but this
	// caller cannot feed a segment's records before every aside has been
	// decided, whatever order the dispatch happened to scan in.
	byID := make([]int, len(scans))
	for i := range byID {
		byID[i] = i
	}
	slices.SortFunc(byID, func(a, c int) int { return cmp.Compare(scans[a].ID, scans[c].ID) })
	// The live hold marks the kinds pass folded, buffered beside the
	// records: each file's replay reads them at its prune, which keeps the
	// superseded pieces a mark covers and drops the rest the running
	// journal's durable lift would have (RFC 28 §3.1, RFC 1 §3.11).
	for _, h := range ks.Holds {
		if err := b.HoldMark(h.File, index.HoldMark{Tag: h.Tag, Cut: h.Cut, Version: h.Version}); err != nil {
			return rebuilt{}, kindResults{}, tails{}, err
		}
	}
	for _, st := range ks.Stamps {
		if err := b.Stamp(st.File, index.Stamp{Through: st.Through, Cut: st.Cut}); err != nil {
			return rebuilt{}, kindResults{}, tails{}, err
		}
	}
	filter := ks.newFeedFilter()
	for _, i := range byID {
		sc := &scans[i]
		for _, rec := range sc.Records {
			if ferr := filter.feed(rec, b.Feed); ferr != nil {
				// The refused record's error answers as the phase's other
				// refusals do: as the unreadable ranges when any range was
				// collected, otherwise as itself, the index discarded unbuilt.
				if len(rd.unread) > 0 && !isContextErr(ferr) {
					return rebuilt{}, kindResults{}, tails{}, &core.UnreadableRangesError{Ranges: slices.Clone(rd.unread)}
				}
				return rebuilt{}, kindResults{}, tails{}, ferr
			}
		}
		// UnreadRecords are noted after the segment's readable records. The
		// feed's bookkeeping is order-independent: notes sort by sequence at
		// replay, segment lists collect per segment, withheld numbers fold by
		// max, and ks.forget is folded before this loop; an unfed record
		// applies no effect, so the position changes no rule.
		for _, rec := range sc.UnreadRecords {
			if ferr := filter.feed(rec, nil); ferr != nil {
				return rebuilt{}, kindResults{}, tails{}, ferr
			}
		}
		// The aside headers charge their own slots beside the records the
		// feed charged, before the scan keeps only what the later phases
		// read — the header of an aside is the one placement its bytes have.
		filter.chargeAsides(sc)
		// The index buffer holds what the record said; the scan keeps only
		// what the later phases read, so a journal of millions of records
		// does not hold every converted record twice.
		sc.Records = nil
		sc.UnreadRecords = nil
	}

	kept := keptHome(tl)
	for _, rec := range filter.notes {
		if !kept(rec.Segment, int64(rec.At)) {
			continue
		}
		if nerr := b.Note(rec.Tag, rec.File, rec.Segment, rec.At, rec.Reach(), rec.Numbers); nerr != nil {
			return rebuilt{}, kindResults{}, tails{}, nerr
		}
	}
	for _, rec := range ks.LossRecs {
		if rec.File == (core.FileID{}) || rec.Tag == 0 {
			continue
		}
		// A loss record of a forgotten record keeps the file's failure owed
		// but claims no tag or range for the forgotten generation.
		if cut, ok := ks.forget[rec.Tag]; ok && rec.Named < cut {
			continue
		}
		if !kept(rec.Seg, rec.Loc.Off) || rec.Loc.Off < 0 || rec.Loc.Off > math.MaxUint32 {
			continue
		}
		if nerr := b.Note(rec.Tag, rec.File, rec.Seg, uint32(rec.Loc.Off), reclaim.Covered(rec), rec.Pair); nerr != nil {
			return rebuilt{}, kindResults{}, tails{}, nerr
		}
	}
	// Finish runs with every scan's records fed. The floor's epoch half is
	// refused before the claim takes it, so a refused floor builds nothing
	// and changes nothing, and the counters' error answers as the record's
	// own epoch refusal does.
	if err := b.Finish(floor); err != nil {
		return rebuilt{}, kindResults{}, tails{}, err
	}
	// The cuts the synced loss records carry apply over the finished index,
	// where their extent-marker discipline and the version raise below it
	// hold; the withheld records never reached it, so the cut is what drops
	// the older content the open still sees beneath a reported loss.
	if cerr := ks.applyCuts(ix); cerr != nil {
		return rebuilt{}, kindResults{}, tails{}, cerr
	}
	// The repoint reads the fates over the fed copies last: it moves the
	// pieces the collapse kept in a segment the open ends or saw fail, and
	// nothing before it changes where a fed copy sits.
	ks.repointCopies(ix, tl)
	ks.keepDuplicates()
	out := rebuilt{Index: ix, Counters: ctr, Scans: scans}
	resyncs := 0
	byCatalog := 0
	for _, sc := range out.Scans {
		if sc.Resynced {
			resyncs++
		}
		if sc.SealedByCatalog {
			byCatalog++
		}
	}
	out.ScanResyncs = resyncs
	out.ByCatalog = byCatalog
	tl.payloadKnown = ks.payloadKnown
	return out, ks.kindResults, tl, nil
}

// segmentGoneErr reports whether err is the answer of a segment that left
// the directory — its file gone or its id closed for reclamation — which
// the fold beside a running journal reads as a segment holding no facts.
// An open never meets one: the attach pass is its directory's only linker.
func segmentGoneErr(err error) bool {
	return err != nil && (errors.Is(err, segment.ErrSegmentGone) || errors.Is(err, fs.ErrNotExist))
}

// isContextErr reports a cancellation or a deadline, the errors a worker
// answers with when the dispatch was stopped under it.
func isContextErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// firstFailure picks the error that answers a phase in which segments may
// have failed together: a real failure outranks a cancellation — the
// cancellation a worker saw is usually the fallout of another's failure —
// and among failures of one class the lowest segment id wins, whatever
// order the segments were dispatched in or finished in. With no worker
// failure, a cancelled ctx answers as itself, for a dispatch it stopped
// before any worker saw it.
func firstFailure(ctx context.Context, own []SegmentInfo, errs []error) error {
	var real, cancelled error
	realID, cancelledID := core.SegmentID(0), core.SegmentID(0)
	for i, err := range errs {
		switch {
		case err == nil:
		case isContextErr(err):
			if cancelled == nil || own[i].ID < cancelledID {
				cancelled, cancelledID = err, own[i].ID
			}
		default:
			if real == nil || own[i].ID < realID {
				real, realID = err, own[i].ID
			}
		}
	}
	switch {
	case real != nil:
		return real
	case cancelled != nil:
		return cancelled
	}
	return ctx.Err()
}
