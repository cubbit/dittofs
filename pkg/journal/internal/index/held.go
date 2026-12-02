package index

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// ErrNotOffloaded refuses a release over held content whose offloaded bit is
// unset. A refused release changes nothing.
var ErrNotOffloaded = errors.New("index: release of content not offloaded")

// RecordAt names a record by where it sits: its segment, and its offset in
// that segment. Two pieces with equal RecordAt are pieces of one record.
type RecordAt struct {
	Segment core.SegmentID
	Offset  uint32
}

// Placed is what a read is served from: an extent of the file, the record
// holding its bytes, where in that record's payload the extent's first byte
// is, and the content version of those bytes. It carries no offloaded bit,
// because a read is never answered from the bit.
type Placed struct {
	Extent  core.Extent
	Record  RecordAt
	Skip    uint32
	Version core.Version
	// Seq is the sequence number of the record holding the bytes.
	Seq core.Seq
	// Tag is the share the placed record belongs to, stamped by the index
	// entry points from the tag they were called with: holds never name a
	// tag themselves, so a forget that drops one side of a rivalled file
	// tells its own records by this alone. Zero on a placement no entry
	// point stamped — an index a test built by hand — and such a piece
	// stays held through any tagged drop, the safe direction.
	Tag core.ShareTag
	// At is the time the write was made, the clock's reading when it was
	// published. It is read only by a client write; reads and fills leave it zero.
	At time.Time
}

// Piece is one held extent as the index keeps it: its placement and its
// offloaded bit.
type Piece struct {
	Extent    core.Extent
	Record    RecordAt
	Skip      uint32
	Version   core.Version
	Seq       core.Seq
	Offloaded bool
	// Tag is the share the piece's record belongs to, as Placed's own doc
	// names. Kept beside the placement the write paths already carry, so a
	// tagged drop of a rivalled file reads it per piece.
	Tag core.ShareTag
}

// The record offset, skip and length of a piece are kept in 32 bits, which
// holds because a record lies inside one segment. This conversion stops
// compiling if segments outgrow them.
const _ = uint32(core.SegmentCap)

// held is the tree value of one piece; the piece's start offset is its key.
// It is 40 bytes, the bound the RFC's index memory check holds. The entry
// keeps no share tag: a forget that must part a rivalled file's records by
// side takes the one byte the flag costs in the padding the counter alignment
// already spent, and resolves it against the file's own marks — the same
// forty bytes the epoch half's absence bought the sequence number. It keeps
// the version's counter half only: the epoch half is zero on every record of
// this format, and its eight bytes hold the record's sequence number instead,
// so the entry names its record exactly at no cost over an entry that carried
// the whole version.
//
// ponytail: one entry per contiguous held piece of one record, which with the
// tree around it costs about 53 bytes for extents written front to back and
// about 68 for extents written in random order, so content written in small
// writes costs an entry a write until it is offloaded and released or
// repacked. Upgrade to entries that span consecutive records of one file with
// a version range, splitting on demand, when the extent bound is reached in
// production on a workload of small sequential writes.
//
// ponytail: the epoch half is not stored, which holds while the format fixes
// it at zero: the record codec refuses any other on encode and decode, and
// toHeld panics on one. A format version that raises the epoch widens the
// entry by eight bytes, past the index memory bound, so it brings that bound
// with it, or packs the epoch beside the counter if epochs stay small.
type held struct {
	counter   uint64
	seq       core.Seq
	segment   core.SegmentID
	recordOff uint32
	skip      uint32
	len       uint32
	offloaded bool
	// side is whether the piece's record belongs to the file's rival mark:
	// the 40-byte entry keeps no tag of its own — a file names its owner
	// and its rival, and every piece of a not-rivalled file is its owner's —
	// so the one byte the flag takes in the padding the counter alignment
	// already spent answers the forget's per-side drop without the eight
	// a stored tag would cost. It sits in the padding after offloaded, so
	// the entry stays 40 bytes and the index memory bound holds.
	side bool
}

// toHeld packs p. It panics on a version with a non-zero epoch half, which
// no record of this format carries: a caller bug, refused rather than stored
// without it. The side flag alone goes in, against the file's own rival mark:
// no piece is packed before its record was noted — the rebuilder notes every
// record before it replays any, and a runtime write of another tag on a file
// already marked rivalled is refused — so the mark the flag read at pack time
// named the piece's own tag. The flag stays true to those marks while they
// stand: the paths that change them, a forget of either side and a
// whole-marks clear, re-own what remains (ownAll), so a piece's flag never
// names a rival newer than the piece. A set with no file behind it — a test's
// bare set — packs every side false, the owner's answer.
func (s *heldSet) toHeld(p Piece) held {
	if p.Version.Epoch != 0 {
		panic(fmt.Sprintf("index: a held piece's version carries epoch %d, which this format never writes", p.Version.Epoch))
	}
	return held{
		counter:   p.Version.Counter,
		seq:       p.Seq,
		segment:   p.Record.Segment,
		recordOff: p.Record.Offset,
		skip:      p.Skip,
		len:       uint32(p.Extent.Len),
		offloaded: p.Offloaded,
		side:      s.of != nil && s.of.rivalled && p.Tag == s.of.rival,
	}
}

