package datapath

import (
	"context"
	"errors"
	"fmt"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/readretry"
	"github.com/cubbit/dittofs/pkg/journal/internal/recovery"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// VerifyReport is what checking the index against the segments found: the
// live index's held and retained entries no record on the segments supports,
// the records the fold of the same segments holds that the live index
// lacks, the sealed segments whose footer did not verify, and the accounted
// footprint's mismatch against the sum the set's own segments make of it.
// Every row is a copy; nothing aliases the journal's state.
type VerifyReport struct {
	Unsupported map[core.FileID][]index.Entry
	Unindexed   []UnindexedRecord
	BadFooters  []core.SegmentID

	// FootprintMismatch is the accounted footprint minus the sum of the
	// segments' accounted sizes and every spare at the cap, in bytes; zero
	// when the two agree.
	FootprintMismatch int64
}

// UnindexedRecord is one record the fold of the segments holds — a write or
// a fill whose bytes won their byte range's precedence — that the live
// index holds no entry for.
type UnindexedRecord struct {
	File    core.FileID
	Extent  core.Extent
	Version core.Version
	Record  index.RecordAt
}

// Verify checks the index against the segments and reports what does not
// agree, mutation-free and without stopping the journal (RFC 1 §4.4). Repair
// is a separate, explicit action; this pass reports and repairs nothing, and
// touches none of the journal's own state — no unread marking, no durability
// answer, no liveness — only reading bytes a serving read could read beside
// it.
//
// The pass walks each live segment of the set once, record by record from the
// first record slot in rising offset order, reading every content record's
// payload whole — a header alone proves nothing about the bytes its checksum
// must cover — and reads the sealed segments' footers; the accounted
// footprint is judged from the set's own rows, beside the walk. The records
// the same segments fold into — the precedence answer the open rebuilds —
// are re-derived through the recovery fold over the segments alone and held
// against the index the journal serves: every held placement the fold holds
// that the live index lacks is reported, and no write in flight is ever one
// of them, each candidate being confirmed once more against the index at
// report time under the file's own lock.
//
// decision: the fold's retained pieces and removal markers are not required
// of the live index. Retention is injected at a rebuild by callers with
// snapshot-hold rules (index/rebuild.go's Retain decision), and the settle
// that drops a marker leaves no witness on disk, so the byte-fold cannot tell
// a settled marker or a superseded piece the journal dropped from one it
// lost: a requirement over them would report every settled removal. The
// held-content requirement is the half the disk can decide, and the half an
// edit from outside or a lost append breaks. Overturned by a settle or
// retention witness landing on disk, which each let the fold require the
// marker and retained halves too.
//
// decision: a failed read answers as itself and no record is judged by it —
// a read that fails is not a record that does not verify, and unreadable
// never counts as an unsupported claim. A device that cannot answer the pass
// fails it whole and the operator retries; nothing is reported of a range
// the bound did not clear.
//
// decision: the reclamation the journal runs beside the pass — a repack's
// copy, a retirement, a Forget — can leave a phantom row a report-time
// recheck does not clear when it lands wholly between the walk and the
// report: the row names a placement the index really lacked for a moment.
// The pass is an operator tool beside a journal whose writer it never
// blocks. Overturned by a walker that holds each file's lock across its
// records' own walks, which no read path would then starve for.
func (c *Core) Verify(ctx context.Context) (VerifyReport, error) {
	if c.Closed() {
		return VerifyReport{}, core.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return VerifyReport{}, err
	}

	var out VerifyReport
	rows := c.set.Snapshot()

	// The damaged rows, kept off the walk and the footer pass alike: their
	// loss events, counted ranges and suspect state are the journal's own
	// reports, and a footerless seal over a counted range is that range's
	// shape, not a footer that failed.
	_, damagedRows := c.dur.DamagedReport()
	damaged := make(map[core.SegmentID]bool, len(damagedRows))
	for _, d := range damagedRows {
		if !d.Retired {
			damaged[d.Segment] = true
		}
	}

	// One walk per segment: the records in rising offset order, every
	// content payload whole, indexed by their own offsets so a file's
	// entries — a journal of 10^7 of them — each answer by one lookup.
	walks := make(map[core.SegmentID]walk, len(rows))
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return VerifyReport{}, err
		}
		if damaged[row.ID] {
			continue
		}
		sc, err := c.verifySegment(ctx, row)
		if err != nil {
			return VerifyReport{}, err
		}
		walks[row.ID] = newWalk(sc)
	}
	if err := ctx.Err(); err != nil {
		return VerifyReport{}, err
	}

	if err := c.verifyEntries(ctx, walks, &out); err != nil {
		return VerifyReport{}, err
	}

	// The precedence fold over the same segments, against the live index.
	// Each segment's header is read first, so the fold's named set is the
	// open's own: the segments a successor names fold from their catalogs,
	// and only the unnamed ones — every stream's newest — answer by scan,
	// exactly as the open reads them.
	var folded []recovery.SegmentInfo
	for _, row := range rows {
		if damaged[row.ID] {
			continue
		}
		info := recovery.SegmentInfo{ID: row.ID}
		if h, herr := c.verifyHeader(ctx, row.ID); herr == nil {
			info.Header = h
		} else {
			info.Unverified = true
		}
		folded = append(folded, info)
	}
	fold, err := recovery.Fold(ctx, recovery.Deps{FS: c.fs, Clock: c.clock}, c.identity, folded, core.Version{}, c.dur.FailedForFold())
	if err != nil {
		return VerifyReport{}, err
	}
	c.verifyUnindexed(fold.Index, &out)

	// The sealed segments' footers.
	for _, row := range rows {
		if row.State != segment.Sealed || damaged[row.ID] {
			continue
		}
		if err := c.verifyFooter(ctx, row, &out); err != nil {
			return VerifyReport{}, err
		}
	}

	out.FootprintMismatch = c.footprint(rows)
	return out, nil
}

