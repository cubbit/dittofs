package datapath

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/readretry"
	"github.com/cubbit/dittofs/pkg/journal/internal/recovery"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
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
// index holds no held or retained entry for.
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
// The pass walks each live segment of the set once, record by record from
// the first record slot in rising offset order, reading every content
// record's payload whole — a header alone proves nothing about the bytes
// its checksum must cover — and reads the sealed segments' footers; the
// accounted footprint is judged from the set's own rows under one hold,
// beside the walk. The records the same segments fold into — the precedence
// answer the open rebuilds — are re-derived through the recovery fold over
// the segments alone, reading through the journal's own descriptor cache,
// and held against the index the journal serves: every held placement the
// fold holds that the live index neither holds nor retains is reported.
//
// Beside a concurrent writer the report stays empty and the pass does not
// fail. Three rules make that so. A placement the walk did not cover — a
// write that landed after its segment was walked, a repack that moved the
// entry into a segment the pass never listed — is checked once more at
// report time, one whole record read at the entry's current place. A fold
// expectation is agreeing wherever the live index holds or retains the
// same bytes at the same or a newer version, so an overwrite landing
// mid-pass is the agreement it is. And a segment that left the set while
// the pass ran — retired, recycled — contributes nothing anywhere: its
// records moved with it, and the index that moved them is the same one the
// report reads.
//
// decision: the fold's retained pieces and removal markers are not required
// of the live index. Retention is injected at a rebuild by callers with
// snapshot-hold rules (index/rebuild.go's Retain decision), and the settle
// that drops a marker leaves no witness on disk, so the byte-fold cannot
// tell a settled marker or a retained piece the journal dropped from one it
// lost: a requirement over them would report every settled removal. The
// held-content requirement is the half the disk can decide, and the half an
// edit from outside or a lost append breaks. Overturned by recovery
// feeding Rebuilder.Retain from the hold and unhold records — 9b's T9.17,
// whose owner that landing names — at which point the fold derives
// retention and requires the marker and retained halves too.
//
// decision: a read the bound did not clear fails nothing here and names
// nothing. A record no read could return is not a record that does not
// verify, and a segment the journal already holds suspect — an unread
// record of its (RFC 28 §3.3) — is skipped whole: its extents stay claimed,
// its user owes the journal's own unread handling a read that returns, the
// largest class this rule subsumes being a record the open held unread and
// every one it holds after. A candidate whose report-time check meets such a
// fault is dropped, not named and not failed: the operator retries the pass,
// as the journal retries the read. A fresh fault that hits a segment no
// rule holds — a walk or a fold read of a healthy segment, a size, a footer
// — still fails the pass, for a device that answers nothing answers no
// report either. Overturned by a ruling that Verify must return a partial
// report over device faults rather than the error.
//
// decision: the footprint is not compared against the storage the files
// occupy. The bytes on disk are named by a different rulebook — allocation
// grades that leave extents unwritten, spares the platform sizes its own
// way, a truncation whose sync is still in flight — and the accounting
// check of RFC 1 §9.7 is the set's own figure against its own rows, which
// is what FootprintMismatch walks under the one hold of the set's mutex,
// so a rotation or a refill a pass spans never reads as drift. Overturned
// by an operator whose request names the on-disk byte figure, which needs
// what the platform reports, not the set.
func (c *Core) Verify(ctx context.Context) (VerifyReport, error) {
	if c.Closed() {
		return VerifyReport{}, core.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return VerifyReport{}, err
	}

	var out VerifyReport
	rows := c.set.Snapshot()

	// The rows the journal itself already owns an answer for: the damaged —
	// their loss events, counted ranges and the open's own footerless seal
	// are their story, and re-reading them would re-judge bytes the journal
	// has already judged — and the suspect, whose unread record owes this
	// pass no verdict it does not have.
	//
	// A segment retired while the pass runs answers gone at its first read
	// (segmentGone below) and drops out of every half the same way.
	_, damagedRows := c.dur.DamagedReport()
	skip := make(map[core.SegmentID]bool, len(damagedRows))
	for _, d := range damagedRows {
		skip[d.Segment] = true
	}

	// One walk per segment: the records in rising offset order, every
	// content payload whole, indexed by their own offsets so a file's
	// entries — a journal of 10^7 of them — each answer by one lookup.
	walks := make(map[core.SegmentID]walk, len(rows))
	folded := make([]recovery.SegmentInfo, 0, len(rows))
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return VerifyReport{}, err
		}
		if c.unread.Suspect(row.ID) || skip[row.ID] {
			// A segment the journal holds suspect — an unread record of
			// its — is skipped whole (the unread rule above), and so is
			// a damaged one (the damage report's own story); neither
			// walk, fold, footer nor footprint row of it is drawn, for
			// the pass has no verdict over bytes the journal already
			// answers for.
			continue
		}
		sc, werr := c.verifySegment(ctx, row)
		switch {
		case werr == nil:
			walks[row.ID] = newWalk(sc)
		case segmentGone(werr):
			// The segment left while its records were read; its rows
			// answer gone everywhere below, by the same class.
		default:
			// A read the bound did not clear over a healthy segment, or
			// a scan's own stop over damage the bytes hold: either way a
			// walk the pass cannot stand behind nor half-report — no
			// partial answer may serve the checks its records would
			// reach. The error answers as itself.
			return VerifyReport{}, werr
		}
		info := recovery.SegmentInfo{ID: row.ID}
		h, herr := c.verifyHeader(ctx, row.ID)
		switch {
		case herr == nil:
			info.Header = h
		case segmentGone(herr):
			continue // its records moved with it
		case isCtxErr(herr):
			return VerifyReport{}, herr
		case wasDecode(herr):
			info.Unverified = true // the fold judges its records by bytes alone
		default:
			// A read the bound did not clear answers as itself — a
			// header that would not decode is never that, by wasDecode.
			return VerifyReport{}, herr
		}
		folded = append(folded, info)
	}
	if len(folded) > 0 {
		fold, err := recovery.Fold(ctx, recovery.Deps{FS: cacheFS{c: c}, Clock: c.clock}, c.identity, folded, core.Version{}, c.dur.FailedForFold())
		if err != nil {
			return VerifyReport{}, err
		}
		c.verifyUnindexed(fold.Index, &out)
	}

	if err := c.verifyEntries(ctx, walks, &out); err != nil {
		return VerifyReport{}, err
	}

	// The sealed segments' footers, over the same snapshot of rows a
	// segment gone from answers for skips cleanly.
	for _, row := range rows {
		if row.State != segment.Sealed || skip[row.ID] || c.unread.Suspect(row.ID) {
			continue
		}
		switch err := c.verifyFooter(ctx, row.ID, &out); {
		case err == nil:
		case segmentGone(err):
			continue
		default:
			return VerifyReport{}, err
		}
	}

	out.FootprintMismatch = c.set.FootprintMismatch()
	return out, nil
}