// ownAll re-owns every piece of the set: the file's marks changed so that
// what remains is the owner's — a forget of a rivalled file's owner names its
// rival the owner's tag, and a marks-clear drops both — and the side flags
// that pointed at the old marks must say so, or a later rivalry on the same
// file would resolve the survivor's pieces to the new rival and a forget of
// it take their content with the rival's own. It runs where those marks
// change, beside the change itself, under the file's lock; O(pieces) over a
// file only a fault makes rivalled, and it touches no counter, bytes, dirty
// or bounds — the flag is none of them.
func (s *heldSet) ownAll() {
	var reowned []uint64
	s.tree.ascend(0, func(k uint64, v held) bool {
		if v.side {
			reowned = append(reowned, k)
		}
		return true
	})
	for _, k := range reowned {
		// floor over set: the pieces between the reads cannot have moved,
		// every path here runs under the file's lock, but the read is fresh
		// anyway so a piece ownAll itself just re-put has the flip stick.
		if _, v, ok := s.tree.floor(k); ok {
			v.side = false
			s.tree.set(k, v)
		}
	}
}

// pieceOf reads the entry at k back with the tag its side resolves to on
// the file the set belongs to: the flag alone lives in the entry, but the
// piece it answers carries the share tag it stands for, so callers — the
// drop, the re-puts, the placements the index hands out — see the tag, never
// the flag. The tag answers under the marks standing when the piece is read,
// and re-ownership keeps the flag truthful across their changes. A bare set,
// or a file that claims no owner, answers the zero tag; the flag's meaning is
// the file's marks alone.
func (s *heldSet) pieceOf(k uint64, h held) Piece {
	tag := core.ShareTag(0)
	if s.of != nil && s.of.tagged {
		if h.side {
			tag = s.of.rival
		} else {
			tag = s.of.tag
		}
	}
	return Piece{
		Extent:    core.Extent{Off: int64(k), Len: int64(h.len)},
		Record:    RecordAt{Segment: h.segment, Offset: h.recordOff},
		Skip:      h.skip,
		Version:   core.Version{Counter: h.counter},
		Seq:       h.seq,
		Offloaded: h.offloaded,
		Tag:       tag,
	}
}

// joins reports whether r continues h as one piece of one record: the same
// record, the next payload byte, the same version and the same bit. Two such
// entries side by side are merged, so a piece is never kept as several. A
// record has one version and one sequence number, so those tests only guard
// against a caller that names one record with two.
//
// decision: a piece is split where its offloaded bit changes, so one record
// piece can be held as several entries, against the rule that a piece is one
// entry. The bit must be exact per byte: a release refuses anything not
// offloaded, and a report marks exactly what it names, so a block's commit
// can end inside a record, as an offer's artificial end does. Each mark adds
// at most two entries, and the extent bound never refuses a mark, though a
// mark can split entries. Revisit if marks are found splitting files toward
// that bound, by keeping the bit as ranges inside an entry instead.
func (h held) joins(r held) bool {
	return h.segment == r.segment && h.recordOff == r.recordOff && h.counter == r.counter && h.seq == r.seq &&
		h.offloaded == r.offloaded && uint64(h.skip)+uint64(h.len) == uint64(r.skip)
}

// clip returns the part of p inside e, its skip advanced to the part's first
// byte. p and e must overlap.
func clip(p Piece, e core.Extent) Piece {
	lo := max(p.Extent.Off, e.Off)
	hi := min(p.Extent.Off+p.Extent.Len, e.Off+e.Len)
	p.Skip += uint32(lo - p.Extent.Off)
	p.Extent = core.Extent{Off: lo, Len: hi - lo}
	return p
}