// verifyHeader reads one segment's own 48-byte header through the
// descriptor cache, for the fold's named set: the same read the open's
// attach pass makes. A header that does not verify — damage none of this
// journal's writes made since the open read it — folds the segment
// Unverified, the open's own word for a segment whose records must be read
// by their bytes alone.
func (c *Core) verifyHeader(ctx context.Context, id core.SegmentID) (format.SegmentHeader, error) {
	ref, err := c.cache.Acquire(id)
	if err != nil {
		return format.SegmentHeader{}, err
	}
	defer ref.Release()

	b := make([]byte, format.SegmentHeaderSize)
	if _, err = readretry.Do(ctx, c.clock, readretry.Attempts, func() error {
		var rerr error
		_, rerr = ref.ReadAt(b, 0)
		return rerr
	}); err != nil {
		return format.SegmentHeader{}, err
	}
	return format.DecodeSegmentHeader(b, c.identity)
}

// verifySegment reads one segment whole once: its records from the first
// record slot in rising offset order, each content record's payload verified
// by the walk itself. Each read goes through the descriptor cache — the open
// descriptors stay bounded by the very budget the journal's own reads take —
// and through the open's own retry bound; a read no attempt cleared fails
// the pass as itself, judging nothing.
//
// decision: the walk reads through the cache's references and never the
// streams, so it takes no stream lock and blocks no writer; a segment the
// pass reads is held open by its reference alone and released before the
// next segment's walk begins, one at a time.
func (c *Core) verifySegment(ctx context.Context, row segment.Row) (format.Scan, error) {
	ref, err := c.cache.Acquire(row.ID)
	if err != nil {
		return format.Scan{}, fmt.Errorf("datapath: verify: segment %d: %w", row.ID, err)
	}
	defer ref.Release()

	size, err := ref.Size()
	if err != nil {
		return format.Scan{}, fmt.Errorf("datapath: verify: segment %d: %w", row.ID, err)
	}
	sc, werr := format.ScanSegment(refReader{c: c, ctx: ctx, ref: ref}, size, c.identity, row.ID)
	if werr != nil {
		// A stop the format itself made still answers what it attached, but
		// no walk of a segment this read could not finish may judge the
		// records past the stop, so the pass fails rather than reporting on
		// a half-walk: no scan error is judged less than a failure, and a
		// partial answer that served the pass's other checks would change
		// what the report means by a walk that read the segment.
		return format.Scan{}, fmt.Errorf("datapath: verify: segment %d: %w", row.ID, werr)
	}
	return sc, nil
}