// verifySegment reads one segment whole once: its records from the first
// record slot in rising offset order, each content record's payload
// verified by the walk itself. Each read takes its own reference from the
// descriptor cache — the open descriptors stay bounded by the very budget
// the journal's own reads take, and no reference outlives the read it was
// taken for, so a retirement the pass competes with waits on nothing a
// walk holds — and goes through the open's own retry bound.
func (c *Core) verifySegment(ctx context.Context, row segment.Row) (format.Scan, error) {
	size, err := c.segmentSize(ctx, row.ID)
	if err != nil {
		return format.Scan{}, err
	}
	sc, werr := format.ScanSegment(refReader{c: c, ctx: ctx, id: row.ID}, size, c.identity, row.ID)
	if werr != nil {
		// A stop the format itself made still answers what it attached, but
		// no walk of a segment this read could not finish may judge the
		// records past the stop, so the segment answers as an error, never
		// as a half-walk: a partial answer that served the pass's other
		// checks would change what the report means by a walk that read
		// the segment.
		return format.Scan{}, werr
	}
	return sc, nil
}

// refReader reads one segment through the descriptor cache, a reference per
// read, under the open's retry bound.
type refReader struct {
	c   *Core
	ctx context.Context
	id  core.SegmentID
}

// ReadAt reads the segment's bytes at off under the same bound the open's
// reads take, one reference for the read. A failure answers as itself, and
// io.EOF as io.EOF — the format names a short read by its own reach, never
// by the buffer it asked for.
func (r refReader) ReadAt(p []byte, off int64) (int, error) {
	var (
		n   int
		err error
	)
	_, err = readretry.Do(r.ctx, r.c.clock, readretry.Attempts, func() error {
		ref, aerr := r.c.cache.Acquire(r.id)
		if aerr != nil {
			return aerr
		}
		var rerr error
		n, rerr = ref.ReadAt(p, off)
		ref.Release()
		return rerr
	})
	return n, err
}

// segmentSize answers the segment's file size through the cache, one
// reference for the read.
func (c *Core) segmentSize(ctx context.Context, id core.SegmentID) (int64, error) {
	var size int64
	_, err := readretry.Do(ctx, c.clock, readretry.Attempts, func() error {
		ref, aerr := c.cache.Acquire(id)
		if aerr != nil {
			return aerr
		}
		var serr error
		size, serr = ref.Size()
		ref.Release()
		return serr
	})
	return size, err
}

