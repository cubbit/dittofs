package index

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
)

// RecordKind is the kind of an on-disk record the rebuild interprets. The
// values are the builder's own, in no on-disk order.
//
// decision: loss, forget, hold, unhold and stamp records are not kinds the
// rebuild interprets, so they have no value here and need not be fed to the
// builder. Those kinds change what earlier records mean by rules of their
// own — a loss record's reasons, a forget record's tag, a stamp's committed
// versions — and no rule of the index covers them. The recovery code that
// reads them decides and feeds what its decision needs: retained pieces
// through Retain, nothing for a record whose meaning ends on the disk.
// Overturned when those rules land in the index and must hold at the
// rebuild too.
type RecordKind uint8

const (
	RecWrite RecordKind = iota + 1
	RecFill
	RecRelease
	RecTruncate
	RecDeallocate
	RecDelete
	RecCloneTarget
	RecOffloaded
	RecUnmark
)

// Record is one record as recovery reads its header: what the rebuild needs
// of it, nothing more. Segment and At are where the record sits, for the
// drop ranges and the read-out; Off and Len are the header's file offset and
// length, which by kind are:
//
//	write, fill, release, offloaded, unmark: the extent the record covers
//	deallocate: the extent punched
//	truncate: Off is the new size, Len is 0
//	delete: both 0 — the removal runs to the end of the file
//	clone target: DstOff and Len of the spec
//
// A write or fill record's payload starts at its extent's first byte, so a
// rebuilt piece's Skip is 0.
type Record struct {
	Kind     RecordKind
	File     core.FileID
	Tag      core.ShareTag
	Segment  core.SegmentID
	At       uint32
	Off, Len int64
	Numbers  Numbers
	Suspend  core.TimeMask       // removal and clone records' suspended-times mask
	Layout   format.RecordLayout // the record's checksum layout on disk
	Clone    *core.CloneSpec     // RecCloneTarget only
}

// errRebuilt is returned by Feed and Retain once Finish has begun: a shard
// it drained will never replay a buffer again, so a record or piece fed
// after it would be lost, and the call is refused rather than silently
// dropped. It is returned whether Finish succeeds or a replay errors.
var errRebuilt = errors.New("index: rebuild already finished")

// bufRec is one buffered record, compact beside Record: what the replay and
// the note pass need, with the tag the marks and notes read back.
type bufRec struct {
	kind    RecordKind
	tag     core.ShareTag
	seg     core.SegmentID
	at      uint32
	off, n  int64
	numbers Numbers
	suspend core.TimeMask
	clone   *core.CloneSpec
}

// keepBuf is one buffered retained piece, with its file.
type keepBuf struct {
	file core.FileID
	p    Retained
}

// markBuf is one buffered live hold mark, with its file.
type markBuf struct {
	file core.FileID
	m    HoldMark
}

// stampBuf is one buffered stamp, with its file.
type stampBuf struct {
	file core.FileID
	s    Stamp
}

// rebuildShard is one shard of a rebuilder: the files hashing to it, each
// with its buffered records, and the retained pieces waiting for their
// files, behind one mutex held only to look up or append. Two shards never
// touch the same file, so their buffers replay independently.
type rebuildShard struct {
	// decision: mu is a leaf mutex outside the six lock domains, held for a
	// buffer append, a drained mark or the swap that takes the buffers, and
	// never across I/O or another lock.
	mu sync.Mutex
	// drained marks the shard Finish has taken the buffers of, under mu. A
	// feeder arriving after that would append to a buffer nobody replays,
	// so Feed and Retain refuse it under the same lock instead of losing
	// the record with a nil.
	drained bool
	bufs    map[core.FileID][]bufRec
	// notes are the withheld placements, per file, noted in sequence order
	// beside the fed records and never folded.
	notes map[core.FileID][]bufRec
	keeps []keepBuf
	// marks are the live snapshot hold marks buffered for this shard's
	// files, raised by HoldMark before Finish: the retained-extent fold
	// reads them at each file's replay, so a write's supersede keeps the
	// pieces a mark covers (RFC 1 §3.11).
	marks []markBuf
	// stamps are the stamps buffered for this shard's files, in the order
	// the open fed them — the records' sequence order — which each file's
	// replay keeps as the order its lookups read.
	stamps []stampBuf
}