// refReader adapts one segment reference to the walk's reads, taking each
// through the open's retry bound.
type refReader struct {
	c   *Core
	ctx context.Context
	ref segment.Ref
}

// ReadAt reads the segment's bytes at off under the same bound the open's
// reads take. A failure answers as itself, and io.EOF as io.EOF — the walk
// names a short read by its own reach, not by the buffer it asked for.
func (r refReader) ReadAt(p []byte, off int64) (int, error) {
	var (
		n   int
		err error
	)
	_, err = readretry.Do(r.ctx, r.c.clock, readretry.Attempts, func() error {
		var rerr error
		n, rerr = r.ref.ReadAt(p, off)
		return rerr
	})
	return n, err
}

// verifyEntries compares every held and retained entry the live index claims
// against the walk's records: each entry's record must sit among the
// attached, payload-verified records of its segment at the entry's own
// offset, with the columns the entry names matching the record's header —
// kind, file, version, and the entry's extent within the record's own. An
// entry whose record is absent, refused for its body, or covered by a range
// the walk could attach nothing at, or whose header disagrees with what the
// index claims of it, is unsupported by the segments that hold it.
//
// Each candidate is confirmed once more against the index at report time
// under the file's own lock, so a write that landed between the walk and the
// report is never named: whichever raced moved or dropped the entry by the
// time this read answers.
func (c *Core) verifyEntries(ctx context.Context, walks map[core.SegmentID]walk, out *VerifyReport) error {
	for id, es := range c.index.InspectAll() {
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, e := range es {
			if e.Kind != index.EntryHeld && e.Kind != index.EntryRetained {
				continue
			}
			w, walked := walks[e.Record.Segment]
			h, at, refused := w.record(e.Record.Offset)
			switch {
			case !walked, !at, refused, !entrySupported(id, e, h):
				if c.entryStillClaims(id, e) {
					out.appendUnsupported(id, e)
				}
			}
		}
	}
	return nil
}

// walk is one segment's walk, indexed: the records the scan attached by
// their own offsets, and the offsets of those it refused for their bodies.
type walk struct {
	attached map[int64]format.RecordHeader
	refused  map[int64]bool
}

// newWalk indexes one scan's answer.
func newWalk(sc format.Scan) walk {
	w := walk{
		attached: make(map[int64]format.RecordHeader, len(sc.Records)),
		refused:  make(map[int64]bool, len(sc.Refused)),
	}
	for _, r := range sc.Records {
		w.attached[r.Header.Offset] = r.Header
	}
	for _, r := range sc.Refused {
		w.refused[r.Offset] = true
	}
	return w
}

// record answers the header the walk attached at off, whether one did, and
// whether the walk refused a record there for its body.
func (w walk) record(off uint32) (format.RecordHeader, bool, bool) {
	h, at := w.attached[int64(off)]
	return h, at, w.refused[int64(off)]
}

// appendUnsupported records e as an unsupported claim of id.
func (r *VerifyReport) appendUnsupported(id core.FileID, e index.Entry) {
	if r.Unsupported == nil {
		r.Unsupported = make(map[core.FileID][]index.Entry)
	}
	r.Unsupported[id] = append(r.Unsupported[id], e)
}

// entrySupported judges the record's header against the index entry it must
// back: same file, same version, a kind the entry's own kind can sit on — a
// write backs a held piece or a retained one, a fill a held piece — and the
// entry's extent inside the record's own. The entry names its file only by
// where it sits in the index's per-file map; the walk's header carries the
// file's own id, so the check is the same one a serving read's header match
// makes against the pieces it was sent for.
func entrySupported(id core.FileID, e index.Entry, h format.RecordHeader) bool {
	if h.File != id {
		return false
	}
	if e.Version != h.Version {
		return false
	}
	switch {
	case h.Kind == format.KindWrite && (e.Kind == index.EntryHeld || e.Kind == index.EntryRetained):
		return extentWithin(e.Extent, h.Extent)
	case h.Kind == format.KindFill && e.Kind == index.EntryHeld:
		return extentWithin(e.Extent, h.Extent)
	}
	return false
}