// cacheFS routes the recovery fold's opens through the journal's own
// descriptor cache: the reader the fold runs holds one handle at a time, so
// the pass never takes a descriptor of its own beside the journal's. A
// segment that left the set answers ErrSegmentGone from its first open,
// which the fold's caller has already answered for by the list it hands.
//
// decision: the fold may open one more descriptor than the readers the
// journal itself holds open, for the one handle the recovery reader caches
// between its reads. That one is the same exception the journal's own
// recovery open makes, and the budget the cache enforces is beside it.
// Overturned by a fold whose reads go through the cache's references
// instead of its own handles, which recovery's reader would take as its
// own seam.
type cacheFS struct{ c *Core }

// Open opens name through the cache when it names a segment, and through
// the journal's storage for anything else.
func (s cacheFS) Open(name string) (storage.File, error) {
	kind, id := format.ClassifyName(name)
	if kind != format.NameSegment {
		return s.c.fs.Open(name)
	}
	ref, err := s.c.cache.Acquire(id)
	if err != nil {
		return nil, err
	}
	return cacheFile{ref: ref, name: name}, nil
}

// Create answers the journal's own storage: the fold creates nothing, so
// no caller reaches this but the interface's shape.
func (s cacheFS) Create(name string) (storage.File, error) { return s.c.fs.Create(name) }

// Rename answers the journal's own storage: the fold renames nothing.
func (s cacheFS) Rename(old, new string) error { return s.c.fs.Rename(old, new) }

// Remove answers the journal's own storage: the fold removes nothing.
func (s cacheFS) Remove(name string) error { return s.c.fs.Remove(name) }

// List answers the journal's own storage: the fold lists nothing.
func (s cacheFS) List() ([]string, error) { return s.c.fs.List() }

// SyncDir answers the journal's own storage: the fold syncs nothing.
func (s cacheFS) SyncDir() error { return s.c.fs.SyncDir() }

// cacheFile is one held segment reference as the fold's storage.File: a
// read-only view of the segment, whose Close releases the reference. Every
// write-through method answers a refusal that names the caller, so a fold
// that ever reached for one fails its own rule — the fold mutates nothing
// — rather than the journal it reads.
type cacheFile struct {
	ref  segment.Ref
	name string
}

// Name answers the file's own name, as its storage would.
func (f cacheFile) Name() string { return f.name }

// ReadAt reads through the reference's descriptor.
func (f cacheFile) ReadAt(p []byte, off int64) (int, error) { return f.ref.ReadAt(p, off) }

// ReadAtDirect reads the device's own bytes, as the reference's does.
func (f cacheFile) ReadAtDirect(p []byte, off int64) (int, error) { return f.ref.ReadAtDirect(p, off) }

// Size answers the segment file's size.
func (f cacheFile) Size() (int64, error) { return f.ref.Size() }

// Close releases the reference the file was opened with.
func (f cacheFile) Close() error {
	f.ref.Release()
	return nil
}

// WriteAt answers nothing: the fold writes nowhere.
func (f cacheFile) WriteAt(_ []byte, _ int64) (int, error) {
	return 0, errors.New("datapath: the fold's file view writes nothing")
}

// Allocate answers nothing: the fold writes nowhere.
func (f cacheFile) Allocate(_, _ int64) error {
	return errors.New("datapath: the fold's file view writes nothing")
}

// Sync answers nothing: the fold writes nowhere.
func (f cacheFile) Sync() error { return errors.New("datapath: the fold's file view writes nothing") }

// Truncate answers nothing: the fold writes nowhere.
func (f cacheFile) Truncate(_ int64) error {
	return errors.New("datapath: the fold's file view writes nothing")
}