// rebuilder turns the records recovery finds on disk into the index,
// whatever order they were fed in.
//
// ponytail: every record is buffered, about 70 bytes each, until Finish, so
// a journal with 10^7 records holds about 700 MB while it rebuilds. Upgrade
// to per-segment partial indexes merged by precedence, or to a seq-aware
// insert, when a rebuild's peak memory shows in a profile of a large
// journal's open.
//
// decision: concurrent feeders, not per-segment partial results merged at
// Finish. The feeders appending to shard buffers is one lock per 1/64 of
// the FileIDs held for one append, and the replay is the runtime's own
// operations under each file's lock, so nothing new must hold at a rebuild.
// Merging partial indexes would trade the peak memory above for a second
// implementation of every runtime operation, one that takes precedence into
// itself. Revisit if a profile shows the shard lock contended by enough
// feeders on one shard.
type rebuilder struct {
	fs  *files
	ctr *Counters
	// shards are keyed like fs's: a file's buffers sit in the shard that
	// holds its entry, so Finish's workers and the file map agree on the
	// split.
	shards [fileShards]*rebuildShard
	// finishing claims the builder for Finish: one call wins the
	// CompareAndSwap and runs the rebuild — every other, from the moment
	// the claim lands to the end of the process, is refused with
	// errRebuilt before it touches anything, counters included. Only a
	// floor the check above already admitted reaches the claim, so the
	// claim is never released: nothing after it can leave the builder
	// open again.
	finishing atomic.Bool
}

// newRebuilder returns a builder that rebuilds into fs and ctr, the index
// and counters the caller built. The extent bound set on fs is the one the
// result respects — the rebuild itself never consults it, so a rebuild
// over the bound succeeds and reports the true count.
func newRebuilder(fs *files, ctr *Counters) *rebuilder {
	b := &rebuilder{fs: fs, ctr: ctr}
	for i := range b.shards {
		b.shards[i] = &rebuildShard{}
	}
	return b
}

// Rebuilder is the exported handle over the recovery rebuild: the records
// recovery finds on disk, fed in any order and applied to the index at
// Finish with their marker and drop-range state built whole, which is how
// the journal's open will plant the state a reclamation tracker answers
// over. Index.Rebuilder makes one.
//
// decision: the handle is exported for the open's rebuild, which recovery
// drives, and for the reclaim tests. It is the only exported path that builds
// state the way recovery does — records fed, then Finish building every
// marker and drop range whole, header-only truncates and releases at a chosen
// pair included — where ApplyRemoval, WriteRetain and Lose build the running
// journal's state one call at a time.
type Rebuilder struct{ b *rebuilder }

// Rebuilder returns a builder that rebuilds into ix, observing its records'
// numbers in ctr — the counters the journal owns beside its index.
func (ix *Index) Rebuilder(ctr *Counters) *Rebuilder {
	return &Rebuilder{b: newRebuilder(&ix.fs, ctr)}
}

// Feed buffers one record found on disk, as the unexported builder does.
func (r *Rebuilder) Feed(rec Record) error { return r.b.Feed(rec) }

// Retain buffers one retained piece the caller computed, as the unexported
// builder does.
func (r *Rebuilder) Retain(id core.FileID, p Retained) error { return r.b.Retain(id, p) }

// HoldMark buffers one live snapshot hold mark for id — the folded answer of
// the hold, unhold and stamp records on disk, the mark's version the version
// its hold record's header says existence had committed up to. The file's
// replay keeps, retained, every piece the supersede of a write at or below
// the mark covers whose offloaded bit was unset when the superseding record
// appended (RFC 1 §3.11, RFC 28 §3.1); everything else the write's replay
// retained, the durable lift's rule drops, for the rebuild has no window to
// keep it for. Once Finish has begun the mark is refused with errRebuilt: a
// mark arriving after the shard replayed names a file whose retained pieces
// were pruned without it.
func (r *Rebuilder) HoldMark(id core.FileID, m HoldMark) error {
	s := r.b.shards[hashID(id)>>(64-fileShardBits)]
	s.mu.Lock()
	if s.drained {
		s.mu.Unlock()
		return errRebuilt
	}
	s.marks = append(s.marks, markBuf{file: id, m: m})
	s.mu.Unlock()
	return nil
}

// Stamp buffers one stamp for id, the fact of one effective stamp record on
// disk. The open feeds a file's stamps in their records' sequence order, the
// order the file's existence commits made them. Once Finish has begun it is
// refused with errRebuilt, as HoldMark is.
func (r *Rebuilder) Stamp(id core.FileID, st Stamp) error {
	s := r.b.shards[hashID(id)>>(64-fileShardBits)]
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drained {
		return errRebuilt
	}
	s.stamps = append(s.stamps, stampBuf{file: id, s: st})
	return nil
}