// heldSet is one file's held extents: disjoint pieces in a B-tree keyed on
// their start offsets, so the piece covering an offset is the predecessor of
// that offset. Every piece is one contiguous piece of one record, and two that
// join are kept as one entry.
//
// Reads (lookup, span, allOffloaded, pieces) change nothing, not even scratch
// space, so they can run together. Writes are serialised by the caller,
// against each other and against reads; the scratch slices are theirs, kept
// so that a write in steady state allocates nothing beyond the nodes the tree
// splits.
//
// The set decides overlaps by arrival: what is put last wins where it lands.
// An entry carries its record's sequence number but no precedence is decided
// on it here, so rebuilding from records in any order must decide precedence
// before records reach the set.
//
// Offsets and lengths are trusted: an extent's offset is not negative, its end
// does not overflow, and a piece is no longer than a segment. Refusing others
// is the journal API's job, as for the tree.
type heldSet struct {
	// of is the file the set holds, the marks toHeld reads to resolve a
	// piece's side and pieceOf answers its tag with. Set by newFile beside
	// the set's own birth; nil on a standalone set a test built by hand. It
	// is a pointer the entry never stores: the entry's memory is the bound
	// the cost pins, and the pointer lives once per file.
	of *file
	// acct are the per-segment counters this set feeds: every piece put
	// adds to its record's segment, and every piece cut subtracts. Nil keeps
	// the set unaccounted, as the standalone sets of tests are.
	acct *segments
	// times, when set, is told of each dirty byte that enters or leaves, by
	// version. Nil keeps the set untimed, as the standalone sets of tests are.
	times *dirtyTimes
	tree  btree[held]
	// bytes is the sum of the held lengths and dirty the part of it whose
	// offloaded bit is unset. They are kept by put and cut, the only places
	// bytes enter or leave the tree, whether or not the set is accounted, and
	// are read only under the file's lock.
	bytes, dirty int64
	scratch      []Piece // the pieces cut is changing
	work         []Piece // the pieces a mark, fill or repoint will put, or a removal will cut
	// touched, when set for the span of one update, collects the ids of the
	// segments whose held counters that update's cuts are lowering, at the
	// edge the subtraction happens; nil keeps every cut silent. It is set and
	// cleared by the move's own closure, under the file's exclusive lock.
	touched *touched
	// over are the runs where one write superseded another, kept beside the
	// tree rather than in its entries so an entry stays at its own size, and so a run
	// outlives the superseded piece, which is gone from the tree by then. They
	// are in no order.
	//
	// ponytail: a slice, scanned whole by overOf and by a settle, and
	// holding a run per overlap of a write until a settle at that write's
	// version, so a file rewritten many times with no settle between grows by
	// a run a rewrite. The runs are not counted against the extent bound.
	// Upgrade to runs indexed by superseding version, merged where one write
	// superseded adjacent pieces of one version, when a profile of a hot
	// rewritten file shows the scans or the memory.
	//
	// decision: the runs end with the file's entry. An entry whose held set is
	// empty and which has no marker is dropped, and its runs go with it: no
	// write is left to report them. A release takes out only offloaded
	// pieces, whose bytes metadata holds; that it has recorded the write's
	// Over is not guaranteed here. Revisit if a lost Over of a released write
	// can be seen by a caller of Since.
	//
	// decision: a failed write can remain named as the was of a run. The extra
	// run only makes Since report an overwrite record for the later write, which
	// is the sole effect. Revisit if a caller treats a run's was as a write
	// that is still held.
	over []overRun
}

// overRun is one run where the write of version by superseded the write of
// version was. A run names its direct superseder only (see overOf for why a
// chain needs no walk), so a failed window drops the failed write's runs and
// no others'.
type overRun struct {
	extent  core.Extent
	by, was core.Version
}

// noteOver records, before e is overwritten by the write of version by, one
// run for each held piece in e written at a lower version. A piece at or above
// by is not superseded by it: a rebuild applies records in version order, so
// that happens only when the same write is put again. Every note stands, none
// is skipped: this is the client-write shape, where a scan of the runs would
// ride every write between settles.
func (s *heldSet) noteOver(e core.Extent, by core.Version) {
	s.visit(e, func(p Piece) bool {
		if p.Version.Compare(by) < 0 {
			q := clip(p, e).Extent
			// Pieces of one write split only by their offloaded bit are one run, so
			// the runs do not depend on where the bit happened to split them.
			if n := len(s.over); n > 0 {
				if last := &s.over[n-1]; last.by == by && last.was == p.Version && extentEnd(last.extent) == q.Off {
					last.extent.Len += q.Len
					return true
				}
			}
			s.over = append(s.over, overRun{extent: q, by: by, was: p.Version})
		}
		return true
	})
}

// dropOver forgets the runs of writes at or below v: the caller's statement
// that metadata has recorded those writes with their Over.
func (s *heldSet) dropOver(v core.Version) {
	s.over = slices.DeleteFunc(s.over, func(r overRun) bool { return r.by.Compare(v) <= 0 })
}

// dropOverBy forgets the runs of the write of version by lying inside e, which
// a failed window does for each record it fails.
func (s *heldSet) dropOverBy(by core.Version, e core.Extent) {
	s.over = slices.DeleteFunc(s.over, func(r overRun) bool {
		return r.by == by && r.extent.Off >= e.Off && extentEnd(r.extent) <= extentEnd(e)
	})
}

// len returns the number of entries.
func (s *heldSet) len() int { return s.tree.len() }

