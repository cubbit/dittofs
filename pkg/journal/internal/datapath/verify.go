package datapath

import (
	"cmp"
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

	// UnindexedWithheld says the Unindexed half was not drawn, and an
	// empty Unindexed list is not this pass's clean bill: a pass that met
	// reclamation, or one whose fold could not read an aside record whole,
	// holds the index-vs-fold comparison back, for the answer it would draw
	// names placements the journal rightly lacks. The other halves stand;
	// the operator retries for the withheld one.
	UnindexedWithheld bool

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
// fold holds that the live index neither holds nor retains is reported —
// unless the pass withheld the half (UnindexedWithheld), which a
// reclamation it races or an aside its fold could not read whole makes it
// do.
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
// feeding Rebuilder.Retain from the hold and unhold records — the change
// that has recovery derive what the snapshot holds, and whose owner that
// landing names — at which point the fold requires the marker and
// retained halves too.
//
// decision: a descriptor the cache refuses answers ErrNoDescriptor, and
// the pass fails on it as itself wherever it is met: the walk's whole
// segment fails the pass; a candidate's report-time read fails the pass;
// the fold's open of the segment fails the pass; and a fold aside's or
// clone target's body read fails the pass like the fold's open — the
// hold sites pass the refusal up, never holding it, and nothing the fold
// reads turns it into a withheld half. All four are one rule: no budget
// refusal turns into a verdict, and none is collected as a device range.
// Overturned by a ruling that an operator pass waits on the budget
// instead of failing, if a run on a loaded box ever shows it starved.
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
	// The forget epoch, read around the Unindexed comparison: a forget
	// drops the live index's entries before the set's per-tag figures
	// release them, and a comparison whose two reads straddled that window
	// holds records the forget dropped — reported as placements the index
	// lacks, by a pass that raced a caller whose whole meaning is dropping
	// them. The epoch moving names the race, whoever won it; a forgotten
	// tag's records stay charged until the figure release, so a pass over
	// the window reaches the comparison and needs the epoch to tell it a
	// forget, not the journal, is why the index answers thin.
	epoch := c.forgetEpoch.Load()
	rows := c.set.Snapshot()
	if c.afterVerifyListing != nil {
		c.afterVerifyListing()
	}
	// The rows, re-read after the comparison the same way the epoch is: a
	// segment whose row joined the set after the listing is the shape
	// this catches — its records arrived while the pass walked, so the
	// listing that fed the fold never named them, and a carry that landed
	// there dropped the cancellation it carried from the fold's answer.
	// A retirement moves its row out only after its unlink, which lags
	// the fold's own gone answer — the row's disappearance is the same
	// movement read from the other end. The pass withdraws the half
	// whenever the rows moved, whatever moved them — a roll and a seal
	// among them — because each is a record the listing never named; the
	// over-withhold it makes on a busy journal is the gate's accepted
	// cost, the half visible by design (UnindexedWithheld).
	setMoved := func() bool {
		if c.testSetMoved != nil {
			return c.testSetMoved()
		}
		after := c.set.Snapshot()
		return !slices.EqualFunc(rows, after, func(a, b segment.Row) bool { return a.ID == b.ID && a.State == b.State })
	}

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
			// its — is skipped whole (the unread rule above), and so is a
			// damaged one (the damage report's own story): neither its
			// walk, its fold, nor its footer is drawn, for the pass has
			// no verdict over bytes the journal already answers for. Its
			// accounted size still enters the footprint sum, exactly as
			// the set's own Check counts it — a skipped row is not an
			// unaccounted one.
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
		// decision: no Unindexed half is drawn from a pass that met
		// reclamation or an aside it could not read whole. The fold's
		// withhold set is global — a loss or forget record anywhere cancels
		// records everywhere — and reclamation carries those header-only
		// records to new places before retiring their old homes, so a
		// carry landing in a segment the fold never listed drops the
		// cancel and feeds cancelled records as held; a loss whose body
		// read the device refused withholds the cancellation the same way.
		// A diff over such a pass reports records the journal rightly
		// lacks, so the half is held back and the report says it was. The
		// other halves stand — the Unsupported and footer rows are
		// anchored each at a place the walk read whole — and the
		// operator's next pass over a quieter journal draws the half back.
		// Overturned by a carry that leaves its loss or forget record at
		// a place the fold's own listing still names, which no withholder
		// hides.
		if fold.Gone || fold.Held {
			out.UnindexedWithheld = true
		} else {
			c.verifyUnindexed(fold.Rebuilt.Index, &out)
			if c.forgetEpoch.Load() != epoch || setMoved() {
				// A forget or a retirement raced the comparison: the rows
				// the window drew are the racing caller's own doing, and
				// the half holds back rather than name them.
				out.Unindexed = nil
				out.UnindexedWithheld = true
			}
		}
	}

	if err := c.verifyEntries(ctx, walks, skip, &out); err != nil {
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
// descriptor cache: no handle the fold's file view holds keeps a
// descriptor open, for every read takes and releases its own reference, so
// a retirement the fold competes with waits on nothing the fold holds. A
// segment that left the set answers ErrSegmentGone at any read, which the
// fold reads as the gone class its caller already answers for.
//
// decision: the fold holds one open file at a time — the recovery reader's
// own slot handle — but takes no descriptor of the budget for it, for the
// file view opens none: its reads draw a cache reference per call, what
// the cache's ErrNoDescriptor answers to like any caller's. Overturned by
// a fold whose reads keep a reference of their own, which recovery's
// reader would take as its own seam.
type cacheFS struct{ c *Core }

// Open opens name through the cache when it names a segment, and through
// the journal's storage for anything else. The file view it answers holds
// the segment's id, never a reference.
func (s cacheFS) Open(name string) (storage.File, error) {
	kind, id := format.ClassifyName(name)
	if kind != format.NameSegment {
		return s.c.fs.Open(name)
	}
	// The open answers by the segment's reach, so a gone or refused id
	// fails the fold here — gone being the reclamation its caller drops,
	// and the budget's refusal the pass's own error — never as a view a
	// later read would serve half of. The probe's reference is released at
	// once: the view takes its own per read.
	ref, err := s.c.cache.Acquire(id)
	if err != nil {
		return nil, err
	}
	ref.Release()
	return cacheFile{c: s.c, id: id, name: name}, nil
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

// cacheFile is the fold's read-only view of one segment, named by its id:
// every read takes and releases its own reference of the journal's cache,
// so the view keeps no descriptor and a retirement never waits on it. Every
// write-through method answers a refusal that names the caller, so a fold
// that ever reached for one fails its own rule — the fold mutates nothing —
// rather than the journal it reads.
type cacheFile struct {
	c    *Core
	id   core.SegmentID
	name string
}

// Name answers the file's own name, as its storage would.
func (f cacheFile) Name() string { return f.name }

// ReadAt reads the segment's bytes at off, one reference for the read,
// returned as the reader's own bound finds it — the recovery reader every
// fold reads through already bounds each of its reads, so a second bound
// here would nest three reads deep under a persistent fault the fold's own
// bound fails anyway.
func (f cacheFile) ReadAt(p []byte, off int64) (int, error) {
	ref, err := f.c.cache.Acquire(f.id)
	if err != nil {
		return 0, err
	}
	n, rerr := ref.ReadAt(p, off)
	ref.Release()
	return n, rerr
}

// ReadAtDirect reads the device's own bytes, one reference for the read.
func (f cacheFile) ReadAtDirect(p []byte, off int64) (int, error) {
	ref, err := f.c.cache.Acquire(f.id)
	if err != nil {
		return 0, err
	}
	n, rerr := ref.ReadAtDirect(p, off)
	ref.Release()
	return n, rerr
}

// Size answers the segment file's size, one reference for the read.
func (f cacheFile) Size() (int64, error) {
	ref, err := f.c.cache.Acquire(f.id)
	if err != nil {
		return 0, err
	}
	size, serr := ref.Size()
	ref.Release()
	return size, serr
}

// Close answers nothing, for the view holds nothing to close.
func (f cacheFile) Close() error { return nil }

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
func (c *Core) verifyEntries(ctx context.Context, walks map[core.SegmentID]walk, skip map[core.SegmentID]bool, out *VerifyReport) error {
	for id, es := range c.index.InspectAll() {
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, e := range es {
			if e.Kind != index.EntryHeld && e.Kind != index.EntryRetained {
				continue
			}
			if c.unread.Suspect(e.Record.Segment) || skip[e.Record.Segment] {
				// A segment the journal holds suspect owes this pass no
				// verdict over records no read could return: its entries
				// stay claimed, and the report keeps quiet (the unread
				// rule above). A damaged segment is the damage report's
				// own story the same way: its entries are neither
				// re-judged — a corrupt record still named in the index
				// is the journal's recorded loss, not a fresh
				// Unsupported row — nor failed over a fault it already
				// answers for.
				continue
			}
			w, segWalked := walks[e.Record.Segment]
			h, at := w.record(e.Record.Offset)
			if segWalked && at {
				// The walk attached a whole record at the place — its own
				// verdict over the record that sits there. A candidate
				// still claimed word for word at report time, under the
				// file's own lock, is the disagreement the report names.
				if !entrySupported(id, e, h) && c.entryStillClaims(id, e) {
					out.appendUnsupported(id, e)
				}
				continue
			}
			// The walk attached nothing at the place — the entry moved to
			// a segment the pass never listed, the write landed after the
			// segment's snapshot, or the walk refused a record whose body
			// read torn while its pages were still landing. One whole
			// record, read now at the entry's current place, answers: a
			// torn mid-write record verifies and is the agreement a late
			// write is, and a really-corrupt body fails the same read and
			// reports honestly.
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
			case err != nil:
				// A read the bound did not clear fails the pass as
				// itself — the uncovered place is a healthy segment's, a
				// suspect one having left the loop above, and a device
				// that answers nothing answers no report.
				return err
			default:
				// The read answered nothing unusual and the entry no
				// longer claims the place: whichever raced moved or dropped
				// it between the walk and the report, the pass has nothing
				// to name — and the answer's nil error is not the pass's,
				// so the loop goes on to the next file.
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

// walk is one segment's walk, indexed by the records' own offsets. Only a
// walk that attached a whole record at a place answers for the place: a
// record the walk refused — its body failed a checksum over pages that may
// still have been landing — is never a verdict, and the caller's
// report-time read answers the place instead.
type walk struct {
	attached map[int64]format.RecordHeader
}

// newWalk indexes one scan's answer.
func newWalk(sc format.Scan) walk {
	w := walk{attached: make(map[int64]format.RecordHeader, len(sc.Records))}
	for _, r := range sc.Records {
		w.attached[r.Header.Offset] = r.Header
	}
	return w
}

// record answers the header the walk attached at off, and whether one did.
func (w walk) record(off uint32) (format.RecordHeader, bool) {
	h, at := w.attached[int64(off)]
	return h, at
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
// at least its version, a retained one, an unsettled removal marker at or
// above it, or — for a whole file's records under a tag the journal no
// longer serves — nothing at all, for a Forget drops them all between the
// fold's read and this one. So an overwrite, a truncate, a punch, a delete
// or a forget landing mid-pass is the agreement it is, however the two
// indexes split the boundaries; a placement whose bytes the live index
// covers with nothing reports as the record it is. The comparison runs per
// expectation against the live index, whose file lock serializes it with
// whatever raced, so a placement published between the fold and this read
// is the agreement it holds too.
func (c *Core) verifyUnindexed(folded *index.Index, out *VerifyReport) {
	// The set's per-tag figures are the one accumulator the index does not
	// answer: a Forget releases its tag's record bytes from the whole set
	// as its durable record lands, so a tag the figures charge holds
	// records the journal still stands behind — open handle or none, the
	// charge outliving the handle — and a tag they do not is one whose
	// records a Forget dropped between the fold's read and this one.
	taged, over := c.set.TagFigures()
	charged := func(tag core.ShareTag) bool { return taged[tag] > 0 || over[tag] > 0 }
	for id, es := range folded.InspectAll() {
		if len(es) == 0 {
			continue
		}
		// The live entries answer once per file, not per expectation: the
		// fold holds many placements of one file, and the read-out is a
		// copy — the O(N²) of a per-expectation re-read buys nothing.
		live := c.index.FileEntries(id)
		for _, e := range es {
			if e.Kind != index.EntryHeld {
				continue
			}
			if !charged(e.Tag) {
				// The share that owned the fold's record released its
				// records: a Forget dropped them between the fold's read
				// and this one, the agreement every call of its own is.
				continue
			}
			if coveredBy(live, e) {
				continue
			}
			out.Unindexed = append(out.Unindexed, UnindexedRecord{
				File: id, Extent: e.Extent, Version: e.Version, Record: e.Record,
			})
		}
	}
}

// coveredBy answers whether the live index agrees with the fold's
// expectation e over every byte of one placement: no held piece the live
// index serves over those bytes may be older than the fold's answer — a
// stale piece is the disagreement it is, whatever else covers the run —
// and every byte must be covered by a held piece as new as the expectation,
// a retained piece of at least its version, which keeps what a supersede
// holds until its superseder's sync, or an unsettled removal marker at or
// above it, which has dropped the bytes it names since the fold read them.
// Whatever the live index holds for the file answers byte by byte, so
// however the two indexes split the boundaries, the placement's bytes are
// either covered or named.
func coveredBy(live []index.Entry, e index.Entry) bool {
	for _, l := range live {
		if l.Kind == index.EntryHeld && l.Version.Compare(e.Version) < 0 && scopesOverlap(l.Extent, e.Extent) {
			return false // the index serves older content over the expectation
		}
	}
	return coveredRun(e.Extent, live, e.Version)
}

// coveredRun answers whether every byte of the run is covered by a live
// held piece of at least v, a retained piece of at least v, or a marker of
// at least v.
func coveredRun(run core.Extent, live []index.Entry, v core.Version) bool {
	covered := make([][2]int64, 0, len(live))
	for _, l := range live {
		switch l.Kind {
		case index.EntryHeld, index.EntryRetained, index.EntryMarker:
			if l.Version.Compare(v) < 0 {
				continue
			}
		default:
			continue
		}
		if o, ok := overlapExtents(run, l.Extent); ok {
			covered = append(covered, [2]int64{o.Off, o.Off + o.Len})
		}
	}
	if len(covered) == 0 {
		return false
	}
	slices.SortFunc(covered, func(a, b [2]int64) int { return cmp.Compare(a[0], b[0]) })
	cur := covered[0]
	for _, c := range covered[1:] {
		if c[0] <= cur[1] {
			cur[1] = max(cur[1], c[1])
			continue
		}
		// A gap: the run holds bytes nothing covers.
		return false
	}
	return cur[0] <= run.Off && run.Off+run.Len <= cur[1]
}

// scopesOverlap reports whether the two extents share any byte — its own
// name beside the wide one the acknowledgement lane took for its segment
// ranges, so the two never meet.
func scopesOverlap(a, b core.Extent) bool {
	_, ok := overlapExtents(a, b)
	return ok
}

// overlapExtents answers the overlap of a and b, and whether they overlap
// at all.
func overlapExtents(a, b core.Extent) (core.Extent, bool) {
	start := max(a.Off, b.Off)
	end := min(a.Off+a.Len, b.Off+b.Len)
	if end <= start {
		return core.Extent{}, false
	}
	return core.Extent{Off: start, Len: end - start}, true
}

// verifyFooter reads one sealed segment's footer through the descriptor cache
// at its file's true size and names the segment when a footer that was
// written does not verify: the format answers every footer that does not
// verify — an unreadable trailer, a checksum that fails, an entry that does
// not tile — by wrapping its one ErrNoFooter, and the report splits that one
// word by the file's own end, the only witness either shape leaves. A
// segment whose last bytes are its own seal marker — the footerless seal
// the open writes over a range a scan counted, whose counted reconcile a
// later record may have settled long since, leaving a whole, undamaged,
// unmarked segment behind — holds no footer to fail: never named, whatever
// the durability report says of it today. Everything else that was once a
// footer and no longer verifies — a trailer torn mid-file, an entry flipped
// — is the damage the report names. Any error besides — a read the bound
// did not clear, a cancellation, a segment gone — answers as itself for
// the caller to drop the segment by.
//
// decision: the discriminator is the file's end, not the damage report: a
// footerless seal over a counted range that a reconcile record settled is
// neither damaged nor suspect, and its shape outlives the range's own
// reporting — only the marker it was sealed with tells the pass a footer
// was never written. The ceiling: a full seal truncated exactly at its
// marker's end is byte-identical to a footerless one and is not reported,
// and only the journal's own truncation leaves that exact size — a seal's
// truncation also erases a real footer past it, which repairs to the
// scan-with-catalog demotion the torn-trailer row pins. Overturned by a
// seal that leaves a footer-shaped end while writing none, which would
// need the run's own record of its fates.
func (c *Core) verifyFooter(ctx context.Context, id core.SegmentID, out *VerifyReport) error {
	size, err := c.segmentSize(ctx, id)
	if err != nil {
		return err
	}
	if size >= format.SegmentHeaderSize+format.SealMarkerSize {
		marker := make([]byte, format.SealMarkerSize)
		if _, merr := c.readAt(ctx, id, marker, size-format.SealMarkerSize); merr == nil {
			if _, derr := format.DecodeSealMarker(marker, c.identity, id, size-format.SealMarkerSize); derr == nil {
				// The file ends with this segment's own seal marker: the
				// footerless seal's shape, no footer to fail.
				return nil
			}
		}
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

// readAt reads n bytes of one segment at off through the cache, one
// reference for the read, under the open's retry bound.
func (c *Core) readAt(ctx context.Context, id core.SegmentID, p []byte, off int64) (int, error) {
	return readretry.Do(ctx, c.clock, readretry.Attempts, func() error {
		ref, aerr := c.cache.Acquire(id)
		if aerr != nil {
			return aerr
		}
		_, rerr := ref.ReadAt(p, off)
		ref.Release()
		return rerr
	})
}

// wasDecode reports whether the error is the format's own word for bytes
// that came back wrong, rather than for a read that did not answer: a
// segment-header decode's damages, the foreign and the unknown-version
// refusals.
func wasDecode(err error) bool {
	return errors.Is(err, format.ErrDamaged) || errors.Is(err, format.ErrForeign) ||
		errors.Is(err, format.ErrUnknownVersion)
}