// Note buffers a withheld record's placement for the note pass: its segment,
// tag and extent are noted in sequence order beside the fed records, creating
// the entry when the record is the file's only one on disk, while the content
// fold skips it. Once Finish has begun it is refused with errRebuilt, as Feed
// is.
func (r *Rebuilder) Note(tag core.ShareTag, file core.FileID, seg core.SegmentID, at uint32, e core.Extent, n Numbers) error {
	return r.b.Note(tag, file, seg, at, e, n)
}

// Finish applies everything fed, in the precedence of the records, and ends
// the builder, as the unexported builder does.
func (r *Rebuilder) Finish(floor core.Version) error { return r.b.Finish(floor) }

// Feed buffers one record found on disk. A header that verified but names
// an impossible shape — an extent its kind cannot carry, an unknown kind, a
// spec that disagrees with its extent — is damage or another writer, so it
// is refused and nothing is buffered; the same is true of a record whose
// shard Finish has drained. The counters move only once the shard's buffer
// has taken the record, so a refused one raises neither. After Finish has
// begun it returns errRebuilt, whatever the record's shape.
func (b *rebuilder) Feed(r Record) error {
	// The claim runs before the validation, so a caller racing a Finish
	// hears the rebuild is over rather than a validation error the
	// record's shape did not earn — a record whose shard Finish is
	// currently replaying is refused here, not half-validated first.
	if b.finishing.Load() {
		return errRebuilt
	}
	switch r.Kind {
	case RecWrite, RecFill, RecRelease, RecOffloaded, RecUnmark:
		if r.Len == 0 {
			return fmt.Errorf("%w: a kind %d record with no extent", core.ErrUnknownFormat, r.Kind)
		}
	case RecDeallocate, RecCloneTarget:
		if r.Len == 0 {
			return core.ErrZeroLength
		}
		if r.Kind == RecCloneTarget && (r.Clone == nil || r.Clone.DstOff != r.Off || r.Clone.Len != r.Len) {
			return fmt.Errorf("%w: a clone target record whose spec disagrees with its extent", core.ErrUnknownFormat)
		}
	case RecTruncate:
		if r.Len != 0 {
			return fmt.Errorf("%w: a truncate record with a length", core.ErrUnknownFormat)
		}
	case RecDelete:
		if r.Off != 0 || r.Len != 0 {
			return fmt.Errorf("%w: a delete record with an extent", core.ErrUnknownFormat)
		}
	default:
		return fmt.Errorf("%w: record kind %d", core.ErrUnknownFormat, r.Kind)
	}
	if r.Kind != RecCloneTarget && r.Clone != nil {
		return fmt.Errorf("%w: a clone spec on a kind %d record", core.ErrUnknownFormat, r.Kind)
	}
	// A write or fill longer than a segment cannot sit in one: its payload
	// would run past the segment's end, and the piece's placement could
	// not name it.
	if (r.Kind == RecWrite || r.Kind == RecFill) && r.Len > core.SegmentCap {
		return fmt.Errorf("%w: a kind %d record longer than a segment", core.ErrUnknownFormat, r.Kind)
	}
	if r.Off < 0 || r.Len < 0 || r.Off > math.MaxInt64-r.Len {
		return fmt.Errorf("%w: record extent [%d, +%d)", core.ErrUnknownFormat, r.Off, r.Len)
	}
	// A record carrying sequence number 0 is refused like one above the
	// greatest: the journal issues every kind of record a number from its one
	// counter, which starts at 1, so 0 comes from damage or another writer,
	// and a write held under it would fail the header check of every read of
	// its range until the next open. The check sits here and not in
	// Counters.Observe, which is handed numbers with no kind and is only ever
	// called from here.
	if r.Numbers.Seq == 0 {
		return fmt.Errorf("%w: a kind %d record with seq 0, below every number issued", core.ErrUnknownFormat, r.Kind)
	}
	s := b.shards[hashID(r.File)>>(64-fileShardBits)]
	s.mu.Lock()
	// A feeder that read finishing before the claim, then waited on this
	// lock while Finish drained the shard, is refused here: the drain
	// marked the shard under the same lock, so its record cannot land in
	// a buffer the replay has already taken. No test reaches this window
	// deterministically — it spans the claim and the drain, both inside
	// Finish — so it is pinned by the claim's handshake tests instead.
	if s.drained {
		s.mu.Unlock()
		return errRebuilt
	}
	// The record's numbers are observed only once its buffer has taken it:
	// a refused record raises no counter, so a caller draining after Finish
	// leaves the journal's next issue where the taken records left it.
	if err := b.ctr.Observe(r.Numbers); err != nil {
		s.mu.Unlock()
		return err
	}
	if s.bufs == nil {
		s.bufs = make(map[core.FileID][]bufRec)
	}
	s.bufs[r.File] = append(s.bufs[r.File], bufRec{
		kind: r.Kind, tag: r.Tag, seg: r.Segment, at: r.At, off: r.Off, n: r.Len,
		numbers: r.Numbers, suspend: r.Suspend, clone: r.Clone,
	})
	s.mu.Unlock()
	return nil
}