// extentWithin reports whether inner sits inside outer.
func extentWithin(inner, outer core.Extent) bool {
	return outer.Off <= inner.Off && inner.Off+inner.Len <= outer.Off+outer.Len
}

// entryStillClaims re-reads the file's entries at report time and reports
// whether the entry the walk judged unsupported is still claimed word for
// word.
func (c *Core) entryStillClaims(id core.FileID, e index.Entry) bool {
	for _, cur := range c.index.FileEntries(id) {
		if cur.Kind == e.Kind && cur.Extent == e.Extent && cur.Version == e.Version &&
			cur.Record == e.Record && cur.Skip == e.Skip {
			return true
		}
	}
	return false
}

// verifyUnindexed reports every held placement the fold of the segments
// holds that the live index lacks, each candidate confirmed against the index
// once more at report time: a write whose publish raced the walk is published
// by the time the lookup answers under the file's lock, and a placement
// looks agreeing whether it is served from another copy of the same record.
func (c *Core) verifyUnindexed(folded *index.Index, out *VerifyReport) {
	for id, es := range folded.InspectAll() {
		for _, e := range es {
			if e.Kind != index.EntryHeld {
				continue
			}
			if p, ok := c.index.Lookup(id, e.Extent.Off); ok &&
				p.Extent.Off <= e.Extent.Off && e.Extent.Off < p.Extent.Off+p.Extent.Len &&
				p.Version == e.Version {
				continue
			}
			out.Unindexed = append(out.Unindexed, UnindexedRecord{
				File: id, Extent: e.Extent, Version: e.Version, Record: e.Record,
			})
		}
	}
}

// verifyFooter reads one sealed segment's footer through the descriptor cache
// at its file's true size and names the segment when no footer verifies: the
// format answers every footer that does not verify — an unreadable trailer,
// a checksum that fails, an entry that does not tile — by wrapping its one
// ErrNoFooter, the word this report takes, for the footer is an accelerator
// and every way of not having a usable one is one answer. Any other error —
// a read the bound did not clear, a cancellation — fails the pass as
// itself: no byte a device would not hand over names a footer.
//
// decision: a segment the durability layer reports damaged is never asked
// for a footer (the walk and the fold skip it alike), so the open's own
// footerless seal over a counted range is not reported here; the damage
// report owns its story.
func (c *Core) verifyFooter(ctx context.Context, row segment.Row, out *VerifyReport) error {
	ref, err := c.cache.Acquire(row.ID)
	if err != nil {
		return fmt.Errorf("datapath: verify: segment %d: %w", row.ID, err)
	}
	defer ref.Release()

	size, err := ref.Size()
	if err != nil {
		return fmt.Errorf("datapath: verify: segment %d: %w", row.ID, err)
	}
	_, ferr := format.ReadFooter(refReader{c: c, ctx: ctx, ref: ref}, size, c.identity, row.ID)
	switch {
	case ferr == nil:
		return nil
	case errors.Is(ferr, format.ErrNoFooter):
		out.BadFooters = append(out.BadFooters, row.ID)
		return nil
	default:
		return fmt.Errorf("datapath: verify: segment %d: %w", row.ID, ferr)
	}
}

// footprint answers the accounted footprint's mismatch against the sum the
// set's own segments and spares make of it — every segment's accounted size
// and every spare at the cap, the sum segment/set.go's own Check walks. No
// storage is read: the figure is the drift of the journal's own accounting,
// judged from the same rows Stats reads.
func (c *Core) footprint(rows []segment.Row) int64 {
	var sum int64
	for _, row := range rows {
		sum += row.Size
	}
	ctr := c.set.Counters()
	sum += ctr.Spares * c.set.Cap()
	return ctr.UsedBytes - sum
}