// visit calls fn on every piece overlapping e, in offset order and unclipped,
// until fn returns false. It costs O(log n + k) comparisons for k pieces.
func (s *heldSet) visit(e core.Extent, fn func(Piece) bool) {
	if e.Len <= 0 {
		return
	}
	start, end := uint64(e.Off), uint64(e.Off+e.Len)
	if k, v, ok := s.tree.floor(start); ok && k < start && k+uint64(v.len) > start {
		if !fn(s.pieceOf(k, v)) {
			return
		}
	}
	s.tree.ascend(start, func(k uint64, v held) bool {
		return k < end && fn(s.pieceOf(k, v))
	})
}

// lookup returns the entry covering off, or false where nothing is held. It
// costs one descent. The entry's bounds can end where its offloaded bit
// changes, which span hides; the record, version and payload offset it gives
// for off do not depend on the bit.
func (s *heldSet) lookup(off int64) (Placed, bool) {
	k, v, ok := s.tree.floor(uint64(off))
	if !ok || k+uint64(v.len) <= uint64(off) {
		return Placed{}, false
	}
	p := s.pieceOf(k, v)
	return Placed{Extent: p.Extent, Record: p.Record, Skip: p.Skip, Version: p.Version, Seq: p.Seq, Tag: p.Tag}, true
}

// span appends to placed the pieces held inside e, clipped to it, and to
// missing the exact gaps between them, both in offset order. Neighbouring
// pieces of one record that differ only in their offloaded bit are returned as
// one, so nothing a read is told depends on the bit.
func (s *heldSet) span(e core.Extent, placed []Placed, missing []core.Extent) ([]Placed, []core.Extent) {
	if e.Len <= 0 {
		return placed, missing
	}
	first, cursor := len(placed), e.Off
	s.visit(e, func(p Piece) bool {
		q := clip(p, e)
		if q.Extent.Off > cursor {
			missing = append(missing, core.Extent{Off: cursor, Len: q.Extent.Off - cursor})
		}
		cursor = q.Extent.Off + q.Extent.Len
		// The version test, as in joins, only guards against a caller that
		// names one record with two versions.
		if n := len(placed); n > first {
			if last := &placed[n-1]; last.Extent.Off+last.Extent.Len == q.Extent.Off &&
				last.Record == q.Record && last.Version == q.Version && last.Seq == q.Seq &&
				uint64(last.Skip)+uint64(last.Extent.Len) == uint64(q.Skip) {
				last.Extent.Len += q.Extent.Len
				return true
			}
		}
		placed = append(placed, Placed{Extent: q.Extent, Record: q.Record, Skip: q.Skip, Version: q.Version, Seq: q.Seq, Tag: q.Tag})
		return true
	})
	if end := e.Off + e.Len; end > cursor {
		missing = append(missing, core.Extent{Off: cursor, Len: end - cursor})
	}
	return placed, missing
}

// gaps counts the absent sub-extents of e: the gaps a fill of e would hold.
// Like the other reads it changes nothing, and it allocates nothing, so
// admission can run it under the file's read lock; the count it returns is an
// upper bound on the entries the fill's put calls would add, exact unless a
// put joins a neighbour of the same record.
func (s *heldSet) gaps(e core.Extent) int64 {
	var n int64
	cursor := e.Off
	s.visit(e, func(p Piece) bool {
		lo := max(p.Extent.Off, e.Off)
		hi := min(p.Extent.Off+p.Extent.Len, e.Off+e.Len)
		if lo > cursor {
			n++
		}
		cursor = max(cursor, hi)
		return true
	})
	if e.Len > 0 && e.Off+e.Len > cursor {
		n++
	}
	return n
}

// straddle reports whether e covers the middle of one piece, ending inside it
// at both ends: the shape whose removal splits the piece in two. It costs one
// descent, O(log n), like lookup, and allocates nothing. A zero-length e
// never straddles.
func (s *heldSet) straddle(e core.Extent) bool {
	if e.Len <= 0 {
		return false
	}
	k, v, ok := s.tree.floor(uint64(e.Off))
	return ok && k < uint64(e.Off) && k+uint64(v.len) > uint64(e.Off+e.Len)
}

// insert holds p as a client write: dirty, superseding whatever was held in
// its extent. A piece it covers whole is dropped, and one it covers in part is
// narrowed, or split in three when p lies inside it. It takes no offloaded
// bit, so a write can never hold content that eviction may drop.
func (s *heldSet) insert(p Placed) {
	if p.Extent.Len <= 0 {
		return
	}
	s.noteOver(p.Extent, p.Version)
	s.times.note(p.Version.Counter, p.At)
	s.put(Piece{Extent: p.Extent, Record: p.Record, Skip: p.Skip, Version: p.Version, Seq: p.Seq, Tag: p.Tag})
}