// verifyHeader reads one segment's own 48-byte header through the
// descriptor cache, for the fold's named set: the same read the open's
// attach pass makes. A header that does not decode — damage no write of
// this journal made since the open read it — answers with the format's own
// damages, and the caller folds the segment Unverified, the open's word
// for a segment whose records are judged by their bytes alone; a read that
// did not answer is never that, and answers as the pass's own error.
func (c *Core) verifyHeader(ctx context.Context, id core.SegmentID) (format.SegmentHeader, error) {
	b := make([]byte, format.SegmentHeaderSize)
	if _, err := readretry.Do(ctx, c.clock, readretry.Attempts, func() error {
		ref, aerr := c.cache.Acquire(id)
		if aerr != nil {
			return aerr
		}
		var rerr error
		_, rerr = ref.ReadAt(b, 0)
		ref.Release()
		return rerr
	}); err != nil {
		return format.SegmentHeader{}, err
	}
	return format.DecodeSegmentHeader(b, c.identity)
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
// A placement the walk did not cover is checked once more at report time —
// one whole record read at the entry's current place — so a write that
// landed after its segment was walked, or a repack that moved the entry
// after the rows were listed, is never named. A candidate confirmed
// unsupported is confirmed against the index one last time, under the
// file's own lock: whichever raced moved or dropped the entry by the time
// that read answers, and only an entry still claimed word for word is
// reported.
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
			if walked {
				if at || refused {
					// The walk covered the place: its own verdict over
					// the record that sits there — the body it refused, or
					// the columns that disagree. A candidate still claimed
					// word for word at report time, under the file's own
					// lock, is the disagreement the report names.
					if (refused || !entrySupported(id, e, h)) && c.entryStillClaims(id, e) {
						out.appendUnsupported(id, e)
					}
					continue
				}
				// The walk covered this segment but not this place: the
				// write landed after the walk's snapshot. The report-time
				// read below answers it like any other late write.
			}
			// The walk did not cover the place: the entry moved to a segment
			// the pass never listed. One whole record, read now at the
			// entry's current place, answers.
			supported, err := c.verifyOneRecord(ctx, id, e)
			switch {
			case err == nil && supported:
				// The entry moved onto a record the pass has now verified:
				// the agreement a late write or a copy is.
			case err == nil && !supported && c.entryStillClaims(id, e):
				out.appendUnsupported(id, e)
			case err != nil && segmentGone(err):
				// The entry's segment left the set: the index that moved
				// it is the one this report reads.
			case err != nil && !c.holdsSuspect(e.Record.Segment):
				return err
			default:
				// A read the bound did not clear over a segment the
				// journal holds suspect names nothing — the unread rule
				// above — and the operator retries, as the journal
				// retries the read.
			}
		}
	}
	return nil
}

// verifyOneRecord reads the one record the entry claims, whole, at its
// current place, through the descriptor cache, and answers whether the
// record supports the entry. A segment that answers gone reports the
// reclamation; a read the bound did not clear answers as itself, for the
// caller to drop or fail by its own rule — no verdict is drawn over bytes
// nobody returned.
func (c *Core) verifyOneRecord(ctx context.Context, id core.FileID, e index.Entry) (bool, error) {
	head := make([]byte, format.RecordHeaderSize)
	if _, err := readretry.Do(ctx, c.clock, readretry.Attempts, func() error {
		ref, aerr := c.cache.Acquire(e.Record.Segment)
		if aerr != nil {
			return aerr
		}
		var rerr error
		_, rerr = ref.ReadAt(head, int64(e.Record.Offset))
		ref.Release()
		return rerr
	}); err != nil {
		return false, err
	}
	h, derr := format.DecodeRecordHeader(head, c.identity, e.Record.Segment, int64(e.Record.Offset))
	if derr != nil || !entrySupported(id, e, h) {
		// No header decodes at the place the index names, or the record
		// there is another's: unsupported either way, over bytes the walk
		// of the place itself would refuse the same way.
		return false, nil
	}
	whole := make([]byte, format.RecordHeaderSize+h.BodySize())
	if _, err := readretry.Do(ctx, c.clock, readretry.Attempts, func() error {
		ref, aerr := c.cache.Acquire(e.Record.Segment)
		if aerr != nil {
			return aerr
		}
		var rerr error
		_, rerr = ref.ReadAt(whole, int64(e.Record.Offset))
		ref.Release()
		return rerr
	}); err != nil {
		return false, err
	}
	if _, verr := format.VerifyRecordBody(whole[format.RecordHeaderSize:], c.identity, h); verr != nil {
		return false, nil // the payload fails its checksum: unsupported
	}
	return true, nil
}