// Note buffers a withheld record's placement for the note pass only, without
// observing its numbers, which the caller folds with the other withheld ones.
func (b *rebuilder) Note(tag core.ShareTag, file core.FileID, seg core.SegmentID, at uint32, e core.Extent, n Numbers) error {
	if b.finishing.Load() {
		return errRebuilt
	}
	s := b.shards[hashID(file)>>(64-fileShardBits)]
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drained {
		return errRebuilt
	}
	if s.notes == nil {
		s.notes = make(map[core.FileID][]bufRec)
	}
	s.notes[file] = append(s.notes[file], bufRec{
		tag: tag, seg: seg, at: at, off: e.Off, n: e.Len,
		numbers: n,
	})
	return nil
}

// Retain buffers a retained piece the caller computed, with the offloaded
// bit the caller's rules gave it: a mark of held content never sets or
// clears it, because the mark names the offered bytes, which are held or
// filled, and not the superseded ones under them. The caller owns the bits
// of the pieces it hands over, offloaded and unmark records included: it
// re-reads those records alongside the rest, since its rules — not the
// replay's — decide which of them name kept content.
//
// decision: retained extents enter the rebuild by injection, not by the
// builder's interpreting hold, unhold, stamp, offloaded or unmark records.
// Which cuts are live, which versions a stamp has committed, which
// supersedes keep content and which offloaded record covers kept content
// are the snapshot-hold rules, and no requirement of the index covers
// them, so the caller that has read those records decides what is retained
// and hands the pieces over with their bits. Overturned when the hold rules
// land and need the superseded pieces the replay cuts, in which case the
// replay grows a hook at the cut computing what a hold keeps.
//
// The piece must carry its record's sequence number in r.Seq: a retained piece
// is held again as it is when its record fails, and a held entry with no
// sequence number fails every read's header check.
//
// Once Finish has begun the piece is refused with errRebuilt: a piece the
// shard has already drained would never reach the file it names.
func (b *rebuilder) Retain(id core.FileID, r Retained) error {
	s := b.shards[hashID(id)>>(64-fileShardBits)]
	s.mu.Lock()
	// The drained check is the whole lifetime: before Finish drains the
	// shard it admits, and a keep appended while Finish is between its
	// claim and this shard's drain is still taken by the replay; from the
	// drain on it refuses.
	if s.drained {
		s.mu.Unlock()
		return errRebuilt
	}
	s.keeps = append(s.keeps, keepBuf{file: id, p: r})
	s.mu.Unlock()
	return nil
}

// Finish applies everything fed, in the precedence of the records, and ends
// the builder. floor is the version floor the journal was opened with: the
// counters are raised above it, and every bucket starts at the higher of it
// and the highest version on disk, before any file is applied, so a file
// that settles mid-replay drops its change-version entry against a bucket
// already standing at the start. The shards replay in parallel; the first
// error a replay returns is kept and returned, and the shard that returned
// it stops while the others complete. A floor with a non-zero epoch is
// refused before the claim, so it changes nothing — not the counters, not
// the buckets, and no feeder is told the rebuild is over by a floor the
// builder went on to refuse — and the builder stays usable for a good
// floor, its buffers wherever the feeders left them. The loser of two good
// floors is refused before it raises anything.
func (b *rebuilder) Finish(floor core.Version) error {
	// The floor is checked before the claim: a refused floor never claims,
	// so a feeder racing a Finish that goes on to be refused is never
	// told the rebuild is over, and the builder stays open for a good one.
	if err := checkFloor(floor); err != nil {
		return err
	}
	// The claim resolves two racing Finishes on it alone: the loser is
	// refused before it raises the counters or stores anything, and an
	// openBuckets of its own could not lower the buckets the winner is
	// dropping entries against.
	if !b.finishing.CompareAndSwap(false, true) {
		return errRebuilt
	}
	// The floor was checked above, so this cannot refuse; the check is kept
	// rather than ignored with a blank, so a future reason it can refuses
	// loudly here instead of claiming a builder it cannot rebuild.
	if err := b.ctr.RaiseFloor(floor); err != nil {
		return err
	}
	// Every shard refuses feeds before the start is read, and each record
	// accepted before that was observed under its shard's lock — Observe
	// runs there — so the counters' high is the highest version on the
	// disk the rebuild replays, floor and feed together.
	for _, s := range b.shards {
		s.mu.Lock()
		s.drained = true
		s.mu.Unlock()
	}
	// RaiseFloor clamps the counter to the greatest version it ever
	// issues, so the start needs no clamp of its own.
	start := b.ctr.high.Load()
	b.fs.openBuckets(core.Version{Counter: start})

	workers := min(runtime.GOMAXPROCS(0), fileShards)
	var wg sync.WaitGroup
	var once sync.Once
	var first error
	next := make(chan int)
	for range workers {
		wg.Go(func() {
			for i := range next {
				if err := b.replayShard(b.shards[i]); err != nil {
					once.Do(func() { first = err })
				}
			}
		})
	}
	for i := range b.shards {
		next <- i
	}
	close(next)
	wg.Wait()
	return first
}