// fill holds p, marked offloaded, only where nothing is held: a held piece
// keeps its record, version and bit. Like every Placed, p names one extent
// of one record, whose bytes sit in p.Record from p.Skip on; the gaps take
// the matching parts of it. A fill that packs several absent extents into one
// record calls fill once for each of them, with each one's own skip.
//
// It knows nothing of removal markers, which live beside the set: a fill of
// a file goes through file.fill, which keeps it out of every extent a newer
// marker covers.
func (s *heldSet) fill(p Placed) {
	s.work = s.work[:0]
	cursor, end := p.Extent.Off, p.Extent.Off+p.Extent.Len
	gap := func(lo, hi int64) {
		s.work = append(s.work, Piece{
			Extent:    core.Extent{Off: lo, Len: hi - lo},
			Record:    p.Record,
			Skip:      p.Skip + uint32(lo-p.Extent.Off),
			Version:   p.Version,
			Seq:       p.Seq,
			Offloaded: true,
			Tag:       p.Tag,
		})
	}
	s.visit(p.Extent, func(q Piece) bool {
		if q.Extent.Off > cursor {
			gap(cursor, q.Extent.Off)
		}
		cursor = q.Extent.Off + q.Extent.Len
		return true
	})
	if end > cursor {
		gap(cursor, end)
	}
	for _, q := range s.work {
		s.put(q)
	}
}

// allOffloaded reports whether every piece held inside e has its offloaded
// bit set. A gap has no bit and does not make it false.
func (s *heldSet) allOffloaded(e core.Extent) bool {
	all := true
	s.visit(e, func(p Piece) bool {
		all = p.Offloaded
		return all
	})
	return all
}

// release stops holding e, splitting or narrowing the pieces it covers in
// part, and appends to out each piece released with its version, which the
// release records name. It leaves no marker. It is refused with
// ErrNotOffloaded, changing nothing, when any piece held inside e is not
// offloaded.
//
// decision: a gap inside e is not a refusal. Nothing is held there, so there
// is no content whose only copy a release could drop, and refusing would stop
// an eviction over an extent part of which was already released or never
// filled. Revisit if a caller is found to need "release exactly what I name"
// to fail when part of it is gone.
func (s *heldSet) release(e core.Extent, out []core.Held) ([]core.Held, error) {
	if !s.allOffloaded(e) {
		return out, ErrNotOffloaded
	}
	s.visit(e, func(p Piece) bool {
		q := clip(p, e)
		out = append(out, core.Held{Extent: q.Extent, Version: q.Version})
		return true
	})
	s.cut(e)
	return out, nil
}

// markOffloaded sets the offloaded bit of the content held inside e whose
// version lies in [oldest, newest], and only inside e, splitting a piece at
// e's ends. A newer version written over reported content stays dirty: the
// report is about the bytes that were offloaded, not the ones that replaced
// them. It returns the number of pieces it marked, and costs O(log n) per
// piece, never a scan of the file's other pieces.
//
// ponytail: each marked piece goes through put, about nine descents: cutting,
// setting and checking both ends for a merge. A piece the report covers whole
// could have its bit flipped in place and its two ends checked, about half
// that. Do so when report cost shows in a profile of offload.
func (s *heldSet) markOffloaded(e core.Extent, oldest, newest core.Version) int {
	s.work = s.work[:0]
	s.visit(e, func(p Piece) bool {
		if !p.Offloaded && p.Version.Compare(oldest) >= 0 && p.Version.Compare(newest) <= 0 {
			q := clip(p, e)
			q.Offloaded = true
			s.work = append(s.work, q)
		}
		return true
	})
	for _, q := range s.work {
		s.put(q)
	}
	return len(s.work)
}

// unmarkedOver returns the largest unmarked prefix of e: the bytes no held
// piece covers at a version at or below v with its offloaded bit already
// set — such a piece is one an earlier report of the same pass marked, and
// a repeat of it has nothing to append for it or for anything above it in
// e, since every piece the walk meets on the way down from e's end was
// unmarked. One lookup finds the piece covering e's end and each earlier
// one steps backwards through the pieces e itself covers, so the cost is a
// lookup plus the pieces the mark covers, never the file's other pieces.
// The prefix is empty where a marked piece already covers e's start.
func (s *heldSet) unmarkedOver(e core.Extent, v core.Version) core.Extent {
	at := uint64(e.Off)
	end := uint64(e.Off + e.Len)
	k, h, ok := s.tree.floor(end - 1)
	for ok && k+uint64(h.len) > at {
		if h.offloaded && (core.Version{Counter: h.counter}).Compare(v) <= 0 {
			// A marked piece intersects [at, end): nothing above its start
			// in this mark's range is unmarked. Where it covers e's start
			// the prefix is empty; where it begins inside e the bytes
			// before it are the prefix.
			if k <= at {
				return core.Extent{Off: e.Off, Len: 0}
			}
			return core.Extent{Off: e.Off, Len: int64(k) - e.Off}
		}
		if k == 0 {
			// No piece sits below the first one; floor's key argument would
			// wrap around the tree's unsigned keys, so the walk ends here.
			break
		}
		k, h, ok = s.tree.floor(k - 1)
	}
	return e
}