// holdsSuspect reports whether the journal holds the segment suspect — its
// rows the journal's own, read as any Segments call reads them.
func (c *Core) holdsSuspect(id core.SegmentID) bool {
	return c.unread.Suspect(id)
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

// verifyUnindexed reports every placement the fold of the segments holds
// that the live index neither holds nor retains: each fold expectation is
// agreeing wherever the live index covers its bytes with a held piece of
// at least its version or a retained one, so an overwrite landing mid-pass
// is the agreement it is, however the two indexes split the boundaries; a
// placement whose bytes the live index covers with nothing reports as the
// record it is. The comparison runs per expectation against the live
// index, whose file lock serializes it with whatever raced, so a placement
// published between the fold and this read is the agreement it holds too.
func (c *Core) verifyUnindexed(folded *index.Index, out *VerifyReport) {
	for id, es := range folded.InspectAll() {
		for _, e := range es {
			if e.Kind != index.EntryHeld {
				continue
			}
			placed, missing := c.index.Span(id, e.Extent)
			if placedCovered(placed, missing, c.index.Retained(id), e.Version) {
				continue
			}
			out.Unindexed = append(out.Unindexed, UnindexedRecord{
				File: id, Extent: e.Extent, Version: e.Version, Record: e.Record,
			})
		}
	}
}

// placedCovered answers whether the live index agrees with the fold over every
// byte of the expectation: a held piece must be as new as the fold's answer
// over the bytes it serves, and a run no held piece covers falls to the
// retained pieces, which hold the superseded content the journal keeps
// until its superseder's sync. An overwrite the writer landed between the
// two passes is the agreement its newer version makes; a split boundary
// names nothing, for the pieces the two indexes answer by cover byte by
// byte.
func placedCovered(placed []index.Placed, missing []core.Extent, retained []index.Retained, v core.Version) bool {
	for _, p := range placed {
		if p.Version.Compare(v) < 0 {
			return false // the index serves older content over the expectation
		}
	}
	for _, m := range missing {
		if !retainedCovers(m, retained, v) {
			return false // no held or retained piece keeps these bytes
		}
	}
	return true
}

// retainedCovers reports whether the retained pieces of version at least v
// cover the run m whole, merged so overlapping pieces never count a byte
// twice.
func retainedCovers(m core.Extent, retained []index.Retained, v core.Version) bool {
	var parts []core.Extent
	for _, r := range retained {
		if r.Version.Compare(v) < 0 {
			continue
		}
		if o, ok := overlap(m, r.Extent); ok {
			parts = append(parts, o)
		}
	}
	if len(parts) == 0 {
		return false
	}
	slices.SortFunc(parts, func(a, b core.Extent) int { return cmpInt64(a.Off, b.Off) })
	var cover int64
	cur := parts[0]
	for _, p := range parts[1:] {
		if p.Off <= cur.Off+cur.Len {
			if e := p.Off + p.Len; e > cur.Off+cur.Len {
				cur.Len = e - cur.Off
			}
			continue
		}
		cover += cur.Len
		cur = p
	}
	cover += cur.Len
	return cover >= m.Len
}

// overlap answers the overlap of a and b, and whether they overlap at all.
func overlap(a, b core.Extent) (core.Extent, bool) {
	start := max(a.Off, b.Off)
	end := min(a.Off+a.Len, b.Off+b.Len)
	if end <= start {
		return core.Extent{}, false
	}
	return core.Extent{Off: start, Len: end - start}, true
}

// cmpInt64 orders two numbers, for the sort above's reader.
func cmpInt64(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// verifyFooter reads one sealed segment's footer through the descriptor cache
// at its file's true size and names the segment when no footer verifies: the
// format answers every footer that does not verify — an unreadable trailer,
// a checksum that fails, an entry that does not tile — by wrapping its one
// ErrNoFooter, the word this report takes, for the footer is an accelerator
// and every way of not having a usable one is one answer. Any other error —
// a read the bound did not clear, a cancellation, a segment gone — answers
// as itself for the caller to drop the segment by.
//
// decision: a segment the durability layer reports damaged, or one the
// journal holds suspect, is never asked for a footer (the walk and the fold
// skip it alike), so the open's own footerless seal over a counted range is
// not reported here; the damage report owns its story.
func (c *Core) verifyFooter(ctx context.Context, id core.SegmentID, out *VerifyReport) error {
	size, err := c.segmentSize(ctx, id)
	if err != nil {
		return err
	}
	_, ferr := format.ReadFooter(refReader{c: c, ctx: ctx, id: id}, size, c.identity, id)
	switch {
	case ferr == nil:
		return nil
	case errors.Is(ferr, format.ErrNoFooter):
		out.BadFooters = append(out.BadFooters, id)
		return nil
	default:
		return fmt.Errorf("datapath: verify: segment %d: %w", id, ferr)
	}
}

// wasDecode reports whether the error is the format's own word for bytes
// that came back wrong, rather than for a read that did not answer: a
// segment-header or record-header decode's damages, the foreign and the
// unknown-version refusals.
func wasDecode(err error) bool {
	return errors.Is(err, format.ErrDamaged) || errors.Is(err, format.ErrForeign) ||
		errors.Is(err, format.ErrUnknownVersion) || errors.Is(err, format.ErrNoFooter)
}