// replayShard applies the buffers of every file in one shard. The shards
// were all marked drained by Finish before the workers started, so a feeder
// racing the replay is already refused by the drained check rather than
// left holding a record nobody replays.
func (b *rebuilder) replayShard(s *rebuildShard) error {
	s.mu.Lock()
	bufs := s.bufs
	notes := s.notes
	keeps := s.keeps
	marks := s.marks
	stamps := s.stamps
	s.bufs, s.notes, s.keeps, s.marks, s.stamps = nil, nil, nil, nil, nil
	s.mu.Unlock()

	stampsBy := make(map[core.FileID][]Stamp)
	for _, sb := range stamps {
		stampsBy[sb.file] = append(stampsBy[sb.file], sb.s)
	}

	byFile := make(map[core.FileID][]Retained)
	for _, k := range keeps {
		byFile[k.file] = append(byFile[k.file], k.p)
	}
	marksBy := make(map[core.FileID][]HoldMark)
	for _, mb := range marks {
		marksBy[mb.file] = append(marksBy[mb.file], mb.m)
	}
	for id, recs := range bufs {
		// The buffer is freed as soon as the file is applied, so memory
		// falls while Finish runs.
		delete(bufs, id)
		nrecs := notes[id]
		delete(notes, id)
		if _, err := b.fs.update(id, func(f *file) error {
			f.stamps = stampsBy[id]
			return b.replayFile(f, id, recs, nrecs, byFile[id], marksBy[id])
		}); err != nil {
			return err
		}
		delete(byFile, id)
		delete(marksBy, id)
	}
	for id, nrecs := range notes {
		delete(notes, id)
		if _, err := b.fs.update(id, func(f *file) error {
			f.stamps = stampsBy[id]
			return b.replayFile(f, id, nil, nrecs, byFile[id], marksBy[id])
		}); err != nil {
			return err
		}
		delete(byFile, id)
		delete(marksBy, id)
	}
	// A retained piece can name a file whose records are elsewhere — one
	// the caller holds pieces for but fed no record of. It lands as the
	// caller gave it: no mark of this replay reaches a retained piece.
	for id, pieces := range byFile {
		if _, err := b.fs.update(id, func(f *file) error {
			f.stamps = stampsBy[id]
			return b.replayFile(f, id, nil, nil, pieces, marksBy[id])
		}); err != nil {
			return err
		}
		delete(marksBy, id)
	}
	return nil
}

// reachOf answers the span of the file a record's replay reached: the
// extent its kind names, or the removal to the end a truncate's and a
// delete's reach amounts to. It is the one per-kind rule: the note pass and
// every fold ask it, so neither can silently narrow the other.
func reachOf(kind RecordKind, off, n int64) core.Extent {
	switch kind {
	case RecTruncate:
		return toEnd(off)
	case RecDelete:
		return toEnd(0)
	default:
		return core.Extent{Off: off, Len: n}
	}
}

// Reach returns the file span the record covers, removes or replaces.
func (r Record) Reach() core.Extent { return reachOf(r.Kind, r.Off, r.Len) }