// unmark clears the offloaded bit of the content held inside e whose version
// is at most newest, and only inside e, splitting a piece at e's ends. It
// returns the number of pieces it cleared, and costs O(log n) per piece, like
// markOffloaded. Each cleared part goes back through put, so accounting and
// the index agree and neighbours that now agree join as one entry.
func (s *heldSet) unmark(e core.Extent, newest core.Version) int {
	s.work = s.work[:0]
	s.visit(e, func(p Piece) bool {
		if p.Offloaded && p.Version.Compare(newest) <= 0 {
			q := clip(p, e)
			q.Offloaded = false
			s.work = append(s.work, q)
		}
		return true
	})
	for _, q := range s.work {
		s.put(q)
	}
	return len(s.work)
}

// markSweep applies one MarkOffloaded extent e at the versions [oldest,
// newest]: every piece inside e older than oldest — restored content the ref
// does not cover — is dropped and returned, and every piece whose version
// lies in the band has its offloaded bit set, never cleared. It returns the
// dropped pieces, how many pieces it marked and the highest version among
// them, and costs O(log n) per piece. The dropped pieces are cut by their
// record alone; the content below each one is the synced loss marker's cut,
// which the caller leaves once its loss record is placed.
//
// decision: the drop is the record's pieces alone, never the corruption
// handler's copy-and-window cascade — a lift of what the piece superseded, a
// repoint to a copy, a take from a pending window. A piece this old is
// content a restored segment brought back, whose record synced long before
// its superseded content was lifted, and a reader never reaches it through a
// copy; nothing the cascade decides can change the reach of the drop, and
// where the record is younger than that — content of this journal's own
// in-flight writes, a shape no ref covers — the loss record carries the
// unsynced flag and the window's own failure owns whatever follows.
// Overturned by a stale rule that must drop content a snapshot hold keeps,
// which the lift's rules, not this sweep, own.
func (s *heldSet) markSweep(e core.Extent, oldest, newest core.Version) (stale []Piece, n int, top core.Version) {
	s.work = s.work[:0]
	var drop []core.Seq
	seen := map[core.Seq]bool{}
	s.visit(e, func(p Piece) bool {
		if p.Version.Compare(oldest) < 0 {
			if !seen[p.Seq] {
				seen[p.Seq] = true
				drop = append(drop, p.Seq)
			}
			return true
		}
		if !p.Offloaded && p.Version.Compare(newest) <= 0 {
			q := clip(p, e)
			q.Offloaded = true
			s.work = append(s.work, q)
			n++
			if p.Version.Compare(top) > 0 {
				top = p.Version
			}
		}
		return true
	})
	for _, q := range s.work {
		s.put(q)
	}
	for _, seq := range drop {
		// decision: the drop takes the record whole, though the caller named
		// only part of it. Every piece of a record shares its version, so a
		// piece below oldest makes its record's every held piece stale, and
		// recovery withholds the named seq whole in any case — a runtime cut
		// of the named part alone would disagree with the reopen, silently
		// losing the rest for the caller's own bytes. The stale list carries
		// every piece the cut took, so the caller's losses report the whole
		// drop. Overturned by a recovery that clips a stale loss to the
		// extent it names, as it clips a superseded one.
		for _, q := range s.piecesOfSeq(seq) {
			stale = append(stale, q)
			s.cutSeq(q.Extent, q.Seq)
		}
	}
	return stale, n, top
}

// piecesOfSeq returns the held pieces of record seq, whole and unclipped, in
// offset order.
//
// ponytail: it walks the file's whole held set once per dropped record, so a
// mark dropping R records over P pieces costs O(R·P) under the file's append
// lock — a slow no-op for a mark that names much, since each walk itself cuts
// what it finds. Start it at the first stale piece's payload start — the
// record's extent runs back from it by the piece's skip — or index the
// pieces by record, when a mark over many small records shows in a profile.
func (s *heldSet) piecesOfSeq(seq core.Seq) []Piece {
	var out []Piece
	s.visit(whole, func(p Piece) bool {
		if p.Seq == seq {
			out = append(out, p)
		}
		return true
	})
	return out
}

