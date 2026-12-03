package index

import (
	"cmp"
	"math"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// Retained is one retained extent: content a newer record superseded that the
// journal still keeps, for offload to offer or until the superseding record is
// synced. It is the piece as it was held, with its extent, record, skip,
// version and offloaded bit, and By, the version of the record that superseded
// it. When that record's window fails, a part it could not hold again takes
// the version of the newer content over it, or, under none, keeps the failed
// record's (see failWindow).
//
// The superseder is named by version and the extent its record's header names,
// not by where its record sits: a record re-appended after a failed sync, or
// copied by repack, moves but keeps both. The version alone does not name one
// record, since a write split across segments puts it on every piece, but each
// piece has its own extent, and a retained piece is cut to lie inside one.
type Retained struct {
	Piece
	By core.Version
	// Reconcile marks a piece the metadata reconcile kept instead of
	// dropping — a snapshot hold covers it, so it stays off every read
	// until the hold ends, and no failed window holds it again: metadata
	// holds content newer than it, so a window that fails over it leaves it
	// retained, never served (RFC 1 §3.3). Only the hold's end, an offload
	// commit under the holding cut or the tag's forget releases it — a
	// stamp never does.
	Reconcile bool
	// KeptBySnapshot marks a piece only a snapshot rule keeps — a live hold mark, or a
	// successor whose existence has not committed (keeps): the retention its
	// superseder gave it has ended — that record synced, or its window failed
	// with nothing newer over the piece, or the superseder was a removal, which
	// retains nothing of its own — so the rule's end (the hold's, or the
	// successor's stamp) or its offload commit drops it. A piece kept for its
	// superseder's sync is not KeptBySnapshot: that sync's lift decides it, and an unhold
	// leaves it for the lift.
	KeptBySnapshot bool
	// LossUnrecorded marks a reconcile-retained piece whose offload commit was
	// reported with no offloaded record behind its bit — below half the
	// headroom, or on a read-only journal. Its ending appended nothing, so
	// it stays reconcile-retained and the reconcile stays owed until the
	// next open runs it again (RFC 1 §3.3).
	LossUnrecorded bool
}

// Cover is newer content a failed record handed a part of what it superseded
// to: the part, still retained, now waits for the sync of the record of
// version Version, which would drop it. Extent is the part's extent, which
// lies inside that record's header extent, so a lift by it drops that part
// and nothing another record of the same version holds.
type Cover struct {
	Version core.Version
	Extent  core.Extent
}

// WindowRecord names one record of a failed sync window: where it sits, its
// version and the file extent its header names.
//
// The extent is part of what names the record's retained pieces: a write split
// across segments leaves several records of one version with disjoint extents,
// and the pieces each superseded lie within its own extent, so version alone
// would take another piece's. The extent survives a re-append, which moves the
// record and keeps its header.
type WindowRecord struct {
	Record  RecordAt
	Version core.Version
	Extent  core.Extent
}

// retainedSet is one file's retained extents. Unlike the held set, its pieces
// may overlap each other and the held extents, and none of them ever answers a
// read: a read consults the held set only, which this set is kept beside, not
// inside. Pieces are kept in offset, then version, then superseder order.
//
// Like the held set, it is changed only under the file's exclusive lock, and
// its scratch slices belong to those changes.
//
// ponytail: a sorted slice, so finding the pieces of a record, a superseder or
// an extent scans all r of them, and an insert moves up to r. Retained content
// is one sync window's superseded pieces plus what snapshot holds keep, and no
// query of it is on the read path. Upgrade to a B-tree keyed on (offset,
// version) with an index by superseder when a hold over a large dirty file
// shows these scans in a profile.
type retainedSet struct {
	// acct are the per-segment counters this set feeds: every piece kept adds
	// to its record's segment — retained bytes count toward the record's own
	// segment, never the superseder's — and every piece removed by an edit
	// subtracts, wherever the edit sends it next. Nil keeps the set
	// unaccounted, as the standalone sets of tests are.
	acct *segments
	// times is the file's dirty-time table, told of each dirty byte kept or
	// removed. Nil keeps the set untimed.
	times *dirtyTimes
	// newest, when set, is raised by every piece kept. Nil on a standalone
	// set a test built by hand.
	newest *newestRecord
	// bytes is the sum of the retained lengths and dirty the part of it whose
	// offloaded bit is unset, kept by add and edit whether or not the set is
	// accounted, and read only under the file's lock.
	bytes, dirty int64
	pieces       []Retained
	parts        []Retained // the pieces an edit puts back
	// gone collects the (segment, length) of the pieces an edit matched, whose
	// full length leaves the counters once the parts are back in: the
	// subtraction happens after the re-add, so a reader between the two never
	// sees less than the set holds.
	gone []goneLen
	// holdGone, set for the span of failWindow, keeps the subtractions a
	// matched piece's edit collected pending: the pass re-holds or re-retains
	// those bytes before flushGone applies them, so a concurrent reader of a
	// segment the pass never writes to sees no dip.
	holdGone bool
	// touched, when set for the span of one update, collects the ids of the
	// segments whose retained counters that update is lowering, at the edge
	// flushGone subtracts them; nil keeps every drop silent. It is set and
	// cleared by the move's own closure, under the file's exclusive lock.
	touched *touched
}

// goneLen is one matched piece's segment and the length that leaves it.
type goneLen struct {
	seg core.SegmentID
	n   int64
}

func compareRetained(a, b Retained) int {
	return cmp.Or(
		cmp.Compare(a.Extent.Off, b.Extent.Off),
		a.Version.Compare(b.Version),
		a.By.Compare(b.By),
		cmp.Compare(a.Record.Segment, b.Record.Segment),
		cmp.Compare(a.Record.Offset, b.Record.Offset),
		cmp.Compare(a.Skip, b.Skip),
	)
}

// len returns the number of retained pieces.
func (s *retainedSet) len() int { return len(s.pieces) }

// add retains r. An empty piece is not kept, so it is not accounted either.
func (s *retainedSet) add(r Retained) {
	if r.Extent.Len <= 0 {
		return
	}
	s.bytes += r.Extent.Len
	if !r.Offloaded {
		s.dirty += r.Extent.Len
		s.times.add(r.Version.Counter, r.Extent.Len)
	}
	if s.acct != nil {
		s.acct.add(r.Record.Segment, 0, r.Extent.Len)
	}
	if s.newest != nil {
		s.newest.raise(r.Record, r.Extent)
	}
	i, _ := slices.BinarySearchFunc(s.pieces, r, compareRetained)
	s.pieces = slices.Insert(s.pieces, i, r)
}

// markOffloaded turns on the offloaded bit of the retained parts inside e
// whose version lies in [oldest, newest], cutting a piece at e's ends, and
// returns how many it marked. It is the offload commit's statement over live
// content a write above the caller's Through superseded: the pieces leave the
// dirty part of the retained set, and their hold ends with the commit the
// reader of the offer makes (the hold rules' own step).
func (s *retainedSet) markOffloaded(e core.Extent, oldest, newest core.Version) int {
	return s.mark(e, oldest, newest, true)
}

// mark is markOffloaded, with recorded saying whether an offloaded record
// stands behind the bits: a reconcile-retained piece marked with none is
// flagged LossUnrecorded, its ending owed to the next open.
func (s *retainedSet) mark(e core.Extent, oldest, newest core.Version, recorded bool) int {
	n := 0
	s.edit(e, func(r Retained) bool {
		return !r.Offloaded && r.Version.Compare(oldest) >= 0 && r.Version.Compare(newest) <= 0
	}, func(r Retained) (Retained, bool) {
		r.Offloaded = true
		r.LossUnrecorded = r.Reconcile && !recorded
		n++
		return r, true
	})
	return n
}

// hasUnmarked reports whether any retained piece that intersects e is
// unmarked at exactly v — the pieces a mark at v over those bytes would
// flip, beside the held set's own answer; pieces at other versions stay as
// they are, as the marking leaves them. Like the set's other queries it
// walks the retained pieces whole, the O(r) of the set's own linear shape
// — the ponytail on the set, predating this query, which shares every
// other query's cost — and it changes nothing.
func (s *retainedSet) hasUnmarked(e core.Extent, v core.Version) bool {
	end := e.Off + e.Len
	for i := range s.pieces {
		r := &s.pieces[i]
		if r.Extent.Off < end && r.Extent.Off+r.Extent.Len > e.Off &&
			!r.Offloaded && r.Version.Compare(v) == 0 {
			return true
		}
	}
	return false
}

// list appends every retained piece to out, in order. It costs O(r).
func (s *retainedSet) list(out []Retained) []Retained {
	return append(out, s.pieces...)
}

// in appends to out the retained pieces whose record is in seg, in order.
// Repack asks it while reading seg, so no reverse index from segments is kept.
func (s *retainedSet) in(seg core.SegmentID, out []Retained) []Retained {
	for _, r := range s.pieces {
		if r.Record.Segment == seg {
			out = append(out, r)
		}
	}
	return out
}

// supersededBy selects the pieces the record of version v whose header names
// extent e superseded. A retained piece is cut to its superseder's extent, so
// it lies inside e exactly when that record superseded it, and a piece another
// record of the same version superseded, which lies outside e, is not
// selected. A reconcile-retained piece is never selected: the hold that keeps
// it, not the record that superseded it, decides when it leaves, so no lift
// and no failed window drops one (RFC 1 §3.3).
func supersededBy(v core.Version, e core.Extent) func(Retained) bool {
	return func(r Retained) bool {
		return !r.Reconcile && r.By == v && r.Extent.Off >= e.Off && r.Extent.Off+r.Extent.Len <= e.Off+e.Len
	}
}

// markSupersededBy is supersededBy over one file, keeping also the pieces a
// live rule keeps (keepsRetained) — a hold mark's or an uncommitted
// successor's, the snapshot's own rules: a mark keeps only dirty content, for offloaded content is already
// committed and the hold's failure to re-offload it is its own business, so
// the lift drops a covered offloaded piece like any other (RFC 1 §3.11).
// The lift and the failed-window's residual drop consult it; the
// reconcile's own pass consults supersededBy, for DropOlder re-judges what
// a mark keeps.
func (f *file) markSupersededBy(v core.Version, e core.Extent) func(Retained) bool {
	return func(r Retained) bool {
		return !r.Reconcile && r.By == v && r.Extent.Off >= e.Off && r.Extent.Off+r.Extent.Len <= e.Off+e.Len && !f.keepsRetained(r)
	}
}

// supersededByAny selects the pieces any record of window superseded.
func supersededByAny(window []WindowRecord) func(Retained) bool {
	return func(r Retained) bool {
		return slices.ContainsFunc(window, func(w WindowRecord) bool { return supersededBy(w.Version, w.Extent)(r) })
	}
}

// markUncoveredByAny is supersededByAny over one file, keeping also the
// pieces a live hold mark covers: the residual drop of a failed window
// selects with it, so a covered piece the window superseded stays retained
// until the hold ends — the same exemption the durable lift gives it and
// the reconcile's own pass gives its kept pieces, without flagging any of
// them reconcile-retained, which is the reconcile's keeping alone.
func (f *file) markUncoveredByAny(window []WindowRecord) func(Retained) bool {
	return func(r Retained) bool {
		return supersededByAny(window)(r) && !f.keepsRetained(r)
	}
}

// drop stops retaining the parts inside e of the pieces match selects,
// splitting a piece at e's ends, and appends each part dropped to out. Which
// retention has ended — a superseding record synced, an offload commit
// reported, a hold let go — is the caller's to select.
func (s *retainedSet) drop(e core.Extent, match func(Retained) bool, out []Retained) []Retained {
	s.edit(e, match, func(r Retained) (Retained, bool) {
		out = append(out, r)
		return r, false
	})
	return out
}

// keep flags KeptBySnapshot the pieces match selects: the drop beside it has just
// taken every such piece no live mark keeps, so what is left stays for the
// mark alone. The flag moves no byte and no order, so it is set in place,
// with no edit and no counter touched.
func (s *retainedSet) keep(match func(Retained) bool) {
	for i := range s.pieces {
		if match(s.pieces[i]) {
			s.pieces[i].KeptBySnapshot = true
		}
	}
}

// repoint moves the parts inside e of the pieces retained from record from to
// record to, whose payload holds e's bytes from skip on, keeping their
// versions, bits and superseders, and answering at to under seq, the number
// the moved parts name there — a fresh one for a repack copy, each part's own
// for a re-appended record, whose copy is the same record in a new place
// (held.repoint's rule). repack carries a retained record forward like held
// content. It returns the number of pieces moved.
func (s *retainedSet) repoint(e core.Extent, from, to RecordAt, skip uint32, seq core.Seq) int {
	n := 0
	s.edit(e, func(r Retained) bool { return r.Record == from }, func(r Retained) (Retained, bool) {
		r.Record, r.Skip = to, skip+uint32(r.Extent.Off-e.Off)
		if seq != 0 {
			r.Seq = seq
		}
		n++
		return r, true
	})
	return n
}

// edit calls fn on the part inside e of every piece match selects, and puts
// back what fn returns when it reports true, along with the parts outside e.
// fn is called in order, and may change anything but the part's extent.
func (s *retainedSet) edit(e core.Extent, match func(Retained) bool, fn func(Retained) (Retained, bool)) {
	if e.Len <= 0 {
		return
	}
	end := e.Off + e.Len
	s.parts = s.parts[:0]
	// gone is not reset here: under holdGone the pending subtractions of an
	// earlier edit of the window must survive this one, since only flushGone
	// clears them; otherwise each is cleared when applied below.
	kept := s.pieces[:0]
	for _, r := range s.pieces {
		rend := r.Extent.Off + r.Extent.Len
		if rend <= e.Off || r.Extent.Off >= end || !match(r) {
			kept = append(kept, r)
			continue
		}
		// The per-file counters drop at once, unlike the segment table's
		// gone list: they are read only under the file's lock, so no reader
		// sees the dip holdGone guards against.
		s.bytes -= r.Extent.Len
		if !r.Offloaded {
			s.dirty -= r.Extent.Len
			s.times.add(r.Version.Counter, -r.Extent.Len)
		}
		if s.acct != nil {
			s.gone = append(s.gone, goneLen{r.Record.Segment, r.Extent.Len})
		}
		if r.Extent.Off < e.Off {
			head := r
			head.Extent.Len = e.Off - r.Extent.Off
			s.parts = append(s.parts, head)
		}
		// The parts keep every field of the piece but its extent: its
		// superseder and its reconcile and kept flags are the piece's own,
		// wherever an edit cuts it.
		in := r
		in.Piece = clip(r.Piece, e)
		if q, ok := fn(in); ok {
			s.parts = append(s.parts, q)
		}
		if rend > end {
			tail := r
			tail.Piece = clip(r.Piece, core.Extent{Off: end, Len: rend - end})
			s.parts = append(s.parts, tail)
		}
	}
	clear(s.pieces[len(kept):])
	s.pieces = kept
	// A matched piece leaves pieces whole, however its part inside e was cut
	// up, so its whole length leaves its segment's counters. The parts go back
	// through add before that subtraction, so the counters — read with no lock —
	// never dip below what the set holds mid-edit, where a zero would name a
	// live segment for reclamation. Under holdGone the subtraction waits until
	// failWindow has re-held and re-retained everything, and flushGone applies
	// it; nothing flushes here, so a later edit's gone entries keep theirs.
	for _, q := range s.parts {
		s.add(q)
	}
	if !s.holdGone {
		s.flushGone()
	}
}

// flushGone applies the pending subtractions of the pieces edits matched, and
// clears them. An unaccounted set has none; a holding set keeps stacking them
// until failWindow releases it.
func (s *retainedSet) flushGone() {
	if s.acct != nil {
		for _, sub := range s.gone {
			s.acct.add(sub.seg, 0, -sub.n)
			if s.touched != nil {
				s.touched.note(sub.seg)
			}
		}
	}
	s.gone = s.gone[:0]
}

// whole is every offset a file can hold.
var whole = core.Extent{Off: 0, Len: math.MaxInt64}

// retainCut stops holding e, and retains each piece it held there as
// superseded by the record of version by. A gap retains nothing.
func (f *file) retainCut(e core.Extent, by core.Version) {
	f.held.noteOver(e, by)
	f.held.visit(e, func(p Piece) bool {
		f.retained.add(Retained{Piece: clip(p, e), By: by})
		return true
	})
	f.held.cut(e)
}

// writeRetain holds p as a client write, like write, and retains what it
// supersedes. Whether a write retains is the caller's choice.
func (f *file) writeRetain(p Placed) {
	if p.Extent.Len <= 0 {
		return
	}
	f.retainCut(p.Extent, p.Version)
	f.write(p)
}

// failWindow drops a failed sync window's records from the file and holds
// again what they superseded, with its own record, skip, version and bit, so
// a read serves the last synced write. It takes the whole window, in any
// order, and fails its records newest version first: a record's retained
// pieces are held again exactly where that record is still held, which for
// two overlapping records of one window is true of the older only once the
// newer has been failed. The caller's slice is not reordered.
//
// For each record it stops holding the record's pieces, drops the pieces
// retained from it, since the record is gone, and holds again the pieces it
// superseded wherever it was held. Two of those can overlap, when an earlier
// failed window made the record the superseder of a piece; the newer is held,
// and the older stays retained as superseded by it.
//
// A part a failed record superseded that newer content has since covered is
// not held again: as if the failed record had never been written, the newer
// content supersedes it, so it stays retained with that content's version as
// its By, cut where the covering version changes. That write's sync then
// drops it, and its failure holds it again. A part under no newer content,
// where a removal or a release took it since, or a fill older than it, is not
// held again either: it stays retained under the failed record's version and
// is appended to out, for the caller to keep under a hold or drop.
//
// It also returns the covering records it handed parts to, as a version and
// the part's extent, sorted and distinct, leaving out the window's own. A
// returned cover may name no part by the time the call returns, since a later
// record's pass can drop what an earlier one handed over. Last it returns the
// held pieces the window's records stopped holding, each as it was held, in the
// order they were cut.
//
// decision: a covering record's sync drops what it was handed only if that
// sync is still to come. A covering write can sit in a later segment that
// synced before this window's failure was handled, and then nothing would
// drop the part by superseder again, so the caller drops by each returned
// cover (a version and an extent) whose record it knows has synced, one check
// where it fails the window. Revisit when windows are resolved before any later
// write can sync, which makes the check always find nothing.
//
// The change version is left where the failed writes raised it, unless the
// window held all the file's content, in which case the update's settle drops
// it with the rest of the change-version entry.
//
// ponytail: each failed record walks the file's held pieces to find its own,
// O(n) per record, because the held set has no index by record, and the
// report checks each retained piece against every window record, O(r·w), on
// a copy of the window. A failed window is rare and short; pass each record's
// extent with it, and index the window's versions, when a failed window over
// files with many extents shows these in a profile.
func (f *file) failWindow(window []WindowRecord, out []Retained) ([]Retained, []Cover, []Piece) {
	// Failing a window moves superseded bytes between retained and held across
	// several edits. The subtractions those edits collect stay pending until
	// the pass has re-held and re-retained everything, so a concurrent reader
	// of a segment the pass never writes to — one whose only role is holding
	// what a failed record superseded — sees no dip on it, whatever order the
	// steps land in. The failed record's own segment does dip when its pieces
	// are cut, which is fine: reclamation cannot take it until this window
	// resolves.
	f.retained.holdGone = true
	defer func() {
		f.retained.holdGone = false
		f.retained.flushGone()
	}()
	order := slices.Clone(window)
	slices.SortFunc(order, func(a, b WindowRecord) int { return b.Version.Compare(a.Version) })
	var was []core.Extent
	var dropped []Piece
	var back, gaps []Retained
	var covers []Cover
	for _, w := range order {
		f.held.dropOverBy(w.Version, w.Extent)
		was = was[:0]
		f.held.visit(whole, func(p Piece) bool {
			if p.Record == w.Record {
				was = append(was, p.Extent)
				dropped = append(dropped, p)
			}
			return true
		})
		for _, e := range was {
			f.held.cut(e)
		}
		f.retained.edit(whole, func(r Retained) bool { return r.Record == w.Record }, func(r Retained) (Retained, bool) {
			return r, false
		})
		// Pieces retained by one record can overlap once an earlier failed
		// window has given them that record as superseder, so they go back
		// newest version first, each only where nothing newer went back.
		back = back[:0]
		for _, e := range was {
			f.retained.edit(e, supersededBy(w.Version, w.Extent), func(r Retained) (Retained, bool) {
				back = append(back, r)
				return r, false
			})
		}
		slices.SortStableFunc(back, func(a, b Retained) int { return b.Version.Compare(a.Version) })
		for _, r := range back {
			gaps, covers = f.supersede(r, gaps[:0], covers)
			for _, g := range gaps {
				// A part left under no newer content is held again — the
				// last synced write — mark-covered or not: RFC 1 §3.11's
				// "held again, when that record's window fails" is what a
				// read serves, and the mark's keeping is the residual
				// pass's below, never a hidden gap.
				f.held.put(g.Piece)
			}
		}
	}
	// What is left superseded by a record of the window is settled once every
	// record has failed: a part one record's pass leaves can be a piece of an
	// older record of the window, which that record's own pass drops.
	//
	// The subtractions of this settle edit stay pending like the rest — its
	// pieces are re-retained through add below, inside this same hold, so the
	// window's promise holds uniformly across the pass. The settle pass's own
	// never-below bound is what TestFailWindowSettleNeverDipsASegmentItDoesNotWrite
	// pins.
	back = back[:0]
	f.retained.edit(whole, supersededByAny(window), func(r Retained) (Retained, bool) {
		back = append(back, r)
		return r, false
	})
	for _, r := range back {
		gaps, covers = f.supersede(r, gaps[:0], covers)
		for _, g := range gaps {
			f.retained.add(g)
		}
		out = append(out, gaps...)
	}
	// A record's pass can hand a part to an older record of the window, whose
	// own pass then fails it: that version is the window's, not a cover.
	covers = slices.DeleteFunc(covers, func(c Cover) bool {
		return slices.ContainsFunc(window, func(w WindowRecord) bool {
			return c.Version == w.Version && c.Extent.Off >= w.Extent.Off &&
				c.Extent.Off+c.Extent.Len <= w.Extent.Off+w.Extent.Len
		})
	})
	slices.SortFunc(covers, func(a, b Cover) int {
		return cmp.Or(a.Version.Compare(b.Version), cmp.Compare(a.Extent.Off, b.Extent.Off), cmp.Compare(a.Extent.Len, b.Extent.Len))
	})
	return out, slices.Compact(covers), dropped
}

// supersede retains again the parts of r that held content newer than r
// covers, each as superseded by that content's version, which it appends to
// covers with the part's extent, and appends to gaps the parts under nothing
// held, or under older content, still carrying r's By. Neighbouring parts that
// share a By are kept as one.
func (f *file) supersede(r Retained, gaps []Retained, covers []Cover) ([]Retained, []Cover) {
	var part Retained
	var gap bool
	var partAt RecordAt
	flush := func() {
		switch {
		case part.Extent.Len == 0:
		case gap:
			gaps = append(gaps, part)
		default:
			f.retained.add(part)
			covers = append(covers, Cover{Version: part.By, Extent: part.Extent})
		}
		part = Retained{}
	}
	// A part handed to newer content is cut where that content's record
	// changes, so it lies inside one record's extent and a lift by that
	// record names it; a gap has no newer record and is cut by version only.
	take := func(lo, hi int64, by core.Version, isGap bool, at RecordAt) {
		if lo >= hi {
			return
		}
		if part.Extent.Len > 0 && part.Extent.Off+part.Extent.Len == lo && part.By == by && gap == isGap && partAt == at {
			part.Extent.Len = hi - part.Extent.Off
			return
		}
		flush()
		part = Retained{Piece: clip(r.Piece, core.Extent{Off: lo, Len: hi - lo}), By: by}
		gap, partAt = isGap, at
	}
	cursor, end := r.Extent.Off, r.Extent.Off+r.Extent.Len
	f.held.visit(r.Extent, func(p Piece) bool {
		lo, hi := max(p.Extent.Off, cursor), min(p.Extent.Off+p.Extent.Len, end)
		take(cursor, lo, r.By, true, RecordAt{})
		if p.Version.Compare(r.Version) > 0 {
			take(lo, hi, p.Version, false, p.Record)
		} else {
			take(lo, hi, r.By, true, RecordAt{})
		}
		cursor = hi
		return true
	})
	take(cursor, end, r.By, true, RecordAt{})
	flush()
	return gaps, covers
}