// replayFile rebuilds one file from its buffered records, under its lock.
// noteRecs are withheld placements noted beside the records in sequence order
// and never folded.
func (b *rebuilder) replayFile(f *file, id core.FileID, recs, noteRecs []bufRec, retained []Retained, marks []HoldMark) error {
	// A. Note every record's segment, tag and extent in the drop ranges,
	// in sequence order — the order the running journal notes records in
	// at append.
	//
	// decision: the drop ranges are noted in sequence order, as the running
	// journal notes them. Any two rebuilds of the same records give the
	// same ranges, whatever the feed order, because the sequence number
	// orders the notes alone. A rebuild against an incremental build is
	// compared for soundness only — every record covered, never under-
	// covering — because the ninth-range merge keeps the pair of the two
	// ranges with the smallest gap, which depends on the order records
	// arrive in, and the running journal notes a carried-forward record at
	// repack time while a rebuild notes it with its original numbers.
	// Overturned by a rule that keeps records rather than ranges, which
	// makes the merge's choice independent of arrival order.
	//
	// decision: every copy of a record is noted, its duplicates included.
	// Each copy sits in a segment that must keep the file's tag and its
	// ranges, so unnoting one would let that segment's unlink end the tag
	// while the copy is still on disk. Overturned by a rule that knows a
	// copy's segment by its id alone, which would not need the copy noted
	// to keep the unlink safe.
	//
	// decision: a rivalled file from a two-tag history is rebuilt rivalled,
	// not refused. The OtherShareError that noting a second tag returns
	// means two tags' records are on disk, and the file refusing every call
	// through either tag until one is forgotten is the correct rebuilt
	// state — the running journal's rival route reaches the same state only
	// through a fault, while a rebuild reaches it from records alone.
	// Overturned by a recovery rule that can tell which tag's records a
	// segment holds, which would let the rebuild keep the owner serving and
	// park the rival's records.
	notes := slices.Clone(recs)
	if len(noteRecs) > 0 {
		notes = append(notes, noteRecs...)
	}
	slices.SortStableFunc(notes, func(a, c bufRec) int {
		// The sequence number orders the notes; where two records carry
		// the same one — damage or another writer, the journal issues a
		// pair once — where they sit decides, so the noted order is a
		// total order and the owner among equal pairs does not depend on
		// the feed order.
		return cmp.Or(
			cmp.Compare(a.numbers.Seq, c.numbers.Seq),
			cmp.Compare(a.seg, c.seg),
			cmp.Compare(a.at, c.at),
		)
	})
	for _, r := range notes {
		e := core.Extent{Off: r.off, Len: r.n}
		if r.kind != 0 {
			e = reachOf(r.kind, r.off, r.n)
		}
		_ = f.recorded(r.seg, e, r.numbers, r.tag, id)
	}

	// The live hold marks go on before the fold, so the write replay below
	// reads them as it supersedes: a mark-covered piece a write supersedes
	// is retained, the bytes a snapshot still needs (RFC 1 §3.11, RFC 28
	// §3.1); everything else a write supersedes the running journal's
	// durable lift would drop, and the rebuild — which has no window to
	// read — retains nothing for, beside what the stamps keep for an
	// uncommitted successor (keeps). A stamp ends no piece a mark keeps:
	// the mark's version is the hold record's own word.
	f.holds = marks

	// The injected retained pieces go in with the bits their caller
	// computed, before the fold: the fold's writes retain their own
	// mark-covered pieces beside them, and no mark of this replay decides
	// a caller's piece.
	for _, r := range retained {
		f.retained.add(r)
	}

	// B, C and D: one fold, in precedence order.
	shadow, err := f.fold(recs)
	if err != nil || len(shadow) == 0 {
		return err
	}
	b.fs.shadowMu.Lock()
	defer b.fs.shadowMu.Unlock()
	if b.fs.shadowed == nil {
		b.fs.shadowed = map[core.FileID][]Piece{}
	}
	b.fs.shadowed[id] = append(b.fs.shadowed[id], shadow...)
	return nil
}

// TakeShadowed answers, once, the pieces of records the rebuild found under
// same-version copies of them with higher sequence numbers, per file: each
// record is still on disk, withdrawn by no loss record over those pieces,
// and a drop of a copy alone would let the next open serve the record's
// piece again, so the open hands them to the cut guard (SeedShadowed), whose
// drop names each with a loss clipped to that piece (RFC 1 section 7.2). A
// record shadowed only in part is answered over its shadowed pieces alone;
// the rest it still serves, and the clip leaves that rest alone. A second
// call answers nothing.
func (ix *Index) TakeShadowed() map[core.FileID][]Piece {
	ix.fs.shadowMu.Lock()
	defer ix.fs.shadowMu.Unlock()
	out := ix.fs.shadowed
	ix.fs.shadowed = nil
	return out
}