// unmarkAll clears the offloaded bit of every marked piece inside e and
// returns how many it cleared and the highest version among them. Each
// cleared part goes back through put, as unmark's do, so accounting and the
// index agree and neighbours that agree join as one entry.
func (s *heldSet) unmarkAll(e core.Extent) (n int, top core.Version) {
	s.work = s.work[:0]
	s.visit(e, func(p Piece) bool {
		if p.Offloaded {
			q := clip(p, e)
			q.Offloaded = false
			s.work = append(s.work, q)
			n++
			if p.Version.Compare(top) > 0 {
				top = p.Version
			}
		}
		return true
	})
	for _, q := range s.work {
		s.put(q)
	}
	return n, top
}

// cutSeq stops holding the pieces of record seq inside e, whatever their
// version, and leaves the rest alone: the reach a mark's stale drop takes,
// where the content below a piece is the synced loss marker's cut.
func (s *heldSet) cutSeq(e core.Extent, seq core.Seq) {
	s.work = s.work[:0]
	s.visit(e, func(p Piece) bool {
		if p.Seq == seq {
			s.work = append(s.work, clip(p, e))
		}
		return true
	})
	for _, p := range s.work {
		s.cut(p.Extent)
	}
}

// repoint moves the pieces inside e held from record from to record to, whose
// payload holds e's bytes from skip on, keeping their extents and versions
// and skipping to where the move names. seq is the sequence number the moved
// pieces answer at to — a repack copy carries a fresh number of its own, which
// a read's header check demands the pieces name; zero keeps each piece's own
// number, the move of a record re-appended after a failed sync, whose copy is
// the same record at a new place. Pieces of one record moved into one record
// join as one entry; pieces of records with other sequence numbers stay apart.
// Only pieces of from move, so carrying forward a header-only record, which no
// piece is held from, changes nothing. It returns the number of pieces moved.
func (s *heldSet) repoint(e core.Extent, from, to RecordAt, skip uint32, seq core.Seq) int {
	s.work = s.work[:0]
	s.visit(e, func(p Piece) bool {
		if p.Record == from {
			q := clip(p, e)
			q.Record, q.Skip = to, skip+uint32(q.Extent.Off-e.Off)
			if seq != 0 {
				q.Seq = seq
			}
			s.work = append(s.work, q)
		}
		return true
	})
	for _, q := range s.work {
		s.put(q)
	}
	return len(s.work)
}

// pieces appends every piece to out, in offset order. It costs O(n).
func (s *heldSet) pieces(out []Piece) []Piece {
	s.tree.ascend(0, func(k uint64, v held) bool {
		out = append(out, s.pieceOf(k, v))
		return true
	})
	return out
}

// put holds p over whatever is held in its extent, then merges it with a
// neighbour it joins.
//
// decision: p is counted before what it supersedes is cut, not after. The
// counters are read with no lock, and this is the shape of nearly every write:
// counting the cut first would let a concurrent read — reclamation's candidacy,
// which selects a segment on a zero — see a live segment count zero. The double
// count is transient and the totals agree once the update ends.
func (s *heldSet) put(p Piece) {
	if p.Extent.Len > 0 {
		s.bytes += p.Extent.Len
		if !p.Offloaded {
			s.dirty += p.Extent.Len
			s.times.add(p.Version.Counter, p.Extent.Len)
		}
		if s.acct != nil {
			s.acct.add(p.Record.Segment, p.Extent.Len, 0)
		}
	}
	if s.of != nil {
		s.of.newest.raise(p.Record, p.Extent)
	}
	s.cut(p.Extent)
	s.tree.set(uint64(p.Extent.Off), s.toHeld(p))
	s.coalesce(p.Extent.Off + p.Extent.Len)
	s.coalesce(p.Extent.Off)
}

// unplace drops the pieces inside e whose placement is rec itself, and every
// other piece there keeps its extent: a later record's content overlapped by
// e stays held, as does a copy of the record's placed elsewhere by pieces the
// rebuild kept. This is the removal of a placement, never the restore of what
// the placement replaced — content the record superseded was cut when it was
// replayed, and nothing holds a copy of it to put back.
func (s *heldSet) unplace(rec RecordAt, e core.Extent) {
	if e.Len <= 0 {
		return
	}
	// The matches are collected into s.work, not s.scratch, for cut below
	// refills s.scratch as it drops each piece — the loop must not range
	// over what cut rewrites under it.
	s.work = s.work[:0]
	s.visit(e, func(p Piece) bool {
		if p.Record == rec {
			s.work = append(s.work, p)
		}
		return true
	})
	for _, p := range s.work {
		s.cut(p.Extent)
	}
}

// cutBelow stops holding the parts inside e of every piece whose version is
// below v, whatever its offloaded bit, and keeps the rest: a removal marker's
// rule. At run time a removal's version is above everything held, so it cuts
// all of e; a rebuild applying records in any order can meet content at or
// above it, which stays. It costs O(log n) per piece cut.
func (s *heldSet) cutBelow(e core.Extent, v core.Version) {
	s.work = s.work[:0]
	s.visit(e, func(p Piece) bool {
		if p.Version.Compare(v) < 0 {
			s.work = append(s.work, clip(p, e))
		}
		return true
	})
	for _, p := range s.work {
		s.cut(p.Extent)
	}
}