// fold applies recs to f, in place, and answers the pieces a write or fill
// cut that carry its own version under a lower sequence number from another
// place — a source a repack copy shadows — with the first error a removal
// raised: one
// pass of placings, cuts and removals in precedence order, then one pass of
// marks in sequence order, over the whole file: a write replays as the
// client write it is, its supersede runs noted and its write time taken; a
// removal leaves its marker, stops holding only content below its version
// and raises the file's change version, as the journal's own calls do.
//
// decision: records with equal numbers are one record, whatever its copy
// count — a header-only record carried forward by repack, a record
// re-appended after a failed sync whose original is still on disk. The
// journal never reissues a pair of numbers, so two records whose kind or
// extent differs can only be damage or another writer, and they collapse
// too, into the greater (segment, offset); every copy passes the note pass'
// ranges in the rebuild, so the drop ranges lose nothing here. The greater
// placement is kept because both copies carry the record's numbers, so they
// decide every read the same way, and the key only makes the fold
// deterministic. It is not always the newer home: a re-append at open into
// an older repack-reserve spare can be the lower one. Overturned if a read
// or a repack ever treats the two copies differently, such as a copy in a
// segment marked untrusted on disk.
//
// decision: an offloaded record reaches a retained piece of exactly its
// own version, never one below it. A mark names the bytes its record
// offered, at the version the offer carried there: the report of a
// superseded version a hold kept names that version, and so the rebuild
// sets that piece's bit and drops it as the running journal's report did
// (RFC 1 §3.11: recovery rebuilds the retained extents from the offloaded
// records too). A record of a newer version says nothing about the older
// bytes it superseded, and setting their bit would be the unsafe direction
// — the piece dropped before its snapshot's upload — so the held set's
// at-or-below rule stops at the held set. An unmark reaches no retained
// piece, as the running journal's unmark does not. Overturned by a mark
// that names several versions of one retained byte, which would need the
// range its record cannot carry.
func (f *file) fold(recs []bufRec) ([]Piece, error) {
	// B. Precedence order, a total order, so the replay below never
	// depends on the feed order.
	slices.SortFunc(recs, compareBufRec)

	kept := recs[:0]
	for i := 0; i < len(recs); {
		j := i + 1
		for j < len(recs) && sameRecord(recs[i], recs[j]) {
			j++
		}
		kept = append(kept, recs[j-1]) // the run's greatest (segment, offset)
		i = j
	}
	clear(recs[len(kept):])
	recs = kept

	// C. Replay every record ascending. When one is applied, everything
	// already applied carries a smaller (version, seq), so a cut is exactly
	// "this record outranks it", and anything applied later outranks it:
	// last applied wins is exactly precedence.
	marks := make([]bufRec, 0, len(recs))
	var shadow []Piece
	for _, r := range recs {
		e := reachOf(r.kind, r.off, r.n)
		at := RecordAt{Segment: r.seg, Offset: r.at}
		if r.kind == RecWrite || r.kind == RecFill {
			f.held.visit(e, func(p Piece) bool {
				if p.Record != at && p.Version.Compare(r.numbers.Version) == 0 && p.Seq < r.numbers.Seq {
					shadow = append(shadow, clip(p, e))
				}
				return true
			})
		}
		switch r.kind {
		case RecWrite:
			// decision: a rebuilt write retains only what a live hold
			// mark covers. The running journal's write retains everything
			// it supersedes and its durable lift drops the rest once the
			// record syncs, so the rebuild's answer is the lift's end
			// state: the pieces the marks keep are the write's retained
			// ones (Written with the bit the piece carried), and nothing
			// else is retained at all. A rebuilt write also carries no
			// write time: its dirty bytes carry zero in DirtyFiles and count
			// at the journal's open time in Stats.
			// decision: the fold keeps a covered piece whatever its bit,
			// since the bits are applied in D below, after the replay. D's
			// offloaded records of the piece's own version then mark it and
			// drop it, as the running journal's report or its lift did; a
			// piece whose bit a newer version's record set before the
			// supersede stays retained, for D's records reach retained
			// pieces at their own version only — an over-retention that
			// costs the segment's retained counters until the hold ends and
			// never serves a byte. The stamps keep what the running lift
			// kept for an uncommitted successor, read in their final state:
			// a successor a later stamp reached was dropped at that stamp.
			// Overturned by a rebuild that replays bits before content,
			// which would let this consult skip an offloaded piece.
			if len(f.holds) > 0 || len(f.stamps) > 0 {
				f.held.noteOver(e, r.numbers.Version)
				f.held.visit(e, func(p Piece) bool {
					if f.keeps(p.Version, r.numbers.Version, false) {
						f.retained.add(Retained{Piece: clip(p, e), By: r.numbers.Version, KeptBySnapshot: true})
					}
					return true
				})
			}
			f.write(Placed{Extent: e, Record: at, Version: r.numbers.Version, Seq: r.numbers.Seq, Tag: r.tag})
		case RecFill:
			// decision: a fill replays as a plain put. A fill record
			// covers exactly the extents that were absent when its journal
			// appended it, so where the runtime fill's only-where-absent
			// and marker masking decide the same bytes, the put is the
			// simpler replay: nothing lower in precedence sits inside the
			// fill's extent, and the markers above its version cut the put
			// piece by the same rule they masked the runtime fill with.
			// Overturned by a fill record whose extent names bytes its
			// journal still held when it appended the record, which the
			// mask would have left alone and a put supersedes.
			//
			// A fill's own mark, so an unmark's order against it matters
			// exactly as against a real offloaded record: filled content
			// enters the journal already offloaded, from the remote tier.
			f.held.put(Piece{Extent: e, Record: at, Skip: uint32(e.Off - r.off), Version: r.numbers.Version, Seq: r.numbers.Seq, Tag: r.tag})
			marks = append(marks, r)
		case RecRelease:
			// decision: a release replays as an unconditional cut. The
			// record is a fact of what its journal released; the not-
			// offloaded refusal belongs to the call that appended it, which
			// checked the bits before it wrote. Precedence keeps the cut
			// right: content above the release's pair is applied after it
			// and lands over the cut span. Overturned by content the
			// running journal kept inside a released span at a pair the
			// release outranks, which the cut would wrongly drop.
			f.held.cut(e)
		case RecTruncate, RecDeallocate, RecDelete, RecCloneTarget:
			switch r.kind {
			case RecTruncate:
				f.truncate(e.Off, r.numbers.Version, r.suspend)
			case RecDeallocate:
				if err := f.deallocate(e, r.numbers.Version, r.suspend); err != nil {
					return nil, err
				}
			case RecDelete:
				f.delete(r.numbers.Version, r.suspend)
			default:
				if err := f.cloneTarget(*r.clone, r.numbers.Version, r.suspend); err != nil {
					return nil, err
				}
			}
		case RecOffloaded, RecUnmark:
			// D below: a mark holds no content, so it changes nothing but
			// bits.
			marks = append(marks, r)
		}
	}

	// D. The offloaded-bit pass. Applied in sequence order, the highest
	// sequence number among the marks whose version is at or above a
	// piece's version decides its bit, which is the fold of the format's
	// recovery rule. A mark never touches content newer than its version,
	// and a piece's own record seq plays no part: a repack copy keeps the
	// bit its content had. Every piece inside the window entered by a put,
	// bit unset, so the fold of the marks reaching it decides every bit in
	// it from the same start the rebuild's pass began from.
	slices.SortStableFunc(marks, func(a, c bufRec) int {
		return cmp.Or(
			cmp.Compare(a.numbers.Seq, c.numbers.Seq),
			cmp.Compare(a.seg, c.seg),
			cmp.Compare(a.at, c.at),
		)
	})
	for _, r := range marks {
		e := core.Extent{Off: r.off, Len: r.n}
		v := r.numbers.Version
		if r.kind == RecUnmark {
			f.held.unmark(e, v)
		} else {
			f.held.markOffloaded(e, core.Version{}, v)
			f.retained.markOffloaded(e, v, v)
		}
	}
	// A kept piece whose offload commit a record reported leaves, as the
	// report's marking dropped it at run time.
	f.retained.drop(whole, func(r Retained) bool { return r.KeptBySnapshot && !r.Reconcile && r.Offloaded }, nil)
	return shadow, nil
}

// compareBufRec orders two buffered records by precedence, then by where
// they sit: precedence names one record already — the journal issues a pair
// of numbers once — so the placement tie-break keeps the order total over
// distinct copies of one record, and two feeds of the same records replay
// identically.
func compareBufRec(a, b bufRec) int {
	return cmp.Or(
		a.numbers.Compare(b.numbers),
		cmp.Compare(a.seg, b.seg),
		cmp.Compare(a.at, b.at),
	)
}

// sameRecord reports whether a and b are one record carried in two places:
// the journal issues a pair of numbers to one record only, so equal numbers
// mean the same record, wherever each copy sits.
func sameRecord(a, b bufRec) bool { return a.numbers == b.numbers }