// cutSuperseded stops holding the parts inside e the superseded loss's own
// rule excludes: content strictly below the loss's version, like any cut,
// and the record the loss names by its sequence number, whatever its
// version — the writer's convention sets the loss record's version to the
// dropped record's own, so the version clause alone never reaches it and
// the sequence clause is what excludes it over e. A different record at the
// loss's exact version over e, one the loss does not name, stays held, for
// the loss said the dropped content was superseded and nothing about its
// neighbours. It costs O(log n) per piece cut.
func (s *heldSet) cutSuperseded(e core.Extent, v core.Version, dropped core.Seq) {
	s.work = s.work[:0]
	s.visit(e, func(p Piece) bool {
		if p.Version.Compare(v) < 0 || p.Seq == dropped {
			s.work = append(s.work, clip(p, e))
		}
		return true
	})
	for _, p := range s.work {
		s.cut(p.Extent)
	}
}

// cut stops holding e: pieces inside it are dropped, and pieces crossing its
// ends keep their parts outside it.
func (s *heldSet) cut(e core.Extent) {
	s.scratch = s.scratch[:0]
	s.visit(e, func(p Piece) bool {
		s.scratch = append(s.scratch, p)
		return true
	})
	end := e.Off + e.Len
	for _, p := range s.scratch {
		pend := p.Extent.Off + p.Extent.Len
		// Only the intersection of p and e stops being held: the head and
		// tail the loop below writes back in place never leave the counters,
		// since the writes below do not account, so there is nothing to add
		// back for them. A hook that subtracted p whole here would count the
		// head and tail twice over.
		if n := min(pend, end) - max(p.Extent.Off, e.Off); n > 0 {
			s.bytes -= n
			if !p.Offloaded {
				s.dirty -= n
				s.times.add(p.Version.Counter, -n)
			}
			if s.acct != nil {
				s.acct.add(p.Record.Segment, -n, 0)
				if s.touched != nil {
					s.touched.note(p.Record.Segment)
				}
			}
		}
		if p.Extent.Off < e.Off {
			head := p
			head.Extent.Len = e.Off - p.Extent.Off
			s.tree.set(uint64(p.Extent.Off), s.toHeld(head))
		} else {
			s.tree.delete(uint64(p.Extent.Off))
		}
		if pend > end {
			tail := clip(p, core.Extent{Off: end, Len: pend - end})
			if plantSplitBug && p.Extent.Off < e.Off {
				// The planted bug: the tail of a three-way split keeps the piece's
				// first payload byte instead of advancing past the cut.
				tail.Skip = p.Skip
			}
			s.tree.set(uint64(end), s.toHeld(tail))
		}
	}
}

// dropSide removes every piece of the set on the named side of a rivalled
// file — the rival's where side is true, the owner's where it is false —
// whole: the subtractive accounting cut keeps per piece, and no head or tail
// splitting is needed, the removal covering the file's whole span. Pieces of
// the other side pass untouched, keeping their bytes, their bounds and their
// places: the forget of one side of a rivalled file takes its own records
// alone. A bare set drops nothing it cannot name a side for — its pieces'
// sides all read false — the dropSide(false) of an owner's forget.
func (s *heldSet) dropSide(side bool) {
	if s.of == nil {
		return
	}
	s.scratch = s.scratch[:0]
	s.visit(core.Extent{Off: 0, Len: math.MaxInt64}, func(p Piece) bool {
		if s.of.rivalled && ((p.Tag == s.of.rival) == side) {
			s.scratch = append(s.scratch, p)
		}
		return true
	})
	for _, p := range s.scratch {
		n := p.Extent.Len
		s.bytes -= n
		if !p.Offloaded {
			s.dirty -= n
			s.times.add(p.Version.Counter, -n)
		}
		if s.acct != nil {
			s.acct.add(p.Record.Segment, -n, 0)
			if s.touched != nil {
				s.touched.note(p.Record.Segment)
			}
		}
		s.tree.delete(uint64(p.Extent.Off))
	}
}

// coalesce merges the piece starting at off into the one ending there, when
// it continues it as one piece of one record. The two pieces are of one record,
// so the merge moves no bytes between segments and needs no accounting.
func (s *heldSet) coalesce(off int64) {
	if off <= 0 {
		return
	}
	at := uint64(off)
	k, r, ok := s.tree.floor(at)
	if !ok || k != at {
		return
	}
	lk, l, ok := s.tree.floor(at - 1)
	if !ok || lk+uint64(l.len) != at || !l.joins(r) {
		return
	}
	s.tree.delete(at)
	l.len += r.len
	s.tree.set(lk, l)
}
